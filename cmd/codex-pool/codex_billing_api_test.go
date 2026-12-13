package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

func billingTestAccounts() ([]*Account, time.Time) {
	until := time.Now().Add(72 * time.Hour).UTC().Truncate(time.Second)
	willRenew := false
	plus := &Account{ID: "plus", Type: AccountTypeCodex, PlanType: "plus"}
	plus.codex.SubscriptionActiveUntil = until
	plus.codex.SubscriptionBillingPeriod = "month"
	plus.codex.SubscriptionWillRenew = &willRenew
	plus.codex.SubscriptionSource = "api"
	edu := &Account{ID: "edu", Type: AccountTypeCodex, PlanType: "edu"}
	edu.codex.SubscriptionUnsupported = true
	bare := &Account{ID: "bare", Type: AccountTypeCodex}
	return []*Account{plus, edu, bare}, until
}

func billingRowsByID(rows []map[string]any) map[string]map[string]any {
	byID := make(map[string]map[string]any, len(rows))
	for _, row := range rows {
		id, _ := row["id"].(string)
		byID[id] = row
	}
	return byID
}

func assertBillingRow(t *testing.T, row map[string]any, until time.Time) {
	t.Helper()
	if row["billing_active_until"] != until.Format(time.RFC3339) {
		t.Fatalf("billing_active_until = %v, want %s", row["billing_active_until"], until.Format(time.RFC3339))
	}
	if row["billing_period"] != "month" {
		t.Fatalf("billing_period = %v, want month", row["billing_period"])
	}
	if row["billing_will_renew"] != false {
		t.Fatalf("billing_will_renew = %v, want false", row["billing_will_renew"])
	}
}

func TestServeAccountsExposesBillingRecord(t *testing.T) {
	accounts, until := billingTestAccounts()
	p := newPoolState(accounts, false)
	h := &proxyHandler{pool: p}
	if err := ensureTestPassport(t, h); err != nil {
		t.Fatal(err)
	}
	addTestPassportOperator(t, h.passport, "billing-reader")
	if err := h.passport.initializeAccountAuthority(p.allAccounts()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.serveAccounts(rec, contributionRequestActor(httptest.NewRequest("GET", "/admin/accounts", nil), "billing-reader"))

	var rows []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("bad response: %v (%s)", err, rec.Body.String())
	}
	byID := billingRowsByID(rows)
	assertBillingRow(t, byID["plus"], until)
	if byID["edu"]["billing_unsupported"] != true {
		t.Fatalf("edu billing_unsupported = %v, want true", byID["edu"]["billing_unsupported"])
	}
	if _, ok := byID["bare"]["billing_active_until"]; ok {
		t.Fatal("account without billing data exposes billing_active_until")
	}
}

func TestCodexListExposesBillingRecord(t *testing.T) {
	accounts, until := billingTestAccounts()
	h := &proxyHandler{pool: newPoolState(accounts, false)}
	rec := httptest.NewRecorder()
	h.handleCodexList(rec, httptest.NewRequest("GET", "/admin/codex", nil))

	var payload struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("bad response: %v (%s)", err, rec.Body.String())
	}
	byID := billingRowsByID(payload.Accounts)
	assertBillingRow(t, byID["plus"], until)
	if byID["edu"]["billing_unsupported"] != true {
		t.Fatalf("edu billing_unsupported = %v, want true", byID["edu"]["billing_unsupported"])
	}
	if _, ok := byID["bare"]["billing_active_until"]; ok {
		t.Fatal("account without billing data exposes billing_active_until")
	}
}

func TestPoolStatsExposesBillingRecord(t *testing.T) {
	accounts, until := billingTestAccounts()
	h := &proxyHandler{pool: newPoolState(accounts, false)}
	rec := httptest.NewRecorder()
	h.handlePoolStats(rec, httptest.NewRequest("GET", "/api/pool/stats", nil))

	var payload PoolStats
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("bad response: %v (%s)", err, rec.Body.String())
	}
	byID := make(map[string]AccountStats, len(payload.Accounts))
	for _, as := range payload.Accounts {
		byID[as.ID] = as
	}
	plus := byID[hashAccountID("plus")]
	if plus.BillingActiveUntil != until.Format(time.RFC3339) {
		t.Fatalf("billing_active_until = %q, want %s", plus.BillingActiveUntil, until.Format(time.RFC3339))
	}
	if plus.BillingPeriod != "month" {
		t.Fatalf("billing_period = %q, want month", plus.BillingPeriod)
	}
	if plus.BillingWillRenew == nil || *plus.BillingWillRenew {
		t.Fatalf("billing_will_renew = %v, want false", plus.BillingWillRenew)
	}
	if !byID[hashAccountID("edu")].BillingUnsupported {
		t.Fatal("edu account missing billing_unsupported")
	}
	if byID[hashAccountID("bare")].BillingActiveUntil != "" {
		t.Fatal("account without billing data exposes billing_active_until")
	}
}
