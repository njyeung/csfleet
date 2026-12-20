package server

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"
)

func frame(stream byte, payload string) []byte {
	hdr := make([]byte, 8)
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
	return append(hdr, payload...)
}

func TestDemuxLines(t *testing.T) {
	var in bytes.Buffer
	in.Write(frame(streamStdout, "2026-01-01T00:00:00.1Z hello\n"))
	in.Write(frame(streamStderr, "2026-01-01T00:00:00.2Z oops\r\n"))
	// A long line split by the log driver: no newline until the last frame.
	in.Write(frame(streamStdout, "2026-01-01T00:00:00.3Z part one, "))
	in.Write(frame(streamStderr, "2026-01-01T00:00:00.4Z interleaved\n"))
	in.Write(frame(streamStdout, "2026-01-01T00:00:00.5Z part two\n"))
	in.Write(frame(streamStdout, "2026-01-01T00:00:00.6Z \n"))
	in.Write(frame(streamStdout, "2026-01-01T00:00:00.7Z no newline at eof"))

	var got []LogLine
	if err := demuxLines(&in, func(l LogLine) { got = append(got, l) }); err != nil {
		t.Fatal(err)
	}
	want := []LogLine{
		{Time: "2026-01-01T00:00:00.1Z", Text: "hello"},
		{Stderr: true, Time: "2026-01-01T00:00:00.2Z", Text: "oops"},
		{Stderr: true, Time: "2026-01-01T00:00:00.4Z", Text: "interleaved"},
		{Time: "2026-01-01T00:00:00.3Z", Text: "part one, part two"},
		{Time: "2026-01-01T00:00:00.6Z", Text: ""},
		{Time: "2026-01-01T00:00:00.7Z", Text: "no newline at eof"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestDemuxLinesSystemError(t *testing.T) {
	var in bytes.Buffer
	in.Write(frame(streamSystem, "boom"))
	if err := demuxLines(&in, func(LogLine) {}); err == nil {
		t.Fatal("want error from system stream")
	}
}
