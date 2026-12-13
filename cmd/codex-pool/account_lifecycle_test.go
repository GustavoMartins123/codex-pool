package main

import (
	"context"
	"encoding/json"
	"go.etcd.io/bbolt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpstreamTokenRevoked(t *testing.T) {
	for _, header := range []string{"X-Openai-Ide-Error-Code", "X-Openai-Ide-Root-Error-Code"} {
		resp := &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header)}
		resp.Header.Set(header, "token_revoked")
		if !upstreamTokenRevoked(resp) {
			t.Fatalf("%s was not recognized", header)
		}
	}
	if upstreamTokenRevoked(&http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header)}) {
		t.Fatal("missing token error code was treated as revoked")
	}
	if upstreamTokenRevoked(&http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"X-Openai-Ide-Error-Code": {"token_revoked"}}}) {
		t.Fatal("forbidden response was treated as token revoked")
	}
}

func TestUpstreamBodyTokenRevoked(t *testing.T) {
	revoked := `{"error":{"message":"Encountered invalidated oauth token for user, failing request","type":null,"code":"token_revoked","param":null},"status":401}`
	if !upstreamBodyTokenRevoked([]byte(revoked)) {
		t.Fatal("token_revoked body was not recognized")
	}
	for _, body := range []string{``, `not json`, `{"error":{"code":"invalid_api_key"}}`, `{"detail":"Unauthorized"}`} {
		if upstreamBodyTokenRevoked([]byte(body)) {
			t.Fatalf("body %q was treated as token revoked", body)
		}
	}
}

func TestApplyProxyAuthFailure(t *testing.T) {
	t.Run("codex proxy auth failure stays lightweight", func(t *testing.T) {
		acc := &Account{Type: AccountTypeCodex}

		markedDead, penaltyNow := applyProxyAuthFailure(acc, false, nil)

		if markedDead {
			t.Fatal("codex account should not be marked dead from proxy auth failure")
		}
		if acc.Dead {
			t.Fatal("codex account unexpectedly marked dead")
		}
		if penaltyNow != 0.2 || acc.Penalty != 0.2 {
			t.Fatalf("codex penalty = %v, want 0.2", acc.Penalty)
		}
	})

	t.Run("static API key proxy auth failure never retires account", func(t *testing.T) {
		for _, accountType := range []AccountType{AccountTypeKimi, AccountTypeMinimax, AccountTypeZAI, AccountTypeXiaomi} {
			acc := &Account{Type: accountType}
			markedDead, penaltyNow := applyProxyAuthFailure(acc, true, nil)
			if markedDead || acc.Dead {
				t.Fatalf("%s account should require provider validation before being marked dead", accountType)
			}
			if penaltyNow != 0.2 || acc.Penalty != 0.2 {
				t.Fatalf("%s penalty = %v, want 0.2", accountType, acc.Penalty)
			}
		}
	})

	t.Run("non-codex proxy auth failure stays severe before refresh failure", func(t *testing.T) {
		acc := &Account{Type: AccountTypeClaude}

		markedDead, penaltyNow := applyProxyAuthFailure(acc, false, nil)

		if markedDead {
			t.Fatal("account should not be marked dead before refresh failure")
		}
		if acc.Dead {
			t.Fatal("account unexpectedly marked dead")
		}
		if penaltyNow != 10.0 || acc.Penalty != 10.0 {
			t.Fatalf("penalty = %v, want 10.0", acc.Penalty)
		}
	})

	t.Run("non-codex refresh failure marks account dead", func(t *testing.T) {
		acc := &Account{Type: AccountTypeClaude}

		markedDead, penaltyNow := applyProxyAuthFailure(acc, true, nil)

		if !markedDead {
			t.Fatal("expected account to be marked dead after refresh failure")
		}
		if !acc.Dead {
			t.Fatal("account should be marked dead")
		}
		if penaltyNow != 1.0 || acc.Penalty != 1.0 {
			t.Fatalf("penalty = %v, want 1.0", acc.Penalty)
		}
	})
}

func TestRestoreValidatedStaticAccountPersistsHealthyState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "minimax.json")
	if err := os.WriteFile(path, []byte(`{"api_key":"secret","dead":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	account := &Account{ID: "minimax", Type: AccountTypeMinimax, vault: plainTestVault(), File: path, AccessToken: "secret", Dead: true, Penalty: 100}

	restoreValidatedAccount(nil, account, "test")

	if account.Dead || account.Penalty != 0 {
		t.Fatalf("account state = dead %v penalty %v", account.Dead, account.Penalty)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"dead"`) {
		t.Fatalf("persisted account still dead: %s", data)
	}
}

func TestMarkAccountNeedsLoginPersistsAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codex.json")
	if err := os.WriteFile(path, []byte(`{"tokens":{"access_token":"a","refresh_token":"r"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	acc := &Account{ID: "codex", Type: AccountTypeCodex, vault: plainTestVault(), File: path, AccessToken: "a", RefreshToken: "r"}

	markAccountNeedsLogin(nil, acc, "refresh failed: 400 Bad Request: invalid_grant")

	if !acc.NeedsLogin || acc.AuthError == "" {
		t.Fatalf("needs login marker missing: %+v", acc)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"needs_login": true`) || !strings.Contains(string(data), `"auth_error"`) {
		t.Fatalf("needs-login marker not persisted: %s", data)
	}

	// A fresh load restores the marker so restarts keep the relogin warning.
	loaded, err := (&CodexProvider{}).LoadAccount("codex", path, data)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.NeedsLogin || loaded.AuthError == "" {
		t.Fatalf("loaded account lost needs-login state: %+v", loaded)
	}

	// Re-marking with the same reason must not rewrite the file: strip
	// auth_error on disk and confirm a deduped mark leaves it untouched.
	if err := os.WriteFile(path, []byte(`{"tokens":{"access_token":"a","refresh_token":"r"},"needs_login":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	markAccountNeedsLogin(nil, acc, "refresh failed: 400 Bad Request: invalid_grant")
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "auth_error") {
		t.Fatalf("identical needs-login marker rewrote the account file: %s", data)
	}

	clearAccountNeedsLogin(loaded)
	if loaded.NeedsLogin || loaded.AuthError != "" {
		t.Fatalf("needs-login state not cleared: %+v", loaded)
	}
}

func TestDeleteWithdrawnAccountPurgesAuthorityAndUsage(t *testing.T) {
	p, pool := ownershipFixture(t)
	acc := pool.allAccounts()[1]
	if err := p.withdrawAccount("alice", AccountTypeCodex, "private", 1); err != nil {
		t.Fatal(err)
	}
	grant := testGrant("delete-grant", "bob", acc)
	grant.CreatedBy, grant.CreatedAt, grant.Revision = "alice", time.Now().UTC(), 1
	privateUsageKey := []byte(safeID("private") + "|00000000000000000001|req")
	sharedUsageKey := []byte(safeID("shared") + "|00000000000000000001|req")
	privateWeeklyKey := []byte("2026-W46|origin|" + hashAccountID("private") + "|codex")
	sharedWeeklyKey := []byte("2026-W46|origin|" + hashAccountID("shared") + "|kimi")
	if err := p.db.Update(func(tx *bbolt.Tx) error {
		if err := putAccountGrant(tx, grant); err != nil {
			return err
		}
		for _, name := range []string{bucketUsageRequests, bucketAccountUsage, bucketOriginWeeklyUsage, bucketAnalyticsOutbox, bucketUserUsage} {
			if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
				return err
			}
		}
		for _, k := range [][]byte{privateUsageKey, sharedUsageKey} {
			if err := tx.Bucket([]byte(bucketUsageRequests)).Put(k, []byte(`{}`)); err != nil {
				return err
			}
		}
		if err := tx.Bucket([]byte(bucketAccountUsage)).Put([]byte("private"), []byte(`{}`)); err != nil {
			return err
		}
		for _, k := range [][]byte{privateWeeklyKey, sharedWeeklyKey} {
			if err := tx.Bucket([]byte(bucketOriginWeeklyUsage)).Put(k, []byte(`{}`)); err != nil {
				return err
			}
		}
		for i, accountID := range []string{"private", "shared"} {
			fact, err := json.Marshal(AnalyticsFact{AccountID: accountID})
			if err != nil {
				return err
			}
			seq := []byte{0, 0, 0, 0, 0, 0, 0, byte(i + 1)}
			if err := tx.Bucket([]byte(bucketAnalyticsOutbox)).Put(seq, fact); err != nil {
				return err
			}
		}
		return tx.Bucket([]byte(bucketUserUsage)).Put([]byte("alice"), []byte(`{"requests":5}`))
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.deleteAccount("alice", AccountTypeCodex, "private"); err != nil {
		t.Fatal(err)
	}
	if err := p.deleteAccount("alice", AccountTypeCodex, "private"); err == nil {
		t.Fatal("double delete succeeded")
	}
	if err := p.authorizeAccount("alice", acc, "use"); err == nil {
		t.Fatal("deleted account still authorized")
	}
	if err := p.db.View(func(tx *bbolt.Tx) error {
		if _, err := readAccountResource(tx.Bucket([]byte(bucketAccountResources)), AccountTypeCodex, "private"); err == nil {
			t.Fatal("deleted resource still readable")
		}
		raw := tx.Bucket([]byte(bucketAccountDeletions)).Get([]byte(resourceKey(AccountTypeCodex, "private")))
		if raw == nil {
			t.Fatal("deletion tombstone missing")
		}
		var tombstone accountDeletion
		if err := json.Unmarshal(raw, &tombstone); err != nil {
			return err
		}
		if tombstone.Actor != "alice" || tombstone.ID != "private" || tombstone.DeletedAt.IsZero() {
			t.Fatalf("tombstone: %+v", tombstone)
		}
		grant, err := readAccountGrant(tx.Bucket([]byte(bucketAccountGrants)), "delete-grant")
		if err != nil {
			return err
		}
		if grant != nil {
			t.Fatal("deleted grant survived")
		}
		if err := initializeAccountGrantIndex(tx); err != nil {
			return err
		}
		if tx.Bucket([]byte(bucketUsageRequests)).Get(privateUsageKey) != nil || tx.Bucket([]byte(bucketUsageRequests)).Get(sharedUsageKey) == nil {
			t.Fatal("usage_requests purge incorrect")
		}
		if tx.Bucket([]byte(bucketAccountUsage)).Get([]byte("private")) != nil {
			t.Fatal("account_usage purge incorrect")
		}
		if tx.Bucket([]byte(bucketOriginWeeklyUsage)).Get(privateWeeklyKey) != nil || tx.Bucket([]byte(bucketOriginWeeklyUsage)).Get(sharedWeeklyKey) == nil {
			t.Fatal("origin_weekly_usage purge incorrect")
		}
		if tx.Bucket([]byte(bucketAnalyticsOutbox)).Get([]byte{0, 0, 0, 0, 0, 0, 0, 1}) != nil || tx.Bucket([]byte(bucketAnalyticsOutbox)).Get([]byte{0, 0, 0, 0, 0, 0, 0, 2}) == nil {
			t.Fatal("analytics outbox purge incorrect")
		}
		if string(tx.Bucket([]byte(bucketUserUsage)).Get([]byte("alice"))) != `{"requests":5}` {
			t.Fatal("user aggregate was purged")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestForceRefreshAccountJoinsInFlightRefresh(t *testing.T) {
	file := filepath.Join(t.TempDir(), "account.json")
	_ = os.WriteFile(file, []byte(`{"tokens":{"access_token":"old-token","refresh_token":"valid-refresh"}}`), 0o600)
	acc := &Account{Type: AccountTypeCodex, ID: "codex_force", vault: plainTestVault(), File: file, AccessToken: "old-token", RefreshToken: "valid-refresh"}

	refreshStarted := make(chan struct{})
	release := make(chan struct{})
	var tokenCalls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&tokenCalls, 1)
		select {
		case <-refreshStarted:
		default:
			close(refreshStarted)
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "fresh-token", "refresh_token": "rotated"})
	}))
	defer server.Close()

	serverURL, _ := url.Parse(server.URL)
	h := &proxyHandler{
		refreshTransport: server.Client().Transport,
		registry:         NewProviderRegistry(NewCodexProvider(serverURL, serverURL, serverURL), nil, nil),
		pool:             newPoolState([]*Account{acc}, false),
	}

	// A scheduled/on-demand refresh is already in flight when the operator
	// presses "Refresh credentials".
	go func() { _ = h.refresher().refresh(context.Background(), acc) }()
	<-refreshStarted

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.forceRefreshAccount(rec, "codex_force")
	}()
	time.Sleep(100 * time.Millisecond)
	close(release)
	<-done

	if rec.Code != http.StatusOK {
		t.Fatalf("force refresh status = %d (%s)", rec.Code, rec.Body.String())
	}
	if n := atomic.LoadInt32(&tokenCalls); n != 1 {
		t.Fatalf("oauth token endpoint called %d times, want 1: the refresh token must never be spent twice", n)
	}
}

func TestForceRefreshAccountMarksNeedsLoginOnPermanentFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "account.json")
	_ = os.WriteFile(file, []byte(`{"tokens":{"access_token":"old-token","refresh_token":"dead-refresh"}}`), 0o600)
	acc := &Account{
		Type:         AccountTypeCodex,
		ID:           "codex_dead_rt",
		vault:        plainTestVault(),
		File:         file,
		AccessToken:  "old-token",
		RefreshToken: "dead-refresh",
		ExpiresAt:    time.Now().Add(24 * time.Hour),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer server.Close()

	serverURL, _ := url.Parse(server.URL)
	h := &proxyHandler{
		refreshTransport: server.Client().Transport,
		registry:         NewProviderRegistry(NewCodexProvider(serverURL, serverURL, serverURL), nil, nil),
		pool:             newPoolState([]*Account{acc}, false),
	}

	rec := httptest.NewRecorder()
	h.forceRefreshAccount(rec, "codex_dead_rt")

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("force refresh status = %d (%s)", rec.Code, rec.Body.String())
	}
	acc.mu.Lock()
	needsLogin, authError, dead := acc.NeedsLogin, acc.AuthError, acc.Dead
	acc.mu.Unlock()
	if !needsLogin || authError == "" {
		t.Fatalf("permanent refresh failure did not mark needs-login: %+v", acc)
	}
	if dead {
		t.Fatal("account with live access token must not be retired")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "needs_login") {
		t.Fatalf("needs-login marker not persisted: %s", data)
	}
}
