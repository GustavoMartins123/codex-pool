package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"codex-pool-proxy/internal/httpwire"
)

// validPlanSharing reports whether an account of the provider can hold its
// plan that way. "" is the account's own plan. "family" is a Google One
// family member: Google reports the family's plan (g1-ultra-tier) for every
// member without saying who pays for it, so the operator records it.
func validPlanSharing(provider AccountType, sharing string) bool {
	switch sharing {
	case "":
		return true
	case "family":
		return provider == AccountTypeAntigravity
	default:
		return false
	}
}

// setAccountPlanSharing records how the account holds its plan. The body is
// {"sharing": "family"} or {"sharing": ""} for the account's own plan.
func (h *proxyHandler) setAccountPlanSharing(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Sharing *string `json:"sharing"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil || body.Sharing == nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, `send {"sharing": "family"} or {"sharing": ""}`)
		return
	}
	account := h.pool.account(id)
	if account == nil {
		httpwire.RespondJSONError(w, http.StatusNotFound, "account not found")
		return
	}
	sharing := *body.Sharing
	if !validPlanSharing(account.Type, sharing) {
		httpwire.RespondJSONError(w, http.StatusBadRequest, fmt.Sprintf("plan sharing %q is not available for %s accounts", sharing, account.Type))
		return
	}
	account.mu.Lock()
	previous := account.PlanSharing
	account.PlanSharing = sharing
	account.mu.Unlock()
	if previous != sharing {
		if err := saveAccount(h.pool.antigravity, account); err != nil {
			account.mu.Lock()
			account.PlanSharing = previous
			account.mu.Unlock()
			httpwire.RespondJSONError(w, http.StatusInternalServerError, "could not save the account")
			return
		}
	}
	detail := sharing
	if detail == "" {
		detail = "own"
	}
	h.recordAdminAudit(r, "account.plan_sharing", id, detail)
	httpwire.RespondJSON(w, map[string]string{"account_id": id, "plan_sharing": sharing})
}
