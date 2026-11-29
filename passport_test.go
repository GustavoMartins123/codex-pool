package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"codex-pool-proxy/internal/bruteforce"
	"codex-pool-proxy/internal/poolid"
	"codex-pool-proxy/internal/pooltoken"
	"codex-pool-proxy/internal/secrethash"
)

func testUsageStore(t *testing.T) *usageStore {
	t.Helper()
	s, err := newUsageStore(filepath.Join(t.TempDir(), "proxy.db"), 30)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func legacyStoreWithUsers(users ...*PoolUser) *PoolUserStore {
	legacy := &PoolUserStore{users: map[string]*PoolUser{}}
	for _, u := range users {
		legacy.users[u.ID] = u
	}
	return legacy
}

func TestPassportRetirementIsIdempotentAndSealsCredentials(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	s := testUsageStore(t)
	u := &PoolUser{ID: "0123456789abcdef", Token: "download-old", Email: "friend@pool.local", PlanType: "pro", CreatedAt: time.Now()}
	u2 := &PoolUser{ID: "disabled-user", Token: "download-disabled", Email: "off@pool.local", PlanType: "pro", CreatedAt: time.Now(), Disabled: true}
	legacy := legacyStoreWithUsers(u, u2)

	// Pre-existing operator proves retirement no longer requires an empty store.
	if _, err := createOperatorForTest(t, s); err != nil {
		t.Fatal(err)
	}

	p, err := newPassportStore(s.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.retireLegacyCredentials(legacy); err != nil {
		t.Fatal(err)
	}
	got := p.principal(u.ID)
	if got == nil || got.Kind != PrincipalGuest || got.Note != "legacy: friend@pool.local" || got.Status != PrincipalActive {
		t.Fatalf("principal=%+v", got)
	}
	if off := p.principal(u2.ID); off == nil || off.Status != PrincipalSuspended {
		t.Fatalf("disabled principal=%+v", off)
	}
	p.mu.RLock()
	clients := 0
	for _, c := range p.clients {
		if c.PrincipalID == u.ID {
			clients++
		}
	}
	p.mu.RUnlock()
	if clients != 0 {
		t.Fatalf("retirement minted %d client credentials for a legacy user", clients)
	}

	// Re-running (or a re-added pool_users.json) must not duplicate anything.
	if err := p.retireLegacyCredentials(legacyStoreWithUsers(u, u2)); err != nil {
		t.Fatal(err)
	}
	if count := len(p.principals); count != 3 { // operator + two legacy users
		t.Fatalf("principals after re-migration = %d", count)
	}
}

func TestRetirementRevokesOrphanLegacyClientsAndMarksWithoutFile(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	const secret = "test-jwt-secret-retirement"
	s := testUsageStore(t)
	p, err := newPassportStore(s.db)
	if err != nil {
		t.Fatal(err)
	}

	// An active legacy-* client with no matching pool_users.json entry.
	principal, _, client, _, err := p.createGuest("operator", "orphan owner", "O", nil)
	if err != nil {
		t.Fatal(err)
	}
	orphan := &ClientCredential{ID: "legacy-" + principal.ID, PrincipalID: principal.ID, Label: "LEGACY DEFAULT", Status: "active", CreatedAt: time.Now().UTC()}
	if err := p.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket([]byte(bucketClientCredentials)), orphan.ID, orphan)
	}); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.clients[orphan.ID] = orphan
	p.mu.Unlock()
	_ = client

	identity := poolid.Join(principal.ID, orphan.ID)
	oldUser := &PoolUser{ID: identity, Email: "orphan@pool.local", PlanType: "pro", CreatedAt: time.Now()}
	oldClaude, err := generateClaudeAuth(secret, oldUser)
	if err != nil {
		t.Fatal(err)
	}
	parsedIdentity, issuedAt, ok := pooltoken.ParseClaudeToken(secret, oldClaude.AccessToken)
	if !ok {
		t.Fatal("pre-retirement credential did not parse")
	}
	if _, _, allowed := p.authorizeIssuedCredential(parsedIdentity, issuedAt); !allowed {
		t.Fatal("pre-retirement credential was already denied")
	}

	// No pool_users.json at all (nil store): revocation must still run and
	// the completion marker must be set.
	if err := p.retireLegacyCredentials(nil); err != nil {
		t.Fatal(err)
	}
	if _, _, allowed := p.authorizeIssuedCredential(parsedIdentity, issuedAt); allowed {
		t.Fatal("retired legacy credential still authenticates")
	}
	if _, _, active := p.credentialState(identity); active {
		t.Fatal("retired legacy client is still in active state")
	}

	// Marker present: a later pool_users.json re-introduction is a no-op.
	if err := p.retireLegacyCredentials(legacyStoreWithUsers(&PoolUser{ID: "late-user", Token: "late-token", Email: "late@pool.local", PlanType: "pro", CreatedAt: time.Now()})); err != nil {
		t.Fatal(err)
	}
	if late := p.principal("late-user"); late != nil {
		t.Fatal("re-added pool_users.json imported after retirement completed")
	}
}

func createOperatorForTest(t *testing.T, s *usageStore) (*Principal, error) {
	t.Helper()
	p, err := newPassportStore(s.db)
	if err != nil {
		return nil, err
	}
	return p.bootstrapOperator("operator", "op@pool.local", "Op", "OperatorLong2803!x")
}

func TestMemberOnboardingAndRecoveryLinksAreSingleUse(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}

	onboarding, err := passport.createMemberLink("operator", "member@example.com", "Member", "onboard")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := passport.createMemberLink("operator", "member@example.com", "Member", "onboard"); err == nil {
		t.Fatal("onboard link minted for an existing email")
	}
	if _, err := passport.createMemberLink("operator", "member@example.com", strings.Repeat("x", 49), "recover"); err == nil {
		t.Fatal("display name over 48 characters accepted")
	}
	member, oldSession, _, err := passport.redeemMemberLink(onboarding.Token, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if member.Kind != PrincipalMember || member.PasswordHash == "" {
		t.Fatalf("member=%+v", member)
	}
	if _, _, _, err := passport.redeemMemberLink(onboarding.Token, "another correct password"); err == nil {
		t.Fatal("onboarding link was reusable")
	}

	recovery, err := passport.createMemberLink("operator", member.Email, "", "recover")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := passport.redeemMemberLink(recovery.Token, "replacement password"); err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodGet, "/api/auth/me", nil)
	request.AddCookie(&http.Cookie{Name: "pool_session", Value: oldSession})
	if principal, _ := passport.authenticate(request); principal != nil {
		t.Fatal("recovery left a prior browser session active")
	}
	if _, _, _, err := passport.login(member.Email, "replacement password"); err != nil {
		t.Fatalf("replacement password rejected: %v", err)
	}
}

func TestMemberRecoveryRejectsExpiredPrincipal(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	onboarding, err := passport.createMemberLink("operator", "expired@example.com", "E", "onboard")
	if err != nil {
		t.Fatal(err)
	}
	member, _, _, err := passport.redeemMemberLink(onboarding.Token, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	expired := time.Now().Add(-time.Minute)
	updated := *passport.principal(member.ID)
	updated.ExpiresAt = &expired
	if err := passport.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket([]byte(bucketPrincipals)), member.ID, &updated)
	}); err != nil {
		t.Fatal(err)
	}
	passport.mu.Lock()
	passport.principals[member.ID] = &updated
	passport.mu.Unlock()

	recovery, err := passport.createMemberLink("operator", member.Email, "", "recover")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := passport.redeemMemberLink(recovery.Token, "another replacement password"); err == nil {
		t.Fatal("recovery link redeemed for an expired principal")
	}
}

func TestMemberRecoveryRateLimitsRepeatedFailures(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	onboarding, err := passport.createMemberLink("operator", "rate@example.com", "R", "onboard")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := passport.redeemMemberLink(onboarding.Token, "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	recovery, err := passport.createMemberLink("operator", "rate@example.com", "", "recover")
	if err != nil {
		t.Fatal(err)
	}
	tracker := bruteforce.New()
	t.Cleanup(tracker.Stop)
	h := &proxyHandler{cfg: &config{}, passport: passport, bruteForce: tracker, metrics: newMetrics()}

	body := func(token string) *http.Request {
		request := httptest.NewRequest(http.MethodPost, "/api/auth/recover", strings.NewReader(`{"token":"`+token+`","password":"valid replacement 12"}`))
		request.Header.Set("Content-Type", "application/json")
		return request
	}
	for i := 0; i < bruteforce.MaxAttempts; i++ {
		recorder := httptest.NewRecorder()
		h.handleMemberRecovery(recorder, body(fmt.Sprintf("wrong-token-%d", i)))
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("attempt %d status = %d", i, recorder.Code)
		}
	}
	banned := httptest.NewRecorder()
	h.handleMemberRecovery(banned, body(recovery.Token))
	if banned.Code != http.StatusTooManyRequests {
		t.Fatalf("valid recovery after failures status = %d, want 429", banned.Code)
	}
}

func TestMemberRecoveryInvalidTokenSkipsArgon2(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	// Drain the password semaphore: an invalid token must still fail fast
	// instead of queueing behind a busy Argon2 pool.
	for i := 0; i < 4; i++ {
		passport.passwordWork <- struct{}{}
	}
	t.Cleanup(func() {
		for i := 0; i < 4; i++ {
			<-passport.passwordWork
		}
	})
	start := time.Now()
	if _, _, _, err := passport.redeemMemberLink("totally-unknown-token", "some valid password 12"); err == nil {
		t.Fatal("unknown token redeemed")
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("invalid token took %v; Argon2 ran before token check", time.Since(start))
	}
}

func TestFreshRecoveryLinkRetiresPendingOnes(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	onboarding, err := passport.createMemberLink("operator", "retire@example.com", "R", "onboard")
	if err != nil {
		t.Fatal(err)
	}
	member, _, _, err := passport.redeemMemberLink(onboarding.Token, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	first, err := passport.createMemberLink("operator", member.Email, "", "recover")
	if err != nil {
		t.Fatal(err)
	}
	second, err := passport.createMemberLink("operator", member.Email, "", "recover")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := passport.redeemMemberLink(first.Token, "new password from stale link"); err == nil {
		t.Fatal("stale recovery link survived a newer mint")
	}
	if _, _, _, err := passport.redeemMemberLink(second.Token, "new password valid 123"); err != nil {
		t.Fatalf("latest recovery link rejected: %v", err)
	}
	// Redeeming must also clear any other pending link of the principal.
	third, err := passport.createMemberLink("operator", member.Email, "", "recover")
	if err != nil {
		t.Fatal(err)
	}
	fourth, err := passport.createMemberLink("operator", member.Email, "", "recover")
	if err != nil {
		t.Fatal(err)
	}
	_ = third
	if _, _, _, err := passport.redeemMemberLink(fourth.Token, "another new password 1"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := passport.redeemMemberLink(third.Token, "should be gone 12345"); err == nil {
		t.Fatal("pending sibling link survived a redemption")
	}
}

func TestRecoveryDeletesAllPrincipalLinksOutsideIteration(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	onboarding, err := passport.createMemberLink("operator", "many@example.com", "Many", "onboard")
	if err != nil {
		t.Fatal(err)
	}
	member, _, _, err := passport.redeemMemberLink(onboarding.Token, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	seed := func(prefix string) []string {
		t.Helper()
		tokens := []string{prefix + "-a", prefix + "-b", prefix + "-c"}
		if err := passport.db.Update(func(tx *bbolt.Tx) error {
			bucket := tx.Bucket([]byte(bucketMemberRecoveryLinks))
			for _, token := range tokens {
				digest := secrethash.Sum(token)
				link := memberRecoveryLink{ID: token, PrincipalID: member.ID, Purpose: "recover", TokenDigest: hex.EncodeToString(digest[:]), ExpiresAt: time.Now().Add(time.Hour)}
				if err := putJSON(bucket, link.ID, &link); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return tokens
	}
	count := func(want int) {
		t.Helper()
		found := 0
		if err := passport.db.View(func(tx *bbolt.Tx) error {
			return tx.Bucket([]byte(bucketMemberRecoveryLinks)).ForEach(func(_, value []byte) error {
				var link memberRecoveryLink
				if err := json.Unmarshal(value, &link); err != nil {
					return err
				}
				if link.PrincipalID == member.ID {
					found++
				}
				return nil
			})
		}); err != nil {
			t.Fatal(err)
		}
		if found != want {
			t.Fatalf("recovery links = %d, want %d", found, want)
		}
	}
	old := seed("old")
	latest, err := passport.createMemberLink("operator", member.Email, "", "recover")
	if err != nil {
		t.Fatal(err)
	}
	count(1)
	for _, token := range old {
		if _, found := passport.memberLinkByDigest(secrethash.Sum(token)); found {
			t.Fatalf("old link %q survived", token)
		}
	}
	seed("sibling")
	count(4)
	if _, _, _, err := passport.redeemMemberLink(latest.Token, "another valid password"); err != nil {
		t.Fatal(err)
	}
	count(0)
}

func TestConsoleEndpointsRequireOperator(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	onboarding, err := passport.createMemberLink("operator", "console@example.com", "C", "onboard")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := passport.redeemMemberLink(onboarding.Token, "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	member := passport.byEmail("console@example.com")
	session, _, err := passport.createSession(member.ID)
	if err != nil {
		t.Fatal(err)
	}
	h := &proxyHandler{cfg: &config{}, passport: passport, store: store}
	for _, path := range []string{"/api/console/principals", "/api/console/audit", "/api/console/analytics-health", "/api/console/principals/" + member.ID + "/usage"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.AddCookie(&http.Cookie{Name: "pool_session", Value: session})
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("%s member status = %d, want 403", path, recorder.Code)
		}
	}
}

func TestPrincipalPatchRejectsCombinedStatusAndKind(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	if _, err := createOperatorForTest(t, store); err != nil {
		t.Fatal(err)
	}
	p2, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	operator := func() *Principal {
		for _, pr := range p2.principals {
			if pr.Kind == PrincipalOperator {
				cp := *pr
				return &cp
			}
		}
		return nil
	}()
	session, csrf, err := p2.createSession(operator.ID)
	if err != nil {
		t.Fatal(err)
	}
	onboarding, err := p2.createMemberLink(operator.ID, "patch@example.com", "P", "onboard")
	if err != nil {
		t.Fatal(err)
	}
	member, _, _, err := p2.redeemMemberLink(onboarding.Token, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	h := &proxyHandler{cfg: &config{}, passport: p2, metrics: newMetrics()}
	request := httptest.NewRequest(http.MethodPatch, "/api/principals/"+member.ID, strings.NewReader(`{"status":"suspended","kind":"operator"}`))
	request.AddCookie(&http.Cookie{Name: "pool_session", Value: session})
	request.AddCookie(&http.Cookie{Name: "pool_csrf", Value: csrf})
	request.Header.Set("X-CSRF-Token", csrf)
	recorder := httptest.NewRecorder()
	h.handlePrincipalItem(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("combined status+kind patch status = %d, want 400", recorder.Code)
	}
	updated := p2.principal(member.ID)
	if updated == nil || updated.Status != PrincipalActive || updated.Kind != PrincipalMember {
		t.Fatalf("rejected patch mutated the principal: %+v", updated)
	}
}

func TestOnboardingEmailUniquenessIsTransactional(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	// Principal written directly to the bucket, bypassing the in-memory map,
	// simulating a concurrent onboard that won the race.
	direct := &Principal{ID: "direct-racer", Kind: PrincipalMember, Status: PrincipalActive, Email: "race@example.com", CreatedAt: time.Now().UTC()}
	if err := passport.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket([]byte(bucketPrincipals)), direct.ID, direct)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := passport.createMemberLink("operator", "RACE@example.com", "R", "onboard"); err == nil {
		t.Fatal("onboard created a duplicate email despite the bucket entry")
	}
}

func TestWebAuthnLoginBeginPostOnlyAndCapped(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	h := withSignIn(&proxyHandler{cfg: &config{}, passport: passport, metrics: newMetrics()})
	get := httptest.NewRecorder()
	h.signIn.handleWebAuthnLoginBegin(get, httptest.NewRequest(http.MethodGet, "/api/auth/passkey/begin", nil))
	if get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", get.Code)
	}
}

func TestPasskeyRegistrationChallengeBudget(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	password := "correct horse battery"
	hash, err := hashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	sessions := map[PrincipalKind]authoritySession{}
	for _, kind := range []PrincipalKind{PrincipalMember, PrincipalOperator, PrincipalGuest} {
		id := string(kind) + "-registration"
		sessions[kind] = addAuthorityPrincipal(t, passport, id, kind)
		passport.mu.Lock()
		passport.principals[id].Email = id + "@example.com"
		passport.principals[id].PasswordHash = hash
		passport.mu.Unlock()
	}
	h := withSignIn(&proxyHandler{cfg: &config{}, passport: passport, metrics: newMetrics()})
	begin := func(kind PrincipalKind, body string) int {
		t.Helper()
		r := authorityRequest(http.MethodPost, "/api/me/passkeys/register/begin", sessions[kind], body)
		w := httptest.NewRecorder()
		h.signIn.handleWebAuthnRegisterBegin(w, r)
		return w.Code
	}
	get := httptest.NewRecorder()
	h.signIn.handleWebAuthnRegisterBegin(get, authorityRequest(http.MethodGet, "/api/me/passkeys/register/begin", sessions[PrincipalMember], ""))
	if get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET registration begin = %d", get.Code)
	}
	if status := begin(PrincipalGuest, `{"password":"correct horse battery"}`); status != http.StatusForbidden {
		t.Fatalf("guest registration begin = %d", status)
	}
	for i := 0; i < passkeyRegisterIssueLimit; i++ {
		if status := begin(PrincipalMember, `{"password":"correct horse battery"}`); status != http.StatusOK {
			t.Fatalf("member challenge %d = %d", i, status)
		}
	}
	if status := begin(PrincipalMember, `{"password":"correct horse battery"}`); status != http.StatusTooManyRequests {
		t.Fatalf("member over budget = %d", status)
	}
	if status := begin(PrincipalOperator, `{"password":"correct horse battery"}`); status != http.StatusOK {
		t.Fatalf("operator inherited member budget: %d", status)
	}
	h.signIn.issues.mu.Lock()
	window := h.signIn.issues.windows["register:member-registration"]
	window.until = time.Now().Add(-time.Second)
	h.signIn.issues.windows["register:member-registration"] = window
	h.signIn.issues.mu.Unlock()
	if status := begin(PrincipalMember, `{"password":"correct horse battery"}`); status != http.StatusOK {
		t.Fatalf("member challenge after window expiry = %d", status)
	}
	oversized := `{"password":"` + strings.Repeat("x", 64<<10) + `"}`
	if status := begin(PrincipalOperator, oversized); status == http.StatusOK {
		t.Fatal("oversized registration body accepted")
	}
}

func TestBootstrapOperatorCreatesFreshPrincipal(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	t.Setenv("POOL_JWT_SECRET", "test-jwt-secret-for-bootstrap")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	principal, err := passport.bootstrapOperator("operator", "op@pool.local", "Nicole", "NicoleLong2803!")
	if err != nil {
		t.Fatal(err)
	}
	if principal.Kind != PrincipalOperator || principal.Username != "operator" || principal.Note != "operator" {
		t.Fatalf("operator=%+v", principal)
	}
	if _, err := passport.bootstrapOperator("another", "", "", "another-long-password"); err == nil {
		t.Fatal("second operator bootstrap succeeded")
	}
}

func TestPasswordRoundTrip(t *testing.T) {
	h, err := hashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !verifyPassword(h, "correct horse battery staple") {
		t.Fatal("valid password rejected")
	}
	if verifyPassword(h, "wrong") {
		t.Fatal("wrong password accepted")
	}
}

func TestLoginRejectsSuspendedPrincipal(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	onboarding, err := passport.createMemberLink("operator", "suspended@example.com", "S", "onboard")
	if err != nil {
		t.Fatal(err)
	}
	member, _, _, err := passport.redeemMemberLink(onboarding.Token, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := passport.setPrincipalStatus("operator", member.ID, PrincipalSuspended); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := passport.login(member.Email, "correct horse battery"); err == nil {
		t.Fatal("suspended principal signed in")
	}
	if _, _, _, err := passport.login(member.ID, "correct horse battery"); err == nil {
		t.Fatal("suspended principal signed in by ID login")
	}
	if _, _, _, err := passport.login(member.Email, "wrong-password"); err == nil {
		t.Fatal("wrong password accepted")
	}
}

func newLoginBruteForceHandler(t *testing.T) *proxyHandler {
	t.Helper()
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	onboarding, err := passport.createMemberLink("operator", "brute@example.com", "B", "onboard")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := passport.redeemMemberLink(onboarding.Token, "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	tracker := bruteforce.New()
	t.Cleanup(tracker.Stop)
	return withSignIn(&proxyHandler{cfg: &config{}, passport: passport, bruteForce: tracker})
}

// withSignIn gives a test handler a sign-in component built from its own
// passport, client tracker, metrics and public URL, without account locks.
func withSignIn(h *proxyHandler) *proxyHandler {
	h.signIn = newPassportSignIn(h.passport, h.bruteForce, nil, h.metrics, h.passportConfig.publicURL)
	return h
}

func loginRequest(body string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return request
}

func TestLoginRateLimitsRepeatedFailures(t *testing.T) {
	h := newLoginBruteForceHandler(t)
	wrong := `{"email":"brute@example.com","password":"wrong password"}`
	for i := 0; i < bruteforce.MaxAttempts; i++ {
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, loginRequest(wrong))
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d", i, recorder.Code)
		}
	}
	banned := httptest.NewRecorder()
	h.ServeHTTP(banned, loginRequest(`{"email":"brute@example.com","password":"correct horse battery"}`))
	if banned.Code != http.StatusTooManyRequests {
		t.Fatalf("valid login after repeated failures status = %d, want 429", banned.Code)
	}
}

func TestLoginBusyIsNotAFailedAttempt(t *testing.T) {
	h := newLoginBruteForceHandler(t)
	for i := 0; i < cap(h.passport.passwordWork); i++ {
		h.passport.passwordWork <- struct{}{}
	}
	correct := `{"email":"brute@example.com","password":"correct horse battery"}`
	for i := 0; i < bruteforce.MaxAttempts+1; i++ {
		busy := httptest.NewRecorder()
		h.ServeHTTP(busy, loginRequest(correct))
		if busy.Code != http.StatusServiceUnavailable || busy.Header().Get("Retry-After") == "" {
			t.Fatalf("saturated attempt %d status = %d retry-after=%q, want 503 with Retry-After", i, busy.Code, busy.Header().Get("Retry-After"))
		}
	}
	for i := 0; i < cap(h.passport.passwordWork); i++ {
		<-h.passport.passwordWork
	}
	ok := httptest.NewRecorder()
	h.ServeHTTP(ok, loginRequest(correct))
	if ok.Code != http.StatusOK {
		t.Fatalf("login after saturation status = %d, want 200 (saturation must not ban)", ok.Code)
	}
}

func TestLoginFloodIsThrottledBeforeArgon2(t *testing.T) {
	h := newLoginBruteForceHandler(t)
	for i := 0; i < cap(h.passport.passwordWork); i++ {
		h.passport.passwordWork <- struct{}{}
	}
	correct := `{"email":"brute@example.com","password":"correct horse battery"}`
	for i := 0; i < passwordAttemptLimit; i++ {
		busy := httptest.NewRecorder()
		h.ServeHTTP(busy, loginRequest(correct))
		if busy.Code != http.StatusServiceUnavailable {
			t.Fatalf("attempt %d status = %d, want 503 while saturated", i, busy.Code)
		}
	}
	for i := 0; i < cap(h.passport.passwordWork); i++ {
		<-h.passport.passwordWork
	}
	throttled := httptest.NewRecorder()
	h.ServeHTTP(throttled, loginRequest(correct))
	if throttled.Code != http.StatusTooManyRequests || throttled.Header().Get("Retry-After") == "" {
		t.Fatalf("attempt past the per-network limit status = %d retry-after=%q, want 429", throttled.Code, throttled.Header().Get("Retry-After"))
	}
	other := loginRequest(correct)
	other.RemoteAddr = "198.51.100.20:4242"
	ok := httptest.NewRecorder()
	h.ServeHTTP(ok, other)
	if ok.Code != http.StatusOK {
		t.Fatalf("another network status = %d, want 200", ok.Code)
	}
}

func TestLoginLocksAccountAcrossNetworks(t *testing.T) {
	h := newLoginBruteForceHandler(t)
	h.signIn.accounts = bruteforce.NewWithPolicy(accountLockMaxFailures, accountLockDuration)
	t.Cleanup(h.signIn.accounts.Stop)
	attempt := func(login, password string, network int) int {
		request := loginRequest(fmt.Sprintf(`{"email":%q,"password":%q}`, login, password))
		request.RemoteAddr = fmt.Sprintf("198.51.%d.1:4242", network)
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, request)
		return recorder.Code
	}
	// Each network stays below its own IP ban; only the account limit trips.
	for i := 0; i < accountLockMaxFailures; i++ {
		if code := attempt("Brute@Example.com", "wrong password", i/(bruteforce.MaxAttempts-1)); code != http.StatusUnauthorized {
			t.Fatalf("distributed failure %d status = %d, want 401", i, code)
		}
	}
	if code := attempt("brute@example.com", "correct horse battery", 99); code != http.StatusTooManyRequests {
		t.Fatalf("correct password on a locked account status = %d, want 429", code)
	}
	for i := 0; i < accountLockMaxFailures; i++ {
		attempt("nobody@example.com", "wrong password", 50+i/(bruteforce.MaxAttempts-1))
	}
	if code := attempt("nobody@example.com", "wrong password", 98); code != http.StatusTooManyRequests {
		t.Fatalf("unknown login status = %d, want 429 so lockouts do not reveal which accounts exist", code)
	}
}

func TestLoginRateLimitClearsOnSuccess(t *testing.T) {
	h := newLoginBruteForceHandler(t)
	for i := 0; i < bruteforce.MaxAttempts-1; i++ {
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, loginRequest(`{"email":"brute@example.com","password":"wrong password"}`))
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d", i, recorder.Code)
		}
	}
	ok := httptest.NewRecorder()
	h.ServeHTTP(ok, loginRequest(`{"email":"brute@example.com","password":"correct horse battery"}`))
	if ok.Code != http.StatusOK {
		t.Fatalf("valid login status = %d body=%s", ok.Code, ok.Body.String())
	}
	for i := 0; i < bruteforce.MaxAttempts-1; i++ {
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, loginRequest(`{"email":"brute@example.com","password":"wrong password"}`))
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("post-success attempt %d status = %d", i, recorder.Code)
		}
	}
	final := httptest.NewRecorder()
	h.ServeHTTP(final, loginRequest(`{"email":"brute@example.com","password":"correct horse battery"}`))
	if final.Code != http.StatusOK {
		t.Fatalf("login after counter reset status = %d", final.Code)
	}
}

func TestClientCredentialLimitAndLabel(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	s := testUsageStore(t)
	p, err := newPassportStore(s.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.createClient("p1", "", nil); err == nil {
		t.Fatal("empty label accepted")
	}
	for i := 0; i < 20; i++ {
		if _, err = p.createClient("p1", "machine", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = p.createClient("p1", "too many", nil); err == nil {
		t.Fatal("limit not enforced")
	}
}

func newPassportWithTwoMembers(t *testing.T) (*PassportStore, *Principal, *Principal) {
	t.Helper()
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	var members []*Principal
	for _, name := range []string{"alpha@example.com", "beta@example.com"} {
		onboarding, err := passport.createMemberLink("operator", name, name, "onboard")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := passport.redeemMemberLink(onboarding.Token, "correct horse battery"); err != nil {
			t.Fatal(err)
		}
		members = append(members, passport.byEmail(name))
	}
	return passport, members[0], members[1]
}

func TestGuestPassesAreScopedToOwner(t *testing.T) {
	passport, alpha, beta := newPassportWithTwoMembers(t)
	expires := time.Now().Add(24 * time.Hour)
	guest, _, _, _, err := passport.createGuest(alpha.ID, "Alpha friend", "Al", &expires)
	if err != nil {
		t.Fatal(err)
	}

	betaPasses, err := passport.listPasses(beta)
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range betaPasses {
		if view.ID == guest.ID {
			t.Fatal("member saw another member's pass link")
		}
	}
	alphaPasses, err := passport.listPasses(alpha)
	if err != nil {
		t.Fatal(err)
	}
	if len(alphaPasses) != 1 || alphaPasses[0].ID != guest.ID {
		t.Fatalf("owner pass view = %+v", alphaPasses)
	}
	if alphaPasses[0].Link == "" || alphaPasses[0].Link == "/join#" {
		t.Fatalf("owner link missing: %+v", alphaPasses[0])
	}

	future := time.Now().Add(time.Hour)
	if _, err := passport.updateGuestPass(beta, guest.ID, "hijacked", "H", &future); err == nil {
		t.Fatal("another member updated the pass")
	}
	if _, err := passport.setGuestPassStatus(beta, guest.ID, false); err == nil {
		t.Fatal("another member revoked the pass")
	}
	if _, err := passport.rotateGuestLink(beta, guest.ID); err == nil {
		t.Fatal("another member rotated the pass link")
	}
	if _, err := passport.updateGuestPass(alpha, guest.ID, "renamed", "Al", &future); err != nil {
		t.Fatalf("owner update failed: %v", err)
	}
}

func TestJoinRateLimitsRepeatedFailures(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	t.Setenv("POOL_JWT_SECRET", "test-jwt-secret-join")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, token, err := passport.createGuest("operator", "join guest", "J", nil)
	if err != nil {
		t.Fatal(err)
	}
	tracker := bruteforce.New()
	t.Cleanup(tracker.Stop)
	h := &proxyHandler{cfg: &config{}, passport: passport, bruteForce: tracker, metrics: newMetrics()}

	body := func(token string) *http.Request {
		request := httptest.NewRequest(http.MethodPost, "/api/auth/join", strings.NewReader(`{"token":"`+token+`"}`))
		request.Header.Set("Content-Type", "application/json")
		return request
	}
	for i := 0; i < bruteforce.MaxAttempts; i++ {
		recorder := httptest.NewRecorder()
		h.handleJoin(recorder, body(fmt.Sprintf("wrong-token-%d", i)))
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("attempt %d status = %d", i, recorder.Code)
		}
	}
	banned := httptest.NewRecorder()
	h.handleJoin(banned, body(token))
	if banned.Code != http.StatusTooManyRequests {
		t.Fatalf("valid join after failures status = %d, want 429", banned.Code)
	}
}

func TestRedeemJoinRejectsExpiredPrincipal(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * time.Minute)
	guest, link, _, token, err := passport.createGuest("operator", "expired guest", "Exp", nil)
	if err != nil {
		t.Fatal(err)
	}
	guest.ExpiresAt = &past
	if err := passport.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket([]byte(bucketPrincipals)), guest.ID, guest)
	}); err != nil {
		t.Fatal(err)
	}
	passport.mu.Lock()
	passport.principals[guest.ID] = guest
	passport.mu.Unlock()

	if _, _, _, err := passport.redeemJoin(token); err == nil {
		t.Fatal("redeemJoin should fail when principal is expired")
	}
	_ = link
}

func TestJoinSwitchDoesNotPromptForRevokedOrExpiredLink(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	t.Setenv("POOL_JWT_SECRET", "test-jwt-secret-join-switch")
	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}

	operator := insertTestPrincipal(t, passport, "operator-1", PrincipalOperator, "operator", "operator@pool.local")
	memberSession, memberCsrf, err := passport.createSession(operator.ID)
	if err != nil {
		t.Fatal(err)
	}

	guestRevoked, _, _, tokenRevoked, err := passport.createGuest(operator.ID, "Revoked Guest", "Rev", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := passport.setGuestPassStatus(operator, guestRevoked.ID, false); err != nil {
		t.Fatal(err)
	}

	past := time.Now().Add(-time.Hour)
	_, _, _, tokenExpired, err := passport.createGuest(operator.ID, "Expired Guest", "Exp", &past)
	if err != nil {
		t.Fatal(err)
	}

	h := &proxyHandler{cfg: &config{}, passport: passport, metrics: newMetrics()}

	body := func(token string) *http.Request {
		request := httptest.NewRequest(http.MethodPost, "/api/auth/join", strings.NewReader(`{"token":"`+token+`"}`))
		request.Header.Set("Content-Type", "application/json")
		request.AddCookie(&http.Cookie{Name: "pool_session", Value: memberSession})
		request.AddCookie(&http.Cookie{Name: "pool_csrf", Value: memberCsrf})
		request.Header.Set("X-CSRF-Token", memberCsrf)
		return request
	}

	recRevoked := httptest.NewRecorder()
	h.handleJoin(recRevoked, body(tokenRevoked))
	if recRevoked.Code != http.StatusNotFound {
		t.Fatalf("revoked pass join status = %d, want 404: %s", recRevoked.Code, recRevoked.Body.String())
	}
	if strings.Contains(recRevoked.Body.String(), "switch_required") {
		t.Fatalf("revoked pass should not prompt switch_required, body=%s", recRevoked.Body.String())
	}

	recExpired := httptest.NewRecorder()
	h.handleJoin(recExpired, body(tokenExpired))
	if recExpired.Code != http.StatusNotFound {
		t.Fatalf("expired pass join status = %d, want 404: %s", recExpired.Code, recExpired.Body.String())
	}
	if strings.Contains(recExpired.Body.String(), "switch_required") {
		t.Fatalf("expired pass should not prompt switch_required, body=%s", recExpired.Body.String())
	}
}

func TestCredentialCutoffInvalidatesEveryEnvelope(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	s := testUsageStore(t)
	p, err := newPassportStore(s.db)
	if err != nil {
		t.Fatal(err)
	}
	principal, _, client, _, err := p.createGuest("operator", "Dave from climbing", "Dave", nil)
	if err != nil {
		t.Fatal(err)
	}
	identity := poolid.Join(principal.ID, client.ID)
	oldUser := &PoolUser{ID: identity, Email: "dave@pool.local", PlanType: "pro", CreatedAt: time.Now()}
	oldCodex, err := generateCodexAuth("test-jwt-secret", oldUser)
	if err != nil {
		t.Fatal(err)
	}
	oldGemini, err := generateGeminiAuth("test-jwt-secret", oldUser)
	if err != nil {
		t.Fatal(err)
	}
	oldGeminiKey := generateGeminiAPIKey("test-jwt-secret", oldUser)
	oldClaude, err := generateClaudeAuth("test-jwt-secret", oldUser)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = p.setPrincipalStatus("operator", principal.ID, PrincipalSuspended); err != nil {
		t.Fatal(err)
	}
	if _, err = p.setPrincipalStatus("operator", principal.ID, PrincipalActive); err != nil {
		t.Fatal(err)
	}

	assertDenied := func(name, parsedIdentity string, issuedAt time.Time, parsed bool) {
		t.Helper()
		if !parsed {
			t.Fatalf("%s credential did not parse", name)
		}
		if _, _, ok := p.authorizeIssuedCredential(parsedIdentity, issuedAt); ok {
			t.Fatalf("%s credential issued before cutoff was accepted", name)
		}
	}
	id, at, ok := pooltoken.ParseBearer("test-jwt-secret", "Bearer "+oldCodex.Tokens.AccessToken)
	assertDenied("codex", id, at, ok)
	id, at, ok = pooltoken.ParseGeminiOAuthToken("test-jwt-secret", oldGemini.AccessToken)
	assertDenied("gemini oauth", id, at, ok)
	id, at, ok = pooltoken.ParseGeminiAPIKey("test-jwt-secret", oldGeminiKey)
	assertDenied("gemini api key", id, at, ok)
	id, at, ok = pooltoken.ParseClaudeToken("test-jwt-secret", oldClaude.AccessToken)
	assertDenied("claude", id, at, ok)

	pr, activeClient, ok := p.credentialState(identity)
	if !ok {
		t.Fatal("restored credential is not active")
	}
	newUser := &PoolUser{ID: identity, Email: "dave@pool.local", PlanType: "pro", CreatedAt: time.Now(), credentialIssuedAt: pr.CredentialsValidAfter}
	if activeClient.ValidAfter.After(newUser.credentialIssuedAt) {
		newUser.credentialIssuedAt = activeClient.ValidAfter
	}
	newCodex, err := generateCodexAuth("test-jwt-secret", newUser)
	if err != nil {
		t.Fatal(err)
	}
	id, at, ok = pooltoken.ParseBearer("test-jwt-secret", "Bearer "+newCodex.Tokens.AccessToken)
	if !ok {
		t.Fatal("fresh credential did not parse")
	}
	if _, _, allowed := p.authorizeIssuedCredential(id, at); !allowed {
		t.Fatal("fresh credential issued at cutoff was rejected")
	}
}

func TestSignedRefreshCutoffsAndLegacyRefreshRejected(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	s := testUsageStore(t)
	p, err := newPassportStore(s.db)
	if err != nil {
		t.Fatal(err)
	}
	principal, _, client, _, err := p.createGuest("operator", "Taylor", "Taylor", nil)
	if err != nil {
		t.Fatal(err)
	}
	identity := poolid.Join(principal.ID, client.ID)
	legacy := "poolrt_" + identity + "_legacy"
	if _, _, _, ok := pooltoken.ParseRefreshToken("test-jwt-secret", legacy); ok {
		t.Fatal("legacy unsigned refresh token was accepted")
	}
	old := pooltoken.NewRefreshToken("test-jwt-secret", identity, time.Now().UTC())
	if _, err = p.setPrincipalStatus("operator", principal.ID, PrincipalSuspended); err != nil {
		t.Fatal(err)
	}
	if _, err = p.setPrincipalStatus("operator", principal.ID, PrincipalActive); err != nil {
		t.Fatal(err)
	}
	parsedIdentity, issuedAt, signed, ok := pooltoken.ParseRefreshToken("test-jwt-secret", old)
	if !ok || !signed {
		t.Fatal("signed refresh token did not parse")
	}
	if _, _, allowed := p.authorizeIssuedCredential(parsedIdentity, issuedAt); allowed {
		t.Fatal("signed refresh survived cutoff")
	}
}

func TestDuckAnalyticsOutboxDrain(t *testing.T) {
	s := testUsageStore(t)
	d, err := newDuckAnalytics(filepath.Join(t.TempDir(), "usage.duckdb"), s.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	ru := RequestUsage{Timestamp: time.Now(), AccountID: "a", AccountType: AccountTypeCodex, UserID: "p1", ClientCredentialID: "mac", ProxyRequestID: "req-1", InputTokens: 10, OutputTokens: 5, BillableTokens: 15, Model: "gpt-test"}
	if err = s.recordWithCost(ru, 0.25); err != nil {
		t.Fatal(err)
	}
	d.Notify()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := d.UserHourly(context.Background(), "p1", time.Now().Add(-time.Hour))
		if err == nil && len(rows) == 1 {
			if rows[0].ClientCredentialID != "mac" || rows[0].BillableTokens != 15 {
				t.Fatalf("row=%+v", rows[0])
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("fact not drained")
}

func TestConsoleUsageHoursFollowsQuery(t *testing.T) {
	request, err := http.NewRequest(http.MethodGet, "/api/console/principals/member/usage?hours=24", nil)
	if err != nil {
		t.Fatal(err)
	}

	if got := consoleUsageHours(request); got != 24 {
		t.Fatalf("hours = %d, want 24", got)
	}
}
