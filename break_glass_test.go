package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"codex-pool-proxy/internal/bruteforce"
	"codex-pool-proxy/internal/clientip"
)

const testBreakGlassToken = "break-glass-admin-token"

func breakGlassHandler(t *testing.T, maxAttempts int) *proxyHandler {
	t.Helper()
	tracker := bruteforce.NewWithPolicy(maxAttempts, time.Minute)
	t.Cleanup(tracker.Stop)
	return &proxyHandler{cfg: &config{adminToken: testBreakGlassToken}, bruteForce: tracker}
}

func breakGlassRequest(path, token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		r.Header.Set("X-Admin-Token", token)
	}
	return clientip.With(r, "198.51.100.7")
}

func TestAnonymousAdminRequestsDoNotBan(t *testing.T) {
	h := breakGlassHandler(t, 3)
	for i := 0; i < 20; i++ {
		rr := httptest.NewRecorder()
		if h.checkAdminAuth(rr, breakGlassRequest("/api/pool/stats", "")) || rr.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous admin request %d = %d", i, rr.Code)
		}
	}
	if h.bruteForce.IsBanned("198.51.100.7") {
		t.Fatal("requests without a token banned the address")
	}
	if !h.checkAdminAuth(httptest.NewRecorder(), breakGlassRequest("/api/pool/stats", testBreakGlassToken)) {
		t.Fatal("the right token was refused after anonymous requests")
	}
}

func TestWrongAdminTokenGuessesAreCountedEverywhere(t *testing.T) {
	for name, check := range map[string]func(*proxyHandler, *http.Request) bool{
		"checkAdminAuth": func(h *proxyHandler, r *http.Request) bool {
			return h.checkAdminAuth(httptest.NewRecorder(), r)
		},
		"checkMemberOrAdminAuth": func(h *proxyHandler, r *http.Request) bool {
			return h.checkMemberOrAdminAuth(httptest.NewRecorder(), r)
		},
		"checkProviderContributionAuth": func(h *proxyHandler, r *http.Request) bool {
			return h.checkProviderContributionAuth(httptest.NewRecorder(), r)
		},
		// The passthrough and trace paths ask only whether the caller is
		// an operator; a guess there must still feed the ban.
		"isOperatorOrAdmin": func(h *proxyHandler, r *http.Request) bool { return h.isOperatorOrAdmin(r) },
		"isOperatorRequest": func(h *proxyHandler, r *http.Request) bool { return h.isOperatorRequest(r) },
	} {
		t.Run(name, func(t *testing.T) {
			h := breakGlassHandler(t, 3)
			for i := 0; i < 3; i++ {
				if check(h, breakGlassRequest("/v1/messages", "wrong-guess")) {
					t.Fatal("a wrong token was accepted")
				}
			}
			if !h.bruteForce.IsBanned("198.51.100.7") {
				t.Fatal("wrong tokens did not ban the address")
			}
			if check(h, breakGlassRequest("/v1/messages", testBreakGlassToken)) {
				t.Fatal("a banned address could still confirm the token")
			}
		})
	}
}

func TestBreakGlassIsCountedOncePerRequest(t *testing.T) {
	h := breakGlassHandler(t, 2)
	r := breakGlassRequest("/api/pool/catalog", "wrong-guess")
	h.isOperatorRequest(r)
	h.checkMemberOrAdminAuth(httptest.NewRecorder(), r)
	h.isOperatorOrAdmin(r)
	if h.bruteForce.IsBanned("198.51.100.7") {
		t.Fatal("one request was counted more than once")
	}
	h.isOperatorRequest(breakGlassRequest("/api/pool/catalog", "wrong-guess"))
	if !h.bruteForce.IsBanned("198.51.100.7") {
		t.Fatal("a second wrong request was not counted")
	}
}
