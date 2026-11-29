package main

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// Codex mints the opaque x-codex-turn-state blob per account (bound to the
// outbound identity the account used). A client echo minted by account A and
// replayed to account B is a contradiction real Codex never produces — only a
// proxy chain creates it, on failover retries and hot-swaps. Track which
// account minted the blob the downstream client currently holds, and strip a
// known cross-account echo before it reaches upstream.
//
// This is the anti-contamination half of sub2api's ticket system, without the
// harvester: we never synthesize traffic or store blobs, we only stop
// forwarding a blob to an account that did not mint it. Unknown origin (no
// record, expired record, first turn) passes through untouched.

const codexTurnStateHeader = "x-codex-turn-state"

// codexTurnStateProvenanceTTL bounds a stale mapping. Upstream tickets live
// about an hour, so an entry older than that no longer describes what the
// client holds.
const codexTurnStateProvenanceTTL = time.Hour

type codexTurnStateOrigin struct {
	accountID string
	expiresAt time.Time
}

// codexTurnStateSeed keys a downstream session. The pool credential must be
// part of the key because unrelated pool users can reuse the same
// conversation/session string. Empty means untrackable: keep passthrough.
func codexTurnStateSeed(userID, conversationID string) string {
	userID = strings.TrimSpace(userID)
	conversationID = strings.TrimSpace(conversationID)
	if userID == "" || conversationID == "" {
		return ""
	}
	return userID + "\x00" + conversationID
}

// noteCodexTurnState records which account minted the turn-state blob just
// committed downstream. Call only when the client confirmedly received the
// blob (response headers written, attempt not discarded by failover),
// otherwise a dropped attempt poisons the next request's guard.
func (h *proxyHandler) noteCodexTurnState(userID, conversationID string, acc *Account, state string) {
	if h == nil || acc == nil || acc.Type != AccountTypeCodex {
		return
	}
	if strings.TrimSpace(state) == "" {
		return
	}
	seed := codexTurnStateSeed(userID, conversationID)
	if seed == "" {
		return
	}
	h.turnStates.record(seed, acc.ID)
}

// guardCodexTurnStateEcho strips a client-echoed turn-state blob known to be
// minted by a different account than the one about to serve the request.
// Same-account and unknown-origin echoes pass through unchanged.
func (h *proxyHandler) guardCodexTurnStateEcho(userID, conversationID string, acc *Account, header http.Header) {
	if h == nil || acc == nil || acc.Type != AccountTypeCodex || header == nil {
		return
	}
	if strings.TrimSpace(header.Get(codexTurnStateHeader)) == "" {
		return
	}
	seed := codexTurnStateSeed(userID, conversationID)
	if seed == "" {
		return
	}
	accountID, ok := h.turnStates.origin(seed)
	if !ok {
		return
	}
	if accountID != acc.ID {
		header.Del(codexTurnStateHeader)
	}
}

// codexTurnStates tracks which Codex account minted the x-codex-turn-state
// blob each downstream session currently holds, so failover retries and
// hot-swaps can strip a known cross-account echo instead of replaying it to
// an account that did not mint it.
type codexTurnStates struct {
	mu      sync.Mutex
	origins map[string]codexTurnStateOrigin
	writes  uint64
}

// record notes that accountID minted the blob for seed. Every 256th write
// sweeps expired entries.
func (s *codexTurnStates) record(seed, accountID string) {
	s.mu.Lock()
	if s.origins == nil {
		s.origins = map[string]codexTurnStateOrigin{}
	}
	s.origins[seed] = codexTurnStateOrigin{accountID: accountID, expiresAt: time.Now().Add(codexTurnStateProvenanceTTL)}
	s.writes++
	sweep := s.writes%256 == 0
	if sweep {
		now := time.Now()
		for key, origin := range s.origins {
			if origin.expiresAt.IsZero() || !now.Before(origin.expiresAt) {
				delete(s.origins, key)
			}
		}
	}
	s.mu.Unlock()
}

// origin returns the account that minted the blob for seed, dropping an
// expired entry.
func (s *codexTurnStates) origin(seed string) (string, bool) {
	s.mu.Lock()
	origin, ok := s.origins[seed]
	if ok && (origin.expiresAt.IsZero() || !time.Now().Before(origin.expiresAt)) {
		delete(s.origins, seed)
		ok = false
	}
	s.mu.Unlock()
	return origin.accountID, ok
}
