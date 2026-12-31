package handler

import (
	"encoding/base64"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/momaek/tolato/server/internal/middleware"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/node"
	"github.com/momaek/tolato/server/internal/store"
)

func TestValidateFileRange(t *testing.T) {
	for _, tc := range []struct {
		offset, length int64
		ok             bool
	}{
		{0, 0, true}, {5, 10, true}, {math.MaxInt64, 0, true}, {0, math.MaxInt64, true},
		{-1, 0, false}, {math.MinInt64, 0, false}, {0, -1, false}, {math.MaxInt64, 1, false}, {1, math.MaxInt64, false},
	} {
		if err := validateFileRange(&model.AgentFileOpPayload{Offset: tc.offset, Length: tc.length}); (err == nil) != tc.ok {
			t.Errorf("offset %d length %d: %v", tc.offset, tc.length, err)
		}
	}
}

func TestDecodedLen(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "QUJD": 3, "QUI=": 2, "QU\nJD\r\n": 3, "QUI": 0, "!!!!": 0,
		base64.StdEncoding.EncodeToString(make([]byte, 100_000)): 100_000} {
		if got := decodedLen(in); got != want {
			t.Errorf("decodedLen(%.20q) = %d, want %d", in, got, want)
		}
	}
}

func TestTransferLog(t *testing.T) {
	var l transferLog
	now := time.Unix(1_800_000_000, 0)
	a := fileTransfer{apiKeyID: "k", nodeID: "n", op: "read", path: "/a"}
	b := a
	b.path = "/b"
	want := func(f fileTransfer, offset int64, at time.Time, ok bool) {
		t.Helper()
		if got := l.resume(f, offset, at); got != ok {
			t.Errorf("resume(%s, %d) = %v", f.path, offset, got)
		}
	}
	want(a, 10, now, false)
	l.advance(a, 0, 10, now)
	want(b, 10, now, false)
	want(a, 10, now, true)
	want(a, 10, now, false) // used up
	l.advance(a, 0, 10, now)
	want(a, 11, now, false)
	want(a, 10, now, false) // over, after a chunk from elsewhere
	l.advance(a, 0, 10, now)
	want(a, 10, now.Add(transferIdle), false)
	l.advance(a, 0, 0, now) // nothing read
	want(a, 0, now, false)
	l.advance(a, math.MaxInt64, 1, now)
	want(a, math.MinInt64, now, false)

	for i := range maxTransfers + 10 {
		l.advance(fileTransfer{path: fmt.Sprint(i)}, 0, 1, now)
	}
	if len(l.next) != maxTransfers {
		t.Errorf("%d transfers remembered, want %d", len(l.next), maxTransfers)
	}
	l.advance(a, 0, 1, now.Add(transferIdle))
	if len(l.next) != 1 {
		t.Errorf("%d transfers remembered once the others are idle, want 1", len(l.next))
	}
}

func TestExternalFileOpsAreAudited(t *testing.T) {
	s := newSecretServer(t)
	if err := store.DB.Create(&model.APIKey{ID: "k", Name: "k", OwnerUserID: "u-admin", KeyHash: middleware.HashAPIKey("files-key"),
		Permission: model.APIKeyWritable, Status: "active"}).Error; err != nil {
		t.Fatal(err)
	}
	a := s.connect(testSecret, 0)
	_ = a.conn.SetReadDeadline(time.Time{}) // connect set one
	var asked atomic.Int64
	go func() { // the agent: every file has three more bytes
		for {
			var f node.AgentFrame
			var p model.AgentFileOpPayload
			if a.conn.ReadJSON(&f) != nil || f.Decode(&p) != nil {
				return
			}
			asked.Add(1)
			res := model.AgentFileResultPayload{OK: true}
			switch {
			case strings.Contains(p.Path, "missing"):
				res = model.AgentFileResultPayload{Error: "no such file \x00\x01"}
			case p.Op == "read":
				res.Data = "QUJD"
			case p.Op == "commit":
				res.SHA256 = "found"
			}
			if a.conn.WriteJSON(model.WSMessage{Type: model.AgentTypeFileResult, ID: f.ID, Payload: res}) != nil {
				return
			}
		}
	}()

	var last uint
	// do sends one op and returns the audit rows it added.
	do := func(op model.AgentFileOpPayload, code int) []model.AuditLog {
		t.Helper()
		if got, raw := s.request("POST", "/api/v1/nodes/"+testNode+"/files", "files-key", op); got != code {
			t.Fatalf("%+v: got %d %s, want %d", op, got, raw, code)
		}
		var rows []model.AuditLog
		if err := store.DB.Where("id > ?", last).Order("id").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) > 0 {
			last = rows[len(rows)-1].ID
		}
		return rows
	}
	want := func(op model.AgentFileOpPayload, commands ...string) {
		t.Helper()
		var got []string
		for _, r := range do(op, 200) {
			got = append(got, r.Command)
			if r.Source != "api" || r.Actor != "root" || r.SourceIP != "127.0.0.1" || r.APIKeyID == nil || *r.APIKeyID != "k" {
				t.Errorf("audit row: %+v", r)
			}
		}
		if strings.Join(got, "\n") != strings.Join(commands, "\n") {
			t.Errorf("%s at %d: audited %q, want %q", op.Op, op.Offset, got, commands)
		}
	}

	for _, op := range []model.AgentFileOpPayload{
		{Op: "write", Path: "/f", Data: "QUJD", Offset: -1},
		{Op: "read", Path: "/f", Offset: -1},
		{Op: "read", Path: "/f", Length: -1},
		{Op: "read", Path: "/f", Offset: math.MaxInt64, Length: 1},
	} {
		if rows := do(op, 400); len(rows) != 0 {
			t.Errorf("%+v: %d audit rows", op, len(rows))
		}
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the agent was sent %d ops that make no sense", n)
	}

	write := func(path string, offset int64) model.AgentFileOpPayload {
		return model.AgentFileOpPayload{Op: "write", Path: path, Data: "QUJD", Offset: offset}
	}
	want(write("/f", 0), "file:write /f")
	want(write("/f", 3))
	want(write("/f", 6))
	want(write("/f", 100), "file:write /f offset=100")
	want(write("/f", 9), "file:write /f offset=9")
	want(write("/g", 12), "file:write /g offset=12")
	want(model.AgentFileOpPayload{Op: "read", Path: "/f", Offset: 1}, "file:read /f offset=1")
	want(model.AgentFileOpPayload{Op: "read", Path: "/f", Offset: 4})
	want(model.AgentFileOpPayload{Op: "stat", Path: "/f"})
	want(model.AgentFileOpPayload{Op: "commit", Path: "/f", From: "/f.part", SHA256: "expected"}, "file:commit /f from=/f.part sha256=found")

	// Neither the caller nor the agent can keep a row out of the log.
	rows := do(model.AgentFileOpPayload{Op: "read", Path: "/etc/\x00shadow"}, 200)
	if len(rows) != 1 || rows[0].Command != "file:read /etc/\u2400shadow" || rows[0].Metadata[model.AuditSanitized] != "command" {
		t.Errorf("path with NUL: %+v", rows)
	}
	rows = do(model.AgentFileOpPayload{Op: "read", Path: "/missing"}, 200)
	if len(rows) != 1 || rows[0].Stderr == nil || *rows[0].Stderr != "no such file \u2400\x01" || rows[0].Metadata[model.AuditSanitized] != "stderr" {
		t.Errorf("error with NUL: %+v", rows)
	}

	// With the log unwritable, nothing that belongs in it is handed out.
	if err := store.DB.Exec("ALTER TABLE audit_logs ADD CONSTRAINT no_rows CHECK (false) NOT VALID").Error; err != nil {
		t.Fatal(err)
	}
	if code, raw := s.request("POST", "/api/v1/nodes/"+testNode+"/files", "files-key", model.AgentFileOpPayload{Op: "read", Path: "/f"}); code != 500 || strings.Contains(raw, "QUJD") {
		t.Errorf("unaudited read: %d %s", code, raw)
	}
	conn := s.signedInSocket("/ws/terminal", s.token("u-admin"))
	if got := s.say(conn, model.WSMessage{Type: model.WSTermTypeOpen, Payload: map[string]string{"node_id": testNode}}); !strings.Contains(got, "audit log") {
		t.Errorf("unaudited terminal: %s", got)
	}
	if !strings.Contains(s.logs.String(), "[audit] LOST ENTRY") {
		t.Error("the failure was not logged")
	}
}
