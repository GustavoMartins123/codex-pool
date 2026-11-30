package main

import (
	"io"
	"log/slog"
	"net/http"
	"time"

	"codex-pool-proxy/internal/requestlog"
)

// proxyCaller is who sent a proxy request, once the pool has accepted its
// pool credential.
type proxyCaller struct {
	userID      string
	principalID string
	clientID    string
}

// authenticateProxyCaller serves the paths that need no pool credential,
// hands provider credentials to the passthrough, and rejects a caller whose
// pool credential is missing, revoked, expired or unknown. It reports false
// when it has answered the request.
func (h *proxyHandler) authenticateProxyCaller(w http.ResponseWriter, r *http.Request, reqID string, start time.Time, rt requestlog.Runtime) (proxyCaller, bool) {
	authHeader := r.Header.Get("Authorization")

	// codex_apps MCP and other noop paths must never require a pool token.
	// ServeHTTP already routes these, but keep a guard here in case a future
	// caller reaches proxyRequest with a rewritten / stripped path.
	if shouldNoopCodexPath(r.URL.Path) {
		serveNoopCodexPath(w, r)
		return proxyCaller{}, false
	}
	if isCodexResetCreditsPath(r.URL.Path) {
		servePoolCodexResetCredits(w, r)
		return proxyCaller{}, false
	}

	// Every pool credential path shares one parser and one live authorization check.
	userID, principalID, clientID, credentialKind, credentialAllowed := h.authorizePoolCredentialRequest(r)
	if credentialKind != "" && !credentialAllowed {
		if isContextRequestPath(r.URL.Path) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"message":"Pool credential rejected. Sign in again."}}`)
			return proxyCaller{}, false
		}
		http.Error(w, "pool credential revoked, expired, or unknown", http.StatusForbidden)
		return proxyCaller{}, false
	}
	if userID != "" && h.cfg.debug.Load() {
		rt.LogRequest(r.Context(), reqID, "pool user request",
			slog.String("credential_kind", credentialKind), slog.String("user_id", userID))
	}

	// Check if this looks like a real provider credential that should be passed through.
	// When Passport authentication is active, passthrough requests must be authorized
	// by a valid pool credential (e.g. via X-Pool-Token, session cookie, or admin token)
	// so the server is not exploited as an anonymous open egress proxy.
	if isProviderCred, providerType := looksLikeProviderCredential(authHeader); isProviderCred {
		isAuthorized := userID != "" || h.isOperatorOrAdmin(r)
		if !isAuthorized && h.passport != nil {
			if principal, _ := h.passport.authenticate(r); principal != nil && principal.Kind != PrincipalGuest {
				isAuthorized = true
				userID = principal.ID
			}
		}
		if !isAuthorized {
			http.Error(w, "unauthorized: passthrough requests require a valid pool credential", http.StatusUnauthorized)
			return proxyCaller{}, false
		}
		if h.cfg.debug.Load() {
			rt.LogRequest(r.Context(), reqID, "provider passthrough request", slog.String("provider", string(providerType)))
		}
		h.proxyPassthrough(w, r, reqID, providerType, start, rt)
		return proxyCaller{}, false
	}

	// Reject unauthenticated requests - require a valid pool token
	if userID == "" {
		if isContextRequestPath(r.URL.Path) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"Sign in with a valid pool credential."}}`)
			return proxyCaller{}, false
		}
		http.Error(w, "unauthorized: valid pool token required", http.StatusUnauthorized)
		return proxyCaller{}, false
	}
	return proxyCaller{userID: userID, principalID: principalID, clientID: clientID}, true
}
