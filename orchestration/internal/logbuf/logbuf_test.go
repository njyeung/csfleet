package logbuf

import (
	"bytes"
	"regexp"
	"testing"
)

func newTestBuffer(capacity int) (*Buffer, *bytes.Buffer) {
	var out bytes.Buffer
	b := &Buffer{out: &out, ring: make([]Line, capacity), subs: map[*Subscription]struct{}{}}
	return b, &out
}

func texts(lines []Line) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Text
	}
	return out
}

func TestWriteTeesAndSplits(t *testing.T) {
	b, out := newTestBuffer(10)
	b.Write([]byte("one\ntwo\r\nthr"))
	b.Write([]byte("ee\n"))

	backlog, _ := b.Subscribe()
	if got := texts(backlog); len(got) != 3 || got[0] != "one" || got[1] != "two" || got[2] != "three" {
		t.Fatalf("backlog = %q", got)
	}
	stamped := regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d one\n.* two\n.* three\n$`)
	if !stamped.Match(out.Bytes()) {
		t.Fatalf("out = %q", out.String())
	}
}

func TestRingWrapsOldestFirst(t *testing.T) {
	b, _ := newTestBuffer(3)
	for _, s := range []string{"a", "b", "c", "d", "e"} {
		b.Write([]byte(s + "\n"))
	}
	backlog, _ := b.Subscribe()
	if got := texts(backlog); len(got) != 3 || got[0] != "c" || got[2] != "e" {
		t.Fatalf("backlog = %q", got)
	}
}

func TestSubscriberSkipsInsteadOfBlocking(t *testing.T) {
	b, _ := newTestBuffer(10)
	_, s := b.Subscribe()
	for range subscriberQueue + 5 {
		b.Write([]byte("x\n")) // must not block with nobody reading
	}
	if n := s.TakeSkipped(); n != 5 {
		t.Fatalf("skipped = %d, want 5", n)
	}
	if n := s.TakeSkipped(); n != 0 {
		t.Fatalf("skipped after take = %d, want 0", n)
	}
	b.Unsubscribe(s)
	b.Unsubscribe(s) // idempotent
	b.Write([]byte("after\n"))
}
