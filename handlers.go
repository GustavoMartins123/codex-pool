package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/pooltoken"
)

func (h *proxyHandler) serveHealth(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	httpwire.RespondJSON(w, map[string]any{
		"status": "ok",
		"uptime": formatDuration(time.Since(h.startTime)),
	})
}

func (h *proxyHandler) serveLivez(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	httpwire.RespondJSON(w, map[string]any{
		"status": "ok",
	})
}

func (h *proxyHandler) serveReadyz(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	if h.pool == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		httpwire.RespondJSON(w, map[string]any{
			"status": "not_ready",
			"error":  "pool not initialized",
		})
		return
	}
	httpwire.RespondJSON(w, map[string]any{
		"status": "ready",
	})
}

func (h *proxyHandler) serveAccounts(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if h.passport == nil || h.pool == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "account authority unavailable")
		return
	}
	type row struct {
		CanManage               bool        `json:"can_manage"`
		Owned                   bool        `json:"owned"`
		SharedBy                string      `json:"shared_by,omitempty"`
		CanConsumeReset         bool        `json:"can_consume_reset"`
		CanVerify               bool        `json:"can_verify"`
		ID                      string      `json:"id"`
		PublicID                string      `json:"public_id"`
		Type                    AccountType `json:"type"`
		PlanType                string      `json:"plan_type,omitempty"`
		PlanName                string      `json:"plan_name,omitempty"`
		PlanSharing             string      `json:"plan_sharing,omitempty"`
		Email                   string      `json:"email,omitempty"`
		AccountID               string      `json:"account_id,omitempty"`
		IDTokenChatGPTAccountID string      `json:"id_token_chatgpt_account_id,omitempty"`
		WorkspaceID             string      `json:"workspace_id,omitempty"`
		WorkspaceName           string      `json:"workspace_name,omitempty"`
		WorkspaceColor          string      `json:"workspace_color,omitempty"`
		Disabled                bool        `json:"disabled"`
		Dead                    bool        `json:"dead"`
		NeedsLogin              bool        `json:"needs_login,omitempty"`
		AuthError               string      `json:"auth_error,omitempty"`
		AwaitingLogin           bool        `json:"awaiting_login,omitempty"`
		ZAIAuth                 string      `json:"zai_auth,omitempty"`
		PlanLevel               string      `json:"plan_level,omitempty"`
		NeedsVerification       bool        `json:"needs_verification,omitempty"`
		HealthBlocked           bool        `json:"health_blocked,omitempty"`
		VerificationURL         string      `json:"verification_url,omitempty"`
		AccountVerificationURL  string      `json:"account_verification_url,omitempty"`
		HealthError             string      `json:"health_error,omitempty"`
		CyberAccess             bool        `json:"cyber_access,omitempty"`
		BillingActiveUntil      string      `json:"billing_active_until,omitempty"`
		BillingPeriod           string      `json:"billing_period,omitempty"`
		BillingWillRenew        *bool       `json:"billing_will_renew,omitempty"`
		BillingUnsupported      bool        `json:"billing_unsupported,omitempty"`
		Inflight                int64       `json:"inflight"`
		ExpiresAt               time.Time   `json:"expires_at,omitempty"`
		LastRefresh             time.Time   `json:"last_refresh,omitempty"`
		Penalty                 float64     `json:"penalty"`
		Score                   float64     `json:"score"`
		ScoreTooltip            string      `json:"score_tooltip,omitempty"`
		IsPrimary               bool        `json:"is_primary"`
		State                   string      `json:"state"`
		StateReason             string      `json:"state_reason,omitempty"`
		StateRoutable           bool        `json:"state_routable"`
		StateTransitions        any         `json:"state_transitions,omitempty"`
		Usage                   any         `json:"usage"`
		Totals                  any         `json:"totals"`
	}
	now := time.Now()
	// Labels are cosmetic: a read failure leaves the rows unlabelled.
	workspaceLabels, err := h.passport.workspaceLabels()
	if err != nil {
		log.Printf("load workspace labels: %v", err)
	}
	accounts := h.pool.allAccounts()
	out := make([]row, 0, len(accounts))
	operator := h.accountTableOperator(providerContributionActor(r))
	for _, a := range accounts {
		if !h.accountTableVisible(providerContributionActor(r), a) {
			continue
		}
		owned := false
		sharedBy := ""
		if resource := h.passport.accountResourceOf(a); resource != nil {
			owned = resource.OwnerID == providerContributionActor(r)
			if !owned && resource.OwnerID != "" {
				if owner := h.passport.principal(resource.OwnerID); owner != nil {
					sharedBy = sharingPersonName(owner)
				}
			}
		}
		canManage := h.passport.authorizeAccount(providerContributionActor(r), a, "manage") == nil
		canConsumeReset := h.passport.authorizeAccount(providerContributionActor(r), a, "consume_reset") == nil
		a.mu.Lock()
		planType := a.PlanType
		planName, planSharing := a.PlanName, a.PlanSharing
		email := a.Email
		accountID := a.codex.AccountID
		idTokID := a.codex.IDTokenChatGPTAccountID
		disabled := a.Disabled
		dead := a.Dead
		needsLogin := a.NeedsLogin
		authError := a.AuthError
		awaitingLogin := isPlaceholderAccountLocked(a)
		zaiAuth, planLevel := a.zai.auth, a.zai.planLevel
		needsVerification := a.NeedsVerification
		healthBlocked := accountHealthBlockedLocked(a)
		verificationURL := a.VerificationURL
		accountVerificationURL := ""
		if a.Type == AccountTypeAntigravity {
			accountVerificationURL = antigravityAccountBoundVerificationURL(verificationURL, email)
		}
		if !canManage {
			verificationURL = ""
			accountVerificationURL = ""
		}
		healthError := a.HealthError
		cyberAccess := a.codex.CyberAccess
		billingUntil := ""
		if !a.codex.SubscriptionActiveUntil.IsZero() {
			billingUntil = a.codex.SubscriptionActiveUntil.UTC().Format(time.RFC3339)
		}
		billingPeriod := a.codex.SubscriptionBillingPeriod
		billingWillRenew := a.codex.SubscriptionWillRenew
		billingUnsupported := a.codex.SubscriptionUnsupported
		expiresAt := a.ExpiresAt
		lastRefresh := a.LastRefresh
		penalty := a.Penalty
		breakdown := scoreAccountBreakdownLocked(a, now)
		score := breakdown.Score
		scoreTooltip := scoreTooltipFromBreakdownLocked(a, now, breakdown)
		usage := a.Usage
		totals := a.Totals
		stateSnap := accountStateSnapshotLocked(h.pool.antigravity, a, now)
		a.mu.Unlock()
		workspaceID := ""
		if a.Type == AccountTypeCodex {
			workspaceID = accountID
		}
		workspace := workspaceLabels[workspaceID]

		out = append(out, row{
			CanManage:               canManage,
			Owned:                   owned,
			CanConsumeReset:         canConsumeReset,
			CanVerify:               accountVerifySupported(a.Type),
			ID:                      a.ID,
			PublicID:                hashAccountID(a.ID),
			Type:                    a.Type,
			PlanType:                planType,
			PlanName:                planName,
			PlanSharing:             planSharing,
			Email:                   email,
			AccountID:               accountID,
			IDTokenChatGPTAccountID: idTokID,
			WorkspaceID:             workspaceID,
			WorkspaceName:           workspace.Name,
			WorkspaceColor:          workspace.Color,
			Disabled:                disabled,
			Dead:                    dead,
			NeedsLogin:              needsLogin,
			AuthError:               authError,
			AwaitingLogin:           awaitingLogin,
			ZAIAuth:                 zaiAuth,
			PlanLevel:               planLevel,
			NeedsVerification:       needsVerification,
			HealthBlocked:           healthBlocked,
			VerificationURL:         verificationURL,
			AccountVerificationURL:  accountVerificationURL,
			HealthError:             healthError,
			CyberAccess:             cyberAccess,
			BillingActiveUntil:      billingUntil,
			BillingPeriod:           billingPeriod,
			BillingWillRenew:        billingWillRenew,
			BillingUnsupported:      billingUnsupported,
			Inflight:                atomic.LoadInt64(&a.Inflight),
			ExpiresAt:               expiresAt,
			LastRefresh:             lastRefresh,
			Penalty:                 penalty,
			Score:                   score,
			ScoreTooltip:            scoreTooltip,
			State:                   string(stateSnap.State),
			StateReason:             stateSnap.Reason,
			StateRoutable:           stateSnap.Routable,
			StateTransitions:        stateSnap.Transitions,
			Usage:                   usage,
			Totals:                  totals,
		})
		if !canManage {
			out[len(out)-1].SharedBy = sharedBy
		}
		if !canManage && !operator {
			// Someone using an account shared with them sees its quota and
			// health, not who it belongs to upstream or how it is billed.
			shared := &out[len(out)-1]
			shared.ID = shared.PublicID
			shared.Email, shared.AccountID, shared.IDTokenChatGPTAccountID = "", "", ""
			shared.WorkspaceID, shared.WorkspaceName, shared.WorkspaceColor = "", "", ""
			shared.AuthError, shared.HealthError, shared.ScoreTooltip = "", "", ""
			shared.BillingActiveUntil, shared.BillingPeriod, shared.BillingWillRenew = "", "", nil
			shared.StateTransitions = nil
		}
	}

	// Mark highest-scoring usable account per type as primary
	highestScore := make(map[AccountType]float64)
	highestIdx := make(map[AccountType]int)
	for i, r := range out {
		if !r.Dead && !r.Disabled && !r.HealthBlocked && r.Score > highestScore[r.Type] {
			highestScore[r.Type] = r.Score
			highestIdx[r.Type] = i
		}
	}
	for _, idx := range highestIdx {
		out[idx].IsPrimary = true
	}

	w.Header().Set("Content-Type", "application/json")
	httpwire.RespondJSON(w, out)
}

func (h *proxyHandler) reloadAccounts() error {
	// A usage poll works on account pointers copied from the pool. Serialize reloads
	// with the poller so a completed fetch cannot update an account after it has
	// been replaced, then carry the latest snapshot onto the reloaded account.
	h.usagePollMu.Lock()
	defer h.usagePollMu.Unlock()

	log.Printf("reloading pool from %s", h.cfg.poolDir)
	accs, err := loadPool(h.cfg.poolDir, h.registry, h.cfg.vault)
	if err != nil {
		log.Printf("load pool: %v", err)
		h.pool.replace(nil)
		return err
	}
	accs = append(accs, configuredGenericAccounts(h.registry)...)
	accs = append(accs, configuredFederatedAccounts(h.registry)...)
	h.pool.replace(mergeReloadedAccounts(h.pool.allAccounts(), accs))
	if h.pool.count() == 0 {
		log.Printf("warning: loaded 0 accounts from %s", h.cfg.poolDir)
	}

	// Restore persisted usage totals so hot-reloads don't lose data
	if h.store != nil {
		if persisted, err := h.store.loadAllAccountUsage(); err == nil && len(persisted) > 0 {
			for _, a := range h.pool.allAccounts() {
				if usage, ok := persisted[a.ID]; ok {
					a.mu.Lock()
					a.Totals = usage
					a.mu.Unlock()
				}
			}
		}
	}
	return nil
}

// mergeReloadedAccounts reuses existing account objects for accounts that
// survive a reload, so pointers held by in-flight requests, pollers, and admin
// handlers keep mutating live state instead of silently-discarded orphans.
// File-derived fields are copied onto the existing object; runtime-only state
// (cooldowns, penalties, usage telemetry, in-flight atomics) stays in place.
// Accounts missing from loaded are dropped and unknown accounts pass through.
func mergeReloadedAccounts(current, loaded []*Account) []*Account {
	byKey := make(map[string]*Account, len(current))
	for _, account := range current {
		if account != nil {
			byKey[string(account.Type)+"\x00"+account.ID] = account
		}
	}
	merged := make([]*Account, 0, len(loaded))
	for _, account := range loaded {
		if account == nil {
			continue
		}
		existing := byKey[string(account.Type)+"\x00"+account.ID]
		if existing == nil {
			merged = append(merged, account)
			continue
		}
		copyAccountFileState(existing, account)
		merged = append(merged, existing)
	}
	return merged
}

// copyAccountFileState copies fields whose source of truth is the account
// file onto an existing account. loaded is not yet shared with other
// goroutines when this runs, so only existing needs its mutex held. Every
// field not copied here is runtime state that must survive a reload.
func copyAccountFileState(existing, loaded *Account) {
	existing.mu.Lock()
	defer existing.mu.Unlock()
	keepPAT := existing.zai.projectToken && loaded.zai.projectToken && existing.RefreshToken == loaded.RefreshToken
	pat, patExpiry, patRenewAt := existing.AccessToken, existing.ExpiresAt, existing.zai.renewAt
	defer func() {
		existing.zai = loaded.zai
		if keepPAT {
			existing.AccessToken, existing.ExpiresAt, existing.zai.renewAt = pat, patExpiry, patRenewAt
		}
	}()
	existing.File = loaded.File
	existing.Label = loaded.Label
	existing.AccessToken = loaded.AccessToken
	existing.RefreshToken = loaded.RefreshToken
	existing.IDToken = loaded.IDToken
	existing.grok = loaded.grok
	existing.codex.AccountID = loaded.codex.AccountID
	existing.codex.IDTokenChatGPTAccountID = loaded.codex.IDTokenChatGPTAccountID
	existing.PlanType = loaded.PlanType
	existing.PlanName = loaded.PlanName
	existing.PlanSharing = loaded.PlanSharing
	existing.RateLimitTier = loaded.RateLimitTier
	existing.MonthlyCost = loaded.MonthlyCost
	existing.DailyTokenLimit = loaded.DailyTokenLimit
	existing.ExpiresAt = loaded.ExpiresAt
	existing.LastRefresh = loaded.LastRefresh
	existing.AddedAt = loaded.AddedAt
	existing.Disabled = loaded.Disabled
	existing.Dead = loaded.Dead
	existing.NeedsLogin = loaded.NeedsLogin
	existing.AuthError = loaded.AuthError
	existing.NeedsVerification = loaded.NeedsVerification
	existing.VerificationURL = loaded.VerificationURL
	existing.placeholder = loaded.placeholder
	existing.AllowedSourceIPs = loaded.AllowedSourceIPs
	existing.claude.UUID = loaded.claude.UUID
	existing.codex.CyberAccess = loaded.codex.CyberAccess
	existing.codex.Cookies = loaded.codex.Cookies
	existing.Email = loaded.Email
	existing.google.ProjectID = loaded.google.ProjectID
	existing.Models = loaded.Models
	existing.ModelsFetchedAt = loaded.ModelsFetchedAt
	existing.qwen.TokenPlan = loaded.qwen.TokenPlan
	existing.qwen.Credits = loaded.qwen.Credits
	existing.qwen.CreditsError = loaded.qwen.CreditsError
	if existing.Type == AccountTypeAntigravity {
		existing.HealthError = loaded.HealthError
	}
	if providerRequiresModelDiscovery(existing.Type) {
		existing.HealthError = loaded.HealthError
		existing.Usage = loaded.Usage
		return
	}
	existing.Usage = mergeUsage(loaded.Usage, existing.Usage)
}

// setAccountDisabled changes whether an account may receive traffic and
// persists the state in its provider file.
func (h *proxyHandler) setAccountDisabled(w http.ResponseWriter, accountID string, disabled bool) {
	target := h.pool.account(accountID)
	if target == nil {
		httpwire.RespondJSONError(w, http.StatusNotFound, "account not found")
		return
	}

	target.mu.Lock()
	previous := target.Disabled
	target.Disabled = disabled
	target.mu.Unlock()
	if err := saveAccount(h.pool.antigravity, target); err != nil {
		target.mu.Lock()
		target.Disabled = previous
		target.mu.Unlock()
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "failed to persist account state")
		return
	}

	action := "enabled"
	if disabled {
		action = "disabled"
	}
	log.Printf("%s account %s", action, accountID)
	httpwire.RespondJSON(w, map[string]any{"status": "ok", "account": accountID, "disabled": disabled})
}

// resurrectAccount marks a dead account as alive and resets its penalty.
func (h *proxyHandler) resurrectAccount(w http.ResponseWriter, accountID string) {
	a := h.pool.account(accountID)
	if a == nil {
		httpwire.RespondJSONError(w, http.StatusNotFound, "account not found")
		return
	}
	a.mu.Lock()
	if a.Type == AccountTypeZAI && a.zai.projectToken && a.NeedsLogin && a.RefreshToken == "" {
		a.mu.Unlock()
		httpwire.RespondJSONError(w, http.StatusBadRequest, "Z.ai sign-in expired; relogin the account instead of restoring")
		return
	}
	wasDead := a.Dead
	wasRateLimited := !a.RateLimitUntil.IsZero() && a.RateLimitUntil.After(time.Now())
	a.Dead = false
	a.Penalty = 0
	a.RateLimitUntil = time.Time{}
	a.NeedsLogin = false
	a.AuthError = ""
	a.mu.Unlock()
	log.Printf("resurrected account %s (was_dead=%v, was_rate_limited=%v)", accountID, wasDead, wasRateLimited)
	w.WriteHeader(http.StatusOK)
	httpwire.RespondJSON(w, map[string]any{"status": "ok", "account": accountID, "was_dead": wasDead})
}

// clearAllRateLimits clears rate limits on all accounts.
func (h *proxyHandler) clearAllRateLimits(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	cleared := 0
	for _, a := range h.pool.allAccounts() {
		a.mu.Lock()
		if !a.RateLimitUntil.IsZero() && a.RateLimitUntil.After(now) {
			a.RateLimitUntil = time.Time{}
			cleared++
		}
		a.mu.Unlock()
	}

	log.Printf("cleared rate limits on %d accounts", cleared)
	h.recordAdminAudit(r, "pool.rate_limits_cleared", "", fmt.Sprintf("cleared %d accounts", cleared))
	httpwire.RespondJSON(w, map[string]any{"status": "ok", "cleared": cleared})
}

// purgeAnonymousUsers removes all usage data for users that are not registered pool users.
func (h *proxyHandler) purgeAnonymousUsers(w http.ResponseWriter, r *http.Request) {
	allowed := make(map[string]bool)
	if h.passport != nil {
		allowed = h.passport.usageIdentities()
	}

	deleted, err := h.store.purgeNonPoolUsers(allowed)
	if err != nil {
		log.Printf("purge anonymous users failed: %v", err)
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "purge failed: "+err.Error())
		return
	}

	log.Printf("purged %d anonymous usage entries (kept %d pool users)", deleted, len(allowed))
	h.recordAdminAudit(r, "pool.anonymous_usage_purged", "", fmt.Sprintf("deleted %d entries, kept %d users", deleted, len(allowed)))
	httpwire.RespondJSON(w, map[string]any{"status": "ok", "deleted": deleted, "kept_users": len(allowed)})
}

// forceRefreshAccount forces a token refresh for a specific account, bypassing rate limits.
func (h *proxyHandler) forceRefreshAccount(w http.ResponseWriter, accountID string) {
	target := h.pool.account(accountID)
	if target == nil {
		httpwire.RespondJSONError(w, http.StatusNotFound, "account not found")
		return
	}

	// Clear rate limit first
	target.mu.Lock()
	target.RateLimitUntil = time.Time{}
	target.LastRefresh = time.Time{} // Clear last refresh to bypass the per-account refresh interval
	hasRefreshToken := target.RefreshToken != ""
	target.mu.Unlock()

	if !hasRefreshToken {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "account has no refresh token")
		return
	}

	// Force refresh through the single-flight path: a concurrent poller or
	// on-demand refresh for the same account must never send the same refresh
	// token twice — OpenAI answers refresh-token reuse by ending the session.
	err := h.refresher().refresh(context.Background(), target)
	if err != nil {
		log.Printf("force refresh %s failed: %v", accountID, err)
		if isPermanentRefreshTokenError(err) {
			if retireAfterRefreshFail(target, err, time.Now()) {
				persistDeadAccount(h.pool.antigravity, target, "refresh token revoked/invalid")
			} else {
				markAccountNeedsLogin(h.pool.antigravity, target, err.Error())
			}
		}
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "refresh failed: "+err.Error())
		return
	}

	log.Printf("force refresh %s succeeded", accountID)
	httpwire.RespondJSON(w, map[string]any{"status": "ok", "account": accountID})
}

// serveTokenCapacity returns token tracking and capacity analysis data.
func (h *proxyHandler) serveTokenCapacity(w http.ResponseWriter) {
	// Collect in-memory account totals
	type accountTokens struct {
		ID               string    `json:"id"`
		PlanType         string    `json:"plan_type"`
		InputTokens      int64     `json:"input_tokens"`
		CachedTokens     int64     `json:"cached_tokens"`
		OutputTokens     int64     `json:"output_tokens"`
		ReasoningTokens  int64     `json:"reasoning_tokens"`
		BillableTokens   int64     `json:"billable_tokens"`
		RequestCount     int64     `json:"request_count"`
		LastPrimaryPct   float64   `json:"last_primary_pct"`
		LastSecondaryPct float64   `json:"last_secondary_pct"`
		LastUpdated      time.Time `json:"last_updated,omitempty"`
	}

	var accounts []accountTokens
	for _, a := range h.pool.allAccounts() {
		a.mu.Lock()
		if a.Totals.RequestCount > 0 {
			accounts = append(accounts, accountTokens{
				ID:               a.ID,
				PlanType:         a.PlanType,
				InputTokens:      a.Totals.TotalInputTokens,
				CachedTokens:     a.Totals.TotalCachedTokens,
				OutputTokens:     a.Totals.TotalOutputTokens,
				ReasoningTokens:  a.Totals.TotalReasoningTokens,
				BillableTokens:   a.Totals.TotalBillableTokens,
				RequestCount:     a.Totals.RequestCount,
				LastPrimaryPct:   a.Totals.LastPrimaryPct,
				LastSecondaryPct: a.Totals.LastSecondaryPct,
				LastUpdated:      a.Totals.LastUpdated,
			})
		}
		a.mu.Unlock()
	}

	// Get persisted capacity data from store
	var planCapacity map[string]TokenCapacity
	var recentSamples []CapacitySample
	var persistedUsage map[string]AccountUsage
	var capacityEstimates map[string]CapacityEstimate

	if h.store != nil {
		var err error
		planCapacity, err = h.store.loadAllPlanCapacity()
		if err != nil {
			log.Printf("failed to load plan capacity: %v", err)
		}
		recentSamples, err = h.store.getRecentSamples(50)
		if err != nil {
			log.Printf("failed to load recent samples: %v", err)
		}
		persistedUsage, err = h.store.loadAllAccountUsage()
		if err != nil {
			log.Printf("failed to load account usage: %v", err)
		}
		capacityEstimates, err = h.store.EstimateCapacity()
		if err != nil {
			log.Printf("failed to estimate capacity: %v", err)
		}
	}

	resp := map[string]any{
		"accounts":           accounts,
		"plan_capacity":      planCapacity,
		"capacity_estimates": capacityEstimates,
		"recent_samples":     recentSamples,
		"persisted":          persistedUsage,
		"timestamp":          time.Now(),
		"model_info": map[string]any{
			"description": "Capacity estimation model",
			"formula":     "effective_tokens = input + (cached * 0.1) + (output * output_mult) + (reasoning * reasoning_mult)",
			"defaults": map[string]float64{
				"cached_multiplier":    0.1,
				"output_multiplier":    4.0,
				"reasoning_multiplier": 4.0,
			},
			"notes": "Multipliers are refined as more data is collected. Estimates improve with sample_count > 20.",
		},
	}
	w.Header().Set("Content-Type", "application/json")
	httpwire.RespondJSON(w, resp)
}

func (h *proxyHandler) serveFakeOAuthToken(w http.ResponseWriter, r *http.Request) {
	// Check if this is a pool credential refresh request.
	if r.Method == http.MethodPost && h.passport != nil {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusRequestEntityTooLarge, "token request too large")
			return
		}
		var req struct {
			RefreshToken string `json:"refresh_token"`
		}
		if json.Unmarshal(body, &req) == nil && strings.HasPrefix(req.RefreshToken, "poolrt_") {
			h.handlePoolUserRefresh(w, req.RefreshToken)
			return
		}
	}

	// Return a syntactically-valid JWT-ish id_token (Codex parses it), but it is not
	// used for upstream calls because we always overwrite Authorization headers.
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	exp := time.Now().Add(1 * time.Hour).Unix()
	payload := fmt.Sprintf(`{"exp":%d,"sub":"pooled","https://api.openai.com/auth":{"chatgpt_plan_type":"pro","chatgpt_account_id":"pooled"}}`, exp)
	body := base64.RawURLEncoding.EncodeToString([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString([]byte("sig"))
	jwt := header + "." + body + "." + sig

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"access_token":"pooled","refresh_token":"pooled","id_token":"%s","token_type":"Bearer","expires_in":3600}`, jwt)
}

func (h *proxyHandler) handlePoolUserRefresh(w http.ResponseWriter, refreshToken string) {
	secret := h.passportConfig.jwtSecret
	if secret == "" {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "JWT secret not configured")
		return
	}
	var identity string
	var issuedAt time.Time
	var signed, ok bool
	for _, candidate := range h.passportConfig.verifySecrets(time.Now()) {
		if identity, issuedAt, signed, ok = pooltoken.ParseRefreshToken(candidate, refreshToken); ok {
			break
		}
	}
	if !ok {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid refresh token")
		return
	}

	var user *PoolUser
	if h.passport != nil {
		if signed {
			_, _, ok = h.passport.authorizeIssuedCredential(identity, issuedAt)
		}
		if ok {
			pr, client, active := h.passport.credentialState(identity)
			if active {
				nextIssuedAt := time.Now().UTC()
				if pr.CredentialsValidAfter.After(nextIssuedAt) {
					nextIssuedAt = pr.CredentialsValidAfter
				}
				if client.ValidAfter.After(nextIssuedAt) {
					nextIssuedAt = client.ValidAfter
				}
				user = &PoolUser{ID: identity, Email: pr.Email, PlanType: pr.PlanType, CreatedAt: client.CreatedAt, credentialIssuedAt: nextIssuedAt}
			}
		}
	}
	if user == nil {
		httpwire.RespondJSONError(w, http.StatusForbidden, "refresh token revoked, expired, or unknown")
		return
	}

	auth, err := generateCodexAuth(secret, user)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"access_token":  auth.Tokens.AccessToken,
		"refresh_token": auth.Tokens.RefreshToken,
		"id_token":      auth.Tokens.IDToken,
		"token_type":    "Bearer",
		"expires_in":    31536000,
	})
}

func isUsageRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	// Codex CLI uses /api/codex/usage; legacy clients use /backend-api/wham/usage.
	// Child resources under the legacy path must continue to the upstream API.
	path := strings.TrimSuffix(r.URL.Path, "/")
	return path == "/backend-api/wham/usage" || path == "/api/codex/usage"
}

// isClaudeProfileRequest checks if this is a Claude CLI profile request
func isClaudeProfileRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	return r.URL.Path == "/api/claude_cli_profile" ||
		r.URL.Path == "/api/oauth/profile" ||
		r.URL.Path == "/api/oauth/claude_cli/client_data"
}

// isClaudeUsageRequest checks if this is a Claude usage request
func isClaudeUsageRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	return r.URL.Path == "/api/oauth/usage"
}

// CLI compatibility responses contain only stable protocol fields. Pool
// capacity and account usage are available through operator telemetry.
func (h *proxyHandler) serveClientCodexUsage(w http.ResponseWriter) {
	httpwire.RespondJSON(w, map[string]any{
		"plan_type":                "pool",
		"rate_limit_reset_credits": map[string]any{"available_count": 0},
		"rate_limit": map[string]any{
			"allowed": true, "limit_reached": false,
			"primary_window": nil, "secondary_window": nil,
		},
	})
}

func (h *proxyHandler) serveClientClaudeProfile(w http.ResponseWriter) {
	httpwire.RespondJSON(w, map[string]any{
		"email": "pool@codex-pool.local", "email_verified": true,
		"name": "Codex Pool", "subscription_type": "max", "plan_type": "max", "is_pooled": true,
	})
}

func (h *proxyHandler) serveClientClaudeUsage(w http.ResponseWriter) {
	httpwire.RespondJSON(w, map[string]any{
		"five_hour":   map[string]any{"utilization": 0, "resets_at": nil},
		"seven_day":   map[string]any{"utilization": 0, "resets_at": nil},
		"extra_usage": map[string]any{"is_enabled": false},
		"is_pooled":   true,
	})
}

// handleClaudeProfile returns pool info for Claude CLI profile requests
func (h *proxyHandler) handleClaudeProfile(w http.ResponseWriter, r *http.Request) {
	stats := h.pool.getPoolStats()

	// Return a profile that indicates this is a pooled account
	resp := map[string]any{
		"email":             "pool@codex-pool.local",
		"email_verified":    true,
		"name":              "Codex Pool",
		"subscription_type": "max",
		"plan_type":         "max",
		"is_pooled":         true,
		"pool_stats": map[string]any{
			"total_accounts":   stats.TotalCount,
			"healthy_accounts": stats.HealthyCount,
			"claude_accounts":  stats.ClaudeCount,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	httpwire.RespondJSON(w, resp)
}

// handleClaudeUsage returns blended usage from all Claude accounts
func (h *proxyHandler) handleClaudeUsage(w http.ResponseWriter, r *http.Request) {
	h.usagePoller().poll()

	// Use time-weighted usage for accurate pool utilization
	snap := h.pool.timeWeightedUsageByType(AccountTypeClaude)
	stats := h.pool.getPoolStats()

	// Format response like Claude's /api/oauth/usage endpoint
	now := time.Now()
	fiveHourReset := now.Add(5 * time.Hour)
	sevenDayReset := now.Add(7 * 24 * time.Hour)

	// Use earliest reset (soonest capacity refill)
	if !snap.PrimaryResetAt.IsZero() {
		fiveHourReset = snap.PrimaryResetAt
	}
	if !snap.SecondaryResetAt.IsZero() {
		sevenDayReset = snap.SecondaryResetAt
	}

	resp := map[string]any{
		"five_hour": map[string]any{
			"utilization": snap.PrimaryUsedPercent * 100,
			"resets_at":   fiveHourReset.Format(time.RFC3339),
		},
		"seven_day": map[string]any{
			"utilization": snap.SecondaryUsedPercent * 100,
			"resets_at":   sevenDayReset.Format(time.RFC3339),
		},
		"extra_usage": map[string]any{
			"is_enabled": false,
		},
		// Pool-specific info
		"is_pooled": true,
		"pool": map[string]any{
			"total_accounts":   stats.TotalCount,
			"healthy_accounts": stats.HealthyCount,
			"claude_accounts":  stats.ClaudeCount,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	httpwire.RespondJSON(w, resp)
}

func codexUsageWindowResponse(window *codexUsageWindow, now time.Time) any {
	if window == nil {
		return nil
	}
	resetAfter := int64(0)
	resetAt := int64(0)
	if !window.ResetAt.IsZero() {
		resetAt = window.ResetAt.Unix()
		resetAfter = int64(window.ResetAt.Sub(now).Seconds())
		if resetAfter < 0 {
			resetAfter = 0
		}
	}
	return map[string]any{
		"used_percent":         window.UsedPercent * 100,
		"limit_window_seconds": window.WindowMinutes * 60,
		"reset_after_seconds":  resetAfter,
		"reset_at":             resetAt,
	}
}

func (h *proxyHandler) handleAggregatedUsage(w http.ResponseWriter, reqID string) {
	now := time.Now()
	codexSnap := h.pool.timeWeightedUsageByType(AccountTypeCodex)
	codexSlots := codexUsageSlotsFromSnapshot(codexSnap)
	poolStats := h.pool.getPoolStats()
	codexHealthy := 0
	codexWeeklyUsed := 0.0
	if poolStats.Providers != nil && poolStats.Providers.Codex != nil {
		codexHealthy = poolStats.Providers.Codex.HealthyCount
		codexWeeklyUsed = poolStats.Providers.Codex.Weekly.AvgUsedPct / 100.0
	}

	resp := map[string]any{
		"plan_type": "pool", // Indicate this is a pool, not a single account
		"rate_limit_reset_credits": map[string]any{
			"available_count": 0,
		},
		"rate_limit": map[string]any{
			"allowed":          codexHealthy > 0,
			"limit_reached":    codexWeeklyUsed > 0.9,
			"primary_window":   codexUsageWindowResponse(codexSlots.Primary, now),
			"secondary_window": codexUsageWindowResponse(codexSlots.Secondary, now),
		},
		// Pool-specific stats
		"pool": map[string]any{
			"total_accounts":    poolStats.TotalCount,
			"healthy_accounts":  poolStats.HealthyCount,
			"dead_accounts":     poolStats.DeadCount,
			"codex_accounts":    poolStats.CodexCount,
			"gemini_accounts":   poolStats.GeminiCount,
			"claude_accounts":   poolStats.ClaudeCount,
			"zai_accounts":      poolStats.ZAICount,
			"avg_primary_pct":   int(poolStats.AvgPrimaryUsed * 100),
			"avg_secondary_pct": int(poolStats.AvgSecondaryUsed * 100),
			"min_secondary_pct": int(poolStats.MinSecondaryUsed * 100),
			"max_secondary_pct": int(poolStats.MaxSecondaryUsed * 100),
			"accounts":          poolStats.Accounts,
			"providers":         poolStats.Providers,
		},
	}
	if h.cfg.debug.Load() {
		log.Printf("[%s] aggregate usage served locally", reqID)
	}
	w.Header().Set("Content-Type", "application/json")
	httpwire.RespondJSON(w, resp)
}
