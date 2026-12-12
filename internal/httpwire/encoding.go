package httpwire

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// CodexAcceptEncoding is the Accept-Encoding header value sent by official
// Codex CLI's reqwest client on HTTP requests.
const CodexAcceptEncoding = "zstd,gzip"

// DecodeResponseBody inspects resp's Content-Encoding header and wraps
// resp.Body in a streaming decoder for zstd and gzip encodings. When wrapped,
// Content-Encoding and Content-Length headers are cleared, ContentLength is set
// to -1, and Uncompressed is set to true. Closing the wrapped resp.Body closes
// both the decoder and the underlying response body.
//
// Callers must invoke DecodeResponseBody before deferring resp.Body.Close() so
// the deferred Close targets the wrapped body rather than the raw transport body.
func DecodeResponseBody(resp *http.Response) error {
	if resp == nil || resp.Body == nil {
		return nil
	}
	encodings := parseContentEncodings(resp.Header)
	if len(encodings) == 0 {
		return nil
	}
	for _, enc := range encodings {
		switch enc {
		case "zstd", "gzip", "x-gzip":
		default:
			return fmt.Errorf("unsupported Content-Encoding %q", enc)
		}
	}

	body := resp.Body
	// HTTP Content-Encoding lists encodings in the order applied, so decode in
	// reverse order (outermost encoding first).
	for i := len(encodings) - 1; i >= 0; i-- {
		switch encodings[i] {
		case "zstd":
			body = &decodedResponseBody{raw: body, init: newZstdResponseReader}
		case "gzip", "x-gzip":
			body = &decodedResponseBody{raw: body, init: newGzipResponseReader}
		}
	}

	resp.Body = body
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	return nil
}

func parseContentEncodings(h http.Header) []string {
	if len(h) == 0 {
		return nil
	}
	var encodings []string
	for _, value := range h.Values("Content-Encoding") {
		for _, part := range strings.Split(value, ",") {
			token := strings.ToLower(strings.TrimSpace(part))
			if token == "" || token == "identity" {
				continue
			}
			encodings = append(encodings, token)
		}
	}
	return encodings
}

func newZstdResponseReader(r io.Reader) (io.ReadCloser, error) {
	dec, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	return dec.IOReadCloser(), nil
}

func newGzipResponseReader(r io.Reader) (io.ReadCloser, error) {
	return gzip.NewReader(r)
}

type decodedResponseBody struct {
	raw     io.ReadCloser
	init    func(io.Reader) (io.ReadCloser, error)
	dec     io.ReadCloser
	initErr error
	closed  bool
}

func (b *decodedResponseBody) Read(p []byte) (int, error) {
	if b.closed {
		return 0, http.ErrBodyReadAfterClose
	}
	if b.initErr != nil {
		return 0, b.initErr
	}
	if b.dec == nil {
		dec, err := b.init(b.raw)
		if err != nil {
			b.initErr = err
			return 0, err
		}
		b.dec = dec
	}
	return b.dec.Read(p)
}

func (b *decodedResponseBody) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	var decErr error
	if b.dec != nil {
		decErr = b.dec.Close()
		b.dec = nil
	}
	rawErr := b.raw.Close()
	if decErr != nil && rawErr != nil {
		return errors.Join(decErr, rawErr)
	}
	if decErr != nil {
		return decErr
	}
	return rawErr
}
