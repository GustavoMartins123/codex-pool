package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWithUnavailableCatalogModelsClearsCapacity(t *testing.T) {
	visible := []poolModelDescriptor{{ID: "gpt-a", Provider: "codex", SupportingAccounts: 1, AvailableAccounts: 1, AvailableNow: true}}
	reset := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	remaining := 0.5
	catalog := []poolModelDescriptor{
		{ID: "gpt-a", Provider: "codex", SupportingAccounts: 9},
		{ID: "glm-x", Provider: "zai", SupportingAccounts: 2, AvailableAccounts: 2, AvailableNow: true, QuotaRemaining: &remaining, NextResetAt: &reset, Stale: true},
		{ID: "glm-x", Provider: "zai"},
		{ID: "pool/auto", Provider: "pool"},
	}
	got := withUnavailableCatalogModels(visible, catalog)
	if len(got) != 2 || got[0].SupportingAccounts != 1 || !got[0].AvailableNow {
		t.Fatalf("visible models changed or duplicated: %+v", got)
	}
	added := got[1]
	if added.ID != "glm-x" || added.SupportingAccounts != 0 || added.AvailableAccounts != 0 || added.AvailableNow || added.QuotaRemaining != nil || added.NextResetAt != nil || added.Stale {
		t.Fatalf("hidden model kept capacity: %+v", added)
	}
}

func TestCompleteCatalogListsProvidersWithoutAccounts(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	member := addAuthorityPrincipal(t, passport, "member", PrincipalMember)
	operator := addAuthorityPrincipal(t, passport, "operator", PrincipalOperator)
	h := &proxyHandler{cfg: &config{}, passport: passport, pool: newPoolState([]*Account{{ID: "codex-one", Type: AccountTypeCodex}}, false)}

	zaiModel := modelsForProvider(AccountTypeZAI)[0].ID
	catalog := func(session authoritySession, path string) []map[string]any {
		t.Helper()
		response := httptest.NewRecorder()
		h.ServeHTTP(response, authorityRequest(http.MethodGet, path, session, ""))
		if response.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, response.Code, response.Body.String())
		}
		var body struct {
			Models []map[string]any `json:"models"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Models
	}
	find := func(models []map[string]any, provider, id string) map[string]any {
		for _, model := range models {
			if model["provider"] == provider && model["id"] == id {
				return model
			}
		}
		return nil
	}

	for _, session := range []authoritySession{member, operator} {
		if find(catalog(session, "/api/pool/catalog"), string(AccountTypeZAI), zaiModel) != nil {
			t.Fatal("the scoped catalog listed a provider without visible accounts")
		}
		complete := catalog(session, "/api/pool/catalog?complete=1")
		model := find(complete, string(AccountTypeZAI), zaiModel)
		if model == nil {
			t.Fatalf("the complete catalog did not list %s", zaiModel)
		}
		if model["available_now"] == true {
			t.Fatal("a model without accounts was listed as available")
		}
		seen := map[string]bool{}
		for _, entry := range complete {
			key := entry["provider"].(string) + "/" + entry["id"].(string)
			if seen[key] {
				t.Fatalf("the complete catalog listed %s twice", key)
			}
			seen[key] = true
		}
	}
	for _, model := range catalog(member, "/api/pool/catalog?complete=1") {
		for _, field := range []string{"supporting_accounts", "available_accounts", "quota_remaining_fraction", "next_reset_at"} {
			if _, exposed := model[field]; exposed {
				t.Fatalf("member catalog exposed %s", field)
			}
		}
	}
}
