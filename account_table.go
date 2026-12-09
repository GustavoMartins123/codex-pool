package main

import (
	"context"
	"net/http"

	"codex-pool-proxy/internal/httpwire"
)

// The account table is one screen for operators and members. Operators see
// every account they can read, as on /admin/accounts; members see and manage
// only the accounts they own. Pool-wide figures stay operator-only.

// checkAccountTableAuth admits the break-glass token, operators and members,
// and binds the actor every per-account check below relies on. A session
// needs a CSRF token for anything but a read.
func (h *proxyHandler) checkAccountTableAuth(w http.ResponseWriter, r *http.Request) bool {
	if h.cfg != nil && h.cfg.adminToken != "" && r.Header.Get("X-Admin-Token") != "" {
		return h.checkAdminAuth(w, r)
	}
	if h.passport != nil {
		if principal, session := h.passport.authenticate(r); principal != nil {
			if principal.Kind != PrincipalOperator && principal.Kind != PrincipalMember {
				httpwire.RespondJSONError(w, http.StatusForbidden, "forbidden")
				return false
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead && !passportCSRF(r, session) {
				httpwire.RespondJSONError(w, http.StatusForbidden, "invalid CSRF token")
				return false
			}
			*r = *r.WithContext(context.WithValue(r.Context(), providerContributionActorKey{}, principal.ID))
			return true
		}
	}
	return h.checkAdminAuth(w, r)
}

func (h *proxyHandler) accountTableRoute(method string, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			httpwire.RespondJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if !h.checkAccountTableAuth(w, r) {
			return
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		}
		handler(w, r)
	}
}

// accountTableOperator reports whether the actor sees the table as an
// operator: the break-glass token or an operator principal.
func (h *proxyHandler) accountTableOperator(actor string) bool {
	if actor == "break-glass" {
		return true
	}
	if h.passport == nil {
		return false
	}
	principal := h.passport.principal(actor)
	return principal != nil && principal.Kind == PrincipalOperator
}

// accountTableVisible reports whether the account belongs in the actor's
// table: every account the actor may read, which for a member means the
// accounts they own and the accounts shared with them. Management stays
// with the owner; serveAccounts hides the owner's identity on shared rows.
func (h *proxyHandler) accountTableVisible(actor string, a *Account) bool {
	if h.passport == nil || a == nil {
		return false
	}
	return h.passport.authorizeAccount(actor, a, "read") == nil
}

func (h *proxyHandler) accountTableAccounts(actor string) []*Account {
	var out []*Account
	for _, a := range h.pool.allAccounts() {
		if h.accountTableVisible(actor, a) {
			out = append(out, a)
		}
	}
	return out
}

func (h *proxyHandler) handleAccountTableStats(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if h.passport == nil || h.pool == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "account authority unavailable")
		return
	}
	actor := providerContributionActor(r)
	h.writePoolStats(w, h.accountTableAccounts(actor), h.accountTableOperator(actor))
}

// handleAccountTableAction runs one account action for the actor. An account
// outside the actor's table reads as missing, so members cannot probe which
// account IDs exist.
func (h *proxyHandler) handleAccountTableAction(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if h.passport == nil || h.pool == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "account authority unavailable")
		return
	}
	id, action := r.PathValue("id"), r.PathValue("action")
	if !h.accountTableOperator(providerContributionActor(r)) {
		visible := false
		for _, a := range h.pool.allAccounts() {
			if a.ID == id {
				visible = h.accountTableVisible(providerContributionActor(r), a)
				break
			}
		}
		if !visible {
			httpwire.RespondJSONError(w, http.StatusNotFound, "account not found")
			return
		}
	}
	switch action {
	case "enable", "disable":
		if h.authorizeAccountManagement(w, r, id) {
			h.setAccountDisabled(w, id, action == "disable")
		}
	case "resurrect":
		if h.authorizeAccountManagement(w, r, id) {
			h.resurrectAccount(w, id)
		}
	case "refresh":
		if h.authorizeAccountManagement(w, r, id) {
			h.forceRefreshAccount(w, id)
		}
	case "verify":
		if h.authorizeAccountManagement(w, r, id) {
			h.handleAccountVerify(w, r, id)
		}
	case "delete":
		if h.authorizeAccountDeletion(w, r, id) {
			h.handleAccountDelete(w, r, id)
		}
	case "plan-sharing":
		if h.authorizeAccountManagement(w, r, id) {
			h.setAccountPlanSharing(w, r, id)
		}
	default:
		httpwire.RespondJSONError(w, http.StatusNotFound, "unknown account action")
	}
}

// handleAccountRelogin starts or finishes a relogin of an account the actor
// manages. Each provider handler checks management itself; the exchange only
// completes sessions started by the same actor.
func (h *proxyHandler) handleAccountRelogin(w http.ResponseWriter, r *http.Request) {
	exchange := r.PathValue("step") == "exchange"
	switch r.PathValue("provider") {
	case "codex":
		if exchange {
			h.handleCodexExchange(w, r)
		} else {
			h.handleCodexRelogin(w, r)
		}
	case "claude":
		if exchange {
			h.handleClaudeExchange(w, r)
		} else {
			h.handleClaudeRelogin(w, r)
		}
	case "antigravity":
		if exchange {
			h.handleAntigravityExchange(w, r)
		} else {
			h.handleAntigravityRelogin(w, r)
		}
	case "zai":
		if r.PathValue("step") == "poll" {
			h.handleZAILoginPoll(w, r)
		} else {
			h.handleZAIRelogin(w, r)
		}
	default:
		httpwire.RespondJSONError(w, http.StatusNotFound, "relogin is not supported for this provider")
	}
}

func (h *proxyRoutes) registerAccountTableRoutes(register httpRouteRegister) {
	register("/api/account-table", h.accountTableRoute(http.MethodGet, h.serveAccounts))
	register("/api/account-table/stats", h.accountTableRoute(http.MethodGet, h.handleAccountTableStats))
	register("/api/account-table/verify", h.accountTableRoute(http.MethodPost, h.handleAccountVerifyBatch))
	register("/api/account-table/{id}/{action}", h.accountTableRoute(http.MethodPost, h.handleAccountTableAction))
	register("/api/account-relogin/{provider}", h.accountTableRoute(http.MethodPost, h.handleAccountRelogin))
	register("/api/account-relogin/{provider}/{step}", h.accountTableRoute(http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
		step := r.PathValue("step")
		if step != "exchange" && !(r.PathValue("provider") == "zai" && step == "poll") {
			httpwire.RespondJSONError(w, http.StatusNotFound, "not found")
			return
		}
		h.handleAccountRelogin(w, r)
	}))
}
