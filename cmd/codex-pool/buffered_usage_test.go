package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A client that asks for a plain JSON answer still gets a streamed Codex
// upstream; the proxy buffers the events into one response. The usage from
// that buffered stream must reach the durable store under the account.
func TestBufferedResponseRecordsAccountUsage(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "buffered-usage-secret")
	for _, tc := range []struct {
		path, body string
	}{
		{"/v1/chat/completions", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/responses", `{"model":"gpt-5.4","input":"hi"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			store := testUsageStore(t)
			response := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"buffered_response\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}],\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}}\n\n"
			h := preflightHandler(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
			}))
			h.store = store
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("buffered-usage-secret", "buffered-user"))
			rr := httptest.NewRecorder()
			testPoolProxyRequest(t, h, rr, req, "buffered-usage")
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if _, active, err := store.accountingGaps(); err != nil || active != nil {
				t.Fatalf("buffered usage opened an accounting gap: %+v (err=%v)", active, err)
			}
			usage, err := store.loadAccountUsage("codex")
			if err != nil {
				t.Fatal(err)
			}
			if usage.RequestCount != 1 || usage.TotalInputTokens != 7 || usage.TotalOutputTokens != 3 {
				t.Fatalf("buffered upstream usage not stored for the account: %+v", usage)
			}
		})
	}
}
