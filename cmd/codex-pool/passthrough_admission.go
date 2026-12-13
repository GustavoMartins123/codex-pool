package main

import (
	"net/http"
	"time"

	"codex-pool-proxy/internal/httpwire"
)

// admitPassthrough applies to a provider passthrough what the pool applies to
// its own traffic, short of using an account. Guests may not use it: they
// exist to use the pool's accounts, and their traffic would leave from the
// pool's address with keys the pool knows nothing about. Members and operators
// wait in the fair queue, and a request made with a pool credential counts
// against that credential's request limits. The admin token alone is not
// limited. It reports false when it has answered the request; otherwise the
// caller defers release.
func (h *proxyHandler) admitPassthrough(w http.ResponseWriter, r *http.Request, caller proxyCaller) (release func(), ok bool) {
	if caller.breakGlass {
		return func() {}, true
	}
	if h.passport == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "passport unavailable")
		return nil, false
	}
	principal := h.passport.principal(caller.principalID)
	if principal == nil {
		http.Error(w, "unauthorized: passthrough requests require a valid pool credential", http.StatusUnauthorized)
		return nil, false
	}
	if principal.Kind == PrincipalGuest {
		httpwire.RespondJSONError(w, http.StatusForbidden, "provider passthrough is not available to guests")
		return nil, false
	}
	var releases []func()
	release = func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	if r.Method != http.MethodGet && !httpwire.IsWebSocketUpgradeRequest(r) {
		if h.requestQueue == nil {
			httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "request queue is not initialized")
			return nil, false
		}
		releaseQueue, err := h.requestQueue.Acquire(r.Context(), principal.ID)
		if err != nil {
			respondPolicyError(w, &policyError{Status: http.StatusRequestTimeout, Code: "queue_cancelled", Message: err.Error()})
			return nil, false
		}
		releases = append(releases, releaseQueue)
	}
	if caller.clientID != "" {
		admission, err := h.passport.beginPolicyRequest(principal.ID, caller.clientID, h.cfg.hotClientPolicies(), time.Now())
		if err != nil {
			h.auditPolicyDecision(&policyAdmission{principalID: principal.ID, clientID: caller.clientID}, "policy.request_blocked", err)
			release()
			respondPolicyError(w, err)
			return nil, false
		}
		if admission != nil {
			releases = append(releases, admission.Release)
		}
	}
	return release, true
}
