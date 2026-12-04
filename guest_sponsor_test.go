package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"codex-pool-proxy/internal/poolid"
)

func TestGuestPassesFollowSponsorStatus(t *testing.T) {
	p, operator := testPassportWithOperator(t)
	member := insertTestPrincipal(t, p, "sponsor-member", PrincipalMember, "sponsor", "sponsor@example.com")
	expires := time.Now().Add(24 * time.Hour)
	guest, _, client, joinToken, err := p.createGuest(member.ID, "friend", "Friend", &expires)
	if err != nil {
		t.Fatal(err)
	}
	benched, _, _, _, err := p.createGuest(member.ID, "benched friend", "Benched", &expires)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.setPrincipalStatus(operator.ID, benched.ID, PrincipalSuspended); err != nil {
		t.Fatal(err)
	}
	identity := poolid.Join(guest.ID, client.ID)
	_, session, _, err := p.redeemJoin(joinToken)
	if err != nil {
		t.Fatal(err)
	}
	sessionRequest := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	sessionRequest.AddCookie(&http.Cookie{Name: "pool_session", Value: session})
	usable := func() (credential, browser, join bool) {
		_, _, credential = p.credentialState(identity)
		viewer, _ := p.authenticate(sessionRequest)
		_, _, _, joinErr := p.redeemJoin(joinToken)
		return credential, viewer != nil, joinErr == nil
	}

	if credential, browser, join := usable(); !credential || !browser || !join {
		t.Fatalf("active sponsor: credential=%v browser=%v join=%v, want all usable", credential, browser, join)
	}
	if _, err := p.setPrincipalStatus(operator.ID, member.ID, PrincipalSuspended); err != nil {
		t.Fatal(err)
	}
	if credential, browser, join := usable(); credential || browser || join {
		t.Fatalf("suspended sponsor: credential=%v browser=%v join=%v, want none usable", credential, browser, join)
	}
	if _, err := p.setPrincipalStatus(operator.ID, member.ID, PrincipalActive); err != nil {
		t.Fatal(err)
	}
	if credential, browser, join := usable(); !credential || !browser || !join {
		t.Fatalf("reactivated sponsor: credential=%v browser=%v join=%v, want all usable", credential, browser, join)
	}
	if got := p.principal(benched.ID); got == nil || got.Status != PrincipalSuspended {
		t.Fatal("reactivating the sponsor revived an individually suspended guest pass")
	}
}

func TestMemberGuestPassesAreBounded(t *testing.T) {
	passport, alpha, _ := newPassportWithTwoMembers(t)
	now := time.Now()
	soon, tooLate := now.Add(24*time.Hour), now.Add(maxGuestPassLifetime+time.Hour)
	if _, _, _, _, err := passport.createGuest(alpha.ID, "forever", "F", nil); err == nil {
		t.Fatal("member created a pass without expiry")
	}
	if _, _, _, _, err := passport.createGuest(alpha.ID, "too long", "L", &tooLate); err == nil {
		t.Fatal("member created a pass beyond the maximum lifetime")
	}
	var first *Principal
	for i := 0; i < maxActiveGuestPassesPerMember; i++ {
		guest, _, _, _, err := passport.createGuest(alpha.ID, "friend", "F", &soon)
		if err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
		if first == nil {
			first = guest
		}
	}
	if _, _, _, _, err := passport.createGuest(alpha.ID, "one too many", "M", &soon); err == nil {
		t.Fatal("member exceeded the active pass cap")
	}
	if _, err := passport.updateGuestPass(alpha, first.ID, "friend", "F", nil); err == nil {
		t.Fatal("member removed a pass expiry")
	}
	if _, err := passport.setGuestPassStatus(alpha, first.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := passport.createGuest(alpha.ID, "replacement", "R", &soon); err != nil {
		t.Fatalf("revoking a pass did not free a slot: %v", err)
	}
	if _, err := passport.setGuestPassStatus(alpha, first.ID, true); err == nil {
		t.Fatal("restoring a pass exceeded the active pass cap")
	}
	operator := insertTestPrincipal(t, passport, "pass-operator", PrincipalOperator, "passop", "passop@example.com")
	if _, _, _, _, err := passport.createGuest(operator.ID, "operator guest", "O", nil); err != nil {
		t.Fatalf("operator passes must stay unbounded: %v", err)
	}
}

func TestUpdatingAnExpiredGuestPassRespectsTheCap(t *testing.T) {
	passport, alpha, _ := newPassportWithTwoMembers(t)
	soon := time.Now().Add(24 * time.Hour)
	expire := func(id string) {
		t.Helper()
		past := time.Now().Add(-time.Hour)
		passport.mu.Lock()
		expired := *passport.principals[id]
		expired.ExpiresAt = &past
		passport.principals[id] = &expired
		passport.mu.Unlock()
	}
	var old []*Principal
	for i := 0; i < maxActiveGuestPassesPerMember; i++ {
		guest, _, _, _, err := passport.createGuest(alpha.ID, "first wave", "F", &soon)
		if err != nil {
			t.Fatalf("first wave %d: %v", i, err)
		}
		old = append(old, guest)
	}
	for _, guest := range old {
		expire(guest.ID)
	}
	var current []*Principal
	for i := 0; i < maxActiveGuestPassesPerMember; i++ {
		guest, _, _, _, err := passport.createGuest(alpha.ID, "second wave", "S", &soon)
		if err != nil {
			t.Fatalf("expired passes still held slots: %v", err)
		}
		current = append(current, guest)
	}

	if _, err := passport.updateGuestPass(alpha, old[0].ID, "first wave", "F", &soon); err == nil {
		t.Fatal("extending an expired pass revived it beyond the active cap")
	}
	if got := passport.principal(old[0].ID).ExpiresAt; got == nil || got.After(time.Now()) {
		t.Fatalf("refused update still changed the expiry to %v", got)
	}
	// Editing a pass that is already counted never needs a free slot.
	later := soon.Add(time.Hour)
	if _, err := passport.updateGuestPass(alpha, current[0].ID, "second wave", "S", &later); err != nil {
		t.Fatalf("editing an active pass at the cap: %v", err)
	}
	// Once a slot frees up, the expired pass can be extended again.
	if _, err := passport.setGuestPassStatus(alpha, current[1].ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := passport.updateGuestPass(alpha, old[0].ID, "first wave", "F", &soon); err != nil {
		t.Fatalf("extending an expired pass with a free slot: %v", err)
	}
}

func TestGuestInheritsSponsorModelAndProviderPolicy(t *testing.T) {
	passport, alpha, _ := newPassportWithTwoMembers(t)
	soon := time.Now().Add(24 * time.Hour)
	guest, _, _, _, err := passport.createGuest(alpha.ID, "friend", "F", &soon)
	if err != nil {
		t.Fatal(err)
	}
	passport.mu.Lock()
	restricted := *passport.principals[alpha.ID]
	restricted.Policy = ClientPolicy{Models: PolicySelector{Allow: []string{"gpt-5.5"}}, Providers: PolicySelector{Deny: []string{"claude"}}}
	passport.principals[alpha.ID] = &restricted
	passport.mu.Unlock()

	_, policy, _, err := passport.evaluateClientPolicy(guest.ID, "", map[string]ClientPolicy{"role:member": {Models: PolicySelector{Deny: []string{"gpt-5.6-sol"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if !policyAllows(policy.Models, "gpt-5.5") {
		t.Fatal("guest lost a model its sponsor may use")
	}
	if policyAllows(policy.Models, "claude-opus-5-5") {
		t.Fatal("guest reached a model its sponsor is restricted from")
	}
	if policyAllows(policy.Providers, "claude") {
		t.Fatal("guest reached a provider its sponsor is denied")
	}
	if policyAllows(policy.Models, "gpt-6-luna") {
		t.Fatal("guest escaped the sponsor's model allow list")
	}

	// The sponsor's role restrictions follow the guest too.
	passport.mu.Lock()
	open := *passport.principals[alpha.ID]
	open.Policy = ClientPolicy{}
	passport.principals[alpha.ID] = &open
	passport.mu.Unlock()
	_, policy, _, err = passport.evaluateClientPolicy(guest.ID, "", map[string]ClientPolicy{"role:member": {Models: PolicySelector{Deny: []string{"gpt-5.6-sol"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if policyAllows(policy.Models, "gpt-5.6-sol") {
		t.Fatal("guest escaped its sponsor's role policy")
	}
	if !policyAllows(policy.Models, "gpt-5.5") {
		t.Fatal("unrestricted sponsor still limited the guest")
	}
}
