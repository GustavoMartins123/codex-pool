package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestCodexProviderAppliesCLIFingerprintOnResponsesHTTP(t *testing.T) {
	acc := &Account{
		Type:        AccountTypeCodex,
		AccessToken: "tok",
		codex: codexAccountState{
			AccountID: "acct_123",
			Cookies:   map[string]string{"cf_clearance": "clear", "__cf_bm": "bm"},
		},
	}
	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	NewCodexProvider(nil, nil, nil).SetAuthHeaders(req, acc)

	checks := map[string]string{
		"Authorization":      "Bearer tok",
		"ChatGPT-Account-ID": "acct_123",
		"originator":         "codex_cli_rs",
		"Accept":             "text/event-stream",
		"Content-Type":       "application/json",
	}
	for key, want := range checks {
		if got := req.Header.Get(key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	for _, absent := range []string{
		"OpenAI-Beta",
		"x-openai-internal-codex-residency",
		"sec-ch-ua",
		"sec-ch-ua-mobile",
		"sec-ch-ua-platform",
		"sec-fetch-site",
		"sec-fetch-mode",
		"sec-fetch-dest",
		"Accept-Language",
	} {
		if got := req.Header.Get(absent); got != "" {
			t.Fatalf("unexpected header %s = %q on Codex HTTP /responses", absent, got)
		}
	}
	ua := req.Header.Get("User-Agent")
	if !strings.HasPrefix(ua, "codex_cli_rs/0.177.1 (") || strings.Contains(ua, "Codex Desktop") || strings.Contains(ua, "x64)") {
		t.Fatalf("User-Agent = %q, want codex_cli_rs/0.177.1 CLI format", ua)
	}
	reqID := req.Header.Get("x-client-request-id")
	sessionID := req.Header.Get("session-id")
	threadID := req.Header.Get("thread-id")
	windowID := req.Header.Get("x-codex-window-id")
	if reqID == "" || sessionID != reqID || threadID != reqID || windowID != reqID+":0" {
		t.Fatalf("incoherent session headers: req=%q session=%q thread=%q window=%q", reqID, sessionID, threadID, windowID)
	}
	cookie := req.Header.Get("Cookie")
	if cookie != "__cf_bm=bm; cf_clearance=clear" {
		t.Fatalf("Cookie = %q, want persisted Cloudflare cookies", cookie)
	}
}

func TestCodexProviderAppliesResidencyOnlyWhenConfigured(t *testing.T) {
	t.Setenv("CODEX_RESIDENCY", "us")
	acc := &Account{Type: AccountTypeCodex, AccessToken: "tok"}
	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	NewCodexProvider(nil, nil, nil).SetAuthHeaders(req, acc)
	if got := req.Header.Get("x-openai-internal-codex-residency"); got != "us" {
		t.Fatalf("x-openai-internal-codex-residency = %q, want us", got)
	}
}

func TestCodexProviderAppliesEndpointSpecificHeaders(t *testing.T) {
	acc := &Account{
		Type:        AccountTypeCodex,
		AccessToken: "tok",
		codex:       codexAccountState{AccountID: "acct_123"},
	}
	p := NewCodexProvider(nil, nil, nil)

	t.Run("responses websocket", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/responses", nil)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		p.SetWebSocketAuthHeaders(req, acc)
		if got := req.Header.Get("OpenAI-Beta"); got != codexWebSocketsBetaHeader {
			t.Fatalf("OpenAI-Beta = %q, want %q", got, codexWebSocketsBetaHeader)
		}
		if got := req.Header.Get("Accept"); got != "" {
			t.Fatalf("Accept = %q, want empty on WebSocket upgrade", got)
		}
		if got := req.Header.Get("Content-Type"); got != "" {
			t.Fatalf("Content-Type = %q, want empty on WebSocket upgrade", got)
		}
		if got := req.Header.Get("originator"); got != "codex_cli_rs" {
			t.Fatalf("originator = %q, want codex_cli_rs", got)
		}
	})

	t.Run("models catalog", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/models?client_version=0.177.1", nil)
		p.SetAuthHeaders(req, acc)
		if got := req.Header.Get("originator"); got != "codex_cli_rs" {
			t.Fatalf("originator = %q, want codex_cli_rs", got)
		}
		if got := req.Header.Get("Accept"); got != "*/*" {
			t.Fatalf("Accept = %q, want */*", got)
		}
		for _, absent := range []string{"OpenAI-Beta", "x-client-request-id", "session-id", "thread-id", "x-codex-window-id"} {
			if got := req.Header.Get(absent); got != "" {
				t.Fatalf("unexpected header %s = %q on /codex/models", absent, got)
			}
		}
	})

	t.Run("wham usage", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", nil)
		p.SetAuthHeaders(req, acc)
		if got := req.Header.Get("Accept"); got != "*/*" {
			t.Fatalf("Accept = %q, want */*", got)
		}
		if !strings.HasPrefix(req.Header.Get("User-Agent"), "codex_cli_rs/0.177.1 (") {
			t.Fatalf("User-Agent = %q", req.Header.Get("User-Agent"))
		}
		for _, absent := range []string{"originator", "OpenAI-Beta", "x-client-request-id", "session-id", "thread-id", "x-codex-window-id"} {
			if got := req.Header.Get(absent); got != "" {
				t.Fatalf("unexpected header %s = %q on /wham/usage", absent, got)
			}
		}
	})
}

func TestCodexProviderPreservesClientRequestID(t *testing.T) {
	acc := &Account{Type: AccountTypeCodex, AccessToken: "tok"}
	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-client-request-id", "client-thread-1")

	NewCodexProvider(nil, nil, nil).SetAuthHeaders(req, acc)

	if got := req.Header.Get("x-client-request-id"); got != "client-thread-1" {
		t.Fatalf("x-client-request-id = %q, want client-thread-1", got)
	}
	if got := req.Header.Get("session-id"); got != "client-thread-1" {
		t.Fatalf("session-id = %q, want client-thread-1", got)
	}
	if got := req.Header.Get("thread-id"); got != "client-thread-1" {
		t.Fatalf("thread-id = %q, want client-thread-1", got)
	}
	if got := req.Header.Get("x-codex-window-id"); got != "client-thread-1:0" {
		t.Fatalf("x-codex-window-id = %q, want client-thread-1:0", got)
	}
}

func TestApplyCodexCookiesReplacesPreviousAccountCookies(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
	req.Header.Set("Cookie", "cf_clearance=acct_a; __cf_bm=bm_a")

	accWithoutCookies := &Account{Type: AccountTypeCodex, AccessToken: "tok-b"}
	applyCodexCookies(req, accWithoutCookies)
	if got := req.Header.Get("Cookie"); got != "" {
		t.Fatalf("Cookie = %q, want empty when target account has no cookies", got)
	}

	req.Header.Set("Cookie", "cf_clearance=acct_a; __cf_bm=bm_a")
	accWithSingleCookie := &Account{
		Type:        AccountTypeCodex,
		AccessToken: "tok-c",
		codex:       codexAccountState{Cookies: map[string]string{"__cf_bm": "bm_c"}},
	}
	applyCodexCookies(req, accWithSingleCookie)
	if got := req.Header.Get("Cookie"); got != "__cf_bm=bm_c" {
		t.Fatalf("Cookie = %q, want only target account cookie", got)
	}
}

func TestSanitizeCodexUpstreamHeadersDropsForeignHeaders(t *testing.T) {
	h := http.Header{}
	// Foreign SDK / browser / pool headers must be stripped.
	h.Set("X-Stainless-Os", "Linux")
	h.Set("X-Stainless-Runtime", "node")
	h.Set("Anthropic-Version", "2023-06-01")
	h.Set("Anthropic-Beta", "oauth-2025-04-20")
	h.Set("X-Claude-Code-Session-Id", "claude-123")
	h.Set("X-App", "cli")
	h.Set("X-Goog-Api-Client", "gl-node/22")
	h.Set("Origin", "https://example.com")
	h.Set("Referer", "https://example.com/chat")
	h.Set("Sec-Ch-Ua", `"Chromium";v="144"`)
	h.Set("Sec-Fetch-Mode", "cors")
	h.Set("Accept-Language", "pt-BR,pt;q=0.9")
	h.Set("OpenAI-Organization", "org-foreign")
	h.Set("OpenAI-Project", "proj-foreign")
	h.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
	h.Set("OpenAI-Alpha", "realtime-alpha")
	h.Set("X-Title", "ForeignClient")
	h.Set("X-Codex-Pool-Image-Fanout", "1")
	h.Set("X-Codex-Conversation-Id", "pool-conv")

	// Genuine Codex headers must survive.
	h.Set("x-client-request-id", "req-1")
	h.Set("session-id", "sess-1")
	h.Set("thread-id", "sess-1")
	h.Set("x-codex-window-id", "sess-1:0")
	h.Set("x-codex-turn-state", "turn-blob")
	h.Set("x-codex-turn-metadata", `{"turn_id":"t1"}`)
	h.Set("x-codex-beta-features", "feat_a")
	h.Set("x-codex-exclude", "x")
	h.Set("x-codex-exclude-stream-fields", "y")
	h.Set("x-openai-encrypted-tool-arguments", "true")
	h.Set("Content-Type", "application/json")

	sanitizeCodexUpstreamHeaders(h, "/v1/responses", false)

	for _, dropped := range []string{
		"X-Stainless-Os",
		"X-Stainless-Runtime",
		"Anthropic-Version",
		"Anthropic-Beta",
		"X-Claude-Code-Session-Id",
		"X-App",
		"X-Goog-Api-Client",
		"Origin",
		"Referer",
		"Sec-Ch-Ua",
		"Sec-Fetch-Mode",
		"Accept-Language",
		"OpenAI-Organization",
		"OpenAI-Project",
		"OpenAI-Beta",
		"OpenAI-Alpha",
		"X-Title",
		"X-Codex-Pool-Image-Fanout",
		"X-Codex-Conversation-Id",
	} {
		if got := h.Get(dropped); got != "" {
			t.Fatalf("foreign header %s survived Codex allowlist: %q", dropped, got)
		}
	}
	for key, want := range map[string]string{
		"x-client-request-id":               "req-1",
		"session-id":                        "sess-1",
		"thread-id":                         "sess-1",
		"x-codex-window-id":                 "sess-1:0",
		"x-codex-turn-state":                "turn-blob",
		"x-codex-turn-metadata":             `{"turn_id":"t1"}`,
		"x-codex-beta-features":             "feat_a",
		"x-codex-exclude":                   "x",
		"x-codex-exclude-stream-fields":     "y",
		"x-openai-encrypted-tool-arguments": "true",
		"Content-Type":                      "application/json",
	} {
		if got := h.Get(key); got != want {
			t.Fatalf("allowed header %s = %q, want %q", key, got, want)
		}
	}

	rtHeaders := http.Header{"Openai-Alpha": {"realtime-v1"}, "Content-Type": {"application/sdp"}}
	sanitizeCodexUpstreamHeaders(rtHeaders, "/v1/realtime/calls", false)
	if rtHeaders.Get("OpenAI-Alpha") != "realtime-v1" || rtHeaders.Get("Content-Type") != "application/sdp" {
		t.Fatalf("realtime headers lost: %v", rtHeaders)
	}
}

func TestExtractConversationIDFromHeadersAcceptsThreadID(t *testing.T) {
	h := http.Header{}
	h.Set("Thread-Id", "thread-123")
	if got := extractConversationIDFromHeaders(h); got != "thread-123" {
		t.Fatalf("extractConversationIDFromHeaders = %q, want thread-123", got)
	}
}

func TestCaptureCodexResponseStatePersistsCloudflareCookies(t *testing.T) {
	acc := &Account{Type: AccountTypeCodex, ID: "test", codex: codexAccountState{Cookies: map[string]string{}}}
	resp := &http.Response{Header: make(http.Header)}
	resp.Header.Set("x-codex-turn-state", "turn-1")
	resp.Header.Add("Set-Cookie", "cf_clearance=abc; Path=/; HttpOnly")
	resp.Header.Add("Set-Cookie", "session=skip; Path=/")

	captureCodexResponseState(nil, acc, resp, "test")
	if got := acc.codex.Cookies["cf_clearance"]; got != "abc" {
		t.Fatalf("cf_clearance = %q, want abc", got)
	}
	if _, ok := acc.codex.Cookies["session"]; ok {
		t.Fatalf("non-Cloudflare session cookie should not be persisted")
	}
}
