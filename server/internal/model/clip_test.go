package model

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClipOutput(t *testing.T) {
	for _, s := range []string{"", "short", strings.Repeat("x", 100)} {
		if got := ClipOutput(s, 100); got != s {
			t.Errorf("%d bytes within the limit were changed", len(s))
		}
	}

	in := "HEAD" + strings.Repeat("x", 100_000) + "TAIL"
	got := ClipOutput(in, 1000)
	sum := sha256.Sum256([]byte(in))
	if !strings.HasPrefix(got, "HEAD") || !strings.HasSuffix(got, "TAIL") {
		t.Error("lost the head or the tail")
	}
	for _, want := range []string{"truncated", fmt.Sprintf("%d bytes", len(in)), hex.EncodeToString(sum[:])} {
		if !strings.Contains(got, want) {
			t.Errorf("marker lacks %q", want)
		}
	}
	if len(got) > 1000+200 {
		t.Errorf("clipped to %d bytes, limit is 1000 plus the marker", len(got))
	}

	for _, limit := range []int{-5, 0, 1} {
		if got := ClipOutput("some 界", limit); !strings.Contains(got, "8 bytes") {
			t.Errorf("limit %d: %q", limit, got)
		}
	}

	// PostgreSQL refuses text with half a character in it.
	for max := 100; max < 110; max++ {
		if !utf8.ValidString(ClipOutput(strings.Repeat("界", 500), max)) {
			t.Errorf("max %d split a character", max)
		}
	}
}
