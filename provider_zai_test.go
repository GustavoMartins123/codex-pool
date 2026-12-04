package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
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
			"input_tokens":              float64(100),
			"output_tokens":             float64(50),
			"cache_read_input_tokens":   float64(20),
			"service_tier":              "standard",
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
