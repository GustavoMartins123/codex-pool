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

// settleReport adds traffic for each party one minute after start, then
// observes a report ten minutes after start at the given figure.
func settleReport(st *quotaMeterState, start time.Time, reset time.Time, figure float64, traffic map[string]float64) time.Time {
	st.trackUnits()
	for party, units := range traffic {
		st.addTraffic(party, units, start.Add(time.Minute))
		st.Units[party] += units
	}
	at := start.Add(10 * time.Minute)
	st.observe(weeklyReading(figure, reset, at), at)
	return at
}

func TestQuotaShareCountsOnlyTheRecipientsOwnTraffic(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reset := t0.Add(6 * 24 * time.Hour)
	st := &quotaMeterState{}
	st.observe(weeklyReading(0, reset, t0), t0)
	// Three reports where only Bob's pool traffic moved the figure: 1000
	// units cost one point.
	now, figure := t0, 0.0
	for range 3 {
		figure++
		now = settleReport(st, now, reset, figure, map[string]float64{"bob": 1000})
	}
	if !near(st.principalUsed("bob"), 3) {
		t.Fatalf("bob after three reports = %v, want 3", st.principalUsed("bob"))
	}
	// The owner works directly while Bob sends another 1000 units: the
	// figure jumps by 11, but only Bob's own traffic counts for him.
	figure += 11
	now = settleReport(st, now, reset, figure, map[string]float64{"bob": 1000})
	if !near(st.principalUsed("bob"), 4) {
		t.Fatalf("bob was charged for the owner's direct use: %v", st.principalUsed("bob"))
	}
	if !near(st.totalUsed(), 14) {
		t.Fatalf("account total = %v, want the upstream figure 14", st.totalUsed())
	}
	// Owner use alone, with no pool traffic, never reaches Bob.
	figure += 20
	now = now.Add(10 * time.Minute)
	st.observe(weeklyReading(figure, reset, now), now)
	if !near(st.principalUsed("bob"), 4) {
		t.Fatalf("bob after owner-only use = %v", st.principalUsed("bob"))
	}
}

func TestQuotaShareFallsBackToSplittingRisesUntilTheRateIsKnown(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reset := t0.Add(6 * 24 * time.Hour)
	st := &quotaMeterState{}
	st.observe(weeklyReading(0, reset, t0), t0)
	// One report: too few to trust a rate, so the rise is split.
	settleReport(st, t0, reset, 5, map[string]float64{"bob": 1000, "carol": 3000})
	if _, ok := st.rate(); ok {
		t.Fatal("a rate from one report")
	}
	if !near(st.principalUsed("bob"), 1.25) || !near(st.principalUsed("carol"), 3.75) {
		t.Fatalf("split bob=%v carol=%v", st.principalUsed("bob"), st.principalUsed("carol"))
	}
}

func TestQuotaShareOwnTrafficRestartsWithTheWindow(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reset := t0.Add(2 * time.Hour)
	st := &quotaMeterState{}
	st.observe(weeklyReading(0, reset, t0), t0)
	now, figure := t0, 0.0
	for range 4 {
		figure += 2
		now = settleReport(st, now, reset, figure, map[string]float64{"bob": 1000})
	}
	if !near(st.principalUsed("bob"), 8) {
		t.Fatalf("bob = %v", st.principalUsed("bob"))
	}
	next := reset.Add(7 * 24 * time.Hour)
	after := reset.Add(5 * time.Minute)
	st.observe(weeklyReading(0, next, after), after)
	if st.principalUsed("bob") != 0 {
		t.Fatalf("bob in the new window = %v", st.principalUsed("bob"))
	}
	// The rate learned before the reset carries over.
	settleReport(st, after, next, 2, map[string]float64{"bob": 1000})
	if !near(st.principalUsed("bob"), 2) {
		t.Fatalf("bob after the first report of the new window = %v", st.principalUsed("bob"))
	}
}

func TestQuotaShareNeverExceedsTheAccountTotal(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reset := t0.Add(6 * 24 * time.Hour)
	st := &quotaMeterState{}
	st.observe(weeklyReading(0, reset, t0), t0)
	now, figure := t0, 0.0
	for range 3 {
		figure++
		now = settleReport(st, now, reset, figure, map[string]float64{"bob": 1000})
	}
	// Bob sends a lot that the upstream counts as nothing yet.
	st.trackUnits()
	st.addTraffic("bob", 50_000, now.Add(time.Minute))
	st.Units["bob"] += 50_000
	if st.principalUsed("bob") > st.totalUsed()+1e-9 {
		t.Fatalf("bob %v exceeds the account %v", st.principalUsed("bob"), st.totalUsed())
	}
	at := now.Add(10 * time.Minute)
	st.observe(weeklyReading(figure, reset, at), at)
	if st.principalUsed("bob") > figure+1e-9 {
		t.Fatalf("bob %v exceeds the reported figure %v", st.principalUsed("bob"), figure)
	}
}

func TestQuotaShareCarriesAttributedUsageIntoOwnTraffic(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	reset := t0.Add(6 * 24 * time.Hour)
	st := &quotaMeterState{UsedPct: 15, ResetAt: reset, ObservedAt: t0, ReportedAt: t0, Attributed: map[string]float64{"bob": 12}}
	st.Samples = []quotaRateSample{{Delta: 1, Units: 1000}, {Delta: 1, Units: 1000}, {Delta: 1, Units: 1000}}
	if !near(st.principalUsed("bob"), 12) {
		t.Fatalf("before tracking bob = %v", st.principalUsed("bob"))
	}
	settleReport(st, t0, reset, 16, map[string]float64{"bob": 1000})
	if !near(st.principalUsed("bob"), 13) {
		t.Fatalf("after tracking bob = %v, want 12 carried + 1", st.principalUsed("bob"))
	}
}
