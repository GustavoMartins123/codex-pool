package main

import (
	"strings"
	"time"
)

// pinnedForLocked returns the account key is pinned to for userID, or "" when
// the pin belongs to another principal. Every reader of a conversation pin
// goes through it, so one principal never lands on, or clears, another's pin.
// The caller holds p.mu.
func (p *poolState) pinnedForLocked(userID, key string) string {
	if owner := p.convOwner[key]; owner != "" && userID != "" && owner != userID {
		return ""
	}
	return p.convPin[key]
}

func (p *poolState) pin(conversationID, accountID string) error {
	return p.pinForUser("", conversationID, accountID)
}

func (p *poolState) pinForUser(userID, conversationID, accountID string) error {
	if conversationID == "" || accountID == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pinForUserLocked(userID, conversationID, accountID, time.Now())
}

func (p *poolState) pinForUserLocked(userID, conversationID, accountID string, now time.Time) error {
	if conversationID == "" || accountID == "" {
		return nil
	}
	userID = pinIdentity(userID, conversationID)
	if err := p.makePinRoomLocked(userID, conversationID, accountID, now); err != nil {
		return err
	}
	if p.convPin == nil {
		p.convPin = make(map[string]string)
	}
	if p.convOwner == nil {
		p.convOwner = make(map[string]string)
	}
	if p.convUpdatedAt == nil {
		p.convUpdatedAt = make(map[string]time.Time)
	}
	p.convPin[conversationID] = accountID
	if userID != "" {
		p.convOwner[conversationID] = userID
	} else {
		delete(p.convOwner, conversationID)
	}
	p.convUpdatedAt[conversationID] = now
	return nil
}

func (p *poolState) unpinLocked(conversationID string) {
	if conversationID == "" {
		return
	}
	delete(p.convPin, conversationID)
	delete(p.convOwner, conversationID)
	delete(p.convUpdatedAt, conversationID)
}

func (p *poolState) evictOldestPinsLocked(now time.Time) {
	for id, updated := range p.convUpdatedAt {
		if !updated.Add(conversationPinTTL).After(now) {
			p.unpinLocked(id)
		}
	}
}

// conversationPinKey namespaces conversation pinning by user/principal ID to prevent
// cross-user account stickiness collisions and pinning hijacking.
func conversationPinKey(userID, conversationID string) string {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return ""
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return conversationID
	}
	return userID + "\x00" + conversationID
}

// unpinAccount drops every conversation pinned to the account.
func (p *poolState) unpinAccount(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.unpinAccountLocked(id)
}

func (p *poolState) unpinAccountLocked(id string) {
	for conversation, pinned := range p.convPin {
		if pinned == id {
			p.unpinLocked(conversation)
		}
	}
}

// evictExpiredPins drops conversation pins older than the pin TTL.
func (p *poolState) evictExpiredPins(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.evictOldestPinsLocked(now)
}
