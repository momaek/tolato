package store

import (
	"maps"
	"testing"

	"github.com/momaek/tolato/server/internal/model"
)

func TestStorable(t *testing.T) {
	for in, want := range map[string]string{
		"":               "",
		"plain 界 \n\t":   "plain 界 \n\t",
		"a\x00b":         "a\u2400b",
		"\xff":           "\uFFFD",
		"\xe7\x95":       "\uFFFD", // the start of a character
		"\x00\xc3\x28z":  "\u2400\uFFFD(z",
		"already \uFFFD": "already \uFFFD",
	} {
		if got := storable(in); got != want {
			t.Errorf("storable(%q) = %q, want %q", in, got, want)
		}
	}
}

// dirtyEntry has something PostgreSQL refuses in every text it can.
func dirtyEntry(stdout, stderr, key *string, metadata map[string]string) *model.AuditLog {
	return &model.AuditLog{NodeID: "n\x00", NodeName: "name\xff", UserID: "u\x00", Actor: "a\xff", Command: "cat \x00\xff",
		Stdout: stdout, Stderr: stderr, Source: "api\x00", SourceIP: "\xff", APIKeyID: key, Metadata: metadata}
}

const allFields = "node_id,node_name,user_id,actor,command,source,source_ip,stdout,stderr,api_key_id,metadata"

func checkClean(t *testing.T, e *model.AuditLog) {
	t.Helper()
	got := []string{e.NodeID, e.NodeName, e.UserID, e.Actor, e.Command, *e.Stdout, *e.Stderr, e.Source, e.SourceIP, *e.APIKeyID}
	want := []string{"n\u2400", "name\uFFFD", "u\u2400", "a\uFFFD", "cat \u2400\uFFFD", "out\u2400", "err\uFFFD", "api\u2400", "\uFFFD", "k\u2400"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %q, want %q", got[i], want[i])
		}
	}
	if m := map[string]string{"ticket\u2400": "\uFFFD", "ok": "ok", model.AuditSanitized: allFields}; !maps.Equal(e.Metadata, m) {
		t.Errorf("metadata %q, want %q", e.Metadata, m)
	}
}

func TestSanitizeAuditLog(t *testing.T) {
	stdout, stderr, key := "out\x00", "err\xff", "k\x00"
	metadata := map[string]string{"ticket\x00": "\xff", "ok": "ok"}
	e := dirtyEntry(&stdout, &stderr, &key, metadata)
	sanitizeAuditLog(e)
	checkClean(t, e)
	if stdout != "out\x00" || stderr != "err\xff" || key != "k\x00" || len(metadata) != 2 || metadata["ticket\x00"] != "\xff" {
		t.Error("the caller's own values were changed")
	}

	clean := &model.AuditLog{NodeID: "n", Command: "uptime"}
	sanitizeAuditLog(clean)
	if clean.Metadata != nil {
		t.Errorf("a clean entry was marked: %q", clean.Metadata)
	}
}

// The database is the judge of what can be stored.
func TestAuditLogStoresAnyBytes(t *testing.T) {
	if err := InitDB(testSchema(t)); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, key := "out\x00", "err\xff", "k\x00"
	e := dirtyEntry(&stdout, &stderr, &key, map[string]string{"ticket\x00": "\xff", "ok": "ok"})
	if err := CreateAuditLog(e); err != nil {
		t.Fatalf("the entry was lost: %v", err)
	}
	var row model.AuditLog
	if err := DB.Take(&row, "id = ?", e.ID).Error; err != nil {
		t.Fatal(err)
	}
	checkClean(t, &row)
}
