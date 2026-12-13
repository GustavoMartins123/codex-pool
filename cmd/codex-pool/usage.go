package main

import (
	"bytes"
	"encoding/json"
	"log"
	"time"

	"codex-pool-proxy/internal/poolid"
)

// clampNonNegative ensures a value is never negative.
// This prevents issues where CachedInputTokens > InputTokens produces negative billable tokens.
func clampNonNegative(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

// applyAnthropicInputUsage records Anthropic's token accounting explicitly.
// Anthropic's input_tokens excludes cache reads and cache writes, while
// OpenAI's input_tokens includes cached tokens.
func applyAnthropicInputUsage(ru *RequestUsage, usageMap map[string]any) {
	ru.InputTokens = readInt64(usageMap, "input_tokens")
	ru.CachedInputTokens = readInt64(usageMap, "cache_read_input_tokens")
	ru.CacheCreationTokens = readInt64(usageMap, "cache_creation_input_tokens")
	ru.InputTokenMode = "exclusive"
	ru.BillableTokens = ru.InputTokens
}

const (
	codexFiveHourWindowMinutes = 5 * 60
	codexWeeklyWindowMinutes   = 7 * 24 * 60
)

type codexUsageWindow struct {
	UsedPercent   float64
	WindowMinutes int
	ResetAt       time.Time
}

type codexUsageSlots struct {
	Primary   *codexUsageWindow
	Secondary *codexUsageWindow
}

type codexWindowKind int

const (
	codexWindowUnknown codexWindowKind = iota
	codexWindowFiveHour
	codexWindowWeekly
)

func parseCodexRateLimitMap(rateLimit map[string]any, now time.Time, source string) (UsageSnapshot, bool) {
	if rateLimit == nil {
		return UsageSnapshot{}, false
	}
	primary := codexUsageWindowFromMap(firstMap(rateLimit, "primary_window", "primary"))
	secondary := codexUsageWindowFromMap(firstMap(rateLimit, "secondary_window", "secondary"))
	return normalizeCodexUsageWindows(primary, secondary, now, source)
}

// parseWhamUsage maps Codex WHAM usage onto the 5-hour / weekly windows the
// pool uses for display and routing.
//
// Only the top-level rate_limit carries the default account quota. Entries in
// additional_rate_limits are per-model-family quotas (e.g. limit_name
// "GPT-5.3-Codex-Spark", "gpt-reserve") with their own independent budgets.
// Verified live 2026-09-11: top-level primary was 0% weekly (reset) while the
// Spark entry sat at 98-100% 5h / 43-48% weekly. Filling the missing default
// 5h window from Spark made every account look 99% exhausted and pushed it
// past the hard-exclude threshold. When the default 5h window is absent the
// primary slot stays unavailable and routing falls back to weekly headroom.
func parseWhamUsage(payload map[string]any, now time.Time) (UsageSnapshot, bool) {
	if payload == nil {
		return UsageSnapshot{}, false
	}

	rateLimit := firstMap(payload, "rate_limit")
	primary := codexUsageWindowFromMap(firstMap(rateLimit, "primary_window", "primary"))
	secondary := codexUsageWindowFromMap(firstMap(rateLimit, "secondary_window", "secondary"))

	return normalizeCodexUsageWindows(primary, secondary, now, "wham")
}

func firstMap(m map[string]any, keys ...string) map[string]any {
	for _, key := range keys {
		if value, ok := m[key].(map[string]any); ok {
			return value
		}
	}
	return nil
}

func codexUsageWindowFromMap(m map[string]any) *codexUsageWindow {
	if m == nil {
		return nil
	}
	windowMinutes := int(readFloat64(m, "window_minutes"))
	if windowMinutes == 0 {
		windowMinutes = int(readFloat64(m, "limit_window_minutes"))
	}
	if windowMinutes == 0 {
		windowSeconds := readFloat64(m, "limit_window_seconds")
		if windowSeconds == 0 {
			windowSeconds = readFloat64(m, "window_seconds")
		}
		if windowSeconds > 0 {
			windowMinutes = int(windowSeconds / 60)
		}
	}

	window := &codexUsageWindow{
		UsedPercent:   readFloat64(m, "used_percent") / 100.0,
		WindowMinutes: windowMinutes,
	}
	if resetAt := int64(readFloat64(m, "reset_at")); resetAt > 0 {
		window.ResetAt = time.Unix(resetAt, 0)
	}
	return window
}

func normalizeCodexUsageWindows(primary, secondary *codexUsageWindow, now time.Time, source string) (UsageSnapshot, bool) {
	if primary == nil && secondary == nil {
		return UsageSnapshot{}, false
	}

	snap := UsageSnapshot{
		RetrievedAt:  now,
		Source:       source,
		primarySet:   true,
		secondarySet: true,
	}
	primaryFallback := codexWindowUnknown
	secondaryFallback := codexWindowUnknown
	if primary != nil && secondary != nil {
		// When both legacy slots are present their ordering is unambiguous even if
		// an older event omitted durations.
		primaryFallback = codexWindowFiveHour
		secondaryFallback = codexWindowWeekly
	}
	assigned := assignCodexUsageWindow(&snap, primary, primaryFallback)
	assigned = assignCodexUsageWindow(&snap, secondary, secondaryFallback) || assigned
	if !assigned {
		return UsageSnapshot{}, false
	}
	return snap, true
}

func assignCodexUsageWindow(snap *UsageSnapshot, window *codexUsageWindow, fallback codexWindowKind) bool {
	if snap == nil || window == nil {
		return false
	}
	kind := classifyCodexUsageWindow(window.WindowMinutes)
	if kind == codexWindowUnknown {
		kind = fallback
	}
	switch kind {
	case codexWindowFiveHour:
		snap.PrimaryUsageReported = true
		snap.PrimaryUsed = window.UsedPercent
		snap.PrimaryUsedPercent = window.UsedPercent
		snap.PrimaryWindowMinutes = window.WindowMinutes
		snap.PrimaryResetAt = window.ResetAt
		return true
	case codexWindowWeekly:
		snap.SecondaryUsageReported = true
		snap.SecondaryUsed = window.UsedPercent
		snap.SecondaryUsedPercent = window.UsedPercent
		snap.SecondaryWindowMinutes = window.WindowMinutes
		snap.SecondaryResetAt = window.ResetAt
		return true
	default:
		return false
	}
}

func classifyCodexUsageWindow(windowMinutes int) codexWindowKind {
	switch {
	case windowMinutes >= 4*60 && windowMinutes <= 6*60:
		return codexWindowFiveHour
	case windowMinutes >= 6*24*60 && windowMinutes <= 8*24*60:
		return codexWindowWeekly
	default:
		return codexWindowUnknown
	}
}

func codexUsageSlotsFromSnapshot(snap UsageSnapshot) codexUsageSlots {
	var windows []codexUsageWindow
	if usagePrimaryWindowAvailable(snap) {
		minutes := snap.PrimaryWindowMinutes
		if minutes == 0 {
			minutes = codexFiveHourWindowMinutes
		}
		windows = append(windows, codexUsageWindow{
			UsedPercent:   usagePrimaryUsed(snap),
			WindowMinutes: minutes,
			ResetAt:       snap.PrimaryResetAt,
		})
	}
	if usageSecondaryWindowAvailable(snap) {
		minutes := snap.SecondaryWindowMinutes
		if minutes == 0 {
			minutes = codexWeeklyWindowMinutes
		}
		windows = append(windows, codexUsageWindow{
			UsedPercent:   usageSecondaryUsed(snap),
			WindowMinutes: minutes,
			ResetAt:       snap.SecondaryResetAt,
		})
	}

	var slots codexUsageSlots
	if len(windows) > 0 {
		slots.Primary = &windows[0]
	}
	if len(windows) > 1 {
		slots.Secondary = &windows[1]
	}
	return slots
}

func usagePrimaryUsed(snap UsageSnapshot) float64 {
	if snap.PrimaryUsedPercent != 0 {
		return snap.PrimaryUsedPercent
	}
	return snap.PrimaryUsed
}

func usageSecondaryUsed(snap UsageSnapshot) float64 {
	if snap.SecondaryUsedPercent != 0 {
		return snap.SecondaryUsedPercent
	}
	return snap.SecondaryUsed
}

func usagePrimaryWindowAvailable(snap UsageSnapshot) bool {
	return snap.PrimaryWindowMinutes > 0 || !snap.PrimaryResetAt.IsZero() || usagePrimaryUsed(snap) > 0
}

func usageSecondaryWindowAvailable(snap UsageSnapshot) bool {
	return snap.SecondaryWindowMinutes > 0 || !snap.SecondaryResetAt.IsZero() || usageSecondaryUsed(snap) > 0
}

// parseTokenCountEvent extracts usage from Codex token_count SSE events.
// Format: {type: "token_count", info: {last_token_usage: {...}, total_token_usage: {...}}, rate_limits: {...}}
func parseTokenCountEvent(obj map[string]any) *RequestUsage {
	info, ok := obj["info"].(map[string]any)
	if !ok || info == nil {
		return nil
	}

	// Prefer last_token_usage (per-request) over total_token_usage (cumulative)
	var usageMap map[string]any
	if ltu, ok := info["last_token_usage"].(map[string]any); ok {
		usageMap = ltu
	} else if ttu, ok := info["total_token_usage"].(map[string]any); ok {
		usageMap = ttu
	}
	if usageMap == nil {
		return nil
	}

	ru := &RequestUsage{Timestamp: time.Now(), InputTokenMode: "inclusive"}
	ru.InputTokens = readInt64(usageMap, "input_tokens")
	ru.CachedInputTokens = readInt64(usageMap, "cached_input_tokens")
	ru.OutputTokens = readInt64(usageMap, "output_tokens")
	ru.ReasoningTokens = readInt64(usageMap, "reasoning_output_tokens")

	// Calculate billable tokens (input - cached + output)
	// Clamp to non-negative since cached can exceed input in some cases
	ru.BillableTokens = clampNonNegative(ru.InputTokens - ru.CachedInputTokens + ru.OutputTokens)

	if ru.InputTokens == 0 && ru.OutputTokens == 0 {
		return nil
	}

	// Normalize rate limit windows by duration. OpenAI can place the weekly
	// window in the upstream primary slot when the five-hour limit is absent.
	if rl, ok := obj["rate_limits"].(map[string]any); ok {
		if snap, ok := parseCodexRateLimitMap(rl, ru.Timestamp, "token_count"); ok {
			ru.PrimaryUsedPct = usagePrimaryUsed(snap)
			ru.SecondaryUsedPct = usageSecondaryUsed(snap)
		}
	}

	// Extract model from info or top-level
	if m, ok := info["model"].(string); ok && m != "" {
		ru.Model = m
	} else if m, ok := obj["model"].(string); ok && m != "" {
		ru.Model = m
	}

	return ru
}

type requestUsageRepository interface {
	recordReliably(RequestUsage, float64) error
}

func persistRequestUsage(repository requestUsageRepository, usage RequestUsage, cost float64) bool {
	if err := repository.recordReliably(usage, cost); err != nil {
		log.Printf("analytics: durable usage write failed: %v", err)
		return false
	}
	return true
}

func (h *proxyHandler) recordUsage(a *Account, ru RequestUsage, admissions ...*policyAdmission) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if ru.PrimaryResetAt.IsZero() {
		ru.PrimaryResetAt = a.Usage.PrimaryResetAt
	}
	if ru.SecondaryResetAt.IsZero() {
		ru.SecondaryResetAt = a.Usage.SecondaryResetAt
	}
	if ru.PrimaryWindowMinutes == 0 {
		ru.PrimaryWindowMinutes = a.Usage.PrimaryWindowMinutes
	}
	if ru.SecondaryWindowMinutes == 0 {
		ru.SecondaryWindowMinutes = a.Usage.SecondaryWindowMinutes
	}
	a.mu.Unlock()
	a.applyRequestUsage(ru)
	if ru.UserID != "" {
		principalID, clientID := poolid.Split(ru.UserID)
		ru.UserID = principalID
		if ru.ClientCredentialID == "" {
			ru.ClientCredentialID = clientID
		}
	}
	h.pool.recordQuotaShareUsage(a, ru, time.Now())

	// Calculate cost before the durable usage transaction so the immutable
	// analytics fact and raw request commit together.
	var costUSD float64
	if h.pricing != nil {
		price, err := h.pricing.CalculateCost(ru)
		if err != nil {
			ru.PricingUnavailable = true
			log.Printf("pricing: %v", err)
		} else {
			costUSD = price
		}
		if costUSD > 0 {
			a.mu.Lock()
			a.Totals.TotalCostEstimate += costUSD
			a.mu.Unlock()
		}
	}
	durable := h.store != nil && persistRequestUsage(h.store, ru, costUSD)
	if durable && h.duckAnalytics != nil {
		h.duckAnalytics.Notify()
	}
	var admission *policyAdmission
	if len(admissions) > 0 {
		admission = admissions[0]
	}
	if admission.hasTokenBudget() {
		admission.recordAttemptUsage(ru.BillableTokens, durable)
	} else if h.passport != nil && ru.ClientCredentialID != "" && ru.BillableTokens > 0 {
		if err := h.passport.recordPolicyTokens(ru.ClientCredentialID, ru.BillableTokens, ru.Timestamp); err != nil {
			log.Printf("passport policy: record token usage: %v", err)
		}
	}
	if h.cfg != nil && h.cfg.debug.Load() {
		log.Printf("token_count: account=%s plan=%s user=%s origin=%s model=%s in=%d cached=%d out=%d reasoning=%d billable=%d cost=$%.6f primary=%.1f%% secondary=%.1f%%",
			ru.AccountID, ru.PlanType, ru.UserID, ru.OriginID, ru.Model, ru.InputTokens, ru.CachedInputTokens, ru.OutputTokens, ru.ReasoningTokens, ru.BillableTokens,
			costUSD, ru.PrimaryUsedPct*100, ru.SecondaryUsedPct*100)
	}
}

func (h *proxyHandler) recordCodexJSONUsage(a *Account, provider UsageParser, response map[string]any, requestID, userID, originID string, admission *policyAdmission) {
	if rateLimit, ok := response["rate_limit"].(map[string]any); ok {
		a.applyRateLimitObject(rateLimit)
	}
	usage := provider.ParseUsage(response)
	if usage == nil {
		return
	}
	usage.AccountID, usage.AccountType = a.ID, a.Type
	usage.UserID, usage.OriginID = userID, originID
	usage.ProxyRequestID = requestID
	usage.RequestID, _ = response["id"].(string)
	a.mu.Lock()
	usage.PlanType = a.PlanType
	a.mu.Unlock()
	h.recordUsage(a, *usage, admission)
}

func parseRequestUsage(obj map[string]any) *RequestUsage {
	usageMap, ok := obj["usage"].(map[string]any)
	if !ok {
		return nil
	}
	ru := &RequestUsage{Timestamp: time.Now(), InputTokenMode: "inclusive"}
	// Non-streaming chat completions report the OpenAI chat aliases instead of
	// the Responses names; without them the request records no usage at all.
	ru.InputTokens = readInt64(usageMap, "input_tokens")
	if ru.InputTokens == 0 {
		ru.InputTokens = readInt64(usageMap, "prompt_tokens")
	}
	ru.CachedInputTokens = readInt64(usageMap, "cached_input_tokens")
	if ru.CachedInputTokens == 0 {
		ru.CachedInputTokens = readInt64(usageMap, "cache_read_input_tokens")
	}
	if ru.CachedInputTokens == 0 {
		for _, key := range []string{"prompt_tokens_details", "input_tokens_details"} {
			if details, _ := usageMap[key].(map[string]any); details != nil {
				ru.CachedInputTokens = readInt64(details, "cached_tokens")
				if ru.CachedInputTokens != 0 {
					break
				}
			}
		}
	}
	ru.OutputTokens = readInt64(usageMap, "output_tokens")
	if ru.OutputTokens == 0 {
		ru.OutputTokens = readInt64(usageMap, "completion_tokens")
	}
	ru.ReasoningTokens = readInt64(usageMap, "reasoning_output_tokens")
	ru.BillableTokens = readInt64(usageMap, "billable_tokens")
	if ru.BillableTokens == 0 {
		ru.BillableTokens = clampNonNegative(ru.InputTokens - ru.CachedInputTokens + ru.OutputTokens)
	}
	if ru.InputTokens == 0 && ru.OutputTokens == 0 && ru.BillableTokens == 0 {
		return nil
	}
	if v, ok := obj["prompt_cache_key"].(string); ok {
		ru.PromptCacheKey = v
	}
	// Extract model from response object or top-level
	if m, ok := obj["model"].(string); ok && m != "" {
		ru.Model = m
	}
	return ru
}

func readInt64(m map[string]any, key string) int64 {
	if v, ok := m[key]; ok {
		switch t := v.(type) {
		case float64:
			return int64(t)
		case int64:
			return t
		case int:
			return int64(t)
		case json.Number:
			if n, err := t.Int64(); err == nil {
				return n
			}
		}
	}
	return 0
}

func readFloat64(m map[string]any, key string) float64 {
	if v, ok := m[key]; ok {
		switch t := v.(type) {
		case float64:
			return t
		case int64:
			return float64(t)
		case int:
			return float64(t)
		case json.Number:
			if f, err := t.Float64(); err == nil {
				return f
			}
		}
	}
	return 0
}

func (h *proxyHandler) updateUsageFromBody(a *Account, sample []byte, userID, originID string, admissions ...*policyAdmission) {
	if a == nil || len(sample) == 0 {
		return
	}
	lines := bytes.Split(sample, []byte("\n"))
	for _, line := range lines {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		}
		if bytes.Equal(line, []byte("[DONE]")) {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal(line, &obj); err != nil {
			continue
		}

		// Handle Codex token_count events: {type: "token_count", info: {...}, rate_limits: {...}}
		if objType, _ := obj["type"].(string); objType == "token_count" {
			ru := parseTokenCountEvent(obj)
			if ru != nil {
				ru.AccountID = a.ID
				ru.UserID = userID
				ru.OriginID = originID
				ru.AccountType = a.Type
				a.mu.Lock()
				ru.PlanType = a.PlanType
				a.mu.Unlock()
				h.recordUsage(a, *ru, admissions...)
			}
			// Also apply rate limits from token_count
			if rl, ok := obj["rate_limits"].(map[string]any); ok {
				a.applyRateLimitsFromTokenCount(rl)
			}
			continue
		}

		// Legacy: rate_limit at top level
		if rl, ok := obj["rate_limit"].(map[string]any); ok {
			a.applyRateLimitObject(rl)
		}

		// Legacy: response object with usage
		if resp, ok := obj["response"].(map[string]any); ok {
			if rl, ok := resp["rate_limit"].(map[string]any); ok {
				a.applyRateLimitObject(rl)
			}
			if ru := parseRequestUsage(resp); ru != nil {
				ru.AccountID = a.ID
				ru.UserID = userID
				ru.OriginID = originID
				ru.AccountType = a.Type
				a.mu.Lock()
				ru.PlanType = a.PlanType
				a.mu.Unlock()
				h.recordUsage(a, *ru, admissions...)
			}
		}

		// Legacy: direct usage object
		if ru := parseRequestUsage(obj); ru != nil {
			ru.AccountID = a.ID
			ru.UserID = userID
			ru.OriginID = originID
			ru.AccountType = a.Type
			a.mu.Lock()
			ru.PlanType = a.PlanType
			a.mu.Unlock()
			h.recordUsage(a, *ru, admissions...)
		}
	}
}
