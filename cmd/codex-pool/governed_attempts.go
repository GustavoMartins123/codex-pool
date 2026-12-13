package main

import (
	"context"
	"errors"
	"net/http"
)

// governedAttempts applies account governance (grant request budgets, account
// concurrency, pins) to provider handlers that run their own retry loop
// instead of going through proxyAttempt, such as Antigravity and AI Studio.
// Each attempt holds one account slot; moving to the next account releases
// the previous one, and finish releases whatever is left.
type governedAttempts struct {
	h       *proxyHandler
	r       *http.Request
	userID  string
	pinKey  string
	model   string
	release func()
	owned   *grantRequestState
}

// beginGovernedAttempts returns the request to use for the loop, carrying a
// grant request state so a grant is charged once per request, not per retry.
func (h *proxyHandler) beginGovernedAttempts(r *http.Request, userID, conversationID, model string) (*governedAttempts, *http.Request) {
	g := &governedAttempts{h: h, userID: userID, pinKey: conversationPinKey(userID, conversationID), model: model}
	if state, _ := r.Context().Value(grantRequestContextKey{}).(*grantRequestState); state == nil {
		g.owned = newGrantRequestState()
		r = r.WithContext(context.WithValue(r.Context(), grantRequestContextKey{}, g.owned))
	}
	g.r = r
	return g, r
}

// acquire releases the previous attempt and admits account for this one. The
// returned context carries the grant admission for the upstream call.
func (g *governedAttempts) acquire(account *Account) (context.Context, error) {
	g.releaseAttempt()
	prepared, release, err := g.h.acquireGovernedAccount(g.r, g.userID, g.pinKey, account, g.model)
	if err != nil {
		return nil, err
	}
	g.release = release
	return prepared.Context(), nil
}

func (g *governedAttempts) releaseAttempt() {
	if g.release != nil {
		g.release()
		g.release = nil
	}
}

func (g *governedAttempts) finish() {
	g.releaseAttempt()
	if g.owned != nil {
		g.owned.Release()
	}
}

// governanceRefusal reports the policy error when governance, not the
// upstream, is why no account could serve the request.
func governanceRefusal(err error) (*policyError, bool) {
	var blocked *policyError
	if errors.As(err, &blocked) {
		return blocked, true
	}
	return nil, false
}
