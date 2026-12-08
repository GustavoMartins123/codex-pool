package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"codex-pool-proxy/internal/atomicfile"
)

// Conversation pins, account LastUsed and the Antigravity writeTrajectoryAcls
// cache live in memory. Without a snapshot, a container restart in the middle
// of a conversation moves it to whichever account scores best at that moment
// and repeats writeTrajectoryAcls for trajectories the account already owns,
// neither of which the official client ever does. The snapshot is a sidecar of
// the usage store: it holds no credentials, only account IDs, conversation
// keys and timestamps, and every entry keeps its original expiry.
const (
	poolSessionStateVersion      = 1
	poolSessionStateSuffix       = ".session-state.json"
	poolSessionStateSaveInterval = 30 * time.Second
	poolSessionStateMaxBytes     = 16 << 20
	// poolSessionStateClockSkew tolerates small clock differences between the
	// process that wrote the snapshot and the one reading it.
	poolSessionStateClockSkew = time.Minute
)

type poolSessionPin struct {
	Key       string    `json:"key"`
	AccountID string    `json:"account_id"`
	Owner     string    `json:"owner,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

type poolSessionTrajectoryACL struct {
	AccountID    string    `json:"account_id"`
	TrajectoryID string    `json:"trajectory_id"`
	RecordedAt   time.Time `json:"recorded_at"`
}

type poolSessionState struct {
	Version        int                        `json:"version"`
	SavedAt        time.Time                  `json:"saved_at"`
	Pins           []poolSessionPin           `json:"pins,omitempty"`
	LastUsed       map[string]time.Time       `json:"last_used,omitempty"`
	TrajectoryACLs []poolSessionTrajectoryACL `json:"trajectory_acls,omitempty"`
}

type poolSessionRestoreStats struct {
	Pins, LastUsed, TrajectoryACLs int
}

func poolSessionStatePath(storePath string) string {
	storePath = strings.TrimSpace(storePath)
	if storePath == "" {
		return ""
	}
	return storePath + poolSessionStateSuffix
}

// exportSessionState captures the unexpired pins, every account's LastUsed and
// the unexpired trajectory ACL cache, sorted so unchanged state encodes to the
// same bytes.
func (p *poolState) exportSessionState(now time.Time) poolSessionState {
	state := poolSessionState{Version: poolSessionStateVersion}
	if p == nil {
		return state
	}
	p.mu.RLock()
	for key, accountID := range p.convPin {
		updated := p.convUpdatedAt[key]
		if key == "" || accountID == "" || !updated.Add(conversationPinTTL).After(now) {
			continue
		}
		state.Pins = append(state.Pins, poolSessionPin{Key: key, AccountID: accountID, Owner: p.convOwner[key], UpdatedAt: updated.UTC()})
	}
	accounts := append([]*Account(nil), p.accounts...)
	rt := p.antigravity
	p.mu.RUnlock()
	sort.Slice(state.Pins, func(i, j int) bool { return state.Pins[i].Key < state.Pins[j].Key })

	for _, account := range accounts {
		if account == nil || account.ID == "" {
			continue
		}
		account.mu.Lock()
		lastUsed := account.LastUsed
		account.mu.Unlock()
		if lastUsed.IsZero() {
			continue
		}
		if state.LastUsed == nil {
			state.LastUsed = make(map[string]time.Time)
		}
		state.LastUsed[account.ID] = lastUsed.UTC()
	}
	state.TrajectoryACLs = rt.exportTrajectoryACLs(now)
	return state
}

// restoreSessionState merges a snapshot into the live pool. Live state wins:
// a pin that already exists is kept, LastUsed only moves forward, and entries
// for accounts that are gone, dead or disabled are dropped, as are entries past
// their TTL. Pins go through the same quota checks as new ones, newest first,
// so a snapshot can never exceed the limits a running pool enforces.
func (p *poolState) restoreSessionState(state poolSessionState, now time.Time) poolSessionRestoreStats {
	var stats poolSessionRestoreStats
	if p == nil || state.Version != poolSessionStateVersion {
		return stats
	}
	latest := now.Add(poolSessionStateClockSkew)
	pins := append([]poolSessionPin(nil), state.Pins...)
	sort.SliceStable(pins, func(i, j int) bool { return pins[i].UpdatedAt.After(pins[j].UpdatedAt) })

	p.mu.Lock()
	live := make(map[string]*Account, len(p.accounts))
	known := make(map[string]bool, len(p.accounts))
	for _, account := range p.accounts {
		if account == nil || account.ID == "" {
			continue
		}
		known[account.ID] = true
		if !account.Dead && !account.Disabled {
			live[account.ID] = account
		}
	}
	for _, pin := range pins {
		if pin.Key == "" || live[pin.AccountID] == nil || pin.UpdatedAt.After(latest) || !pin.UpdatedAt.Add(conversationPinTTL).After(now) {
			continue
		}
		if _, exists := p.convPin[pin.Key]; exists {
			continue
		}
		owner := pinIdentity(pin.Owner, pin.Key)
		if p.checkPinLocked(owner, pin.Key, pin.AccountID, now) != nil {
			continue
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
		p.convPin[pin.Key] = pin.AccountID
		if owner != "" {
			p.convOwner[pin.Key] = owner
		}
		p.convUpdatedAt[pin.Key] = pin.UpdatedAt
		stats.Pins++
	}
	rt := p.antigravity
	p.mu.Unlock()

	for accountID, lastUsed := range state.LastUsed {
		account := live[accountID]
		if account == nil || lastUsed.IsZero() || lastUsed.After(latest) {
			continue
		}
		account.mu.Lock()
		if lastUsed.After(account.LastUsed) {
			account.LastUsed = lastUsed
			stats.LastUsed++
		}
		account.mu.Unlock()
	}
	stats.TrajectoryACLs = rt.restoreTrajectoryACLs(state.TrajectoryACLs, known, now)
	return stats
}

func (rt *antigravityRuntime) exportTrajectoryACLs(now time.Time) []poolSessionTrajectoryACL {
	if rt == nil {
		return nil
	}
	rt.aclMu.Lock()
	out := make([]poolSessionTrajectoryACL, 0, len(rt.trajectoryACLs))
	for key, recorded := range rt.trajectoryACLs {
		if now.Sub(recorded) >= antigravityTrajectoryACLTTL {
			continue
		}
		accountID, trajectoryID, ok := strings.Cut(key, "\x00")
		if !ok || accountID == "" || trajectoryID == "" {
			continue
		}
		out = append(out, poolSessionTrajectoryACL{AccountID: accountID, TrajectoryID: trajectoryID, RecordedAt: recorded.UTC()})
	}
	rt.aclMu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].AccountID != out[j].AccountID {
			return out[i].AccountID < out[j].AccountID
		}
		return out[i].TrajectoryID < out[j].TrajectoryID
	})
	if len(out) == 0 {
		return nil
	}
	return out
}

// restoreTrajectoryACLs reinstates unexpired cache entries for known
// accounts, newest first, up to antigravityTrajectoryACLMaxEntries.
func (rt *antigravityRuntime) restoreTrajectoryACLs(entries []poolSessionTrajectoryACL, knownAccounts map[string]bool, now time.Time) int {
	if rt == nil || len(entries) == 0 {
		return 0
	}
	sorted := append([]poolSessionTrajectoryACL(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].RecordedAt.After(sorted[j].RecordedAt) })
	latest := now.Add(poolSessionStateClockSkew)
	rt.aclMu.Lock()
	defer rt.aclMu.Unlock()
	if rt.trajectoryACLs == nil {
		rt.trajectoryACLs = make(map[string]time.Time)
	}
	restored := 0
	for _, entry := range sorted {
		if len(rt.trajectoryACLs) >= antigravityTrajectoryACLMaxEntries {
			break
		}
		accountID, trajectoryID := strings.TrimSpace(entry.AccountID), strings.TrimSpace(entry.TrajectoryID)
		if accountID == "" || trajectoryID == "" || !knownAccounts[accountID] || entry.RecordedAt.After(latest) || now.Sub(entry.RecordedAt) >= antigravityTrajectoryACLTTL {
			continue
		}
		key := antigravityTrajectoryACLKey(accountID, trajectoryID)
		if _, exists := rt.trajectoryACLs[key]; exists {
			continue
		}
		rt.trajectoryACLs[key] = entry.RecordedAt
		restored++
	}
	return restored
}

func loadPoolSessionState(path string) (poolSessionState, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return poolSessionState{}, nil
		}
		return poolSessionState{}, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, poolSessionStateMaxBytes+1))
	if err != nil {
		return poolSessionState{}, err
	}
	if len(raw) > poolSessionStateMaxBytes {
		return poolSessionState{}, fmt.Errorf("session state exceeds %d bytes", poolSessionStateMaxBytes)
	}
	var state poolSessionState
	if err := json.Unmarshal(raw, &state); err != nil {
		return poolSessionState{}, fmt.Errorf("decode session state: %w", err)
	}
	if state.Version != poolSessionStateVersion {
		return poolSessionState{}, fmt.Errorf("unsupported session state version %d", state.Version)
	}
	return state, nil
}

// poolSessionPersister writes the snapshot when it changes. save is safe to
// call from the periodic loop and the shutdown path at the same time.
type poolSessionPersister struct {
	path string
	pool *poolState
	mu   sync.Mutex
	last []byte
}

func newPoolSessionPersister(path string, pool *poolState) *poolSessionPersister {
	if path == "" || pool == nil {
		return nil
	}
	return &poolSessionPersister{path: path, pool: pool}
}

// restore loads the snapshot into the pool. A missing, unreadable or corrupt
// snapshot only costs the state it held, so it is logged and startup goes on.
func (s *poolSessionPersister) restore(now time.Time) {
	if s == nil {
		return
	}
	state, err := loadPoolSessionState(s.path)
	if err != nil {
		log.Printf("session state: ignoring %s: %v", s.path, err)
		return
	}
	if state.Version == 0 {
		return
	}
	stats := s.pool.restoreSessionState(state, now)
	log.Printf("session state: restored %d conversation pins, %d account last-used times, %d trajectory ACLs", stats.Pins, stats.LastUsed, stats.TrajectoryACLs)
}

func (s *poolSessionPersister) save(now time.Time) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.pool.exportSessionState(now)
	fingerprint, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if s.last != nil && bytes.Equal(fingerprint, s.last) {
		return nil
	}
	state.SavedAt = now.UTC()
	payload, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := (atomicfile.Writer{}).WriteFile(s.path, payload); err != nil {
		return err
	}
	s.last = fingerprint
	return nil
}

func (s *poolSessionPersister) start(ctx context.Context) {
	if s == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(poolSessionStateSaveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := s.save(now); err != nil {
					log.Printf("session state: save failed: %v", err)
				}
			}
		}
	}()
}
