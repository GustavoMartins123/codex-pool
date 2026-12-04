package pooltoken

import (
	"strings"
	"testing"
	"time"
)

const formatSecret = "format-secret-key-1234567890"

func TestRefreshTokenRoundTrip(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0).UTC()
	token := NewRefreshToken(formatSecret, "alice-c-laptop", issued)
	if !strings.HasPrefix(token, "poolrt_alice-c-laptop_1800000000_") {
		t.Fatalf("token = %q", token)
	}
	identity, issuedAt, signed, ok := ParseRefreshToken(formatSecret, token)
	if !ok || !signed || identity != "alice-c-laptop" || !issuedAt.Equal(issued) {
		t.Fatalf("parse = (%q, %v, %v, %v)", identity, issuedAt, signed, ok)
	}
	if _, _, _, ok := ParseRefreshToken("other-secret", token); ok {
		t.Fatal("refresh token accepted under another secret")
	}
	if _, _, _, ok := ParseRefreshToken("", token); ok {
		t.Fatal("refresh token accepted without a secret")
	}
	if _, _, _, ok := ParseRefreshToken(formatSecret, token+"0"); ok {
		t.Fatal("tampered refresh token accepted")
	}
}

func TestGeminiAPIKeyRoundTrip(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0).UTC()
	key := NewGeminiAPIKey(formatSecret, "alice-c-laptop", issued)
	if !strings.HasPrefix(key, "AIzaSy-pool-alice-c-laptop.1800000000.") {
		t.Fatalf("key = %q", key)
	}
	identity, issuedAt, ok := ParseGeminiAPIKey(formatSecret, key)
	if !ok || identity != "alice-c-laptop" || !issuedAt.Equal(issued) {
		t.Fatalf("parse = (%q, %v, %v)", identity, issuedAt, ok)
	}
	if _, _, ok := ParseGeminiAPIKey("other-secret", key); ok {
		t.Fatal("API key accepted under another secret")
	}
}

func TestGeminiOAuthTokenRoundTrip(t *testing.T) {
	issued := time.Now().UTC().Truncate(time.Second)
	token := NewGeminiOAuthToken(formatSecret, "alice-c-laptop", issued, issued.Add(time.Hour))
	if !strings.HasPrefix(token, "ya29.pool-") {
		t.Fatalf("token = %q", token)
	}
	identity, issuedAt, ok := ParseGeminiOAuthToken(formatSecret, token)
	if !ok || identity != "alice-c-laptop" || !issuedAt.Equal(issued) {
		t.Fatalf("parse = (%q, %v, %v)", identity, issuedAt, ok)
	}
	if _, _, ok := ParseGeminiOAuthToken("other-secret", token); ok {
		t.Fatal("OAuth token accepted under another secret")
	}
	expired := NewGeminiOAuthToken(formatSecret, "alice-c-laptop", issued.Add(-2*time.Hour), issued.Add(-time.Hour))
	if _, _, ok := ParseGeminiOAuthToken(formatSecret, expired); ok {
		t.Fatal("expired OAuth token accepted")
	}
}

func TestGeminiOAuthTokenRejectsOversizedAndUnderscoreFloods(t *testing.T) {
	issued := time.Now().UTC().Truncate(time.Second)
	// Identities may contain underscores; the fixed signature split must still parse them.
	token := NewGeminiOAuthToken(formatSecret, "alice_c_laptop", issued, issued.Add(time.Hour))
	if identity, _, ok := ParseGeminiOAuthToken(formatSecret, token); !ok || identity != "alice_c_laptop" {
		t.Fatalf("parse = (%q, %v)", identity, ok)
	}
	for name, attack := range map[string]string{
		"1 MiB of underscores": "ya29.pool-" + strings.Repeat("_", 1<<20),
		"just over the cap":    "ya29.pool-" + strings.Repeat("_", maxGeminiOAuthTokenLen),
		"underscores at cap":   "ya29.pool-" + strings.Repeat("_", maxGeminiOAuthTokenLen-len("ya29.pool-")),
		"no separator":         "ya29.pool-" + strings.Repeat("a", 200),
	} {
		started := time.Now()
		if _, _, ok := ParseGeminiOAuthToken(formatSecret, attack); ok {
			t.Fatalf("%s: accepted", name)
		}
		if elapsed := time.Since(started); elapsed > 50*time.Millisecond {
			t.Fatalf("%s: rejection took %v", name, elapsed)
		}
	}
}

func TestClaudeTokenRoundTrip(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0).UTC()
	token := NewClaudeToken(formatSecret, "alice-c-laptop", issued)
	if !strings.HasPrefix(token, ClaudeTokenPrefix) {
		t.Fatalf("token = %q", token)
	}
	identity, issuedAt, ok := ParseClaudeToken(formatSecret, token)
	if !ok || identity != "alice-c-laptop" || !issuedAt.Equal(issued) {
		t.Fatalf("parse = (%q, %v, %v)", identity, issuedAt, ok)
	}
	if _, _, ok := ParseClaudeToken("other-secret", token); ok {
		t.Fatal("Claude token accepted under another secret")
	}
}
