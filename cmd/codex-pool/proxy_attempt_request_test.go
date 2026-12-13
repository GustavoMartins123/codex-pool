package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"codex-pool-proxy/internal/wire"
)

func TestUpstreamAttemptURL(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	target, _ := url.Parse("https://upstream.test/base")
	codex := h.registry.ForType(AccountTypeCodex)
	claude := h.registry.ForType(AccountTypeClaude)
	for _, tc := range []struct {
		name     string
		provider ProviderDriver
		acc      *Account
		path     string
		want     string
	}{
		{name: "Codex responses", provider: codex, acc: &Account{Type: AccountTypeCodex}, path: "/v1/responses?trace=1", want: "https://upstream.test/base/responses?trace=1"},
		{name: "Codex legacy live", provider: codex, acc: &Account{Type: AccountTypeCodex}, path: "/v1/live/rtc_1", want: "https://upstream.test/base/v1/live/rtc_1?architecture=avas&intent=quicksilver"},
		{name: "Claude OAuth", provider: claude, acc: &Account{Type: AccountTypeClaude, AccessToken: "sk-ant-oat01-x"}, path: "/v1/messages", want: "https://upstream.test/base/v1/messages?beta=true"},
		{name: "Claude API key", provider: claude, acc: &Account{Type: AccountTypeClaude, AccessToken: "sk-ant-api03-x"}, path: "/v1/messages", want: "https://upstream.test/base/v1/messages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := httptest.NewRequest(http.MethodPost, "http://proxy.test"+tc.path, nil)
			if got := upstreamAttemptURL(in, target, tc.provider, tc.acc).String(); got != tc.want {
				t.Fatalf("url = %q, want %q", got, tc.want)
			}
		})
	}
}

func newBuildAttempt(t *testing.T, h *proxyHandler, acc *Account, path, body string, translate wire.TranslateDirection) *accountAttempt {
	t.Helper()
	in := httptest.NewRequest(http.MethodPost, "http://proxy.test"+path, strings.NewReader(body))
	in.Header.Set("Content-Type", "application/json")
	in.Header.Set("Authorization", "Bearer client-credential")
	in.Header.Set("X-Api-Key", "client-key")
	in.Header.Set("x-goog-api-key", "client-goog")
	in.Header.Set("ChatGPT-Account-ID", "client-account")
	in.Header.Set("Accept-Encoding", "gzip")
	target, _ := url.Parse("https://upstream.test/base")
	provider := h.registry.ForType(acc.Type)
	return &accountAttempt{
		h:              h,
		ctx:            context.Background(),
		in:             in,
		targetBase:     target,
		outURL:         upstreamAttemptURL(in, target, provider, acc),
		provider:       provider,
		acc:            acc,
		reqID:          "req-build",
		translateDir:   translate,
		requestedModel: "gpt-6.2-astra",
		userID:         "user-1",
		preparation:    requestPreparationFor(provider),
		contextBody:    []byte(body),
		body:           []byte(body),
	}
}

func TestBuildUpstreamRequestReplacesClientCredentials(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	acc := &Account{ID: "codex-build", Type: AccountTypeCodex, AccessToken: "account-access", codex: codexAccountState{AccountID: "upstream-account"}}
	attempt := newBuildAttempt(t, h, acc, "/v1/responses", attemptResponsesBody, wire.TranslateNone)

	out, err := attempt.buildUpstreamRequest()
	if err != nil {
		t.Fatal(err)
	}
	if out.Host != "upstream.test" || out.URL.String() != "https://upstream.test/base/responses" {
		t.Fatalf("host=%q url=%q", out.Host, out.URL)
	}
	if out.Header.Get("Authorization") != "Bearer account-access" || out.Header.Get("ChatGPT-Account-ID") != "upstream-account" {
		t.Fatal("account credentials were not set")
	}
	for _, name := range []string{"X-Api-Key", "x-goog-api-key"} {
		if out.Header.Get(name) != "" {
			t.Fatalf("client header %s reached upstream", name)
		}
	}
	if out.Header.Get("Accept-Encoding") != "identity" {
		t.Fatalf("accept-encoding = %q", out.Header.Get("Accept-Encoding"))
	}
	body, _ := io.ReadAll(out.Body)
	if string(body) != attemptResponsesBody || out.ContentLength != int64(len(body)) {
		t.Fatalf("body=%s content-length=%d", body, out.ContentLength)
	}
}

func TestBuildUpstreamRequestRejectsEmptyAccessToken(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	acc := &Account{ID: "codex-empty", Type: AccountTypeCodex}
	attempt := newBuildAttempt(t, h, acc, "/v1/responses", attemptResponsesBody, wire.TranslateNone)

	if _, err := attempt.buildUpstreamRequest(); err == nil || !strings.Contains(err.Error(), "codex-empty has empty access token") {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildUpstreamRequestRebuildUsesCurrentToken(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	acc := &Account{ID: "codex-rebuild", Type: AccountTypeCodex, AccessToken: "old-access"}
	attempt := newBuildAttempt(t, h, acc, "/v1/responses", attemptResponsesBody, wire.TranslateNone)

	if _, err := attempt.buildUpstreamRequest(); err != nil {
		t.Fatal(err)
	}
	acc.mu.Lock()
	acc.AccessToken = "fresh-access"
	acc.mu.Unlock()
	out, err := attempt.buildUpstreamRequest()
	if err != nil {
		t.Fatal(err)
	}
	if out.Header.Get("Authorization") != "Bearer fresh-access" {
		t.Fatal("rebuilt request kept the old token")
	}
	if string(attempt.body) != attemptResponsesBody {
		t.Fatalf("rebuilt body = %s", attempt.body)
	}
}

func TestBuildUpstreamRequestTranslationHeaders(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	acc := &Account{ID: "codex-translate", Type: AccountTypeCodex, AccessToken: "account-access"}

	t.Run("chat to responses", func(t *testing.T) {
		attempt := newBuildAttempt(t, h, acc, "/v1/responses", attemptResponsesBody, wire.TranslateChatToResponses)
		attempt.in.Header.Set("Content-Length", "1")
		out, err := attempt.buildUpstreamRequest()
		if err != nil {
			t.Fatal(err)
		}
		if out.Header.Get("Accept") != "text/event-stream" || out.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("accept=%q content-type=%q", out.Header.Get("Accept"), out.Header.Get("Content-Type"))
		}
		if out.Header.Get("Content-Length") != "" || out.ContentLength != int64(len(attemptResponsesBody)) {
			t.Fatalf("content-length header=%q length=%d", out.Header.Get("Content-Length"), out.ContentLength)
		}
	})

	t.Run("Claude to responses", func(t *testing.T) {
		attempt := newBuildAttempt(t, h, acc, "/v1/responses", attemptResponsesBody, wire.TranslateClaudeToResponses)
		for _, name := range []string{"anthropic-version", "anthropic-beta", "X-App", "X-Stainless-Os"} {
			attempt.in.Header.Set(name, "client")
		}
		out, err := attempt.buildUpstreamRequest()
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"anthropic-version", "anthropic-beta", "X-App", "X-Stainless-Os"} {
			if out.Header.Get(name) != "" {
				t.Fatalf("Claude client header %s reached upstream", name)
			}
		}
		if out.Header.Get("Accept") != "text/event-stream" {
			t.Fatalf("accept = %q", out.Header.Get("Accept"))
		}
	})
}

func TestBuildUpstreamRequestSanitizesCodexHeaders(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	acc := &Account{ID: "codex-clean", Type: AccountTypeCodex, AccessToken: "account-access", codex: codexAccountState{AccountID: "acct-clean"}}
	attempt := newBuildAttempt(t, h, acc, "/v1/responses", attemptResponsesBody, wire.TranslateNone)
	attempt.in.Header.Set("X-Stainless-Lang", "typescript")
	attempt.in.Header.Set("Anthropic-Version", "2023-06-01")
	attempt.in.Header.Set("X-Claude-Code-Session-Id", "claude-session")
	attempt.in.Header.Set("X-App", "cli")
	attempt.in.Header.Set("X-Goog-Api-Client", "gl-node/22")
	attempt.in.Header.Set("Origin", "https://foreign.example")
	attempt.in.Header.Set("Referer", "https://foreign.example/")
	attempt.in.Header.Set("Sec-Ch-Ua", `"Chromium";v="144"`)
	attempt.in.Header.Set("Sec-Fetch-Mode", "cors")
	attempt.in.Header.Set("Accept-Language", "en-US")
	attempt.in.Header.Set("OpenAI-Organization", "org-foreign")
	attempt.in.Header.Set("OpenAI-Project", "proj-foreign")
	attempt.in.Header.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
	attempt.in.Header.Set("X-Codex-Turn-State", "turn-blob")

	out, err := attempt.buildUpstreamRequest()
	if err != nil {
		t.Fatal(err)
	}
	for _, stripped := range []string{
		"X-Stainless-Lang", "Anthropic-Version", "X-Claude-Code-Session-Id",
		"X-App", "X-Goog-Api-Client", "Origin", "Referer",
		"Sec-Ch-Ua", "Sec-Fetch-Mode", "Accept-Language",
		"OpenAI-Organization", "OpenAI-Project", "OpenAI-Beta",
	} {
		if got := out.Header.Get(stripped); got != "" {
			t.Fatalf("foreign header %s leaked to Codex upstream: %q", stripped, got)
		}
	}
	if got := out.Header.Get("originator"); got != "codex_cli_rs" {
		t.Fatalf("originator = %q, want codex_cli_rs", got)
	}
	if !strings.HasPrefix(out.Header.Get("User-Agent"), "codex_cli_rs/0.177.1 (") || !strings.HasSuffix(out.Header.Get("User-Agent"), " (codex_cli_rs; 0.177.1)") {
		t.Fatalf("User-Agent = %q", out.Header.Get("User-Agent"))
	}
	if got := out.Header.Get("Accept"); got != "text/event-stream" {
		t.Fatalf("Accept = %q, want text/event-stream", got)
	}
	if got := out.Header.Get("X-Codex-Turn-State"); got != "turn-blob" {
		t.Fatalf("X-Codex-Turn-State = %q, want turn-blob", got)
	}
	if got := out.Header.Get("x-codex-beta-features"); got != codexDefaultBetaFeatures {
		t.Fatalf("x-codex-beta-features = %q, want %q", got, codexDefaultBetaFeatures)
	}
	if got := out.Header.Get("x-codex-exclude"); got != codexDefaultExclude {
		t.Fatalf("x-codex-exclude = %q, want %q", got, codexDefaultExclude)
	}
	if got := out.Header.Get("x-codex-exclude-stream-fields"); got != codexDefaultExcludeStreamFields {
		t.Fatalf("x-codex-exclude-stream-fields = %q, want %q", got, codexDefaultExcludeStreamFields)
	}
	rawMeta := out.Header.Get("x-codex-turn-metadata")
	if rawMeta == "" || !isPrintableASCII(rawMeta) || strings.Contains(rawMeta, acc.ID) {
		t.Fatalf("invalid synthesized x-codex-turn-metadata: %q", rawMeta)
	}
	var turnMeta map[string]any
	if err := json.Unmarshal([]byte(rawMeta), &turnMeta); err != nil {
		t.Fatalf("unmarshal x-codex-turn-metadata: %v", err)
	}
	if turnMeta["request_kind"] != "turn" || turnMeta["model"] != "gpt-6.2-astra" {
		t.Fatalf("x-codex-turn-metadata = %#v, want request_kind=turn model=gpt-6.2-astra", turnMeta)
	}
}

func TestBuildUpstreamRequestPreservesClientCodexMetadataHeaders(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	acc := &Account{ID: "codex-preserve", Type: AccountTypeCodex, AccessToken: "account-access", codex: codexAccountState{AccountID: "acct-preserve"}}
	attempt := newBuildAttempt(t, h, acc, "/v1/responses", attemptResponsesBody, wire.TranslateNone)
	attempt.in.Header.Set("x-codex-beta-features", "client_beta")
	attempt.in.Header.Set("x-codex-exclude", "tools")
	attempt.in.Header.Set("x-codex-exclude-stream-fields", "delta.sequence_number")
	attempt.in.Header.Set("X-Codex-Turn-Metadata", `{"turn_id":"turn-client","request_kind":"turn"}`)

	out, err := attempt.buildUpstreamRequest()
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"x-codex-beta-features":         "client_beta",
		"x-codex-exclude":               "tools",
		"x-codex-exclude-stream-fields": "delta.sequence_number",
		"x-codex-turn-metadata":         `{"turn_id":"turn-client","request_kind":"turn"}`,
	} {
		if got := out.Header.Get(key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestBuildUpstreamRequestDropsBetaOnRealtime(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	acc := &Account{ID: "codex-realtime", Type: AccountTypeCodex, AccessToken: "account-access"}
	attempt := newBuildAttempt(t, h, acc, "/v1/realtime/calls", "v=0", wire.TranslateNone)
	attempt.in.Header.Set("OpenAI-Beta", "responses_websockets=2026-02-06")

	out, err := attempt.buildUpstreamRequest()
	if err != nil {
		t.Fatal(err)
	}
	if out.Header.Get("OpenAI-Beta") != "" {
		t.Fatalf("OpenAI-Beta = %q", out.Header.Get("OpenAI-Beta"))
	}
}

func TestBuildUpstreamRequestClaudeOAuthBody(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	acc := &Account{ID: "claude-build", Type: AccountTypeClaude, AccessToken: "sk-ant-oat01-build"}
	const body = `{"model":"claude-build","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	attempt := newBuildAttempt(t, h, acc, "/v1/messages", body, wire.TranslateNone)

	out, err := attempt.buildUpstreamRequest()
	if err != nil {
		t.Fatal(err)
	}
	sent, _ := io.ReadAll(out.Body)
	if !bytes.Equal(sent, attempt.body) || out.ContentLength != int64(len(sent)) {
		t.Fatalf("sent body does not match the attempt body: %s", sent)
	}
	if bytes.Equal(sent, []byte(body)) || !bytes.Contains(sent, []byte(`"metadata"`)) || !bytes.Contains(sent, []byte(`"system"`)) {
		t.Fatalf("Claude OAuth body was not prepared: %s", sent)
	}
	replay, err := out.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := io.ReadAll(replay); !bytes.Equal(again, sent) {
		t.Fatal("GetBody does not replay the final body")
	}
	if out.Header.Get("X-App") != "cli" || out.Header.Get("anthropic-version") == "" {
		t.Fatalf("x-app=%q anthropic-version=%q", out.Header.Get("X-App"), out.Header.Get("anthropic-version"))
	}
}
