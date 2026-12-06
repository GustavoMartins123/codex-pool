package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/ratelimit"
)

// ZAIProvider handles Z.ai GLM Coding Plan accounts through the Anthropic-compatible API.
type ZAIProvider struct {
	apiKeyUpstream

	tokensMu sync.Mutex
	tokens   *zaiProjectTokens
}

const zaiAuthProjectToken = "oauth_pat"

type zaiAccountState struct {
	projectToken bool
	location     zaiTokenLocation
	renewAt      time.Time
	auth         string
	planLevel    string
}

const (
	zaiAuthLegacyOAuth = "oauth"
	zaiAuthAPIKey      = "api_key"
)

var errZAIReloginRequired = errors.New("Z.ai sign-in expired or was revoked; sign in again")

// NewZAIProvider creates a new Z.ai provider.
func NewZAIProvider(zaiBase *url.URL) *ZAIProvider {
	return &ZAIProvider{apiKeyUpstream: apiKeyUpstream{base: zaiBase}}
}

func (p *ZAIProvider) ModelDiscoveryURL() *url.URL {
	return modelDiscoveryURL(p.UpstreamURL("/v1/models"), "/v1/models")
}

func (*ZAIProvider) WireFormat() WireFormat { return WireAnthropic }

func (p *ZAIProvider) Type() AccountType {
	return AccountTypeZAI
}

type ZAIAuthJSON struct {
	APIKey           string   `json:"api_key,omitempty"`
	AuthType         string   `json:"auth_type,omitempty"`
	UserID           string   `json:"user_id,omitempty"`
	BusinessToken    string   `json:"business_token,omitempty"`
	ZCodeJWT         string   `json:"zcode_jwt,omitempty"`
	LinkedAt         string   `json:"linked_at,omitempty"`
	AddedAt          string   `json:"added_at,omitempty"`
	PlanType         string   `json:"plan_type,omitempty"`
	PlanLevel        string   `json:"plan_level,omitempty"`
	Label            string   `json:"label,omitempty"`
	Email            string   `json:"email,omitempty"`
	MonthlyCost      *float64 `json:"monthly_cost,omitempty"`
	SubscriptionCost *float64 `json:"subscription_cost,omitempty"`
	LimitRPM         int      `json:"limit_rpm,omitempty"`
	LimitTPM         int      `json:"limit_tpm,omitempty"`
	DailyTokenLimit  int64    `json:"daily_token_limit,omitempty"`
	WindowMinutes    int      `json:"window_minutes,omitempty"`
	RateLimitTier    string   `json:"rate_limit_tier,omitempty"`
	AllowedSourceIPs []string `json:"allowed_source_ips,omitempty"`
	Dead             bool     `json:"dead,omitempty"`
	Disabled         bool     `json:"disabled,omitempty"`

	ZAIAccessToken string `json:"zai_access_token,omitempty"`
	OrganizationID string `json:"organization_id,omitempty"`
	ProjectID      string `json:"project_id,omitempty"`
	APIKeyID       string `json:"api_key_id,omitempty"`
	NeedsLogin     bool   `json:"needs_login,omitempty"`
	AuthError      string `json:"auth_error,omitempty"`
}

func (p *ZAIProvider) LoadAccount(name, path string, data []byte) (*Account, error) {
	var zj ZAIAuthJSON
	if err := json.Unmarshal(data, &zj); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if zj.AuthType == "oauth" && (zj.APIKey == "" || zj.UserID == "" || zj.BusinessToken == "" || zj.ZCodeJWT == "" || zj.PlanType != "coding_plan") {
		return nil, fmt.Errorf("parse %s: incomplete Z.ai OAuth account", path)
	}
	projectToken := zj.AuthType == zaiAuthProjectToken
	if projectToken && (strings.TrimSpace(zj.ZAIAccessToken) == "" || zj.UserID == "" || zj.PlanType != "coding_plan") {
		return nil, fmt.Errorf("parse %s: incomplete Z.ai OAuth account", path)
	}
	if zj.AuthType != "" && zj.AuthType != "oauth" && !projectToken {
		return nil, fmt.Errorf("parse %s: unsupported Z.ai auth type %q", path, zj.AuthType)
	}
	if zj.APIKey == "" && !projectToken {
		return nil, nil
	}

	planType := strings.TrimSpace(zj.PlanType)
	if planType == "" || planType == "zai" {
		planType = "coding_plan"
	}
	label := strings.TrimSpace(zj.Label)
	if label == "" {
		label = "Z.ai Coding Plan"
		if level := strings.TrimSpace(zj.PlanLevel); level != "" {
			label += " (" + strings.ToUpper(level[:1]) + level[1:] + ")"
		}
	}

	monthlyCost := float64(15.0)
	if zj.MonthlyCost != nil && *zj.MonthlyCost >= 0 {
		monthlyCost = *zj.MonthlyCost
	} else if zj.SubscriptionCost != nil && *zj.SubscriptionCost >= 0 {
		monthlyCost = *zj.SubscriptionCost
	}

	// Coding Plan quota is not a fixed midnight daily window. Keep legacy
	// explicit configuration metadata, but never synthesize usage percentages
	// or reset timestamps when Z.ai has not reported them.
	usage := UsageSnapshot{
		RetrievedAt: time.Now(),
		Source:      "config",
	}
	if zj.WindowMinutes > 0 {
		usage.PrimaryWindowMinutes = zj.WindowMinutes
	}

	acc := &Account{
		Type:             AccountTypeZAI,
		ID:               strings.TrimSuffix(name, filepath.Ext(name)),
		File:             path,
		Label:            label,
		Email:            zj.Email,
		AccessToken:      zj.APIKey,
		PlanType:         planType,
		MonthlyCost:      monthlyCost,
		DailyTokenLimit:  zj.DailyTokenLimit,
		RateLimitTier:    zj.RateLimitTier,
		AllowedSourceIPs: zj.AllowedSourceIPs,
		Dead:             zj.Dead,
		Disabled:         zj.Disabled,
		Usage:            usage,
	}
	level := strings.ToLower(strings.TrimSpace(zj.PlanLevel))
	switch zj.AuthType {
	case "oauth":
		acc.zai = zaiAccountState{auth: zaiAuthLegacyOAuth, planLevel: level}
	case "":
		acc.zai = zaiAccountState{auth: zaiAuthAPIKey, planLevel: level}
	}
	if projectToken {
		acc.AccessToken = ""
		acc.zai = zaiAccountState{projectToken: true, auth: zaiAuthProjectToken, planLevel: level, location: zaiTokenLocation{
			OrganizationID: zj.OrganizationID, ProjectID: zj.ProjectID, APIKeyID: zj.APIKeyID,
		}}
		acc.NeedsLogin = zj.NeedsLogin
		acc.AuthError = zj.AuthError
		if !zj.NeedsLogin {
			acc.RefreshToken = strings.TrimSpace(zj.ZAIAccessToken)
		}
	}
	return acc, nil
}

func (p *ZAIProvider) projectTokens(transport http.RoundTripper) *zaiProjectTokens {
	p.tokensMu.Lock()
	defer p.tokensMu.Unlock()
	if p.tokens == nil {
		if transport == nil {
			transport = http.DefaultTransport
		}
		p.tokens = newZAIProjectTokens(zaiOrigin(p.base), transport)
	}
	return p.tokens
}

func zaiProviderIn(r *ProviderRegistry) *ZAIProvider {
	if r == nil {
		return nil
	}
	zai, _ := r.ForType(AccountTypeZAI).(*ZAIProvider)
	return zai
}

func (p *ZAIProvider) issuedTokens() *zaiProjectTokens {
	p.tokensMu.Lock()
	defer p.tokensMu.Unlock()
	return p.tokens
}

func zaiProjectTokenKey(acc *Account) string { return string(acc.Type) + ":" + acc.ID }

func (p *ZAIProvider) RefreshToken(ctx context.Context, acc *Account, transport http.RoundTripper) error {
	acc.mu.Lock()
	projectToken, oauth, hint, key := acc.zai.projectToken, acc.RefreshToken, acc.zai.location, zaiProjectTokenKey(acc)
	acc.mu.Unlock()
	if !projectToken {
		return nil
	}
	token, err := p.projectTokens(transport).Resolve(ctx, key, oauth, hint)
	if err != nil {
		if zaiTokenStatus(err) == http.StatusNotFound {
			acc.mu.Lock()
			if acc.zai.location == hint {
				acc.zai.location = zaiTokenLocation{}
			}
			acc.mu.Unlock()
		}
		var failure *zaiTokenError
		refused := zaiTokenRejected(err) || (errors.As(err, &failure) && failure.code == "login_required")
		acc.mu.Lock()
		current := acc.RefreshToken == oauth
		acc.mu.Unlock()
		if refused && current {
			return fmt.Errorf("%w (%v)", errZAIReloginRequired, err)
		}
		return err
	}
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if acc.RefreshToken != oauth {
		return nil
	}
	acc.AccessToken = token.Token
	acc.ExpiresAt = token.ExpiresAt
	acc.zai.renewAt = token.RenewAt
	acc.zai.location = token.Location
	return nil
}

func (p *ZAIProvider) dropProjectToken(acc *Account) {
	acc.mu.Lock()
	if !acc.zai.projectToken {
		acc.mu.Unlock()
		return
	}
	token, key := acc.AccessToken, zaiProjectTokenKey(acc)
	acc.zai.renewAt = time.Time{}
	acc.mu.Unlock()
	if tokens := p.issuedTokens(); tokens != nil && token != "" {
		tokens.Invalidate(key, token)
	}
}

func zaiProjectTokenAccountDueLocked(a *Account, now time.Time) bool {
	return a.AccessToken == "" || a.zai.renewAt.IsZero() || !now.Before(a.zai.renewAt)
}

func markZAIReloginRequired(rt *antigravityRuntime, zai *ZAIProvider, a *Account) {
	a.mu.Lock()
	already := a.Dead && a.NeedsLogin && a.RefreshToken == ""
	if !a.Dead {
		a.Penalty += 100.0
	}
	a.Dead = true
	a.NeedsLogin = true
	a.AuthError = errZAIReloginRequired.Error()
	a.RefreshToken = ""
	a.AccessToken = ""
	a.ExpiresAt = time.Time{}
	a.zai.renewAt = time.Time{}
	accountID, key := a.ID, zaiProjectTokenKey(a)
	a.mu.Unlock()
	if zai != nil {
		if tokens := zai.issuedTokens(); tokens != nil {
			tokens.Forget(key)
		}
	}
	if already {
		return
	}
	logger.Info("account needs relogin", "account", accountID, "reason", errZAIReloginRequired.Error())
	if err := saveAccount(rt, a); err != nil {
		logger.Warn("failed to save needs-login state", "account", accountID, "error", err)
	}
}

func saveZAIAccount(a *Account) error {
	a.mu.Lock()
	projectToken, location := a.zai.projectToken, a.zai.location
	needsLogin, authError := a.NeedsLogin, strings.TrimSpace(a.AuthError)
	dead, disabled := a.Dead, a.Disabled
	planType, label, monthlyCost, dailyLimit := a.PlanType, a.Label, a.MonthlyCost, a.DailyTokenLimit
	file := a.File
	modelsFetchedAt := a.ModelsFetchedAt
	var models map[string]DiscoveredModel
	if len(a.Models) > 0 {
		models = make(map[string]DiscoveredModel, len(a.Models))
		for k, v := range a.Models {
			models[k] = v
		}
	}
	if a.AddedAt.IsZero() {
		a.AddedAt = time.Now().UTC()
	}
	addedAt := a.AddedAt
	a.mu.Unlock()
	if !projectToken {
		return saveAPIKeyAccount(a)
	}
	raw, err := a.vault.ReadAccountFile(file)
	if err != nil {
		return err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("parse %s: %w", file, err)
	}
	if len(models) > 0 || providerRequiresModelDiscovery(a.Type) {
		root["provider_model_snapshot"] = providerModelSnapshot{FetchedAt: modelsFetchedAt, Models: models}
	}
	root["added_at"] = addedAt.UTC().Format(time.RFC3339Nano)
	delete(root, "api_key")
	delete(root, "business_token")
	for field, value := range map[string]string{
		"organization_id": location.OrganizationID,
		"project_id":      location.ProjectID,
		"api_key_id":      location.APIKeyID,
	} {
		if value != "" {
			root[field] = value
		} else {
			delete(root, field)
		}
	}
	if planType != "" {
		root["plan_type"] = planType
	}
	if label != "" {
		root["label"] = label
	}
	if monthlyCost > 0 {
		root["monthly_cost"] = monthlyCost
	}
	if dailyLimit > 0 {
		root["daily_token_limit"] = dailyLimit
	}
	for field, set := range map[string]bool{"dead": dead, "disabled": disabled, "needs_login": needsLogin} {
		if set {
			root[field] = true
		} else {
			delete(root, field)
		}
	}
	if needsLogin && authError != "" {
		root["auth_error"] = authError
	} else {
		delete(root, "auth_error")
	}
	return a.vault.PersistJSON(file, root)
}
func (p *ZAIProvider) SetAuthHeaders(req *http.Request, acc *Account) {
	token := ""
	if acc != nil {
		acc.mu.Lock()
		token = acc.AccessToken
		acc.mu.Unlock()
	}
	req.Header.Set("X-Api-Key", token)
	req.Header.Set("Authorization", "Bearer "+token)
	if req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", claudecode.AnthropicVersion)
	}
}

func (p *ZAIProvider) ParseUsage(obj map[string]any) *RequestUsage {
	if obj == nil {
		return nil
	}

	// 1. OpenAI-style usage object (e.g. from chat completions)
	if usageMap, ok := obj["usage"].(map[string]any); ok && usageMap != nil {
		ru := &RequestUsage{Timestamp: time.Now(), InputTokenMode: "inclusive"}
		ru.InputTokens = readInt64(usageMap, "prompt_tokens")
		if ru.InputTokens == 0 {
			ru.InputTokens = readInt64(usageMap, "input_tokens")
		}
		ru.OutputTokens = readInt64(usageMap, "completion_tokens")
		if ru.OutputTokens == 0 {
			ru.OutputTokens = readInt64(usageMap, "output_tokens")
		}
		ru.CachedInputTokens = readInt64(usageMap, "cache_read_input_tokens")
		if ru.CachedInputTokens == 0 {
			ru.CachedInputTokens = readInt64(usageMap, "cached_tokens")
			if ru.CachedInputTokens == 0 {
				if details, ok := usageMap["prompt_tokens_details"].(map[string]any); ok {
					ru.CachedInputTokens = readInt64(details, "cached_tokens")
				}
			}
		}
		if details, ok := usageMap["completion_tokens_details"].(map[string]any); ok {
			ru.ReasoningTokens = readInt64(details, "reasoning_tokens")
		}
		if m, ok := obj["model"].(string); ok && m != "" {
			ru.Model = m
		}
		if ru.InputTokens > 0 || ru.OutputTokens > 0 {
			ru.BillableTokens = ru.InputTokens + ru.OutputTokens
			return ru
		}
	}

	eventType, _ := obj["type"].(string)

	// 2. Anthropic streaming: message_delta and message_start
	if eventType == "message_delta" || eventType == "message_start" {
		return anthropicStreamUsage(obj)
	}

	// 3. Anthropic non-streaming: type == "message"
	if eventType == "message" {
		usageMap, ok := obj["usage"].(map[string]any)
		if !ok || usageMap == nil {
			return nil
		}
		ru := &RequestUsage{Timestamp: time.Now()}
		applyAnthropicInputUsage(ru, usageMap)
		ru.OutputTokens = readInt64(usageMap, "output_tokens")
		if model, ok := obj["model"].(string); ok {
			ru.Model = model
		}
		if ru.InputTokens > 0 || ru.OutputTokens > 0 {
			ru.BillableTokens = ru.InputTokens + ru.OutputTokens
			return ru
		}
	}

	return nil
}

func (p *ZAIProvider) ParseUsageHeaders(acc *Account, headers http.Header) {
	snap, ok := parseZAIResponseRateLimits(headers)
	if !ok {
		return
	}
	acc.mu.Lock()
	if acc.Usage.Source != "zai-quota" {
		acc.Usage = mergeUsage(acc.Usage, snap)
	}
	acc.mu.Unlock()
}

func parseZAIResponseRateLimits(headers http.Header) (UsageSnapshot, bool) {
	if headers == nil {
		return UsageSnapshot{}, false
	}

	snap := UsageSnapshot{
		RetrievedAt: time.Now(),
		Source:      "headers",
	}
	hasPrimary := false
	hasSecondary := false

	// Check standard request rate limit headers
	for _, key := range []string{
		"x-ratelimit-requests-utilization",
		"anthropic-ratelimit-requests-utilization",
	} {
		if pct, ok := ratelimit.ParsePercent(headers.Get(key)); ok {
			snap.PrimaryUsedPercent = pct
			snap.PrimaryUsed = pct
			hasPrimary = true
			break
		}
	}
	if !hasPrimary {
		for _, pair := range [][2]string{
			{"x-ratelimit-remaining-requests", "x-ratelimit-limit-requests"},
			{"x-ratelimit-requests-remaining", "x-ratelimit-requests-limit"},
			{"anthropic-ratelimit-requests-remaining", "anthropic-ratelimit-requests-limit"},
			{"x-ratelimit-remaining", "x-ratelimit-limit"},
		} {
			if pct, ok := ratelimit.UsageFromRemainingLimit(headers, pair[0], pair[1]); ok {
				snap.PrimaryUsedPercent = pct
				snap.PrimaryUsed = pct
				hasPrimary = true
				break
			}
		}
	}

	// Check token rate limit headers
	for _, key := range []string{
		"x-ratelimit-tokens-utilization",
		"anthropic-ratelimit-tokens-utilization",
	} {
		if pct, ok := ratelimit.ParsePercent(headers.Get(key)); ok {
			snap.SecondaryUsedPercent = pct
			snap.SecondaryUsed = pct
			hasSecondary = true
			break
		}
	}
	if !hasSecondary {
		for _, pair := range [][2]string{
			{"x-ratelimit-remaining-tokens", "x-ratelimit-limit-tokens"},
			{"x-ratelimit-tokens-remaining", "x-ratelimit-tokens-limit"},
			{"anthropic-ratelimit-tokens-remaining", "anthropic-ratelimit-tokens-limit"},
		} {
			if pct, ok := ratelimit.UsageFromRemainingLimit(headers, pair[0], pair[1]); ok {
				snap.SecondaryUsedPercent = pct
				snap.SecondaryUsed = pct
				hasSecondary = true
				break
			}
		}
	}

	if !hasPrimary && !hasSecondary {
		return UsageSnapshot{}, false
	}

	// These are immediate API request/token rate limits, not Coding Plan's
	// 5-hour/weekly quota. Report only fields actually supplied upstream.
	snap.PrimaryUsageReported = hasPrimary
	snap.SecondaryUsageReported = hasSecondary
	snap.primarySet = hasPrimary
	snap.secondarySet = hasSecondary

	// Check reset timestamps
	for _, key := range []string{
		"x-ratelimit-reset-requests",
		"x-ratelimit-requests-reset",
		"anthropic-ratelimit-requests-reset",
		"x-ratelimit-reset",
	} {
		if resetAt, ok := ratelimit.ParseReset(headers.Get(key)); ok {
			snap.PrimaryResetAt = resetAt
			break
		}
	}
	for _, key := range []string{
		"x-ratelimit-reset-tokens",
		"x-ratelimit-tokens-reset",
		"anthropic-ratelimit-tokens-reset",
	} {
		if resetAt, ok := ratelimit.ParseReset(headers.Get(key)); ok {
			snap.SecondaryResetAt = resetAt
			break
		}
	}

	return snap, true
}

func isZAIModel(model string) bool {
	_, ok := modelForProvider(AccountTypeZAI, model)
	return ok
}

func zaiCanonicalModel(model string) string {
	if found, ok := modelForProvider(AccountTypeZAI, model); ok {
		return found.ID
	}
	return model
}

type zaiModelError struct {
	Code    int
	Message string
}

func (e *zaiModelError) Error() string {
	return fmt.Sprintf("Z.ai model list code %d: %s", e.Code, e.Message)
}

func (e *zaiModelError) credentialRejected() bool {
	switch e.Code {
	case 1000, 1001, 1003, 1005:
		return true
	}
	return false
}

func parseZAIModels(body []byte) (map[string]DiscoveredModel, error) {
	var envelope struct {
		Success *bool  `json:"success"`
		Code    *int   `json:"code"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	if envelope.Success != nil && !*envelope.Success {
		rejected := &zaiModelError{Message: strings.TrimSpace(envelope.Msg)}
		if envelope.Code != nil {
			rejected.Code = *envelope.Code
		}
		return nil, rejected
	}
	models, err := parseProviderModels(body)
	if err != nil {
		return nil, err
	}
	for id, model := range models {
		if entry, ok := zaiCatalogEntry(model.ID); ok {
			model.DisplayName = entry.DisplayName
			model.Description = entry.Description
			model.ContextWindow = entry.ContextWindow
			model.MaxOutputTokens = entry.MaxTokens
			model.Reasoning = entry.Reasoning
			model.WebSearch = entry.WebSearch
			model.Modalities = append([]string(nil), entry.Input...)
		} else if model.DisplayName == model.ID {
			model.DisplayName = strings.ToUpper(model.ID)
		}
		models[id] = model
	}
	return models, nil
}

func zaiCatalogEntry(id string) (poolModel, bool) {
	for _, model := range modelsForProvider(AccountTypeZAI) {
		if strings.EqualFold(model.ID, id) {
			return model, true
		}
	}
	return poolModel{}, false
}

type zaiQuota struct {
	Level  string
	Limits []zaiQuotaLimit
}

type zaiQuotaLimit struct {
	Type          string
	Unit          int
	Number        int
	Percentage    float64
	HasPercentage bool
	NextReset     time.Time
}

func (q zaiQuota) hasPlan() bool {
	switch strings.ToLower(strings.TrimSpace(q.Level)) {
	case "", "free", "none", "payg", "pay_as_you_go", "pay-as-you-go":
	default:
		return true
	}
	for _, limit := range q.Limits {
		if limit.Type == "TOKENS_LIMIT" || limit.Type == "CREDIT_LIMIT" {
			return true
		}
	}
	return false
}

func (q zaiQuota) usage(now time.Time) (UsageSnapshot, bool) {
	snap := UsageSnapshot{RetrievedAt: now, Source: "zai-quota"}
	var primary, secondary bool
	for _, limit := range q.Limits {
		if limit.Type != "TOKENS_LIMIT" && limit.Type != "CREDIT_LIMIT" || limit.Number <= 0 {
			continue
		}
		used := ratelimit.ClampPercent(limit.Percentage / 100)
		switch {
		case limit.Unit == 3 && !primary:
			primary = true
			snap.PrimaryWindowMinutes = limit.Number * 60
			snap.PrimaryResetAt = limit.NextReset
			if limit.HasPercentage {
				snap.PrimaryUsedPercent, snap.PrimaryUsageReported, snap.primarySet = used, true, true
			}
		case limit.Unit == 6 && !secondary:
			secondary = true
			snap.SecondaryWindowMinutes = limit.Number * 7 * 24 * 60
			snap.SecondaryResetAt = limit.NextReset
			if limit.HasPercentage {
				snap.SecondaryUsedPercent, snap.SecondaryUsageReported, snap.secondarySet = used, true, true
			}
		}
	}
	return snap, primary || secondary
}

func zaiOrigin(base *url.URL) string {
	if base != nil && base.Scheme != "" && base.Host != "" {
		return base.Scheme + "://" + base.Host
	}
	return zaiAPIOrigin
}

func zaiQuotaURL(base *url.URL) string {
	return zaiOrigin(base) + "/api/monitor/usage/quota/limit"
}

func parseZAIQuota(body []byte) (zaiQuota, error) {
	var envelope struct {
		Code    json.RawMessage `json:"code"`
		Success *bool           `json:"success"`
		Msg     string          `json:"msg"`
		Data    *struct {
			Level  string `json:"level"`
			Limits []struct {
				Type          string   `json:"type"`
				Unit          *float64 `json:"unit"`
				Number        *float64 `json:"number"`
				Percentage    *float64 `json:"percentage"`
				NextResetTime *float64 `json:"nextResetTime"`
			} `json:"limits"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return zaiQuota{}, err
	}
	if code := zaiCodeString(envelope.Code); (code != "" && code != "0" && code != "200") || (envelope.Success != nil && !*envelope.Success) {
		return zaiQuota{}, fmt.Errorf("Z.ai quota code %s: %s", code, strings.TrimSpace(envelope.Msg))
	}
	if envelope.Data == nil {
		return zaiQuota{}, nil
	}
	quota := zaiQuota{Level: strings.ToLower(strings.TrimSpace(envelope.Data.Level))}
	for _, raw := range envelope.Data.Limits {
		limit := zaiQuotaLimit{Type: strings.TrimSpace(raw.Type)}
		if raw.Unit != nil {
			limit.Unit = int(*raw.Unit)
		}
		if raw.Number != nil {
			limit.Number = int(*raw.Number)
		}
		if raw.Percentage != nil {
			limit.Percentage, limit.HasPercentage = *raw.Percentage, true
		}
		if raw.NextResetTime != nil && *raw.NextResetTime > 0 {
			limit.NextReset = time.UnixMilli(int64(*raw.NextResetTime))
		}
		if limit.Type != "" {
			quota.Limits = append(quota.Limits, limit)
		}
	}
	return quota, nil
}
