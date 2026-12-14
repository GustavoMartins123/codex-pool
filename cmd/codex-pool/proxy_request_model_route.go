package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/url"

	"codex-pool-proxy/internal/effortcap"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/modelalias"
	"codex-pool-proxy/internal/requestjson"
	"codex-pool-proxy/internal/routing"
)

// resolveRequestedModel maps the client's model to the one the pool routes:
// the Antigravity tier first, then the configured aliases, then the routing
// profile named by the X-Pool-Routing header or a "pool/<profile>/" model
// prefix. The body's model field follows each change.
func (h *proxyHandler) resolveRequestedModel(r *http.Request, requestedModel string, bodyBytes []byte, reqID string) (string, []byte, RoutingProfile, error) {
	if h.pool != nil {
		requestedModel = antigravityTieredModel(h.pool.antigravity, requestedModel, bodyBytes)
	}

	// Resolve model aliases before routing.
	if requestedModel != "" {
		requestedModel, bodyBytes = modelalias.Apply(h.aliases, requestedModel, bodyBytes, h.cfg.debug.Load(), reqID)
	}
	routingProfile, routedModel, routedBody, routingErr := resolveRequestRouting(h.pool, r, requestedModel, bodyBytes)
	if routingErr != nil {
		return requestedModel, bodyBytes, "", routingErr
	}
	return routedModel, routedBody, routingProfile, nil
}

// choosePoolAutoModel replaces a pool/auto model with the model the
// orchestrator picks for the request's capabilities and conversation, checks
// the pick against the client's policy and writes it into the body. It
// returns ok=false after answering the request itself.
func (h *proxyHandler) choosePoolAutoModel(w http.ResponseWriter, r *http.Request, admission *policyAdmission, requestedModel string, bodyBytes []byte, userID, conversationID, reqID string) (*AutoDecision, string, []byte, bool) {
	if h.poolAuto == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "pool/auto is not configured")
		return nil, requestedModel, bodyBytes, false
	}
	profile := parsePoolAutoProfile(requestedModel)
	reqCaps := extractRequestCapabilities(r.URL.Path, bodyBytes, r.Header)
	var conversation *ConversationState
	if state, ok := h.contextHandoff.State(conversationScopedKey(userID, conversationID)); ok {
		conversation = &state
	}
	dec, err := h.poolAuto.OrchestrateWithTransition(profile, reqCaps, conversationID, h.pool, h.pool.circuitBreakers, h.pricing, h.metrics, conversation)
	if err != nil {
		http.Error(w, "pool/auto orchestration error: "+err.Error(), http.StatusServiceUnavailable)
		return nil, requestedModel, bodyBytes, false
	}
	requestedModel = dec.SelectedModel
	if !h.enforcePolicy(w, admission, func() error {
		if err := admission.CheckModel(requestedModel); err != nil {
			return err
		}
		return admission.CheckProvider(dec.SelectedProvider)
	}) {
		return &dec, requestedModel, bodyBytes, false
	}
	if rewritten := requestjson.RewriteModel(bodyBytes, requestedModel); rewritten != nil {
		bodyBytes = rewritten
	}
	if h.cfg.debug.Load() {
		logger.InfoContext(r.Context(), "pool auto selected model", "profile", profile,
			"model", dec.SelectedModel, "provider", string(dec.SelectedProvider), "score", math.Round(dec.Score*100)/100)
	}
	return &dec, requestedModel, bodyBytes, true
}

// handOffModelRoute serves AI Studio and Antigravity models through their
// own handlers once the client's policy allows the provider and the
// conversation's context is handed to it. It reports handled when the
// request was answered; otherwise the request goes on with the returned
// body, which carries any context handoff already applied.
func (h *proxyHandler) handOffModelRoute(w http.ResponseWriter, r *http.Request, admission *policyAdmission, requestedModel string, bodyBytes []byte, countTokens bool, conversationID, userID, originID, originIP, reqID string, routingProfile RoutingProfile) ([]byte, bool) {
	var err error
	// AI Studio keys share the native Gemini conversion with Antigravity but
	// call the public Gemini API, so their prefixed models are routed first.
	if requestedModel != "" && isAIStudioModel(requestedModel) {
		if !h.enforcePolicy(w, admission, func() error { return admission.CheckProvider(AccountTypeAIStudio) }) {
			return bodyBytes, true
		}
		bodyBytes, err = h.prepareProviderContextHandoff(w, userID, conversationID, AccountTypeAIStudio, r.URL.Path, bodyBytes)
		if err != nil {
			http.Error(w, "context handoff error: "+err.Error(), http.StatusBadRequest)
			return bodyBytes, true
		}
		if h.handleAIStudioProxy(w, r, bodyBytes, requestedModel, conversationID, userID, originID, originIP, reqID) {
			return bodyBytes, true
		}
	}

	// Antigravity owns its complete upstream envelope and protocol conversion.
	// Handle it before the generic provider translator so every public protocol
	// consumes the same model registry and quota scheduler.
	if requestedModel != "" && shouldRouteAntigravityModel(h.pool.antigravity, requestedModel) {
		if !h.enforcePolicy(w, admission, func() error { return admission.CheckProvider(AccountTypeAntigravity) }) {
			return bodyBytes, true
		}
		if !countTokens {
			bodyBytes, err = h.prepareProviderContextHandoff(w, userID, conversationID, AccountTypeAntigravity, r.URL.Path, bodyBytes)
			if err != nil {
				http.Error(w, "context handoff error: "+err.Error(), http.StatusBadRequest)
				return bodyBytes, true
			}
		}
		if h.handleAntigravityProxy(w, r, bodyBytes, requestedModel, conversationID, userID, originID, originIP, reqID, routingProfile) {
			return bodyBytes, true
		}
	}
	return bodyBytes, false
}

// applyOpenAIModelControls turns an OpenAI model's name suffixes into request
// controls and then applies the effort cap configured for the user or the
// origin. inspect and originalObject are the routing view of the body; they
// follow a capped body so they stay consistent with what is sent upstream.
func (h *proxyHandler) applyOpenAIModelControls(r *http.Request, requestedModel string, bodyBytes, inspect []byte, originalObject map[string]any, userID, originID, originIP, reqID string) (string, []byte, []byte, map[string]any) {
	if requestedModel != "" && isOpenAIModel(requestedModel) {
		var baseModel string
		bodyBytes, baseModel = applyCodexModelSuffixControls(bodyBytes, requestedModel)
		requestedModel = baseModel
		// Applied after suffix controls so a "-xhigh" model name cannot escape
		// the cap. inspect is the routing/analytics view of the body and must
		// stay consistent with what is actually sent upstream.
		if limit := h.effortCap.LimitFor(userID, originIP); limit != "" {
			capped, previous, changed := effortcap.CapBody(bodyBytes, limit)
			if changed {
				bodyBytes = capped
				inspect = httpwire.BodyForInspection(r, capped)
				if json.Unmarshal(inspect, &originalObject) != nil {
					originalObject = nil
				}
				if r.ContentLength >= 0 {
					r.ContentLength = int64(len(bodyBytes))
					r.Header.Del("Content-Length")
				}
				logger.InfoContext(r.Context(), "effort cap applied", "from", previous, "to", limit, "user_id", userID, "origin_id", originID, "model", requestedModel)
			}
		}
	}
	return requestedModel, bodyBytes, inspect, originalObject
}

// selectProviderForModel strips a thinking budget suffix such as
// "claude-sonnet-4-5(16384)" so routing sees the base model, moves the
// request to the provider that serves the model when it is not the one the
// path picked, and checks the final provider against the client's policy.
// It returns ok=false after answering a blocked request.
func (h *proxyHandler) selectProviderForModel(w http.ResponseWriter, path string, admission *policyAdmission, provider ProviderDriver, targetBase *url.URL, requestedModel string, bodyBytes []byte) (ProviderDriver, *url.URL, string, []byte, bool) {
	accountType := provider.Type()
	// Parse thinking budget suffix before routing (e.g. "claude-sonnet-4-5(16384)").
	// Strip suffix so routing sees the base model name.
	if requestedModel != "" {
		baseName, _, hasSuffix := routing.ParseThinkingSuffix(requestedModel)
		if hasSuffix {
			requestedModel = baseName
			// Rewrite model in body to the base name for model routing to work.
			if rewritten := requestjson.RewriteModel(bodyBytes, baseName); rewritten != nil {
				bodyBytes = rewritten
			}
		}
	}

	// Model-based provider override: route to external providers by model name.
	if requestedModel != "" {
		if overrideProvider, overrideBase, rewrittenBody := h.modelRouteOverride(path, requestedModel, bodyBytes); overrideProvider != nil {
			provider = overrideProvider
			targetBase = overrideBase
			accountType = overrideProvider.Type()
			if !h.enforcePolicy(w, admission, func() error { return admission.CheckProvider(accountType) }) {
				return provider, targetBase, requestedModel, bodyBytes, false
			}
			if rewrittenBody != nil {
				bodyBytes = rewrittenBody
			}
		}
	}
	if !h.enforcePolicy(w, admission, func() error { return admission.CheckProvider(accountType) }) {
		return provider, targetBase, requestedModel, bodyBytes, false
	}
	return provider, targetBase, requestedModel, bodyBytes, true
}
