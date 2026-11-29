// Package antigravityversion tracks the Antigravity Hub client version that
// requests advertise, refreshed from the Hub auto-updater manifest.
package antigravityversion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	FallbackClientVersion = "2.2.1"
	CacheTTL              = 6 * time.Hour
	fetchTimeout          = 10 * time.Second
	hubManifestURL        = "https://antigravity-hub-auto-updater-974169037036.us-central1.run.app/manifest/latest-arm64-mac.yml"
)

var manifestVersionPattern = regexp.MustCompile(`(?m)^\s*version:\s*["']?([0-9]+(?:\.[0-9]+){1,3}(?:[-+][0-9A-Za-z.-]+)?)`)

type State struct {
	mu       sync.RWMutex
	fallback string
	ttl      time.Duration
	version  string
	expires  time.Time
}

func NewState(fallback string, ttl time.Duration) *State {
	return &State{fallback: fallback, ttl: ttl}
}

func (s *State) Current(now time.Time) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.version != "" && now.Before(s.expires) {
		return s.version
	}
	return s.fallback
}

func (s *State) Refresh(ctx context.Context, client *http.Client, manifestURL string, now time.Time) error {
	if client == nil {
		return errors.New("Antigravity version refresh requires an HTTP client")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "electron-builder")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch Antigravity version manifest: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read Antigravity version manifest: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("fetch Antigravity version manifest: %s", resp.Status)
	}
	match := manifestVersionPattern.FindSubmatch(body)
	if len(match) != 2 || strings.TrimSpace(string(match[1])) == "" {
		return errors.New("Antigravity version manifest has no valid version")
	}
	s.mu.Lock()
	s.version = strings.TrimSpace(string(match[1]))
	s.expires = now.Add(s.ttl)
	s.mu.Unlock()
	return nil
}

// StartUpdater refreshes the Hub version independently from
// requests. The last valid value remains available until its six-hour TTL.
func StartUpdater(ctx context.Context, state *State) {
	client := &http.Client{Timeout: fetchTimeout}
	go func() {
		refresh := func() {
			_ = state.Refresh(ctx, client, hubManifestURL, time.Now())
		}
		refresh()
		ticker := time.NewTicker(CacheTTL / 2)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
}
