package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"csfleet/orchestrator/fleet"
	"csfleet/orchestrator/internal/logbuf"
	"csfleet/orchestrator/server"
)

const (
	logTailDefault = 1000
	logTailMax     = 5000

	// CS2 prints thousands of lines while it boots. Lines are gathered and sent
	// as one event per batch rather than one event (and flush) per line.
	logFlushPeriod = 100 * time.Millisecond
	logBatchMax    = 500
)

// Both log streams speak the same SSE protocol, one connection per viewer
// (unlike /api/events, nothing is shared between viewers):
//
//	event: begin  {"source": "...", "live": true}
//	event: log    [{"stderr": false, "time": "...", "text": "..."}, ...]
//	event: end    {}
//
// source names where the lines come from: a container id for a server, the
// boot id for the orchestrator. The viewer clears its buffer when source
// matches the one it last showed (a reconnect resends the tail), and keeps the
// old lines under a divider when it doesn't (a restart).
type logBeginEvent struct {
	Source string `json:"source"`
	Live   bool   `json:"live"`
}

type logLineResponse struct {
	Stderr bool   `json:"stderr"`
	Time   string `json:"time"`
	Text   string `json:"text"`
}

// streamServerLogs serves one server's console output. While the server is
// running it sends the last ?tail= lines (default 1000) and then follows; end
// arrives when the container exits. Otherwise it sends the tail captured when
// the last container went down, then end. A viewer reopens the stream when the
// server's state changes; there is nothing to follow across a restart because
// every start is a new container.
func (s *Server) streamServerLogs(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	src, err := s.mgr.ServerLogs(name)
	if errors.Is(err, fleet.ErrNoServer) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	tail, ok := logTail(w, r)
	if !ok {
		return
	}
	flusher, ok := startSSE(w)
	if !ok {
		return
	}
	writeSSE(w, "begin", logBeginEvent{Source: src.ContainerID, Live: src.Live})
	flusher.Flush()

	// Follow blocks on docker reads, so it runs apart from the loop that owns
	// the response and flushes on a timer. The bounded channel gives
	// backpressure: a slow viewer slows its own docker read, nothing is dropped.
	ctx := r.Context()
	lines := make(chan logLineResponse, 256)
	go func() {
		defer close(lines)
		err := src.Follow(ctx, tail, func(l server.LogLine) {
			select {
			case lines <- logLineResponse{Stderr: l.Stderr, Time: l.Time, Text: l.Text}:
			case <-ctx.Done():
			}
		})
		if err != nil && ctx.Err() == nil {
			log.Printf("[api] logs %s: %v", name, err)
		}
	}()

	pumpLogs(ctx, w, flusher, lines, nil)
}

// streamOrchestratorLogs serves the orchestrator's own log: the last ?tail=
// lines it has kept, then every new line until the viewer leaves. It never
// sends end; the stream only stops when the orchestrator does. Logging can't
// wait on a viewer, so one that falls far enough behind has lines skipped and
// is told how many.
func (s *Server) streamOrchestratorLogs(w http.ResponseWriter, r *http.Request) {
	tail, ok := logTail(w, r)
	if !ok {
		return
	}
	flusher, ok := startSSE(w)
	if !ok {
		return
	}

	backlog, sub := s.logs.Subscribe()
	defer s.logs.Unsubscribe(sub)
	if len(backlog) > tail {
		backlog = backlog[len(backlog)-tail:]
	}

	writeSSE(w, "begin", logBeginEvent{Source: s.logs.BootID, Live: true})
	flusher.Flush()

	ctx := r.Context()
	lines := make(chan logLineResponse, 256)
	go func() {
		defer close(lines)
		send := func(l logbuf.Line) bool {
			select {
			case lines <- logLineResponse{Time: l.Time.Format(time.RFC3339Nano), Text: l.Text}:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for _, l := range backlog {
			if !send(l) {
				return
			}
		}
		for l := range sub.C { // closed by Unsubscribe when the handler returns
			if !send(l) {
				return
			}
		}
	}()

	pumpLogs(ctx, w, flusher, lines, sub.TakeSkipped)
}

// pumpLogs writes lines to the viewer in batches until lines is closed (then it
// sends end) or the viewer leaves. skipped, when set, reports lines the source
// dropped for this viewer; each flush notes them as one marker line.
func pumpLogs(ctx context.Context, w http.ResponseWriter, flusher http.Flusher,
	lines <-chan logLineResponse, skipped func() int64) {

	flushTick := time.NewTicker(logFlushPeriod)
	defer flushTick.Stop()
	keepalive := time.NewTicker(keepalivePeriod)
	defer keepalive.Stop()

	batch := make([]logLineResponse, 0, logBatchMax)
	send := func() {
		if skipped != nil {
			if n := skipped(); n > 0 {
				batch = append(batch, logLineResponse{
					Stderr: true,
					Time:   time.Now().Format(time.RFC3339Nano),
					Text:   fmt.Sprintf("… %d lines skipped (viewer fell behind)", n),
				})
			}
		}
		if len(batch) == 0 {
			return
		}
		writeSSE(w, "log", batch)
		flusher.Flush()
		batch = batch[:0]
		keepalive.Reset(keepalivePeriod)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case l, ok := <-lines:
			if !ok {
				send()
				fmt.Fprint(w, "event: end\ndata: {}\n\n")
				flusher.Flush()
				return
			}
			batch = append(batch, l)
			if len(batch) >= logBatchMax {
				send()
			}
		case <-flushTick.C:
			send()
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

// logTail reads ?tail=, writing a 400 and returning false when it's invalid.
func logTail(w http.ResponseWriter, r *http.Request) (int, bool) {
	v := r.URL.Query().Get("tail")
	if v == "" {
		return logTailDefault, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		writeErr(w, http.StatusBadRequest, "tail must be a positive integer")
		return 0, false
	}
	return min(n, logTailMax), true
}

// startSSE sets the event-stream headers, writing a 500 and returning false
// when the connection can't stream.
func startSSE(w http.ResponseWriter) (http.Flusher, bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return nil, false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	return flusher, true
}

// writeSSE writes one named event with a JSON payload.
func writeSSE(w io.Writer, event string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		log.Printf("[api] sse marshal %s: %v", event, err)
		return
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
}
