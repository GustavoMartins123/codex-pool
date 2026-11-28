package ratelimit

import (
	"testing"
	"time"
)

func TestAntigravityRetry(t *testing.T) {
	now := time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		body string
		want time.Duration
		ok   bool
	}{
		{"gemini reset delay wins", `{"error":{"details":[{"metadata":{"quotaResetDelay":"4s"}},{"retryDelay":"90s"}]}}`, 4 * time.Second, true},
		{"nested retry delay", `{"error":{"details":[{"@type":"RetryInfo","retryDelay":"30s"}]}}`, 30 * time.Second, true},
		{"zero delay", `{"error":{"details":[{"retryDelay":"0s"}]}}`, 0, false},
		{"unparseable delay", `{"error":{"details":[{"retryDelay":"soon"}]}}`, 0, false},
		{"no delay", `{"error":{"message":"quota exceeded"}}`, 0, false},
		{"not json", `quota exceeded`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reset, ok := AntigravityRetry([]byte(tc.body), now)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && !reset.Equal(now.Add(tc.want)) {
				t.Fatalf("reset = %v, want %v", reset, now.Add(tc.want))
			}
		})
	}
}
