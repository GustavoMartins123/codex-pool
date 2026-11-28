package main

import (
	"bytes"
	"strings"
	"testing"

	"codex-pool-proxy/internal/sse"
)

func TestSSESuppressionWriterRejectsUnterminatedOversizedEvent(t *testing.T) {
	var sink bytes.Buffer
	w := &sse.InterceptWriter{
		W:       &sink,
		OnEvent: func([]byte) (bool, bool) { return false, false },
	}

	_, err := w.Write([]byte("data: " + strings.Repeat("x", sse.InterceptMaxBufferedBytes)))
	if err == nil {
		t.Fatal("expected oversized unterminated SSE event to error")
	}
	if sink.Len() != 0 {
		t.Fatalf("unexpected forwarded bytes: %d", sink.Len())
	}
}

func TestSSESuppressionWriterAllowsLargeTerminatedEvent(t *testing.T) {
	var sink bytes.Buffer
	w := &sse.InterceptWriter{
		W:       &sink,
		OnEvent: func([]byte) (bool, bool) { return false, false },
	}
	frame := []byte("data: " + strings.Repeat("x", sse.InterceptMaxBufferedBytes-32) + "\n\n")
	if _, err := w.Write(frame); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !bytes.Equal(sink.Bytes(), frame) {
		t.Fatalf("forwarded frame mismatch")
	}
}
