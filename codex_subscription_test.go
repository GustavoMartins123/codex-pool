package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/httpwire"
)

func codexSubscriptionTestAccount(t *testing.T) *Account {
	t.Helper()
	file := filepath.Join(t.TempDir(), "plus.json")
	data := []byte(`{"tokens":{"access_token":"access-token","refresh_token":"refresh","id_token":"id","account_id":"account-id"}}`)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return &Account{
		Type:        AccountTypeCodex,
		ID:          "plus",
		File:        file,
		AccessToken: "access-token",
		vault:       plainTestVault(),
		codex:       codexAccountState{AccountID: "account-id"},
	}
}

func codexSubscriptionPoller(transport roundTripFunc) *usagePoller {
	base, _ := url.Parse("https://chatgpt.com/backend-api")
	h := &proxyHandler{cfg: &config{whamBase: base}, transport: transport}
	return h.usagePoller()
}

func codexSubscriptionResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

func TestBuildCodexSubscriptionURLScopesWorkspace(t *testing.T) {
	base, _ := url.Parse("https://chatgpt.com/backend-api")
	got := buildCodexSubscriptionURL(base, "ws-123")
	want := "https://chatgpt.com/backend-api/subscriptions?account_id=ws-123"
	if got != want {
		t.Fatalf("url = %q, want %q", got, want)
	}
}

func TestNormalizeCodexBillingPeriod(t *testing.T) {
	cases := map[string]string{
		"monthly":   "month",
		"MONTH":     "month",
		"yearly":    "year",
		"annual":    "year",
		"annually":  "year",
		"weekly":    "week",
		"quarterly": "quarter",
		"":          "",
		"fortnight": "",
	}
	for raw, want := range cases {
		if got := normalizeCodexBillingPeriod(raw); got != want {
			t.Fatalf("normalize(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestParseCodexSubscriptionTimeAcceptsISOAndEpochs(t *testing.T) {
	want := time.Unix(1800000000, 0).UTC()
	for _, v := range []any{
		want.Format(time.RFC3339),
		float64(1800000000),
		float64(1800000000000),
	} {
		got := parseCodexSubscriptionTime(v)
		if !got.Equal(want) {
			t.Fatalf("parse(%v) = %v, want %v", v, got, want)
		}
	}
	for _, v := range []any{nil, "not-a-date", float64(0), 42} {
		if got := parseCodexSubscriptionTime(v); !got.IsZero() {
			t.Fatalf("parse(%v) = %v, want zero", v, got)
		}
	}
}

func TestFetchCodexSubscriptionStoresAndPersistsBillingRecord(t *testing.T) {
	a := codexSubscriptionTestAccount(t)
	a.codex.Cookies = map[string]string{"cf_clearance": "sub_clear"}
	start := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	until := time.Now().UTC().Add(20 * 24 * time.Hour).Truncate(time.Second)
	body, _ := json.Marshal(map[string]any{
		"plan_type":      "plus",
		"active_start":   start.Format(time.RFC3339),
		"active_until":   until.Format(time.RFC3339),
		"billing_period": "monthly",
		"will_renew":     true,
	})
	u := codexSubscriptionPoller(func(req *http.Request) (*http.Response, error) {
		if got := req.URL.Query().Get("account_id"); got != "account-id" {
			t.Fatalf("account_id query = %q", got)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer access-token" {
			t.Fatalf("authorization = %q", got)
		}
		if got := req.Header.Get("ChatGPT-Account-ID"); got != "account-id" {
			t.Fatalf("account id header = %q", got)
		}
		if !strings.HasPrefix(req.Header.Get("User-Agent"), "codex_cli_rs/0.177.1 (") {
			t.Fatalf("User-Agent = %q", req.Header.Get("User-Agent"))
		}
		if req.Header.Get("Accept") != "*/*" {
			t.Fatalf("Accept = %q, want */*", req.Header.Get("Accept"))
		}
		if req.Header.Get("Accept-Encoding") != httpwire.CodexAcceptEncoding {
			t.Fatalf("Accept-Encoding = %q, want %q", req.Header.Get("Accept-Encoding"), httpwire.CodexAcceptEncoding)
		}
		if req.Header.Get("originator") != "" || req.Header.Get("OpenAI-Beta") != "" {
			t.Fatalf("unexpected headers: originator=%q beta=%q", req.Header.Get("originator"), req.Header.Get("OpenAI-Beta"))
		}
		if req.Header.Get("Cookie") != "cf_clearance=sub_clear" {
			t.Fatalf("Cookie = %q, want account cookie", req.Header.Get("Cookie"))
		}
		resp := codexSubscriptionResponse(http.StatusOK, string(body))
		resp.Header.Add("Set-Cookie", "__cf_bm=sub_bm; Path=/")
		return resp, nil
	})
	if err := u.fetchCodexSubscription(a); err != nil {
		t.Fatal(err)
	}
	if a.codex.Cookies["__cf_bm"] != "sub_bm" {
		t.Fatalf("subscription response did not capture __cf_bm cookie: %v", a.codex.Cookies)
	}
	if !a.codex.SubscriptionActiveUntil.Equal(until) || !a.codex.SubscriptionActiveStart.Equal(start) {
		t.Fatalf("dates = %v..%v, want %v..%v", a.codex.SubscriptionActiveStart, a.codex.SubscriptionActiveUntil, start, until)
	}
	if a.codex.SubscriptionBillingPeriod != "month" || a.codex.SubscriptionSource != "api" {
		t.Fatalf("period = %q source = %q", a.codex.SubscriptionBillingPeriod, a.codex.SubscriptionSource)
	}
	if a.codex.SubscriptionWillRenew == nil || !*a.codex.SubscriptionWillRenew {
		t.Fatal("will_renew not stored")
	}
	if a.codex.SubscriptionCheckedAt.IsZero() {
		t.Fatal("probe not timestamped")
	}

	raw, err := os.ReadFile(a.File)
	if err != nil {
		t.Fatal(err)
	}
	var persisted CodexAuthJSON
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Subscription == nil || persisted.Subscription.BillingPeriod != "month" {
		t.Fatalf("subscription not persisted: %+v", persisted.Subscription)
	}

	reloaded, err := NewCodexProvider(nil, nil, nil).LoadAccount("plus.json", a.File, raw)
	if err != nil || reloaded == nil {
		t.Fatalf("reload: %v", err)
	}
	if !reloaded.codex.SubscriptionActiveUntil.Equal(until) || reloaded.codex.SubscriptionSource != "api" {
		t.Fatalf("reloaded until = %v source = %q", reloaded.codex.SubscriptionActiveUntil, reloaded.codex.SubscriptionSource)
	}
	if reloaded.codex.SubscriptionWillRenew == nil || !*reloaded.codex.SubscriptionWillRenew {
		t.Fatal("reloaded will_renew lost")
	}
}

func TestFetchCodexSubscriptionNotFoundMarksUnsupported(t *testing.T) {
	a := codexSubscriptionTestAccount(t)
	u := codexSubscriptionPoller(func(req *http.Request) (*http.Response, error) {
		return codexSubscriptionResponse(http.StatusNotFound, `{"detail":"Not found"}`), nil
	})
	if err := u.fetchCodexSubscription(a); err != nil {
		t.Fatalf("404 should not error: %v", err)
	}
	if !a.codex.SubscriptionUnsupported {
		t.Fatal("unsupported flag not set")
	}
	if !a.codex.SubscriptionActiveUntil.IsZero() || a.codex.SubscriptionCheckedAt.IsZero() {
		t.Fatal("404 should leave dates empty but timestamp the probe")
	}
}

func TestFetchCodexSubscriptionFreePlanMarksUnsupported(t *testing.T) {
	a := codexSubscriptionTestAccount(t)
	u := codexSubscriptionPoller(func(req *http.Request) (*http.Response, error) {
		return codexSubscriptionResponse(http.StatusOK, `{"plan_type":"free"}`), nil
	})
	if err := u.fetchCodexSubscription(a); err != nil {
		t.Fatal(err)
	}
	if !a.codex.SubscriptionUnsupported {
		t.Fatal("free plan should be unsupported")
	}
}

func TestFetchCodexSubscriptionFailureKeepsLastValue(t *testing.T) {
	a := codexSubscriptionTestAccount(t)
	until := time.Now().UTC().Add(10 * 24 * time.Hour).Truncate(time.Second)
	a.codex.SubscriptionActiveUntil = until
	a.codex.SubscriptionBillingPeriod = "month"
	a.codex.SubscriptionSource = "api"
	u := codexSubscriptionPoller(func(req *http.Request) (*http.Response, error) {
		return codexSubscriptionResponse(http.StatusInternalServerError, "boom"), nil
	})
	if err := u.fetchCodexSubscription(a); err == nil {
		t.Fatal("expected error on 500")
	}
	if !a.codex.SubscriptionActiveUntil.Equal(until) || a.codex.SubscriptionBillingPeriod != "month" || a.codex.SubscriptionSource != "api" {
		t.Fatal("failure overwrote stored subscription")
	}
}

func TestFetchCodexSubscriptionUsesGracePeriod(t *testing.T) {
	a := codexSubscriptionTestAccount(t)
	until := time.Now().UTC().Add(-2 * 24 * time.Hour).Truncate(time.Second)
	grace := time.Now().UTC().Add(3 * 24 * time.Hour).Truncate(time.Second)
	body, _ := json.Marshal(map[string]any{
		"plan_type":                  "plus",
		"active_until":               until.Format(time.RFC3339),
		"billing_period":             "monthly",
		"will_renew":                 false,
		"is_delinquent":              true,
		"grace_period_end_timestamp": grace.Format(time.RFC3339),
	})
	u := codexSubscriptionPoller(func(req *http.Request) (*http.Response, error) {
		return codexSubscriptionResponse(http.StatusOK, string(body)), nil
	})
	if err := u.fetchCodexSubscription(a); err != nil {
		t.Fatal(err)
	}
	if !a.codex.SubscriptionActiveUntil.Equal(grace) {
		t.Fatalf("until = %v, want grace end %v", a.codex.SubscriptionActiveUntil, grace)
	}
}

func TestFetchCodexSubscriptionExpiredWithoutGraceKeepsNewer(t *testing.T) {
	a := codexSubscriptionTestAccount(t)
	stored := time.Now().UTC().Add(10 * 24 * time.Hour).Truncate(time.Second)
	a.codex.SubscriptionActiveUntil = stored
	a.codex.SubscriptionSource = "api"
	expired := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	body, _ := json.Marshal(map[string]any{
		"plan_type":    "plus",
		"active_until": expired.Format(time.RFC3339),
	})
	u := codexSubscriptionPoller(func(req *http.Request) (*http.Response, error) {
		return codexSubscriptionResponse(http.StatusOK, string(body)), nil
	})
	if err := u.fetchCodexSubscription(a); err != nil {
		t.Fatal(err)
	}
	if !a.codex.SubscriptionActiveUntil.Equal(stored) {
		t.Fatalf("stale expired date overwrote newer value: %v", a.codex.SubscriptionActiveUntil)
	}
}

func TestCodexLoadAccountPrefersPersistedSubscriptionOverStaleClaims(t *testing.T) {
	apiUntil := time.Now().UTC().Add(10 * 24 * time.Hour).Truncate(time.Second)
	staleClaims := codexSubscriptionIDToken("", time.Now().UTC().Add(2*24*time.Hour).Format(time.RFC3339))
	data, err := json.Marshal(map[string]any{
		"tokens": map[string]any{
			"access_token":  jwtWithExp(time.Now().Add(time.Hour).Unix()),
			"id_token":      staleClaims,
			"refresh_token": "refresh",
		},
		"subscription": map[string]any{
			"active_until":   apiUntil.Format(time.RFC3339),
			"billing_period": "month",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := NewCodexProvider(nil, nil, nil).LoadAccount("plus.json", "plus.json", data)
	if err != nil || acc == nil {
		t.Fatalf("load: %v", err)
	}
	if !acc.codex.SubscriptionActiveUntil.Equal(apiUntil) || acc.codex.SubscriptionSource != "api" || acc.codex.SubscriptionBillingPeriod != "month" {
		t.Fatalf("stale claims overwrote persisted record: until=%v source=%q period=%q", acc.codex.SubscriptionActiveUntil, acc.codex.SubscriptionSource, acc.codex.SubscriptionBillingPeriod)
	}
}

func TestSaveCodexAccountDropsSubscriptionForTokenOnlyData(t *testing.T) {
	a := codexSubscriptionTestAccount(t)
	raw, err := os.ReadFile(a.File)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	root["subscription"] = map[string]any{"active_until": time.Now().UTC().Format(time.RFC3339)}
	if err := a.vault.PersistJSON(a.File, root); err != nil {
		t.Fatal(err)
	}
	a.codex.SubscriptionSource = "jwt"
	a.codex.SubscriptionActiveUntil = time.Now().Add(5 * 24 * time.Hour)
	if err := saveCodexAccount(a); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(a.File)
	if err != nil {
		t.Fatal(err)
	}
	var persisted CodexAuthJSON
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Subscription != nil {
		t.Fatalf("token-only subscription should not persist: %+v", persisted.Subscription)
	}
}

func TestFetchCodexSubscriptionDecodesZstdAndGzipResponses(t *testing.T) {
	start := time.Now().UTC().Add(-5 * 24 * time.Hour).Truncate(time.Second)
	until := time.Now().UTC().Add(25 * 24 * time.Hour).Truncate(time.Second)
	rawBody, _ := json.Marshal(map[string]any{
		"plan_type":      "pro",
		"active_start":   start.Format(time.RFC3339),
		"active_until":   until.Format(time.RFC3339),
		"billing_period": "monthly",
		"will_renew":     true,
	})

	for _, encoding := range []string{"zstd", "gzip"} {
		t.Run(encoding, func(t *testing.T) {
			a := codexSubscriptionTestAccount(t)
			var closes *int
			u := codexSubscriptionPoller(func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("Accept-Encoding"); got != httpwire.CodexAcceptEncoding {
					t.Fatalf("Accept-Encoding = %q, want %q", got, httpwire.CodexAcceptEncoding)
				}
				var resp *http.Response
				resp, closes = compressedCodexTestResponse(t, http.StatusOK, encoding, string(rawBody))
				return resp, nil
			})
			if err := u.fetchCodexSubscription(a); err != nil {
				t.Fatalf("fetchCodexSubscription(%s): %v", encoding, err)
			}
			if !a.codex.SubscriptionActiveUntil.Equal(until) || a.codex.SubscriptionBillingPeriod != "month" || a.codex.SubscriptionSource != "api" {
				t.Fatalf("subscription = (%v, %q, %q)", a.codex.SubscriptionActiveUntil, a.codex.SubscriptionBillingPeriod, a.codex.SubscriptionSource)
			}
			if *closes != 1 {
				t.Fatalf("underlying body closes = %d, want 1", *closes)
			}
		})
	}
}
