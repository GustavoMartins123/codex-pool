package main

import (
	"net/http"

	"codex-pool-proxy/internal/modelalias"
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
