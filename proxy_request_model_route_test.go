package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
