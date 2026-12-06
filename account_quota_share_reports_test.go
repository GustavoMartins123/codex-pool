package main

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

func weeklyReading(used float64, reset, reported time.Time) quotaMeterReading {
	return quotaMeterReading{Key: "k", Window: quotaShareWindowWeekly, UsedPct: used, ResetAt: reset, Length: 7 * 24 * time.Hour, ReportedAt: reported}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// A share showed 29% used while the account itself reported 15.6%: traffic
// the upstream had already counted stayed "pending" because the reported
// figure did not rise, and the estimate kept growing.
func TestQuotaShareReportSettlesTrafficEvenWithoutARise(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reset := t0.Add(6 * 24 * time.Hour)
	st := &quotaMeterState{}
	st.observe(weeklyReading(10, reset, t0), t0)
	st.addTraffic("bob", 1000, t0.Add(time.Minute))
	st.observe(weeklyReading(12, reset, t0.Add(10*time.Minute)), t0.Add(10*time.Minute))
	if !near(st.principalUsed("bob"), 2) || st.pendingTotal() != 0 {
		t.Fatalf("after a rise: bob=%v pending=%v", st.principalUsed("bob"), st.pendingTotal())
	}

	// Heavy traffic the upstream counts as almost nothing.
	st.addTraffic("bob", 5_000_000, t0.Add(20*time.Minute))
	if st.principalUsed("bob") < 50 {
		t.Fatalf("the estimate before the next report should be large, got %v", st.principalUsed("bob"))
	}
	st.observe(weeklyReading(12, reset, t0.Add(40*time.Minute)), t0.Add(40*time.Minute))
	if !near(st.principalUsed("bob"), 2) || !near(st.totalUsed(), 12) {
		t.Fatalf("a report without a rise left bob=%v total=%v", st.principalUsed("bob"), st.totalUsed())
	}
	if st.principalUsed("bob") > st.totalUsed() {
		t.Fatal("a share exceeds the account's own usage")
	}
}

func TestQuotaShareKeepsTrafficInsideTheReportLag(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reset := t0.Add(6 * 24 * time.Hour)
	st := &quotaMeterState{}
	st.observe(weeklyReading(10, reset, t0), t0)
	st.addTraffic("bob", 100, t0.Add(5*time.Minute))
	st.addTraffic("carol", 300, t0.Add(9*time.Minute))
	// The report at 10:00 covers bob's request but may not yet count
	// carol's, sent a minute earlier.
	st.observe(weeklyReading(11, reset, t0.Add(10*time.Minute)), t0.Add(10*time.Minute))
	if !near(st.Attributed["bob"], 1) || st.Attributed["carol"] != 0 || st.pendingUnits("carol") != 300 {
		t.Fatalf("attributed=%v traffic=%v", st.Attributed, st.Traffic)
	}
	st.observe(weeklyReading(14, reset, t0.Add(20*time.Minute)), t0.Add(20*time.Minute))
	if !near(st.Attributed["carol"], 3) || st.pendingTotal() != 0 {
		t.Fatalf("carol not settled: attributed=%v traffic=%v", st.Attributed, st.Traffic)
	}
}

func TestQuotaShareRiseWithOnlyRecentTrafficGoesToThatTraffic(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reset := t0.Add(6 * 24 * time.Hour)
	st := &quotaMeterState{}
	st.observe(weeklyReading(10, reset, t0), t0)
	// A provider that reports with the response: the request is inside the
	// lag but is the only possible cause of the rise.
	st.addTraffic("bob", 100, t0.Add(time.Minute))
	st.observe(weeklyReading(13, reset, t0.Add(time.Minute)), t0.Add(time.Minute))
	if !near(st.Attributed["bob"], 3) {
		t.Fatalf("attributed=%v", st.Attributed)
	}
}

func TestQuotaShareUpstreamResetDropsOldTraffic(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reset := t0.Add(time.Hour)
	st := &quotaMeterState{}
	st.observe(weeklyReading(40, reset, t0), t0)
	st.addTraffic("bob", 1000, t0.Add(30*time.Minute))
	st.observe(weeklyReading(45, reset, t0.Add(31*time.Minute)), t0.Add(31*time.Minute))
	st.addTraffic("bob", 1000, t0.Add(50*time.Minute))
	// The window ends; the new one starts at zero and owes nothing to
	// traffic from before the reset.
	next := reset.Add(7 * 24 * time.Hour)
	st.observe(weeklyReading(0, next, reset.Add(5*time.Minute)), reset.Add(5*time.Minute))
	if st.principalUsed("bob") != 0 || st.totalUsed() != 0 {
		t.Fatalf("after the reset bob=%v total=%v traffic=%v", st.principalUsed("bob"), st.totalUsed(), st.Traffic)
	}

	// An early reset (the figure drops sharply with the same reset time)
	// also starts over, and the report settles what came before it.
	st = &quotaMeterState{}
	st.observe(weeklyReading(30, next, t0), t0)
	st.addTraffic("bob", 1000, t0.Add(time.Minute))
	st.observe(weeklyReading(0.5, next, t0.Add(10*time.Minute)), t0.Add(10*time.Minute))
	if st.principalUsed("bob") > 0.5+1e-9 || st.pendingTotal() != 0 {
		t.Fatalf("after an early reset bob=%v pending=%v", st.principalUsed("bob"), st.pendingTotal())
	}
}

func TestQuotaShareStoredPendingMigratesAndSettles(t *testing.T) {
	observed := time.Date(2026, 12, 6, 19, 0, 33, 0, time.UTC)
	raw := `{"reset_at":"2026-12-12T21:51:19Z","used_pct":15.57,"observed_at":"2026-12-06T19:00:33Z","pct_per_unit":0.0000035,"pending":{"bob-c-laptop":4753049},"attributed":{"bob-c-laptop":12.15}}`
	var st quotaMeterState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatal(err)
	}
	if st.principalUsed("bob") < 28 {
		t.Fatalf("stored estimate = %v, want the inflated value first", st.principalUsed("bob"))
	}
	reset := time.Date(2026, 12, 12, 21, 51, 19, 0, time.UTC)
	st.observe(weeklyReading(15.57, reset, observed.Add(15*time.Minute)), observed.Add(15*time.Minute))
	if !near(st.principalUsed("bob"), 12.15) || st.Pending != nil {
		t.Fatalf("after the next report bob=%v pending=%v", st.principalUsed("bob"), st.Pending)
	}
	encoded, _ := json.Marshal(st)
	var again quotaMeterState
	if err := json.Unmarshal(encoded, &again); err != nil || !near(again.principalUsed("bob"), 12.15) {
		t.Fatalf("round trip: %s (%v)", encoded, err)
	}
}

func TestQuotaShareTrafficStaysBounded(t *testing.T) {
	st := &quotaMeterState{}
	t0 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for i := range 7 * 24 * 60 {
		st.addTraffic("bob", 1, t0.Add(time.Duration(i)*time.Minute))
	}
	if len(st.Traffic) > quotaShareTrafficLimit || st.pendingTotal() != 7*24*60 {
		t.Fatalf("traffic entries=%d units=%v", len(st.Traffic), st.pendingTotal())
	}
}
