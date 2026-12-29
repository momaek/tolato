package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/momaek/tolato/server/internal/model"
)

func TestTruncateOutputLines(t *testing.T) {
	var lines []string
	for i := 1; i <= 10; i++ {
		lines = append(lines, fmt.Sprint("l", i))
	}
	in := strings.Join(lines, "\n")
	for _, tc := range []struct {
		in   string
		max  int
		want string
	}{
		{in, 10, in},
		{in, 0, in},
		{"", 4, ""},
		{in, 4, "l1\nl2\n\n... (6 lines omitted) ...\n\nl9\nl10"},
		{in + "\n", 4, "l1\nl2\n\n... (7 lines omitted) ...\n\nl10\n"},
		{in, 1, "\n... (9 lines omitted) ...\n"},
	} {
		if got := truncateOutput(tc.in, tc.max); got != tc.want {
			t.Errorf("max %d: got %q, want %q", tc.max, got, tc.want)
		}
	}
}

func TestDropOrphanedToolResults(t *testing.T) {
	msgs := func(roles string) (out []model.Message) {
		for _, r := range strings.Fields(roles) {
			out = append(out, model.Message{Role: r})
		}
		return out
	}
	for in, want := range map[string]int{
		"":                         0,
		"user assistant tool":      3,
		"tool tool user assistant": 2,
		"tool":                     0,
		"assistant tool tool user": 4,
		"tool assistant tool user": 3,
	} {
		if got := dropOrphanedToolResults(msgs(in)); len(got) != want {
			t.Errorf("%q: kept %d messages, want %d", in, len(got), want)
		}
	}
}
