package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

// token signs a user in as they are now.
func (s *secretServer) token(userID string) string {
	s.t.Helper()
	u, err := store.GetUserByID(userID)
	if err != nil {
		s.t.Fatal(err)
	}
	token, _, err := middleware.GenerateToken(u, middleware.AuthMethodTOTP)
	if err != nil {
		s.t.Fatal(err)
	}
	return token
}

func (s *secretServer) request(method, path, credential string, body any) (int, string) {
	s.t.Helper()
	b, _ := json.Marshal(body)
	req, err := http.NewRequest(method, s.url+path, strings.NewReader(string(b)))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// say sends one message on a browser socket and returns the answer.
func (s *secretServer) say(conn *websocket.Conn, msg model.WSMessage) string {
	s.t.Helper()
	if err := conn.WriteJSON(msg); err != nil {
		s.t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		s.t.Fatalf("no answer to %s: %v", msg.Type, err)
	}
	return string(raw)
}

func (s *secretServer) signedInSocket(path, token string) *websocket.Conn {
	s.t.Helper()
	conn := dialPath(s.t, s.url, path)
	if got := s.say(conn, model.WSMessage{Type: "auth", Payload: gin.H{"token": token}}); !strings.Contains(got, "auth_ok") {
		s.t.Fatalf("%s: not signed in: %s", path, got)
	}
	return conn
}

// terminal opens a shell on testNode, whose agent has to be connected.
func (s *secretServer) terminal(token string) *websocket.Conn {
	s.t.Helper()
	conn := s.signedInSocket("/ws/terminal", token)
	if got := s.say(conn, model.WSMessage{Type: model.WSTermTypeOpen, Payload: gin.H{"node_id": testNode}}); !strings.Contains(got, model.WSTermTypeReady) {
		s.t.Fatalf("terminal not opened: %s", got)
	}
	// Its handler still writes a row after the socket has closed. Let it, before
	// the database goes away.
	s.t.Cleanup(func() {
		conn.Close()
		for range 500 {
			var opened, ended int64
			store.DB.Model(&model.AuditLog{}).Where("command = ?", "[terminal session opened]").Count(&opened)
			store.DB.Model(&model.AuditLog{}).Where("command = ?", "[terminal session closed]").Count(&ended)
			if opened == ended {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		s.t.Error("a terminal handler never finished")
	})
	return conn
}

// A terminal is a shell for as long as it is open, so it must not outlive the
// permission it was opened with, however that goes away.
func TestTerminalClosesWhenAccessIsLost(t *testing.T) {
	s := newSecretServer(t)
	s.connect(testSecret, 0)
	admin := s.token("u-admin")
	bystander := s.terminal(admin)

	create := func(rows ...any) {
		t.Helper()
		for _, row := range rows {
			if err := store.DB.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	grant := func(subjectType, subjectID, objectType, objectID string) *model.Grant {
		return &model.Grant{ID: "g", SubjectType: subjectType, SubjectID: subjectID, ObjectType: objectType, ObjectID: objectID, Level: model.LevelOperator}
	}
	direct := func() { create(grant(model.SubjectUser, "u-member", model.ObjectNode, testNode)) }
	viaUserGroup := func() {
		create(&model.UserGroup{ID: "ug", Name: "ug"}, &model.UserGroupMember{UserGroupID: "ug", UserID: "u-member"},
			grant(model.SubjectUserGroup, "ug", model.ObjectNode, testNode))
	}
	viaNodeGroup := func() {
		create(&model.NodeGroup{ID: "ng", Name: "ng"}, &model.NodeGroupMember{NodeGroupID: "ng", NodeID: testNode},
			grant(model.SubjectUser, "u-member", model.ObjectNodeGroup, "ng"))
	}

	for _, tc := range []struct {
		name         string
		setup        func()
		method, path string
		body         any
		code         int
		endsSession  bool
	}{
		{"grant deleted", direct, "DELETE", "/api/grants/g", nil, 200, false},
		{"grant lowered", direct, "POST", "/api/grants", gin.H{"subject_type": model.SubjectUser, "subject_id": "u-member",
			"object_type": model.ObjectNode, "object_id": testNode, "level": model.LevelViewer}, 201, false},
		{"user removed from group", viaUserGroup, "PUT", "/api/user-groups/ug", gin.H{"member_ids": []string{}}, 200, false},
		{"user group deleted", viaUserGroup, "DELETE", "/api/user-groups/ug", nil, 200, false},
		{"node removed from group", viaNodeGroup, "PUT", "/api/node-groups/ng", gin.H{"member_ids": []string{}}, 200, false},
		{"node group deleted", viaNodeGroup, "DELETE", "/api/node-groups/ng", nil, 200, false},
		{"user disabled", direct, "PUT", "/api/users/u-member", gin.H{"status": model.UserStatusDisabled}, 200, true},
		{"role changed", direct, "PUT", "/api/users/u-member", gin.H{"role": model.RoleAdmin}, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, m := range []any{&model.Grant{}, &model.UserGroup{}, &model.UserGroupMember{}, &model.NodeGroup{}, &model.NodeGroupMember{}} {
				if err := store.DB.Where("1 = 1").Delete(m).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := store.UpdateUser("u-member", map[string]any{"role": model.RoleMember, "status": model.UserStatusActive}); err != nil {
				t.Fatal(err)
			}
			tc.setup()
			member := s.token("u-member")
			conn := s.terminal(member)

			if code, raw := s.request(tc.method, tc.path, admin, tc.body); code != tc.code {
				t.Fatalf("got %d: %s", code, raw)
			}
			if !closed(conn) {
				t.Error("the terminal stayed open")
			}
			if code, _ := s.request("GET", "/api/auth/me", member, nil); (code != 200) != tc.endsSession {
				t.Errorf("the session answers %d afterwards", code)
			}
		})
	}

	_ = bystander.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, _, err := bystander.ReadMessage()
	if ne, ok := err.(interface{ Timeout() bool }); !ok || !ne.Timeout() {
		t.Errorf("somebody else's terminal was closed too: %v", err)
	}
	bystander.Close()
}

// What another server on the same database does reaches this one only when it
// looks, so it has to look before acting on a message.
func TestChatRechecksTheUserOnEveryMessage(t *testing.T) {
	s := newSecretServer(t)
	conn := s.signedInSocket("/ws/chat", s.token("u-member"))
	msg := model.WSMessage{Type: model.WSTypeUserMessage, ConversationID: "nope", Payload: gin.H{"content": "hi"}}
	if got := s.say(conn, msg); !strings.Contains(got, "conversation not found") {
		t.Fatalf("got %s", got)
	}
	if err := store.UpdateUser("u-member", map[string]any{"session_epoch": 7}); err != nil {
		t.Fatal(err)
	}
	if got := s.say(conn, msg); !strings.Contains(got, "session has ended") {
		t.Errorf("got %s", got)
	}
	if !closed(conn) {
		t.Error("the socket stayed open")
	}
}

type fakeSocket chan struct{}

func (f fakeSocket) Close() error {
	select {
	case f <- struct{}{}:
	default:
	}
	return nil
}

func TestSocketsCloseWhenTheirTokenExpires(t *testing.T) {
	r := NewSocketRegistry()
	u := &model.User{ID: "u"}
	short, long, gone := make(fakeSocket, 1), make(fakeSocket, 1), make(fakeSocket, 1)
	defer r.Track(u, time.Now().Add(20*time.Millisecond), short).untrack()
	defer r.Track(u, time.Now().Add(time.Hour), long).untrack()
	r.Track(u, time.Now().Add(20*time.Millisecond), gone).untrack()
	select {
	case <-short:
	case <-time.After(5 * time.Second):
		t.Fatal("the socket outlived its token")
	}
	time.Sleep(50 * time.Millisecond)
	if len(long) != 0 || len(gone) != 0 {
		t.Errorf("closed a socket with time left (%d) or one that was done (%d)", len(long), len(gone))
	}
}

func TestChangeOwnPassword(t *testing.T) {
	const next = "brand new passphrase"
	s := newTOTPServer(t)
	srv := httptest.NewServer(s.router)
	defer srv.Close()
	secret, token, _ := s.enrolled("bob")
	s.advance(time.Minute)
	seen := len(s.events())
	change := func(token, current, code, next string) totpReply {
		return s.call("PUT", "/api/auth/password", token, gin.H{"current_password": current, "new_password": next, "totp_code": code})
	}
	chat, _ := s.dial(srv, "/ws/chat", token)
	term, _ := s.dial(srv, "/ws/terminal", token)
	good, wrong := s.codeAt(secret, 0), s.wrongCode(secret)

	change(token, totpPassword, "", next).want(t, 400, "totp_required")
	change(token, "hunter2-wrong", good, next).want(t, 403, "wrong_password")
	change(token, totpPassword, wrong, next).want(t, 400, "invalid_code")
	change(token, totpPassword, good, "short").want(t, 400, "bad_request")
	s.call("GET", "/api/auth/me", token, nil).want(t, 200, "")

	fresh := change(token, totpPassword, good, next).want(t, 200, "").Token
	if fresh == "" || fresh == token {
		t.Fatal("no new session")
	}
	s.call("GET", "/api/auth/me", token, nil).want(t, 401, "unauthorized")
	s.call("GET", "/api/auth/me", fresh, nil).want(t, 200, "")
	if !closed(chat) || !closed(term) {
		t.Error("a socket of the old session stayed open")
	}
	if _, typ := s.dial(srv, "/ws/chat", fresh); typ != "auth_ok" {
		t.Errorf("the new session can't open a socket: %s", typ)
	}
	// Five attempts a minute, from whatever address and in whatever session.
	change(fresh, next, "", totpPassword).want(t, 429, "rate_limited")

	s.wantEvents(&seen,
		"password_changed password failure code_required u-bob bob",
		"password_changed totp failure wrong_password u-bob bob",
		"password_changed totp failure invalid_code u-bob bob",
		"password_changed totp success - u-bob bob",
	)
	s.call("POST", "/api/auth/login", "", gin.H{"username": "bob", "password": totpPassword}).want(t, 401, "unauthorized")
	s.call("POST", "/api/auth/login", "", gin.H{"username": "bob", "password": next}).want(t, 200, "")
	s.noSecrets(totpPassword, next, "hunter2-wrong", good, wrong, token, fresh)
}

func TestChangeOwnPasswordWithoutAuthenticator(t *testing.T) {
	s := newTOTPServer(t)
	u, err := store.GetUserByID("u-bob")
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := middleware.GenerateToken(u, middleware.AuthMethodTOTP)
	if err != nil {
		t.Fatal(err)
	}
	r := s.call("PUT", "/api/auth/password", token, gin.H{"current_password": totpPassword, "new_password": "brand new passphrase"})
	if r.want(t, 200, "").Token == "" {
		t.Error("no new session")
	}
}
