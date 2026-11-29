package clientip

import (
	"fmt"
	"time"
)

// WindowSalt derives a per-window salt so origin hashes stay stable
// within a window (daily/weekly analytics keep joining) but cannot be
// correlated across windows. window <= 0 keeps the salt stable forever,
// preserving long-term anonymous attribution for existing deployments.
func WindowSalt(salt string, window time.Duration, now time.Time) string {
	if window <= 0 {
		return salt
	}
	epoch := now.UTC().Unix() / int64(window/time.Second)
	return fmt.Sprintf("%s|w%d", salt, epoch)
}
