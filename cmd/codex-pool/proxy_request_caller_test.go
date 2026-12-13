package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codex-pool-proxy/internal/requestlog"
)

// TestProxyRequestCallerAnswers pins what proxyRequest answers before it
// reaches routing: the paths it serves without a pool credential and how it
// rejects missing, unknown and passthrough credentials.
func TestProxyRequestCallerAnswers(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")
	h := &proxyHandler{cfg: &config{}, metrics: newMetrics()}
	if err := ensureTestPassport(t, h); err != nil {
		t.Fatal(err)
	}
	unknown := "Bearer " + generateClaudePoolToken("test-secret", "ghost-user")
	for _, tc := range []struct {
		name, method, path, auth string
		wantStatus               int
		wantBody                 string
	}{
		{"noop Codex path needs no credential", http.MethodPost, "/codex/analytics-events/events", "", http.StatusOK, ""},
		{"reset credits need no credential", http.MethodGet, "/backend-api/wham/rate-limit-reset-credits", "", http.StatusOK, `"available_count":0`},
		{"reset credit consume needs no credential", http.MethodPost, "/backend-api/wham/rate-limit-reset-credits/consume", "", http.StatusOK, `"code":"no_credit"`},
		{"missing credential", http.MethodPost, "/v1/responses", "", http.StatusUnauthorized, "unauthorized: valid pool token required"},
		{"missing credential on a context path", http.MethodGet, "/alpha/history", "", http.StatusUnauthorized, `{"error":{"message":"Sign in with a valid pool credential."}}`},
		{"unknown credential", http.MethodPost, "/v1/responses", unknown, http.StatusForbidden, "pool credential revoked, expired, or unknown"},
		{"unknown credential on a context path", http.MethodGet, "/alpha/history", unknown, http.StatusForbidden, `{"error":{"message":"Pool credential rejected. Sign in again."}}`},
		{"provider credential without a pool credential", http.MethodPost, "/v1/responses", "Bearer sk-proj-not-a-pool-token", http.StatusUnauthorized, "unauthorized: passthrough requests require a valid pool credential"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			h.proxyRequest(w, r, "caller-test", requestlog.System())
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", w.Code, tc.wantStatus, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.wantBody) {
				t.Fatalf("body = %q, want it to contain %q", w.Body.String(), tc.wantBody)
			}
		})
	}
}
