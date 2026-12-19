package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"codex-pool-proxy/internal/antigravityversion"
	"codex-pool-proxy/internal/logredact"
	"codex-pool-proxy/internal/tokenrefresh"
)

const antigravityOAuthTokenURL = "https://oauth2.googleapis.com/token"

var (
	antigravityPublicClientIDXOR     = []byte{0x6b, 0x6a, 0x6d, 0x6b, 0x6a, 0x6a, 0x6c, 0x6a, 0x6c, 0x6a, 0x6f, 0x63, 0x6b, 0x77, 0x2e, 0x37, 0x32, 0x29, 0x29, 0x33, 0x34, 0x68, 0x32, 0x68, 0x6b, 0x36, 0x39, 0x28, 0x3f, 0x68, 0x69, 0x6f, 0x2c, 0x2e, 0x35, 0x36, 0x35, 0x30, 0x32, 0x6e, 0x3d, 0x6e, 0x6a, 0x69, 0x3f, 0x2a, 0x74, 0x3b, 0x2a, 0x2a, 0x29, 0x74, 0x3d, 0x35, 0x35, 0x3d, 0x36, 0x3f, 0x2f, 0x29, 0x3f, 0x28, 0x39, 0x35, 0x34, 0x2e, 0x3f, 0x34, 0x2e, 0x74, 0x39, 0x35, 0x37}
	antigravityPublicClientSecretXOR = []byte{0x1d, 0x15, 0x19, 0x09, 0x0a, 0x02, 0x77, 0x11, 0x6f, 0x62, 0x1c, 0x0d, 0x08, 0x6e, 0x62, 0x6c, 0x16, 0x3e, 0x16, 0x10, 0x6b, 0x37, 0x16, 0x18, 0x62, 0x29, 0x02, 0x19, 0x6e, 0x20, 0x6c, 0x2b, 0x1e, 0x1b, 0x3c}
)

// AntigravityProvider handles subscription accounts used by Google's
// Antigravity CLI. It is intentionally separate from Gemini API-key accounts.
type googleAccountState struct {
	ProjectID       string
	ModelRateLimits map[string]time.Time
}

type AntigravityProvider struct {
	dailyBase   *url.URL
	prodBase    *url.URL
	runtimeOnce sync.Once
	runtime     *antigravityRuntime
}

func NewAntigravityProvider(dailyBase, prodBase *url.URL) *AntigravityProvider {
	return &AntigravityProvider{dailyBase: dailyBase, prodBase: prodBase}
}

func (p *AntigravityProvider) antigravityRuntime() *antigravityRuntime {
	p.runtimeOnce.Do(func() {
		if p.runtime == nil {
			p.runtime = newAntigravityRuntime()
		}
	})
	return p.runtime
}

func (*AntigravityProvider) WireFormat() WireFormat { return WireGemini }

func (p *AntigravityProvider) Type() AccountType { return AccountTypeAntigravity }

func (p *AntigravityProvider) LoadAccount(name, path string, data []byte) (*Account, error) {
	var auth AntigravityAuthJSON
	if err := json.Unmarshal(data, &auth); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if auth.AccessToken == "" || auth.ProjectID == "" {
		return nil, nil
	}
	if auth.Type != "" && auth.Type != string(AccountTypeAntigravity) {
		return nil, nil
	}
	acc := &Account{
		Type:              AccountTypeAntigravity,
		ID:                strings.TrimSuffix(name, filepath.Ext(name)),
		File:              path,
		AccessToken:       auth.AccessToken,
		RefreshToken:      auth.RefreshToken,
		PlanType:          auth.PlanType,
		PlanName:          auth.PlanName,
		PlanSharing:       auth.PlanSharing,
		Email:             auth.Email,
		google:            googleAccountState{ProjectID: auth.ProjectID, ModelRateLimits: make(map[string]time.Time)},
		Disabled:          auth.Disabled,
		Dead:              auth.Dead,
		NeedsLogin:        auth.NeedsLogin,
		AuthError:         auth.AuthError,
		NeedsVerification: auth.NeedsVerification,
		VerificationURL:   auth.VerificationURL,
		HealthError:       auth.HealthError,
	}
	if acc.PlanType == "" {
		acc.PlanType = "antigravity"
	}
	if auth.ExpiryDate > 0 {
		acc.ExpiresAt = time.UnixMilli(auth.ExpiryDate)
	} else if auth.ExpiresAt != "" {
		acc.ExpiresAt, _ = time.Parse(time.RFC3339Nano, auth.ExpiresAt)
	}
	if auth.LastRefresh != "" {
		acc.LastRefresh, _ = time.Parse(time.RFC3339Nano, auth.LastRefresh)
	}
	for model, raw := range auth.ModelCooldowns {
		if until, err := time.Parse(time.RFC3339Nano, raw); err == nil && until.After(time.Now()) {
			acc.google.ModelRateLimits[model] = until
		}
	}
	if auth.ModelSnapshot != nil {
		p.antigravityRuntime().models.ReplaceAccount(acc.ID, *auth.ModelSnapshot)
		acc.Usage = extractAntigravityAccountUsage(*auth.ModelSnapshot)
	}
	return acc, nil
}

func (p *AntigravityProvider) SetAuthHeaders(req *http.Request, acc *Account) {
	req.Header.Set("Authorization", "Bearer "+acc.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", antigravityUserAgent(p.antigravityRuntime()))
	// Leave Accept-Encoding and Connection unset so Go's Transport advertises
	// Accept-Encoding: gzip, transparently decompresses responses, and keeps
	// connections alive like the official CLI.
	req.Header.Del("Accept-Encoding")
	req.Header.Del("Connection")
}

func antigravityOAuthClientID() string {
	if value := strings.TrimSpace(os.Getenv("ANTIGRAVITY_OAUTH_CLIENT_ID")); value != "" {
		return value
	}
	return decodeAntigravityPublicOAuthValue(antigravityPublicClientIDXOR)
}

func antigravityOAuthClientSecret() string {
	if value := strings.TrimSpace(os.Getenv("ANTIGRAVITY_OAUTH_CLIENT_SECRET")); value != "" {
		return value
	}
	return decodeAntigravityPublicOAuthValue(antigravityPublicClientSecretXOR)
}

func decodeAntigravityPublicOAuthValue(encoded []byte) string {
	decoded := make([]byte, len(encoded))
	for i, value := range encoded {
		decoded[i] = value ^ 0x5a
	}
	return string(decoded)
}

func antigravityUserAgent(rt *antigravityRuntime) string {
	version, cl := antigravityClientIdentity(rt)
	if cl != "" {
		return fmt.Sprintf("antigravity/cli/%s (aidev_client; os_type=linux; arch=amd64; cl=%s; auth_method=consumer; datacollection_opt_in=false; telemetry_force_disabled=true)", version, cl)
	}
	return fmt.Sprintf("antigravity/cli/%s (aidev_client; os_type=linux; arch=amd64; auth_method=consumer; datacollection_opt_in=false; telemetry_force_disabled=true)", version)
}

func antigravityUserInfoUserAgent(rt *antigravityRuntime) string {
	version, cl := antigravityClientIdentity(rt)
	if cl != "" {
		return fmt.Sprintf("antigravity/cli/%s (aidev_client; os_type=linux; arch=amd64; cl=%s; auth_method=consumer; datacollection_opt_in=false)", version, cl)
	}
	return fmt.Sprintf("antigravity/cli/%s (aidev_client; os_type=linux; arch=amd64; auth_method=consumer; datacollection_opt_in=false)", version)
}

// antigravityClientIdentity returns a consistent (version, cl) pair. The CLI
// auto-updater manifest publishes version numbers without the matching internal
// CL number, so by default requests stay pinned to the verified FallbackClient*
// pair rather than drifting to an unpaired version. Operators can still update
// both via ANTIGRAVITY_CLIENT_VERSION and ANTIGRAVITY_CLIENT_CL.
func antigravityClientIdentity(_ *antigravityRuntime) (string, string) {
	version := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CLIENT_VERSION"))
	cl := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CLIENT_CL"))
	if version == "" {
		version = antigravityversion.FallbackClientVersion
	}
	if cl == "" && version == antigravityversion.FallbackClientVersion {
		cl = antigravityversion.FallbackClientCL
	}
	return version, cl
}

// AntigravityClientStatus compares the client identity the pool advertises
// with the latest CLI release the updater manifest published.
type AntigravityClientStatus struct {
	PinnedVersion   string     `json:"pinned_version"`
	PinnedCL        string     `json:"pinned_cl,omitempty"`
	LatestVersion   string     `json:"latest_version,omitempty"`
	UpdateAvailable bool       `json:"update_available"`
	CheckedAt       *time.Time `json:"checked_at,omitempty"`
}

func antigravityClientStatus(rt *antigravityRuntime, now time.Time) AntigravityClientStatus {
	version, cl := antigravityClientIdentity(rt)
	status := AntigravityClientStatus{PinnedVersion: version, PinnedCL: cl}
	if rt == nil || rt.versions == nil {
		return status
	}
	latest, checkedAt, ok := rt.versions.Latest(now)
	if !ok {
		return status
	}
	status.LatestVersion = latest
	status.CheckedAt = &checkedAt
	if order, valid := antigravityversion.Compare(latest, version); valid && order > 0 {
		status.UpdateAvailable = true
	}
	return status
}

// antigravityVersionLogger logs each newer CLI release once, so operators who
// only read logs also learn that the pinned identity needs a move.
func antigravityVersionLogger(rt *antigravityRuntime) func(string) {
	var mu sync.Mutex
	var logged string
	return func(latest string) {
		status := antigravityClientStatus(rt, time.Now())
		if !status.UpdateAvailable {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if logged == latest {
			return
		}
		logged = latest
		log.Printf("antigravity: CLI %s is available; requests still advertise %s (cl=%s). Move the pinned pair: docs/antigravity-client-parity.md", latest, status.PinnedVersion, status.PinnedCL)
	}
}

func antigravityClientVersion(rt *antigravityRuntime) string {
	version, _ := antigravityClientIdentity(rt)
	return version
}

func (p *AntigravityProvider) RefreshToken(ctx context.Context, acc *Account, transport http.RoundTripper) error {
	acc.mu.Lock()
	refreshToken := acc.RefreshToken
	acc.mu.Unlock()
	if refreshToken == "" {
		return errors.New("antigravity account has no refresh token")
	}
	clientID := antigravityOAuthClientID()
	if clientID == "" {
		return errors.New("antigravity OAuth client ID is not configured")
	}
	form := url.Values{
		"client_id":     {clientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	if secret := antigravityOAuthClientSecret(); secret != "" {
		form.Set("client_secret", secret)
	}
	req, err := tokenrefresh.NewRequest(ctx, antigravityOAuthTokenURL, "application/x-www-form-urlencoded", "Go-http-client/2.0", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	if rt := p.antigravityRuntime(); rt != nil {
		transport = rt.transportForAccount(acc.ID, transport)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("antigravity token refresh failed: %s: %s", resp.Status, logredact.SafeText(body))
	}
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &token); err != nil {
		return err
	}
	if token.AccessToken == "" {
		return errors.New("antigravity token refresh returned an empty access token")
	}
	acc.mu.Lock()
	acc.AccessToken = token.AccessToken
	if token.RefreshToken != "" {
		acc.RefreshToken = token.RefreshToken
	}
	acc.ExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	acc.LastRefresh = time.Now().UTC()
	acc.Dead = false
	acc.mu.Unlock()
	return saveAccount(p.antigravityRuntime(), acc)
}

func (p *AntigravityProvider) ParseUsage(obj map[string]any) *RequestUsage {
	if response, ok := obj["response"].(map[string]any); ok {
		obj = response
	}
	usage, ok := obj["usageMetadata"].(map[string]any)
	if !ok {
		return nil
	}
	result := &RequestUsage{
		Timestamp:         time.Now(),
		InputTokens:       readInt64(usage, "promptTokenCount"),
		CachedInputTokens: readInt64(usage, "cachedContentTokenCount"),
		OutputTokens:      readInt64(usage, "candidatesTokenCount"),
		ReasoningTokens:   readInt64(usage, "thoughtsTokenCount"),
	}
	result.BillableTokens = clampNonNegative(result.InputTokens - result.CachedInputTokens + result.OutputTokens)
	if result.InputTokens == 0 && result.OutputTokens == 0 && result.ReasoningTokens == 0 {
		return nil
	}
	return result
}

func (p *AntigravityProvider) UpstreamURL(_ string) *url.URL { return p.dailyBase }
func (p *AntigravityProvider) DailyURL() *url.URL            { return p.dailyBase }
func (p *AntigravityProvider) ProductionURL() *url.URL       { return p.prodBase }
func (p *AntigravityProvider) MatchesPath(_ string) bool     { return false }
func (p *AntigravityProvider) NormalizePath(path string) string {
	return path
}
func (p *AntigravityProvider) DetectsSSE(path, contentType string) bool {
	return strings.Contains(path, "streamGenerateContent") || strings.Contains(strings.ToLower(contentType), "text/event-stream")
}

func saveAntigravityAccount(rt *antigravityRuntime, acc *Account) error {
	lockValue, _ := rt.saveLocks.LoadOrStore(acc.File, &sync.Mutex{})
	fileLock := lockValue.(*sync.Mutex)
	fileLock.Lock()
	defer fileLock.Unlock()
	raw, err := acc.vault.ReadAccountFile(acc.File)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	root := make(map[string]any)
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &root); err != nil {
			return fmt.Errorf("parse existing antigravity account: %w", err)
		}
	}
	acc.mu.Lock()
	root["type"] = string(AccountTypeAntigravity)
	root["access_token"] = acc.AccessToken
	root["refresh_token"] = acc.RefreshToken
	root["token_type"] = "Bearer"
	root["expiry_date"] = acc.ExpiresAt.UnixMilli()
	root["expired"] = acc.ExpiresAt.UTC().Format(time.RFC3339Nano)
	root["last_refresh"] = acc.LastRefresh.UTC().Format(time.RFC3339Nano)
	root["email"] = acc.Email
	root["project_id"] = acc.google.ProjectID
	root["plan_type"] = acc.PlanType
	for key, value := range map[string]string{"plan_name": acc.PlanName, "plan_sharing": acc.PlanSharing} {
		if value != "" {
			root[key] = value
		} else {
			delete(root, key)
		}
	}
	root["disabled"] = acc.Disabled
	root["dead"] = acc.Dead
	root["needs_verification"] = acc.NeedsVerification
	root["verification_url"] = acc.VerificationURL
	root["health_error"] = acc.HealthError
	cooldowns := make(map[string]string, len(acc.google.ModelRateLimits))
	for model, until := range acc.google.ModelRateLimits {
		if until.After(time.Now()) {
			cooldowns[model] = until.UTC().Format(time.RFC3339Nano)
		}
	}
	root["model_rate_limits"] = cooldowns
	persistAccountAddedAt(root, acc)
	if strings.TrimSpace(acc.AccessToken) != "" {
		delete(root, placeholderAccountMarker)
	}
	if acc.NeedsLogin {
		root["needs_login"] = true
		if msg := strings.TrimSpace(acc.AuthError); msg != "" {
			root["auth_error"] = msg
		} else {
			delete(root, "auth_error")
		}
	} else {
		delete(root, "needs_login")
		delete(root, "auth_error")
	}
	acc.mu.Unlock()
	if snapshot, ok := rt.models.AccountSnapshot(acc.ID); ok {
		root["model_snapshot"] = snapshot
	}
	if err := os.MkdirAll(filepath.Dir(acc.File), 0o700); err != nil {
		return err
	}
	return acc.vault.PersistJSON(acc.File, root)
}
