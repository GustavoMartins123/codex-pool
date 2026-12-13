package main

import (
	"codex-pool-proxy/internal/clientip"
)

// traceClientIP returns the client identity for route traces: the raw IP
// unless privacy mode is on, in which case the same salted hash used for
// origin analytics keeps traces correlatable without persisting PII.
func (h *proxyHandler) traceClientIP(clientIP string) string {
	if h == nil || h.cfg == nil || !h.cfg.ipPrivacy {
		return clientIP
	}
	if clientIP == "" {
		return ""
	}
	return clientip.HashIP(clientIP, h.originHashSalt())
}

// rawIPForAdmin hides stored raw IPs from admin responses in privacy mode.
func (h *proxyHandler) rawIPForAdmin(rawIP string) string {
	if h != nil && h.cfg != nil && h.cfg.ipPrivacy {
		return ""
	}
	return rawIP
}
