package main

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"codex-pool-proxy/internal/clientip"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/pooltoken"
	"codex-pool-proxy/internal/secrethash"
	"github.com/coder/websocket"
	"go.etcd.io/bbolt"
)

// Password sign-in is also limited per targeted account, so an attacker
// spread across many networks still gets only a few guesses per window.
// Passkey sign-in does not consult this lock and stays available.
const (
	accountLockMaxFailures = 10
	accountLockDuration    = 15 * time.Minute
)

type clientCredentialView struct {
	ID         string       `json:"id"`
	Label      string       `json:"label"`
	Status     string       `json:"status"`
	ExpiresAt  *time.Time   `json:"expires_at,omitempty"`
	CreatedAt  time.Time    `json:"created_at"`
	LastSeenAt *time.Time   `json:"last_seen_at,omitempty"`
	Policy     ClientPolicy `json:"policy,omitempty"`
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
}

// parsePoolCredentialRequest reads the pool credential a request carries and
// verifies it with the first secret that accepts it: the current
// POOL_JWT_SECRET, then a previous one during its rotation window.
func parsePoolCredentialRequest(r *http.Request, secrets ...string) (identity string, issuedAt time.Time, kind string, ok bool) {
	for _, secret := range secrets {
		if identity, issuedAt, kind, ok = parsePoolCredentialWithSecret(r, secret); ok {
			return identity, issuedAt, kind, true
		}
	}
	return "", time.Time{}, "", false
}

func parsePoolCredentialWithSecret(r *http.Request, secret string) (identity string, issuedAt time.Time, kind string, ok bool) {
	if secret == "" {
		return "", time.Time{}, "", false
	}
	authHeader := r.Header.Get("Authorization")
	claudeToken := strings.TrimPrefix(authHeader, "Bearer ")
	if claudeToken == "" {
		claudeToken = strings.TrimSpace(r.Header.Get("X-Api-Key"))
	}
	if identity, issuedAt, ok = pooltoken.ParseClaudeToken(secret, claudeToken); ok {
		return identity, issuedAt, "claude", true
	}
	geminiKey := r.Header.Get("x-goog-api-key")
	if geminiKey == "" {
		geminiKey = r.URL.Query().Get("key")
	}
	if geminiKey == "" {
		// An Antigravity CLI in gateway mode has no API key header and sends
		// its gateway key as a Bearer token.
		geminiKey = strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	}
	if identity, issuedAt, ok = pooltoken.ParseGeminiAPIKey(secret, geminiKey); ok {
		return identity, issuedAt, "gemini_api_key", true
	}
	if identity, issuedAt, ok = pooltoken.ParseBearer(secret, authHeader); ok {
		return identity, issuedAt, "jwt", true
	}
	if strings.HasPrefix(authHeader, "Bearer ") {
		if identity, issuedAt, ok = pooltoken.ParseGeminiOAuthToken(secret, strings.TrimPrefix(authHeader, "Bearer ")); ok {
			return identity, issuedAt, "gemini_oauth", true
		}
	}
	if poolToken := strings.TrimSpace(r.Header.Get("X-Pool-Token")); poolToken != "" {
		if identity, issuedAt, ok = pooltoken.ParseBearer(secret, "Bearer "+poolToken); ok {
			return identity, issuedAt, "jwt", true
		}
		if identity, issuedAt, ok = pooltoken.ParseClaudeToken(secret, poolToken); ok {
			return identity, issuedAt, "claude", true
		}
	}
	return "", time.Time{}, "", false
}

func (h *proxyHandler) authorizePoolCredentialRequest(r *http.Request) (identity, principalID, clientID, kind string, allowed bool) {
	identity, issuedAt, kind, parsed := parsePoolCredentialRequest(r, h.passportConfig.verifySecrets(time.Now())...)
	if !parsed {
		h.metrics.incPassport("authorization_outcomes", "unrecognized")
		return "", "", "", "", false
	}
	if h.passport == nil {
		h.metrics.incPassport("authorization_outcomes", "denied")
		return identity, "", "", kind, false
	}
	principalID, clientID, allowed = h.passport.authorizeIssuedCredential(identity, issuedAt)
	if allowed {
		h.metrics.incPassport("authorization_outcomes", "allowed")
		h.passport.markCredentialSeen(principalID, clientID, time.Now())
	} else {
		h.metrics.incPassport("authorization_outcomes", "denied")
	}
	return identity, principalID, clientID, kind, allowed
}

func (h *proxyHandler) requirePoolCredential(w http.ResponseWriter, r *http.Request) bool {
	if _, _, _, _, ok := h.authorizePoolCredentialRequest(r); ok {
		return true
	}
	http.Error(w, "unauthorized: valid pool credential required", http.StatusUnauthorized)
	return false
}

// Revalidate long-lived transports without refreshing last-seen on every
// frame. The connection remains bound to the identity from its handshake.
func (h *proxyHandler) revalidatePoolCredential(r *http.Request, expectedIdentity string) error {
	if r == nil || h.passport == nil {
		return websocket.CloseError{Code: websocket.StatusPolicyViolation, Reason: "pool credential is no longer authorized"}
	}
	identity, issuedAt, _, parsed := parsePoolCredentialRequest(r, h.passportConfig.verifySecrets(time.Now())...)
	if !parsed || identity != expectedIdentity {
		return websocket.CloseError{Code: websocket.StatusPolicyViolation, Reason: "pool credential is no longer authorized"}
	}
	if _, _, allowed := h.passport.authorizeIssuedCredential(identity, issuedAt); !allowed {
		return websocket.CloseError{Code: websocket.StatusPolicyViolation, Reason: "pool credential is no longer authorized"}
	}
	return nil
}

func (h *proxyHandler) handleAuthConfig(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	operatorExists := h.passport != nil && h.passport.hasOperator()
	httpwire.RespondJSON(w, map[string]any{
		"operator_exists": operatorExists,
	})
}

func (s *passportSignIn) handlePassportLogin(w http.ResponseWriter, r *http.Request) {
	pr := s.passwordLoginPrincipal(w, r)
	if pr == nil {
		return
	}
	token, csrf, err := s.passport.createSession(pr.ID)
	if err != nil {
		s.passwordLoginFailed(w, r)
		return
	}
	s.passwordLoginSucceeded(r)
	setSessionCookies(w, token, csrf)
	httpwire.RespondJSON(w, map[string]any{"principal": publicPrincipal(pr), "csrf": csrf})
}

// sessionRequestFromThisSite refuses a request that would set session cookies
// unless it is a same-site JSON call. A cross-site HTML form can post here (a
// text/plain body still parses as JSON) and silently sign the victim into the
// attacker's account, so anything the victim adds lands with the attacker.
// Such forms cannot send application/json without a CORS preflight, which the
// pool never grants, and browsers label them with Sec-Fetch-Site and Origin.
func sessionRequestFromThisSite(w http.ResponseWriter, r *http.Request) bool {
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/json" {
		httpwire.RespondJSONError(w, http.StatusUnsupportedMediaType, "sign-in requests must be JSON")
		return false
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		httpwire.RespondJSONError(w, http.StatusForbidden, "cross-site sign-in refused")
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host == "" || !strings.EqualFold(parsed.Host, r.Host) {
			httpwire.RespondJSONError(w, http.StatusForbidden, "cross-site sign-in refused")
			return false
		}
	}
	return true
}

func (s *passportSignIn) passwordLoginPrincipal(w http.ResponseWriter, r *http.Request) *Principal {
	noStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return nil
	}
	if !sessionRequestFromThisSite(w, r) {
		return nil
	}
	if s == nil || s.passport == nil {
		httpwire.RespondJSONError(w, 503, "accounts unavailable")
		return nil
	}
	ip := clientip.Get(r)
	if s.clients != nil && s.clients.IsBanned(ip) {
		s.metrics.incPassport("sign_in_outcomes", "banned")
		httpwire.RespondJSONError(w, http.StatusTooManyRequests, "too many failed attempts, try again later")
		return nil
	}
	if !s.allowPasswordAttempt(ip) {
		s.metrics.incPassport("sign_in_outcomes", "throttled")
		w.Header().Set("Retry-After", strconv.Itoa(int(passkeyIssueWindowDuration/time.Second)))
		httpwire.RespondJSONError(w, http.StatusTooManyRequests, "too many sign-in attempts, try again later")
		return nil
	}
	var q struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&q) != nil {
		httpwire.RespondJSONError(w, 400, "invalid json")
		return nil
	}
	account := s.passport.loginThrottleKey(q.Email)
	if s.accounts != nil && s.accounts.IsBanned(account) {
		s.metrics.incPassport("sign_in_outcomes", "account_locked")
		w.Header().Set("Retry-After", strconv.Itoa(int(accountLockDuration/time.Second)))
		httpwire.RespondJSONError(w, http.StatusTooManyRequests, "too many failed attempts for this account; try again later or sign in with a passkey")
		return nil
	}
	pr, err := s.passport.verifyLogin(q.Email, q.Password)
	if errors.Is(err, errPasswordVerificationBusy) {
		// Saturation says nothing about the password, so it must neither
		// read as a wrong password nor count toward the caller's ban.
		s.metrics.incPassport("sign_in_outcomes", "busy")
		w.Header().Set("Retry-After", "1")
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "sign-in is busy, try again shortly")
		return nil
	}
	if err != nil {
		if s.accounts != nil {
			s.accounts.RecordFailure(account)
		}
		s.passwordLoginFailed(w, r)
		return nil
	}
	if s.accounts != nil {
		s.accounts.RecordSuccess(account)
	}
	return pr
}

func (s *passportSignIn) passwordLoginFailed(w http.ResponseWriter, r *http.Request) {
	if s.clients != nil {
		s.clients.RecordFailure(clientip.Get(r))
	}
	s.metrics.incPassport("sign_in_outcomes", "failed")
	httpwire.RespondJSONError(w, 401, "email or password is incorrect")
}

func (s *passportSignIn) passwordLoginSucceeded(r *http.Request) {
	if s.clients != nil {
		s.clients.RecordSuccess(clientip.Get(r))
	}
	s.metrics.incPassport("sign_in_outcomes", "succeeded")
}
func publicPrincipal(p *Principal) map[string]any {
	avatarURL := ""
	if p.AvatarUpdatedAt != nil {
		avatarURL = "/api/avatars/" + p.ID + "?v=" + p.AvatarUpdatedAt.UTC().Format("20060102T150405.000000000")
	}
	return map[string]any{"id": p.ID, "kind": p.Kind, "status": p.Status, "display_name": p.DisplayName, "username": p.Username, "email": p.Email, "expires_at": p.ExpiresAt, "avatar_url": avatarURL, "max_reasoning_effort": p.MaxReasoningEffort, "can_contribute": p.mayContribute()}
}
func (h *proxyHandler) handlePassportLogout(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	_, session := h.passport.authenticate(r)
	if session == nil {
		httpwire.RespondJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !passportCSRF(r, session) {
		httpwire.RespondJSONError(w, http.StatusForbidden, "csrf validation failed")
		return
	}
	if cookie, err := r.Cookie("pool_session"); err == nil {
		digest := secrethash.Sum(cookie.Value)
		_ = h.passport.db.Update(func(tx *bbolt.Tx) error {
			return tx.Bucket([]byte(bucketPassportSessions)).Delete(digest[:])
		})
	}
	http.SetCookie(w, &http.Cookie{Name: "pool_session", Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	http.SetCookie(w, &http.Cookie{Name: "pool_csrf", Path: "/", Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	httpwire.RespondJSON(w, map[string]any{"success": true})
}

func (h *proxyHandler) handlePassportMe(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	pr, session, _ := h.authenticateMemberRequest(r)
	if pr == nil {
		httpwire.RespondJSONError(w, 401, "unauthorized")
		return
	}
	h.passport.renewSession(w, r, session)
	httpwire.RespondJSON(w, publicPrincipal(pr))
}

// passportCSRF reports whether r carries the CSRF token of session s, in both
// the pool_csrf cookie and the X-CSRF-Token header.
func passportCSRF(r *http.Request, s *passportSession) bool {
	c, e := r.Cookie("pool_csrf")
	if e != nil {
		return false
	}
	got := r.Header.Get("X-CSRF-Token")
	if got == "" || got != c.Value {
		return false
	}
	x := secrethash.Sum(got)
	return x == s.CSRFHash
}
func (h *proxyHandler) mintSetupURLs(r *http.Request, client *ClientCredential) (map[string]string, time.Time, error) {
	base, err := h.getEffectivePublicURL(r)
	if err != nil {
		return nil, time.Time{}, err
	}
	if err := h.passport.revokeClientConfigNonces(client.ID); err != nil {
		return nil, time.Time{}, err
	}
	paths := []string{"codex", "gemini", "antigravity", "claude", "pi", "grok", "cute-code"}
	urls := make(map[string]string, len(paths))
	var expires time.Time
	for _, provider := range paths {
		nonce, expiry, err := h.passport.mintConfigDownloadNonce(client)
		if err != nil {
			return nil, time.Time{}, err
		}
		urls[provider] = base + "/config/" + provider + "/" + nonce
		expires = expiry
	}
	return urls, expires, nil
}

func (h *proxyHandler) handlePassportClients(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	pr, s := h.passport.authenticate(r)
	if pr == nil {
		httpwire.RespondJSONError(w, 401, "unauthorized")
		return
	}
	switch r.Method {
	case http.MethodGet:
		out := make([]clientCredentialView, 0)
		for _, c := range h.passport.clientsOf(pr.ID) {
			view := clientCredentialView{ID: c.ID, Label: c.Label, Status: c.Status, ExpiresAt: c.ExpiresAt, CreatedAt: c.CreatedAt, Policy: c.Policy}
			if !c.LastSeenAt.IsZero() {
				lastSeen := c.LastSeenAt
				view.LastSeenAt = &lastSeen
			}
			out = append(out, view)
		}
		httpwire.RespondJSON(w, out)
	case http.MethodPost:
		if !passportCSRF(r, s) {
			httpwire.RespondJSONError(w, 403, "csrf validation failed")
			return
		}
		var q struct {
			Label     string     `json:"label"`
			ExpiresAt *time.Time `json:"expires_at"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&q) != nil {
			httpwire.RespondJSONError(w, 400, "invalid json")
			return
		}
		c, err := h.passport.createClient(pr.ID, q.Label, q.ExpiresAt)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		// Mirror the GET list view: the Setup page appends this response
		// directly to its client list and needs the live status/created_at.
		httpwire.RespondJSON(w, clientCredentialView{ID: c.ID, Label: c.Label, Status: c.Status, ExpiresAt: c.ExpiresAt, CreatedAt: c.CreatedAt})
	default:
		http.Error(w, "method not allowed", 405)
	}
}
func (h *proxyHandler) handlePassportUsage(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	pr, _ := h.passport.authenticate(r)
	if pr == nil {
		httpwire.RespondJSONError(w, 401, "unauthorized")
		return
	}
	if h.duckAnalytics == nil {
		httpwire.RespondJSONError(w, 503, "analytics unavailable")
		return
	}
	hours := 168
	if v, _ := strconv.Atoi(r.URL.Query().Get("hours")); v > 0 && v <= 24*366 {
		hours = v
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	rows, err := h.duckAnalytics.UserHourly(ctx, pr.ID, time.Now().Add(-time.Duration(hours)*time.Hour))
	if err != nil {
		httpwire.RespondJSONError(w, 500, "analytics query failed")
		return
	}
	httpwire.RespondJSON(w, map[string]any{"hourly": rows, "excludes_passthrough": true})
}
func (h *proxyHandler) handleOperatorBootstrap(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	if !sessionRequestFromThisSite(w, r) {
		return
	}
	if !h.checkAdminAuth(w, r) {
		return
	}
	if h.passport == nil {
		httpwire.RespondJSONError(w, 503, "accounts unavailable")
		return
	}
	var q struct {
		Username    string `json:"username"`
		Email       string `json:"email"`
		Password    string `json:"password"`
		DisplayName string `json:"display_name"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&q) != nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid operator bootstrap request")
		return
	}
	principal, err := h.passport.bootstrapOperator(q.Username, q.Email, q.DisplayName, q.Password)
	if err != nil {
		status := http.StatusBadRequest
		if err.Error() == "operator already exists" {
			status = http.StatusNotFound
		}
		httpwire.RespondJSONError(w, status, err.Error())
		return
	}
	// Sign the new operator in, same as login: without a session the setup
	// screen would render the principal and then 401 on every later request.
	token, csrf, err := h.passport.createSession(principal.ID)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "session unavailable")
		return
	}
	setSessionCookies(w, token, csrf)
	httpwire.RespondJSON(w, map[string]any{"principal": publicPrincipal(principal), "csrf": csrf})
}
