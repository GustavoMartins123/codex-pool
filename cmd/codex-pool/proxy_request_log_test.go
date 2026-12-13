package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"codex-pool-proxy/internal/httpapi"
	"codex-pool-proxy/internal/modelalias"
	"codex-pool-proxy/internal/requestlog"
)

func newProxyLogFixture(t *testing.T) *codexProxyFixture {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","output":[]}`)
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	base, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	account := &Account{
		ID: "codex-logs", Type: AccountTypeCodex,
		AccessToken: "access", RefreshToken: "refresh",
		codex: codexAccountState{AccountID: "upstream"}, PlanType: "pro",
	}
	fx := newCodexProxyFixture(t, base, []*Account{account})
	fx.handler.cfg.maxAttempts = 1
	fx.handler.aliases = modelalias.New(nil)
	return fx
}

func newProxyLogRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, target,
		strings.NewReader(`{"model":"gpt-5.5","stream":false,"input":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("test-secret", "test-user"))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// recordsWithMessage returns the log lines whose message is msg.
func recordsWithMessage(out, msg string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, `msg="`+msg+`"`) {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestProxyRequestRecordsCarryTheResponseRequestID(t *testing.T) {
	fx := newProxyLogFixture(t)
	readLog := captureLog(t)

	resp, err := http.DefaultClient.Do(newProxyLogRequest(t, fx.server.URL+"/v1/responses"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	requestID := resp.Header.Get(httpapi.RequestIDHeader)
	if requestID == "" {
		t.Fatalf("response has no %s header", httpapi.RequestIDHeader)
	}

	out := readLog()
	for _, msg := range []string{"outgoing headers", "upstream request", "upstream response"} {
		lines := recordsWithMessage(out, msg)
		if len(lines) != 1 {
			t.Fatalf("records %q = %d, want 1:\n%s", msg, len(lines), out)
		}
		line := lines[0]
		if !strings.Contains(line, "level=INFO") || !strings.Contains(line, "request_id="+requestID) {
			t.Errorf("record %q lacks the level or the response request ID %s:\n%s", msg, requestID, line)
		}
		if n := strings.Count(line, "request_id="); n != 1 {
			t.Errorf("record %q carries %d request IDs, want 1:\n%s", msg, n, line)
		}
	}
	if line := recordsWithMessage(out, "upstream request")[0]; !strings.Contains(line, "account=codex-logs") {
		t.Errorf("upstream request record lacks the account:\n%s", line)
	}
	if strings.Contains(out, "["+requestID+"]") {
		t.Errorf("log still has a bracketed request ID prefix:\n%s", out)
	}
}

func TestProxyRequestRecordsNameADerivedRequestID(t *testing.T) {
	fx := newProxyLogFixture(t)
	readLog := captureLog(t)

	// A bridge or shadow request keeps the context of the request it came
	// from but is served under an ID of its own.
	req := newProxyLogRequest(t, "http://pool.test/v1/responses")
	req.RemoteAddr = "127.0.0.1:40000"
	req = req.WithContext(requestlog.WithRequestID(req.Context(), "parent-1"))
	testPoolProxyRequest(t, fx.handler, httptest.NewRecorder(), req, "parent-1-bridge")

	lines := recordsWithMessage(readLog(), "upstream request")
	if len(lines) != 1 {
		t.Fatalf("upstream request records = %d, want 1", len(lines))
	}
	if !strings.Contains(lines[0], "request_id=parent-1-bridge") || strings.Count(lines[0], "request_id=") != 1 {
		t.Fatalf("record does not name the derived request ID:\n%s", lines[0])
	}
}

func TestWithRequestLogIDNamesTheServedRequest(t *testing.T) {
	bare := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	if got := requestlog.RequestID(withRequestLogID(bare, "req-1").Context()); got != "req-1" {
		t.Fatalf("request ID without one in the context = %q, want req-1", got)
	}

	tagged := bare.WithContext(requestlog.WithRequestID(context.Background(), "req-1"))
	if got := withRequestLogID(tagged, "req-1"); got != tagged {
		t.Fatal("a request whose context already names it must be kept as is")
	}

	derived := withRequestLogID(tagged, "req-1-traffic-shadow")
	if got := requestlog.RequestID(derived.Context()); got != "req-1-traffic-shadow" {
		t.Fatalf("derived request ID = %q, want req-1-traffic-shadow", got)
	}
	if got := requestlog.RequestID(tagged.Context()); got != "req-1" {
		t.Fatalf("the original request's ID changed to %q", got)
	}
}
