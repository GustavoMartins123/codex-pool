package httpwire

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestLimitedWriterKeepsOnlyTheFirstBytes(t *testing.T) {
	var sample bytes.Buffer
	body := io.TeeReader(strings.NewReader("abcdefghij"), &LimitedWriter{W: &sample, N: 4})
	all, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if string(all) != "abcdefghij" {
		t.Fatalf("tee changed the body: %q", all)
	}
	if sample.String() != "abcd" {
		t.Fatalf("sample = %q, want %q", sample.String(), "abcd")
	}
}

func TestLimitedWriterDiscardsPastTheLimitWithoutError(t *testing.T) {
	var sample bytes.Buffer
	lw := &LimitedWriter{W: &sample, N: 2}
	if n, err := lw.Write([]byte("hello")); n != 2 || err != nil {
		t.Fatalf("Write = (%d, %v), want (2, nil)", n, err)
	}
	if n, err := lw.Write([]byte("more")); n != 4 || err != nil {
		t.Fatalf("Write after limit = (%d, %v), want (4, nil)", n, err)
	}
	if sample.String() != "he" {
		t.Fatalf("sample = %q, want %q", sample.String(), "he")
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestLimitedWriterReturnsTheSinkError(t *testing.T) {
	want := errors.New("sink failed")
	lw := &LimitedWriter{W: failingWriter{err: want}, N: 8}
	if _, err := lw.Write([]byte("abc")); !errors.Is(err, want) {
		t.Fatalf("Write error = %v, want %v", err, want)
	}
}
