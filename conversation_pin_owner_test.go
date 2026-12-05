package main

import (
	"testing"

	"codex-pool-proxy/internal/routing"
)

func TestPinnedForLockedHonoursTheOwner(t *testing.T) {
	p := newPoolState([]*Account{{ID: "acc-a", Type: AccountTypeCodex}}, false)
	if err := p.pinForUser("alice", "conv-1", "acc-a"); err != nil {
		t.Fatal(err)
	}
	if err := p.pin("conv-shared", "acc-a"); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, tc := range []struct {
		user, key, want string
	}{
		{"alice", "conv-1", "acc-a"},
		{"bob", "conv-1", ""},
		{"", "conv-1", "acc-a"},
		{"bob", "conv-shared", "acc-a"},
	} {
		if got := p.pinnedForLocked(tc.user, tc.key); got != tc.want {
			t.Errorf("pinnedForLocked(%q, %q) = %q, want %q", tc.user, tc.key, got, tc.want)
		}
	}
}

func TestCyberPinBindsItsOwner(t *testing.T) {
	regular := &Account{ID: "regular", Type: AccountTypeCodex, PlanType: "pro"}
	cyber := &Account{ID: "cyber", Type: AccountTypeCodex, PlanType: "pro", codex: codexAccountState{CyberAccess: true}}
	h := &proxyHandler{cfg: &config{}, pool: newPoolState([]*Account{regular, cyber}, false)}
	if !h.pinConversationToCyberAccess("alice", "conv-cyber", AccountTypeCodex, "", "", regular.ID, "req") {
		t.Fatal("no cyber account was pinned")
	}
	h.pool.mu.Lock()
	defer h.pool.mu.Unlock()
	if owner := h.pool.convOwner["conv-cyber"]; owner != "alice" {
		t.Fatalf("cyber pin owner = %q, want alice", owner)
	}
	if got := h.pool.pinnedForLocked("bob", "conv-cyber"); got != "" {
		t.Fatalf("another principal followed the cyber pin to %q", got)
	}
}

func TestAntigravitySelectionLeavesAnotherPrincipalsPin(t *testing.T) {
	codex := &Account{ID: "codex-a", Type: AccountTypeCodex, PlanType: "pro"}
	p := newPoolState([]*Account{codex}, false)
	if err := p.pinForUser("alice", "conv-1", codex.ID); err != nil {
		t.Fatal(err)
	}
	// Bob's Antigravity request on the same conversation ID must neither use
	// nor clear Alice's pin to her Codex account.
	_, _ = p.selectAntigravityAccount(routing.Request{UserID: "bob", ConversationID: "conv-1", Provider: string(AccountTypeAntigravity), Model: "gemini-test"})
	p.mu.Lock()
	defer p.mu.Unlock()
	if got := p.convPin["conv-1"]; got != codex.ID {
		t.Fatalf("Alice's pin = %q after Bob's request, want %q", got, codex.ID)
	}
}
