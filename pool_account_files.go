package main

import (
	"codex-pool-proxy/internal/credstore"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CodexAuthJSON is the format for Codex auth.json files.
type CodexAuthJSON struct {
	OpenAIKey        *string                `json:"OPENAI_API_KEY"`
	Tokens           *TokenData             `json:"tokens"`
	LastRefresh      *time.Time             `json:"last_refresh"`
	Dead             bool                   `json:"dead"`
	NeedsLogin       bool                   `json:"needs_login"`
	AuthError        string                 `json:"auth_error"`
	AllowedIP        string                 `json:"allowed_ip"`
	AllowedSourceIPs []string               `json:"allowed_source_ips"`
	CyberAccess      bool                   `json:"cyber_access"`
	CodexCookies     map[string]string      `json:"cookies"`
	PlanType         string                 `json:"plan_type"`
	Subscription     *CodexSubscriptionJSON `json:"subscription,omitempty"`
}

type TokenData struct {
	IDToken      string  `json:"id_token"`
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	AccountID    *string `json:"account_id"`
}

// GeminiAuthJSON is the format for Gemini oauth_creds.json files.
// Files should be named gemini_*.json in the pool folder.
type GeminiAuthJSON struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	ExpiryDate   int64  `json:"expiry_date"`  // Unix timestamp in milliseconds
	PlanType     string `json:"plan_type"`    // e.g., "ultra", "gemini"
	LastRefresh  string `json:"last_refresh"` // RFC3339 timestamp of last refresh attempt
}

// AntigravityAuthJSON is the durable Google Antigravity OAuth credential.
// The optional model snapshot keeps the public catalog stable when Google's
// discovery endpoint is temporarily unavailable.
type AntigravityAuthJSON struct {
	Type              string                      `json:"type"`
	AccessToken       string                      `json:"access_token"`
	RefreshToken      string                      `json:"refresh_token"`
	TokenType         string                      `json:"token_type,omitempty"`
	Scope             string                      `json:"scope,omitempty"`
	ExpiresAt         string                      `json:"expired,omitempty"`
	ExpiryDate        int64                       `json:"expiry_date,omitempty"`
	Email             string                      `json:"email,omitempty"`
	ProjectID         string                      `json:"project_id"`
	PlanType          string                      `json:"plan_type,omitempty"`
	PlanName          string                      `json:"plan_name,omitempty"`
	PlanSharing       string                      `json:"plan_sharing,omitempty"`
	LastRefresh       string                      `json:"last_refresh,omitempty"`
	Disabled          bool                        `json:"disabled,omitempty"`
	Dead              bool                        `json:"dead,omitempty"`
	NeedsLogin        bool                        `json:"needs_login,omitempty"`
	AuthError         string                      `json:"auth_error,omitempty"`
	ModelSnapshot     *AntigravityAccountSnapshot `json:"model_snapshot,omitempty"`
	ModelCooldowns    map[string]string           `json:"model_rate_limits,omitempty"`
	NeedsVerification bool                        `json:"needs_verification,omitempty"`
	VerificationURL   string                      `json:"verification_url,omitempty"`
	HealthError       string                      `json:"health_error,omitempty"`
}

// ClaudeAuthJSON is the format for Claude auth files.
// Files should be named claude_*.json in the pool folder.
// Supports both API key format and OAuth format (from Claude Code).
type ClaudeAuthJSON struct {
	// API key format
	APIKey   string `json:"api_key,omitempty"`
	PlanType string `json:"plan_type,omitempty"` // optional: pro, max, etc.

	AllowedIP        string   `json:"allowed_ip,omitempty"`
	AllowedSourceIPs []string `json:"allowed_source_ips,omitempty"`

	// OAuth format (from Claude Code keychain)
	ClaudeAiOauth *ClaudeOAuthData `json:"claudeAiOauth,omitempty"`

	// Learned from Anthropic's bootstrap endpoint
	AccountUUID string `json:"account_uuid,omitempty"`
	AddedAt     string `json:"added_at,omitempty"`
}

// ClaudeOAuthData is the OAuth token structure from Claude Code.
type ClaudeOAuthData struct {
	AccessToken      string   `json:"accessToken"`
	RefreshToken     string   `json:"refreshToken"`
	ExpiresAt        int64    `json:"expiresAt"` // Unix timestamp in milliseconds
	Scopes           []string `json:"scopes"`
	SubscriptionType string   `json:"subscriptionType"` // pro, max, etc.
	RateLimitTier    string   `json:"rateLimitTier"`
}

func loadPool(dir string, registry *ProviderRegistry, vault credstore.Vault) ([]*Account, error) {
	var accs []*Account
	started := time.Now()
	// LoadAccount registers model snapshots as it decodes each file. Stage those
	// writes so requests can use the complete live catalog throughout a reload.
	var antigravity *AntigravityProvider
	if registry != nil {
		antigravity, _ = registry.ForType(AccountTypeAntigravity).(*AntigravityProvider)
	}
	var staged AntigravityProvider

	// Load accounts from provider subdirectories: pool/codex/, pool/claude/, pool/gemini/
	providerDirs := map[string]AccountType{
		"codex":       AccountTypeCodex,
		"claude":      AccountTypeClaude,
		"gemini":      AccountTypeGemini,
		"antigravity": AccountTypeAntigravity,
		"kimi":        AccountTypeKimi,
		"minimax":     AccountTypeMinimax,
		"zai":         AccountTypeZAI,
		"xiaomi":      AccountTypeXiaomi,
		"grok":        AccountTypeGrok,
		"adverserial": AccountTypeAdverserial,
		"opencode_go": AccountTypeOpencodeGo,
		"qwen":        AccountTypeQwen,
		"aistudio":    AccountTypeAIStudio,
	}

	for subdir, accountType := range providerDirs {
		providerDir := filepath.Join(dir, subdir)
		entries, err := os.ReadDir(providerDir)
		if os.IsNotExist(err) {
			continue // Skip if provider directory doesn't exist
		}
		if err != nil {
			return nil, fmt.Errorf("read pool dir %s: %w", providerDir, err)
		}

		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			if registry == nil {
				return nil, fmt.Errorf("cannot load accounts without a provider registry")
			}
			provider := registry.ForType(accountType)
			if provider == nil {
				continue
			}
			if accountType == AccountTypeAntigravity && antigravity != nil {
				provider = &staged
			}
			path := filepath.Join(providerDir, e.Name())
			data, err := vault.ReadAccountFile(path)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", path, err)
			}

			acc, err := provider.LoadAccount(e.Name(), path, data)
			if err != nil {
				return nil, err
			}
			if acc == nil {
				acc = loadPlaceholderAccount(e.Name(), path, accountType, data)
			}
			if acc != nil {
				acc.vault = vault
				applyCommonAccountFileState(acc, data)
				accs = append(accs, acc)
			}
		}
	}

	if antigravity != nil {
		antigravity.antigravityRuntime().models.replaceInventory(staged.antigravityRuntime().models.accounts, started)
	}
	return accs, nil
}

func applyCommonAccountFileState(account *Account, data []byte) {
	var root map[string]any
	if json.Unmarshal(data, &root) != nil {
		return
	}
	if disabled, ok := root["disabled"].(bool); ok {
		account.Disabled = disabled
	}
	if dead, ok := root["dead"].(bool); ok {
		account.Dead = dead
	}
	if raw, ok := root["added_at"].(string); ok {
		if addedAt, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			account.AddedAt = addedAt.UTC()
		}
	}
	if raw, ok := root["provider_model_snapshot"]; ok {
		encoded, err := json.Marshal(raw)
		if err == nil {
			var snapshot providerModelSnapshot
			if json.Unmarshal(encoded, &snapshot) == nil {
				account.Models = snapshot.Models
				account.ModelsFetchedAt = snapshot.FetchedAt
			}
		}
	}
	if account.AddedAt.IsZero() {
		if info, err := os.Stat(account.File); err == nil {
			// Legacy account files predate durable admission timestamps. Their
			// original file timestamp is the best locally available boundary and
			// gets persisted as added_at on the next account save.
			account.AddedAt = info.ModTime().UTC()
		}
	}
}

// saveAccount persists the account back to its auth.json file.
func saveAccount(rt *antigravityRuntime, a *Account) error {
	if a == nil {
		return fmt.Errorf("nil account")
	}
	if strings.TrimSpace(a.File) == "" {
		return fmt.Errorf("account %s has empty file path", a.ID)
	}

	switch a.Type {
	case AccountTypeGemini:
		return saveGeminiAccount(a)
	case AccountTypeAntigravity:
		return saveAntigravityAccount(rt, a)
	case AccountTypeClaude:
		return saveClaudeAccount(a)
	case AccountTypeKimi:
		return saveAPIKeyAccount(a)
	case AccountTypeMinimax:
		return saveAPIKeyAccount(a)
	case AccountTypeZAI:
		return saveZAIAccount(a)
	case AccountTypeXiaomi:
		return saveAPIKeyAccount(a)
	case AccountTypeAdverserial:
		return saveAPIKeyAccount(a)
	case AccountTypeOpencodeGo:
		return saveAPIKeyAccount(a)
	case AccountTypeQwen, AccountTypeAIStudio:
		return saveAPIKeyAccount(a)
	case AccountTypeGrok:
		return saveGrokAccount(a)
	case AccountTypeCodex:
		return saveCodexAccount(a)
	default:
		return fmt.Errorf("credential persistence is unsupported for account type %q", a.Type)
	}
}

func persistAccountAddedAt(root map[string]any, a *Account) {
	if len(a.Models) > 0 || providerRequiresModelDiscovery(a.Type) {
		root["provider_model_snapshot"] = providerModelSnapshot{FetchedAt: a.ModelsFetchedAt, Models: a.Models}
	}
	if a.AddedAt.IsZero() {
		a.AddedAt = time.Now().UTC()
	}
	root["added_at"] = a.AddedAt.UTC().Format(time.RFC3339Nano)
}

func saveCodexAccount(a *Account) error {
	// Preserve ALL fields in the original auth.json by modifying only token fields that
	// refresh updates. If we can't parse the existing file, fail closed to avoid
	// clobbering user-provided auth.json content.
	raw, err := a.vault.ReadAccountFile(a.File)
	if err != nil {
		return err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("parse %s: %w", a.File, err)
	}
	persistAccountAddedAt(root, a)

	tokensAny := root["tokens"]
	tokens, ok := tokensAny.(map[string]any)
	if !ok || tokens == nil {
		tokens = map[string]any{}
		root["tokens"] = tokens
	}

	// Only update the minimum set of fields we own.
	if a.AccessToken != "" {
		tokens["access_token"] = a.AccessToken
	}
	if a.RefreshToken != "" {
		tokens["refresh_token"] = a.RefreshToken
	}
	if a.IDToken != "" {
		tokens["id_token"] = a.IDToken
	}

	// Preserve tokens.account_id unless it is missing and we have a value.
	if _, exists := tokens["account_id"]; !exists && strings.TrimSpace(a.codex.AccountID) != "" {
		tokens["account_id"] = strings.TrimSpace(a.codex.AccountID)
	}

	if !a.LastRefresh.IsZero() {
		root["last_refresh"] = a.LastRefresh.UTC().Format(time.RFC3339Nano)
	}
	if len(a.AllowedSourceIPs) > 0 {
		root["allowed_source_ips"] = a.AllowedSourceIPs
		if len(a.AllowedSourceIPs) == 1 {
			root["allowed_ip"] = a.AllowedSourceIPs[0]
		} else {
			delete(root, "allowed_ip")
		}
	} else {
		delete(root, "allowed_source_ips")
		delete(root, "allowed_ip")
	}

	if a.codex.CyberAccess {
		root["cyber_access"] = true
	} else {
		delete(root, "cyber_access")
	}
	if a.PlanType != "" {
		root["plan_type"] = a.PlanType
	} else {
		delete(root, "plan_type")
	}

	if len(a.codex.Cookies) > 0 {
		root["cookies"] = a.codex.Cookies
	} else {
		delete(root, "cookies")
	}
	if a.codex.SubscriptionSource == "api" && !a.codex.SubscriptionActiveUntil.IsZero() {
		sub := CodexSubscriptionJSON{
			ActiveUntil:   a.codex.SubscriptionActiveUntil.UTC().Format(time.RFC3339),
			BillingPeriod: a.codex.SubscriptionBillingPeriod,
			WillRenew:     a.codex.SubscriptionWillRenew,
		}
		if !a.codex.SubscriptionActiveStart.IsZero() {
			sub.ActiveStart = a.codex.SubscriptionActiveStart.UTC().Format(time.RFC3339)
		}
		if !a.codex.SubscriptionCheckedAt.IsZero() {
			sub.CheckedAt = a.codex.SubscriptionCheckedAt.UTC().Format(time.RFC3339)
		}
		root["subscription"] = sub
	} else {
		delete(root, "subscription")
	}
	// Persist dead flag so accounts stay dead across restarts
	if a.Dead {
		root["dead"] = true
	} else {
		delete(root, "dead")
	}
	// Persist the needs-login marker so operators see the pending relogin
	// across restarts; auth_error documents why it was raised.
	if a.NeedsLogin {
		root["needs_login"] = true
		if msg := strings.TrimSpace(a.AuthError); msg != "" {
			root["auth_error"] = msg
		} else {
			delete(root, "auth_error")
		}
	} else {
		delete(root, "needs_login")
		delete(root, "auth_error")
	}
	if a.Disabled {
		root["disabled"] = true
	} else {
		delete(root, "disabled")
	}

	return a.vault.PersistJSON(a.File, root)
}

func saveGeminiAccount(a *Account) error {
	// Preserve existing fields in the file
	raw, err := a.vault.ReadAccountFile(a.File)
	if err != nil {
		return err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("parse %s: %w", a.File, err)
	}
	persistAccountAddedAt(root, a)

	// Update token fields
	if a.AccessToken != "" {
		root["access_token"] = a.AccessToken
	}
	if a.RefreshToken != "" {
		root["refresh_token"] = a.RefreshToken
	}
	if !a.ExpiresAt.IsZero() {
		root["expiry_date"] = a.ExpiresAt.UnixMilli()
	}
	if !a.LastRefresh.IsZero() {
		root["last_refresh"] = a.LastRefresh.UTC().Format(time.RFC3339Nano)
	}
	if a.Dead {
		root["dead"] = true
	} else {
		delete(root, "dead")
	}
	if a.Disabled {
		root["disabled"] = true
	} else {
		delete(root, "disabled")
	}

	return a.vault.PersistJSON(a.File, root)
}

// saveAPIKeyAccount saves an API-key-based account (kimi, minimax, etc.)
func saveAPIKeyAccount(a *Account) error {
	raw, err := a.vault.ReadAccountFile(a.File)
	if err != nil {
		return err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("parse %s: %w", a.File, err)
	}
	persistAccountAddedAt(root, a)
	if a.Type == AccountTypeQwen {
		root["token_plan"] = a.qwen.TokenPlan
		root["token_plan_credits"] = a.qwen.Credits
	}

	if a.AccessToken != "" {
		root["api_key"] = a.AccessToken
	}
	if a.PlanType != "" {
		root["plan_type"] = a.PlanType
	}
	if a.Label != "" {
		root["label"] = a.Label
	}
	if a.MonthlyCost > 0 {
		root["monthly_cost"] = a.MonthlyCost
	}
	if a.DailyTokenLimit > 0 {
		root["daily_token_limit"] = a.DailyTokenLimit
	}
	if a.Dead {
		root["dead"] = true
	} else {
		delete(root, "dead")
	}
	if a.Disabled {
		root["disabled"] = true
	} else {
		delete(root, "disabled")
	}
	return a.vault.PersistJSON(a.File, root)
}

func saveGrokAccount(a *Account) error {
	raw, err := a.vault.ReadAccountFile(a.File)
	if err != nil {
		return err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("parse %s: %w", a.File, err)
	}
	persistAccountAddedAt(root, a)

	if _, ok := root["access"]; ok {
		applyGrokTokenFields(root, a, "access", "refresh", "expires", "tokenEndpoint", true)
		return a.vault.PersistJSON(a.File, root)
	}

	if _, ok := root["access_token"]; ok {
		applyGrokTokenFields(root, a, "access_token", "refresh_token", "expires_at", "token_endpoint", false)
		return a.vault.PersistJSON(a.File, root)
	}

	for key, value := range root {
		entry, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if _, hasKey := entry["key"]; !hasKey {
			if _, hasRefresh := entry["refresh_token"]; !hasRefresh {
				continue
			}
		}
		applyGrokTokenFields(entry, a, "key", "refresh_token", "expires_at", "", false)
		root[key] = entry
		return a.vault.PersistJSON(a.File, root)
	}

	return fmt.Errorf("grok account %s has no recognized token entry", a.ID)
}

func applyGrokTokenFields(target map[string]any, a *Account, accessKey, refreshKey, expiresKey, endpointKey string, expiresAsMillis bool) {
	if a.AccessToken != "" {
		target[accessKey] = a.AccessToken
	}
	if a.RefreshToken != "" {
		target[refreshKey] = a.RefreshToken
	}
	if expiresKey != "" && !a.ExpiresAt.IsZero() {
		if expiresAsMillis {
			target[expiresKey] = a.ExpiresAt.UnixMilli()
		} else {
			target[expiresKey] = a.ExpiresAt.UTC().Format(time.RFC3339Nano)
		}
	}
	if endpointKey != "" {
		if endpoint := strings.TrimSpace(a.grok.TokenEndpoint); endpoint != "" {
			target[endpointKey] = endpoint
		}
	}
	if a.Dead {
		target["dead"] = true
	} else {
		delete(target, "dead")
	}
	if a.Disabled {
		target["disabled"] = true
	} else {
		delete(target, "disabled")
	}
}
