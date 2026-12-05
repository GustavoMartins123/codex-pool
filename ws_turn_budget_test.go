package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"go.etcd.io/bbolt"
)

func TestPolicyAdmissionChargeRequestCountsEveryScope(t *testing.T) {
	p, client := testPolicyPassport(t)
	setPrincipalBudget(t, p, "policy-user", PolicyLimits{DailyRequests: 2})
	now := time.Now().UTC()
	a, err := p.beginPolicyRequest("policy-user", client.ID, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	if err := a.chargeRequest(now); err != nil {
		t.Fatalf("second request within the budget was refused: %v", err)
	}
	requirePolicyCode(t, a.chargeRequest(now), "policy_daily_requests_exceeded")
	_, dayKey, _ := policyUsageKeys("principal:policy-user", now)
	_, clientDayKey, _ := policyUsageKeys(client.ID, now)
	if err := p.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucketPassportPolicyUsage))
		for _, key := range []string{dayKey, clientDayKey} {
			counter, err := readPolicyCounter(b, key)
			if err != nil {
				return err
			}
			if counter.Requests != 2 {
				return fmt.Errorf("%s counted %d requests, want 2", key, counter.Requests)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if p.policyInflight["principal:policy-user"] != 1 {
		t.Fatalf("charged requests took concurrency slots: %d", p.policyInflight["principal:policy-user"])
	}
}

func TestReadOnlyAdmissionChargesNothing(t *testing.T) {
	var a *policyAdmission
	if err := a.chargeRequest(time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := (&policyAdmission{readOnly: true, holds: []policyBudgetHold{{Scope: "x"}}}).chargeRequest(time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestWebSocketTurnsCountAgainstTheRequestBudget(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "test-secret")

	var served atomic.Int32
	upstream := newFakeCodexUpstream(t)
	upstream.on("acct_budget", func(ctx context.Context, conn *websocket.Conn) {
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
			n := served.Add(1)
			writeFrames(ctx, conn, []string{
				fmt.Sprintf(`{"type":"response.created","response":{"id":"resp_%d","status":"in_progress"}}`, n),
				fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","status":"completed"}}`, n),
			})
		}
	})
	upURL, _ := url.Parse(upstream.server.URL)
	account := &Account{Type: AccountTypeCodex, ID: "budget", AccessToken: "budget-token", codex: codexAccountState{AccountID: "acct_budget"}, PlanType: "pro"}
	fx := newCodexProxyFixture(t, upURL, []*Account{account})

	// The upgrade request counts as the first request; the daily budget
	// leaves room for one more turn.
	testPoolCredentialMu.Lock()
	_, err := testPoolFixtureClientIDLocked(fx.handler, "ws-budget-user")
	testPoolCredentialMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	setPrincipalBudget(t, fx.handler.passport, "ws-budget-user", PolicyLimits{DailyRequests: 2})

	conn := dialClientWS(t, fx, http.Header{
		"Authorization": []string{"Bearer " + generateClaudePoolToken("test-secret", "ws-budget-user")},
		"session_id":    []string{"conv-budget"},
	})
	send := func() {
		t.Helper()
		if err := conn.Write(context.Background(), websocket.MessageText, []byte(capacityRequest)); err != nil {
			t.Fatalf("client write: %v", err)
		}
	}
	for want := 1; want <= 2; want++ {
		send()
		mustReadUntil(t, conn, fmt.Sprintf(`"resp_%d","status":"completed"`, want), 5*time.Second)
	}
	for i := 0; i < 2; i++ {
		send()
		frames := strings.Join(mustReadUntil(t, conn, "policy_daily_requests_exceeded", 5*time.Second), "\n")
		if !strings.Contains(frames, `"status":429`) {
			t.Fatalf("refused turn frame: %s", frames)
		}
	}
	if got := served.Load(); got != 2 {
		t.Fatalf("upstream served %d turns, want 2", got)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
	waitForZeroInflight(t, fx.handler, []*Account{account})
}
