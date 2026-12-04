package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSessionCreatingRequestsMustBeSameSiteJSON(t *testing.T) {
	passed := func(contentType, fetchSite, origin string) (bool, int) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "https://pool.example/api/auth/login", strings.NewReader(`{"email":"a","password":"b"}`))
		if contentType != "" {
			request.Header.Set("Content-Type", contentType)
		}
		if fetchSite != "" {
			request.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		recorder := httptest.NewRecorder()
		ok := sessionRequestFromThisSite(recorder, request)
		return ok, recorder.Code
	}
	for _, tc := range []struct {
		name, contentType, fetchSite, origin string
		ok                                   bool
		status                               int
	}{
		{"same-origin JSON", "application/json", "same-origin", "https://pool.example", true, 0},
		{"JSON with charset", "application/json; charset=utf-8", "", "", true, 0},
		{"non-browser JSON client", "application/json", "", "", true, 0},
		{"cross-site text/plain form", "text/plain", "cross-site", "https://evil.example", false, http.StatusUnsupportedMediaType},
		{"urlencoded form", "application/x-www-form-urlencoded", "", "", false, http.StatusUnsupportedMediaType},
		{"missing content type", "", "", "", false, http.StatusUnsupportedMediaType},
		{"cross-site JSON", "application/json", "cross-site", "", false, http.StatusForbidden},
		{"foreign origin", "application/json", "", "https://evil.example", false, http.StatusForbidden},
		{"opaque origin", "application/json", "", "null", false, http.StatusForbidden},
	} {
		ok, status := passed(tc.contentType, tc.fetchSite, tc.origin)
		if ok != tc.ok || (!ok && status != tc.status) {
			t.Fatalf("%s: ok=%v status=%d, want ok=%v status=%d", tc.name, ok, status, tc.ok, tc.status)
		}
	}
}

func TestLoginRejectsCrossSiteFormWithoutSettingCookies(t *testing.T) {
	h := &proxyHandler{cfg: &config{}}
	if err := ensureTestPassport(t, h); err != nil {
		t.Fatal(err)
	}
	h = withSignIn(h)
	request := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"email":"attacker@example.com","password":"attacker password","x":"=y"}`))
	request.Header.Set("Content-Type", "text/plain")
	request.Header.Set("Origin", "https://evil.example")
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusUnsupportedMediaType || len(response.Result().Cookies()) != 0 {
		t.Fatalf("cross-site form login = %d with cookies %v", response.Code, response.Result().Cookies())
	}
}
