package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go.etcd.io/bbolt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func attachContributionFixture(t *testing.T, h *proxyHandler, actor string) {
	t.Helper()
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "contribution-test-key")
	store := testUsageStore(t)
	p, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	addTestPassportOperator(t, p, actor)
	h.passport = p
	if h.pool == nil {
		h.pool = newPoolState(nil, false)
	}
	if err := p.initializeAccountAuthority(h.pool.allAccounts()); err != nil {
		t.Fatal(err)
	}
	h.pool.accountAuthority = p
	h.cfg.vault = keyedTestVault(t, hexKey(t, 1, 'c'), nil)
}

func contributionRequestActor(r *http.Request, actor string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), providerContributionActorKey{}, actor))
}

func TestPrivateContributionCapabilityAndDeduplication(t *testing.T) {
	base, _ := url.Parse("https://provider.example")
	h := &proxyHandler{cfg: &config{poolDir: t.TempDir(), kimiBase: base}, registry: NewProviderRegistry(nil, nil, nil, NewKimiProvider(base)), transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: http.NoBody, Header: make(http.Header)}, nil
	})}
	attachContributionFixture(t, h, "operator")
	session, csrf := addTestPassportOperator(t, h.passport, "member")
	h.passport.mu.Lock()
	member := *h.passport.principals["member"]
	member.Kind = PrincipalMember
	h.passport.principals[member.ID] = &member
	h.passport.mu.Unlock()
	if err := h.passport.db.Update(func(tx *bbolt.Tx) error { return putJSON(tx.Bucket([]byte(bucketPrincipals)), member.ID, &member) }); err != nil {
		t.Fatal(err)
	}
	request := func() *http.Request {
		return passportContributionRequest("POST", "/api/pool/accounts/kimi/add", session, csrf, []byte(`{"api_key":"private-key","owner_id":"operator"}`))
	}
	// Members may add their own accounts unless an operator blocks them.
	opSession, opCSRF := addTestPassportOperator(t, h.passport, "policy-operator")
	setPermission := func(allowed bool) {
		t.Helper()
		permission := httptest.NewRecorder()
		h.ServeHTTP(permission, passportContributionRequest("PUT", "/api/console/account-contribution", opSession, opCSRF, []byte(fmt.Sprintf(`{"principal_id":"member","can_contribute":%t}`, allowed))))
		if permission.Code != 200 || !strings.Contains(permission.Body.String(), fmt.Sprintf(`"can_contribute":%t`, allowed)) {
			t.Fatalf("set permission %t: %d %s", allowed, permission.Code, permission.Body.String())
		}
	}
	setPermission(false)
	denied := httptest.NewRecorder()
	h.ServeHTTP(denied, request())
	if denied.Code != 403 || !strings.Contains(denied.Body.String(), "blocked") {
		t.Fatalf("blocked member: %d %s", denied.Code, denied.Body.String())
	}
	setPermission(true)
	saved := httptest.NewRecorder()
	h.ServeHTTP(saved, request())
	if saved.Code != 200 {
		t.Fatalf("save: %d %s", saved.Code, saved.Body.String())
	}
	accounts := h.pool.allAccounts()
	if len(accounts) != 1 {
		t.Fatalf("accounts=%d", len(accounts))
	}
	if err := h.passport.authorizeAccount("member", accounts[0], "use"); err != nil {
		t.Fatal(err)
	}
	if h.passport.authorizeAccount("operator", accounts[0], "use") == nil {
		t.Fatal("body changed ownership")
	}
	assertEncryptedCredentialFile(t, h.cfg.vault, accounts[0].File, "private-key")
	duplicate := httptest.NewRecorder()
	h.ServeHTTP(duplicate, request())
	if duplicate.Code != 409 {
		t.Fatalf("duplicate: %d %s", duplicate.Code, duplicate.Body.String())
	}
}

func TestContributionPendingSurvivesFailureAndCanResume(t *testing.T) {
	base, _ := url.Parse("https://provider.example")
	h := &proxyHandler{cfg: &config{poolDir: t.TempDir()}, registry: NewProviderRegistry(nil, nil, nil, NewKimiProvider(base))}
	attachContributionFixture(t, h, "alice")
	_, err := h.contributions().persist("alice", AccountTypeKimi, contributionIdentity{Value: "key"}, func(path string) error {
		if err := h.cfg.vault.WriteAccountFile(path, []byte(`{"api_key":"key"}`)); err != nil {
			return err
		}
		return errors.New("interrupted before activation")
	})
	if err == nil {
		t.Fatal("failure hidden")
	}
	h.reloadAccounts()
	if len(h.pool.visiblePool("alice").allAccounts()) != 0 {
		t.Fatal("pending contribution admitted")
	}
	p, err := newPassportStore(h.passport.db)
	if err != nil {
		t.Fatal(err)
	}
	h.passport = p
	h.pool.accountAuthority = p
	r := contributionRequestActor(httptest.NewRequest("POST", "/", nil), "alice")
	id, err := h.contributions().save(r, AccountTypeKimi, "key", map[string]any{"api_key": "key"})
	if err != nil || id == "" {
		t.Fatalf("resume: %v", err)
	}
	files, err := os.ReadDir(filepath.Join(h.cfg.poolDir, "kimi"))
	if err != nil || len(files) != 1 {
		t.Fatalf("files=%d err=%v", len(files), err)
	}
	if _, err := h.contributions().save(r, AccountTypeKimi, "key", map[string]any{"api_key": "key"}); err == nil {
		t.Fatal("duplicate accepted")
	}
}

func TestContributionConcurrentDuplicateAndInvalidSecret(t *testing.T) {
	base, _ := url.Parse("https://provider.example")
	h := &proxyHandler{cfg: &config{poolDir: t.TempDir()}, registry: NewProviderRegistry(nil, nil, nil, NewKimiProvider(base))}
	attachContributionFixture(t, h, "alice")
	r := contributionRequestActor(httptest.NewRequest("POST", "/", nil), "alice")
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			_, err := h.contributions().save(r, AccountTypeKimi, "same-key", map[string]any{"api_key": "same-key"})
			results <- err
		})
	}
	wg.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted=%d", accepted)
	}
	if _, err := h.contributions().save(r, AccountTypeKimi, "invalid", map[string]any{}); err == nil {
		t.Fatal("invalid credential activated")
	}
	if len(h.pool.visiblePool("alice").allAccounts()) != 1 {
		t.Fatal("invalid secret admitted")
	}
	entries, _ := os.ReadDir(filepath.Join(h.cfg.poolDir, "kimi"))
	for _, e := range entries {
		raw, _ := os.ReadFile(filepath.Join(h.cfg.poolDir, "kimi", e.Name()))
		var envelope map[string]any
		if json.Unmarshal(raw, &envelope) != nil || envelope["cpvault"] == nil || strings.Contains(string(raw), "same-key") {
			t.Fatal("vault bypassed")
		}
	}
}

func TestContributionReaddedAfterHardDelete(t *testing.T) {
	base, _ := url.Parse("https://provider.example")
	h := &proxyHandler{cfg: &config{poolDir: t.TempDir()}, registry: NewProviderRegistry(nil, nil, nil, NewKimiProvider(base))}
	attachContributionFixture(t, h, "alice")
	session, csrf := addTestPassportOperator(t, h.passport, "alice")
	r := contributionRequestActor(httptest.NewRequest("POST", "/", nil), "alice")
	id, err := h.contributions().save(r, AccountTypeKimi, "key", map[string]any{"api_key": "key"})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, passportContributionRequest("POST", "/admin/accounts/"+id+"/delete", session, csrf, nil))
	if w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if len(h.pool.allAccounts()) != 0 {
		t.Fatal("deleted account still pooled")
	}
	again, err := h.contributions().save(r, AccountTypeKimi, "key", map[string]any{"api_key": "key"})
	if err != nil {
		t.Fatalf("re-add after delete: %v", err)
	}
	if again != id {
		t.Fatalf("deterministic id changed: %s != %s", again, id)
	}
	if err := h.passport.db.View(func(tx *bbolt.Tx) error {
		if b := tx.Bucket([]byte(bucketAccountDeletions)); b != nil && b.Get([]byte(resourceKey(AccountTypeKimi, id))) != nil {
			t.Fatal("tombstone survived re-add")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(h.pool.visiblePool("alice").allAccounts()) != 1 {
		t.Fatal("re-added account not visible")
	}
}

func TestContributionVaultAndOAuthSessionAreFailClosed(t *testing.T) {
	base, _ := url.Parse("https://provider.example")
	h := &proxyHandler{cfg: &config{poolDir: t.TempDir()}, registry: NewProviderRegistry(nil, nil, nil, NewKimiProvider(base))}
	attachContributionFixture(t, h, "alice")
	r := contributionRequestActor(httptest.NewRequest("POST", "/", nil), "alice")
	keyed := h.cfg.vault
	h.cfg.vault = plainTestVault()
	_, err := h.contributions().save(r, AccountTypeKimi, "key", map[string]any{"api_key": "key"})
	h.cfg.vault = keyed
	if err == nil {
		t.Fatal("plaintext contribution accepted")
	}
	_, verifier, _ := h.startCodexOAuthSession("alice", "")
	h.logins.codex.Lock()
	h.logins.codex.sessions[verifier].CreatedAt = time.Now().Add(-11 * time.Minute)
	h.logins.codex.Unlock()
	body, _ := json.Marshal(map[string]string{"code": "unused", "verifier": verifier})
	request := contributionRequestActor(httptest.NewRequest("POST", "/", strings.NewReader(string(body))), "alice")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	h.handleCodexExchange(response, request)
	if response.Code != 400 {
		t.Fatalf("expired session: %d", response.Code)
	}
	h.logins.codex.RLock()
	_, exists := h.logins.codex.sessions[verifier]
	h.logins.codex.RUnlock()
	if exists {
		t.Fatal("consumed session retained")
	}
}

func TestAccountContributionsWithoutAuthorityRefuse(t *testing.T) {
	if (&proxyHandler{cfg: &config{}}).contributions() != nil {
		t.Fatal("a handler without account authority built a contribution pipeline")
	}
	var c *accountContributions
	written := false
	if _, err := c.persist("alice", AccountTypeKimi, contributionIdentity{Value: "key"}, func(string) error { written = true; return nil }); err == nil || written {
		t.Fatalf("nil pipeline persisted: err=%v written=%v", err, written)
	}
	if _, err := c.save(contributionRequestActor(httptest.NewRequest("POST", "/", nil), "alice"), AccountTypeKimi, "key", map[string]any{"api_key": "key"}); err == nil {
		t.Fatal("nil pipeline saved a contribution")
	}
}

func TestAccountContributionsReloadAfterActivation(t *testing.T) {
	base, _ := url.Parse("https://provider.example")
	h := &proxyHandler{cfg: &config{poolDir: t.TempDir()}, registry: NewProviderRegistry(nil, nil, nil, NewKimiProvider(base))}
	attachContributionFixture(t, h, "alice")
	reloads := 0
	c := &accountContributions{passport: h.passport, vault: h.cfg.vault, poolDir: h.cfg.poolDir, registry: h.registry, reload: func() error {
		reloads++
		return nil
	}}
	r := contributionRequestActor(httptest.NewRequest("POST", "/", nil), "alice")
	if id, err := c.save(r, AccountTypeKimi, "key", map[string]any{"api_key": "key"}); err != nil || id == "" || reloads != 1 {
		t.Fatalf("save = (%q, %v), reloads %d", id, err, reloads)
	}
	c.reload = func() error { return errors.New("reload failed") }
	if _, err := c.save(r, AccountTypeKimi, "other-key", map[string]any{"api_key": "other-key"}); err == nil || err.Error() != "reload failed" {
		t.Fatalf("reload failure = %v", err)
	}
}
