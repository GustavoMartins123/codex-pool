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
	"time"

	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/ratelimit"
)

// ZAIProvider handles Z.ai GLM Coding Plan accounts through the Anthropic-compatible API.
type ZAIProvider struct {
	apiKeyUpstream
}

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
	APIKey           string   `json:"api_key"`
	AuthType         string   `json:"auth_type,omitempty"`
	UserID           string   `json:"user_id,omitempty"`
	BusinessToken    string   `json:"business_token,omitempty"`
	ZCodeJWT         string   `json:"zcode_jwt,omitempty"`
	OAuthToken       string   `json:"zai_oauth_token,omitempty"`
	OrganizationID   string   `json:"organization_id,omitempty"`
	ProjectID        string   `json:"project_id,omitempty"`
	KeyID            string   `json:"key_id,omitempty"`
	APIKeyExpiresAt  string   `json:"api_key_expires_at,omitempty"`
	LinkedAt         string   `json:"linked_at,omitempty"`
	AddedAt          string   `json:"added_at,omitempty"`
	PlanType         string   `json:"plan_type,omitempty"`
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
}

func (p *ZAIProvider) LoadAccount(name, path string, data []byte) (*Account, error) {
	var zj ZAIAuthJSON
	if err := json.Unmarshal(data, &zj); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if zj.AuthType == "oauth" && (zj.APIKey == "" || zj.UserID == "" || zj.BusinessToken == "" || zj.ZCodeJWT == "" || zj.PlanType != "coding_plan") {
		return nil, fmt.Errorf("parse %s: incomplete Z.ai OAuth account", path)
	}
	if zj.AuthType != "" && zj.AuthType != "oauth" {
		return nil, fmt.Errorf("parse %s: unsupported Z.ai auth type %q", path, zj.AuthType)
	}
	location := zaiKeyLocation{organizationID: strings.TrimSpace(zj.OrganizationID), projectID: strings.TrimSpace(zj.ProjectID), keyID: strings.TrimSpace(zj.KeyID)}
	if location.keyID != "" && (zj.AuthType != "oauth" || location.organizationID == "" || location.projectID == "") {
		return nil, fmt.Errorf("parse %s: incomplete Z.ai project key location", path)
	}
	if zj.APIKey == "" {
		return nil, nil
	}

	planType := strings.TrimSpace(zj.PlanType)
	if planType == "" || planType == "zai" {
		planType = "coding_plan"
	}
	label := strings.TrimSpace(zj.Label)
	if label == "" {
		label = "Z.ai Coding Plan"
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
	if location.keyID != "" {
		// The stored key is a short-lived project token; the business token
		// renews it.
		acc.zai = zaiAccountState{location: location, oauthToken: strings.TrimSpace(zj.OAuthToken)}
		acc.RefreshToken = strings.TrimSpace(zj.BusinessToken)
		if expiresAt, err := time.Parse(time.RFC3339, zj.APIKeyExpiresAt); err == nil {
			acc.ExpiresAt = expiresAt
		}
	}
	return acc, nil
}

// zaiKeyLocation names a Z.ai API key by its organization, project and key
// ID. The key ID is not a secret.
type zaiKeyLocation struct {
	organizationID string
	projectID      string
	keyID          string
}

func (l zaiKeyLocation) keysURL() string {
	return zaiAPIOrigin + "/api/biz/v1/organization/" + url.PathEscape(l.organizationID) + "/projects/" + url.PathEscape(l.projectID) + "/api_keys"
}

// zaiAccountState holds what renews the project token of an account linked
// through the Z.ai sign-in.
type zaiAccountState struct {
	location   zaiKeyLocation
	oauthToken string
}

// projectTokens reports whether the account authenticates with short-lived
// project tokens instead of a fixed API key.
func (s zaiAccountState) projectTokens() bool {
	return s.location.keyID != ""
}

// Project tokens last about ten minutes. They are renewed this long before
// expiry, and never more often than the retry interval.
const (
	zaiProjectTokenHeadroom      = 2 * time.Minute
	zaiProjectTokenRetryInterval = 30 * time.Second
)

// The token endpoint identifies the requesting client by type and version.
const (
	zaiProjectTokenClientType    = "zcode"
	zaiProjectTokenClientVersion = "4.0.0"
)

// zaiProjectToken is a short-lived token Z.ai issues for one API key.
type zaiProjectToken struct {
	token     string
	expiresAt time.Time
}

// issueZAIProjectToken asks Z.ai for a project token of the key at location.
func issueZAIProjectToken(ctx context.Context, client *http.Client, location zaiKeyLocation, businessToken string) (zaiProjectToken, error) {
	var data struct {
		Enable      *bool   `json:"enable"`
		AccessToken string  `json:"accessToken"`
		TokenType   string  `json:"tokenType"`
		ExpiresIn   float64 `json:"expiresIn"`
		ExpiresAt   float64 `json:"expiresAt"`
	}
	started := time.Now()
	body := map[string]string{"clientType": zaiProjectTokenClientType, "clientVersion": zaiProjectTokenClientVersion}
	target := location.keysURL() + "/" + url.PathEscape(location.keyID) + "/access_tokens"
	if err := zaiDo(ctx, client, http.MethodPost, target, "Bearer "+businessToken, body, &data); err != nil {
		return zaiProjectToken{}, err
	}
	if data.Enable != nil && !*data.Enable {
		return zaiProjectToken{}, errors.New("Z.ai has project tokens disabled for this key")
	}
	token := strings.TrimSpace(data.AccessToken)
	if token == "" || !strings.EqualFold(data.TokenType, "Bearer") || data.ExpiresIn <= 0 || data.ExpiresAt <= 0 {
		return zaiProjectToken{}, errors.New("Z.ai returned an invalid project token")
	}
	// The lifetime counts from the request, so network time does not extend it.
	expiresAt := time.Unix(int64(data.ExpiresAt), 0)
	if byLifetime := started.Add(time.Duration(data.ExpiresIn * float64(time.Second))); byLifetime.Before(expiresAt) {
		expiresAt = byLifetime
	}
	if !expiresAt.After(time.Now()) {
		return zaiProjectToken{}, errors.New("Z.ai returned an expired project token")
	}
	return zaiProjectToken{token: token, expiresAt: expiresAt}, nil
}

// RefreshToken renews the project token of an account linked through the
// Z.ai sign-in. A business token refused with 401 is renewed once from the
// stored OAuth token. Accounts with a fixed API key have nothing to renew.
func (p *ZAIProvider) RefreshToken(ctx context.Context, acc *Account, transport http.RoundTripper) error {
	acc.mu.Lock()
	state := acc.zai
	businessToken := acc.RefreshToken
	acc.mu.Unlock()
	if !state.projectTokens() {
		return nil
	}
	if businessToken == "" {
		return errors.New("Z.ai account has no business token")
	}
	client := &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	issued, err := issueZAIProjectToken(ctx, client, state.location, businessToken)
	if zaiUnauthorized(err) && state.oauthToken != "" {
		if businessToken, err = zaiBusinessLogin(ctx, client, state.oauthToken); err == nil {
			issued, err = issueZAIProjectToken(ctx, client, state.location, businessToken)
		}
	}
	if err != nil {
		return err
	}
	acc.mu.Lock()
	acc.AccessToken = issued.token
	acc.ExpiresAt = issued.expiresAt
	acc.RefreshToken = businessToken
	acc.Dead = false
	acc.mu.Unlock()
	return nil
}
func (p *ZAIProvider) SetAuthHeaders(req *http.Request, acc *Account) {
	req.Header.Set("X-Api-Key", acc.AccessToken)
	req.Header.Set("Authorization", "Bearer "+acc.AccessToken)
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
	acc.Usage = mergeUsage(acc.Usage, snap)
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
