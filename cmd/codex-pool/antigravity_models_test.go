package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/routing"
)

func TestParseAntigravityModelSnapshotKeepsFullInventoryAndCapabilities(t *testing.T) {
	remaining := 0.42
	body := []byte(`{
		"models": {
			"gemini-new": {
				"displayName": "Gemini New",
				"maxTokens": 1000000,
				"maxOutputTokens": 65536,
				"supportsImages": true,
				"supportsThinking": true,
				"thinkingBudget": 24576,
				"recommended": false,
				"supportedMimeTypes": {"image/png": true, "audio/wav": false},
				"quotaInfo": {"remainingFraction": 0.42, "resetTime": "2026-07-15T00:00:00Z"},
				"futureCapability": {"enabled": true}
			}
		},
		"webSearchModelIds": ["gemini-new"],
		"deprecatedModelIds": {"gemini-old": {"newModelId": "gemini-new"}},
		"futureTopLevel": true
	}`)
	snapshot, err := parseAntigravityModelSnapshot(body, time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	model, ok := snapshot.Models["gemini-new"]
	if !ok {
		t.Fatal("full models map entry was not imported")
	}
	if model.DisplayName != "Gemini New" || model.MaxTokens != 1000000 || model.MaxOutputTokens != 65536 || !model.SupportsImages || !model.SupportsThinking || !model.WebSearch {
		t.Fatalf("capabilities were not preserved: %#v", model)
	}
	if model.Quota.RemainingFraction == nil || *model.Quota.RemainingFraction != remaining {
		t.Fatalf("quota was not parsed: %#v", model.Quota)
	}
	if _, ok := model.Raw["futureCapability"]; !ok {
		t.Fatal("unknown model fields must remain available for schema-drift diagnostics")
	}
	if _, ok := snapshot.Raw["futureTopLevel"]; !ok {
		t.Fatal("unknown top-level fields must remain available for schema-drift diagnostics")
	}
	if snapshot.Deprecated["gemini-old"] != "gemini-new" {
		t.Fatalf("deprecated alias missing: %#v", snapshot.Deprecated)
	}
	if _, err := json.Marshal(snapshot); err != nil {
		t.Fatalf("snapshot is not durable JSON: %v", err)
	}
}

func TestParseAntigravityModelSnapshotHidesInternalAndRetiredModels(t *testing.T) {
	body := []byte(`{"models":{
		"chat_20706":{},
		"tab_flash_lite_preview":{},
		"gemini-2.5-flash-thinking":{"displayName":"wrong"},
		"gemini-2.5-pro":{"displayName":"Gemini 2.5 Pro"},
		"gemini-2.5-flash":{"displayName":"Gemini 3.1 Flash Lite"},
		"gemini-2.5-flash-lite":{"displayName":"Gemini 3.1 Flash Lite"},
		"gemini-pro-agent":{"displayName":"Gemini 3.1 Pro (High)"},
		"gemini-3.1-pro-high":{"displayName":"Gemini 3.1 Pro (High)"}
	},"deprecatedModelIds":{"gemini-3.1-pro-high":{"newModelId":"gemini-pro-agent"}}}`)
	snapshot, err := parseAntigravityModelSnapshot(body, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"chat_20706", "tab_flash_lite_preview", "gemini-2.5-flash-thinking", "gemini-2.5-pro"} {
		if _, exists := snapshot.Models[id]; exists {
			t.Fatalf("internal or retired model %q was advertised", id)
		}
	}
	if snapshot.Models["gemini-2.5-flash"].DisplayName != "Gemini 2.5 Flash" || snapshot.Models["gemini-2.5-flash-lite"].DisplayName != "Gemini 2.5 Flash Lite" {
		t.Fatalf("legacy display names were not corrected: %#v", snapshot.Models)
	}
	registry := &antigravityModelRegistry{accounts: make(map[string]AntigravityAccountSnapshot)}
	registry.ReplaceAccount("account", snapshot)
	models := registry.Models(nil)
	for _, model := range models {
		if model.ID == "gemini-3.1-pro-high" {
			t.Fatal("deprecated model was emitted beside its replacement")
		}
	}
}

func TestParseAntigravityModelSnapshotRepairsKnownMetadataGaps(t *testing.T) {
	body := []byte(`{"models":{
		"gemini-3.1-flash-image":{"displayName":"Gemini 3.1 Flash Image","supportsImages":true},
		"gemini-3.6-flash-tiered":{"maxTokens":1048576,"maxOutputTokens":65536},
		"gemini-3.7-flash-tiered":{"maxTokens":1048576,"maxOutputTokens":65536},
		"gemini-3.8-flash-tiered":{"maxTokens":1048576,"maxOutputTokens":65536}
	}}`)

	snapshot, err := parseAntigravityModelSnapshot(body, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	image := snapshot.Models["gemini-3.1-flash-image"]
	if image.MaxTokens != 131072 || image.MaxOutputTokens != 32768 || !image.SupportsThinking || image.SupportsTools {
		t.Fatalf("Gemini 3.1 Flash Image metadata = %#v", image)
	}
	for id, want := range map[string]string{
		"gemini-3.6-flash-tiered": "Gemini 3.6 Flash (Tiered)",
		"gemini-3.7-flash-tiered": "Gemini 3.7 Flash (Tiered)",
		"gemini-3.8-flash-tiered": "Gemini 3.8 Flash (Tiered)",
	} {
		if got := snapshot.Models[id].DisplayName; got != want {
			t.Fatalf("%s display name = %q, want %q", id, got, want)
		}
	}
}

func TestFetchAntigravityModelsUsesDailyThenProductionAndProjectBody(t *testing.T) {
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	var requests []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.URL.Host+req.URL.Path)
		body, _ := io.ReadAll(req.Body)
		if req.URL.Path == "/v1internal:retrieveUserQuotaSummary" {
			if string(body) != `{"project":"project-1"}` {
				t.Fatalf("quota summary request body = %s", body)
			}
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.4},{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.5}]}]}`)), Header: make(http.Header)}, nil
		}
		if string(body) != `{"project":"project-1"}` {
			t.Fatalf("model request body = %s, want {\"project\":\"project-1\"}", body)
		}
		if req.URL.Host == daily.Host {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable", Body: io.NopCloser(strings.NewReader("unavailable")), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"models":{"gemini-live":{"displayName":"Gemini Live"}}}`)), Header: make(http.Header)}, nil
	})
	snapshot, err := fetchAntigravityModels(context.Background(), newAntigravityRuntime(), transport, &Account{AccessToken: "token", google: googleAccountState{ProjectID: "project-1"}}, daily, production)
	if err != nil {
		t.Fatal(err)
	}
	wantRequests := "daily.example.test/v1internal:fetchAvailableModels,prod.example.test/v1internal:fetchAvailableModels,daily.example.test/v1internal:retrieveUserQuotaSummary"
	if strings.Join(requests, ",") != wantRequests || snapshot.Models["gemini-live"].DisplayName != "Gemini Live" || snapshot.QuotaSummary == nil {
		t.Fatalf("requests=%v snapshot=%#v", requests, snapshot)
	}

	// Empty project falls back defensively to {}.
	var emptyBody string
	emptyTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		if req.URL.Path == "/v1internal:fetchAvailableModels" {
			emptyBody = string(raw)
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{"models":{"gemini-live":{"displayName":"Gemini Live"}}}`)), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
	})
	if _, err := fetchAntigravityModels(context.Background(), newAntigravityRuntime(), emptyTransport, &Account{AccessToken: "token"}, daily); err != nil {
		t.Fatal(err)
	}
	if emptyBody != `{}` {
		t.Fatalf("empty project body = %s, want {}", emptyBody)
	}
}

func TestAntigravityRuntimeTransportIsolationPerAccount(t *testing.T) {
	rt := newAntigravityRuntime()
	base := &http.Transport{MaxIdleConns: 100}

	trA1 := rt.transportForAccount("ag-a", base)
	trA2 := rt.transportForAccount("ag-a", base)
	trB := rt.transportForAccount("ag-b", base)

	if trA1 != trA2 {
		t.Fatal("same account must reuse its dedicated transport")
	}
	if trA1 == trB || trA1 == base || trB == base {
		t.Fatal("different accounts must not share a transport instance")
	}

	mock := roundTripFunc(func(req *http.Request) (*http.Response, error) { return nil, nil })
	if got := rt.transportForAccount("ag-a", mock); got == nil {
		t.Fatal("non-*http.Transport round tripper should be returned")
	}
}

func TestAntigravityCanonicalModelUsesForcedPrefixAndDeprecatedAlias(t *testing.T) {
	registry := &antigravityModelRegistry{accounts: make(map[string]AntigravityAccountSnapshot)}
	registry.ReplaceAccount("account", AntigravityAccountSnapshot{
		FetchedAt:  time.Now(),
		Models:     map[string]AntigravityModelInfo{"gemini-live": {ID: "gemini-live"}},
		Deprecated: map[string]string{"gemini-old": "gemini-live"},
	})
	if got, ok := registry.Canonical("antigravity/gemini-live"); !ok || got != "gemini-live" {
		t.Fatalf("forced name resolved to %q, %v", got, ok)
	}
	if got, ok := registry.Canonical("gemini-old"); !ok || got != "gemini-live" {
		t.Fatalf("deprecated name resolved to %q, %v", got, ok)
	}
}

func TestAntigravityCatalogRequiresDiscovery(t *testing.T) {
	registry := &antigravityModelRegistry{accounts: make(map[string]AntigravityAccountSnapshot)}
	model := "gemini-3.1-pro-high"
	if _, ok := registry.Canonical(model); ok || registry.Supports("account", model) || len(registry.Models(nil)) != 0 {
		t.Fatal("an undiscovered model appeared in the catalog or became eligible")
	}

	registry.ReplaceAccount("account", AntigravityAccountSnapshot{
		FetchedAt:  time.Now(),
		Models:     map[string]AntigravityModelInfo{"gemini-new": {ID: "gemini-new"}},
		Deprecated: map[string]string{"gemini-3.1-pro-high": "gemini-new"},
	})
	if got, ok := registry.Canonical("gemini-3.1-pro-high"); !ok || got != "gemini-new" {
		t.Fatalf("snapshot deprecation must win, got %q, %v", got, ok)
	}
}

func TestAntigravityModelSelectionSkipsVerificationBlockedAccount(t *testing.T) {
	model := "gemini-verification-test"
	blocked := &Account{Type: AccountTypeAntigravity, ID: "blocked-verification", NeedsVerification: true}
	healthy := &Account{Type: AccountTypeAntigravity, ID: "healthy-verification"}
	pool := newPoolState([]*Account{blocked, healthy}, false)
	for _, account := range []*Account{blocked, healthy} {
		pool.antigravity.models.ReplaceAccount(account.ID, AntigravityAccountSnapshot{FetchedAt: time.Now(), Models: map[string]AntigravityModelInfo{model: {ID: model}}})
	}
	if got := pool.selectRoute(routing.Request{Mode: routing.MatchModelFamily, Provider: string(AccountTypeAntigravity), Model: model, Profile: string(RoutingLegacy)}).Account; got != healthy {
		t.Fatalf("selected %v, want healthy account", got)
	}
}

func TestAntigravityModelCooldownDoesNotBlockAnotherModel(t *testing.T) {
	account := &Account{Type: AccountTypeAntigravity, ID: "ag", google: googleAccountState{ModelRateLimits: map[string]time.Time{"gemini-a": time.Now().Add(time.Hour)}}}
	pool := newPoolState([]*Account{account}, false)
	pool.antigravity.models.ReplaceAccount(account.ID, AntigravityAccountSnapshot{FetchedAt: time.Now(), Models: map[string]AntigravityModelInfo{"gemini-a": {ID: "gemini-a"}, "gemini-b": {ID: "gemini-b"}}})
	req := routing.Request{Mode: routing.MatchModelFamily, Provider: string(AccountTypeAntigravity), Model: "gemini-a", Profile: string(RoutingLegacy)}
	if got := pool.selectRoute(req).Account; got != nil {
		t.Fatalf("cooling model selected account %#v", got)
	}
	req.Model = "gemini-b"
	if got := pool.selectRoute(req).Account; got != account {
		t.Fatalf("unlimited model should use the account, got %#v", got)
	}
}

func registerTestAntigravityModels(rt *antigravityRuntime, accountID string, models ...string) {
	snapshot := AntigravityAccountSnapshot{Models: make(map[string]AntigravityModelInfo, len(models))}
	for _, model := range models {
		snapshot.Models[model] = AntigravityModelInfo{ID: model, DisplayName: model}
	}
	rt.models.ReplaceAccount(accountID, snapshot)
}
