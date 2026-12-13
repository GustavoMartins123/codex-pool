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

// inspectionProxy runs the pool in front of a Codex upstream that completes
// every response. It reports the upstream request body and the conversations
// the pool pinned, which show what the pool read from the client request.
type inspectionProxy struct {
	t        *testing.T
	handler  *proxyHandler
	proxy    *httptest.Server
	received chan map[string]any
}

func newInspectionProxy(t *testing.T) *inspectionProxy {
	t.Helper()
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	received := make(chan map[string]any, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request map[string]any
		_ = json.Unmarshal(body, &request)
		received <- request
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
	}))
	t.Cleanup(upstream.Close)
	base, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	account := &Account{Type: AccountTypeCodex, ID: "codex_inspect", AccessToken: "upstream-token", codex: codexAccountState{AccountID: "acct_inspect"}, PlanType: "pro"}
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
	return &inspectionProxy{t: t, handler: handler, proxy: proxy, received: received}
}

// send posts a Responses request and returns the body the upstream received.
func (p *inspectionProxy) send(headers map[string]string, body string) map[string]any {
	p.t.Helper()
	req, err := http.NewRequest(http.MethodPost, p.proxy.URL+"/v1/responses", bytes.NewReader([]byte(body)))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("test-secret", "inspect-user"))
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	responseBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		p.t.Fatalf("status=%d body=%s", resp.StatusCode, responseBody)
	}
	select {
	case got := <-p.received:
		return got
	case <-time.After(2 * time.Second):
		p.t.Fatal("timed out waiting for the upstream request")
		return nil
	}
}

// pinned returns the conversation IDs the pool pinned to an account. The pool
// pins a conversation under its ID and under the user-scoped "user\x00ID" key;
// both map back to the conversation ID here.
func (p *inspectionProxy) pinned() map[string]bool {
	p.handler.pool.mu.RLock()
	defer p.handler.pool.mu.RUnlock()
	out := make(map[string]bool, len(p.handler.pool.convPin))
	for key := range p.handler.pool.convPin {
		if _, conversationID, scoped := strings.Cut(key, "\x00"); scoped {
			key = conversationID
		}
		out[key] = true
	}
	return out
}

const inspectionInput = `"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]`

func TestProxyRequestConversationIDSources(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		body    string
		want    string
	}{
		{
			name: "body conversation field",
			body: `{"model":"gpt-5.4","stream":true,"prompt_cache_key":"from-body",` + inspectionInput + `}`,
			want: "from-body",
		},
		{
			name: "body metadata",
			body: `{"model":"gpt-5.4","stream":true,"metadata":{"session_id":"from-metadata"},` + inspectionInput + `}`,
			want: "from-metadata",
		},
		{
			name:    "body wins over headers",
			headers: map[string]string{"Session_id": "from-header", "X-Claude-Code-Session-Id": "from-claude"},
			body:    `{"model":"gpt-5.4","stream":true,"prompt_cache_key":"from-body",` + inspectionInput + `}`,
			want:    "from-body",
		},
		{
			name:    "conversation header",
			headers: map[string]string{"Session_id": "from-header", "X-Claude-Code-Session-Id": "from-claude"},
			body:    `{"model":"gpt-5.4","stream":true,` + inspectionInput + `}`,
			want:    "from-header",
		},
		{
			name:    "Claude Code session header",
			headers: map[string]string{"X-Claude-Code-Session-Id": " from-claude "},
			body:    `{"model":"gpt-5.4","stream":true,` + inspectionInput + `}`,
			want:    "from-claude",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := newInspectionProxy(t)
			proxy.send(tc.headers, tc.body)
			pinned := proxy.pinned()
			if len(pinned) != 1 || !pinned[tc.want] {
				t.Fatalf("pinned conversations = %v, want only %q", pinned, tc.want)
			}
		})
	}
}

func TestProxyRequestWithoutConversationIDPinsNothing(t *testing.T) {
	proxy := newInspectionProxy(t)
	proxy.send(nil, `{"model":"gpt-5.4","stream":true,`+inspectionInput+`}`)
	if pinned := proxy.pinned(); len(pinned) != 0 {
		t.Fatalf("pinned conversations = %v, want none", pinned)
	}
}

func TestProxyRequestForwardsTheRequestedModel(t *testing.T) {
	proxy := newInspectionProxy(t)
	got := proxy.send(nil, `{"model":"gpt-5.4","stream":false,`+inspectionInput+`}`)
	if got["model"] != "gpt-5.4" {
		t.Fatalf("upstream model = %#v, want the client model", got["model"])
	}
	// Codex always streams upstream; a non-streaming client still gets one
	// upstream request.
	if got["stream"] != true {
		t.Fatalf("upstream stream = %#v, want true", got["stream"])
	}
}
