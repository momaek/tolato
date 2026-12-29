package model

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// ClipOutput returns s if it is at most limit bytes long. Otherwise it returns
// the first and last limit/2 bytes around a marker with the length and sha256 of
// all of s, enough to recognize the original should it turn up elsewhere.
//
// Those describe s as this server received it: the agent bounds command output
// too, and s may already carry the agent's own marker.
func ClipOutput(s string, limit int) string {
	limit = max(limit, 0)
	if len(s) <= limit {
		return s
	}
	// Cut between characters: PostgreSQL refuses text that is not valid UTF-8.
	head, tail := limit/2, len(s)-limit/2
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	d := DigestOutput(s)
	return fmt.Sprintf("%s\n... [truncated: %d bytes received, sha256 %s] ...\n%s", s[:head], d.Bytes, d.SHA256, s[tail:])
}

// writeString feeds s to w in small pieces, where io.WriteString would first
// copy all of it.
func writeString(w io.Writer, s string) {
	_, _ = io.Copy(w, io.LimitReader(strings.NewReader(s), int64(len(s))))
}
