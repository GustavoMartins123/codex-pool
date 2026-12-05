// Package pooltoken mints and verifies the credentials the pool hands to its
// clients: HS256 JWTs, refresh tokens, and the Gemini and Claude token
// formats that client CLIs accept locally. Every token is bound to a pool
// identity and signed with the pool's JWT secret.
package pooltoken

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// hmacSign creates an HMAC-SHA256 signature for arbitrary data.
func hmacSign(secret string, data []byte) []byte {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(data)
	return h.Sum(nil)
}

// SignJWT signs claims as an HS256 JWT.
func SignJWT(secret string, claims map[string]any) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	signingInput := header + "." + payload

	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(signingInput))
	signature := base64.RawURLEncoding.EncodeToString(h.Sum(nil))

	return signingInput + "." + signature, nil
}

// ValidateJWT checks if a JWT was signed with our secret and returns the claims.
func ValidateJWT(secret, token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid JWT format")
	}

	signingInput := parts[0] + "." + parts[1]
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(signingInput))
	expectedSig := base64.RawURLEncoding.EncodeToString(h.Sum(nil))

	if !hmac.Equal([]byte(expectedSig), []byte(parts[2])) {
		return nil, fmt.Errorf("invalid signature")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}

	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, err
	}

	// Check expiry
	if exp, ok := claims["exp"].(float64); ok {
		if int64(exp) < time.Now().Unix() {
			return nil, fmt.Errorf("token expired")
		}
	}

	return claims, nil
}

// ParseBearer checks if the Authorization header contains a pool user JWT
// and returns its composite principal/client identity and signed issue time.
func ParseBearer(secret, authHeader string) (string, time.Time, bool) {
	if secret == "" || !strings.HasPrefix(authHeader, "Bearer ") {
		return "", time.Time{}, false
	}
	claims, err := ValidateJWT(secret, strings.TrimPrefix(authHeader, "Bearer "))
	if err != nil {
		return "", time.Time{}, false
	}
	iss, ok := claims["iss"].(string)
	if !ok || (iss != "https://auth.openai.com" && iss != "https://accounts.google.com" && iss != "https://auth.anthropic.com") {
		return "", time.Time{}, false
	}
	sub, ok := claims["sub"].(string)
	if !ok || !strings.HasPrefix(sub, "pool|") {
		return "", time.Time{}, false
	}
	iat, _ := claims["iat"].(float64)
	issuedAt := time.Time{}
	if iat > 0 {
		issuedAt = time.Unix(int64(iat), 0).UTC()
	}
	return strings.TrimPrefix(sub, "pool|"), issuedAt, true
}

// NewRefreshToken mints a signed pool refresh token for identity.
func NewRefreshToken(secret, identity string, issuedAt time.Time) string {
	nonce := randomHex(16)
	issuedUnix := issuedAt.Unix()
	payload := fmt.Sprintf("%s|%d|%s", identity, issuedUnix, nonce)
	signature := hex.EncodeToString(hmacSign(secret, []byte(payload)))
	return fmt.Sprintf("poolrt_%s_%d_%s_%s", identity, issuedUnix, nonce, signature)
}

// ParseRefreshToken verifies a pool refresh token and returns its identity
// and issue time.
func ParseRefreshToken(secret, token string) (identity string, issuedAt time.Time, signed, ok bool) {
	if secret == "" || !strings.HasPrefix(token, "poolrt_") {
		return "", time.Time{}, false, false
	}
	parts := strings.Split(strings.TrimPrefix(token, "poolrt_"), "_")
	if len(parts) != 4 || parts[0] == "" || parts[2] == "" || parts[3] == "" {
		return "", time.Time{}, false, false
	}
	issuedUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || issuedUnix <= 0 {
		return "", time.Time{}, false, false
	}
	payload := fmt.Sprintf("%s|%d|%s", parts[0], issuedUnix, parts[2])
	provided, err := hex.DecodeString(parts[3])
	if err != nil || !hmac.Equal(hmacSign(secret, []byte(payload)), provided) {
		return "", time.Time{}, false, false
	}
	return parts[0], time.Unix(issuedUnix, 0).UTC(), true, true
}

// NewGeminiOAuthToken creates a Google-like access token
// (ya29.pool-<base64 payload>_<base64 signature>). The format passes the
// Gemini CLI's local validation while staying verifiable by the pool.
func NewGeminiOAuthToken(secret, identity string, issuedAt, expiresAt time.Time) string {
	payloadBytes, _ := json.Marshal(map[string]any{
		"user_id": identity,
		"exp":     expiresAt.Unix(),
		"iat":     issuedAt.Unix(),
	})
	sig := hmacSign(secret, payloadBytes)
	return fmt.Sprintf("ya29.pool-%s_%s", base64.RawURLEncoding.EncodeToString(payloadBytes), base64.RawURLEncoding.EncodeToString(sig))
}

// ParseGeminiOAuthToken checks a pool-generated Gemini OAuth token and
// returns its composite principal/client identity and signed issue time.
func ParseGeminiOAuthToken(secret, token string) (string, time.Time, bool) {
	if secret == "" || !strings.HasPrefix(token, "ya29.pool-") {
		return "", time.Time{}, false
	}
	rest := strings.TrimPrefix(token, "ya29.pool-")
	if rest == "" {
		return "", time.Time{}, false
	}
	tryParse := func(payloadB64, sigB64 string) (string, time.Time, bool) {
		payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadB64)
		if err != nil {
			return "", time.Time{}, false
		}
		providedSig, err := base64.RawURLEncoding.DecodeString(sigB64)
		if err != nil || !hmac.Equal(hmacSign(secret, payloadBytes), providedSig) {
			return "", time.Time{}, false
		}
		var payload struct {
			UserID string `json:"user_id"`
			Exp    int64  `json:"exp"`
			IAT    int64  `json:"iat"`
		}
		if json.Unmarshal(payloadBytes, &payload) != nil || payload.UserID == "" || payload.IAT <= 0 {
			return "", time.Time{}, false
		}
		if payload.Exp > 0 && payload.Exp < time.Now().Unix() {
			return "", time.Time{}, false
		}
		return payload.UserID, time.Unix(payload.IAT, 0).UTC(), true
	}
	// Base64url may contain underscores, but the signature is always a
	// SHA-256 HMAC (43 base64url characters), so the separator sits at a fixed
	// distance from the end. Checking every underscore instead costs a decode
	// and an HMAC per position, quadratic in an attacker-chosen header.
	if len(token) > maxGeminiOAuthTokenLen || len(rest) < geminiOAuthSigLen+2 || rest[len(rest)-geminiOAuthSigLen-1] != '_' {
		return "", time.Time{}, false
	}
	return tryParse(rest[:len(rest)-geminiOAuthSigLen-1], rest[len(rest)-geminiOAuthSigLen:])
}

const (
	// geminiOAuthSigLen is the unpadded base64url length of a SHA-256 HMAC.
	geminiOAuthSigLen = 43
	// maxGeminiOAuthTokenLen bounds the header far above any real token, whose
	// payload holds only an identity and two timestamps.
	maxGeminiOAuthTokenLen = 2048
)

// GeminiAPIKeyPrefix starts every pool Gemini API key.
const GeminiAPIKeyPrefix = "AIzaSy-pool-"

// NewGeminiAPIKey creates a pool API key for Gemini CLI in API key mode.
// Format: AIzaSy-pool-<user_id>.<timestamp>.<signature>
// This bypasses OAuth completely and lets Gemini CLI work with our proxy.
func NewGeminiAPIKey(secret, identity string, issuedAt time.Time) string {
	timestamp := issuedAt.Unix()
	payload := fmt.Sprintf("%s.%d", identity, timestamp)
	sig := hmacSign(secret, []byte(payload))
	return fmt.Sprintf(GeminiAPIKeyPrefix+"%s.%d.%s", identity, timestamp, base64.RawURLEncoding.EncodeToString(sig)[:16])
}

// ParseGeminiAPIKey verifies a pool Gemini API key and returns its identity
// and issue time.
func ParseGeminiAPIKey(secret, apiKey string) (string, time.Time, bool) {
	if secret == "" || !strings.HasPrefix(apiKey, GeminiAPIKeyPrefix) {
		return "", time.Time{}, false
	}
	parts := strings.Split(strings.TrimPrefix(apiKey, GeminiAPIKeyPrefix), ".")
	if len(parts) != 3 || parts[0] == "" {
		return "", time.Time{}, false
	}
	expectedSig := base64.RawURLEncoding.EncodeToString(hmacSign(secret, []byte(parts[0]+"."+parts[1])))[:16]
	if !hmac.Equal([]byte(parts[2]), []byte(expectedSig)) {
		return "", time.Time{}, false
	}
	issuedUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || issuedUnix <= 0 {
		return "", time.Time{}, false
	}
	return parts[0], time.Unix(issuedUnix, 0).UTC(), true
}

// ClaudeTokenPrefix is the prefix for pool-generated Claude tokens.
// These look like real sk-ant-oat01 tokens but have a "pool" marker for detection.
const ClaudeTokenPrefix = "sk-ant-oat01-pool-"

// NewClaudeToken creates a fake Claude OAuth token with embedded pool user info.
// Format: sk-ant-oat01-pool-<base64url(userID.timestamp.signature)>
func NewClaudeToken(secret, identity string, issuedAt time.Time) string {
	now := issuedAt.Unix()
	// Create payload: userID.timestamp
	payload := fmt.Sprintf("%s.%d", identity, now)
	// Sign it
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(payload))
	sig := hex.EncodeToString(h.Sum(nil))[:16] // 16 char signature
	// Combine and encode
	data := fmt.Sprintf("%s.%s", payload, sig)
	encoded := base64.RawURLEncoding.EncodeToString([]byte(data))
	return ClaudeTokenPrefix + encoded
}

// ParseClaudeToken verifies a pool Claude token and returns its identity and
// issue time.
func ParseClaudeToken(secret, token string) (string, time.Time, bool) {
	if secret == "" {
		return "", time.Time{}, false
	}
	var encoded string
	switch {
	case strings.HasPrefix(token, ClaudeTokenPrefix):
		encoded = strings.TrimPrefix(token, ClaudeTokenPrefix)
	default:
		return "", time.Time{}, false
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", time.Time{}, false
	}
	parts := strings.Split(string(data), ".")
	if len(parts) != 3 || parts[0] == "" {
		return "", time.Time{}, false
	}
	payload := parts[0] + "." + parts[1]
	expectedSig := hex.EncodeToString(hmacSign(secret, []byte(payload)))[:16]
	if !hmac.Equal([]byte(expectedSig), []byte(parts[2])) {
		return "", time.Time{}, false
	}
	issuedUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || issuedUnix <= 0 {
		return "", time.Time{}, false
	}
	return parts[0], time.Unix(issuedUnix, 0).UTC(), true
}
