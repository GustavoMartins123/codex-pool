package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"codex-pool-proxy/internal/account"
	"codex-pool-proxy/internal/codexrequest"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/tokenrefresh"
)

// CodexProvider handles OpenAI Codex accounts.
type codexAccountState struct {
	AccountID               string // ChatGPT account ID from tokens.account_id.
	IDTokenChatGPTAccountID string
	CyberAccess             bool
	Cookies                 map[string]string
	ImageGenerationSupport  int32
	ImageGenerationFailures int32
	ImageGenerationRetryAt  int64
	RateLimitResetCredits   []RateLimitResetCredit
	ResetCreditsAvailable   int
	ResetCreditsRetrievedAt time.Time
	ResetCreditRedeeming    bool
	// ActiveStart stays at the original subscription start across renewals;
	// ActiveUntil advances one billing period per cycle.
	SubscriptionActiveStart   time.Time
	SubscriptionActiveUntil   time.Time
	SubscriptionBillingPeriod string
	SubscriptionWillRenew     *bool
	SubscriptionCheckedAt     time.Time
	SubscriptionSource        string // "jwt" (token claims) or "api" (subscriptions endpoint)
	SubscriptionUnsupported   bool   // last probe found no subscription record (e.g. education plans)
}

type CodexProvider struct {
	responsesBase *url.URL
	realtimeBase  *url.URL
	whamBase      *url.URL
	refreshBase   *url.URL
	fingerprint   codexFingerprintStore
}

// NewCodexProvider creates a new Codex provider.
func NewCodexProvider(responsesBase, whamBase, refreshBase *url.URL) *CodexProvider {
	realtimeBase, _ := url.Parse("https://api.openai.com")
	return NewCodexProviderWithRealtime(responsesBase, realtimeBase, whamBase, refreshBase)
}

// NewCodexProviderWithRealtime allows Realtime v2 to use its own public API
// origin. GPT Live remains on the ChatGPT Codex backend because it uses that
// backend's OAuth call shape.
func NewCodexProviderWithRealtime(responsesBase, realtimeBase, whamBase, refreshBase *url.URL) *CodexProvider {
	return &CodexProvider{
		responsesBase: responsesBase,
		realtimeBase:  realtimeBase,
		whamBase:      whamBase,
		refreshBase:   refreshBase,
	}
}

func (p *CodexProvider) ModelDiscoveryURL() *url.URL {
	target := modelDiscoveryURL(p.whamBase, "/codex/models")
	if target == nil {
		return nil
	}
	query := target.Query()
	query.Set("client_version", p.fingerprint.current().ClientVersion)
	target.RawQuery = query.Encode()
	return target
}

func (*CodexProvider) WireFormat() WireFormat { return WireResponses }

func (p *CodexProvider) Type() AccountType {
	return AccountTypeCodex
}

func (p *CodexProvider) LoadAccount(name, path string, data []byte) (*Account, error) {
	var aj CodexAuthJSON
	if err := json.Unmarshal(data, &aj); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if aj.Tokens == nil {
		return nil, nil
	}
	acc := &Account{
		Type:         AccountTypeCodex,
		ID:           strings.TrimSuffix(name, filepath.Ext(name)),
		File:         path,
		AccessToken:  aj.Tokens.AccessToken,
		RefreshToken: aj.Tokens.RefreshToken,
		IDToken:      aj.Tokens.IDToken,
	}
	if aj.Tokens.AccountID != nil {
		acc.codex.AccountID = strings.TrimSpace(*aj.Tokens.AccountID)
	}
	if ip := strings.TrimSpace(aj.AllowedIP); ip != "" {
		acc.AllowedSourceIPs = append(acc.AllowedSourceIPs, ip)
	}
	for _, ip := range aj.AllowedSourceIPs {
		if ip = strings.TrimSpace(ip); ip != "" {
			acc.AllowedSourceIPs = append(acc.AllowedSourceIPs, ip)
		}
	}
	claims := parseCodexClaims(aj.Tokens.IDToken)
	acc.codex.IDTokenChatGPTAccountID = claims.ChatGPTAccountID
	if acc.codex.AccountID == "" && acc.codex.IDTokenChatGPTAccountID != "" {
		acc.codex.AccountID = acc.codex.IDTokenChatGPTAccountID
	}
	acc.PlanType = claims.PlanType
	acc.Email = strings.TrimSpace(claims.Email)
	if aj.PlanType != "" {
		acc.PlanType = account.NormalizeCodexPlanType(aj.PlanType)
	}
	if aj.Subscription != nil {
		applyPersistedCodexSubscription(acc, aj.Subscription)
	}
	applyCodexSubscriptionClaims(acc, claims)
	acc.ExpiresAt = parseCodexClaims(aj.Tokens.AccessToken).ExpiresAt
	if acc.ExpiresAt.IsZero() {
		acc.ExpiresAt = claims.ExpiresAt
	}
	if acc.ExpiresAt.IsZero() && aj.LastRefresh != nil {
		acc.ExpiresAt = aj.LastRefresh.Add(20 * time.Hour)
	}
	if aj.LastRefresh != nil {
		acc.LastRefresh = *aj.LastRefresh
	}
	acc.Dead = aj.Dead
	acc.NeedsLogin = aj.NeedsLogin
	acc.AuthError = aj.AuthError
	acc.codex.CyberAccess = aj.CyberAccess
	if len(aj.CodexCookies) > 0 {
		acc.codex.Cookies = aj.CodexCookies
	}
	return acc, nil
}

func (p *CodexProvider) setCodexCredentials(req *http.Request, acc *Account) {
	if req == nil || acc == nil {
		return
	}
	acc.mu.Lock()
	access := acc.AccessToken
	chatgptAccID := acc.codex.AccountID
	if chatgptAccID == "" {
		chatgptAccID = acc.codex.IDTokenChatGPTAccountID
	}
	acc.mu.Unlock()
	req.Header.Set("Authorization", "Bearer "+access)
	// ChatGPT Account ID needed for ChatGPT backend endpoints.
	if chatgptAccID != "" {
		req.Header.Set("ChatGPT-Account-ID", chatgptAccID)
	}
}

func (p *CodexProvider) SetAuthHeaders(req *http.Request, acc *Account) {
	p.setCodexCredentials(req, acc)
	p.fingerprint.applyRequest(req, acc)
}

func (p *CodexProvider) SetWebSocketAuthHeaders(req *http.Request, acc *Account) {
	p.setCodexCredentials(req, acc)
	p.fingerprint.applyWebSocketRequest(req, acc)
}

func (p *CodexProvider) RefreshToken(ctx context.Context, acc *Account, transport http.RoundTripper) error {
	acc.mu.Lock()
	refreshTok := acc.RefreshToken
	acc.mu.Unlock()

	if refreshTok == "" {
		return errors.New("no refresh token")
	}

	// Match official Codex CLI refresh request: JSON body with refresh_reason,
	// originator header, and Codex CLI User-Agent.
	body := map[string]string{
		"client_id":      CodexOAuthClientID,
		"grant_type":     "refresh_token",
		"refresh_reason": "proactive_expiry",
		"refresh_token":  refreshTok,
	}
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		return err
	}
	refreshURL := p.refreshBase.ResolveReference(&url.URL{Path: "/oauth/token"})
	req, err := tokenrefresh.NewRequest(ctx, refreshURL.String(), "application/json", p.fingerprint.userAgent(), bytes.NewReader(bodyJSON))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", httpwire.CodexAcceptEncoding)
	req.Header.Set("originator", p.fingerprint.originator())

	resp, err := transport.RoundTrip(req)
	if err != nil {
		return err
	}
	if err := httpwire.DecodeResponseBody(resp); err != nil {
		_ = resp.Body.Close()
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return tokenrefresh.Failure(resp, "refresh unauthorized")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return tokenrefresh.Failure(resp, "refresh failed")
	}

	var payload struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return err
	}
	if payload.AccessToken == "" {
		return errors.New("empty access token after refresh")
	}

	acc.mu.Lock()
	acc.AccessToken = payload.AccessToken
	if payload.RefreshToken != "" {
		acc.RefreshToken = payload.RefreshToken
	}
	if accessExp := parseCodexClaims(payload.AccessToken).ExpiresAt; !accessExp.IsZero() {
		acc.ExpiresAt = accessExp
	}
	if payload.IDToken != "" {
		acc.IDToken = payload.IDToken
		claims := parseCodexClaims(payload.IDToken)
		if acc.ExpiresAt.IsZero() && !claims.ExpiresAt.IsZero() {
			acc.ExpiresAt = claims.ExpiresAt
		}
		if claims.ChatGPTAccountID != "" {
			acc.codex.IDTokenChatGPTAccountID = claims.ChatGPTAccountID
			if acc.codex.AccountID == "" {
				acc.codex.AccountID = claims.ChatGPTAccountID
			}
		}
		if claims.PlanType != "" {
			acc.PlanType = claims.PlanType
		}
		if email := strings.TrimSpace(claims.Email); email != "" {
			acc.Email = email
		}
		applyCodexSubscriptionClaims(acc, claims)
	}
	acc.LastRefresh = time.Now().UTC()
	acc.Dead = false
	acc.NeedsLogin = false
	acc.AuthError = ""
	acc.mu.Unlock()

	return saveAccount(nil, acc)
}

func (p *CodexProvider) ParseUsage(obj map[string]any) *RequestUsage {
	// Try token_count event format first
	if ru := p.parseTokenCountEvent(obj); ru != nil {
		return ru
	}
	// Then try response usage format
	return p.parseResponseUsage(obj)
}

// parseTokenCountEvent delegates to the shared implementation in usage.go.
func (p *CodexProvider) parseTokenCountEvent(obj map[string]any) *RequestUsage {
	return parseTokenCountEvent(obj)
}

// parseResponseUsage extracts usage from Codex SSE response events.
func (p *CodexProvider) parseResponseUsage(obj map[string]any) *RequestUsage {
	usageMap, ok := obj["usage"].(map[string]any)
	if !ok || usageMap == nil {
		if resp, ok := obj["response"].(map[string]any); ok {
			usageMap, ok = resp["usage"].(map[string]any)
			if !ok || usageMap == nil {
				return nil
			}
		} else {
			return nil
		}
	}

	ru := &RequestUsage{Timestamp: time.Now(), InputTokenMode: "inclusive"}
	ru.InputTokens = readInt64(usageMap, "input_tokens")
	ru.OutputTokens = readInt64(usageMap, "output_tokens")

	if details, ok := usageMap["input_tokens_details"].(map[string]any); ok {
		ru.CachedInputTokens = readInt64(details, "cached_tokens")
		ru.CacheCreationTokens = readInt64(details, "cache_write_tokens")
	}
	if ru.CachedInputTokens == 0 {
		ru.CachedInputTokens = readInt64(usageMap, "cache_read_input_tokens")
	}

	if details, ok := usageMap["output_tokens_details"].(map[string]any); ok {
		ru.ReasoningTokens = readInt64(details, "reasoning_tokens")
	}

	ru.BillableTokens = ru.InputTokens - ru.CachedInputTokens + ru.OutputTokens

	if ru.InputTokens == 0 && ru.OutputTokens == 0 {
		return nil
	}

	if v, ok := obj["prompt_cache_key"].(string); ok {
		ru.PromptCacheKey = v
	}

	// Extract model from response object or top-level
	if m, ok := obj["model"].(string); ok && m != "" {
		ru.Model = m
	} else if resp, ok := obj["response"].(map[string]any); ok {
		if m, ok := resp["model"].(string); ok && m != "" {
			ru.Model = m
		}
	}

	return ru
}

func (p *CodexProvider) ParseUsageHeaders(acc *Account, headers http.Header) {
	if acc == nil {
		return
	}
	primary := codexUsageWindowFromHeaders(headers, "Primary")
	secondary := codexUsageWindowFromHeaders(headers, "Secondary")
	snap, ok := normalizeCodexUsageWindows(primary, secondary, time.Now(), "headers")
	if !ok {
		return
	}

	if headers.Get("X-Codex-Credits-Has-Credits") != "" ||
		headers.Get("X-Codex-Credits-Unlimited") != "" ||
		headers.Get("X-Codex-Credits-Balance") != "" {
		snap.creditsSet = true
		snap.HasCredits = strings.EqualFold(headers.Get("X-Codex-Credits-Has-Credits"), "true")
		snap.CreditsUnlimited = strings.EqualFold(headers.Get("X-Codex-Credits-Unlimited"), "true")
		if balance := headers.Get("X-Codex-Credits-Balance"); balance != "" {
			snap.CreditsBalance, _ = strconv.ParseFloat(balance, 64)
		}
	}

	acc.mu.Lock()
	acc.Usage = mergeUsage(acc.Usage, snap)
	acc.mu.Unlock()
}

func codexUsageWindowFromHeaders(headers http.Header, slot string) *codexUsageWindow {
	used, _ := strconv.ParseFloat(headers.Get("X-Codex-"+slot+"-Used-Percent"), 64)
	minutes, _ := strconv.Atoi(headers.Get("X-Codex-" + slot + "-Window-Minutes"))
	resetUnix, _ := strconv.ParseInt(headers.Get("X-Codex-"+slot+"-Reset-At"), 10, 64)
	if used == 0 && minutes == 0 && resetUnix == 0 {
		return nil
	}
	window := &codexUsageWindow{
		UsedPercent:   used / 100.0,
		WindowMinutes: minutes,
	}
	if resetUnix > 0 {
		window.ResetAt = time.Unix(resetUnix, 0)
	}
	return window
}

func (p *CodexProvider) UpstreamURL(path string) *url.URL {
	if contextRoute(path) {
		return p.responsesBase
	}
	if isCodexLegacyLiveCallCreatePath(path) {
		// Codex creates Frameless WebRTC calls through the ChatGPT backend, but
		// joins their sideband sockets through the direct Realtime origin.
		return p.responsesBase
	}
	if isCodexRealtimePath(path) {
		return p.realtimeBase
	}
	if strings.HasPrefix(path, "/backend-api/") {
		return p.whamBase
	}
	return p.responsesBase
}

// isCodexRealtimePath is intentionally restricted to the native Realtime
// transports so ordinary /v1 requests retain their existing ChatGPT routing.
func isCodexRealtimePath(path string) bool {
	path = httpwire.NormalizePath(path)
	return path == "/v1/realtime" ||
		strings.HasPrefix(path, "/v1/realtime/") ||
		isCodexLivePath(path)
}

func isCodexPublicLivePath(path string) bool {
	path = httpwire.NormalizePath(path)
	return path == "/live" || strings.HasPrefix(path, "/live/")
}

func isCodexLegacyLivePath(path string) bool {
	path = httpwire.NormalizePath(path)
	return path == "/v1/live" || strings.HasPrefix(path, "/v1/live/")
}

func isCodexLegacyLiveCallCreatePath(path string) bool {
	return httpwire.NormalizePath(path) == "/v1/live"
}

func isCodexLivePath(path string) bool {
	return isCodexPublicLivePath(path) || isCodexLegacyLivePath(path)
}

func (p *CodexProvider) MatchesPath(path string) bool {
	return strings.HasPrefix(path, "/v1/") ||
		strings.HasPrefix(path, "/responses") ||
		strings.HasPrefix(path, "/ws") ||
		strings.HasPrefix(path, "/backend-api/") ||
		strings.HasPrefix(path, "/api/codex/")
}

func (p *CodexProvider) NormalizePath(path string) string {
	if contextRoute(path) {
		return nativeContextPath(path)
	}
	normalized := httpwire.NormalizePath(path)
	if normalized == "/live" {
		return "/v1/live"
	}
	if strings.HasPrefix(normalized, "/live/") {
		return "/v1/live/" + strings.TrimPrefix(normalized, "/live/")
	}
	if normalized == "/v1/live" {
		return "/realtime/calls"
	}
	if strings.HasPrefix(normalized, "/v1/live/") {
		return normalized
	}
	if mapped := codexrequest.MapResponsesPath(path); mapped != "" {
		return mapped
	}
	if strings.HasPrefix(path, "/v1/responses/") {
		return strings.TrimPrefix(path, "/v1")
	}
	if strings.HasPrefix(path, "/responses/") {
		return path
	}
	if strings.HasPrefix(path, "/v1/models") {
		return "/models"
	}
	// If caller already included /backend-api in the request path, avoid
	// duplicating it when we join against upstreams that also include /backend-api.
	if strings.HasPrefix(path, "/backend-api/") {
		trimmed := strings.TrimPrefix(path, "/backend-api")
		if trimmed == "" {
			return "/"
		}
		return trimmed
	}
	return path
}

func (p *CodexProvider) DetectsSSE(path string, contentType string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "text/event-stream") {
		return true
	}
	if strings.Contains(ct, "application/json") || strings.Contains(ct, "text/plain") {
		return false
	}
	return path == "/responses" || path == "/v1/responses" || strings.HasPrefix(path, "/responses/compact") || strings.HasPrefix(path, "/v1/responses/compact")
}

// parseCodexClaims extracts claims from a Codex JWT ID token.
func parseCodexClaims(idToken string) codexJWTClaims {
	var out codexJWTClaims
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return out
	}
	payloadB64 := parts[1]
	payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return out
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return out
	}
	if exp, ok := payload["exp"].(float64); ok {
		out.ExpiresAt = time.Unix(int64(exp), 0)
	}
	if acc, ok := payload["chatgpt_account_id"].(string); ok {
		out.ChatGPTAccountID = acc
	}
	out.Subject, _ = payload["sub"].(string)
	out.Email, _ = payload["email"].(string)
	if auth, ok := payload["https://api.openai.com/auth"].(map[string]any); ok {
		if acc, ok := auth["chatgpt_account_id"].(string); ok && acc != "" {
			out.ChatGPTAccountID = acc
		}
		if plan, ok := auth["chatgpt_plan_type"].(string); ok {
			out.PlanType = account.NormalizeCodexPlanType(plan)
		}
		out.ChatGPTUserID, _ = auth["chatgpt_user_id"].(string)
		if out.ChatGPTUserID == "" {
			out.ChatGPTUserID, _ = auth["user_id"].(string)
		}
		out.SubscriptionActiveStart = parseCodexClaimTime(auth["chatgpt_subscription_active_start"])
		out.SubscriptionActiveUntil = parseCodexClaimTime(auth["chatgpt_subscription_active_until"])
	}
	if out.PlanType == "" {
		out.PlanType = "pro"
	}
	return out
}

func parseCodexClaimTime(v any) time.Time {
	s, ok := v.(string)
	if !ok || s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// applyCodexSubscriptionClaims fills subscription dates from token claims.
// Endpoint data wins unless the token carries a newer active_until, which
// means a renewal the last probe has not seen yet; token claims can stay
// frozen at the pre-renewal date.
func applyCodexSubscriptionClaims(acc *Account, claims codexJWTClaims) {
	if claims.SubscriptionActiveUntil.IsZero() {
		return
	}
	if acc.codex.SubscriptionSource == "api" && !claims.SubscriptionActiveUntil.After(acc.codex.SubscriptionActiveUntil) {
		return
	}
	acc.codex.SubscriptionActiveStart = claims.SubscriptionActiveStart
	acc.codex.SubscriptionActiveUntil = claims.SubscriptionActiveUntil
	if acc.codex.SubscriptionSource != "api" {
		acc.codex.SubscriptionSource = "jwt"
	}
}

type codexJWTClaims struct {
	ExpiresAt time.Time
	// ChatGPTAccountID names the ChatGPT workspace, which every member of a
	// Team or Business workspace shares; it does not identify the user.
	ChatGPTAccountID        string
	ChatGPTUserID           string
	Subject                 string
	Email                   string
	PlanType                string
	SubscriptionActiveStart time.Time
	SubscriptionActiveUntil time.Time
}

// userKey identifies the ChatGPT user behind the token, independent of the
// workspace it is scoped to. It is empty when the token names no user.
func (c codexJWTClaims) userKey() string {
	if id := strings.TrimSpace(c.ChatGPTUserID); id != "" {
		return id
	}
	if sub := strings.TrimSpace(c.Subject); sub != "" {
		return sub
	}
	return strings.ToLower(strings.TrimSpace(c.Email))
}

// contributionIdentity is the provider account a Codex login registers: one
// user inside one workspace. Tokens that name no user fall back to the
// workspace alone, the identity earlier releases recorded.
func (c codexJWTClaims) contributionIdentity() string {
	if c.ChatGPTAccountID == "" {
		return ""
	}
	if user := c.userKey(); user != "" {
		return c.ChatGPTAccountID + "|user:" + user
	}
	return c.ChatGPTAccountID
}
