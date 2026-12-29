package executor

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// maxStreamOutput is how much of each of stdout and stderr is kept: the first
// half of it and the last half.
//
// The result travels as one JSON frame, and JSON can write a single byte as
// six (\u001b), so the worst case on the wire is 2 streams * 6 * 2 MiB =
// 24 MiB. The server drops the connection on a frame over 32 MiB; raising this
// needs that limit raised first.
const maxStreamOutput = 2 << 20

// boundedOutput is an io.Writer that keeps the first and last max/2 bytes
// written to it and counts the rest. It never fails or blocks, so the command
// writing to it always runs to its end, however much it prints.
//
// It is not safe for concurrent use: os/exec copies each stream from a single
// goroutine, and Wait returns only after that goroutine has finished.
type boundedOutput struct {
	half  int
	head  []byte
	tail  []byte // ring buffer once len(tail) == half
	next  int    // where the ring's oldest byte is
	total int64
}

func newBoundedOutput(max int) *boundedOutput {
	return &boundedOutput{half: max / 2}
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	b.total += int64(n)

	if room := b.half - len(b.head); room > 0 {
		k := min(room, len(p))
		b.head = append(b.head, p[:k]...)
		p = p[k:]
	}
	// Only the last half bytes can survive.
	if len(p) > b.half {
		p = p[len(p)-b.half:]
	}
	if room := b.half - len(b.tail); room > 0 {
		k := min(room, len(p))
		b.tail = append(b.tail, p[:k]...)
		p = p[k:]
	}
	for len(p) > 0 {
		k := copy(b.tail[b.next:], p)
		b.next = (b.next + k) % b.half
		p = p[k:]
	}
	return n, nil
}

// String returns everything written if it fit, otherwise the head and tail
// around a marker saying how much there was.
func (b *boundedOutput) String() string {
	kept := int64(len(b.head) + len(b.tail))
	older, newer := b.tail[b.next:], b.tail[:b.next]

	var sb strings.Builder
	if b.total == kept {
		sb.Grow(int(kept))
		sb.Write(b.head)
		sb.Write(older)
		sb.Write(newer)
		return sb.String()
	}

	// Don't leave half a character on either side of the cut.
	head := trimPartialRuneEnd(b.head)
	older = trimPartialRuneStart(older)
	marker := fmt.Sprintf("\n... [output truncated: %d bytes in total, first %d and last %d kept] ...\n",
		b.total, len(head), len(older)+len(newer))
	sb.Grow(len(head) + len(marker) + len(older) + len(newer))
	sb.Write(head)
	sb.WriteString(marker)
	sb.Write(older)
	sb.Write(newer)
	return sb.String()
}

// trimPartialRuneEnd drops a UTF-8 sequence cut short at the end of p. Bytes
// that were never valid UTF-8 are left alone.
func trimPartialRuneEnd(p []byte) []byte {
	for i := 1; i < utf8.UTFMax && i <= len(p); i++ {
		if c := p[len(p)-i]; utf8.RuneStart(c) {
			if c >= utf8.RuneSelf && !utf8.FullRune(p[len(p)-i:]) {
				return p[:len(p)-i]
			}
			break
		}
	}
	return p
}

// trimPartialRuneStart drops the continuation bytes p starts with when they
// are the end of a character whose beginning was cut off.
func trimPartialRuneStart(p []byte) []byte {
	for i := 0; i < utf8.UTFMax && i < len(p); i++ {
		if utf8.RuneStart(p[i]) {
			return p[i:]
		}
	}
	return p
}
