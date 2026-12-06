package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-pool-proxy/internal/wire"
)

func TestIsZAIModelHandlesCodingPlanModels(t *testing.T) {
	t.Parallel()

	for model, wantCanonical := range map[string]string{
		"glm-5.4":            "glm-5.4",
		"GLM-5.4":            "glm-5.4",
		"glm-5.4[1m]":        "glm-5.4",
		"glm-5.3":            "glm-5.3",
		"GLM-5.3":            "glm-5.3",
		"glm-5.3[1m]":        "glm-5.3",
		"glm-5.3-flash":      "glm-5.3-flash",
		"GLM-5.3-Flash":      "glm-5.3-flash",
		"glm-5.3-flash[1m]":  "glm-5.3-flash",
		"GLM-5.3-Flash[1M]":  "glm-5.3-flash",
		"glm-5.3-flashx[1m]": "glm-5.3-flashx",
		"glm-5.2":            "glm-5.3", // Upgrade existing installed configurations.
		"GLM-5.2":            "glm-5.3",
	} {
		if !isZAIModel(model) {
			t.Fatalf("expected %q to route to zai", model)
		}
		if got := zaiCanonicalModel(model); got != wantCanonical {
			t.Fatalf("canonical model for %q = %q, want %q", model, got, wantCanonical)
		}
	}

	for _, model := range []string{"glm-4.5", "glm-4.5-air", "glm-4.6", "glm-4.7", "glm-5", "glm-5-turbo", "glm-5.1"} {
		if isZAIModel(model) {
			t.Fatalf("did not expect %q to route to zai", model)
		}
	}
}

func TestModelRouteOverrideZAIModelUsesZAIBase(t *testing.T) {
	t.Parallel()

	zaiBase, _ := url.Parse("https://api.z.ai/api/anthropic")
	handler := &proxyHandler{
		registry: NewProviderRegistry(
			&CodexProvider{},
			&ClaudeProvider{},
			&GeminiProvider{},
			NewZAIProvider(zaiBase),
		),
	}

	provider, base, rewritten := handler.modelRouteOverride("/v1/messages", "GLM-5.2", []byte(`{"model":"GLM-5.2"}`))
	if provider == nil {
		t.Fatal("expected override provider")
	}
	if provider.Type() != AccountTypeZAI {
		t.Fatalf("expected zai provider, got %s", provider.Type())
	}
	if base == nil || base.String() != zaiBase.String() {
		t.Fatalf("expected zai base %s, got %v", zaiBase, base)
	}
	if string(rewritten) != `{"model":"glm-5.3"}` {
		t.Fatalf("unexpected rewritten body: %s", rewritten)
	}
}

func TestZAILongContextAliasesRouteToBaseModels(t *testing.T) {
	t.Parallel()

	zaiBase, _ := url.Parse("https://api.z.ai/api/anthropic")
	handler := &proxyHandler{
		registry: NewProviderRegistry(
			&CodexProvider{},
			&ClaudeProvider{},
			&GeminiProvider{},
			NewZAIProvider(zaiBase),
		),
	}

	for requested, canonical := range map[string]string{
		"glm-5.4[1m]":        "glm-5.4",
		"GLM-5.4[1M]":        "glm-5.4",
		"glm-5.3-flash[1m]":  "glm-5.3-flash",
		"glm-5.3-flashx[1m]": "glm-5.3-flashx",
		"glm-5.3[1m]":        "glm-5.3",
	} {
		provider, base, rewritten := handler.modelRouteOverride("/v1/messages", requested, []byte(`{"model":"`+requested+`"}`))
		if provider == nil || provider.Type() != AccountTypeZAI {
			t.Fatalf("%s provider = %v, want zai", requested, provider)
		}
		if base == nil || base.String() != zaiBase.String() {
			t.Fatalf("expected zai base %s, got %v", zaiBase, base)
		}
		if string(rewritten) != `{"model":"`+canonical+`"}` {
			t.Fatalf("unexpected rewritten body for %s: %s", requested, rewritten)
		}

		streamed, _, streamedCanonical := handler.resolveStreamedModelRoute("/v1/messages", requested)
		if streamed == nil || streamed.Type() != AccountTypeZAI || streamedCanonical != canonical {
			t.Fatalf("streamed %s route = %v, canonical %q, want zai/%s", requested, streamed, streamedCanonical, canonical)
		}
	}
}

func TestZAIAccountLoadAndPlanSupport(t *testing.T) {
	data := []byte(`{
		"api_key": "test.api.key",
		"plan_type": "coding_plan",
		"label": "Custom Z.ai",
		"monthly_cost": 25.0,
		"window_minutes": 300,
		"daily_token_limit": 123456
	}`)

	provider := NewZAIProvider(mustParse("https://api.z.ai/api/anthropic"))
	acc, err := provider.LoadAccount("zai_test.json", "/fake/path/zai_test.json", data)
	if err != nil {
		t.Fatalf("LoadAccount failed: %v", err)
	}
	if acc.PlanType != "coding_plan" {
		t.Errorf("PlanType = %q, want coding_plan", acc.PlanType)
	}
	if acc.Label != "Custom Z.ai" {
		t.Errorf("Label = %q, want Custom Z.ai", acc.Label)
	}
	if acc.MonthlyCost != 25.0 {
		t.Errorf("MonthlyCost = %v, want 25.0", acc.MonthlyCost)
	}
	if acc.DailyTokenLimit != 123456 {
		t.Errorf("DailyTokenLimit = %v, want 123456", acc.DailyTokenLimit)
	}
	if acc.Usage.PrimaryWindowMinutes != 300 {
		t.Errorf("PrimaryWindowMinutes = %v, want explicit 300", acc.Usage.PrimaryWindowMinutes)
	}
	if acc.Usage.SecondaryWindowMinutes != 0 {
		t.Errorf("SecondaryWindowMinutes = %v, want unknown", acc.Usage.SecondaryWindowMinutes)
	}
	if !acc.Usage.PrimaryResetAt.IsZero() || !acc.Usage.SecondaryResetAt.IsZero() {
		t.Errorf("ZAI reset timestamps must remain unknown until upstream reports them: %+v", acc.Usage)
	}
	if acc.Usage.PrimaryUsageReported || acc.Usage.SecondaryUsageReported {
		t.Errorf("ZAI usage must not be marked reported from static config: %+v", acc.Usage)
	}
}

func TestZAIResponsesPathUsesAnthropicWireTranslation(t *testing.T) {
	if !shouldTranslateResponsesToAnthropic("/v1/responses", requestFormatForCodec(&ZAIProvider{})) {
		t.Fatal("ZAI Responses requests must be translated to Anthropic Messages")
	}
	if !shouldTranslateResponsesToAnthropic("/responses", requestFormatForCodec(&ZAIProvider{})) {
		t.Fatal("ZAI /responses requests must be translated to Anthropic Messages")
	}
	if shouldTranslateResponsesToAnthropic("/v1/responses", requestFormatForCodec(&CodexProvider{})) {
		t.Fatal("Codex Responses requests must stay on the Responses wire format")
	}
}

func TestSyncZAIUsageDoesNotInventCodingPlanWindows(t *testing.T) {
	mockServer := &mockUpstreamTransport{
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/v1/models") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.3","display_name":"GLM-5.3"}]}`))
				return
			}
			http.NotFound(w, r)
		}),
	}

	zaiBase, _ := url.Parse("http://mock-zai.local/api/anthropic")
	h := &proxyHandler{
		cfg:       &config{zaiBase: zaiBase},
		pool:      newPoolState(nil, false),
		transport: mockServer,
	}
	acc := &Account{
		Type:        AccountTypeZAI,
		ID:          "zai_unknown_quota",
		AccessToken: "test-key",
		PlanType:    "coding_plan",
		Usage: UsageSnapshot{
			PrimaryUsedPercent:     0.42,
			SecondaryUsedPercent:   0.31,
			PrimaryWindowMinutes:   1440,
			SecondaryWindowMinutes: 10080,
			PrimaryResetAt:         time.Now().Add(2 * time.Hour),
			SecondaryResetAt:       time.Now().Add(4 * 24 * time.Hour),
			PrimaryUsageReported:   true,
			SecondaryUsageReported: true,
			Source:                 "zai-api",
		},
	}

	if err := h.usagePoller().syncZAIUsage(time.Now(), acc); err != nil {
		t.Fatalf("syncZAIUsage failed: %v", err)
	}

	if acc.Usage.PrimaryUsageReported || acc.Usage.SecondaryUsageReported {
		t.Fatalf("usage should be unknown without upstream quota data: %+v", acc.Usage)
	}
	if acc.Usage.PrimaryWindowMinutes != 0 || acc.Usage.SecondaryWindowMinutes != 0 {
		t.Fatalf("quota windows were invented: %+v", acc.Usage)
	}
	if !acc.Usage.PrimaryResetAt.IsZero() || !acc.Usage.SecondaryResetAt.IsZero() {
		t.Fatalf("quota reset timestamps were invented: %+v", acc.Usage)
	}
}

func TestZAIParseUsageOpenAIAndAnthropicFormats(t *testing.T) {
	provider := NewZAIProvider(mustParse("https://api.z.ai/api/anthropic"))

	// 1. Anthropic Non-streaming (type: "message")
	anthropicNonStream := map[string]any{
		"id":    "msg_123",
		"type":  "message",
		"model": "glm-5.3",
		"usage": map[string]any{
			"input_tokens":            float64(100),
			"output_tokens":           float64(50),
			"cache_read_input_tokens": float64(20),
			"service_tier":            "standard",
		},
	}
	u1 := provider.ParseUsage(anthropicNonStream)
	if u1 == nil {
		t.Fatal("expected usage for Anthropic non-streaming message")
	}
	if u1.InputTokens != 100 || u1.OutputTokens != 50 || u1.CachedInputTokens != 20 || u1.BillableTokens != 150 {
		t.Errorf("Anthropic non-stream usage mismatch: %+v", u1)
	}

	// 2. OpenAI format
	openAIResp := map[string]any{
		"id":    "chatcmpl_123",
		"model": "glm-5.3",
		"usage": map[string]any{
			"prompt_tokens":     float64(200),
			"completion_tokens": float64(80),
			"total_tokens":      float64(280),
			"prompt_tokens_details": map[string]any{
				"cached_tokens": float64(40),
			},
			"completion_tokens_details": map[string]any{
				"reasoning_tokens": float64(25),
			},
		},
	}
	u2 := provider.ParseUsage(openAIResp)
	if u2 == nil {
		t.Fatal("expected usage for OpenAI response")
	}
	if u2.InputTokens != 200 || u2.OutputTokens != 80 || u2.CachedInputTokens != 40 || u2.ReasoningTokens != 25 || u2.BillableTokens != 280 {
		t.Errorf("OpenAI usage mismatch: %+v", u2)
	}

	// 3. Anthropic Streaming (message_start + message_delta)
	msgStart := map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"model": "glm-5.3",
			"usage": map[string]any{
				"input_tokens":            float64(150),
				"cache_read_input_tokens": float64(30),
			},
		},
	}
	uStart := provider.ParseUsage(msgStart)
	if uStart == nil || uStart.InputTokens != 150 || uStart.CachedInputTokens != 30 {
		t.Errorf("message_start usage mismatch: %+v", uStart)
	}

	msgDelta := map[string]any{
		"type": "message_delta",
		"usage": map[string]any{
			"output_tokens": float64(45),
		},
	}
	uDelta := provider.ParseUsage(msgDelta)
	if uDelta == nil || uDelta.OutputTokens != 45 || uDelta.BillableTokens != 45 {
		t.Errorf("message_delta usage mismatch: %+v", uDelta)
	}
}

func TestZAIParseUsageHeaders(t *testing.T) {
	provider := NewZAIProvider(mustParse("https://api.z.ai/api/anthropic"))

	acc := &Account{
		Type: AccountTypeZAI,
		ID:   "zai_test",
	}

	hdrs := make(http.Header)
	hdrs.Set("x-ratelimit-remaining-requests", "45")
	hdrs.Set("x-ratelimit-limit-requests", "60")
	hdrs.Set("x-ratelimit-remaining-tokens", "400000")
	hdrs.Set("x-ratelimit-limit-tokens", "500000")
	hdrs.Set("x-ratelimit-reset-requests", "2026-09-22T18:00:00Z")

	provider.ParseUsageHeaders(acc, hdrs)

	// Requests: 1.0 - 45/60 = 0.25 (25% used)
	if acc.Usage.PrimaryUsedPercent < 0.24 || acc.Usage.PrimaryUsedPercent > 0.26 {
		t.Errorf("PrimaryUsedPercent = %v, want 0.25", acc.Usage.PrimaryUsedPercent)
	}
	// Tokens: 1.0 - 400k/500k = 0.20 (20% used)
	if acc.Usage.SecondaryUsedPercent < 0.19 || acc.Usage.SecondaryUsedPercent > 0.21 {
		t.Errorf("SecondaryUsedPercent = %v, want 0.20", acc.Usage.SecondaryUsedPercent)
	}
	if acc.Usage.PrimaryResetAt.IsZero() {
		t.Errorf("PrimaryResetAt should be set from headers")
	}
}

func TestSyncZAIUsageMockServer(t *testing.T) {
	mockServer := &mockUpstreamTransport{
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/v1/models") {
				w.Header().Set("x-ratelimit-remaining-requests", "55")
				w.Header().Set("x-ratelimit-limit-requests", "60")
				w.Header().Set("x-ratelimit-remaining-tokens", "900000")
				w.Header().Set("x-ratelimit-limit-tokens", "1000000")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.3","display_name":"GLM-5.3"},{"id":"glm-5.3-flash","display_name":"GLM-5.3-Flash"}]}`))
				return
			}
			http.NotFound(w, r)
		}),
	}

	zaiBase, _ := url.Parse("http://mock-zai.local/api/anthropic")
	h := &proxyHandler{
		cfg:       &config{zaiBase: zaiBase},
		pool:      newPoolState(nil, false),
		transport: mockServer,
	}

	acc := &Account{
		Type:        AccountTypeZAI,
		ID:          "zai_mock",
		AccessToken: "test-key",
		PlanType:    "coding_plan",
	}

	now := time.Now()
	err := h.usagePoller().syncZAIUsage(now, acc)
	if err != nil {
		t.Fatalf("syncZAIUsage failed: %v", err)
	}

	if len(acc.Models) != 2 {
		t.Errorf("expected 2 discovered models, got %d", len(acc.Models))
	}
	if !usagePrimaryWindowAvailable(acc.Usage) {
		t.Errorf("expected PrimaryWindowAvailable to be true")
	}
	if !usageSecondaryWindowAvailable(acc.Usage) {
		t.Errorf("expected SecondaryWindowAvailable to be true")
	}
	if acc.Usage.PrimaryUsedPercent < 0.08 || acc.Usage.PrimaryUsedPercent > 0.09 {
		t.Errorf("PrimaryUsedPercent = %v, want ~0.083", acc.Usage.PrimaryUsedPercent)
	}
	if acc.Usage.SecondaryUsedPercent < 0.09 || acc.Usage.SecondaryUsedPercent > 0.11 {
		t.Errorf("SecondaryUsedPercent = %v, want 0.10", acc.Usage.SecondaryUsedPercent)
	}
}

func zaiSyncHandler(status int, body string) *proxyHandler {
	return &proxyHandler{
		cfg:  &config{zaiBase: mustParse("http://mock-zai.local/api/anthropic")},
		pool: newPoolState(nil, false),
		transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	}
}

func TestSyncZAIUsageRetiresKeyRejectedInsideHTTP200(t *testing.T) {
	h := zaiSyncHandler(http.StatusOK, `{"code":1000,"msg":"身份验证失败。","success":false}`)
	acc := &Account{Type: AccountTypeZAI, ID: "zai_revoked", AccessToken: "revoked-key", PlanType: "coding_plan"}

	if err := h.usagePoller().syncZAIUsage(time.Now(), acc); err == nil {
		t.Fatal("expected the sync to fail when Z.ai rejects the credential")
	}
	if !acc.Dead {
		t.Fatal("a credential Z.ai rejected must mark the account dead")
	}

	dead := &Account{Type: AccountTypeZAI, ID: "zai_dead", AccessToken: "revoked-key", PlanType: "coding_plan", Dead: true}
	if err := h.usagePoller().syncZAIUsage(time.Now(), dead); err == nil || !dead.Dead {
		t.Fatalf("rejected credential revived a dead account: dead=%v err=%v", dead.Dead, err)
	}
}

func TestSyncZAIUsageKeepsAccountOnTransientEnvelopeFailure(t *testing.T) {
	h := zaiSyncHandler(http.StatusOK, `{"code":1302,"msg":"Rate limit reached for requests","success":false}`)
	before := map[string]DiscoveredModel{"glm-5.3": {ID: "glm-5.3", DisplayName: "GLM-5.3"}}
	acc := &Account{Type: AccountTypeZAI, ID: "zai_limited", AccessToken: "key", PlanType: "coding_plan", Models: before}

	if err := h.usagePoller().syncZAIUsage(time.Now(), acc); err == nil {
		t.Fatal("expected the sync to fail on a rejected model list")
	}
	if acc.Dead {
		t.Fatal("a rate-limited model list must not mark the account dead")
	}
	if !reflect.DeepEqual(acc.Models, before) {
		t.Fatalf("models = %#v, want the previous catalog %#v", acc.Models, before)
	}
}

func TestSyncZAIUsageAppliesCatalogMetadataAndDropsRetiredModels(t *testing.T) {
	body := `{"code":0,"msg":"","success":true,"data":[{"id":"glm-5.3"},{"id":"glm-5.4"},{"id":"glm-5.3-highspeed"}]}`
	h := zaiSyncHandler(http.StatusOK, body)
	acc := &Account{
		Type:        AccountTypeZAI,
		ID:          "zai_catalog",
		AccessToken: "key",
		PlanType:    "coding_plan",
		Models:      map[string]DiscoveredModel{"glm-4.7": {ID: "glm-4.7", DisplayName: "GLM-4.7", ContextWindow: 1000000}},
	}

	if err := h.usagePoller().syncZAIUsage(time.Now(), acc); err != nil {
		t.Fatalf("syncZAIUsage failed: %v", err)
	}
	if _, ok := acc.Models["glm-4.7"]; ok {
		t.Fatal("a model Z.ai no longer lists must leave the account catalog")
	}
	known := acc.Models["glm-5.3"]
	if known.DisplayName != "GLM-5.3" || known.ContextWindow != 1000000 || known.MaxOutputTokens != 131072 || !known.Reasoning || !known.WebSearch {
		t.Fatalf("catalog model metadata = %#v", known)
	}
	if !reflect.DeepEqual(known.Modalities, []string{"text"}) {
		t.Fatalf("catalog model modalities = %#v, want [text]", known.Modalities)
	}
	flagship := acc.Models["glm-5.4"]
	if flagship.DisplayName != "GLM-5.4" || flagship.ContextWindow != 1000000 || flagship.MaxOutputTokens != 131072 || !flagship.Reasoning || !flagship.WebSearch {
		t.Fatalf("GLM-5.4 metadata = %#v", flagship)
	}
	if !reflect.DeepEqual(flagship.Modalities, []string{"text", "image"}) {
		t.Fatalf("GLM-5.4 modalities = %#v, want [text image]", flagship.Modalities)
	}
	unknown := acc.Models["glm-5.3-highspeed"]
	if unknown.DisplayName != "GLM-5.3-HIGHSPEED" || unknown.ContextWindow != 0 || unknown.Reasoning {
		t.Fatalf("unknown model metadata = %#v, want upstream facts only", unknown)
	}

	snapshot, err := fetchProviderModels(context.Background(), h.transport, NewZAIProvider(h.cfg.zaiBase), acc)
	if err != nil {
		t.Fatalf("fetchProviderModels failed: %v", err)
	}
	if !reflect.DeepEqual(acc.Models, snapshot.Models) {
		t.Fatalf("usage sync models = %#v, discovery models = %#v", acc.Models, snapshot.Models)
	}
}

func TestDiscoveredZAICatalogModelsKeepReasoningForPoolAuto(t *testing.T) {
	h := zaiSyncHandler(http.StatusOK, `{"code":0,"success":true,"data":[{"id":"glm-5.3"},{"id":"glm-5.3-flash"}]}`)
	acc := &Account{Type: AccountTypeZAI, ID: "zai_auto", AccessToken: "key", PlanType: "coding_plan"}
	if err := h.usagePoller().syncZAIUsage(time.Now(), acc); err != nil {
		t.Fatalf("syncZAIUsage failed: %v", err)
	}
	pool := newPoolState([]*Account{acc}, false)

	for _, model := range []string{"glm-5.3", "glm-5.3-flash"} {
		if ok, reason := isModelCompatible(model, RequestCapabilities{Modalities: []string{"text"}, Reasoning: true, WebSearch: true}, pool); !ok {
			t.Fatalf("%s rejected for a reasoning request: %s", model, reason)
		}
	}
}

type zaiPATHarness struct {
	h        *proxyHandler
	zai      *ZAIProvider
	fake     *fakeZAITokens
	upstream *attemptUpstream
	base     *url.URL
}

func newZAIPATHarness(t *testing.T, z http.Handler, respond func(n int, r *http.Request) (*http.Response, error)) *zaiPATHarness {
	t.Helper()
	fake := newFakeZAITokens(t)
	if z == nil {
		z = fake
	}
	server := httptest.NewServer(z)
	t.Cleanup(server.Close)
	base, _ := url.Parse(server.URL + "/api/anthropic")
	zai := NewZAIProvider(base)
	tokens := zai.projectTokens(server.Client().Transport)
	tokens.sleep = func(context.Context, time.Duration) error { return nil }
	tokens.jitter = func(time.Duration) time.Duration { return 0 }
	upstream := &attemptUpstream{respond: respond}
	other := &url.URL{Scheme: "https", Host: "upstream.test"}
	return &zaiPATHarness{
		h: &proxyHandler{
			cfg:              &config{zaiBase: base},
			transport:        upstream,
			refreshTransport: server.Client().Transport,
			pool:             newPoolState(nil, false),
			registry:         NewProviderRegistry(NewCodexProvider(other, other, other), NewClaudeProvider(other), nil, zai),
		},
		zai: zai, fake: fake, upstream: upstream, base: base,
	}
}

const zaiPATFile = `{"auth_type":"oauth_pat","user_id":"user-1","zai_access_token":"oauth-1","plan_type":"coding_plan","email":"person@example.com"}`

func (z *zaiPATHarness) load(t *testing.T, content string) *Account {
	t.Helper()
	path := filepath.Join(t.TempDir(), "zai-pat.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	acc, err := z.zai.LoadAccount("zai-pat.json", path, []byte(content))
	if err != nil || acc == nil {
		t.Fatalf("load: %v %v", acc, err)
	}
	acc.vault = plainTestVault()
	return acc
}

func (z *zaiPATHarness) send(t *testing.T, acc *Account) *http.Response {
	t.Helper()
	resp, err := z.attempt(acc)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (z *zaiPATHarness) attempt(acc *Account) (*http.Response, error) {
	body := `{"model":"glm-5.3","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	in := httptest.NewRequest(http.MethodPost, "http://proxy.test/v1/messages", strings.NewReader(body))
	in.Header.Set("Content-Type", "application/json")
	resp, _, _, err := z.h.tryOnce(context.Background(), in, []byte(body), z.base, z.zai, acc, "req-zai", wire.TranslateNone, "glm-5.3", "user-1", "", "")
	return resp, err
}

func (z *zaiPATHarness) keys() []string {
	z.upstream.mu.Lock()
	defer z.upstream.mu.Unlock()
	var keys []string
	for _, r := range z.upstream.requests {
		keys = append(keys, r.Header.Get("X-Api-Key"))
	}
	return keys
}

func readZAIFile(t *testing.T, acc *Account) string {
	t.Helper()
	raw, err := os.ReadFile(acc.File)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func zaiFileFields(t *testing.T, acc *Account) map[string]any {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal([]byte(readZAIFile(t, acc)), &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func zaiPATOK(int, *http.Request) (*http.Response, error) {
	return attemptResponse(http.StatusOK, nil, `{"id":"msg"}`), nil
}

func TestZAIPATLegacyOAuthFileLoadsAsBefore(t *testing.T) {
	z := newZAIPATHarness(t, nil, zaiPATOK)
	acc := z.load(t, `{"auth_type":"oauth","api_key":"legacy-key","user_id":"user-1","business_token":"biz","zcode_jwt":"jwt","plan_type":"coding_plan"}`)
	if acc.AccessToken != "legacy-key" || acc.RefreshToken != "" || acc.zai.projectToken || accountNeedsRefresh(acc) {
		t.Fatalf("legacy account = access %q refresh %q pat %v", acc.AccessToken, acc.RefreshToken, acc.zai.projectToken)
	}
	if resp := z.send(t, acc); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if keys := z.keys(); !reflect.DeepEqual(keys, []string{"legacy-key"}) || z.fake.logins.Load() != 0 {
		t.Fatalf("keys = %v logins = %d", keys, z.fake.logins.Load())
	}
	if err := saveAccount(nil, acc); err != nil || zaiFileFields(t, acc)["api_key"] != "legacy-key" {
		t.Fatalf("save: %v %s", err, readZAIFile(t, acc))
	}
}

func TestZAIPATAccountIssuesTokenOnFirstRequest(t *testing.T) {
	z := newZAIPATHarness(t, nil, zaiPATOK)
	acc := z.load(t, zaiPATFile)
	if acc.AccessToken != "" || acc.RefreshToken != "oauth-1" || !acc.zai.projectToken || !accountNeedsRefresh(acc) {
		t.Fatalf("loaded = access %q refresh %q pat %v", acc.AccessToken, acc.RefreshToken, acc.zai.projectToken)
	}
	if resp := z.send(t, acc); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if keys := z.keys(); !reflect.DeepEqual(keys, []string{"pat-1"}) || z.fake.issues.Load() != 1 {
		t.Fatalf("keys = %v issues = %d", keys, z.fake.issues.Load())
	}
	fields := zaiFileFields(t, acc)
	for field, want := range map[string]string{"organization_id": "org-1", "project_id": "proj-1", "api_key_id": "key-1", "zai_access_token": "oauth-1"} {
		if fields[field] != want {
			t.Errorf("file %s = %v, want %s", field, fields[field], want)
		}
	}
	if file := readZAIFile(t, acc); strings.Contains(file, "pat-1") || strings.Contains(file, "business-") || fields["api_key"] != nil {
		t.Fatalf("file holds a runtime credential: %s", file)
	}
	z.send(t, acc)
	if keys := z.keys(); keys[1] != "pat-1" || z.fake.issues.Load() != 1 {
		t.Fatalf("keys = %v issues = %d", keys, z.fake.issues.Load())
	}
}

func TestZAIPATRenewedWhenAboutToExpire(t *testing.T) {
	z := newZAIPATHarness(t, nil, zaiPATOK)
	acc := z.load(t, zaiPATFile)
	z.send(t, acc)
	shift := 3481 * time.Second
	z.zai.tokens.now = func() time.Time { return time.Now().Add(shift) }
	acc.mu.Lock()
	acc.ExpiresAt = acc.ExpiresAt.Add(-shift)
	acc.zai.renewAt = acc.zai.renewAt.Add(-shift)
	acc.mu.Unlock()
	if !accountNeedsRefresh(acc) {
		t.Fatal("a PAT with 119 s left is not due for renewal")
	}
	z.send(t, acc)
	if keys := z.keys(); !reflect.DeepEqual(keys, []string{"pat-1", "pat-2"}) {
		t.Fatalf("keys = %v", keys)
	}
}

func TestZAIPATUnauthorizedReissuesOnce(t *testing.T) {
	t.Run("retry succeeds", func(t *testing.T) {
		z := newZAIPATHarness(t, nil, func(n int, _ *http.Request) (*http.Response, error) {
			if n == 1 {
				return attemptResponse(http.StatusUnauthorized, nil, `{"error":"token expired"}`), nil
			}
			return attemptResponse(http.StatusOK, nil, `{"id":"msg"}`), nil
		})
		acc := z.load(t, zaiPATFile)
		if resp := z.send(t, acc); resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		if keys := z.keys(); !reflect.DeepEqual(keys, []string{"pat-1", "pat-2"}) {
			t.Fatalf("keys = %v", keys)
		}
	})
	t.Run("second refusal fails without a loop", func(t *testing.T) {
		z := newZAIPATHarness(t, nil, func(int, *http.Request) (*http.Response, error) {
			return attemptResponse(http.StatusUnauthorized, nil, `{"error":"no"}`), nil
		})
		acc := z.load(t, zaiPATFile)
		if resp := z.send(t, acc); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		if keys := z.keys(); !reflect.DeepEqual(keys, []string{"pat-1", "pat-2"}) || z.fake.issues.Load() != 2 {
			t.Fatalf("keys = %v issues = %d", keys, z.fake.issues.Load())
		}
		if acc.NeedsLogin || acc.RefreshToken != "oauth-1" {
			t.Fatal("a refused PAT retired the OAuth login")
		}
	})
}

func TestZAIPATRefusedOAuthNeedsLogin(t *testing.T) {
	fake := newFakeZAITokens(t)
	refusing := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/z/login" {
			fake.logins.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":401,"msg":"token expired"}`))
			return
		}
		fake.ServeHTTP(w, r)
	})
	z := newZAIPATHarness(t, refusing, zaiPATOK)
	acc := z.load(t, zaiPATFile)
	if _, err := z.attempt(acc); err == nil || z.upstream.count() != 0 {
		t.Fatalf("err = %v upstream = %d", err, z.upstream.count())
	}

	acc.mu.Lock()
	needsLogin, dead, refresh, reason := acc.NeedsLogin, acc.Dead, acc.RefreshToken, acc.AuthError
	acc.mu.Unlock()
	if !needsLogin || !dead || refresh != "" || !strings.Contains(reason, "sign in again") {
		t.Fatalf("needs_login=%v dead=%v refresh=%q reason=%q", needsLogin, dead, refresh, reason)
	}
	logins := fake.logins.Load()
	if accountNeedsRefresh(acc) {
		t.Fatal("a retired account is still due for refresh")
	}
	if err := z.h.usagePoller().syncZAIUsage(time.Now(), acc); err != nil {
		t.Fatal(err)
	}
	if fake.logins.Load() != logins {
		t.Fatal("the refused login was tried again")
	}
	if fields := zaiFileFields(t, acc); fields["needs_login"] != true || fields["dead"] != true || fields["zai_access_token"] != "oauth-1" {
		t.Fatalf("file = %v", fields)
	}
	reloaded, err := z.zai.LoadAccount("zai-pat.json", acc.File, []byte(readZAIFile(t, acc)))
	if err != nil || !reloaded.NeedsLogin || !reloaded.Dead || reloaded.RefreshToken != "" {
		t.Fatalf("reloaded = %+v %v", reloaded, err)
	}
}

func TestZAIPATReloadKeepsTokenInMemory(t *testing.T) {
	z := newZAIPATHarness(t, nil, zaiPATOK)
	acc := z.load(t, zaiPATFile)
	z.send(t, acc)
	reloaded, err := z.zai.LoadAccount("zai-pat.json", acc.File, []byte(readZAIFile(t, acc)))
	if err != nil {
		t.Fatal(err)
	}
	copyAccountFileState(acc, reloaded)
	if acc.AccessToken != "pat-1" || accountNeedsRefresh(acc) || acc.zai.location.APIKeyID != "key-1" {
		t.Fatalf("after reload access=%q due=%v location=%+v", acc.AccessToken, accountNeedsRefresh(acc), acc.zai.location)
	}
	relogin, _ := z.zai.LoadAccount("zai-pat.json", acc.File, []byte(strings.Replace(zaiPATFile, "oauth-1", "oauth-2", 1)))
	copyAccountFileState(acc, relogin)
	if acc.AccessToken != "" || acc.RefreshToken != "oauth-2" {
		t.Fatalf("after relogin access=%q refresh=%q", acc.AccessToken, acc.RefreshToken)
	}
}

func TestZAIPATIncompleteFileRefused(t *testing.T) {
	zai := NewZAIProvider(nil)
	for _, content := range []string{
		`{"auth_type":"oauth_pat","user_id":"user-1","plan_type":"coding_plan"}`,
		`{"auth_type":"oauth_pat","zai_access_token":"oauth-1","plan_type":"coding_plan"}`,
		`{"auth_type":"oauth_pat","user_id":"user-1","zai_access_token":"oauth-1"}`,
	} {
		if _, err := zai.LoadAccount("a.json", "a.json", []byte(content)); err == nil {
			t.Errorf("accepted %s", content)
		}
	}
}

const zaiQuotaSample = `{"code":200,"msg":"Operation successful","data":{"limits":[
	{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":1,"nextResetTime":1778753640304},
	{"type":"TOKENS_LIMIT","unit":6,"number":1,"percentage":30,"nextResetTime":1779000000000},
	{"type":"TIME_LIMIT","unit":5,"number":1,"usage":100,"currentValue":80,"remaining":20,"percentage":80,"nextResetTime":1781345721976}
],"level":"pro"},"success":true}`

func TestZAIQuotaUsageMapsPromptPools(t *testing.T) {
	quota, err := parseZAIQuota([]byte(zaiQuotaSample))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	snap, ok := quota.usage(now)
	if !ok || snap.Source != "zai-quota" || !snap.RetrievedAt.Equal(now) {
		t.Fatalf("usage = %+v ok=%v", snap, ok)
	}
	if !snap.PrimaryUsageReported || snap.PrimaryUsedPercent != 0.01 || snap.PrimaryWindowMinutes != 300 || !snap.PrimaryResetAt.Equal(time.UnixMilli(1778753640304)) {
		t.Fatalf("5-hour pool = %v%% %d min reset %v", snap.PrimaryUsedPercent, snap.PrimaryWindowMinutes, snap.PrimaryResetAt)
	}
	if !snap.SecondaryUsageReported || snap.SecondaryUsedPercent != 0.30 || snap.SecondaryWindowMinutes != 7*24*60 || !snap.SecondaryResetAt.Equal(time.UnixMilli(1779000000000)) {
		t.Fatalf("weekly pool = %v%% %d min reset %v", snap.SecondaryUsedPercent, snap.SecondaryWindowMinutes, snap.SecondaryResetAt)
	}

	monthly, _ := parseZAIQuota([]byte(strings.Replace(zaiQuotaSample, `"unit":6`, `"unit":9`, 1)))
	if snap, _ := monthly.usage(now); snap.SecondaryUsageReported || snap.SecondaryUsedPercent != 0 || !snap.SecondaryResetAt.IsZero() {
		t.Fatalf("tool quota leaked into the secondary window: %+v", snap)
	}
	team, _ := parseZAIQuota([]byte(`{"code":200,"data":{"limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":40}]}}`))
	if snap, ok := team.usage(now); !ok || snap.PrimaryUsedPercent != 0.40 || !snap.PrimaryResetAt.IsZero() {
		t.Fatalf("team pool = %+v ok=%v", snap, ok)
	}
}

func TestZAIQuotaUsageWithoutLimitsInventsNothing(t *testing.T) {
	for _, body := range []string{
		`{"code":200,"data":{"level":"lite"}}`,
		`{"code":200,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5}]}}`,
	} {
		quota, err := parseZAIQuota([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := quota.usage(time.Now())
		if snap.PrimaryUsageReported || snap.SecondaryUsageReported || snap.PrimaryUsedPercent != 0 || !snap.PrimaryResetAt.IsZero() || !snap.SecondaryResetAt.IsZero() {
			t.Fatalf("%s invented usage: %+v", body, snap)
		}
	}
}

func zaiUsageHarness(t *testing.T, quota func() (int, string)) (*proxyHandler, *Account, *[]string) {
	t.Helper()
	var quotaAuth []string
	base, _ := url.Parse("http://mock-zai.local/api/anthropic")
	h := &proxyHandler{
		cfg:  &config{zaiBase: base},
		pool: newPoolState(nil, false),
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/anthropic/v1/models":
				return zaiTestResponse(200, `{"data":[{"id":"glm-5.3","display_name":"GLM-5.3"}]}`), nil
			case "/api/monitor/usage/quota/limit":
				quotaAuth = append(quotaAuth, req.Header.Get("Authorization"))
				status, body := quota()
				return zaiTestResponse(status, body), nil
			}
			t.Errorf("unexpected request %s", req.URL)
			return zaiTestResponse(404, `{}`), nil
		}),
	}
	acc := &Account{Type: AccountTypeZAI, ID: "zai-usage", AccessToken: "plan-key", PlanType: "coding_plan", Usage: UsageSnapshot{Source: "config"}}
	return h, acc, &quotaAuth
}

func TestZAIUsageSyncReadsCodingPlanQuota(t *testing.T) {
	h, acc, auth := zaiUsageHarness(t, func() (int, string) { return 200, zaiQuotaSample })
	if err := h.usagePoller().syncZAIUsage(time.Now(), acc); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*auth, []string{"plan-key"}) {
		t.Fatalf("quota Authorization = %v, want the bare key", *auth)
	}
	if !acc.Usage.PrimaryUsageReported || acc.Usage.PrimaryUsedPercent != 0.01 || acc.Usage.PrimaryWindowMinutes != 300 ||
		!acc.Usage.SecondaryUsageReported || acc.Usage.SecondaryUsedPercent != 0.30 || acc.Usage.Source != "zai-quota" {
		t.Fatalf("usage = %+v", acc.Usage)
	}
}

func TestZAIUsageQuotaFailureKeepsAccount(t *testing.T) {
	for name, answer := range map[string][2]any{
		"server error": {500, `{}`},
		"refused":      {401, `{"code":401,"msg":"token expired"}`},
		"no limits":    {200, `{"code":200,"data":{"level":"lite"}}`},
		"not json":     {200, `<html>`},
	} {
		t.Run(name, func(t *testing.T) {
			h, acc, _ := zaiUsageHarness(t, func() (int, string) { return answer[0].(int), answer[1].(string) })
			if err := h.usagePoller().syncZAIUsage(time.Now(), acc); err != nil {
				t.Fatal(err)
			}
			if acc.Dead || acc.Usage.PrimaryUsageReported || acc.Usage.SecondaryUsageReported || !acc.Usage.PrimaryResetAt.IsZero() || len(acc.Models) == 0 {
				t.Fatalf("dead=%v usage=%+v models=%d", acc.Dead, acc.Usage, len(acc.Models))
			}
		})
	}
}

func TestZAIAccountListingShowsAuthKindWithoutTokens(t *testing.T) {
	zai := NewZAIProvider(nil)
	load := func(name, content string) *Account {
		acc, err := zai.LoadAccount(name+".json", name+".json", []byte(content))
		if err != nil || acc == nil {
			t.Fatalf("%s: %v %v", name, acc, err)
		}
		return acc
	}
	pat := load("zai-pat", `{"auth_type":"oauth_pat","user_id":"u-1","zai_access_token":"LEAK-oauth","plan_type":"coding_plan","plan_level":"pro","needs_login":true,"dead":true}`)
	legacy := load("zai-legacy", `{"auth_type":"oauth","api_key":"LEAK-legacy","user_id":"u-2","business_token":"LEAK-biz","zcode_jwt":"LEAK-jwt","plan_type":"coding_plan"}`)
	manual := load("zai-key", `{"api_key":"LEAK-key","plan_type":"coding_plan","plan_level":"Lite"}`)
	pat.AccessToken = "LEAK-pat"
	p := newPoolState([]*Account{pat, legacy, manual}, false)
	h := &proxyHandler{pool: p}
	if err := ensureTestPassport(t, h); err != nil {
		t.Fatal(err)
	}
	addTestPassportOperator(t, h.passport, "zai-reader")
	if err := h.passport.initializeAccountAuthority(p.allAccounts()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.serveAccounts(rec, contributionRequestActor(httptest.NewRequest(http.MethodGet, "/api/account-table", nil), "zai-reader"))
	if strings.Contains(rec.Body.String(), "LEAK-") {
		t.Fatalf("listing leaked a credential: %s", rec.Body.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	got := map[string][3]any{}
	for _, row := range rows {
		got[row["id"].(string)] = [3]any{row["zai_auth"], row["plan_level"], row["needs_login"]}
	}
	want := map[string][3]any{
		"zai-pat":    {"oauth_pat", "pro", true},
		"zai-legacy": {"oauth", nil, nil},
		"zai-key":    {"api_key", "lite", nil},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
}

func TestZAIPATTransientAndNotFoundFailureDoNotBlockRefresh(t *testing.T) {
	t.Run("transient 503", func(t *testing.T) {
		z := newZAIPATHarness(t, nil, zaiPATOK)
		pass := z.fake.issue
		z.fake.issue = func(n int) (int, any) {
			if n <= 2 {
				return http.StatusServiceUnavailable, map[string]any{"code": 503}
			}
			return pass(n)
		}
		acc := z.load(t, zaiPATFile)
		if _, err := z.attempt(acc); err == nil {
			t.Fatal("expected initial attempt to fail during upstream outage")
		}
		if acc.RefreshBlocked || !accountNeedsRefresh(acc) {
			t.Fatalf("transient outage blocked refresh: blocked=%v needs=%v", acc.RefreshBlocked, accountNeedsRefresh(acc))
		}
		if resp := z.send(t, acc); resp.StatusCode != http.StatusOK {
			t.Fatalf("status after recovery = %d", resp.StatusCode)
		}
	})

	t.Run("stale key 404 relocates on next request", func(t *testing.T) {
		z := newZAIPATHarness(t, nil, zaiPATOK)
		pass := z.fake.issue
		z.fake.issue = func(n int) (int, any) {
			if n == 1 {
				return http.StatusNotFound, map[string]any{"code": 404}
			}
			return pass(n)
		}
		acc := z.load(t, `{"auth_type":"oauth_pat","user_id":"user-1","zai_access_token":"oauth-1","organization_id":"org-1","project_id":"proj-1","api_key_id":"stale-key","plan_type":"coding_plan"}`)
		if _, err := z.attempt(acc); err == nil {
			t.Fatal("expected first attempt with stale key ID to fail")
		}
		if acc.RefreshBlocked || !accountNeedsRefresh(acc) {
			t.Fatalf("stale key 404 blocked refresh: blocked=%v needs=%v", acc.RefreshBlocked, accountNeedsRefresh(acc))
		}
		if resp := z.send(t, acc); resp.StatusCode != http.StatusOK {
			t.Fatalf("status after key relocation = %d", resp.StatusCode)
		}
		if z.fake.locates.Load() != 1 || acc.zai.location.APIKeyID != "key-1" {
			t.Fatalf("locates=%d location=%+v", z.fake.locates.Load(), acc.zai.location)
		}
	})
}

func TestZAIPATUsagePollerPollIssuesInitialToken(t *testing.T) {
	z := newZAIPATHarness(t, nil, func(_ int, r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/anthropic/v1/models":
			if r.Header.Get("X-Api-Key") != "pat-1" {
				return attemptResponse(http.StatusUnauthorized, nil, `{}`), nil
			}
			return attemptResponse(http.StatusOK, nil, `{"data":[{"id":"glm-5.3","display_name":"GLM-5.3"}]}`), nil
		case "/api/monitor/usage/quota/limit":
			if r.Header.Get("Authorization") != "pat-1" {
				return attemptResponse(http.StatusUnauthorized, nil, `{}`), nil
			}
			return attemptResponse(http.StatusOK, nil, zaiQuotaSample), nil
		}
		return attemptResponse(http.StatusNotFound, nil, `{}`), nil
	})
	acc := z.load(t, zaiPATFile)
	z.h.cfg.usageRefresh = time.Hour
	z.h.pool = newPoolState([]*Account{acc}, false)
	z.h.usagePoller().poll()
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if acc.AccessToken != "pat-1" || len(acc.Models) == 0 || acc.Usage.Source != "zai-quota" || !acc.Usage.PrimaryUsageReported {
		t.Fatalf("poll() did not initialize PAT/models/quota: access=%q models=%d usage=%+v", acc.AccessToken, len(acc.Models), acc.Usage)
	}
}

func TestZAIPATBusinessLoginInvalidResponseDoesNotRetireAccount(t *testing.T) {
	fake := newFakeZAITokens(t)
	broken := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth/z/login" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<html>maintenance</html>`))
			return
		}
		fake.ServeHTTP(w, r)
	})
	z := newZAIPATHarness(t, broken, zaiPATOK)
	acc := z.load(t, zaiPATFile)
	if _, err := z.attempt(acc); err == nil {
		t.Fatal("expected attempt to fail on HTML response")
	}
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if acc.Dead || acc.NeedsLogin || acc.RefreshToken != "oauth-1" || acc.RefreshBlocked {
		t.Fatalf("HTML glitch retired account: dead=%v needs_login=%v refresh=%q blocked=%v", acc.Dead, acc.NeedsLogin, acc.RefreshToken, acc.RefreshBlocked)
	}
}

func TestZAIPATResurrectRefusesNeedsLoginWithoutOAuthToken(t *testing.T) {
	z := newZAIPATHarness(t, nil, zaiPATOK)
	acc := z.load(t, zaiPATFile)
	z.h.pool = newPoolState([]*Account{acc}, false)
	markZAIReloginRequired(nil, z.zai, acc)

	rec := httptest.NewRecorder()
	z.h.resurrectAccount(rec, acc.ID)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("resurrect status = %d %s, want 400", rec.Code, rec.Body.String())
	}
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if !acc.Dead || !acc.NeedsLogin {
		t.Fatalf("account state mutated on refused resurrect: dead=%v needs_login=%v", acc.Dead, acc.NeedsLogin)
	}
}

func TestZAIPATConcurrentSaveAndSetAuthHeaders(t *testing.T) {
	z := newZAIPATHarness(t, nil, zaiPATOK)
	acc := z.load(t, zaiPATFile)
	if err := z.h.refresher().refresh(context.Background(), acc); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 20 {
				switch (i + j) % 4 {
				case 0:
					req := httptest.NewRequest(http.MethodPost, "https://api.z.ai/api/anthropic/v1/messages", nil)
					z.zai.SetAuthHeaders(req, acc)
					if xKey, auth := req.Header.Get("X-Api-Key"), req.Header.Get("Authorization"); auth != "Bearer "+xKey {
						t.Errorf("mismatched auth headers: X-Api-Key=%q Authorization=%q", xKey, auth)
					}
				case 1:
					_ = saveZAIAccount(acc)
				case 2:
					acc.mu.Lock()
					acc.Models = map[string]DiscoveredModel{"glm-5.3": {ID: "glm-5.3"}}
					acc.ModelsFetchedAt = time.Now()
					acc.mu.Unlock()
				case 3:
					z.zai.dropProjectToken(acc)
					_ = z.h.refresher().refresh(context.Background(), acc)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestZAIParseUsageHeadersDoesNotOverwriteQuota(t *testing.T) {
	provider := NewZAIProvider(nil)
	acc := &Account{
		Type: AccountTypeZAI,
		ID:   "zai-quota-kept",
		Usage: UsageSnapshot{
			Source:               "zai-quota",
			PrimaryUsedPercent:   0.15,
			PrimaryUsageReported: true,
			PrimaryWindowMinutes: 300,
			primarySet:           true,
		},
	}
	provider.ParseUsageHeaders(acc, http.Header{
		"X-Ratelimit-Requests-Utilization": []string{"0.90"},
		"X-Ratelimit-Tokens-Utilization":   []string{"0.85"},
	})
	if acc.Usage.Source != "zai-quota" || acc.Usage.PrimaryUsedPercent != 0.15 || acc.Usage.SecondaryUsedPercent != 0 {
		t.Fatalf("headers overwrote Coding Plan quota: %+v", acc.Usage)
	}
}

func TestZAIQuotaHasPlanRejectsNonPlanLevelsAndToolOnlyLimits(t *testing.T) {
	for _, body := range []string{
		`{"code":200,"data":{"level":"free"}}`,
		`{"code":200,"data":{"level":"none"}}`,
		`{"code":200,"data":{"level":"payg"}}`,
		`{"code":200,"data":{"limits":[{"type":"TIME_LIMIT","unit":5,"number":1,"percentage":10}]}}`,
	} {
		quota, err := parseZAIQuota([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if quota.hasPlan() {
			t.Errorf("%s unexpectedly classified as Coding Plan", body)
		}
	}
}
