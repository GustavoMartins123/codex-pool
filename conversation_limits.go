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
	count, ownedBytes, totalBytes := 1, size, size
	for id, acc := range p.convPin {
		if id == key {
			continue
		}
		bytes := pinSize(p.convOwner[id], id, acc)
		totalBytes += bytes
		if conversationQuotaOwner(pinIdentity(p.convOwner[id], id)) == principal {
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

// makePinRoomLocked admits a pin that only the principal's own quota blocks by
// unpinning that principal's least recently updated pins. A pin just keeps a
// conversation on one account, so dropping the oldest costs at most a later
// account switch, whereas refusing the new pin failed the request itself: agy
// opens a conversation for every title, monitor and subagent call, so a busy
// principal filled its quota within hours and every new conversation got 429
// until old pins expired. Pins of other principals are never evicted, and the
// size and total-capacity limits still refuse.
func (p *poolState) makePinRoomLocked(owner, key, account string, now time.Time) error {
	for {
		err := p.checkPinLocked(owner, key, account, now)
		var policy *policyError
		if err == nil || !errors.As(err, &policy) || policy.Code != "conversation_pin_quota_exceeded" {
			return err
		}
		victim := p.oldestPrincipalPinLocked(conversationQuotaOwner(pinIdentity(owner, key)), key)
		if victim == "" {
			return err
		}
		p.unpinLocked(victim)
	}
}

func (p *poolState) oldestPrincipalPinLocked(principal, except string) string {
	var victim string
	var victimAt time.Time
	for id := range p.convPin {
		if id == except || conversationQuotaOwner(pinIdentity(p.convOwner[id], id)) != principal {
			continue
		}
		at := p.convUpdatedAt[id]
		if victim == "" || at.Before(victimAt) || (at.Equal(victimAt) && id < victim) {
			victim, victimAt = id, at
		}
	}
	return victim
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
