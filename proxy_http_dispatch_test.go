package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-pool-proxy/internal/recenterrors"
	"codex-pool-proxy/internal/requestlog"
	"codex-pool-proxy/internal/routing"
	"codex-pool-proxy/internal/wire"
)

// dispatchReply is one scripted upstream answer for a Codex account.
type dispatchReply struct {
	status int
	body   string
	header http.Header
	err    error
	// block holds the answer until the request context ends.
	block bool
}

// dispatchFixture serves Codex accounts from scripted replies keyed by the
// ChatGPT account id, and records the order in which accounts were tried.
type dispatchFixture struct {
	handler  *proxyHandler
	mu       sync.Mutex
	hits     []string
	inflight []int64
	replies  map[string]dispatchReply
}

// dispatchCodexAccount builds a Codex account; a higher usage ranks it later.
func dispatchCodexAccount(id string, usage float64) *Account {
	return &Account{
		Type: AccountTypeCodex, ID: id, AccessToken: id + "-token", PlanType: "pro",
		codex: codexAccountState{AccountID: id},
		Usage: UsageSnapshot{SecondaryUsedPercent: usage},
	}
}

func newDispatchFixture(t *testing.T, accounts []*Account, replies map[string]dispatchReply) *dispatchFixture {
	t.Helper()
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	base, _ := url.Parse("https://chatgpt.com/backend-api")
	fx := &dispatchFixture{replies: replies}
	fx.handler = &proxyHandler{
		cfg: &config{
			maxAttempts:          3,
			maxInMemoryBodyBytes: 1024,
			requestTimeout:       5 * time.Second,
			disableRefresh:       true,
		},
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			accountID := req.Header.Get("ChatGPT-Account-ID")
			fx.mu.Lock()
			fx.hits = append(fx.hits, accountID)
			fx.inflight = append(fx.inflight, atomic.LoadInt64(&fx.handler.inflight))
			reply, ok := fx.replies[accountID]
			fx.mu.Unlock()
			if !ok {
				reply = dispatchReply{status: http.StatusOK, body: `{"ok":true}`}
			}
			if reply.block {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			if reply.err != nil {
				return nil, reply.err
			}
			header := http.Header{"Content-Type": []string{"application/json"}}
			for key, values := range reply.header {
				header[key] = values
			}
			return &http.Response{
				StatusCode: reply.status,
				Status:     fmt.Sprintf("%d %s", reply.status, http.StatusText(reply.status)),
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(reply.body)),
				Request:    req,
			}, nil
		}),
		refreshTransport: http.DefaultTransport,
		pool:             newPoolState(accounts, false),
		registry:         NewProviderRegistry(NewCodexProvider(base, base, base), NewClaudeProvider(base), NewGeminiProvider(base, base)),
		metrics:          newMetrics(),
		recent:           recenterrors.New(8),
		routeTraces:      newRouteTraceStore(64),
	}
	return fx
}

func (fx *dispatchFixture) send(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/backend-api/test", bytes.NewBufferString(`{"model":"gpt-5.5","input":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("test-secret", "dispatch-user"))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	testPoolServeHTTP(t, fx.handler, rr, req)
	return rr
}

func (fx *dispatchFixture) tried() string {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return strings.Join(fx.hits, ",")
}

const quotaRateLimitBody = `{"error":{"type":"rate_limit_error","message":"rate limit exceeded"}}`

func TestDispatchAllAttemptsFailWithServerErrors(t *testing.T) {
	fx := newDispatchFixture(t,
		[]*Account{dispatchCodexAccount("first", 0.1), dispatchCodexAccount("second", 0.5)},
		map[string]dispatchReply{
			"first":  {status: http.StatusInternalServerError, body: `{"error":"first down"}`},
			"second": {status: http.StatusInternalServerError, body: `{"error":"second down"}`},
		})
	rr := fx.send(t)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body = %q, want 502", rr.Code, rr.Body.String())
	}
	if got, want := rr.Body.String(), "upstream 500 Internal Server Error: {\"error\":\"second down\"}\n"; got != want {
		t.Fatalf("body = %q, want the last upstream error %q", got, want)
	}
	if got := fx.tried(); got != "first,second" {
		t.Fatalf("accounts tried = %q, want first,second", got)
	}
}

func TestDispatchAllAttemptsRateLimitedKeepsTooManyRequests(t *testing.T) {
	fx := newDispatchFixture(t,
		[]*Account{dispatchCodexAccount("first", 0.1), dispatchCodexAccount("second", 0.5)},
		map[string]dispatchReply{
			"first":  {status: http.StatusTooManyRequests, body: quotaRateLimitBody},
			"second": {status: http.StatusTooManyRequests, body: quotaRateLimitBody},
		})
	rr := fx.send(t)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d body = %q, want 429", rr.Code, rr.Body.String())
	}
	if got, want := rr.Body.String(), "upstream 429 Too Many Requests: "+quotaRateLimitBody+"\n"; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

// Only the last upstream status decides between 429 and 502.
func TestDispatchAllAttemptsFailUsesLastStatus(t *testing.T) {
	fx := newDispatchFixture(t,
		[]*Account{dispatchCodexAccount("first", 0.1), dispatchCodexAccount("second", 0.5)},
		map[string]dispatchReply{
			"first":  {status: http.StatusTooManyRequests, body: quotaRateLimitBody},
			"second": {status: http.StatusBadGateway, body: `{"error":"bad gateway"}`},
		})
	rr := fx.send(t)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body = %q, want 502 from the last attempt", rr.Code, rr.Body.String())
	}
	if got := fx.tried(); got != "first,second" {
		t.Fatalf("accounts tried = %q, want first,second", got)
	}
}

func TestDispatchAllAttemptsFailWithTransportErrors(t *testing.T) {
	fx := newDispatchFixture(t,
		[]*Account{dispatchCodexAccount("first", 0.1), dispatchCodexAccount("second", 0.5)},
		map[string]dispatchReply{
			"first":  {err: errors.New("first connection reset")},
			"second": {err: errors.New("second connection reset")},
		})
	rr := fx.send(t)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body = %q, want 502", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "second connection reset") {
		t.Fatalf("body = %q, want the last transport error", rr.Body.String())
	}
	if got := fx.tried(); got != "first,second" {
		t.Fatalf("accounts tried = %q, want first,second", got)
	}
}

func TestRespondAllAttemptsFailed(t *testing.T) {
	cases := []struct {
		name       string
		lastErr    error
		lastStatus int
		wantStatus int
		wantBody   string
	}{
		{"bad gateway by default", errors.New("upstream 500"), http.StatusInternalServerError, http.StatusBadGateway, "upstream 500\n"},
		{"too many requests kept", errors.New("upstream 429"), http.StatusTooManyRequests, http.StatusTooManyRequests, "upstream 429\n"},
		{"no status seen", errors.New("dial failed"), 0, http.StatusBadGateway, "dial failed\n"},
		{"no error recorded", nil, 0, http.StatusBadGateway, "all attempts failed\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			respondAllAttemptsFailed(context.Background(), rr, tc.lastErr, tc.lastStatus)
			if rr.Code != tc.wantStatus || rr.Body.String() != tc.wantBody {
				t.Fatalf("got %d %q, want %d %q", rr.Code, rr.Body.String(), tc.wantStatus, tc.wantBody)
			}
		})
	}
}

func TestRespondAllAttemptsFailedSkipsGoneClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rr := httptest.NewRecorder()
	respondAllAttemptsFailed(ctx, rr, errors.New("upstream 500"), http.StatusInternalServerError)
	if rr.Body.Len() != 0 || rr.Header().Get("Content-Type") != "" {
		t.Fatalf("a gone client must get no answer, got %d %q", rr.Code, rr.Body.String())
	}
}

func (fx *dispatchFixture) trace(t *testing.T, rr *httptest.ResponseRecorder) *RouteTrace {
	t.Helper()
	reqID := rr.Header().Get("X-Pool-Request-Id")
	trace, ok := fx.handler.routeTraces.Get(reqID)
	if !ok {
		t.Fatalf("no route trace for request id %q", reqID)
	}
	return trace
}

// The stored trace describes the last attempt only.
func TestDispatchRouteTraceDescribesServedAttempt(t *testing.T) {
	fx := newDispatchFixture(t,
		[]*Account{dispatchCodexAccount("first", 0.1), dispatchCodexAccount("second", 0.5)},
		map[string]dispatchReply{"first": {err: errors.New("first connection reset")}})
	rr := fx.send(t)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %q", rr.Code, rr.Body.String())
	}
	trace := fx.trace(t, rr)
	if trace.AccountID != "second" || trace.Attempts != 2 || trace.StatusCode != http.StatusOK || trace.Error != "" {
		t.Fatalf("trace account=%q attempts=%d status=%d error=%q, want second/2/200/none",
			trace.AccountID, trace.Attempts, trace.StatusCode, trace.Error)
	}
	if trace.Selected != (RouteTarget{Provider: "codex", Model: "gpt-5.5"}) {
		t.Fatalf("selected = %+v", trace.Selected)
	}
	if trace.Policy == "" || trace.CircuitState == "" || trace.UserID == "" || trace.Timestamp.IsZero() {
		t.Fatalf("trace policy=%q circuit=%q user=%q timestamp=%s", trace.Policy, trace.CircuitState, trace.UserID, trace.Timestamp)
	}
	headers := rr.Header()
	if headers.Get("X-Pool-Attempt") != "2" || headers.Get("X-Pool-Provider") != "codex" ||
		headers.Get("X-Pool-Model") != "gpt-5.5" || headers.Get("X-Pool-Route") != trace.Policy ||
		headers.Get("X-Pool-Circuit-State") != trace.CircuitState || headers.Get("X-Pool-Reason") == "" {
		t.Fatalf("route headers = %v", headers)
	}
}

func TestDispatchRouteTraceKeepsFailedAttemptError(t *testing.T) {
	fx := newDispatchFixture(t,
		[]*Account{dispatchCodexAccount("first", 0.1), dispatchCodexAccount("second", 0.5)},
		map[string]dispatchReply{
			"first":  {err: errors.New("first connection reset")},
			"second": {err: errors.New("second connection reset")},
		})
	rr := fx.send(t)
	trace := fx.trace(t, rr)
	if trace.AccountID != "second" || trace.Attempts != 2 || trace.StatusCode != 0 ||
		!strings.Contains(trace.Error, "second connection reset") {
		t.Fatalf("trace account=%q attempts=%d status=%d error=%q", trace.AccountID, trace.Attempts, trace.StatusCode, trace.Error)
	}
}

func TestDispatchRouteTraceRecordsUpstreamStatus(t *testing.T) {
	fx := newDispatchFixture(t,
		[]*Account{dispatchCodexAccount("only", 0.1)},
		map[string]dispatchReply{"only": {status: http.StatusServiceUnavailable, body: `{"error":"busy"}`}})
	rr := fx.send(t)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body = %q", rr.Code, rr.Body.String())
	}
	trace := fx.trace(t, rr)
	if trace.AccountID != "only" || trace.Attempts != 1 || trace.StatusCode != http.StatusServiceUnavailable || trace.Error != "" {
		t.Fatalf("trace account=%q attempts=%d status=%d error=%q", trace.AccountID, trace.Attempts, trace.StatusCode, trace.Error)
	}
}

func newDispatchTraceHandler(accounts ...*Account) *proxyHandler {
	return &proxyHandler{
		cfg:         &config{},
		pool:        newPoolState(accounts, false),
		routeTraces: newRouteTraceStore(8),
		metrics:     newMetrics(),
	}
}

func dispatchTraceInputs(reqID string) proxyHTTPDispatch {
	return proxyHTTPDispatch{response: proxyHTTPResponse{
		accountType: AccountTypeCodex, requestID: reqID, userID: "trace-user", originIP: "203.0.113.9",
		model: "gpt-5.5", runtime: requestlog.System(), startedAt: time.Now().Add(-50 * time.Millisecond),
	}}
}

func TestStartDispatchRouteTraceRecordsSelection(t *testing.T) {
	acc := dispatchCodexAccount("picked", 0.1)
	h := newDispatchTraceHandler(acc)
	inputs := dispatchTraceInputs("req-trace")
	selection := routeSelection{Policy: "balanced", Reasons: []string{"affinity", "quota_headroom"}, Score: 0.4}
	w := httptest.NewRecorder()

	trace := h.startDispatchRouteTrace(w, inputs, selection, acc, 3)

	stored, ok := h.routeTraces.Get("req-trace")
	if !ok || stored != trace {
		t.Fatalf("trace was not recorded under its request id")
	}
	if trace.AccountID != "picked" || trace.Attempts != 3 || trace.Policy != "balanced" || trace.Score != 0.4 ||
		trace.UserID != "trace-user" || trace.ClientIP != "203.0.113.9" || trace.Selected.Model != "gpt-5.5" {
		t.Fatalf("trace = %+v", trace)
	}
	if trace.Experiment != "" || trace.Transition != nil {
		t.Fatalf("unexpected experiment %q or transition %+v", trace.Experiment, trace.Transition)
	}
	headers := w.Header()
	if headers.Get("X-Pool-Reason") != "quota_headroom" || headers.Get("X-Pool-Attempt") != "3" ||
		headers.Get("X-Pool-Route") != "balanced" || headers.Get("X-Pool-Request-Id") != "req-trace" ||
		headers.Get("X-Pool-Circuit-State") != trace.CircuitState || trace.CircuitState == "" {
		t.Fatalf("headers = %v", headers)
	}
}

// A pool auto decision replaces the policy and score and leads the reasons,
// while the reason header keeps the account selection's own reason.
func TestStartDispatchRouteTraceAnnotatesAutoDecisionAndExperiment(t *testing.T) {
	acc := dispatchCodexAccount("picked", 0.1)
	h := newDispatchTraceHandler(acc)
	inputs := dispatchTraceInputs("req-auto")
	inputs.autoDecision = &AutoDecision{Profile: "fast", Explanation: []string{"lowest latency"}, Score: 0.9}
	inputs.experiment = &experimentAssignment{Name: "canary", Variant: "candidate"}
	w := httptest.NewRecorder()

	trace := h.startDispatchRouteTrace(w, inputs, routeSelection{Policy: "balanced", Reasons: []string{"quota_headroom"}, Score: 0.4}, acc, 1)

	if trace.Policy != "pool_auto:fast" || trace.Score != 0.9 || strings.Join(trace.Reasons, ",") != "lowest latency,quota_headroom" {
		t.Fatalf("policy=%q score=%v reasons=%v", trace.Policy, trace.Score, trace.Reasons)
	}
	if trace.Experiment != "canary" || trace.Variant != "candidate" {
		t.Fatalf("experiment=%q variant=%q", trace.Experiment, trace.Variant)
	}
	if w.Header().Get("X-Pool-Route") != "pool_auto:fast" || w.Header().Get("X-Pool-Reason") != "quota_headroom" {
		t.Fatalf("headers = %v", w.Header())
	}
}

func TestStartDispatchRouteTraceDefaultsReason(t *testing.T) {
	acc := dispatchCodexAccount("picked", 0.1)
	h := newDispatchTraceHandler(acc)
	w := httptest.NewRecorder()
	h.startDispatchRouteTrace(w, dispatchTraceInputs("req-reason"), routeSelection{Policy: "balanced"}, acc, 1)
	if got := w.Header().Get("X-Pool-Reason"); got != "balanced" {
		t.Fatalf("X-Pool-Reason = %q, want balanced", got)
	}
}

func TestFinishDispatchRouteTraceRecordsStatus(t *testing.T) {
	acc := dispatchCodexAccount("picked", 0.1)
	h := newDispatchTraceHandler(acc)
	inputs := dispatchTraceInputs("req-status")
	trace := &RouteTrace{RequestID: "req-status", AccountID: acc.ID}

	h.finishDispatchRouteTrace(trace, inputs.response, acc, 1, &http.Response{StatusCode: http.StatusServiceUnavailable}, nil)

	if trace.StatusCode != http.StatusServiceUnavailable || trace.Error != "" || trace.DurationMs < 50 {
		t.Fatalf("trace status=%d error=%q duration=%v", trace.StatusCode, trace.Error, trace.DurationMs)
	}
	if stored, ok := h.routeTraces.Get("req-status"); !ok || stored != trace {
		t.Fatal("finished trace was not recorded")
	}
}

func TestFinishDispatchRouteTraceRecordsError(t *testing.T) {
	acc := dispatchCodexAccount("picked", 0.1)
	h := newDispatchTraceHandler(acc)
	inputs := dispatchTraceInputs("req-error")
	trace := &RouteTrace{RequestID: "req-error", AccountID: acc.ID}

	h.finishDispatchRouteTrace(trace, inputs.response, acc, 2, nil, errors.New("connection reset"))

	if trace.StatusCode != 0 || trace.Error != "connection reset" || trace.DurationMs < 50 {
		t.Fatalf("trace status=%d error=%q duration=%v", trace.StatusCode, trace.Error, trace.DurationMs)
	}
}

func accountPenalty(acc *Account) float64 {
	acc.mu.Lock()
	defer acc.mu.Unlock()
	return acc.Penalty
}

func accountDead(acc *Account) bool {
	acc.mu.Lock()
	defer acc.mu.Unlock()
	return acc.Dead
}

func assertPenalty(t *testing.T, acc *Account, want float64) {
	t.Helper()
	if got := accountPenalty(acc); got < want-1e-9 || got > want+1e-9 {
		t.Fatalf("account %s penalty = %v, want %v", acc.ID, got, want)
	}
}

func twoDispatchAccounts() (*Account, *Account) {
	return dispatchCodexAccount("first", 0.1), dispatchCodexAccount("second", 0.5)
}

// failoverCase runs one scripted first-account error and expects the second
// account to serve the request.
func failoverCase(t *testing.T, first dispatchReply) (*dispatchFixture, *Account) {
	t.Helper()
	a, b := twoDispatchAccounts()
	fx := newDispatchFixture(t, []*Account{a, b}, map[string]dispatchReply{"first": first})
	rr := fx.send(t)
	if rr.Code != http.StatusOK || rr.Body.String() != `{"ok":true}` {
		t.Fatalf("status = %d body = %q, want the second account's answer", rr.Code, rr.Body.String())
	}
	if got := fx.tried(); got != "first,second" {
		t.Fatalf("accounts tried = %q, want first,second", got)
	}
	return fx, a
}

// relayCase runs one scripted first-account error and expects it to reach the
// client unchanged, without trying another account.
func relayCase(t *testing.T, first dispatchReply) (*dispatchFixture, *Account) {
	t.Helper()
	a, b := twoDispatchAccounts()
	fx := newDispatchFixture(t, []*Account{a, b}, map[string]dispatchReply{"first": first})
	rr := fx.send(t)
	if rr.Code != first.status || rr.Body.String() != first.body {
		t.Fatalf("status = %d body = %q, want the upstream %d %q relayed", rr.Code, rr.Body.String(), first.status, first.body)
	}
	if got := fx.tried(); got != "first" {
		t.Fatalf("accounts tried = %q, want first only", got)
	}
	return fx, a
}

func TestDispatchFailsOverOnServerError(t *testing.T) {
	_, first := failoverCase(t, dispatchReply{status: http.StatusInternalServerError, body: `{"error":"boom"}`})
	assertPenalty(t, first, 0.3)
}

func TestDispatchFailsOverOnQuotaRateLimit(t *testing.T) {
	_, first := failoverCase(t, dispatchReply{status: http.StatusTooManyRequests, body: quotaRateLimitBody, header: http.Header{"Retry-After": []string{"120"}}})
	assertPenalty(t, first, 0.2)
	first.mu.Lock()
	until := first.RateLimitUntil
	first.mu.Unlock()
	if until.Before(time.Now().Add(100 * time.Second)) {
		t.Fatalf("rate limited account cooldown ends at %s, want about two minutes from now", until)
	}
}

// A 429 whose body does not name a rate or quota limit is relayed as is:
// no cooldown and no other account. This includes the Codex
// usage_limit_reached answer.
func TestDispatchRelaysUnrecognizedRateLimit(t *testing.T) {
	_, first := relayCase(t, dispatchReply{status: http.StatusTooManyRequests,
		body: `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`})
	first.mu.Lock()
	until := first.RateLimitUntil
	first.mu.Unlock()
	if !until.IsZero() {
		t.Fatalf("relayed 429 cooled the account until %s", until)
	}
	assertPenalty(t, first, 0)
}

func TestDispatchRelaysInvalidRequest(t *testing.T) {
	relayCase(t, dispatchReply{status: http.StatusBadRequest, body: `{"error":{"message":"bad input"}}`})
}

func TestDispatchRelaysItemReferenceNotFound(t *testing.T) {
	_, first := relayCase(t, dispatchReply{status: http.StatusNotFound,
		body: `{"error":{"message":"Item with id 'rs_1' not found. Items are not persisted when store is false."}}`})
	assertPenalty(t, first, 0)
}

func TestDispatchRelaysVoiceAccessDenied(t *testing.T) {
	relayCase(t, dispatchReply{status: http.StatusForbidden, body: `{"error":{"message":"Voice session access denied"}}`})
}

func TestDispatchFailsOverOnPlainNotFound(t *testing.T) {
	_, first := failoverCase(t, dispatchReply{status: http.StatusNotFound, body: `{"error":"missing"}`})
	assertPenalty(t, first, 0.1)
}

func TestDispatchFailsOverOnUnavailableModel(t *testing.T) {
	_, first := failoverCase(t, dispatchReply{status: http.StatusBadRequest, body: `{"error":{"code":"model_not_found"}}`})
	assertPenalty(t, first, 0.1)
}

func TestDispatchFailsOverOnCloudflareChallengeAsTransient(t *testing.T) {
	_, first := failoverCase(t, dispatchReply{status: http.StatusForbidden, body: "<html>challenge</html>",
		header: http.Header{"Cf-Mitigated": []string{"challenge"}}})
	assertPenalty(t, first, 0.3)
}

func TestDispatchFailsOverOnCodexAuthFailure(t *testing.T) {
	_, first := failoverCase(t, dispatchReply{status: http.StatusUnauthorized, body: `{"error":"expired"}`})
	assertPenalty(t, first, 0.2)
	if accountDead(first) {
		t.Fatal("a proxied Codex 401 must not retire the account")
	}
}

func TestDispatchMarksDeactivatedWorkspaceDead(t *testing.T) {
	_, first := failoverCase(t, dispatchReply{status: http.StatusPaymentRequired, body: `{"error":{"code":"deactivated_workspace"}}`})
	if !accountDead(first) {
		t.Fatal("deactivated workspace did not mark the account dead")
	}
	assertPenalty(t, first, 100)
}

func TestDispatchFailsOverOnOtherPaymentError(t *testing.T) {
	_, first := failoverCase(t, dispatchReply{status: http.StatusPaymentRequired, body: `{"error":"payment needed later"}`})
	assertPenalty(t, first, 50)
	if accountDead(first) {
		t.Fatal("a plain payment error must not retire the account")
	}
}

func newClassifyHandler(accounts ...*Account) *proxyHandler {
	base, _ := url.Parse("https://upstream.example")
	return &proxyHandler{
		cfg:      &config{},
		pool:     newPoolState(accounts, false),
		registry: NewProviderRegistry(NewCodexProvider(base, base, base), NewClaudeProvider(base), NewGeminiProvider(base, base)),
		metrics:  newMetrics(),
		recent:   recenterrors.New(8),
	}
}

func classifyInputs(h *proxyHandler, accountType AccountType) proxyHTTPDispatch {
	return proxyHTTPDispatch{response: proxyHTTPResponse{
		provider: h.registry.ForType(accountType), accountType: accountType,
		requestID: "req-classify", model: "gpt-5.5",
	}}
}

func upstreamAnswer(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func readAnswer(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestClassifyUpstreamResponseKeepsSuccess(t *testing.T) {
	acc := dispatchCodexAccount("ok", 0.1)
	h := newClassifyHandler(acc)
	resp := upstreamAnswer(http.StatusOK, `{"ok":true}`)
	verdict := h.classifyUpstreamResponse(resp, acc, classifyInputs(h, AccountTypeCodex), RequestCapabilities{}, 1, 2, false)
	if verdict != (upstreamResponseVerdict{}) {
		t.Fatalf("verdict = %+v, want none", verdict)
	}
	if got := readAnswer(t, resp); got != `{"ok":true}` {
		t.Fatalf("success body = %q", got)
	}
}

func TestClassifyUpstreamResponseRetriesServerError(t *testing.T) {
	acc := dispatchCodexAccount("busy", 0.1)
	h := newClassifyHandler(acc)
	verdict := h.classifyUpstreamResponse(upstreamAnswer(http.StatusBadGateway, `{"error":"down"}`), acc, classifyInputs(h, AccountTypeCodex), RequestCapabilities{}, 1, 2, false)
	if !verdict.retry || verdict.cyberRetry || verdict.err == nil || verdict.err.Error() != `upstream 502 Bad Gateway: {"error":"down"}` {
		t.Fatalf("verdict = %+v", verdict)
	}
	assertPenalty(t, acc, 0.3)

	verdict = h.classifyUpstreamResponse(upstreamAnswer(http.StatusServiceUnavailable, ""), acc, classifyInputs(h, AccountTypeCodex), RequestCapabilities{}, 2, 2, false)
	if !verdict.retry || verdict.err.Error() != "upstream 503 Service Unavailable" {
		t.Fatalf("empty body verdict = %+v", verdict)
	}
}

func TestClassifyUpstreamResponseAsksForCyberAccessAccount(t *testing.T) {
	acc := dispatchCodexAccount("ordinary", 0.1)
	h := newClassifyHandler(acc)
	body := `{"error":{"code":"cyber_policy","message":"blocked"}}`
	verdict := h.classifyUpstreamResponse(upstreamAnswer(http.StatusBadRequest, body), acc, classifyInputs(h, AccountTypeCodex), RequestCapabilities{}, 1, 2, false)
	if !verdict.retry || !verdict.cyberRetry || !strings.Contains(verdict.err.Error(), "from non-cyber-access account ordinary") {
		t.Fatalf("verdict = %+v", verdict)
	}
	if got := h.metrics.cyberPolicy[cyberPolicyKey{account: "ordinary", action: "retry_4xx"}]; got != 1 {
		t.Fatalf("cyber policy retries counted = %d, want 1", got)
	}

	cyber := dispatchCodexAccount("cyber", 0.1)
	cyber.codex.CyberAccess = true
	resp := upstreamAnswer(http.StatusBadRequest, body)
	verdict = h.classifyUpstreamResponse(resp, cyber, classifyInputs(h, AccountTypeCodex), RequestCapabilities{}, 2, 2, false)
	if verdict != (upstreamResponseVerdict{}) {
		t.Fatalf("a cyber_access account's rejection must reach the client, verdict = %+v", verdict)
	}
	if got := readAnswer(t, resp); got != body {
		t.Fatalf("relayed body = %q, want %q", got, body)
	}
}

// Only the first 2048 bytes of an upstream error are kept for the client.
func TestClassifyUpstreamResponseTruncatesRelayedError(t *testing.T) {
	acc := dispatchCodexAccount("ok", 0.1)
	h := newClassifyHandler(acc)
	body := `{"error":"` + strings.Repeat("x", 4096) + `"}`
	resp := upstreamAnswer(http.StatusBadRequest, body)
	verdict := h.classifyUpstreamResponse(resp, acc, classifyInputs(h, AccountTypeCodex), RequestCapabilities{}, 1, 1, false)
	if verdict.retry {
		t.Fatalf("verdict = %+v", verdict)
	}
	if got := readAnswer(t, resp); got != body[:2048] {
		t.Fatalf("relayed %d bytes, want the first 2048", len(got))
	}
}

func TestClassifyUpstreamResponseTranslatesErrorForClaudeClients(t *testing.T) {
	acc := dispatchCodexAccount("ok", 0.1)
	h := newClassifyHandler(acc)
	inputs := classifyInputs(h, AccountTypeCodex)
	inputs.response.translation = wire.TranslateClaudeToResponses
	inputs.sourceFormat, inputs.targetFormat = wire.FormatClaude, wire.FormatOpenAI
	resp := upstreamAnswer(http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"bad input"}}`)
	if verdict := h.classifyUpstreamResponse(resp, acc, inputs, RequestCapabilities{}, 1, 1, false); verdict.retry {
		t.Fatalf("verdict = %+v", verdict)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(readAnswer(t, resp)), &decoded); err != nil {
		t.Fatal(err)
	}
	errObj, _ := decoded["error"].(map[string]any)
	if decoded["type"] != "error" || errObj["message"] != "bad input" {
		t.Fatalf("translated error = %v", decoded)
	}
}

func TestClassifyUpstreamResponseDisablesClaudeOrganization(t *testing.T) {
	acc := &Account{Type: AccountTypeClaude, ID: "claude-org", AccessToken: "sk-ant-oat-test"}
	h := newClassifyHandler(acc)
	verdict := h.classifyUpstreamResponse(upstreamAnswer(http.StatusForbidden, `{"error":{"message":"This organization has been disabled."}}`), acc, classifyInputs(h, AccountTypeClaude), RequestCapabilities{}, 1, 2, false)
	if !verdict.retry || verdict.err.Error() != "claude organization disabled for account claude-org" {
		t.Fatalf("verdict = %+v", verdict)
	}
	acc.mu.Lock()
	disabled, needsLogin := acc.Disabled, acc.NeedsLogin
	acc.mu.Unlock()
	if !disabled || !needsLogin {
		t.Fatalf("disabled=%v needsLogin=%v, want the account retired", disabled, needsLogin)
	}
}

func TestClassifyUpstreamResponseRetiresAccountAfterFailedRefresh(t *testing.T) {
	acc := &Account{Type: AccountTypeClaude, ID: "claude-auth", AccessToken: "sk-ant-oat-test"}
	h := newClassifyHandler(acc)
	verdict := h.classifyUpstreamResponse(upstreamAnswer(http.StatusUnauthorized, `{"error":"expired"}`), acc, classifyInputs(h, AccountTypeClaude), RequestCapabilities{}, 1, 2, true)
	if !verdict.retry {
		t.Fatalf("verdict = %+v", verdict)
	}
	if !accountDead(acc) {
		t.Fatal("a failed refresh after 401 must mark the account dead")
	}
	assertPenalty(t, acc, 1)
}

// dispatch calls dispatchProxyHTTP directly for a Codex request, so a test can
// set dispatch inputs that the handler derives elsewhere.
func (fx *dispatchFixture) dispatch(t *testing.T, model string, adjust func(*proxyHTTPDispatch)) *httptest.ResponseRecorder {
	t.Helper()
	return fx.dispatchWithContext(t, context.Background(), model, adjust)
}

func (fx *dispatchFixture) dispatchWithContext(t *testing.T, parent context.Context, model string, adjust func(*proxyHTTPDispatch)) *httptest.ResponseRecorder {
	t.Helper()
	base, _ := url.Parse("https://chatgpt.com/backend-api")
	body := []byte(`{"model":"` + model + `","input":"hi"}`)
	r := httptest.NewRequest(http.MethodPost, "/backend-api/test", bytes.NewReader(body))
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	inputs := proxyHTTPDispatch{body: body, baseURL: base, response: proxyHTTPResponse{
		provider: fx.handler.registry.ForType(AccountTypeCodex), accountType: AccountTypeCodex,
		requestID: "req-direct", userID: "direct-user", model: model,
		runtime: requestlog.System(), startedAt: time.Now(),
	}}
	if adjust != nil {
		adjust(&inputs)
	}
	rr := httptest.NewRecorder()
	fx.handler.dispatchProxyHTTP(ctx, cancel, rr, r.WithContext(ctx), inputs)
	return rr
}

func coolingCodexAccount(id string, usage float64, cooldown time.Duration) *Account {
	acc := dispatchCodexAccount(id, usage)
	acc.RateLimitUntil = time.Now().Add(cooldown)
	return acc
}

func TestDispatchWithoutAccountsOfTypeAnswersNoLiveAccounts(t *testing.T) {
	claude := &Account{Type: AccountTypeClaude, ID: "claude", AccessToken: "sk-ant-api-test"}
	fx := newDispatchFixture(t, []*Account{claude}, nil)
	rr := fx.dispatch(t, "gpt-5.5", nil)
	if rr.Code != http.StatusServiceUnavailable || rr.Body.String() != "no live codex accounts\n" {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}

	rr = fx.dispatch(t, "gpt-5.3-codex-spark", nil)
	if rr.Code != http.StatusServiceUnavailable || rr.Body.String() != "no live codex pro accounts for model gpt-5.3-codex-spark\n" {
		t.Fatalf("plan-bound model: got %d %q", rr.Code, rr.Body.String())
	}
}

// When no account is left after a failure, the last error is answered as 503.
func TestDispatchAnswersLastErrorWhenAccountsRunOut(t *testing.T) {
	claude := &Account{Type: AccountTypeClaude, ID: "claude", AccessToken: "sk-ant-api-test"}
	fx := newDispatchFixture(t, []*Account{dispatchCodexAccount("only", 0.1), claude},
		map[string]dispatchReply{"only": {status: http.StatusInternalServerError, body: `{"error":"down"}`}})
	rr := fx.dispatch(t, "gpt-5.5", nil)
	if rr.Code != http.StatusServiceUnavailable || rr.Body.String() != "upstream 500 Internal Server Error: {\"error\":\"down\"}\n" {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if got := fx.tried(); got != "only" {
		t.Fatalf("accounts tried = %q", got)
	}
}

func TestDispatchRejectsLongCooldown(t *testing.T) {
	fx := newDispatchFixture(t, []*Account{coolingCodexAccount("cooling", 0.1, 30*time.Second)}, nil)
	start := time.Now()
	rr := fx.dispatch(t, "gpt-5.5", nil)
	if rr.Code != http.StatusTooManyRequests || !strings.Contains(rr.Body.String(), "provider_rate_limited") {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After = %q, want 30", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a long cooldown was waited for (%s)", elapsed)
	}
	if got := fx.tried(); got != "" {
		t.Fatalf("accounts tried = %q, want none", got)
	}
}

func TestDispatchWaitsForShortCooldown(t *testing.T) {
	fx := newDispatchFixture(t, []*Account{
		coolingCodexAccount("first", 0.1, 200*time.Millisecond),
		coolingCodexAccount("second", 0.5, 200*time.Millisecond),
	}, nil)
	start := time.Now()
	rr := fx.dispatch(t, "gpt-5.5", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("request was not held for the cooldown (%s)", elapsed)
	}
	if got := fx.tried(); got != "first" {
		t.Fatalf("accounts tried = %q, want first", got)
	}
}

// The cooldown hold uses up an attempt, so a pool with one account answers
// "all attempts failed" after waiting instead of retrying it.
func TestDispatchShortCooldownOnSingleAccountUsesItsOnlyAttempt(t *testing.T) {
	fx := newDispatchFixture(t, []*Account{coolingCodexAccount("only", 0.1, 150*time.Millisecond)}, nil)
	start := time.Now()
	rr := fx.dispatch(t, "gpt-5.5", nil)
	if rr.Code != http.StatusBadGateway || rr.Body.String() != "all attempts failed\n" {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("request was not held for the cooldown (%s)", elapsed)
	}
	if got := fx.tried(); got != "" {
		t.Fatalf("accounts tried = %q, want none", got)
	}
}

// Shadow account restrictions are hard exclusions: they survive the fresh
// exclude set that follows a cooldown hold.
func TestDispatchHardExclusionSurvivesCooldownReset(t *testing.T) {
	preferred := dispatchCodexAccount("preferred", 0.1)
	allowed := coolingCodexAccount("allowed", 0.5, 200*time.Millisecond)
	fx := newDispatchFixture(t, []*Account{preferred, allowed}, nil)
	fx.handler.trafficShadow = &trafficShadowRuntime{}
	rr := fx.dispatch(t, "gpt-5.5", func(inputs *proxyHTTPDispatch) {
		inputs.internalShadow = true
		inputs.shadowAccounts = []string{"allowed"}
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if got := fx.tried(); got != "allowed" {
		t.Fatalf("accounts tried = %q, want only the allowed shadow account", got)
	}
}

func capacityResponse() proxyHTTPResponse {
	return proxyHTTPResponse{accountType: AccountTypeCodex, requestID: "req-capacity", userID: "capacity-user", model: "gpt-5.5"}
}

func TestWaitForDispatchCapacityAnswersMissingAccounts(t *testing.T) {
	h := newDispatchFixture(t, nil, nil).handler
	rr := httptest.NewRecorder()
	if got := h.waitForDispatchCapacity(context.Background(), rr, capacityResponse(), map[string]bool{}, "", 0, nil); got != dispatchCapacityAnswered {
		t.Fatalf("outcome = %v", got)
	}
	if rr.Code != http.StatusServiceUnavailable || rr.Body.String() != "no live codex accounts\n" {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	h.waitForDispatchCapacity(context.Background(), rr, capacityResponse(), map[string]bool{}, "", 0, errors.New("upstream 500"))
	if rr.Code != http.StatusServiceUnavailable || rr.Body.String() != "upstream 500\n" {
		t.Fatalf("last error: got %d %q", rr.Code, rr.Body.String())
	}
}

func TestWaitForDispatchCapacityHoldsForShortCooldown(t *testing.T) {
	h := newDispatchFixture(t, []*Account{coolingCodexAccount("cooling", 0.1, 120*time.Millisecond)}, nil).handler
	rr := httptest.NewRecorder()
	start := time.Now()
	if got := h.waitForDispatchCapacity(context.Background(), rr, capacityResponse(), map[string]bool{}, "", 0, nil); got != dispatchCapacityCooled {
		t.Fatalf("outcome = %v, want cooled", got)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("returned after %s, before the cooldown ended", elapsed)
	}
	if rr.Body.Len() != 0 {
		t.Fatalf("a cooldown hold must not answer, got %q", rr.Body.String())
	}
}

func TestWaitForDispatchCapacityIgnoresHardExcludedCooldown(t *testing.T) {
	h := newDispatchFixture(t, []*Account{coolingCodexAccount("cooling", 0.1, 5*time.Second)}, nil).handler
	rr := httptest.NewRecorder()
	start := time.Now()
	if got := h.waitForDispatchCapacity(context.Background(), rr, capacityResponse(), map[string]bool{"cooling": true}, "", 0, nil); got != dispatchCapacityAnswered {
		t.Fatalf("outcome = %v", got)
	}
	if elapsed := time.Since(start); elapsed > time.Second || rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d after %s, want an immediate 503", rr.Code, elapsed)
	}
}

// A client that goes away during the cooldown hold still gets the 503 write.
func TestWaitForDispatchCapacityAnswersAfterCanceledHold(t *testing.T) {
	h := newDispatchFixture(t, []*Account{coolingCodexAccount("cooling", 0.1, 5*time.Second)}, nil).handler
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	rr := httptest.NewRecorder()
	if got := h.waitForDispatchCapacity(ctx, rr, capacityResponse(), map[string]bool{}, "", 0, nil); got != dispatchCapacityAnswered {
		t.Fatalf("outcome = %v", got)
	}
	if rr.Code != http.StatusServiceUnavailable || rr.Body.String() != "no live codex accounts\n" {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
}

func TestWaitForDispatchCapacityRejectsLongCooldown(t *testing.T) {
	h := newDispatchFixture(t, []*Account{coolingCodexAccount("cooling", 0.1, 20*time.Second)}, nil).handler
	rr := httptest.NewRecorder()
	if got := h.waitForDispatchCapacity(context.Background(), rr, capacityResponse(), map[string]bool{}, "", 0, nil); got != dispatchCapacityAnswered {
		t.Fatalf("outcome = %v", got)
	}
	if rr.Code != http.StatusTooManyRequests || !strings.Contains(rr.Body.String(), "provider_rate_limited") || rr.Header().Get("Retry-After") != "20" {
		t.Fatalf("got %d %q retry-after=%q", rr.Code, rr.Body.String(), rr.Header().Get("Retry-After"))
	}
}

func TestWaitForDispatchCapacityHoldsForUsageReset(t *testing.T) {
	account := exhaustedCodexAccount("exhausted", 0.96, 300*time.Millisecond)
	h := newDispatchFixture(t, []*Account{account}, nil).handler
	h.cfg.exhaustionWait = 2 * time.Second
	recoverExhaustedAccountAfter(t, account, 80*time.Millisecond)
	rr := httptest.NewRecorder()
	if got := h.waitForDispatchCapacity(context.Background(), rr, capacityResponse(), map[string]bool{}, "", 0, nil); got != dispatchCapacityUsageReset {
		t.Fatalf("outcome = %v, want usage reset (body %q)", got, rr.Body.String())
	}
	if rr.Body.Len() != 0 {
		t.Fatalf("a usage hold must not answer, got %q", rr.Body.String())
	}
}

// After three usage holds the request is answered instead of held again.
func TestWaitForDispatchCapacityStopsAfterThreeUsageHolds(t *testing.T) {
	account := exhaustedCodexAccount("exhausted", 0.96, 300*time.Millisecond)
	h := newDispatchFixture(t, []*Account{account}, nil).handler
	h.cfg.exhaustionWait = 2 * time.Second
	rr := httptest.NewRecorder()
	start := time.Now()
	if got := h.waitForDispatchCapacity(context.Background(), rr, capacityResponse(), map[string]bool{}, "", 3, nil); got != dispatchCapacityAnswered {
		t.Fatalf("outcome = %v", got)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond || rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d after %s, want an immediate 503", rr.Code, elapsed)
	}
}

func TestDispatchCountsInflightOnlyDuringAttempts(t *testing.T) {
	a, b := twoDispatchAccounts()
	fx := newDispatchFixture(t, []*Account{a, b}, map[string]dispatchReply{"first": {status: http.StatusInternalServerError, body: `{"error":"down"}`}})
	if rr := fx.dispatch(t, "gpt-5.5", nil); rr.Code != http.StatusOK {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	fx.mu.Lock()
	during := fmt.Sprint(fx.inflight)
	fx.mu.Unlock()
	if during != "[1 1]" {
		t.Fatalf("inflight during attempts = %s, want [1 1]", during)
	}
	if atomic.LoadInt64(&fx.handler.inflight) != 0 || atomic.LoadInt64(&a.Inflight) != 0 || atomic.LoadInt64(&b.Inflight) != 0 {
		t.Fatalf("inflight after dispatch: handler=%d first=%d second=%d", fx.handler.inflight, a.Inflight, b.Inflight)
	}
}

// A client that goes away during an attempt ends the dispatch without an
// answer and without trying another account.
func TestDispatchStopsWhenClientGoesAway(t *testing.T) {
	a, b := twoDispatchAccounts()
	fx := newDispatchFixture(t, []*Account{a, b}, map[string]dispatchReply{"first": {block: true}})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	rr := fx.dispatchWithContext(t, ctx, "gpt-5.5", nil)
	if rr.Body.Len() != 0 {
		t.Fatalf("a gone client got %d %q", rr.Code, rr.Body.String())
	}
	if got := fx.tried(); got != "first" {
		t.Fatalf("accounts tried = %q, want first only", got)
	}
	trace, ok := fx.handler.routeTraces.Get("req-direct")
	if !ok || !strings.Contains(trace.Error, "context canceled") {
		t.Fatalf("trace = %+v", trace)
	}
}

// An upstream error that is a context canceled error, while the client is
// still connected, is retried on another account like any transport error.
func TestDispatchRetriesUpstreamCancellationWhileClientWaits(t *testing.T) {
	a, b := twoDispatchAccounts()
	fx := newDispatchFixture(t, []*Account{a, b}, map[string]dispatchReply{"first": {err: context.Canceled}})
	rr := fx.dispatch(t, "gpt-5.5", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if got := fx.tried(); got != "first,second" {
		t.Fatalf("accounts tried = %q, want first,second", got)
	}
}

func TestDispatchAnswersNativeContextErrorWithoutFailover(t *testing.T) {
	a, b := twoDispatchAccounts()
	fx := newDispatchFixture(t, []*Account{a, b}, map[string]dispatchReply{"first": {err: fmt.Errorf("restore: %w", errContextUnavailable)}})
	rr := fx.dispatch(t, "gpt-5.5", nil)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "context_unavailable") {
		t.Fatalf("got %d %q", rr.Code, rr.Body.String())
	}
	if got := fx.tried(); got != "first" {
		t.Fatalf("accounts tried = %q, want first only", got)
	}
}

// newAttemptLoop builds the loop state dispatchProxyHTTP would start with
// for a Codex request.
func (fx *dispatchFixture) newAttemptLoop(attempts int) (*dispatchLoop, *http.Request) {
	base, _ := url.Parse("https://chatgpt.com/backend-api")
	body := []byte(`{"model":"gpt-5.5","input":"hi"}`)
	r := httptest.NewRequest(http.MethodPost, "/backend-api/test", bytes.NewReader(body))
	inputs := proxyHTTPDispatch{body: body, baseURL: base, response: proxyHTTPResponse{
		provider: fx.handler.registry.ForType(AccountTypeCodex), accountType: AccountTypeCodex,
		requestID: "req-attempt", userID: "attempt-user", model: "gpt-5.5",
		runtime: requestlog.System(), startedAt: time.Now(),
	}}
	return &dispatchLoop{
		inputs: inputs, attempts: attempts, hardExclude: map[string]bool{}, exclude: map[string]bool{},
		accountRouting: proxyHTTPAccountRouting{
			request:   routing.Request{UserID: "attempt-user", Model: "gpt-5.5", Provider: string(AccountTypeCodex), Trace: true},
			requestID: "req-attempt",
		},
	}, r
}

func (fx *dispatchFixture) runAttempt(t *testing.T, ctx context.Context, loop *dispatchLoop, r *http.Request, attempt int) (dispatchStep, *httptest.ResponseRecorder) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rr := httptest.NewRecorder()
	return fx.handler.runDispatchAttempt(ctx, cancel, rr, r.WithContext(ctx), loop, attempt), rr
}

func TestRunDispatchAttemptRecordsFailureForNextAttempt(t *testing.T) {
	a, b := twoDispatchAccounts()
	fx := newDispatchFixture(t, []*Account{a, b}, map[string]dispatchReply{"first": {status: http.StatusInternalServerError, body: `{"error":"down"}`}})
	loop, r := fx.newAttemptLoop(2)

	step, rr := fx.runAttempt(t, context.Background(), loop, r, 1)
	if step != dispatchNextAttempt || rr.Body.Len() != 0 {
		t.Fatalf("step = %v body = %q, want the next attempt and no answer", step, rr.Body.String())
	}
	if loop.lastStatus != http.StatusInternalServerError || loop.lastErr == nil || !loop.exclude["first"] {
		t.Fatalf("loop status=%d err=%v exclude=%v", loop.lastStatus, loop.lastErr, loop.exclude)
	}

	step, rr = fx.runAttempt(t, context.Background(), loop, r, 2)
	if step != dispatchAnswered || rr.Code != http.StatusOK || rr.Body.String() != `{"ok":true}` {
		t.Fatalf("second attempt step = %v got %d %q", step, rr.Code, rr.Body.String())
	}
	if got := fx.tried(); got != "first,second" {
		t.Fatalf("accounts tried = %q", got)
	}
}

func TestRunDispatchAttemptAsksForCyberAccessAccount(t *testing.T) {
	a, b := twoDispatchAccounts()
	fx := newDispatchFixture(t, []*Account{a, b}, map[string]dispatchReply{"first": {status: http.StatusBadRequest, body: `{"error":{"code":"cyber_policy"}}`}})
	loop, r := fx.newAttemptLoop(2)
	step, _ := fx.runAttempt(t, context.Background(), loop, r, 1)
	if step != dispatchNextAttempt || !loop.cyberAccessRetry || loop.lastErr == nil {
		t.Fatalf("step = %v cyber=%v err=%v", step, loop.cyberAccessRetry, loop.lastErr)
	}
}

func TestRunDispatchAttemptResetsExclusionsAfterCooldown(t *testing.T) {
	fx := newDispatchFixture(t, []*Account{coolingCodexAccount("cooling", 0.1, 100*time.Millisecond)}, nil)
	loop, r := fx.newAttemptLoop(1)
	loop.exclude["earlier"] = true
	step, rr := fx.runAttempt(t, context.Background(), loop, r, 1)
	if step != dispatchNextAttempt || rr.Body.Len() != 0 {
		t.Fatalf("step = %v body = %q", step, rr.Body.String())
	}
	if len(loop.exclude) != 0 || loop.attempts != 1 {
		t.Fatalf("exclude = %v attempts = %d, want a fresh exclude set and the same budget", loop.exclude, loop.attempts)
	}
}

// A usage hold during the last attempt adds one attempt to the budget.
func TestRunDispatchAttemptExtendsBudgetAfterUsageReset(t *testing.T) {
	account := exhaustedCodexAccount("exhausted", 0.96, 300*time.Millisecond)
	fx := newDispatchFixture(t, []*Account{account}, nil)
	fx.handler.cfg.exhaustionWait = 2 * time.Second
	recoverExhaustedAccountAfter(t, account, 80*time.Millisecond)
	loop, r := fx.newAttemptLoop(1)
	step, _ := fx.runAttempt(t, context.Background(), loop, r, 1)
	if step != dispatchNextAttempt || loop.attempts != 2 || loop.exhaustionRetries != 1 {
		t.Fatalf("step = %v attempts = %d holds = %d", step, loop.attempts, loop.exhaustionRetries)
	}
}

func TestRunDispatchAttemptStopsWhenClientGoesAway(t *testing.T) {
	a, b := twoDispatchAccounts()
	fx := newDispatchFixture(t, []*Account{a, b}, map[string]dispatchReply{"first": {block: true}})
	loop, r := fx.newAttemptLoop(2)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	step, rr := fx.runAttempt(t, ctx, loop, r, 1)
	if step != dispatchStopAttempts || rr.Body.Len() != 0 || loop.lastErr == nil {
		t.Fatalf("step = %v body = %q err = %v", step, rr.Body.String(), loop.lastErr)
	}
}

func TestRunDispatchAttemptAnswersWithoutAccounts(t *testing.T) {
	fx := newDispatchFixture(t, nil, nil)
	loop, r := fx.newAttemptLoop(1)
	step, rr := fx.runAttempt(t, context.Background(), loop, r, 1)
	if step != dispatchAnswered || rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("step = %v got %d %q", step, rr.Code, rr.Body.String())
	}
}
