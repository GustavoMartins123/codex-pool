package effortcap

import "testing"

func TestKnownEfforts(t *testing.T) {
	for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"} {
		if !Known(effort) {
			t.Fatalf("Known(%q) = false", effort)
		}
	}
	for _, effort := range []string{"", "ultra", "HIGH", " high"} {
		if Known(effort) {
			t.Fatalf("Known(%q) = true", effort)
		}
	}
}

func TestExceeds(t *testing.T) {
	for _, tc := range []struct {
		effort, limit string
		want          bool
	}{
		{"xhigh", "medium", true},
		{"medium", "medium", false},
		{"low", "high", false},
		{"max", "xhigh", true},
		// Unranked values rank as the cheapest effort.
		{"ultra", "none", false},
		{"minimal", "ultra", true},
	} {
		if got := Exceeds(tc.effort, tc.limit); got != tc.want {
			t.Fatalf("Exceeds(%q, %q) = %v, want %v", tc.effort, tc.limit, got, tc.want)
		}
	}
}
