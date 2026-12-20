// Package logbuf keeps the orchestrator's own log in memory so the web UI can
// stream it. A Buffer is installed as the standard logger's output: every line
// still goes to the original writer (stderr, so journald or the terminal see
// what they always did), and is also kept in a fixed-size ring that viewers
// read from and subscribe to. Nothing is persisted: the ring starts empty on
// every boot, and journald keeps the long history.
package logbuf

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// stdFormat is the timestamp log.LstdFlags would print. Install turns the
// logger's own flags off and stamps lines here instead, so the output is
// unchanged and the ring gets the time as a value rather than text to parse.
const stdFormat = "2006/01/02 15:04:05"

// subscriberQueue bounds how far a viewer may fall behind before lines are
// skipped for it. Logging never waits on a viewer: a stalled browser must not
// stall every log call in the orchestrator.
const subscriberQueue = 1024

// Line is one log line.
type Line struct {
	Time time.Time
	Text string
}

// Buffer is an io.Writer for the standard logger that tees into a ring.
type Buffer struct {
	// BootID is random per process. Viewers compare it across reconnects to
	// tell "the same orchestrator, resend the tail" from "it restarted".
	BootID string

	out io.Writer

	mu      sync.Mutex
	ring    []Line
	next    int  // slot the next line goes in
	full    bool // ring has wrapped
	partial []byte
	subs    map[*Subscription]struct{}
}

// Subscription receives every line written after Subscribe. C is closed by
// Unsubscribe.
type Subscription struct {
	C       chan Line
	skipped atomic.Int64
}

// TakeSkipped returns how many lines were skipped because C was full, and
// resets the count.
func (s *Subscription) TakeSkipped() int64 { return s.skipped.Swap(0) }

// Install creates a Buffer of the given capacity in front of out and makes it
// the standard logger's output.
func Install(out io.Writer, capacity int) *Buffer {
	b := &Buffer{
		BootID: newBootID(),
		out:    out,
		ring:   make([]Line, capacity),
		subs:   make(map[*Subscription]struct{}),
	}
	log.SetFlags(0)
	log.SetOutput(b)
	return b
}

func newBootID() string {
	var id [8]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// Write stamps each complete line, writes it to out, stores it, and offers it
// to every subscriber. The standard logger always ends a call with a newline;
// a write without one is held until its newline arrives.
func (b *Buffer) Write(p []byte) (int, error) {
	now := time.Now()

	b.mu.Lock()
	defer b.mu.Unlock()

	data := append(b.partial, p...)
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		text := string(bytes.TrimRight(data[:i], "\r"))
		data = data[i+1:]

		// One write per line keeps the line intact; log serializes callers.
		b.out.Write([]byte(now.Format(stdFormat) + " " + text + "\n"))
		b.add(Line{Time: now, Text: text})
	}
	b.partial = append([]byte(nil), data...)
	return len(p), nil
}

// add stores l and fans it out. Caller holds b.mu.
func (b *Buffer) add(l Line) {
	b.ring[b.next] = l
	b.next = (b.next + 1) % len(b.ring)
	if b.next == 0 {
		b.full = true
	}
	for s := range b.subs {
		select {
		case s.C <- l:
		default:
			s.skipped.Add(1)
		}
	}
}

// Subscribe returns the buffered lines, oldest first, and a subscription that
// receives every line after them. Taken under one lock, so nothing is missed
// or repeated between the backlog and the subscription.
func (b *Buffer) Subscribe() ([]Line, *Subscription) {
	b.mu.Lock()
	defer b.mu.Unlock()

	var backlog []Line
	if b.full {
		backlog = append(backlog, b.ring[b.next:]...)
	}
	backlog = append(backlog, b.ring[:b.next]...)

	s := &Subscription{C: make(chan Line, subscriberQueue)}
	b.subs[s] = struct{}{}
	return backlog, s
}

// Unsubscribe stops delivery to s and closes s.C. Safe to call twice.
func (b *Buffer) Unsubscribe(s *Subscription) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.subs[s]; ok {
		delete(b.subs, s)
		close(s.C)
	}
}
