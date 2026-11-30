package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-pool-proxy/internal/recenterrors"
	"codex-pool-proxy/internal/requestlog"
)

// dispatchReply is one scripted upstream answer for a Codex account.
type dispatchReply struct {
	status int
	body   string
	header http.Header
	err    error
}

// dispatchFixture serves Codex accounts from scripted replies keyed by the
// ChatGPT account id, and records the order in which accounts were tried.
type dispatchFixture struct {
	handler *proxyHandler
	mu      sync.Mutex
	hits    []string
	replies map[string]dispatchReply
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
			reply, ok := fx.replies[accountID]
			fx.mu.Unlock()
			if !ok {
				reply = dispatchReply{status: http.StatusOK, body: `{"ok":true}`}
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
