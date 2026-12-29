package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/momaek/tolato/server/internal/model"
)

func TestAuditOutputIsBounded(t *testing.T) {
	if err := InitDB(testSchema(t)); err != nil {
		t.Fatal(err)
	}
	const node = "n1"
	list := func(f AuditLogFilter) []model.AuditLog {
		t.Helper()
		rows, _, err := ListAuditLogs(1, 100, f)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}

	// Writing: clipped in the row, untouched for the caller.
	big := "BEGIN" + strings.Repeat("x", 3*maxAuditOutput) + "END"
	stdout := big
	entry := &model.AuditLog{NodeID: node, Command: "big", Stdout: &stdout}
	if err := CreateAuditLog(entry); err != nil {
		t.Fatal(err)
	}
	if stdout != big {
		t.Error("the caller's output was changed")
	}
	digest := model.DigestOutput(big)
	full := list(AuditLogFilter{ID: &entry.ID})
	if len(full) != 1 || full[0].Truncated {
		t.Fatalf("one row by id should come back whole: %d rows", len(full))
	}
	got := *full[0].Stdout
	if len(got) > maxAuditOutput+200 || !strings.HasPrefix(got, "BEGIN") || !strings.HasSuffix(got, "END") ||
		!strings.Contains(got, digest.SHA256) || !strings.Contains(got, fmt.Sprint(digest.Bytes)) {
		t.Errorf("stored output is wrong: %d bytes", len(got))
	}

	// A small row, and one written before there was a limit.
	small := "fine"
	if err := CreateAuditLog(&model.AuditLog{NodeID: node, Command: "small", Stdout: &small}); err != nil {
		t.Fatal(err)
	}
	legacy := &model.AuditLog{NodeID: node, Command: "legacy"}
	if err := DB.Create(legacy).Error; err != nil {
		t.Fatal(err)
	}
	if err := DB.Exec("UPDATE audit_logs SET stdout = repeat('界', ?), stderr = repeat('y', ?) WHERE id = ?",
		4*maxAuditOutput, 4*maxAuditOutput, legacy.ID).Error; err != nil {
		t.Fatal(err)
	}

	rows := list(AuditLogFilter{})
	if len(rows) != 3 || rows[0].Command != "legacy" || rows[1].Command != "small" || rows[2].Command != "big" {
		t.Fatalf("want the three rows newest first, got %d", len(rows))
	}
	for _, r := range rows {
		for _, s := range []*string{r.Stdout, r.Stderr} {
			if s != nil && len([]rune(*s)) > auditPreviewChars {
				t.Errorf("%s: a page returned %d bytes of output", r.Command, len(*s))
			}
		}
		if want := r.Command != "small"; r.Truncated != want {
			t.Errorf("%s: truncated = %v", r.Command, r.Truncated)
		}
	}
	if s := rows[1]; s.Stdout == nil || *s.Stdout != small || s.Stderr != nil {
		t.Errorf("small row changed: %+v", s)
	}

	one := list(AuditLogFilter{ID: &legacy.ID})
	if len(one) != 1 || !one[0].Truncated || len([]rune(*one[0].Stdout)) != auditDetailChars {
		t.Error("an oversized older row must stay bounded even by id")
	}
}

// The cut has to happen in the database: a limit applied after the scan would
// pass every assertion on the result and still load everything.
func TestAuditListingSelectsOutputThroughSubstr(t *testing.T) {
	if err := InitDB(testSchema(t)); err != nil {
		t.Fatal(err)
	}
	columns, err := auditColumns(auditPreviewChars)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, c := range columns {
		switch {
		case c == "command" || c == "stdout" || c == "stderr":
			t.Errorf("%s is selected whole", c)
		case strings.HasPrefix(c, "SUBSTR("):
			seen++
		}
	}
	if seen != 3 {
		t.Errorf("%d columns cut in SQL, want 3", seen)
	}
}

func TestListMessagesReturnsLatestInOrder(t *testing.T) {
	if err := InitDB(testSchema(t)); err != nil {
		t.Fatal(err)
	}
	if err := DB.Create(&model.User{ID: "u", Username: "u", Role: model.RoleMember, Status: model.UserStatusActive}).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c1", "c2"} {
		if err := CreateConversation(&model.Conversation{ID: id, UserID: "u"}); err != nil {
			t.Fatal(err)
		}
	}
	// Inserted out of order, so only the ORDER BY can put them right.
	for _, seq := range []int{3, 1, 5, 2, 4} {
		for _, conv := range []string{"c1", "c2"} {
			m := model.Message{ID: fmt.Sprintf("%s-%d", conv, seq), ConversationID: conv, Role: "user", Seq: seq}
			if err := BatchCreateMessages([]model.Message{m}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for limit, want := range map[int]string{0: "[]", 1: "[c1-5]", 3: "[c1-3 c1-4 c1-5]", 5: "[c1-1 c1-2 c1-3 c1-4 c1-5]", 50: "[c1-1 c1-2 c1-3 c1-4 c1-5]"} {
		msgs, err := ListMessagesByConversation("c1", limit)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, m := range msgs {
			ids = append(ids, m.ID)
		}
		if got := fmt.Sprint(ids); got != want {
			t.Errorf("limit %d: %s, want %s", limit, got, want)
		}
	}
}
