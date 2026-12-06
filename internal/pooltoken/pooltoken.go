// Package pooltoken mints and verifies the credentials the pool hands to its
// clients: HS256 JWTs, refresh tokens, and the Gemini and Claude token
// formats that client CLIs accept locally. Every token is bound to a pool
// identity and signed with a key derived from the pool's JWT secret.
//
// Token formats are versioned. Version 2 tokens carry an explicit version
// marker and a full HMAC-SHA256 signature under a key derived with HKDF for
// that token kind alone, so a signature made for one kind never verifies as
// another. Version 1 tokens (no marker) were signed with the raw secret, and
// the Claude and Gemini API key forms kept only 64 and 96 bits of the
// signature. They verify only while the configured legacy window is open,
// and a token that carries the version 2 marker is never checked against
// the version 1 rules.
package pooltoken

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Token kinds, as reported to the legacy-use hook.
const (
	KindJWT         = "jwt"
	KindRefresh     = "refresh"
	KindGeminiOAuth = "gemini_oauth"
	KindGeminiKey   = "gemini_api_key"
	KindClaude      = "claude"
)

const (
	// version2 marks a version 2 token in every non-JWT format.
	version2 = "v2"
	// jwtKeyID marks a version 2 JWT in its header.
	jwtKeyID = "pool-v2"
	// maxTokenLen bounds every parsed credential far above any real token,
	// whose payload holds only an identity and timestamps.
	maxTokenLen = 4096
)

// Policy controls the acceptance of version 1 tokens.
type Policy struct {
	// LegacyUntil is the end of the window in which version 1 tokens still
	// verify. The zero time rejects them.
	LegacyUntil time.Time
	// OnLegacy, when set, is called after a version 1 token verifies.
	OnLegacy func(kind, identity string)
}

var currentPolicy atomic.Pointer[Policy]

// SetPolicy replaces the legacy token policy. Until it is called, version 1
// tokens are rejected.
func SetPolicy(p Policy) { currentPolicy.Store(&p) }

// LegacyAccepted reports whether version 1 tokens verify at now.
func LegacyAccepted(now time.Time) bool {
	p := currentPolicy.Load()
	return p != nil && now.Before(p.LegacyUntil)
}

func noteLegacy(kind, identity string) {
	if p := currentPolicy.Load(); p != nil && p.OnLegacy != nil {
		p.OnLegacy(kind, identity)
	}
}

// purposeKeys holds one HMAC key per token kind, derived from the secret.
type purposeKeys struct {
	jwt, refresh, geminiOAuth, geminiKey, claude []byte
}

var (
	keyCacheMu sync.Mutex
	keyCache   = map[string]*purposeKeys{}
)

// keyCacheLimit bounds the derived-key cache; a process normally holds one
// secret.
const keyCacheLimit = 8

func deriveKey(secret, kind string) []byte {
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, "codex-pool/pool-token/"+kind+"/v2", sha256.Size)
	if err != nil {
		// HKDF-SHA256 fails only for outputs longer than 255 blocks.
		panic(err)
	}
	return key
}

func keysFor(secret string) *purposeKeys {
	keyCacheMu.Lock()
	defer keyCacheMu.Unlock()
	if keys := keyCache[secret]; keys != nil {
		return keys
	}
	keys := &purposeKeys{
		jwt:         deriveKey(secret, KindJWT),
		refresh:     deriveKey(secret, KindRefresh),
		geminiOAuth: deriveKey(secret, KindGeminiOAuth),
		geminiKey:   deriveKey(secret, KindGeminiKey),
		claude:      deriveKey(secret, KindClaude),
	}
	if len(keyCache) >= keyCacheLimit {
		keyCache = map[string]*purposeKeys{}
	}
	keyCache[secret] = keys
	return keys
}

func mac(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// jwtV2Header is the encoded header of every version 2 JWT.
var jwtV2Header = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"` + jwtKeyID + `","typ":"JWT"}`))

// SignJWT signs claims as a version 2 HS256 JWT.
func SignJWT(secret string, claims map[string]any) (string, error) {
	if secret == "" {
		return "", errors.New("pool token secret required")
	}
	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := jwtV2Header + "." + base64.RawURLEncoding.EncodeToString(payloadBytes)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(mac(keysFor(secret).jwt, signingInput)), nil
}

// ValidateJWT checks that a JWT was signed by the pool and returns its claims.
func ValidateJWT(secret, token string) (map[string]any, error) {
	claims, _, err := validateJWT(secret, token, time.Now())
	return claims, err
}

func validateJWT(secret, token string, now time.Time) (map[string]any, bool, error) {
	if secret == "" || len(token) > maxTokenLen {
		return nil, false, errors.New("invalid JWT")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, false, errors.New("invalid JWT format")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if parts[0] == jwtV2Header {
		header.Alg, header.Kid = "HS256", jwtKeyID
	} else {
		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil || json.Unmarshal(headerBytes, &header) != nil || header.Alg != "HS256" {
			return nil, false, errors.New("invalid JWT header")
		}
	}
	var key []byte
	legacy := false
	switch header.Kid {
	case jwtKeyID:
		key = keysFor(secret).jwt
	case "":
		if !LegacyAccepted(now) {
			return nil, false, errors.New("legacy JWT no longer accepted")
		}
		key, legacy = []byte(secret), true
	default:
		return nil, false, errors.New("unknown JWT key")
	}
	provided, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(mac(key, parts[0]+"."+parts[1]), provided) {
		return nil, false, errors.New("invalid signature")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false, err
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, false, err
	}
	if exp, ok := claims["exp"].(float64); ok && int64(exp) < now.Unix() {
		return nil, false, errors.New("token expired")
	}
	return claims, legacy, nil
}

// ParseBearer checks if the Authorization header contains a pool user JWT
// and returns its composite principal/client identity and signed issue time.
func ParseBearer(secret, authHeader string) (string, time.Time, bool) {
	if secret == "" || !strings.HasPrefix(authHeader, "Bearer ") {
		return "", time.Time{}, false
	}
	claims, legacy, err := validateJWT(secret, strings.TrimPrefix(authHeader, "Bearer "), time.Now())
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
	identity := strings.TrimPrefix(sub, "pool|")
	if legacy {
		noteLegacy(KindJWT, identity)
	}
	return identity, issuedAt, true
}

// NewRefreshToken mints a version 2 pool refresh token for identity:
// poolrt_v2_<identity>_<issued unix>_<nonce>_<hex HMAC-SHA256>.
func NewRefreshToken(secret, identity string, issuedAt time.Time) string {
	nonce := randomHex(16)
	issued := strconv.FormatInt(issuedAt.Unix(), 10)
	signature := hex.EncodeToString(mac(keysFor(secret).refresh, version2+"|"+identity+"|"+issued+"|"+nonce))
	return "poolrt_" + version2 + "_" + identity + "_" + issued + "_" + nonce + "_" + signature
}

// ParseRefreshToken verifies a pool refresh token and returns its identity
// and issue time.
func ParseRefreshToken(secret, token string) (identity string, issuedAt time.Time, signed, ok bool) {
	if secret == "" || len(token) > maxTokenLen || !strings.HasPrefix(token, "poolrt_") {
		return "", time.Time{}, false, false
	}
	parts := strings.Split(strings.TrimPrefix(token, "poolrt_"), "_")
	legacy := false
	var provided []byte
	var err error
	switch {
	case len(parts) == 5 && parts[0] == version2:
		parts = parts[1:]
		if provided, err = hex.DecodeString(parts[3]); err != nil || !hmac.Equal(mac(keysFor(secret).refresh, version2+"|"+parts[0]+"|"+parts[1]+"|"+parts[2]), provided) {
			return "", time.Time{}, false, false
		}
	case len(parts) == 4 && LegacyAccepted(time.Now()):
		if provided, err = hex.DecodeString(parts[3]); err != nil || !hmac.Equal(mac([]byte(secret), parts[0]+"|"+parts[1]+"|"+parts[2]), provided) {
			return "", time.Time{}, false, false
		}
		legacy = true
	default:
		return "", time.Time{}, false, false
	}
	if parts[0] == "" || parts[2] == "" {
		return "", time.Time{}, false, false
	}
	issuedUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || issuedUnix <= 0 {
		return "", time.Time{}, false, false
	}
	if legacy {
		noteLegacy(KindRefresh, parts[0])
	}
	return parts[0], time.Unix(issuedUnix, 0).UTC(), true, true
}

const (
	geminiOAuthPrefix   = "ya29.pool-"
	geminiOAuthV2Prefix = geminiOAuthPrefix + version2 + "."
	// geminiOAuthSigLen is the unpadded base64url length of a SHA-256 HMAC.
	geminiOAuthSigLen = 43
)

// NewGeminiOAuthToken creates a version 2 Google-like access token
// (ya29.pool-v2.<base64 payload>_<base64 signature>). The format passes the
// Gemini CLI's local validation while staying verifiable by the pool.
func NewGeminiOAuthToken(secret, identity string, issuedAt, expiresAt time.Time) string {
	payloadBytes, _ := json.Marshal(map[string]any{
		"user_id": identity,
		"exp":     expiresAt.Unix(),
		"iat":     issuedAt.Unix(),
	})
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return geminiOAuthV2Prefix + payload + "_" + base64.RawURLEncoding.EncodeToString(mac(keysFor(secret).geminiOAuth, version2+"."+payload))
}

// ParseGeminiOAuthToken checks a pool-generated Gemini OAuth token and
// returns its composite principal/client identity and signed issue time.
func ParseGeminiOAuthToken(secret, token string) (string, time.Time, bool) {
	if secret == "" || len(token) > maxTokenLen || !strings.HasPrefix(token, geminiOAuthPrefix) {
		return "", time.Time{}, false
	}
	rest, v2 := strings.CutPrefix(token, geminiOAuthV2Prefix)
	if !v2 {
		if !LegacyAccepted(time.Now()) {
			return "", time.Time{}, false
		}
		rest = strings.TrimPrefix(token, geminiOAuthPrefix)
	}
	// The signature is always a SHA-256 HMAC (43 base64url characters), so
	// the separator sits at a fixed distance from the end. Checking every
	// underscore instead would cost a decode and an HMAC per position.
	if len(rest) < geminiOAuthSigLen+2 || rest[len(rest)-geminiOAuthSigLen-1] != '_' {
		return "", time.Time{}, false
	}
	payloadB64, sigB64 := rest[:len(rest)-geminiOAuthSigLen-1], rest[len(rest)-geminiOAuthSigLen:]
	payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return "", time.Time{}, false
	}
	provided, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return "", time.Time{}, false
	}
	var expected []byte
	if v2 {
		expected = mac(keysFor(secret).geminiOAuth, version2+"."+payloadB64)
	} else {
		expected = mac([]byte(secret), string(payloadBytes))
	}
	if !hmac.Equal(expected, provided) {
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
	if !v2 {
		noteLegacy(KindGeminiOAuth, payload.UserID)
	}
	return payload.UserID, time.Unix(payload.IAT, 0).UTC(), true
}

// GeminiAPIKeyPrefix starts every pool Gemini API key.
const GeminiAPIKeyPrefix = "AIzaSy-pool-"

// NewGeminiAPIKey creates a version 2 pool API key for Gemini CLI in API key
// mode: AIzaSy-pool-v2.<identity>.<issued unix>.<base64url HMAC-SHA256>.
func NewGeminiAPIKey(secret, identity string, issuedAt time.Time) string {
	payload := version2 + "." + identity + "." + strconv.FormatInt(issuedAt.Unix(), 10)
	return GeminiAPIKeyPrefix + payload + "." + base64.RawURLEncoding.EncodeToString(mac(keysFor(secret).geminiKey, payload))
}

// ParseGeminiAPIKey verifies a pool Gemini API key and returns its identity
// and issue time.
func ParseGeminiAPIKey(secret, apiKey string) (string, time.Time, bool) {
	if secret == "" || len(apiKey) > maxTokenLen || !strings.HasPrefix(apiKey, GeminiAPIKeyPrefix) {
		return "", time.Time{}, false
	}
	parts := strings.Split(strings.TrimPrefix(apiKey, GeminiAPIKeyPrefix), ".")
	legacy := false
	switch {
	case len(parts) == 4 && parts[0] == version2:
		provided, err := base64.RawURLEncoding.DecodeString(parts[3])
		if err != nil || !hmac.Equal(mac(keysFor(secret).geminiKey, strings.Join(parts[:3], ".")), provided) {
			return "", time.Time{}, false
		}
		parts = parts[1:3]
	case len(parts) == 3 && LegacyAccepted(time.Now()):
		// Version 1 kept the first 16 base64url characters (96 bits).
		expected := base64.RawURLEncoding.EncodeToString(mac([]byte(secret), parts[0]+"."+parts[1]))[:16]
		if !hmac.Equal([]byte(parts[2]), []byte(expected)) {
			return "", time.Time{}, false
		}
		parts, legacy = parts[:2], true
	default:
		return "", time.Time{}, false
	}
	issuedUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if parts[0] == "" || err != nil || issuedUnix <= 0 {
		return "", time.Time{}, false
	}
	if legacy {
		noteLegacy(KindGeminiKey, parts[0])
	}
	return parts[0], time.Unix(issuedUnix, 0).UTC(), true
}

// ClaudeTokenPrefix is the prefix for pool-generated Claude tokens.
// These look like real sk-ant-oat01 tokens but have a "pool" marker for detection.
const ClaudeTokenPrefix = "sk-ant-oat01-pool-"

// NewClaudeToken creates a version 2 Claude-style OAuth token with embedded
// pool identity:
// sk-ant-oat01-pool-<base64url(v2.<identity>.<issued unix>.<hex HMAC-SHA256>)>.
func NewClaudeToken(secret, identity string, issuedAt time.Time) string {
	payload := version2 + "." + identity + "." + strconv.FormatInt(issuedAt.Unix(), 10)
	data := payload + "." + hex.EncodeToString(mac(keysFor(secret).claude, payload))
	return ClaudeTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(data))
}

// ParseClaudeToken verifies a pool Claude token and returns its identity and
// issue time.
func ParseClaudeToken(secret, token string) (string, time.Time, bool) {
	if secret == "" || len(token) > maxTokenLen || !strings.HasPrefix(token, ClaudeTokenPrefix) {
		return "", time.Time{}, false
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, ClaudeTokenPrefix))
	if err != nil {
		return "", time.Time{}, false
	}
	parts := strings.Split(string(data), ".")
	legacy := false
	switch {
	case len(parts) == 4 && parts[0] == version2:
		provided, err := hex.DecodeString(parts[3])
		if err != nil || !hmac.Equal(mac(keysFor(secret).claude, strings.Join(parts[:3], ".")), provided) {
			return "", time.Time{}, false
		}
		parts = parts[1:3]
	case len(parts) == 3 && LegacyAccepted(time.Now()):
		// Version 1 kept the first 16 hex characters (64 bits).
		expected := hex.EncodeToString(mac([]byte(secret), parts[0]+"."+parts[1]))[:16]
		if !hmac.Equal([]byte(expected), []byte(parts[2])) {
			return "", time.Time{}, false
		}
		parts, legacy = parts[:2], true
	default:
		return "", time.Time{}, false
	}
	issuedUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if parts[0] == "" || err != nil || issuedUnix <= 0 {
		return "", time.Time{}, false
	}
	if legacy {
		noteLegacy(KindClaude, parts[0])
	}
	return parts[0], time.Unix(issuedUnix, 0).UTC(), true
}
