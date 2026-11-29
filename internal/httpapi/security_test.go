package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFingerprintedAssetsKeepCacheHeaders(t *testing.T) {
	if requiresNoStore("/assets/index-abc123.js") {
		t.Fatal("fingerprinted assets must stay cacheable")
	}
	if requiresNoStore("/") {
		t.Fatal("public landing pages must stay cacheable")
	}
	for _, path := range []string{"/api/x", "/admin/x", "/setup/codex/t", "/config/codex/t", "/debug/pprof/", "/metrics", "/oauth/token"} {
		if !requiresNoStore(path) {
			t.Errorf("%s should require no-store", path)
		}
	}
}

func TestBaselineCSPAndHSTSFollowTransport(t *testing.T) {
	headers := func(publicURL string, r *http.Request) http.Header {
		w := httptest.NewRecorder()
		ApplySecurityHeaders(w, r, publicURL)
		return w.Header()
	}
	plain := headers("", httptest.NewRequest(http.MethodGet, "http://pool.example/api/x", nil))
	if plain.Get("Content-Security-Policy") != BaselineCSP {
		t.Fatalf("baseline CSP = %q", plain.Get("Content-Security-Policy"))
	}
	if plain.Get("Strict-Transport-Security") != "" {
		t.Fatal("HSTS sent for a plain HTTP request")
	}
	forwarded := httptest.NewRequest(http.MethodGet, "http://pool.example/api/x", nil)
	forwarded.Header.Set("X-Forwarded-Proto", "https")
	if headers("", forwarded).Get("Strict-Transport-Security") != HSTSPolicy {
		t.Fatal("HSTS missing behind a TLS-terminating proxy")
	}
	if headers("https://pool.example", httptest.NewRequest(http.MethodGet, "http://pool.example/healthz", nil)).Get("Strict-Transport-Security") != HSTSPolicy {
		t.Fatal("HSTS missing for an HTTPS public URL")
	}
}
