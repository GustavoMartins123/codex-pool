package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestHandlerRefreshersShareTheCoordinator(t *testing.T) {
	rt := &antigravityRuntime{}
	pool := newPoolState(nil, false)
	pool.antigravity = rt
	h := &proxyHandler{pool: pool}

	first, second := h.refresher(), h.refresher()
	if first.coordinator != second.coordinator || first.coordinator != &h.refreshCoordinator {
		t.Fatal("refreshers do not share the handler's refresh coordinator")
	}
	if first.files != rt {
		t.Fatal("refresher does not save accounts through the pool's files")
	}
	if (&proxyHandler{}).refresher().files != nil {
		t.Fatal("refresher without a pool has account files")
	}
}

func TestRefresherWithoutProviderReportsIt(t *testing.T) {
	h := &proxyHandler{registry: NewProviderRegistry(nil, nil, nil)}
	account := &Account{ID: "kimi-1", Type: AccountTypeKimi, RefreshToken: "refresh"}
	err := h.refresher().refresh(context.Background(), account)
	if err == nil || !strings.Contains(err.Error(), "no provider for account type") {
		t.Fatalf("err = %v, want a missing provider error", err)
	}
	if !account.RefreshBlocked {
		t.Fatal("a failed refresh should block further refreshes of the account")
	}
}

func TestUsagePollerSkipsWhileAnotherPollRuns(t *testing.T) {
	// The handler has no config or pool, so a poll that got past the lock
	// would panic.
	h := &proxyHandler{}
	h.usagePollMu.Lock()
	defer h.usagePollMu.Unlock()
	h.usagePoller().poll()
}

func TestAccountApplyRateLimitUsesRetryAfterThenBackoff(t *testing.T) {
	var none *Account
	if wait := none.applyRateLimit(nil, false); wait != 0 {
		t.Fatalf("nil account wait = %s", wait)
	}

	account := &Account{ID: "a"}
	before := time.Now()
	wait := account.applyRateLimit(http.Header{"Retry-After": []string{"30"}}, false)
	if wait != 30*time.Second {
		t.Fatalf("Retry-After wait = %s, want 30s", wait)
	}
	if account.BackoffLevel != 1 {
		t.Fatalf("backoff level = %d, want 1", account.BackoffLevel)
	}
	if account.RateLimitUntil.Before(before.Add(29 * time.Second)) {
		t.Fatalf("rate limit until = %s, want about 30s from now", account.RateLimitUntil)
	}

	until := account.RateLimitUntil
	wait = account.applyRateLimit(nil, true)
	if wait != backoffDuration(1) {
		t.Fatalf("backoff wait = %s, want %s", wait, backoffDuration(1))
	}
	if account.BackoffLevel != 2 {
		t.Fatalf("backoff level = %d, want 2", account.BackoffLevel)
	}
	if !account.RateLimitUntil.Equal(until) {
		t.Fatal("a shorter backoff moved the cooldown earlier")
	}
}

func TestPoolDisableAccountPermanentlyKeepsTheFirstReason(t *testing.T) {
	pool := newPoolState(nil, false)
	account := &Account{ID: "codex-1", Type: AccountTypeCodex}

	pool.disableAccountPermanently(account, "req-1", "upstream token revoked")
	if !account.Disabled || !account.Dead || !account.NeedsLogin {
		t.Fatalf("account = disabled %t, dead %t, needs login %t", account.Disabled, account.Dead, account.NeedsLogin)
	}
	if account.AuthError != "upstream token revoked" || account.Penalty != 100 {
		t.Fatalf("auth error = %q, penalty = %v", account.AuthError, account.Penalty)
	}

	pool.disableAccountPermanently(account, "", "second reason")
	if account.AuthError != "upstream token revoked" {
		t.Fatalf("auth error = %q, want the first reason kept", account.AuthError)
	}
	if account.Penalty != 100 {
		t.Fatalf("penalty = %v, want the retirement penalty applied once", account.Penalty)
	}
}

func TestPoolDisableAccountPermanentlyPenalizesOperatorDisabledAccountOnce(t *testing.T) {
	pool := newPoolState(nil, false)
	account := &Account{ID: "codex-1", Type: AccountTypeCodex, Disabled: true}

	pool.disableAccountPermanently(account, "", "upstream token revoked")
	pool.disableAccountPermanently(account, "", "upstream token revoked")

	if !account.Dead || !account.NeedsLogin || account.Penalty != 100 {
		t.Fatalf("dead=%t needs_login=%t penalty=%v", account.Dead, account.NeedsLogin, account.Penalty)
	}
}
