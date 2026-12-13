package main

import (
	"testing"
	"time"
)

func TestPoolRemoveAccountDropsItsPins(t *testing.T) {
	a, b := &Account{ID: "a", Type: AccountTypeCodex}, &Account{ID: "b", Type: AccountTypeCodex}
	p := newPoolState([]*Account{a, b}, false)
	for conversation, account := range map[string]string{"c1": "a", "c2": "a", "c3": "b"} {
		if err := p.pin(conversation, account); err != nil {
			t.Fatal(err)
		}
	}
	if p.account("a") != a || p.account("missing") != nil {
		t.Fatal("account lookup returned the wrong account")
	}
	p.removeAccount("a")
	if p.account("a") != nil || p.count() != 1 {
		t.Fatal("removed account is still in the pool")
	}
	if _, ok := p.convPin["c1"]; ok {
		t.Fatal("pin to the removed account survived")
	}
	if p.convPin["c3"] != "b" {
		t.Fatal("pin to another account was dropped")
	}
}

func TestPoolUnpinAccountKeepsTheAccount(t *testing.T) {
	a := &Account{ID: "a", Type: AccountTypeCodex}
	p := newPoolState([]*Account{a}, false)
	if err := p.pin("c1", "a"); err != nil {
		t.Fatal(err)
	}
	p.unpinAccount("a")
	if len(p.convPin) != 0 || len(p.convOwner) != 0 || len(p.convUpdatedAt) != 0 {
		t.Fatalf("pin state left behind: %v %v %v", p.convPin, p.convOwner, p.convUpdatedAt)
	}
	if p.account("a") != a {
		t.Fatal("unpinning removed the account")
	}
}

func TestPoolEvictExpiredPins(t *testing.T) {
	p := newPoolState([]*Account{{ID: "a", Type: AccountTypeCodex}}, false)
	if err := p.pin("old", "a"); err != nil {
		t.Fatal(err)
	}
	if err := p.pin("fresh", "a"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	p.convUpdatedAt["old"] = now.Add(-conversationPinTTL - time.Second)
	p.evictExpiredPins(now)
	if _, ok := p.convPin["old"]; ok {
		t.Fatal("expired pin survived")
	}
	if p.convPin["fresh"] != "a" {
		t.Fatal("fresh pin was evicted")
	}
}
