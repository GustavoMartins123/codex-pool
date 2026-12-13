package main

import (
	"errors"
	"testing"
	"time"
)

func TestOAuthSessionStoreClaimRequiresTheStartingActor(t *testing.T) {
	var store oauthSessionStore[*CodexOAuthSession]
	store.put("verifier", &CodexOAuthSession{ActorID: "alice", CreatedAt: time.Now()})

	// Another actor sees the session but cannot consume it.
	if session, ok := store.claim("verifier", "bob"); !ok || session.ActorID != "alice" {
		t.Fatalf("claim by another actor = (%v, %v)", session, ok)
	}
	if _, ok := store.claim("verifier", "alice"); !ok {
		t.Fatal("starting actor could not claim the session")
	}
	if _, ok := store.claim("verifier", "alice"); ok {
		t.Fatal("a claimed session was claimed twice")
	}
}

func TestOAuthSessionStoreSweepDropsExpiredSessions(t *testing.T) {
	var store oauthSessionStore[*ClaudeOAuthSession]
	now := time.Now()
	store.put("old", &ClaudeOAuthSession{ActorID: "alice", CreatedAt: now.Add(-oauthSessionTTL - time.Second)})
	store.put("fresh", &ClaudeOAuthSession{ActorID: "alice", CreatedAt: now})
	store.sweep(now)
	if _, ok := store.claim("old", "alice"); ok {
		t.Fatal("expired session survived the sweep")
	}
	if _, ok := store.claim("fresh", "alice"); !ok {
		t.Fatal("fresh session was swept")
	}
	store.put("gone", &ClaudeOAuthSession{ActorID: "alice", CreatedAt: now})
	store.remove("gone")
	if _, ok := store.claim("gone", "alice"); ok {
		t.Fatal("removed session is still stored")
	}
}

func TestZAILoginSessionsStartAndPoll(t *testing.T) {
	var store zaiLoginSessions
	session := &zaiLoginSession{actor: "alice", flowID: "flow", pollToken: "poll", status: "pending", expiresAt: time.Now().Add(time.Minute)}
	if !store.start("one", "alice", session) {
		t.Fatal("first login refused")
	}
	if _, step, _, _, _ := store.beginPoll("missing", "alice"); step != zaiPollNotFound {
		t.Fatalf("unknown session step = %v", step)
	}
	if _, step, _, _, _ := store.beginPoll("one", "bob"); step != zaiPollForbidden {
		t.Fatalf("other actor step = %v", step)
	}
	got, step, _, flowID, pollToken := store.beginPoll("one", "alice")
	if step != zaiPollExchange || got != session || flowID != "flow" || pollToken != "poll" {
		t.Fatalf("beginPoll = (%v, %q, %q)", step, flowID, pollToken)
	}
	// While the exchange runs, the actor cannot start another login.
	if store.start("two", "alice", &zaiLoginSession{actor: "alice", status: "pending"}) {
		t.Fatal("a second login started during an exchange")
	}
	if status := store.finishPoll(session, nil, errors.New("declined")); status["status"] != "error" || status["error"] != "declined" {
		t.Fatalf("finishPoll = %v", status)
	}
	if _, step, status, _, _ := store.beginPoll("one", "alice"); step != zaiPollDone || status["status"] != "error" {
		t.Fatalf("finished login step = %v status = %v", step, status)
	}
	if !store.start("two", "alice", &zaiLoginSession{actor: "alice", status: "pending"}) {
		t.Fatal("login refused after the previous one finished")
	}
	if _, step, _, _, _ := store.beginPoll("one", "alice"); step != zaiPollNotFound {
		t.Fatal("the actor's finished login was not dropped by the new start")
	}
}

func TestZAILoginSessionsExpirePendingLogins(t *testing.T) {
	var store zaiLoginSessions
	store.start("one", "alice", &zaiLoginSession{actor: "alice", status: "pending", expiresAt: time.Now().Add(-time.Second)})
	if _, step, status, _, _ := store.beginPoll("one", "alice"); step != zaiPollDone || status["error"] != "Z.ai login expired" {
		t.Fatalf("expired login step = %v status = %v", step, status)
	}
}

func qwenLoginStatus(t *testing.T, err error) int {
	t.Helper()
	var refusal *qwenLoginError
	if !errors.As(err, &refusal) {
		t.Fatalf("error %v is not a login refusal", err)
	}
	return refusal.status
}

func TestQwenLoginSessionsStartReplacesTheActorsLogin(t *testing.T) {
	var store qwenLoginSessions
	now := time.Now()
	first := &qwenLoginSession{actor: "alice", verifier: "v1", status: "pending", expiresAt: now.Add(time.Minute)}
	if err := store.start("one", first, now); err != nil {
		t.Fatal(err)
	}
	if err := store.start("two", &qwenLoginSession{actor: "alice", status: "pending", expiresAt: now.Add(time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	if store.byID["one"] != nil || first.verifier != "" {
		t.Fatal("the actor's earlier login was kept or kept its verifier")
	}
	store.byID["two"].status = "exchanging"
	if err := store.start("three", &qwenLoginSession{actor: "alice", status: "pending"}, now); qwenLoginStatus(t, err) != 409 {
		t.Fatalf("start during an exchange = %v", err)
	}
	if err := store.start("four", &qwenLoginSession{actor: "bob", status: "pending", expiresAt: now.Add(time.Minute)}, now); err != nil {
		t.Fatalf("another actor was blocked: %v", err)
	}
}

func TestQwenLoginSessionsAuthorizeAndComplete(t *testing.T) {
	var store qwenLoginSessions
	now := time.Now()
	session := &qwenLoginSession{actor: "alice", state: "state", verifier: "verifier", status: "pending", expiresAt: now.Add(time.Minute)}
	if err := store.start("one", session, now); err != nil {
		t.Fatal(err)
	}
	callback := qwenOAuthRedirectURI + "?state=state&code=code"
	if _, _, _, err := store.beginAuthorize("one", "bob", callback, now); qwenLoginStatus(t, err) != 403 {
		t.Fatalf("authorize by another actor = %v", err)
	}
	if _, _, _, err := store.beginAuthorize("one", "alice", qwenOAuthRedirectURI+"?state=other&code=code", now); qwenLoginStatus(t, err) != 400 || session.status != "pending" {
		t.Fatalf("mismatched state = %v, status %q", err, session.status)
	}
	got, code, verifier, err := store.beginAuthorize("one", "alice", callback, now)
	if err != nil || got != session || code != "code" || verifier != "verifier" || session.verifier != "" {
		t.Fatalf("beginAuthorize = (%q, %q, %v), stored verifier %q", code, verifier, err, session.verifier)
	}
	if _, _, _, err := store.beginAuthorize("one", "alice", callback, now); qwenLoginStatus(t, err) != 409 {
		t.Fatalf("second authorize = %v", err)
	}
	if view := store.authorized(session, qwenOAuthTokens{}, nil); view == nil || view["status"] != "awaiting_key" {
		t.Fatalf("authorized = %v", view)
	}
	if _, err := store.beginComplete("one", "alice", now); err != nil || session.status != "exchanging" {
		t.Fatalf("beginComplete = %v, status %q", err, session.status)
	}
	if view := store.finish(session, "qwen_1", nil); view["status"] != "complete" || view["account_id"] != "qwen_1" || session.oauth != nil {
		t.Fatalf("finish = %v", view)
	}
}

func TestQwenLoginSessionsLinkingFinishesAfterAuthorize(t *testing.T) {
	var store qwenLoginSessions
	session := &qwenLoginSession{actor: "alice", accountID: "qwen_1", status: "exchanging"}
	if view := store.authorized(session, qwenOAuthTokens{}, nil); view != nil || session.oauth == nil {
		t.Fatalf("authorized for a linked account = %v", view)
	}
	failed := &qwenLoginSession{actor: "alice", verifier: "v", status: "exchanging"}
	if view := store.authorized(failed, qwenOAuthTokens{}, errors.New("denied")); view["status"] != "error" || view["error"] != "denied" {
		t.Fatalf("failed exchange = %v", view)
	}
}

func TestQwenLoginSessionsExpireOnLookup(t *testing.T) {
	var store qwenLoginSessions
	now := time.Now()
	session := &qwenLoginSession{actor: "alice", verifier: "v", status: "awaiting_key", expiresAt: now.Add(-time.Second)}
	store.byID = map[string]*qwenLoginSession{"one": session}
	if _, err := store.beginComplete("one", "alice", now); qwenLoginStatus(t, err) != 410 || session.status != "error" || session.verifier != "" {
		t.Fatalf("expired complete = %v, status %q", err, session.status)
	}
}

func TestAntigravityOAuthSessionsBeginOnce(t *testing.T) {
	var store antigravityOAuthSessionStore
	session := &antigravityOAuthSession{ID: "one", State: "state", CreatedAt: time.Now(), Status: "pending"}
	stale := &antigravityOAuthSession{ID: "old", State: "old-state", CreatedAt: time.Now().Add(-antigravityOAuthSessionTTL - time.Second), Status: "pending"}
	store.add(stale)
	store.add(session)
	if store.lookup("old") != nil || store.lookupState("old-state") != nil {
		t.Fatal("expired login survived add")
	}
	if store.lookupState("state") != session {
		t.Fatal("login not found by state")
	}
	if _, done, err := store.begin(session); done || err != nil {
		t.Fatalf("first begin = (%v, %v)", done, err)
	}
	if _, _, err := store.begin(session); err == nil {
		t.Fatal("a login was exchanged twice")
	}
	store.complete(session, "antigravity_1")
	if accountID, done, err := store.begin(session); !done || err != nil || accountID != "antigravity_1" {
		t.Fatalf("begin after completion = (%q, %v, %v)", accountID, done, err)
	}
	store.fail(session, "declined")
	if _, status, _, message := store.progress("one"); status != "error" || message != "declined" {
		t.Fatalf("progress = (%q, %q)", status, message)
	}
}
