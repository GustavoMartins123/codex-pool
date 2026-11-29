package errclass

import "testing"

func TestClassifyAntigravityErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   ProviderClass
	}{
		{"quota reason", 429, `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"reason":"QUOTA_EXCEEDED"}]}}`, ProviderQuota},
		{"rate limit reason", 429, `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`, ProviderQuota},
		{"session despite quota wording", 429, `{"error":{"status":"RESOURCE_EXHAUSTED","message":"quota exhausted: invalid session identifier"}}`, ProviderSession},
		{"context", 429, `{"error":{"message":"context mismatch"}}`, ProviderContext},
		{"input limit", 400, `{"error":{"code":"400","message":"The input token count exceeds the maximum number of tokens allowed 1048576."}}`, ProviderContext},
		{"verification required", 403, `{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED"}}`, ProviderVerification},
		{"signature", 429, `{"error":{"message":"invalid thought signature"}}`, ProviderProtocol},
		{"unknown resource exhausted", 429, `{"error":{"status":"RESOURCE_EXHAUSTED"}}`, ProviderUnknown},
		{"unknown empty", 429, `{}`, ProviderUnknown},
		{"capacity", 503, `{"error":{"message":"No capacity available for model"}}`, ProviderCapacity},
		{"auth", 401, `{"error":{"message":"invalid token"}}`, ProviderAuth},
		{"policy", 403, `{"error":{"message":"policy violation"}}`, ProviderPolicy},
		{"transient", 502, `{"error":{"message":"upstream unavailable"}}`, ProviderTransient},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ClassifyAntigravity(test.status, []byte(test.body))
			if got.Class != test.want || got.StatusCode != test.status {
				t.Fatalf("classify = %+v, want class=%s status=%d", got, test.want, test.status)
			}
		})
	}
}

// The class values are persisted with conversation transitions, so renaming a
// constant must not change its stored string.
func TestProviderClassValuesAreStable(t *testing.T) {
	for class, want := range map[ProviderClass]string{
		ProviderUnknown:      "unknown",
		ProviderQuota:        "quota",
		ProviderSession:      "session",
		ProviderContext:      "context",
		ProviderProtocol:     "protocol",
		ProviderCapacity:     "capacity",
		ProviderAuth:         "auth",
		ProviderVerification: "verification",
		ProviderPolicy:       "policy",
		ProviderTransient:    "transient",
	} {
		if string(class) != want {
			t.Fatalf("class %q, want %q", class, want)
		}
	}
}
