package node

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/momaek/tolato/server/internal/model"
)

// bareConn is a connection with no socket behind it, for tests that call
// dispatch themselves.
func bareConn() *AgentConn {
	return &AgentConn{
		NodeID:  "n1",
		pending: map[string]chan *AgentFrame{},
		streams: map[string]chan *AgentFrame{},
		done:    make(chan struct{}),
	}
}

// Frames for a stream keep arriving while the browser behind it hangs up, or
// while the agent's own connection goes down. Sending to the stream used to
// race closing it, and a send on a closed channel took the whole server down.
func TestDispatchRacesStreamClose(t *testing.T) {
	log.SetOutput(io.Discard) // every late frame logs a line
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	for name, end := range map[string]func(ac *AgentConn, s *Stream){
		"closed by the reader":     func(_ *AgentConn, s *Stream) { s.Close(); s.Close() },
		"closed by the disconnect": func(ac *AgentConn, _ *Stream) { ac.shutdown() },
		"closed by both": func(ac *AgentConn, s *Stream) {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); s.Close() }()
			go func() { defer wg.Done(); ac.shutdown() }()
			wg.Wait()
		},
	} {
		t.Run(name, func(t *testing.T) {
			for round := range 300 {
				ac := bareConn()
				id := fmt.Sprint(round)
				ch := make(chan *AgentFrame, 64)
				ac.streams[id] = ch
				s := &Stream{ID: id, Ch: ch, conn: ac}

				start := make(chan struct{})
				var wg sync.WaitGroup
				for range 4 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						for range 50 {
							ac.dispatch(&AgentFrame{Type: model.AgentTypePTYOutput, ID: id})
						}
					}()
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					end(ac, s)
				}()
				close(start)
				for range s.Ch { // ends only if the channel is closed
				}
				wg.Wait()
				if len(ac.streams) != 0 {
					t.Fatalf("%d streams left behind", len(ac.streams))
				}
			}
		})
	}
}

// The same over a real socket, with streams opened and closed while the agent
// floods them and finally drops the connection.
func TestStreamsSurviveFloodAndDisconnect(t *testing.T) {
	nm := NewNodeManager()
	wsURL, acCh := serveOne(t, nm, "n1")
	client := dial(t, wsURL)
	ac := <-acCh

	go func() { // the agent: a burst of output for every stream opened
		for n := 0; ; n++ {
			var f AgentFrame
			if client.ReadJSON(&f) != nil {
				return
			}
			for range 100 {
				if client.WriteJSON(AgentFrame{Type: model.AgentTypePTYOutput, ID: f.ID}) != nil {
					return
				}
			}
			if n == 100 {
				_ = client.Close()
			}
		}
	}()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				s, err := ac.OpenStream(model.AgentTypePTYOpen, nil)
				if err != nil {
					return // disconnected
				}
				<-s.Ch
				s.Close()
			}
		}()
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(20 * time.Second):
		t.Fatal("a stream outlived its connection")
	}
	<-ac.Done()
	if _, err := ac.OpenStream(model.AgentTypePTYOpen, nil); err == nil {
		t.Error("a stream was opened on a finished connection")
	}
}

// Whatever goes wrong handling one agent's frame stays with that agent.
func TestPanicInReadLoopClosesOnlyThatNode(t *testing.T) {
	nm := NewNodeManager()
	badURL, badCh := serveOne(t, nm, "bad")
	goodURL, goodCh := serveOne(t, nm, "good")
	bad, good := dial(t, badURL), dial(t, goodURL)
	badConn, goodConn := <-badCh, <-goodCh

	badConn.mu.Lock()
	badConn.handlers.OnHeartbeat = func(json.RawMessage) { panic("boom") }
	badConn.mu.Unlock()
	beat := make(chan struct{}, 1)
	goodConn.mu.Lock()
	goodConn.handlers.OnHeartbeat = func(json.RawMessage) { beat <- struct{}{} }
	goodConn.mu.Unlock()

	stream, err := badConn.OpenStream(model.AgentTypePTYOpen, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.WriteJSON(AgentFrame{Type: model.AgentTypeHeartbeat}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-badConn.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the connection outlived the panic")
	}
	if _, open := <-stream.Ch; open {
		t.Error("the stream was not closed")
	}
	_ = bad.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := bad.ReadMessage(); err != nil {
			break
		}
	}

	if err := good.WriteJSON(AgentFrame{Type: model.AgentTypeHeartbeat}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-beat:
	case <-time.After(5 * time.Second):
		t.Fatal("the other node is no longer served")
	}
}
