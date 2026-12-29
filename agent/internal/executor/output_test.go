package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBoundedOutputKeepsSmallOutputVerbatim(t *testing.T) {
	for _, in := range []string{"", "a", "12345", "1234567", "12345678", "\xff\x80\xe4"} {
		b := newBoundedOutput(8)
		for i := range len(in) {
			_, _ = b.Write([]byte{in[i]})
		}
		if got := b.String(); got != in {
			t.Errorf("wrote %q, got %q", in, got)
		}
	}
}

func TestBoundedOutputKeepsHeadAndTail(t *testing.T) {
	var in []byte
	for i := range 1000 {
		in = append(in, byte('a'+i%26))
	}
	// The way the output is split into writes must not matter.
	for _, step := range []int{1, 3, 7, 8, 9, 16, 17, 100, 1000} {
		b := newBoundedOutput(16)
		for rest := in; len(rest) > 0; {
			k := min(step, len(rest))
			if n, err := b.Write(rest[:k]); n != k || err != nil {
				t.Fatalf("Write = %d, %v; want %d, nil", n, err, k)
			}
			rest = rest[k:]
		}
		got := b.String()
		if !strings.HasPrefix(got, string(in[:8])+"\n") || !strings.HasSuffix(got, "\n"+string(in[992:])) {
			t.Errorf("step %d: head or tail wrong: %q", step, got)
		}
		if !strings.Contains(got, "1000 bytes in total") {
			t.Errorf("step %d: no original size in %q", step, got)
		}
	}
}

func TestBoundedOutputDoesNotSplitCharacters(t *testing.T) {
	for max := 8; max < 20; max++ {
		b := newBoundedOutput(max)
		_, _ = b.Write([]byte(strings.Repeat("界", 50)))
		if got := b.String(); !utf8.ValidString(got) {
			t.Errorf("max %d: invalid UTF-8: %q", max, got)
		}
	}
}

// The tail's ring can wrap inside the very character its start cuts in half, so
// the cut must be right wherever the wrap falls.
func TestBoundedOutputDoesNotSplitCharactersAcrossRingWrap(t *testing.T) {
	kept := regexp.MustCompile(`(?s)^(.*)\n\.\.\. \[output truncated: (\d+) bytes in total, first (\d+) and last (\d+) kept\] \.\.\.\n(.*)$`)
	wraps := map[int]bool{} // half - next, for the wraps close to the ring's end
	for _, char := range []string{"é", "界", "😀", "a界", "x😀y"} {
		for _, half := range []int{4, 5, 8, 9, 16} {
			for count := 2*half/len(char) + 1; count < 4*half; count++ {
				in := strings.Repeat(char, count)
				for _, step := range []int{1, 2, 3, 5, 7, 18, len(in)} {
					b := newBoundedOutput(2 * half)
					for rest := in; rest != ""; {
						k := min(step, len(rest))
						_, _ = b.Write([]byte(rest[:k]))
						rest = rest[k:]
					}
					if d := half - b.next; b.next > 0 && d <= 3 {
						wraps[d] = true
					}
					got := b.String()
					where := fmt.Sprintf("%d of %q, half %d, step %d", count, char, half, step)
					if !utf8.ValidString(got) {
						t.Fatalf("%s: invalid UTF-8: %q", where, got)
					}
					m := kept.FindStringSubmatch(got)
					if m == nil {
						t.Fatalf("%s: no marker in %q", where, got)
					}
					if m[2] != fmt.Sprint(len(in)) || m[3] != fmt.Sprint(len(m[1])) || m[4] != fmt.Sprint(len(m[5])) {
						t.Fatalf("%s: marker miscounts: %q", where, got)
					}
					// Nothing but the cut character may be missing.
					if !strings.HasPrefix(in, m[1]) || !strings.HasSuffix(in, m[5]) || half-len(m[1]) > 3 || half-len(m[5]) > 3 {
						t.Fatalf("%s: lost more than the cut character: %q", where, got)
					}
				}
			}
		}
	}
	for d := 1; d <= 3; d++ {
		if !wraps[d] {
			t.Errorf("no case wrapped %d bytes before the end of the ring", d)
		}
	}
}

func TestBoundedOutputToleratesTinyLimits(t *testing.T) {
	for limit := -1; limit < 4; limit++ {
		b := newBoundedOutput(limit)
		_, _ = b.Write([]byte("some"))
		_, _ = b.Write([]byte(" output 界"))
		if got := b.String(); !utf8.ValidString(got) || !strings.Contains(got, "15 bytes in total") {
			t.Errorf("limit %d: %q", limit, got)
		}
	}
}

func TestBoundedOutputMemoryStaysBounded(t *testing.T) {
	b := newBoundedOutput(maxStreamOutput)
	chunk := bytes.Repeat([]byte("x"), 32<<10)
	const total = 256 << 20
	for n := 0; n < total; n += len(chunk) {
		_, _ = b.Write(chunk)
	}
	// append may over-allocate, but only by a fraction.
	if held := cap(b.head) + cap(b.tail); held > 2*maxStreamOutput {
		t.Errorf("holds %d bytes after %d written", held, total)
	}
	if got := len(b.String()); got > maxStreamOutput+256 {
		t.Errorf("result is %d bytes, cap is %d", got, maxStreamOutput)
	}
}

// The frame a command result travels in has to stay under the server's read
// limit whatever the bytes are, or one odd command costs the connection.
func TestWorstCaseResultFitsServerReadLimit(t *testing.T) {
	const serverReadLimit = 32 << 20 // server/internal/node: agentReadLimit
	for name, unit := range map[string]string{"control": "\x01", "invalid UTF-8": "\xff", "html": "<"} {
		b := newBoundedOutput(maxStreamOutput)
		_, _ = b.Write(bytes.Repeat([]byte(unit), maxStreamOutput+1))
		raw, err := json.Marshal(b.String())
		if err != nil {
			t.Fatal(err)
		}
		if got := 2*len(raw) + 4096; got > serverReadLimit {
			t.Errorf("%s: two streams take %d bytes as JSON, the server accepts %d", name, got, serverReadLimit)
		}
	}
}

func TestExecuteBoundsLargeOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	const size = 20 << 20
	// The final echo and the exit code prove the command was never blocked or
	// killed on its way through output that is thrown away.
	res := NewExecutor().Execute(context.Background(), fmt.Sprintf(
		`echo first; head -c %d /dev/zero | tr '\0' x; echo last; { echo efirst; head -c %d /dev/zero | tr '\0' y; echo elast; } >&2; exit 3`,
		size, size), 60)
	if res.ExitCode != 3 {
		t.Fatalf("exit code = %d, want 3", res.ExitCode)
	}
	for _, s := range []struct{ name, out, first, last string }{
		{"stdout", res.Stdout, "first\n", "last\n"},
		{"stderr", res.Stderr, "efirst\n", "elast\n"},
	} {
		total := size + len(s.first) + len(s.last)
		if len(s.out) > maxStreamOutput+256 {
			t.Errorf("%s is %d bytes", s.name, len(s.out))
		}
		if !strings.HasPrefix(s.out, s.first) || !strings.HasSuffix(s.out, s.last) {
			t.Errorf("%s lost its head or tail", s.name)
		}
		if !strings.Contains(s.out, fmt.Sprintf("%d bytes in total", total)) {
			t.Errorf("%s does not state its original size", s.name)
		}
	}
}

func TestExecuteLeavesNormalOutputAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	res := NewExecutor().Execute(context.Background(), `printf out; printf err >&2`, 10)
	if res.ExitCode != 0 || res.Stdout != "out" || res.Stderr != "err" {
		t.Errorf("got %+v", res)
	}
}
