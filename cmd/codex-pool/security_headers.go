package main

import (
	"net/http"

	"codex-pool-proxy/internal/httpapi"
)

// applySecurityHeaders sets the baseline security headers for this pool's
// public URL; see httpapi.ApplySecurityHeaders.
func (h *proxyHandler) applySecurityHeaders(w http.ResponseWriter, r *http.Request) {
	httpapi.ApplySecurityHeaders(w, r, h.passportConfig.publicURL)
}
