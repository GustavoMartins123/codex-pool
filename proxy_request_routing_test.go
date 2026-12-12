package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/modelalias"
	"codex-pool-proxy/internal/poolid"
	"codex-pool-proxy/internal/recenterrors"
)

// routedCall is one request the pool sent upstream: the host names the
// provider that received it.
type routedCall struct {
	host string
	path string
	body map[string]any
}

// routingProxy runs the pool in front of one account per provider. Every
// provider has its own upstream host, so a test can tell which provider a
// request was routed to.
type routingProxy struct {
	t       *testing.T
	handler *proxyHandler
	proxy   *httptest.Server
	calls   chan routedCall
}

func newRoutingProxy(t *testing.T) *routingProxy {
	t.Helper()
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	p := &routingProxy{t: t, calls: make(chan routedCall, 8)}
	host := func(name string) *url.URL {
		u, err := url.Parse("http://" + name + ".test")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	codex, gemini := host("codex"), host("gemini")
	accounts := []*Account{
		{Type: AccountTypeCodex, ID: "codex_routing", AccessToken: "codex-token", codex: codexAccountState{AccountID: "acct_routing"}, PlanType: "pro"},
		{Type: AccountTypeClaude, ID: "claude_routing", AccessToken: "sk-ant-api03-routing", PlanType: "max"},
		{Type: AccountTypeGemini, ID: "gemini_routing", AccessToken: "gemini-token", PlanType: "pro"},
		{Type: AccountTypeKimi, ID: "kimi_routing", AccessToken: "kimi-token", PlanType: "kimi"},
		{Type: AccountTypeMinimax, ID: "minimax_routing", AccessToken: "minimax-token", PlanType: "minimax"},
		{Type: AccountTypeZAI, ID: "zai_routing", AccessToken: "zai-token", PlanType: "coding_plan"},
		{Type: AccountTypeXiaomi, ID: "xiaomi_routing", AccessToken: "tp-routing", PlanType: "xiaomi"},
		{Type: AccountTypeGrok, ID: "grok_routing", AccessToken: "grok-token", PlanType: "grok"},
		{Type: AccountTypeOpencodeGo, ID: "opencode_routing", AccessToken: "sk-go-routing", PlanType: "opencode_go"},
	}
	p.handler = &proxyHandler{
		cfg: &config{
			requestTimeout:       5 * time.Second,
			streamTimeout:        5 * time.Second,
			maxInMemoryBodyBytes: 1024 * 1024,
			maxAttempts:          1,
			disableRefresh:       true,
		},
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			var decoded map[string]any
			_ = json.Unmarshal(raw, &decoded)
			p.calls <- routedCall{host: strings.TrimSuffix(req.URL.Hostname(), ".test"), path: req.URL.Path, body: decoded}
			// The answer does not matter: the tests only read the request.
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"test upstream"}}`)),
				Request:    req,
			}, nil
		}),
		pool: newPoolState(accounts, false),
		registry: NewProviderRegistry(
			NewCodexProvider(codex, codex, codex),
			NewClaudeProvider(host("claude")),
			NewGeminiProvider(gemini, gemini),
			NewKimiProvider(host("kimi")),
			NewMinimaxProvider(host("minimax")),
			NewZAIProvider(host("zai")),
			NewXiaomiProvider(host("xiaomi")),
			NewGrokProvider(host("grok")),
			NewOpencodeGoProvider(host("opencode")),
		),
		metrics: newMetrics(),
		recent:  recenterrors.New(5),
		aliases: modelalias.New(nil),
		store:   testUsageStore(t),
	}
	p.proxy = httptest.NewServer(testPoolAuthenticatedHandler(t, p.handler))
	t.Cleanup(p.proxy.Close)
	return p
}

// send makes a request as subject and returns the response.
func (p *routingProxy) send(subject, path, body string) (*http.Response, string) {
	p.t.Helper()
	req, err := http.NewRequest(http.MethodPost, p.proxy.URL+path, bytes.NewReader([]byte(body)))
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
	return resp, string(data)
}

// route sends one request and returns the upstream request it produced.
func (p *routingProxy) route(path, body string) routedCall {
	p.t.Helper()
	resp, responseBody := p.send("routing-user", path, body)
	return p.next(resp, responseBody)
}

// next returns the upstream request the last client request produced.
func (p *routingProxy) next(resp *http.Response, responseBody string) routedCall {
	p.t.Helper()
	select {
	case call := <-p.calls:
		return call
	case <-time.After(2 * time.Second):
		p.t.Fatalf("no upstream request; client status=%d body=%s", resp.StatusCode, responseBody)
		return routedCall{}
	}
}

func (p *routingProxy) noUpstreamCall() {
	p.t.Helper()
	select {
	case call := <-p.calls:
		p.t.Fatalf("unexpected upstream request to %s%s", call.host, call.path)
	default:
	}
}

func chatBody(model string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
}

func messagesBody(model string) string {
	return `{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
}

func responsesBody(model string) string {
	return `{"model":"` + model + `","stream":true,"input":"hi"}`
}

// TestProxyRequestRoutesEachModelFamily pins which provider receives each
// model family and under which model name.
func TestProxyRequestRoutesEachModelFamily(t *testing.T) {
	p := newRoutingProxy(t)
	for _, tc := range []struct {
		name      string
		path      string
		body      string
		wantHost  string
		wantModel string
	}{
		{"Codex model", "/v1/responses", responsesBody("gpt-5.4"), "codex", "gpt-5.4"},
		{"Claude model", "/v1/messages", messagesBody("claude-sonnet-4-5"), "claude", "claude-sonnet-4-5"},
		{"Kimi model", "/v1/chat/completions", chatBody("kimi-for-coding"), "kimi", "kimi-for-coding"},
		{"MiniMax model", "/v1/chat/completions", chatBody("MiniMax-M2.7"), "minimax", "MiniMax-M2.7"},
		{"Z.ai model", "/v1/chat/completions", chatBody("glm-5.2"), "zai", "glm-5.3"},
		{"Xiaomi model", "/v1/chat/completions", chatBody("mimo-v2.5-pro"), "xiaomi", "mimo-v2.5-pro"},
		{"Grok model", "/v1/chat/completions", chatBody("grok-4.5-build"), "grok", "grok-4.5"},
		{"OpenCode Go model", "/v1/chat/completions", chatBody("opencode-go/longcat-2.0"), "opencode", "longcat-2.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := p.route(tc.path, tc.body)
			if call.host != tc.wantHost || call.body["model"] != tc.wantModel {
				t.Fatalf("upstream = %s model %v, want %s model %s", call.host, call.body["model"], tc.wantHost, tc.wantModel)
			}
		})
	}
}

func TestProxyRequestAppliesModelAliasesToTheBody(t *testing.T) {
	p := newRoutingProxy(t)
	for _, tc := range []struct {
		name      string
		path      string
		body      string
		wantHost  string
		wantModel string
	}{
		{"short Claude name", "/v1/messages", messagesBody("sonnet"), "claude", "claude-sonnet-5-5"},
		{"short Codex name", "/v1/responses", responsesBody("gpt-5.6"), "codex", "gpt-5.6-sol"},
		{"routing profile prefix", "/v1/responses", responsesBody("pool/quota-saver/gpt-5.4"), "codex", "gpt-5.4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := p.route(tc.path, tc.body)
			if call.host != tc.wantHost || call.body["model"] != tc.wantModel {
				t.Fatalf("upstream = %s model %v, want %s model %s", call.host, call.body["model"], tc.wantHost, tc.wantModel)
			}
		})
	}
}

func TestProxyRequestRejectsAnUnknownRoutingProfile(t *testing.T) {
	p := newRoutingProxy(t)
	resp, body := p.send("routing-user", "/v1/responses", responsesBody("pool/no-such-profile/gpt-5.4"))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, `unknown routing profile "no-such-profile"`) {
		t.Fatalf("status = %d body = %s", resp.StatusCode, body)
	}
	p.noUpstreamCall()
}

// TestProxyRequestThinkingSuffix pins how a "(budget)" model suffix is
// stripped before routing and turned into thinking settings per provider.
// The settings are written before protocol translation: Codex Chat Completions
// preserves reasoning in the translated Responses body, other translations may
// drop them, and Claude gets none.
func TestProxyRequestThinkingSuffix(t *testing.T) {
	p := newRoutingProxy(t)
	for _, tc := range []struct {
		name      string
		path      string
		body      string
		wantHost  string
		wantModel string
		field     string
		want      any
	}{
		{"Z.ai Messages", "/v1/messages", messagesBody("glm-5.2(4096)"), "zai", "glm-5.3", "thinking", map[string]any{"type": "enabled"}},
		{"Z.ai Messages effort", "/v1/messages", messagesBody("glm-5.2(4096)"), "zai", "glm-5.3", "output_config", map[string]any{"effort": "high"}},
		{"Z.ai Chat Completions", "/v1/chat/completions", chatBody("glm-5.2(4096)"), "zai", "glm-5.3", "thinking", nil},
		{"Codex Responses", "/v1/responses", responsesBody("gpt-5.4(high)"), "codex", "gpt-5.4", "reasoning", map[string]any{"effort": "high"}},
		{"Codex Chat Completions", "/v1/chat/completions", chatBody("gpt-5.4(2048)"), "codex", "gpt-5.4", "reasoning", map[string]any{"effort": "medium"}},
		{"Kimi", "/v1/chat/completions", chatBody("kimi-for-coding(2048)"), "kimi", "kimi-for-coding", "thinking", nil},
		{"Claude", "/v1/messages", messagesBody("claude-sonnet-4-5(16384)"), "claude", "claude-sonnet-4-5", "thinking", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := p.route(tc.path, tc.body)
			if call.host != tc.wantHost || call.body["model"] != tc.wantModel {
				t.Fatalf("upstream = %s model %v, want %s model %s", call.host, call.body["model"], tc.wantHost, tc.wantModel)
			}
			got, present := call.body[tc.field]
			if tc.want == nil {
				if present {
					t.Fatalf("%s = %v, want none", tc.field, got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s = %v, want %v", tc.field, got, tc.want)
			}
		})
	}
}

func TestProxyRequestPolicyChecksTheRoutedModelAndProvider(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   ClientPolicy
		path     string
		body     string
		wantCode string
	}{
		{"model denied", ClientPolicy{Models: PolicySelector{Deny: []string{"gpt-5.4"}}}, "/v1/responses", responsesBody("gpt-5.4"), "policy_model_denied"},
		{"aliased model denied", ClientPolicy{Models: PolicySelector{Deny: []string{"claude-sonnet-5-5"}}}, "/v1/messages", messagesBody("sonnet"), "policy_model_denied"},
		{"provider denied", ClientPolicy{Providers: PolicySelector{Deny: []string{"claude"}}}, "/v1/messages", messagesBody("claude-sonnet-4-5"), "policy_provider_denied"},
		{"overridden provider denied", ClientPolicy{Providers: PolicySelector{Deny: []string{"kimi"}}}, "/v1/chat/completions", chatBody("kimi-for-coding"), "policy_provider_denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRoutingProxy(t)
			_, clientID := poolid.Split(testPoolIdentity(t, p.handler, "routing-policy"))
			p.handler.cfg.setHotReloadable(0, RoutingConfigFile{}, map[string]ClientPolicy{clientID: tc.policy}, ExperimentsConfig{})
			resp, body := p.send("routing-policy", tc.path, tc.body)
			requireErrorCode(t, resp.StatusCode, body, http.StatusForbidden, tc.wantCode)
			p.noUpstreamCall()
			// The request is admitted first, then blocked by the routing
			// check; both events can carry the same timestamp, so their
			// order in the audit log is not fixed.
			blocked := false
			for _, entry := range policyAuditEntries(t, p.handler.passport, clientID) {
				blocked = blocked || entry.Action == "policy.request_blocked"
			}
			if !blocked {
				t.Fatalf("audit = %+v", policyAuditEntries(t, p.handler.passport, clientID))
			}
		})
	}
}

func TestProxyRequestPoolAutoWithoutOrchestrator(t *testing.T) {
	p := newRoutingProxy(t)
	for _, model := range []string{"pool/auto", "auto"} {
		resp, body := p.send("routing-user", "/v1/responses", responsesBody(model))
		if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "pool/auto is not configured") {
			t.Fatalf("%s: status = %d body = %s", model, resp.StatusCode, body)
		}
	}
	p.noUpstreamCall()
}

func TestProxyRequestCanaryExperiment(t *testing.T) {
	p := newRoutingProxy(t)
	tracker, err := newExperimentTracker(p.handler.store.db, ExperimentsConfig{Canary: map[string]CanaryConfig{
		"gpt-5.6-sol": {Candidate: "gpt-5.4", Percent: 100},
	}})
	if err != nil {
		t.Fatal(err)
	}
	p.handler.experiments = tracker
	t.Run("assigned", func(t *testing.T) {
		resp, body := p.send("routing-user", "/v1/responses", responsesBody("gpt-5.6-sol"))
		call := p.next(resp, body)
		if call.host != "codex" || call.body["model"] != "gpt-5.4" {
			t.Fatalf("upstream = %s model %v; client status=%d body=%s", call.host, call.body["model"], resp.StatusCode, body)
		}
		experiment, variant := resp.Header.Get("X-Pool-Experiment"), resp.Header.Get("X-Pool-Variant")
		if experiment == "" || variant != "canary" {
			t.Fatalf("experiment headers = %q %q", experiment, variant)
		}
		eventually(t, "the experiment observation", func() bool {
			metrics, err := tracker.Metrics()
			return err == nil && len(metrics) == 1 && metrics[0].Requests == 1 && metrics[0].Variant == "canary"
		})
	})
	t.Run("bypass ignored for members", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, p.proxy.URL+"/v1/responses", strings.NewReader(responsesBody("gpt-5.6-sol")))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("test-secret", "routing-user"))
		req.Header.Set("X-Pool-Canary-Bypass", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if call := p.next(resp, string(data)); call.body["model"] != "gpt-5.4" {
			t.Fatalf("upstream model = %v", call.body["model"])
		}
		if resp.Header.Get("X-Pool-Variant") != "canary" {
			t.Fatalf("variant = %q", resp.Header.Get("X-Pool-Variant"))
		}
	})
}

func TestProxyRequestCanaryCandidateDeniedByPolicy(t *testing.T) {
	p := newRoutingProxy(t)
	tracker, err := newExperimentTracker(nil, ExperimentsConfig{Canary: map[string]CanaryConfig{
		"gpt-5.6-sol": {Candidate: "gpt-5.4", Percent: 100},
	}})
	if err != nil {
		t.Fatal(err)
	}
	p.handler.experiments = tracker
	_, clientID := poolid.Split(testPoolIdentity(t, p.handler, "routing-canary"))
	p.handler.cfg.setHotReloadable(0, RoutingConfigFile{}, map[string]ClientPolicy{clientID: {Models: PolicySelector{Deny: []string{"gpt-5.4"}}}}, ExperimentsConfig{})
	resp, body := p.send("routing-canary", "/v1/responses", responsesBody("gpt-5.6-sol"))
	requireErrorCode(t, resp.StatusCode, body, http.StatusForbidden, "policy_model_denied")
	if resp.Header.Get("X-Pool-Experiment") != "" {
		t.Fatalf("experiment header on a blocked request: %q", resp.Header.Get("X-Pool-Experiment"))
	}
	p.noUpstreamCall()
}
