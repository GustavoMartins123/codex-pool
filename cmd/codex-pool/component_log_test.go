package main

import (
	"strings"
	"testing"
)

func TestComponentRecordsAreStructured(t *testing.T) {
	readLog := captureLog(t)
	pool := newPoolState(nil, false)
	pool.disableAccountPermanently(&Account{ID: "codex-1", Type: AccountTypeCodex}, "req-42", "upstream token revoked")

	out := readLog()
	for _, want := range []string{
		"level=INFO",
		`msg="disabling account permanently"`,
		"account=codex-1",
		"request_id=req-42",
		`reason="upstream token revoked"`,
		"level=WARN",
		`msg="failed to persist disabled account"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log is missing %s:\n%s", want, out)
		}
	}
}

func TestPercentRoundsToOneDecimal(t *testing.T) {
	for fraction, want := range map[float64]float64{0: 0, 0.63: 63, 0.12345: 12.3, 1: 100} {
		if got := percent(fraction); got != want {
			t.Errorf("percent(%v) = %v, want %v", fraction, got, want)
		}
	}
}
