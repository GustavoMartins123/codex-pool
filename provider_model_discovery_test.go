package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/routing"
)

func TestParseProviderModelsReadsSlugWhenIDMissing(t *testing.T) {
	body := []byte(`{"models":[{"slug":"gpt-daybreak-blue-latest","display_name":"Daybreak Blue"}]}`)
	models, err := parseProviderModels(body)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := models["gpt-daybreak-blue-latest"]; !ok {
		t.Fatalf("models = %#v", models)
	}
}

func TestCodexModelsURLUsesCLIClientVersion(t *testing.T) {
	wham, _ := url.Parse("https://chatgpt.com/backend-api")
	codex := NewCodexProvider(wham, wham, nil)
	target, ok := providerModelsURL(codex)
	if !ok {
		t.Fatal("expected Codex model discovery URL")
	}
	got := target.Query().Get("client_version")
	want := codex.fingerprint.current().ClientVersion
	if got != want || got != codexDefaultClientVersion {
		t.Fatalf("client_version = %q, want CLI version %q", got, want)
	}
}

func TestSyncCodexModelsSetsCyberFromDaybreak(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cont.json")
	if err := os.WriteFile(path, []byte(`{"tokens":{"access_token":"a","refresh_token":"r"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	wham, _ := url.Parse("https://chatgpt.com/backend-api")
	codex := NewCodexProvider(wham, wham, nil)
	registry := NewProviderRegistry(codex, nil, nil)
	account := &Account{ID: "cont", Type: AccountTypeCodex, vault: plainTestVault(), File: path, AccessToken: "a"}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("client_version") != codex.fingerprint.current().ClientVersion {
			t.Fatalf("client_version = %q", req.URL.Query().Get("client_version"))
		}
		if req.Header.Get("Accept") != "*/*" {
			t.Fatalf("Accept = %q, want */*", req.Header.Get("Accept"))
		}
		if req.Header.Get("Accept-Encoding") != httpwire.CodexAcceptEncoding {
			t.Fatalf("Accept-Encoding = %q, want %q", req.Header.Get("Accept-Encoding"), httpwire.CodexAcceptEncoding)
		}
		if req.Header.Get("originator") != "codex_cli_rs" {
			t.Fatalf("originator = %q, want codex_cli_rs", req.Header.Get("originator"))
		}
		if !strings.HasPrefix(req.Header.Get("User-Agent"), "codex_cli_rs/0.177.1 (") {
			t.Fatalf("User-Agent = %q", req.Header.Get("User-Agent"))
		}
		if req.Header.Get("OpenAI-Beta") != "" || req.Header.Get("x-client-request-id") != "" {
			t.Fatalf("unexpected headers on /codex/models: beta=%q req_id=%q", req.Header.Get("OpenAI-Beta"), req.Header.Get("x-client-request-id"))
		}
		header := make(http.Header)
		header.Add("Set-Cookie", "__cf_bm=models_bm; Path=/")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-daybreak-blue-latest","display_name":"Daybreak Blue"}]}`)),
			Header:     header,
		}, nil
	})

	if err := syncProviderModels(context.Background(), nil, transport, registry, account); err != nil {
		t.Fatal(err)
	}
	if !account.codex.CyberAccess {
		t.Fatal("daybreak entitlement should mark the account cyber")
	}
	if account.codex.Cookies["__cf_bm"] != "models_bm" {
		t.Fatalf("models response did not capture __cf_bm cookie: %v", account.codex.Cookies)
	}

	transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-5.5","display_name":"GPT-5.5"}]}`)),
			Header:     make(http.Header),
		}, nil
	})
	if err := syncProviderModels(context.Background(), nil, transport, registry, account); err != nil {
		t.Fatal(err)
	}
	if account.codex.CyberAccess {
		t.Fatal("losing daybreak should clear cyber")
	}
}

func TestParseProviderModelsPreservesCapabilities(t *testing.T) {
	body := []byte(`{"data":[
		{"id":"gpt-daybreak-blue-latest","display_name":"GPT Daybreak Blue","context_window":372000,"max_output_tokens":128000},
		{"id":"k3-256k","display_name":"K3-256k","context_length":262144,"supports_reasoning":true,"supports_image_in":true,"supports_video_in":false}
	]}`)

	models, err := parseProviderModels(body)
	if err != nil {
		t.Fatal(err)
	}
	daybreak := models["gpt-daybreak-blue-latest"]
	if daybreak.DisplayName != "GPT Daybreak Blue" || daybreak.ContextWindow != 372000 || daybreak.MaxOutputTokens != 128000 {
		t.Fatalf("daybreak metadata = %#v", daybreak)
	}
	k3 := models["k3-256k"]
	if !k3.Reasoning || !containsString(k3.Modalities, "image") || containsString(k3.Modalities, "video") {
		t.Fatalf("K3-256k capabilities = %#v", k3)
	}
}

func TestFetchProviderModelsUsesProviderModelEndpoint(t *testing.T) {
	provider := NewKimiProvider(mustParse("https://api.kimi.test/coding"))
	account := &Account{ID: "kimi", Type: AccountTypeKimi, AccessToken: "secret"}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://api.kimi.test/coding/v1/models" {
			t.Fatalf("model discovery URL = %s", req.URL)
		}
		if req.Header.Get("Authorization") != "Bearer secret" {
			t.Fatalf("authorization header = %q", req.Header.Get("Authorization"))
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"k3-256k"}]}`)),
			Header:     make(http.Header),
		}, nil
	})

	snapshot, err := fetchProviderModels(context.Background(), transport, provider, account)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := snapshot.Models["k3-256k"]; !ok {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}

func TestFetchProviderModelsReadsZAIEnvelope(t *testing.T) {
	provider := NewZAIProvider(mustParse("https://api.z.ai/api/anthropic"))
	account := &Account{ID: "zai", Type: AccountTypeZAI, AccessToken: "secret"}
	respond := func(body string) http.RoundTripper {
		return roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})
	}

	rejected := `{"code":1001,"msg":"Authentication parameter not received in Header, unable to authenticate","success":false}`
	if _, err := fetchProviderModels(context.Background(), respond(rejected), provider, account); err == nil {
		t.Fatal("Z.ai rejecting the credential inside HTTP 200 was accepted as a model list")
	}
	limited := `{"code":1302,"msg":"Rate limit reached for requests","success":false}`
	if _, err := fetchProviderModels(context.Background(), respond(limited), provider, account); err == nil {
		t.Fatal("Z.ai refusing the model list inside HTTP 200 was accepted as a catalog")
	}

	snapshot, err := fetchProviderModels(context.Background(), respond(`{"code":0,"msg":"","success":true,"data":[{"id":"glm-5.3-flash"}]}`), provider, account)
	if err != nil {
		t.Fatal(err)
	}
	model := snapshot.Models["glm-5.3-flash"]
	if model.DisplayName != "GLM-5.3-Flash" || model.ContextWindow != 1000000 || model.MaxOutputTokens != 131072 || !model.Reasoning || !model.WebSearch {
		t.Fatalf("glm-5.3-flash = %#v", model)
	}
}

func TestFetchCodexModelsKeepsUpstreamCatalogEntries(t *testing.T) {
	wham, _ := url.Parse("https://chatgpt.com/backend-api")
	provider := NewCodexProvider(wham, wham, nil)
	account := &Account{ID: "codex", Type: AccountTypeCodex, AccessToken: "a"}
	entry := `{"slug":"gpt-6.2-sol","display_name":"GPT-6.2 Sol","base_instructions":"You are Codex.","model_messages":{"instructions_template":"t"}}`
	body := `{"models":[` + entry + `]}`
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	snapshot, err := fetchProviderModels(context.Background(), transport, provider, account)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(snapshot.Models["gpt-6.2-sol"].CatalogEntry); got != entry {
		t.Fatalf("catalog entry = %s", got)
	}

	body = `{"models":[{"id":"gpt-6.2-sol"}]}`
	if _, err := fetchProviderModels(context.Background(), transport, provider, account); err == nil {
		t.Fatal("Codex model without a catalog slug was accepted")
	}
}

func TestPoolCandidateForModelHonorsPerAccountEntitlement(t *testing.T) {
	eligible := &Account{ID: "eligible", Type: AccountTypeCodex, PlanType: "pro", Models: map[string]DiscoveredModel{
		"gpt-daybreak-blue-latest": {ID: "gpt-daybreak-blue-latest"},
	}}
	ineligible := &Account{ID: "ineligible", Type: AccountTypeCodex, PlanType: "pro", Models: map[string]DiscoveredModel{
		"gpt-5.5": {ID: "gpt-5.5"},
	}}
	pool := newPoolState([]*Account{ineligible, eligible}, false)

	got := pool.selectRoute(routing.Request{Provider: string(AccountTypeCodex), Model: "GPT-DAYBREAK-BLUE-LATEST", Profile: string(RoutingLegacy)}).Account
	if got != eligible {
		t.Fatalf("candidate = %#v, want eligible account", got)
	}
}

func TestCodexWebSocketSwapsToModelEntitledAccount(t *testing.T) {
	eligible := &Account{ID: "eligible", Type: AccountTypeCodex, PlanType: "pro", Models: map[string]DiscoveredModel{
		"gpt-daybreak-blue-latest": {ID: "gpt-daybreak-blue-latest"},
	}}
	ineligible := &Account{ID: "ineligible", Type: AccountTypeCodex, PlanType: "pro", Models: map[string]DiscoveredModel{
		"gpt-5.5": {ID: "gpt-5.5"},
	}}
	state := &codexRelayState{
		h:             &proxyHandler{pool: newPoolState([]*Account{ineligible, eligible}, false)},
		activeAccount: ineligible,
		opts:          codexCyberSwapOptions{RequiredPlan: "pro"},
	}

	_, err := state.inspectClient([]byte(`{"type":"response.create","model":"gpt-daybreak-blue-latest"}`))
	var swap *swapPendingErr
	if !errors.As(err, &swap) || swap.next != eligible {
		t.Fatalf("inspectClient error = %#v, want swap to eligible", err)
	}
}

func TestPoolDescriptorsIncludeDiscoveredModelsWithAvailability(t *testing.T) {
	account := &Account{
		ID:              "codex",
		Type:            AccountTypeCodex,
		PlanType:        "pro",
		ModelsFetchedAt: time.Now(),
		Models: map[string]DiscoveredModel{
			"gpt-daybreak-blue-latest": {
				ID:              "gpt-daybreak-blue-latest",
				DisplayName:     "GPT Daybreak Blue",
				ContextWindow:   372000,
				MaxOutputTokens: 128000,
				Reasoning:       true,
				Modalities:      []string{"text", "image"},
			},
		},
	}
	pool := newPoolState([]*Account{account}, false)

	for _, descriptor := range poolModelDescriptors(pool) {
		if descriptor.ID != "gpt-daybreak-blue-latest" {
			continue
		}
		if descriptor.Provider != string(AccountTypeCodex) || descriptor.SupportingAccounts != 1 || !descriptor.AvailableNow {
			t.Fatalf("daybreak descriptor = %#v", descriptor)
		}
		return
	}
	t.Fatal("discovered Daybreak model missing")
}

func TestFetchCodexModelsDecodesZstdAndGzipResponses(t *testing.T) {
	wham, _ := url.Parse("https://chatgpt.com/backend-api")
	provider := NewCodexProvider(wham, wham, nil)
	account := &Account{ID: "codex", Type: AccountTypeCodex, AccessToken: "a"}
	payload := `{"models":[{"slug":"gpt-5.4","display_name":"GPT-5.4"}]}`

	for _, encoding := range []string{"zstd", "gzip"} {
		t.Run("success/"+encoding, func(t *testing.T) {
			var closes *int
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("Accept-Encoding"); got != httpwire.CodexAcceptEncoding {
					t.Fatalf("Accept-Encoding = %q, want %q", got, httpwire.CodexAcceptEncoding)
				}
				var resp *http.Response
				resp, closes = compressedCodexTestResponse(t, http.StatusOK, encoding, payload)
				return resp, nil
			})
			snapshot, err := fetchProviderModels(context.Background(), transport, provider, account)
			if err != nil {
				t.Fatalf("fetchProviderModels(%s): %v", encoding, err)
			}
			if _, ok := snapshot.Models["gpt-5.4"]; !ok {
				t.Fatalf("snapshot = %#v", snapshot.Models)
			}
			if *closes != 1 {
				t.Fatalf("underlying body closes = %d, want 1", *closes)
			}
		})

		t.Run("error/"+encoding, func(t *testing.T) {
			var closes *int
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var resp *http.Response
				resp, closes = compressedCodexTestResponse(t, http.StatusBadGateway, encoding, `{"error":"upstream overloaded"}`)
				return resp, nil
			})
			_, err := fetchProviderModels(context.Background(), transport, provider, account)
			var httpErr *providerModelHTTPError
			if !errors.As(err, &httpErr) || !strings.Contains(httpErr.Body, "upstream overloaded") {
				t.Fatalf("error(%s) = %v, want decoded upstream overloaded", encoding, err)
			}
			if *closes != 1 {
				t.Fatalf("underlying body closes = %d, want 1", *closes)
			}
		})
	}

	// Non-Codex providers keep Go Transport default Accept-Encoding handling.
	kimi := NewKimiProvider(mustParse("https://api.kimi.test/coding"))
	kimiAcc := &Account{ID: "kimi", Type: AccountTypeKimi, AccessToken: "secret"}
	_, err := fetchProviderModels(context.Background(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if got := req.Header.Get("Accept-Encoding"); got != "" {
			t.Fatalf("non-Codex Accept-Encoding = %q, want empty", got)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"k3-256k"}]}`)),
			Header:     make(http.Header),
		}, nil
	}), kimi, kimiAcc)
	if err != nil {
		t.Fatalf("kimi fetchProviderModels: %v", err)
	}
}
