package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex-pool-proxy/internal/antigravityversion"
	"codex-pool-proxy/internal/logredact"
	"codex-pool-proxy/internal/routing"
	"codex-pool-proxy/internal/transport"
)

type AntigravityQuotaInfo struct {
	RemainingFraction *float64  `json:"remaining_fraction,omitempty"`
	ResetTime         time.Time `json:"reset_time,omitempty"`
}

type AntigravityModelInfo struct {
	ID                 string                     `json:"id"`
	DisplayName        string                     `json:"display_name,omitempty"`
	MaxTokens          int                        `json:"max_tokens,omitempty"`
	MaxOutputTokens    int                        `json:"max_output_tokens,omitempty"`
	SupportsImages     bool                       `json:"supports_images,omitempty"`
	SupportsThinking   bool                       `json:"supports_thinking,omitempty"`
	SupportsTools      bool                       `json:"supports_tools,omitempty"`
	ThinkingBudget     int                        `json:"thinking_budget,omitempty"`
	Recommended        bool                       `json:"recommended,omitempty"`
	SupportedMimeTypes []string                   `json:"supported_mime_types,omitempty"`
	WebSearch          bool                       `json:"web_search,omitempty"`
	Quota              AntigravityQuotaInfo       `json:"quota,omitempty"`
	Raw                map[string]json.RawMessage `json:"raw,omitempty"`
}

type AntigravityQuotaBucket struct {
	BucketID          string    `json:"bucket_id,omitempty"`
	DisplayName       string    `json:"display_name,omitempty"`
	Description       string    `json:"description,omitempty"`
	Window            string    `json:"window,omitempty"`
	RemainingFraction *float64  `json:"remaining_fraction,omitempty"`
	RemainingAmount   *int64    `json:"remaining_amount,omitempty"`
	Disabled          bool      `json:"disabled,omitempty"`
	ResetTime         time.Time `json:"reset_time,omitempty"`
}

type AntigravityQuotaGroup struct {
	DisplayName string                     `json:"display_name,omitempty"`
	Description string                     `json:"description,omitempty"`
	Buckets     []AntigravityQuotaBucket   `json:"buckets,omitempty"`
	Raw         map[string]json.RawMessage `json:"raw,omitempty"`
}

type AntigravityQuotaSummary struct {
	FetchedAt   time.Time                  `json:"fetched_at"`
	Description string                     `json:"description,omitempty"`
	Buckets     []AntigravityQuotaBucket   `json:"buckets,omitempty"`
	Groups      []AntigravityQuotaGroup    `json:"groups,omitempty"`
	Raw         map[string]json.RawMessage `json:"raw,omitempty"`
}

type AntigravityAccountSnapshot struct {
	FetchedAt    time.Time                       `json:"fetched_at"`
	Models       map[string]AntigravityModelInfo `json:"models"`
	Deprecated   map[string]string               `json:"deprecated_model_ids,omitempty"`
	QuotaSummary *AntigravityQuotaSummary        `json:"quota_summary,omitempty"`
	Raw          map[string]json.RawMessage      `json:"raw,omitempty"`
}

type AntigravityCatalogModel struct {
	AntigravityModelInfo
	Aliases            []string  `json:"aliases,omitempty"`
	Replacement        string    `json:"replacement,omitempty"`
	SupportingAccounts int       `json:"supporting_accounts"`
	AvailableAccounts  int       `json:"available_accounts"`
	AvailableNow       bool      `json:"available_now"`
	Stale              bool      `json:"stale"`
	NextResetAt        time.Time `json:"next_reset_at,omitempty"`
}

type antigravityModelRegistry struct {
	mu       sync.RWMutex
	accounts map[string]AntigravityAccountSnapshot
}

type antigravityTransportKey struct {
	accountID string
	base      *http.Transport
}

const (
	antigravityTrajectoryACLTTL        = 24 * time.Hour
	antigravityTrajectoryACLMaxEntries = 2048
)

// antigravityRuntime is the per-server Antigravity state shared by pool, provider and handler.
type antigravityRuntime struct {
	models         *antigravityModelRegistry
	versions       *antigravityversion.State
	saveLocks      sync.Map
	transportMu    sync.Mutex
	transports     map[antigravityTransportKey]*http.Transport
	aclMu          sync.Mutex
	trajectoryACLs map[string]time.Time
	bootMu         sync.Mutex
	sessionBoots   map[string]*antigravitySessionBootState
}

func newAntigravityRuntime() *antigravityRuntime {
	return &antigravityRuntime{
		models:   &antigravityModelRegistry{accounts: make(map[string]AntigravityAccountSnapshot)},
		versions: antigravityversion.NewState(antigravityversion.FallbackClientVersion, antigravityversion.CacheTTL),
	}
}

// transportForAccount returns an isolated HTTP/1.1 transport clone per
// Antigravity account when base is an *http.Transport, preventing two Google
// accounts from sharing a TLS connection. Non-*http.Transport
// round-trippers (such as test mocks) are returned unchanged.
func (rt *antigravityRuntime) transportForAccount(accountID string, base http.RoundTripper) http.RoundTripper {
	if rt == nil || base == nil {
		return base
	}
	baseHTTP, ok := base.(*http.Transport)
	if !ok {
		return base
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return base
	}
	key := antigravityTransportKey{accountID: accountID, base: baseHTTP}
	rt.transportMu.Lock()
	defer rt.transportMu.Unlock()
	if rt.transports == nil {
		rt.transports = make(map[antigravityTransportKey]*http.Transport)
	}
	if tr, exists := rt.transports[key]; exists {
		return tr
	}
	tr := transport.CloneAntigravityAccount(baseHTTP)
	rt.transports[key] = tr
	return tr
}

func antigravityTrajectoryACLKey(accountID, trajectoryID string) string {
	return strings.TrimSpace(accountID) + "\x00" + strings.TrimSpace(trajectoryID)
}

func (rt *antigravityRuntime) hasTrajectoryACL(accountID, trajectoryID string, now time.Time) bool {
	if rt == nil || strings.TrimSpace(accountID) == "" || strings.TrimSpace(trajectoryID) == "" {
		return false
	}
	key := antigravityTrajectoryACLKey(accountID, trajectoryID)
	rt.aclMu.Lock()
	defer rt.aclMu.Unlock()
	recorded, ok := rt.trajectoryACLs[key]
	if !ok {
		return false
	}
	if now.Sub(recorded) >= antigravityTrajectoryACLTTL {
		delete(rt.trajectoryACLs, key)
		return false
	}
	return true
}

func (rt *antigravityRuntime) markTrajectoryACL(accountID, trajectoryID string, now time.Time) {
	if rt == nil || strings.TrimSpace(accountID) == "" || strings.TrimSpace(trajectoryID) == "" {
		return
	}
	key := antigravityTrajectoryACLKey(accountID, trajectoryID)
	rt.aclMu.Lock()
	defer rt.aclMu.Unlock()
	if rt.trajectoryACLs == nil {
		rt.trajectoryACLs = make(map[string]time.Time)
	}
	if len(rt.trajectoryACLs) >= antigravityTrajectoryACLMaxEntries {
		for k, ts := range rt.trajectoryACLs {
			if now.Sub(ts) >= antigravityTrajectoryACLTTL {
				delete(rt.trajectoryACLs, k)
			}
		}
		if len(rt.trajectoryACLs) >= antigravityTrajectoryACLMaxEntries {
			var oldestKey string
			var oldestTime time.Time
			for k, ts := range rt.trajectoryACLs {
				if oldestKey == "" || ts.Before(oldestTime) {
					oldestKey, oldestTime = k, ts
				}
			}
			if oldestKey != "" {
				delete(rt.trajectoryACLs, oldestKey)
			}
		}
	}
	rt.trajectoryACLs[key] = now
}

func (h *proxyHandler) antigravityRoundTripper(account *Account) http.RoundTripper {
	base := h.antigravityTransport
	if base == nil {
		base = h.transport
	}
	if account == nil || h.pool == nil || h.pool.antigravity == nil {
		return base
	}
	return h.pool.antigravity.transportForAccount(account.ID, base)
}

func (r *antigravityModelRegistry) replaceInventory(loaded map[string]AntigravityAccountSnapshot, started time.Time) {
	r.mu.Lock()
	// A discovery request may have refreshed a surviving account since its
	// file was read. Removed accounts must disappear with the old inventory.
	for id, snapshot := range loaded {
		if current := r.accounts[id]; current.FetchedAt.After(started) && current.FetchedAt.After(snapshot.FetchedAt) {
			loaded[id] = current
		}
	}
	r.accounts = loaded
	r.mu.Unlock()
}

func (r *antigravityModelRegistry) ReplaceAccount(accountID string, snapshot AntigravityAccountSnapshot) {
	if strings.TrimSpace(accountID) == "" || len(snapshot.Models) == 0 {
		return
	}
	if snapshot.FetchedAt.IsZero() {
		snapshot.FetchedAt = time.Now().UTC()
	}
	r.mu.Lock()
	r.accounts[accountID] = snapshot
	r.mu.Unlock()
}

func (r *antigravityModelRegistry) AccountSnapshot(accountID string) (AntigravityAccountSnapshot, bool) {
	r.mu.RLock()
	snapshot, ok := r.accounts[accountID]
	r.mu.RUnlock()
	return snapshot, ok
}

func (r *antigravityModelRegistry) Supports(accountID, model string) bool {
	model, _ = r.Canonical(model)
	r.mu.RLock()
	snapshot, ok := r.accounts[accountID]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	_, ok = snapshot.Models[model]
	return ok
}

func (r *antigravityModelRegistry) DiscoveryAvailability(accountID, model string, now time.Time) (bool, time.Time) {
	model, _ = r.Canonical(model)
	r.mu.RLock()
	snapshot, ok := r.accounts[accountID]
	r.mu.RUnlock()
	if !ok {
		return false, time.Time{}
	}
	info, ok := snapshot.Models[model]
	if !ok {
		return false, time.Time{}
	}
	var reset time.Time
	if info.Quota.RemainingFraction != nil && *info.Quota.RemainingFraction <= 0 {
		reset = info.Quota.ResetTime
	}
	if familyReset := snapshot.QuotaSummary.exhaustedUntil(model, now); familyReset.After(reset) {
		reset = familyReset
	}
	if reset.After(now) {
		return false, reset
	}
	return true, time.Time{}
}

// Antigravity enforces quota per model family rather than per model: every
// Gemini model shares one 5-hour and one weekly bucket, and Claude/GPT-OSS
// share another pair. fetchAvailableModels only mirrors the 5-hour bucket, so
// the weekly limit is visible only through retrieveUserQuotaSummary.
const (
	antigravityQuotaFamilyGemini     = "gemini"
	antigravityQuotaFamilyThirdParty = "3p"
)

func antigravityQuotaFamily(model string) string {
	lower := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(model), "antigravity/"))
	switch {
	case strings.HasPrefix(lower, "claude"), strings.HasPrefix(lower, "gpt"):
		return antigravityQuotaFamilyThirdParty
	// Gemini 4 Argon has its own weekly bucket on paid Pro plans, so it must not
	// share the Gemini family.
	case strings.HasPrefix(lower, "gemini") && strings.Contains(lower, "argon"):
		return antigravityQuotaFamilyArgon
	case strings.HasPrefix(lower, "gemini") && !strings.Contains(lower, "image"):
		return antigravityQuotaFamilyGemini
	default:
		return ""
	}
}

// antigravityBucketFamily names the family a bucket belongs to from its ID. The
// Argon bucket is "gemini-argon-wtu-weekly": its prefix says Gemini, but it is
// a separate limit.
func antigravityBucketFamily(bucket AntigravityQuotaBucket) string {
	id := strings.ToLower(strings.TrimSpace(bucket.BucketID))
	if strings.Contains(id, antigravityQuotaFamilyArgon) {
		return antigravityQuotaFamilyArgon
	}
	family, _, ok := strings.Cut(id, "-")
	if !ok {
		return ""
	}
	return family
}

// AllFamiliesExhausted reports whether every model family the account's quota
// summary describes is at its hard-exclude threshold. known is false when no
// summary identifies a family, so callers fall back to aggregate usage.
func (r *antigravityModelRegistry) AllFamiliesExhausted(accountID string, now time.Time) (exhausted, known bool) {
	r.mu.RLock()
	snapshot, ok := r.accounts[accountID]
	r.mu.RUnlock()
	if !ok || snapshot.QuotaSummary == nil {
		return false, false
	}
	for _, family := range []string{antigravityQuotaFamilyGemini, antigravityQuotaFamilyArgon, antigravityQuotaFamilyThirdParty} {
		if len(snapshot.QuotaSummary.familyBuckets(family)) == 0 {
			continue
		}
		known = true
		if !snapshot.QuotaSummary.familyExhaustedUntil(family, now).After(now) {
			return false, true
		}
	}
	return known, known
}

// familyBuckets returns the buckets a model family draws from, identified by
// the family prefix of their bucket IDs ("gemini-weekly", "3p-5h").
func (s *AntigravityQuotaSummary) familyBuckets(family string) []AntigravityQuotaBucket {
	if s == nil || family == "" {
		return nil
	}
	var buckets []AntigravityQuotaBucket
	for _, bucket := range s.Buckets {
		if antigravityBucketFamily(bucket) == family {
			buckets = append(buckets, bucket)
		}
	}
	for _, group := range s.Groups {
		for _, bucket := range group.Buckets {
			if antigravityBucketFamily(bucket) == family {
				buckets = append(buckets, bucket)
			}
		}
	}
	return buckets
}

// exhaustedUntil returns the latest reset among the family buckets at or past
// the pool's hard-exclude thresholds; a model is usable again only once every
// bucket it draws from has refilled. Another family's buckets never block it.
func (s *AntigravityQuotaSummary) exhaustedUntil(model string, now time.Time) time.Time {
	family := antigravityQuotaFamily(model)
	// Ultra plans fold Argon into the larger Gemini bucket and report no bucket
	// of its own.
	if family == antigravityQuotaFamilyArgon && len(s.familyBuckets(family)) == 0 {
		family = antigravityQuotaFamilyGemini
	}
	return s.familyExhaustedUntil(family, now)
}

func (s *AntigravityQuotaSummary) familyExhaustedUntil(family string, now time.Time) time.Time {
	var until time.Time
	for _, bucket := range s.familyBuckets(family) {
		if bucket.Disabled || bucket.RemainingFraction == nil || !bucket.ResetTime.After(now) {
			continue
		}
		threshold := 1.0
		switch antigravityQuotaWindow(bucket) {
		case "5h":
			threshold = primaryHardExcludeThreshold
		case "weekly":
			threshold = secondaryHardExcludeThreshold
		}
		if 1-*bucket.RemainingFraction >= threshold && bucket.ResetTime.After(until) {
			until = bucket.ResetTime
		}
	}
	return until
}

func (r *antigravityModelRegistry) Canonical(model string) (string, bool) {
	model = strings.TrimSpace(strings.TrimPrefix(model, "antigravity/"))
	if model == "" {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	found := false
	for _, snapshot := range r.accounts {
		if replacement, ok := snapshot.Deprecated[model]; ok {
			return replacement, true
		}
		if _, ok := snapshot.Models[model]; ok {
			found = true
		}
	}
	if found {
		return model, true
	}
	return model, false
}

// ModelEnum returns the upstream model enum identifier (such as
// MODEL_PLACEHOLDER_M525) recorded in fetchAvailableModels metadata for model,
// or "" when no snapshot reports one.
func (r *antigravityModelRegistry) ModelEnum(model string) string {
	canonical, _ := r.Canonical(model)
	if canonical == "" {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	accountIDs := make([]string, 0, len(r.accounts))
	for id := range r.accounts {
		accountIDs = append(accountIDs, id)
	}
	sort.Strings(accountIDs)
	for _, id := range accountIDs {
		info, ok := r.accounts[id].Models[canonical]
		if !ok {
			continue
		}
		var enumName string
		decodeRaw(info.Raw, "model", &enumName)
		enumName = strings.TrimSpace(enumName)
		if strings.HasPrefix(enumName, "MODEL_") {
			return enumName
		}
	}
	return ""
}

func (rt *antigravityRuntime) modelEnum(model string) string {
	if rt == nil || rt.models == nil {
		return ""
	}
	return rt.models.ModelEnum(model)
}

// ThinkingLevel returns the thinking level fetchAvailableModels assigns to
// model (1 low, 2 medium, 3 high, 100 for the extra-high tiers), or 0 when no
// cached snapshot reports one.
func (r *antigravityModelRegistry) ThinkingLevel(model string) int {
	canonical, _ := r.Canonical(model)
	if canonical == "" {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	accountIDs := make([]string, 0, len(r.accounts))
	for id := range r.accounts {
		accountIDs = append(accountIDs, id)
	}
	sort.Strings(accountIDs)
	for _, id := range accountIDs {
		info, ok := r.accounts[id].Models[canonical]
		if !ok {
			continue
		}
		var level int
		decodeRaw(info.Raw, "thinkingLevel", &level)
		if level > 0 {
			return level
		}
	}
	return 0
}

func (rt *antigravityRuntime) modelThinkingLevel(model string) int {
	if rt == nil || rt.models == nil {
		return 0
	}
	return rt.models.ThinkingLevel(model)
}

// MaxOutputTokens returns the minimum positive maxOutputTokens reported across
// cached snapshots for model, or 0 when no snapshot reports a limit.
func (r *antigravityModelRegistry) MaxOutputTokens(model string) int {
	canonical, _ := r.Canonical(model)
	if canonical == "" {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	limit := 0
	for _, snapshot := range r.accounts {
		info, ok := snapshot.Models[canonical]
		if !ok || info.MaxOutputTokens <= 0 {
			continue
		}
		if limit == 0 || info.MaxOutputTokens < limit {
			limit = info.MaxOutputTokens
		}
	}
	return limit
}

func (rt *antigravityRuntime) modelMaxOutputTokens(model string) int {
	if rt == nil || rt.models == nil {
		return 0
	}
	return rt.models.MaxOutputTokens(model)
}

func (r *antigravityModelRegistry) Models(pool *poolState) []AntigravityCatalogModel {
	r.mu.RLock()
	snapshots := make(map[string]AntigravityAccountSnapshot, len(r.accounts))
	for id, snapshot := range r.accounts {
		snapshots[id] = snapshot
	}
	r.mu.RUnlock()

	merged := make(map[string]*AntigravityCatalogModel)
	aliases := make(map[string]map[string]bool)
	deprecatedIDs := make(map[string]bool)
	fresh := make(map[string]bool)
	metadataTime := make(map[string]time.Time)
	accountIDs := make([]string, 0, len(snapshots))
	for accountID := range snapshots {
		accountIDs = append(accountIDs, accountID)
		for oldID := range snapshots[accountID].Deprecated {
			deprecatedIDs[oldID] = true
		}
	}
	sort.Strings(accountIDs)
	for _, accountID := range accountIDs {
		snapshot := snapshots[accountID]
		for oldID, replacement := range snapshot.Deprecated {
			if aliases[replacement] == nil {
				aliases[replacement] = make(map[string]bool)
			}
			aliases[replacement][oldID] = true
		}
		for id, model := range snapshot.Models {
			if deprecatedIDs[id] {
				continue
			}
			entry := merged[id]
			if entry == nil {
				copy := AntigravityCatalogModel{AntigravityModelInfo: model}
				entry = &copy
				merged[id] = entry
				metadataTime[id] = snapshot.FetchedAt
			} else if snapshot.FetchedAt.After(metadataTime[id]) {
				entry.AntigravityModelInfo = model
				metadataTime[id] = snapshot.FetchedAt
			}
			entry.SupportingAccounts++
			available, reset := antigravityAccountModelAvailable(pool, accountID, id)
			if available {
				entry.AvailableAccounts++
				entry.AvailableNow = true
			} else if !reset.IsZero() && (entry.NextResetAt.IsZero() || reset.Before(entry.NextResetAt)) {
				entry.NextResetAt = reset
			}
			if time.Since(snapshot.FetchedAt) <= 24*time.Hour {
				fresh[id] = true
			}
		}
	}
	result := make([]AntigravityCatalogModel, 0, len(merged))
	for id, entry := range merged {
		entry.Stale = !fresh[id]
		entry.Aliases = []string{"antigravity/" + id}
		for alias := range aliases[id] {
			entry.Aliases = append(entry.Aliases, alias)
		}
		sort.Strings(entry.Aliases)
		result = append(result, *entry)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

func antigravityAccountModelAvailable(pool *poolState, accountID, model string) (bool, time.Time) {
	if pool == nil {
		return false, time.Time{}
	}
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	for _, account := range pool.accounts {
		if account.Type != AccountTypeAntigravity || account.ID != accountID {
			continue
		}
		account.mu.Lock()
		defer account.mu.Unlock()
		if account.Dead || account.Disabled || accountHealthBlockedLocked(account) {
			return false, time.Time{}
		}
		now := time.Now()
		until := antigravityModelCooldownLocked(account, model)
		discoveryAvailable, discoveryReset := pool.antigravity.models.DiscoveryAvailability(accountID, model, now)
		if discoveryReset.After(until) {
			until = discoveryReset
		}
		return !until.After(now) && discoveryAvailable, until
	}
	return false, time.Time{}
}

func parseAntigravityModelSnapshot(body []byte, fetchedAt time.Time) (AntigravityAccountSnapshot, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return AntigravityAccountSnapshot{}, err
	}
	var models map[string]map[string]json.RawMessage
	if err := json.Unmarshal(root["models"], &models); err != nil || len(models) == 0 {
		return AntigravityAccountSnapshot{}, fmt.Errorf("fetchAvailableModels returned no models")
	}
	webSearch := make(map[string]bool)
	var webSearchIDs []string
	_ = json.Unmarshal(root["webSearchModelIds"], &webSearchIDs)
	for _, id := range webSearchIDs {
		webSearch[id] = true
	}
	var webSearchMap map[string]bool
	if json.Unmarshal(root["webSearchModelIds"], &webSearchMap) == nil {
		for id, enabled := range webSearchMap {
			if enabled {
				webSearch[id] = true
			}
		}
	}
	snapshot := AntigravityAccountSnapshot{
		FetchedAt:  fetchedAt.UTC(),
		Models:     make(map[string]AntigravityModelInfo, len(models)),
		Deprecated: make(map[string]string),
		Raw:        root,
	}
	for id, raw := range models {
		id = strings.TrimSpace(id)
		if id == "" || strings.ContainsAny(id, " \t\r\n") {
			continue
		}
		if antigravityHiddenModelIDs[id] {
			continue
		}
		model := AntigravityModelInfo{ID: id, Raw: raw, WebSearch: webSearch[id], SupportsTools: true}
		decodeRaw(raw, "displayName", &model.DisplayName)
		if displayName := antigravityCorrectedDisplayNames[id]; displayName != "" {
			model.DisplayName = displayName
		}
		decodeRaw(raw, "maxTokens", &model.MaxTokens)
		decodeRaw(raw, "maxOutputTokens", &model.MaxOutputTokens)
		decodeRaw(raw, "supportsImages", &model.SupportsImages)
		decodeRaw(raw, "supportsThinking", &model.SupportsThinking)
		decodeRaw(raw, "thinkingBudget", &model.ThinkingBudget)
		decodeRaw(raw, "recommended", &model.Recommended)
		applyAntigravityModelCorrections(&model)
		var mimeMap map[string]bool
		if json.Unmarshal(raw["supportedMimeTypes"], &mimeMap) == nil {
			for mime, enabled := range mimeMap {
				if enabled {
					model.SupportedMimeTypes = append(model.SupportedMimeTypes, mime)
				}
			}
			sort.Strings(model.SupportedMimeTypes)
		}
		if len(model.SupportedMimeTypes) == 0 {
			_ = json.Unmarshal(raw["supportedMimeTypes"], &model.SupportedMimeTypes)
			sort.Strings(model.SupportedMimeTypes)
		}
		var quota struct {
			RemainingFraction *float64 `json:"remainingFraction"`
			ResetTime         string   `json:"resetTime"`
		}
		if json.Unmarshal(raw["quotaInfo"], &quota) == nil {
			model.Quota.RemainingFraction = quota.RemainingFraction
			model.Quota.ResetTime, _ = time.Parse(time.RFC3339Nano, quota.ResetTime)
			// proto3 JSON omits zero values: a reset without a fraction is an
			// exhausted model, not an unknown one.
			if quota.RemainingFraction == nil && !model.Quota.ResetTime.IsZero() {
				model.Quota.RemainingFraction = new(float64)
			}
		}
		snapshot.Models[id] = model
	}
	var deprecated map[string]struct {
		NewModelID string `json:"newModelId"`
	}
	_ = json.Unmarshal(root["deprecatedModelIds"], &deprecated)
	for oldID, replacement := range deprecated {
		if replacement.NewModelID != "" {
			snapshot.Deprecated[oldID] = replacement.NewModelID
		}
	}
	var deprecatedStrings map[string]string
	if json.Unmarshal(root["deprecatedModelIds"], &deprecatedStrings) == nil {
		for oldID, replacement := range deprecatedStrings {
			if replacement != "" {
				snapshot.Deprecated[oldID] = replacement
			}
		}
	}
	return snapshot, nil
}

var antigravityHiddenModelIDs = map[string]bool{
	"chat_20706":                  true,
	"chat_23310":                  true,
	"tab_flash_lite_preview":      true,
	"tab_jump_flash_lite_preview": true,
	"gemini-2.5-flash-thinking":   true,
	"gemini-2.5-pro":              true,
}

var antigravityCorrectedDisplayNames = map[string]string{
	"gemini-2.5-flash":        "Gemini 2.5 Flash",
	"gemini-2.5-flash-lite":   "Gemini 2.5 Flash Lite",
	"gemini-3.6-flash-tiered": "Gemini 3.6 Flash (Tiered)",
	"gemini-3.7-flash-tiered": "Gemini 3.7 Flash (Tiered)",
	"gemini-3.8-flash-tiered": "Gemini 3.8 Flash (Tiered)",
}

func applyAntigravityModelCorrections(model *AntigravityModelInfo) {
	if model == nil {
		return
	}
	if displayName := antigravityCorrectedDisplayNames[model.ID]; displayName != "" {
		model.DisplayName = displayName
	}
	if model.ID == "gemini-3.1-flash-image" {
		model.MaxTokens = 131072
		model.MaxOutputTokens = 32768
		model.SupportsImages = true
		model.SupportsThinking = true
		model.SupportsTools = false
	}
}

func decodeRaw(raw map[string]json.RawMessage, key string, target any) {
	if value, ok := raw[key]; ok {
		_ = json.Unmarshal(value, target)
	}
}

func fetchAntigravityModels(ctx context.Context, rt *antigravityRuntime, transport http.RoundTripper, account *Account, bases ...*url.URL) (AntigravityAccountSnapshot, error) {
	snapshot, _, err := fetchAntigravityModelsWithQuota(ctx, rt, transport, account, bases...)
	return snapshot, err
}

// fetchAntigravityModelsWithQuota also reports why the quota summary is
// missing, so callers can act on a daily-host verification demand.
func fetchAntigravityModelsWithQuota(ctx context.Context, rt *antigravityRuntime, transport http.RoundTripper, account *Account, bases ...*url.URL) (AntigravityAccountSnapshot, error, error) {
	account.mu.Lock()
	accessToken := account.AccessToken
	projectID := strings.TrimSpace(account.google.ProjectID)
	account.mu.Unlock()
	body := []byte(`{}`)
	if projectID != "" {
		if encoded, err := json.Marshal(map[string]string{"project": projectID}); err == nil {
			body = encoded
		}
	}
	var lastErr error
	for _, base := range bases {
		if base == nil {
			continue
		}
		u := *base
		u.Path = singleJoin(u.Path, "/v1internal:fetchAvailableModels")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
		if err != nil {
			return AntigravityAccountSnapshot{}, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", antigravityUserAgent(rt))
		resp, err := transport.RoundTrip(req)
		if err != nil {
			lastErr = err
			continue
		}
		responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return AntigravityAccountSnapshot{}, nil, &antigravityUnauthorizedError{endpoint: "fetchAvailableModels", body: responseBody}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("fetchAvailableModels failed: %s: %s", resp.Status, logredact.SafeText(responseBody))
			continue
		}
		snapshot, err := parseAntigravityModelSnapshot(responseBody, time.Now())
		if err != nil {
			return AntigravityAccountSnapshot{}, nil, err
		}
		summary, summaryErr := fetchAntigravityQuotaSummary(ctx, rt, transport, account, bases...)
		if summaryErr == nil {
			snapshot.QuotaSummary = &summary
		}
		return snapshot, summaryErr, nil
	}
	if lastErr == nil {
		lastErr = errors.New("fetchAvailableModels has no configured upstream")
	}
	return AntigravityAccountSnapshot{}, nil, lastErr
}

// antigravityForbiddenError is a daily-host 403 from an Antigravity internal
// endpoint. That answer describes Google's account verification or ban state.
type antigravityForbiddenError struct {
	endpoint string
	body     []byte
}

func (e *antigravityForbiddenError) Error() string {
	endpoint := e.endpoint
	if endpoint == "" {
		endpoint = "retrieveUserQuotaSummary"
	}
	return endpoint + " forbidden: " + logredact.SafeText(e.body)
}

// antigravityUnauthorizedError is a 401 from an Antigravity internal endpoint.
type antigravityUnauthorizedError struct {
	endpoint string
	body     []byte
}

func (e *antigravityUnauthorizedError) Error() string {
	endpoint := e.endpoint
	if endpoint == "" {
		endpoint = "antigravity"
	}
	return endpoint + " failed: 401 Unauthorized: " + logredact.SafeText(e.body)
}

func parseAntigravityQuotaSummary(body []byte, fetchedAt time.Time) (AntigravityQuotaSummary, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return AntigravityQuotaSummary{}, err
	}
	type wireBucket struct {
		BucketID          string   `json:"bucketId"`
		DisplayName       string   `json:"displayName"`
		Description       string   `json:"description"`
		Window            string   `json:"window"`
		RemainingFraction *float64 `json:"remainingFraction"`
		RemainingAmount   *int64   `json:"remainingAmount"`
		Disabled          bool     `json:"disabled"`
		ResetTime         string   `json:"resetTime"`
	}
	decodeBucket := func(raw wireBucket) AntigravityQuotaBucket {
		reset, _ := time.Parse(time.RFC3339Nano, raw.ResetTime)
		// proto3 JSON omits zero values, so an enabled bucket without a
		// fraction or amount is exhausted, not unknown.
		if raw.RemainingFraction == nil && raw.RemainingAmount == nil && !raw.Disabled {
			raw.RemainingFraction = new(float64)
		}
		return AntigravityQuotaBucket{
			BucketID:          raw.BucketID,
			DisplayName:       raw.DisplayName,
			Description:       raw.Description,
			Window:            raw.Window,
			RemainingFraction: raw.RemainingFraction,
			RemainingAmount:   raw.RemainingAmount,
			Disabled:          raw.Disabled,
			ResetTime:         reset,
		}
	}

	var description string
	_ = json.Unmarshal(root["description"], &description)
	summary := AntigravityQuotaSummary{FetchedAt: fetchedAt.UTC(), Description: description, Raw: root}
	var buckets []wireBucket
	_ = json.Unmarshal(root["buckets"], &buckets)
	for _, bucket := range buckets {
		summary.Buckets = append(summary.Buckets, decodeBucket(bucket))
	}
	var groupObjects []map[string]json.RawMessage
	_ = json.Unmarshal(root["groups"], &groupObjects)
	for _, raw := range groupObjects {
		var displayName, groupDescription string
		var groupBuckets []wireBucket
		_ = json.Unmarshal(raw["displayName"], &displayName)
		_ = json.Unmarshal(raw["description"], &groupDescription)
		_ = json.Unmarshal(raw["buckets"], &groupBuckets)
		group := AntigravityQuotaGroup{DisplayName: displayName, Description: groupDescription, Raw: raw}
		for _, bucket := range groupBuckets {
			group.Buckets = append(group.Buckets, decodeBucket(bucket))
		}
		summary.Groups = append(summary.Groups, group)
	}
	if len(summary.Buckets) == 0 && len(summary.Groups) == 0 {
		return AntigravityQuotaSummary{}, errors.New("retrieveUserQuotaSummary returned no quota buckets")
	}
	return summary, nil
}

func fetchAntigravityQuotaSummary(ctx context.Context, rt *antigravityRuntime, transport http.RoundTripper, account *Account, bases ...*url.URL) (AntigravityQuotaSummary, error) {
	account.mu.Lock()
	accessToken := account.AccessToken
	projectID := account.google.ProjectID
	account.mu.Unlock()
	requestBody, err := json.Marshal(map[string]string{"project": projectID})
	if err != nil {
		return AntigravityQuotaSummary{}, err
	}
	var lastErr error
	for index, base := range bases {
		if base == nil {
			continue
		}
		u := *base
		u.Path = singleJoin(u.Path, "/v1internal:retrieveUserQuotaSummary")
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(requestBody))
		if err != nil {
			return AntigravityQuotaSummary{}, err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", antigravityUserAgent(rt))
		resp, err := transport.RoundTrip(req)
		if err != nil {
			lastErr = err
			continue
		}
		responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		// Production can demand verification for an account the daily host
		// still serves; only the daily host's 403 describes the account.
		if resp.StatusCode == http.StatusForbidden && index == 0 {
			return AntigravityQuotaSummary{}, &antigravityForbiddenError{endpoint: "retrieveUserQuotaSummary", body: responseBody}
		}
		if resp.StatusCode == http.StatusUnauthorized && index == 0 {
			return AntigravityQuotaSummary{}, &antigravityUnauthorizedError{endpoint: "retrieveUserQuotaSummary", body: responseBody}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("retrieveUserQuotaSummary failed: %s: %s", resp.Status, logredact.SafeText(responseBody))
			continue
		}
		return parseAntigravityQuotaSummary(responseBody, time.Now())
	}
	if lastErr == nil {
		lastErr = errors.New("retrieveUserQuotaSummary has no configured upstream")
	}
	return AntigravityQuotaSummary{}, lastErr
}

func antigravityQuotaWindow(bucket AntigravityQuotaBucket) string {
	value := strings.ToLower(strings.Join([]string{bucket.Window, bucket.BucketID, bucket.DisplayName}, " "))
	switch {
	case strings.Contains(value, "weekly") || strings.Contains(value, "week"):
		return "weekly"
	case strings.Contains(value, "5h") || strings.Contains(value, "five hour") || strings.Contains(value, "5-hour"):
		return "5h"
	default:
		return ""
	}
}

// allBuckets returns every bucket of the summary, top-level ones first.
func (s *AntigravityQuotaSummary) allBuckets() []AntigravityQuotaBucket {
	if s == nil {
		return nil
	}
	buckets := append([]AntigravityQuotaBucket(nil), s.Buckets...)
	for _, group := range s.Groups {
		buckets = append(buckets, group.Buckets...)
	}
	return buckets
}

// antigravityBucketsWindow returns the most consumed bucket of one window,
// with the reset it reports.
func antigravityBucketsWindow(buckets []AntigravityQuotaBucket, window string) (*float64, time.Time) {
	var remaining *float64
	var reset time.Time
	for _, bucket := range buckets {
		if bucket.Disabled || bucket.RemainingFraction == nil || antigravityQuotaWindow(bucket) != window {
			continue
		}
		value := *bucket.RemainingFraction
		betterReset := !bucket.ResetTime.IsZero() && (reset.IsZero() || bucket.ResetTime.Before(reset))
		if remaining == nil || value < *remaining || (value == *remaining && betterReset) {
			copy := value
			remaining = &copy
			reset = bucket.ResetTime
		}
	}
	return remaining, reset
}

func antigravitySummaryWindow(summary *AntigravityQuotaSummary, window string) (*float64, time.Time) {
	return antigravityBucketsWindow(summary.allBuckets(), window)
}

func antigravityModelQuotaFallback(snapshot AntigravityAccountSnapshot) (*float64, time.Time) {
	var remaining *float64
	var reset time.Time
	for _, model := range snapshot.Models {
		if model.Quota.RemainingFraction == nil {
			continue
		}
		value := *model.Quota.RemainingFraction
		betterReset := !model.Quota.ResetTime.IsZero() && (reset.IsZero() || model.Quota.ResetTime.Before(reset))
		if remaining == nil || value < *remaining || (value == *remaining && betterReset) {
			copy := value
			remaining = &copy
			reset = model.Quota.ResetTime
		}
	}
	return remaining, reset
}

func antigravityUsedFraction(remaining *float64) float64 {
	if remaining == nil {
		return 0
	}
	used := 1 - *remaining
	if used < 0 {
		return 0
	}
	if used > 1 {
		return 1
	}
	return used
}

func extractAntigravityAccountUsage(snapshot AntigravityAccountSnapshot) UsageSnapshot {
	fiveHourRemaining, fiveHourReset := antigravitySummaryWindow(snapshot.QuotaSummary, "5h")
	weeklyRemaining, weeklyReset := antigravitySummaryWindow(snapshot.QuotaSummary, "weekly")
	source := "antigravity-quota-summary"
	if fiveHourRemaining == nil {
		fiveHourRemaining, fiveHourReset = antigravityModelQuotaFallback(snapshot)
		source = "antigravity-model-quota"
	}
	fiveHourUsed := antigravityUsedFraction(fiveHourRemaining)
	weeklyUsed := antigravityUsedFraction(weeklyRemaining)
	usage := UsageSnapshot{
		PrimaryUsed:            fiveHourUsed,
		PrimaryUsedPercent:     fiveHourUsed,
		PrimaryUsageReported:   fiveHourRemaining != nil,
		PrimaryResetAt:         fiveHourReset,
		SecondaryUsed:          weeklyUsed,
		SecondaryUsedPercent:   weeklyUsed,
		SecondaryUsageReported: weeklyRemaining != nil,
		SecondaryResetAt:       weeklyReset,
		RetrievedAt:            snapshot.FetchedAt,
		Source:                 source,
		primarySet:             fiveHourRemaining != nil,
		secondarySet:           weeklyRemaining != nil,
	}
	if fiveHourRemaining != nil {
		usage.PrimaryWindowMinutes = 5 * 60
	}
	if weeklyRemaining != nil {
		usage.SecondaryWindowMinutes = 7 * 24 * 60
	}
	return usage
}

// syncAntigravityModels refreshes one account's model inventory and quota.
// The quota summary doubles as the account health probe: a daily-host success
// clears verification markers that only a served request could clear before,
// and a daily-host verification demand sets them.
func syncAntigravityModels(ctx context.Context, rt *antigravityRuntime, transport http.RoundTripper, account *Account, bases ...*url.URL) error {
	previous, hadPrevious := rt.models.AccountSnapshot(account.ID)
	snapshot, quotaErr, err := fetchAntigravityModelsWithQuota(ctx, rt, transport, account, bases...)
	if err != nil {
		return err
	}
	var forbidden *antigravityForbiddenError
	var unauthorized *antigravityUnauthorizedError
	switch {
	case quotaErr == nil:
		clearAntigravityHealth(rt, account)
	case errors.As(quotaErr, &forbidden):
		if needsVerification, banned, _ := classifyAntigravityForbidden(forbidden.body); needsVerification || banned {
			recordAntigravityForbidden(rt, account, forbidden.body)
		}
	case errors.As(quotaErr, &unauthorized):
		// Handled by caller so it can attempt a single refresh-and-retry
		// before marking the account for manual relogin.
	default:
		log.Printf("antigravity quota summary %s failed: %v", account.ID, quotaErr)
	}
	if snapshot.QuotaSummary == nil && hadPrevious && previous.QuotaSummary != nil {
		snapshot.QuotaSummary = previous.QuotaSummary
	}
	rt.models.ReplaceAccount(account.ID, snapshot)
	if account != nil {
		account.mu.Lock()
		account.Usage = extractAntigravityAccountUsage(snapshot)
		account.mu.Unlock()
	}
	if !hadPrevious || !antigravitySnapshotsEquivalent(previous, snapshot) {
		if err := saveAccount(rt, account); err != nil {
			return err
		}
	}
	if forbidden != nil {
		return fmt.Errorf("quota summary: %w", quotaErr)
	}
	if unauthorized != nil {
		return fmt.Errorf("quota summary: %w", quotaErr)
	}
	return nil
}

func antigravitySnapshotsEquivalent(left, right AntigravityAccountSnapshot) bool {
	left.FetchedAt, right.FetchedAt = time.Time{}, time.Time{}
	if left.QuotaSummary != nil {
		summary := *left.QuotaSummary
		summary.FetchedAt = time.Time{}
		left.QuotaSummary = &summary
	}
	if right.QuotaSummary != nil {
		summary := *right.QuotaSummary
		summary.FetchedAt = time.Time{}
		right.QuotaSummary = &summary
	}
	return reflect.DeepEqual(left, right)
}

func isAntigravityModel(rt *antigravityRuntime, model string) bool {
	_, ok := rt.models.Canonical(model)
	return ok
}

func antigravityCanonicalModel(rt *antigravityRuntime, model string) string {
	canonical, _ := rt.models.Canonical(model)
	return canonical
}

func (p *poolState) pinAntigravityConversationLocked(req routing.Request, model, accountID string, now time.Time) error {
	key := req.ConversationID
	oldAccount, oldOwner, oldTime := p.convPin[key], p.convOwner[key], p.convUpdatedAt[key]
	if err := p.pinForUserLocked(req.UserID, key, accountID, now); err != nil {
		return err
	}
	if err := p.pinForUserLocked(req.UserID, "antigravity:"+model+":"+key, accountID, now); err != nil {
		p.unpinLocked(key)
		if oldAccount != "" {
			p.convPin[key], p.convOwner[key], p.convUpdatedAt[key] = oldAccount, oldOwner, oldTime
		}
		return err
	}
	return nil
}

func (p *poolState) selectAntigravityAccount(req routing.Request) (*Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	model := antigravityCanonicalModel(p.antigravity, req.Model)
	conversationID, exclude := req.ConversationID, req.Exclude
	now := time.Now()
	p.evictOldestPinsLocked(now)
	pinKey := "antigravity:" + model + ":" + conversationID
	if conversationID != "" {
		// If conversation was previously pinned to an account of another provider, unpin it
		if pinnedID := p.pinnedForLocked(req.UserID, conversationID); pinnedID != "" {
			for _, account := range p.accounts {
				if account.ID == pinnedID && account.Type != AccountTypeAntigravity {
					p.unpinLocked(conversationID)
					break
				}
			}
		}
		if pinnedID := p.pinnedForLocked(req.UserID, pinKey); pinnedID != "" && (exclude == nil || !exclude[pinnedID]) {
			for _, account := range p.accounts {
				if account.ID != pinnedID || account.Type != AccountTypeAntigravity || !p.antigravity.models.Supports(account.ID, model) {
					continue
				}
				account.mu.Lock()
				until := antigravityModelCooldownLocked(account, model)
				discoveryAvailable, _ := p.antigravity.models.DiscoveryAvailability(account.ID, model, now)
				eligible := accountMatchesRouteLocked(account, req) && !until.After(now) && discoveryAvailable
				account.mu.Unlock()
				if eligible {
					if allowed, _, _ := p.circuitBreakers.AllowTarget(req.Provider, account.ID, model, nil); allowed {
						return account, nil
					}
				}
			}
			p.unpinLocked(pinKey)
		} else if pinnedID := p.pinnedForLocked(req.UserID, conversationID); pinnedID != "" && (exclude == nil || !exclude[pinnedID]) {
			for _, account := range p.accounts {
				if account.ID != pinnedID || account.Type != AccountTypeAntigravity || !p.antigravity.models.Supports(account.ID, model) {
					continue
				}
				account.mu.Lock()
				until := antigravityModelCooldownLocked(account, model)
				discoveryAvailable, _ := p.antigravity.models.DiscoveryAvailability(account.ID, model, now)
				eligible := accountMatchesRouteLocked(account, req) && !until.After(now) && discoveryAvailable
				account.mu.Unlock()
				if eligible {
					if allowed, _, _ := p.circuitBreakers.AllowTarget(req.Provider, account.ID, model, nil); !allowed {
						continue
					}
					if err := p.pinAntigravityConversationLocked(req, model, account.ID, now); err != nil {
						return nil, err
					}
					return account, nil
				}
			}
		}
	}
	var best *Account
	var bestRank antigravityCandidateRank
	for _, account := range p.accounts {
		if account.Type != AccountTypeAntigravity || (exclude != nil && exclude[account.ID]) || !p.antigravity.models.Supports(account.ID, model) {
			continue
		}
		if p.circuitBreakers != nil {
			if allowed, _, _ := p.circuitBreakers.CanAllowTarget(string(AccountTypeAntigravity), account.ID, model, nil); !allowed {
				continue
			}
		}
		telemetry := p.routingTelemetry[account.ID]
		account.mu.Lock()
		until := antigravityModelCooldownLocked(account, model)
		discoveryAvailable, _ := p.antigravity.models.DiscoveryAvailability(account.ID, model, now)
		eligible := accountMatchesRouteLocked(account, req) && !until.After(now) && discoveryAvailable
		score := scoreAccountLocked(account, now) - float64(atomic.LoadInt64(&account.Inflight))*0.02
		rank := antigravityCandidateRankLocked(account, telemetry.ConsecutiveFails, score, now)
		account.mu.Unlock()
		if eligible && (best == nil || antigravityCandidateBetter(rank, bestRank)) {
			best, bestRank = account, rank
		}
	}
	if best != nil {
		if allowed, _, _ := p.circuitBreakers.AllowTarget(req.Provider, best.ID, model, nil); !allowed {
			return nil, nil
		}
	}
	if best != nil && conversationID != "" {
		if err := p.pinAntigravityConversationLocked(req, model, best.ID, now); err != nil {
			return nil, err
		}
	}
	return best, nil
}

const (
	// antigravityDrainStickinessWindow keeps Antigravity traffic on the
	// currently active account across new conversations until its quota or
	// cooldown rotates it out, keeping dormant accounts silent.
	antigravityDrainStickinessWindow   = 5 * time.Hour
	antigravityDrainMaxPenalty         = 2.0
	antigravityDrainMaxConsecutiveFail = 2
)

type antigravityCandidateRank struct {
	accountID   string
	tier        int
	drainActive bool
	lastUsed    time.Time
	score       float64
}

func antigravityDrainActiveLocked(account *Account, consecutiveFails int, now time.Time) bool {
	if account == nil || account.Type != AccountTypeAntigravity {
		return false
	}
	if account.LastUsed.IsZero() || now.Sub(account.LastUsed) >= antigravityDrainStickinessWindow {
		return false
	}
	if account.Penalty > antigravityDrainMaxPenalty || consecutiveFails >= antigravityDrainMaxConsecutiveFail {
		return false
	}
	return true
}

func antigravityCandidateRankLocked(account *Account, consecutiveFails int, score float64, now time.Time) antigravityCandidateRank {
	return antigravityCandidateRank{
		accountID:   account.ID,
		tier:        accountTier(AccountTypeAntigravity, account.PlanType),
		drainActive: antigravityDrainActiveLocked(account, consecutiveFails, now),
		lastUsed:    account.LastUsed,
		score:       score,
	}
}

func antigravityCandidateBetter(candidate, current antigravityCandidateRank) bool {
	if candidate.tier != current.tier {
		return candidate.tier < current.tier
	}
	if candidate.drainActive != current.drainActive {
		return candidate.drainActive
	}
	if candidate.drainActive && !candidate.lastUsed.Equal(current.lastUsed) {
		return candidate.lastUsed.After(current.lastUsed)
	}
	if candidate.score != current.score {
		return candidate.score > current.score
	}
	return candidate.accountID < current.accountID
}

func setAntigravityModelCooldown(rt *antigravityRuntime, account *Account, model string, until time.Time) {
	setAntigravityCooldown(rt, account, antigravityCanonicalModel(rt, model), until)
}

// setAntigravityQuotaCooldown cools down the whole model family when the
// rate-limit body names a shared family bucket, and only the model otherwise.
func setAntigravityQuotaCooldown(rt *antigravityRuntime, account *Account, model string, body []byte, until time.Time) {
	setAntigravityCooldown(rt, account, antigravityRateLimitScope(rt, model, body), until)
}

func setAntigravityCooldown(rt *antigravityRuntime, account *Account, key string, until time.Time) {
	if account == nil || until.IsZero() {
		return
	}
	account.mu.Lock()
	if account.google.ModelRateLimits == nil {
		account.google.ModelRateLimits = make(map[string]time.Time)
	}
	if until.After(account.google.ModelRateLimits[key]) {
		account.google.ModelRateLimits[key] = until
	}
	account.mu.Unlock()
	_ = saveAccount(rt, account)
}

func clearAntigravityModelCooldown(rt *antigravityRuntime, account *Account, model string) {
	if account == nil {
		return
	}
	account.mu.Lock()
	canonical := antigravityCanonicalModel(rt, model)
	_, existed := account.google.ModelRateLimits[canonical]
	delete(account.google.ModelRateLimits, canonical)
	// A served request proves its family bucket has quota again.
	if family := antigravityQuotaFamily(canonical); family != "" {
		_, familyExisted := account.google.ModelRateLimits[antigravityFamilyCooldownKey(family)]
		delete(account.google.ModelRateLimits, antigravityFamilyCooldownKey(family))
		existed = existed || familyExisted
	}
	account.mu.Unlock()
	if existed {
		_ = saveAccount(rt, account)
	}
}

func antigravityFamilyCooldownKey(family string) string {
	return "family:" + family
}

// antigravityModelCooldownLocked returns when a model may be retried on the
// account, honoring both its own cooldown and its family's. Callers hold
// account.mu.
func antigravityModelCooldownLocked(account *Account, model string) time.Time {
	until := account.google.ModelRateLimits[model]
	if family := antigravityQuotaFamily(model); family != "" {
		if familyUntil := account.google.ModelRateLimits[antigravityFamilyCooldownKey(family)]; familyUntil.After(until) {
			until = familyUntil
		}
	}
	return until
}

// antigravityRateLimitScope picks the cooldown key for a 429. Only a
// structured provider-emitted bucket identifier establishes that the limit is
// shared by the family; generic RESOURCE_EXHAUSTED and free-form messages
// stay scoped to the exact model.
func antigravityRateLimitScope(rt *antigravityRuntime, model string, body []byte) string {
	model = antigravityCanonicalModel(rt, model)
	family := antigravityQuotaFamily(model)
	var root any
	if family != "" && json.Unmarshal(body, &root) == nil && antigravityBodyIdentifiesQuotaFamily(root, family) {
		return antigravityFamilyCooldownKey(family)
	}
	return model
}

func antigravityBodyIdentifiesQuotaFamily(value any, family string) bool {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			lowerKey := strings.ToLower(key)
			if text, ok := child.(string); ok && (strings.Contains(lowerKey, "quota") || strings.Contains(lowerKey, "bucket") || strings.Contains(lowerKey, "limit")) {
				identifier := strings.ToLower(strings.TrimSpace(text))
				if identifier == family+"-weekly" || identifier == family+"-5h" {
					return true
				}
			}
			if antigravityBodyIdentifiesQuotaFamily(child, family) {
				return true
			}
		}
	case []any:
		for _, child := range node {
			if antigravityBodyIdentifiesQuotaFamily(child, family) {
				return true
			}
		}
	}
	return false
}

// antigravityPlanQuotaShape names the quota windows in an account's latest
// snapshot, or "" when it has none. Paid plans report a 5-hour window next to
// the weekly one and the free tier only the weekly one, so the shape changes
// as soon as the quota sync sees an upgrade or downgrade.
func antigravityPlanQuotaShape(rt *antigravityRuntime, a *Account) string {
	if rt == nil || a == nil {
		return ""
	}
	snapshot, ok := rt.models.AccountSnapshot(a.ID)
	if !ok || snapshot.QuotaSummary == nil {
		return ""
	}
	fiveHour, _ := antigravitySummaryWindow(snapshot.QuotaSummary, "5h")
	weekly, _ := antigravitySummaryWindow(snapshot.QuotaSummary, "weekly")
	switch {
	case fiveHour != nil && weekly != nil:
		return "5h+weekly"
	case fiveHour != nil:
		return "5h"
	case weekly != nil:
		return "weekly"
	}
	return ""
}

// antigravityPlanMatchesQuota reports whether a plan agrees with the quota
// windows the account reports. An unknown shape agrees with any plan.
func antigravityPlanMatchesQuota(plan, shape string) bool {
	if shape == "" {
		return true
	}
	paid := accountTier(AccountTypeAntigravity, plan) == 1
	return paid == strings.Contains(shape, "5h")
}

const (
	// antigravityPlanCheckInterval spaces steady-state loadCodeAssist plan
	// checks to twice a day; quota-shape changes still trigger an immediate check.
	antigravityPlanCheckInterval = 12 * time.Hour
	antigravitySyncStaggerMin    = 2 * time.Second
	antigravitySyncStaggerMax    = 5 * time.Second
)

// antigravityPlanCheckDue runs the plan check on its 12-hour cadence, and at
// once when the quota shape differs from the one the last successful check
// saw: the quota sync notices a plan change long before the periodic check
// would, and routing ranks accounts by plan.
func antigravityPlanCheckDue(a *Account, shape string, now time.Time) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	changed := shape != "" && shape != a.planQuotaShape
	due := a.PlanCheckedAt.IsZero() || now.Sub(a.PlanCheckedAt) >= antigravityPlanCheckInterval
	if !due && !changed {
		return false
	}
	a.PlanCheckedAt = now
	return true
}

// antigravityPlanChecked records a successful plan check. While the plan
// still disagrees with the quota windows, as when Google reports the new
// quota before the new tier, the check repeats after the retry delay.
func antigravityPlanChecked(a *Account, shape string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.planQuotaShape = shape
	a.PlanCheckedAt = now
	if !antigravityPlanMatchesQuota(a.PlanType, shape) {
		a.PlanCheckedAt = now.Add(accountPlanCheckRetry - antigravityPlanCheckInterval)
	}
}

// antigravityPlanCheckFailed schedules the next Antigravity plan check after
// the retry delay rather than waiting the full 12-hour interval.
func antigravityPlanCheckFailed(a *Account, now time.Time) {
	a.mu.Lock()
	a.PlanCheckedAt = now.Add(accountPlanCheckRetry - antigravityPlanCheckInterval)
	a.mu.Unlock()
}

// recordAntigravityAccountUsed updates LastUsed when an account serves or hits
// quota on Antigravity traffic so lazy sync and active-account routing track it.
func recordAntigravityAccountUsed(account *Account, now time.Time) {
	if account == nil {
		return
	}
	account.mu.Lock()
	if now.After(account.LastUsed) {
		account.LastUsed = now
	}
	account.mu.Unlock()
}

func antigravityBucketPassedReset(bucket AntigravityQuotaBucket, fetchedAt, now time.Time) bool {
	if bucket.Disabled || bucket.RemainingFraction == nil || *bucket.RemainingFraction >= 1.0 {
		return false
	}
	return bucket.ResetTime.After(fetchedAt) && !bucket.ResetTime.After(now)
}

func antigravitySnapshotPassedReset(snapshot AntigravityAccountSnapshot, now time.Time) bool {
	if snapshot.QuotaSummary != nil {
		for _, bucket := range snapshot.QuotaSummary.Buckets {
			if antigravityBucketPassedReset(bucket, snapshot.FetchedAt, now) {
				return true
			}
		}
		for _, group := range snapshot.QuotaSummary.Groups {
			for _, bucket := range group.Buckets {
				if antigravityBucketPassedReset(bucket, snapshot.FetchedAt, now) {
					return true
				}
			}
		}
	}
	for _, model := range snapshot.Models {
		if model.Quota.RemainingFraction != nil && *model.Quota.RemainingFraction < 1.0 &&
			model.Quota.ResetTime.After(snapshot.FetchedAt) && !model.Quota.ResetTime.After(now) {
			return true
		}
	}
	return false
}

// antigravitySyncDue reports whether a background poller tick should contact
// Google for account. Idle accounts with a populated snapshot stay silent
// until they serve traffic or an earlier quota/cooldown reset window passes.
func antigravitySyncDue(rt *antigravityRuntime, account *Account, now time.Time) bool {
	if rt == nil || rt.models == nil || account == nil || account.Type != AccountTypeAntigravity || antigravitySyncPaused(account) {
		return false
	}
	snapshot, ok := rt.models.AccountSnapshot(account.ID)
	if !ok || snapshot.FetchedAt.IsZero() || len(snapshot.Models) == 0 || snapshot.QuotaSummary == nil {
		return true
	}
	account.mu.Lock()
	lastUsed := account.LastUsed
	cooldownPassed := false
	for _, until := range account.google.ModelRateLimits {
		if until.After(snapshot.FetchedAt) && !until.After(now) {
			cooldownPassed = true
			break
		}
	}
	account.mu.Unlock()
	if !lastUsed.IsZero() && lastUsed.After(snapshot.FetchedAt) {
		return true
	}
	if cooldownPassed {
		return true
	}
	return antigravitySnapshotPassedReset(snapshot, now)
}

// antigravitySyncPaused reports whether background refresh and sync must leave
// the account untouched until the operator manually verifies or relogins it.
func antigravitySyncPaused(account *Account) bool {
	if account == nil {
		return true
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	return account.placeholder || account.Disabled || account.Dead ||
		account.NeedsVerification || strings.TrimSpace(account.VerificationURL) != "" ||
		account.NeedsLogin
}

func antigravityAccountHasRefreshToken(account *Account) bool {
	if account == nil {
		return false
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	return strings.TrimSpace(account.RefreshToken) != ""
}

// markAntigravityAuthFailure retires an Antigravity account whose credentials
// were rejected after refresh (or cannot be refreshed) so routing and
// background sync stop hammering Google until the operator manually relogins.
func markAntigravityAuthFailure(rt *antigravityRuntime, account *Account, reason string) {
	if account == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "upstream rejected credentials (401 Unauthorized)"
	}
	if len(reason) > maxAuthErrorLength {
		reason = reason[:maxAuthErrorLength]
	}

	account.mu.Lock()
	alreadyMarked := account.Dead && account.NeedsLogin && account.AuthError == reason
	if !account.Dead {
		account.Penalty += 100.0
	}
	account.Dead = true
	account.NeedsLogin = true
	account.AuthError = reason
	accountID := account.ID
	file := strings.TrimSpace(account.File)
	account.mu.Unlock()

	if alreadyMarked {
		return
	}
	logger.Info("pausing antigravity account pending manual relogin", "account", accountID, "reason", reason)
	if file == "" {
		return
	}
	if err := saveAccount(rt, account); err != nil {
		logger.Warn("failed to persist antigravity auth failure", "account", accountID, "error", err)
	}
}

// clearAntigravityAuthFailure restores an Antigravity account after an
// explicit operator verification proves Google accepts its credentials again.
func clearAntigravityAuthFailure(rt *antigravityRuntime, account *Account) {
	if account == nil {
		return
	}
	account.mu.Lock()
	hadFailure := account.Dead || account.NeedsLogin || account.AuthError != ""
	if hadFailure {
		account.Dead = false
		account.NeedsLogin = false
		account.AuthError = ""
		account.Penalty = 0
	}
	file := strings.TrimSpace(account.File)
	account.mu.Unlock()
	if hadFailure && file != "" {
		_ = saveAccount(rt, account)
	}
}

// retryAntigravityAfterUnauthorized refreshes credentials once and retries fn.
// If the account cannot be refreshed, refresh fails permanently, or the retry
// still returns 401, the account is paused for manual relogin.
func (h *proxyHandler) retryAntigravityAfterUnauthorized(ctx context.Context, account *Account, origErr error, fn func() error) error {
	if !antigravityAccountHasRefreshToken(account) {
		markAntigravityAuthFailure(h.pool.antigravity, account, origErr.Error())
		return origErr
	}
	if refreshErr := h.refresher().refreshAfterAuthFailure(ctx, account); refreshErr != nil {
		if isPermanentRefreshTokenError(refreshErr) {
			markAntigravityAuthFailure(h.pool.antigravity, account, refreshErr.Error())
		}
		return refreshErr
	}
	retryErr := fn()
	var unauthorized *antigravityUnauthorizedError
	if errors.As(retryErr, &unauthorized) {
		markAntigravityAuthFailure(h.pool.antigravity, account, retryErr.Error())
	}
	return retryErr
}

func (h *proxyHandler) syncAntigravityAccount(ctx context.Context, account *Account, provider *AntigravityProvider) {
	if account == nil || provider == nil || account.Type != AccountTypeAntigravity || antigravitySyncPaused(account) {
		return
	}
	if (h.cfg == nil || !h.cfg.disableRefresh) && accountNeedsRefresh(account) {
		if err := h.refresher().refresh(ctx, account); err != nil {
			log.Printf("antigravity refresh %s failed: %v", account.ID, err)
			if isPermanentRefreshTokenError(err) {
				markAntigravityAuthFailure(h.pool.antigravity, account, err.Error())
				return
			}
		}
	}
	runSync := func() error {
		return syncAntigravityModels(ctx, h.pool.antigravity, h.antigravityRoundTripper(account), account, provider.DailyURL(), provider.ProductionURL())
	}
	dailyHealthy := true
	if err := runSync(); err != nil {
		dailyHealthy = false
		var unauthorized *antigravityUnauthorizedError
		if errors.As(err, &unauthorized) {
			if retryErr := h.retryAntigravityAfterUnauthorized(ctx, account, err, runSync); retryErr != nil {
				log.Printf("antigravity sync %s failed: %v", account.ID, retryErr)
				return
			}
			dailyHealthy = true
		} else {
			log.Printf("antigravity sync %s failed: %v", account.ID, err)
		}
	}
	if antigravitySyncPaused(account) {
		return
	}
	now := time.Now()
	shape := antigravityPlanQuotaShape(h.pool.antigravity, account)
	if antigravityPlanCheckDue(account, shape, now) {
		runPlanCheck := func() error {
			return h.checkAntigravityPlan(ctx, account)
		}
		err := runPlanCheck()
		var unauthorized *antigravityUnauthorizedError
		if errors.As(err, &unauthorized) {
			if dailyHealthy {
				// Daily just accepted this account's token; only a permanent
				// OAuth refresh rejection may pause it from a prod-host 401.
				if antigravityAccountHasRefreshToken(account) {
					if refreshErr := h.refresher().refreshAfterAuthFailure(ctx, account); refreshErr != nil {
						if isPermanentRefreshTokenError(refreshErr) {
							markAntigravityAuthFailure(h.pool.antigravity, account, refreshErr.Error())
						}
						err = refreshErr
					} else {
						err = runPlanCheck()
					}
				}
			} else {
				err = h.retryAntigravityAfterUnauthorized(ctx, account, err, runPlanCheck)
			}
		}
		if err != nil {
			antigravityPlanCheckFailed(account, now)
			log.Printf("antigravity plan check %s failed: %v", account.ID, err)
		} else {
			antigravityPlanChecked(account, shape, now)
		}
	}
}

func antigravitySyncStaggerDelay() time.Duration {
	spread := antigravitySyncStaggerMax - antigravitySyncStaggerMin
	if spread <= 0 {
		return antigravitySyncStaggerMin
	}
	return antigravitySyncStaggerMin + time.Duration(rand.Int64N(int64(spread)+1))
}

func antigravitySleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (h *proxyHandler) syncDueAntigravityAccounts(ctx context.Context, provider *AntigravityProvider, now time.Time, sleep func(context.Context, time.Duration) bool) int {
	if provider == nil {
		return 0
	}
	var due []*Account
	for _, account := range h.pool.allAccounts() {
		if antigravitySyncDue(h.pool.antigravity, account, now) {
			due = append(due, account)
		}
	}
	synced := 0
	for i, account := range due {
		if i > 0 && sleep != nil {
			if !sleep(ctx, antigravitySyncStaggerDelay()) {
				return synced
			}
		}
		if ctx.Err() != nil {
			return synced
		}
		checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		h.syncAntigravityAccount(checkCtx, account, provider)
		cancel()
		synced++
	}
	return synced
}

func (h *proxyHandler) startAntigravityModelPoller(ctx context.Context) {
	syncAll := func() {
		provider, _ := h.registry.ForType(AccountTypeAntigravity).(*AntigravityProvider)
		if provider == nil {
			return
		}
		h.syncDueAntigravityAccounts(ctx, provider, time.Now(), antigravitySleepContext)
	}
	go func() {
		syncAll()
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				syncAll()
			}
		}
	}()
}
