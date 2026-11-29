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
