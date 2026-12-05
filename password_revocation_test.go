package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"codex-pool-proxy/internal/poolid"
	"codex-pool-proxy/internal/runnerproto"
)

func TestPasswordChangeRevokesCredentialsAndRunners(t *testing.T) {
	h, b, login, principalID := brokerFixture(t)
	client, err := h.passport.createClient(principalID, "laptop", nil)
	if err != nil {
		t.Fatal(err)
	}
	downloadBefore := h.passport.client(client.ID).DownloadToken
	identity := poolid.Join(principalID, client.ID)
	issuedBefore := time.Now()
	if _, _, ok := h.passport.authorizeIssuedCredential(identity, issuedBefore); !ok {
		t.Fatal("fixture credential was not valid before the change")
	}
	// Credentials carry second precision; change the password in a later
	// second than the one the credential was issued in.
	for time.Now().Unix() == issuedBefore.Unix() {
		time.Sleep(20 * time.Millisecond)
	}

	credential := pairedRunner(t, b, principalID)
	var stopped atomic.Bool
	live := &connectedRunner{
		id: credential.RunnerID, principal: principalID,
		hello:       runnerproto.Hello{Agents: []string{"codex"}, OS: "test", Arch: "test", CommandKeyID: runnerproto.CommandKeyID([]byte("own-runner-command-key-32-bytes!"))},
		out:         make(chan runnerproto.Message, 8),
		stop:        func() { stopped.Store(true) },
		lastSeen:    b.now(),
		connectedAt: time.Now().Add(-time.Minute),
	}
	if err := b.connectRunner(live); err != nil {
		t.Fatal(err)
	}

	if _, err := h.passport.ChangePrincipalPassword(principalID, principalID, "a brand new password"); err != nil {
		t.Fatal(err)
	}

	if _, _, ok := h.passport.authorizeIssuedCredential(identity, issuedBefore); ok {
		t.Fatal("a pool credential issued before the password change still works")
	}
	if _, _, ok := h.passport.authorizeIssuedCredential(identity, time.Now().Add(time.Second)); !ok {
		t.Fatal("a pool credential issued after the change was refused")
	}
	if h.passport.client(client.ID).DownloadToken == downloadBefore {
		t.Fatal("the client download secret did not rotate")
	}
	req := httptest.NewRequest(http.MethodGet, "/api/runner/ws", nil)
	req.Header.Set("Authorization", "Bearer "+credential.Token)
	if _, err := b.runnerCredential(req); err == nil {
		t.Fatal("a runner paired before the change could still authenticate")
	}
	b.now = func() time.Time { return time.Now() }
	if err := b.sweep(); err != nil {
		t.Fatal(err)
	}
	if !stopped.Load() {
		t.Fatal("the connected runner kept running after the change")
	}
	if w := appAuthRequest(h, http.MethodGet, "/api/auth/me", login.Token, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("app token after the change = %d", w.Code)
	}
}

func myPasswordRequest(token, csrf, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/me/password", bytes.NewBufferString(body))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: "pool_session", Value: token})
	r.AddCookie(&http.Cookie{Name: "pool_csrf", Value: csrf})
	r.Header.Set("X-CSRF-Token", csrf)
	return r
}

func TestMemberChangesOwnPassword(t *testing.T) {
	h := appAuthHandler(t)
	_, token, csrf, err := h.passport.login("brute@example.com", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, myPasswordRequest(token, csrf, `{"current_password":"wrong password here","new_password":"a brand new password"}`))
	if w.Code != http.StatusForbidden {
		t.Fatalf("wrong current password = %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, myPasswordRequest(token, csrf, `{"current_password":"correct horse battery","new_password":"short"}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("short new password = %d", w.Code)
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, myPasswordRequest(token, csrf, `{"current_password":"correct horse battery","new_password":"a brand new password"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("password change = %d %s", w.Code, w.Body.String())
	}
	var fresh string
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "pool_session" {
			fresh = cookie.Value
		}
	}
	if fresh == "" || fresh == token {
		t.Fatal("the browser that changed the password got no new session")
	}
	if principal, _ := h.passport.authenticate(myPasswordRequest(token, csrf, "")); principal != nil {
		t.Fatal("the old session survived the password change")
	}
	if _, _, _, err := h.passport.login("brute@example.com", "correct horse battery"); err == nil {
		t.Fatal("the old password still signs in")
	}
	if _, _, _, err := h.passport.login("brute@example.com", "a brand new password"); err != nil {
		t.Fatalf("the new password does not sign in: %v", err)
	}
}
