package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/codexrequest"
	"codex-pool-proxy/internal/wire"
)

// attemptUpstream records every request one account attempt sends upstream
// and answers each one with the response its script returns.
type attemptUpstream struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   [][]byte
	respond  func(n int, r *http.Request) (*http.Response, error)
}

func (u *attemptUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	u.mu.Lock()
	u.requests = append(u.requests, r)
	u.bodies = append(u.bodies, body)
	n := len(u.requests)
	u.mu.Unlock()
	return u.respond(n, r)
}

func (u *attemptUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.requests)
}

// attemptRefresh answers token refreshes with a fixed status and body.
type attemptRefresh struct {
	mu     sync.Mutex
	calls  int
	status int
	body   string
}

func (r *attemptRefresh) RoundTrip(*http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return attemptResponse(r.status, nil, r.body), nil
}

func (r *attemptRefresh) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func attemptResponse(status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = make(http.Header)
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newAttemptHandler(upstream http.RoundTripper, refresh http.RoundTripper) *proxyHandler {
	base := &url.URL{Scheme: "https", Host: "upstream.test"}
	return &proxyHandler{
		cfg:              &config{},
		transport:        upstream,
		refreshTransport: refresh,
		pool:             newPoolState(nil, false),
		registry:         NewProviderRegistry(NewCodexProvider(base, base, base), NewClaudeProvider(base), nil),
	}
}

// newAttemptCodexAccount returns a Codex account with no known expiry and no
// previous refresh, so the attempt skips the proactive refresh and a single
// refresh after an auth failure starts without waiting out the refresh
// spacing.
func newAttemptCodexAccount(t *testing.T) *Account {
	t.Helper()
	acc := &Account{
		ID: "codex-attempt", Type: AccountTypeCodex,
		AccessToken: "old-access", RefreshToken: "old-refresh",
		codex: codexAccountState{AccountID: "upstream-account"}, PlanType: "pro",
		vault: plainTestVault(), File: filepath.Join(t.TempDir(), "account.json"),
	}
	if err := os.WriteFile(acc.File, []byte(`{"tokens":{"access_token":"old-access"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return acc
}

type attemptCall struct {
	method         string
	path           string
	body           string
	translate      wire.TranslateDirection
	conversationID string
}

func runAccountAttempt(t *testing.T, h *proxyHandler, acc *Account, call attemptCall) (*http.Response, *bytes.Buffer, bool, error) {
	t.Helper()
	if call.method == "" {
		call.method = http.MethodPost
	}
	in := httptest.NewRequest(call.method, "http://proxy.test"+call.path, strings.NewReader(call.body))
	in.Header.Set("Content-Type", "application/json")
	in.Header.Set("Authorization", "Bearer client-credential")
	target, _ := url.Parse("https://upstream.test/base")
	return h.tryOnceWithAccountSlot(context.Background(), in, []byte(call.body), target, h.registry.ForType(acc.Type), acc, "req-attempt", call.translate, "gpt-6.2-astra", "user-1", "origin-1", call.conversationID)
}

func readAttemptBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return string(body)
}

const attemptResponsesBody = `{"model":"gpt-6.2-astra","stream":false,"input":"hi"}`

func TestAccountAttemptRetriesWithRefreshedToken(t *testing.T) {
	upstream := &attemptUpstream{respond: func(n int, r *http.Request) (*http.Response, error) {
		if n == 1 {
			return attemptResponse(http.StatusUnauthorized, nil, `{"error":"expired"}`), nil
		}
		return attemptResponse(http.StatusOK, nil, `{"id":"second"}`), nil
	}}
	refresh := &attemptRefresh{status: http.StatusOK, body: `{"access_token":"fresh-access","refresh_token":"fresh-refresh"}`}
	h := newAttemptHandler(upstream, refresh)
	acc := newAttemptCodexAccount(t)

	resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
	if err != nil {
		t.Fatal(err)
	}
	if body := readAttemptBody(t, resp); resp.StatusCode != http.StatusOK || body != `{"id":"second"}` {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if refreshFailed {
		t.Fatal("a successful refresh was reported as failed")
	}
	if upstream.count() != 2 || refresh.count() != 1 {
		t.Fatalf("upstream=%d refreshes=%d", upstream.count(), refresh.count())
	}
	if got := upstream.requests[0].Header.Get("Authorization"); got != "Bearer old-access" {
		t.Fatalf("first attempt authorization = %q", got)
	}
	if got := upstream.requests[1].Header.Get("Authorization"); got != "Bearer fresh-access" {
		t.Fatalf("retry authorization = %q", got)
	}
	if !bytes.Equal(upstream.bodies[0], upstream.bodies[1]) {
		t.Fatalf("retry body changed: %s != %s", upstream.bodies[0], upstream.bodies[1])
	}
}

func TestAccountAttemptRefreshFailure(t *testing.T) {
	longError := `{"error":"` + strings.Repeat("e", 3000) + `"}`
	rejecting := func(int, *http.Request) (*http.Response, error) {
		return attemptResponse(http.StatusUnauthorized, nil, longError), nil
	}

	t.Run("transient failure keeps the truncated rejection", func(t *testing.T) {
		upstream := &attemptUpstream{respond: rejecting}
		refresh := &attemptRefresh{status: http.StatusBadRequest, body: `{"error":"invalid_request"}`}
		h := newAttemptHandler(upstream, refresh)
		acc := newAttemptCodexAccount(t)

		resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
		if err != nil {
			t.Fatal(err)
		}
		body := readAttemptBody(t, resp)
		if resp.StatusCode != http.StatusUnauthorized || body != longError[:2048] {
			t.Fatalf("status=%d body length=%d", resp.StatusCode, len(body))
		}
		if !refreshFailed {
			t.Fatal("failed refresh was not reported")
		}
		if upstream.count() != 1 || refresh.count() != 1 {
			t.Fatalf("upstream=%d refreshes=%d", upstream.count(), refresh.count())
		}
		acc.mu.Lock()
		defer acc.mu.Unlock()
		if acc.NeedsLogin || acc.Dead || acc.Disabled || !acc.RefreshBlocked {
			t.Fatalf("needs_login=%v dead=%v disabled=%v refresh_blocked=%v", acc.NeedsLogin, acc.Dead, acc.Disabled, acc.RefreshBlocked)
		}
	})

	t.Run("permanent failure with a live access token needs login", func(t *testing.T) {
		upstream := &attemptUpstream{respond: rejecting}
		refresh := &attemptRefresh{status: http.StatusBadRequest, body: `{"error":"invalid_grant"}`}
		h := newAttemptHandler(upstream, refresh)
		acc := newAttemptCodexAccount(t)

		resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
		if err != nil {
			t.Fatal(err)
		}
		_ = readAttemptBody(t, resp)
		if !refreshFailed {
			t.Fatal("permanent refresh failure was not reported")
		}
		acc.mu.Lock()
		defer acc.mu.Unlock()
		if !acc.NeedsLogin || !strings.Contains(acc.AuthError, "invalid_grant") || acc.Dead || acc.Disabled {
			t.Fatalf("needs_login=%v auth_error=%q dead=%v disabled=%v", acc.NeedsLogin, acc.AuthError, acc.Dead, acc.Disabled)
		}
	})

	t.Run("no refresh token", func(t *testing.T) {
		upstream := &attemptUpstream{respond: rejecting}
		refresh := &attemptRefresh{status: http.StatusOK, body: `{"access_token":"fresh-access"}`}
		h := newAttemptHandler(upstream, refresh)
		acc := newAttemptCodexAccount(t)
		acc.RefreshToken = ""

		resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
		if err != nil {
			t.Fatal(err)
		}
		_ = readAttemptBody(t, resp)
		if !refreshFailed || refresh.count() != 0 || upstream.count() != 1 {
			t.Fatalf("refresh_failed=%v refreshes=%d upstream=%d", refreshFailed, refresh.count(), upstream.count())
		}
	})

	t.Run("live Codex access token skips the refresh", func(t *testing.T) {
		upstream := &attemptUpstream{respond: rejecting}
		refresh := &attemptRefresh{status: http.StatusOK, body: `{"access_token":"fresh-access"}`}
		h := newAttemptHandler(upstream, refresh)
		acc := newAttemptCodexAccount(t)
		acc.ExpiresAt = time.Now().Add(48 * time.Hour)

		resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
		if err != nil {
			t.Fatal(err)
		}
		_ = readAttemptBody(t, resp)
		if !refreshFailed || refresh.count() != 0 || upstream.count() != 1 {
			t.Fatalf("refresh_failed=%v refreshes=%d upstream=%d", refreshFailed, refresh.count(), upstream.count())
		}
	})

	t.Run("recent refresh applies a rate limit cooldown", func(t *testing.T) {
		upstream := &attemptUpstream{respond: rejecting}
		refresh := &attemptRefresh{status: http.StatusOK, body: `{"access_token":"fresh-access"}`}
		h := newAttemptHandler(upstream, refresh)
		acc := newAttemptCodexAccount(t)
		acc.LastRefresh = time.Now()

		resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
		if err != nil {
			t.Fatal(err)
		}
		_ = readAttemptBody(t, resp)
		if refreshFailed || refresh.count() != 0 || upstream.count() != 1 {
			t.Fatalf("refresh_failed=%v refreshes=%d upstream=%d", refreshFailed, refresh.count(), upstream.count())
		}
		acc.mu.Lock()
		defer acc.mu.Unlock()
		if !acc.RateLimitUntil.After(time.Now()) || acc.BackoffLevel != 1 {
			t.Fatalf("rate_limit_until=%v backoff_level=%d", acc.RateLimitUntil, acc.BackoffLevel)
		}
	})
}

func TestAccountAttemptRevokedToken(t *testing.T) {
	revoked := func(status int) func(int, *http.Request) (*http.Response, error) {
		return func(n int, r *http.Request) (*http.Response, error) {
			if n > 1 {
				return attemptResponse(http.StatusOK, nil, `{"id":"retried"}`), nil
			}
			header := http.Header{"X-Openai-Ide-Error-Code": {"token_revoked"}}
			return attemptResponse(status, header, `{"error":"revoked"}`), nil
		}
	}

	t.Run("unauthorized disables the account", func(t *testing.T) {
		upstream := &attemptUpstream{respond: revoked(http.StatusUnauthorized)}
		refresh := &attemptRefresh{status: http.StatusOK, body: `{"access_token":"fresh-access"}`}
		h := newAttemptHandler(upstream, refresh)
		acc := newAttemptCodexAccount(t)
		acc.RefreshToken = ""

		resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
		if err != nil {
			t.Fatal(err)
		}
		_ = readAttemptBody(t, resp)
		if !refreshFailed || resp.StatusCode != http.StatusUnauthorized || upstream.count() != 1 {
			t.Fatalf("refresh_failed=%v status=%d upstream=%d", refreshFailed, resp.StatusCode, upstream.count())
		}
		acc.mu.Lock()
		defer acc.mu.Unlock()
		if !acc.Disabled || !acc.Dead || !acc.NeedsLogin || acc.AuthError != "upstream token revoked" {
			t.Fatalf("disabled=%v dead=%v needs_login=%v auth_error=%q", acc.Disabled, acc.Dead, acc.NeedsLogin, acc.AuthError)
		}
	})

	t.Run("disabled account still refreshes and retries", func(t *testing.T) {
		upstream := &attemptUpstream{respond: revoked(http.StatusUnauthorized)}
		refresh := &attemptRefresh{status: http.StatusOK, body: `{"access_token":"fresh-access"}`}
		h := newAttemptHandler(upstream, refresh)
		acc := newAttemptCodexAccount(t)

		resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
		if err != nil {
			t.Fatal(err)
		}
		body := readAttemptBody(t, resp)
		if !refreshFailed || resp.StatusCode != http.StatusOK || body != `{"id":"retried"}` {
			t.Fatalf("refresh_failed=%v status=%d body=%s", refreshFailed, resp.StatusCode, body)
		}
		if upstream.count() != 2 || refresh.count() != 1 {
			t.Fatalf("upstream=%d refreshes=%d", upstream.count(), refresh.count())
		}
		acc.mu.Lock()
		defer acc.mu.Unlock()
		// The refresh clears the dead and relogin markers but not Disabled.
		if !acc.Disabled || acc.Dead || acc.NeedsLogin || acc.AuthError != "" {
			t.Fatalf("disabled=%v dead=%v needs_login=%v auth_error=%q", acc.Disabled, acc.Dead, acc.NeedsLogin, acc.AuthError)
		}
	})

	t.Run("forbidden is not a revocation", func(t *testing.T) {
		upstream := &attemptUpstream{respond: revoked(http.StatusForbidden)}
		refresh := &attemptRefresh{status: http.StatusOK, body: `{"access_token":"fresh-access"}`}
		h := newAttemptHandler(upstream, refresh)
		acc := newAttemptCodexAccount(t)
		acc.RefreshToken = ""

		resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
		if err != nil {
			t.Fatal(err)
		}
		_ = readAttemptBody(t, resp)
		if !refreshFailed || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("refresh_failed=%v status=%d", refreshFailed, resp.StatusCode)
		}
		acc.mu.Lock()
		defer acc.mu.Unlock()
		if acc.Disabled || acc.Dead {
			t.Fatalf("disabled=%v dead=%v", acc.Disabled, acc.Dead)
		}
	})
}

func TestAccountAttemptProactiveRefreshRateLimited(t *testing.T) {
	upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
		return attemptResponse(http.StatusOK, nil, `{"id":"served"}`), nil
	}}
	refresh := &attemptRefresh{status: http.StatusTooManyRequests, body: `{"error":"slow down"}`}
	h := newAttemptHandler(upstream, refresh)
	acc := newAttemptCodexAccount(t)
	acc.ExpiresAt = time.Now().Add(time.Hour)

	resp, _, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
	if err != nil {
		t.Fatal(err)
	}
	if body := readAttemptBody(t, resp); resp.StatusCode != http.StatusOK || body != `{"id":"served"}` {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if refreshFailed || refresh.count() != 1 || upstream.count() != 1 {
		t.Fatalf("refresh_failed=%v refreshes=%d upstream=%d", refreshFailed, refresh.count(), upstream.count())
	}
	if got := upstream.requests[0].Header.Get("Authorization"); got != "Bearer old-access" {
		t.Fatalf("authorization = %q", got)
	}
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if !acc.RateLimitUntil.After(time.Now()) || acc.BackoffLevel != 1 || acc.RefreshBlocked {
		t.Fatalf("rate_limit_until=%v backoff_level=%d refresh_blocked=%v", acc.RateLimitUntil, acc.BackoffLevel, acc.RefreshBlocked)
	}
}

func TestAccountAttemptClaudeOAuthQuery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		access string
		oauth  bool
	}{
		{name: "oauth", access: "sk-ant-oat01-attempt", oauth: true},
		{name: "api key", access: "sk-ant-api03-attempt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
				return attemptResponse(http.StatusOK, nil, `{"id":"msg"}`), nil
			}}
			h := newAttemptHandler(upstream, nil)
			acc := &Account{ID: "claude-attempt", Type: AccountTypeClaude, AccessToken: tc.access}

			resp, _, _, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/messages", body: `{"model":"claude-attempt","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`})
			if err != nil {
				t.Fatal(err)
			}
			_ = readAttemptBody(t, resp)
			out := upstream.requests[0]
			if out.URL.Path != "/base/v1/messages" {
				t.Fatalf("path = %q", out.URL.Path)
			}
			beta := strings.Contains(out.Header.Get("anthropic-beta"), claudecode.BetaOAuth)
			if tc.oauth {
				if out.URL.Query().Get("beta") != "true" || !beta || out.Header.Get("Authorization") != "Bearer "+tc.access {
					t.Fatalf("query=%q anthropic-beta=%q authorization set=%v", out.URL.RawQuery, out.Header.Get("anthropic-beta"), out.Header.Get("Authorization") != "")
				}
				return
			}
			if out.URL.Query().Has("beta") || beta || out.Header.Get("X-Api-Key") != tc.access || out.Header.Get("Authorization") != "" {
				t.Fatalf("query=%q anthropic-beta=%q", out.URL.RawQuery, out.Header.Get("anthropic-beta"))
			}
		})
	}
}

func TestAccountAttemptSamplesResponse(t *testing.T) {
	payload := `{"output":"` + strings.Repeat("s", 20*1024) + `"}`
	for _, tc := range []struct {
		name           string
		conversationID string
		logBodies      bool
		want           int
	}{
		{name: "default", want: 16 * 1024},
		{name: "conversation", conversationID: "conv-attempt", want: len(payload)},
		{name: "body log limit", logBodies: true, want: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
				return attemptResponse(http.StatusOK, nil, payload), nil
			}}
			h := newAttemptHandler(upstream, nil)
			h.cfg.disableRefresh = true
			if tc.logBodies {
				h.cfg.logBodies = true
				h.cfg.bodyLogLimit = 1000
			}
			acc := newAttemptCodexAccount(t)

			resp, sample, _, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody, conversationID: tc.conversationID})
			if err != nil {
				t.Fatal(err)
			}
			if body := readAttemptBody(t, resp); body != payload {
				t.Fatalf("client body length = %d, want %d", len(body), len(payload))
			}
			if sample == nil || sample.Len() != tc.want || !strings.HasPrefix(payload, sample.String()) {
				t.Fatalf("sample = %v, want %d bytes", sample, tc.want)
			}
		})
	}

	t.Run("Claude event stream is not sampled", func(t *testing.T) {
		upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
			return attemptResponse(http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, "data: {}\n\n"), nil
		}}
		h := newAttemptHandler(upstream, nil)
		acc := &Account{ID: "claude-attempt", Type: AccountTypeClaude, AccessToken: "sk-ant-api03-attempt"}

		resp, sample, _, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/messages", body: `{"model":"claude-attempt","stream":true,"messages":[]}`})
		if err != nil {
			t.Fatal(err)
		}
		_ = readAttemptBody(t, resp)
		if sample != nil {
			t.Fatalf("sample = %q", sample.String())
		}
	})
}

func TestAccountAttemptTransportError(t *testing.T) {
	failure := errors.New("connection reset")
	upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
		return nil, failure
	}}
	h := newAttemptHandler(upstream, nil)
	acc := newAttemptCodexAccount(t)

	resp, sample, refreshFailed, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/responses", body: attemptResponsesBody})
	if resp != nil || sample != nil || refreshFailed {
		t.Fatalf("resp=%v sample=%v refresh_failed=%v", resp, sample, refreshFailed)
	}
	if !errors.Is(err, failure) {
		t.Fatalf("err = %v", err)
	}
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if acc.Penalty != 0.2 {
		t.Fatalf("penalty = %v", acc.Penalty)
	}
}

func TestAccountAttemptPinsRealtimeCall(t *testing.T) {
	upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
		header := http.Header{"Location": {"/v1/realtime/calls/rtc_attempt"}, "Content-Type": {"text/plain"}}
		return attemptResponse(http.StatusCreated, header, "v=0"), nil
	}}
	h := newAttemptHandler(upstream, nil)
	acc := newAttemptCodexAccount(t)

	resp, _, _, err := runAccountAttempt(t, h, acc, attemptCall{path: "/v1/realtime/calls", body: "v=0"})
	if err != nil {
		t.Fatal(err)
	}
	_ = readAttemptBody(t, resp)
	if resp.StatusCode != http.StatusOK || resp.Status != "200 OK" || resp.Header.Get("Content-Type") != "application/sdp" {
		t.Fatalf("status=%q content-type=%q", resp.Status, resp.Header.Get("Content-Type"))
	}
	h.pool.mu.Lock()
	pinned := h.pool.convPin[codexrequest.CallPinKey("rtc_attempt")]
	h.pool.mu.Unlock()
	if pinned != acc.ID {
		t.Fatalf("call pinned to %q", pinned)
	}
}
