package main

import (
	"encoding/json"
	"errors"
	"go.etcd.io/bbolt"
	"net/http"
	"sort"
	"time"

	"codex-pool-proxy/internal/httpwire"
)

type accountSharingView struct {
	Provider            AccountType    `json:"provider"`
	ID                  string         `json:"id"`
	OwnerID             string         `json:"owner_id"`
	Revision            uint64         `json:"revision"`
	OperatorMayDelegate bool           `json:"operator_may_delegate"`
	Owner               bool           `json:"owner"`
	Grants              []accountGrant `json:"grants"`
	// QuotaShareSupported says whether grants on this account may carry a
	// quota share.
	QuotaShareSupported bool `json:"quota_share_supported"`
	// QuotaUsage lists, per grant with a quota share, how much of each
	// window its recipient has used.
	QuotaUsage map[string][]quotaShareUsageView `json:"quota_usage"`
	// RecipientClients names the client credentials of each recipient with
	// a live grant, for per-client quota limits.
	RecipientClients map[string][]quotaShareClientView `json:"recipient_clients"`
	// RecipientNames names each grant's recipient for the account owner.
	RecipientNames map[string]string `json:"recipient_names"`
}

func (h *proxyHandler) handleAccountSharing(w http.ResponseWriter, r *http.Request, provider AccountType, id, action string) {
	noStore(w)
	if h.passport == nil {
		httpwire.RespondJSONError(w, 503, "account authority unavailable")
		return
	}
	actor, session := h.passport.authenticate(r)
	if actor == nil {
		httpwire.RespondJSONError(w, 401, "authentication required")
		return
	}
	p := h.passport
	if r.Method != http.MethodGet {
		if !passportCSRF(r, session) {
			httpwire.RespondJSONError(w, 403, "invalid CSRF token")
			return
		}
		var err error
		switch {
		case action == "delegation" && r.Method == http.MethodPut:
			var q struct {
				Revision uint64 `json:"revision"`
				Allowed  *bool  `json:"allowed"`
			}
			if decodeGovernanceJSON(w, r, &q) != nil || q.Allowed == nil {
				httpwire.RespondJSONError(w, 400, "invalid delegation request")
				return
			}
			err = p.setAccountDelegation(actor.ID, provider, id, q.Revision, *q.Allowed)
		case action == "grants" && (r.Method == http.MethodPost || r.Method == http.MethodPut):
			var q struct {
				Revision      uint64             `json:"revision"`
				GrantRevision uint64             `json:"grant_revision,omitempty"`
				ID            string             `json:"id"`
				RecipientID   string             `json:"recipient_id"`
				Models        []string           `json:"models"`
				Budget        PolicyLimits       `json:"budget"`
				QuotaShare    *accountQuotaShare `json:"quota_share"`
				ExpiresAt     time.Time          `json:"expires_at"`
				Reason        string             `json:"reason"`
			}
			if decodeGovernanceJSON(w, r, &q) != nil {
				httpwire.RespondJSONError(w, 400, "invalid grant request")
				return
			}
			draft := accountGrant{ID: q.ID, Provider: provider, AccountID: id, RecipientID: q.RecipientID, Models: q.Models, Budget: q.Budget, QuotaShare: q.QuotaShare, ExpiresAt: q.ExpiresAt, Reason: q.Reason}
			if r.Method == http.MethodPut {
				_, err = p.updateAccountGrant(actor.ID, q.Revision, q.GrantRevision, draft)
			} else {
				_, err = p.createAccountGrant(actor.ID, q.Revision, draft)
			}
		default:
			http.Error(w, "method not allowed", 405)
			return
		}
		if err != nil {
			respondPolicyError(w, err)
			return
		}
	}
	var resource *accountResource
	var grants []accountGrant
	if err := p.db.View(func(tx *bbolt.Tx) error {
		var err error
		resource, err = readAccountResource(tx.Bucket([]byte(bucketAccountResources)), provider, id)
		if err != nil {
			return err
		}
		grants, err = accountGrantsByResource(tx, provider, id, "")
		return err
	}); err != nil {
		httpwire.RespondJSONError(w, 503, "sharing unavailable")
		return
	}
	if !p.canDelegate(actor.ID, resource) && actor.ID != resource.OwnerID {
		httpwire.RespondJSONError(w, 403, "account delegation denied")
		return
	}
	visible := []accountGrant{}
	for _, g := range grants {
		if g.Provider == provider && g.AccountID == id {
			visible = append(visible, g)
		}
	}
	view := accountSharingView{Provider: provider, ID: id, OwnerID: resource.OwnerID, Revision: resource.Revision, OperatorMayDelegate: resource.OperatorMayDelegate, Owner: actor.ID == resource.OwnerID, Grants: visible, QuotaShareSupported: quotaShareProviderSupported(provider)}
	view.QuotaUsage, view.RecipientClients = h.quotaShareSharingDetails(provider, id, visible, time.Now())
	view.RecipientNames = map[string]string{}
	for _, g := range visible {
		if recipient := p.principal(g.RecipientID); recipient != nil {
			view.RecipientNames[g.RecipientID] = sharingPersonName(recipient)
		}
	}
	httpwire.RespondJSON(w, view)
}

func (h *proxyHandler) handleGrantRevoke(w http.ResponseWriter, r *http.Request, id string) {
	noStore(w)
	if h.passport == nil {
		httpwire.RespondJSONError(w, 503, "account authority unavailable")
		return
	}
	actor, session := h.passport.authenticate(r)
	if actor == nil {
		httpwire.RespondJSONError(w, 401, "authentication required")
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", 405)
		return
	}
	if !passportCSRF(r, session) {
		httpwire.RespondJSONError(w, 403, "invalid CSRF token")
		return
	}
	var q struct {
		Revision uint64 `json:"revision"`
	}
	if decodeGovernanceJSON(w, r, &q) != nil {
		httpwire.RespondJSONError(w, 400, "invalid revoke request")
		return
	}
	if err := h.passport.revokeAccountGrant(actor.ID, id, q.Revision); err != nil {
		respondPolicyError(w, err)
		return
	}
	httpwire.RespondJSON(w, map[string]any{"id": id, "revoked": true})
}

func (h *proxyHandler) handleShareableAccounts(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	actor, _, ok := h.passport.requireOperator(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	resources := []accountResource{}
	if err := h.passport.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucketAccountResources))
		if b == nil {
			return errors.New("account authority unavailable")
		}
		return b.ForEach(func(_, v []byte) error {
			var r accountResource
			if err := json.Unmarshal(v, &r); err != nil {
				return err
			}
			canonical, err := readAccountResource(b, r.Provider, r.ID)
			if err != nil {
				return err
			}
			resources = append(resources, *canonical)
			return nil
		})
	}); err != nil {
		httpwire.RespondJSONError(w, 503, "account resources unavailable")
		return
	}
	views := []map[string]any{}
	for _, r := range resources {
		if r.Status == "active" && r.WithdrawnAt == nil && h.passport.canDelegate(actor.ID, &r) {
			views = append(views, map[string]any{"id": r.ID, "provider": r.Provider, "owner_id": r.OwnerID})
		}
	}
	sort.Slice(views, func(i, j int) bool { return views[i]["id"].(string) < views[j]["id"].(string) })
	httpwire.RespondJSON(w, views)
}

// quotaShareUsageView is one window of a grant recipient's quota share.
type quotaShareUsageView struct {
	Family       string             `json:"family,omitempty"`
	Window       string             `json:"window"`
	UsedPercent  float64            `json:"used_percent"`
	LimitPercent float64            `json:"limit_percent,omitempty"`
	AccountUsed  float64            `json:"account_used_percent"`
	ResetAt      *time.Time         `json:"reset_at,omitempty"`
	Clients      map[string]float64 `json:"clients,omitempty"`
}

type quotaShareClientView struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// quotaShareSharingDetails reports each quota share's usage on an account
// and the client credentials its recipients may be limited by.
func (h *proxyHandler) quotaShareSharingDetails(provider AccountType, accountID string, grants []accountGrant, now time.Time) (map[string][]quotaShareUsageView, map[string][]quotaShareClientView) {
	usage := map[string][]quotaShareUsageView{}
	clients := map[string][]quotaShareClientView{}
	if h.passport == nil || !quotaShareProviderSupported(provider) {
		return usage, clients
	}
	h.passport.mu.RLock()
	for _, g := range grants {
		if g.RevokedAt != nil || !g.ExpiresAt.After(now) {
			continue
		}
		if _, done := clients[g.RecipientID]; done {
			continue
		}
		list := []quotaShareClientView{}
		for _, c := range h.passport.clients {
			if c.PrincipalID == g.RecipientID && c.Status != "revoked" {
				list = append(list, quotaShareClientView{ID: c.ID, Label: c.Label})
			}
		}
		sort.Slice(list, func(i, j int) bool {
			return list[i].Label < list[j].Label || list[i].Label == list[j].Label && list[i].ID < list[j].ID
		})
		clients[g.RecipientID] = list
	}
	h.passport.mu.RUnlock()
	if h.pool == nil || h.passport.quotaShares == nil {
		return usage, clients
	}
	var account *Account
	for _, a := range h.pool.allAccounts() {
		if a.Type == provider && a.ID == accountID {
			account = a
			break
		}
	}
	if account == nil {
		return usage, clients
	}
	for _, g := range grants {
		if quotaShareGrantLive(g, now) {
			usage[g.ID] = h.quotaShareUsage(account, g, clients[g.RecipientID], now)
		}
	}
	return usage, clients
}

// quotaShareUsage reports how much of each window a grant's recipient has
// used on an account, split by the given client credentials.
func (h *proxyHandler) quotaShareUsage(account *Account, g accountGrant, clients []quotaShareClientView, now time.Time) []quotaShareUsageView {
	views := []quotaShareUsageView{}
	if h.pool == nil || h.passport == nil || h.passport.quotaShares == nil || g.QuotaShare == nil {
		return views
	}
	for _, family := range quotaShareFamilies(account.Type) {
		if !grantCoversQuotaFamily(g, family) {
			continue
		}
		readings := h.pool.quotaShareReadings(account, family)
		h.passport.quotaShares.observe(readings, now)
		for _, r := range readings {
			st := h.passport.quotaShares.snapshot(r.Key)
			view := quotaShareUsageView{Family: family, Window: r.Window, UsedPercent: st.principalUsed(g.RecipientID), LimitPercent: g.QuotaShare.limit().percent(r.Window), AccountUsed: st.totalUsed()}
			if !r.ResetAt.IsZero() {
				reset := r.ResetAt
				view.ResetAt = &reset
			}
			for _, c := range clients {
				if used := st.partyUsed(quotaShareParty(g.RecipientID, c.ID)); used > 0 {
					if view.Clients == nil {
						view.Clients = map[string]float64{}
					}
					view.Clients[c.ID] = used
				}
			}
			views = append(views, view)
		}
	}
	return views
}
