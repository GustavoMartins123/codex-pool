package main

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"

	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/errclass"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/logredact"
)

// retryAfterAuthFailure handles a 401 or 403 from the attempt's account. A
// revoked Responses token disables the account. An account with a refresh
// token is refreshed and, when that works, the request is built and sent once
// more on the same account. It returns the request and response the attempt
// continues with and whether the credentials could not be recovered; an error
// ends the attempt.
func (a *accountAttempt) retryAfterAuthFailure(outReq *http.Request, resp *http.Response) (*http.Request, *http.Response, bool, error) {
	h, ctx, in, provider, acc := a.h, a.ctx, a.in, a.provider, a.acc
	reqID, translateDir, userID, originID := a.reqID, a.translateDir, a.userID, a.originID
	rawIncomingBody, claudeToolNameMapper := a.rawIncomingBody, a.claudeToolNameMapper
	buildReq := a.buildUpstreamRequest
	refreshFailed := false
	if provider.WireFormat() == WireResponses && upstreamTokenRevoked(resp) {
		h.pool.disableAccountPermanently(acc, reqID, "upstream token revoked")
		refreshFailed = true
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(errBody))
	// Log the error response body for debugging
	if h.cfg.debug.Load() {
		decompressed := httpwire.BodyForInspection(nil, errBody)
		logger.WarnContext(ctx, "upstream auth error", "status", resp.StatusCode, "body", logredact.SafeText(decompressed))
	}
	acc.mu.Lock()
	hasRefresh := acc.RefreshToken != ""
	acc.mu.Unlock()
	if hasRefresh {
		if err := h.refresher().refreshAfterAuthFailure(ctx, acc); err == nil {
			outReq, err = buildReq()
			if err != nil {
				if provider.Type() == AccountTypeClaude && h.cfg.claudeTraceEnabled() {
					h.writeClaudeTrace(reqID, "pool", userID, originID, acc, in, rawIncomingBody, nil, a.body, nil, translateDir, nil, err.Error())
				}
				return nil, nil, false, err
			}
			if h.cfg.debug.Load() {
				acc.mu.Lock()
				logger.InfoContext(ctx, "retry after refresh", "method", outReq.Method, "url", outReq.URL.String(), "account", acc.ID, "account_id", acc.codex.AccountID)
				acc.mu.Unlock()
			}
			resp, err = h.policyRoundTripWithTransport(outReq, provider.Type(), policyAdmissionFromRequest(in), h.transportForAccount(acc))
			captureCodexResponseState(h.pool.antigravity, acc, resp, reqID)
			if resp != nil && len(claudeToolNameMapper) > 0 {
				resp.Header.Del("Content-Length")
				resp.Body = claudecode.NewToolNameReadCloser(resp.Body, claudeToolNameMapper)
			}
			if err != nil {
				if provider.Type() == AccountTypeClaude && h.cfg.claudeTraceEnabled() {
					h.writeClaudeTrace(reqID, "pool", userID, originID, acc, in, rawIncomingBody, outReq, a.body, resp, translateDir, nil, err.Error())
				}
				acc.mu.Lock()
				acc.Penalty += 0.2
				acc.mu.Unlock()
				return nil, nil, false, err
			}
			// Log response after retry
			if h.cfg.debug.Load() && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
				retryErrBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
				_ = resp.Body.Close()
				decompressed := httpwire.BodyForInspection(nil, retryErrBody)
				logger.WarnContext(ctx, "retry after refresh still rejected", "status", resp.StatusCode, "body", logredact.SafeText(decompressed))
				// Recreate body for downstream processing
				resp.Body = io.NopCloser(bytes.NewReader(retryErrBody))
			}
			// Refresh succeeded - if we still get 401/403 after refresh,
			// the account is truly dead (fresh token still rejected)
		} else {
			errStr := err.Error()
			if errclass.IsRateLimit(err) {
				acc.applyRateLimit(nil, h.cfg.debug.Load())
			} else if isPermanentRefreshTokenError(err) {
				if retireAfterRefreshFail(acc, err, time.Now()) {
					persistDeadAccount(h.pool.antigravity, acc, "refresh token revoked/invalid")
				} else {
					markAccountNeedsLogin(h.pool.antigravity, acc, errStr)
				}
				refreshFailed = true
			} else if !strings.Contains(errStr, "rate limited") {
				// Other non-rate-limited failures also count as refresh failed
				refreshFailed = true
			}
			if h.cfg.debug.Load() {
				logger.WarnContext(ctx, "refresh failed", "account", acc.ID, "error", err, "refresh_failed", refreshFailed)
			}
		}
	} else {
		// No refresh token available - can't recover from 401/403
		refreshFailed = true
	}
	return outReq, resp, refreshFailed, nil
}
