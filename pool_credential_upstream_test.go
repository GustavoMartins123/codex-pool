package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"codex-pool-proxy/internal/recenterrors"
)

func TestProxyHeaderCleanupDropsPoolCredentials(t *testing.T) {
	h := http.Header{}
	h.Set("Cookie", "pool_session=secret-session")
	h.Set("X-Pool-Token", "pool-token")
	h.Set("Content-Type", "application/json")
	removeConflictingProxyHeaders(h)
	if h.Get("Cookie") != "" || h.Get("X-Pool-Token") != "" {
		t.Fatalf("pool credentials survived the cleanup: %v", h)
	}
	if h.Get("Content-Type") != "application/json" {
		t.Fatal("the cleanup dropped an ordinary header")
	}
}

func TestRemovePoolQueryCredential(t *testing.T) {
	for raw, want := range map[string]string{
		"https://up.example/v1beta/models?key=AIzaSy-pool-u.1.sig&alt=sse": "alt=sse",
		"https://up.example/v1beta/models?key=AIzaSyRealProviderKey":       "key=AIzaSyRealProviderKey",
		"https://up.example/v1beta/models?alt=sse":                         "alt=sse",
		"https://up.example/v1beta/models":                                 "",
	} {
		u, _ := url.Parse(raw)
		removePoolQueryCredential(u)
		if u.RawQuery != want {
			t.Errorf("%s -> query %q, want %q", raw, u.RawQuery, want)
		}
	}
}

func TestProxiedRequestCarriesNoPoolCredentials(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	goBase, _ := url.Parse("https://opencode.ai/zen/go/v1")
	claudeBase, _ := url.Parse("https://api.anthropic.com")
	codexBase, _ := url.Parse("https://chatgpt.com/backend-api/codex")
	acc := &Account{Type: AccountTypeOpencodeGo, ID: "go", AccessToken: "sk-go-upstream", PlanType: "opencode_go"}

	var upstream *http.Request
	h := &proxyHandler{
		cfg:     &config{maxAttempts: 1, maxInMemoryBodyBytes: 4096},
		pool:    newPoolState([]*Account{acc}, false),
		metrics: newMetrics(),
		recent:  recenterrors.New(5),
		registry: NewProviderRegistry(
			NewCodexProvider(codexBase, codexBase, nil),
			NewClaudeProvider(claudeBase),
			NewGeminiProvider(claudeBase, claudeBase),
			NewOpencodeGoProvider(goBase),
		),
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			upstream = req
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"chatcmpl-1","object":"chat.completion","model":"longcat-2.0","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`)),
			}, nil
		}),
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?key=AIzaSy-pool-go-user.1.sig&trace=1", bytes.NewReader([]byte(`{"model":"opencode-go/longcat-2.0","messages":[{"role":"user","content":"hi"}]}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", generateClaudePoolToken("test-secret", "go-user"))
	req.Header.Set("X-Pool-Token", "pool-token-carrier")
	req.AddCookie(&http.Cookie{Name: "pool_session", Value: "secret-session"})
	rr := httptest.NewRecorder()
	testPoolProxyRequest(t, h, rr, req, "req-strip")

	if rr.Code != http.StatusOK || upstream == nil {
		t.Fatalf("status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if upstream.Header.Get("Cookie") != "" || upstream.Header.Get("X-Pool-Token") != "" {
		t.Fatalf("pool credentials reached the upstream: %v", upstream.Header)
	}
	if upstream.URL.Query().Has("key") || upstream.URL.Query().Get("trace") != "1" {
		t.Fatalf("upstream query = %q", upstream.URL.RawQuery)
	}
}
