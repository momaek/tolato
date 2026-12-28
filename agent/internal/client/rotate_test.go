package client

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/momaek/tolato/agent/internal/collector"
	"github.com/momaek/tolato/agent/internal/executor"
	"github.com/momaek/tolato/agent/internal/identity"
)

const (
	regToken  = "registration-token-hunter2"
	oldSecret = "old-secret-hunter2-0123456789abcdef"
	newSecret = "new-secret-hunter2-0123456789abcdef"
)

// captureLog collects the log for the test and fails it if a credential shows up.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	b := &syncBuffer{}
	log.SetOutput(b)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		if strings.Contains(b.String(), "hunter2") {
			t.Errorf("credential in the log:\n%s", b.String())
		}
	})
	return b
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// secretServer keeps a current and a pending secret the way the real server
// does: the pending one replaces the current one when an agent presents it.
type secretServer struct {
	t   *testing.T
	url string

	mu         sync.Mutex
	current    string
	pending    string
	handshakes []string // accepted and refused bearer credentials, in order

	conns   chan *websocket.Conn // each accepted connection, already acked
	answers chan RotateSecretResultPayload
}

func newSecretServer(t *testing.T) *secretServer {
	t.Helper()
	s := &secretServer{t: t, current: oldSecret, conns: make(chan *websocket.Conn, 16), answers: make(chan RotateSecretResultPayload, 16)}
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("handshake carries a query: %s", r.URL.RawQuery)
		}
		credential := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		first := r.Header.Get(headerAgentNodeID) == ""

		s.mu.Lock()
		s.handshakes = append(s.handshakes, credential)
		ok := first && credential == regToken || !first && r.Header.Get(headerAgentNodeID) == "node-1" && credential == s.current
		if !first && s.pending != "" && credential == s.pending {
			s.current, s.pending, ok = s.pending, "", true
		}
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		var reg struct {
			Type    string
			Payload RegisterPayload
		}
		if conn.ReadJSON(&reg) != nil {
			conn.Close()
			return
		}
		if reg.Type != "register" || reg.Payload.SecretRotationVersion != 1 {
			t.Errorf("agent does not announce secret rotation: %+v", reg)
		}
		ack := RegisterAckPayload{NodeID: "node-1"}
		if first {
			ack.Secret = oldSecret // later acks leave it out
		}
		if s.send(conn, "register_ack", "", ack) != nil {
			conn.Close()
			return
		}
		s.conns <- conn
	}))
	t.Cleanup(srv.Close)
	s.url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/agent"
	return s
}

func (s *secretServer) send(conn *websocket.Conn, typ, id string, payload any) error {
	raw, _ := json.Marshal(payload)
	return conn.WriteJSON(WSMessage{Type: typ, ID: id, Payload: raw})
}

func (s *secretServer) accept() *websocket.Conn {
	s.t.Helper()
	select {
	case conn := <-s.conns:
		s.t.Cleanup(func() { conn.Close() })
		return conn
	case <-time.After(5 * time.Second):
		s.t.Fatal("agent did not connect")
		return nil
	}
}

// stage makes newSecret pending and sends it.
func (s *secretServer) stage(conn *websocket.Conn) {
	s.t.Helper()
	s.setPending(newSecret)
	if err := s.send(conn, "rotate_secret", "req-1", RotateSecretPayload{RotationID: "rot-1", NodeID: "node-1", Secret: newSecret}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *secretServer) setPending(secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = secret
}

func (s *secretServer) answer(conn *websocket.Conn) RotateSecretResultPayload {
	s.t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var msg WSMessage
		if err := conn.ReadJSON(&msg); err != nil {
			s.t.Fatalf("no answer to the rotation: %v", err)
		}
		if msg.Type != "rotate_secret_result" {
			continue
		}
		if msg.ID != "req-1" || strings.Contains(string(msg.Payload), "hunter2") {
			s.t.Fatalf("bad answer: %+v %s", msg, msg.Payload)
		}
		var res RotateSecretResultPayload
		_ = json.Unmarshal(msg.Payload, &res)
		return res
	}
}

func (s *secretServer) seen() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.NewReplacer(regToken, "token", oldSecret, "old", newSecret, "new").Replace(strings.Join(s.handshakes, " "))
}

func (s *secretServer) client(store *identity.Store) *Client {
	s.t.Helper()
	ident, err := store.Load()
	if err != nil {
		s.t.Fatal(err)
	}
	return NewClient(s.url, regToken, store, ident, collector.NewCollector(), executor.NewExecutor())
}

func storeWith(t *testing.T, id *identity.Identity) *identity.Store {
	t.Helper()
	store := identity.NewStore(t.TempDir())
	if id != nil {
		if err := store.Save(id); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// waitIdentity waits for the saved identity to hold exactly these secrets.
func waitIdentity(t *testing.T, store *identity.Store, secret, previous string) {
	t.Helper()
	var id *identity.Identity
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var err error
		if id, err = store.Load(); err != nil {
			t.Fatal(err)
		}
		if id != nil && id.NodeID == "node-1" && id.Secret == secret && id.PreviousSecret == previous {
			if st, err := os.Stat(store.Path()); err != nil || st.Mode().Perm() != 0600 {
				t.Fatalf("identity file is not private: %v", err)
			}
			return
		}
	}
	t.Fatalf("identity file never settled: %+v", id)
}

func TestSecretRotation(t *testing.T) {
	captureLog(t)
	setBackoff(t, 10*time.Millisecond, 50*time.Millisecond, time.Hour)
	s := newSecretServer(t)
	store := storeWith(t, nil)
	runClient(t, s.client(store))

	conn := s.accept()
	waitIdentity(t, store, oldSecret, "")
	s.stage(conn)
	if res := s.answer(conn); !res.OK || res.RotationID != "rot-1" || res.Error != "" {
		t.Fatalf("rotation refused: %+v", res)
	}
	s.accept()
	waitIdentity(t, store, newSecret, "")
	if got := s.seen(); got != "token new" {
		t.Errorf("handshakes: %s", got)
	}
}

// The link dies before the answer gets through. The agent comes back with the
// new secret if the server still takes it, and otherwise with the old one.
func TestSecretRotationSurvivesLostAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		withdrawn      bool
		secret, reason string
	}{
		"still pending": {false, newSecret, "old new"},
		"withdrawn":     {true, oldSecret, "old new old"},
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			setBackoff(t, 10*time.Millisecond, 50*time.Millisecond, time.Hour)
			s := newSecretServer(t)
			store := storeWith(t, &identity.Identity{NodeID: "node-1", Secret: oldSecret})
			runClient(t, s.client(store))
			conn := s.accept()
			if tc.withdrawn {
				// Same message, but the server forgets about it at once.
				if err := s.send(conn, "rotate_secret", "req-1", RotateSecretPayload{RotationID: "rot-1", NodeID: "node-1", Secret: newSecret}); err != nil {
					t.Fatal(err)
				}
			} else {
				s.stage(conn)
			}
			conn.Close()
			s.accept()
			waitIdentity(t, store, tc.secret, "")
			if got := s.seen(); got != tc.reason {
				t.Errorf("handshakes: %s, want %s", got, tc.reason)
			}
		})
	}
}

// The agent process dies between saving the new secret and using it.
func TestSecretRotationSurvivesRestart(t *testing.T) {
	for name, tc := range map[string]struct {
		current, pending, want, handshakes string
	}{
		"committed": {newSecret, "", newSecret, "new"},
		"pending":   {oldSecret, newSecret, newSecret, "new"},
		"expired":   {oldSecret, "", oldSecret, "new old"},
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			setBackoff(t, 10*time.Millisecond, 50*time.Millisecond, time.Hour)
			s := newSecretServer(t)
			s.current, s.pending = tc.current, tc.pending
			store := storeWith(t, &identity.Identity{NodeID: "node-1", Secret: newSecret, PreviousSecret: oldSecret})
			runClient(t, s.client(store))
			s.accept()
			waitIdentity(t, store, tc.want, "")
			if got := s.seen(); got != tc.handshakes {
				t.Errorf("handshakes: %s, want %s", got, tc.handshakes)
			}
		})
	}
}

// While the server refuses both, neither may be given up.
func TestUnresolvedRotationKeepsBothSecrets(t *testing.T) {
	captureLog(t)
	setBackoff(t, 5*time.Millisecond, 5*time.Millisecond, time.Hour)
	s := newSecretServer(t)
	s.current = "something-else"
	store := storeWith(t, &identity.Identity{NodeID: "node-1", Secret: newSecret, PreviousSecret: oldSecret})
	runClient(t, s.client(store))
	for i := 0; !strings.HasPrefix(s.seen(), "new old new old"); i++ {
		if i > 1000 {
			t.Fatalf("handshakes: %s", s.seen())
		}
		time.Sleep(5 * time.Millisecond)
	}
	waitIdentity(t, store, newSecret, oldSecret)

	s.mu.Lock()
	s.current = oldSecret
	s.mu.Unlock()
	s.accept()
	waitIdentity(t, store, oldSecret, "")
}

func TestSecretRotationRejectsBadMessages(t *testing.T) {
	captureLog(t)
	good := RotateSecretPayload{RotationID: "rot-1", NodeID: "node-1", Secret: newSecret}
	with := func(f func(*RotateSecretPayload)) RotateSecretPayload { p := good; f(&p); return p }
	for name, payload := range map[string]any{
		"not an object":   "hunter2",
		"no rotation id":  with(func(p *RotateSecretPayload) { p.RotationID = "" }),
		"bad rotation id": with(func(p *RotateSecretPayload) { p.RotationID = "a\nb" }),
		"other node":      with(func(p *RotateSecretPayload) { p.NodeID = "node-2" }),
		"no secret":       with(func(p *RotateSecretPayload) { p.Secret = "" }),
		"short secret":    with(func(p *RotateSecretPayload) { p.Secret = "hunter2" }),
		"header breaking": with(func(p *RotateSecretPayload) { p.Secret = newSecret + "\r\nX: y" }),
		"same secret":     with(func(p *RotateSecretPayload) { p.Secret = oldSecret }),
	} {
		store := storeWith(t, &identity.Identity{NodeID: "node-1", Secret: oldSecret})
		ident, _ := store.Load()
		c := NewClient("ws://unused", "", store, ident, collector.NewCollector(), executor.NewExecutor())
		c.connSecret = oldSecret
		raw, _ := json.Marshal(payload)
		if c.handleRotateSecret(WSMessage{Payload: raw}) || c.ident.Secret != oldSecret {
			t.Errorf("%s: accepted", name)
		}
		waitIdentity(t, store, oldSecret, "")
	}

	// Nothing to replace before the node has an identity.
	c := NewClient("ws://unused", regToken, storeWith(t, nil), nil, collector.NewCollector(), executor.NewExecutor())
	raw, _ := json.Marshal(good)
	if c.handleRotateSecret(WSMessage{Payload: raw}) {
		t.Error("unregistered agent accepted a rotation")
	}
}

// A disk that refuses the new identity must not cost the node its old one, nor
// the connection it is on.
func TestSecretRotationWhenSavingFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	captureLog(t)
	s := newSecretServer(t)
	store := storeWith(t, &identity.Identity{NodeID: "node-1", Secret: oldSecret})
	runClient(t, s.client(store))
	conn := s.accept()
	waitIdentity(t, store, oldSecret, "")

	dir := filepath.Dir(store.Path())
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	s.stage(conn)
	if res := s.answer(conn); res.OK || !strings.Contains(res.Error, "could not save") {
		t.Fatalf("failure not reported: %+v", res)
	}
	waitIdentity(t, store, oldSecret, "")

	// Same connection, disk repaired: it goes through.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s.stage(conn)
	if res := s.answer(conn); !res.OK {
		t.Fatalf("rotation refused: %+v", res)
	}
	s.accept()
	waitIdentity(t, store, newSecret, "")
}

func TestHandshakeKeepsCredentialsOutOfTheURL(t *testing.T) {
	c := NewClient("wss://t.example.com/ws/agent?secret=hunter2&token=hunter2&node_id=x&region=eu", regToken, nil, nil, nil, nil)
	check := func(wantAuth, wantNode string) {
		t.Helper()
		u, h, err := c.handshake()
		if err != nil || u != "wss://t.example.com/ws/agent?region=eu" {
			t.Errorf("url %q, err %v", u, err)
		}
		if h.Get("Authorization") != wantAuth || h.Get(headerAgentNodeID) != wantNode {
			t.Errorf("wrong headers for node %q", wantNode)
		}
	}
	check("Bearer "+regToken, "")
	c.ident = &identity.Identity{NodeID: "node-1", Secret: oldSecret}
	check("Bearer "+oldSecret, "node-1")
}

func TestLogsCarryNoCredentials(t *testing.T) {
	out := captureLog(t)
	setBackoff(t, 5*time.Millisecond, 5*time.Millisecond, time.Hour)
	refuse := httptest.NewServer(http.NotFoundHandler())
	dead := httptest.NewServer(nil)
	dead.Close()
	for _, base := range []string{refuse.URL, dead.URL, "http://user:hunter2@127.0.0.1:1", "http://[hunter2"} {
		c := NewClient(strings.Replace(base, "http", "ws", 1)+"/ws/agent?secret=hunter2", regToken,
			storeWith(t, nil), &identity.Identity{NodeID: "node-1", Secret: newSecret, PreviousSecret: oldSecret}, collector.NewCollector(), executor.NewExecutor())
		done := make(chan struct{})
		go func() { defer close(done); c.Run() }()
		time.Sleep(50 * time.Millisecond)
		c.Stop()
		<-done
	}
	refuse.Close()

	c := newTestClient(t, "ws://unused")
	raw, _ := json.Marshal(CommandPayload{Action: "execute_command", Command: "true hunter2", Timeout: 5})
	c.handleCommand(WSMessage{ID: "cmd-1", Payload: raw})

	for _, want := range []string{"connecting to ws://127.0.0.1", "HTTP 404", "connection refused", "executing command (id=cmd-1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, out.String())
		}
	}
}
