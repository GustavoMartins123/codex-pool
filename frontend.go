package main

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"codex-pool-proxy/internal/clientip"
	"codex-pool-proxy/internal/pricing"
	"codex-pool-proxy/internal/routing"
)

//go:embed templates/cute_code_landing.html templates/og-image.png templates/og-image-transparent.webp templates/favicon.png
var friendContent embed.FS

//go:embed web/dist/index.html web/dist/assets/*
var signalRoomContent embed.FS

func (h *proxyHandler) serveFavicon(w http.ResponseWriter, r *http.Request) {
	data, err := friendContent.ReadFile("templates/favicon.png")
	if err != nil {
		http.Error(w, "favicon not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func (h *proxyHandler) servePassportSPA(w http.ResponseWriter, r *http.Request) {
	data, err := signalRoomContent.ReadFile("web/dist/index.html")
	if err != nil {
		http.Error(w, "internal error: signal room missing", http.StatusInternalServerError)
		return
	}
	noStore(w)
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self'; font-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (h *proxyHandler) serveSignalRoomAsset(w http.ResponseWriter, r *http.Request) {
	assetPath := strings.TrimPrefix(r.URL.Path, "/")
	data, err := signalRoomContent.ReadFile("web/dist/" + assetPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if contentType := mime.TypeByExtension(filepath.Ext(assetPath)); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(data)
}

func (h *proxyHandler) serveOGImage(w http.ResponseWriter, r *http.Request) {
	data, err := friendContent.ReadFile("templates/og-image.png")
	if err != nil {
		http.Error(w, "image not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(data)
}

func (h *proxyHandler) serveHeroImage(w http.ResponseWriter, r *http.Request) {
	data, err := friendContent.ReadFile("templates/og-image-transparent.webp")
	if err != nil {
		http.Error(w, "image not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(data)
}

var errInvalidPublicHost = errors.New("invalid request Host; configure PUBLIC_URL or send a valid Host header")

func (h *proxyHandler) getEffectivePublicURL(r *http.Request) (string, error) {
	return effectivePublicURL(h.passportConfig.publicURL, r)
}

// effectivePublicURL returns the configured public URL, or the origin of r
// when none is configured. An inferred host must be safe to put in a setup
// script.
func effectivePublicURL(configured string, r *http.Request) (string, error) {
	if configured != "" {
		return configured, nil
	}
	// Infer from request
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Host
	// The inferred URL is interpolated into setup scripts, and Go accepts
	// shell metacharacters such as $, ( and ' in Host headers.
	if !inferredHostPattern.MatchString(host) {
		return "", errInvalidPublicHost
	}
	origin := scheme + "://" + host
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Hostname() == "" || strings.HasPrefix(host, "[") && net.ParseIP(parsed.Hostname()) == nil {
		return "", errInvalidPublicHost
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return "", errInvalidPublicHost
		}
	}
	return origin, nil
}

var inferredHostPattern = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9.-]+)(:[0-9]{1,5})?$`)

func wantsPowerShell(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("shell"))) {
	case "powershell", "pwsh", "ps", "ps1":
		return true
	default:
		return false
	}
}

// maxSetupTokenLength bounds path tokens well above the 32-character
// base64url config download nonces minted by mintConfigDownloadNonce.
const maxSetupTokenLength = 128

// validSetupToken reports whether a path token has the shape of a config
// download nonce. Setup scripts interpolate the token into shell and
// PowerShell source, so anything outside the base64url alphabet is rejected
// before a script is rendered.
func validSetupToken(token string) bool {
	if token == "" || len(token) > maxSetupTokenLength {
		return false
	}
	for _, c := range token {
		if c != '-' && c != '_' && !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// hashAccountID creates a short anonymized hash of an account identifier
func hashAccountID(id string) string {
	h := sha256.Sum256([]byte(id + "pool-salt-2024"))
	return hex.EncodeToString(h[:])[:12]
}

// formatPlanWithTier appends the rate limit tier suffix (e.g. "max 20x") if available.
func formatPlanWithTier(planType, tier string) string {
	switch tier {
	case "default_claude_max_20x":
		return planType + " 20x"
	case "default_claude_max_5x":
		return planType + " 5x"
	default:
		return planType
	}
}

// PoolStats represents anonymized pool statistics
type PoolStats struct {
	TotalAccounts    int               `json:"total_accounts"`
	ActiveAccounts   int               `json:"active_accounts"`
	Accounts         []AccountStats    `json:"accounts"`
	AggregateUsage   AggregateStats    `json:"aggregate"`
	CapacityAnalysis *CapacityAnalysis `json:"capacity_analysis,omitempty"`
	Last24hTokens    int64             `json:"last_24h_tokens"`
	DailyCosts       []DailyCostEntry  `json:"daily_costs,omitempty"`
	CyberPolicy      CyberPolicyStats  `json:"cyber_policy"`
	// AntigravityClient is set for the pool-wide view when the pool holds
	// Antigravity accounts.
	AntigravityClient *AntigravityClientStatus `json:"antigravity_client,omitempty"`
	GeneratedAt       time.Time                `json:"generated_at"`
}

// CyberPolicyStats summarizes how often the cyber_policy safety net
// has fired since process start. Operators read this to alert when
// suppressions happen without successful swaps (i.e. the cyber pool
// is depleted) or when synthetic refusals are being emitted.
type CyberPolicyStats struct {
	// Healthy is true when there's been at least one cyber_policy
	// detection AND every detection was paired with either a
	// successful swap or a buffered/4xx retry. False when suppressions
	// fell back to synthetic refusal (no cyber candidate available).
	Healthy bool `json:"healthy"`
	// CyberCandidatesAvailable is the count of live, non-disabled
	// cyber_access accounts in the pool right now. Zero means the
	// next cyber_policy hit will fall back to a synthetic refusal.
	CyberCandidatesAvailable int `json:"cyber_candidates_available"`
	// Counters by action: "suppressed_ws", "suppressed_sse",
	// "suppressed_buffered", "swap_succeeded", "swap_no_candidate",
	// "retry_buffered", "retry_4xx".
	Counters map[string]int64 `json:"counters"`
	// PerAccount["shiv_1"]["suppressed_ws"] = 5 — useful when you
	// want to see which non-cyber account is hitting the policy
	// classifier most often.
	PerAccount map[string]map[string]int64 `json:"per_account,omitempty"`
}

type AccountStats struct {
	ID                        string            `json:"id"` // hashed
	Type                      string            `json:"type"`
	PlanType                  string            `json:"plan_type"`
	ResetWindows              ResetWindowPolicy `json:"reset_windows"`
	Status                    string            `json:"status"` // healthy, degraded, cooldown, verification_required, needs_login, dead
	NeedsLogin                bool              `json:"needs_login,omitempty"`
	AuthError                 string            `json:"auth_error,omitempty"`
	NeedsVerification         bool              `json:"needs_verification,omitempty"`
	HealthBlocked             bool              `json:"health_blocked,omitempty"`
	Penalty                   float64           `json:"penalty"`
	PrimaryWindowUsed         float64           `json:"primary_window_used_pct"`
	SecondaryWindowUsed       float64           `json:"secondary_window_used_pct"`
	PrimaryWindowAvailable    bool              `json:"primary_window_available"`
	SecondaryWindowAvailable  bool              `json:"secondary_window_available"`
	PrimaryUsageReported      bool              `json:"primary_usage_reported"`
	SecondaryUsageReported    bool              `json:"secondary_usage_reported"`
	PrimaryResetMinutes       int               `json:"primary_reset_minutes"`
	SecondaryResetMinutes     int               `json:"secondary_reset_minutes"`
	PrimaryWindowMinutes      int               `json:"primary_window_minutes"`
	SecondaryWindowMinutes    int               `json:"secondary_window_minutes"`
	PrimaryPaceRatio          float64           `json:"primary_pace_ratio"`
	SecondaryPaceRatio        float64           `json:"secondary_pace_ratio"`
	AccountAddedAt            string            `json:"account_added_at,omitempty"`
	TotalInputTokens          int64             `json:"total_input_tokens"`
	TotalCachedTokens         int64             `json:"total_cached_tokens"`
	TotalOutputTokens         int64             `json:"total_output_tokens"`
	TotalReasoningTokens      int64             `json:"total_reasoning_tokens"`
	TotalBillableTokens       int64             `json:"total_billable_tokens"`
	Last24hTokens             int64             `json:"last_24h_tokens"`
	CacheHitRate              float64           `json:"cache_hit_rate_pct"`
	CreditsBalance            float64           `json:"credits_balance,omitempty"`
	HasCredits                bool              `json:"has_credits"`
	Score                     float64           `json:"score"`
	ScoreTooltip              string            `json:"score_tooltip,omitempty"`
	IsPrimary                 bool              `json:"is_primary"` // highest score for this provider type
	SubscriptionCostMonthly   float64           `json:"subscription_cost_monthly"`
	SubscriptionSpend         float64           `json:"subscription_spend"`
	SubscriptionBillingCycles int               `json:"subscription_billing_cycles"`
	CostTrackingStartedAt     string            `json:"cost_tracking_started_at,omitempty"`
	SubscriptionLabel         string            `json:"subscription_label"`
	APICostEstimate           float64           `json:"api_cost_estimate"` // all-time
	APICostLast30d            float64           `json:"api_cost_last_30d"` // last 30 days
	ROI                       float64           `json:"roi"`               // all-time API value / subscription spend
	ResetCreditsAvailable     int               `json:"reset_credits_available"`
	ResetCreditExpirations    []string          `json:"reset_credit_expirations,omitempty"`
	ResetCreditsKnown         bool              `json:"reset_credits_known"`
	BillingActiveUntil        string            `json:"billing_active_until,omitempty"`
	BillingPeriod             string            `json:"billing_period,omitempty"`
	BillingWillRenew          *bool             `json:"billing_will_renew,omitempty"`
	BillingUnsupported        bool              `json:"billing_unsupported,omitempty"`

	TokenPlanCredits      *QwenCreditSnapshot `json:"token_plan_credits,omitempty"`
	TokenPlanCreditsError string              `json:"token_plan_credits_error,omitempty"`

	// QuotaFamilies splits an Antigravity account's quota by model family.
	QuotaFamilies []AccountQuotaFamily `json:"quota_families,omitempty"`
}

type AggregateStats struct {
	TotalInputTokens         int64                          `json:"total_input_tokens"`
	TotalCachedTokens        int64                          `json:"total_cached_tokens"`
	TotalOutputTokens        int64                          `json:"total_output_tokens"`
	TotalReasoningTokens     int64                          `json:"total_reasoning_tokens"`
	TotalBillableTokens      int64                          `json:"total_billable_tokens"`
	AvgPrimaryUsed           float64                        `json:"avg_primary_window_used_pct"`
	AvgSecondaryUsed         float64                        `json:"avg_secondary_window_used_pct"`
	OverallCacheHitRate      float64                        `json:"overall_cache_hit_rate_pct"`
	TotalAPICost             float64                        `json:"total_api_cost"`
	TotalSubscriptionCost    float64                        `json:"total_subscription_cost"`
	TotalSubscriptionMonthly float64                        `json:"total_subscription_monthly"`
	OverallROI               float64                        `json:"overall_roi"`
	CostByProvider           map[string]ProviderCostSummary `json:"cost_by_provider,omitempty"`
}

// CapacityAnalysis contains token capacity estimation data for the stats API.
type CapacityAnalysis struct {
	TotalSamples int64                       `json:"total_samples"`
	Plans        map[string]PlanCapacityInfo `json:"plans"`
	ModelFormula string                      `json:"model_formula"`
}

type PlanCapacityInfo struct {
	SampleCount                int64   `json:"sample_count"`
	Confidence                 string  `json:"confidence"`
	TotalInputTokens           int64   `json:"total_input_tokens"`
	TotalOutputTokens          int64   `json:"total_output_tokens"`
	TotalCachedTokens          int64   `json:"total_cached_tokens"`
	TotalReasoningTokens       int64   `json:"total_reasoning_tokens"`
	OutputMultiplier           float64 `json:"output_multiplier"`
	EstimatedPrimaryCapacity   int64   `json:"estimated_5h_capacity"`
	EstimatedSecondaryCapacity int64   `json:"estimated_7d_capacity"`
}

// quotaPaceRatio compares current quota consumption with an even burn across
// the elapsed portion of a reset window. Values over one will exhaust the
// window early if the current pace holds.
func quotaPaceRatio(usedPercent float64, resetMinutes, windowMinutes int) float64 {
	if usedPercent <= 0 || resetMinutes <= 0 || windowMinutes <= 0 || resetMinutes >= windowMinutes {
		return 0
	}
	elapsed := windowMinutes - resetMinutes
	// Usage is reported in percentage-point increments. Before one point of
	// even-burn budget has elapsed, extrapolating the first non-zero reading is
	// dominated by measurement resolution (for example, 1% in 23 minutes of a
	// seven-day window appears to be 62.6%/day).
	if float64(elapsed) < float64(windowMinutes)/100 {
		return 0
	}
	return usedPercent / (100 * float64(elapsed) / float64(windowMinutes))
}

func (h *proxyHandler) handlePoolStats(w http.ResponseWriter, r *http.Request) {
	h.writePoolStats(w, h.requestVisiblePool(r).allAccounts(), true)
}

// writePoolStats reports the given accounts. Pool-wide figures that cover
// accounts outside that set (plan capacity, global hourly throughput, daily
// costs, cyber-policy counters) are included only when global is set.
func (h *proxyHandler) writePoolStats(w http.ResponseWriter, accounts []*Account, global bool) {
	stats := PoolStats{
		TotalAccounts: len(accounts),
		Accounts:      []AccountStats{},
		GeneratedAt:   time.Now(),
	}

	var totalInput, totalCached, totalOutput, totalReasoning, totalBillable int64
	var primarySum, secondarySum float64
	var primaryCount, secondaryCount int
	activeCount := 0
	last24hByAccount := make(map[string]int64)
	if h.store != nil {
		if recent, err := h.store.getRecentRequestUsage(1); err == nil {
			for _, usage := range recent {
				throughput := usage.InputTokens + usage.OutputTokens
				if usage.AccountType == AccountTypeClaude {
					throughput += usage.CachedInputTokens
				}
				last24hByAccount[usage.AccountID] += throughput
			}
		}
	}

	for _, acc := range accounts {
		acc.mu.Lock()

		status := "healthy"
		healthBlocked := accountHealthBlockedLocked(acc)
		needsLogin := acc.NeedsLogin
		needsVerification := acc.NeedsVerification || strings.TrimSpace(acc.VerificationURL) != ""
		// A retired account that only a relogin recovers (revoked session)
		// reads as relogin; an operator switch-off keeps reading as offline.
		if (acc.Dead || acc.Disabled) && !(acc.Dead && needsLogin) {
			status = "dead"
		} else if needsLogin {
			status = "needs_login"
		} else if needsVerification {
			status = "verification_required"
		} else if accountCoolingDownLocked(acc, stats.GeneratedAt) || accountUsageExhaustedLocked(h.pool.antigravity, acc) {
			status = "cooldown"
		} else if healthBlocked || acc.Penalty > 2.0 {
			status = "degraded"
		}
		if !healthBlocked && (status == "healthy" || status == "degraded") {
			activeCount++
		}

		accType := string(acc.Type)

		var quotaFamilies []AccountQuotaFamily
		if acc.Type == AccountTypeAntigravity && h.pool.antigravity != nil && h.pool.antigravity.models != nil {
			if snapshot, ok := h.pool.antigravity.models.AccountSnapshot(acc.ID); ok {
				quotaFamilies = antigravityQuotaFamilies(snapshot.QuotaSummary, stats.GeneratedAt)
			}
		}

		cacheHitRate := float64(0)
		if acc.Totals.TotalInputTokens > 0 {
			cacheHitRate = float64(acc.Totals.TotalCachedTokens) / float64(acc.Totals.TotalInputTokens) * 100
		}

		primaryReset := 0
		secondaryReset := 0
		if !acc.Usage.PrimaryResetAt.IsZero() {
			primaryReset = int(time.Until(acc.Usage.PrimaryResetAt).Minutes())
			if primaryReset < 0 {
				primaryReset = 0
			}
		}
		if !acc.Usage.SecondaryResetAt.IsZero() {
			secondaryReset = int(time.Until(acc.Usage.SecondaryResetAt).Minutes())
			if secondaryReset < 0 {
				secondaryReset = 0
			}
		}

		primaryUsed := accountPrimaryUsageLocked(acc) * 100
		secondaryUsed := accountSecondaryUsageLocked(acc) * 100
		primaryAvailable := usagePrimaryWindowAvailable(acc.Usage)
		secondaryAvailable := usageSecondaryWindowAvailable(acc.Usage)
		primaryReported := primaryAvailable
		secondaryReported := secondaryAvailable
		if acc.Type == AccountTypeAntigravity || acc.Type == AccountTypeZAI {
			primaryReported = acc.Usage.PrimaryUsageReported
			secondaryReported = acc.Usage.SecondaryUsageReported
		}
		credits := acc.qwen.Credits
		creditsError := acc.qwen.CreditsError
		if acc.Type == AccountTypeQwen && !qwenCreditsCurrent(credits, stats.GeneratedAt) {
			credits = nil
			primaryAvailable, secondaryAvailable = false, false
			primaryReported, secondaryReported = false, false
			primaryUsed, secondaryUsed = 0, 0
			if creditsError == "" {
				creditsError = "Token Plan credit data is unavailable or expired; refresh the balance"
			}
		}

		breakdown := routing.QuotaScore{}
		score := float64(0)
		if !acc.Dead && !acc.Disabled && !healthBlocked {
			breakdown = scoreAccountBreakdownLocked(acc, stats.GeneratedAt)
			score = breakdown.Score
		}
		scoreTooltip := scoreTooltipFromBreakdownLocked(acc, stats.GeneratedAt, breakdown)

		billingUntil := ""
		if !acc.codex.SubscriptionActiveUntil.IsZero() {
			billingUntil = acc.codex.SubscriptionActiveUntil.UTC().Format(time.RFC3339)
		}

		as := AccountStats{
			ID:                       hashAccountID(acc.ID),
			Type:                     accType,
			PlanType:                 formatPlanWithTier(acc.PlanType, acc.RateLimitTier),
			ResetWindows:             resetWindowPolicy(acc.Type, acc.PlanType),
			Status:                   status,
			NeedsLogin:               needsLogin,
			AuthError:                acc.AuthError,
			NeedsVerification:        needsVerification,
			HealthBlocked:            healthBlocked,
			Penalty:                  acc.Penalty,
			PrimaryWindowUsed:        primaryUsed,
			SecondaryWindowUsed:      secondaryUsed,
			PrimaryWindowAvailable:   primaryAvailable,
			SecondaryWindowAvailable: secondaryAvailable,
			PrimaryUsageReported:     primaryReported,
			SecondaryUsageReported:   secondaryReported,
			PrimaryResetMinutes:      primaryReset,
			SecondaryResetMinutes:    secondaryReset,
			PrimaryWindowMinutes:     acc.Usage.PrimaryWindowMinutes,
			SecondaryWindowMinutes:   acc.Usage.SecondaryWindowMinutes,
			PrimaryPaceRatio:         quotaPaceRatio(primaryUsed, primaryReset, acc.Usage.PrimaryWindowMinutes),
			SecondaryPaceRatio:       quotaPaceRatio(secondaryUsed, secondaryReset, acc.Usage.SecondaryWindowMinutes),
			AccountAddedAt:           acc.AddedAt.UTC().Format(time.RFC3339),
			TotalInputTokens:         acc.Totals.TotalInputTokens,
			TotalCachedTokens:        acc.Totals.TotalCachedTokens,
			TotalOutputTokens:        acc.Totals.TotalOutputTokens,
			TotalReasoningTokens:     acc.Totals.TotalReasoningTokens,
			TotalBillableTokens:      acc.Totals.TotalBillableTokens,
			Last24hTokens:            last24hByAccount[acc.ID],
			CacheHitRate:             cacheHitRate,
			HasCredits:               acc.Usage.HasCredits,
			CreditsBalance:           acc.Usage.CreditsBalance,
			TokenPlanCredits:         credits,
			TokenPlanCreditsError:    creditsError,
			Score:                    score,
			ScoreTooltip:             scoreTooltip,
			ResetCreditsAvailable:    acc.codex.ResetCreditsAvailable,
			ResetCreditsKnown:        !acc.codex.ResetCreditsRetrievedAt.IsZero(),
			BillingActiveUntil:       billingUntil,
			BillingPeriod:            acc.codex.SubscriptionBillingPeriod,
			BillingWillRenew:         acc.codex.SubscriptionWillRenew,
			BillingUnsupported:       acc.codex.SubscriptionUnsupported,
			QuotaFamilies:            quotaFamilies,
		}
		for _, credit := range acc.codex.RateLimitResetCredits {
			as.ResetCreditExpirations = append(as.ResetCreditExpirations, credit.ExpiresAt.UTC().Format(time.RFC3339Nano))
		}

		totalInput += acc.Totals.TotalInputTokens
		totalCached += acc.Totals.TotalCachedTokens
		totalOutput += acc.Totals.TotalOutputTokens
		totalReasoning += acc.Totals.TotalReasoningTokens
		totalBillable += acc.Totals.TotalBillableTokens
		if primaryReported {
			primarySum += accountPrimaryUsageLocked(acc)
			primaryCount++
		}
		if secondaryReported {
			secondarySum += accountSecondaryUsageLocked(acc)
			secondaryCount++
		}

		acc.mu.Unlock()
		stats.Accounts = append(stats.Accounts, as)
	}

	// Mark the highest-scoring account per provider type as primary
	highestScore := make(map[string]float64)
	highestIdx := make(map[string]int)
	for i, as := range stats.Accounts {
		if !as.HealthBlocked && (as.Status == "healthy" || as.Status == "degraded") && as.Score > highestScore[as.Type] {
			highestScore[as.Type] = as.Score
			highestIdx[as.Type] = i
		}
	}
	for _, idx := range highestIdx {
		stats.Accounts[idx].IsPrimary = true
	}

	stats.ActiveAccounts = activeCount

	overallCacheRate := float64(0)
	if totalInput > 0 {
		overallCacheRate = float64(totalCached) / float64(totalInput) * 100
	}

	avgPrimary := float64(0)
	avgSecondary := float64(0)
	if primaryCount > 0 {
		avgPrimary = (primarySum / float64(primaryCount)) * 100
	}
	if secondaryCount > 0 {
		avgSecondary = (secondarySum / float64(secondaryCount)) * 100
	}

	stats.AggregateUsage = AggregateStats{
		TotalInputTokens:     totalInput,
		TotalCachedTokens:    totalCached,
		TotalOutputTokens:    totalOutput,
		TotalReasoningTokens: totalReasoning,
		TotalBillableTokens:  totalBillable,
		AvgPrimaryUsed:       avgPrimary,
		AvgSecondaryUsed:     avgSecondary,
		OverallCacheHitRate:  overallCacheRate,
	}

	// Load capacity analysis from store
	if global && h.store != nil {
		caps, err := h.store.loadAllPlanCapacity()
		if err == nil && len(caps) > 0 {
			analysis := &CapacityAnalysis{
				Plans:        make(map[string]PlanCapacityInfo),
				ModelFormula: "effective = input + (cached × 0.1) + (output × mult) + (reasoning × mult)",
			}
			for planType, cap := range caps {
				analysis.TotalSamples += cap.SampleCount
				confidence := "low"
				if cap.SampleCount >= 20 {
					confidence = "high"
				} else if cap.SampleCount >= 5 {
					confidence = "medium"
				}
				mult := cap.OutputMultiplier
				if mult == 0 {
					mult = 4.0
				}
				var estPrimary, estSecondary int64
				if cap.EffectivePerPrimaryPct > 0 {
					estPrimary = int64(cap.EffectivePerPrimaryPct)
				}
				if cap.EffectivePerSecondaryPct > 0 {
					estSecondary = int64(cap.EffectivePerSecondaryPct)
				}
				analysis.Plans[planType] = PlanCapacityInfo{
					SampleCount:                cap.SampleCount,
					Confidence:                 confidence,
					TotalInputTokens:           cap.TotalInputTokens,
					TotalOutputTokens:          cap.TotalOutputTokens,
					TotalCachedTokens:          cap.TotalCachedTokens,
					TotalReasoningTokens:       cap.TotalReasoningTokens,
					OutputMultiplier:           mult,
					EstimatedPrimaryCapacity:   estPrimary,
					EstimatedSecondaryCapacity: estSecondary,
				}
			}
			stats.CapacityAnalysis = analysis
		}
	}

	// Include last 24h tokens aggregate from hourly buckets
	if global && h.store != nil {
		if hourly, err := h.store.getGlobalHourlyUsage(24); err == nil {
			for _, hu := range hourly {
				throughput := hu.InputTokens + hu.OutputTokens
				if hu.AccountType == string(AccountTypeClaude) {
					throughput += hu.CachedTokens
				}
				stats.Last24hTokens += throughput
			}
		}
	}

	// Populate cost data from analytics store
	if h.duckAnalytics != nil {
		// Per-account costs and their measurement periods.
		allTimeCostStats, err := h.duckAnalytics.getAllTimeAccountCostStats()
		if err != nil {
			log.Printf("pool stats: read all-time costs: %v", err)
			http.Error(w, "cost analytics unavailable", http.StatusInternalServerError)
			return
		}
		last30dCosts, err := h.duckAnalytics.getCostByAccount(30)
		if err != nil {
			log.Printf("pool stats: read last 30 days of costs: %v", err)
			http.Error(w, "cost analytics unavailable", http.StatusInternalServerError)
			return
		}

		// Build account ID -> real ID mapping for cost lookup
		// (stats use hashed IDs, costs use real IDs)
		accountIDMap := make(map[string]string) // hashed -> real
		accountAddedAt := make(map[string]time.Time)
		for _, acc := range accounts {
			acc.mu.Lock()
			accountIDMap[hashAccountID(acc.ID)] = acc.ID
			accountAddedAt[acc.ID] = acc.AddedAt
			acc.mu.Unlock()
		}

		// Update per-account cost fields
		for i := range stats.Accounts {
			as := &stats.Accounts[i]
			realID := accountIDMap[as.ID]

			subCost, subLabel := pricing.SubscriptionCost(AccountType(as.Type), accountPlanForSubscription(as.PlanType))
			if acc := h.pool.getLocked(realID); acc != nil {
				acc.mu.Lock()
				if acc.MonthlyCost > 0 {
					subCost = acc.MonthlyCost
				}
				acc.mu.Unlock()
			}
			costStats := allTimeCostStats[realID]
			as.SubscriptionCostMonthly = subCost
			as.SubscriptionLabel = subLabel
			as.APICostEstimate = costStats.CostUSD
			as.APICostLast30d = last30dCosts[realID]
			spendStart := accountAddedAt[realID]
			if spendStart.IsZero() {
				// Legacy in-memory fixtures can lack an admission timestamp. Keep
				// historical cost data as their compatibility fallback only.
				spendStart = costStats.FirstSeen
			}
			if spendStart.IsZero() {
				// A paid account with no recorded API use still consumed its current
				// subscription billing cycle.
				spendStart = stats.GeneratedAt
			}
			as.CostTrackingStartedAt = spendStart.UTC().Format(time.RFC3339)
			as.SubscriptionSpend, as.SubscriptionBillingCycles = pricing.EstimateSubscriptionSpend(subCost, spendStart, stats.GeneratedAt)
			if as.SubscriptionSpend > 0 {
				as.ROI = as.APICostEstimate / as.SubscriptionSpend
			}
		}

		// Provider-level aggregation
		providerCosts := make(map[string]ProviderCostSummary)
		for i := range stats.Accounts {
			as := &stats.Accounts[i]
			pcs := providerCosts[as.Type]
			pcs.APICost += as.APICostEstimate
			pcs.SubscriptionCost += as.SubscriptionSpend
			pcs.MonthlySubscriptionCost += as.SubscriptionCostMonthly
			pcs.AccountCount++
			providerCosts[as.Type] = pcs
		}
		for k, pcs := range providerCosts {
			if pcs.SubscriptionCost > 0 {
				pcs.ROI = pcs.APICost / pcs.SubscriptionCost
			}
			providerCosts[k] = pcs
		}
		stats.AggregateUsage.CostByProvider = providerCosts

		// Pool-level ROI covers the same current-account set on both sides.
		// Historical API value from removed accounts cannot be compared with the
		// subscription spend of only the accounts still in the pool.
		var totalAPICost, totalSubCost, totalSubMonthly float64
		for _, pcs := range providerCosts {
			totalAPICost += pcs.APICost
			totalSubCost += pcs.SubscriptionCost
			totalSubMonthly += pcs.MonthlySubscriptionCost
		}
		stats.AggregateUsage.TotalAPICost = totalAPICost
		stats.AggregateUsage.TotalSubscriptionCost = totalSubCost
		stats.AggregateUsage.TotalSubscriptionMonthly = totalSubMonthly
		if totalSubCost > 0 {
			stats.AggregateUsage.OverallROI = totalAPICost / totalSubCost
		}

		// Daily cost trend for chart
		if global {
			dailyCosts, err := h.duckAnalytics.getDailyCosts(30)
			if err != nil {
				log.Printf("pool stats: read daily costs: %v", err)
				http.Error(w, "cost analytics unavailable", http.StatusInternalServerError)
				return
			}
			stats.DailyCosts = dailyCosts
		}
	}

	if global {
		stats.CyberPolicy = h.computeCyberPolicyStats(accounts)
		if h.pool != nil && h.pool.antigravity != nil {
			for _, account := range accounts {
				if account != nil && account.Type == AccountTypeAntigravity {
					status := antigravityClientStatus(h.pool.antigravity, time.Now())
					stats.AntigravityClient = &status
					break
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stats)
}

// computeCyberPolicyStats summarises the metrics counters for the
// pool-stats UI/API. Healthy means: either no suppressions fired yet,
// or every suppression event was paired with a successful swap or a
// buffered/4xx retry — i.e. no synthetic-refusal fallbacks AND there's
// still a cyber candidate available for the next hit.
func (h *proxyHandler) computeCyberPolicyStats(accounts []*Account) CyberPolicyStats {
	out := CyberPolicyStats{
		Counters:   map[string]int64{},
		PerAccount: map[string]map[string]int64{},
	}

	now := time.Now()
	for _, a := range accounts {
		a.mu.Lock()
		if a.codex.CyberAccess && !a.Dead && !a.Disabled && !accountHealthBlockedLocked(a) &&
			(a.ExpiresAt.IsZero() || a.ExpiresAt.After(now) || h.cfg.disableRefresh) {
			out.CyberCandidatesAvailable++
		}
		a.mu.Unlock()
	}

	if h.metrics == nil {
		out.Healthy = out.CyberCandidatesAvailable > 0
		return out
	}

	snap := h.metrics.cyberPolicySnapshot()
	for k, v := range snap {
		out.Counters[k.action] += v
		if k.account != "" {
			perAcc, ok := out.PerAccount[k.account]
			if !ok {
				perAcc = map[string]int64{}
				out.PerAccount[k.account] = perAcc
			}
			perAcc[k.action] += v
		}
	}

	suppressions := out.Counters["suppressed_ws"] + out.Counters["suppressed_sse"] + out.Counters["suppressed_buffered"]
	resolutions := out.Counters["swap_succeeded"] + out.Counters["retry_buffered"] + out.Counters["retry_4xx"]
	noCandidate := out.Counters["swap_no_candidate"]

	switch {
	case suppressions == 0:
		out.Healthy = out.CyberCandidatesAvailable > 0
	case noCandidate > 0 || resolutions < suppressions:
		out.Healthy = false
	default:
		out.Healthy = out.CyberCandidatesAvailable > 0
	}
	return out
}

// accountPlanForSubscription normalizes plan type strings for subscription cost lookup.
func accountPlanForSubscription(planType string) string {
	// The plan type from the pool may include tier info like "pro 5x", "pro 20x"
	// Normalize for subscription lookup
	pt := strings.ToLower(strings.TrimSpace(planType))
	switch {
	case strings.Contains(pt, "20x"):
		return "max_20x"
	case strings.Contains(pt, "5x"):
		return "max_5x"
	case strings.Contains(pt, "team"):
		return "team"
	case strings.Contains(pt, "prolite"):
		return "prolite"
	case strings.Contains(pt, "pro"):
		return "pro"
	case strings.Contains(pt, "plus"):
		return "plus"
	case strings.Contains(pt, "coding"):
		return "coding_plan"
	case strings.Contains(pt, "zai"):
		return "coding_plan"
	default:
		return pt
	}
}

// handleWhoami reports only live Passport client credentials as pool users.
func (h *proxyHandler) handleWhoami(w http.ResponseWriter, r *http.Request) {
	var userID string
	var userType string
	originID := clientip.OriginID(r, h.originHashSalt())
	if h.passport != nil {
		identity, issuedAt, _, parsed := parsePoolCredentialRequest(r, h.passportConfig.verifySecrets(time.Now())...)
		if parsed {
			if _, _, allowed := h.passport.authorizeIssuedCredential(identity, issuedAt); allowed {
				userID = identity
				userType = "pool_user"
			}
		}
	}

	if userID == "" {
		userID = strings.TrimPrefix(originID, "ip_")
		userType = "anonymous"
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"user_id":   userID,
		"origin_id": originID,
		"type":      userType,
	})
}

// PoolUserStats represents a user's usage for the leaderboard.
type PoolUserStats struct {
	UserID              string    `json:"user_id"`
	TotalBillableTokens int64     `json:"total_billable_tokens"`
	TotalInputTokens    int64     `json:"total_input_tokens"`
	TotalOutputTokens   int64     `json:"total_output_tokens"`
	RequestCount        int64     `json:"request_count"`
	FirstSeen           time.Time `json:"first_seen"`
	LastSeen            time.Time `json:"last_seen"`
}

type PoolOriginStats struct {
	OriginID            string    `json:"origin_id"`
	TotalBillableTokens int64     `json:"total_billable_tokens"`
	TotalInputTokens    int64     `json:"total_input_tokens"`
	TotalOutputTokens   int64     `json:"total_output_tokens"`
	RequestCount        int64     `json:"request_count"`
	FirstSeen           time.Time `json:"first_seen"`
	LastSeen            time.Time `json:"last_seen"`
}

type AdminOriginStats struct {
	OriginID            string    `json:"origin_id"`
	RawIP               string    `json:"raw_ip,omitempty"`
	LastUserID          string    `json:"last_user_id,omitempty"`
	LastUserAgent       string    `json:"last_user_agent,omitempty"`
	LastPath            string    `json:"last_path,omitempty"`
	TotalBillableTokens int64     `json:"total_billable_tokens"`
	TotalInputTokens    int64     `json:"total_input_tokens"`
	TotalOutputTokens   int64     `json:"total_output_tokens"`
	RequestCount        int64     `json:"request_count"`
	FirstSeen           time.Time `json:"first_seen"`
	LastSeen            time.Time `json:"last_seen"`
}

// handlePoolUsers returns the public leaderboard of all users' usage.
func (h *proxyHandler) handlePoolUsers(w http.ResponseWriter, r *http.Request) {
	users, err := h.store.getAllUserUsage()
	if err != nil {
		http.Error(w, "failed to fetch user usage", http.StatusInternalServerError)
		return
	}

	// Convert to API format
	stats := make([]PoolUserStats, len(users))
	for i, u := range users {
		stats[i] = PoolUserStats{
			UserID:              u.UserID,
			TotalBillableTokens: u.TotalBillableTokens,
			TotalInputTokens:    u.TotalInputTokens,
			TotalOutputTokens:   u.TotalOutputTokens,
			RequestCount:        u.RequestCount,
			FirstSeen:           u.FirstSeen,
			LastSeen:            u.LastSeen,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"users":       stats,
		"total_users": len(stats),
	})
}

// handlePoolOrigins returns the public leaderboard of hashed incoming origin usage.
func (h *proxyHandler) handlePoolOrigins(w http.ResponseWriter, r *http.Request) {
	origins, err := h.store.getAllOriginUsage()
	if err != nil {
		http.Error(w, "failed to fetch origin usage", http.StatusInternalServerError)
		return
	}

	stats := make([]PoolOriginStats, len(origins))
	for i, origin := range origins {
		stats[i] = PoolOriginStats{
			OriginID:            origin.OriginID,
			TotalBillableTokens: origin.TotalBillableTokens,
			TotalInputTokens:    origin.TotalInputTokens,
			TotalOutputTokens:   origin.TotalOutputTokens,
			RequestCount:        origin.RequestCount,
			FirstSeen:           origin.FirstSeen,
			LastSeen:            origin.LastSeen,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"origins":       stats,
		"total_origins": len(stats),
	})
}

// handleAdminOrigins returns hashed origin usage joined with admin-only raw attribution metadata.
func (h *proxyHandler) handleAdminOrigins(w http.ResponseWriter, r *http.Request) {
	originFilter := strings.TrimSpace(r.URL.Query().Get("origin_id"))

	origins, err := h.store.getAllOriginUsage()
	if err != nil {
		http.Error(w, "failed to fetch origin usage", http.StatusInternalServerError)
		return
	}
	metas, err := h.store.getAllOriginMetadata()
	if err != nil {
		http.Error(w, "failed to fetch origin metadata", http.StatusInternalServerError)
		return
	}

	metaByID := make(map[string]OriginMetadata, len(metas))
	for _, meta := range metas {
		metaByID[meta.OriginID] = meta
	}

	stats := make([]AdminOriginStats, 0, len(origins))
	for _, origin := range origins {
		if originFilter != "" && origin.OriginID != originFilter {
			continue
		}
		meta := metaByID[origin.OriginID]
		firstSeen := origin.FirstSeen
		if firstSeen.IsZero() {
			firstSeen = meta.FirstSeen
		}
		lastSeen := origin.LastSeen
		if lastSeen.IsZero() {
			lastSeen = meta.LastSeen
		}
		stats = append(stats, AdminOriginStats{
			OriginID:            origin.OriginID,
			RawIP:               h.rawIPForAdmin(meta.RawIP),
			LastUserID:          meta.LastUserID,
			LastUserAgent:       meta.LastUserAgent,
			LastPath:            meta.LastPath,
			TotalBillableTokens: origin.TotalBillableTokens,
			TotalInputTokens:    origin.TotalInputTokens,
			TotalOutputTokens:   origin.TotalOutputTokens,
			RequestCount:        origin.RequestCount,
			FirstSeen:           firstSeen,
			LastSeen:            lastSeen,
		})
	}

	if originFilter != "" && len(stats) == 0 {
		if meta, ok := metaByID[originFilter]; ok {
			stats = append(stats, AdminOriginStats{
				OriginID:      meta.OriginID,
				RawIP:         meta.RawIP,
				LastUserID:    meta.LastUserID,
				LastUserAgent: meta.LastUserAgent,
				LastPath:      meta.LastPath,
				FirstSeen:     meta.FirstSeen,
				LastSeen:      meta.LastSeen,
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"origins":       stats,
		"total_origins": len(stats),
	})
}

// handleDailyBreakdown returns combined daily token usage from all accounts.
func (h *proxyHandler) handleDailyBreakdown(w http.ResponseWriter, r *http.Request) {
	type DayUsage struct {
		Date     string             `json:"date"`
		Surfaces map[string]float64 `json:"surfaces"`
		Total    float64            `json:"total"`
	}

	// Aggregate daily data from all accounts
	combined := make(map[string]*DayUsage) // date -> usage

	accounts := h.pool.allAccounts()
	for _, acc := range accounts {
		if acc.Type != AccountTypeCodex || acc.Dead || isPlaceholderAccount(acc) {
			continue
		}

		data, err := h.usagePoller().fetchDailyBreakdownData(acc)
		if err != nil {
			continue
		}

		for _, day := range data {
			if combined[day.Date] == nil {
				combined[day.Date] = &DayUsage{
					Date:     day.Date,
					Surfaces: make(map[string]float64),
				}
			}
			for surface, val := range day.Surfaces {
				combined[day.Date].Surfaces[surface] += val
				combined[day.Date].Total += val
			}
		}
	}

	// Convert to sorted slice
	var result []DayUsage
	for _, v := range combined {
		result = append(result, *v)
	}
	// Sort by date
	for i := 0; i < len(result); i++ {
		for j := i + 1; j < len(result); j++ {
			if result[i].Date > result[j].Date {
				result[i], result[j] = result[j], result[i]
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"days":          result,
		"account_count": len(accounts),
	})
}

// handleUserDaily returns a user's daily usage over the last N days.
func (h *proxyHandler) handleUserDaily(w http.ResponseWriter, r *http.Request) {
	// Extract user ID from path: /api/pool/users/:id/daily
	path := r.URL.Path
	path = strings.TrimPrefix(path, "/api/pool/users/")
	path = strings.TrimSuffix(path, "/daily")
	userID := path

	if userID == "" {
		http.Error(w, "user ID required", http.StatusBadRequest)
		return
	}

	// Get days parameter (default 30)
	days := 30
	if d := r.URL.Query().Get("days"); d != "" {
		if n, err := strconv.Atoi(d); err == nil && n > 0 && n <= 90 {
			days = n
		}
	}

	daily, err := h.store.getUserDailyUsage(userID, days)
	if err != nil {
		http.Error(w, "failed to fetch daily usage", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"user_id": userID,
		"days":    days,
		"daily":   daily,
	})
}

// handleUserHourly returns a user's hourly usage over the last N hours.
func (h *proxyHandler) handleUserHourly(w http.ResponseWriter, r *http.Request) {
	// Extract user ID from path: /api/pool/users/:id/hourly
	path := r.URL.Path
	path = strings.TrimPrefix(path, "/api/pool/users/")
	path = strings.TrimSuffix(path, "/hourly")
	userID := path

	if userID == "" {
		http.Error(w, "user ID required", http.StatusBadRequest)
		return
	}

	hours := 24
	if h := r.URL.Query().Get("hours"); h != "" {
		if n, err := strconv.Atoi(h); err == nil && n > 0 && n <= 168 {
			hours = n
		}
	}

	hourly, err := h.store.getUserHourlyUsage(userID, hours)
	if err != nil {
		http.Error(w, "failed to fetch hourly usage", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"user_id": userID,
		"hours":   hours,
		"hourly":  hourly,
	})
}

// handleGlobalHourly returns global hourly usage (all users combined) over the last N hours.
func (h *proxyHandler) handleGlobalHourly(w http.ResponseWriter, r *http.Request) {
	hours := 24
	if hParam := r.URL.Query().Get("hours"); hParam != "" {
		if n, err := strconv.Atoi(hParam); err == nil && n > 0 && n <= 168 {
			hours = n
		}
	}

	hourly, err := h.store.getGlobalHourlyUsage(hours)
	if err != nil {
		http.Error(w, "failed to fetch hourly usage", http.StatusInternalServerError)
		return
	}

	// Calculate aggregate totals for the period
	var totalBillable, totalInput, totalOutput, totalCached, totalReasoning, totalRequests int64
	for _, h := range hourly {
		totalBillable += h.BillableTokens
		totalInput += h.InputTokens
		totalOutput += h.OutputTokens
		totalCached += h.CachedTokens
		totalReasoning += h.ReasoningTokens
		totalRequests += h.RequestCount
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"hours":  hours,
		"hourly": hourly,
		"totals": map[string]int64{
			"billable_tokens":  totalBillable,
			"input_tokens":     totalInput,
			"output_tokens":    totalOutput,
			"cached_tokens":    totalCached,
			"reasoning_tokens": totalReasoning,
			"request_count":    totalRequests,
		},
	})
}
