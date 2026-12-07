package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const whamUsageWithPlan = `{"plan_type":"%s","rate_limit":{"primary_window":{"used_percent":0,"reset_at":1783828800,"limit_window_seconds":18000},"secondary_window":{"used_percent":0,"reset_at":1784433600,"limit_window_seconds":604800}}}`

func TestCodexUsagePersistsUpgradedPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex.json")
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_plan_type":"plus"}}`))
	data, err := json.Marshal(map[string]any{"tokens": map[string]any{
		"id_token": "h." + claims + ".s", "access_token": jwtWithExp(time.Now().Add(240 * time.Hour).Unix()), "refresh_token": "refresh",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	provider := NewCodexProvider(nil, nil, nil)
	account, err := provider.LoadAccount("codex.json", path, data)
	if err != nil || account.PlanType != "plus" {
		t.Fatalf("loaded plan = %v, %v", account, err)
	}
	account.vault = plainTestVault()

	base, _ := url.Parse("https://chatgpt.com/backend-api")
	h := &proxyHandler{cfg: &config{whamBase: base, disableRefresh: true}, pool: newPoolState(nil, false), transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(fmt.Sprintf(whamUsageWithPlan, "pro")), nil
	})}
	if err := h.usagePoller().fetchUsage(time.Now(), account); err != nil {
		t.Fatal(err)
	}
	if account.PlanType != "pro" {
		t.Fatalf("plan after usage = %q", account.PlanType)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := provider.LoadAccount("codex.json", path, saved)
	if err != nil || reloaded.PlanType != "pro" {
		t.Fatalf("reloaded plan = %v, %v", reloaded, err)
	}
}

func TestClaudePlanCheckPersistsUpgradedPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude.json")
	data := []byte(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-test","refreshToken":"refresh","expiresAt":4102444800000,"subscriptionType":"pro","rateLimitTier":"default_claude_pro"}}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	provider := NewClaudeProvider(nil)
	account, err := provider.LoadAccount("claude.json", path, data)
	if err != nil || account.PlanType != "pro" {
		t.Fatalf("loaded plan = %v, %v", account, err)
	}
	account.vault = plainTestVault()
	h := &proxyHandler{pool: newPoolState(nil, false), transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != ClaudeOAuthProfileURL || req.Header.Get("Authorization") != "Bearer sk-ant-oat01-test" {
			t.Fatalf("unexpected profile request %s", req.URL)
		}
		return jsonResponse(`{"organization":{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x"}}`), nil
	})}
	if err := h.usagePoller().checkClaudePlan(context.Background(), account); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := provider.LoadAccount("claude.json", path, saved)
	if err != nil || reloaded.PlanType != "max" || reloaded.RateLimitTier != "default_claude_max_20x" {
		t.Fatalf("reloaded plan = %v, %v", reloaded, err)
	}
}

func TestAccountPlanCheckRunsOncePerInterval(t *testing.T) {
	account := &Account{ID: "acct"}
	now := time.Now()
	if !accountPlanCheckDue(account, now) || accountPlanCheckDue(account, now.Add(accountPlanCheckInterval-time.Minute)) {
		t.Fatal("plan check repeated within the interval")
	}
	if !accountPlanCheckDue(account, now.Add(accountPlanCheckInterval)) {
		t.Fatal("plan check not due after the interval")
	}
}

func TestAntigravityPlanCheckPersistsUpgradedTier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "antigravity.json")
	data := []byte(`{"type":"antigravity","access_token":"ya29.test","refresh_token":"refresh","project_id":"project-1","plan_type":"g1-pro-tier","email":"owner@example.test"}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	provider := NewAntigravityProvider(nil, nil)
	account, err := provider.LoadAccount("antigravity.json", path, data)
	if err != nil || account.PlanType != "g1-pro-tier" {
		t.Fatalf("loaded plan = %v, %v", account, err)
	}
	account.vault = plainTestVault()
	body := `{"currentTier":{"id":"standard-tier"},"paidTier":{"id":"g1-ultra-tier"}}`
	h := &proxyHandler{cfg: &config{antigravityProdBase: mustParse("https://cloudcode.test")}, pool: newPoolState(nil, false), transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://cloudcode.test/v1internal:loadCodeAssist" || req.Header.Get("Authorization") != "Bearer ya29.test" {
			t.Fatalf("unexpected tier request %s", req.URL)
		}
		return jsonResponse(body), nil
	})}
	if err := h.checkAntigravityPlan(context.Background(), account); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := provider.LoadAccount("antigravity.json", path, saved)
	if err != nil || reloaded.PlanType != "g1-ultra-tier" {
		t.Fatalf("reloaded plan = %v, %v", reloaded, err)
	}

	body = `{"allowedTiers":[]}`
	if err := h.checkAntigravityPlan(context.Background(), account); err == nil || account.PlanType != "g1-ultra-tier" {
		t.Fatalf("tierless response changed the plan: %q, %v", account.PlanType, err)
	}
}

func TestAccountPlanCheckRetriesSoonAfterFailure(t *testing.T) {
	account := &Account{ID: "acct"}
	now := time.Now()
	if !accountPlanCheckDue(account, now) {
		t.Fatal("first plan check not due")
	}
	accountPlanCheckFailed(account, now)
	if accountPlanCheckDue(account, now.Add(accountPlanCheckRetry-time.Second)) {
		t.Fatal("failed plan check retried before the retry delay")
	}
	if !accountPlanCheckDue(account, now.Add(accountPlanCheckRetry)) {
		t.Fatal("failed plan check waited longer than the retry delay")
	}
}

func antigravityPlanTestSnapshot(windows ...string) AntigravityAccountSnapshot {
	full := 1.0
	summary := &AntigravityQuotaSummary{}
	for _, window := range windows {
		summary.Buckets = append(summary.Buckets, AntigravityQuotaBucket{BucketID: "gemini-" + window, Window: window, RemainingFraction: &full})
	}
	return AntigravityAccountSnapshot{FetchedAt: time.Now(), Models: map[string]AntigravityModelInfo{"gemini-3.5-flash": {}}, QuotaSummary: summary}
}

func TestAntigravityPlanRecheckFollowsQuotaShape(t *testing.T) {
	account := &Account{ID: "antigravity-upgrade", Type: AccountTypeAntigravity, PlanType: "free-tier"}
	pool := newPoolState([]*Account{account}, false)
	now := time.Now()

	pool.antigravity.models.ReplaceAccount(account.ID, antigravityPlanTestSnapshot("weekly"))
	shape := antigravityPlanQuotaShape(pool.antigravity, account)
	if shape != "weekly" || !antigravityPlanCheckDue(account, shape, now) {
		t.Fatalf("first check: shape %q not due", shape)
	}
	antigravityPlanChecked(account, shape, now)
	if antigravityPlanCheckDue(account, shape, now.Add(10*time.Minute)) {
		t.Fatal("plan rechecked although neither the interval nor the quota changed")
	}

	// The free account is upgraded: the quota sync sees a 5-hour window
	// minutes later, long before the hourly plan check.
	pool.antigravity.models.ReplaceAccount(account.ID, antigravityPlanTestSnapshot("5h", "weekly"))
	later := now.Add(10 * time.Minute)
	shape = antigravityPlanQuotaShape(pool.antigravity, account)
	if shape != "5h+weekly" || !antigravityPlanCheckDue(account, shape, later) {
		t.Fatalf("quota shape %q did not trigger a plan check", shape)
	}

	// Google can report the new quota before the new tier: keep checking at
	// the retry delay while the plan disagrees with the quota.
	antigravityPlanChecked(account, shape, later)
	if antigravityPlanCheckDue(account, shape, later.Add(accountPlanCheckRetry-time.Second)) {
		t.Fatal("mismatched plan rechecked before the retry delay")
	}
	if !antigravityPlanCheckDue(account, shape, later.Add(accountPlanCheckRetry)) {
		t.Fatal("mismatched plan not rechecked after the retry delay")
	}

	account.PlanType = "g1-pro-tier"
	confirmed := later.Add(accountPlanCheckRetry)
	antigravityPlanChecked(account, shape, confirmed)
	if antigravityPlanCheckDue(account, shape, confirmed.Add(accountPlanCheckInterval-time.Minute)) {
		t.Fatal("confirmed plan rechecked before the interval")
	}
	if accountTier(AccountTypeAntigravity, account.PlanType) != 1 {
		t.Fatal("upgraded plan not ranked in the paid tier")
	}

	// A downgrade drops the 5-hour window and triggers a check the same way.
	pool.antigravity.models.ReplaceAccount(account.ID, antigravityPlanTestSnapshot("weekly"))
	shape = antigravityPlanQuotaShape(pool.antigravity, account)
	if !antigravityPlanCheckDue(account, shape, confirmed.Add(time.Minute)) {
		t.Fatal("downgrade did not trigger a plan check")
	}
}

func TestAntigravityPlanCheckUsesTwelveHourCadenceAndFiveMinuteRetry(t *testing.T) {
	account := &Account{ID: "antigravity-cadence", Type: AccountTypeAntigravity, PlanType: "g1-pro-tier"}
	now := time.Now()
	shape := "5h+weekly"

	if !antigravityPlanCheckDue(account, shape, now) {
		t.Fatal("first plan check should be due")
	}
	antigravityPlanChecked(account, shape, now)

	if antigravityPlanCheckDue(account, shape, now.Add(antigravityPlanCheckInterval-time.Minute)) {
		t.Fatal("steady Antigravity plan rechecked before 12 hours")
	}
	if !antigravityPlanCheckDue(account, shape, now.Add(antigravityPlanCheckInterval)) {
		t.Fatal("steady Antigravity plan not due after 12 hours")
	}

	retryBase := now.Add(antigravityPlanCheckInterval)
	antigravityPlanCheckFailed(account, retryBase)
	if antigravityPlanCheckDue(account, shape, retryBase.Add(accountPlanCheckRetry-time.Second)) {
		t.Fatal("failed Antigravity plan check retried before retry delay")
	}
	if !antigravityPlanCheckDue(account, shape, retryBase.Add(accountPlanCheckRetry)) {
		t.Fatal("failed Antigravity plan check did not retry after retry delay")
	}
}
