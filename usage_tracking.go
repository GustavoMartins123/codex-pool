package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"codex-pool-proxy/internal/account"
	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/errclass"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/logredact"
	"codex-pool-proxy/internal/ratelimit"
	"github.com/google/uuid"
)

const resetCreditPollInterval = 5 * time.Minute

var codexResetCreditRedeemNamespace = uuid.MustParse("9f3e4b2c-6a1d-4e8f-b5c2-7d8e9f0a1b2c")

func codexResetCreditRedeemRequestID(creditID string) string {
	return uuid.NewSHA1(codexResetCreditRedeemNamespace, []byte(creditID)).String()
}

// usagePoller reads account usage, rate limits and reset credits from the
// upstream usage endpoints, and refreshes credentials that are due on the way.
type usagePoller struct {
	cfg               *config
	pool              *poolState
	registry          *ProviderRegistry
	transport         http.RoundTripper
	codexTransportFor func(*Account) http.RoundTripper
	refresher         *accountRefresher
	claude            *claudecode.Identity
	qwenCredits       func(context.Context, *QwenTokenPlanConfig, time.Time) (*QwenCreditSnapshot, error)
	polling           *sync.Mutex // held while a poll runs, so polls never overlap
}

// usagePoller returns the handler's usage poller. Every poller it returns
// shares the handler's poll lock and refresh coordinator.
func (h *proxyHandler) usagePoller() *usagePoller {
	return &usagePoller{
		cfg:               h.cfg,
		pool:              h.pool,
		registry:          h.registry,
		transport:         h.transport,
		codexTransportFor: h.codexRoundTripper,
		refresher:         h.refresher(),
		claude:            &h.claudeIdentity,
		qwenCredits:       h.queryQwenCredits,
		polling:           &h.usagePollMu,
	}
}

func (u *usagePoller) codexRoundTripper(a *Account) http.RoundTripper {
	if u != nil && u.codexTransportFor != nil {
		if rt := u.codexTransportFor(a); rt != nil {
			return rt
		}
	}
	return u.transport
}

func (u *usagePoller) antigravityRuntime() *antigravityRuntime {
	if u != nil && u.pool != nil {
		return u.pool.antigravity
	}
	return nil
}

func (u *usagePoller) codexProvider() *CodexProvider {
	if u != nil && u.registry != nil {
		if p, ok := u.registry.ForType(AccountTypeCodex).(*CodexProvider); ok {
			return p
		}
	}
	return nil
}

func (u *usagePoller) applyCodexWHAMHeaders(req *http.Request, a *Account) {
	if p := u.codexProvider(); p != nil {
		p.SetAuthHeaders(req, a)
	} else {
		(&CodexProvider{}).SetAuthHeaders(req, a)
	}
	req.Header.Set("Accept-Encoding", httpwire.CodexAcceptEncoding)
}

func (u *usagePoller) start(ctx context.Context) {
	if u.cfg.usageRefresh <= 0 {
		return
	}
	// Fetch usage immediately on startup
	go u.poll()

	pollInterval := u.cfg.usageRefresh
	if pollInterval > resetCreditPollInterval {
		pollInterval = resetCreditPollInterval
	}
	ticker := time.NewTicker(pollInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				u.poll()
			}
		}
	}()
}

func (u *usagePoller) poll() {
	if !u.polling.TryLock() {
		return
	}
	defer u.polling.Unlock()

	now := time.Now()
	defer u.pool.observeAccountStates(time.Now())
	accs := u.pool.allAccounts()

	for i, a := range accs {
		// Stagger requests to avoid rate limiting
		// Usage polling should not sleep minutes between accounts; the refresher already rate limits OAuth.
		// An account waiting for its sign-in is skipped below, so it does not stagger either.
		if i > 0 && !isPlaceholderAccount(a) {
			time.Sleep(500 * time.Millisecond)
		}
		if a == nil {
			continue
		}
		a.mu.Lock()
		dead := a.Dead
		hasToken := a.AccessToken != ""
		zaiPATPending := a.Type == AccountTypeZAI && a.zai.projectToken && a.RefreshToken != "" && !a.NeedsLogin && !hasToken
		retrievedAt := a.Usage.RetrievedAt
		accType := a.Type
		rateLimitUntil := a.RateLimitUntil
		resetCreditsRetrievedAt := a.codex.ResetCreditsRetrievedAt
		subscriptionCheckedAt := a.codex.SubscriptionCheckedAt
		planType := a.PlanType
		a.mu.Unlock()

		// Codex accounts can carry stale dead state from an earlier transient
		// refresh failure. Let the provider usage endpoint revalidate them; all
		// other OAuth providers retain the existing dead-account skip behavior.
		// Z.ai project-token accounts load with an empty in-memory PAT and
		// issue one on demand during usage sync.
		if (!hasToken && !zaiPATPending) || (dead && !accountUsesStaticAPIKey(accType, u.registry) && accType != AccountTypeCodex) {
			continue
		}
		if accType == AccountTypeCodex {
			resetCreditsFresh := !resetCreditsRetrievedAt.IsZero() && now.Sub(resetCreditsRetrievedAt) < resetCreditPollInterval
			if !resetCreditsFresh {
				if err := u.fetchCodexResetCredits(a); err != nil && u.cfg.debug.Load() {
					logger.Warn("reset credit fetch failed", "account", a.ID, "error", err)
				}
			}
			subscriptionFresh := !subscriptionCheckedAt.IsZero() && now.Sub(subscriptionCheckedAt) < codexSubscriptionPollInterval
			if !subscriptionFresh && !strings.EqualFold(planType, "free") {
				if err := u.fetchCodexSubscription(a); err != nil && u.cfg.debug.Load() {
					logger.Warn("subscription fetch failed", "account", a.ID, "error", err)
				}
			}
		}

		// Grok billing is a separate endpoint from inference 429s. Poll it even
		// while RateLimitUntil is set, otherwise weekly credit resets never
		// clear the 99% hard-exclude until process restart.
		if accType == AccountTypeGrok {
			if !u.cfg.disableRefresh && accountNeedsRefresh(a) {
				if err := u.refresher.refresh(context.Background(), a); err != nil {
					if errclass.IsRateLimit(err) {
						a.applyRateLimit(nil, u.cfg.debug.Load())
					}
					if u.cfg.debug.Load() {
						logger.Warn("grok refresh failed", "account", a.ID, "error", err)
					}
				}
			}
			if retrievedAt.IsZero() || now.Sub(retrievedAt) >= u.cfg.usageRefresh {
				if err := u.fetchGrokUsage(now, a); err != nil && u.cfg.debug.Load() {
					logger.Warn("grok usage fetch failed", "account", a.ID, "error", err)
				}
			}
			continue
		}

		// AI Studio has no usage endpoint; model discovery validates the key.
		// Falling through would probe the Codex usage API with a Google key and
		// retire the account on the resulting 401.
		if accType == AccountTypeAIStudio {
			continue
		}

		// Configured generic providers have no quota endpoint; their own health
		// poller validates the key. Falling through would probe the Codex usage
		// API with a foreign key and retire the account on the resulting 401.
		if u.registry.isGenericType(accType) {
			continue
		}

		if accType == AccountTypeQwen {
			if retrievedAt.IsZero() || now.Sub(retrievedAt) >= qwenCreditPollInterval {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				if err := u.fetchQwenCreditUsage(ctx, now, a); err != nil && u.cfg.debug.Load() {
					logger.Warn("qwen credit fetch failed", "account", a.ID, "error", err)
				}
				cancel()
			}
			continue
		}

		if !rateLimitUntil.IsZero() && rateLimitUntil.After(now) {
			continue
		}

		// OpenCode Go exposes rolling/weekly/monthly quota via /usage.
		// Poll on its own 15-minute cadence, even while cooling down, so
		// window resets clear hard excludes without waiting for restart.
		if accType == AccountTypeOpencodeGo {
			if retrievedAt.IsZero() || now.Sub(retrievedAt) >= opencodeGoUsagePollInterval {
				if err := u.fetchOpencodeGoUsage(now, a); err != nil && u.cfg.debug.Load() {
					logger.Warn("opencode-go usage fetch failed", "account", a.ID, "error", err)
				}
			}
			continue
		}

		// Gemini accounts don't have WHAM usage endpoint, but still need refresh
		if accType == AccountTypeGemini {
			if !u.cfg.disableRefresh && accountNeedsRefresh(a) {
				if err := u.refresher.refresh(context.Background(), a); err != nil {
					if errclass.IsRateLimit(err) {
						a.applyRateLimit(nil, u.cfg.debug.Load())
						continue
					}
					if isPermanentRefreshTokenError(err) {
						markAccountNeedsLogin(u.pool.antigravity, a, err.Error())
					}
					logger.Warn("proactive refresh failed", "account", a.ID, "error", err)
				} else {
					a.mu.Lock()
					if a.Dead {
						logger.Info("resurrecting account after successful refresh", "account", a.ID)
						a.Dead = false
						a.Penalty = 0
					}
					a.mu.Unlock()
					logger.Info("google refresh succeeded", "account", a.ID)
				}
			}
			continue
		}

		// Antigravity tokens refresh on demand when serving traffic or during
		// activity-driven model/quota syncs instead of cycling idle accounts.
		if accType == AccountTypeAntigravity {
			if !antigravitySyncPaused(a) {
				if snapshot, ok := u.pool.antigravity.models.AccountSnapshot(a.ID); ok {
					a.mu.Lock()
					a.Usage = extractAntigravityAccountUsage(snapshot)
					a.mu.Unlock()
				}
			}
			continue
		}

		// MiniMax doesn't have a dedicated usage endpoint; usage is captured from response headers
		if accType == AccountTypeMinimax {
			// A dead static key must be revalidated; successful provider traffic is
			// authoritative and clears stale retirement state.
			if dead || retrievedAt.IsZero() {
				if err := u.seedMinimaxUsage(now, a); err != nil && u.cfg.debug.Load() {
					logger.Warn("minimax usage seed failed", "account", a.ID, "error", err)
				}
			}
			continue
		}

		if accType == AccountTypeZAI {
			if zaiPATPending || dead || retrievedAt.IsZero() || now.Sub(retrievedAt) >= u.cfg.usageRefresh {
				if err := u.syncZAIUsage(now, a); err != nil && u.cfg.debug.Load() {
					logger.Warn("zai usage sync failed", "account", a.ID, "error", err)
				}
			}
			continue
		}

		// Kimi has a dedicated usage endpoint
		if accType == AccountTypeKimi {
			if dead || retrievedAt.IsZero() || now.Sub(retrievedAt) >= u.cfg.usageRefresh {
				if err := u.fetchKimiUsage(now, a); err != nil && u.cfg.debug.Load() {
					logger.Warn("kimi usage fetch failed", "account", a.ID, "error", err)
				}
			}
			continue
		}

		// Xiaomi doesn't document a proactive usage endpoint; request usage is parsed from responses.
		if accType == AccountTypeXiaomi {
			continue
		}

		// Adverserial exposes no quota endpoint; usage comes from response bodies.
		if accType == AccountTypeAdverserial {
			continue
		}

		// Claude accounts have their own usage endpoint
		if accType == AccountTypeClaude {
			// Proactive refresh for OAuth tokens
			if !u.cfg.disableRefresh && accountNeedsRefresh(a) {
				if err := u.refresher.refresh(context.Background(), a); err != nil {
					if errclass.IsRateLimit(err) {
						a.applyRateLimit(nil, u.cfg.debug.Load())
						continue
					}
					if isPermanentRefreshTokenError(err) {
						markAccountNeedsLogin(u.pool.antigravity, a, err.Error())
					}
					logger.Warn("proactive refresh failed", "account", a.ID, "error", err)
				} else {
					a.mu.Lock()
					if a.Dead {
						logger.Info("resurrecting account after successful refresh", "account", a.ID)
						a.Dead = false
						a.Penalty = 0
					}
					a.mu.Unlock()
					if u.cfg.debug.Load() {
						logger.Info("claude refresh succeeded", "account", a.ID)
					}
				}
			}
			if accountPlanCheckDue(a, now) {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				if err := u.checkClaudePlan(ctx, a); err != nil && u.cfg.debug.Load() {
					logger.Warn("claude plan check failed", "account", a.ID, "error", err)
				}
				cancel()
			}
			// Fetch Claude usage if stale
			if retrievedAt.IsZero() || now.Sub(retrievedAt) >= u.cfg.usageRefresh {
				if err := u.fetchClaudeUsage(now, a); err != nil && u.cfg.debug.Load() {
					logger.Warn("claude usage fetch failed", "account", a.ID, "error", err)
				}
			}
			continue
		}

		if !retrievedAt.IsZero() && now.Sub(retrievedAt) < u.cfg.usageRefresh {
			continue
		}
		if err := u.fetchUsage(now, a); err != nil && u.cfg.debug.Load() {
			logger.Warn("usage fetch failed", "account", a.ID, "error", err)
		}
	}
}

func (u *usagePoller) fetchGrokUsage(now time.Time, a *Account) error {
	if u == nil || a == nil || u.cfg.grokBase == nil {
		return fmt.Errorf("grok billing is not configured")
	}

	monthly, monthlyErr := u.fetchGrokBillingPart(a, false)
	weekly, weeklyErr := u.fetchGrokBillingPart(a, true)
	if monthlyErr != nil && weeklyErr != nil {
		return fmt.Errorf("grok billing failed: monthly: %v; weekly: %v", monthlyErr, weeklyErr)
	}

	snap, ok := parseGrokBillingUsage(monthly, weekly, now)
	if !ok {
		return fmt.Errorf("grok billing response did not include quota utilization")
	}
	a.mu.Lock()
	a.Usage = mergeUsage(a.Usage, snap)
	a.mu.Unlock()
	logger.Info("grok usage fetch", "account", a.ID, "monthly_pct", percent(usagePrimaryUsed(snap)), "weekly_pct", percent(usageSecondaryUsed(snap)))
	restoreValidatedAccount(u.pool.antigravity, a, "Grok billing API")
	return nil
}

func (u *usagePoller) fetchGrokBillingPart(a *Account, weekly bool) ([]byte, error) {
	base := *u.cfg.grokBase
	base.Path = singleJoin(base.Path, "/billing")
	if weekly {
		query := base.Query()
		query.Set("format", "credits")
		base.RawQuery = query.Encode()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	NewGrokProvider(u.cfg.grokBase).SetAuthHeaders(req, a)
	resp, err := u.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		a.applyRateLimit(resp.Header, u.cfg.debug.Load())
		return nil, fmt.Errorf("billing rate limited: %s", resp.Status)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("billing bad status: %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

func (u *usagePoller) fetchUsage(now time.Time, a *Account) error {
	// Refresh only when the access token is expired. Codex ID tokens die in
	// about an hour; the access token is still valid for days.
	if !u.cfg.disableRefresh && accountNeedsRefresh(a) {
		if err := u.refresher.refresh(context.Background(), a); err != nil {
			errStr := err.Error()
			if u.cfg.debug.Load() {
				logger.Warn("proactive refresh failed", "account", a.ID, "error", errStr)
			}
			if errclass.IsRateLimit(err) {
				a.applyRateLimit(nil, u.cfg.debug.Load())
				return nil
			}
			if isPermanentRefreshTokenError(err) {
				if retireAfterRefreshFail(a, err, now) {
					persistDeadAccount(u.pool.antigravity, a, "refresh token revoked/invalid")
					return fmt.Errorf("refresh token invalid: %w", err)
				}
				a.mu.Lock()
				a.RefreshBlocked = true
				a.mu.Unlock()
				markAccountNeedsLogin(u.pool.antigravity, a, errStr)
				logger.Warn("codex refresh token invalid; continuing with the live access token", "account", a.ID)
			}
			// If refresh was rate limited, skip this usage fetch cycle entirely.
			if strings.Contains(errStr, "rate limited") {
				return nil // Not an error - just skip this cycle
			}
		} else {
			// Refresh succeeded - resurrect the account if it was dead
			a.mu.Lock()
			if a.Dead {
				logger.Info("resurrecting account after successful refresh", "account", a.ID)
				a.Dead = false
				a.Penalty = 0
			}
			a.mu.Unlock()
		}
	}

	usageURL := buildWhamUsageURL(u.cfg.whamBase)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	doReq := func() (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, usageURL, nil)
		u.applyCodexWHAMHeaders(req, a)
		resp, err := u.codexRoundTripper(a).RoundTrip(req)
		captureCodexResponseState(u.antigravityRuntime(), a, resp, "wham-usage")
		if err != nil {
			return nil, err
		}
		if err := httpwire.DecodeResponseBody(resp); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		return resp, nil
	}

	resp, err := doReq()
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		a.applyRateLimit(resp.Header, u.cfg.debug.Load())
		return nil
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		accType := a.Type
		// A revoked session cannot be recovered by the access token or a
		// refresh: retire the account so it stops routing and asks for relogin.
		if accType == AccountTypeCodex && resp.StatusCode == http.StatusUnauthorized {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			if upstreamTokenRevoked(resp) || upstreamBodyTokenRevoked(httpwire.BodyForInspection(nil, errBody)) {
				u.pool.disableAccountPermanently(a, "", "upstream token revoked")
				return fmt.Errorf("usage unauthorized: upstream token revoked")
			}
		}
		// Codex 401s with a still-valid access JWT are not a refresh signal.
		if accType == AccountTypeCodex && codexAccessFarFromExpiry(a, now) {
			return fmt.Errorf("usage unauthorized: %s", resp.Status)
		}

		// Got 401/403 - force a refresh attempt to recover (bypass accountNeedsRefresh)
		a.mu.Lock()
		hasRefreshToken := a.RefreshToken != ""
		a.mu.Unlock()

		if !u.cfg.disableRefresh && hasRefreshToken {
			if err := u.refresher.refresh(context.Background(), a); err == nil {
				// Refresh succeeded - retry the usage fetch
				resp.Body.Close()
				resp, err = doReq()
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusTooManyRequests {
					a.applyRateLimit(resp.Header, u.cfg.debug.Load())
					return nil
				}
				// If still 401/403 after successful refresh, add penalty but don't mark dead
				// Account is only dead if refresh itself fails
				if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
					a.mu.Lock()
					a.Penalty += 5.0
					a.mu.Unlock()
					logger.Warn("usage 401/403 after a successful refresh; adding penalty, not marking dead", "account", a.ID)
					return fmt.Errorf("usage unauthorized after refresh: %s", resp.Status)
				}
			} else {
				// Refresh failed - check if it's a permanent failure
				if errclass.IsRateLimit(err) {
					a.applyRateLimit(nil, u.cfg.debug.Load())
					return nil
				}
				if isPermanentRefreshTokenError(err) {
					if retireAfterRefreshFail(a, err, now) {
						persistDeadAccount(u.pool.antigravity, a, "refresh token revoked")
					} else {
						markAccountNeedsLogin(u.pool.antigravity, a, err.Error())
					}
					return fmt.Errorf("refresh token invalid: %w", err)
				}
				// Rate limited or other transient error - add penalty and skip
				a.mu.Lock()
				a.Penalty += 1.0
				a.mu.Unlock()
				return fmt.Errorf("usage unauthorized, refresh failed: %w", err)
			}
		} else {
			// No refresh token - mark as dead
			persistDeadAccount(u.pool.antigravity, a, "no refresh token and usage 401/403")
			return fmt.Errorf("usage unauthorized, no refresh token: %s", resp.Status)
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("usage bad status: %s", resp.Status)
	}

	var payload map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return err
	}
	whamSnap, ok := parseWhamUsage(payload, now)
	if !ok {
		return fmt.Errorf("usage response missing rate limit windows")
	}
	if credits, ok := payload["credits"].(map[string]any); ok {
		whamSnap.creditsSet = true
		whamSnap.HasCredits, _ = readBoolFromMap(credits, "has_credits")
		whamSnap.CreditsUnlimited, _ = readBoolFromMap(credits, "unlimited")
		whamSnap.CreditsBalance, _ = readFloatFromMap(credits, "balance")
	}
	if planType, ok := payload["plan_type"].(string); ok && planType != "" {
		updateAccountPlan(u.pool.antigravity, a, account.NormalizeCodexPlanType(planType))
	}
	logger.Info("usage fetch", "account", a.ID, "five_hour_pct", percent(usagePrimaryUsed(whamSnap)), "weekly_pct", percent(usageSecondaryUsed(whamSnap)))
	a.mu.Lock()
	a.Usage = mergeUsage(a.Usage, whamSnap)
	a.mu.Unlock()
	// A successful authenticated WHAM response is provider-authoritative
	// evidence that stale dead state is wrong.
	restoreValidatedAccount(u.pool.antigravity, a, "Codex WHAM usage")
	return nil
}

func buildWhamUsageURL(base *url.URL) string {
	joined := singleJoin(base.Path, "/wham/usage")
	copy := *base
	copy.Path = joined
	copy.RawQuery = ""
	return copy.String()
}

func buildWhamResetCreditsURL(base *url.URL) string {
	joined := singleJoin(base.Path, "/wham/rate-limit-reset-credits")
	copy := *base
	copy.Path = joined
	copy.RawQuery = ""
	return copy.String()
}

func (u *usagePoller) fetchCodexResetCredits(a *Account) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildWhamResetCreditsURL(u.cfg.whamBase), nil)
	if err != nil {
		return err
	}
	u.applyCodexWHAMHeaders(req, a)

	resp, err := u.codexRoundTripper(a).RoundTrip(req)
	captureCodexResponseState(u.antigravityRuntime(), a, resp, "wham-reset-credits")
	if err != nil {
		return err
	}
	if err := httpwire.DecodeResponseBody(resp); err != nil {
		_ = resp.Body.Close()
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("reset credits bad status: %s", resp.Status)
	}

	var payload struct {
		AvailableCount int `json:"available_count"`
		Credits        []struct {
			ID        string  `json:"id"`
			Status    string  `json:"status"`
			ExpiresAt *string `json:"expires_at"`
		} `json:"credits"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return err
	}

	credits := make([]RateLimitResetCredit, 0, len(payload.Credits))
	for _, credit := range payload.Credits {
		if credit.Status != "available" || credit.ExpiresAt == nil {
			continue
		}
		expiresAt, err := time.Parse(time.RFC3339Nano, *credit.ExpiresAt)
		if err != nil {
			continue
		}
		credits = append(credits, RateLimitResetCredit{
			ID:        credit.ID,
			ExpiresAt: expiresAt,
		})
	}
	sort.Slice(credits, func(i, j int) bool {
		return credits[i].ExpiresAt.Before(credits[j].ExpiresAt)
	})

	a.mu.Lock()
	a.codex.ResetCreditsAvailable = payload.AvailableCount
	a.codex.RateLimitResetCredits = credits
	a.codex.ResetCreditsRetrievedAt = time.Now()
	a.mu.Unlock()
	return nil
}

var (
	errResetCreditUnavailable = errors.New("no banked reset is available")
	errResetCreditInProgress  = errors.New("a reset is already being consumed for this account")
)

// resetCreditConsumption is what the upstream reported for a spent reset.
// RefreshError is set when the reset was spent but re-reading the account's
// credits or usage failed, so callers can still report the spend.
type resetCreditConsumption struct {
	CreditID     string `json:"credit_id"`
	Code         string `json:"code"`
	WindowsReset int    `json:"windows_reset"`
	RefreshError string `json:"refresh_error,omitempty"`
}

// consumeEarliestCodexResetCredit spends the soonest-expiring banked reset of
// a Codex account. This is irreversible, so the credit list is read fresh from
// the upstream instead of trusting the polled snapshot, and the credit is
// always chosen here rather than by the caller.
func (u *usagePoller) consumeEarliestCodexResetCredit(a *Account) (resetCreditConsumption, error) {
	if a.Type != AccountTypeCodex {
		return resetCreditConsumption{}, errors.New("banked resets are only available on Codex accounts")
	}
	a.mu.Lock()
	if a.codex.ResetCreditRedeeming {
		a.mu.Unlock()
		return resetCreditConsumption{}, errResetCreditInProgress
	}
	a.codex.ResetCreditRedeeming = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.codex.ResetCreditRedeeming = false
		a.mu.Unlock()
	}()

	if err := u.fetchCodexResetCredits(a); err != nil {
		return resetCreditConsumption{}, fmt.Errorf("confirm available resets: %w", err)
	}
	now := time.Now()
	var credit *RateLimitResetCredit
	a.mu.Lock()
	for _, candidate := range a.codex.RateLimitResetCredits {
		if candidate.ID != "" && candidate.ExpiresAt.After(now) {
			picked := candidate
			credit = &picked
			break
		}
	}
	a.mu.Unlock()
	if credit == nil {
		return resetCreditConsumption{}, errResetCreditUnavailable
	}

	code, windowsReset, err := u.consumeCodexResetCredit(a, *credit)
	if err != nil {
		return resetCreditConsumption{}, err
	}
	result := resetCreditConsumption{CreditID: credit.ID, Code: code, WindowsReset: windowsReset}
	logger.Info("reset credit consumed", "account", a.ID, "credit", credit.ID,
		"expires_in", formatDuration(credit.ExpiresAt.Sub(now)), "code", code, "windows_reset", windowsReset)

	creditsErr := u.fetchCodexResetCredits(a)
	usageErr := u.fetchUsage(time.Now(), a)
	switch {
	case creditsErr != nil && usageErr != nil:
		result.RefreshError = fmt.Sprintf("refresh reset credits: %v; refresh usage: %v", creditsErr, usageErr)
	case creditsErr != nil:
		result.RefreshError = fmt.Sprintf("refresh reset credits: %v", creditsErr)
	case usageErr != nil:
		result.RefreshError = fmt.Sprintf("refresh usage: %v", usageErr)
	}
	return result, nil
}

func buildWhamConsumeResetCreditURL(base *url.URL) string {
	joined := singleJoin(base.Path, "/wham/rate-limit-reset-credits/consume")
	copy := *base
	copy.Path = joined
	copy.RawQuery = ""
	return copy.String()
}

func (u *usagePoller) consumeCodexResetCredit(a *Account, credit RateLimitResetCredit) (string, int, error) {
	body, err := json.Marshal(map[string]string{
		"redeem_request_id": codexResetCreditRedeemRequestID(credit.ID),
		"credit_id":         credit.ID,
	})
	if err != nil {
		return "", 0, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, buildWhamConsumeResetCreditURL(u.cfg.whamBase), bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	u.applyCodexWHAMHeaders(req, a)
	req.Header.Set("Content-Type", "application/json")

	resp, err := u.codexRoundTripper(a).RoundTrip(req)
	captureCodexResponseState(u.antigravityRuntime(), a, resp, "wham-reset-credit-consume")
	if err != nil {
		return "", 0, err
	}
	if err := httpwire.DecodeResponseBody(resp); err != nil {
		_ = resp.Body.Close()
		return "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("consume reset credit bad status: %s", resp.Status)
	}

	var payload struct {
		Code         string `json:"code"`
		WindowsReset int    `json:"windows_reset"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", 0, err
	}
	return payload.Code, payload.WindowsReset, nil
}

func parseClaudeResetAt(value any) (time.Time, bool) {
	switch v := value.(type) {
	case string:
		v = strings.TrimSpace(v)
		if v == "" {
			return time.Time{}, false
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return time.Time{}, false
		}
		return t, true
	case float64:
		if v <= 0 {
			return time.Time{}, false
		}
		return time.Unix(int64(v), 0), true
	case int64:
		if v <= 0 {
			return time.Time{}, false
		}
		return time.Unix(v, 0), true
	case int:
		if v <= 0 {
			return time.Time{}, false
		}
		return time.Unix(int64(v), 0), true
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return time.Unix(n, 0), true
		}
	}
	return time.Time{}, false
}

// fetchClaudeUsage fetches usage data from Claude's /api/oauth/usage endpoint.
func (u *usagePoller) fetchClaudeUsage(now time.Time, a *Account) error {
	// Only OAuth tokens can use the usage endpoint
	a.mu.Lock()
	access := a.AccessToken
	prevPrimaryResetAt := a.Usage.PrimaryResetAt
	prevSecondaryResetAt := a.Usage.SecondaryResetAt
	a.mu.Unlock()

	if !strings.HasPrefix(access, "sk-ant-oat") {
		// API keys don't have a usage endpoint
		return nil
	}

	usageURL := u.cfg.claudeBase.String() + "/api/oauth/usage"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, usageURL, nil)

	// Set all the Claude Code headers
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("anthropic-version", claudecode.AnthropicVersion)
	req.Header.Set("anthropic-dangerous-direct-browser-access", "true")
	req.Header.Set("anthropic-beta", claudecode.MinimalBetaHeader())
	req.Header.Set("User-Agent", claudecode.ClaudeCodeUserAgent())
	req.Header.Set("X-Claude-Code-Session-Id", u.claude.AccountSessionID(a.ID))
	req.Header.Set("X-App", "cli")
	req.Header.Set("Accept", "application/json")
	claudecode.StainlessHeaders(req.Header.Set)

	resp, err := u.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		a.applyRateLimit(resp.Header, u.cfg.debug.Load())
		return nil
	}

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		inspected := httpwire.BodyForInspection(nil, errBody)
		if errclass.IsClaudeOrganizationDisabled(inspected) {
			u.pool.disableAccountPermanently(a, "", logredact.SafeText(inspected))
			return fmt.Errorf("claude organization disabled")
		}
		resp.Body = io.NopCloser(bytes.NewReader(errBody))
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		// Try refresh once
		refreshAttempted := false
		refreshSucceeded := false
		hasRefreshToken := false
		if !u.cfg.disableRefresh {
			a.mu.Lock()
			hasRefreshToken = a.RefreshToken != ""
			a.mu.Unlock()
		}
		if !u.cfg.disableRefresh && hasRefreshToken {
			refreshAttempted = true
			if err := u.refresher.refresh(context.Background(), a); err == nil {
				refreshSucceeded = true
				resp.Body.Close()
				// Update token after refresh
				a.mu.Lock()
				access = a.AccessToken
				a.mu.Unlock()
				req.Header.Set("Authorization", "Bearer "+access)
				resp, err = u.transport.RoundTrip(req)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
			} else if errclass.IsRateLimit(err) {
				a.applyRateLimit(nil, u.cfg.debug.Load())
				return nil
			}
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			a.mu.Lock()
			a.Penalty += 0.3
			a.mu.Unlock()
			if u.cfg.debug.Load() {
				if refreshAttempted && refreshSucceeded {
					logger.Warn("claude usage 401/403 even after a refresh; keeping the account alive and adding penalty", "account", a.ID)
				} else {
					logger.Warn("claude usage 401/403 without a refresh; adding penalty", "account", a.ID)
				}
			}
			return fmt.Errorf("claude usage unauthorized (not marking dead): %s", resp.Status)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("claude usage bad status: %s", resp.Status)
	}

	// Parse the Claude usage response
	var payload struct {
		FiveHour *struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    any      `json:"resets_at"`
		} `json:"five_hour"`
		SevenDay *struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    any      `json:"resets_at"`
		} `json:"seven_day"`
		SevenDaySonnet *struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    any      `json:"resets_at"`
		} `json:"seven_day_sonnet"`
		SevenDayOpus *struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    any      `json:"resets_at"`
		} `json:"seven_day_opus"`
		ExtraUsage *struct {
			IsEnabled   bool     `json:"is_enabled"`
			Utilization *float64 `json:"utilization"`
		} `json:"extra_usage"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return err
	}

	snap := UsageSnapshot{
		RetrievedAt: now,
		Source:      "claude-api",
	}

	// Map five_hour to primary, seven_day to secondary
	if payload.FiveHour != nil {
		if payload.FiveHour.Utilization != nil {
			snap.primarySet = true
			snap.PrimaryUsageReported = true
			snap.PrimaryUsed = *payload.FiveHour.Utilization / 100.0
			snap.PrimaryUsedPercent = *payload.FiveHour.Utilization / 100.0
		}
		if t, ok := parseClaudeResetAt(payload.FiveHour.ResetsAt); ok {
			snap.PrimaryResetAt = t
		} else {
			// Some accounts return resets_at=null when utilization=0. Keep the prior cadence
			// when we have one, otherwise synthesize a reasonable next reset so the 5h
			// window still shows up in the dashboard.
			snap.PrimaryResetAt = inferClaudeWindowReset(now, prevPrimaryResetAt, 5*time.Hour)
		}
	}

	if payload.SevenDay != nil {
		if payload.SevenDay.Utilization != nil {
			snap.secondarySet = true
			snap.SecondaryUsageReported = true
			snap.SecondaryUsed = *payload.SevenDay.Utilization / 100.0
			snap.SecondaryUsedPercent = *payload.SevenDay.Utilization / 100.0
		}
		if t, ok := parseClaudeResetAt(payload.SevenDay.ResetsAt); ok {
			snap.SecondaryResetAt = t
		} else {
			snap.SecondaryResetAt = inferClaudeWindowReset(now, prevSecondaryResetAt, 7*24*time.Hour)
		}
	}

	// Fall back to model-specific buckets when top-level seven_day is empty.
	// Pro/Team plans report per-model usage (seven_day_sonnet, seven_day_opus)
	// instead of aggregate seven_day.
	if snap.SecondaryUsedPercent == 0 && snap.SecondaryResetAt.IsZero() {
		type bucket struct {
			Utilization *float64
			ResetsAt    any
		}
		var candidates []bucket
		if payload.SevenDaySonnet != nil {
			candidates = append(candidates, bucket{payload.SevenDaySonnet.Utilization, payload.SevenDaySonnet.ResetsAt})
		}
		if payload.SevenDayOpus != nil {
			candidates = append(candidates, bucket{payload.SevenDayOpus.Utilization, payload.SevenDayOpus.ResetsAt})
		}
		for _, c := range candidates {
			if c.Utilization != nil && *c.Utilization/100.0 > snap.SecondaryUsedPercent {
				snap.SecondaryUsed = *c.Utilization / 100.0
				snap.SecondaryUsedPercent = *c.Utilization / 100.0
				if t, ok := parseClaudeResetAt(c.ResetsAt); ok {
					snap.SecondaryResetAt = t
				}
			}
		}
	}

	logger.Info("claude usage fetch", "account", a.ID,
		"five_hour_pct", percent(snap.PrimaryUsedPercent),
		"seven_day_pct", percent(snap.SecondaryUsedPercent))

	a.mu.Lock()
	a.Usage = mergeUsage(a.Usage, snap)
	a.mu.Unlock()
	syncUsageCooldown(a)

	return nil
}

func inferClaudeWindowReset(now, prev time.Time, window time.Duration) time.Time {
	if prev.IsZero() {
		return now.Add(window)
	}
	elapsed := now.Sub(prev)
	if elapsed < 0 {
		return prev
	}
	cycles := int64(elapsed / window)
	return prev.Add(time.Duration(cycles+1) * window)
}

// DailyBreakdownDay represents one day of usage data.
type DailyBreakdownDay struct {
	Date     string
	Surfaces map[string]float64
}

// fetchDailyBreakdownData fetches the daily token usage breakdown and returns structured data.
func (u *usagePoller) fetchDailyBreakdownData(a *Account) ([]DailyBreakdownDay, error) {
	base := u.cfg.whamBase
	joined := singleJoin(base.Path, "/wham/usage/daily-token-usage-breakdown")
	endpoint := *base
	endpoint.Path = joined
	endpoint.RawQuery = ""

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	u.applyCodexWHAMHeaders(req, a)

	resp, err := u.codexRoundTripper(a).RoundTrip(req)
	captureCodexResponseState(u.antigravityRuntime(), a, resp, "wham-daily-breakdown")
	if err != nil {
		return nil, err
	}
	if err := httpwire.DecodeResponseBody(resp); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var payload struct {
		Data []struct {
			Date                      string             `json:"date"`
			ProductSurfaceUsageValues map[string]float64 `json:"product_surface_usage_values"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, err
	}

	var result []DailyBreakdownDay
	for _, d := range payload.Data {
		result = append(result, DailyBreakdownDay{
			Date:     d.Date,
			Surfaces: d.ProductSurfaceUsageValues,
		})
	}
	return result, nil
}

func hasCodexUsageHeaders(hdr http.Header) bool {
	for _, key := range []string{
		"X-Codex-Primary-Used-Percent",
		"X-Codex-Secondary-Used-Percent",
		"X-Codex-Primary-Window-Minutes",
		"X-Codex-Secondary-Window-Minutes",
	} {
		if hdr.Get(key) != "" {
			return true
		}
	}
	return false
}

func clearCodexUsageHeaders(hdr http.Header) {
	for _, slot := range []string{"Primary", "Secondary"} {
		for _, suffix := range []string{"Used-Percent", "Window-Minutes", "Reset-At", "Reset-After-Seconds"} {
			hdr.Del("X-Codex-" + slot + "-" + suffix)
		}
	}
}

func setCodexUsageSlotHeaders(hdr http.Header, slot string, window *codexUsageWindow) {
	if window == nil {
		return
	}
	prefix := "X-Codex-" + slot + "-"
	hdr.Set(prefix+"Used-Percent", fmt.Sprintf("%.1f", window.UsedPercent*100))
	hdr.Set(prefix+"Window-Minutes", strconv.Itoa(window.WindowMinutes))
	if !window.ResetAt.IsZero() {
		hdr.Set(prefix+"Reset-At", strconv.FormatInt(window.ResetAt.Unix(), 10))
		resetAfter := int64(time.Until(window.ResetAt).Seconds())
		if resetAfter < 0 {
			resetAfter = 0
		}
		hdr.Set(prefix+"Reset-After-Seconds", strconv.FormatInt(resetAfter, 10))
	}
}

// replaceUsageHeaders replaces individual account usage headers with pool aggregate values.
// This shows the client the overall pool capacity rather than a single account's usage.
// Supports Codex (X-Codex-*), Claude (anthropic-ratelimit-unified-*), and
// Kimi/OpenAI-style (x-ratelimit-*) headers.
func (p *poolState) replaceUsageHeaders(hdr http.Header) {
	// Use time-weighted usage for more accurate pool utilization reporting.
	// This discounts accounts that are about to reset (their high usage doesn't matter).
	snap := p.timeWeightedUsage()
	if snap.RetrievedAt.IsZero() {
		return // No usage data available
	}

	// Codex clients consume positional primary/secondary slots, while the pool stores
	// semantic five-hour/weekly windows. Re-encode the available windows in duration
	// order so a weekly-only limit is emitted as upstream primary, matching OpenAI.
	if hasCodexUsageHeaders(hdr) {
		codexSnap := p.timeWeightedUsageByType(AccountTypeCodex)
		if !codexSnap.RetrievedAt.IsZero() {
			slots := codexUsageSlotsFromSnapshot(codexSnap)
			if slots.Primary != nil {
				clearCodexUsageHeaders(hdr)
				setCodexUsageSlotHeaders(hdr, "Primary", slots.Primary)
				setCodexUsageSlotHeaders(hdr, "Secondary", slots.Secondary)
			}
		}
	}

	// Claude unified rate limit headers: Replace with time-weighted pool values.
	// Only replace if the header exists (indicates this was a Claude request).
	if hdr.Get("anthropic-ratelimit-unified-primary-utilization") != "" ||
		hdr.Get("anthropic-ratelimit-unified-tokens-utilization") != "" ||
		hdr.Get("anthropic-ratelimit-unified-requests-utilization") != "" ||
		hdr.Get("anthropic-ratelimit-unified-5h-utilization") != "" ||
		hdr.Get("anthropic-ratelimit-unified-7d-utilization") != "" ||
		hdr.Get("anthropic-ratelimit-unified-primary-reset") != "" ||
		hdr.Get("anthropic-ratelimit-unified-secondary-reset") != "" ||
		hdr.Get("anthropic-ratelimit-unified-5h-reset") != "" ||
		hdr.Get("anthropic-ratelimit-unified-7d-reset") != "" ||
		hdr.Get("anthropic-ratelimit-unified-reset") != "" ||
		hdr.Get("anthropic-ratelimit-unified-status") != "" ||
		hdr.Get("anthropic-ratelimit-unified-5h-status") != "" ||
		hdr.Get("anthropic-ratelimit-unified-7d-status") != "" {
		claudeSnap := p.timeWeightedUsageByType(AccountTypeClaude)
		if claudeSnap.RetrievedAt.IsZero() {
			claudeSnap = snap // Fall back to overall time-weighted average
		}

		// Replace primary/tokens utilization (0-100 scale)
		primaryUtil := fmt.Sprintf("%.1f", claudeSnap.PrimaryUsedPercent*100)
		hdr.Set("anthropic-ratelimit-unified-primary-utilization", primaryUtil)
		hdr.Set("anthropic-ratelimit-unified-tokens-utilization", primaryUtil)
		hdr.Set("anthropic-ratelimit-unified-5h-utilization", primaryUtil)

		// Replace secondary/requests utilization
		secondaryUtil := fmt.Sprintf("%.1f", claudeSnap.SecondaryUsedPercent*100)
		hdr.Set("anthropic-ratelimit-unified-secondary-utilization", secondaryUtil)
		hdr.Set("anthropic-ratelimit-unified-requests-utilization", secondaryUtil)
		hdr.Set("anthropic-ratelimit-unified-7d-utilization", secondaryUtil)

		// Use earliest reset time (soonest capacity refill) instead of latest
		now := time.Now()
		if !claudeSnap.PrimaryResetAt.IsZero() {
			hdr.Set("anthropic-ratelimit-unified-primary-reset", strconv.FormatInt(claudeSnap.PrimaryResetAt.Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-tokens-reset", strconv.FormatInt(claudeSnap.PrimaryResetAt.Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(claudeSnap.PrimaryResetAt.Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(claudeSnap.PrimaryResetAt.Unix(), 10))
		} else {
			hdr.Set("anthropic-ratelimit-unified-primary-reset", strconv.FormatInt(now.Add(5*time.Hour).Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-tokens-reset", strconv.FormatInt(now.Add(5*time.Hour).Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(now.Add(5*time.Hour).Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(now.Add(5*time.Hour).Unix(), 10))
		}
		if !claudeSnap.SecondaryResetAt.IsZero() {
			hdr.Set("anthropic-ratelimit-unified-secondary-reset", strconv.FormatInt(claudeSnap.SecondaryResetAt.Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-requests-reset", strconv.FormatInt(claudeSnap.SecondaryResetAt.Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(claudeSnap.SecondaryResetAt.Unix(), 10))
		} else {
			hdr.Set("anthropic-ratelimit-unified-secondary-reset", strconv.FormatInt(now.Add(7*24*time.Hour).Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-requests-reset", strconv.FormatInt(now.Add(7*24*time.Hour).Unix(), 10))
			hdr.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(now.Add(7*24*time.Hour).Unix(), 10))
		}

		// Set status based on time-weighted utilization
		status := "ok"
		if claudeSnap.PrimaryUsedPercent > 0.8 || claudeSnap.SecondaryUsedPercent > 0.8 {
			status = "warning"
		}
		if claudeSnap.PrimaryUsedPercent > 0.95 || claudeSnap.SecondaryUsedPercent > 0.95 {
			status = "exceeded"
		}
		hdr.Set("anthropic-ratelimit-unified-status", status)
		hdr.Set("anthropic-ratelimit-unified-5h-status", status)
		hdr.Set("anthropic-ratelimit-unified-7d-status", status)
		hdr.Set("anthropic-ratelimit-unified-primary-status", status)
	}

	hasKimiRateLimit := false
	for key := range hdr {
		if strings.Contains(strings.ToLower(key), "x-ratelimit") {
			hasKimiRateLimit = true
			break
		}
	}
	if hasKimiRateLimit {
		kimiSnap := p.timeWeightedUsageByType(AccountTypeKimi)
		if kimiSnap.RetrievedAt.IsZero() {
			kimiSnap = p.timeWeightedUsage()
		}

		reqUsed := ratelimit.ClampPercent(kimiSnap.PrimaryUsedPercent)
		tokenUsed := ratelimit.ClampPercent(kimiSnap.SecondaryUsedPercent)

		// Requests window
		if reqLimit, ok := ratelimit.ParseFloat(hdr.Get("x-ratelimit-limit-requests")); ok && reqLimit > 0 {
			reqRemaining := int64(math.Round(reqLimit * (1.0 - reqUsed)))
			hdr.Set("x-ratelimit-remaining-requests", strconv.FormatInt(reqRemaining, 10))
			if !kimiSnap.PrimaryResetAt.IsZero() {
				hdr.Set("x-ratelimit-reset-requests", strconv.FormatInt(kimiSnap.PrimaryResetAt.Unix(), 10))
			}
		} else if reqLimit, ok := ratelimit.ParseFloat(hdr.Get("x-ratelimit-requests-limit")); ok && reqLimit > 0 {
			reqRemaining := int64(math.Round(reqLimit * (1.0 - reqUsed)))
			hdr.Set("x-ratelimit-requests-remaining", strconv.FormatInt(reqRemaining, 10))
			if !kimiSnap.PrimaryResetAt.IsZero() {
				hdr.Set("x-ratelimit-requests-reset", strconv.FormatInt(kimiSnap.PrimaryResetAt.Unix(), 10))
			}
		}

		// Token window
		if tokenLimit, ok := ratelimit.ParseFloat(hdr.Get("x-ratelimit-limit-tokens")); ok && tokenLimit > 0 {
			tokenRemaining := int64(math.Round(tokenLimit * (1.0 - tokenUsed)))
			hdr.Set("x-ratelimit-remaining-tokens", strconv.FormatInt(tokenRemaining, 10))
			if !kimiSnap.SecondaryResetAt.IsZero() {
				hdr.Set("x-ratelimit-reset-tokens", strconv.FormatInt(kimiSnap.SecondaryResetAt.Unix(), 10))
			}
		} else if tokenLimit, ok := ratelimit.ParseFloat(hdr.Get("x-ratelimit-tokens-limit")); ok && tokenLimit > 0 {
			tokenRemaining := int64(math.Round(tokenLimit * (1.0 - tokenUsed)))
			hdr.Set("x-ratelimit-tokens-remaining", strconv.FormatInt(tokenRemaining, 10))
			if !kimiSnap.SecondaryResetAt.IsZero() {
				hdr.Set("x-ratelimit-tokens-reset", strconv.FormatInt(kimiSnap.SecondaryResetAt.Unix(), 10))
			}
		}
	}
}

// fetchKimiUsage fetches usage data from Kimi's /v1/usages endpoint.
func (u *usagePoller) fetchKimiUsage(now time.Time, a *Account) error {
	a.mu.Lock()
	access := a.AccessToken
	a.mu.Unlock()

	usageURL := u.cfg.kimiBase.String() + "/v1/usages"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, usageURL, nil)
	req.Header.Set("Authorization", "Bearer "+access)

	resp, err := u.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		a.mu.Lock()
		a.Dead = true
		a.Penalty += 100.0
		a.mu.Unlock()
		logger.Warn("marking kimi account as dead", "account", a.ID, "usage_status", resp.StatusCode)
		if err := saveAccount(u.pool.antigravity, a); err != nil {
			logger.Warn("failed to save dead kimi account", "account", a.ID, "error", err)
		}
		return fmt.Errorf("kimi usage unauthorized: %s", resp.Status)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("kimi usage bad status: %s", resp.Status)
	}

	var payload struct {
		Usage struct {
			Used      any    `json:"used"`
			Limit     any    `json:"limit"`
			Remaining any    `json:"remaining"`
			ResetAt   string `json:"reset_at"`
		} `json:"usage"`
		Limits []struct {
			Detail map[string]any `json:"detail"`
			Window struct {
				Duration int    `json:"duration"`
				TimeUnit string `json:"timeUnit"`
			} `json:"window"`
		} `json:"limits"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return err
	}

	snap := UsageSnapshot{
		RetrievedAt: now,
		Source:      "kimi-api",
	}

	// Primary usage: overall used/limit
	if limit, ok := readFloat(payload.Usage.Limit); ok && limit > 0 {
		if used, ok := readFloat(payload.Usage.Used); ok {
			snap.PrimaryUsedPercent = used / limit
		} else if remaining, ok := readFloat(payload.Usage.Remaining); ok {
			snap.PrimaryUsedPercent = ratelimit.ClampPercent((limit - remaining) / limit)
		}
		snap.PrimaryUsed = snap.PrimaryUsedPercent
		snap.PrimaryUsedPercent = ratelimit.ClampPercent(snap.PrimaryUsedPercent)
		snap.PrimaryUsed = ratelimit.ClampPercent(snap.PrimaryUsed)
	}

	// Parse reset time
	if payload.Usage.ResetAt != "" {
		if t, err := time.Parse(time.RFC3339, payload.Usage.ResetAt); err == nil {
			snap.PrimaryResetAt = t
		}
	}

	// Find DAY-window limit for secondary usage
	for _, lim := range payload.Limits {
		if strings.EqualFold(lim.Window.TimeUnit, "DAY") {
			if detail := lim.Detail; detail != nil {
				if used, ok := readFloatFromMap(detail, "used"); ok {
					if limit, ok := readFloatFromMap(detail, "limit"); ok && limit > 0 {
						snap.SecondaryUsedPercent = used / limit
						snap.SecondaryUsed = snap.SecondaryUsedPercent
					}
				}
			}
			break
		}
	}

	logger.Info("kimi usage fetch", "account", a.ID,
		"primary_pct", percent(snap.PrimaryUsedPercent),
		"secondary_pct", percent(snap.SecondaryUsedPercent))

	a.mu.Lock()
	a.Usage = mergeUsage(a.Usage, snap)
	a.mu.Unlock()
	restoreValidatedAccount(u.pool.antigravity, a, "Kimi usage API")
	return nil
}

// seedMinimaxUsage sends a minimal request to capture initial rate limit headers.
func (u *usagePoller) seedMinimaxUsage(now time.Time, a *Account) error {
	a.mu.Lock()
	access := a.AccessToken
	a.mu.Unlock()

	seedURL := u.cfg.minimaxBase.String() + "/v1/messages"
	body := []byte(`{"model":"MiniMax-M3","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, seedURL, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", claudecode.AnthropicVersion)

	resp, err := u.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		a.mu.Lock()
		a.Dead = true
		a.Penalty += 100.0
		a.mu.Unlock()
		logger.Warn("marking minimax account as dead", "account", a.ID, "seed_status", resp.StatusCode)
		if err := saveAccount(u.pool.antigravity, a); err != nil {
			logger.Warn("failed to save dead minimax account", "account", a.ID, "error", err)
		}
		return fmt.Errorf("minimax seed unauthorized: %s", resp.Status)
	}

	// A successful model request proves the static credential is live, even when
	// an older request-scoped 401 left a persisted dead flag behind.
	applyMinimaxRateLimits(a, resp.Header, now)
	restoreValidatedAccount(u.pool.antigravity, a, "MiniMax model")

	return nil
}

func (u *usagePoller) syncZAIUsage(now time.Time, a *Account) error {
	a.mu.Lock()
	projectToken, needsLogin := a.zai.projectToken, a.NeedsLogin
	a.mu.Unlock()
	if projectToken {
		if needsLogin {
			return nil
		}
		if !u.cfg.disableRefresh && accountNeedsRefresh(a) {
			if err := u.refresher.refresh(context.Background(), a); err != nil {
				return fmt.Errorf("zai project token: %w", err)
			}
		}
	}
	a.mu.Lock()
	access := a.AccessToken
	a.mu.Unlock()
	if access == "" {
		return errors.New("zai account has no project token yet")
	}

	// Sync model discovery and validate the key. The /v1/models response may
	// expose immediate request/token rate-limit headers, but those headers are
	// not a substitute for Coding Plan's separate 5-hour and weekly quotas.
	modelsURL := u.cfg.zaiBase.String() + "/v1/models"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	req.Header.Set("X-Api-Key", access)
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("anthropic-version", claudecode.AnthropicVersion)

	resp, err := u.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		u.rejectZAICredential(a, projectToken, resp.Status)
		return fmt.Errorf("zai models unauthorized: %s", resp.Status)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("zai models bad status: %s", resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read zai models: %w", err)
	}
	models, err := parseZAIModels(body)
	var rejected *zaiModelError
	if errors.As(err, &rejected) {
		if rejected.credentialRejected() {
			u.rejectZAICredential(a, projectToken, fmt.Sprintf("HTTP %d, Z.ai code %d", resp.StatusCode, rejected.Code))
			return fmt.Errorf("zai models unauthorized: %w", err)
		}
		return fmt.Errorf("zai models rejected: %w", err)
	}
	if err != nil {
		return fmt.Errorf("decode zai models: %w", err)
	}

	snap, hasHeaderQuota := parseZAIResponseRateLimits(resp.Header)
	quota, hasQuota := u.fetchZAIQuota(ctx, now, access)

	a.mu.Lock()
	a.Models = models
	a.ModelsFetchedAt = now

	if hasQuota {
		if a.Usage.Source == "zai-quota" {
			a.Usage = mergeUsage(a.Usage, quota)
		} else {
			a.Usage = quota
		}
	} else if hasHeaderQuota && a.Usage.Source != "zai-quota" {
		snap.RetrievedAt = now
		a.Usage = mergeUsage(a.Usage, snap)
	} else if a.Usage.Source == "zai-api" || a.Usage.Source == "config" {
		// Clear state synthesized by older codex-pool versions. Unknown is
		// preferable to presenting a fabricated 24-hour/weekly reset.
		a.Usage = UsageSnapshot{RetrievedAt: now, Source: "zai-models"}
	} else {
		// Preserve real usage learned from prior quota or request headers while
		// advancing the model-sync timestamp so we do not hammer discovery.
		a.Usage.RetrievedAt = now
	}
	a.mu.Unlock()

	restoreValidatedAccount(u.pool.antigravity, a, "Z.ai model API")
	_ = saveAccount(u.pool.antigravity, a)
	return nil
}

func (u *usagePoller) fetchZAIQuota(ctx context.Context, now time.Time, credential string) (UsageSnapshot, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, zaiQuotaURL(u.cfg.zaiBase), nil)
	if err != nil {
		return UsageSnapshot{}, false
	}
	req.Header.Set("Authorization", credential)
	resp, err := u.transport.RoundTrip(req)
	if err != nil {
		return UsageSnapshot{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return UsageSnapshot{}, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return UsageSnapshot{}, false
	}
	quota, err := parseZAIQuota(body)
	if err != nil {
		return UsageSnapshot{}, false
	}
	return quota.usage(now)
}

func (u *usagePoller) rejectZAICredential(a *Account, projectToken bool, status string) {
	if !projectToken {
		u.retireZAIKey(a, status)
		return
	}
	if u.refresher != nil {
		if zai := zaiProviderIn(u.refresher.registry); zai != nil {
			zai.dropProjectToken(a)
		}
	}
}

func (u *usagePoller) retireZAIKey(a *Account, status string) {
	a.mu.Lock()
	a.Dead = true
	a.Penalty += 100.0
	a.mu.Unlock()
	logger.Warn("marking zai account as dead", "account", a.ID, "models_status", status)
	if err := saveAccount(u.pool.antigravity, a); err != nil {
		logger.Warn("failed to save dead zai account", "account", a.ID, "error", err)
	}
}

// applyMinimaxRateLimits extracts rate limit data from MiniMax response headers and updates the account.
func applyMinimaxRateLimits(a *Account, headers http.Header, now time.Time) {
	remaining := headers.Get("x-ratelimit-remaining")
	limit := headers.Get("x-ratelimit-limit")
	if remaining == "" && limit == "" {
		// Try anthropic-style headers
		remaining = headers.Get("anthropic-ratelimit-requests-remaining")
		limit = headers.Get("anthropic-ratelimit-requests-limit")
	}

	if remaining == "" || limit == "" {
		return
	}

	remainingVal, err1 := strconv.ParseFloat(remaining, 64)
	limitVal, err2 := strconv.ParseFloat(limit, 64)
	if err1 != nil || err2 != nil || limitVal <= 0 {
		return
	}

	usedPercent := (limitVal - remainingVal) / limitVal

	// Try token-based limits too
	tokenRemaining := headers.Get("anthropic-ratelimit-tokens-remaining")
	tokenLimit := headers.Get("anthropic-ratelimit-tokens-limit")
	var tokenUsedPercent float64
	if tokenRemaining != "" && tokenLimit != "" {
		tRemain, err1 := strconv.ParseFloat(tokenRemaining, 64)
		tLimit, err2 := strconv.ParseFloat(tokenLimit, 64)
		if err1 == nil && err2 == nil && tLimit > 0 {
			tokenUsedPercent = (tLimit - tRemain) / tLimit
		}
	}

	snap := UsageSnapshot{
		PrimaryUsedPercent:   usedPercent,
		PrimaryUsed:          usedPercent,
		SecondaryUsedPercent: tokenUsedPercent,
		SecondaryUsed:        tokenUsedPercent,
		RetrievedAt:          now,
		Source:               "headers",
	}

	// Parse reset time
	resetStr := headers.Get("anthropic-ratelimit-requests-reset")
	if resetStr == "" {
		resetStr = headers.Get("x-ratelimit-reset")
	}
	if resetStr != "" {
		if t, err := time.Parse(time.RFC3339, resetStr); err == nil {
			snap.PrimaryResetAt = t
		}
	}

	a.mu.Lock()
	a.Usage = mergeUsage(a.Usage, snap)
	a.mu.Unlock()
}

// readFloat reads a float64 from a map with a string key.
func readFloatFromMap(m map[string]any, key string) (float64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	return readFloat(v)
}

func readBoolFromMap(m map[string]any, key string) (bool, bool) {
	v, ok := m[key]
	if !ok {
		return false, false
	}
	switch value := v.(type) {
	case bool:
		return value, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		return parsed, err == nil
	default:
		return false, false
	}
}

func readFloat(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case int64:
		return float64(val), true
	case int:
		return float64(val), true
	case int32:
		return float64(val), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		return f, err == nil
	case json.Number:
		f, err := val.Float64()
		return f, err == nil
	}
	return 0, false
}
