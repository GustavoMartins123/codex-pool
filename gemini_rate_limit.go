package main

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"codex-pool-proxy/internal/ratelimit"
)

// applyRateLimitResponse applies a rate-limited response to a. For Gemini it
// waits until the reset time in the error body when the body has one.
func (a *Account) applyRateLimitResponse(headers http.Header, body []byte, debug bool) time.Duration {
	if a == nil || a.Type != AccountTypeGemini {
		return a.applyRateLimit(headers, debug)
	}
	resetAt, ok := ratelimit.GeminiReset(body, time.Now())
	if !ok {
		return a.applyRateLimit(headers, debug)
	}
	wait := time.Until(resetAt)
	if wait <= 0 {
		return a.applyRateLimit(headers, debug)
	}
	seconds := int64(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	cloned := make(http.Header)
	if headers != nil {
		cloned = headers.Clone()
	}
	cloned.Set("Retry-After", strconv.FormatInt(seconds, 10))
	return a.applyRateLimit(cloned, debug)
}
