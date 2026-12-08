// Package antigravityversion holds the Antigravity CLI version and changelist
// that upstream requests advertise, and tracks the latest version the CLI
// auto-updater manifest publishes. The manifest carries no changelist, so the
// latest version is only reported, never advertised: an operator moves the
// pinned pair (see docs/antigravity-client-parity.md).
package antigravityversion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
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
	mu        sync.RWMutex
	fallback  string
	ttl       time.Duration
	version   string
	expires   time.Time
	checkedAt time.Time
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
	s.checkedAt = now
	s.mu.Unlock()
	return nil
}

// Latest returns the version the updater manifest published at the last
// successful refresh and when that refresh ran, while it is younger than the
// TTL.
func (s *State) Latest(now time.Time) (string, time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.version == "" || !now.Before(s.expires) {
		return "", time.Time{}, false
	}
	return s.version, s.checkedAt, true
}

// Compare orders two CLI versions (1.5.26, 1.5.26-rc.1, 1.5.26+build). Dotted
// numbers compare numerically, a pre-release sorts before its release, and
// build metadata is ignored. ok is false when either value is not a version.
func Compare(a, b string) (result int, ok bool) {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if !versionValuePattern.MatchString(a) || !versionValuePattern.MatchString(b) {
		return 0, false
	}
	split := func(v string) ([]string, string) {
		v, _, _ = strings.Cut(v, "+")
		core, pre, _ := strings.Cut(v, "-")
		return strings.Split(core, "."), pre
	}
	aCore, aPre := split(a)
	bCore, bPre := split(b)
	for i := 0; i < max(len(aCore), len(bCore)); i++ {
		var x, y int
		if i < len(aCore) {
			x, _ = strconv.Atoi(aCore[i])
		}
		if i < len(bCore) {
			y, _ = strconv.Atoi(bCore[i])
		}
		if x != y {
			if x < y {
				return -1, true
			}
			return 1, true
		}
	}
	switch {
	case aPre == bPre:
		return 0, true
	case aPre == "":
		return 1, true
	case bPre == "":
		return -1, true
	case aPre < bPre:
		return -1, true
	default:
		return 1, true
	}
}

// StartUpdater reads the updater manifest now and every half TTL until ctx
// ends. onVersion, when set, receives the published version after each
// successful read.
func StartUpdater(ctx context.Context, state *State, onVersion func(string)) {
	client := &http.Client{Timeout: fetchTimeout}
	go func() {
		refresh := func() {
			now := time.Now()
			if state.Refresh(ctx, client, cliManifestURL, now) != nil || onVersion == nil {
				return
			}
			if version, _, ok := state.Latest(now); ok {
				onVersion(version)
			}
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
