package main

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

func addSharingPrincipal(t *testing.T, p *PassportStore, id string, kind PrincipalKind, status PrincipalStatus, name string) {
	t.Helper()
	principal := &Principal{ID: id, Kind: kind, Status: status, DisplayName: name, Email: id + "@example.com", CreatedAt: time.Now().UTC()}
	if err := p.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket([]byte(bucketPrincipals)), principal.ID, principal)
	}); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.principals[id] = principal
	p.mu.Unlock()
}

func sharingSession(t *testing.T, p *PassportStore, id string) string {
	t.Helper()
	session, _, err := p.createSession(id)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func TestSharingPeopleListsActiveMembersByName(t *testing.T) {
	p, pool, _ := quotaShareFixture(t)
	addSharingPrincipal(t, p, "mia", PrincipalMember, PrincipalActive, "Mia")
	addSharingPrincipal(t, p, "gus", PrincipalGuest, PrincipalActive, "Gus")
	addSharingPrincipal(t, p, "sam", PrincipalMember, PrincipalSuspended, "Sam")
	h := &proxyHandler{passport: p, pool: pool, cfg: &config{}}

	w := httptest.NewRecorder()
	h.handleSharingPeople(w, passportContributionRequest("GET", "/api/sharing/people", sharingSession(t, p, "mia"), "", nil))
	if w.Code != 200 {
		t.Fatalf("people: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "@example.com") {
		t.Fatal("the people list exposed an email address")
	}
	var people []sharingPersonView
	if err := json.Unmarshal(w.Body.Bytes(), &people); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, person := range people {
		ids[person.ID] = true
	}
	for _, want := range []string{"alice", "bob", "carol", "dave"} {
		if !ids[want] {
			t.Errorf("%s missing from %v", want, ids)
		}
	}
	for _, hidden := range []string{"mia", "gus", "sam"} {
		if ids[hidden] {
			t.Errorf("%s should not be listed", hidden)
		}
	}

	w = httptest.NewRecorder()
	h.handleSharingPeople(w, passportContributionRequest("GET", "/api/sharing/people", sharingSession(t, p, "gus"), "", nil))
	if w.Code != 403 {
		t.Fatalf("guest people list: %d", w.Code)
	}
}

func TestSharedWithMeCountsOnlyTheRecipientsOwnUse(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	addSharingPrincipal(t, p, "alice", PrincipalOperator, PrincipalActive, "Alice")
	createShareGrant(t, p, a, shareGrant("bob-half", "bob", a, 50))
	h := &proxyHandler{passport: p, pool: pool, cfg: &config{}}
	pool.quotaShareCheck("bob", a, "gpt-5.5", time.Now())

	// Bob uses 40% of the week; the owner then uses 30% more outside the
	// pool. The account is at 70%, but Bob has used only 40% of his 50%.
	spend(pool, a, "bob", 1000)
	setWeeklyUsage(a, 0.4, time.Now().Add(72*time.Hour))
	pool.quotaShareCheck("bob", a, "gpt-5.5", time.Now())
	setWeeklyUsage(a, 0.7, time.Now().Add(72*time.Hour))
	requireShareBlocked(t, pool, "bob", a, false)

	w := httptest.NewRecorder()
	h.handleSharedWithMe(w, passportContributionRequest("GET", "/api/me/shared-with-me", sharingSession(t, p, "bob"), "", nil))
	if w.Code != 200 {
		t.Fatalf("shared with me: %d %s", w.Code, w.Body.String())
	}
	var shared []sharedWithMeView
	if err := json.Unmarshal(w.Body.Bytes(), &shared); err != nil {
		t.Fatal(err)
	}
	if len(shared) != 1 || shared[0].OwnerName != "Alice" || shared[0].Provider != AccountTypeCodex || len(shared[0].Usage) != 1 {
		t.Fatalf("shared with me = %+v", shared)
	}
	usage := shared[0].Usage[0]
	if usage.Window != quotaShareWindowWeekly || math.Abs(usage.UsedPercent-40) > 1e-6 || usage.LimitPercent != 50 || math.Abs(usage.AccountUsed-70) > 1e-6 {
		t.Fatalf("usage = %+v, want 40 of 50 with the account at 70", usage)
	}

	// Carol has nothing shared with her.
	w = httptest.NewRecorder()
	h.handleSharedWithMe(w, passportContributionRequest("GET", "/api/me/shared-with-me", sharingSession(t, p, "carol"), "", nil))
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("carol: %d %s", w.Code, w.Body.String())
	}

	// The owner's sharing view names the recipient.
	w = httptest.NewRecorder()
	h.handleAccountSharing(w, passportContributionRequest("GET", "/api/accounts/codex/private/grants", sharingSession(t, p, "alice"), "", nil), a.Type, a.ID, "grants")
	var view accountSharingView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.RecipientNames["bob"] == "" || len(view.QuotaUsage["bob-half"]) != 1 {
		t.Fatalf("owner view = %+v", view)
	}
}

func TestSharedWithMeHidesRevokedShares(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	createShareGrant(t, p, a, shareGrant("bob-half", "bob", a, 50))
	if err := p.revokeAccountGrant("alice", "bob-half", 1); err != nil {
		t.Fatal(err)
	}
	h := &proxyHandler{passport: p, pool: pool, cfg: &config{}}
	w := httptest.NewRecorder()
	h.handleSharedWithMe(w, passportContributionRequest("GET", "/api/me/shared-with-me", sharingSession(t, p, "bob"), "", nil))
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("revoked share still listed: %d %s", w.Code, w.Body.String())
	}
}

func TestMemberSeesSharedAccountsWithoutTheOwnersIdentity(t *testing.T) {
	p, pool, a := quotaShareFixture(t)
	addSharingPrincipal(t, p, "alice", PrincipalOperator, PrincipalActive, "Alice")
	addSharingPrincipal(t, p, "mia", PrincipalMember, PrincipalActive, "Mia")
	addSharingPrincipal(t, p, "noa", PrincipalMember, PrincipalActive, "Noa")
	a.mu.Lock()
	a.Email = "owner@example.com"
	a.mu.Unlock()
	createShareGrant(t, p, a, shareGrant("mia-half", "mia", a, 50))
	h := &proxyHandler{passport: p, pool: pool, cfg: &config{}}

	rows := func(actor string) []map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		h.serveAccounts(rec, contributionRequestActor(httptest.NewRequest("GET", "/admin/accounts", nil), actor))
		if rec.Code != 200 {
			t.Fatalf("%s accounts: %d %s", actor, rec.Code, rec.Body.String())
		}
		if actor != "alice" && strings.Contains(rec.Body.String(), "owner@example.com") {
			t.Fatalf("%s saw the owner's email", actor)
		}
		var out []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	shared := rows("mia")
	if len(shared) != 1 {
		t.Fatalf("mia sees %d accounts, want the one shared with her", len(shared))
	}
	row := shared[0]
	if row["id"] != hashAccountID(a.ID) || row["public_id"] != hashAccountID(a.ID) || row["can_manage"] != false || row["shared_by"] != "Alice" {
		t.Fatalf("shared row = %v", row)
	}
	if got := rows("noa"); len(got) != 0 {
		t.Fatalf("noa sees %d accounts without a share", len(got))
	}
	if owner := rows("alice"); len(owner) == 0 || owner[0]["shared_by"] != nil {
		t.Fatalf("owner rows = %v", owner)
	}
}
