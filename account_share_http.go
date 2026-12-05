package main

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"go.etcd.io/bbolt"

	"codex-pool-proxy/internal/httpwire"
)

// sharingPersonView names a principal an account owner may share with. It
// carries no contact details: owners pick people by the name they chose.
type sharingPersonView struct {
	ID   string        `json:"id"`
	Name string        `json:"name"`
	Kind PrincipalKind `json:"kind"`
}

func sharingPersonName(p *Principal) string {
	for _, name := range []string{p.DisplayName, p.Username} {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	return "Member " + shortSharingID(p.ID)
}

func shortSharingID(id string) string {
	if len(id) > 8 {
		return id[len(id)-8:]
	}
	return id
}

func sharingPrincipalUsable(p *Principal, now time.Time) bool {
	return p != nil && p.Status == PrincipalActive && (p.ExpiresAt == nil || p.ExpiresAt.After(now)) && (p.Kind == PrincipalMember || p.Kind == PrincipalOperator)
}

// handleSharingPeople lists the members and operators an account owner can
// share an account with.
func (h *proxyHandler) handleSharingPeople(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if h.passport == nil {
		httpwire.RespondJSONError(w, 503, "account authority unavailable")
		return
	}
	actor, _, ok := h.passport.requireMember(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		httpwire.RespondJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	now := time.Now()
	people := []sharingPersonView{}
	h.passport.mu.RLock()
	for _, p := range h.passport.principals {
		if p.ID != actor.ID && sharingPrincipalUsable(p, now) {
			people = append(people, sharingPersonView{ID: p.ID, Name: sharingPersonName(p), Kind: p.Kind})
		}
	}
	h.passport.mu.RUnlock()
	sort.Slice(people, func(i, j int) bool {
		a, b := strings.ToLower(people[i].Name), strings.ToLower(people[j].Name)
		return a < b || a == b && people[i].ID < people[j].ID
	})
	httpwire.RespondJSON(w, people)
}

// sharedWithMeView is one account someone shares with the caller, with the
// caller's own use of each quota window.
type sharedWithMeView struct {
	GrantID  string      `json:"grant_id"`
	Provider AccountType `json:"provider"`
	// AccountID is the account's public ID, as the account table shows it
	// to people who do not manage the account.
	AccountID  string                `json:"account_id"`
	OwnerName  string                `json:"owner_name"`
	PlanType   string                `json:"plan_type,omitempty"`
	QuotaShare *accountQuotaShare    `json:"quota_share,omitempty"`
	ExpiresAt  time.Time             `json:"expires_at"`
	Usage      []quotaShareUsageView `json:"usage"`
}

// handleSharedWithMe lists the accounts other people share with the caller.
func (h *proxyHandler) handleSharedWithMe(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if h.passport == nil {
		httpwire.RespondJSONError(w, 503, "account authority unavailable")
		return
	}
	actor, _, ok := h.passport.requireMember(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		httpwire.RespondJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	now := time.Now()
	type shared struct {
		grant    accountGrant
		resource accountResource
	}
	var found []shared
	if err := h.passport.db.View(func(tx *bbolt.Tx) error {
		grants, err := readAccountGrants(tx.Bucket([]byte(bucketAccountGrants)))
		if err != nil {
			return err
		}
		resources := tx.Bucket([]byte(bucketAccountResources))
		for _, g := range grants {
			if g.RecipientID != actor.ID || g.RevokedAt != nil || !g.ExpiresAt.After(now) {
				continue
			}
			resource, err := readAccountResource(resources, g.Provider, g.AccountID)
			if err != nil {
				continue
			}
			if grantUsable(tx, g, resource, actor.ID, now) {
				found = append(found, shared{grant: g, resource: *resource})
			}
		}
		return nil
	}); err != nil {
		httpwire.RespondJSONError(w, 503, "sharing unavailable")
		return
	}
	accounts := map[string]*Account{}
	if h.pool != nil {
		for _, a := range h.pool.allAccounts() {
			accounts[resourceKey(a.Type, a.ID)] = a
		}
	}
	views := []sharedWithMeView{}
	for _, s := range found {
		view := sharedWithMeView{GrantID: s.grant.ID, Provider: s.grant.Provider, AccountID: hashAccountID(s.grant.AccountID), OwnerName: "Pool", QuotaShare: s.grant.QuotaShare, ExpiresAt: s.grant.ExpiresAt, Usage: []quotaShareUsageView{}}
		if owner := h.passport.principal(s.resource.OwnerID); owner != nil {
			view.OwnerName = sharingPersonName(owner)
		}
		if a := accounts[resourceKey(s.grant.Provider, s.grant.AccountID)]; a != nil {
			a.mu.Lock()
			view.PlanType = a.PlanType
			a.mu.Unlock()
			if s.grant.QuotaShare != nil {
				view.Usage = h.quotaShareUsage(a, s.grant, nil, now)
			}
		}
		views = append(views, view)
	}
	sort.Slice(views, func(i, j int) bool {
		if views[i].OwnerName != views[j].OwnerName {
			return views[i].OwnerName < views[j].OwnerName
		}
		return views[i].GrantID < views[j].GrantID
	})
	httpwire.RespondJSON(w, views)
}
