package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"codex-pool-proxy/internal/codexrequest"
	"codex-pool-proxy/internal/dispatch"
	"codex-pool-proxy/internal/errclass"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/logredact"
	"codex-pool-proxy/internal/routing"
	"codex-pool-proxy/internal/wire"
)

type proxyHTTPDispatch struct {
	body                       []byte
	baseURL                    *url.URL
	sourceFormat, targetFormat wire.RequestFormat
	routingProfile             string
	imageGeneration            bool
	internalShadow             bool
	shadowAccounts             []string
	experiment                 *experimentAssignment
	autoDecision               *AutoDecision
	response                   proxyHTTPResponse
}

func (h *proxyHandler) dispatchProxyHTTP(
	ctx context.Context, cancel context.CancelFunc, w http.ResponseWriter, r *http.Request,
	inputs proxyHTTPDispatch,
) {
	response := inputs.response
	accountType := response.accountType
	reqID, userID, originIP := response.requestID, response.userID, response.originIP
	conversationID, requestedModel := response.conversationID, response.model
	imageGenerationRequest := inputs.imageGeneration

	attempts := dispatch.AttemptBudget(h.cfg.maxAttempts, h.pool.countByType(accountType), h.pool.count())

	// hardExclude holds restrictions that must survive every retry/fallback
	// reset below (traffic-experiment account allowlist; policy and ownership
	// restrictions will live here too). exclude is per-attempt state only.
	hardExclude := map[string]bool{}
	if inputs.internalShadow {
		h.markShadowAccountExclusions(hardExclude, inputs.shadowAccounts)
	}
	requiredPlan := requiredPlanForRequest(accountType, r, requestedModel)

	imageFanoutChild := h.isValidImageFanout(r)
	imageFanoutIndex, _ := strconv.Atoi(r.Header.Get("X-Codex-Pool-Image-Fanout-Index"))
	accountRouting := proxyHTTPAccountRouting{
		request: routing.Request{
			UserID: userID, ConversationID: conversationID, Model: requestedModel,
			Provider: string(accountType), RequiredPlan: requiredPlan, ClientIP: originIP,
			Profile: inputs.routingProfile, Trace: true,
		},
		requestID: reqID, imageGeneration: imageGenerationRequest,
		imageFanout: imageFanoutChild, imageFanoutIndex: imageFanoutIndex,
	}
	if imageGenerationRequest {
		accountRouting.request.ConversationID = ""
	}

	loop := &dispatchLoop{
		inputs: inputs, attempts: attempts, hardExclude: hardExclude, exclude: map[string]bool{},
		requiredPlan: requiredPlan, accountRouting: accountRouting, imageFanoutChild: imageFanoutChild,
	}
	for attempt := 1; attempt <= loop.attempts; attempt++ {
		step := h.runDispatchAttempt(ctx, cancel, w, r, loop, attempt)
		if step == dispatchAnswered {
			return
		}
		if step == dispatchStopAttempts {
			break
		}
	}

	respondAllAttemptsFailed(ctx, w, loop.lastErr, loop.lastStatus)
}

// dispatchLoop holds what the dispatch attempts share: the inputs, the
// attempt budget, the exclusions and the last failure.
type dispatchLoop struct {
	inputs proxyHTTPDispatch

	attempts          int
	hardExclude       map[string]bool
	exclude           map[string]bool
	exhaustionRetries int
	lastErr           error
	lastStatus        int
	cyberAccessRetry  bool

	requiredPlan     string
	accountRouting   proxyHTTPAccountRouting
	imageFanoutChild bool
}

// dispatchStep tells the dispatch loop how to go on after one attempt.
type dispatchStep int

const (
	// dispatchNextAttempt moves to the next attempt.
	dispatchNextAttempt dispatchStep = iota
	// dispatchStopAttempts ends the loop; the caller answers that every
	// attempt failed.
	dispatchStopAttempts
	// dispatchAnswered means the client already got its answer.
	dispatchAnswered
)

// runDispatchAttempt runs one dispatch attempt: it selects an account or
// waits for capacity, records the route trace, sends the request upstream and
// either classifies the failure for the next attempt or writes the response.
func (h *proxyHandler) runDispatchAttempt(
	ctx context.Context, cancel context.CancelFunc, w http.ResponseWriter, r *http.Request,
	loop *dispatchLoop, attempt int,
) dispatchStep {
	inputs := loop.inputs
	response := inputs.response
	provider, accountType := response.provider, response.accountType
	reqID, userID, originID := response.requestID, response.userID, response.originID
	conversationID, requestedModel, translateDir := response.conversationID, response.model, response.translation
	rt, start := response.runtime, response.startedAt
	imageGenerationRequest := inputs.imageGeneration

	for id, denied := range h.pool.accountExclusions(userID, nil) {
		loop.hardExclude[id] = denied
	}
	candidateExclude := loop.exclude
	if imageGenerationRequest || len(loop.hardExclude) > 0 {
		candidateExclude = make(map[string]bool, len(loop.exclude)+len(loop.hardExclude)+h.pool.countByType(accountType))
		for id, excluded := range loop.hardExclude {
			candidateExclude[id] = excluded
		}
		for id, excluded := range loop.exclude {
			candidateExclude[id] = excluded
		}
		h.pool.excludeImageIncapable(candidateExclude)
		if loop.imageFanoutChild && attempt == 1 {
			h.pool.excludeInflightWhenIdleAvailable(accountType, candidateExclude)
		}
	}
	loop.accountRouting.request.Exclude = candidateExclude
	selection := h.selectProxyHTTPAccount(loop.accountRouting, attempt, loop.cyberAccessRetry)
	acc := selection.Account
	if acc == nil {
		switch h.waitForDispatchCapacity(ctx, w, inputs.response, loop.hardExclude, loop.requiredPlan, loop.exhaustionRetries, loop.lastErr) {
		case dispatchCapacityCooled:
			// Retry with fresh exclude set.
			loop.exclude = map[string]bool{}
			return dispatchNextAttempt
		case dispatchCapacityUsageReset:
			loop.exhaustionRetries++
			loop.exclude = map[string]bool{}
			if attempt == loop.attempts {
				loop.attempts++
			}
			return dispatchNextAttempt
		}
		return dispatchAnswered
	}
	loop.exclude[acc.ID] = true

	trace := h.startDispatchRouteTrace(w, inputs, selection, acc, attempt)

	if err := h.checkAccountUse(userID, acc); err != nil {
		respondPolicyError(w, err)
		return dispatchAnswered
	}
	atomic.AddInt64(&acc.Inflight, 1)
	atomic.AddInt64(&h.inflight, 1)

	resp, sampleBuf, refreshFailed, err := h.tryOnce(ctx, r, inputs.body, inputs.baseURL, provider, acc, reqID, translateDir, requestedModel, userID, originID, conversationID)

	atomic.AddInt64(&acc.Inflight, -1)
	atomic.AddInt64(&h.inflight, -1)

	var policyBlocked *policyError
	if errors.As(err, &policyBlocked) {
		h.auditPolicyDecision(response.admission, "policy.request_blocked", policyBlocked)
		respondPolicyError(w, policyBlocked)
		return dispatchAnswered
	}
	h.finishDispatchRouteTrace(trace, inputs.response, acc, attempt, resp, err)

	reqCaps := extractRequestCapabilities(r.URL.Path, inputs.body, r.Header)
	if err != nil {
		errClass := errclass.Transient
		if ctx.Err() != nil || isContextError(err) {
			errClass = errclass.None
		}
		h.pool.circuitBreakers.RecordFailure(string(accountType), acc.ID, requestedModel, reqCaps.Modalities, errClass.Retryable())
		if isContextError(err) {
			writeContextError(w, err)
			return dispatchAnswered
		}
		loop.lastErr = err
		// Don't retry if client already disconnected — context is dead,
		// every subsequent tryOnce will also fail instantly.
		if ctx.Err() != nil {
			rt.LogRequest(ctx, reqID, "proxy request interrupted",
				slog.String("account", acc.ID), slog.Int64("duration_ms", rt.Now().Sub(start).Milliseconds()),
				slog.String("error", ctx.Err().Error()))
			return dispatchStopAttempts
		}
		h.recent.Add(err.Error())
		if h.cfg.debug.Load() {
			logger.WarnContext(ctx, "attempt failed", "attempt", attempt, "attempts", loop.attempts, "account", acc.ID, "error", err)
		}
		return dispatchNextAttempt
	}
	loop.lastStatus = resp.StatusCode

	verdict := h.classifyUpstreamResponse(resp, acc, inputs, reqCaps, attempt, loop.attempts, refreshFailed)
	if verdict.cyberRetry {
		loop.cyberAccessRetry = true
	}
	if verdict.retry {
		loop.lastErr = verdict.err
		return dispatchNextAttempt
	}

	response.account, response.sample = acc, sampleBuf
	response.requiredPlan = loop.requiredPlan
	response.attempt, response.attempts = attempt, loop.attempts
	if h.writeProxyHTTPResponse(ctx, cancel, w, r, resp, response) {
		loop.cyberAccessRetry = true
		return dispatchNextAttempt
	}
	return dispatchAnswered
}

// respondAllAttemptsFailed answers after the dispatch loop ran out of
// attempts: 429 when the last upstream status was 429, 502 otherwise, with
// the last error as the body. A client that already went away gets nothing.
func respondAllAttemptsFailed(ctx context.Context, w http.ResponseWriter, lastErr error, lastStatus int) {
	if ctx.Err() != nil {
		// Client disconnected — no point sending an error response.
		return
	}
	status := http.StatusBadGateway
	if lastStatus == http.StatusTooManyRequests {
		status = http.StatusTooManyRequests
	}
	if lastErr == nil {
		lastErr = errors.New("all attempts failed")
	}
	http.Error(w, lastErr.Error(), status)
}

// dispatchCapacityOutcome tells the dispatch loop what follows a round in
// which no account could be selected.
type dispatchCapacityOutcome int

const (
	// dispatchCapacityAnswered means the client already got its answer.
	dispatchCapacityAnswered dispatchCapacityOutcome = iota
	// dispatchCapacityCooled means a short account cooldown ended.
	dispatchCapacityCooled
	// dispatchCapacityUsageReset means a usage window reset during the hold.
	dispatchCapacityUsageReset
)

// waitForDispatchCapacity handles a round without a selectable account. It
// rejects the request when access, a distant usage reset or a long cooldown
// rule it out, holds it for a short cooldown or a usage window reset, and
// otherwise answers 503 with the last error or the missing account kind.
func (h *proxyHandler) waitForDispatchCapacity(
	ctx context.Context, w http.ResponseWriter, response proxyHTTPResponse,
	hardExclude map[string]bool, requiredPlan string, exhaustionRetries int, lastErr error,
) dispatchCapacityOutcome {
	accountType, reqID, userID, originIP := response.accountType, response.requestID, response.userID, response.originIP
	conversationID, requestedModel := response.conversationID, response.model
	const maxCooldownWait = 10 * time.Second // max time to wait for a rate-limited account

	if err := h.checkAccountRoutingAccess(userID, accountType, requestedModel); err != nil {
		respondPolicyError(w, err)
		return dispatchCapacityAnswered
	}
	waitExclude := h.pool.capacityWaitExclusions(userID, conversationID, hardExclude, accountType, requiredPlan, originIP, requestedModel)
	if reset, known := h.pool.nearestUsageReset(accountType, waitExclude); known && reset > h.capacityWaitBudget(ctx) {
		respondCapacityError(w, "provider_quota_exhausted", reset)
		return dispatchCapacityAnswered
	}
	// All accounts excluded or rate-limited. If there are rate-limited
	// accounts, wait for the shortest cooldown instead of 503 immediately.
	if cooldown := h.pool.nearestCooldown(accountType, waitExclude); cooldown > 0 {
		wait := cooldown
		if wait > maxCooldownWait {
			respondCapacityError(w, "provider_rate_limited", cooldown)
			return dispatchCapacityAnswered
		}
		if h.cfg.debug.Load() {
			logger.InfoContext(ctx, "all accounts exhausted, waiting for cooldown", "provider", string(accountType), "wait", wait)
		}
		select {
		case <-time.After(wait):
			return dispatchCapacityCooled
		case <-ctx.Done():
		}
	}

	// All accounts usage-exhausted (primary/secondary windows at the
	// hard-exclude thresholds). Hold the request until a window resets
	// instead of failing fast, bounded by exhaustion_wait and the
	// request deadline.
	if h.cfg.exhaustionWait > 0 && exhaustionRetries < 3 && h.waitForUsageReset(ctx, accountType, reqID, waitExclude) {
		return dispatchCapacityUsageReset
	}

	if lastErr != nil {
		http.Error(w, lastErr.Error(), http.StatusServiceUnavailable)
	} else {
		if requiredPlan != "" {
			http.Error(w, fmt.Sprintf("no live %s %s accounts for model %s", accountType, requiredPlan, requestedModel), http.StatusServiceUnavailable)
		} else {
			http.Error(w, fmt.Sprintf("no live %s accounts", accountType), http.StatusServiceUnavailable)
		}
	}
	return dispatchCapacityAnswered
}

// startDispatchRouteTrace records the routing decision for one attempt and
// mirrors it in the X-Pool route headers. The caller completes the same trace
// once the attempt ends.
func (h *proxyHandler) startDispatchRouteTrace(w http.ResponseWriter, inputs proxyHTTPDispatch, selection routeSelection, acc *Account, attempt int) *RouteTrace {
	response := inputs.response
	accountType, reqID, userID, originIP := response.accountType, response.requestID, response.userID, response.originIP
	conversationID, requestedModel, rt := response.conversationID, response.model, response.runtime

	primaryReason := "balanced"
	if len(selection.Reasons) > 0 {
		primaryReason = selection.Reasons[len(selection.Reasons)-1]
	}

	if inputs.autoDecision != nil {
		selection.Policy = "pool_auto:" + inputs.autoDecision.Profile
		selection.Reasons = append(inputs.autoDecision.Explanation, selection.Reasons...)
		selection.Score = inputs.autoDecision.Score
	}
	circuitState := string(h.pool.circuitBreakers.State(routing.ProviderKey(string(accountType))))
	trace := &RouteTrace{
		RequestID:      reqID,
		Transition:     h.transitionForTrace(userID, conversationID, accountType, w.Header()),
		Timestamp:      rt.Now().UTC(),
		Policy:         selection.Policy,
		Selected:       RouteTarget{Provider: string(accountType), Model: requestedModel},
		Score:          selection.Score,
		Reasons:        selection.Reasons,
		Alternatives:   selection.Alternatives,
		CircuitState:   circuitState,
		AccountID:      acc.ID,
		ScoreBreakdown: selection.Breakdown,
		ClientIP:       h.traceClientIP(originIP),
		UserID:         userID,
		Attempts:       attempt,
	}
	if inputs.experiment != nil {
		trace.Experiment = inputs.experiment.Name
		trace.Variant = inputs.experiment.Variant
	}
	h.routeTraces.Record(trace)
	setPoolRouteHeaders(w.Header(), string(accountType), requestedModel, selection.Policy, primaryReason, attempt, reqID)
	w.Header().Set("X-Pool-Circuit-State", circuitState)
	return trace
}

// finishDispatchRouteTrace completes an attempt's route trace with its
// duration, status and error, and feeds the routing outcome and performance
// metrics.
func (h *proxyHandler) finishDispatchRouteTrace(trace *RouteTrace, response proxyHTTPResponse, acc *Account, attempt int, resp *http.Response, err error) {
	accountType, userID, conversationID, requestedModel := response.accountType, response.userID, response.conversationID, response.model
	rt, start := response.runtime, response.startedAt

	attemptEnded := rt.Now()
	reqDuration := attemptEnded.Sub(start)
	trace.DurationMs = float64(reqDuration.Milliseconds())
	if resp != nil {
		trace.StatusCode = resp.StatusCode
		if trace.Transition != nil {
			h.contextHandoff.MarkTransitionOutcome(conversationScopedKey(userID, conversationID), trace.Transition.Epoch, resp.StatusCode, "", false)
			trace.Transition.StatusCode = resp.StatusCode
		}
		h.pool.recordRoutingOutcome(acc.ID, reqDuration, 0, resp.StatusCode, attemptEnded)
	} else if err != nil {
		h.pool.recordRoutingOutcome(acc.ID, reqDuration, 0, http.StatusServiceUnavailable, attemptEnded)
	}
	if err != nil {
		trace.Error = err.Error()
	}
	h.routeTraces.Record(trace)
	if resp != nil {
		h.metrics.recordPerformance(string(accountType), requestedModel, float64(reqDuration.Milliseconds()), float64(reqDuration.Milliseconds())*0.4, float64(reqDuration.Milliseconds())*0.2, 0, resp.StatusCode, attempt-1, false)
	}
}

// upstreamResponseVerdict tells dispatch what to do with an upstream answer.
type upstreamResponseVerdict struct {
	// retry asks for another account, with err as the attempt's error.
	retry bool
	err   error
	// cyberRetry routes the following attempts to cyber_access accounts.
	cyberRetry bool
}

// classifyUpstreamResponse classifies an upstream answer for one attempt. It
// feeds the circuit breaker, applies penalties, cooldowns and retirements to
// the account, and decides whether dispatch tries another account. An error
// that reaches the client has its body restored, translated when needed.
func (h *proxyHandler) classifyUpstreamResponse(resp *http.Response, acc *Account, inputs proxyHTTPDispatch, reqCaps RequestCapabilities, attempt, attempts int, refreshFailed bool) upstreamResponseVerdict {
	response := inputs.response
	provider, accountType, reqID := response.provider, response.accountType, response.requestID
	requestedModel, translateDir := response.model, response.translation
	var lastErr error

	// --- Error classification & handling ---
	errClass := errclass.Classify(resp.StatusCode)
	recordClass := errClass
	if errClass == errclass.None {
		h.pool.circuitBreakers.RecordSuccess(string(accountType), acc.ID, requestedModel, reqCaps.Modalities)
	}
	if errClass != errclass.None {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		errBody = httpwire.BodyForInspection(nil, errBody)
		errBodyStr := string(errBody)
		if provider.WireFormat() == WireResponses && resp.StatusCode == http.StatusNotFound && errclass.IsCodexItemReference(errBody) {
			errClass = errclass.Invalid
			recordClass = errclass.None
			if h.cfg.debug.Load() {
				logger.Info("reclassified codex 404 as item-reference error", "request_id", reqID, "account", acc.ID)
			}
		}
		if recordClass != errclass.None {
			h.pool.circuitBreakers.RecordFailure(string(accountType), acc.ID, requestedModel, reqCaps.Modalities, recordClass.Retryable())
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			providerErr := errclass.ClassifyAntigravity(resp.StatusCode, errBody)
			if providerErr.Class != errclass.ProviderQuota {
				// A bare 429 is not proof of exhausted quota. Preserve the
				// original status without cooling or rerouting the account.
				errClass = errclass.Fatal
			}
		}

		if provider.WireFormat() == WireResponses && errclass.IsCyberPolicy(errBody) && !acc.codex.CyberAccess {
			lastErr = fmt.Errorf("upstream %s from non-cyber-access account %s: %s", resp.Status, acc.ID, logredact.SafeText(errBody))
			h.recent.Add(lastErr.Error())
			if h.metrics != nil {
				h.metrics.incCyberPolicy(acc.ID, "retry_4xx")
			}
			if h.cfg.debug.Load() {
				logger.Info("retrying cyber_policy response on a cyber_access account", "request_id", reqID, "account", acc.ID)
			}
			return upstreamResponseVerdict{retry: true, err: lastErr, cyberRetry: true}
		}

		// Refine classification with body content.
		if provider.WireFormat() == WireResponses && errClass == errclass.Invalid && errclass.IsCodexModelUnavailable(errBody) {
			errClass = errclass.NotFound
			if h.cfg.debug.Load() {
				logger.Info("reclassified codex 400 as model/account mismatch", "request_id", reqID, "account", acc.ID)
			}
		}
		if acc.Type == AccountTypeClaude && errclass.IsClaudeOrganizationDisabled(errBody) {
			h.pool.disableAccountPermanently(acc, reqID, logredact.SafeText(errBody))
			lastErr = fmt.Errorf("claude organization disabled for account %s", acc.ID)
			h.recent.Add(lastErr.Error())
			return upstreamResponseVerdict{retry: true, err: lastErr}
		}

		if provider.WireFormat() == WireResponses && codexrequest.IsVoiceAccessDenied(errBody) {
			// AVAS voice entitlement is account-independent for this pool. Retrying
			// every account only delays the same terminal response and leaves the
			// caller holding a Location header without a valid SDP answer.
			errClass = errclass.Invalid
		}

		// Cloudflare bot challenges return 403 with HTML — not an auth failure.
		// Reclassify as transient so accounts don't accumulate auth penalties.
		if errClass == errclass.Auth && errclass.IsCloudflareChallenge(errBody, resp.Header) {
			errClass = errclass.Transient
			if h.cfg.debug.Load() {
				logger.Info("reclassified 403 as cloudflare challenge", "request_id", reqID, "account", acc.ID)
			}
		}

		if errClass == errclass.Payment && errclass.IsDeactivatedWorkspace(errBody) {
			acc.mu.Lock()
			acc.Dead = true
			acc.Penalty += 100.0
			acc.mu.Unlock()
			logger.Warn("marking account as DEAD", "request_id", reqID, "account", acc.ID, "body", logredact.SafeText(errBody))
			if err := saveAccount(h.pool.antigravity, acc); err != nil {
				logger.Warn("failed to save dead account", "request_id", reqID, "account", acc.ID, "error", err)
			}
			lastErr = fmt.Errorf("account deactivated: %s", logredact.SafeText(errBody))
			h.recent.Add(lastErr.Error())
			return upstreamResponseVerdict{retry: true, err: lastErr}
		}

		switch errClass {
		case errclass.RateLimit:
			acc.applyRateLimitResponse(resp.Header, errBody, h.cfg.debug.Load())
			acc.mu.Lock()
			acc.Penalty += 0.2
			acc.mu.Unlock()

		case errclass.Auth:
			markedDead, penaltyNow := applyProxyAuthFailure(acc, refreshFailed, h.registry)
			if markedDead {
				logger.Warn("account DEAD: refresh failed", "request_id", reqID, "account", acc.ID, "status", resp.StatusCode, "body", logredact.SafeText(errBody))
				if err := saveAccount(h.pool.antigravity, acc); err != nil {
					logger.Warn("failed to save dead account", "request_id", reqID, "account", acc.ID, "error", err)
				}
			} else {
				// Upstream auth failures run on the hot path and can happen
				// several times per request. Summarize the headers instead
				// of dumping them: the response may carry Set-Cookie or
				// provider token headers that must never reach the log.
				logger.Warn("upstream auth failure", "request_id", reqID, "account", acc.ID, "status", resp.StatusCode,
					"penalty", math.Round(penaltyNow*10)/10, "body", logredact.SafeText(errBody),
					"resp_headers", strings.Join(httpwire.DebugHeaderSummary(resp.Header), " "))
			}

		case errclass.Payment:
			// Non-deactivated payment error — heavy penalty but not dead.
			acc.mu.Lock()
			acc.Penalty += 50.0
			acc.mu.Unlock()

		case errclass.Transient:
			acc.mu.Lock()
			acc.Penalty += 0.3
			acc.mu.Unlock()

		case errclass.NotFound:
			acc.mu.Lock()
			acc.Penalty += 0.1
			acc.mu.Unlock()
		}

		if errClass.Retryable() {
			if len(errBody) > 0 {
				// lastErr reaches h.recent and the client-facing error, so
				// the upstream body must be redacted here as well as in logs.
				lastErr = fmt.Errorf("upstream %s: %s", resp.Status, logredact.SafeText(errBody))
			} else {
				lastErr = fmt.Errorf("upstream %s", resp.Status)
			}
			h.recent.Add(lastErr.Error())
			if h.cfg.debug.Load() {
				logger.Warn("attempt failed", "request_id", reqID, "attempt", attempt, "attempts", attempts, "account", acc.ID,
					"status", resp.StatusCode, "class", errClass.String(), "refresh_failed", refreshFailed)
			}
			return upstreamResponseVerdict{retry: true, err: lastErr}
		}

		// Chat/Messages errors are translated once, when writing the response.
		if translateDir != wire.TranslateNone {
			if translateDir == wire.TranslateClaudeToResponses && inputs.targetFormat == wire.FormatOpenAI && inputs.sourceFormat == wire.FormatClaude {
				var parsed map[string]any
				if json.Unmarshal(errBody, &parsed) == nil {
					errBody = wire.OpenAIErrorToClaude(parsed, errBody)
				}
			}
			resp.Body = io.NopCloser(bytes.NewReader(errBody))
		} else {
			resp.Body = io.NopCloser(strings.NewReader(errBodyStr))
		}
	}
	return upstreamResponseVerdict{}
}

type proxyHTTPAccountRouting struct {
	request          routing.Request
	requestID        string
	imageGeneration  bool
	imageFanout      bool
	imageFanoutIndex int
}

func (h *proxyHandler) selectProxyHTTPAccount(options proxyHTTPAccountRouting, attempt int, cyberAccessRetry bool) routeSelection {
	request := options.request
	plan := dispatch.PlanSelection(dispatch.SelectionRequest{
		ImageGeneration:  options.imageGeneration,
		ImageFanout:      options.imageFanout,
		Attempt:          attempt,
		CyberAccessRetry: cyberAccessRetry,
	})
	for index, mode := range plan.Modes {
		var acc *Account
		switch mode {
		case dispatch.SelectionImageFanout:
			acc = h.pool.selectRoute(routing.Request{
				Mode: routing.MatchImageFanout, Index: options.imageFanoutIndex, Exclude: request.Exclude,
				RequiredPlan: request.RequiredPlan, ClientIP: request.ClientIP,
			}).Account
		case dispatch.SelectionPreferredImage:
			const preferredImageCodexAccountID = "neon"
			acc = h.pool.selectRoute(routing.Request{
				Mode: routing.MatchAccountID, AccountID: preferredImageCodexAccountID, UserID: request.UserID,
				Provider: request.Provider, RequiredPlan: request.RequiredPlan, ClientIP: request.ClientIP,
			}).Account
			if acc != nil && h.cfg.debug.Load() {
				logger.Info("routing image generation request to codex account", "request_id", options.requestID, "account", acc.ID)
			}
		case dispatch.SelectionCyberAccess:
			acc = h.pool.selectRoute(routing.Request{
				Mode: routing.MatchCyberAccess, UserID: request.UserID, Exclude: request.Exclude,
				Provider: request.Provider, RequiredPlan: request.RequiredPlan, ClientIP: request.ClientIP,
			}).Account
			if acc != nil && h.cfg.debug.Load() {
				logger.Info("routing cyber_policy retry", "request_id", options.requestID, "provider", string(request.Provider), "account", acc.ID)
			}
		case dispatch.SelectionRegular:
			return h.pool.selectRoute(request)
		}
		if acc != nil {
			return routeSelection{Policy: "balanced", Account: acc}
		}
		if index == len(plan.Modes)-1 {
			return routeSelection{Policy: "balanced"}
		}
	}
	return routeSelection{Policy: "none"}
}
