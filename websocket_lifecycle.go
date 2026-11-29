package main

import (
	"log"
	"time"

	"codex-pool-proxy/internal/wslifecycle"
)

func (h *proxyHandler) webSocketRegistry() *wslifecycle.Registry {
	if h == nil {
		return nil
	}
	h.webSocketRegistryMu.Lock()
	defer h.webSocketRegistryMu.Unlock()
	if h.webSockets == nil {
		h.webSockets = wslifecycle.NewRegistry()
	}
	return h.webSockets
}

func (h *proxyHandler) recordWebSocketTermination(reqID, account string, term wslifecycle.Termination, duration time.Duration) {
	if h != nil && h.metrics != nil {
		h.metrics.incWebSocketTermination(account, term)
	}
	log.Printf("[%s] websocket closed account=%s side=%s code=%d outcome=%s duration_ms=%d reason=%q",
		reqID, account, term.Side, term.Code, term.Outcome, duration.Milliseconds(), term.WireReason())
}
