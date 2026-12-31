package handler

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/momaek/tolato/server/internal/model"
	"github.com/momaek/tolato/server/internal/store"
)

func TestAdminChangesAreAudited(t *testing.T) {
	s := newTOTPServer(t)
	_, admin, _ := s.enrolled("root")
	if err := store.DB.Create(&model.Node{ID: "n", Name: "web-01", AgentSecret: "s"}).Error; err != nil {
		t.Fatal(err)
	}
	seen := len(s.events())
	// do sends a request and compares the rows it adds with want, each a list of
	// metadata fields.
	do := func(method, path string, body any, code int, want ...map[string]string) totpReply {
		t.Helper()
		r := s.call(method, path, admin, body).want(t, code, "")
		rows := s.events()[seen:]
		seen += len(rows)
		if len(rows) != len(want) {
			t.Fatalf("%s %s: %d audit rows, want %d", method, path, len(rows), len(want))
		}
		for i, row := range rows {
			if row.UserID != "u-root" || row.Actor != "root" || row.Source != "webui" || !strings.HasPrefix(row.SourceIP, "198.18.") {
				t.Errorf("%s %s: row says %q %q %q %q", method, path, row.UserID, row.Actor, row.Source, row.SourceIP)
			}
			for k, v := range want[i] {
				if row.Metadata[k] != v {
					t.Errorf("%s %s: %s = %q, want %q", method, path, k, row.Metadata[k], v)
				}
			}
		}
		return r
	}
	id := func(r totpReply) string {
		t.Helper()
		var v struct {
			ID    string
			Items []struct{ ID string }
		}
		if err := json.Unmarshal([]byte(r.raw), &v); err != nil {
			t.Fatal(err)
		}
		if len(v.Items) > 0 {
			return v.Items[0].ID
		}
		return v.ID
	}

	do("PUT", "/api/users/u-bob", gin.H{"role": "admin"}, 200, map[string]string{"event": "role_changed", "user_id": "u-bob",
		"username": "bob", "old_role": "member", "new_role": "admin"})
	do("PUT", "/api/users/u-bob", gin.H{"role": "admin", "display_name": "Bob"}, 200) // the same role again
	do("PUT", "/api/users/u-bob", gin.H{"role": "member"}, 200, map[string]string{"event": "role_changed", "old_role": "admin", "new_role": "member"})

	grant := gin.H{"subject_type": "user", "subject_id": "u-bob", "object_type": "node", "object_id": "n", "level": "viewer"}
	do("POST", "/api/grants", grant, 201, map[string]string{"event": "grant_saved", "subject_type": "user", "subject_id": "u-bob",
		"object_type": "node", "object_id": "n", "level": "viewer", "old_level": ""})
	grant["level"] = "operator"
	grantID := id(do("POST", "/api/grants", grant, 201, map[string]string{"event": "grant_saved", "level": "operator", "old_level": "viewer"}))
	do("DELETE", "/api/grants/"+grantID, nil, 200, map[string]string{"event": "grant_deleted", "grant_id": grantID, "subject_id": "u-bob", "level": "operator"})
	do("DELETE", "/api/grants/"+grantID, nil, 200) // already gone

	for kind, member := range map[string]string{"user": "u-bob", "node": "n"} {
		path, event := "/api/"+kind+"-groups", kind+"_group_"
		groupID := id(do("POST", path, gin.H{"name": "ops " + kind, "member_ids": []string{member, member}}, 201,
			map[string]string{"event": event + "created", "group_name": "ops " + kind, "members_added": "1"}))
		do("PUT", path+"/"+groupID, gin.H{"name": "sre", "member_ids": []string{}}, 200,
			map[string]string{"event": event + "updated", "group_id": groupID, "changed": "name", "members_removed": "1", "members_added": ""})
		do("PUT", path+"/"+groupID, gin.H{"name": "sre"}, 200) // nothing new
		do("DELETE", path+"/"+groupID, nil, 200, map[string]string{"event": event + "deleted", "group_id": groupID, "group_name": "sre"})
	}

	s.call("DELETE", "/api/nodes/n", admin, nil).want(t, 200, "")
	var row model.AuditLog
	if err := store.DB.Take(&row, "node_id = 'n'").Error; err != nil {
		t.Fatal(err)
	}
	if row.Metadata["event"] != model.EventNodeDeleted || row.NodeName != "web-01" || row.Actor != "root" || row.UserID != "u-root" || row.SourceIP == "" {
		t.Errorf("node deletion: %+v", row)
	}
}

// An update cuts the agent's connection, so it is on record before it starts.
func TestAgentUpdateIsAuditedBeforehand(t *testing.T) {
	s := newSecretServer(t)
	a := s.connect(testSecret, 0)
	admin := s.token("u-admin")
	answer := make(chan string, 1)
	go func() {
		code, raw := s.request("POST", "/api/nodes/"+testNode+"/update", admin, nil)
		answer <- fmt.Sprint(code, " ", raw)
	}()
	var payload any
	msgID := a.expect(model.AgentTypeUpdate, &payload)

	var row model.AuditLog
	if err := store.DB.Take(&row, "node_id = ?", testNode).Error; err != nil {
		t.Fatal(err)
	}
	if row.Metadata["event"] != model.EventAgentUpdateRequested || row.Actor != "root" || row.SourceIP != "127.0.0.1" || !strings.Contains(row.Command, "registered") {
		t.Errorf("audit row: %+v", row)
	}
	a.send(model.AgentTypeUpdateResult, msgID, model.AgentUpdateResultPayload{OK: true, OldVersion: "a", NewVersion: "b"})
	if got := <-answer; !strings.HasPrefix(got, "200") {
		t.Errorf("got %s", got)
	}
}
