package tokenrefresh

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestNewRequest(t *testing.T) {
	req, err := NewRequest(context.Background(), "https://auth.example/token", "application/json", "pool-agent", strings.NewReader(`{"refresh_token":"r"}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != http.MethodPost || req.URL.String() != "https://auth.example/token" {
		t.Fatalf("request = %s %s", req.Method, req.URL)
	}
	for header, want := range map[string]string{"Content-Type": "application/json", "Accept": "application/json", "User-Agent": "pool-agent"} {
		if got := req.Header.Get(header); got != want {
			t.Fatalf("%s = %q, want %q", header, got, want)
		}
	}
	if _, err := NewRequest(context.Background(), "://bad", "application/json", "pool-agent", nil); err == nil {
		t.Fatal("invalid endpoint accepted")
	}
}

func response(status, body string) *http.Response {
	return &http.Response{Status: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestFailure(t *testing.T) {
	if got := Failure(response("401 Unauthorized", " \n "), "refresh failed").Error(); got != "refresh failed: 401 Unauthorized" {
		t.Fatalf("blank body: %q", got)
	}
	got := Failure(response("400 Bad Request", "{\"error\":\"invalid_grant\"}\n"), "refresh failed").Error()
	if want := `refresh failed: 400 Bad Request: {"error":"invalid_grant"}\n`; got != want {
		t.Fatalf("body: %q, want %q", got, want)
	}
	long := Failure(response("500 Internal Server Error", strings.Repeat("x", 9*1024)), "refresh failed").Error()
	if n := strings.Count(long, "x"); n != 8*1024 {
		t.Fatalf("body bytes in error = %d, want %d", n, 8*1024)
	}
}
