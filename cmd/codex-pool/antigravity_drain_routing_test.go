package main

import (
	"slices"
	"testing"
	"time"

	"codex-pool-proxy/internal/routing"
)

func makeDrainTestAntigravityAccount(rt *antigravityRuntime, id, plan string, remaining float64, lastUsed time.Time, now time.Time) *Account {
	rem := remaining
	snap := AntigravityAccountSnapshot{
		FetchedAt: now,
		Models: map[string]AntigravityModelInfo{
			"gemini-3.8-flash-high": {
				ID:    "gemini-3.8-flash-high",
				Quota: AntigravityQuotaInfo{RemainingFraction: &rem, ResetTime: now.Add(3 * time.Hour)},
			},
		},
		QuotaSummary: &AntigravityQuotaSummary{
			FetchedAt: now,
			Buckets: []AntigravityQuotaBucket{
				{BucketID: "gemini-5h", Window: "5h", RemainingFraction: &rem, ResetTime: now.Add(3 * time.Hour)},
				{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: &rem, ResetTime: now.Add(5 * 24 * time.Hour)},
			},
		},
	}
	rt.models.ReplaceAccount(id, snap)
	return &Account{
		Type:        AccountTypeAntigravity,
		ID:          id,
		AccessToken: "tok-" + id,
		PlanType:    plan,
		ExpiresAt:   now.Add(time.Hour),
		LastUsed:    lastUsed,
		Usage:       extractAntigravityAccountUsage(snap),
		google:      googleAccountState{ProjectID: "proj-" + id, ModelRateLimits: map[string]time.Time{}},
	}
}

func TestAntigravityDrainsSingleActiveAccountAcrossConversations(t *testing.T) {
	for _, profile := range []RoutingProfile{RoutingBalanced, RoutingLegacy} {
		t.Run(string(profile), func(t *testing.T) {
			now := time.Now().UTC()
			rt := newAntigravityRuntime()
			active := makeDrainTestAntigravityAccount(rt, "ag-a", "g1-pro-tier", 0.30, now.Add(-2*time.Minute), now)
			dormantB := makeDrainTestAntigravityAccount(rt, "ag-b", "g1-pro-tier", 1.0, time.Time{}, now)
			dormantC := makeDrainTestAntigravityAccount(rt, "ag-c", "g1-pro-tier", 1.0, time.Time{}, now)

			pool := newPoolState([]*Account{dormantB, active, dormantC}, false)
			pool.antigravity = rt

			for _, convID := range []string{"conv-1", "conv-2", "conv-3"} {
				decision := pool.selectRoute(routing.Request{
					Mode:           routing.MatchModelFamily,
					Provider:       string(AccountTypeAntigravity),
					ConversationID: convID,
					Model:          "gemini-3.8-flash-high",
					Profile:        string(profile),
					Trace:          true,
				})
				if decision.Account != active {
					t.Fatalf("conv %s selected %v, want active account %s", convID, decision.Account, active.ID)
				}
				if profile == RoutingBalanced && !slices.Contains(decision.Reasons, "active_account_drain") {
					t.Fatalf("expected active_account_drain reason for %s, got %v", convID, decision.Reasons)
				}
			}
		})
	}
}

func TestAntigravityRotatesWhenActiveAccountExhaustsAndDoesNotPingPong(t *testing.T) {
	for _, profile := range []RoutingProfile{RoutingBalanced, RoutingLegacy} {
		t.Run(string(profile), func(t *testing.T) {
			now := time.Now().UTC()
			rt := newAntigravityRuntime()
			first := makeDrainTestAntigravityAccount(rt, "ag-a", "g1-pro-tier", 0.0, now.Add(-10*time.Minute), now)
			second := makeDrainTestAntigravityAccount(rt, "ag-b", "g1-pro-tier", 0.90, time.Time{}, now)
			third := makeDrainTestAntigravityAccount(rt, "ag-c", "g1-pro-tier", 0.50, time.Time{}, now)

			pool := newPoolState([]*Account{first, third, second}, false)
			pool.antigravity = rt

			// Exhausted ag-a is skipped; highest-scoring dormant account ag-b takes over.
			decision := pool.selectRoute(routing.Request{
				Mode:           routing.MatchModelFamily,
				Provider:       string(AccountTypeAntigravity),
				ConversationID: "conv-rotate",
				Model:          "gemini-3.8-flash-high",
				Profile:        string(profile),
			})
			if decision.Account != second {
				t.Fatalf("rotation selected %v, want %s", decision.Account, second.ID)
			}
			recordAntigravityAccountUsed(second, now)

			// Even once ag-a refills to 100%, new conversations keep draining ag-b (newer LastUsed).
			full := 1.0
			refilled := AntigravityAccountSnapshot{
				FetchedAt: now,
				Models: map[string]AntigravityModelInfo{
					"gemini-3.8-flash-high": {ID: "gemini-3.8-flash-high", Quota: AntigravityQuotaInfo{RemainingFraction: &full}},
				},
				QuotaSummary: &AntigravityQuotaSummary{
					FetchedAt: now,
					Buckets: []AntigravityQuotaBucket{
						{BucketID: "gemini-5h", Window: "5h", RemainingFraction: &full, ResetTime: now.Add(5 * time.Hour)},
						{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: &full, ResetTime: now.Add(5 * 24 * time.Hour)},
					},
				},
			}
			rt.models.ReplaceAccount(first.ID, refilled)
			first.Usage = extractAntigravityAccountUsage(refilled)

			next := pool.selectRoute(routing.Request{
				Mode:           routing.MatchModelFamily,
				Provider:       string(AccountTypeAntigravity),
				ConversationID: "conv-stay-on-b",
				Model:          "gemini-3.8-flash-high",
				Profile:        string(profile),
			})
			if next.Account != second {
				t.Fatalf("after ag-a refilled, selected %v, want to keep draining %s", next.Account, second.ID)
			}
		})
	}
}

func TestAntigravityPaidTierBeatsRecentlyUsedFreeAccount(t *testing.T) {
	for _, profile := range []RoutingProfile{RoutingBalanced, RoutingLegacy} {
		t.Run(string(profile), func(t *testing.T) {
			now := time.Now().UTC()
			rt := newAntigravityRuntime()
			freeActive := makeDrainTestAntigravityAccount(rt, "ag-free", "free-tier", 1.0, now.Add(-time.Minute), now)
			paidDormant := makeDrainTestAntigravityAccount(rt, "ag-pro", "g1-pro-tier", 0.40, time.Time{}, now)

			pool := newPoolState([]*Account{freeActive, paidDormant}, false)
			pool.antigravity = rt

			decision := pool.selectRoute(routing.Request{
				Mode:           routing.MatchModelFamily,
				Provider:       string(AccountTypeAntigravity),
				ConversationID: "conv-tier",
				Model:          "gemini-3.8-flash-high",
				Profile:        string(profile),
			})
			if decision.Account != paidDormant {
				t.Fatalf("selected %v, want paid account %s over free account %s", decision.Account, paidDormant.ID, freeActive.ID)
			}
		})
	}
}

func TestAntigravityDegradedOrStaleActiveAccountRotatesToHealthyDormant(t *testing.T) {
	for _, profile := range []RoutingProfile{RoutingBalanced, RoutingLegacy} {
		t.Run(string(profile), func(t *testing.T) {
			now := time.Now().UTC()

			t.Run("high_penalty_rotates", func(t *testing.T) {
				rt := newAntigravityRuntime()
				active := makeDrainTestAntigravityAccount(rt, "ag-a", "g1-pro-tier", 0.50, now.Add(-time.Minute), now)
				active.Penalty = antigravityDrainMaxPenalty + 0.5
				dormant := makeDrainTestAntigravityAccount(rt, "ag-b", "g1-pro-tier", 1.0, time.Time{}, now)

				pool := newPoolState([]*Account{active, dormant}, false)
				pool.antigravity = rt
				got := pool.selectRoute(routing.Request{
					Mode: routing.MatchModelFamily, Provider: string(AccountTypeAntigravity),
					ConversationID: "conv-pen", Model: "gemini-3.8-flash-high", Profile: string(profile),
				}).Account
				if got != dormant {
					t.Fatalf("penalized active account stayed selected: got %v, want %s", got, dormant.ID)
				}
			})

			t.Run("single_failure_keeps_draining_two_failures_rotates", func(t *testing.T) {
				rt := newAntigravityRuntime()
				active := makeDrainTestAntigravityAccount(rt, "ag-a", "g1-pro-tier", 0.40, now.Add(-time.Minute), now)
				dormant := makeDrainTestAntigravityAccount(rt, "ag-b", "g1-pro-tier", 1.0, time.Time{}, now)

				pool := newPoolState([]*Account{active, dormant}, false)
				pool.antigravity = rt
				pool.recordRoutingOutcome(active.ID, 100*time.Millisecond, 0, 400, now)
				got := pool.selectRoute(routing.Request{
					Mode: routing.MatchModelFamily, Provider: string(AccountTypeAntigravity),
					ConversationID: "conv-1fail", Model: "gemini-3.8-flash-high", Profile: string(profile),
				}).Account
				if got != active {
					t.Fatalf("single failure prematurely woke dormant account: got %v, want %s", got, active.ID)
				}

				pool.recordRoutingOutcome(active.ID, 100*time.Millisecond, 0, 500, now)
				got = pool.selectRoute(routing.Request{
					Mode: routing.MatchModelFamily, Provider: string(AccountTypeAntigravity),
					ConversationID: "conv-2fail", Model: "gemini-3.8-flash-high", Profile: string(profile),
				}).Account
				if got != dormant {
					t.Fatalf("two consecutive failures did not rotate: got %v, want %s", got, dormant.ID)
				}
			})

			t.Run("stickiness_expires_after_window", func(t *testing.T) {
				rt := newAntigravityRuntime()
				stale := makeDrainTestAntigravityAccount(rt, "ag-a", "g1-pro-tier", 0.30, now.Add(-antigravityDrainStickinessWindow-time.Minute), now)
				fresh := makeDrainTestAntigravityAccount(rt, "ag-b", "g1-pro-tier", 1.0, time.Time{}, now)

				pool := newPoolState([]*Account{stale, fresh}, false)
				pool.antigravity = rt
				got := pool.selectRoute(routing.Request{
					Mode: routing.MatchModelFamily, Provider: string(AccountTypeAntigravity),
					ConversationID: "conv-stale", Model: "gemini-3.8-flash-high", Profile: string(profile),
				}).Account
				if got != fresh {
					t.Fatalf("expired stickiness window still selected %v, want %s", got, fresh.ID)
				}
			})
		})
	}
}

func TestAntigravityPinnedConversationStaysWhileNewConversationDrainsActive(t *testing.T) {
	for _, profile := range []RoutingProfile{RoutingBalanced, RoutingLegacy} {
		t.Run(string(profile), func(t *testing.T) {
			now := time.Now().UTC()
			rt := newAntigravityRuntime()
			pinnedAcc := makeDrainTestAntigravityAccount(rt, "ag-a", "g1-pro-tier", 0.40, now.Add(-5*time.Minute), now)
			activeAcc := makeDrainTestAntigravityAccount(rt, "ag-b", "g1-pro-tier", 0.80, now.Add(-10*time.Second), now)

			pool := newPoolState([]*Account{pinnedAcc, activeAcc}, false)
			pool.antigravity = rt
			pool.pinForUser("user-1", "conv-pinned", pinnedAcc.ID)

			pinnedDecision := pool.selectRoute(routing.Request{
				Mode:           routing.MatchModelFamily,
				Provider:       string(AccountTypeAntigravity),
				UserID:         "user-1",
				ConversationID: "conv-pinned",
				Model:          "gemini-3.8-flash-high",
				Profile:        string(profile),
			})
			if pinnedDecision.Account != pinnedAcc {
				t.Fatalf("pinned conversation moved to %v, want %s", pinnedDecision.Account, pinnedAcc.ID)
			}

			newDecision := pool.selectRoute(routing.Request{
				Mode:           routing.MatchModelFamily,
				Provider:       string(AccountTypeAntigravity),
				UserID:         "user-1",
				ConversationID: "conv-new",
				Model:          "gemini-3.8-flash-high",
				Profile:        string(profile),
			})
			if newDecision.Account != activeAcc {
				t.Fatalf("new conversation selected %v, want most-recent active %s", newDecision.Account, activeAcc.ID)
			}
		})
	}
}
