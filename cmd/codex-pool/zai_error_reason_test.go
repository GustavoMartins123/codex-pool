package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestZAIRefusalsCarryTheirReason(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":{"message":"Insufficient balance or no resource package","type":"1113"}}`: ": Insufficient balance or no resource package",
		`{"code":1211,"msg":"Unknown Model"}`:                                               ": Unknown Model",
		`<html>bad gateway</html>`:                                                          "",
		`{}`:                                                                                "",
	} {
		if got := zaiReasonSuffix([]byte(body)); got != want {
			t.Fatalf("zaiReasonSuffix(%s) = %q, want %q", body, got, want)
		}
	}
	if got := zaiReasonSuffix([]byte(`{"msg":"` + strings.Repeat("x", 300) + `"}`)); len([]rune(got)) != 2+200+1 {
		t.Fatalf("long reason not trimmed: %d runes", len([]rune(got)))
	}

	base, _ := url.Parse("https://api.z.ai/api/anthropic")
	h := &proxyHandler{cfg: &config{poolDir: t.TempDir(), zaiBase: base}, registry: NewProviderRegistry(nil, nil, nil, NewZAIProvider(base)), transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return zaiTestResponse(http.StatusTooManyRequests, `{"error":{"message":"Insufficient balance or no resource package","type":"1113"}}`), nil
	})}
	attachContributionFixture(t, h, "operator")
	rec := httptest.NewRecorder()
	request := contributionRequestActor(httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/add", strings.NewReader(`{"api_key":"key"}`)), "operator")
	request.Header.Set("Content-Type", "application/json")
	h.handleZAIAdd(rec, request)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "HTTP 429: Insufficient balance or no resource package") {
		t.Fatalf("key add refusal = %d %s", rec.Code, rec.Body.String())
	}

	if err := h.validateZAICodingPlanKey(t.Context(), "key"); err == nil || !strings.Contains(err.Error(), "HTTP 429: Insufficient balance") {
		t.Fatalf("plan key refusal = %v", err)
	}
}
