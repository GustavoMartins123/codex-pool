package main

import (
	"context"
	"net/http"

	"codex-pool-proxy/internal/clientip"
	"codex-pool-proxy/internal/secrethash"
)

// breakGlassResult is what the X-Admin-Token header of a request proved.
type breakGlassResult int

const (
	// breakGlassAbsent: no token was sent, or none is configured.
	breakGlassAbsent breakGlassResult = iota
	breakGlassValid
	// breakGlassInvalid: a wrong token, counted as a failed attempt.
	breakGlassInvalid
	// breakGlassBanned: the peer is banned, so the token was not compared.
	breakGlassBanned
)

type breakGlassKey struct{}

// verifyBreakGlass checks the break-glass admin token once per request. A
// banned peer is refused before the comparison, a wrong token counts as a
// failed attempt and a right one clears the peer's failures. A request that
// sends no token is never counted. The result stays on the request, so later
// checks of the same request neither compare nor count again.
func (h *proxyHandler) verifyBreakGlass(r *http.Request) breakGlassResult {
	if h == nil || h.cfg == nil || r == nil {
		return breakGlassAbsent
	}
	if result, ok := r.Context().Value(breakGlassKey{}).(breakGlassResult); ok {
		return result
	}
	result := h.compareBreakGlass(r)
	*r = *r.WithContext(context.WithValue(r.Context(), breakGlassKey{}, result))
	return result
}

func (h *proxyHandler) compareBreakGlass(r *http.Request) breakGlassResult {
	token := r.Header.Get("X-Admin-Token")
	if h.cfg.adminToken == "" || token == "" {
		return breakGlassAbsent
	}
	ip := clientip.Get(r)
	if h.bruteForce != nil && h.bruteForce.IsBanned(ip) {
		return breakGlassBanned
	}
	if secrethash.Equal(token, h.cfg.adminToken) {
		if h.bruteForce != nil {
			h.bruteForce.RecordSuccess(ip)
		}
		return breakGlassValid
	}
	if h.bruteForce != nil {
		h.bruteForce.RecordFailure(ip)
	}
	return breakGlassInvalid
}
