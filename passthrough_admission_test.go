package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"codex-pool-proxy/internal/poolid"
	"codex-pool-proxy/internal/recenterrors"
)

// passthroughFixture is a pool whose provider endpoints all point at one
// counting upstream, reached through the real HTTP app.
type passthroughFixture struct {
	handler  *proxyHandler
	server   *httptest.Server
	upstream *atomic.Int32
}

func newPassthroughFixture(t *testing.T) *passthroughFixture {
	t.Helper()
	t.Setenv("POOL_JWT_SECRET", "passthrough-secret")
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","status":"completed","output":[]}`)
	}))
	t.Cleanup(upstream.Close)
	base, _ := url.Parse(upstream.URL)
	h := &proxyHandler{
		cfg:       &config{requestTimeout: 5 * time.Second, streamTimeout: 5 * time.Second, maxInMemoryBodyBytes: 2048, adminToken: "passthrough-admin-token"},
		transport: http.DefaultTransport,
		pool:      newPoolState(nil, false),
		registry:  NewProviderRegistry(NewCodexProvider(base, base, base), NewClaudeProvider(base), NewGeminiProvider(base, base)),
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
	}
	if err := ensureTestPassport(t, h); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(testProxyHTTPApp(h))
	t.Cleanup(server.Close)
	return &passthroughFixture{handler: h, server: server, upstream: &calls}
}

func (fx *passthroughFixture) send(t *testing.T, poolToken, adminToken string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, fx.server.URL+"/v1/responses", bytes.NewReader([]byte(`{"model":"gpt-5.4","input":"hi"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-proj-own-provider-key")
	if poolToken != "" {
		req.Header.Set("X-Pool-Token", poolToken)
	}
	if adminToken != "" {
		req.Header.Set("X-Admin-Token", adminToken)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func passthroughPoolToken(principalID, clientID string) string {
	return generateClaudePoolToken("passthrough-secret", poolid.Join(principalID, clientID))
}

func TestGuestsCannotUseProviderPassthrough(t *testing.T) {
	fx := newPassthroughFixture(t)
	_, _, client, _, err := fx.handler.passport.createGuest("operator", "guest pass", "Guest", nil)
	if err != nil {
		t.Fatal(err)
	}
	if status := fx.send(t, passthroughPoolToken(client.PrincipalID, client.ID), ""); status != http.StatusForbidden {
		t.Fatalf("guest passthrough = %d, want 403", status)
	}
	if fx.upstream.Load() != 0 {
		t.Fatal("a guest's passthrough reached the provider")
	}
}

func TestMemberPassthroughCountsAgainstRequestLimits(t *testing.T) {
	fx := newPassthroughFixture(t)
	testPoolCredentialMu.Lock()
	clientID, err := testPoolFixtureClientIDLocked(fx.handler, "passthrough-member")
	testPoolCredentialMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	setPrincipalBudget(t, fx.handler.passport, "passthrough-member", PolicyLimits{DailyRequests: 1})
	token := passthroughPoolToken("passthrough-member", clientID)
	if status := fx.send(t, token, ""); status != http.StatusOK {
		t.Fatalf("first member passthrough = %d", status)
	}
	if status := fx.send(t, token, ""); status != http.StatusTooManyRequests {
		t.Fatalf("passthrough beyond the daily limit = %d, want 429", status)
	}
	if got := fx.upstream.Load(); got != 1 {
		t.Fatalf("provider saw %d passthrough requests, want 1", got)
	}
	if active, _ := queueCounts(fx.handler.requestQueue); active != 0 {
		t.Fatalf("passthrough left %d queue slots held", active)
	}
}

func TestAdminTokenPassthroughIsNotLimited(t *testing.T) {
	fx := newPassthroughFixture(t)
	for i := 0; i < 3; i++ {
		if status := fx.send(t, "", "passthrough-admin-token"); status != http.StatusOK {
			t.Fatalf("admin passthrough %d = %d", i, status)
		}
	}
	if status := fx.send(t, "", ""); status != http.StatusUnauthorized {
		t.Fatalf("passthrough without any pool credential = %d, want 401", status)
	}
}
