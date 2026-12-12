package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/logredact"
)

// Codex OAuth constants (from codex-rs/login/src/server.rs)

const (
	CodexOAuthClientID     = "app_EMoamEEZ73f0CkXaXp7hrann"
	CodexOAuthRedirectURI  = "http://localhost:1455/auth/callback"
	CodexOAuthTokenURL     = "https://auth.openai.com/oauth/token"
	CodexOAuthAuthorizeURL = "https://auth.openai.com/oauth/authorize"
)

// CodexOAuthSession stores pending OAuth state
type CodexOAuthSession struct {
	ActorID   string
	AccountID string
	Verifier  string
	Challenge string
	State     string
	// ReloginAccountID, when set, binds this session to an existing pool
	// account: the exchange replaces that account's credentials instead of
	// creating a new account file.
	ReloginAccountID string
	CreatedAt        time.Time
}

// In-memory store for pending Codex OAuth sessions
// CodexTokenResponse is the response from the token endpoint
type CodexTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

// serveCodexAdmin routes Codex admin requests
func (h *proxyHandler) serveCodexAdmin(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/admin/codex")
	if path == "" {
		path = "/"
	}

	switch {
	case path == "/" && r.Method == http.MethodGet:
		h.handleCodexList(w, r)

	case path == "/add" && r.Method == http.MethodPost:
		h.handleCodexAdd(w, r)

	case path == "/relogin" && r.Method == http.MethodPost:
		h.handleCodexRelogin(w, r)

	case path == "/exchange" && r.Method == http.MethodPost:
		h.handleCodexExchange(w, r)

	default:
		http.NotFound(w, r)
	}
}

// GET /admin/codex - list all Codex accounts
func (h *proxyHandler) handleCodexList(w http.ResponseWriter, r *http.Request) {
	accounts := h.requestVisiblePool(r).allAccounts()

	type accountInfo struct {
		ID                 string    `json:"id"`
		PlanType           string    `json:"plan_type"`
		Dead               bool      `json:"dead"`
		Disabled           bool      `json:"disabled"`
		CyberAccess        bool      `json:"cyber_access,omitempty"`
		BillingActiveUntil string    `json:"billing_active_until,omitempty"`
		BillingPeriod      string    `json:"billing_period,omitempty"`
		BillingWillRenew   *bool     `json:"billing_will_renew,omitempty"`
		BillingUnsupported bool      `json:"billing_unsupported,omitempty"`
		ExpiresAt          time.Time `json:"expires_at,omitempty"`
		LastRefresh        time.Time `json:"last_refresh,omitempty"`
	}

	var result []accountInfo
	for _, acc := range accounts {
		if acc.Type == AccountTypeCodex {
			billingUntil := ""
			if !acc.codex.SubscriptionActiveUntil.IsZero() {
				billingUntil = acc.codex.SubscriptionActiveUntil.UTC().Format(time.RFC3339)
			}
			result = append(result, accountInfo{
				ID:                 acc.ID,
				PlanType:           acc.PlanType,
				Dead:               acc.Dead,
				Disabled:           acc.Disabled,
				CyberAccess:        acc.codex.CyberAccess,
				BillingActiveUntil: billingUntil,
				BillingPeriod:      acc.codex.SubscriptionBillingPeriod,
				BillingWillRenew:   acc.codex.SubscriptionWillRenew,
				BillingUnsupported: acc.codex.SubscriptionUnsupported,
				ExpiresAt:          acc.ExpiresAt,
				LastRefresh:        acc.LastRefresh,
			})
		}
	}

	httpwire.RespondJSON(w, map[string]any{
		"accounts": result,
		"count":    len(result),
	})
}

// startCodexOAuthSession builds the PKCE pair, the authorize URL and stores
// the pending session. actor binds the session to the contributing principal
// (empty disables the binding); reloginAccountID binds it to an existing
// account (see handleCodexRelogin).
func (h *proxyHandler) startCodexOAuthSession(actor, reloginAccountID string) (oauthURL, verifier, state string) {
	// Generate PKCE verifier and challenge
	verifierBytes := make([]byte, 32)
	if _, err := rand.Read(verifierBytes); err != nil {
		return "", "", ""
	}
	verifier = base64.RawURLEncoding.EncodeToString(verifierBytes)

	challengeHash := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeHash[:])

	// Generate state
	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		return "", "", ""
	}
	state = base64.RawURLEncoding.EncodeToString(stateBytes)

	// Build OAuth URL
	u, _ := url.Parse(CodexOAuthAuthorizeURL)
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", CodexOAuthClientID)
	q.Set("redirect_uri", CodexOAuthRedirectURI)
	q.Set("scope", "openid profile email offline_access")
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	q.Set("state", state)
	q.Set("originator", defaultCodexFingerprintState().Originator)
	u.RawQuery = q.Encode()

	// Store session
	session := &CodexOAuthSession{
		ActorID:          actor,
		ReloginAccountID: reloginAccountID,
		Verifier:         verifier,
		Challenge:        challenge,
		State:            state,
		CreatedAt:        time.Now(),
	}

	h.logins.codex.put(verifier, session)

	// Clean up old sessions
	go h.cleanupOldCodexSessions()

	return u.String(), verifier, state
}

// POST /admin/codex/add - start OAuth flow
func (h *proxyHandler) handleCodexAdd(w http.ResponseWriter, r *http.Request) {
	if !h.checkContributionAttempt(w, r) {
		return
	}
	oauthURL, verifier, state := h.startCodexOAuthSession(providerContributionActor(r), "")
	if oauthURL == "" {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "failed to generate OAuth session")
		return
	}

	httpwire.RespondJSON(w, map[string]any{
		"oauth_url": oauthURL,
		"verifier":  verifier,
		"state":     state,
	})
}

// POST /admin/codex/relogin - start an OAuth flow bound to an existing pool
// account. The exchange replaces that account's stale credentials (e.g. after
// "refresh_token_invalidated") instead of creating a new account.
func (h *proxyHandler) handleCodexRelogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"account_id"`
	}
	if err := decodeJSONBody(w, r, credentialJSONBodyLimit, &req); err != nil {
		httpwire.RespondJSONError(w, jsonBodyStatus(err), "invalid json: "+err.Error())
		return
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "account_id is required")
		return
	}

	var target *Account
	for _, acc := range h.pool.allAccounts() {
		if acc.ID == accountID {
			target = acc
			break
		}
	}
	if target == nil {
		var codexIDs []string
		for _, acc := range h.pool.allAccounts() {
			if acc.Type == AccountTypeCodex {
				codexIDs = append(codexIDs, acc.ID)
			}
		}
		log.Printf("codex relogin: account %q not found; codex accounts: %v", accountID, codexIDs)
		httpwire.RespondJSONError(w, http.StatusNotFound, "codex account not found: "+accountID)
		return
	}
	authority := h.passport
	if authority == nil {
		authority = h.pool.accountAuthority
	}
	if authority != nil {
		if err := authority.authorizeAccount(providerContributionActor(r), target, "manage"); err != nil {
			httpwire.RespondJSONError(w, 403, "account management denied")
			return
		}
	}
	if target.Type != AccountTypeCodex {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "account "+accountID+" is a "+string(target.Type)+" account, not codex")
		return
	}

	oauthURL, verifier, state := h.startCodexOAuthSession(providerContributionActor(r), accountID)
	if oauthURL == "" {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "failed to generate OAuth session")
		return
	}

	log.Printf("codex relogin started for account %s (file %s)", accountID, target.File)
	httpwire.RespondJSON(w, map[string]any{
		"oauth_url":  oauthURL,
		"verifier":   verifier,
		"state":      state,
		"account_id": accountID,
	})
}

// POST /admin/codex/exchange - exchange OAuth code for tokens
func (h *proxyHandler) handleCodexExchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code     string `json:"code"`
		Verifier string `json:"verifier"`
	}

	if r.Header.Get("Content-Type") == "application/json" {
		if err := decodeJSONBody(w, r, credentialJSONBodyLimit, &req); err != nil {
			httpwire.RespondJSONError(w, jsonBodyStatus(err), "invalid json: "+err.Error())
			return
		}
	} else {
		req.Code = r.FormValue("code")
		req.Verifier = r.FormValue("verifier")
	}

	code := strings.TrimSpace(req.Code)
	verifier := strings.TrimSpace(req.Verifier)

	if code == "" || verifier == "" {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "code and verifier are required")
		return
	}

	// Look up session
	session, ok := h.logins.codex.claim(verifier, providerContributionActor(r))

	if !ok || time.Since(session.CreatedAt) > oauthSessionTTL {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid or expired session")
		return
	}
	if session.ActorID != providerContributionActor(r) {
		httpwire.RespondJSONError(w, http.StatusForbidden, "OAuth session belongs to another principal")
		return
	}

	// Exchange code for tokens on a dedicated isolated transport so sign-in
	// never shares a TLS connection with any existing pooled account.
	loginTransport, closeLoginTransport := h.codexLoginTransport()
	defer closeLoginTransport()
	tokens, err := codexExchangeCodeWithClient(code, verifier, &http.Client{Transport: loginTransport, Timeout: 30 * time.Second})
	if err != nil {
		log.Printf("Codex token exchange failed: %v", err)
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "token exchange failed: "+err.Error())
		return
	}

	// Relogin flow: replace the bound account's credentials in place.
	if session.ReloginAccountID != "" {
		if err := h.replaceCodexAccountCredentials(session.ReloginAccountID, tokens); err != nil {
			httpwire.RespondJSONError(w, http.StatusForbidden, "relogin failed: "+err.Error())
			return
		}
		h.logins.codex.remove(verifier)
		h.reloadAccounts()
		h.auditProviderContribution(r, "codex-relogin", session.ReloginAccountID)
		httpwire.RespondJSON(w, map[string]any{
			"success":    true,
			"account_id": session.ReloginAccountID,
			"replaced":   true,
		})
		return
	}

	accountID, err := h.saveCodexContribution(r, tokens)
	if err != nil {
		respondPolicyError(w, err)
		return
	}

	// Remove session
	h.logins.codex.remove(verifier)

	httpwire.RespondJSON(w, map[string]any{
		"success":    true,
		"account_id": accountID,
	})
}

// saveCodexContribution registers a Codex login as one workspace member.
func (h *proxyHandler) saveCodexContribution(r *http.Request, tokens *CodexTokenResponse) (string, error) {
	claims := parseCodexClaims(tokens.IDToken)
	return h.contributions().saveIdentity(r, AccountTypeCodex, h.codexContributionIdentity(claims), map[string]any{"tokens": map[string]any{"id_token": tokens.IDToken, "access_token": tokens.AccessToken, "refresh_token": tokens.RefreshToken, "account_id": claims.ChatGPTAccountID}, "added_at": time.Now().UTC().Format(time.RFC3339Nano)})
}

// codexContributionIdentity scopes a Codex login to its user within the
// workspace. Accounts registered before that carry only the shared workspace
// ID; one of them is a different member's account, not a duplicate, when its
// own token names another user.
func (h *proxyHandler) codexContributionIdentity(claims codexJWTClaims) contributionIdentity {
	ident := contributionIdentity{Value: claims.contributionIdentity(), Legacy: claims.ChatGPTAccountID}
	user := claims.userKey()
	if user == "" || claims.ChatGPTAccountID == "" || h.pool == nil {
		return ident
	}
	for _, acc := range h.pool.allAccounts() {
		if acc.Type != AccountTypeCodex {
			continue
		}
		acc.mu.Lock()
		existing := parseCodexClaims(acc.IDToken)
		acc.mu.Unlock()
		if existing.ChatGPTAccountID != claims.ChatGPTAccountID {
			continue
		}
		if other := existing.userKey(); other != "" && other != user {
			if ident.Distinct == nil {
				ident.Distinct = make(map[string]bool)
			}
			ident.Distinct[acc.ID] = true
		}
	}
	return ident
}

// replaceCodexAccountCredentials overwrites an existing codex account's auth
// file with fresh tokens, preserving unrelated state (added_at, cookies,
// model snapshot, disabled flag) and clearing any retirement markers. The
// upstream identity is verified so credentials cannot be swapped into the
// wrong account.
func (h *proxyHandler) replaceCodexAccountCredentials(accountID string, tokens *CodexTokenResponse) error {
	var target *Account
	for _, acc := range h.pool.allAccounts() {
		if acc.Type == AccountTypeCodex && acc.ID == accountID {
			target = acc
			break
		}
	}
	if target == nil {
		return fmt.Errorf("codex account %q not found", accountID)
	}

	newClaims := parseCodexClaims(tokens.IDToken)
	target.mu.Lock()
	existingIdentity := target.codex.AccountID
	if existingIdentity == "" {
		existingIdentity = target.codex.IDTokenChatGPTAccountID
	}
	existingUser := parseCodexClaims(target.IDToken).userKey()
	authFile := target.File
	target.mu.Unlock()
	if newClaims.ChatGPTAccountID != "" && existingIdentity != "" && newClaims.ChatGPTAccountID != existingIdentity {
		return fmt.Errorf("signed-in account (%s) does not match pool account %s", newClaims.ChatGPTAccountID, accountID)
	}
	// Workspace members share the account ID, so it alone cannot tell a
	// teammate's login from the account's own user.
	if newUser := newClaims.userKey(); newUser != "" && existingUser != "" && newUser != existingUser {
		return fmt.Errorf("signed-in user does not match pool account %s", accountID)
	}

	raw, err := target.vault.ReadAccountFile(authFile)
	if err != nil {
		return fmt.Errorf("read %s: %w", authFile, err)
	}
	var existing map[string]any
	if err := json.Unmarshal(raw, &existing); err != nil {
		return fmt.Errorf("parse %s: %w", authFile, err)
	}
	if existing == nil {
		return fmt.Errorf("parse %s: expected a JSON object", authFile)
	}
	existing["tokens"] = map[string]any{
		"id_token":      tokens.IDToken,
		"access_token":  tokens.AccessToken,
		"refresh_token": tokens.RefreshToken,
	}
	// A revoked session is switched off by the pool, not the operator, so the
	// relogin that recovers it also switches it back on. An operator
	// switch-off carries no retirement marker and survives the relogin.
	retiredByPool := existing["dead"] == true && existing["needs_login"] == true
	if retiredByPool {
		delete(existing, "disabled")
	}
	delete(existing, "dead")
	delete(existing, "last_refresh")
	delete(existing, "needs_login")
	delete(existing, "auth_error")
	delete(existing, placeholderAccountMarker)

	data, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal json: %w", err)
	}
	if err := target.vault.WriteAccountFile(authFile, data); err != nil {
		return err
	}

	target.mu.Lock()
	target.NeedsLogin = false
	target.AuthError = ""
	target.placeholder = false
	target.Dead = false
	if retiredByPool {
		target.Disabled = false
	}
	// The penalty punished the rejected credentials, not the fresh ones.
	target.Penalty = 0
	target.mu.Unlock()

	log.Printf("codex relogin: replaced credentials for account %s (%s)", accountID, authFile)
	return nil
}

// codexExchangeCodeWithClient is the testable seam of the OAuth token
// exchange: it owns the request shape and, critically, the redaction and size
// limit applied to the upstream error body, which is otherwise both logged and
// returned to the admin browser.
func codexExchangeCodeWithClient(code, verifier string, client *http.Client) (*CodexTokenResponse, error) {
	data := url.Values{}
	data.Set("grant_type", "authorization_code")
	data.Set("client_id", CodexOAuthClientID)
	data.Set("code", code)
	data.Set("redirect_uri", CodexOAuthRedirectURI)
	data.Set("code_verifier", verifier)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, CodexOAuthTokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	fp := defaultCodexFingerprintState()
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", httpwire.CodexAcceptEncoding)
	req.Header.Set("originator", fp.Originator)
	req.Header.Set("User-Agent", codexCLIUserAgent(fp))

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if err := httpwire.DecodeResponseBody(resp); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token exchange failed: %s: %s", resp.Status, logredact.SafeText(body))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read token response: %w", err)
	}

	var tokens CodexTokenResponse
	if err := json.Unmarshal(body, &tokens); err != nil {
		return nil, fmt.Errorf("failed to parse token response: %w", err)
	}

	if tokens.AccessToken == "" {
		return nil, fmt.Errorf("empty access token in response")
	}

	return &tokens, nil
}

func (h *proxyHandler) cleanupOldCodexSessions() {
	h.logins.codex.sweep(time.Now())
}
