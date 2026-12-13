package main

import (
	"strings"
	"time"
)

// averageUsage produces a synthetic usage payload across all alive accounts.
func (p *poolState) averageUsage() UsageSnapshot {
	return p.averageUsageByType("")
}

// averageUsageByType produces a synthetic usage payload for accounts of a specific type.
// If accountType is empty, averages across all accounts.
func (p *poolState) averageUsageByType(accountType AccountType) UsageSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var totalP, totalS float64
	var totalPW, totalSW float64
	var nP, nS float64
	var primaryCount, secondaryCount float64
	var n float64
	var latestPrimaryReset, latestSecondaryReset time.Time
	for _, a := range p.accounts {
		account := snapshotAccountUsage(a)
		if account.Dead || account.HealthBlocked {
			continue
		}
		if accountType != "" && account.Type != accountType {
			continue
		}
		usedP := account.Usage.PrimaryUsedPercent
		if usedP == 0 {
			usedP = account.Usage.PrimaryUsed
		}
		usedS := account.Usage.SecondaryUsedPercent
		if usedS == 0 {
			usedS = account.Usage.SecondaryUsed
		}
		if usagePrimaryWindowAvailable(account.Usage) {
			totalP += usedP
			primaryCount++
		}
		if usageSecondaryWindowAvailable(account.Usage) {
			totalS += usedS
			secondaryCount++
		}
		n++
		if account.Usage.PrimaryWindowMinutes > 0 {
			totalPW += float64(account.Usage.PrimaryWindowMinutes)
			nP += 1
		}
		if account.Usage.SecondaryWindowMinutes > 0 {
			totalSW += float64(account.Usage.SecondaryWindowMinutes)
			nS += 1
		}
		// Track latest reset times
		if !account.Usage.PrimaryResetAt.IsZero() && account.Usage.PrimaryResetAt.After(latestPrimaryReset) {
			latestPrimaryReset = account.Usage.PrimaryResetAt
		}
		if !account.Usage.SecondaryResetAt.IsZero() && account.Usage.SecondaryResetAt.After(latestSecondaryReset) {
			latestSecondaryReset = account.Usage.SecondaryResetAt
		}
	}
	if n == 0 {
		return UsageSnapshot{}
	}
	return UsageSnapshot{
		PrimaryUsed:            totalP / max(1, primaryCount),
		SecondaryUsed:          totalS / max(1, secondaryCount),
		PrimaryUsedPercent:     totalP / max(1, primaryCount),
		SecondaryUsedPercent:   totalS / max(1, secondaryCount),
		PrimaryWindowMinutes:   int(totalPW / max(1, nP)),
		SecondaryWindowMinutes: int(totalSW / max(1, nS)),
		PrimaryResetAt:         latestPrimaryReset,
		SecondaryResetAt:       latestSecondaryReset,
		RetrievedAt:            time.Now(),
	}
}

func max(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// PoolUtilization contains time-weighted utilization metrics for a provider or the whole pool.
type PoolUtilization struct {
	Provider                 string  `json:"provider"`
	TimeWeightedPrimaryPct   float64 `json:"time_weighted_primary_pct"`
	TimeWeightedSecondaryPct float64 `json:"time_weighted_secondary_pct"`
	AvailableAccounts        int     `json:"available_accounts"`
	TotalAccounts            int     `json:"total_accounts"`
	NextSecondaryResetIn     string  `json:"next_secondary_reset_in,omitempty"`
	ResetsIn24h              int     `json:"resets_in_24h"`
}

// timeWeightedUsage produces a time-weighted usage snapshot across all alive accounts.
func (p *poolState) timeWeightedUsage() UsageSnapshot {
	return p.timeWeightedUsageByType("")
}

// timeWeightedUsageByType produces a time-weighted usage snapshot for accounts of a specific type.
// Instead of simple averaging, it weights each account's utilization by how much time remains
// until its window resets. An account at 80% that resets in 2 hours contributes almost nothing,
// while one at 80% that resets in 6 days contributes heavily.
//
// Formula: effective_util = used_pct × min(time_to_reset, window_length) / window_length
func (p *poolState) timeWeightedUsageByType(accountType AccountType) UsageSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := time.Now()
	var totalEffP, totalEffS float64
	var totalPW, totalSW float64
	var nP, nS float64
	var primaryCount, secondaryCount float64
	var n float64
	var earliestPrimaryReset, earliestSecondaryReset time.Time

	for _, a := range p.accounts {
		account := snapshotAccountUsage(a)
		if account.Dead || account.HealthBlocked {
			continue
		}
		if accountType != "" && account.Type != accountType {
			continue
		}

		usedP := account.Usage.PrimaryUsedPercent
		if usedP == 0 {
			usedP = account.Usage.PrimaryUsed
		}
		usedS := account.Usage.SecondaryUsedPercent
		if usedS == 0 {
			usedS = account.Usage.SecondaryUsed
		}

		// Compute time weight for primary window
		primaryWeight := 1.0 // default: no reset info, use full weight (conservative)
		if !account.Usage.PrimaryResetAt.IsZero() && account.Usage.PrimaryResetAt.After(now) {
			timeToReset := account.Usage.PrimaryResetAt.Sub(now)
			if timeToReset > primaryWindowDuration {
				timeToReset = primaryWindowDuration
			}
			primaryWeight = float64(timeToReset) / float64(primaryWindowDuration)
		}

		// Compute time weight for secondary window
		secondaryWeight := 1.0 // default: no reset info, use full weight (conservative)
		if !account.Usage.SecondaryResetAt.IsZero() && account.Usage.SecondaryResetAt.After(now) {
			timeToReset := account.Usage.SecondaryResetAt.Sub(now)
			if timeToReset > secondaryWindowDuration {
				timeToReset = secondaryWindowDuration
			}
			secondaryWeight = float64(timeToReset) / float64(secondaryWindowDuration)
		}

		if usagePrimaryWindowAvailable(account.Usage) {
			totalEffP += usedP * primaryWeight
			primaryCount++
		}
		if usageSecondaryWindowAvailable(account.Usage) {
			totalEffS += usedS * secondaryWeight
			secondaryCount++
		}
		n++

		if account.Usage.PrimaryWindowMinutes > 0 {
			totalPW += float64(account.Usage.PrimaryWindowMinutes)
			nP += 1
		}
		if account.Usage.SecondaryWindowMinutes > 0 {
			totalSW += float64(account.Usage.SecondaryWindowMinutes)
			nS += 1
		}

		// Track earliest reset times (soonest capacity refill)
		if !account.Usage.PrimaryResetAt.IsZero() && account.Usage.PrimaryResetAt.After(now) {
			if earliestPrimaryReset.IsZero() || account.Usage.PrimaryResetAt.Before(earliestPrimaryReset) {
				earliestPrimaryReset = account.Usage.PrimaryResetAt
			}
		}
		if !account.Usage.SecondaryResetAt.IsZero() && account.Usage.SecondaryResetAt.After(now) {
			if earliestSecondaryReset.IsZero() || account.Usage.SecondaryResetAt.Before(earliestSecondaryReset) {
				earliestSecondaryReset = account.Usage.SecondaryResetAt
			}
		}
	}

	if n == 0 {
		return UsageSnapshot{}
	}
	return UsageSnapshot{
		PrimaryUsed:            totalEffP / max(1, primaryCount),
		SecondaryUsed:          totalEffS / max(1, secondaryCount),
		PrimaryUsedPercent:     totalEffP / max(1, primaryCount),
		SecondaryUsedPercent:   totalEffS / max(1, secondaryCount),
		PrimaryWindowMinutes:   int(totalPW / max(1, nP)),
		SecondaryWindowMinutes: int(totalSW / max(1, nS)),
		PrimaryResetAt:         earliestPrimaryReset,
		SecondaryResetAt:       earliestSecondaryReset,
		RetrievedAt:            now,
	}
}

// getPoolUtilization computes per-provider time-weighted utilization stats.
func (p *poolState) getPoolUtilization() []PoolUtilization {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := time.Now()
	in24h := now.Add(24 * time.Hour)

	type provAccum struct {
		totalEffP, totalEffS   float64
		nPrimary, nSecondary   float64
		available, total       int
		earliestSecondaryReset time.Time
		resetsIn24h            int
	}

	accums := map[AccountType]*provAccum{
		AccountTypeCodex:       {},
		AccountTypeClaude:      {},
		AccountTypeGemini:      {},
		AccountTypeAntigravity: {},
	}

	for _, a := range p.accounts {
		account := snapshotAccountUsage(a)
		if account.Dead || account.Disabled {
			continue
		}

		pa := accums[account.Type]
		if pa == nil {
			continue
		}
		pa.total++
		if account.HealthBlocked {
			continue
		}

		usedP := account.Usage.PrimaryUsedPercent
		if usedP == 0 {
			usedP = account.Usage.PrimaryUsed
		}
		usedS := account.Usage.SecondaryUsedPercent
		if usedS == 0 {
			usedS = account.Usage.SecondaryUsed
		}

		if (account.RateLimitUntil.IsZero() || !account.RateLimitUntil.After(now)) &&
			(account.Type == AccountTypeGrok || usedP < primaryHardExcludeThreshold) && usedS < secondaryHardExcludeThreshold {
			pa.available++
		}

		// Primary time weight
		primaryWeight := 1.0
		if !account.Usage.PrimaryResetAt.IsZero() && account.Usage.PrimaryResetAt.After(now) {
			ttr := account.Usage.PrimaryResetAt.Sub(now)
			if ttr > primaryWindowDuration {
				ttr = primaryWindowDuration
			}
			primaryWeight = float64(ttr) / float64(primaryWindowDuration)
		}

		// Secondary time weight
		secondaryWeight := 1.0
		if !account.Usage.SecondaryResetAt.IsZero() && account.Usage.SecondaryResetAt.After(now) {
			ttr := account.Usage.SecondaryResetAt.Sub(now)
			if ttr > secondaryWindowDuration {
				ttr = secondaryWindowDuration
			}
			secondaryWeight = float64(ttr) / float64(secondaryWindowDuration)

			if pa.earliestSecondaryReset.IsZero() || account.Usage.SecondaryResetAt.Before(pa.earliestSecondaryReset) {
				pa.earliestSecondaryReset = account.Usage.SecondaryResetAt
			}
			if account.Usage.SecondaryResetAt.Before(in24h) {
				pa.resetsIn24h++
			}
		}

		if usagePrimaryWindowAvailable(account.Usage) {
			pa.totalEffP += usedP * primaryWeight
			pa.nPrimary++
		}
		if usageSecondaryWindowAvailable(account.Usage) {
			pa.totalEffS += usedS * secondaryWeight
			pa.nSecondary++
		}
	}

	var results []PoolUtilization
	for _, accType := range []AccountType{AccountTypeCodex, AccountTypeClaude, AccountTypeGemini, AccountTypeAntigravity} {
		pa := accums[accType]
		if pa.total == 0 {
			continue
		}

		pu := PoolUtilization{
			Provider:          string(accType),
			AvailableAccounts: pa.available,
			TotalAccounts:     pa.total,
			ResetsIn24h:       pa.resetsIn24h,
		}
		if pa.nPrimary > 0 {
			pu.TimeWeightedPrimaryPct = (pa.totalEffP / pa.nPrimary) * 100
		}
		if pa.nSecondary > 0 {
			pu.TimeWeightedSecondaryPct = (pa.totalEffS / pa.nSecondary) * 100
		}
		if !pa.earliestSecondaryReset.IsZero() && pa.earliestSecondaryReset.After(now) {
			pu.NextSecondaryResetIn = formatDuration(pa.earliestSecondaryReset.Sub(now))
		}

		results = append(results, pu)
	}
	return results
}

func earliestReset(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() {
		return a
	}
	if a.Before(b) {
		return a
	}
	return b
}

// UsagePoolStats contains aggregate stats about the pool for the usage endpoint.
type UsagePoolStats struct {
	TotalCount       int            `json:"total_count"`
	HealthyCount     int            `json:"healthy_count"`
	DeadCount        int            `json:"dead_count"`
	CodexCount       int            `json:"codex_count"`
	GeminiCount      int            `json:"gemini_count"`
	ClaudeCount      int            `json:"claude_count"`
	ZAICount         int            `json:"zai_count"`
	AntigravityCount int            `json:"antigravity_count"`
	AvgPrimaryUsed   float64        `json:"avg_primary_used"`
	AvgSecondaryUsed float64        `json:"avg_secondary_used"`
	MinSecondaryUsed float64        `json:"min_secondary_used"`
	MaxSecondaryUsed float64        `json:"max_secondary_used"`
	Accounts         []AccountBrief `json:"accounts"`
	// Provider-specific usage summaries
	Providers *ProviderUsageSummary `json:"providers,omitempty"`
}

// ProviderUsageSummary contains usage summaries for each provider type.
type ProviderUsageSummary struct {
	Codex  *CodexUsageSummary  `json:"codex,omitempty"`
	Claude *ClaudeUsageSummary `json:"claude,omitempty"`
	Gemini *GeminiUsageSummary `json:"gemini,omitempty"`
}

// CodexUsageSummary contains Codex-specific usage info.
type CodexUsageSummary struct {
	HealthyCount int              `json:"healthy_count"`
	TotalCount   int              `json:"total_count"`
	FiveHour     UsageWindowStats `json:"five_hour"` // Primary window
	Weekly       UsageWindowStats `json:"weekly"`    // Secondary window
}

// ClaudeUsageSummary contains Claude-specific usage info.
type ClaudeUsageSummary struct {
	HealthyCount int              `json:"healthy_count"`
	TotalCount   int              `json:"total_count"`
	FiveHour     UsageWindowStats `json:"five_hour"` // Primary window
	Weekly       UsageWindowStats `json:"weekly"`    // Secondary window
}

// GeminiUsageSummary contains Gemini-specific usage info.
type GeminiUsageSummary struct {
	HealthyCount int              `json:"healthy_count"`
	TotalCount   int              `json:"total_count"`
	Daily        UsageWindowStats `json:"daily"` // Daily usage
}

// UsageWindowStats contains stats for a usage window.
type UsageWindowStats struct {
	AvgUsedPct     float64   `json:"avg_used_pct"`
	MinUsedPct     float64   `json:"min_used_pct"`
	MaxUsedPct     float64   `json:"max_used_pct"`
	AvailableCount int       `json:"available_count"`
	NextResetAt    time.Time `json:"next_reset_at,omitempty"`
	WindowName     string    `json:"window_name,omitempty"` // e.g., "5 hours", "7 days", "24 hours"
}

// AccountBrief is a summary of an account for the usage endpoint.
type AccountBrief struct {
	ID                 string  `json:"id"`
	Type               string  `json:"type"`
	Plan               string  `json:"plan"`
	Status             string  `json:"status"` // "healthy", "degraded", "cooldown", "verification_required", "dead", "disabled"
	NeedsVerification  bool    `json:"needs_verification,omitempty"`
	HealthBlocked      bool    `json:"health_blocked,omitempty"`
	PrimaryPct         int     `json:"primary_pct"`
	SecondaryPct       int     `json:"secondary_pct"`
	PrimaryAvailable   bool    `json:"primary_available"`
	SecondaryAvailable bool    `json:"secondary_available"`
	Score              float64 `json:"score"`
	// Provider-specific labels for the percentages
	PrimaryLabel   string `json:"primary_label,omitempty"`   // e.g., "5hr tokens", "daily"
	SecondaryLabel string `json:"secondary_label,omitempty"` // e.g., "weekly", "requests"
}

// getPoolStats returns aggregate stats about the pool.
func (p *poolState) getPoolStats() UsagePoolStats {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := time.Now()
	stats := UsagePoolStats{
		TotalCount:       len(p.accounts),
		MinSecondaryUsed: 1.0,
	}

	var totalP, totalS float64
	var primaryHealthyCount, secondaryHealthyCount int

	// Provider-specific tracking
	type providerStats struct {
		total, healthy                       int
		primaryCount, secondaryCount         int
		primarySum, secondarySum             float64
		primaryMin, primaryMax               float64
		secondaryMin, secondaryMax           float64
		nextPrimaryReset, nextSecondaryReset time.Time
	}
	codexStats := providerStats{primaryMin: 1.0, secondaryMin: 1.0}
	claudeStats := providerStats{primaryMin: 1.0, secondaryMin: 1.0}
	geminiStats := providerStats{primaryMin: 1.0, secondaryMin: 1.0}

	for _, a := range p.accounts {
		a.mu.Lock()

		// Count by type
		switch a.Type {
		case AccountTypeCodex:
			stats.CodexCount++
		case AccountTypeGemini:
			stats.GeminiCount++
		case AccountTypeClaude:
			stats.ClaudeCount++
		case AccountTypeZAI:
			stats.ZAICount++
		case AccountTypeAntigravity:
			stats.AntigravityCount++
		}

		// Determine status
		status := "healthy"
		healthBlocked := accountHealthBlockedLocked(a)
		needsVerification := a.NeedsVerification || strings.TrimSpace(a.VerificationURL) != ""
		if a.Dead {
			status = "dead"
			stats.DeadCount++
		} else if a.Disabled {
			status = "disabled"
		} else if needsVerification {
			status = "verification_required"
		} else if healthBlocked {
			status = "degraded"
		} else {
			stats.HealthyCount++
		}

		// Get usage
		primaryUsed := a.Usage.PrimaryUsedPercent
		if primaryUsed == 0 {
			primaryUsed = a.Usage.PrimaryUsed
		}
		secondaryUsed := a.Usage.SecondaryUsedPercent
		if secondaryUsed == 0 {
			secondaryUsed = a.Usage.SecondaryUsed
		}
		primaryAvailable := usagePrimaryWindowAvailable(a.Usage)
		secondaryAvailable := usageSecondaryWindowAvailable(a.Usage)

		isHealthy := !a.Dead && !a.Disabled && !healthBlocked

		// Track min/max for healthy accounts with an actual window. An absent
		// five-hour limit is not the same thing as a five-hour limit at 0%.
		if isHealthy {
			if primaryAvailable {
				totalP += primaryUsed
				primaryHealthyCount++
			}
			if secondaryAvailable {
				totalS += secondaryUsed
				secondaryHealthyCount++
				if secondaryUsed < stats.MinSecondaryUsed {
					stats.MinSecondaryUsed = secondaryUsed
				}
				if secondaryUsed > stats.MaxSecondaryUsed {
					stats.MaxSecondaryUsed = secondaryUsed
				}
			}
		}

		// Track provider-specific stats
		var ps *providerStats
		switch a.Type {
		case AccountTypeCodex:
			ps = &codexStats
		case AccountTypeClaude:
			ps = &claudeStats
		case AccountTypeGemini, AccountTypeAntigravity:
			ps = &geminiStats
		}
		if ps != nil {
			ps.total++
			if isHealthy {
				ps.healthy++
				if primaryAvailable {
					ps.primaryCount++
					ps.primarySum += primaryUsed
					if primaryUsed < ps.primaryMin {
						ps.primaryMin = primaryUsed
					}
					if primaryUsed > ps.primaryMax {
						ps.primaryMax = primaryUsed
					}
					if !a.Usage.PrimaryResetAt.IsZero() && (ps.nextPrimaryReset.IsZero() || a.Usage.PrimaryResetAt.Before(ps.nextPrimaryReset)) {
						ps.nextPrimaryReset = a.Usage.PrimaryResetAt
					}
				}
				if secondaryAvailable {
					ps.secondaryCount++
					ps.secondarySum += secondaryUsed
					if secondaryUsed < ps.secondaryMin {
						ps.secondaryMin = secondaryUsed
					}
					if secondaryUsed > ps.secondaryMax {
						ps.secondaryMax = secondaryUsed
					}
					if !a.Usage.SecondaryResetAt.IsZero() && (ps.nextSecondaryReset.IsZero() || a.Usage.SecondaryResetAt.Before(ps.nextSecondaryReset)) {
						ps.nextSecondaryReset = a.Usage.SecondaryResetAt
					}
				}
			}
		}

		score := 0.0
		if isHealthy {
			score = scoreAccountLocked(a, now)
		}

		windowPolicy := resetWindowPolicy(a.Type, a.PlanType)
		primaryLabel := resetWindowLabel(windowPolicy.Primary)
		secondaryLabel := resetWindowLabel(windowPolicy.Secondary)

		stats.Accounts = append(stats.Accounts, AccountBrief{
			ID:                 a.ID,
			Type:               string(a.Type),
			Plan:               a.PlanType,
			Status:             status,
			NeedsVerification:  needsVerification,
			HealthBlocked:      healthBlocked,
			PrimaryPct:         int(primaryUsed * 100),
			SecondaryPct:       int(secondaryUsed * 100),
			PrimaryAvailable:   primaryAvailable,
			SecondaryAvailable: secondaryAvailable,
			Score:              score,
			PrimaryLabel:       primaryLabel,
			SecondaryLabel:     secondaryLabel,
		})

		a.mu.Unlock()
	}

	if primaryHealthyCount > 0 {
		stats.AvgPrimaryUsed = totalP / float64(primaryHealthyCount)
	}
	if secondaryHealthyCount > 0 {
		stats.AvgSecondaryUsed = totalS / float64(secondaryHealthyCount)
	}
	if stats.MinSecondaryUsed > stats.MaxSecondaryUsed {
		stats.MinSecondaryUsed = 0
	}

	// Build provider-specific summaries
	stats.Providers = &ProviderUsageSummary{}

	if codexStats.total > 0 {
		stats.Providers.Codex = &CodexUsageSummary{
			TotalCount:   codexStats.total,
			HealthyCount: codexStats.healthy,
			FiveHour: UsageWindowStats{
				WindowName:     "5 hours",
				AvailableCount: codexStats.primaryCount,
			},
			Weekly: UsageWindowStats{
				WindowName:     "7 days",
				AvailableCount: codexStats.secondaryCount,
			},
		}
		if codexStats.primaryCount > 0 {
			stats.Providers.Codex.FiveHour.AvgUsedPct = (codexStats.primarySum / float64(codexStats.primaryCount)) * 100
			stats.Providers.Codex.FiveHour.MinUsedPct = codexStats.primaryMin * 100
			stats.Providers.Codex.FiveHour.MaxUsedPct = codexStats.primaryMax * 100
			stats.Providers.Codex.FiveHour.NextResetAt = codexStats.nextPrimaryReset
		}
		if codexStats.secondaryCount > 0 {
			stats.Providers.Codex.Weekly.AvgUsedPct = (codexStats.secondarySum / float64(codexStats.secondaryCount)) * 100
			stats.Providers.Codex.Weekly.MinUsedPct = codexStats.secondaryMin * 100
			stats.Providers.Codex.Weekly.MaxUsedPct = codexStats.secondaryMax * 100
			stats.Providers.Codex.Weekly.NextResetAt = codexStats.nextSecondaryReset
		}
	}

	if claudeStats.total > 0 {
		stats.Providers.Claude = &ClaudeUsageSummary{
			TotalCount:   claudeStats.total,
			HealthyCount: claudeStats.healthy,
			FiveHour: UsageWindowStats{
				WindowName:     "5 hours",
				AvailableCount: claudeStats.primaryCount,
			},
			Weekly: UsageWindowStats{
				WindowName:     "7 days",
				AvailableCount: claudeStats.secondaryCount,
			},
		}
		if claudeStats.primaryCount > 0 {
			stats.Providers.Claude.FiveHour.AvgUsedPct = (claudeStats.primarySum / float64(claudeStats.primaryCount)) * 100
			stats.Providers.Claude.FiveHour.MinUsedPct = claudeStats.primaryMin * 100
			stats.Providers.Claude.FiveHour.MaxUsedPct = claudeStats.primaryMax * 100
			stats.Providers.Claude.FiveHour.NextResetAt = claudeStats.nextPrimaryReset
		}
		if claudeStats.secondaryCount > 0 {
			stats.Providers.Claude.Weekly.AvgUsedPct = (claudeStats.secondarySum / float64(claudeStats.secondaryCount)) * 100
			stats.Providers.Claude.Weekly.MinUsedPct = claudeStats.secondaryMin * 100
			stats.Providers.Claude.Weekly.MaxUsedPct = claudeStats.secondaryMax * 100
			stats.Providers.Claude.Weekly.NextResetAt = claudeStats.nextSecondaryReset
		}
	}

	if geminiStats.total > 0 {
		stats.Providers.Gemini = &GeminiUsageSummary{
			TotalCount:   geminiStats.total,
			HealthyCount: geminiStats.healthy,
			Daily: UsageWindowStats{
				WindowName:     "24 hours",
				AvailableCount: geminiStats.primaryCount,
			},
		}
		if geminiStats.primaryCount > 0 {
			stats.Providers.Gemini.Daily.AvgUsedPct = (geminiStats.primarySum / float64(geminiStats.primaryCount)) * 100
			stats.Providers.Gemini.Daily.MinUsedPct = geminiStats.primaryMin * 100
			stats.Providers.Gemini.Daily.MaxUsedPct = geminiStats.primaryMax * 100
			stats.Providers.Gemini.Daily.NextResetAt = geminiStats.nextPrimaryReset
		}
	}

	return stats
}

const (
	primaryWindowDuration   = 5 * time.Hour
	secondaryWindowDuration = 7 * 24 * time.Hour
)
