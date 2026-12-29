package files

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListRefusesOversizedDirectory(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if res := Handle(Request{Op: OpList, Path: dir}); !res.OK || len(res.Entries) != 3 {
		t.Fatalf("normal listing = %+v", res)
	}

	old := maxListBytes
	maxListBytes = 2 * entryOverhead
	defer func() { maxListBytes = old }()
	res := Handle(Request{Op: OpList, Path: dir})
	if res.OK || len(res.Entries) != 0 || !strings.Contains(res.Error, "too many entries") {
		t.Fatalf("oversized listing = %+v, want an error", res)
	}
}

// entryOverhead must not underestimate, or the cap would not be one.
func TestEntryOverheadIsAnUpperBound(t *testing.T) {
	raw, err := json.Marshal(Entry{Size: math.MinInt64, Mode: math.MaxUint32, ModTime: math.MinInt64})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(raw) + len(","); got > entryOverhead {
		t.Errorf("an entry can take %d bytes, entryOverhead is %d", got, entryOverhead)
	}
}
