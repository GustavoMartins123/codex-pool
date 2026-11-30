package main

import (
	"log"
	"net/http"

	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/modelalias"
	"codex-pool-proxy/internal/requestjson"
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
		log.Printf("[%s] pool/auto (%s) selected model=%s provider=%s score=%.2f",
			reqID, profile, dec.SelectedModel, dec.SelectedProvider, dec.Score)
	}
	return &dec, requestedModel, bodyBytes, true
}
