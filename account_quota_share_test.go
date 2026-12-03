package main

import (
	"errors"
	"math"
	"testing"
	"time"

	"codex-pool-proxy/internal/poolid"
)

func quotaShareFixture(t *testing.T) (*PassportStore, *poolState, *Account) {
	t.Helper()
	p, pool := ownershipFixture(t)
	for _, id := range []string{"carol", "dave"} {
		addTestPassportOperator(t, p, id)
	}
	a := pool.allAccounts()[1]
	setWeeklyUsage(a, 0, time.Now().Add(72*time.Hour))
	return p, pool, a
}

func setWeeklyUsage(a *Account, used float64, reset time.Time) {
	a.mu.Lock()
	a.Usage = UsageSnapshot{SecondaryUsedPercent: used, SecondaryWindowMinutes: 7 * 24 * 60, SecondaryResetAt: reset, SecondaryUsageReported: true}
	a.mu.Unlock()
}

func weeklyUsedFraction(a *Account) float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Usage.SecondaryUsedPercent
}

func shareGrant(id, recipient string, a *Account, weekly float64) accountGrant {
	g := testGrant(id, recipient, a)
	g.Budget = PolicyLimits{}
	g.QuotaShare = &accountQuotaShare{WeeklyPercent: weekly}
	return g
}

func createShareGrant(t *testing.T, p *PassportStore, a *Account, g accountGrant) {
	t.Helper()
	if _, err := p.createAccountGrant("alice", accountRevision(t, p, a), g); err != nil {
		t.Fatalf("create %s: %v", g.ID, err)
	}
}

func spend(pool *poolState, a *Account, identity string, units int64) {
	principal, client := poolid.Split(identity)
	pool.recordQuotaShareUsage(a, RequestUsage{UserID: principal, ClientCredentialID: client, Model: "gpt-5.5", InputTokens: units}, time.Now())
}

func requireShareBlocked(t *testing.T, pool *poolState, identity string, a *Account, want bool) {
	t.Helper()
	if got := pool.quotaShareCheck(identity, a, "gpt-5.5", time.Now()).Blocked; got != want {
		t.Fatalf("%s blocked = %v, want %v", identity, got, want)
	}
}

func meterUsed(p *PassportStore, a *Account, principal string) float64 {
	st := p.quotaShares.snapshot(quotaMeterKey(a.Type, a.ID, "", quotaShareWindowWeekly))
	return st.principalUsed(principal)
}

func TestQuotaShareKeepsEachRecipientToItsOwnHalf(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	createShareGrant(t, p, a, shareGrant("bob-half", "bob", a, 50))
	createShareGrant(t, p, a, shareGrant("carol-half", "carol", a, 50))
	requireShareBlocked(t, pool, "bob", a, false)

	spend(pool, a, "bob", 1000)
	setWeeklyUsage(a, 0.5, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, "bob", a, true)
	requireShareBlocked(t, pool, "carol", a, false)
	if used := meterUsed(p, a, "bob"); math.Abs(used-50) > 1e-9 {
		t.Fatalf("bob used %.3f%%, want 50%%", used)
	}

	// Bob spending his half does not shrink Carol's: she still gets all 50%.
	spend(pool, a, "carol", 1000)
	setWeeklyUsage(a, 0.9, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, "carol", a, false)
	spend(pool, a, "carol", 1000)
	setWeeklyUsage(a, 1.0, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, "carol", a, true)

	// Every percent is reserved, so the owner has nothing left to draw on.
	requireShareBlocked(t, pool, "alice", a, true)
}

func TestQuotaShareSplitsAConcurrentRiseByTraffic(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	createShareGrant(t, p, a, shareGrant("bob-half", "bob", a, 50))
	createShareGrant(t, p, a, shareGrant("carol-half", "carol", a, 50))
	pool.quotaShareCheck("bob", a, "gpt-5.5", time.Now())
	spend(pool, a, "bob", 3000)
	spend(pool, a, "carol", 1000)
	setWeeklyUsage(a, 0.4, time.Now().Add(72*time.Hour))
	pool.quotaShareCheck("bob", a, "gpt-5.5", time.Now())
	if bob, carol := meterUsed(p, a, "bob"), meterUsed(p, a, "carol"); math.Abs(bob-30) > 1e-9 || math.Abs(carol-10) > 1e-9 {
		t.Fatalf("split bob=%.3f carol=%.3f, want 30/10", bob, carol)
	}
}

func TestQuotaShareLeavesTheUnreservedPartToTheOwner(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	createShareGrant(t, p, a, shareGrant("bob-share", "bob", a, 30))
	createShareGrant(t, p, a, shareGrant("carol-share", "carol", a, 30))
	pool.quotaShareCheck("alice", a, "gpt-5.5", time.Now())

	// Usage nobody sent through the pool, such as the owner working
	// directly, comes out of the free 40%.
	setWeeklyUsage(a, 0.39, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, "alice", a, false)
	setWeeklyUsage(a, 0.40, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, "alice", a, true)
	requireShareBlocked(t, pool, "bob", a, false)
	requireShareBlocked(t, pool, "carol", a, false)
}

func TestQuotaShareRecipientWithoutShareUsesTheFreePart(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	createShareGrant(t, p, a, shareGrant("bob-share", "bob", a, 60))
	plain := testGrant("dave-plain", "dave", a)
	createShareGrant(t, p, a, plain)
	pool.quotaShareCheck("dave", a, "gpt-5.5", time.Now())
	spend(pool, a, "dave", 1000)
	setWeeklyUsage(a, 0.4, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, "dave", a, true)
	requireShareBlocked(t, pool, "bob", a, false)
}

func TestQuotaShareClientLimitDividesTheRecipientsShare(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	laptop, err := p.createClient("bob", "laptop", nil)
	if err != nil {
		t.Fatal(err)
	}
	desktop, err := p.createClient("bob", "desktop", nil)
	if err != nil {
		t.Fatal(err)
	}
	g := shareGrant("bob-half", "bob", a, 50)
	g.QuotaShare.Clients = map[string]quotaShareLimit{laptop.ID: {WeeklyPercent: 20}}
	createShareGrant(t, p, a, g)
	laptopID, desktopID := "bob-c-"+laptop.ID, "bob-c-"+desktop.ID
	pool.quotaShareCheck(laptopID, a, "gpt-5.5", time.Now())

	spend(pool, a, laptopID, 1000)
	setWeeklyUsage(a, 0.2, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, laptopID, a, true)
	requireShareBlocked(t, pool, desktopID, a, false)

	spend(pool, a, desktopID, 1000)
	setWeeklyUsage(a, 0.5, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, desktopID, a, true)
}

func TestQuotaShareRefillsWhenTheWindowResets(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	createShareGrant(t, p, a, shareGrant("bob-half", "bob", a, 50))
	pool.quotaShareCheck("bob", a, "gpt-5.5", time.Now())
	spend(pool, a, "bob", 1000)
	setWeeklyUsage(a, 0.6, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, "bob", a, true)

	setWeeklyUsage(a, 0.6, time.Now().Add(-time.Minute))
	requireShareBlocked(t, pool, "bob", a, false)
	setWeeklyUsage(a, 0.0, time.Now().Add(7*24*time.Hour))
	requireShareBlocked(t, pool, "bob", a, false)
	if used := meterUsed(p, a, "bob"); used != 0 {
		t.Fatalf("bob kept %.3f%% after the reset", used)
	}
}

func TestQuotaShareExcludesTheAccountFromRoutingAndAnswers429(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	createShareGrant(t, p, a, shareGrant("bob-half", "bob", a, 50))
	pool.quotaShareCheck("bob", a, "gpt-5.5", time.Now())
	if pool.accountExclusions("bob", nil, "gpt-5.5")[a.ID] {
		t.Fatal("account excluded before the share was used")
	}
	spend(pool, a, "bob", 1000)
	reset := time.Now().Add(72 * time.Hour)
	setWeeklyUsage(a, 0.5, reset)
	if !pool.accountExclusions("bob", nil, "gpt-5.5")[a.ID] {
		t.Fatal("exhausted share still routable")
	}
	h := &proxyHandler{pool: pool, passport: p}
	err := h.checkAccountRoutingAccess("bob", AccountTypeCodex, "gpt-5.5")
	var blocked *policyError
	if !errors.As(err, &blocked) || blocked.Status != 429 || blocked.Code != "account_quota_share_exhausted" {
		t.Fatalf("routing access error = %v", err)
	}
	if blocked.RetryAfter <= 0 || blocked.RetryAfter > 72*time.Hour {
		t.Fatalf("retry after %v", blocked.RetryAfter)
	}
	if h.checkAccountRoutingAccess("alice", AccountTypeCodex, "gpt-5.5") != nil {
		t.Fatal("owner lost the unreserved half")
	}
}

func TestQuotaShareReservationsCannotExceedTheWindow(t *testing.T) {
	p, _, a := quotaShareFixture(t)
	createShareGrant(t, p, a, shareGrant("bob-share", "bob", a, 60))
	_, err := p.createAccountGrant("alice", accountRevision(t, p, a), shareGrant("carol-share", "carol", a, 50))
	requirePolicyCode(t, err, "quota_share_oversubscribed")
	createShareGrant(t, p, a, shareGrant("carol-share", "carol", a, 40))
}

func TestQuotaShareValidation(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	for name, share := range map[string]*accountQuotaShare{
		"over 100":         {WeeklyPercent: 101},
		"negative":         {FiveHourPercent: -1},
		"empty":            {},
		"client over user": {WeeklyPercent: 10, Clients: map[string]quotaShareLimit{"x": {WeeklyPercent: 20}}},
		"empty client":     {WeeklyPercent: 10, Clients: map[string]quotaShareLimit{"x": {}}},
	} {
		g := shareGrant("invalid", "bob", a, 0)
		g.QuotaShare = share
		if _, err := p.createAccountGrant("alice", accountRevision(t, p, a), g); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	foreign, err := p.createClient("carol", "carol laptop", nil)
	if err != nil {
		t.Fatal(err)
	}
	g := shareGrant("foreign-client", "bob", a, 50)
	g.QuotaShare.Clients = map[string]quotaShareLimit{foreign.ID: {WeeklyPercent: 10}}
	_, err = p.createAccountGrant("alice", accountRevision(t, p, a), g)
	requirePolicyCode(t, err, "quota_share_client_unknown")

	kimi := pool.allAccounts()[0]
	unsupported := shareGrant("kimi-share", "bob", kimi, 50)
	if err := unsupported.validate(); err == nil {
		t.Fatal("quota share accepted on a provider without quota windows")
	}
}

func TestQuotaShareLedgerSurvivesRestart(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	createShareGrant(t, p, a, shareGrant("bob-half", "bob", a, 50))
	pool.quotaShareCheck("bob", a, "gpt-5.5", time.Now())
	spend(pool, a, "bob", 1000)
	setWeeklyUsage(a, 0.3, time.Now().Add(72*time.Hour))
	pool.quotaShareCheck("bob", a, "gpt-5.5", time.Now())
	if err := p.quotaShares.flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadQuotaShareLedger(p.db, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st := reloaded.snapshot(quotaMeterKey(a.Type, a.ID, "", quotaShareWindowWeekly))
	if used := st.principalUsed("bob"); math.Abs(used-30) > 1e-9 {
		t.Fatalf("reloaded bob usage %.3f, want 30", used)
	}
	if weeklyUsedFraction(a) != 0.3 {
		t.Fatal("fixture usage changed")
	}
}

func TestQuotaShareMetersAntigravityFamiliesSeparately(t *testing.T) {
	gemini := []string{"gemini-3-pro"}
	claude := []string{"claude-sonnet-4-6"}
	g := accountGrant{Provider: AccountTypeAntigravity, Models: gemini}
	if !grantCoversQuotaFamily(g, antigravityQuotaFamilyGemini) || grantCoversQuotaFamily(g, antigravityQuotaFamilyThirdParty) {
		t.Fatal("gemini grant reaches the wrong families")
	}
	g.Models = claude
	if grantCoversQuotaFamily(g, antigravityQuotaFamilyGemini) || !grantCoversQuotaFamily(g, antigravityQuotaFamilyThirdParty) {
		t.Fatal("claude grant reaches the wrong families")
	}
	g.Models = []string{"*"}
	for _, family := range quotaShareFamilies(AccountTypeAntigravity) {
		if !grantCoversQuotaFamily(g, family) {
			t.Fatalf("wildcard grant misses %s", family)
		}
	}

	// Two recipients may each reserve 60% when they draw from different
	// families: each family has its own whole window.
	now := time.Now()
	share := &accountQuotaShare{WeeklyPercent: 60}
	grants := []accountGrant{
		{RecipientID: "bob", Models: gemini, QuotaShare: share, ExpiresAt: now.Add(time.Hour)},
		{RecipientID: "carol", Models: claude, QuotaShare: share, ExpiresAt: now.Add(time.Hour)},
	}
	if err := checkQuotaShareReservations(AccountTypeAntigravity, grants, now); err != nil {
		t.Fatalf("separate families oversubscribed: %v", err)
	}
	grants[1].Models = gemini
	if err := checkQuotaShareReservations(AccountTypeAntigravity, grants, now); err == nil {
		t.Fatal("one family reserved past 100%")
	}

	pool := newPoolState([]*Account{{ID: "ag", Type: AccountTypeAntigravity}}, false)
	pool.antigravity = newAntigravityRuntime()
	used := func(v float64) *float64 { remaining := 1 - v; return &remaining }
	reset := now.Add(72 * time.Hour)
	pool.antigravity.models.ReplaceAccount("ag", AntigravityAccountSnapshot{FetchedAt: now, Models: map[string]AntigravityModelInfo{"gemini-3-pro": {}}, QuotaSummary: &AntigravityQuotaSummary{FetchedAt: now, Buckets: []AntigravityQuotaBucket{
		{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: used(0.25), ResetTime: reset},
		{BucketID: "3p-weekly", Window: "weekly", RemainingFraction: used(0.75), ResetTime: reset},
	}}})
	a := pool.allAccounts()[0]
	family, ok := pool.quotaShareFamily(a, "gemini-3-pro")
	readings := pool.quotaShareReadings(a, family)
	if !ok || family != antigravityQuotaFamilyGemini || len(readings) != 1 || readings[0].Window != quotaShareWindowWeekly || math.Abs(readings[0].UsedPct-25) > 1e-9 {
		t.Fatalf("gemini readings %+v (family %q)", readings, family)
	}
	family, _ = pool.quotaShareFamily(a, "claude-sonnet-4-6")
	if readings := pool.quotaShareReadings(a, family); len(readings) != 1 || math.Abs(readings[0].UsedPct-75) > 1e-9 {
		t.Fatalf("claude readings %+v", readings)
	}
}

func TestQuotaShareUnitsWeighOutputAboveCachedInput(t *testing.T) {
	fresh := quotaShareUnits(RequestUsage{InputTokens: 1000})
	cached := quotaShareUnits(RequestUsage{InputTokens: 1000, CachedInputTokens: 1000})
	output := quotaShareUnits(RequestUsage{OutputTokens: 1000})
	if !(cached < fresh && fresh < output) {
		t.Fatalf("units fresh=%v cached=%v output=%v", fresh, cached, output)
	}
	if quotaShareUnits(RequestUsage{}) <= 0 {
		t.Fatal("a request without token counts weighs nothing")
	}
}
