package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"codex-pool-proxy/internal/poolid"
)

const (
	conversationMemoryTTL       = 6 * time.Hour
	maxPinsPerPrincipal         = 128
	maxPinBytes                 = 4096
	maxPinBytesPerPrincipal     = 64 << 10
	maxPinBytesTotal            = 4 << 20
	maxContextBytes             = 20 << 20
	maxContextBytesPerPrincipal = 80 << 20
	maxContextBytesTotal        = 512 << 20
	maxContextsPerPrincipal     = 64
)

func conversationQuotaOwner(identity string) string {
	principal, _ := poolid.Split(identity)
	return principal
}

func pinIdentity(owner, key string) string {
	if owner != "" {
		return owner
	}
	if head, _, ok := strings.Cut(key, "\x00"); ok {
		if strings.HasPrefix(head, "antigravity:") {
			parts := strings.SplitN(head, ":", 3)
			if len(parts) == 3 {
				head = parts[2]
			}
		}
		return head
	}
	return ""
}

func pinSize(owner, key, account string) int { return len(owner) + 2*len(key) + len(account) + 192 }

func (p *poolState) checkPinLocked(owner, key, account string, now time.Time) error {
	p.evictOldestPinsLocked(now)
	size := pinSize(owner, key, account)
	if size > maxPinBytes {
		return accountControlError("conversation_pin_too_large", 413)
	}
	principal := conversationQuotaOwner(pinIdentity(owner, key))
	riders := p.pinRidersLocked(owner, key)
	count, ownedBytes, totalBytes := 1, size, size
	if riders[key] {
		count, ownedBytes = 0, 0
	}
	for id, acc := range p.convPin {
		if id == key {
			continue
		}
		bytes := pinSize(p.convOwner[id], id, acc)
		totalBytes += bytes
		if !riders[id] && conversationQuotaOwner(pinIdentity(p.convOwner[id], id)) == principal {
			count++
			ownedBytes += bytes
		}
	}
	_, exists := p.convPin[key]
	if count > maxPinsPerPrincipal || ownedBytes > maxPinBytesPerPrincipal {
		return accountControlError("conversation_pin_quota_exceeded", 429)
	}
	if !exists && len(p.convPin) >= maxConversationPins || totalBytes > maxPinBytesTotal {
		return accountControlError("conversation_pin_capacity_exceeded", 503)
	}
	return nil
}

// antigravityModelPinBase returns the conversation key that a per-model
// Antigravity pin (antigravity:<model>:<conversation>) belongs to.
func antigravityModelPinBase(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, "antigravity:")
	if !ok {
		return "", false
	}
	_, base, ok := strings.Cut(rest, ":")
	return base, ok && base != ""
}

// pinRidersLocked returns the per-model Antigravity pins that ride on their
// conversation's pin, as if key were pinned for owner. An Antigravity
// conversation holds a conversation pin plus one pin per model, so the model
// pin still sends a conversation back to its account when it returns to a
// model after using another. Counting both made a conversation cost two of
// the principal's slots and bytes. One model pin per conversation, the
// lexically first, rides free of the principal's count and bytes while its
// conversation is pinned for the same principal; further models count as
// before, so switching models cannot grow a principal's share without bound.
// Riders still count toward the pool's total capacity.
func (p *poolState) pinRidersLocked(owner, key string) map[string]bool {
	chosen := make(map[string]string)
	consider := func(id, idOwner string) {
		base, ok := antigravityModelPinBase(id)
		if !ok {
			return
		}
		baseOwner := owner
		if base != key {
			if _, pinned := p.convPin[base]; !pinned {
				return
			}
			baseOwner = p.convOwner[base]
		}
		if conversationQuotaOwner(pinIdentity(idOwner, id)) != conversationQuotaOwner(pinIdentity(baseOwner, base)) {
			return
		}
		if current, ok := chosen[base]; !ok || id < current {
			chosen[base] = id
		}
	}
	for id := range p.convPin {
		if id != key {
			consider(id, p.convOwner[id])
		}
	}
	consider(key, owner)
	riders := make(map[string]bool, len(chosen))
	for _, id := range chosen {
		riders[id] = true
	}
	return riders
}

// makePinRoomLocked admits a pin that only the principal's own quota blocks by
// unpinning that principal's least recently updated conversations. A pin just
// keeps a conversation on one account, so dropping the oldest costs at most a
// later account switch, whereas refusing the new pin failed the request
// itself: agy opens a conversation for every monitor and subagent call, so a
// busy principal filled its quota within hours and every new conversation got
// 429 until old pins expired. Pins of other principals are never evicted, and
// the size and total-capacity limits still refuse.
func (p *poolState) makePinRoomLocked(owner, key, account string, now time.Time) error {
	for {
		err := p.checkPinLocked(owner, key, account, now)
		var policy *policyError
		if err == nil || !errors.As(err, &policy) || policy.Code != "conversation_pin_quota_exceeded" {
			return err
		}
		victim := p.oldestPrincipalPinLocked(owner, key)
		if victim == "" {
			return err
		}
		p.unpinConversationLocked(victim)
	}
}

// oldestPrincipalPinLocked picks the least recently updated pin that takes a
// slot of the principal pinning key for owner. Riders leave with their
// conversation, and neither key nor the conversation it belongs to is picked.
func (p *poolState) oldestPrincipalPinLocked(owner, key string) string {
	principal := conversationQuotaOwner(pinIdentity(owner, key))
	keyBase, _ := antigravityModelPinBase(key)
	riders := p.pinRidersLocked(owner, key)
	var victim string
	var victimAt time.Time
	for id := range p.convPin {
		if id == key || id == keyBase || riders[id] || conversationQuotaOwner(pinIdentity(p.convOwner[id], id)) != principal {
			continue
		}
		at := p.convUpdatedAt[id]
		if victim == "" || at.Before(victimAt) || (at.Equal(victimAt) && id < victim) {
			victim, victimAt = id, at
		}
	}
	return victim
}

// unpinConversationLocked drops a pin and, when it is a conversation pin, the
// per-model Antigravity pins that belong to it, so evicting a conversation
// frees all of its slots and leaves none of its model pins behind.
func (p *poolState) unpinConversationLocked(id string) {
	p.unpinLocked(id)
	if _, isModelPin := antigravityModelPinBase(id); isModelPin {
		return
	}
	for other := range p.convPin {
		if base, ok := antigravityModelPinBase(other); ok && base == id {
			p.unpinLocked(other)
		}
	}
}

func cloneHandoffRecord(record conversationHandoffRecord) (conversationHandoffRecord, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return conversationHandoffRecord{}, err
	}
	var copy conversationHandoffRecord
	err = json.Unmarshal(raw, &copy)
	copy.Bytes = record.Bytes
	return copy, err
}

func (s *conversationHandoffStore) pruneLocked(now time.Time) {
	for key, record := range s.records {
		if !record.State.UpdatedAt.Add(conversationMemoryTTL).After(now) {
			delete(s.records, key)
		}
	}
}

func (s *conversationHandoffStore) saveLocked(key conversationKey, record conversationHandoffRecord) error {
	if len(key.owner)+len(key.conversationID) > maxPinBytes {
		return fmt.Errorf("conversation identity exceeds memory limit")
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	record.Bytes = len(raw) + len(key.owner) + len(key.conversationID) + 512
	if record.Bytes > maxContextBytes {
		return fmt.Errorf("conversation exceeds byte limit")
	}
	owner := conversationQuotaOwner(key.owner)
	count, ownedBytes, totalBytes := 1, record.Bytes, record.Bytes
	for other, existing := range s.records {
		if other == key {
			continue
		}
		totalBytes += existing.Bytes
		if conversationQuotaOwner(other.owner) == owner {
			count++
			ownedBytes += existing.Bytes
		}
	}
	if count > maxContextsPerPrincipal || ownedBytes > maxContextBytesPerPrincipal {
		return fmt.Errorf("conversation memory quota exceeded")
	}
	_, exists := s.records[key]
	if !exists && len(s.records) >= contextHandoffMaxConversations || totalBytes > maxContextBytesTotal {
		return fmt.Errorf("conversation memory capacity exceeded")
	}
	s.records[key] = record
	return nil
}

func (s *conversationHandoffStore) saveOutcomeLocked(key conversationKey, record conversationHandoffRecord) error {
	if err := s.saveLocked(key, record); err != nil {
		if previous, ok := s.records[key]; ok {
			previous.Fault = err.Error()
			s.records[key] = previous
		}
		log.Printf("conversation retention failed: %v", err)
		return err
	}
	return nil
}

func (h *proxyHandler) startConversationCleanup(ctx context.Context) {
	store := h.contextHandoff
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				h.pool.evictExpiredPins(now)
				store.mu.Lock()
				store.pruneLocked(now)
				store.mu.Unlock()
			}
		}
	}()
}
