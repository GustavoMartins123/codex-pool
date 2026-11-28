package ratelimit

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var geminiRetryIn = regexp.MustCompile(`(?i)please retry in\s+([0-9]+(?:\.[0-9]+)?)s`)

// GeminiReset reads when a Gemini rate limit lifts from an error body: daily
// quotas reset at the next Pacific midnight, otherwise the quotaResetDelay
// metadata or a "please retry in Ns" message gives the delay.
func GeminiReset(body []byte, now time.Time) (time.Time, bool) {
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Details []struct {
				Metadata map[string]any `json:"metadata"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &payload)

	message := strings.ToLower(payload.Error.Message)
	if strings.Contains(message, "per day") || strings.Contains(message, "requests per day") {
		if reset, ok := nextPacificMidnight(now); ok {
			return reset, true
		}
	}

	for _, detail := range payload.Error.Details {
		raw, _ := detail.Metadata["quotaResetDelay"].(string)
		if duration, err := time.ParseDuration(strings.TrimSpace(raw)); err == nil && duration > 0 {
			return now.Add(time.Duration(math.Ceil(duration.Seconds())) * time.Second), true
		}
	}

	match := geminiRetryIn.FindStringSubmatch(string(body))
	if len(match) == 2 {
		seconds, err := strconv.ParseFloat(match[1], 64)
		if err == nil && seconds > 0 {
			return now.Add(time.Duration(math.Ceil(seconds)) * time.Second), true
		}
	}
	return time.Time{}, false
}

func nextPacificMidnight(now time.Time) (time.Time, bool) {
	location, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return time.Time{}, false
	}
	local := now.In(location)
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, location), true
}

// AntigravityRetry reads the reset time from an Antigravity error body. It
// accepts the Gemini forms and falls back to the first "retryDelay" field.
func AntigravityRetry(body []byte, now time.Time) (time.Time, bool) {
	if reset, ok := GeminiReset(body, now); ok {
		return reset, true
	}
	var root any
	if json.Unmarshal(body, &root) != nil {
		return time.Time{}, false
	}
	var walk func(any) string
	walk = func(value any) string {
		switch node := value.(type) {
		case map[string]any:
			for key, child := range node {
				if key == "retryDelay" {
					if text, ok := child.(string); ok {
						return text
					}
				}
				if found := walk(child); found != "" {
					return found
				}
			}
		case []any:
			for _, child := range node {
				if found := walk(child); found != "" {
					return found
				}
			}
		}
		return ""
	}
	if duration, err := time.ParseDuration(walk(root)); err == nil && duration > 0 {
		return now.Add(duration), true
	}
	return time.Time{}, false
}
