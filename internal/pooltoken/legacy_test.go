package pooltoken

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// The legacy minters reproduce the version 1 formats exactly as the pool
// issued them before version 2, so the tests verify real old tokens.

func legacyMAC(secret, data string) []byte {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(data))
	return h.Sum(nil)
}

func legacyJWT(secret string, claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(claims)
	input := header + "." + base64.RawURLEncoding.EncodeToString(payloadBytes)
	return input + "." + base64.RawURLEncoding.EncodeToString(legacyMAC(secret, input))
}

func legacyRefreshToken(secret, identity string, issued time.Time) string {
	payload := fmt.Sprintf("%s|%d|%s", identity, issued.Unix(), "00112233445566778899aabbccddeeff")
	return fmt.Sprintf("poolrt_%s_%d_%s_%s", identity, issued.Unix(), "00112233445566778899aabbccddeeff", hex.EncodeToString(legacyMAC(secret, payload)))
}

func legacyGeminiOAuthToken(secret, identity string, issued, expires time.Time) string {
	payload, _ := json.Marshal(map[string]any{"user_id": identity, "exp": expires.Unix(), "iat": issued.Unix()})
	return "ya29.pool-" + base64.RawURLEncoding.EncodeToString(payload) + "_" + base64.RawURLEncoding.EncodeToString(legacyMAC(secret, string(payload)))
}

func legacyGeminiAPIKey(secret, identity string, issued time.Time) string {
	payload := fmt.Sprintf("%s.%d", identity, issued.Unix())
	return GeminiAPIKeyPrefix + payload + "." + base64.RawURLEncoding.EncodeToString(legacyMAC(secret, payload))[:16]
}

func legacyClaudeToken(secret, identity string, issued time.Time) string {
	payload := fmt.Sprintf("%s.%d", identity, issued.Unix())
	return ClaudeTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(payload+"."+hex.EncodeToString(legacyMAC(secret, payload))[:16]))
}

// withPolicy installs a policy for one test and restores the previous one.
func withPolicy(t *testing.T, p Policy) {
	t.Helper()
	previous := currentPolicy.Load()
	SetPolicy(p)
	t.Cleanup(func() { currentPolicy.Store(previous) })
}

type legacyCase struct {
	kind  string
	token func(secret string) string
	parse func(secret, token string) (string, bool)
}

func legacyCases() []legacyCase {
	issued := time.Now().UTC().Truncate(time.Second)
	const id = "alice-c-laptop"
	return []legacyCase{
		{KindJWT, func(s string) string {
			return "Bearer " + legacyJWT(s, map[string]any{"iss": "https://auth.openai.com", "sub": "pool|" + id, "iat": issued.Unix(), "exp": issued.Add(time.Hour).Unix()})
		}, func(s, tok string) (string, bool) { got, _, ok := ParseBearer(s, tok); return got, ok }},
		{KindRefresh, func(s string) string { return legacyRefreshToken(s, id, issued) }, func(s, tok string) (string, bool) {
			got, _, _, ok := ParseRefreshToken(s, tok)
			return got, ok
		}},
		{KindGeminiOAuth, func(s string) string { return legacyGeminiOAuthToken(s, id, issued, issued.Add(time.Hour)) }, func(s, tok string) (string, bool) {
			got, _, ok := ParseGeminiOAuthToken(s, tok)
			return got, ok
		}},
		{KindGeminiKey, func(s string) string { return legacyGeminiAPIKey(s, id, issued) }, func(s, tok string) (string, bool) {
			got, _, ok := ParseGeminiAPIKey(s, tok)
			return got, ok
		}},
		{KindClaude, func(s string) string { return legacyClaudeToken(s, id, issued) }, func(s, tok string) (string, bool) {
			got, _, ok := ParseClaudeToken(s, tok)
			return got, ok
		}},
	}
}

func TestLegacyTokensVerifyOnlyInsideTheWindow(t *testing.T) {
	for _, c := range legacyCases() {
		t.Run(c.kind, func(t *testing.T) {
			token := c.token(formatSecret)

			currentPolicy.Store(nil)
			if _, ok := c.parse(formatSecret, token); ok {
				t.Fatal("accepted with no policy installed")
			}

			var mu sync.Mutex
			seen := map[string]string{}
			withPolicy(t, Policy{LegacyUntil: time.Now().Add(time.Hour), OnLegacy: func(kind, identity string) {
				mu.Lock()
				seen[kind] = identity
				mu.Unlock()
			}})
			if got, ok := c.parse(formatSecret, token); !ok || got != "alice-c-laptop" {
				t.Fatalf("legacy token inside the window = (%q, %v)", got, ok)
			}
			if seen[c.kind] != "alice-c-laptop" {
				t.Fatalf("legacy use not reported: %v", seen)
			}
			if _, ok := c.parse("another-secret-0123456789abcdef", token); ok {
				t.Fatal("legacy token accepted under another secret")
			}

			SetPolicy(Policy{LegacyUntil: time.Now().Add(-time.Second)})
			if _, ok := c.parse(formatSecret, token); ok {
				t.Fatal("legacy token accepted after the window closed")
			}
		})
	}
}

func TestVersion2TokensNeverFallBackToTheLegacyKey(t *testing.T) {
	withPolicy(t, Policy{LegacyUntil: time.Now().Add(time.Hour)})
	issued := time.Unix(1_800_000_000, 0).UTC()
	const id = "alice-c-laptop"

	// A version 2 marker with a signature made the version 1 way (raw
	// secret) must fail: the marker selects the derived key alone.
	payload := "v2." + id + ".1800000000"
	forgedClaude := ClaudeTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(payload+"."+hex.EncodeToString(legacyMAC(formatSecret, payload))))
	if _, _, ok := ParseClaudeToken(formatSecret, forgedClaude); ok {
		t.Fatal("Claude v2 marker verified with the raw secret")
	}
	forgedKey := GeminiAPIKeyPrefix + payload + "." + base64.RawURLEncoding.EncodeToString(legacyMAC(formatSecret, payload))
	if _, _, ok := ParseGeminiAPIKey(formatSecret, forgedKey); ok {
		t.Fatal("Gemini key v2 marker verified with the raw secret")
	}
	legacyHeader := legacyJWT(formatSecret, map[string]any{"iss": "https://auth.openai.com", "sub": "pool|" + id})
	parts := strings.Split(legacyHeader, ".")
	v2Header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"pool-v2","typ":"JWT"}`))
	if _, err := ValidateJWT(formatSecret, v2Header+"."+parts[1]+"."+parts[2]); err == nil {
		t.Fatal("JWT with the v2 key ID verified with the raw secret")
	}

	// Truncating a version 2 signature to the old length does not verify.
	full := NewClaudeToken(formatSecret, id, issued)
	data, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(full, ClaudeTokenPrefix))
	fields := strings.Split(string(data), ".")
	truncated := ClaudeTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(strings.Join(fields[:3], ".")+"."+fields[3][:16]))
	if _, _, ok := ParseClaudeToken(formatSecret, truncated); ok {
		t.Fatal("truncated v2 Claude signature accepted")
	}
	// Stripping the marker turns a v2 token into a malformed v1 one.
	stripped := ClaudeTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(strings.Join(fields[1:], ".")))
	if _, _, ok := ParseClaudeToken(formatSecret, stripped); ok {
		t.Fatal("v2 Claude token without its marker accepted as v1")
	}
}

func TestUnknownJWTAlgorithmsAndKeyIDsAreRejected(t *testing.T) {
	withPolicy(t, Policy{LegacyUntil: time.Now().Add(time.Hour)})
	token, err := SignJWT(formatSecret, map[string]any{"iss": "https://auth.openai.com", "sub": "pool|x"})
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	for name, header := range map[string]string{
		"alg none":    `{"alg":"none","kid":"pool-v2"}`,
		"alg HS512":   `{"alg":"HS512","kid":"pool-v2"}`,
		"unknown kid": `{"alg":"HS256","kid":"pool-v3"}`,
	} {
		forged := base64.RawURLEncoding.EncodeToString([]byte(header)) + "." + parts[1] + "." + parts[2]
		if _, err := ValidateJWT(formatSecret, forged); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestEachTokenKindUsesItsOwnKey(t *testing.T) {
	keys := keysFor(formatSecret)
	all := [][]byte{keys.jwt, keys.refresh, keys.geminiOAuth, keys.geminiKey, keys.claude, []byte(formatSecret)}
	for i := range all {
		for j := i + 1; j < len(all); j++ {
			if hmac.Equal(all[i], all[j]) {
				t.Fatalf("keys %d and %d are equal", i, j)
			}
		}
	}
	// A Claude signature over the same payload does not verify as a Gemini
	// API key signature.
	issued := time.Unix(1_800_000_000, 0).UTC()
	claude := NewClaudeToken(formatSecret, "alice-c-laptop", issued)
	data, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(claude, ClaudeTokenPrefix))
	fields := strings.Split(string(data), ".")
	sig, _ := hex.DecodeString(fields[3])
	crossed := GeminiAPIKeyPrefix + strings.Join(fields[:3], ".") + "." + base64.RawURLEncoding.EncodeToString(sig)
	if _, _, ok := ParseGeminiAPIKey(formatSecret, crossed); ok {
		t.Fatal("a Claude signature verified as a Gemini API key")
	}
}

func TestVersion2SignaturesAreFullLength(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0).UTC()
	key := NewGeminiAPIKey(formatSecret, "alice-c-laptop", issued)
	sig, err := base64.RawURLEncoding.DecodeString(key[strings.LastIndex(key, ".")+1:])
	if err != nil || len(sig) != sha256.Size {
		t.Fatalf("Gemini key signature is %d bytes", len(sig))
	}
	data, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(NewClaudeToken(formatSecret, "alice-c-laptop", issued), ClaudeTokenPrefix))
	fields := strings.Split(string(data), ".")
	if raw, err := hex.DecodeString(fields[3]); err != nil || len(raw) != sha256.Size {
		t.Fatalf("Claude signature is %d bytes", len(raw))
	}
}
