package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"codex-pool-proxy/internal/wire"
)

func TestRetryAfterAuthFailureSendsRefreshedRequest(t *testing.T) {
	upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
		return attemptResponse(http.StatusOK, nil, `{"id":"retried"}`), nil
	}}
	refresh := &attemptRefresh{status: http.StatusOK, body: `{"access_token":"fresh-access"}`}
	h := newAttemptHandler(upstream, refresh)
	acc := newAttemptCodexAccount(t)
	attempt := newBuildAttempt(t, h, acc, "/v1/responses", attemptResponsesBody, wire.TranslateNone)
	first, err := attempt.buildUpstreamRequest()
	if err != nil {
		t.Fatal(err)
	}

	outReq, resp, refreshFailed, err := attempt.retryAfterAuthFailure(first, attemptResponse(http.StatusUnauthorized, nil, `{"error":"expired"}`))
	if err != nil {
		t.Fatal(err)
	}
	if outReq == first || outReq.Header.Get("Authorization") != "Bearer fresh-access" {
		t.Fatal("the retry did not send a rebuilt request")
	}
	if body := readAttemptBody(t, resp); resp.StatusCode != http.StatusOK || body != `{"id":"retried"}` || refreshFailed {
		t.Fatalf("status=%d body=%s refresh_failed=%v", resp.StatusCode, body, refreshFailed)
	}
	if upstream.count() != 1 || refresh.count() != 1 {
		t.Fatalf("upstream=%d refreshes=%d", upstream.count(), refresh.count())
	}
}

func TestRetryAfterAuthFailureRebuildError(t *testing.T) {
	upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
		return attemptResponse(http.StatusOK, nil, `{}`), nil
	}}
	h := newAttemptHandler(upstream, nil)
	// A Claude account without an OAuth token refreshes as a no-op, so the
	// rebuild runs and fails on the empty access token.
	acc := &Account{ID: "claude-retry", Type: AccountTypeClaude, RefreshToken: "refresh"}
	attempt := newBuildAttempt(t, h, acc, "/v1/messages", `{"model":"claude-retry","messages":[]}`, wire.TranslateNone)

	outReq, resp, refreshFailed, err := attempt.retryAfterAuthFailure(nil, attemptResponse(http.StatusUnauthorized, nil, `{}`))
	if err == nil || !strings.Contains(err.Error(), "empty access token") {
		t.Fatalf("err = %v", err)
	}
	if outReq != nil || resp != nil || refreshFailed || upstream.count() != 0 {
		t.Fatalf("out_req=%v resp=%v refresh_failed=%v upstream=%d", outReq, resp, refreshFailed, upstream.count())
	}
}

func TestRetryAfterAuthFailureTransportError(t *testing.T) {
	failure := errors.New("connection reset")
	upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
		return nil, failure
	}}
	h := newAttemptHandler(upstream, nil)
	acc := &Account{ID: "claude-retry", Type: AccountTypeClaude, AccessToken: "sk-ant-api03-retry", RefreshToken: "refresh"}
	attempt := newBuildAttempt(t, h, acc, "/v1/messages", `{"model":"claude-retry","messages":[]}`, wire.TranslateNone)

	outReq, resp, refreshFailed, err := attempt.retryAfterAuthFailure(nil, attemptResponse(http.StatusUnauthorized, nil, `{}`))
	if !errors.Is(err, failure) || outReq != nil || resp != nil || refreshFailed {
		t.Fatalf("err=%v out_req=%v resp=%v refresh_failed=%v", err, outReq, resp, refreshFailed)
	}
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if acc.Penalty != 0.2 {
		t.Fatalf("penalty = %v", acc.Penalty)
	}
}

func TestRetryAfterAuthFailureStillRejected(t *testing.T) {
	longError := `{"error":"` + strings.Repeat("r", 3000) + `"}`
	for _, tc := range []struct {
		name  string
		debug bool
		want  int
	}{
		{name: "full body", want: len(longError)},
		{name: "debug truncates the body", debug: true, want: 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &attemptUpstream{respond: func(int, *http.Request) (*http.Response, error) {
				return attemptResponse(http.StatusUnauthorized, nil, longError), nil
			}}
			h := newAttemptHandler(upstream, nil)
			h.cfg.debug.Store(tc.debug)
			acc := &Account{ID: "claude-retry", Type: AccountTypeClaude, AccessToken: "sk-ant-api03-retry", RefreshToken: "refresh"}
			attempt := newBuildAttempt(t, h, acc, "/v1/messages", `{"model":"claude-retry","messages":[]}`, wire.TranslateNone)

			_, resp, refreshFailed, err := attempt.retryAfterAuthFailure(nil, attemptResponse(http.StatusUnauthorized, nil, `{}`))
			if err != nil {
				t.Fatal(err)
			}
			body := readAttemptBody(t, resp)
			if resp.StatusCode != http.StatusUnauthorized || len(body) != tc.want || refreshFailed {
				t.Fatalf("status=%d body length=%d refresh_failed=%v", resp.StatusCode, len(body), refreshFailed)
			}
		})
	}
}
