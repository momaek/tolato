package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestAuditText(t *testing.T) {
	long := strings.Repeat("界", 128)
	for in, want := range map[string]string{
		"":                       "",
		"bob":                    "bob",
		"张三 (ops)":               "张三 (ops)",
		"a\nb\x00c\x1b[31m":      "a b c [31m",
		"evil\u202Etxt\u200Bx":   "evil txt x",
		"bad\xffutf8":            "bad\uFFFDutf8",
		long:                     long,
		long + "x":               strings.Repeat("界", 127) + "…",
		strings.Repeat("a", 1e5): strings.Repeat("a", 127) + "…",
	} {
		got := AuditText(in)
		if got != want {
			t.Errorf("AuditText(%.40q) = %.40q, want %.40q", in, got, want)
		}
		if n := utf8.RuneCountInString(got); n > 128 {
			t.Errorf("AuditText(%.40q) keeps %d characters", in, n)
		}
	}
}
