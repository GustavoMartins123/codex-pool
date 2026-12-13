package main

import (
	"codex-pool-proxy/internal/clientip"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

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
