package main

import (
	"strings"
	"testing"
)

func TestEstimateAntigravityTextTokensRates(t *testing.T) {
	for _, tc := range []struct {
		text string
		want int
	}{
		{"", 0},
		{strings.Repeat("a", 33), 10},
		{strings.Repeat("a", 3300), 1000},
		{strings.Repeat("a", 34), 11},
		{"ção", 4},
		{strings.Repeat("é", 10), 15},
	} {
		if got := estimateAntigravityTextTokens(tc.text); got != tc.want {
			t.Errorf("estimate(%d chars %q...) = %d, want %d", len([]rune(tc.text)), firstRunes(tc.text, 3), got, tc.want)
		}
	}
}

func firstRunes(text string, n int) string {
	runes := []rune(text)
	return string(runes[:min(n, len(runes))])
}
