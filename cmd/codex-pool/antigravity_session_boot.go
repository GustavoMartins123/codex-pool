package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// agy makes a fixed burst of calls every time it starts, before its first
// generate: the Google profile and its picture, the Code Assist tier, user info, admin
// controls, experiments and the aicode config. An account that only ever
// generated would be a client that never starts, so the pool replays that
// burst when an account begins what agy would see as a new CLI session: its
// first use, its first use after sitting idle, and periodically on busy
// accounts, the way a person restarts the CLI. The order and grouping follow a
// capture of agy 1.5.26; responses are read and discarded, and a failure never
// blocks the generate that follows.
const (
	antigravitySessionBootIdle    = 30 * time.Minute
	antigravitySessionBootMaxAge  = 6 * time.Hour
	antigravitySessionBootTimeout = 5 * time.Second
)

type antigravitySessionBootState struct {
	mu sync.Mutex
	at time.Time
}

func (rt *antigravityRuntime) sessionBootState(accountID string) *antigravitySessionBootState {
	rt.bootMu.Lock()
	defer rt.bootMu.Unlock()
	if rt.sessionBoots == nil {
		rt.sessionBoots = make(map[string]*antigravitySessionBootState)
	}
	state := rt.sessionBoots[accountID]
	if state == nil {
		state = &antigravitySessionBootState{}
		rt.sessionBoots[accountID] = state
	}
	return state
}

// antigravitySessionBootDue reports whether an account starts a new session:
// it never booted in this process, its last boot is too old, or it has been
// idle, measured from its last boot or use, whichever is later.
func antigravitySessionBootDue(lastBoot, lastUsed, now time.Time) bool {
	if lastBoot.IsZero() || now.Sub(lastBoot) >= antigravitySessionBootMaxAge {
		return true
	}
	lastActive := lastBoot
	if lastUsed.After(lastActive) {
		lastActive = lastUsed
	}
	return now.Sub(lastActive) >= antigravitySessionBootIdle
}

// ensureAntigravitySessionBoot runs the start-up burst when the account begins
// a session. Concurrent requests for the account wait for one burst, bounded
// by antigravitySessionBootTimeout, so none of them generates before it.
func (h *proxyHandler) ensureAntigravitySessionBoot(ctx context.Context, account *Account, provider *AntigravityProvider, projectID string) {
	if h.cfg == nil || !h.cfg.antigravitySessionBoot || h.pool == nil || h.pool.antigravity == nil {
		return
	}
	if account == nil || account.ID == "" || provider == nil || provider.dailyBase == nil || strings.TrimSpace(projectID) == "" {
		return
	}
	state := h.pool.antigravity.sessionBootState(account.ID)
	state.mu.Lock()
	defer state.mu.Unlock()
	account.mu.Lock()
	lastUsed := account.LastUsed
	account.mu.Unlock()
	if !antigravitySessionBootDue(state.at, lastUsed, time.Now()) {
		return
	}
	transport := h.antigravityRoundTripper(account)
	if transport == nil {
		return
	}
	bootCtx, cancel := context.WithTimeout(ctx, antigravitySessionBootTimeout)
	defer cancel()
	rt := h.pool.antigravity
	boot := antigravitySessionBoot{
		transport: transport, provider: provider, account: account,
		daily: provider.dailyBase, aicode: h.cfg.antigravityAICodeBase, userInfo: h.cfg.googleUserInfoURL,
		project: projectID,
		// The burst already asks loadCodeAssist for the plan; keeping its
		// answer refreshes the plan of accounts whose periodic sync is idle.
		onLoadCodeAssist: func(root map[string]any) { updateAntigravityPlan(rt, account, root) },
	}
	boot.run(bootCtx)
	state.at = time.Now()
}

type antigravitySessionBoot struct {
	transport http.RoundTripper
	provider  *AntigravityProvider
	account   *Account
	daily     *url.URL
	aicode    *url.URL
	userInfo  *url.URL
	project   string

	onLoadCodeAssist func(map[string]any)
}

// run sends agy's start-up calls in its order; calls agy overlaps run
// together, and each group starts once the previous one has answered.
func (b antigravitySessionBoot) run(ctx context.Context) {
	loadCodeAssist := func() {
		body := b.internal(ctx, "loadCodeAssist", map[string]any{"metadata": map[string]any{"ideType": "ANTIGRAVITY"}})
		var root map[string]any
		if b.onLoadCodeAssist != nil && json.Unmarshal(body, &root) == nil {
			b.onLoadCodeAssist(root)
		}
	}
	project := func(method string) func() {
		return func() { b.internal(ctx, method, map[string]any{"project": b.project}) }
	}
	groups := [][]func(){
		{b.fetchUserInfoProfile(ctx), loadCodeAssist},
		{project("retrieveUserQuotaSummary"), project("fetchUserInfo"), project("fetchAvailableModels"), project("fetchAdminControls")},
		{project("listExperiments"), loadCodeAssist},
		{b.fetchConfig(ctx), b.fetchConfig(ctx), b.fetchUserInfoProfile(ctx), project("fetchUserInfo")},
		{loadCodeAssist},
	}
	for _, group := range groups {
		if ctx.Err() != nil {
			return
		}
		var wg sync.WaitGroup
		for _, call := range group {
			wg.Add(1)
			go func(call func()) {
				defer wg.Done()
				call()
			}(call)
		}
		wg.Wait()
	}
}

func (b antigravitySessionBoot) internal(ctx context.Context, method string, payload map[string]any) []byte {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	u := *b.daily
	u.Path = singleJoin(u.Path, "/v1internal:"+method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil
	}
	b.provider.SetAuthHeaders(req, b.account)
	if method == "fetchUserInfo" {
		req.Header.Set("User-Agent", antigravityUserInfoUserAgent(b.provider.antigravityRuntime()))
	}
	return b.send(req)
}

// fetchUserInfoProfile reads the Google profile the way agy's OAuth client
// does: a bearer token and Go's default User-Agent, not the CLI one.
func (b antigravitySessionBoot) fetchUserInfoProfile(ctx context.Context) func() {
	return func() {
		if b.userInfo == nil {
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.userInfo.String(), nil)
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer "+b.account.AccessToken)
		var profile struct {
			Picture string `json:"picture"`
		}
		if json.Unmarshal(b.send(req), &profile) == nil {
			b.fetchAvatar(ctx, profile.Picture)
		}
	}
}

// fetchAvatar downloads the profile picture right after userinfo, as agy does
// to show the account: a plain GET of the picture URL, without credentials.
// Only Google's profile image host is fetched.
func (b antigravitySessionBoot) fetchAvatar(ctx context.Context, picture string) {
	u, err := url.Parse(strings.TrimSpace(picture))
	if err != nil || u.Scheme != "https" || !(u.Host == "googleusercontent.com" || strings.HasSuffix(u.Host, ".googleusercontent.com")) {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return
	}
	b.send(req)
}

func (b antigravitySessionBoot) fetchConfig(ctx context.Context) func() {
	return func() {
		if b.aicode == nil {
			return
		}
		u := *b.aicode
		u.Path = singleJoin(u.Path, "/v1alpha:fetchConfig")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return
		}
		b.provider.SetAuthHeaders(req, b.account)
		req.Header.Del("Content-Type")
		b.send(req)
	}
}

// send returns the body of a 2xx answer, up to 1 MiB, and nil otherwise.
func (b antigravitySessionBoot) send(req *http.Request) []byte {
	resp, err := b.transport.RoundTrip(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	return body
}
