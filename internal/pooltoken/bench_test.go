package pooltoken

import (
	"testing"
	"time"
)

const benchSecret = "bench-secret-0123456789abcdef0123456789abcdef"

var benchIssued = time.Unix(1_800_000_000, 0).UTC()

func BenchmarkParseClaudeToken(b *testing.B) {
	token := NewClaudeToken(benchSecret, "principal-0123456789-c-client-0123456789", benchIssued)
	b.ReportAllocs()
	for b.Loop() {
		if _, _, ok := ParseClaudeToken(benchSecret, token); !ok {
			b.Fatal("parse failed")
		}
	}
}

func BenchmarkParseGeminiAPIKey(b *testing.B) {
	key := NewGeminiAPIKey(benchSecret, "principal-0123456789-c-client-0123456789", benchIssued)
	b.ReportAllocs()
	for b.Loop() {
		if _, _, ok := ParseGeminiAPIKey(benchSecret, key); !ok {
			b.Fatal("parse failed")
		}
	}
}

func BenchmarkParseBearerJWT(b *testing.B) {
	token, _ := SignJWT(benchSecret, map[string]any{"iss": "https://auth.openai.com", "sub": "pool|principal-0123456789-c-client-0123456789", "iat": float64(time.Now().Unix()), "exp": float64(time.Now().Add(time.Hour).Unix())})
	b.ReportAllocs()
	for b.Loop() {
		if _, _, ok := ParseBearer(benchSecret, "Bearer "+token); !ok {
			b.Fatal("parse failed")
		}
	}
}

func BenchmarkParseGeminiOAuthToken(b *testing.B) {
	token := NewGeminiOAuthToken(benchSecret, "principal-0123456789-c-client-0123456789", time.Now(), time.Now().Add(time.Hour))
	b.ReportAllocs()
	for b.Loop() {
		if _, _, ok := ParseGeminiOAuthToken(benchSecret, token); !ok {
			b.Fatal("parse failed")
		}
	}
}
