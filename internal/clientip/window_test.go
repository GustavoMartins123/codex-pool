package clientip

import (
	"testing"
	"time"
)

func TestWithHashWindow(t *testing.T) {
	// Fixed times avoid hour-boundary flakiness with time.Now().
	base := time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)
	if got := WindowSalt("salt", 0, base); got != "salt" {
		t.Fatalf("zero window must keep salt stable, got %q", got)
	}
	a := WindowSalt("salt", time.Hour, base)
	b := WindowSalt("salt", time.Hour, base.Add(30*time.Minute))
	if a != b {
		t.Fatalf("salt must be stable within the window: %q vs %q", a, b)
	}
	c := WindowSalt("salt", time.Hour, base.Add(2*time.Hour))
	if a == c {
		t.Fatalf("salt must rotate across windows: %q == %q", a, c)
	}
}
