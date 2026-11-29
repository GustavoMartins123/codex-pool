package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedLog collects log output written from the watcher's goroutines.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestPersistedFilesMatchOnlyTheirOwnBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "one.json")
	if err := os.WriteFile(path, []byte("persisted"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := newPersistedFiles()
	if files.matches(path) {
		t.Fatal("unknown file matched")
	}
	files.note(path, []byte("persisted"))
	if !files.matches(path) {
		t.Fatal("persisted bytes did not match")
	}
	if err := os.WriteFile(path, []byte("edited elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	if files.matches(path) {
		t.Fatal("an outside edit matched the persisted bytes")
	}
	var none *persistedFiles
	if none.matches(path) {
		t.Fatal("nil registry matched")
	}
}

// Account saves must not reload the whole pool, but any other write to an
// account file still must.
func TestWatcherSkipsReloadForAccountSaves(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "codex", "one.json")
	if err := os.WriteFile(file, []byte(`{"tokens":{"access_token":"old-token","refresh_token":"r"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	persisted := newPersistedFiles()
	vault := plainTestVault()
	vault.OnPersist = persisted.note
	h := &proxyHandler{cfg: &config{poolDir: dir, vault: vault, persistedFiles: persisted}, pool: newPoolState(nil, false), registry: NewProviderRegistry(&CodexProvider{}, nil, nil)}
	h.reloadAccounts()
	accounts := h.pool.allAccounts()
	if len(accounts) != 1 {
		t.Fatalf("setup: loaded %d accounts, want 1", len(accounts))
	}
	original := accounts[0]
	pw, err := newPoolWatcher(dir, "", h)
	if err != nil {
		t.Fatal(err)
	}
	defer pw.close()

	logs := &lockedLog{}
	previous := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	original.mu.Lock()
	original.AccessToken = "saved-token"
	original.mu.Unlock()
	if err := saveAccount(nil, original); err != nil {
		t.Fatal(err)
	}
	// Give the watcher well past its debounce to show that it does not reload.
	time.Sleep(4 * watcherDebounce)
	if strings.Contains(logs.String(), "pool directory changed") {
		t.Fatal("an account save reloaded the pool")
	}

	if err := plainTestVault().WriteAccountFile(file, []byte(`{"tokens":{"access_token":"outside-token","refresh_token":"r"}}`)); err != nil {
		t.Fatal(err)
	}
	if !auditWaitFor(t, 5*time.Second, func() bool {
		for _, a := range h.pool.allAccounts() {
			a.mu.Lock()
			token := a.AccessToken
			a.mu.Unlock()
			if token == "outside-token" {
				return true
			}
		}
		return false
	}) {
		t.Fatal("an outside write did not reload the pool")
	}
}
