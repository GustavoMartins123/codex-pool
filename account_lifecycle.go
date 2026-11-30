package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

func upstreamTokenRevoked(resp *http.Response) bool {
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		return false
	}
	for _, key := range []string{"X-Openai-Ide-Error-Code", "X-Openai-Ide-Root-Error-Code"} {
		if strings.EqualFold(strings.TrimSpace(resp.Header.Get(key)), "token_revoked") {
			return true
		}
	}
	return false
}

// upstreamBodyTokenRevoked reports whether a 401 body carries the
// token_revoked error code. The WHAM usage endpoint reports a revoked session
// only in the JSON body, without the IDE error-code headers.
func upstreamBodyTokenRevoked(body []byte) bool {
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(payload.Error.Code), "token_revoked")
}

func codexAccessLive(a *Account, now time.Time) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	access := a.AccessToken
	a.mu.Unlock()
	if access == "" {
		return false
	}
	exp := parseCodexClaims(access).ExpiresAt
	return exp.IsZero() || exp.After(now)
}

// codexAccessFarFromExpiry reports whether the Codex access token is valid for
// well beyond now. A 401 alongside a still-fresh access JWT is not permission
// to spend the refresh token: OpenAI treats refresh reuse as "session ended",
// so burning it can log out sibling sessions that share the credential.
func codexAccessFarFromExpiry(a *Account, now time.Time) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Type != AccountTypeCodex || a.ExpiresAt.IsZero() {
		return false
	}
	return a.ExpiresAt.After(now.Add(codexRefreshHeadroom))
}

func retireAfterRefreshFail(a *Account, err error, now time.Time) bool {
	if !isPermanentRefreshTokenError(err) {
		return false
	}
	if a != nil && a.Type == AccountTypeCodex && codexAccessLive(a, now) {
		return false
	}
	return true
}

// maxAuthErrorLength bounds the persisted credential rejection reason so a
// verbose upstream error body cannot bloat every account file.
const maxAuthErrorLength = 200

// markAccountNeedsLogin records a permanent refresh-token rejection (session
// ended, token reused or invalidated) on an account whose access token is
// still usable. The account keeps serving traffic, but the operator must
// relogin before the access token expires or the account goes dead silently.
func markAccountNeedsLogin(rt *antigravityRuntime, a *Account, reason string) {
	if a == nil {
		return
	}
	if len(reason) > maxAuthErrorLength {
		reason = reason[:maxAuthErrorLength]
	}

	a.mu.Lock()
	if a.NeedsLogin && a.AuthError == reason {
		a.mu.Unlock()
		return
	}
	a.NeedsLogin = true
	a.AuthError = reason
	accountID := a.ID
	a.mu.Unlock()

	logger.Info("account needs relogin", "account", accountID, "reason", reason)
	if err := saveAccount(rt, a); err != nil {
		logger.Warn("failed to save needs-login state", "account", accountID, "error", err)
	}
}

// clearAccountNeedsLogin drops the needs-login marker after the credentials
// recovered (successful refresh or operator relogin). Callers persist the
// account themselves; this only updates in-memory state.
func clearAccountNeedsLogin(a *Account) {
	if a == nil {
		return
	}
	a.mu.Lock()
	changed := a.NeedsLogin || a.AuthError != ""
	if changed {
		a.NeedsLogin = false
		a.AuthError = ""
	}
	a.mu.Unlock()
}

// persistDeadAccount retires an account once. Repeating the write is what made
// the pool watcher hot-reload every minute after a refresh token was revoked.
func persistDeadAccount(rt *antigravityRuntime, a *Account, reason string) {
	if a == nil {
		return
	}

	a.mu.Lock()
	alreadyDead := a.Dead
	a.Dead = true
	if !alreadyDead {
		a.Penalty += 100.0
	}
	accountID := a.ID
	a.mu.Unlock()

	if alreadyDead {
		return
	}

	logger.Info("marking account as dead", "account", accountID, "reason", reason)
	if err := saveAccount(rt, a); err != nil {
		logger.Warn("failed to save dead account", "account", accountID, "error", err)
	}
}

func accountUsesStaticAPIKey(accountType AccountType, registry *ProviderRegistry) bool {
	if registry.isGenericType(accountType) {
		return true
	}
	switch accountType {
	case AccountTypeKimi, AccountTypeMinimax, AccountTypeZAI, AccountTypeXiaomi, AccountTypeAdverserial, AccountTypeOpencodeGo, AccountTypeQwen, AccountTypeAIStudio:
		return true
	default:
		return false
	}
}

// applyProxyAuthFailure updates account state for 401/403 responses that came
// from proxied user requests. Codex requests can fail for request-scoped
// reasons, so they only get a small retry penalty here instead of being treated
// like a bad account.
func applyProxyAuthFailure(a *Account, refreshFailed bool, registry *ProviderRegistry) (markedDead bool, penaltyNow float64) {
	if a == nil {
		return false, 0
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if a.Type == AccountTypeCodex || accountUsesStaticAPIKey(a.Type, registry) {
		// A proxied 401/403 is not a credential oracle for static-key providers:
		// model access and request shape can be rejected with the same status. Only
		// a provider-specific validation request may retire one of these accounts.
		a.Penalty += 0.2
		return false, a.Penalty
	}
	if refreshFailed {
		a.Dead = true
		a.Penalty += 1.0
		return true, a.Penalty
	}

	a.Penalty += 10.0
	return false, a.Penalty
}

// restoreValidatedAccount clears stale retirement state after a provider-specific
// credential check succeeds. The validation request is the authority for static
// API keys; a historical proxied 401 is not.
func restoreValidatedAccount(rt *antigravityRuntime, a *Account, validation string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	wasDead := a.Dead
	if wasDead {
		a.Dead = false
		a.Penalty = 0
	}
	accountID := a.ID
	a.mu.Unlock()
	if !wasDead {
		return
	}
	logger.Info("restored account after successful validation", "account", accountID, "validation", validation)
	// Config-defined providers have no credential file; their state is rebuilt
	// from config on every start.
	if strings.TrimSpace(a.File) == "" {
		return
	}
	if err := saveAccount(rt, a); err != nil {
		logger.Warn("failed to persist restored account", "account", accountID, "error", err)
	}
}

// disableAccountPermanently marks an account as permanently unavailable for
// routing and persists that state to disk.
func (p *poolState) disableAccountPermanently(a *Account, reqID string, reason string) {
	if a == nil {
		return
	}

	a.mu.Lock()
	wasDisabled := a.Disabled
	// The usage poller keeps probing a retired account, so repeat calls must
	// neither stack the penalty nor rewrite the file the watcher reloads.
	alreadyRetired := a.Disabled && a.Dead && a.NeedsLogin
	a.Disabled = true
	a.Dead = true
	if !alreadyRetired {
		a.Penalty += 100.0
	}
	// Keep the rejection reason so operator surfaces can explain that only a
	// relogin recovers this account.
	if !a.NeedsLogin {
		a.NeedsLogin = true
		a.AuthError = reason
	}
	accountID := a.ID
	a.mu.Unlock()

	attrs := []any{"account", accountID}
	if reqID != "" {
		attrs = append(attrs, "request_id", reqID)
	}
	if alreadyRetired {
		return
	}
	if wasDisabled {
		logger.Info("account already disabled", append(attrs, "reason", reason)...)
	} else {
		logger.Info("disabling account permanently", append(attrs, "reason", reason)...)
	}

	if err := saveAccount(p.antigravity, a); err != nil {
		logger.Warn("failed to persist disabled account", append(attrs, "error", err)...)
	}
}
