package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// Docker's stream ids in the multiplexed log header (non-TTY containers).
const (
	streamStdout = 1
	streamStderr = 2
	streamSystem = 3 // daemon-side error, sent in place of output
)

// maxFrame guards against a corrupt header asking for an absurd allocation. The
// log drivers split long lines at 16 KiB, so real frames stay far below this.
const maxFrame = 1 << 20

// LogLine is one line of a container's console output.
type LogLine struct {
	Stderr bool
	Time   string // RFC3339Nano, as Docker stamps it
	Text   string
}

// Logs reads the container's output, calling emit once per line in order. With
// follow it blocks until the container exits (returns nil) or ctx is cancelled
// (returns ctx's error); without it, it returns after the last tail line.
// tail <= 0 reads the whole log.
func (inst *Instance) Logs(ctx context.Context, cli *client.Client, tail int, follow bool, emit func(LogLine)) error {
	tailArg := "all"
	if tail > 0 {
		tailArg = strconv.Itoa(tail)
	}
	rc, err := cli.ContainerLogs(ctx, inst.ContainerID, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     follow,
		Timestamps: true,
		Tail:       tailArg,
	})
	if err != nil {
		return err
	}
	defer rc.Close()

	if err := demuxLines(rc, emit); err != nil && ctx.Err() == nil {
		return err
	}
	return ctx.Err()
}

// demuxLines splits Docker's multiplexed log stream into lines. Every frame is
// an 8-byte header (stream id, three zero bytes, big-endian payload length)
// followed by the payload, which with Timestamps starts with "<RFC3339Nano> ".
// A frame normally holds one whole line; a line longer than the log driver's
// limit arrives split across frames with no trailing newline, so each stream
// buffers its partial line until the newline comes. Returns nil at EOF.
func demuxLines(r io.Reader, emit func(LogLine)) error {
	br := bufio.NewReaderSize(r, 32<<10)
	var hdr [8]byte
	var partial [3]strings.Builder // indexed by stream id
	var partialTime [3]string

	flush := func(id byte) {
		if partial[id].Len() == 0 {
			return
		}
		emit(LogLine{Stderr: id == streamStderr, Time: partialTime[id], Text: partial[id].String()})
		partial[id].Reset()
	}

	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			flush(streamStdout)
			flush(streamStderr)
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		id := hdr[0]
		size := binary.BigEndian.Uint32(hdr[4:])
		if size > maxFrame {
			return fmt.Errorf("log frame of %d bytes exceeds limit", size)
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(br, payload); err != nil {
			return err
		}

		switch id {
		case streamStdout, streamStderr:
		case streamSystem:
			return fmt.Errorf("docker: %s", bytes.TrimSpace(payload))
		default:
			continue // unknown stream: skip rather than misattribute
		}

		ts, text, ok := bytes.Cut(payload, []byte{' '})
		if !ok { // no timestamp prefix: treat the whole frame as text
			ts, text = nil, payload
		}
		if partial[id].Len() == 0 {
			partialTime[id] = string(ts)
		}

		for {
			i := bytes.IndexByte(text, '\n')
			if i < 0 {
				partial[id].Write(text)
				break
			}
			partial[id].Write(bytes.TrimRight(text[:i], "\r"))
			emit(LogLine{Stderr: id == streamStderr, Time: partialTime[id], Text: partial[id].String()})
			partial[id].Reset()
			partialTime[id] = string(ts)
			text = text[i+1:]
		}
	}
}
