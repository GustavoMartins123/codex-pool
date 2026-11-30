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
