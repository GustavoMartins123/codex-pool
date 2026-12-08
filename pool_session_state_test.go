package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sessionStateTestPool(now time.Time) *poolState {
	live := &Account{ID: "live", Type: AccountTypeAntigravity}
	dead := &Account{ID: "dead", Type: AccountTypeAntigravity, Dead: true}
	pool := newPoolState([]*Account{live, dead}, false)
	live.LastUsed = now.Add(-2 * time.Minute)
	dead.LastUsed = now.Add(-time.Minute)
	pool.convPin = map[string]string{
		"user-1\x00conv-fresh":   "live",
		"user-1\x00conv-expired": "live",
		"user-1\x00conv-dead":    "dead",
	}
	pool.convOwner = map[string]string{"user-1\x00conv-fresh": "user-1", "user-1\x00conv-expired": "user-1", "user-1\x00conv-dead": "user-1"}
	pool.convUpdatedAt = map[string]time.Time{
		"user-1\x00conv-fresh":   now.Add(-time.Hour),
		"user-1\x00conv-expired": now.Add(-conversationPinTTL - time.Minute),
		"user-1\x00conv-dead":    now.Add(-time.Hour),
	}
	pool.antigravity.markTrajectoryACL("live", "trajectory-fresh", now.Add(-time.Hour))
	pool.antigravity.markTrajectoryACL("live", "trajectory-expired", now.Add(-antigravityTrajectoryACLTTL-time.Minute))
	return pool
}

func TestPoolSessionStateSurvivesRestart(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "proxy.db"+poolSessionStateSuffix)
	if err := newPoolSessionPersister(path, sessionStateTestPool(now)).save(now); err != nil {
		t.Fatal(err)
	}

	restartedLive := &Account{ID: "live", Type: AccountTypeAntigravity}
	restartedDead := &Account{ID: "dead", Type: AccountTypeAntigravity, Dead: true}
	restarted := newPoolState([]*Account{restartedLive, restartedDead}, false)
	newPoolSessionPersister(path, restarted).restore(now.Add(time.Second))

	if got := restarted.convPin["user-1\x00conv-fresh"]; got != "live" {
		t.Fatalf("fresh pin = %q, want live", got)
	}
	if got := restarted.convOwner["user-1\x00conv-fresh"]; got != "user-1" {
		t.Fatalf("fresh pin owner = %q, want user-1", got)
	}
	if got := restarted.convUpdatedAt["user-1\x00conv-fresh"]; !got.Equal(now.Add(-time.Hour)) {
		t.Fatalf("fresh pin keeps its original time for TTL: got %v", got)
	}
	if _, ok := restarted.convPin["user-1\x00conv-expired"]; ok {
		t.Fatal("expired pin was restored")
	}
	if _, ok := restarted.convPin["user-1\x00conv-dead"]; ok {
		t.Fatal("pin to a dead account was restored")
	}
	if !restartedLive.LastUsed.Equal(now.Add(-2 * time.Minute)) {
		t.Fatalf("LastUsed = %v, want %v", restartedLive.LastUsed, now.Add(-2*time.Minute))
	}
	if !restartedDead.LastUsed.IsZero() {
		t.Fatal("LastUsed restored for a dead account")
	}
	if !restarted.antigravity.hasTrajectoryACL("live", "trajectory-fresh", now) {
		t.Fatal("fresh trajectory ACL was not restored, so writeTrajectoryAcls would be sent again")
	}
	if restarted.antigravity.hasTrajectoryACL("live", "trajectory-expired", now) {
		t.Fatal("expired trajectory ACL was restored")
	}
}

func TestPoolSessionStateRestoreKeepsLiveState(t *testing.T) {
	now := time.Now()
	state := sessionStateTestPool(now).exportSessionState(now)

	current := &Account{ID: "live", Type: AccountTypeAntigravity, LastUsed: now}
	other := &Account{ID: "other", Type: AccountTypeAntigravity}
	pool := newPoolState([]*Account{current, other}, false)
	if err := pool.pinForUser("user-1", "user-1\x00conv-fresh", "other"); err != nil {
		t.Fatal(err)
	}
	stats := pool.restoreSessionState(state, now)

	if got := pool.convPin["user-1\x00conv-fresh"]; got != "other" {
		t.Fatalf("snapshot overwrote a live pin: got %q", got)
	}
	if !current.LastUsed.Equal(now) {
		t.Fatal("snapshot moved LastUsed backwards")
	}
	if stats.Pins != 0 || stats.LastUsed != 0 {
		t.Fatalf("stats = %+v, want nothing restored over live state", stats)
	}
}

func TestPoolSessionStateIgnoresFutureEntries(t *testing.T) {
	now := time.Now()
	account := &Account{ID: "live", Type: AccountTypeAntigravity}
	pool := newPoolState([]*Account{account}, false)
	future := now.Add(time.Hour)
	stats := pool.restoreSessionState(poolSessionState{
		Version:        poolSessionStateVersion,
		Pins:           []poolSessionPin{{Key: "conv", AccountID: "live", UpdatedAt: future}},
		LastUsed:       map[string]time.Time{"live": future},
		TrajectoryACLs: []poolSessionTrajectoryACL{{AccountID: "live", TrajectoryID: "t", RecordedAt: future}},
	}, now)
	if stats != (poolSessionRestoreStats{}) || len(pool.convPin) != 0 || !account.LastUsed.IsZero() {
		t.Fatalf("future-dated entries were restored: %+v", stats)
	}
}

func TestPoolSessionStateSkipsUnchangedSnapshot(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "state.json")
	persister := newPoolSessionPersister(path, sessionStateTestPool(now))
	if err := persister.save(now); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := persister.save(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unchanged state was rewritten: %v", err)
	}
	persister.pool.pin("conv-new", "live")
	if err := persister.save(now.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("changed state was not written: %v", err)
	}
}

func TestPoolSessionStateToleratesMissingAndCorruptFiles(t *testing.T) {
	dir := t.TempDir()
	if state, err := loadPoolSessionState(filepath.Join(dir, "missing.json")); err != nil || state.Version != 0 {
		t.Fatalf("missing file: state=%+v err=%v", state, err)
	}
	corrupt := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPoolSessionState(corrupt); err == nil {
		t.Fatal("corrupt file accepted")
	}
	pool := newPoolState([]*Account{{ID: "live", Type: AccountTypeAntigravity}}, false)
	newPoolSessionPersister(corrupt, pool).restore(time.Now())
	if len(pool.convPin) != 0 {
		t.Fatal("corrupt snapshot changed the pool")
	}
}

func TestPoolSessionStatePathFollowsStore(t *testing.T) {
	if got := poolSessionStatePath("./data/proxy.db"); got != "./data/proxy.db.session-state.json" {
		t.Fatalf("path = %q", got)
	}
	if poolSessionStatePath(" ") != "" || newPoolSessionPersister("", newPoolState(nil, false)) != nil {
		t.Fatal("empty store path must disable persistence")
	}
}
