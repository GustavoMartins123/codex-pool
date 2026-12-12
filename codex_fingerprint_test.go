package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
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
	if !strings.HasPrefix(ua, "codex_cli_rs/0.177.1 (") || !strings.HasSuffix(ua, " (codex_cli_rs; 0.177.1)") || strings.Contains(ua, "Codex Desktop") || strings.Contains(ua, "x64)") {
		t.Fatalf("User-Agent = %q, want codex_cli_rs/0.177.1 CLI format with client suffix", ua)
	}
	reqID := req.Header.Get("x-client-request-id")
	sessionID := req.Header.Get("session-id")
	threadID := req.Header.Get("thread-id")
	windowID := req.Header.Get("x-codex-window-id")
	if reqID == "" || sessionID != reqID || threadID != reqID || windowID != reqID+":0" {
		t.Fatalf("incoherent session headers: req=%q session=%q thread=%q window=%q", reqID, sessionID, threadID, windowID)
	}
	if got := req.Header.Get("x-codex-beta-features"); got != codexDefaultBetaFeatures {
		t.Fatalf("x-codex-beta-features = %q, want %q", got, codexDefaultBetaFeatures)
	}
	if got := req.Header.Get("x-codex-exclude"); got != codexDefaultExclude {
		t.Fatalf("x-codex-exclude = %q, want %q", got, codexDefaultExclude)
	}
	if got := req.Header.Get("x-codex-exclude-stream-fields"); got != codexDefaultExcludeStreamFields {
		t.Fatalf("x-codex-exclude-stream-fields = %q, want %q", got, codexDefaultExcludeStreamFields)
	}
	rawMeta := req.Header.Get("x-codex-turn-metadata")
	if rawMeta == "" || !isPrintableASCII(rawMeta) {
		t.Fatalf("x-codex-turn-metadata = %q, want non-empty printable ASCII JSON", rawMeta)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
		t.Fatalf("x-codex-turn-metadata is not valid JSON: %v (%q)", err, rawMeta)
	}
	if meta["session_id"] != sessionID || meta["thread_id"] != threadID || meta["window_id"] != windowID || meta["request_kind"] != "turn" {
		t.Fatalf("unexpected x-codex-turn-metadata: %#v", meta)
	}
	if meta["agent_name"] != "/root" || meta["window_number"] != float64(0) || meta["history_initialization"] != "new" || meta["thread_source"] != "user" || meta["sandbox"] != "none" || meta["sandbox_mode"] != "read-only" || meta["analytics_enabled"] != true {
		t.Fatalf("unexpected x-codex-turn-metadata defaults: %#v", meta)
	}
	if _, hasModel := meta["model"]; hasModel {
		t.Fatalf("model should be omitted when unknown: %#v", meta)
	}
	if turnID, _ := meta["turn_id"].(string); turnID == "" {
		t.Fatalf("HTTP turn_id should be non-empty UUID: %#v", meta)
	} else if _, err := uuid.Parse(turnID); err != nil {
		t.Fatalf("HTTP turn_id = %q is not a valid UUID: %v", turnID, err)
	}
	if installID, _ := meta["installation_id"].(string); installID == "" {
		t.Fatalf("installation_id missing: %#v", meta)
	} else if parsed, err := uuid.Parse(installID); err != nil || parsed.Version() != 5 {
		t.Fatalf("installation_id = %q, want UUID v5 (err=%v)", installID, err)
	}
	if ctxWinID, _ := meta["context_window_id"].(string); ctxWinID == "" {
		t.Fatalf("context_window_id missing: %#v", meta)
	} else if _, err := uuid.Parse(ctxWinID); err != nil {
		t.Fatalf("context_window_id = %q is not a valid UUID: %v", ctxWinID, err)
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
		if ua := req.Header.Get("User-Agent"); !strings.HasSuffix(ua, " (codex_cli_rs; 0.177.1)") {
			t.Fatalf("WS User-Agent = %q, want client suffix", ua)
		}
		if got := req.Header.Get("x-codex-beta-features"); got != codexDefaultBetaFeatures {
			t.Fatalf("WS x-codex-beta-features = %q, want %q", got, codexDefaultBetaFeatures)
		}
		if got := req.Header.Get("x-codex-exclude"); got != codexDefaultExclude {
			t.Fatalf("WS x-codex-exclude = %q, want %q", got, codexDefaultExclude)
		}
		if got := req.Header.Get("x-codex-exclude-stream-fields"); got != codexDefaultExcludeStreamFields {
			t.Fatalf("WS x-codex-exclude-stream-fields = %q, want %q", got, codexDefaultExcludeStreamFields)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(req.Header.Get("x-codex-turn-metadata")), &meta); err != nil {
			t.Fatalf("WS x-codex-turn-metadata invalid JSON: %v", err)
		}
		if meta["request_kind"] != "prewarm" || meta["turn_id"] != "" {
			t.Fatalf("WS x-codex-turn-metadata = %#v, want request_kind=prewarm and empty turn_id", meta)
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
		if ua := req.Header.Get("User-Agent"); strings.HasSuffix(ua, " (codex_cli_rs; 0.177.1)") {
			t.Fatalf("boot /codex/models User-Agent must not carry post-init client suffix: %q", ua)
		}
		for _, absent := range []string{
			"OpenAI-Beta", "x-client-request-id", "session-id", "thread-id", "x-codex-window-id",
			"x-codex-beta-features", "x-codex-exclude", "x-codex-exclude-stream-fields", "x-codex-turn-metadata",
		} {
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
		ua := req.Header.Get("User-Agent")
		if !strings.HasPrefix(ua, "codex_cli_rs/0.177.1 (") || strings.HasSuffix(ua, " (codex_cli_rs; 0.177.1)") {
			t.Fatalf("WHAM User-Agent = %q, want base codexCLIUserAgent without client suffix", ua)
		}
		for _, absent := range []string{
			"originator", "OpenAI-Beta", "x-client-request-id", "session-id", "thread-id", "x-codex-window-id",
			"x-codex-beta-features", "x-codex-exclude", "x-codex-exclude-stream-fields", "x-codex-turn-metadata",
		} {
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

func TestCodexResponsesUserAgentFormatAndOverride(t *testing.T) {
	fp := codexFingerprintState{
		Originator:    "codex_cli_rs",
		ClientVersion: "0.177.1",
		OSInfo:        "Debian 12",
		Arch:          "x86_64",
		Terminal:      "xterm-256color",
	}
	if got, want := codexCLIUserAgent(fp), "codex_cli_rs/0.177.1 (Debian 12; x86_64) xterm-256color"; got != want {
		t.Fatalf("codexCLIUserAgent = %q, want %q", got, want)
	}
	if got, want := codexResponsesUserAgent(fp), "codex_cli_rs/0.177.1 (Debian 12; x86_64) xterm-256color (codex_cli_rs; 0.177.1)"; got != want {
		t.Fatalf("codexResponsesUserAgent = %q, want %q", got, want)
	}

	t.Setenv("CODEX_USER_AGENT", "custom-ua/1.0")
	if got := codexResponsesUserAgent(fp); got != "custom-ua/1.0" {
		t.Fatalf("CODEX_USER_AGENT override = %q, want custom-ua/1.0", got)
	}
}

func TestCodexResponsesMetadataPreservesClientSentHeaders(t *testing.T) {
	acc := &Account{ID: "secret-internal-account-id", Type: AccountTypeCodex, AccessToken: "tok"}
	req, _ := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	req.Header.Set("x-codex-beta-features", "custom_beta")
	req.Header.Set("x-codex-exclude", "custom_exclude")
	req.Header.Set("x-codex-exclude-stream-fields", "custom_stream_exclude")
	req.Header.Set("X-Codex-Turn-Metadata", `{"turn_id":"client-turn-42","request_kind":"compaction"}`)
	req = withCodexRequestedModel(req, "gpt-5.5")

	NewCodexProvider(nil, nil, nil).SetAuthHeaders(req, acc)

	for key, want := range map[string]string{
		"x-codex-beta-features":         "custom_beta",
		"x-codex-exclude":               "custom_exclude",
		"x-codex-exclude-stream-fields": "custom_stream_exclude",
		"x-codex-turn-metadata":         `{"turn_id":"client-turn-42","request_kind":"compaction"}`,
	} {
		if got := req.Header.Get(key); got != want {
			t.Fatalf("client header %s overwritten: got %q, want %q", key, got, want)
		}
	}
}

func TestCodexTurnMetadataDeterministicInstallationIDAndFreshTurnIDs(t *testing.T) {
	accA := &Account{ID: "acct-alpha-private", Type: AccountTypeCodex, AccessToken: "tok-a"}
	accB := &Account{ID: "acct-beta-private", Type: AccountTypeCodex, AccessToken: "tok-b"}
	p := NewCodexProvider(nil, nil, nil)

	build := func(acc *Account, sessionID, model string) map[string]any {
		req, _ := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
		req.Header.Set("session-id", sessionID)
		req = withCodexRequestedModel(req, model)
		p.SetAuthHeaders(req, acc)
		raw := req.Header.Get("x-codex-turn-metadata")
		if strings.Contains(raw, acc.ID) {
			t.Fatalf("x-codex-turn-metadata leaked account ID %q: %s", acc.ID, raw)
		}
		if !isPrintableASCII(raw) {
			t.Fatalf("x-codex-turn-metadata contains non-ASCII/control bytes: %q", raw)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("invalid JSON: %v (%q)", err, raw)
		}
		return out
	}

	m1 := build(accA, "123e4567-e89b-12d3-a456-426614174000", "gpt-5.5")
	m2 := build(accA, "123e4567-e89b-12d3-a456-426614174000", "gpt-5.5")
	mB := build(accB, "123e4567-e89b-12d3-a456-426614174000", "")

	if m1["installation_id"] != m2["installation_id"] {
		t.Fatalf("installation_id not deterministic for same account: %v vs %v", m1["installation_id"], m2["installation_id"])
	}
	if m1["installation_id"] == mB["installation_id"] {
		t.Fatalf("different accounts shared installation_id: %v", m1["installation_id"])
	}
	if m1["turn_id"] == m2["turn_id"] {
		t.Fatalf("HTTP turns reused turn_id: %v", m1["turn_id"])
	}
	if m1["context_window_id"] != m2["context_window_id"] {
		t.Fatalf("same session window changed context_window_id: %v vs %v", m1["context_window_id"], m2["context_window_id"])
	}
	if m1["model"] != "gpt-5.5" {
		t.Fatalf("model = %v, want gpt-5.5", m1["model"])
	}
	if _, hasModel := mB["model"]; hasModel {
		t.Fatalf("unknown model should be omitted: %#v", mB)
	}
}

func TestCodexTurnMetadataSanitizesNonASCIIAndControlChars(t *testing.T) {
	acc := &Account{ID: "acct-ascii", Type: AccountTypeCodex, AccessToken: "tok"}
	p := NewCodexProvider(nil, nil, nil)

	t.Run("client metadata with non-ASCII and control bytes", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
		req.Header["X-Codex-Turn-Metadata"] = []string{"{\"turn_id\":\"t-1\",\"cwd\":\"C:\\\\Users\\\\josé\\\\中文\\\\🚀\",\"bad\":\"a\nb\x7fc\"}\r\n"}
		p.SetAuthHeaders(req, acc)
		got := req.Header.Get("x-codex-turn-metadata")
		if !isPrintableASCII(got) {
			t.Fatalf("sanitized header still has non-ASCII/control chars: %q", got)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(got), &parsed); err != nil {
			t.Fatalf("sanitized header is not valid JSON: %v (%q)", err, got)
		}
		if parsed["turn_id"] != "t-1" || parsed["cwd"] != `C:\Users\josé\中文\🚀` || parsed["bad"] != "a\nb\x7fc" {
			t.Fatalf("sanitized metadata altered semantics: %#v", parsed)
		}
	})

	t.Run("synthesized metadata with non-ASCII model and control chars", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
		req.Header["Session-Id"] = []string{"sess-café\r\n"}
		req = withCodexRequestedModel(req, "gpt-5.5-café\x00\x7f")
		p.SetAuthHeaders(req, acc)
		got := req.Header.Get("x-codex-turn-metadata")
		if !isPrintableASCII(got) {
			t.Fatalf("synthesized header has non-ASCII/control chars: %q", got)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(got), &parsed); err != nil {
			t.Fatalf("synthesized header is not valid JSON: %v (%q)", err, got)
		}
		if parsed["model"] != "gpt-5.5-café" || parsed["session_id"] != "sess-café" {
			t.Fatalf("unexpected parsed synthesized metadata: %#v", parsed)
		}
	})
}
