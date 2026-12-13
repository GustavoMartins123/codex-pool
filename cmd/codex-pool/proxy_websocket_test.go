package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/recenterrors"
	"github.com/coder/websocket"
)

const testWebSocketGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func TestIsWebSocketUpgradeRequest(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "http://localhost/ws", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Connection", "keep-alive, Upgrade")
	req.Header.Set("Upgrade", "websocket")
	if !httpwire.IsWebSocketUpgradeRequest(req) {
		t.Fatalf("expected websocket upgrade request")
	}

	req.Header.Set("Upgrade", "h2c")
	if httpwire.IsWebSocketUpgradeRequest(req) {
		t.Fatalf("unexpected websocket upgrade detection for non-websocket upgrade")
	}
}

func TestRealtimeCallAndSidebandUseSamePooledAccount(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	callAccount := make(chan string, 1)
	sidebandAccount := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/realtime/calls":
			if beta := r.Header.Get("OpenAI-Beta"); beta != "" {
				t.Errorf("Realtime call forwarded legacy OpenAI-Beta header %q", beta)
			}
			callAccount <- r.Header.Get("ChatGPT-Account-ID")
			w.Header().Set("Location", "/v1/realtime/calls/rtc_pool_test")
			w.Header().Set("Content-Type", "application/sdp")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("v=0\r\n"))
		case httpwire.IsWebSocketUpgradeRequest(r) && r.URL.Path == "/v1/realtime" && r.URL.Query().Get("call_id") == "rtc_pool_test":
			sidebandAccount <- r.Header.Get("ChatGPT-Account-ID")
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"session.updated"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	codex := NewCodexProviderWithRealtime(baseURL, baseURL, baseURL, baseURL)
	registry := NewProviderRegistry(codex, NewClaudeProvider(baseURL), NewGeminiProvider(baseURL, baseURL))
	accounts := []*Account{
		{Type: AccountTypeCodex, ID: "first", AccessToken: "first-token", codex: codexAccountState{AccountID: "acct_first"}, PlanType: "pro"},
		{Type: AccountTypeCodex, ID: "second", AccessToken: "second-token", codex: codexAccountState{AccountID: "acct_second"}, PlanType: "pro"},
	}
	h := &proxyHandler{
		cfg:       &config{requestTimeout: 5 * time.Second, maxAttempts: 1, maxInMemoryBodyBytes: 1024, disableRefresh: true, websocketReadLimit: 8 << 20},
		transport: http.DefaultTransport,
		pool:      newPoolState(accounts, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}
	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()
	auth := "Bearer " + generateClaudePoolToken("test-secret", "voice-user")

	req, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/realtime/calls", strings.NewReader("offer"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/sdp")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create call: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create call status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/sdp" {
		t.Fatalf("create call Content-Type = %q, want application/sdp", got)
	}
	if got := resp.Header.Get("Location"); got != "/v1/realtime/calls/rtc_pool_test" {
		t.Fatalf("create call Location = %q", got)
	}

	wsURL, _ := url.Parse(proxy.URL)
	wsURL.Scheme = "ws"
	wsURL.Path = "/v1/realtime"
	wsURL.RawQuery = "call_id=rtc_pool_test"
	conn, _, err := websocket.Dial(context.Background(), wsURL.String(), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{auth}}})
	if err != nil {
		t.Fatalf("join sideband: %v", err)
	}
	defer conn.CloseNow()
	if _, _, err := conn.Read(context.Background()); err != nil {
		t.Fatalf("read sideband: %v", err)
	}

	var createdOn, joinedOn string
	select {
	case createdOn = <-callAccount:
	case <-time.After(time.Second):
		t.Fatal("call creation did not reach upstream")
	}
	select {
	case joinedOn = <-sidebandAccount:
	case <-time.After(time.Second):
		t.Fatal("sideband did not reach upstream")
	}
	if createdOn == "" || joinedOn != createdOn {
		t.Fatalf("call account = %q, sideband account = %q", createdOn, joinedOn)
	}
}

func TestProxyWebSocketPoolRewritesAuthAndPinsSession(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	type upstreamReq struct {
		path            string
		auth            string
		accountID       string
		sessionID       string
		clientRequestID string
		connection      string
		upgrade         string
	}

	upstreamReqCh := make(chan upstreamReq, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamReqCh <- upstreamReq{
			path:            r.URL.Path,
			auth:            r.Header.Get("Authorization"),
			accountID:       r.Header.Get("ChatGPT-Account-ID"),
			sessionID:       r.Header.Get("session_id"),
			clientRequestID: r.Header.Get("x-client-request-id"),
			connection:      r.Header.Get("Connection"),
			upgrade:         r.Header.Get("Upgrade"),
		}
		writeWebSocketSwitchingProtocolsResponseWithHeaders(w, r, http.Header{"x-codex-turn-state": []string{"turn-from-ws-upgrade"}})
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	claude := NewClaudeProvider(baseURL)
	gemini := NewGeminiProvider(baseURL, baseURL)
	registry := NewProviderRegistry(codex, claude, gemini)

	acc := &Account{
		Type:        AccountTypeCodex,
		ID:          "codex_pool_1",
		AccessToken: "pool-access-token",
		codex:       codexAccountState{AccountID: "acct_pool_1"},
		PlanType:    "pro",
	}
	pool := newPoolState([]*Account{acc}, false)

	h := &proxyHandler{
		cfg: &config{
			requestTimeout:       5 * time.Second,
			maxInMemoryBodyBytes: 1024,
		},
		transport: http.DefaultTransport,
		pool:      pool,
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	statusLine := performRawWebSocketHandshake(t, proxy.URL, "/responses", map[string]string{
		"Authorization":       "Bearer " + generateClaudePoolToken("test-secret", "ws-user"),
		"session_id":          "thread-ws-1",
		"x-client-request-id": "thread-ws-1",
	})
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 response, got %q", statusLine)
	}

	select {
	case got := <-upstreamReqCh:
		if got.path != "/responses" {
			t.Fatalf("upstream path = %q, want %q", got.path, "/responses")
		}
		if got.auth != "Bearer pool-access-token" {
			t.Fatalf("upstream auth = %q, want pooled auth", got.auth)
		}
		if got.accountID != "acct_pool_1" {
			t.Fatalf("upstream ChatGPT-Account-ID = %q, want %q", got.accountID, "acct_pool_1")
		}
		if got.sessionID != "thread-ws-1" {
			t.Fatalf("upstream session_id = %q, want %q", got.sessionID, "thread-ws-1")
		}
		if got.clientRequestID != "thread-ws-1" {
			t.Fatalf("upstream x-client-request-id = %q, want %q", got.clientRequestID, "thread-ws-1")
		}
		if !strings.EqualFold(got.upgrade, "websocket") {
			t.Fatalf("upstream Upgrade = %q, want websocket", got.upgrade)
		}
		if !httpwire.HeaderContainsToken(http.Header{"Connection": []string{got.connection}}, "Connection", "Upgrade") {
			t.Fatalf("upstream Connection header missing Upgrade token: %q", got.connection)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for upstream websocket request")
	}

	if got := extractConversationIDFromHeaders(http.Header{"Session_id": []string{"thread-ws-1"}}); got != "thread-ws-1" {
		t.Fatalf("extractConversationIDFromHeaders = %q, want %q", got, "thread-ws-1")
	}
}

func TestProxyWebSocketUsesPinnedAccountBeforeCyberPolicy(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstreamAccountID := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamAccountID <- r.Header.Get("ChatGPT-Account-ID")
		writeWebSocketSwitchingProtocolsResponse(w, r)
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	claude := NewClaudeProvider(baseURL)
	gemini := NewGeminiProvider(baseURL, baseURL)
	registry := NewProviderRegistry(codex, claude, gemini)

	ordinary := &Account{Type: AccountTypeCodex, ID: "ordinary", AccessToken: "ordinary-token", codex: codexAccountState{AccountID: "acct_ordinary"}, PlanType: "pro"}
	cyber := &Account{Type: AccountTypeCodex, ID: "cyber", AccessToken: "cyber-token", codex: codexAccountState{AccountID: "acct_cyber", CyberAccess: true}, PlanType: "pro"}
	pool := newPoolState([]*Account{ordinary, cyber}, false)
	pool.pin("thread-ws-cyber", "ordinary")

	h := &proxyHandler{
		cfg:       &config{requestTimeout: 5 * time.Second, maxInMemoryBodyBytes: 1024},
		transport: http.DefaultTransport,
		pool:      pool,
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	statusLine := performRawWebSocketHandshake(t, proxy.URL, "/responses", map[string]string{
		"Authorization": "Bearer " + generateClaudePoolToken("test-secret", "ws-user"),
		"session_id":    "thread-ws-cyber",
	})
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 response, got %q", statusLine)
	}

	select {
	case got := <-upstreamAccountID:
		if got != "acct_ordinary" {
			t.Fatalf("upstream ChatGPT-Account-ID = %q, want pinned ordinary account", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for upstream websocket request")
	}
}

func TestProxyWebSocketPassthroughPreservesAuthorization(t *testing.T) {
	upstreamAuth := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamAuth <- r.Header.Get("Authorization")
		writeWebSocketSwitchingProtocolsResponse(w, r)
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	claude := NewClaudeProvider(baseURL)
	gemini := NewGeminiProvider(baseURL, baseURL)
	registry := NewProviderRegistry(codex, claude, gemini)

	h := &proxyHandler{
		cfg: &config{
			requestTimeout:       5 * time.Second,
			maxInMemoryBodyBytes: 1024,
		},
		transport: http.DefaultTransport,
		pool:      newPoolState(nil, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	statusLine := performRawWebSocketHandshake(t, proxy.URL, "/responses", map[string]string{
		"Authorization": "Bearer sk-proj-test-passthrough",
	})
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 response, got %q", statusLine)
	}

	select {
	case got := <-upstreamAuth:
		if got != "Bearer sk-proj-test-passthrough" {
			t.Fatalf("upstream auth = %q, want passthrough auth", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for upstream websocket auth header")
	}
}

func TestProxyWebSocketPinsMaxPlanWhen1MHeaderPresent(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	type upstreamReq struct {
		authorization string
		apiKey        string
	}
	upstreamReqCh := make(chan upstreamReq, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamReqCh <- upstreamReq{
			authorization: r.Header.Get("Authorization"),
			apiKey:        r.Header.Get("X-Api-Key"),
		}
		writeWebSocketSwitchingProtocolsResponse(w, r)
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	claude := NewClaudeProvider(baseURL)
	gemini := NewGeminiProvider(baseURL, baseURL)
	registry := NewProviderRegistry(codex, claude, gemini)

	pro := &Account{Type: AccountTypeClaude, ID: "claude_pro", AccessToken: "pro-token", PlanType: "pro"}
	max := &Account{Type: AccountTypeClaude, ID: "claude_max", AccessToken: "max-token", PlanType: "max"}
	pool := newPoolState([]*Account{pro, max}, false)

	h := &proxyHandler{
		cfg:       &config{requestTimeout: 5 * time.Second, maxInMemoryBodyBytes: 1024},
		transport: http.DefaultTransport,
		pool:      pool,
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	statusLine := performRawWebSocketHandshake(t, proxy.URL, "/v1/messages", map[string]string{
		"Authorization":  "Bearer " + generateClaudePoolToken("test-secret", "ws-user"),
		"anthropic-beta": "context-1m-2025-08-07",
	})
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 response, got %q", statusLine)
	}

	select {
	case got := <-upstreamReqCh:
		if got.authorization != "" {
			t.Fatalf("upstream authorization = %q, want empty for API-key auth", got.authorization)
		}
		if got.apiKey != "max-token" {
			t.Fatalf("upstream X-Api-Key = %q, want max plan token", got.apiKey)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for upstream websocket request")
	}
}

func TestProxyWebSocketForwardsTurnStateBothWays(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	type upstreamReq struct {
		turnState string
	}
	upstreamReqCh := make(chan upstreamReq, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamReqCh <- upstreamReq{turnState: r.Header.Get("x-codex-turn-state")}
		writeWebSocketSwitchingProtocolsResponseWithHeaders(w, r, http.Header{"x-codex-turn-state": []string{"turn-from-upstream"}})
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	claude := NewClaudeProvider(baseURL)
	gemini := NewGeminiProvider(baseURL, baseURL)
	registry := NewProviderRegistry(codex, claude, gemini)

	acc := &Account{Type: AccountTypeCodex, ID: "codex_pool_1", AccessToken: "pool-access-token", codex: codexAccountState{AccountID: "acct_pool_1"}, PlanType: "pro"}
	h := &proxyHandler{
		cfg:       &config{requestTimeout: 5 * time.Second, maxInMemoryBodyBytes: 1024, websocketReadLimit: 128 * 1024 * 1024},
		transport: http.DefaultTransport,
		pool:      newPoolState([]*Account{acc}, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	statusLine, headers := performRawWebSocketHandshakeWithResponseHeaders(t, proxy.URL, "/responses", map[string]string{
		"Authorization":       "Bearer " + generateClaudePoolToken("test-secret", "ws-user"),
		"session_id":          "thread-ws-turn-state",
		"x-codex-turn-state":  "turn-from-client",
		"x-client-request-id": "thread-ws-turn-state",
		"conversation_id":     "thread-ws-turn-state",
		"ChatGPT-Account-ID":  "client-account-should-be-overwritten",
		"Sec-WebSocket-Dummy": "ignored-by-helper",
	})
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 response, got %q", statusLine)
	}
	if got := headers.Get("x-codex-turn-state"); got != "turn-from-upstream" {
		t.Fatalf("downstream x-codex-turn-state = %q, want turn-from-upstream", got)
	}

	select {
	case got := <-upstreamReqCh:
		if got.turnState != "turn-from-client" {
			t.Fatalf("upstream x-codex-turn-state = %q, want turn-from-client", got.turnState)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for upstream websocket request")
	}
}

func TestProxyWebSocketForwardsCodexUpgradeMetadataHeaders(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeWebSocketSwitchingProtocolsResponseWithHeaders(w, r, http.Header{
			"x-codex-turn-state":                  []string{"turn-from-upstream"},
			"x-codex-websocket-max-message-bytes": []string{strconv.FormatInt(codexWebSocketReadLimit+1024, 10)},
			"x-reasoning-included":                []string{"true"},
			"x-models-etag":                       []string{"etag-v177"},
			"openai-model":                        []string{"gpt-6.3-astra"},
			"Set-Cookie":                          []string{"__oailb=upstream-pin; Path=/; Secure"},
		})
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	claude := NewClaudeProvider(baseURL)
	gemini := NewGeminiProvider(baseURL, baseURL)
	registry := NewProviderRegistry(codex, claude, gemini)

	acc := &Account{Type: AccountTypeCodex, ID: "codex_pool_1", AccessToken: "pool-access-token", codex: codexAccountState{AccountID: "acct_pool_1"}, PlanType: "pro"}
	h := &proxyHandler{
		cfg:       &config{requestTimeout: 5 * time.Second, maxInMemoryBodyBytes: 1024, websocketReadLimit: 64 * 1024 * 1024},
		transport: http.DefaultTransport,
		pool:      newPoolState([]*Account{acc}, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	statusLine, headers := performRawWebSocketHandshakeWithResponseHeaders(t, proxy.URL, "/responses", map[string]string{
		"Authorization": "Bearer " + generateClaudePoolToken("test-secret", "ws-user"),
		"session_id":    "thread-ws-upgrade-metadata",
	})
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 response, got %q", statusLine)
	}
	wantHeaders := map[string]string{
		"x-codex-turn-state":                  "turn-from-upstream",
		"x-codex-websocket-max-message-bytes": strconv.FormatInt(codexWebSocketReadLimit, 10),
		"x-reasoning-included":                "true",
		"x-models-etag":                       "etag-v177",
		"openai-model":                        "gpt-6.3-astra",
	}
	for name, want := range wantHeaders {
		if got := headers.Get(name); got != want {
			t.Errorf("downstream %s = %q, want %q", name, got, want)
		}
	}
	if got := headers.Get("Set-Cookie"); got != "" {
		t.Fatalf("upstream Set-Cookie leaked to downstream handshake: %q", got)
	}
}

func TestProxyWebSocketCodexHandshakeParityAndCookieCapture(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstreamHeadersCh := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHeadersCh <- r.Header.Clone()
		writeWebSocketSwitchingProtocolsResponseWithHeaders(w, r, http.Header{
			"Set-Cookie": []string{
				"cf_clearance=updated_clearance; Path=/; HttpOnly",
				"__cf_bm=updated_bm; Path=/",
			},
		})
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	registry := NewProviderRegistry(codex, NewClaudeProvider(baseURL), NewGeminiProvider(baseURL, baseURL))

	acc := &Account{
		Type:        AccountTypeCodex,
		ID:          "codex_ws_parity",
		AccessToken: "pool-access-token",
		codex: codexAccountState{
			AccountID: "acct_ws_parity",
			Cookies:   map[string]string{"cf_clearance": "initial_clearance"},
		},
		PlanType: "pro",
	}
	h := &proxyHandler{
		cfg:       &config{requestTimeout: 5 * time.Second, maxInMemoryBodyBytes: 1024, websocketReadLimit: 64 * 1024 * 1024},
		transport: http.DefaultTransport,
		pool:      newPoolState([]*Account{acc}, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	statusLine, respHeaders := performRawWebSocketHandshakeWithResponseHeaders(t, proxy.URL, "/responses", map[string]string{
		"Authorization":            "Bearer " + generateClaudePoolToken("test-secret", "ws-parity-user"),
		"Accept":                   "application/json",
		"Content-Type":             "application/json",
		"X-Stainless-Os":           "Linux",
		"X-Claude-Code-Session-Id": "claude-session",
		"X-App":                    "cli",
		"X-Goog-Api-Client":        "gl-node/22",
		"OpenAI-Organization":      "org-foreign",
		"OpenAI-Project":           "proj-foreign",
		"X-Pool-Routing":           "balanced",
		"Origin":                   "https://foreign.example",
		"Referer":                  "https://foreign.example/chat",
		"Sec-Ch-Ua":                `"Chromium";v="144"`,
		"Accept-Language":          "en-US",
		"session-id":               "ws-session-1",
		"thread-id":                "ws-session-1",
		"x-client-request-id":      "ws-session-1",
		"x-codex-window-id":        "ws-session-1:0",
		"x-codex-turn-metadata":    `{"turn_id":"t1"}`,
		"x-codex-beta-features":    "feat_a",
	})
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 response, got %q", statusLine)
	}
	if got := respHeaders.Get("Set-Cookie"); got != "" {
		t.Fatalf("upstream Set-Cookie leaked to client: %q", got)
	}

	var got http.Header
	select {
	case got = <-upstreamHeadersCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream websocket handshake")
	}

	if got.Get("OpenAI-Beta") != codexWebSocketsBetaHeader {
		t.Fatalf("OpenAI-Beta = %q, want %q", got.Get("OpenAI-Beta"), codexWebSocketsBetaHeader)
	}
	if got.Get("originator") != "codex_cli_rs" {
		t.Fatalf("originator = %q, want codex_cli_rs", got.Get("originator"))
	}
	if !strings.HasPrefix(got.Get("User-Agent"), "codex_cli_rs/0.177.1 (") || !strings.HasSuffix(got.Get("User-Agent"), " (codex_cli_rs; 0.177.1)") {
		t.Fatalf("User-Agent = %q", got.Get("User-Agent"))
	}
	if !strings.Contains(got.Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
		t.Fatalf("Sec-WebSocket-Extensions = %q, want permessage-deflate offer", got.Get("Sec-WebSocket-Extensions"))
	}
	if got.Get("Cookie") != "cf_clearance=initial_clearance" {
		t.Fatalf("Cookie = %q, want initial account cookie", got.Get("Cookie"))
	}
	for _, stripped := range []string{
		"Accept", "Content-Type", "X-Stainless-Os", "X-Claude-Code-Session-Id",
		"X-App", "X-Goog-Api-Client", "OpenAI-Organization", "OpenAI-Project",
		"X-Pool-Routing", "Origin", "Referer", "Sec-Ch-Ua", "Sec-Fetch-Mode", "Accept-Language",
	} {
		if v := got.Get(stripped); v != "" {
			t.Fatalf("unexpected header %s = %q on Codex WS upgrade", stripped, v)
		}
	}
	for k, want := range map[string]string{
		"session-id":                    "ws-session-1",
		"thread-id":                     "ws-session-1",
		"x-client-request-id":           "ws-session-1",
		"x-codex-window-id":             "ws-session-1:0",
		"x-codex-turn-metadata":         `{"turn_id":"t1"}`,
		"x-codex-beta-features":         "feat_a",
		"x-codex-exclude":               codexDefaultExclude,
		"x-codex-exclude-stream-fields": codexDefaultExcludeStreamFields,
	} {
		if v := got.Get(k); v != want {
			t.Fatalf("preserved WS header %s = %q, want %q", k, v, want)
		}
	}

	acc.mu.Lock()
	clearance := acc.codex.Cookies["cf_clearance"]
	bm := acc.codex.Cookies["__cf_bm"]
	acc.mu.Unlock()
	if clearance != "updated_clearance" || bm != "updated_bm" {
		t.Fatalf("initial WS upgrade did not capture account cookies: cf_clearance=%q __cf_bm=%q", clearance, bm)
	}
}

func TestProxyWebSocketSynthesizesPrewarmMetadataAndNegotiatesDeflate(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	upstreamHeadersCh := make(chan http.Header, 1)
	largeDelta := strings.Repeat("compressed-delta-payload-", 64)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHeadersCh <- r.Header.Clone()
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
			CompressionMode:    websocket.CompressionNoContextTakeover,
		})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"`+largeDelta+`"}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_deflate","status":"completed"}}`))
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	registry := NewProviderRegistry(codex, NewClaudeProvider(baseURL), NewGeminiProvider(baseURL, baseURL))
	acc := &Account{
		Type:        AccountTypeCodex,
		ID:          "private-ws-account-id",
		AccessToken: "pool-access-token",
		codex:       codexAccountState{AccountID: "acct_deflate"},
		PlanType:    "pro",
	}
	h := &proxyHandler{
		cfg:       &config{requestTimeout: 5 * time.Second, maxInMemoryBodyBytes: 1024, websocketReadLimit: 64 * 1024 * 1024},
		transport: http.DefaultTransport,
		pool:      newPoolState([]*Account{acc}, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	wsURL, _ := url.Parse(proxy.URL)
	wsURL.Scheme = "ws"
	wsURL.Path = "/responses"
	conn, _, err := websocket.Dial(ctx, wsURL.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "ws-prewarm-user")},
			"session-id":    []string{"123e4567-e89b-12d3-a456-426614174000"},
		},
	})
	if err != nil {
		t.Fatalf("dial proxy websocket: %v", err)
	}
	defer conn.CloseNow()

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5","input":"`+strings.Repeat("hello ", 150)+`"}`)); err != nil {
		t.Fatalf("write response.create: %v", err)
	}
	var gotPayload string
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read proxied frame: %v", err)
		}
		gotPayload += string(data)
		if strings.Contains(string(data), "response.completed") {
			break
		}
	}
	if !strings.Contains(gotPayload, largeDelta) {
		t.Fatalf("compressed upstream frame did not relay intact")
	}

	var got http.Header
	select {
	case got = <-upstreamHeadersCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream WS headers")
	}

	if !strings.Contains(got.Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
		t.Fatalf("upstream Sec-WebSocket-Extensions = %q, want permessage-deflate", got.Get("Sec-WebSocket-Extensions"))
	}
	if got.Get("x-codex-beta-features") != codexDefaultBetaFeatures {
		t.Fatalf("x-codex-beta-features = %q, want %q", got.Get("x-codex-beta-features"), codexDefaultBetaFeatures)
	}
	if got.Get("x-codex-exclude") != codexDefaultExclude {
		t.Fatalf("x-codex-exclude = %q, want %q", got.Get("x-codex-exclude"), codexDefaultExclude)
	}
	if got.Get("x-codex-exclude-stream-fields") != codexDefaultExcludeStreamFields {
		t.Fatalf("x-codex-exclude-stream-fields = %q, want %q", got.Get("x-codex-exclude-stream-fields"), codexDefaultExcludeStreamFields)
	}
	rawMeta := got.Get("x-codex-turn-metadata")
	if rawMeta == "" || !isPrintableASCII(rawMeta) || strings.Contains(rawMeta, acc.ID) {
		t.Fatalf("invalid synthesized WS x-codex-turn-metadata: %q", rawMeta)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
		t.Fatalf("invalid JSON in WS x-codex-turn-metadata: %v (%q)", err, rawMeta)
	}
	if meta["request_kind"] != "prewarm" || meta["turn_id"] != "" || meta["session_id"] != "123e4567-e89b-12d3-a456-426614174000" || meta["window_id"] != "123e4567-e89b-12d3-a456-426614174000:0" {
		t.Fatalf("unexpected WS prewarm x-codex-turn-metadata: %#v", meta)
	}
}

func TestForwardCodexWebSocketUpgradeHeaders(t *testing.T) {
	t.Run("preserves upstream max message limit within read limit", func(t *testing.T) {
		dst := make(http.Header)
		src := make(http.Header)
		src.Set("x-codex-websocket-max-message-bytes", "15728640")
		src.Set("x-reasoning-included", "true")
		forwardCodexWebSocketUpgradeHeaders(dst, src, 64*1024*1024)
		if got := dst.Get("x-codex-websocket-max-message-bytes"); got != "15728640" {
			t.Fatalf("max-message-bytes = %q, want 15728640", got)
		}
		if got := dst.Get("x-reasoning-included"); got != "true" {
			t.Fatalf("x-reasoning-included = %q, want true", got)
		}
	})

	t.Run("clamps upstream max message limit to proxy read limit", func(t *testing.T) {
		dst := make(http.Header)
		src := make(http.Header)
		src.Set("x-codex-websocket-max-message-bytes", "67108864")
		forwardCodexWebSocketUpgradeHeaders(dst, src, 16*1024*1024)
		if got := dst.Get("x-codex-websocket-max-message-bytes"); got != "16777216" {
			t.Fatalf("max-message-bytes = %q, want 16777216", got)
		}
	})

	t.Run("drops non-positive or malformed max message limit", func(t *testing.T) {
		for _, raw := range []string{"0", "-10", "not-a-number"} {
			dst := make(http.Header)
			src := make(http.Header)
			src.Set("x-codex-websocket-max-message-bytes", raw)
			forwardCodexWebSocketUpgradeHeaders(dst, src, 64*1024*1024)
			if got := dst.Get("x-codex-websocket-max-message-bytes"); got != "" {
				t.Fatalf("raw=%q forwarded as %q, want empty", raw, got)
			}
		}
	})
}

func TestProxyWebSocketRelaysFrameLargerThanOld64MiBLimit(t *testing.T) {
	// 65MiB through the race detector can exceed 10s on a loaded CI host;
	// the deadline guards against hangs, not latency.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	const payloadSize = 65 * 1024 * 1024
	largePayload := strings.Repeat("x", payloadSize)
	largeMessage := `{"type":"response.output_text.delta","delta":"` + largePayload + `"}`

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()

		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(largeMessage))
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	claude := NewClaudeProvider(baseURL)
	gemini := NewGeminiProvider(baseURL, baseURL)
	registry := NewProviderRegistry(codex, claude, gemini)

	h := &proxyHandler{
		cfg: &config{
			requestTimeout:             5 * time.Second,
			maxInMemoryBodyBytes:       1024,
			websocketHeartbeatInterval: 0,
			websocketReadLimit:         128 * 1024 * 1024,
		},
		transport: http.DefaultTransport,
		pool:      newPoolState(nil, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	proxyURL.Scheme = "ws"
	proxyURL.Path = "/responses"

	conn, _, err := websocket.Dial(ctx, proxyURL.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer sk-proj-test-passthrough"}},
	})
	if err != nil {
		t.Fatalf("dial proxy websocket: %v", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(128 * 1024 * 1024)

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatalf("write response.create: %v", err)
	}

	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read large proxied websocket message: %v", err)
	}
	if len(data) != len(largeMessage) {
		t.Fatalf("large message len = %d, want %d", len(data), len(largeMessage))
	}
}

func TestProxyWebSocketKeepsCodexConnectionAliveDuringSilentUpstream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()

		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_keepalive","status":"in_progress"}}`)); err != nil {
			return
		}
		time.Sleep(80 * time.Millisecond)
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_keepalive","status":"completed"}}`))
	}))
	defer upstream.Close()

	baseURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	codex := NewCodexProvider(baseURL, baseURL, baseURL)
	claude := NewClaudeProvider(baseURL)
	gemini := NewGeminiProvider(baseURL, baseURL)
	registry := NewProviderRegistry(codex, claude, gemini)

	h := &proxyHandler{
		cfg: &config{
			requestTimeout:             5 * time.Second,
			maxInMemoryBodyBytes:       1024,
			websocketHeartbeatInterval: 20 * time.Millisecond,
			websocketReadLimit:         128 * 1024 * 1024,
		},
		transport: http.DefaultTransport,
		pool:      newPoolState(nil, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}

	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	proxyURL.Scheme = "ws"
	proxyURL.Path = "/responses"

	conn, _, err := websocket.Dial(ctx, proxyURL.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer sk-proj-test-passthrough"}},
	})
	if err != nil {
		t.Fatalf("dial proxy websocket: %v", err)
	}
	defer conn.CloseNow()

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatalf("write response.create: %v", err)
	}

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read proxied websocket message: %v", err)
		}
		if strings.Contains(string(data), "response.completed") {
			break
		}
	}
}

func performRawWebSocketHandshake(
	t *testing.T,
	serverURL string,
	path string,
	headers map[string]string,
) string {
	t.Helper()
	statusLine, _ := performRawWebSocketHandshakeWithResponseHeaders(t, serverURL, path, headers)
	return statusLine
}

func performRawWebSocketHandshakeWithResponseHeaders(
	t *testing.T,
	serverURL string,
	path string,
	headers map[string]string,
) (string, http.Header) {
	t.Helper()

	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatalf("dial websocket endpoint: %v", err)
	}
	defer conn.Close()

	key := "dGhlIHNhbXBsZSBub25jZQ=="
	request := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n",
		path,
		u.Host,
		key,
	)
	for k, v := range headers {
		request += fmt.Sprintf("%s: %s\r\n", k, v)
	}
	request += "\r\n"

	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("write websocket handshake: %v", err)
	}

	reader := bufio.NewReader(conn)
	statusLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read websocket status line: %v", err)
	}
	responseHeaders := make(http.Header)
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			t.Fatalf("read websocket response header: %v", readErr)
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if ok {
			responseHeaders.Add(strings.TrimSpace(name), strings.TrimSpace(value))
		}
	}
	return strings.TrimSpace(statusLine), responseHeaders
}

func writeWebSocketSwitchingProtocolsResponse(w http.ResponseWriter, r *http.Request) {
	writeWebSocketSwitchingProtocolsResponseWithHeaders(w, r, nil)
}

func writeWebSocketSwitchingProtocolsResponseWithHeaders(w http.ResponseWriter, r *http.Request, headers http.Header) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	sum := sha1.Sum([]byte(key + testWebSocketGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	_, _ = rw.WriteString("Upgrade: websocket\r\n")
	_, _ = rw.WriteString("Connection: Upgrade\r\n")
	_, _ = rw.WriteString("Sec-WebSocket-Accept: " + accept + "\r\n")
	for key, values := range headers {
		for _, value := range values {
			_, _ = rw.WriteString(key + ": " + value + "\r\n")
		}
	}
	_, _ = rw.WriteString("\r\n")
	_ = rw.Flush()
}
