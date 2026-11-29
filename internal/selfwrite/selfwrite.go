// Package selfwrite tells the pool watcher which file changes the process
// made itself.
package selfwrite

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"sync"

	"codex-pool-proxy/internal/pathmatch"
)

// Registry remembers the at-rest bytes the process last persisted for
// each account file. An account save writes state that memory already holds,
// so the pool watcher uses this to skip reloading files the process wrote
// itself while still reloading any other change.
type Registry struct {
	mu      sync.Mutex
	digests map[string][32]byte
}

func New() *Registry {
	return &Registry{digests: make(map[string][32]byte)}
}

func (p *Registry) Note(path string, atRest []byte) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.digests[filepath.Clean(path)] = sha256.Sum256(atRest)
}

// Matches reports whether path currently holds exactly the bytes last
// persisted for it.
func (p *Registry) Matches(path string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	want, ok := p.digests[filepath.Clean(path)]
	if !ok {
		// Windows reports the on-disk casing, which may differ from ours.
		for known, digest := range p.digests {
			if pathmatch.Equal(known, path) {
				want, ok = digest, true
				break
			}
		}
	}
	p.mu.Unlock()
	if !ok {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return sha256.Sum256(data) == want
}
