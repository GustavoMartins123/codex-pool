// Package secretkey inspects the secrets that configure the pool without
// ever returning or logging their values. It recognizes 256-bit random key
// material, tells it apart from passphrases, and rejects template
// placeholders and values too uniform to be secret.
package secretkey

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Class describes what a secret's text looks like.
type Class string

const (
	// Random256 is 256 bits of key material written as 64 hex characters or
	// as padded base64 of 32 bytes.
	Random256 Class = "random-256"
	// Passphrase is any other accepted secret. Keys derived from it are only
	// as strong as the text.
	Passphrase Class = "passphrase"
	// Empty is an unset secret.
	Empty Class = "empty"
)

// minDistinct is the fewest distinct characters a long secret may use.
// Random hex of 32 characters has about 14; shorter secrets need fewer, so
// a random 16-character token is never refused by chance.
const minDistinct = 8

func minDistinctFor(length int) int {
	return min(minDistinct, length/4+2)
}

var placeholders = []string{
	"changeme", "change-me", "change_me", "changethis", "example", "placeholder",
	"replace-me", "replaceme", "your-secret-here", "your-key-here", "secret",
	"password", "passw0rd", "admin", "default", "test", "todo", "xxx",
}

// Decode256 returns the 32 bytes a secret encodes when it is written as 64
// hex characters or padded base64 (standard or URL alphabet) of 32 bytes.
func Decode256(raw string) ([]byte, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) == 64 {
		if b, err := hex.DecodeString(raw); err == nil {
			return b, true
		}
	}
	// Only padded base64 counts: any 43-character word of the base64url
	// alphabet decodes to 32 bytes, so an unpadded passphrase would pass.
	if len(raw) == 44 && strings.HasSuffix(raw, "=") {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
			if b, err := enc.DecodeString(raw); err == nil && len(b) == 32 {
				return b, true
			}
		}
	}
	return nil, false
}

// Classify reports what kind of secret raw is.
func Classify(raw string) Class {
	switch {
	case strings.TrimSpace(raw) == "":
		return Empty
	case isRandom256(raw):
		return Random256
	}
	return Passphrase
}

func isRandom256(raw string) bool {
	b, ok := Decode256(raw)
	if !ok {
		return false
	}
	distinct := map[byte]bool{}
	for _, c := range b {
		distinct[c] = true
	}
	return len(distinct) >= minDistinct
}

// Check rejects a secret that is shorter than minLen, contains whitespace,
// looks like a template placeholder, or uses too few distinct characters.
// The error names the setting but never the value.
func Check(name, raw string, minLen int) error {
	if raw == "" {
		return fmt.Errorf("%s is empty", name)
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return fmt.Errorf("%s must not contain whitespace", name)
	}
	if len(raw) < minLen {
		return fmt.Errorf("%s must be at least %d characters (generate one with: openssl rand -hex 32)", name, minLen)
	}
	if looksLikePlaceholder(raw) {
		return fmt.Errorf("%s looks like a template placeholder, not a secret (generate one with: openssl rand -hex 32)", name)
	}
	if distinctRunes(raw) < minDistinctFor(len(raw)) {
		return fmt.Errorf("%s uses too few distinct characters to be secret (generate one with: openssl rand -hex 32)", name)
	}
	return nil
}

func looksLikePlaceholder(raw string) bool {
	lower := strings.ToLower(raw)
	if strings.ContainsAny(lower, "<>{}") || strings.Contains(lower, "...") {
		return true
	}
	trimmed := strings.Trim(lower, "-_.0123456789")
	for _, p := range placeholders {
		if trimmed == p || strings.TrimPrefix(trimmed, "pool-") == p || strings.TrimPrefix(trimmed, "my-") == p {
			return true
		}
	}
	// A secret made of placeholder words repeated, such as
	// "changemechangemechangeme...", is still a placeholder.
	for _, p := range placeholders {
		if len(p) >= 4 && strings.Count(lower, p)*len(p) >= len(lower)/2 {
			return true
		}
	}
	return false
}

func distinctRunes(raw string) int {
	seen := map[rune]bool{}
	for _, r := range raw {
		seen[r] = true
	}
	return len(seen)
}

// ErrNot256 reports a value that is not 256-bit key material.
var ErrNot256 = errors.New("not 256-bit key material: use 64 hex characters or padded base64 of 32 bytes (generate one with: openssl rand -hex 32)")
