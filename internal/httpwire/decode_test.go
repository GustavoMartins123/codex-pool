package httpwire

import (
	"bytes"
	"compress/gzip"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func gzipBytes(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zstdBytes(t *testing.T, plain []byte) []byte {
	t.Helper()
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	return encoder.EncodeAll(plain, nil)
}

func TestDecodeRequestBodyDecodesSupportedEncodings(t *testing.T) {
	plain := []byte(`{"model":"gpt-5.4"}`)
	for name, tc := range map[string]struct {
		encoding string
		body     []byte
	}{
		"gzip":       {"gzip", gzipBytes(t, plain)},
		"zstd":       {"zstd", zstdBytes(t, plain)},
		"mixed case": {" GZIP ", gzipBytes(t, plain)},
	} {
		t.Run(name, func(t *testing.T) {
			decoded, changed, err := DecodeRequestBody(tc.encoding, tc.body, 1<<20)
			if err != nil || !changed || !bytes.Equal(decoded, plain) {
				t.Fatalf("DecodeRequestBody = (%q, %v, %v)", decoded, changed, err)
			}
		})
	}
}

func TestDecodeRequestBodyLeavesOtherBodiesUntouched(t *testing.T) {
	body := []byte("raw")
	for _, encoding := range []string{"", "identity", "br"} {
		decoded, changed, err := DecodeRequestBody(encoding, body, 1<<20)
		if err != nil || changed || !bytes.Equal(decoded, body) {
			t.Fatalf("encoding %q: DecodeRequestBody = (%q, %v, %v)", encoding, decoded, changed, err)
		}
	}
	if decoded, changed, err := DecodeRequestBody("gzip", nil, 1<<20); err != nil || changed || decoded != nil {
		t.Fatalf("empty body: DecodeRequestBody = (%q, %v, %v)", decoded, changed, err)
	}
}

func TestDecodeRequestBodyRejectsInvalidAndOversizedBodies(t *testing.T) {
	if _, _, err := DecodeRequestBody("gzip", []byte("not gzip"), 1<<20); err == nil {
		t.Fatal("invalid gzip accepted")
	}
	big := gzipBytes(t, []byte(strings.Repeat("x", 64)))
	_, _, err := DecodeRequestBody("gzip", big, 63)
	if err == nil || !strings.Contains(err.Error(), "exceeds 63 byte limit") {
		t.Fatalf("oversized body error = %v", err)
	}
}

func TestBodyForInspectionDecodesGzip(t *testing.T) {
	plain := []byte(`{"usage":{}}`)
	compressed := gzipBytes(t, plain)

	// Detected by header or by the gzip magic bytes.
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Content-Encoding", "gzip")
	if got := BodyForInspection(r, compressed); !bytes.Equal(got, plain) {
		t.Fatalf("by header = %q", got)
	}
	if got := BodyForInspection(nil, compressed); !bytes.Equal(got, plain) {
		t.Fatalf("by magic bytes = %q", got)
	}
	// Anything it cannot decode is returned as is.
	broken := []byte{0x1f, 0x8b, 'x'}
	if got := BodyForInspection(nil, broken); !bytes.Equal(got, broken) {
		t.Fatalf("broken gzip = %q", got)
	}
	if got := BodyForInspection(r, plain); !bytes.Equal(got, plain) {
		t.Fatalf("plain body = %q", got)
	}
}
