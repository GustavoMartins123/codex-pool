package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/pooltoken"
)

func TestLegacyTokenWindowStartsOnceAndPersists(t *testing.T) {
	store := testUsageStore(t)
	first := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	start, err := legacyTokenWindowStart(store.db, first)
	if err != nil || !start.Equal(first) {
		t.Fatalf("start = %v, %v", start, err)
	}
	// A later boot keeps the original start, so restarts never extend the
	// window.
	again, err := legacyTokenWindowStart(store.db, first.Add(10*24*time.Hour))
	if err != nil || !again.Equal(first) {
		t.Fatalf("restart moved the window start to %v (%v)", again, err)
	}
}

func TestLegacyTokensUntilBoundsTheWindow(t *testing.T) {
	start := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	for raw, want := range map[string]time.Time{
		"":                     start.Add(defaultLegacyTokenWindow),
		"off":                  {},
		"OFF":                  {},
		"2027-01-10":           time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC),
		"2027-01-10T08:00:00Z": time.Date(2027, 1, 10, 8, 0, 0, 0, time.UTC),
	} {
		got, err := legacyTokensUntil(raw, start)
		if err != nil || !got.Equal(want) {
			t.Errorf("%q = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"2028-01-01", "forever", "30d"} {
		if _, err := legacyTokensUntil(raw, start); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
}

func TestInstalledPolicyClosesTheLegacyWindow(t *testing.T) {
	store := testUsageStore(t)
	t.Cleanup(func() { pooltoken.SetPolicy(pooltoken.Policy{}) })
	now := time.Now()
	until, err := installPoolTokenPolicy(store.db, "", now)
	if err != nil || !pooltoken.LegacyAccepted(now) || !until.After(now) {
		t.Fatalf("default window not open: %v %v", until, err)
	}
	if _, err := installPoolTokenPolicy(store.db, "off", now); err != nil || pooltoken.LegacyAccepted(now) {
		t.Fatalf("off left the window open: %v", err)
	}
}

func TestLegacyTokenLogNamesTheClientOnceADay(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	var lines []string
	output := captureLog(t)
	l := &legacyTokenLog{last: map[string]time.Time{}, now: func() time.Time { return now }}
	l.note(pooltoken.KindClaude, "alice-c-laptop")
	l.note(pooltoken.KindClaude, "alice-c-laptop")
	now = now.Add(25 * time.Hour)
	l.note(pooltoken.KindClaude, "alice-c-laptop")
	logs := output()
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if strings.Contains(line, "alice-c-laptop") {
			lines = append(lines, line)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("logged %d times, want 2:\n%s", len(lines), logs)
	}
}

// legacyClaudeTokenForTest builds a Claude token exactly as version 1 servers
// issued it: the raw secret and a 64-bit signature.
func legacyClaudeTokenForTest(secret, identity string, issued time.Time) string {
	payload := identity + "." + strconv.FormatInt(issued.Unix(), 10)
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(payload))
	return pooltoken.ClaudeTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(payload+"."+hex.EncodeToString(h.Sum(nil))[:16]))
}

func TestLegacyTokensKeepTheSameAuthorization(t *testing.T) {
	p, _ := ownershipFixture(t)
	t.Cleanup(func() { pooltoken.SetPolicy(pooltoken.Policy{}) })
	const secret = "legacy-window-secret-0123456789abcdef"
	client, err := p.createClient("alice", "laptop", nil)
	if err != nil {
		t.Fatal(err)
	}
	identity := "alice-c-" + client.ID
	issued := time.Now().Add(time.Second)
	authorize := func(token string) bool {
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		r.Header.Set("X-Api-Key", token)
		got, issuedAt, _, ok := parsePoolCredentialRequest(r, secret)
		if !ok || got != identity {
			return false
		}
		_, _, allowed := p.authorizeIssuedCredential(got, issuedAt)
		return allowed
	}
	legacy := legacyClaudeTokenForTest(secret, identity, issued)
	current := pooltoken.NewClaudeToken(secret, identity, issued)

	pooltoken.SetPolicy(pooltoken.Policy{LegacyUntil: time.Now().Add(time.Hour)})
	if !authorize(legacy) || !authorize(current) {
		t.Fatal("tokens inside the legacy window should authorize")
	}
	// Revoking the client stops its legacy token as it stops a new one.
	if err := p.revokeClient("alice", "alice", client.ID); err != nil {
		t.Fatal(err)
	}
	if authorize(legacy) || authorize(current) {
		t.Fatal("a revoked client's token still authorizes")
	}

	other, err := p.createClient("alice", "desk", nil)
	if err != nil {
		t.Fatal(err)
	}
	identity = "alice-c-" + other.ID
	legacy = legacyClaudeTokenForTest(secret, identity, issued)
	pooltoken.SetPolicy(pooltoken.Policy{LegacyUntil: time.Now().Add(-time.Second)})
	if authorize(legacy) {
		t.Fatal("a legacy token authorized after the window closed")
	}
	if !authorize(pooltoken.NewClaudeToken(secret, identity, issued)) {
		t.Fatal("a version 2 token stopped authorizing when the legacy window closed")
	}
}

func TestPreviousJWTSecretVerifiesOnlyUntilItsDeadline(t *testing.T) {
	const current = "c1d2e3f4a5b6978866554433221100ffeeddccbbaa99887766554433221100aa"
	const previous = "0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9"
	issued := time.Now()
	old := pooltoken.NewClaudeToken(previous, "alice-c-laptop", issued)
	request := func(token string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		r.Header.Set("X-Api-Key", token)
		return r
	}

	open := passportConfig{jwtSecret: current, jwtPreviousSecret: previous, jwtPreviousUntil: time.Now().Add(time.Hour).Format(time.RFC3339)}
	if got, _, _, ok := parsePoolCredentialRequest(request(old), open.verifySecrets(time.Now())...); !ok || got != "alice-c-laptop" {
		t.Fatal("a token from the previous secret failed inside its window")
	}
	if _, _, _, ok := parsePoolCredentialRequest(request(old), open.verifySecrets(time.Now().Add(2*time.Hour))...); ok {
		t.Fatal("the previous secret verified after its deadline")
	}
	if _, _, _, ok := parsePoolCredentialRequest(request(old), passportConfig{jwtSecret: current}.verifySecrets(time.Now())...); ok {
		t.Fatal("a token from a replaced secret verified with no previous secret configured")
	}

	for name, cfg := range map[string]passportConfig{
		"no deadline":  {jwtSecret: current, jwtPreviousSecret: previous},
		"too far":      {jwtSecret: current, jwtPreviousSecret: previous, jwtPreviousUntil: time.Now().Add(200 * 24 * time.Hour).Format("2006-01-02")},
		"same secret":  {jwtSecret: current, jwtPreviousSecret: current, jwtPreviousUntil: time.Now().Add(time.Hour).Format(time.RFC3339)},
		"bad deadline": {jwtSecret: current, jwtPreviousSecret: previous, jwtPreviousUntil: "next week"},
	} {
		t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "")
		t.Setenv("POOL_CREDENTIAL_KEY", "")
		if err := validateSecretStrength(&config{passport: cfg}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
