package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The Codex backend streams without a Content-Type. Clients must still see
// an event stream, and buffered answers must stay JSON.
func TestUnlabeledUpstreamStreamReachesClientsAsEventStream(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "event-stream-secret")
	stream := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"unlabeled\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}],\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}}\n\n"
	for _, tc := range []struct {
		name, path, body, accept, want string
	}{
		{"native stream", "/v1/responses", `{"model":"gpt-5.4","input":"hi","stream":true}`, "text/event-stream", "text/event-stream"},
		{"translated stream", "/v1/chat/completions", `{"model":"gpt-5.4","stream":true,"messages":[{"role":"user","content":"hi"}]}`, "text/event-stream", "text/event-stream"},
		{"buffered answer", "/v1/chat/completions", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}]}`, "application/json", "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := preflightHandler(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(stream))}, nil
			}))
			h.store = testUsageStore(t)
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", tc.accept)
			req.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("event-stream-secret", "event-stream-user"))
			rr := httptest.NewRecorder()
			testPoolProxyRequest(t, h, rr, req, "event-stream-content-type")
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := rr.Header().Get("Content-Type"); !strings.HasPrefix(got, tc.want) {
				t.Fatalf("Content-Type = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLabelEventStreamKeepsAnExplicitType(t *testing.T) {
	header := http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}}
	labelEventStream(header)
	if got := header.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	empty := http.Header{}
	labelEventStream(empty)
	if got := empty.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q", got)
	}
}
