package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A Google One family member's loadCodeAssist answer, as agy 1.5.27 received
// it: the consumer currentTier stays free-tier and the family's plan arrives
// as paidTier, with nothing that says who pays for it.
const antigravityFamilyUltraLoadFixture = `{"currentTier":{"id":"free-tier","name":"Antigravity","upgradeSubscriptionType":"GOOGLE_ONE"},"allowedTiers":[{"id":"free-tier","name":"Antigravity","isDefault":true}],"cloudaicompanionProject":"aicode-consumers","paidTier":{"id":"g1-ultra-tier","name":"Google AI Ultra","description":"Google AI Ultra","upgradeSubscriptionText":"You are subscribed to the best Google AI plan.","availableCredits":[{"creditType":"GOOGLE_ONE_AI","minimumCreditAmountForUsage":"50"}]},"isWorkspaceUser":false}`

const antigravityFreeLoadFixture = `{"currentTier":{"id":"free-tier","name":"Antigravity"},"paidTier":{"id":"free-tier","name":"Antigravity Starter Quota"},"cloudaicompanionProject":"aicode-consumers"}`

func decodeLoadFixture(t *testing.T, raw string) map[string]any {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestFindAntigravityTierReadsThePaidPlanAndItsName(t *testing.T) {
	for _, tc := range []struct{ fixture, id, name string }{
		{antigravityFamilyUltraLoadFixture, "g1-ultra-tier", "Google AI Ultra"},
		{antigravityFreeLoadFixture, "free-tier", "Antigravity Starter Quota"},
		{`{"currentTier":{"id":"free-tier","name":"Antigravity"}}`, "free-tier", "Antigravity"},
		{`{"allowedTiers":[]}`, "", ""},
	} {
		id, name := findAntigravityTier(decodeLoadFixture(t, tc.fixture))
		if id != tc.id || name != tc.name {
			t.Errorf("tier = %q %q, want %q %q", id, name, tc.id, tc.name)
		}
	}
}

func TestAntigravityPlanNameAndSharingSurviveSaveAndReload(t *testing.T) {
	rt := newAntigravityRuntime()
	account := antigravityVerifyTestAccount(t, "ag-family")
	account.PlanType = "free-tier"
	if !updateAntigravityPlan(rt, account, decodeLoadFixture(t, antigravityFamilyUltraLoadFixture)) {
		t.Fatal("a loadCodeAssist answer with a paid tier was not applied")
	}
	if account.PlanType != "g1-ultra-tier" || account.PlanName != "Google AI Ultra" {
		t.Fatalf("plan = %q %q", account.PlanType, account.PlanName)
	}
	account.PlanSharing = "family"
	if err := saveAntigravityAccount(rt, account); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(account.File)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := (&AntigravityProvider{}).LoadAccount(filepath.Base(account.File), account.File, raw)
	if err != nil || loaded == nil {
		t.Fatalf("reload: %v %v", loaded, err)
	}
	if loaded.PlanType != "g1-ultra-tier" || loaded.PlanName != "Google AI Ultra" || loaded.PlanSharing != "family" {
		t.Fatalf("reloaded plan = %q %q %q", loaded.PlanType, loaded.PlanName, loaded.PlanSharing)
	}

	account.PlanSharing = ""
	if err := saveAntigravityAccount(rt, account); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(account.File); bytes.Contains(raw, []byte("plan_sharing")) {
		t.Fatalf("a cleared sharing stayed in the file: %s", raw)
	}
	if updateAntigravityPlan(rt, account, decodeLoadFixture(t, `{"allowedTiers":[]}`)) || account.PlanType != "g1-ultra-tier" {
		t.Fatal("an answer without a tier changed the plan")
	}
}

func TestSessionBootRefreshesThePlanFromItsLoadCodeAssist(t *testing.T) {
	h, _ := sessionBootTestHandler(t, true, false)
	base := h.transport
	h.transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, ":loadCodeAssist") {
			return antigravityTestResponse(http.StatusOK, antigravityFamilyUltraLoadFixture), nil
		}
		return base.RoundTrip(req)
	})
	account := h.pool.allAccounts()[0]
	account.PlanType = "free-tier"
	sessionBootTurn(t, h, "conv-family")
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.PlanType != "g1-ultra-tier" || account.PlanName != "Google AI Ultra" {
		t.Fatalf("plan after the session boot = %q %q", account.PlanType, account.PlanName)
	}
}

func TestAntigravityVerifyRefreshesAStalePlan(t *testing.T) {
	account := antigravityVerifyTestAccount(t, "ag-stale-plan")
	account.PlanType = "free-tier"
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, ":loadCodeAssist") {
			return antigravityTestResponse(http.StatusOK, antigravityFamilyUltraLoadFixture), nil
		}
		return antigravityTestResponse(http.StatusOK, antigravityHealthyQuotaFixture), nil
	})
	h, daily, production := antigravityVerifyFixtureHandler(t, []*Account{account}, transport)
	if result := h.verifyAntigravityAccount(context.Background(), account, daily, production); result.Status != "healthy" {
		t.Fatalf("status = %q %q", result.Status, result.Detail)
	}
	if account.PlanType != "g1-ultra-tier" || account.PlanName != "Google AI Ultra" {
		t.Fatalf("plan after verify = %q %q", account.PlanType, account.PlanName)
	}
}

func newPlanSharingFixture(t *testing.T) (accountTableFixture, *Account) {
	t.Helper()
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	f := accountTableFixture{
		operator: addAuthorityPrincipal(t, passport, "operator", PrincipalOperator),
		carol:    addAuthorityPrincipal(t, passport, "carol", PrincipalMember),
	}
	family := antigravityVerifyTestAccount(t, "ag-family")
	family.PlanType, family.PlanName = "g1-ultra-tier", "Google AI Ultra"
	codex := accountVerifyTestAccount(t, AccountTypeCodex, "pool-codex")
	putAccountVerifyResource(t, passport, family, "operator", true)
	putAccountVerifyResource(t, passport, codex, "operator", true)
	h := accountVerifyFixtureHandler(t, []*Account{family, codex}, nil)
	h.passport = passport
	h.pool.accountAuthority = passport
	h.store = store
	h.metrics = newMetrics()
	f.h = withSignIn(h)
	return f, family
}

func (f accountTableFixture) post(path string, session authoritySession, body string) *httptest.ResponseRecorder {
	request := authorityRequest(http.MethodPost, path, session, body)
	recorder := httptest.NewRecorder()
	f.h.ServeHTTP(recorder, request)
	return recorder
}

func TestAccountPlanSharingMarksAFamilyPlan(t *testing.T) {
	f, family := newPlanSharingFixture(t)

	if recorder := f.post("/api/account-table/ag-family/plan-sharing", f.operator, `{"sharing":"family"}`); recorder.Code != http.StatusOK {
		t.Fatalf("set family: %d %s", recorder.Code, recorder.Body.String())
	}
	if family.PlanSharing != "family" {
		t.Fatalf("PlanSharing = %q", family.PlanSharing)
	}
	if raw, _ := os.ReadFile(family.File); !bytes.Contains(raw, []byte(`"plan_sharing":"family"`)) && !bytes.Contains(raw, []byte(`"plan_sharing": "family"`)) {
		t.Fatalf("family sharing not saved: %s", raw)
	}
	row := f.rows(t, f.operator)["ag-family"]
	if row["plan_sharing"] != "family" || row["plan_name"] != "Google AI Ultra" || row["plan_type"] != "g1-ultra-tier" {
		t.Fatalf("account row = %v", row)
	}

	for _, tc := range []struct {
		path, body string
		session    authoritySession
		want       int
	}{
		{"/api/account-table/ag-family/plan-sharing", `{"sharing":"friends"}`, f.operator, http.StatusBadRequest},
		{"/api/account-table/ag-family/plan-sharing", `{}`, f.operator, http.StatusBadRequest},
		{"/api/account-table/pool-codex/plan-sharing", `{"sharing":"family"}`, f.operator, http.StatusBadRequest},
		{"/api/account-table/ag-family/plan-sharing", `{"sharing":""}`, f.carol, http.StatusNotFound},
	} {
		if recorder := f.post(tc.path, tc.session, tc.body); recorder.Code != tc.want {
			t.Fatalf("%s %s: %d %s, want %d", tc.path, tc.body, recorder.Code, recorder.Body.String(), tc.want)
		}
	}
	if family.PlanSharing != "family" {
		t.Fatal("a refused request changed the sharing")
	}

	if recorder := f.post("/api/account-table/ag-family/plan-sharing", f.operator, `{"sharing":""}`); recorder.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", recorder.Code, recorder.Body.String())
	}
	if _, ok := f.rows(t, f.operator)["ag-family"]["plan_sharing"]; ok || family.PlanSharing != "" {
		t.Fatal("cleared sharing is still reported")
	}
}
