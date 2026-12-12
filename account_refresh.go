package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"codex-pool-proxy/internal/errclass"
)

const refreshMinInterval = 5 * time.Second

type accountRefreshCoordinator struct {
	mu          sync.Mutex
	calls       map[string]*refreshCall
	lastAttempt time.Time
}

type refreshCall struct {
	done chan struct{}
	err  error
}

func (c *accountRefreshCoordinator) run(ctx context.Context, key string, refresh func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	c.mu.Lock()
	call := c.calls[key]
	if call == nil {
		if c.calls == nil {
			c.calls = make(map[string]*refreshCall)
		}
		call = &refreshCall{done: make(chan struct{})}
		c.calls[key] = call
		go c.complete(key, call, refresh)
	}
	c.mu.Unlock()

	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *accountRefreshCoordinator) complete(key string, call *refreshCall, refresh func(context.Context) error) {
	defer func() {
		c.mu.Lock()
		delete(c.calls, key)
		close(call.done)
		c.mu.Unlock()
	}()

	// The shared refresh can finish after the initiating request disconnects.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call.err = refresh(ctx)
}

func (c *accountRefreshCoordinator) waitForSlot(ctx context.Context) error {
	for {
		c.mu.Lock()
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return err
		}
		now := time.Now()
		wait := refreshMinInterval - now.Sub(c.lastAttempt)
		if c.lastAttempt.IsZero() || wait <= 0 {
			c.lastAttempt = now
			c.mu.Unlock()
			return nil
		}
		c.mu.Unlock()

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// accountRefresher refreshes account credentials. Concurrent refreshes of one
// account share a single call, and refreshes across the pool start at most
// once per refreshMinInterval.
type accountRefresher struct {
	coordinator       *accountRefreshCoordinator
	registry          *ProviderRegistry
	transport         http.RoundTripper // the refresh transport, which may use a proxy
	codexTransportFor func(*Account, http.RoundTripper) http.RoundTripper
	files             *antigravityRuntime // where refreshed accounts are saved
}

// refresher returns the handler's account refresher. Every refresher it
// returns shares the handler's refresh coordinator.
func (h *proxyHandler) refresher() *accountRefresher {
	r := &accountRefresher{
		coordinator:       &h.refreshCoordinator,
		registry:          h.registry,
		transport:         h.refreshTransport,
		codexTransportFor: h.codexRefreshRoundTripper,
	}
	if h.pool != nil {
		r.files = h.pool.antigravity
	}
	return r
}

func (r *accountRefresher) refresh(ctx context.Context, a *Account) error {
	if a == nil {
		return errors.New("nil account")
	}
	key := fmt.Sprintf("%s:%s", a.Type, a.ID)
	return r.coordinator.run(ctx, key, func(ctx context.Context) error {
		err := r.refreshOnce(ctx, a)
		switch {
		case errors.Is(err, errZAIReloginRequired):
			markZAIReloginRequired(r.files, zaiProviderIn(r.registry), a)
		case err == nil:
			a.mu.Lock()
			a.RefreshBlocked = false
			a.mu.Unlock()
		case !isPermanentRefreshTokenError(err) && !errclass.IsRateLimit(err) && !errors.Is(err, context.Canceled):
			// A transient refresh failure leaves the existing access token in use.
			// Z.ai project-token accounts start without an access token and
			// manage their own retry/relocation schedule; blocking refresh would
			// leave them permanently unable to issue a PAT.
			a.mu.Lock()
			if !(a.Type == AccountTypeZAI && a.zai.projectToken) {
				a.RefreshBlocked = true
			}
			a.mu.Unlock()
		}
		return err
	})
}

// isPermanentRefreshTokenError reports auth-server failures that mean the
// refresh token can never recover without a fresh login. OpenAI currently
// returns code refresh_token_invalidated ("Your session has ended") rather
// than classic invalid_grant; both (and reuse) must retire the account.
func isPermanentRefreshTokenError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"invalid_grant",
		"refresh_token_reused",
		"refresh_token_invalidated",
		"session has ended",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// accountNeedsRefresh reports whether a's access token is due for a refresh.
func accountNeedsRefresh(a *Account) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.RefreshToken == "" || a.RefreshBlocked {
		return false
	}
	now := time.Now()

	if a.Type == AccountTypeZAI && a.zai.projectToken {
		return zaiProjectTokenAccountDueLocked(a, now)
	}

	// Per-account rate limiting: don't refresh too frequently
	// This prevents hammering the OAuth endpoint when refresh tokens are invalid
	if !a.LastRefresh.IsZero() && now.Sub(a.LastRefresh) < refreshPerAccountInterval {
		return false
	}

	// Antigravity access tokens last one hour; refresh on demand inside a
	// 10-minute headroom window so active generations do not cross expiry
	// without cycling tokens every 15 minutes.
	if a.Type == AccountTypeAntigravity && !a.ExpiresAt.IsZero() && a.ExpiresAt.Before(now.Add(antigravityRefreshHeadroom)) {
		return true
	}

	// Codex access JWTs last about ten days. Refresh from the usage poller
	// when that window is nearly closed instead of spending the refresh token
	// on every WHAM/proxy 401.
	if a.Type == AccountTypeCodex && !a.ExpiresAt.IsZero() && a.ExpiresAt.Before(now.Add(codexRefreshHeadroom)) {
		return true
	}

	// Other providers refresh after expiry and recover early invalidation with
	// their existing same-account 401 retry.
	if !a.ExpiresAt.IsZero() && a.ExpiresAt.Before(now) {
		return true
	}
	// If no expiry time known, refresh after 12 hours since last refresh
	if a.ExpiresAt.IsZero() && !a.LastRefresh.IsZero() && now.Sub(a.LastRefresh) > 12*time.Hour {
		return true
	}
	return false
}

// antigravityRefreshHeadroom is how soon before access-token expiry an
// Antigravity token refreshes on demand. Google access tokens last one hour.
const antigravityRefreshHeadroom = 10 * time.Minute

// codexRefreshHeadroom is how soon before access-token expiry the poller
// should rotate. Codex access JWTs carry an `exp` claim of about ten days.
const codexRefreshHeadroom = 6 * time.Hour

// refreshPerAccountInterval is the minimum time between refresh attempts for a single account
// This is persisted to disk and survives restarts, preventing hammering OAuth endpoints
// 15 minutes balances between preventing hammering and allowing recovery from expired tokens
const refreshPerAccountInterval = 15 * time.Minute

// refreshAfterAuthFailure refreshes an account the upstream rejected. It
// clears the per-account refresh interval, except for Codex accounts whose
// access token is still far from expiry, which are not refreshed at all.
func (r *accountRefresher) refreshAfterAuthFailure(ctx context.Context, a *Account) error {
	if a == nil {
		return errors.New("nil account")
	}
	if a.Type == AccountTypeCodex {
		// A 401 with a still-valid access JWT is not permission to spend the
		// refresh token. OpenAI treats reuse as "session has ended" and can
		// log out every copy of that login.
		if codexAccessFarFromExpiry(a, time.Now()) {
			return fmt.Errorf("codex access token still live, skipping refresh")
		}
		return r.refresh(ctx, a)
	}
	if zai := zaiProviderIn(r.registry); zai != nil && a.Type == AccountTypeZAI {
		zai.dropProjectToken(a)
	}
	a.mu.Lock()
	a.LastRefresh = time.Time{}
	a.RefreshBlocked = false
	a.mu.Unlock()
	return r.refresh(ctx, a)
}

func (r *accountRefresher) refreshOnce(ctx context.Context, a *Account) error {
	// Per-account rate limiting (persisted to disk via LastRefresh)
	a.mu.Lock()
	sinceLastRefresh := time.Since(a.LastRefresh)
	ownSchedule := a.Type == AccountTypeZAI && a.zai.projectToken
	if !a.LastRefresh.IsZero() && sinceLastRefresh < refreshPerAccountInterval && !ownSchedule {
		a.mu.Unlock()
		return fmt.Errorf("account refresh rate limited (%s), wait %v", a.ID, refreshPerAccountInterval-sinceLastRefresh)
	}
	accType := a.Type
	a.mu.Unlock()

	if !ownSchedule {
		if err := r.coordinator.waitForSlot(ctx); err != nil {
			return err
		}
	}

	// Use the provider's RefreshToken method
	provider := r.registry.ForType(accType)
	if provider == nil {
		return fmt.Errorf("no provider for account type %s", accType)
	}
	refreshRT := r.transport
	if accType == AccountTypeCodex && r.codexTransportFor != nil {
		refreshRT = r.codexTransportFor(a, r.transport)
	}
	err := provider.RefreshToken(ctx, a, refreshRT)

	if err == nil {
		a.mu.Lock()
		a.LastRefresh = time.Now().UTC()
		if a.NeedsLogin || a.AuthError != "" {
			a.NeedsLogin = false
			a.AuthError = ""
		}
		a.mu.Unlock()
		if saveErr := saveAccount(r.files, a); saveErr != nil {
			logger.Warn("failed to save account after refresh", "account", a.ID, "error", saveErr)
		}
	}

	return err
}
