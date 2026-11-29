package clientip

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
)

// HashSalt returns the configured legacy salt, or the pool's default salt
// when none is set.
func HashSalt(legacySalt string) string {
	legacySalt = strings.TrimSpace(legacySalt)
	if legacySalt != "" {
		return legacySalt
	}
	return "codex-pool"
}

// HashIP creates a non-reversible ID from an IP address using SHA256.
// The salt ensures IDs are unique to this pool instance.
func HashIP(ip, salt string) string {
	h := sha256.New()
	h.Write([]byte(salt + "|" + ip))
	return hex.EncodeToString(h.Sum(nil))[:16] // 16 char hex ID
}

// OriginID returns the hashed origin ID ("ip_" plus HashIP) of the request's
// resolved client IP, or "" when the request has no client IP.
func OriginID(r *http.Request, salt string) string {
	if r == nil {
		return ""
	}
	ip := Get(r)
	if ip == "" {
		return ""
	}
	return "ip_" + HashIP(ip, salt)
}
