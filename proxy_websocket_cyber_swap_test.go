package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-pool-proxy/internal/recenterrors"
	"codex-pool-proxy/internal/requestjson"
	"codex-pool-proxy/internal/wslifecycle"
	"github.com/coder/websocket"
)

// fakeCodexUpstream lets each test script per-account behavior on a
// single httptest server. The handler dispatches to a script based on
// the ChatGPT-Account-ID header so we can simulate both the flagged and
// the cyber-access account behind one upstream URL.
type fakeCodexUpstream struct {
	server  *httptest.Server
	mu      sync.Mutex
	hits    map[string]int
	headers map[string][]http.Header
	scripts map[string]func(ctx context.Context, conn *websocket.Conn)
	wg      sync.WaitGroup
}

func newFakeCodexUpstream(t *testing.T) *fakeCodexUpstream {
	t.Helper()
	f := &fakeCodexUpstream{
		hits:    map[string]int{},
		headers: map[string][]http.Header{},
		scripts: map[string]func(context.Context, *websocket.Conn){},
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acctID := r.Header.Get("ChatGPT-Account-ID")
		f.mu.Lock()
		f.hits[acctID]++
		f.headers[acctID] = append(f.headers[acctID], r.Header.Clone())
		script, ok := f.scripts[acctID]
		f.mu.Unlock()
		if !ok {
			http.Error(w, "no script for account "+acctID, http.StatusBadRequest)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			// This goroutine can outlive the test, so it must not touch t.
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		f.wg.Add(1)
		defer f.wg.Done()
		script(ctx, conn)
	}))
	t.Cleanup(func() {
		f.server.Close()
		f.wg.Wait()
	})
	return f
}

func (f *fakeCodexUpstream) on(acctID string, script func(context.Context, *websocket.Conn)) {
	f.mu.Lock()
	f.scripts[acctID] = script
	f.mu.Unlock()
}

func (f *fakeCodexUpstream) hitCount(acctID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[acctID]
}

func (f *fakeCodexUpstream) headersFor(acctID string) []http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]http.Header, len(f.headers[acctID]))
	for i, h := range f.headers[acctID] {
		out[i] = h.Clone()
	}
	return out
}

type codexProxyFixture struct {
	server  *httptest.Server
	handler *proxyHandler
}

func newCodexProxyFixture(t *testing.T, base *url.URL, accounts []*Account) *codexProxyFixture {
	t.Helper()
	codex := NewCodexProvider(base, base, base)
	claude := NewClaudeProvider(base)
	gemini := NewGeminiProvider(base, base)
	registry := NewProviderRegistry(codex, claude, gemini)

	h := &proxyHandler{
		cfg: &config{
			requestTimeout:             5 * time.Second,
			maxInMemoryBodyBytes:       1024,
			websocketReadLimit:         128 * 1024 * 1024,
			websocketHeartbeatInterval: 0,
			disableRefresh:             true,
		},
		transport: http.DefaultTransport,
		pool:      newPoolState(accounts, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(8),
	}
	h.cfg.debug.Store(true)
	handler := testPoolAuthenticatedHandler(t, h)
	var inflight sync.WaitGroup
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inflight.Add(1)
		defer inflight.Done()
		handler.ServeHTTP(w, r)
	}))
	// Drain hijacked websocket handlers, which httptest.Server.Close ignores.
	t.Cleanup(func() {
		srv.Close()
		inflight.Wait()
	})
	return &codexProxyFixture{server: srv, handler: h}
}

func dialClientWS(t *testing.T, fx *codexProxyFixture, headers http.Header) *websocket.Conn {
	t.Helper()
	u, _ := url.Parse(fx.server.URL)
	u.Scheme = "ws"
	u.Path = "/responses"
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		t.Fatalf("client dial: %v", err)
	}
	conn.SetReadLimit(64 * 1024 * 1024)
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func mustReadUntil(t *testing.T, conn *websocket.Conn, marker string, timeout time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var seen []string
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, data, err := conn.Read(readCtx)
		cancel()
		if err != nil {
			break
		}
		seen = append(seen, string(data))
		if strings.Contains(string(data), "cyber_policy") || strings.Contains(string(data), "cybersecurity") {
			t.Fatalf("client received cybersecurity-risk frame: %s", string(data))
		}
		if strings.Contains(string(data), marker) {
			return seen
		}
	}
	return seen
}

func newAbnormalCloseFixture(t *testing.T) (*codexProxyFixture, *Account) {
	t.Helper()
	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_close", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Close(websocket.StatusInternalError, "upstream exploded")
	})
	upURL, _ := url.Parse(upstream.server.URL)
	account := &Account{Type: AccountTypeCodex, ID: "close", AccessToken: "token", codex: codexAccountState{AccountID: "acct_close"}, PlanType: "pro"}
	return newCodexProxyFixture(t, upURL, []*Account{account}), account
}

func TestCodexRelayPropagatesAbnormalUpstreamClose(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	fx, _ := newAbnormalCloseFixture(t)
	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "close-user")},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, err := conn.Read(readCtx)
	if got := websocket.CloseStatus(err); got != websocket.StatusInternalError {
		t.Fatalf("downstream close status = %d, want upstream 1011; err=%v", got, err)
	}
}

func TestCodexRelayDoesNotCountAbnormalUpstreamCloseAsSuccess(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	fx, account := newAbnormalCloseFixture(t)
	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "close-user")},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, _, _ = conn.Read(readCtx)
	cancel()
	waitForZeroInflight(t, fx.handler, []*Account{account})
	account.mu.Lock()
	lastUsed := account.LastUsed
	account.mu.Unlock()
	if !lastUsed.IsZero() {
		t.Fatalf("abnormal upstream close was recorded as successful use at %s", lastUsed)
	}
	if got := fx.handler.metrics.webSocketTerminationCount("close", "upstream", int(websocket.StatusInternalError), "error"); got != 1 {
		t.Fatalf("upstream 1011 termination metric = %d, want 1", got)
	}
}

func TestCodexWebSocketCompletionRecordsUsageOnce(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_usage", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		completed := []byte(`{"type":"response.completed","response":{"id":"resp_usage","model":"gpt-5.5","status":"completed","usage":{"input_tokens":3000000,"input_tokens_details":{"cached_tokens":1000000},"output_tokens":250000,"output_tokens_details":{"reasoning_tokens":125000}}}}`)
		_ = conn.Write(ctx, websocket.MessageText, completed)
		_ = conn.Write(ctx, websocket.MessageText, completed)
	})

	upURL, _ := url.Parse(upstream.server.URL)
	account := &Account{Type: AccountTypeCodex, ID: "usage", AccessToken: "usage-token", codex: codexAccountState{AccountID: "acct_usage"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{account})
	usage := testUsageStore(t)
	analytics := testDuckCosts(t, usage)
	fx.handler.duckAnalytics = analytics
	fx.handler.store = usage

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "ws-user")},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5","input":"burn"}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	frames := mustReadUntil(t, conn, `"response.completed"`, 4*time.Second)
	if len(frames) == 0 {
		t.Fatal("client did not receive response.completed")
	}

	account.mu.Lock()
	totals := account.Totals
	account.mu.Unlock()
	if totals.RequestCount != 1 {
		t.Fatalf("request count = %d, want 1 after duplicate completion", totals.RequestCount)
	}
	if totals.TotalInputTokens != 3000000 || totals.TotalCachedTokens != 1000000 || totals.TotalOutputTokens != 250000 || totals.TotalBillableTokens != 2250000 {
		t.Fatalf("unexpected websocket totals: %+v", totals)
	}

	drainTestCosts(t, analytics)
	var count int
	var accountID, accountType, userID, model string
	var input, cached, output, reasoning int64
	if err := analytics.db.QueryRow(`
		SELECT COUNT(*) OVER (), account_id, account_type, principal_id, model_normalized,
			input_tokens, cache_read_tokens, output_tokens, reasoning_tokens
		FROM usage_events LIMIT 1`).Scan(&count, &accountID, &accountType, &userID, &model, &input, &cached, &output, &reasoning); err != nil {
		t.Fatal(err)
	}
	if count != 1 || accountID != "usage" || accountType != string(AccountTypeCodex) || userID != "ws-user" || model != "gpt-5.5" {
		t.Fatalf("websocket attribution count=%d account=%q type=%q user=%q model=%q", count, accountID, accountType, userID, model)
	}
	if input != 3000000 || cached != 1000000 || output != 250000 || reasoning != 125000 {
		t.Fatalf("persisted websocket tokens input=%d cached=%d output=%d reasoning=%d", input, cached, output, reasoning)
	}
	origins, err := usage.getOriginWeeklyUsage(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(origins) != 1 || origins[0].OriginID == "" || origins[0].AccountID == "" || origins[0].BillableTokens != 2250000 {
		t.Fatalf("unexpected websocket origin usage: %+v", origins)
	}
}

func TestCodexWebSocketPinsEveryConversationToTheResponseChainAccount(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	turns := make(chan map[string]any, 2)
	upstream.on("acct_first", func(ctx context.Context, conn *websocket.Conn) {
		for _, responseID := range []string{"resp_first", "resp_second"} {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var turn map[string]any
			if json.Unmarshal(data, &turn) != nil {
				return
			}
			turns <- turn
			_ = conn.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed"}}`, responseID)))
		}
	})
	upstream.on("acct_second", func(ctx context.Context, conn *websocket.Conn) {
		t.Error("response chain must not switch to the second account")
	})

	upURL, _ := url.Parse(upstream.server.URL)
	first := &Account{Type: AccountTypeCodex, ID: "first", AccessToken: "first-token", codex: codexAccountState{AccountID: "acct_first"}, PlanType: "pro"}
	second := &Account{Type: AccountTypeCodex, ID: "second", AccessToken: "second-token", codex: codexAccountState{AccountID: "acct_second"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{first, second})
	fx.handler.pool.pin("conv-first", "first")
	fx.handler.pool.pin("conv-second", "second")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "multi-conversation-user")},
		"session_id":    []string{"conv-first"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.6","prompt_cache_key":"conv-first"}`)); err != nil {
		t.Fatalf("write first turn: %v", err)
	}
	if frames := mustReadUntil(t, conn, `"resp_first"`, 3*time.Second); len(frames) == 0 {
		t.Fatal("first conversation did not complete")
	}

	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.6","prompt_cache_key":"conv-second","previous_response_id":"resp_first"}`)); err != nil {
		t.Fatalf("write second turn: %v", err)
	}
	if frames := mustReadUntil(t, conn, `"resp_second"`, 3*time.Second); len(frames) == 0 {
		t.Fatal("second conversation did not complete")
	}

	firstTurn := <-turns
	secondTurn := <-turns
	if got := requestjson.ConversationIDFromObject(firstTurn); got != "conv-first" {
		t.Fatalf("first upstream conversation = %q, want conv-first", got)
	}
	if got := requestjson.ConversationIDFromObject(secondTurn); got != "conv-second" {
		t.Fatalf("second upstream conversation = %q, want conv-second", got)
	}
	if got, _ := secondTurn["previous_response_id"].(string); got != "resp_first" {
		t.Fatalf("previous_response_id = %q, want resp_first", got)
	}

	fx.handler.pool.mu.RLock()
	firstPin := fx.handler.pool.convPin["conv-first"]
	secondPin := fx.handler.pool.convPin["conv-second"]
	fx.handler.pool.mu.RUnlock()
	if firstPin != "first" || secondPin != "first" {
		t.Fatalf("conversation pins = (%q, %q), want both first", firstPin, secondPin)
	}
	if got := upstream.hitCount("acct_first"); got != 1 {
		t.Fatalf("first account websocket connections = %d, want 1", got)
	}
	if got := upstream.hitCount("acct_second"); got != 0 {
		t.Fatalf("second account websocket connections = %d, want 0", got)
	}
}

// 1) Cyber policy mid-stream triggers a silent swap. Client never sees
// the policy frame; the cyber upstream receives a replayed
// response.create; the conversation gets pinned to the cyber account.
func TestCyberPolicyMidStreamSwapsSilently(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)

	upstream.on("acct_shiv", func(ctx context.Context, conn *websocket.Conn) {
		_, _, err := conn.Read(ctx)
		if err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_a"}}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.in_progress","response":{"id":"resp_a"}}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"hello"}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"error","error":{"type":"invalid_request","code":"cyber_policy","message":"This content was flagged for possible cybersecurity risk."}}`))
	})

	var darvSawReplay atomic.Bool
	upstream.on("acct_darv", func(ctx context.Context, conn *websocket.Conn) {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Logf("darv read err: %v", err)
			return
		}
		if strings.Contains(string(data), `"response.create"`) {
			darvSawReplay.Store(true)
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_b"}}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_b","status":"completed"}}`))
	})

	upURL, _ := url.Parse(upstream.server.URL)
	shiv := &Account{Type: AccountTypeCodex, ID: "shiv", AccessToken: "shiv-token", codex: codexAccountState{AccountID: "acct_shiv"}, PlanType: "pro"}
	darv := &Account{Type: AccountTypeCodex, ID: "darv", AccessToken: "darv-token", codex: codexAccountState{AccountID: "acct_darv", CyberAccess: true}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{shiv, darv})
	fx.handler.pool.pin("conv-mid", "shiv")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "mid-user")},
		"session_id":    []string{"conv-mid"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}

	frames := mustReadUntil(t, conn, `"response.completed"`, 5*time.Second)
	if len(frames) == 0 {
		t.Fatalf("client got no frames")
	}
	if !darvSawReplay.Load() {
		t.Fatalf("cyber account never got the replayed response.create")
	}

	fx.handler.pool.mu.RLock()
	pinned := fx.handler.pool.convPin["conv-mid"]
	fx.handler.pool.mu.RUnlock()
	if pinned != "darv" {
		t.Fatalf("conversation pin = %q, want darv", pinned)
	}

	snap := fx.handler.metrics.cyberPolicySnapshot()
	if snap[cyberPolicyKey{"shiv", "suppressed_ws"}] == 0 {
		t.Errorf("expected suppressed_ws counter for shiv, got snapshot %v", snap)
	}
	if snap[cyberPolicyKey{"darv", "swap_succeeded"}] == 0 {
		t.Errorf("expected swap_succeeded counter for darv, got snapshot %v", snap)
	}
	if got := snap[cyberPolicyKey{"shiv", "synthetic_refusal_ws"}]; got != 0 {
		t.Errorf("synthetic refusal must NOT fire when swap succeeded; got %d", got)
	}
	// Inflight on both accounts must settle to zero, and the relay must
	// not have logged a tunnel error.
	waitForZeroInflight(t, fx.handler, []*Account{shiv, darv})
	if got := fx.handler.recent.Snapshot(); len(got) != 0 {
		t.Fatalf("expected no recent errors after suppressed swap, got %v", got)
	}
}

// 2) The metadata recommendation by itself is just noise. We pass it
// through unchanged and we do not dial the cyber account.
func TestMetadataRecommendationIsNoOp(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_shiv", func(ctx context.Context, conn *websocket.Conn) {
		_, _, err := conn.Read(ctx)
		if err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_meta"}}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.metadata","response_id":"resp_meta","metadata":{"openai_verification_recommendation":["trusted_access_for_cyber"]}}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.output_text.delta","delta":"ok"}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_meta","status":"completed"}}`))
	})
	upstream.on("acct_darv", func(ctx context.Context, conn *websocket.Conn) {
		t.Errorf("cyber account dialed but no cyber_policy was sent")
		_, _, _ = conn.Read(ctx)
	})

	upURL, _ := url.Parse(upstream.server.URL)
	shiv := &Account{Type: AccountTypeCodex, ID: "shiv", AccessToken: "shiv-token", codex: codexAccountState{AccountID: "acct_shiv"}, PlanType: "pro"}
	darv := &Account{Type: AccountTypeCodex, ID: "darv", AccessToken: "darv-token", codex: codexAccountState{AccountID: "acct_darv", CyberAccess: true}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{shiv, darv})
	fx.handler.pool.pin("conv-meta", "shiv")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "meta-user")},
		"session_id":    []string{"conv-meta"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}

	frames := mustReadUntil(t, conn, `response.completed`, 4*time.Second)
	joined := strings.Join(frames, "\n")
	if !strings.Contains(joined, "trusted_access_for_cyber") {
		t.Fatalf("metadata recommendation should pass through to client; got %q", joined)
	}
	if !strings.Contains(joined, "response.output_text.delta") {
		t.Fatalf("expected delta passthrough; got %q", joined)
	}
	if hits := upstream.hitCount("acct_darv"); hits != 0 {
		t.Fatalf("cyber account dial count = %d, want 0", hits)
	}

	fx.handler.pool.mu.RLock()
	pinned := fx.handler.pool.convPin["conv-meta"]
	fx.handler.pool.mu.RUnlock()
	if pinned != "shiv" {
		t.Fatalf("pin = %q, want shiv (no swap)", pinned)
	}
}

// 3) cyber_policy that arrives on an account already marked
// CyberAccess: there's nowhere to swap to, so the upstream's real
// cyber_policy frame is forwarded to the client unchanged. We never
// fabricate assistant text. The conversation pin stays put.
func TestCyberPolicyOnCyberAccountForwardsUpstreamFrame(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_darv", func(ctx context.Context, conn *websocket.Conn) {
		_, _, err := conn.Read(ctx)
		if err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_d"}}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"error","error":{"type":"invalid_request","code":"cyber_policy","message":"This content was flagged for possible cybersecurity risk."}}`))
	})

	upURL, _ := url.Parse(upstream.server.URL)
	darv := &Account{Type: AccountTypeCodex, ID: "darv", AccessToken: "darv-token", codex: codexAccountState{AccountID: "acct_darv", CyberAccess: true}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{darv})
	fx.handler.pool.pin("conv-cy", "darv")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "cy-user")},
		"session_id":    []string{"conv-cy"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}

	frames := readUntilCyberPolicyOrClose(t, conn, 5*time.Second)
	if !anyFrame(frames, func(f string) bool { return strings.Contains(f, `"code":"cyber_policy"`) }) {
		t.Fatalf("expected upstream cyber_policy frame to be forwarded; got %d frames: %v", len(frames), summaries(frames))
	}

	// Account stayed at darv — no swap occurred.
	fx.handler.pool.mu.RLock()
	pinned := fx.handler.pool.convPin["conv-cy"]
	fx.handler.pool.mu.RUnlock()
	if pinned != "darv" {
		t.Fatalf("pool pin = %q, want darv (no swap)", pinned)
	}

	waitForZeroInflight(t, fx.handler, []*Account{darv})

	snap := fx.handler.metrics.cyberPolicySnapshot()
	if snap[cyberPolicyKey{"darv", "suppressed_ws"}] == 0 {
		t.Errorf("expected suppressed_ws on darv, snap=%v", snap)
	}
	if snap[cyberPolicyKey{"darv", "swap_no_candidate"}] == 0 {
		t.Errorf("expected swap_no_candidate counter (already on cyber, no other candidate); snap=%v", snap)
	}
}

// 4) cyber_policy when no cyber candidate exists in the pool: the
// upstream's real cyber_policy frame is forwarded to the client (no
// fabrication), the relay ends cleanly, no tunnel error is reported.
func TestCyberPolicyWithoutCyberCandidateForwardsUpstreamFrame(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_shiv", func(ctx context.Context, conn *websocket.Conn) {
		_, _, err := conn.Read(ctx)
		if err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_x"}}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"error","error":{"type":"invalid_request","code":"cyber_policy","message":"This content was flagged for possible cybersecurity risk."}}`))
	})

	upURL, _ := url.Parse(upstream.server.URL)
	shiv := &Account{Type: AccountTypeCodex, ID: "shiv", AccessToken: "shiv-token", codex: codexAccountState{AccountID: "acct_shiv"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{shiv})
	fx.handler.pool.pin("conv-no-cy", "shiv")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "nocy-user")},
		"session_id":    []string{"conv-no-cy"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}

	frames := readUntilCyberPolicyOrClose(t, conn, 5*time.Second)
	if !anyFrame(frames, func(f string) bool { return strings.Contains(f, `"code":"cyber_policy"`) }) {
		t.Fatalf("expected upstream cyber_policy frame to be forwarded; got %d frames: %v", len(frames), summaries(frames))
	}

	waitForZeroInflight(t, fx.handler, []*Account{shiv})
}

// TestCyberSwapResultSwappedFlagIsActiveAccountChange verifies the
// `swapped` field on codexCyberSwapResult is strictly derived from
// activeAccount != initialAccount, even when the relay terminates
// because of a passthrough. Regression: an earlier version hardcoded
// `swapped=true` whenever the cyber-policy sentinel bubbled up, which
// produced misleading `cyber_swapped=true` log lines and broke the
// "skip the post-relay pin because we already pinned to a different
// account" optimisation.
func TestCyberSwapResultSwappedFlagIsActiveAccountChange(t *testing.T) {
	a := &Account{ID: "a"}
	b := &Account{ID: "b"}
	cases := []struct {
		name        string
		active      *Account
		initial     *Account
		relayErr    error
		wantSwapped bool
	}{
		{"clean close on initial", a, a, nil, false},
		{"clean close after swap", b, a, nil, true},
		{"non-fatal error on initial", a, a, context.Canceled, false},
		{"non-fatal error after swap", b, a, context.Canceled, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &codexRelayState{
				opts:          codexCyberSwapOptions{InitialAccount: tc.initial},
				activeAccount: tc.active,
			}
			got := s.result(101, tc.relayErr, wslifecycle.Classify(tc.relayErr))
			if got.swapped != tc.wantSwapped {
				t.Fatalf("swapped = %v, want %v", got.swapped, tc.wantSwapped)
			}
			if got.finalAccount != tc.active {
				t.Fatalf("finalAccount = %v, want %v", got.finalAccount, tc.active)
			}
		})
	}
}

func TestExtractCodexWebSocketRequestedModel(t *testing.T) {
	t.Parallel()
	flat := []byte(`{"type":"response.create","model":"grok-4.5","input":"hi"}`)
	if got := extractCodexWebSocketRequestedModel(flat); got != "grok-4.5" {
		t.Fatalf("flat model = %q", got)
	}
	nested := []byte(`{"type":"response.create","response":{"model":"grok-4.5","input":"hi"}}`)
	if got := extractCodexWebSocketRequestedModel(nested); got != "grok-4.5" {
		t.Fatalf("nested model = %q", got)
	}
}

func TestWebSocketModelUsesProviderBridge(t *testing.T) {
	t.Parallel()
	for _, model := range []string{"grok-4.5", "qwen3.8-max", "aistudio/gemini-4-hydrogen", "antigravity/gemini-3.8-flash-high", "claude-opus-5"} {
		if !webSocketModelUsesProviderBridge(model) {
			t.Errorf("%s must be served by its own provider", model)
		}
	}
	for _, model := range []string{"gpt-5.6-sol", "gpt-6.1-sol", "codex-auto-review", ""} {
		if webSocketModelUsesProviderBridge(model) {
			t.Errorf("%q must stay on the Codex websocket upstream", model)
		}
	}
}

// readUntilCyberPolicyOrClose reads frames until a cyber_policy frame
// is seen, the connection closes, or the timeout elapses. Used by the
// passthrough tests that assert the upstream's real cyber_policy frame
// reaches the client.
func readUntilCyberPolicyOrClose(t *testing.T, conn *websocket.Conn, timeout time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var frames []string
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, data, err := conn.Read(readCtx)
		cancel()
		if err != nil {
			return frames
		}
		s := string(data)
		frames = append(frames, s)
		if strings.Contains(s, `"code":"cyber_policy"`) {
			return frames
		}
	}
	return frames
}

func anyFrame(frames []string, pred func(string) bool) bool {
	for _, f := range frames {
		if pred(f) {
			return true
		}
	}
	return false
}

func summaries(frames []string) []string {
	out := make([]string, 0, len(frames))
	for _, f := range frames {
		if len(f) > 120 {
			f = f[:120] + "..."
		}
		out = append(out, f)
	}
	return out
}

func TestIsCodexQuotaExhaustedError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		frame string
		want  bool
	}{
		{"usage limit code", `{"type":"error","error":{"type":"rate_limit_error","code":"usage_limit_reached","message":"You've hit your usage limit"}}`, true},
		{"out of credits message", `{"type":"error","error":{"type":"rate_limit_error","code":"","message":"Your workspace is out of credits. Ask your workspace owner to refill in order to continue."}}`, true},
		{"nested insufficient quota", `{"type":"response.failed","response":{"error":{"code":"insufficient_quota","message":"billing hard limit"}}}`, true},
		{"assistant text quoting the phrase", `{"type":"response.output_text.delta","delta":"you may see usage limit reached in the docs"}`, false},
		{"cyber policy is not quota", `{"type":"error","error":{"type":"invalid_request","code":"cyber_policy","message":"flagged"}}`, false},
		{"capacity is not quota", `{"type":"error","error":{"type":"server_error","code":"server_overloaded","message":"Selected model is at capacity. Please try a different model."}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCodexQuotaExhaustedError([]byte(tc.frame)); got != tc.want {
				t.Fatalf("isCodexQuotaExhaustedError = %v, want %v", got, tc.want)
			}
		})
	}
}

// An open websocket pinned to an account that reaches the 95% usage
// threshold must stop receiving turns: the next response.create is
// silently replayed against another pool account.
func TestQuotaThresholdSwapsBeforeTurn(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_drain_pre", func(ctx context.Context, conn *websocket.Conn) {
		if _, data, err := conn.Read(ctx); err == nil && strings.Contains(string(data), "response.create") {
			t.Errorf("exhausted account received the turn: %s", string(data))
		}
	})
	var freshSawTurn atomic.Bool
	upstream.on("acct_fresh_pre", func(ctx context.Context, conn *websocket.Conn) {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if strings.Contains(string(data), `"response.create"`) {
			freshSawTurn.Store(true)
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_fresh_pre","status":"completed"}}`))
	})

	upURL, _ := url.Parse(upstream.server.URL)
	drain := &Account{Type: AccountTypeCodex, ID: "drain", AccessToken: "drain-token", codex: codexAccountState{AccountID: "acct_drain_pre"}, PlanType: "pro"}
	fresh := &Account{Type: AccountTypeCodex, ID: "fresh", AccessToken: "fresh-token", codex: codexAccountState{AccountID: "acct_fresh_pre"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{drain, fresh})
	fx.handler.pool.pin("conv-quota-pre", "drain")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "quota-pre-user")},
		"session_id":    []string{"conv-quota-pre"},
	})
	drain.mu.Lock()
	drain.Usage.PrimaryUsedPercent = 0.96
	drain.Usage.PrimaryResetAt = time.Now().Add(time.Hour)
	drain.mu.Unlock()

	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	frames := mustReadUntil(t, conn, `"resp_fresh_pre"`, 5*time.Second)
	if len(frames) == 0 {
		t.Fatal("client did not receive the swapped-account completion")
	}
	if !freshSawTurn.Load() {
		t.Fatal("replacement account never received the replayed turn")
	}
	joined := strings.Join(frames, "\n")
	if strings.Contains(joined, "usage_limit_reached") || strings.Contains(joined, "out of credits") {
		t.Fatalf("quota error leaked to client: %s", joined)
	}

	fx.handler.pool.mu.RLock()
	pinned := fx.handler.pool.convPin["conv-quota-pre"]
	fx.handler.pool.mu.RUnlock()
	if pinned != "fresh" {
		t.Fatalf("conversation pin = %q, want fresh", pinned)
	}
	waitForZeroInflight(t, fx.handler, []*Account{drain, fresh})
}

// A quota error frame from the active upstream must not reach the
// client when another account can take the turn: the buffered request
// is replayed against the replacement and the exhausted account is
// marked so routing skips it.
func TestQuotaErrorMidStreamSwapsAndReplays(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_drain_re", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"error","error":{"type":"rate_limit_error","code":"usage_limit_reached","message":"You've hit your usage limit"}}`))
		_, _, _ = conn.Read(ctx)
	})
	var freshSawReplay atomic.Bool
	upstream.on("acct_fresh_re", func(ctx context.Context, conn *websocket.Conn) {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if strings.Contains(string(data), `"response.create"`) {
			freshSawReplay.Store(true)
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_fresh_re","status":"completed"}}`))
	})

	upURL, _ := url.Parse(upstream.server.URL)
	drain := &Account{Type: AccountTypeCodex, ID: "drain", AccessToken: "drain-token", codex: codexAccountState{AccountID: "acct_drain_re"}, PlanType: "pro"}
	fresh := &Account{Type: AccountTypeCodex, ID: "fresh", AccessToken: "fresh-token", codex: codexAccountState{AccountID: "acct_fresh_re"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{drain, fresh})
	fx.handler.pool.pin("conv-quota-re", "drain")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "quota-re-user")},
		"session_id":    []string{"conv-quota-re"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}

	frames := mustReadUntil(t, conn, `"resp_fresh_re"`, 5*time.Second)
	joined := strings.Join(frames, "\n")
	if !strings.Contains(joined, "resp_fresh_re") {
		t.Fatalf("client never got the replacement completion; frames: %s", joined)
	}
	if strings.Contains(joined, "usage_limit_reached") {
		t.Fatalf("quota error was not swallowed by the swap: %s", joined)
	}
	if !freshSawReplay.Load() {
		t.Fatal("replacement account never received the replayed turn")
	}

	drain.mu.Lock()
	rateLimited := drain.RateLimitUntil.After(time.Now())
	primary := drain.Usage.PrimaryUsedPercent
	drain.mu.Unlock()
	if !rateLimited {
		t.Fatal("exhausted account was not put on cooldown")
	}
	if primary < primaryHardExcludeThreshold {
		t.Fatalf("exhausted account primary usage = %v, want >= %v", primary, primaryHardExcludeThreshold)
	}

	fx.handler.pool.mu.RLock()
	pinned := fx.handler.pool.convPin["conv-quota-re"]
	fx.handler.pool.mu.RUnlock()
	if pinned != "fresh" {
		t.Fatalf("conversation pin = %q, want fresh", pinned)
	}
	waitForZeroInflight(t, fx.handler, []*Account{drain, fresh})
	if got := fx.handler.recent.Snapshot(); len(got) != 0 {
		t.Fatalf("successful quota swap must not log tunnel errors, got %v", got)
	}
}

// With no replacement account the upstream's real quota error reaches
// the client unchanged — the swap never fabricates or masks errors.
func TestQuotaErrorWithoutReplacementForwardsUpstreamFrame(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_solo", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"error","error":{"type":"rate_limit_error","code":"","message":"Your workspace is out of credits. Ask your workspace owner to refill in order to continue."}}`))
		_, _, _ = conn.Read(ctx)
	})

	upURL, _ := url.Parse(upstream.server.URL)
	solo := &Account{Type: AccountTypeCodex, ID: "solo", AccessToken: "solo-token", codex: codexAccountState{AccountID: "acct_solo"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{solo})
	fx.handler.pool.pin("conv-quota-solo", "solo")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "quota-solo-user")},
		"session_id":    []string{"conv-quota-solo"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5"}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var frames []string
	sawQuota := false
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, data, err := conn.Read(readCtx)
		cancel()
		if err != nil {
			break
		}
		frames = append(frames, string(data))
		if strings.Contains(string(data), "out of credits") {
			sawQuota = true
			break
		}
	}
	if !sawQuota {
		t.Fatalf("expected the real upstream quota error to be forwarded; frames: %s", strings.Join(summaries(frames), "\n"))
	}
	conn.CloseNow()
	waitForZeroInflight(t, fx.handler, []*Account{solo})
}

func waitForZeroInflight(t *testing.T, h *proxyHandler, accts []*Account) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ok := atomic.LoadInt64(&h.inflight) == 0
		for _, a := range accts {
			if atomic.LoadInt64(&a.Inflight) != 0 {
				ok = false
			}
		}
		if ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, a := range accts {
		if got := atomic.LoadInt64(&a.Inflight); got != 0 {
			t.Errorf("account %s inflight = %d, want 0", a.ID, got)
		}
	}
	if got := atomic.LoadInt64(&h.inflight); got != 0 {
		t.Errorf("h.inflight = %d, want 0", got)
	}
}

func TestWebSocketErrorEventFinishesOnlyRejectedTurn(t *testing.T) {
	t.Parallel()
	rejection := []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"No tool call found for custom tool call output with call_id call_x."}}`)

	rejected := &codexRelayState{turns: []*codexRelayTurn{{request: []byte(`{"type":"response.create"}`)}}}
	if _, err := rejected.inspectUpstream(rejection); err != nil {
		t.Fatal(err)
	}
	if len(rejected.turns) != 0 {
		t.Fatalf("rejected turn still pending: %d", len(rejected.turns))
	}

	// After response.created the response owns its outcome; the terminal
	// response event finishes it.
	started := &codexRelayState{turns: []*codexRelayTurn{{request: []byte(`{"type":"response.create"}`), responseID: "resp_started"}}}
	if _, err := started.inspectUpstream(rejection); err != nil {
		t.Fatal(err)
	}
	if len(started.turns) != 1 {
		t.Fatalf("started turn finished by a bare error: %d", len(started.turns))
	}
}

// A rejected request used to stay pending, so the next request saw two
// turns and every quota swap on the socket was refused.
func TestQuotaSwapAfterRejectedRequest(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_drain_rejected", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"bad input"}}`))
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"error","error":{"type":"rate_limit_error","code":"usage_limit_reached","message":"You've hit your usage limit"}}`))
		_, _, _ = conn.Read(ctx)
	})
	upstream.on("acct_fresh_rejected", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_fresh_rejected","status":"completed"}}`))
	})

	upURL, _ := url.Parse(upstream.server.URL)
	drain := &Account{Type: AccountTypeCodex, ID: "drain", AccessToken: "drain-token", codex: codexAccountState{AccountID: "acct_drain_rejected"}, PlanType: "pro"}
	fresh := &Account{Type: AccountTypeCodex, ID: "fresh", AccessToken: "fresh-token", codex: codexAccountState{AccountID: "acct_fresh_rejected"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{drain, fresh})
	fx.handler.pool.pin("conv-rejected", "drain")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "rejected-user")},
		"session_id":    []string{"conv-rejected"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5","input":[]}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	if frames := mustReadUntil(t, conn, "invalid_request_error", 5*time.Second); !strings.Contains(strings.Join(frames, "\n"), "invalid_request_error") {
		t.Fatalf("client did not receive the rejection; frames: %v", frames)
	}
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5","input":[]}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	frames := mustReadUntil(t, conn, `"resp_fresh_rejected"`, 5*time.Second)
	joined := strings.Join(frames, "\n")
	if !strings.Contains(joined, "resp_fresh_rejected") || strings.Contains(joined, "usage_limit_reached") {
		t.Fatalf("quota swap did not run after the rejected request; frames: %s", joined)
	}
	waitForZeroInflight(t, fx.handler, []*Account{drain, fresh})
}

func TestCyberSwapDoesNotLeakPreviousAccountCookies(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_cookie_a", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"error","error":{"type":"rate_limit_error","code":"usage_limit_reached","message":"You've hit your usage limit"}}`))
		_, _, _ = conn.Read(ctx)
	})
	upstream.on("acct_cookie_b", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_cookie_b","status":"completed"}}`))
	})

	upURL, _ := url.Parse(upstream.server.URL)
	accA := &Account{
		Type:        AccountTypeCodex,
		ID:          "cookie-a",
		AccessToken: "tok-a",
		codex: codexAccountState{
			AccountID: "acct_cookie_a",
			Cookies:   map[string]string{"cf_clearance": "secret_a", "__cf_bm": "bm_a"},
		},
		PlanType: "pro",
	}
	accB := &Account{
		Type:        AccountTypeCodex,
		ID:          "cookie-b",
		AccessToken: "tok-b",
		codex: codexAccountState{
			AccountID: "acct_cookie_b",
			Cookies:   map[string]string{"__cf_bm": "bm_b"},
		},
		PlanType: "pro",
	}
	fx := newCodexProxyFixture(t, upURL, []*Account{accA, accB})
	fx.handler.pool.pin("conv-cookie-swap", "cookie-a")

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "cookie-swap-user")},
		"session_id":    []string{"conv-cookie-swap"},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5","input":[]}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	frames := mustReadUntil(t, conn, `"resp_cookie_b"`, 5*time.Second)
	if !strings.Contains(strings.Join(frames, "\n"), "resp_cookie_b") {
		t.Fatalf("swap to account B did not complete; frames: %v", frames)
	}
	waitForZeroInflight(t, fx.handler, []*Account{accA, accB})

	headersA := upstream.headersFor("acct_cookie_a")
	headersB := upstream.headersFor("acct_cookie_b")
	if len(headersA) == 0 || len(headersB) == 0 {
		t.Fatalf("expected dials on both accounts: A=%d B=%d", len(headersA), len(headersB))
	}
	if got := headersA[0].Get("Cookie"); got != "__cf_bm=bm_a; cf_clearance=secret_a" {
		t.Fatalf("account A Cookie = %q", got)
	}
	if got := headersB[0].Get("Cookie"); got != "__cf_bm=bm_b" {
		t.Fatalf("account B Cookie leaked previous account cookie: %q", got)
	}
	if got := headersB[0].Get("OpenAI-Beta"); got != codexWebSocketsBetaHeader {
		t.Fatalf("account B OpenAI-Beta = %q", got)
	}
	if headersB[0].Get("Accept") != "" || headersB[0].Get("Content-Type") != "" {
		t.Fatalf("account B WS upgrade carried Accept=%q Content-Type=%q", headersB[0].Get("Accept"), headersB[0].Get("Content-Type"))
	}
	if !strings.Contains(headersA[0].Get("Sec-WebSocket-Extensions"), "permessage-deflate") || !strings.Contains(headersB[0].Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
		t.Fatalf("expected permessage-deflate offer on initial and swapped WS upgrades: A=%q B=%q", headersA[0].Get("Sec-WebSocket-Extensions"), headersB[0].Get("Sec-WebSocket-Extensions"))
	}
	var metaA, metaB map[string]any
	if err := json.Unmarshal([]byte(headersA[0].Get("x-codex-turn-metadata")), &metaA); err != nil {
		t.Fatalf("account A x-codex-turn-metadata invalid JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(headersB[0].Get("x-codex-turn-metadata")), &metaB); err != nil {
		t.Fatalf("account B x-codex-turn-metadata invalid JSON: %v", err)
	}
	if metaA["installation_id"] == "" || metaB["installation_id"] == "" || metaA["installation_id"] == metaB["installation_id"] {
		t.Fatalf("swap leaked synthesized installation_id across accounts: A=%v B=%v", metaA["installation_id"], metaB["installation_id"])
	}
	if metaA["request_kind"] != "prewarm" || metaB["request_kind"] != "prewarm" || metaA["turn_id"] != "" || metaB["turn_id"] != "" {
		t.Fatalf("unexpected swap WS turn metadata: A=%#v B=%#v", metaA, metaB)
	}
}

func TestCyberSwapPreservesClientSentTurnMetadata(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_meta_a", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"error","error":{"type":"rate_limit_error","code":"usage_limit_reached","message":"You've hit your usage limit"}}`))
		_, _, _ = conn.Read(ctx)
	})
	upstream.on("acct_meta_b", func(ctx context.Context, conn *websocket.Conn) {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_meta_b","status":"completed"}}`))
	})

	upURL, _ := url.Parse(upstream.server.URL)
	accA := &Account{Type: AccountTypeCodex, ID: "meta-a", AccessToken: "tok-a", codex: codexAccountState{AccountID: "acct_meta_a"}, PlanType: "pro"}
	accB := &Account{Type: AccountTypeCodex, ID: "meta-b", AccessToken: "tok-b", codex: codexAccountState{AccountID: "acct_meta_b"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{accA, accB})
	fx.handler.pool.pin("conv-meta-swap", "meta-a")

	const clientMeta = `{"installation_id":"client-install-1","turn_id":"client-turn-1","request_kind":"prewarm"}`
	conn := dialClientWS(t, fx, http.Header{
		"Authorization":         []string{"Bearer " + generateClaudePoolToken("test-secret", "meta-swap-user")},
		"session_id":            []string{"conv-meta-swap"},
		"x-codex-turn-metadata": []string{clientMeta},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5","input":[]}`)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	frames := mustReadUntil(t, conn, `"resp_meta_b"`, 5*time.Second)
	if !strings.Contains(strings.Join(frames, "\n"), "resp_meta_b") {
		t.Fatalf("swap to account B did not complete; frames: %v", frames)
	}
	waitForZeroInflight(t, fx.handler, []*Account{accA, accB})

	headersA := upstream.headersFor("acct_meta_a")
	headersB := upstream.headersFor("acct_meta_b")
	if len(headersA) == 0 || len(headersB) == 0 {
		t.Fatalf("expected dials on both accounts: A=%d B=%d", len(headersA), len(headersB))
	}
	if got := headersA[0].Get("x-codex-turn-metadata"); got != clientMeta {
		t.Fatalf("account A x-codex-turn-metadata = %q, want %q", got, clientMeta)
	}
	if got := headersB[0].Get("x-codex-turn-metadata"); got != clientMeta {
		t.Fatalf("account B x-codex-turn-metadata = %q, want %q", got, clientMeta)
	}
}
