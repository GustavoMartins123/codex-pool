package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"codex-pool-proxy/internal/account"
	"codex-pool-proxy/internal/httpwire"
)

const codexSubscriptionPollInterval = 6 * time.Hour

// CodexSubscriptionJSON persists the last successful subscriptions probe so
// billing dates survive restarts without waiting for the next probe.
type CodexSubscriptionJSON struct {
	ActiveStart   string `json:"active_start,omitempty"`
	ActiveUntil   string `json:"active_until,omitempty"`
	BillingPeriod string `json:"billing_period,omitempty"`
	WillRenew     *bool  `json:"will_renew,omitempty"`
	CheckedAt     string `json:"checked_at,omitempty"`
}

func buildCodexSubscriptionURL(base *url.URL, accountID string) string {
	joined := singleJoin(base.Path, "/subscriptions")
	copy := *base
	copy.Path = joined
	copy.RawQuery = url.Values{"account_id": {accountID}}.Encode()
	return copy.String()
}

func normalizeCodexBillingPeriod(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "week", "weekly":
		return "week"
	case "month", "monthly":
		return "month"
	case "quarter", "quarterly":
		return "quarter"
	case "year", "yearly", "annual", "annually":
		return "year"
	default:
		return ""
	}
}

// parseCodexSubscriptionTime accepts RFC3339 strings and epoch seconds or
// milliseconds; upstream mixes all three across plans and endpoints.
func parseCodexSubscriptionTime(v any) time.Time {
	switch value := v.(type) {
	case string:
		if t, err := time.Parse(time.RFC3339, value); err == nil {
			return t
		}
	case float64:
		if value <= 0 {
			return time.Time{}
		}
		if value > 1e12 {
			return time.UnixMilli(int64(value))
		}
		return time.Unix(int64(value), 0)
	}
	return time.Time{}
}

func applyPersistedCodexSubscription(acc *Account, sub *CodexSubscriptionJSON) {
	until := parseCodexClaimTime(sub.ActiveUntil)
	if until.IsZero() {
		return
	}
	acc.codex.SubscriptionActiveStart = parseCodexClaimTime(sub.ActiveStart)
	acc.codex.SubscriptionActiveUntil = until
	acc.codex.SubscriptionBillingPeriod = sub.BillingPeriod
	acc.codex.SubscriptionWillRenew = sub.WillRenew
	acc.codex.SubscriptionCheckedAt = parseCodexClaimTime(sub.CheckedAt)
	acc.codex.SubscriptionSource = "api"
}

// fetchCodexSubscription reads the authoritative billing record. Failures keep
// the last known dates; only a successful probe overwrites them.
func (u *usagePoller) fetchCodexSubscription(a *Account) error {
	a.mu.Lock()
	access := a.AccessToken
	accountID := a.codex.AccountID
	if accountID == "" {
		accountID = a.codex.IDTokenChatGPTAccountID
	}
	a.codex.SubscriptionCheckedAt = time.Now()
	a.mu.Unlock()
	if access == "" || accountID == "" {
		return errors.New("missing access token or workspace account id")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildCodexSubscriptionURL(u.cfg.whamBase, accountID), nil)
	if err != nil {
		return err
	}
	u.applyCodexWHAMHeaders(req, a)

	resp, err := u.codexRoundTripper(a).RoundTrip(req)
	captureCodexResponseState(u.antigravityRuntime(), a, resp, "codex-subscription")
	if err != nil {
		return err
	}
	if err := httpwire.DecodeResponseBody(resp); err != nil {
		_ = resp.Body.Close()
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		// Education and some workspace plans have no subscription record.
		a.mu.Lock()
		a.codex.SubscriptionUnsupported = true
		a.mu.Unlock()
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("subscriptions bad status: %s", resp.Status)
	}

	var payload struct {
		PlanType       string `json:"plan_type"`
		ActiveStart    any    `json:"active_start"`
		ActiveUntil    any    `json:"active_until"`
		BillingPeriod  string `json:"billing_period"`
		WillRenew      *bool  `json:"will_renew"`
		GracePeriodEnd any    `json:"grace_period_end_timestamp"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return err
	}
	if payload.PlanType != "" && account.NormalizeCodexPlanType(payload.PlanType) == "free" {
		a.mu.Lock()
		a.codex.SubscriptionUnsupported = true
		a.mu.Unlock()
		return nil
	}
	until := parseCodexSubscriptionTime(payload.ActiveUntil)
	if until.IsZero() {
		return errors.New("subscriptions response missing active_until")
	}
	// A failed payment keeps access alive until the grace period ends; that
	// is the deadline the operator cares about.
	if grace := parseCodexSubscriptionTime(payload.GracePeriodEnd); grace.After(until) {
		until = grace
	}

	now := time.Now()
	a.mu.Lock()
	if !until.After(now) && !until.After(a.codex.SubscriptionActiveUntil) {
		// Expired without grace and nothing newer than what we already show.
		a.mu.Unlock()
		return nil
	}
	a.codex.SubscriptionActiveStart = parseCodexSubscriptionTime(payload.ActiveStart)
	a.codex.SubscriptionActiveUntil = until
	a.codex.SubscriptionBillingPeriod = normalizeCodexBillingPeriod(payload.BillingPeriod)
	a.codex.SubscriptionWillRenew = payload.WillRenew
	a.codex.SubscriptionSource = "api"
	a.codex.SubscriptionUnsupported = false
	a.mu.Unlock()
	return saveAccount(nil, a)
}
