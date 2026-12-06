package main

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"go.etcd.io/bbolt"

	"codex-pool-proxy/internal/pooltoken"
)

// Pool tokens moved to version 2 formats (full signatures under per-kind
// derived keys). Version 1 tokens already in clients keep working for a
// bounded window that starts the first time a version 2 server boots on
// this database, so every client has time to download a new config.

const (
	bucketCryptoState              = "crypto_state"
	legacyTokenWindowStartKey      = "legacy_token_window_started_at"
	defaultLegacyTokenWindow       = 30 * 24 * time.Hour
	maxLegacyTokenWindow           = 180 * 24 * time.Hour
	legacyTokenLogInterval         = 24 * time.Hour
	legacyTokenWindowDisabledValue = "off"
)

// legacyTokenWindowStart returns when this database first ran a server that
// issues version 2 tokens, recording now on the first call.
func legacyTokenWindowStart(db passportRepository, now time.Time) (time.Time, error) {
	var start time.Time
	err := db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(bucketCryptoState))
		if err != nil {
			return err
		}
		if raw := b.Get([]byte(legacyTokenWindowStartKey)); raw != nil {
			parsed, err := time.Parse(time.RFC3339, string(raw))
			if err != nil {
				return fmt.Errorf("invalid %s: %w", legacyTokenWindowStartKey, err)
			}
			start = parsed
			return nil
		}
		start = now.UTC().Truncate(time.Second)
		return b.Put([]byte(legacyTokenWindowStartKey), []byte(start.Format(time.RFC3339)))
	})
	return start, err
}

// legacyTokensUntil resolves POOL_LEGACY_TOKENS_UNTIL against the window
// start: empty keeps the default window, "off" closes it, and a date or
// RFC 3339 time sets its end, at most maxLegacyTokenWindow after the start.
func legacyTokensUntil(raw string, start time.Time) (time.Time, error) {
	switch strings.ToLower(raw) {
	case "":
		return start.Add(defaultLegacyTokenWindow), nil
	case legacyTokenWindowDisabledValue, "none", "0":
		return time.Time{}, nil
	}
	until, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		day, dayErr := time.Parse("2006-01-02", raw)
		if dayErr != nil {
			return time.Time{}, errors.New("POOL_LEGACY_TOKENS_UNTIL must be empty, off, a date (YYYY-MM-DD) or an RFC 3339 time")
		}
		until = day.Add(24 * time.Hour)
	}
	if until.After(start.Add(maxLegacyTokenWindow)) {
		return time.Time{}, fmt.Errorf("POOL_LEGACY_TOKENS_UNTIL may be at most %d days after %s, when this database first issued version 2 tokens", int(maxLegacyTokenWindow.Hours()/24), start.Format("2006-01-02"))
	}
	return until, nil
}

// legacyTokenLog reports each client still using a version 1 token at most
// once a day, naming the client and token kind but never the token.
type legacyTokenLog struct {
	mu   sync.Mutex
	last map[string]time.Time
	now  func() time.Time
}

func (l *legacyTokenLog) note(kind, identity string) {
	now := l.now()
	key := kind + "|" + identity
	l.mu.Lock()
	if now.Sub(l.last[key]) < legacyTokenLogInterval {
		l.mu.Unlock()
		return
	}
	l.last[key] = now
	l.mu.Unlock()
	log.Printf("pool token: client %s still uses a version 1 %s token; download a new client config before the legacy window closes", identity, kind)
}

// installPoolTokenPolicy opens or reuses the legacy token window and
// installs it for every pool token check.
func installPoolTokenPolicy(db passportRepository, raw string, now time.Time) (time.Time, error) {
	start, err := legacyTokenWindowStart(db, now)
	if err != nil {
		return time.Time{}, err
	}
	until, err := legacyTokensUntil(raw, start)
	if err != nil {
		return time.Time{}, err
	}
	notes := &legacyTokenLog{last: map[string]time.Time{}, now: time.Now}
	pooltoken.SetPolicy(pooltoken.Policy{LegacyUntil: until, OnLegacy: notes.note})
	switch {
	case until.IsZero():
		log.Printf("pool tokens: version 1 tokens are rejected")
	case until.After(now):
		log.Printf("pool tokens: version 1 tokens verify until %s; clients must download a new config before then", until.UTC().Format(time.RFC3339))
	default:
		log.Printf("pool tokens: the version 1 token window closed at %s", until.UTC().Format(time.RFC3339))
	}
	return until, nil
}
