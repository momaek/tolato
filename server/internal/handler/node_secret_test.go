package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/momaek/tolato/server/internal/config"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/node"
	"github.com/momaek/tolato/server/internal/notify"
	"github.com/momaek/tolato/server/internal/settings"
	"github.com/momaek/tolato/server/internal/store"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

const (
	testNode   = "rot-node"
	testSecret = "0f3c9a52-first-secret-hunter2"
)

func TestReadAgentCredentials(t *testing.T) {
	for name, tc := range map[string]struct {
		target, auth, nodeID string
		want                 agentCredentials
	}{
		"header secret":           {"/ws/agent", "Bearer s", "n", agentCredentials{nodeID: "n", secret: "s"}},
		"header token":            {"/ws/agent", "bearer t", "", agentCredentials{token: "t"}},
		"header beats query":      {"/ws/agent?node_id=q&secret=q&token=q", "Bearer s", "n", agentCredentials{nodeID: "n", secret: "s"}},
		"empty header, no detour": {"/ws/agent?token=q", "Bearer ", "", agentCredentials{}},
		"query secret":            {"/ws/agent?node_id=n&secret=s", "", "", agentCredentials{nodeID: "n", secret: "s", legacy: true}},
		"query token":             {"/ws/agent?token=t", "", "", agentCredentials{token: "t", legacy: true}},
		"foreign scheme":          {"/ws/agent?token=t", "Basic abc", "", agentCredentials{token: "t", legacy: true}},
		"nothing":                 {"/ws/agent", "", "", agentCredentials{legacy: true}},
	} {
		r := httptest.NewRequest("GET", tc.target, nil)
		if tc.auth != "" {
			r.Header.Set("Authorization", tc.auth)
		}
		if tc.nodeID != "" {
			r.Header.Set(headerAgentNodeID, tc.nodeID)
		}
		if got := readAgentCredentials(r); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestAgentTextIsBoundedAndClean(t *testing.T) {
	got := agentText("no\nhunter2 "+strings.Repeat("é", 500), "hunter2")
	if strings.ContainsAny(got, "\n") || strings.Contains(got, "hunter2") || len([]rune(got)) != 200 {
		t.Errorf("got %q", got)
	}
}

// lockedBuffer collects everything the server writes to its logs.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// secretServer is a whole server on its own database schema, with one node.
type secretServer struct {
	t    *testing.T
	url  string
	logs *lockedBuffer

	mu      sync.Mutex
	secrets []string // every credential seen in the test; none may leak
	bodies  []string // every rotation response
}

func newSecretServer(t *testing.T) *secretServer {
	t.Helper()
	dsn := os.Getenv("TOLATO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set TOLATO_TEST_POSTGRES_DSN to a disposable PostgreSQL database")
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ns := fmt.Sprintf("tolato_rotate_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + ns).Error; err != nil {
		t.Fatal(err)
	}
	oldDB := store.DB
	if err := store.InitDB(dsn + " search_path=" + ns); err != nil {
		t.Fatal(err)
	}
	for _, u := range []model.User{{ID: "u-admin", Username: "root", Role: model.RoleAdmin, Status: model.UserStatusActive}, {ID: "u-member", Username: "bob", Role: model.RoleMember, Status: model.UserStatusActive}} {
		if err := store.DB.Create(&u).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := store.DB.Create(&model.Node{ID: testNode, Name: "web-01", AgentSecret: testSecret}).Error; err != nil {
		t.Fatal(err)
	}

	logs := &lockedBuffer{}
	oldWriter, oldJWT := gin.DefaultWriter, middleware.JWTSecret
	oldAck, oldConfirm, oldPoll := rotateAckWait, rotateConfirmWait, rotatePollEvery
	gin.DefaultWriter, middleware.JWTSecret = logs, "test-jwt"
	rotateAckWait, rotateConfirmWait, rotatePollEvery = 500*time.Millisecond, 3*time.Second, 10*time.Millisecond
	log.SetOutput(logs)

	nm := node.NewNodeManager()
	cache := settings.New()
	srv := httptest.NewServer(SetupRouter(&Deps{Config: &config.Config{}, NodeManager: nm, Settings: cache, Notifier: notify.New(cache)}))
	s := &secretServer{t: t, url: srv.URL, logs: logs, secrets: []string{testSecret}}
	t.Cleanup(func() {
		// Agent sockets are hijacked, so srv.Close does not wait for their
		// handlers. Hang up and let them finish before the database goes away.
		for _, id := range nm.ListOnlineNodes() {
			nm.CloseConn(id)
		}
		for i := 0; i < 200 && len(nm.ListOnlineNodes()) > 0; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		srv.Close()
		s.checkNoLeaks()
		log.SetOutput(os.Stderr)
		gin.DefaultWriter, middleware.JWTSecret = oldWriter, oldJWT
		rotateAckWait, rotateConfirmWait, rotatePollEvery = oldAck, oldConfirm, oldPoll
		if sqlDB, err := store.DB.DB(); err == nil {
			sqlDB.Close()
		}
		store.DB = oldDB
		admin.Exec("DROP SCHEMA " + ns + " CASCADE")
		if sqlDB, err := admin.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return s
}

// checkNoLeaks looks for every credential of the test in everything the server
// logged, answered or audited.
func (s *secretServer) checkNoLeaks() {
	var audits []model.AuditLog
	if err := store.DB.Find(&audits).Error; err != nil {
		s.t.Error(err)
	}
	auditJSON, _ := json.Marshal(audits)
	var n model.Node
	store.DB.First(&n, "id = ?", testNode)
	nodeJSON, _ := json.Marshal(n)
	for where, text := range map[string]string{
		"log": s.logs.String(), "responses": strings.Join(s.bodies, "\n"), "audit log": string(auditJSON), "node JSON": string(nodeJSON),
	} {
		for _, secret := range s.secrets {
			if strings.Contains(text, secret) {
				s.t.Errorf("a credential leaked into the %s:\n%s", where, text)
			}
		}
	}
}

func (s *secretServer) sawSecret(secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secrets = append(s.secrets, secret)
}

type rotateReply struct {
	status int
	body   struct {
		Status     string `json:"status"`
		RotationID string `json:"rotation_id"`
		Error      string `json:"error"`
		Message    string `json:"message"`
	}
}

func (s *secretServer) rotateAs(userID, nodeID string) rotateReply {
	req, _ := http.NewRequest("POST", s.url+"/api/nodes/"+nodeID+"/rotate-secret", nil)
	if userID != "" {
		token, _, err := middleware.GenerateToken(&model.User{ID: userID}, middleware.AuthMethodTOTP)
		if err != nil {
			s.t.Error(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Error(err)
		return rotateReply{}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	s.mu.Lock()
	s.bodies = append(s.bodies, string(raw))
	s.mu.Unlock()
	out := rotateReply{status: resp.StatusCode}
	_ = json.Unmarshal(raw, &out.body)
	return out
}

// rotate starts a rotation in the background, as the admin.
func (s *secretServer) rotate() <-chan rotateReply {
	ch := make(chan rotateReply, 1)
	go func() { ch <- s.rotateAs("u-admin", testNode) }()
	return ch
}

func (s *secretServer) want(ch <-chan rotateReply, status int, code string) rotateReply {
	s.t.Helper()
	select {
	case got := <-ch:
		if got.status != status || got.body.Status+got.body.Error != code {
			s.t.Fatalf("want %d %s, got %+v", status, code, got)
		}
		return got
	case <-time.After(10 * time.Second):
		s.t.Fatal("rotation request never finished")
		return rotateReply{}
	}
}

// testAgent is the server's view of an agent, driven frame by frame.
type testAgent struct {
	s    *secretServer
	conn *websocket.Conn
	ack  model.AgentAuthResponse
}

func (s *secretServer) dial(query string, header http.Header) (*testAgent, int) {
	s.t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.url, "http")+"/ws/agent"+query, header)
	if err != nil {
		if resp == nil {
			s.t.Fatal(err)
		}
		return nil, resp.StatusCode
	}
	s.t.Cleanup(func() { conn.Close() })
	return &testAgent{s: s, conn: conn}, 101
}

func bearer(nodeID, credential string) http.Header {
	h := http.Header{"Authorization": {"Bearer " + credential}}
	if nodeID != "" {
		h.Set(headerAgentNodeID, nodeID)
	}
	return h
}

// connect authenticates with secret and waits until the server knows what the
// agent can do.
func (s *secretServer) connect(secret string, rotationVersion int) *testAgent {
	s.t.Helper()
	a, status := s.dial("", bearer(testNode, secret))
	if a == nil {
		s.t.Fatalf("agent refused: HTTP %d", status)
	}
	a.expect("register_ack", &a.ack)
	a.send("register", "", model.AgentRegisterPayload{Hostname: "web-01", AgentVersion: "registered", SecretRotationVersion: rotationVersion})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if n, err := store.GetNodeByID(testNode); err == nil && n.AgentVersion == "registered" {
			break
		}
		if time.Now().After(deadline) {
			s.t.Fatal("register message not processed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return a
}

func (a *testAgent) send(typ, id string, payload any) {
	a.s.t.Helper()
	if err := a.conn.WriteJSON(model.WSMessage{Type: typ, ID: id, Payload: payload}); err != nil {
		a.s.t.Fatal(err)
	}
}

func (a *testAgent) expect(typ string, out any) string {
	a.s.t.Helper()
	_ = a.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var f node.AgentFrame
	if err := a.conn.ReadJSON(&f); err != nil {
		a.s.t.Fatalf("waiting for %s: %v", typ, err)
	}
	if f.Type != typ {
		a.s.t.Fatalf("want %s, got %s", typ, f.Type)
	}
	if err := f.Decode(out); err != nil {
		a.s.t.Fatal(err)
	}
	return f.ID
}

func (a *testAgent) expectRotation() (msgID string, r model.AgentRotatePayload) {
	a.s.t.Helper()
	msgID = a.expect(model.AgentTypeRotate, &r)
	if r.NodeID != testNode || r.RotationID == "" || len(r.Secret) != 43 {
		a.s.t.Fatal("malformed rotation")
	}
	a.s.sawSecret(r.Secret)
	return msgID, r
}

func (a *testAgent) expectClosed() {
	a.s.t.Helper()
	_ = a.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err := a.conn.ReadMessage()
	if ne, ok := err.(interface{ Timeout() bool }); err == nil || ok && ne.Timeout() {
		a.s.t.Fatalf("connection still open: %v", err)
	}
}

func (s *secretServer) refused(secret string) {
	s.t.Helper()
	if _, status := s.dial("", bearer(testNode, secret)); status != http.StatusUnauthorized {
		s.t.Fatalf("header: want 401, got %d", status)
	}
	if _, status := s.dial("?node_id="+testNode+"&secret="+secret, nil); status != http.StatusUnauthorized {
		s.t.Fatalf("query: want 401, got %d", status)
	}
}

func (s *secretServer) auditTrail() string {
	s.t.Helper()
	var rows []model.AuditLog
	if err := store.DB.Where("node_id = ?", testNode).Order("id").Find(&rows).Error; err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		if r.Metadata["rotation_id"] == "" {
			s.t.Errorf("audit row %q names no rotation", r.Command)
		}
		if r.SourceIP != "127.0.0.1" {
			s.t.Errorf("audit row %q came from %q", r.Command, r.SourceIP)
		}
		out = append(out, strings.TrimPrefix(r.Command, "rotate-secret: ")+"/"+r.Actor)
	}
	return strings.Join(out, " ")
}

func (s *secretServer) nothingStaged() {
	s.t.Helper()
	n, err := store.GetNodeByID(testNode)
	if err != nil || n.PendingAgentSecret != "" || n.SecretRotationID != "" || n.SecretRotationExpiresAt != nil {
		s.t.Fatalf("a rotation is still staged (err=%v)", err)
	}
}

func TestAgentHandshakeCredentials(t *testing.T) {
	s := newSecretServer(t)

	if a := s.connect(testSecret, 1); a.ack.NodeID != testNode || a.ack.Secret != "" {
		t.Errorf("header handshake: ack names node %q, repeats the secret: %v", a.ack.NodeID, a.ack.Secret != "")
	}

	// Agents from before header authentication save whatever the ack says.
	old, status := s.dial("?node_id="+testNode+"&secret="+testSecret, nil)
	if old == nil {
		t.Fatalf("legacy agent refused: HTTP %d", status)
	}
	old.expect("register_ack", &old.ack)
	if old.ack.NodeID != testNode || old.ack.Secret != testSecret {
		t.Error("legacy ack must repeat the agent's own secret")
	}
	if !strings.Contains(s.logs.String(), "deprecated") {
		t.Error("query authentication not logged")
	}

	s.refused("wrong-secret-wrong-secret-wrong")
	if _, status := s.dial("?node_id="+testNode+"&secret="+testSecret, bearer(testNode, "wrong")); status != 401 {
		t.Errorf("a wrong header fell back to the query: HTTP %d", status)
	}
	if _, status := s.dial("", nil); status != 401 {
		t.Errorf("no credentials: HTTP %d", status)
	}

	// First registration, both ways.
	rt, err := store.CreateRegistrationToken(nil, nil, time.Hour, &model.AuditLog{})
	if err != nil {
		t.Fatal(err)
	}
	s.sawSecret(rt.ID)
	for _, legacy := range []bool{false, true} {
		var a *testAgent
		if legacy {
			a, status = s.dial("?token="+rt.ID, nil)
		} else {
			a, status = s.dial("", bearer("", rt.ID))
		}
		if a == nil {
			t.Fatalf("registration refused (legacy=%v): HTTP %d", legacy, status)
		}
		a.send("register", "", model.AgentRegisterPayload{Hostname: "new"})
		a.expect("register_ack", &a.ack)
		if a.ack.NodeID == "" || len(a.ack.Secret) != 43 {
			t.Fatalf("registration ack incomplete (legacy=%v)", legacy)
		}
		s.sawSecret(a.ack.Secret)
		var row model.AuditLog
		if err := store.DB.Take(&row, "metadata @> ?::jsonb", `{"event":"node_secret_created","node_id":"`+a.ack.NodeID+`"}`).Error; err != nil {
			t.Fatalf("registration not audited (legacy=%v): %v", legacy, err)
		}
		if row.NodeID != "" || row.Source != "agent" || row.SourceIP != "127.0.0.1" ||
			row.Metadata["token_fingerprint"] != model.Fingerprint(rt.ID) || row.Metadata["node_name"] != "new" {
			t.Errorf("registration audit (legacy=%v): %+v", legacy, row)
		}
	}
	if _, status := s.dial("", bearer("", "not-a-token")); status != 401 {
		t.Errorf("unknown token: HTTP %d", status)
	}
}

func TestRotateSecret(t *testing.T) {
	s := newSecretServer(t)
	a := s.connect(testSecret, 1)
	done := s.rotate()
	id, r := a.expectRotation()

	// Until the agent is back with the new secret, the old one must work.
	if n, _ := store.GetNodeByID(testNode); n.AgentSecret != testSecret {
		t.Fatal("old secret retired before the new one was used")
	}
	a.send(model.AgentTypeRotateResult, id, model.AgentRotateResultPayload{RotationID: r.RotationID, OK: true})
	b := s.connect(r.Secret, 1)
	if got := s.want(done, 200, "rotated"); got.body.RotationID != r.RotationID {
		t.Errorf("response names rotation %q", got.body.RotationID)
	}
	a.expectClosed()
	s.refused(testSecret)
	s.nothingStaged()

	// And again, from the new secret.
	done = s.rotate()
	id, r2 := b.expectRotation()
	b.send(model.AgentTypeRotateResult, id, model.AgentRotateResultPayload{RotationID: r2.RotationID, OK: true})
	s.connect(r2.Secret, 1)
	s.want(done, 200, "rotated")
	s.refused(r.Secret)

	// The handshake can beat the request's own bookkeeping, not the first row.
	if got := s.auditTrail(); got != "requested/root committed/ requested/root committed/" {
		t.Errorf("audit trail: %s", got)
	}
}

// The agent saved the new secret but its answer never arrived.
func TestRotateSecretSurvivesLostAck(t *testing.T) {
	s := newSecretServer(t)
	a := s.connect(testSecret, 1)
	done := s.rotate()
	_, r := a.expectRotation()
	a.conn.Close()
	s.connect(r.Secret, 1)
	s.want(done, 200, "rotated")
	s.refused(testSecret)
}

// The agent went away and stays away longer than the request waits.
func TestRotateSecretCompletesAfterTheRequest(t *testing.T) {
	s := newSecretServer(t)
	rotateConfirmWait = 100 * time.Millisecond
	a := s.connect(testSecret, 1)
	done := s.rotate()
	_, r := a.expectRotation()
	a.conn.Close()
	s.want(done, 202, "pending")

	// Not saved after all: the old secret still opens the door, and does not
	// disturb the rotation.
	s.connect(testSecret, 1)
	s.want(s.rotate(), 409, "rotation_in_progress")
	// Saved: the new one does too, and settles it.
	s.connect(r.Secret, 1)
	s.refused(testSecret)
	if got := s.auditTrail(); got != "requested/root unconfirmed/root committed/" {
		t.Errorf("audit trail: %s", got)
	}
}

func TestRotateSecretRollsBack(t *testing.T) {
	s := newSecretServer(t)

	// An agent from before rotation existed is never sent a secret.
	old := s.connect(testSecret, 0)
	s.want(s.rotate(), 409, "agent_unsupported")
	s.nothingStaged()
	if got := s.auditTrail(); got != "" {
		t.Errorf("refused request audited: %s", got)
	}
	old.conn.Close()
	for i := 0; s.rotateAs("u-admin", testNode).body.Error != "node_offline"; i++ {
		if i > 200 {
			t.Fatal("offline node not reported as such")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// One that ignores the message, and answers after the server gave up.
	a := s.connect(testSecret, 1)
	done := s.rotate()
	id, r := a.expectRotation()
	s.want(done, 502, "rotation_failed")
	s.nothingStaged()
	a.send(model.AgentTypeRotateResult, id, model.AgentRotateResultPayload{RotationID: r.RotationID, OK: true})
	s.refused(r.Secret)

	// One that could not save it (and rudely quotes it), and one that is confused.
	// The connection is unaffected throughout.
	for _, res := range []func(string, string) model.AgentRotateResultPayload{
		func(id, secret string) model.AgentRotateResultPayload {
			return model.AgentRotateResultPayload{RotationID: id, Error: "disk full writing " + secret}
		},
		func(string, string) model.AgentRotateResultPayload {
			return model.AgentRotateResultPayload{RotationID: "another", OK: true}
		},
	} {
		done = s.rotate()
		id, r = a.expectRotation()
		a.send(model.AgentTypeRotateResult, id, res(r.RotationID, r.Secret))
		s.want(done, 502, "rotation_failed")
		s.nothingStaged()
		s.refused(r.Secret)
	}
	s.connect(testSecret, 1)
}

func TestRotateSecretIsExclusive(t *testing.T) {
	s := newSecretServer(t)
	a := s.connect(testSecret, 1)
	first := s.rotate()
	id, r := a.expectRotation()
	s.want(s.rotate(), 409, "rotation_in_progress")
	a.send(model.AgentTypeRotateResult, id, model.AgentRotateResultPayload{RotationID: r.RotationID, OK: true})
	s.connect(r.Secret, 1)
	s.want(first, 200, "rotated")
}

func TestRotateSecretIsAdminOnly(t *testing.T) {
	s := newSecretServer(t)
	s.connect(testSecret, 1)
	if err := store.DB.Create(&model.Grant{ID: "g", SubjectType: model.SubjectUser, SubjectID: "u-member", ObjectType: model.ObjectNode, ObjectID: testNode, Level: model.LevelManager}).Error; err != nil {
		t.Fatal(err)
	}
	for user, want := range map[string]int{"": 401, "u-member": 403} {
		if got := s.rotateAs(user, testNode); got.status != want {
			t.Errorf("user %q: want %d, got %d", user, want, got.status)
		}
	}
	if got := s.rotateAs("u-admin", "missing"); got.status != 404 {
		t.Errorf("missing node: got %d", got.status)
	}
	s.nothingStaged()
}
