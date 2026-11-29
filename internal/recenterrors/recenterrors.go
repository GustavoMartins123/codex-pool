// Package recenterrors keeps the most recent upstream errors for the admin
// recent-errors view.
package recenterrors

import (
	"sync"
	"time"
)

// Entry is one recorded error message.
type Entry struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

// Ring holds the newest errors, newest first, up to its capacity. A nil Ring
// ignores additions and reports no errors.
type Ring struct {
	mu   sync.Mutex
	max  int
	list []Entry
}

func New(max int) *Ring {
	return &Ring{max: max}
}

func (r *Ring) Add(msg string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append([]Entry{{At: time.Now().UTC(), Message: msg}}, r.list...)
	if len(r.list) > r.max {
		r.list = r.list[:r.max]
	}
}

func (r *Ring) Snapshot() []Entry {
	if r == nil {
		return []Entry{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Entry, len(r.list))
	copy(out, r.list)
	return out
}
