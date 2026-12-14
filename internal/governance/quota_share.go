// Package governance contains pure policy decisions used by account
// governance handlers.
package governance

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// MaxQuotaShareClients is the maximum number of per-client limits in one
// account quota share.
const MaxQuotaShareClients = 32

// ClientQuotaLimit constrains one client within a recipient's quota share.
type ClientQuotaLimit struct {
	FiveHourPercent float64
	WeeklyPercent   float64
}

func (l ClientQuotaLimit) percent(window string) float64 {
	switch window {
	case "five_hour":
		return l.FiveHourPercent
	case "weekly":
		return l.WeeklyPercent
	}
	return 0
}

func (l ClientQuotaLimit) empty() bool {
	return l.FiveHourPercent == 0 && l.WeeklyPercent == 0
}

// QuotaShare is the transport-independent quota reservation policy.
type QuotaShare struct {
	FiveHourPercent float64
	WeeklyPercent   float64
	Clients         map[string]ClientQuotaLimit
}

func (s QuotaShare) limitEmpty() bool {
	return s.FiveHourPercent == 0 && s.WeeklyPercent == 0
}

func validPercent(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 100
}

// ValidateQuotaShare enforces the pure quota-share invariants. It performs no
// account, principal, or persistence lookups.
func ValidateQuotaShare(s QuotaShare) error {
	if !validPercent(s.FiveHourPercent) || !validPercent(s.WeeklyPercent) {
		return errors.New("quota share percentages must be between 0 and 100")
	}
	if s.limitEmpty() && len(s.Clients) == 0 {
		return errors.New("a quota share needs a 5-hour or weekly percentage")
	}
	if len(s.Clients) > MaxQuotaShareClients {
		return fmt.Errorf("a quota share allows at most %d client limits", MaxQuotaShareClients)
	}
	for id, client := range s.Clients {
		if id == "" || len(id) > 80 || strings.TrimSpace(id) != id {
			return errors.New("invalid client credential in quota share")
		}
		if !validPercent(client.FiveHourPercent) || !validPercent(client.WeeklyPercent) || client.empty() {
			return errors.New("client quota limits must be between 0 and 100 and set at least one window")
		}
		for _, window := range []string{"five_hour", "weekly"} {
			if parent := s.percent(window); parent > 0 && client.percent(window) > parent {
				return errors.New("a client quota limit cannot exceed the recipient's share")
			}
		}
	}
	return nil
}

func (s QuotaShare) percent(window string) float64 {
	switch window {
	case "five_hour":
		return s.FiveHourPercent
	case "weekly":
		return s.WeeklyPercent
	}
	return 0
}
