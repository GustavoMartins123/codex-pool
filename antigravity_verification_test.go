package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const antigravityVerifyFixture = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Verify your account to continue.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"https://accounts.google.com/verify"}}]}}`

const antigravityHealthyQuotaFixture = `{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.4,"resetTime":"2099-01-01T00:00:00Z"},{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.5,"resetTime":"2099-01-01T00:00:00Z"}]}]}`

func antigravityTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestAntigravitySyncTrustsDailyHostForVerification(t *testing.T) {
	rt := newAntigravityRuntime()
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	file := filepath.Join(t.TempDir(), "ag.json")
	account := &Account{Type: AccountTypeAntigravity, ID: "ag", vault: plainTestVault(), File: file, AccessToken: "token", google: googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
		NeedsVerification: true, VerificationURL: "https://accounts.google.com/verify", HealthError: antigravityVerifyFixture}

	dailyQuotaStatus := http.StatusOK
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, ":fetchAvailableModels"):
			return antigravityTestResponse(http.StatusOK, `{"models":{"gemini-live":{"displayName":"Gemini Live"}}}`), nil
		case req.URL.Host == production.Host:
			return antigravityTestResponse(http.StatusForbidden, antigravityVerifyFixture), nil
		case dailyQuotaStatus == http.StatusOK:
			return antigravityTestResponse(http.StatusOK, antigravityHealthyQuotaFixture), nil
		default:
			return antigravityTestResponse(dailyQuotaStatus, antigravityVerifyFixture), nil
		}
	})

	if err := syncAntigravityModels(context.Background(), rt, transport, account, daily, production); err != nil {
		t.Fatal(err)
	}
	if account.NeedsVerification || account.VerificationURL != "" || account.HealthError != "" {
		t.Fatalf("daily quota success must clear verification: %v %q %q", account.NeedsVerification, account.VerificationURL, account.HealthError)
	}
	snapshot, _ := rt.models.AccountSnapshot(account.ID)
	if snapshot.QuotaSummary == nil || len(snapshot.QuotaSummary.Groups) != 1 {
		t.Fatalf("quota summary not stored: %#v", snapshot.QuotaSummary)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("account was not persisted: %v", err)
	}

	dailyQuotaStatus = http.StatusForbidden
	if err := syncAntigravityModels(context.Background(), rt, transport, account, daily, production); err == nil {
		t.Fatal("daily verification demand must be reported")
	}
	if !account.NeedsVerification || account.VerificationURL != "https://accounts.google.com/verify" {
		t.Fatalf("daily 403 must flag verification: %v %q", account.NeedsVerification, account.VerificationURL)
	}
	snapshot, _ = rt.models.AccountSnapshot(account.ID)
	if snapshot.QuotaSummary == nil {
		t.Fatal("previous quota summary must survive a failed quota poll")
	}
}

func TestAntigravitySyncIgnoresProductionOnlyVerificationDemand(t *testing.T) {
	rt := newAntigravityRuntime()
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	account := &Account{Type: AccountTypeAntigravity, ID: "ag", vault: plainTestVault(), File: filepath.Join(t.TempDir(), "ag.json"), AccessToken: "token", google: googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}}}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, ":fetchAvailableModels"):
			return antigravityTestResponse(http.StatusOK, `{"models":{"gemini-live":{"displayName":"Gemini Live"}}}`), nil
		case req.URL.Host == production.Host:
			return antigravityTestResponse(http.StatusForbidden, antigravityVerifyFixture), nil
		default:
			return antigravityTestResponse(http.StatusServiceUnavailable, "unavailable"), nil
		}
	})
	if err := syncAntigravityModels(context.Background(), rt, transport, account, daily, production); err != nil {
		t.Fatalf("a transient quota failure must not fail the model sync: %v", err)
	}
	if account.NeedsVerification || account.HealthError != "" {
		t.Fatalf("production-only 403 flagged the account: %v %q", account.NeedsVerification, account.HealthError)
	}
}

func TestAntigravityProductionForbiddenDoesNotReplaceDailyAnswer(t *testing.T) {
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	provider := NewAntigravityProvider(daily, production)
	for _, dailyStatus := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusNotFound} {
		handler := &proxyHandler{transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == production.Host {
				return antigravityTestResponse(http.StatusForbidden, antigravityVerifyFixture), nil
			}
			return antigravityTestResponse(dailyStatus, `{"error":{"status":"RESOURCE_EXHAUSTED"}}`), nil
		})}
		response, err := handler.doAntigravityRequest(context.Background(), http.Header{}, &Account{AccessToken: "token"}, provider, antigravityPreparedRequest{Body: []byte(`{}`), Operation: "generateContent"})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != dailyStatus || !strings.Contains(string(body), "RESOURCE_EXHAUSTED") {
			t.Fatalf("daily %d: got %d %s, want the daily answer", dailyStatus, response.StatusCode, body)
		}
	}
}

func TestAntigravityProductionAnswerStillServesWhenDailyFails(t *testing.T) {
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	provider := NewAntigravityProvider(daily, production)
	handler := &proxyHandler{transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == production.Host {
			return antigravityTestResponse(http.StatusOK, `{"response":{}}`), nil
		}
		return antigravityTestResponse(http.StatusServiceUnavailable, "unavailable"), nil
	})}
	response, err := handler.doAntigravityRequest(context.Background(), http.Header{}, &Account{AccessToken: "token"}, provider, antigravityPreparedRequest{Body: []byte(`{}`), Operation: "generateContent"})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want production 200", response.StatusCode)
	}
}

func TestAntigravitySyncAccountSkipsPausedAccounts(t *testing.T) {
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	cases := []struct {
		name   string
		mutate func(*Account)
	}{
		{"needs_verification", func(a *Account) { a.NeedsVerification = true }},
		{"verification_url", func(a *Account) { a.VerificationURL = "https://accounts.google.com/verify" }},
		{"needs_login", func(a *Account) { a.NeedsLogin = true }},
		{"dead", func(a *Account) { a.Dead = true }},
		{"disabled", func(a *Account) { a.Disabled = true }},
		{"placeholder", func(a *Account) { a.placeholder = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				return antigravityTestResponse(http.StatusOK, `{}`), nil
			})
			account := &Account{
				Type: AccountTypeAntigravity, ID: "ag-" + tc.name, vault: plainTestVault(),
				File:         filepath.Join(t.TempDir(), "ag.json"),
				AccessToken:  "token",
				RefreshToken: "refresh",
				ExpiresAt:    time.Now().Add(-time.Hour),
				google:       googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
			}
			tc.mutate(account)
			provider := NewAntigravityProvider(daily, production)
			h := &proxyHandler{
				cfg:              &config{antigravityProdBase: production},
				pool:             newPoolState([]*Account{account}, false),
				registry:         NewProviderRegistry(nil, nil, nil, provider),
				transport:        transport,
				refreshTransport: transport,
			}
			h.syncAntigravityAccount(context.Background(), account, provider)
			if calls != 0 {
				t.Fatalf("paused account (%s) triggered %d upstream calls, want 0", tc.name, calls)
			}
		})
	}
}

func TestAntigravitySyncAccountStopsAfterValidationRequired(t *testing.T) {
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	var paths []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		switch {
		case strings.HasSuffix(req.URL.Path, ":fetchAvailableModels"):
			return antigravityTestResponse(http.StatusOK, `{"models":{"gemini-live":{"displayName":"Gemini Live"}}}`), nil
		case strings.HasSuffix(req.URL.Path, ":retrieveUserQuotaSummary"):
			return antigravityTestResponse(http.StatusForbidden, antigravityVerifyFixture), nil
		default:
			t.Fatalf("unexpected upstream call after VALIDATION_REQUIRED: %s", req.URL)
			return nil, nil
		}
	})
	account := &Account{
		Type: AccountTypeAntigravity, ID: "ag-val", vault: plainTestVault(),
		File:        filepath.Join(t.TempDir(), "ag.json"),
		AccessToken: "token",
		ExpiresAt:   time.Now().Add(2 * time.Hour),
		google:      googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
	}
	provider := NewAntigravityProvider(daily, production)
	h := &proxyHandler{
		cfg:              &config{antigravityProdBase: production},
		pool:             newPoolState([]*Account{account}, false),
		registry:         NewProviderRegistry(nil, nil, nil, provider),
		transport:        transport,
		refreshTransport: transport,
	}

	h.syncAntigravityAccount(context.Background(), account, provider)
	if !account.NeedsVerification || account.VerificationURL != "https://accounts.google.com/verify" {
		t.Fatalf("verification state not set: %v %q", account.NeedsVerification, account.VerificationURL)
	}
	if len(paths) != 2 {
		t.Fatalf("tick 1 paths = %v, want fetchAvailableModels + retrieveUserQuotaSummary only", paths)
	}

	// Second tick must make zero calls until the operator manually revalidates.
	h.syncAntigravityAccount(context.Background(), account, provider)
	if len(paths) != 2 {
		t.Fatalf("tick 2 still called upstream: %v", paths)
	}
}

func TestAntigravitySyncAccountMarksUnrecoverableUnauthorizedAndPauses(t *testing.T) {
	t.Setenv("ANTIGRAVITY_OAUTH_CLIENT_ID", "test-client-id")
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")

	t.Run("401_persists_after_refresh", func(t *testing.T) {
		var calls []string
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls = append(calls, req.URL.Host+req.URL.Path)
			if req.URL.Host == "oauth2.googleapis.com" {
				return antigravityTestResponse(http.StatusOK, `{"access_token":"refreshed-token","expires_in":3600}`), nil
			}
			return antigravityTestResponse(http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"invalid credentials"}}`), nil
		})
		file := filepath.Join(t.TempDir(), "ag-401.json")
		account := &Account{
			Type: AccountTypeAntigravity, ID: "ag-401", vault: plainTestVault(),
			File:         file,
			AccessToken:  "stale-token",
			RefreshToken: "refresh-token",
			ExpiresAt:    time.Now().Add(2 * time.Hour),
			google:       googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
		}
		provider := NewAntigravityProvider(daily, production)
		h := &proxyHandler{
			cfg:              &config{antigravityProdBase: production},
			pool:             newPoolState([]*Account{account}, false),
			registry:         NewProviderRegistry(nil, nil, nil, provider),
			transport:        transport,
			refreshTransport: transport,
		}

		h.syncAntigravityAccount(context.Background(), account, provider)
		if !account.Dead || !account.NeedsLogin || account.AuthError == "" {
			t.Fatalf("expected Dead + NeedsLogin + AuthError, got dead=%v needsLogin=%v authError=%q", account.Dead, account.NeedsLogin, account.AuthError)
		}
		firstCalls := len(calls)
		if firstCalls != 3 {
			t.Fatalf("expected 3 calls (401 -> refresh -> 401), got %v", calls)
		}

		// Persisted state must reload with NeedsLogin and AuthError intact even when AccessToken is non-empty.
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		reloaded, err := provider.LoadAccount("ag-401.json", file, raw)
		if err != nil {
			t.Fatal(err)
		}
		if !reloaded.Dead || !reloaded.NeedsLogin || reloaded.AuthError == "" {
			t.Fatalf("reloaded account lost auth failure markers: dead=%v needsLogin=%v authError=%q", reloaded.Dead, reloaded.NeedsLogin, reloaded.AuthError)
		}

		// Subsequent tick must be completely silent.
		h.syncAntigravityAccount(context.Background(), account, provider)
		if len(calls) != firstCalls {
			t.Fatalf("paused 401 account still called upstream on second tick: %v", calls)
		}
	})

	t.Run("401_recovers_after_refresh", func(t *testing.T) {
		var modelCalls int
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "oauth2.googleapis.com" {
				return antigravityTestResponse(http.StatusOK, `{"access_token":"fresh-token","expires_in":3600}`), nil
			}
			switch {
			case strings.HasSuffix(req.URL.Path, ":fetchAvailableModels"):
				modelCalls++
				if req.Header.Get("Authorization") == "Bearer stale-token" {
					return antigravityTestResponse(http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`), nil
				}
				return antigravityTestResponse(http.StatusOK, `{"models":{"gemini-live":{"displayName":"Gemini Live"}}}`), nil
			case strings.HasSuffix(req.URL.Path, ":retrieveUserQuotaSummary"):
				return antigravityTestResponse(http.StatusOK, antigravityHealthyQuotaFixture), nil
			case strings.HasSuffix(req.URL.Path, ":loadCodeAssist"):
				return antigravityTestResponse(http.StatusOK, `{"paidTier":{"id":"pro"}}`), nil
			default:
				return antigravityTestResponse(http.StatusNotFound, `{}`), nil
			}
		})
		account := &Account{
			Type: AccountTypeAntigravity, ID: "ag-recover", vault: plainTestVault(),
			File:         filepath.Join(t.TempDir(), "ag-recover.json"),
			AccessToken:  "stale-token",
			RefreshToken: "refresh-token",
			ExpiresAt:    time.Now().Add(2 * time.Hour),
			google:       googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
		}
		provider := NewAntigravityProvider(daily, production)
		h := &proxyHandler{
			cfg:              &config{antigravityProdBase: production},
			pool:             newPoolState([]*Account{account}, false),
			registry:         NewProviderRegistry(nil, nil, nil, provider),
			transport:        transport,
			refreshTransport: transport,
		}

		h.syncAntigravityAccount(context.Background(), account, provider)
		if account.Dead || account.NeedsLogin || modelCalls != 2 {
			t.Fatalf("expected recovery after refresh, got dead=%v needsLogin=%v modelCalls=%d", account.Dead, account.NeedsLogin, modelCalls)
		}
	})
}

func TestAntigravityUsagePollerSkipsPausedAccountRefresh(t *testing.T) {
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	calls := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return antigravityTestResponse(http.StatusOK, `{}`), nil
	})
	account := &Account{
		Type: AccountTypeAntigravity, ID: "ag-paused", vault: plainTestVault(),
		File:              filepath.Join(t.TempDir(), "ag-paused.json"),
		AccessToken:       "token",
		RefreshToken:      "refresh",
		ExpiresAt:         time.Now().Add(-time.Hour),
		NeedsVerification: true,
		VerificationURL:   "https://accounts.google.com/verify",
		google:            googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
	}
	h := &proxyHandler{
		cfg:              &config{usageRefresh: time.Minute},
		pool:             newPoolState([]*Account{account}, false),
		registry:         NewProviderRegistry(nil, nil, nil, NewAntigravityProvider(daily, production)),
		transport:        transport,
		refreshTransport: transport,
	}

	h.usagePoller().poll()
	if calls != 0 {
		t.Fatalf("usagePoller refreshed paused Antigravity account (%d calls)", calls)
	}
}

func TestAntigravityCopyAccountFileStatePreservesVerificationFields(t *testing.T) {
	existing := &Account{Type: AccountTypeAntigravity, ID: "ag-reload"}
	loaded := &Account{
		Type:              AccountTypeAntigravity,
		ID:                "ag-reload",
		Dead:              true,
		NeedsLogin:        true,
		AuthError:         "401 Unauthorized",
		NeedsVerification: true,
		VerificationURL:   "https://accounts.google.com/verify",
		HealthError:       "Verify your account",
	}
	copyAccountFileState(existing, loaded)
	if !existing.NeedsVerification || existing.VerificationURL != loaded.VerificationURL || existing.HealthError != loaded.HealthError || !existing.NeedsLogin || existing.AuthError != loaded.AuthError {
		t.Fatalf("reload dropped Antigravity state: %+v", existing)
	}
}

func TestAntigravitySyncAccountIgnoresProductionPlanCheckForbidden(t *testing.T) {
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == daily.Host && strings.HasSuffix(req.URL.Path, ":fetchAvailableModels"):
			return antigravityTestResponse(http.StatusOK, `{"models":{"gemini-live":{"displayName":"Gemini Live"}}}`), nil
		case req.URL.Host == daily.Host && strings.HasSuffix(req.URL.Path, ":retrieveUserQuotaSummary"):
			return antigravityTestResponse(http.StatusOK, antigravityHealthyQuotaFixture), nil
		case req.URL.Host == production.Host && strings.HasSuffix(req.URL.Path, ":loadCodeAssist"):
			return antigravityTestResponse(http.StatusForbidden, antigravityVerifyFixture), nil
		default:
			t.Fatalf("unexpected request: %s", req.URL)
			return nil, nil
		}
	})
	account := &Account{
		Type: AccountTypeAntigravity, ID: "ag-prod-403", vault: plainTestVault(),
		File:        filepath.Join(t.TempDir(), "ag-prod-403.json"),
		AccessToken: "token",
		ExpiresAt:   time.Now().Add(2 * time.Hour),
		google:      googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
	}
	provider := NewAntigravityProvider(daily, production)
	h := &proxyHandler{
		cfg:              &config{antigravityProdBase: production},
		pool:             newPoolState([]*Account{account}, false),
		registry:         NewProviderRegistry(nil, nil, nil, provider),
		transport:        transport,
		refreshTransport: transport,
	}

	h.syncAntigravityAccount(context.Background(), account, provider)
	if account.NeedsVerification || account.Dead || account.NeedsLogin || account.HealthError != "" {
		t.Fatalf("production-only loadCodeAssist 403 falsely flagged healthy account: verify=%v dead=%v needsLogin=%v health=%q",
			account.NeedsVerification, account.Dead, account.NeedsLogin, account.HealthError)
	}
}

func TestAntigravitySyncAccountIgnoresProdOnlyPlanCheckUnauthorized(t *testing.T) {
	t.Setenv("ANTIGRAVITY_OAUTH_CLIENT_ID", "test-client-id")
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "oauth2.googleapis.com":
			return antigravityTestResponse(http.StatusOK, `{"access_token":"refreshed","expires_in":3600}`), nil
		case req.URL.Host == daily.Host && strings.HasSuffix(req.URL.Path, ":fetchAvailableModels"):
			return antigravityTestResponse(http.StatusOK, `{"models":{"gemini-live":{"displayName":"Gemini Live"}}}`), nil
		case req.URL.Host == daily.Host && strings.HasSuffix(req.URL.Path, ":retrieveUserQuotaSummary"):
			return antigravityTestResponse(http.StatusOK, antigravityHealthyQuotaFixture), nil
		case req.URL.Host == production.Host && strings.HasSuffix(req.URL.Path, ":loadCodeAssist"):
			return antigravityTestResponse(http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`), nil
		default:
			t.Fatalf("unexpected request: %s", req.URL)
			return nil, nil
		}
	})
	account := &Account{
		Type: AccountTypeAntigravity, ID: "ag-prod-401", vault: plainTestVault(),
		File:         filepath.Join(t.TempDir(), "ag-prod-401.json"),
		AccessToken:  "token",
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().Add(2 * time.Hour),
		google:       googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
	}
	provider := NewAntigravityProvider(daily, production)
	h := &proxyHandler{
		cfg:              &config{antigravityProdBase: production},
		pool:             newPoolState([]*Account{account}, false),
		registry:         NewProviderRegistry(nil, nil, nil, provider),
		transport:        transport,
		refreshTransport: transport,
	}

	h.syncAntigravityAccount(context.Background(), account, provider)
	if account.Dead || account.NeedsLogin {
		t.Fatalf("prod-only loadCodeAssist 401 must not kill account daily just accepted: dead=%v needsLogin=%v", account.Dead, account.NeedsLogin)
	}
}

func TestAntigravitySyncAccountTransitionsUnauthorizedToValidationRequired(t *testing.T) {
	t.Setenv("ANTIGRAVITY_OAUTH_CLIENT_ID", "test-client-id")
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	var calls []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.Host+req.URL.Path)
		switch {
		case req.URL.Host == "oauth2.googleapis.com":
			return antigravityTestResponse(http.StatusOK, `{"access_token":"fresh-token","expires_in":3600}`), nil
		case strings.HasSuffix(req.URL.Path, ":fetchAvailableModels"):
			if req.Header.Get("Authorization") == "Bearer stale-token" {
				return antigravityTestResponse(http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`), nil
			}
			return antigravityTestResponse(http.StatusOK, `{"models":{"gemini-live":{"displayName":"Gemini Live"}}}`), nil
		case strings.HasSuffix(req.URL.Path, ":retrieveUserQuotaSummary"):
			return antigravityTestResponse(http.StatusForbidden, antigravityVerifyFixture), nil
		default:
			t.Fatalf("unexpected request: %s", req.URL)
			return nil, nil
		}
	})
	account := &Account{
		Type: AccountTypeAntigravity, ID: "ag-401-to-403", vault: plainTestVault(),
		File:         filepath.Join(t.TempDir(), "ag-401-to-403.json"),
		AccessToken:  "stale-token",
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().Add(2 * time.Hour),
		google:       googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
	}
	provider := NewAntigravityProvider(daily, production)
	h := &proxyHandler{
		cfg:              &config{antigravityProdBase: production},
		pool:             newPoolState([]*Account{account}, false),
		registry:         NewProviderRegistry(nil, nil, nil, provider),
		transport:        transport,
		refreshTransport: transport,
	}

	h.syncAntigravityAccount(context.Background(), account, provider)
	if !account.NeedsVerification || account.Dead || account.NeedsLogin {
		t.Fatalf("expected NeedsVerification only after refresh->403, got verify=%v dead=%v needsLogin=%v",
			account.NeedsVerification, account.Dead, account.NeedsLogin)
	}
	firstTickCalls := len(calls)
	if firstTickCalls != 4 {
		t.Fatalf("expected 4 calls (401 -> refresh -> models -> 403 quota), got %v", calls)
	}

	h.syncAntigravityAccount(context.Background(), account, provider)
	if len(calls) != firstTickCalls {
		t.Fatalf("paused account still called upstream on next tick: %v", calls)
	}
}
