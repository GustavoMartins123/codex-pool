package main

import "testing"

func TestQuotaIntelStateRunsOneRefreshAtATime(t *testing.T) {
	var q quotaIntelState
	if !q.tryBegin() {
		t.Fatal("first refresh refused")
	}
	if q.tryBegin() {
		t.Fatal("second refresh started while the first was running")
	}
	q.end()
	if !q.tryBegin() {
		t.Fatal("refresh refused after the previous one ended")
	}
}

func TestQuotaIntelStateCurrentCopiesTheSnapshot(t *testing.T) {
	var q quotaIntelState
	q.publish(quotaIntelligenceSnapshot{capacity: []QuotaCapacityPoint{{AccountType: "codex"}}})
	got := q.current()
	got.capacity[0].AccountType = "changed"
	if q.current().capacity[0].AccountType != "codex" {
		t.Fatal("current shares the published slices")
	}
}
