package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/httpwire"
)

const (
	zaiOAuthOrigin = "https://zcode.z.ai"
	zaiAPIOrigin   = "https://api.z.ai"
	zaiKeyName     = "codex-pool"
)

type zaiLoginSession struct {
	actor            string
	pollToken        string
	flowID           string
	reloginAccountID string
	expiresAt        time.Time
	status           string
	accountID        string
	email            string
	err              string
}

type zaiLoginSessions struct {
	sync.Mutex
	byID map[string]*zaiLoginSession
}

// start stores a new login for actor. It drops the actor's finished logins
// and anyone's logins expired for over a minute, and refuses (false) while
// the actor still has a login being exchanged.
func (s *zaiLoginSessions) start(sessionID, actor string, session *zaiLoginSession) bool {
	s.Lock()
	defer s.Unlock()
	if s.byID == nil {
		s.byID = make(map[string]*zaiLoginSession)
	}
	for id, existing := range s.byID {
		if existing.actor == actor && existing.status == "exchanging" {
			return false
		}
		if existing.status != "exchanging" && (existing.actor == actor || time.Now().After(existing.expiresAt.Add(time.Minute))) {
			delete(s.byID, id)
		}
	}
	s.byID[sessionID] = session
	return true
}

type zaiPollStep int

const (
	zaiPollNotFound zaiPollStep = iota
	zaiPollForbidden
	zaiPollDone     // the login already has a final status
	zaiPollExchange // the caller must ask Z.ai, then call finishPoll
)

// beginPoll checks the login for actor and, while it is pending, marks it as
// being exchanged and returns its flow credentials.
func (s *zaiLoginSessions) beginPoll(sessionID, actor string) (session *zaiLoginSession, step zaiPollStep, status map[string]any, flowID, pollToken string) {
	s.Lock()
	defer s.Unlock()
	session = s.byID[sessionID]
	if session == nil {
		return nil, zaiPollNotFound, nil, "", ""
	}
	if session.actor != actor {
		return session, zaiPollForbidden, nil, "", ""
	}
	if time.Now().After(session.expiresAt) && session.status == "pending" {
		session.status, session.err = "error", "Z.ai login expired"
	}
	if session.status != "pending" {
		return session, zaiPollDone, zaiLoginStatus(session), "", ""
	}
	session.status = "exchanging"
	return session, zaiPollExchange, nil, session.flowID, session.pollToken
}

// finishPoll records the Z.ai answer for a login being exchanged.
func (s *zaiLoginSessions) finishPoll(session *zaiLoginSession, result *zaiLoginResult, err error) map[string]any {
	s.Lock()
	defer s.Unlock()
	if err != nil {
		session.status, session.err = "error", err.Error()
	} else if result != nil {
		session.status, session.accountID, session.email = "complete", result.accountID, result.email
	} else {
		session.status = "pending"
	}
	return zaiLoginStatus(session)
}

type zaiEnvelope struct {
	Code    json.RawMessage `json:"code"`
	Msg     string          `json:"msg"`
	Success *bool           `json:"success"`
	Data    json.RawMessage `json:"data"`
}

// zaiHTTPError is a Z.ai answer with a non-2xx HTTP status.
type zaiHTTPError struct {
	path   string
	status int
	code   string
	reason string
}

func (e *zaiHTTPError) Error() string {
	return fmt.Sprintf("Z.ai %s returned HTTP %d%s", e.path, e.status, e.reason)
}

type zaiBusinessError struct {
	path string
	code string
	msg  string
}

func (e *zaiBusinessError) Error() string {
	return fmt.Sprintf("Z.ai %s rejected request: %s", e.path, e.msg)
}

const zaiFlowExpiredCode = "3004"

func zaiFlowExpired(err error) bool {
	var status *zaiHTTPError
	if errors.As(err, &status) {
		return status.code == zaiFlowExpiredCode
	}
	var business *zaiBusinessError
	return errors.As(err, &business) && business.code == zaiFlowExpiredCode
}

// zaiUnauthorized reports whether Z.ai refused the credential of a request
// with HTTP 401.
func zaiUnauthorized(err error) bool {
	var status *zaiHTTPError
	return errors.As(err, &status) && status.status == http.StatusUnauthorized
}

func zaiRandomHex(size int) (string, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func (h *proxyHandler) zaiHTTPClient() (*http.Client, error) {
	if h.transport == nil {
		return nil, errors.New("Z.ai transport is not configured")
	}
	return &http.Client{
		Transport: h.transport,
		Timeout:   20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func (h *proxyHandler) zaiRequest(ctx context.Context, method, target, authorization string, body any, output any) error {
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		content = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, content)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	client, err := h.zaiHTTPClient()
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &zaiHTTPError{path: req.URL.Path, status: resp.StatusCode, code: zaiErrorCode(body), reason: zaiReasonSuffix(body)}
	}
	var envelope zaiEnvelope
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope); err != nil {
		return fmt.Errorf("decode Z.ai %s: %w", req.URL.Path, err)
	}
	// Z.ai reports success as 0 or 200, as a number or a string.
	if code := zaiCodeString(envelope.Code); (code != "0" && code != "200") || (envelope.Success != nil && !*envelope.Success) {
		return &zaiBusinessError{path: req.URL.Path, code: code, msg: strings.TrimSpace(envelope.Msg)}
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return fmt.Errorf("Z.ai %s returned no data", req.URL.Path)
	}
	if err := json.Unmarshal(envelope.Data, output); err != nil {
		return fmt.Errorf("decode Z.ai %s data: %w", req.URL.Path, err)
	}
	return nil
}

func (h *proxyHandler) handleZAILoginInit(w http.ResponseWriter, r *http.Request) {
	if !h.checkContributionAttempt(w, r) {
		return
	}
	h.startZAILogin(w, r, "")
}

func (h *proxyHandler) handleZAIRelogin(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AccountID string `json:"account_id"`
	}
	if err := decodeJSONBody(w, r, formJSONBodyLimit, &input); err != nil {
		httpwire.RespondJSONError(w, jsonBodyStatus(err), "invalid JSON")
		return
	}
	accountID := strings.TrimSpace(input.AccountID)
	if accountID == "" {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "account_id is required")
		return
	}
	target := h.zaiBoundReloginTarget(w, r, accountID)
	if target == nil {
		return
	}
	h.startZAILogin(w, r, target.ID)
}

func (h *proxyHandler) zaiBoundReloginTarget(w http.ResponseWriter, r *http.Request, accountID string) *Account {
	if h.pool == nil {
		httpwire.RespondJSONError(w, http.StatusNotFound, "Z.ai account not found")
		return nil
	}
	for _, account := range h.pool.allAccounts() {
		if account.ID != accountID || account.Type != AccountTypeZAI {
			continue
		}
		authority := h.passport
		if authority == nil {
			authority = h.pool.accountAuthority
		}
		if authority != nil {
			if err := authority.authorizeAccount(providerContributionActor(r), account, "manage"); err != nil {
				httpwire.RespondJSONError(w, http.StatusForbidden, "account management denied")
				return nil
			}
		}
		account.mu.Lock()
		authKind := account.zai.auth
		account.mu.Unlock()
		if authKind != zaiAuthProjectToken && authKind != zaiAuthLegacyOAuth {
			httpwire.RespondJSONError(w, http.StatusBadRequest, "Z.ai relogin requires a sign-in account")
			return nil
		}
		return account
	}
	httpwire.RespondJSONError(w, http.StatusNotFound, "Z.ai account not found")
	return nil
}

func (h *proxyHandler) startZAILogin(w http.ResponseWriter, r *http.Request, reloginAccountID string) {
	pollToken, err := zaiRandomHex(32)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "could not create OAuth token")
		return
	}
	sessionID, err := zaiRandomHex(24)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "could not create OAuth session")
		return
	}
	var data zaiLoginFlow
	err = h.zaiRequest(r.Context(), http.MethodPost, zaiOAuthOrigin+"/api/v1/oauth/cli/init", "Bearer "+pollToken, map[string]string{"provider": "zai"}, &data)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	now := time.Now()
	lifetime, pollPeriod, ok := data.check(pollToken, now)
	if !ok {
		httpwire.RespondJSONError(w, http.StatusBadGateway, "Z.ai returned an invalid OAuth flow")
		return
	}
	actor := providerContributionActor(r)
	if !h.logins.zai.start(sessionID, actor, &zaiLoginSession{
		actor: actor, pollToken: pollToken, flowID: data.FlowID, reloginAccountID: reloginAccountID,
		expiresAt: now.Add(lifetime), status: "pending",
	}) {
		httpwire.RespondJSONError(w, http.StatusConflict, "Z.ai login is still being finalized")
		return
	}
	httpwire.RespondJSON(w, map[string]any{"session_id": sessionID, "oauth_url": data.AuthorizeURL, "poll_period": pollPeriod})
}

type zaiLoginFlow struct {
	FlowID          string   `json:"flow_id"`
	PollToken       string   `json:"poll_token"`
	AuthorizeURL    string   `json:"authorize_url"`
	ExpiresAt       int64    `json:"expires_at"`
	ServerTime      *float64 `json:"server_time"`
	PollIntervalSec int      `json:"poll_interval_sec"`
}

const (
	zaiLoginRedirect      = "https://zcode.z.ai/api/v1/oauth/cli/callback/zai"
	zaiLoginMaxLifetime   = 10 * time.Minute
	zaiLoginMaxPollPeriod = 10
)

func (f zaiLoginFlow) check(pollToken string, now time.Time) (lifetime time.Duration, pollPeriod int, ok bool) {
	authorize, err := url.Parse(f.AuthorizeURL)
	if err != nil || authorize.Scheme != "https" || authorize.Host != "chat.z.ai" || authorize.Path != "/api/oauth/authorize" ||
		authorize.Query().Get("redirect_uri") != zaiLoginRedirect || authorize.Query().Get("state") == "" {
		return 0, 0, false
	}
	if strings.TrimSpace(f.FlowID) == "" || (f.PollToken != "" && f.PollToken != pollToken) || f.PollIntervalSec < 1 {
		return 0, 0, false
	}
	serverNow := float64(now.Unix())
	if f.ServerTime != nil && *f.ServerTime > 0 {
		serverNow = *f.ServerTime
	}
	lifetime = time.Duration((float64(f.ExpiresAt) - serverNow) * float64(time.Second))
	if lifetime <= 0 || lifetime > zaiLoginMaxLifetime {
		return 0, 0, false
	}
	return lifetime, min(f.PollIntervalSec, zaiLoginMaxPollPeriod), true
}

func (h *proxyHandler) handleZAILoginPoll(w http.ResponseWriter, r *http.Request) {
	var input struct {
		SessionID string `json:"session_id"`
	}
	if err := decodeJSONBody(w, r, formJSONBodyLimit, &input); err != nil || input.SessionID == "" {
		httpwire.RespondJSONError(w, jsonBodyStatus(err), "session_id is required")
		return
	}
	session, step, status, flowID, pollToken := h.logins.zai.beginPoll(input.SessionID, providerContributionActor(r))
	switch step {
	case zaiPollNotFound:
		httpwire.RespondJSONError(w, http.StatusNotFound, "OAuth session not found")
		return
	case zaiPollForbidden:
		httpwire.RespondJSONError(w, http.StatusForbidden, "OAuth session belongs to another principal")
		return
	case zaiPollDone:
		httpwire.RespondJSON(w, status)
		return
	}
	reloginAccountID := session.reloginAccountID
	if reloginAccountID != "" && r.URL.Path != "/api/account-relogin/zai/poll" {
		h.logins.zai.finishPoll(session, nil, nil)
		httpwire.RespondJSONError(w, http.StatusForbidden, "relogin session requires the relogin endpoint")
		return
	}
	if reloginAccountID == "" && r.URL.Path == "/api/account-relogin/zai/poll" {
		h.logins.zai.finishPoll(session, nil, nil)
		httpwire.RespondJSONError(w, http.StatusForbidden, "session is not a relogin session")
		return
	}

	result, err := h.pollZAILoginFor(r, flowID, pollToken, reloginAccountID)
	httpwire.RespondJSON(w, h.logins.zai.finishPoll(session, result, err))
}

func zaiLoginStatus(session *zaiLoginSession) map[string]any {
	return map[string]any{"status": session.status, "account_id": session.accountID, "email": session.email, "error": session.err}
}

type zaiLoginResult struct{ accountID, email string }

var errZAILoginExpired = errors.New("Z.ai login expired; start a new login")

type zaiLoginPoll struct {
	Status string `json:"status"`
	Token  string `json:"token"`
	Zai    struct {
		AccessToken       string `json:"access_token"`
		AccessTokenCamel  string `json:"accessToken"`
		RefreshToken      string `json:"refresh_token"`
		RefreshTokenCamel string `json:"refreshToken"`
	} `json:"zai"`
	User struct {
		ID    string `json:"user_id"`
		Email string `json:"email"`
		Name  string `json:"name"`
	} `json:"user"`
}

type zaiOAuthGrant struct {
	userID, email, zcodeJWT string
	accessToken             string
	refreshToken            string
}

func (p zaiLoginPoll) ready() (*zaiOAuthGrant, error) {
	switch p.Status {
	case "pending":
		return nil, nil
	case "failed":
		return nil, errors.New("Z.ai authorization was declined")
	case "ready":
	default:
		return nil, fmt.Errorf("invalid Z.ai OAuth status %q", p.Status)
	}
	grant := &zaiOAuthGrant{
		userID:       strings.TrimSpace(p.User.ID),
		email:        strings.TrimSpace(p.User.Email),
		zcodeJWT:     strings.TrimSpace(p.Token),
		accessToken:  firstNonEmpty(p.Zai.AccessToken, p.Zai.AccessTokenCamel),
		refreshToken: firstNonEmpty(p.Zai.RefreshToken, p.Zai.RefreshTokenCamel),
	}
	if grant.userID == "" || grant.zcodeJWT == "" || grant.accessToken == "" {
		return nil, errors.New("Z.ai OAuth response is missing account credentials")
	}
	return grant, nil
}

func (h *proxyHandler) pollZAILogin(r *http.Request, flowID, pollToken string) (*zaiLoginResult, error) {
	return h.pollZAILoginFor(r, flowID, pollToken, "")
}

func (h *proxyHandler) pollZAILoginFor(r *http.Request, flowID, pollToken, reloginAccountID string) (*zaiLoginResult, error) {
	ctx := r.Context()
	var poll zaiLoginPoll
	target := zaiOAuthOrigin + "/api/v1/oauth/cli/poll/" + url.PathEscape(flowID)
	if err := h.zaiRequest(ctx, http.MethodGet, target, "Bearer "+pollToken, nil, &poll); err != nil {
		if zaiFlowExpired(err) {
			return nil, errZAILoginExpired
		}
		return nil, err
	}
	data, err := poll.ready()
	if data == nil || err != nil {
		return nil, err
	}
	pat, err := h.zaiLoginProjectToken(ctx, data.userID, data.accessToken)
	if err != nil {
		return nil, err
	}
	level, err := h.validateZAILoginPlan(ctx, pat.Token)
	if err != nil {
		return nil, err
	}
	if err := h.validateZAICodingPlanKey(ctx, pat.Token); err != nil {
		return nil, err
	}
	email := data.email
	label := "Z.ai Coding Plan"
	if email != "" {
		label = "Z.ai (" + email + ")"
	}
	linkedAt := time.Now().UTC().Format(time.RFC3339Nano)
	account := ZAIAuthJSON{
		AuthType: zaiAuthProjectToken, UserID: data.userID, Email: email, Label: label,
		PlanType: "coding_plan", PlanLevel: level, ZAIAccessToken: data.accessToken,
		OrganizationID: pat.Location.OrganizationID, ProjectID: pat.Location.ProjectID, APIKeyID: pat.Location.APIKeyID,
		LinkedAt: linkedAt, AddedAt: linkedAt,
	}
	if reloginAccountID != "" {
		existing, err := h.zaiBoundReloginAccount(r, reloginAccountID, data.userID)
		if err != nil {
			return nil, err
		}
		if err := zaiRelogin(zaiProviderIn(h.registry), existing, account, pat); err != nil {
			return nil, err
		}
		h.recordZAIReloginAudit(providerContributionActor(r), existing.ID)
		return &zaiLoginResult{accountID: existing.ID, email: email}, nil
	}
	existing, err := h.zaiReloginTarget(r, data.userID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if err := zaiRelogin(zaiProviderIn(h.registry), existing, account, pat); err != nil {
			return nil, err
		}
		h.recordZAIReloginAudit(providerContributionActor(r), existing.ID)
		return &zaiLoginResult{accountID: existing.ID, email: email}, nil
	}
	accountID, err := h.contributions().save(r, AccountTypeZAI, data.userID, account)
	if err != nil {
		return nil, err
	}
	return &zaiLoginResult{accountID: accountID, email: email}, nil
}

func (h *proxyHandler) recordZAIReloginAudit(actor, accountID string) {
	if h.passport == nil {
		return
	}
	if err := h.passport.recordAudit(actor, "provider.account_relogin", accountID, "zai"); err != nil {
		log.Printf("record Z.ai relogin audit: %v", err)
	}
}

func (h *proxyHandler) zaiBoundReloginAccount(r *http.Request, accountID, userID string) (*Account, error) {
	if h.pool == nil {
		return nil, errors.New("Z.ai account not found")
	}
	var target *Account
	for _, account := range h.pool.allAccounts() {
		if account.Type == AccountTypeZAI && account.ID == accountID {
			target = account
			break
		}
	}
	if target == nil {
		return nil, errors.New("Z.ai account not found")
	}
	authority := h.passport
	if authority == nil {
		authority = h.pool.accountAuthority
	}
	if authority != nil {
		if err := authority.authorizeAccount(providerContributionActor(r), target, "manage"); err != nil {
			return nil, errors.New("account management denied")
		}
	}
	target.mu.Lock()
	authKind := target.zai.auth
	file := target.File
	target.mu.Unlock()
	if authKind != zaiAuthProjectToken && authKind != zaiAuthLegacyOAuth {
		return nil, errors.New("Z.ai relogin requires a sign-in account")
	}
	matched := false
	if dir, err := contributionDirectory(AccountTypeZAI); err == nil {
		matched = target.ID == dir+"_"+contributionFingerprint(AccountTypeZAI, userID)[:24]
	}
	if !matched && file != "" {
		if raw, err := target.vault.ReadAccountFile(file); err == nil {
			var stored ZAIAuthJSON
			if json.Unmarshal(raw, &stored) == nil && strings.TrimSpace(stored.UserID) != "" {
				matched = strings.TrimSpace(stored.UserID) == userID
			}
		}
	}
	if !matched {
		return nil, errors.New("signed-in Z.ai account does not match the selected pool account")
	}
	return target, nil
}

func (h *proxyHandler) zaiReloginTarget(r *http.Request, userID string) (*Account, error) {
	if h.pool == nil || h.passport == nil {
		return nil, nil
	}
	dir, err := contributionDirectory(AccountTypeZAI)
	if err != nil {
		return nil, err
	}
	id := dir + "_" + contributionFingerprint(AccountTypeZAI, userID)[:24]
	for _, account := range h.pool.allAccounts() {
		if account.Type != AccountTypeZAI || account.ID != id {
			continue
		}
		if err := h.passport.authorizeAccount(providerContributionActor(r), account, "manage"); err != nil {
			return nil, errors.New("this Z.ai account is already registered by someone else")
		}
		return account, nil
	}
	return nil, nil
}

func zaiRelogin(zai *ZAIProvider, target *Account, update ZAIAuthJSON, pat zaiProjectToken) error {
	target.mu.Lock()
	raw, err := target.vault.ReadAccountFile(target.File)
	if err != nil {
		target.mu.Unlock()
		return err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		target.mu.Unlock()
		return fmt.Errorf("parse %s: %w", target.File, err)
	}
	for field, value := range map[string]string{
		"auth_type": update.AuthType, "user_id": update.UserID, "plan_type": update.PlanType,
		"zai_access_token": update.ZAIAccessToken, "organization_id": update.OrganizationID,
		"project_id": update.ProjectID, "api_key_id": update.APIKeyID, "linked_at": update.LinkedAt,
	} {
		root[field] = value
	}
	if update.Email != "" {
		root["email"] = update.Email
	}
	if update.PlanLevel != "" {
		root["plan_level"] = update.PlanLevel
	}
	for _, field := range []string{"api_key", "business_token", "zcode_jwt", "dead", "needs_login", "auth_error"} {
		delete(root, field)
	}
	if err := target.vault.AtomicWriteJSON(target.File, root); err != nil {
		target.mu.Unlock()
		return err
	}
	target.RefreshToken = update.ZAIAccessToken
	target.AccessToken = pat.Token
	target.ExpiresAt = pat.ExpiresAt
	target.LastRefresh = time.Now().UTC()
	level := target.zai.planLevel
	if update.PlanLevel != "" {
		level = update.PlanLevel
	}
	target.zai = zaiAccountState{projectToken: true, auth: zaiAuthProjectToken, planLevel: level, location: pat.Location, renewAt: pat.RenewAt}
	if update.Email != "" {
		target.Email = update.Email
	}
	target.Dead = false
	target.Penalty = 0
	target.RateLimitUntil = time.Time{}
	target.NeedsLogin = false
	target.AuthError = ""
	target.RefreshBlocked = false
	key := zaiProjectTokenKey(target)
	target.mu.Unlock()
	if zai != nil {
		if tokens := zai.issuedTokens(); tokens != nil {
			tokens.Forget(key)
		}
	}
	return nil
}

func (h *proxyHandler) zaiLoginProjectToken(ctx context.Context, userID, oauthToken string) (zaiProjectToken, error) {
	if h.transport == nil {
		return zaiProjectToken{}, errors.New("Z.ai transport is not configured")
	}
	var base *url.URL
	if h.cfg != nil {
		base = h.cfg.zaiBase
	}
	token, err := newZAIProjectTokens(zaiOrigin(base), h.transport).Resolve(ctx, "login:"+userID, oauthToken, zaiTokenLocation{})
	var failure *zaiTokenError
	if errors.As(err, &failure) {
		switch failure.code {
		case "no_personal_project":
			return zaiProjectToken{}, errors.New("Z.ai account has no personal project to hold an API key")
		case "ambiguous_key":
			return zaiProjectToken{}, errors.New("Z.ai returned ambiguous codex-pool API keys; keep a single key named codex-pool")
		}
		if zaiTokenRejected(err) {
			return zaiProjectToken{}, fmt.Errorf("Z.ai refused this sign-in while issuing a project access token (%s); sign in again: %w", failure.code, err)
		}
		if failure.transient {
			return zaiProjectToken{}, fmt.Errorf("Z.ai is unavailable right now (%s); try signing in again shortly: %w", failure.code, err)
		}
	}
	return token, err
}

// zaiTeamProjectType marks a Team Plan project, whose keys bill the team
// seat rather than the account's own plan.
const zaiTeamProjectType = "2"

// Z.ai names the organization and project every account starts with
// 默认机构 ("default organization") and 默认项目 ("default project").
const (
	zaiDefaultOrganizationName = "默认机构"
	zaiDefaultProjectName      = "默认项目"
)

// zaiCodingPlanUsageScene creates a key that draws on the Coding Plan.
// Since 2026-10-16 a key created without it is a standard pay-as-you-go
// key and does not use the plan quota.
const zaiCodingPlanUsageScene = 1

type zaiCustomerProject struct {
	ID   string          `json:"projectId"`
	Name string          `json:"projectName"`
	Type json.RawMessage `json:"projectType"`
}

type zaiCustomerOrganization struct {
	ID       string               `json:"organizationId"`
	Name     string               `json:"organizationName"`
	Projects []zaiCustomerProject `json:"projects"`
}

// zaiPersonalProject picks the personal project that holds the account's
// key: team projects and entries without IDs are skipped, and the default
// organization and project win over the others, which keep their order.
func zaiPersonalProject(organizations []zaiCustomerOrganization) (organizationID, projectID string, ok bool) {
	type candidate struct {
		organization zaiCustomerOrganization
		projects     []zaiCustomerProject
	}
	var candidates []candidate
	for _, org := range organizations {
		if strings.TrimSpace(org.ID) == "" {
			continue
		}
		var projects []zaiCustomerProject
		for _, project := range org.Projects {
			if strings.TrimSpace(project.ID) != "" && zaiCodeString(project.Type) != zaiTeamProjectType {
				projects = append(projects, project)
			}
		}
		if len(projects) > 0 {
			candidates = append(candidates, candidate{organization: org, projects: projects})
		}
	}
	if len(candidates) == 0 {
		return "", "", false
	}
	chosen := candidates[0]
	for _, c := range candidates {
		if strings.Contains(c.organization.Name, zaiDefaultOrganizationName) {
			chosen = c
			break
		}
	}
	project := chosen.projects[0]
	for _, p := range chosen.projects {
		if strings.Contains(p.Name, zaiDefaultProjectName) {
			project = p
			break
		}
	}
	return strings.TrimSpace(chosen.organization.ID), strings.TrimSpace(project.ID), true
}

const zaiNoIndividualPlanMessage = "Z.ai account has no active Individual Coding Plan"

func (h *proxyHandler) validateZAILoginPlan(ctx context.Context, pat string) (string, error) {
	quota := h.zaiKeyQuota(ctx, pat)
	switch quota.verdict {
	case zaiQuotaPlan:
		return quota.quota.Level, nil
	case zaiQuotaNoPlan:
		return "", errors.New(zaiNoIndividualPlanMessage + quota.reason)
	case zaiQuotaRejected:
		return "", errors.New("Z.ai refused the new project access token" + quota.reason)
	}
	return "", h.validateZAICodingPlan(ctx, pat)
}

func (h *proxyHandler) validateZAICodingPlan(ctx context.Context, apiKey string) error {
	var subscriptions []struct {
		ProductID       string `json:"productId"`
		ProductName     string `json:"productName"`
		Status          string `json:"status"`
		InCurrentPeriod *bool  `json:"inCurrentPeriod"`
	}
	if err := h.zaiRequest(ctx, http.MethodGet, zaiAPIOrigin+"/api/biz/subscription/list", apiKey, nil, &subscriptions); err != nil {
		return err
	}
	active := false
	for _, subscription := range subscriptions {
		coding := strings.Contains(strings.ToLower(subscription.ProductID), "coding") || strings.Contains(strings.ToLower(subscription.ProductName), "coding")
		if coding && subscription.Status == "VALID" && subscription.InCurrentPeriod != nil && *subscription.InCurrentPeriod {
			active = true
		}
	}
	if !active {
		return errors.New(zaiNoIndividualPlanMessage)
	}
	return nil
}

func (h *proxyHandler) validateZAICodingPlanKey(ctx context.Context, apiKey string) error {
	requestBody := []byte(`{"model":"glm-5.3","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.cfg.zaiBase.String()+"/v1/messages", bytes.NewReader(requestBody))
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", claudecode.AnthropicVersion)
	client, err := h.zaiHTTPClient()
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if zaiErrorCode(body) == zaiNoQuotaCode {
			return errors.New(zaiNoQuotaMessage + zaiReasonSuffix(body))
		}
		return fmt.Errorf("Z.ai Coding Plan model request returned HTTP %d%s", resp.StatusCode, zaiReasonSuffix(body))
	}
	return nil
}
