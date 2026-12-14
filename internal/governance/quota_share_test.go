package governance

import (
	"math"
	"strings"
	"testing"
)

func TestValidateQuotaShare(t *testing.T) {
	valid := QuotaShare{
		WeeklyPercent: 50,
		Clients:       map[string]ClientQuotaLimit{"laptop": {WeeklyPercent: 25}},
	}
	if err := ValidateQuotaShare(valid); err != nil {
		t.Fatalf("valid quota share rejected: %v", err)
	}

	tests := []struct {
		name  string
		share QuotaShare
		want  string
	}{
		{name: "missing reservation", share: QuotaShare{}, want: "needs a 5-hour"},
		{name: "nan", share: QuotaShare{WeeklyPercent: math.NaN()}, want: "between 0 and 100"},
		{name: "negative", share: QuotaShare{WeeklyPercent: -1}, want: "between 0 and 100"},
		{name: "client identifier", share: QuotaShare{WeeklyPercent: 50, Clients: map[string]ClientQuotaLimit{" laptop": {WeeklyPercent: 10}}}, want: "invalid client credential"},
		{name: "client exceeds parent", share: QuotaShare{WeeklyPercent: 50, Clients: map[string]ClientQuotaLimit{"laptop": {WeeklyPercent: 51}}}, want: "cannot exceed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateQuotaShare(tc.share)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestValidateQuotaShareRejectsTooManyClients(t *testing.T) {
	clients := make(map[string]ClientQuotaLimit, MaxQuotaShareClients+1)
	for i := 0; i <= MaxQuotaShareClients; i++ {
		clients[string(rune('a'+i))] = ClientQuotaLimit{WeeklyPercent: 1}
	}
	err := ValidateQuotaShare(QuotaShare{WeeklyPercent: 50, Clients: clients})
	if err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("error = %v, want client limit error", err)
	}
}
