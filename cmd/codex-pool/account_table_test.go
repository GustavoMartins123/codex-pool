package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type accountTableFixture struct {
	h        *proxyHandler
	operator authoritySession
	carol    authoritySession
	guest    authoritySession
}

// newAccountTableFixture holds one operator-managed account and one private
// account for each of two members, carol and dave.
func newAccountTableFixture(t *testing.T) accountTableFixture {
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
		guest:    addAuthorityPrincipal(t, passport, "guest", PrincipalGuest),
	}
	addAuthorityPrincipal(t, passport, "dave", PrincipalMember)
	pool := accountVerifyTestAccount(t, AccountTypeCodex, "pool-codex")
	carol := accountVerifyTestAccount(t, AccountTypeCodex, "carol-codex")
	dave := accountVerifyTestAccount(t, AccountTypeCodex, "dave-codex")
	putAccountVerifyResource(t, passport, pool, "operator", true)
	putAccountVerifyResource(t, passport, carol, "carol", false)
	putAccountVerifyResource(t, passport, dave, "dave", false)
	if err := store.record(RequestUsage{
		Timestamp: time.Now().Add(-time.Hour), AccountID: pool.ID, AccountType: AccountTypeCodex,
		UserID: "someone", InputTokens: 700, OutputTokens: 300,
	}); err != nil {
		t.Fatal(err)
	}
	h := accountVerifyFixtureHandler(t, []*Account{pool, carol, dave}, nil)
	h.passport = passport
	h.pool.accountAuthority = passport
	h.store = store
	h.metrics = newMetrics()
	f.h = withSignIn(h)
	return f
}

func (f accountTableFixture) do(method, path string, session authoritySession, withCSRF bool) *httptest.ResponseRecorder {
	request := authorityRequest(method, path, session, "")
	if !withCSRF {
		request.Header.Del("X-CSRF-Token")
	}
	recorder := httptest.NewRecorder()
	f.h.ServeHTTP(recorder, request)
	return recorder
}

func (f accountTableFixture) rows(t *testing.T, session authoritySession) map[string]map[string]any {
	t.Helper()
	recorder := f.do(http.MethodGet, "/api/account-table", session, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("account table: %d %s", recorder.Code, recorder.Body.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	return billingRowsByID(rows)
}

func TestAccountTableShowsMembersOnlyTheirOwnAccounts(t *testing.T) {
	f := newAccountTableFixture(t)

	member := f.rows(t, f.carol)
	if len(member) != 1 || member["carol-codex"] == nil {
		t.Fatalf("member rows = %v, want only carol-codex", member)
	}
	if member["carol-codex"]["can_manage"] != true || member["carol-codex"]["owned"] != true {
		t.Fatalf("member row = %v, want a managed, owned account", member["carol-codex"])
	}

	operator := f.rows(t, f.operator)
	if operator["pool-codex"] == nil || operator["dave-codex"] != nil || operator["carol-codex"] != nil {
		t.Fatalf("operator rows = %v, want the pool account and no private member accounts", operator)
	}
	if operator["pool-codex"]["owned"] != true {
		t.Fatalf("operator row owned = %v, want true for the operator's own account", operator["pool-codex"]["owned"])
	}

	if recorder := f.do(http.MethodGet, "/api/account-table", f.guest, false); recorder.Code != http.StatusForbidden {
		t.Fatalf("guest table status = %d, want 403", recorder.Code)
	}
	recorder := httptest.NewRecorder()
	f.h.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/account-table", nil))
	if recorder.Code != http.StatusUnauthorized && recorder.Code != http.StatusForbidden {
		t.Fatalf("anonymous table status = %d, want 401 or 403", recorder.Code)
	}
}

func TestAccountTableStatsKeepPoolWideFiguresForOperators(t *testing.T) {
	f := newAccountTableFixture(t)
	stats := func(session authoritySession) PoolStats {
		t.Helper()
		recorder := f.do(http.MethodGet, "/api/account-table/stats", session, false)
		if recorder.Code != http.StatusOK {
			t.Fatalf("stats: %d %s", recorder.Code, recorder.Body.String())
		}
		var out PoolStats
		if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	member := stats(f.carol)
	if member.TotalAccounts != 1 || len(member.Accounts) != 1 || member.Accounts[0].ID != hashAccountID("carol-codex") {
		t.Fatalf("member stats accounts = %+v, want only carol-codex", member.Accounts)
	}
	if member.Last24hTokens != 0 || member.CapacityAnalysis != nil || member.DailyCosts != nil {
		t.Fatalf("member stats carry pool-wide figures: last24h=%d capacity=%v daily=%v", member.Last24hTokens, member.CapacityAnalysis, member.DailyCosts)
	}

	operator := stats(f.operator)
	if operator.Last24hTokens == 0 {
		t.Fatal("operator stats lost the pool-wide 24h throughput")
	}
}

func TestAccountTableActionsAreScopedToTheOwner(t *testing.T) {
	f := newAccountTableFixture(t)

	if recorder := f.do(http.MethodPost, "/api/account-table/carol-codex/disable", f.carol, false); recorder.Code != http.StatusForbidden {
		t.Fatalf("disable without CSRF = %d, want 403", recorder.Code)
	}
	if recorder := f.do(http.MethodPost, "/api/account-table/carol-codex/disable", f.carol, true); recorder.Code != http.StatusOK {
		t.Fatalf("owner disable = %d %s", recorder.Code, recorder.Body.String())
	}
	if !f.h.pool.account("carol-codex").Disabled {
		t.Fatal("owner disable did not switch the account off")
	}
	if recorder := f.do(http.MethodPost, "/api/account-table/carol-codex/enable", f.carol, true); recorder.Code != http.StatusOK || f.h.pool.account("carol-codex").Disabled {
		t.Fatalf("owner enable = %d, disabled=%v", recorder.Code, f.h.pool.account("carol-codex").Disabled)
	}

	for _, id := range []string{"dave-codex", "pool-codex", "missing"} {
		if recorder := f.do(http.MethodPost, "/api/account-table/"+id+"/disable", f.carol, true); recorder.Code != http.StatusNotFound {
			t.Fatalf("member disable of %s = %d, want 404", id, recorder.Code)
		}
	}
	if f.h.pool.account("dave-codex").Disabled || f.h.pool.account("pool-codex").Disabled {
		t.Fatal("a member switched off an account they do not own")
	}
	if recorder := f.do(http.MethodPost, "/api/account-table/carol-codex/unknown", f.carol, true); recorder.Code != http.StatusNotFound {
		t.Fatalf("unknown action = %d, want 404", recorder.Code)
	}
	if recorder := f.do(http.MethodPost, "/api/account-relogin/codex", f.carol, true); recorder.Code == http.StatusOK {
		t.Fatal("relogin without an account started a session")
	}
}

func TestAccountReloginRefusesAccountsTheMemberDoesNotOwn(t *testing.T) {
	f := newAccountTableFixture(t)
	request := authorityRequest(http.MethodPost, "/api/account-relogin/codex", f.carol, `{"account_id":"dave-codex"}`)
	recorder := httptest.NewRecorder()
	f.h.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("relogin of another member's account = %d %s, want 403", recorder.Code, recorder.Body.String())
	}

	// The check must not depend on the pool carrying its own authority link.
	f.h.pool.accountAuthority = nil
	recorder = httptest.NewRecorder()
	f.h.ServeHTTP(recorder, authorityRequest(http.MethodPost, "/api/account-relogin/codex", f.carol, `{"account_id":"dave-codex"}`))
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("relogin without a pool authority link = %d, want 403", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	f.h.ServeHTTP(recorder, authorityRequest(http.MethodPost, "/api/account-relogin/codex", f.carol, `{"account_id":"carol-codex"}`))
	if recorder.Code != http.StatusOK {
		t.Fatalf("owner relogin = %d %s, want 200", recorder.Code, recorder.Body.String())
	}
}
