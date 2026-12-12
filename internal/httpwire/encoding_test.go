package httpwire

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type trackingReadCloser struct {
	io.Reader
	closes   int
	closeErr error
}

func (r *trackingReadCloser) Close() error {
	r.closes++
	return r.closeErr
}

func TestDecodeResponseBodyDecodesZstdAndGzip(t *testing.T) {
	plain := []byte(`{"status":"ok","items":["alpha","beta","gamma"]}`)

	cases := map[string]struct {
		encoding string
		payload  []byte
	}{
		"zstd":          {"zstd", zstdBytes(t, plain)},
		"zstd trimmed":  {" ZSTD ", zstdBytes(t, plain)},
		"gzip":          {"gzip", gzipBytes(t, plain)},
		"gzip trimmed":  {" GZip ", gzipBytes(t, plain)},
		"x-gzip":        {"x-gzip", gzipBytes(t, plain)},
		"identity+zstd": {"identity, zstd", zstdBytes(t, plain)},
		"stacked":       {"gzip, zstd", zstdBytes(t, gzipBytes(t, plain))},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			raw := &trackingReadCloser{Reader: bytes.NewReader(tc.payload)}
			resp := &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(tc.payload)),
				Header: http.Header{
					"Content-Encoding": {tc.encoding},
					"Content-Length":   {strconv.Itoa(len(tc.payload))},
					"Content-Type":     {"application/json"},
				},
				Body: raw,
			}

			if err := DecodeResponseBody(resp); err != nil {
				t.Fatalf("DecodeResponseBody: %v", err)
			}
			if got := resp.Header.Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q, want cleared", got)
			}
			if got := resp.Header.Get("Content-Length"); got != "" {
				t.Fatalf("Content-Length header = %q, want cleared", got)
			}
			if resp.ContentLength != -1 {
				t.Fatalf("ContentLength = %d, want -1", resp.ContentLength)
			}
			if !resp.Uncompressed {
				t.Fatal("Uncompressed = false, want true")
			}

			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if !bytes.Equal(got, plain) {
				t.Fatalf("decoded = %q, want %q", got, plain)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if raw.closes != 1 {
				t.Fatalf("raw Close count = %d, want 1", raw.closes)
			}
			// Idempotent close and error on read after close.
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
			if raw.closes != 1 {
				t.Fatalf("raw Close count after second Close = %d, want 1", raw.closes)
			}
			var buf [1]byte
			if _, err := resp.Body.Read(buf[:]); !errors.Is(err, http.ErrBodyReadAfterClose) {
				t.Fatalf("Read after Close err = %v, want %v", err, http.ErrBodyReadAfterClose)
			}
		})
	}
}

func TestDecodeResponseBodyNoOpsForIdentityAndEmpty(t *testing.T) {
	if err := DecodeResponseBody(nil); err != nil {
		t.Fatalf("nil resp: %v", err)
	}
	if err := DecodeResponseBody(&http.Response{}); err != nil {
		t.Fatalf("nil body: %v", err)
	}

	plain := []byte(`{"ok":true}`)
	for _, enc := range []string{"", "identity", " IDENTITY "} {
		raw := &trackingReadCloser{Reader: bytes.NewReader(plain)}
		header := http.Header{"Content-Length": {strconv.Itoa(len(plain))}}
		if enc != "" {
			header.Set("Content-Encoding", enc)
		}
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(plain)),
			Header:        header,
			Body:          raw,
		}
		if err := DecodeResponseBody(resp); err != nil {
			t.Fatalf("encoding %q: %v", enc, err)
		}
		if resp.Body != raw {
			t.Fatalf("encoding %q wrapped body unexpectedly", enc)
		}
		if resp.ContentLength != int64(len(plain)) || resp.Uncompressed {
			t.Fatalf("encoding %q mutated response metadata: len=%d uncompressed=%v", enc, resp.ContentLength, resp.Uncompressed)
		}
	}
}

func TestDecodeResponseBodyHandlesEmptyCorruptAndUnsupported(t *testing.T) {
	// Empty compressed bodies return clean EOF and close raw body cleanly.
	for _, enc := range []string{"zstd", "gzip"} {
		t.Run("empty/"+enc, func(t *testing.T) {
			raw := &trackingReadCloser{Reader: bytes.NewReader(nil)}
			resp := &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Encoding": {enc}},
				Body:       raw,
			}
			if err := DecodeResponseBody(resp); err != nil {
				t.Fatalf("DecodeResponseBody: %v", err)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("ReadAll on empty %s: %v", enc, err)
			}
			if len(got) != 0 {
				t.Fatalf("got %q, want empty", got)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if raw.closes != 1 {
				t.Fatalf("raw closes = %d, want 1", raw.closes)
			}
		})

		t.Run("close-without-read/"+enc, func(t *testing.T) {
			raw := &trackingReadCloser{Reader: strings.NewReader("not-even-read")}
			resp := &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Encoding": {enc}},
				Body:       raw,
			}
			if err := DecodeResponseBody(resp); err != nil {
				t.Fatalf("DecodeResponseBody: %v", err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("Close without Read: %v", err)
			}
			if raw.closes != 1 {
				t.Fatalf("raw closes = %d, want 1", raw.closes)
			}
		})

		t.Run("corrupt/"+enc, func(t *testing.T) {
			raw := &trackingReadCloser{Reader: strings.NewReader("corrupt-payload")}
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Encoding": {enc}},
				Body:       raw,
			}
			if err := DecodeResponseBody(resp); err != nil {
				t.Fatalf("DecodeResponseBody: %v", err)
			}
			if _, err := io.ReadAll(resp.Body); err == nil {
				t.Fatalf("expected error decoding corrupt %s payload", enc)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if raw.closes != 1 {
				t.Fatalf("raw closes = %d, want 1", raw.closes)
			}
		})
	}

	// Unsupported encoding errors without mutating resp.
	raw := &trackingReadCloser{Reader: strings.NewReader("br-bytes")}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Encoding": {"br"}},
		Body:       raw,
	}
	if err := DecodeResponseBody(resp); err == nil || !strings.Contains(err.Error(), "br") {
		t.Fatalf("unsupported encoding err = %v", err)
	}
	if resp.Body != raw || resp.Header.Get("Content-Encoding") != "br" {
		t.Fatal("unsupported encoding mutated response")
	}

	// Underlying Close error is propagated.
	closeErr := errors.New("close boom")
	raw = &trackingReadCloser{Reader: bytes.NewReader(zstdBytes(t, []byte("hello"))), closeErr: closeErr}
	resp = &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Encoding": {"zstd"}},
		Body:       raw,
	}
	if err := DecodeResponseBody(resp); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("Close err = %v, want %v", err, closeErr)
	}
}

func TestDecodeResponseBodyOverHTTPTransportWithCodexAcceptEncoding(t *testing.T) {
	if CodexAcceptEncoding != "zstd,gzip" {
		t.Fatalf("CodexAcceptEncoding = %q, want zstd,gzip", CodexAcceptEncoding)
	}
	wantBody := `{"message":"decoded over real net/http transport"}`

	for _, encoding := range []string{"zstd", "gzip", ""} {
		t.Run("server-"+encoding, func(t *testing.T) {
			var gotAcceptEncoding string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAcceptEncoding = r.Header.Get("Accept-Encoding")
				w.Header().Set("Content-Type", "application/json")
				switch encoding {
				case "zstd":
					w.Header().Set("Content-Encoding", "zstd")
					_, _ = w.Write(zstdBytes(t, []byte(wantBody)))
				case "gzip":
					w.Header().Set("Content-Encoding", "gzip")
					_, _ = w.Write(gzipBytes(t, []byte(wantBody)))
				default:
					_, _ = io.WriteString(w, wantBody)
				}
			}))
			defer srv.Close()

			req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", CodexAcceptEncoding)

			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if err := DecodeResponseBody(resp); err != nil {
				_ = resp.Body.Close()
				t.Fatalf("DecodeResponseBody: %v", err)
			}
			defer resp.Body.Close()

			if gotAcceptEncoding != "zstd,gzip" {
				t.Fatalf("Accept-Encoding = %q, want zstd,gzip", gotAcceptEncoding)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != wantBody {
				t.Fatalf("body = %q, want %q", body, wantBody)
			}
		})
	}
}
