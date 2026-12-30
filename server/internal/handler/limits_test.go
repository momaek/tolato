package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/momaek/tolato/server/internal/config"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/node"
	"github.com/momaek/tolato/server/internal/settings"
	"github.com/momaek/tolato/server/internal/store"
)

func dialPath(t *testing.T, serverURL, path string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(serverURL, "http")+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	return conn
}

// authFrame is an auth message of exactly size bytes.
func authFrame(size int) []byte {
	const head, tail = `{"type":"auth","payload":{"token":"`, `"}}`
	return []byte(head + strings.Repeat("x", size-len(head)-len(tail)) + tail)
}

// expectTooBig reads until the server hangs up and requires that it did so over
// the size of a frame.
func expectTooBig(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	for {
		_, _, err := conn.ReadMessage()
		if err == nil {
			continue
		}
		if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
			t.Fatalf("want close 1009 (message too big), got %v", err)
		}
		return
	}
}

// Anyone can open these sockets, so what they may send before authenticating is
// what an attacker may make the server hold in memory.
func TestBrowserSocketsLimitFirstFrame(t *testing.T) {
	deps := &Deps{Config: &config.Config{}, NodeManager: node.NewNodeManager(), Settings: settings.New()}
	r := gin.New()
	r.GET("/ws/chat", ChatWSHandler(deps))
	r.GET("/ws/terminal", TerminalWSHandler(deps))
	srv := httptest.NewServer(r)
	defer srv.Close()

	for _, path := range []string{"/ws/chat", "/ws/terminal"} {
		t.Run(path, func(t *testing.T) {
			conn := dialPath(t, srv.URL, path)
			if err := conn.WriteMessage(websocket.TextMessage, authFrame(wsAuthReadLimit+1)); err != nil {
				t.Fatal(err)
			}
			expectTooBig(t, conn)

			// Within the limit the frame is read, and refused for its token.
			conn = dialPath(t, srv.URL, path)
			if err := conn.WriteMessage(websocket.TextMessage, authFrame(wsAuthReadLimit)); err != nil {
				t.Fatal(err)
			}
			if _, raw, err := conn.ReadMessage(); err != nil || !strings.Contains(string(raw), "invalid or expired token") {
				t.Fatalf("got %q, %v", raw, err)
			}
		})
	}
}

func TestBrowserSocketsAcceptLargerFramesOnceAuthenticated(t *testing.T) {
	s := newSecretServer(t)
	token, _, err := middleware.GenerateToken(&model.User{ID: "u-member"}, middleware.AuthMethodTOTP)
	if err != nil {
		t.Fatal(err)
	}
	padding := strings.Repeat("x", 1<<20) // more than a file upload chunk
	for path, tc := range map[string]struct {
		msg   model.WSMessage
		reply string
	}{
		"/ws/chat": {
			model.WSMessage{Type: model.WSTypeUserMessage, ConversationID: "nope", Payload: map[string]string{"content": padding}},
			"conversation not found",
		},
		"/ws/terminal": {
			model.WSMessage{Type: model.WSTermTypeOpen, Payload: map[string]string{"node_id": "nope", "cwd": padding}},
			"node not found",
		},
	} {
		t.Run(path, func(t *testing.T) {
			login := func() *websocket.Conn {
				conn := dialPath(t, s.url, path)
				_ = conn.WriteJSON(model.WSMessage{Type: "auth", Payload: map[string]string{"token": token}})
				if _, raw, err := conn.ReadMessage(); err != nil || !strings.Contains(string(raw), "auth_ok") {
					t.Fatalf("not logged in: %q, %v", raw, err)
				}
				return conn
			}

			conn := login()
			if err := conn.WriteJSON(tc.msg); err != nil {
				t.Fatal(err)
			}
			if _, raw, err := conn.ReadMessage(); err != nil || !strings.Contains(string(raw), tc.reply) {
				t.Fatalf("got %q, %v; want %q", raw, err, tc.reply)
			}

			conn = login()
			_ = conn.WriteMessage(websocket.TextMessage, make([]byte, wsClientReadLimit+1))
			expectTooBig(t, conn)
		})
	}
}

// Agents, too, hold no more than a registration token's worth of trust until
// they have registered.
func TestAgentSocketLimitsRegisterFrame(t *testing.T) {
	s := newSecretServer(t)
	if err := store.DB.Create(&model.RegistrationToken{ID: "enrol-me", ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.url, "http")+"/ws/agent",
		http.Header{"Authorization": {"Bearer enrol-me"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_ = conn.WriteMessage(websocket.TextMessage, make([]byte, registerReadLimit+1))
	expectTooBig(t, conn)
}

func TestRequestBodyLimits(t *testing.T) {
	r := SetupRouter(&Deps{Config: &config.Config{}, NodeManager: node.NewNodeManager(), Settings: settings.New()})
	for _, tc := range []struct {
		method, path string
		size         int
		tooLarge     bool
	}{
		{"POST", "/api/auth/login", maxPublicBodyBytes, false},
		{"POST", "/api/auth/login", maxPublicBodyBytes + 1, true},
		{"POST", "/api/auth/cli/exchange", maxPublicBodyBytes + 1, true},
		{"POST", "/api/v1/nodes/n/execute", maxBodyBytes, false},
		{"POST", "/api/v1/nodes/n/execute", maxBodyBytes + 1, true},
		{"PUT", "/api/settings/chat", maxBodyBytes + 1, true},
		{"POST", "/api/v1/nodes/n/files", maxFileOpBodyBytes, false},
		{"POST", "/api/v1/nodes/n/files", maxFileOpBodyBytes + 1, true},
	} {
		// Not JSON, so a body that gets past the limit goes no further.
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(strings.Repeat("x", tc.size)))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if got := w.Code == http.StatusRequestEntityTooLarge; got != tc.tooLarge {
			t.Errorf("%s %s with %d bytes: status %d", tc.method, tc.path, tc.size, w.Code)
		}
	}
	// The limits are keyed by route path; a renamed route would silently lose its own.
	registered := map[string]bool{}
	for _, route := range r.Routes() {
		registered[route.Path] = true
	}
	for path := range routeBodyLimits {
		if !registered[path] {
			t.Errorf("body limit for %s, which is not a route", path)
		}
	}
}

// A file chunk well over the default body limit still reaches the agent whole.
func TestFileUploadChunkPassesBodyLimit(t *testing.T) {
	s := newSecretServer(t)
	if err := store.DB.Create(&model.APIKey{ID: "k", Name: "k", OwnerUserID: "u-admin", KeyHash: middleware.HashAPIKey("upload-key"),
		Permission: model.APIKeyWritable, Status: "active"}).Error; err != nil {
		t.Fatal(err)
	}
	a := s.connect(testSecret, 0)
	data := strings.Repeat("QUJD", 1<<20) // 4 MiB of base64
	got := make(chan int, 1)
	go func() {
		var f node.AgentFrame
		var p model.AgentFileOpPayload
		if a.conn.ReadJSON(&f) != nil || f.Decode(&p) != nil {
			got <- -1
			return
		}
		got <- len(p.Data)
		_ = a.conn.WriteJSON(model.WSMessage{Type: model.AgentTypeFileResult, ID: f.ID, Payload: model.AgentFileResultPayload{OK: true}})
	}()

	body, _ := json.Marshal(model.AgentFileOpPayload{Op: "write", Path: "/tmp/x", Data: data})
	req, _ := http.NewRequest("POST", s.url+"/api/v1/nodes/"+testNode+"/files", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer upload-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	if n := <-got; n != len(data) {
		t.Errorf("the agent received %d bytes of data, want %d", n, len(data))
	}
	var row model.AuditLog
	if err := store.DB.Take(&row, "command = 'file:write /tmp/x'").Error; err != nil || row.SourceIP != "127.0.0.1" {
		t.Errorf("audit row: %+v %v", row, err)
	}
}

// Asking for one row by id returns it in full, so it must be as closed to a
// caller who may not see the node as the listing is.
func TestAuditRowByIDRespectsNodeVisibility(t *testing.T) {
	s := newSecretServer(t)
	if err := store.DB.Create(&model.Node{ID: "visible", Name: "visible", AgentSecret: "visible-secret"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.DB.Create(&model.Grant{ID: "g", SubjectType: model.SubjectUser, SubjectID: "u-member",
		ObjectType: model.ObjectNode, ObjectID: "visible", Level: model.LevelViewer}).Error; err != nil {
		t.Fatal(err)
	}
	ids := map[string]uint{}
	for _, nodeID := range []string{"visible", testNode} {
		output := "output of " + nodeID
		row := &model.AuditLog{NodeID: nodeID, NodeName: nodeID, Command: "cat", Stdout: &output}
		if err := store.CreateAuditLog(row); err != nil {
			t.Fatal(err)
		}
		ids[nodeID] = row.ID
	}

	for _, tc := range []struct {
		user, node string
		want       int
	}{
		{"u-member", "visible", 1},
		{"u-member", testNode, 0},
		{"u-admin", testNode, 1},
	} {
		token, _, err := middleware.GenerateToken(&model.User{ID: tc.user}, middleware.AuthMethodTOTP)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/audit-logs?id=%d", s.url, ids[tc.node]), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Items []model.AuditLogItem `json:"items"`
			Total int                  `json:"total"`
		}
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || len(page.Items) != tc.want || page.Total != tc.want {
			t.Errorf("%s asking for a row of %s: status %d, %d rows, total %d, %v; want %d",
				tc.user, tc.node, resp.StatusCode, len(page.Items), page.Total, err, tc.want)
		}
	}
}
