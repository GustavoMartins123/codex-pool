package errclass

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"codex-pool-proxy/internal/ratelimit"
)

// ProviderClass names why a provider rejected a request. The values are
// persisted with conversation transitions.
type ProviderClass string

const (
	ProviderUnknown      ProviderClass = "unknown"
	ProviderQuota        ProviderClass = "quota"
	ProviderSession      ProviderClass = "session"
	ProviderContext      ProviderClass = "context"
	ProviderProtocol     ProviderClass = "protocol"
	ProviderCapacity     ProviderClass = "capacity"
	ProviderAuth         ProviderClass = "auth"
	ProviderVerification ProviderClass = "verification"
	ProviderPolicy       ProviderClass = "policy"
	ProviderTransient    ProviderClass = "transient"
)

type ProviderError struct {
	Class      ProviderClass
	StatusCode int
	Retryable  bool
	ResetAt    time.Time
	Message    string
}

// collectErrorText includes structured ErrorInfo reasons as well as
// human-readable messages. The HTTP status and RESOURCE_EXHAUSTED alone do
// not establish a quota failure.
func collectErrorText(value any, parts *[]string) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch strings.ToLower(key) {
			case "message", "reason", "status", "error", "code":
				if text, ok := child.(string); ok {
					*parts = append(*parts, strings.ToLower(text))
				}
			}
			collectErrorText(child, parts)
		}
	case []any:
		for _, child := range typed {
			collectErrorText(child, parts)
		}
	}
}

// ClassifyAntigravity classifies an Antigravity error response from its status
// and the reasons and messages in its body.
func ClassifyAntigravity(status int, body []byte) ProviderError {
	result := ProviderError{Class: ProviderUnknown, StatusCode: status, Message: strings.TrimSpace(string(body))}
	var decoded any
	var parts []string
	if json.Unmarshal(body, &decoded) == nil {
		collectErrorText(decoded, &parts)
	} else {
		parts = append(parts, strings.ToLower(string(body)))
	}
	semantic := strings.Join(parts, " ")
	contains := func(needles ...string) bool {
		for _, needle := range needles {
			if strings.Contains(semantic, needle) {
				return true
			}
		}
		return false
	}
	switch {
	case status == http.StatusUnauthorized || contains("unauthenticated", "invalid credential", "invalid token"):
		result.Class = ProviderAuth
	case contains("invalid session", "session mismatch", "session expired", "session not found", "invalid session identifier"):
		result.Class, result.Retryable = ProviderSession, true
	case contains("context mismatch", "context window", "context length", "context too long", "context exceeded") || (status == http.StatusBadRequest && contains("input token count exceeds", "maximum number of tokens allowed")):
		result.Class, result.Retryable = ProviderContext, true
	case contains("thought signature", "thoughtsignature", "invalid signature", "malformed function call", "invalid argument"):
		result.Class = ProviderProtocol
	case contains("no capacity", "capacity exhausted", "overloaded", "server busy"):
		result.Class, result.Retryable = ProviderCapacity, true
	case status == http.StatusForbidden && contains("validation_required", "verify your account", "verification_required", "permission_denied"):
		result.Class = ProviderVerification
	case contains("policy violation", "terms of service", "safety policy", "permission denied"):
		result.Class = ProviderPolicy
	case contains("rate_limit_exceeded", "rate limit exceeded", "rate limit", "rate_limit", "quota_exceeded", "quota exceeded", "quota exhausted", "quota limit", "exceeded quota", "resource has been exhausted", "resource_exhausted: quota", "rate limited", "too many requests"):
		result.Class, result.Retryable = ProviderQuota, true
		result.ResetAt, _ = ratelimit.AntigravityRetry(body, time.Now())
	case status >= 500:
		result.Class, result.Retryable = ProviderTransient, true
	}
	return result
}
