// Package secrethash stores and compares bearer secrets (tokens, nonces,
// cookies) by their SHA-256 digest.
package secrethash

import (
	"crypto/sha256"
	"crypto/subtle"
)

// Sum returns the digest under which a secret is stored and looked up.
func Sum(s string) [32]byte { return sha256.Sum256([]byte(s)) }

// Equal compares two secret strings without leaking match
// length or prefix information. Both sides are hashed to a fixed length
// first so the constant-time comparison never reveals how much of the
// raw secret agreed.
func Equal(a, b string) bool {
	ah := Sum(a)
	bh := Sum(b)
	return subtle.ConstantTimeCompare(ah[:], bh[:]) == 1
}
