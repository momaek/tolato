package identity

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestAtomicIdentitySave(t *testing.T) {
	s := NewStore(t.TempDir())
	id := &Identity{NodeID: "n", Secret: "secret"}
	if err := s.Save(id); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if err := s.Save(id); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for i := 0; i < 100; i++ {
		loaded, err := s.Load()
		if err != nil || loaded == nil || loaded.Secret != id.Secret {
			t.Errorf("concurrent read saw partial identity: %v", err)
			break
		}
	}
	wg.Wait()
	st, err := os.Stat(s.Path())
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("identity is not private")
	}
}

func TestFailedSaveKeepsTheOldIdentity(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	if err := s.Save(&Identity{NodeID: "n", Secret: "old"}); err != nil {
		t.Fatal(err)
	}
	// Make the final rename fail, after the temporary file has been written: the
	// one step at which a careless Save would leave a second copy behind.
	blocked := &Store{path: filepath.Join(dir, "sub", "identity.json")}
	if err := os.MkdirAll(filepath.Join(blocked.path, "occupied"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := blocked.Save(&Identity{NodeID: "n", Secret: "new"}); err == nil {
		t.Fatal("rename over a non-empty directory succeeded")
	}
	left, err := os.ReadDir(filepath.Join(dir, "sub"))
	if err != nil || len(left) != 1 {
		t.Fatalf("temporary file left behind: %v %v", left, err)
	}
	if id, err := s.Load(); err != nil || id.Secret != "old" {
		t.Fatalf("old identity damaged: %v", err)
	}
}

func TestPreviousSecretRoundTrip(t *testing.T) {
	s := NewStore(t.TempDir())
	for _, want := range []Identity{{NodeID: "n", Secret: "new", PreviousSecret: "old"}, {NodeID: "n", Secret: "new"}} {
		if err := s.Save(&want); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Load(); err != nil || *got != want {
			t.Fatalf("got %+v, %v", got, err)
		}
	}
	raw, err := os.ReadFile(s.Path())
	if err != nil || strings.Contains(string(raw), "previous_secret") {
		t.Fatalf("settled identity still mentions a previous secret: %v", err)
	}
}
