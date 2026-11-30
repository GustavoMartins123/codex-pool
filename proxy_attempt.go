package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/codexrequest"
	"codex-pool-proxy/internal/errclass"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/logredact"
	"codex-pool-proxy/internal/wire"
)

func (h *proxyHandler) tryOnce(ctx context.Context, in *http.Request, bodyBytes []byte, targetBase *url.URL, provider ProviderDriver, acc *Account, reqID string, translateDir wire.TranslateDirection, requestedModel, userID, originID, conversationID string) (*http.Response, *bytes.Buffer, bool, error) {
	if err := h.checkLivePolicy(userID, requestedModel, provider.Type()); err != nil {
		return nil, nil, false, err
	}
	state, _ := in.Context().Value(grantRequestContextKey{}).(*grantRequestState)
	ownedState := state == nil
	if ownedState {
		state = newGrantRequestState()
		in = in.WithContext(context.WithValue(in.Context(), grantRequestContextKey{}, state))
	}
	prepared, release, err := h.acquireGovernedAccount(in, userID, conversationPinKey(userID, conversationID), acc, requestedModel)
	if err != nil {
		if ownedState {
			state.Release()
		}
		return nil, nil, false, err
	}
	in = prepared
	ctx = context.WithValue(ctx, grantAdmissionContextKey{}, in.Context().Value(grantAdmissionContextKey{}))
	if ownedState {
		original := release
		release = func() {
			if original != nil {
				original()
			}
			state.Release()
		}
	}
	resp, sample, refreshed, err := h.tryOnceWithAccountSlot(ctx, in, bodyBytes, targetBase, provider, acc, reqID, translateDir, requestedModel, userID, originID, conversationID)
	if resp != nil && resp.Body != nil {
		resp.Body = &accountLeaseBody{ReadCloser: resp.Body, release: release}
	} else {
		release()
	}
	return resp, sample, refreshed, err
}

func (h *proxyHandler) tryOnceWithAccountSlot(
	ctx context.Context,
	in *http.Request,
	bodyBytes []byte,
	targetBase *url.URL,
	provider ProviderDriver,
	acc *Account,
	reqID string,
	translateDir wire.TranslateDirection,
	requestedModel string,
	userID string,
	originID string,
	conversationID string,
) (*http.Response, *bytes.Buffer, bool, error) {
	if acc == nil {
		return nil, nil, false, errors.New("nil account")
	}
	refreshFailed := false // Track if refresh was attempted but failed
	var rawIncomingBody []byte
	if provider.Type() == AccountTypeClaude && h.cfg.claudeTraceEnabled() {
		rawIncomingBody = append([]byte(nil), bodyBytes...)
	}
	preparation := requestPreparationFor(provider)
	if rewrite := preparation.prepareAttemptBody; rewrite != nil {
		bodyBytes = rewrite(bodyBytes, requestedModel)
	}

	if !h.cfg.disableRefresh && accountNeedsRefresh(acc) {
		if err := h.refresher().refresh(ctx, acc); err != nil {
			if errclass.IsRateLimit(err) {
				acc.applyRateLimit(nil, h.cfg.debug.Load())
			}
			if h.cfg.debug.Load() {
				log.Printf("[%s] refresh %s failed: %v (continuing with existing token)", reqID, acc.ID, err)
			}
		}
	}

	outURL := upstreamAttemptURL(in, targetBase, provider, acc)

	var claudeToolNameMapper map[string]string
	contextBody := bodyBytes
	contextObject, _ := in.Context().Value(contextFrameKey{}).(map[string]any)

	attempt := &accountAttempt{
		h:              h,
		ctx:            ctx,
		in:             in,
		targetBase:     targetBase,
		outURL:         outURL,
		provider:       provider,
		acc:            acc,
		reqID:          reqID,
		translateDir:   translateDir,
		requestedModel: requestedModel,
		userID:         userID,
		conversationID: conversationID,
		preparation:    preparation,
		contextBody:    contextBody,
		contextObject:  contextObject,
		body:           bodyBytes,
	}
	buildReq := attempt.buildUpstreamRequest

	outReq, err := buildReq()
	if err != nil {
		if provider.Type() == AccountTypeClaude && h.cfg.claudeTraceEnabled() {
			h.writeClaudeTrace(reqID, "pool", userID, originID, acc, in, rawIncomingBody, nil, attempt.body, nil, translateDir, nil, err.Error())
		}
		return nil, nil, false, err
	}

	if h.cfg.debug.Load() {
		acc.mu.Lock()
		log.Printf("[%s] -> %s %s (account=%s account_id=%s)", reqID, outReq.Method, outReq.URL.String(), acc.ID, acc.codex.AccountID)
		acc.mu.Unlock()
	}

	resp, err := h.policyRoundTrip(outReq, provider.Type(), policyAdmissionFromRequest(in))
	captureCodexResponseState(h.pool.antigravity, acc, resp, reqID)
	if resp != nil && len(claudeToolNameMapper) > 0 {
		resp.Header.Del("Content-Length")
		resp.Body = claudecode.NewToolNameReadCloser(resp.Body, claudeToolNameMapper)
	}
	if err != nil {
		if provider.Type() == AccountTypeClaude && h.cfg.claudeTraceEnabled() {
			h.writeClaudeTrace(reqID, "pool", userID, originID, acc, in, rawIncomingBody, outReq, attempt.body, resp, translateDir, nil, err.Error())
		}
		acc.mu.Lock()
		acc.Penalty += 0.2
		acc.mu.Unlock()
		return nil, nil, false, err
	}

	// If we got a 401/403, try to refresh and retry on the *same* account once.
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && !h.cfg.disableRefresh {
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
			log.Printf("[%s] got %d from upstream, body: %s", reqID, resp.StatusCode, logredact.SafeText(decompressed))
		}
		acc.mu.Lock()
		hasRefresh := acc.RefreshToken != ""
		acc.mu.Unlock()
		if hasRefresh {
			if err := h.refresher().refreshAfterAuthFailure(ctx, acc); err == nil {
				outReq, err = buildReq()
				if err != nil {
					if provider.Type() == AccountTypeClaude && h.cfg.claudeTraceEnabled() {
						h.writeClaudeTrace(reqID, "pool", userID, originID, acc, in, rawIncomingBody, nil, attempt.body, nil, translateDir, nil, err.Error())
					}
					return nil, nil, false, err
				}
				if h.cfg.debug.Load() {
					acc.mu.Lock()
					log.Printf("[%s] retry after refresh -> %s %s (account=%s account_id=%s)", reqID, outReq.Method, outReq.URL.String(), acc.ID, acc.codex.AccountID)
					acc.mu.Unlock()
				}
				resp, err = h.policyRoundTrip(outReq, provider.Type(), policyAdmissionFromRequest(in))
				captureCodexResponseState(h.pool.antigravity, acc, resp, reqID)
				if resp != nil && len(claudeToolNameMapper) > 0 {
					resp.Header.Del("Content-Length")
					resp.Body = claudecode.NewToolNameReadCloser(resp.Body, claudeToolNameMapper)
				}
				if err != nil {
					if provider.Type() == AccountTypeClaude && h.cfg.claudeTraceEnabled() {
						h.writeClaudeTrace(reqID, "pool", userID, originID, acc, in, rawIncomingBody, outReq, attempt.body, resp, translateDir, nil, err.Error())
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
					log.Printf("[%s] after refresh retry got %d, body: %s", reqID, resp.StatusCode, logredact.SafeText(decompressed))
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
					log.Printf("[%s] refresh failed for %s: %v (refreshFailed=%v)", reqID, acc.ID, err, refreshFailed)
				}
			}
		} else {
			// No refresh token available - can't recover from 401/403
			refreshFailed = true
		}
	}

	if provider.WireFormat() == WireResponses && codexrequest.IsCallCreatePath(in.URL.Path) && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if callID := codexrequest.CallIDFromLocation(resp.Header.Get("Location")); callID != "" {
			h.pool.pin(codexrequest.CallPinKey(callID), acc.ID)
			// OpenAI currently returns 201 with text/plain even though the body is
			// an SDP answer. Normalize the public contract for Codex clients that
			// require the documented signaling shape.
			resp.StatusCode = http.StatusOK
			resp.Status = "200 OK"
			resp.Header.Set("Content-Type", "application/sdp")
			if h.cfg.debug.Load() {
				log.Printf("[%s] pinned realtime call %s to account %s", reqID, callID, acc.ID)
			}
		}
	}

	// Tee only the bounded sample required for history, tracing or translation.
	// The tee forwards each chunk immediately; history parsing happens after EOF.
	sampleLimit := int64(16 * 1024)
	if conversationID != "" {
		sampleLimit = 256 * 1024
	}
	if h.cfg.logBodies && h.cfg.bodyLogLimit > 0 {
		sampleLimit = h.cfg.bodyLogLimit
	}
	sampleLimit = h.claudeTraceSampleLimit(sampleLimit)
	var buf *bytes.Buffer
	if provider.Type() == AccountTypeClaude && h.cfg.claudeTraceEnabled() {
		buf = &bytes.Buffer{}
		h.attachClaudeTrace(reqID, "pool", userID, originID, acc, in, rawIncomingBody, outReq, attempt.body, resp, translateDir, buf, sampleLimit)
	} else if shouldSampleResponseBodyForRequest(provider, acc, in.URL.Path, resp, translateDir, conversationID, h.cfg.logBodies) {
		buf = &bytes.Buffer{}
		resp.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.TeeReader(resp.Body, &httpwire.LimitedWriter{W: buf, N: sampleLimit}),
			Closer: resp.Body,
		}
	}
	return resp, buf, refreshFailed, nil
}
