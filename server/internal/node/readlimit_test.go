package node

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/momaek/tolato/server/internal/model"
)

// An agent answering with an oversized frame loses its connection, and whoever
// was waiting on that connection hears about it at once, not at their timeout.
func TestAgentConn_OversizedFrameFailsPendingRequests(t *testing.T) {
	old := agentReadLimit
	agentReadLimit = 64 << 10
	t.Cleanup(func() { agentReadLimit = old })

	nm := NewNodeManager()
	wsURL, acCh := serveOne(t, nm, "n1")
	client := dial(t, wsURL)
	ac := <-acCh
	stream, err := ac.OpenStream("pty_open", nil)
	if err != nil {
		t.Fatal(err)
	}

	// The agent: answers the first command within the limit, the second beyond it.
	go func() {
		sizes := []int{32 << 10, 128 << 10}
		for len(sizes) > 0 {
			var f AgentFrame
			if client.ReadJSON(&f) != nil {
				return
			}
			if f.Type != model.AgentTypeCommand {
				continue
			}
			payload, _ := json.Marshal(model.AgentCommandResultPayload{Stdout: strings.Repeat("x", sizes[0])})
			_ = client.WriteJSON(AgentFrame{Type: model.AgentTypeCommandResult, ID: f.ID, Payload: payload})
			sizes = sizes[1:]
		}
	}()

	res, err := nm.ExecuteCommand(context.Background(), "n1", "small", 30)
	if err != nil || len(res.Stdout) != 32<<10 {
		t.Fatalf("a frame within the limit was not delivered: %v", err)
	}

	start := time.Now()
	if _, err := nm.ExecuteCommand(context.Background(), "n1", "big", 30); err == nil {
		t.Fatal("an oversized result was accepted")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the waiting request took %s to fail", d)
	}
	select {
	case <-ac.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("connection still open")
	}
	select {
	case _, open := <-stream.Ch:
		if open {
			t.Error("unexpected frame on the stream")
		}
	case <-time.After(2 * time.Second):
		t.Error("stream was not closed")
	}
	ac.mu.Lock()
	defer ac.mu.Unlock()
	if len(ac.pending) != 0 || len(ac.streams) != 0 {
		t.Errorf("left behind: %d pending, %d streams", len(ac.pending), len(ac.streams))
	}
}
