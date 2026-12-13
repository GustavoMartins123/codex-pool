package main

import (
	"testing"

	"codex-pool-proxy/internal/poolid"
)

func TestPassportClientAccessorsReturnCopies(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "passport-client-test-key")
	p, err := newPassportStore(testUsageStore(t).db)
	if err != nil {
		t.Fatal(err)
	}
	addTestPassportOperator(t, p, "alice")
	addTestPassportOperator(t, p, "bob")
	mine, err := p.createClient("alice", "laptop", nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := p.createClient("bob", "desktop", nil)
	if err != nil {
		t.Fatal(err)
	}

	got := p.client(mine.ID)
	if got == nil || got.PrincipalID != "alice" {
		t.Fatalf("client = %+v", got)
	}
	got.Label = "changed"
	if p.client(mine.ID).Label != "laptop" {
		t.Fatal("client returned the stored credential, not a copy")
	}
	if p.client("missing") != nil {
		t.Fatal("unknown client found")
	}

	clients := p.clientsOf("alice")
	if len(clients) != 1 || clients[0].ID != mine.ID {
		t.Fatalf("clientsOf(alice) = %d clients", len(clients))
	}
	clients[0].Status = "revoked"
	if p.client(mine.ID).Status == "revoked" {
		t.Fatal("clientsOf returned the stored credential, not a copy")
	}

	identities := p.usageIdentities()
	for _, want := range []string{"alice", "bob", poolid.Join("alice", mine.ID), poolid.Join("bob", other.ID)} {
		if !identities[want] {
			t.Fatalf("usage identities miss %q: %v", want, identities)
		}
	}
}
