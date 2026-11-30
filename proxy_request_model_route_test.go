package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/effortcap"
	"codex-pool-proxy/internal/modelalias"
	"codex-pool-proxy/internal/requestjson"
)

func modelRouteRequest(header map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	for key, value := range header {
		r.Header.Set(key, value)
	}
	return r
}

func bodyModel(t *testing.T, body []byte) string {
	t.Helper()
	model, _, _, ok := requestjson.FindTopLevelStringField(body, "model")
	if !ok {
		t.Fatalf("body has no model: %s", body)
	}
	return model
}

func TestResolveRequestedModel(t *testing.T) {
	pool := newPoolState(nil, false)
	pool.antigravity.models.ReplaceAccount("acct", AntigravityAccountSnapshot{
		FetchedAt: time.Now(),
		Models:    map[string]AntigravityModelInfo{"gemini-4-neon-high": {ID: "gemini-4-neon-high"}},
	})
	h := &proxyHandler{cfg: &config{}, pool: pool, aliases: modelalias.New(map[string]string{"neon": "gemini-4-neon-high"})}
	defaultProfile, _ := pool.resolveRoutingProfile("")
	for _, tc := range []struct {
		name        string
		header      map[string]string
		model       string
		body        string
		wantModel   string
		wantBody    string
		wantProfile RoutingProfile
	}{
		{"unchanged", nil, "gpt-5.4", `{"model":"gpt-5.4"}`, "gpt-5.4", "gpt-5.4", defaultProfile},
		{"built-in alias", nil, "sonnet", `{"model":"sonnet"}`, "claude-sonnet-5-5", "claude-sonnet-5-5", defaultProfile},
		{"Antigravity tier only renames the route", nil, "gemini-4-neon", `{"model":"gemini-4-neon","generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`, "gemini-4-neon-high", "gemini-4-neon", defaultProfile},
		{"configured alias", nil, "neon", `{"model":"neon"}`, "gemini-4-neon-high", "gemini-4-neon-high", defaultProfile},
		{"profile header", map[string]string{"X-Pool-Routing": "quota-saver"}, "gpt-5.4", `{"model":"gpt-5.4"}`, "gpt-5.4", "gpt-5.4", "quota-saver"},
		{"profile model prefix", nil, "pool/quota-saver/gpt-5.4", `{"model":"pool/quota-saver/gpt-5.4"}`, "gpt-5.4", "gpt-5.4", "quota-saver"},
		{"header wins over the prefix", map[string]string{"X-Pool-Routing": "balanced"}, "pool/quota-saver/gpt-5.4", `{"model":"pool/quota-saver/gpt-5.4"}`, "gpt-5.4", "gpt-5.4", "balanced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model, body, profile, err := h.resolveRequestedModel(modelRouteRequest(tc.header), tc.model, []byte(tc.body), "resolve-test")
			if err != nil {
				t.Fatal(err)
			}
			if model != tc.wantModel || profile != tc.wantProfile {
				t.Fatalf("model = %q profile = %q, want %q %q", model, profile, tc.wantModel, tc.wantProfile)
			}
			if got := bodyModel(t, body); got != tc.wantBody {
				t.Fatalf("body model = %q, want %q", got, tc.wantBody)
			}
		})
	}
}

func TestResolveRequestedModelRejectsUnknownProfiles(t *testing.T) {
	h := &proxyHandler{cfg: &config{}, pool: newPoolState(nil, false), aliases: modelalias.New(nil)}
	for _, header := range []map[string]string{{"X-Pool-Routing": "no-such-profile"}, nil} {
		model, body, profile, err := h.resolveRequestedModel(modelRouteRequest(header), "pool/no-such-profile/sonnet", []byte(`{"model":"pool/no-such-profile/sonnet"}`), "resolve-test")
		if err == nil || !strings.Contains(err.Error(), `unknown routing profile "no-such-profile"`) {
			t.Fatalf("err = %v", err)
		}
		if model != "pool/no-such-profile/sonnet" || bodyModel(t, body) != model || profile != "" {
			t.Fatalf("model = %q body = %s profile = %q", model, body, profile)
		}
	}
}

func TestResolveRequestedModelWithoutPool(t *testing.T) {
	h := &proxyHandler{cfg: &config{}, aliases: modelalias.New(nil)}
	model, body, profile, err := h.resolveRequestedModel(modelRouteRequest(map[string]string{"X-Pool-Routing": "no-such-profile"}), "sonnet", []byte(`{"model":"sonnet"}`), "resolve-test")
	if err != nil {
		t.Fatal(err)
	}
	if model != "claude-sonnet-5-5" || bodyModel(t, body) != model || profile != RoutingBalanced {
		t.Fatalf("model = %q body = %s profile = %q", model, body, profile)
	}
}

func poolAutoTestHandler(t *testing.T, accounts ...*Account) *proxyHandler {
	t.Helper()
	return &proxyHandler{
		cfg:      &config{},
		pool:     newPoolState(accounts, false),
		metrics:  newMetrics(),
		poolAuto: newPoolAutoOrchestrator(nil),
		pricing:  testPricingData(t),
	}
}

func TestChoosePoolAutoModel(t *testing.T) {
	h := poolAutoTestHandler(t, &Account{Type: AccountTypeCodex, ID: "codex_auto", AccessToken: "token", PlanType: "pro"})
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	w := httptest.NewRecorder()
	decision, model, body, ok := h.choosePoolAutoModel(w, r, nil, "pool/auto-fast", []byte(`{"model":"pool/auto-fast","input":"hi"}`), "user", "conv", "auto-test")
	if !ok || decision == nil {
		t.Fatalf("ok = %v decision = %+v; response = %d %s", ok, decision, w.Code, w.Body.String())
	}
	if decision.Profile != "fast" || decision.SelectedProvider != AccountTypeCodex || decision.SelectedModel == "" {
		t.Fatalf("decision = %+v", decision)
	}
	if model != decision.SelectedModel || bodyModel(t, body) != model {
		t.Fatalf("model = %q body = %s, want %q", model, body, decision.SelectedModel)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
	}
}

func TestChoosePoolAutoModelAnswersFailures(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	body := []byte(`{"model":"pool/auto","input":"hi"}`)

	unconfigured := poolAutoTestHandler(t)
	unconfigured.poolAuto = nil
	w := httptest.NewRecorder()
	decision, model, _, ok := unconfigured.choosePoolAutoModel(w, r, nil, "pool/auto", body, "user", "conv", "auto-test")
	if ok || decision != nil || model != "pool/auto" || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "pool/auto is not configured") {
		t.Fatalf("unconfigured: ok=%v decision=%+v model=%q response=%d %s", ok, decision, model, w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	decision, model, _, ok = poolAutoTestHandler(t).choosePoolAutoModel(w, r, nil, "pool/auto", body, "user", "conv", "auto-test")
	if ok || decision != nil || model != "pool/auto" || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "pool/auto orchestration error: ") {
		t.Fatalf("no accounts: ok=%v decision=%+v model=%q response=%d %s", ok, decision, model, w.Code, w.Body.String())
	}
}

func TestChoosePoolAutoModelChecksThePolicy(t *testing.T) {
	account := &Account{Type: AccountTypeCodex, ID: "codex_auto", AccessToken: "token", PlanType: "pro"}
	h := poolAutoTestHandler(t, account)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	body := []byte(`{"model":"pool/auto","input":"hi"}`)
	chosen, _, _, ok := h.choosePoolAutoModel(httptest.NewRecorder(), r, nil, "pool/auto", body, "user", "conv", "auto-test")
	if !ok {
		t.Fatal("no model chosen without a policy")
	}
	for _, tc := range []struct {
		name     string
		policy   ClientPolicy
		wantCode string
	}{
		{"model denied", ClientPolicy{Models: PolicySelector{Deny: []string{chosen.SelectedModel}}}, "policy_model_denied"},
		{"provider denied", ClientPolicy{Providers: PolicySelector{Deny: []string{string(chosen.SelectedProvider)}}}, "policy_provider_denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passport, client := testPolicyPassport(t)
			h.passport = passport
			admission, err := passport.beginPolicyRequest("policy-user", client.ID, map[string]ClientPolicy{client.ID: tc.policy}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			defer admission.Release()
			w := httptest.NewRecorder()
			decision, model, got, ok := h.choosePoolAutoModel(w, r, admission, "pool/auto", body, "user", "conv", "auto-test")
			if ok || decision == nil || model != chosen.SelectedModel {
				t.Fatalf("ok = %v decision = %+v model = %q", ok, decision, model)
			}
			if bodyModel(t, got) != "pool/auto" {
				t.Fatalf("blocked body was rewritten: %s", got)
			}
			requireErrorCode(t, w.Code, w.Body.String(), http.StatusForbidden, tc.wantCode)
		})
	}
}

// handOffTestHandler has neither the AI Studio nor the Antigravity provider,
// so a request their handlers take is answered as not configured.
func handOffTestHandler() *proxyHandler {
	base := mustParse("https://unused.example")
	return &proxyHandler{
		cfg:            &config{},
		pool:           newPoolState(nil, false),
		registry:       NewProviderRegistry(NewCodexProvider(base, base, nil), NewClaudeProvider(base), NewGeminiProvider(base, base)),
		contextHandoff: newConversationHandoffStore(),
	}
}

func TestHandOffModelRouteLeavesOtherModels(t *testing.T) {
	h := handOffTestHandler()
	for _, model := range []string{"", "gpt-5.4", "claude-sonnet-4-5", "kimi-for-coding"} {
		w := httptest.NewRecorder()
		in := []byte(`{"model":"` + model + `"}`)
		body, handled := h.handOffModelRoute(w, httptest.NewRequest(http.MethodPost, "/v1/messages", nil), nil, model, in, false, "conv", "user", "origin", "", "handoff-test", RoutingBalanced)
		if handled || string(body) != string(in) || w.Body.Len() != 0 {
			t.Fatalf("%q: handled = %v body = %s response = %d %s", model, handled, body, w.Code, w.Body.String())
		}
	}
}

func TestHandOffModelRouteServesItsProviders(t *testing.T) {
	for _, tc := range []struct {
		model    string
		wantBody string
	}{
		{"aistudio/gemini-3.8-flash", "AI Studio provider is not configured"},
		{"antigravity/gemini-4-neon", "Antigravity provider is not configured"},
	} {
		w := httptest.NewRecorder()
		_, handled := handOffTestHandler().handOffModelRoute(w, httptest.NewRequest(http.MethodPost, "/v1/messages", nil), nil, tc.model, []byte(`{"model":"`+tc.model+`"}`), false, "conv", "user", "origin", "", "handoff-test", RoutingBalanced)
		if !handled || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), tc.wantBody) {
			t.Fatalf("%s: handled = %v response = %d %s", tc.model, handled, w.Code, w.Body.String())
		}
	}
}

func TestHandOffModelRouteChecksTheProviderPolicy(t *testing.T) {
	for _, tc := range []struct {
		model    string
		provider AccountType
	}{
		{"aistudio/gemini-3.8-flash", AccountTypeAIStudio},
		{"antigravity/gemini-4-neon", AccountTypeAntigravity},
	} {
		h := handOffTestHandler()
		passport, client := testPolicyPassport(t)
		h.passport = passport
		admission, err := passport.beginPolicyRequest("policy-user", client.ID, map[string]ClientPolicy{client.ID: {Providers: PolicySelector{Deny: []string{string(tc.provider)}}}}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		_, handled := h.handOffModelRoute(w, httptest.NewRequest(http.MethodPost, "/v1/messages", nil), admission, tc.model, []byte(`{"model":"`+tc.model+`"}`), false, "conv", "user", "origin", "", "handoff-test", RoutingBalanced)
		admission.Release()
		if !handled {
			t.Fatalf("%s: not handled", tc.model)
		}
		requireErrorCode(t, w.Code, w.Body.String(), http.StatusForbidden, "policy_provider_denied")
	}
}

func TestHandOffModelRouteHandsTheContextOver(t *testing.T) {
	for _, tc := range []struct {
		model        string
		countTokens  bool
		wantStatus   int
		wantResponse string
	}{
		{"aistudio/gemini-3.8-flash", false, http.StatusBadRequest, "context handoff error: conversation handoff store is not initialized"},
		{"antigravity/gemini-4-neon", false, http.StatusBadRequest, "context handoff error: conversation handoff store is not initialized"},
		// Token counts skip the Antigravity handoff and reach its handler.
		{"antigravity/gemini-4-neon", true, http.StatusServiceUnavailable, "Antigravity provider is not configured"},
	} {
		h := handOffTestHandler()
		h.contextHandoff = nil
		w := httptest.NewRecorder()
		_, handled := h.handOffModelRoute(w, httptest.NewRequest(http.MethodPost, "/v1/messages", nil), nil, tc.model, []byte(`{"model":"`+tc.model+`"}`), tc.countTokens, "conv", "user", "origin", "", "handoff-test", RoutingBalanced)
		if !handled || w.Code != tc.wantStatus || !strings.Contains(w.Body.String(), tc.wantResponse) {
			t.Fatalf("%s count=%v: handled = %v response = %d %s", tc.model, tc.countTokens, handled, w.Code, w.Body.String())
		}
	}
}

func reasoningEffort(t *testing.T, body []byte) string {
	t.Helper()
	var decoded struct {
		Reasoning struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("body is not JSON: %s", body)
	}
	return decoded.Reasoning.Effort
}

func openAIControlsRequest(body []byte) (*http.Request, []byte, map[string]any) {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	var object map[string]any
	_ = json.Unmarshal(body, &object)
	return r, body, object
}

func TestApplyOpenAIModelControlsSuffixes(t *testing.T) {
	h := &proxyHandler{}
	in := []byte(`{"model":"gpt-5.5-xhigh","input":"hi"}`)
	r, inspect, object := openAIControlsRequest(in)
	model, body, gotInspect, gotObject := h.applyOpenAIModelControls(r, "gpt-5.5-xhigh", in, inspect, object, "user", "origin", "203.0.113.7", "controls-test")
	if model != "gpt-5.5" || bodyModel(t, body) != "gpt-5.5" || reasoningEffort(t, body) != "xhigh" {
		t.Fatalf("model = %q body = %s", model, body)
	}
	// Without a cap the routing view keeps the client's body.
	if string(gotInspect) != string(in) || gotObject["model"] != "gpt-5.5-xhigh" || r.ContentLength != int64(len(in)) {
		t.Fatalf("inspect = %s object = %v content length = %d", gotInspect, gotObject, r.ContentLength)
	}
}

func TestApplyOpenAIModelControlsLeavesOtherModels(t *testing.T) {
	h := &proxyHandler{effortCap: effortcap.New(map[string]string{"user": "low"}, nil)}
	for _, model := range []string{"", "claude-sonnet-4-5-xhigh", "kimi-for-coding"} {
		in := []byte(`{"model":"` + model + `","reasoning":{"effort":"xhigh"}}`)
		r, inspect, object := openAIControlsRequest(in)
		gotModel, body, gotInspect, gotObject := h.applyOpenAIModelControls(r, model, in, inspect, object, "user", "origin", "", "controls-test")
		if gotModel != model || string(body) != string(in) || string(gotInspect) != string(in) || gotObject["model"] != model {
			t.Fatalf("%q: model = %q body = %s inspect = %s object = %v", model, gotModel, body, gotInspect, gotObject)
		}
	}
}

func TestApplyOpenAIModelControlsEffortCap(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cap           *effortcap.Cap
		model         string
		body          string
		contentLength int64
		wantEffort    string
	}{
		{"user cap", effortcap.New(map[string]string{"user": "medium"}, nil), "gpt-5.5", `{"model":"gpt-5.5","reasoning":{"effort":"xhigh"}}`, 0, "medium"},
		{"origin cap", effortcap.New(nil, map[string]string{"203.0.113.7": "low"}), "gpt-5.5", `{"model":"gpt-5.5","reasoning":{"effort":"high"}}`, 0, "low"},
		{"suffix capped too", effortcap.New(map[string]string{"user": "medium"}, nil), "gpt-5.5-xhigh", `{"model":"gpt-5.5-xhigh"}`, 0, "medium"},
		{"chunked body keeps its length", effortcap.New(map[string]string{"user": "medium"}, nil), "gpt-5.5", `{"model":"gpt-5.5","reasoning":{"effort":"xhigh"}}`, -1, "medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &proxyHandler{effortCap: tc.cap}
			r, inspect, object := openAIControlsRequest([]byte(tc.body))
			if tc.contentLength < 0 {
				r.ContentLength = -1
			}
			_, body, gotInspect, gotObject := h.applyOpenAIModelControls(r, tc.model, []byte(tc.body), inspect, object, "user", "origin", "203.0.113.7", "controls-test")
			if got := reasoningEffort(t, body); got != tc.wantEffort {
				t.Fatalf("effort = %q, want %q: %s", got, tc.wantEffort, body)
			}
			if string(gotInspect) != string(body) {
				t.Fatalf("inspect = %s, want the capped body %s", gotInspect, body)
			}
			reasoning, _ := gotObject["reasoning"].(map[string]any)
			if reasoning["effort"] != tc.wantEffort {
				t.Fatalf("object = %v", gotObject)
			}
			if tc.contentLength < 0 {
				if r.ContentLength != -1 || r.Header.Get("Content-Length") == "" {
					t.Fatalf("content length = %d header = %q", r.ContentLength, r.Header.Get("Content-Length"))
				}
				return
			}
			if r.ContentLength != int64(len(body)) || r.Header.Get("Content-Length") != "" {
				t.Fatalf("content length = %d header = %q, want %d", r.ContentLength, r.Header.Get("Content-Length"), len(body))
			}
		})
	}
}

func providerSelectionHandler(t *testing.T) (*proxyHandler, map[string]*url.URL) {
	t.Helper()
	bases := map[string]*url.URL{}
	for _, name := range []string{"codex", "claude", "gemini", "kimi", "grok"} {
		bases[name] = mustParse("https://" + name + ".test")
	}
	h := &proxyHandler{
		cfg: &config{},
		pool: newPoolState([]*Account{
			{Type: AccountTypeCodex, ID: "codex", AccessToken: "codex-token", PlanType: "pro"},
			{Type: AccountTypeClaude, ID: "claude", AccessToken: "sk-ant-api03-test", PlanType: "max"},
			{Type: AccountTypeKimi, ID: "kimi", AccessToken: "kimi-token", PlanType: "kimi"},
			{Type: AccountTypeGrok, ID: "grok", AccessToken: "grok-token", PlanType: "grok"},
		}, false),
		registry: NewProviderRegistry(
			NewCodexProvider(bases["codex"], bases["codex"], bases["codex"]),
			NewClaudeProvider(bases["claude"]),
			NewGeminiProvider(bases["gemini"], bases["gemini"]),
			NewKimiProvider(bases["kimi"]),
			NewGrokProvider(bases["grok"]),
		),
	}
	return h, bases
}

func TestSelectProviderForModel(t *testing.T) {
	h, bases := providerSelectionHandler(t)
	codex := h.registry.ForType(AccountTypeCodex)
	for _, tc := range []struct {
		name         string
		model        string
		wantProvider AccountType
		wantHost     string
		wantModel    string
		wantBody     string
	}{
		{"path provider kept for an unknown model", "mystery-model", AccountTypeCodex, "codex.test", "mystery-model", "mystery-model"},
		{"no model", "", AccountTypeCodex, "codex.test", "", ""},
		{"Codex model", "gpt-5.4", AccountTypeCodex, "codex.test", "gpt-5.4", "gpt-5.4"},
		{"Claude model", "claude-sonnet-4-5", AccountTypeClaude, "claude.test", "claude-sonnet-4-5", "claude-sonnet-4-5"},
		{"thinking suffix stripped", "claude-sonnet-4-5(16384)", AccountTypeClaude, "claude.test", "claude-sonnet-4-5", "claude-sonnet-4-5"},
		{"Kimi model", "kimi-for-coding", AccountTypeKimi, "kimi.test", "kimi-for-coding", "kimi-for-coding"},
		{"provider rewrites the body", "grok-4.5-build", AccountTypeGrok, "grok.test", "grok-4.5-build", "grok-4.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			provider, base, model, body, ok := h.selectProviderForModel(w, "/v1/chat/completions", nil, codex, bases["codex"], tc.model, []byte(`{"model":"`+tc.model+`"}`))
			if !ok || w.Body.Len() != 0 {
				t.Fatalf("ok = %v response = %d %s", ok, w.Code, w.Body.String())
			}
			if provider.Type() != tc.wantProvider || base == nil || base.Host != tc.wantHost {
				t.Fatalf("provider = %s base = %v, want %s %s", provider.Type(), base, tc.wantProvider, tc.wantHost)
			}
			if model != tc.wantModel || bodyModel(t, body) != tc.wantBody {
				t.Fatalf("model = %q body = %s, want %q %q", model, body, tc.wantModel, tc.wantBody)
			}
		})
	}
}

func TestSelectProviderForModelChecksThePolicy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		deny  string
		model string
	}{
		{"routed provider denied", "kimi", "kimi-for-coding"},
		{"path provider denied", "codex", "mystery-model"},
		{"overridden path provider denied", "codex", "gpt-5.4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, bases := providerSelectionHandler(t)
			passport, client := testPolicyPassport(t)
			h.passport = passport
			admission, err := passport.beginPolicyRequest("policy-user", client.ID, map[string]ClientPolicy{client.ID: {Providers: PolicySelector{Deny: []string{tc.deny}}}}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			defer admission.Release()
			w := httptest.NewRecorder()
			_, _, _, _, ok := h.selectProviderForModel(w, "/v1/chat/completions", admission, h.registry.ForType(AccountTypeCodex), bases["codex"], tc.model, []byte(`{"model":"`+tc.model+`"}`))
			if ok {
				t.Fatal("blocked request was admitted")
			}
			requireErrorCode(t, w.Code, w.Body.String(), http.StatusForbidden, "policy_provider_denied")
		})
	}

	h, bases := providerSelectionHandler(t)
	passport, client := testPolicyPassport(t)
	h.passport = passport
	admission, err := passport.beginPolicyRequest("policy-user", client.ID, map[string]ClientPolicy{client.ID: {Providers: PolicySelector{Deny: []string{"codex"}}}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Release()
	provider, _, _, _, ok := h.selectProviderForModel(httptest.NewRecorder(), "/v1/chat/completions", admission, h.registry.ForType(AccountTypeCodex), bases["codex"], "kimi-for-coding", []byte(`{"model":"kimi-for-coding"}`))
	if !ok || provider.Type() != AccountTypeKimi {
		t.Fatalf("a request routed away from a denied path provider: ok = %v provider = %s", ok, provider.Type())
	}
}
