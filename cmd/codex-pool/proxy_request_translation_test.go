package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/recenterrors"
)

type upstreamCall struct {
	path string
	body map[string]any
}

// TestProxyRequestTranslatesClientFormats pins which upstream protocol the
// proxy speaks for each client protocol and provider: the upstream path and
// the shape of the body it receives.
func TestProxyRequestTranslatesClientFormats(t *testing.T) {
	for _, tc := range []struct {
		name        string
		path        string
		body        string
		claude      bool
		wantSuffix  string
		wantBodyKey string
	}{
		{"Responses to Codex", "/v1/responses", `{"model":"gpt-5.4","stream":true,"input":"hi"}`, false, "/responses", "input"},
		{"Chat Completions to Codex", "/v1/chat/completions", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}]}`, false, "/responses", "input"},
		{"legacy Completions to Codex", "/v1/completions", `{"model":"gpt-5.4","prompt":"hi"}`, false, "/responses", "input"},
		{"Messages to Codex", "/v1/messages", `{"model":"gpt-5.4","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, false, "/responses", "input"},
		{"image generation to Codex", "/v1/images/generations", `{"model":"gpt-image-2","prompt":"a cat"}`, false, "/responses", "tools"},
		{"Responses to Claude", "/v1/responses", `{"model":"claude-sonnet-4-5","input":"hi"}`, true, "/v1/messages", "messages"},
		{"Chat Completions to Claude", "/v1/chat/completions", `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`, true, "/v1/messages", "max_tokens"},
		{"Messages to Claude", "/v1/messages", `{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, true, "/v1/messages", "messages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := sendThroughTranslation(t, tc.path, tc.body, tc.claude)
			if !strings.HasSuffix(call.path, tc.wantSuffix) {
				t.Fatalf("upstream path = %q, want suffix %q", call.path, tc.wantSuffix)
			}
			if _, ok := call.body[tc.wantBodyKey]; !ok {
				t.Fatalf("upstream body has no %q: %v", tc.wantBodyKey, call.body)
			}
		})
	}
}

// sendThroughTranslation sends one client request through the pool with a
// single Codex or Claude account and returns the first upstream request.
func sendThroughTranslation(t *testing.T, path, body string, claude bool) upstreamCall {
	t.Helper()
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	calls := make(chan upstreamCall, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		calls <- upstreamCall{path: r.URL.Path, body: decoded}
		// The answer does not matter: the test only reads the request.
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"test upstream"}}`)
	}))
	t.Cleanup(upstream.Close)
	base, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	account := &Account{Type: AccountTypeCodex, ID: "codex_translate", AccessToken: "upstream-token", codex: codexAccountState{AccountID: "acct_translate"}, PlanType: "pro"}
	if claude {
		account = &Account{Type: AccountTypeClaude, ID: "claude_translate", AccessToken: "sk-ant-api03-upstream", PlanType: "max"}
	}
	handler := &proxyHandler{
		cfg: &config{
			requestTimeout:       5 * time.Second,
			streamTimeout:        5 * time.Second,
			maxInMemoryBodyBytes: 1024 * 1024,
			maxAttempts:          1,
		},
		transport: http.DefaultTransport,
		pool:      newPoolState([]*Account{account}, false),
		registry:  NewProviderRegistry(NewCodexProvider(base, base, base), NewClaudeProvider(base), NewGeminiProvider(base, base)),
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}
	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, handler))
	t.Cleanup(proxy.Close)

	req, err := http.NewRequest(http.MethodPost, proxy.URL+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("test-secret", "translate-user"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	responseBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	select {
	case call := <-calls:
		return call
	case <-time.After(2 * time.Second):
		t.Fatalf("no upstream request; client status=%d body=%s", resp.StatusCode, responseBody)
		return upstreamCall{}
	}
}
