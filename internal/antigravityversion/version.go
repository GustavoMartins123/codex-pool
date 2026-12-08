// Package antigravityversion tracks the Antigravity CLI client version that
// requests advertise, refreshed from the CLI auto-updater manifest.
package antigravityversion

import (
	"context"
	"encoding/json"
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
	FallbackClientVersion = "1.5.26"
	FallbackClientCL      = "1038183979"
	CacheTTL              = 6 * time.Hour
	fetchTimeout          = 10 * time.Second
	cliManifestURL        = "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64.json"
)

var (
	versionValuePattern    = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){1,3}(?:[-+][0-9A-Za-z.-]+)?$`)
	manifestVersionPattern = regexp.MustCompile(`(?m)^\s*version:\s*["']?([0-9]+(?:\.[0-9]+){1,3}(?:[-+][0-9A-Za-z.-]+)?)`)
)

func parseManifestVersion(body []byte) (string, bool) {
	var payload struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(body, &payload) == nil {
		version := strings.TrimSpace(payload.Version)
		if versionValuePattern.MatchString(version) {
			return version, true
		}
	}
	match := manifestVersionPattern.FindSubmatch(body)
	if len(match) == 2 {
		version := strings.TrimSpace(string(match[1]))
		if versionValuePattern.MatchString(version) {
			return version, true
		}
	}
	return "", false
}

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
	version, ok := parseManifestVersion(body)
	if !ok {
		return errors.New("Antigravity version manifest has no valid version")
	}
	s.mu.Lock()
	s.version = version
	s.expires = now.Add(s.ttl)
	s.mu.Unlock()
	return nil
}

// StartUpdater refreshes the CLI version independently from
// requests. The last valid value remains available until its six-hour TTL.
func StartUpdater(ctx context.Context, state *State) {
	client := &http.Client{Timeout: fetchTimeout}
	go func() {
		refresh := func() {
			_ = state.Refresh(ctx, client, cliManifestURL, time.Now())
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
