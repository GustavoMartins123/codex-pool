package clientip

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"testing"
)

func TestHashSalt(t *testing.T) {
	if got := HashSalt("  "); got != "codex-pool" {
		t.Fatalf("HashSalt(blank) = %q", got)
	}
	if got := HashSalt(" legacy "); got != "legacy" {
		t.Fatalf("HashSalt(legacy) = %q", got)
	}
}

func TestHashIP(t *testing.T) {
	sum := sha256.Sum256([]byte("salt|203.0.113.9"))
	if got, want := HashIP("203.0.113.9", "salt"), hex.EncodeToString(sum[:])[:16]; got != want {
		t.Fatalf("HashIP = %q, want %q", got, want)
	}
	if HashIP("203.0.113.9", "salt") == HashIP("203.0.113.9", "other") {
		t.Fatal("different salts produced the same ID")
	}
}

func TestOriginID(t *testing.T) {
	if got := OriginID(nil, "salt"); got != "" {
		t.Fatalf("OriginID(nil) = %q", got)
	}
	r := With(httptest.NewRequest("GET", "/", nil), "203.0.113.9")
	if got, want := OriginID(r, "salt"), "ip_"+HashIP("203.0.113.9", "salt"); got != want {
		t.Fatalf("OriginID = %q, want %q", got, want)
	}
}
