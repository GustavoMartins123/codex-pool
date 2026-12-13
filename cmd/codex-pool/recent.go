package main

import (
	"net/http"

	"codex-pool-proxy/internal/httpwire"
)

func (h *proxyHandler) serveRecentErrors(w http.ResponseWriter) {
	httpwire.RespondJSON(w, map[string]any{"errors": h.recent.Snapshot()})
}
