package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codex-pool-proxy/internal/bruteforce"
)

func TestHandlerWithoutSignInAnswersUnavailable(t *testing.T) {
	h := &proxyHandler{cfg: &config{}}
	for _, path := range []string{
		"/api/auth/login",
		"/api/auth/passkey/begin",
		"/api/auth/passkey/finish",
		"/api/me/passkeys",
		"/api/me/passkeys/register/begin",
		"/api/me/passkeys/register/finish",
	} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		request.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(response, request)
		if response.Code != http.StatusServiceUnavailable {
			t.Errorf("POST %s = %d, want 503", path, response.Code)
		}
	}
}

func TestAppAndWebsiteShareAccountLock(t *testing.T) {
	h := appAuthHandler(t)
	h.signIn.accounts = bruteforce.NewWithPolicy(accountLockMaxFailures, accountLockDuration)
	t.Cleanup(h.signIn.accounts.Stop)
	attempt := func(path, password string, network int) int {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"email":"brute@example.com","password":%q}`, password)))
		request.Header.Set("Content-Type", "application/json")
		request.RemoteAddr = fmt.Sprintf("203.0.%d.1:4242", network)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		return response.Code
	}
	// Alternate the website and app sign-ins, each from its own network, so
	// no network ban trips before the account lock does.
	for i := 0; i < accountLockMaxFailures; i++ {
		path := "/api/auth/login"
		if i%2 == 1 {
			path = "/api/auth/token"
		}
		if code := attempt(path, "wrong password", i); code != http.StatusUnauthorized {
			t.Fatalf("failure %d on %s = %d, want 401", i, path, code)
		}
	}
	for i, path := range []string{"/api/auth/login", "/api/auth/token"} {
		if code := attempt(path, "correct horse battery", 100+i); code != http.StatusTooManyRequests {
			t.Fatalf("locked account on %s = %d, want 429", path, code)
		}
	}
}
