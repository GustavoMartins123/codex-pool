package main

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"codex-pool-proxy/internal/ratelimit"
)

func (h *proxyHandler) applyRateLimitResponse(a *Account, headers http.Header, body []byte) time.Duration {
	if a == nil || a.Type != AccountTypeGemini {
		return a.applyRateLimit(headers, h.cfg.debug.Load())
	}
	resetAt, ok := ratelimit.GeminiReset(body, time.Now())
	if !ok {
		return a.applyRateLimit(headers, h.cfg.debug.Load())
	}
	wait := time.Until(resetAt)
	if wait <= 0 {
		return a.applyRateLimit(headers, h.cfg.debug.Load())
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
	return a.applyRateLimit(cloned, h.cfg.debug.Load())
}
