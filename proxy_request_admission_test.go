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
	"sync"
	"testing"
	"time"

	"codex-pool-proxy/internal/poolid"
	"codex-pool-proxy/internal/recenterrors"
	"go.etcd.io/bbolt"
)

// admissionProxy runs the pool in front of a Codex upstream that completes
// every response. It reports the headers the upstream received and lets a
// test look at the queue and policy counters while the upstream is answering.
type admissionProxy struct {
	t        *testing.T
	handler  *proxyHandler
	proxy    *httptest.Server
	received chan http.Header
	mu       sync.Mutex
	// during runs inside the upstream handler, while the pool still holds
	// everything it took to admit the request.
	during func()
}

func (p *admissionProxy) setDuring(during func()) {
	p.mu.Lock()
	p.during = during
	p.mu.Unlock()
}

// newAdmissionProxy serves a Codex account plus any extra accounts, which
// only show up in the model catalogs.
func newAdmissionProxy(t *testing.T, extra ...*Account) *admissionProxy {
	t.Helper()
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	p := &admissionProxy{t: t, received: make(chan http.Header, 8)}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		p.mu.Lock()
		during := p.during
		p.mu.Unlock()
		if during != nil {
			during()
		}
		p.received <- r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
	}))
	t.Cleanup(upstream.Close)
	base, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	account := &Account{Type: AccountTypeCodex, ID: "codex_admission", AccessToken: "upstream-token", codex: codexAccountState{AccountID: "acct_admission"}, PlanType: "pro"}
	p.handler = &proxyHandler{
		cfg: &config{
			requestTimeout:       5 * time.Second,
			streamTimeout:        5 * time.Second,
			maxInMemoryBodyBytes: 1024 * 1024,
			maxAttempts:          1,
		},
		transport: http.DefaultTransport,
		pool:      newPoolState(append([]*Account{account}, extra...), false),
		registry:  NewProviderRegistry(NewCodexProvider(base, base, base), NewClaudeProvider(base), NewGeminiProvider(base, base)),
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
		store:     testUsageStore(t),
	}
	p.proxy = httptest.NewServer(testPoolAuthenticatedHandler(t, p.handler))
	t.Cleanup(p.proxy.Close)
	return p
}

// clientID returns the client the fixture issues the credential of subject
// under, which is the key client policies are configured by.
func (p *admissionProxy) clientID(subject string) string {
	p.t.Helper()
	_, clientID := poolid.Split(testPoolIdentity(p.t, p.handler, subject))
	return clientID
}

func (p *admissionProxy) setPolicies(policies map[string]ClientPolicy) {
	p.handler.cfg.setHotReloadable(0, RoutingConfigFile{}, policies, ExperimentsConfig{})
}

const admissionResponsesBody = `{"model":"gpt-5.4","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`

// send makes a request as subject and returns the status and body.
func (p *admissionProxy) send(subject, method, path, body string) (int, string) {
	p.t.Helper()
	req, err := http.NewRequest(method, p.proxy.URL+path, bytes.NewReader([]byte(body)))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("test-secret", subject))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// upstreamHeaders returns the headers of the next request the upstream got.
func (p *admissionProxy) upstreamHeaders() http.Header {
	p.t.Helper()
	select {
	case got := <-p.received:
		return got
	case <-time.After(2 * time.Second):
		p.t.Fatal("timed out waiting for the upstream request")
		return nil
	}
}

// direct calls proxyRequest with a context the HTTP server cannot carry,
// such as a traffic-shadow identity.
func (p *admissionProxy) direct(subject string, ctx context.Context) *httptest.ResponseRecorder {
	p.t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(admissionResponsesBody)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("test-secret", subject))
	w := httptest.NewRecorder()
	testPoolProxyRequest(p.t, p.handler, w, r, "admission-test")
	return w
}

func queueCounts(q *fairQueue) (active, inflight int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.active, len(q.inflight)
}

func policyInflight(p *PassportStore, scope string) int {
	p.policyMu.Lock()
	defer p.policyMu.Unlock()
	return p.policyInflight[scope]
}

// eventually polls until check reports true; the handler releases what it
// holds after the client has read the whole response.
func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func policyAuditEntries(t *testing.T, p *PassportStore, clientID string) []AuditEntry {
	t.Helper()
	entries, err := p.recentAudit(100)
	if err != nil {
		t.Fatal(err)
	}
	var out []AuditEntry
	for _, entry := range entries {
		if entry.SubjectID == clientID && strings.HasPrefix(entry.Action, "policy.") {
			out = append(out, entry)
		}
	}
	return out
}

func requireErrorCode(t *testing.T, status int, body string, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d, want %d; body = %s", status, wantStatus, body)
	}
	var decoded struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("body is not a policy error: %s", body)
	}
	if decoded.Error.Code != wantCode {
		t.Fatalf("code = %q, want %q; body = %s", decoded.Error.Code, wantCode, body)
	}
}

func TestProxyRequestRejectsTrafficShadowOfAnotherPrincipal(t *testing.T) {
	p := newAdmissionProxy(t)
	ctx := context.WithValue(context.Background(), trafficShadowContextKey{}, trafficShadowIdentity{experiment: "canary", principal: "someone-else"})
	w := p.direct("shadow-user", ctx)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "traffic shadow principal mismatch") {
		t.Fatalf("status = %d body = %q", w.Code, w.Body.String())
	}
	if active, _ := queueCounts(p.handler.requestQueue); active != 0 {
		t.Fatalf("queue active = %d after a rejected shadow", active)
	}
}

func TestProxyRequestTrafficShadowAdmissionSpendsNoBudget(t *testing.T) {
	p := newAdmissionProxy(t)
	identity := testPoolIdentity(t, p.handler, "shadow-user")
	_, clientID := poolid.Split(identity)
	p.setPolicies(map[string]ClientPolicy{clientID: {Limits: PolicyLimits{RequestsPerMinute: 1}}})
	ctx := context.WithValue(context.Background(), trafficShadowContextKey{}, trafficShadowIdentity{experiment: "canary", principal: identity})
	for i := 0; i < 2; i++ {
		if w := p.direct("shadow-user", ctx); w.Code != http.StatusOK {
			t.Fatalf("shadow request %d: status = %d body = %q", i, w.Code, w.Body.String())
		}
		p.upstreamHeaders()
	}
	if status, body := p.send("shadow-user", http.MethodPost, "/v1/responses", admissionResponsesBody); status != http.StatusOK {
		t.Fatalf("first live request: status = %d body = %s", status, body)
	}
	p.upstreamHeaders()
	status, body := p.send("shadow-user", http.MethodPost, "/v1/responses", admissionResponsesBody)
	requireErrorCode(t, status, body, http.StatusTooManyRequests, "policy_rate_limit_exceeded")
}

func TestProxyRequestQueueRefusal(t *testing.T) {
	t.Run("full queue", func(t *testing.T) {
		p := newAdmissionProxy(t)
		full := newFairQueue()
		full.maxWaiting = 0
		p.handler.requestQueue = full
		status, body := p.send("queue-user", http.MethodPost, "/v1/responses", admissionResponsesBody)
		requireErrorCode(t, status, body, http.StatusTooManyRequests, "queue_full")
		// GET requests never wait in the queue.
		if status, body := p.send("queue-user", http.MethodGet, "/v1/models", ""); status != http.StatusOK {
			t.Fatalf("GET /v1/models: status = %d body = %s", status, body)
		}
	})
	t.Run("missing queue", func(t *testing.T) {
		p := newAdmissionProxy(t)
		p.handler.requestQueue = nil
		status, body := p.send("queue-user", http.MethodPost, "/v1/responses", admissionResponsesBody)
		requireErrorCode(t, status, body, http.StatusServiceUnavailable, "request_queue_unavailable")
	})
}

func modelIDs(t *testing.T, path, body string) []string {
	t.Helper()
	var decoded struct {
		Data   []struct{ ID string } `json:"data"`
		Models []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("%s: %v; body = %s", path, err, body)
	}
	var out []string
	for _, model := range decoded.Data {
		out = append(out, model.ID)
	}
	for _, model := range decoded.Models {
		out = append(out, firstNonEmpty(model.ID, model.Name))
	}
	return out
}

// TestProxyRequestServesCatalogsAndContextBeforePolicy pins the routes
// proxyRequest answers before client policy admission: the model catalogs,
// filtered by the caller's policy, and the native context operations. They
// answer even when the caller's request budget is exhausted.
func TestProxyRequestServesCatalogsAndContextBeforePolicy(t *testing.T) {
	p := newAdmissionProxy(t, &Account{Type: AccountTypeGemini, ID: "gemini_admission", AccessToken: "upstream-token"})
	open := map[string][]string{}
	for _, path := range []string{"/api/pool/models", "/v1/models", "/v1beta/models"} {
		status, body := p.send("catalog-open", http.MethodGet, path, "")
		if status != http.StatusOK {
			t.Fatalf("%s: status = %d body = %s", path, status, body)
		}
		open[path] = modelIDs(t, path, body)
		if len(open[path]) < 2 {
			t.Fatalf("%s lists %v, want at least two models", path, open[path])
		}
	}
	deniedOpenAI := open["/v1/models"][0]
	deniedGemini := strings.TrimPrefix(open["/v1beta/models"][0], "models/")

	clientID := p.clientID("catalog-limited")
	p.setPolicies(map[string]ClientPolicy{clientID: {
		Models: PolicySelector{Deny: []string{deniedOpenAI, deniedGemini}},
		Limits: PolicyLimits{RequestsPerMinute: 1},
	}})
	if status, body := p.send("catalog-limited", http.MethodPost, "/v1/responses", admissionResponsesBody); status != http.StatusOK {
		t.Fatalf("budgeted request: status = %d body = %s", status, body)
	}
	p.upstreamHeaders()
	status, body := p.send("catalog-limited", http.MethodPost, "/v1/responses", admissionResponsesBody)
	requireErrorCode(t, status, body, http.StatusTooManyRequests, "policy_rate_limit_exceeded")

	denied := map[string]bool{deniedOpenAI: true, deniedGemini: true, "models/" + deniedGemini: true}
	for _, path := range []string{"/api/pool/models", "/v1/models", "/v1beta/models"} {
		status, body := p.send("catalog-limited", http.MethodGet, path, "")
		if status != http.StatusOK {
			t.Fatalf("%s with an exhausted budget: status = %d body = %s", path, status, body)
		}
		var want []string
		for _, id := range open[path] {
			if !denied[id] {
				want = append(want, id)
			}
		}
		if got := modelIDs(t, path, body); strings.Join(got, ",") != strings.Join(want, ",") || len(want) == len(open[path]) {
			t.Fatalf("%s: open=%v limited=%v, want %v", path, open[path], got, want)
		}
	}
	for _, tc := range []struct {
		method, path string
		wantStatus   int
		wantBody     string
	}{
		{http.MethodGet, "/v1/alpha/history/v2/list_windows", http.StatusMethodNotAllowed, "Use POST for context operations."},
		{http.MethodPost, "/v1/alpha/history/v2/unknown", http.StatusNotFound, "Context operation not found."},
	} {
		status, body := p.send("catalog-limited", tc.method, tc.path, "{}")
		if status != tc.wantStatus || !strings.Contains(body, tc.wantBody) {
			t.Fatalf("%s %s: status = %d body = %s", tc.method, tc.path, status, body)
		}
	}
	if active, inflight := queueCounts(p.handler.requestQueue); active != 0 || inflight != 0 {
		t.Fatalf("queue active=%d inflight=%d after early answers", active, inflight)
	}
}

func TestProxyRequestPolicyAdmission(t *testing.T) {
	t.Run("blocked", func(t *testing.T) {
		p := newAdmissionProxy(t)
		clientID := p.clientID("policy-blocked")
		p.setPolicies(map[string]ClientPolicy{clientID: {Limits: PolicyLimits{RequestsPerMinute: 1}}})
		if status, body := p.send("policy-blocked", http.MethodPost, "/v1/responses", admissionResponsesBody); status != http.StatusOK {
			t.Fatalf("first request: status = %d body = %s", status, body)
		}
		p.upstreamHeaders()
		status, body := p.send("policy-blocked", http.MethodPost, "/v1/responses", admissionResponsesBody)
		requireErrorCode(t, status, body, http.StatusTooManyRequests, "policy_rate_limit_exceeded")
		entries := policyAuditEntries(t, p.handler.passport, clientID)
		if len(entries) != 2 || entries[0].Action != "policy.request_blocked" || entries[1].Action != "policy.request_admitted" {
			t.Fatalf("audit = %+v", entries)
		}
		if want := "client=" + clientID + " priority=0 reason=request rate limit exhausted"; entries[0].Detail != want {
			t.Fatalf("blocked detail = %q, want %q", entries[0].Detail, want)
		}
		if active, _ := queueCounts(p.handler.requestQueue); active != 0 {
			t.Fatalf("queue active = %d after a blocked request", active)
		}
	})
	t.Run("admitted with a configured policy", func(t *testing.T) {
		p := newAdmissionProxy(t)
		clientID := p.clientID("policy-admitted")
		p.setPolicies(map[string]ClientPolicy{clientID: {Routing: PolicyRouting{Profile: "quota-saver"}, Priority: 30}})
		if status, body := p.send("policy-admitted", http.MethodPost, "/v1/responses", admissionResponsesBody); status != http.StatusOK {
			t.Fatalf("status = %d body = %s", status, body)
		}
		headers := p.upstreamHeaders()
		if got := headers.Get("X-Pool-Priority"); got != "" {
			t.Fatalf("upstream leaked X-Pool-Priority = %q", got)
		}
		if got := headers.Get("X-Pool-Routing"); got != "" {
			t.Fatalf("upstream leaked X-Pool-Routing = %q", got)
		}
		entries := policyAuditEntries(t, p.handler.passport, clientID)
		if len(entries) != 1 || entries[0].Action != "policy.request_admitted" || entries[0].Detail != "client="+clientID+" priority=30" {
			t.Fatalf("audit = %+v", entries)
		}
	})
	t.Run("admitted without a policy", func(t *testing.T) {
		p := newAdmissionProxy(t)
		clientID := p.clientID("policy-default")
		if status, body := p.send("policy-default", http.MethodPost, "/v1/responses", admissionResponsesBody); status != http.StatusOK {
			t.Fatalf("status = %d body = %s", status, body)
		}
		headers := p.upstreamHeaders()
		if got := headers.Get("X-Pool-Priority"); got != "" {
			t.Fatalf("upstream leaked X-Pool-Priority = %q", got)
		}
		if got := headers.Get("X-Pool-Routing"); got != "" {
			t.Fatalf("upstream leaked X-Pool-Routing = %q", got)
		}
		if entries := policyAuditEntries(t, p.handler.passport, clientID); len(entries) != 0 {
			t.Fatalf("audit = %+v", entries)
		}
	})
	t.Run("unknown routing profile from the policy", func(t *testing.T) {
		p := newAdmissionProxy(t)
		clientID := p.clientID("policy-routing")
		p.setPolicies(map[string]ClientPolicy{clientID: {Routing: PolicyRouting{Profile: "no-such-profile"}}})
		status, body := p.send("policy-routing", http.MethodPost, "/v1/responses", admissionResponsesBody)
		if status != http.StatusBadRequest || !strings.Contains(body, `unknown routing profile "no-such-profile"`) {
			t.Fatalf("status = %d body = %s", status, body)
		}
	})
}

func TestProxyRequestRecordsOriginMetadata(t *testing.T) {
	for _, privacy := range []bool{false, true} {
		p := newAdmissionProxy(t)
		p.handler.cfg.ipPrivacy = privacy
		identity := testPoolIdentity(t, p.handler, "origin-user")
		if status, body := p.send("origin-user", http.MethodPost, "/v1/responses", admissionResponsesBody); status != http.StatusOK {
			t.Fatalf("status = %d body = %s", status, body)
		}
		p.upstreamHeaders()
		var found OriginMetadata
		eventually(t, "origin metadata", func() bool {
			all, err := p.handler.store.getAllOriginMetadata()
			if err != nil {
				t.Fatal(err)
			}
			for _, meta := range all {
				if meta.LastUserID == identity {
					found = meta
					return true
				}
			}
			return false
		})
		wantIP := "127.0.0.1"
		if privacy {
			wantIP = ""
		}
		if !strings.HasPrefix(found.OriginID, "ip_") || found.RawIP != wantIP || found.LastPath != "/v1/responses" || found.LastUserAgent == "" {
			t.Fatalf("privacy=%v metadata = %+v", privacy, found)
		}
	}
}

// TestProxyRequestReleasesAdmissionAfterResponse pins that the queue slot,
// the client policy hold and the account grant hold a request takes are all
// held while the upstream answers and returned once the response is done.
func TestProxyRequestReleasesAdmissionAfterResponse(t *testing.T) {
	p := newAdmissionProxy(t)
	h := p.handler
	a := h.pool.allAccounts()[0]
	addTestPassportOperator(t, h.passport, "alice")
	addTestPassportOperator(t, h.passport, "bob")
	if err := h.passport.initializeAccountAuthority(nil); err != nil {
		t.Fatal(err)
	}
	if err := h.passport.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket([]byte(bucketAccountResources)), resourceKey(a.Type, a.ID), accountResource{Version: 2, ID: a.ID, Provider: a.Type, OwnerID: "alice", AddedBy: "alice", Status: "active", Revision: 1})
	}); err != nil {
		t.Fatal(err)
	}
	h.pool.accountAuthority = h.passport
	grant := testGrant("admission", "bob", a)
	grant.Models = []string{"gpt-5.4"}
	if _, err := h.passport.createAccountGrant("alice", 1, grant); err != nil {
		t.Fatal(err)
	}
	clientID := p.clientID("bob")
	type held struct{ queue, client, principal, grant int }
	counts := func() held {
		active, _ := queueCounts(h.requestQueue)
		return held{
			queue:     active,
			client:    policyInflight(h.passport, clientID),
			principal: policyInflight(h.passport, "principal:bob"),
			grant:     policyInflight(h.passport, "grant:"+grant.ID),
		}
	}
	duringCh := make(chan held, 1)
	p.setDuring(func() { duringCh <- counts() })
	if status, body := p.send("bob", http.MethodPost, "/v1/responses", admissionResponsesBody); status != http.StatusOK {
		t.Fatalf("status = %d body = %s", status, body)
	}
	p.upstreamHeaders()
	during := <-duringCh
	if want := (held{queue: 1, client: 1, principal: 1, grant: 1}); during != want {
		t.Fatalf("held while answering = %+v, want %+v", during, want)
	}
	eventually(t, "admission release", func() bool { return counts() == held{} })
}
