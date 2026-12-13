package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.etcd.io/bbolt"

	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/secrethash"
)

const qwenLoginTTL = 15 * time.Minute

type qwenLoginSession struct {
	actor, state, verifier string
	accountID, status, err string
	oauth                  *QwenCloudOAuth
	expiresAt              time.Time
}

func (session *qwenLoginSession) clearCredentials() {
	session.verifier, session.oauth = "", nil
}

type qwenLoginSessions struct {
	mu   sync.Mutex
	byID map[string]*qwenLoginSession
}

// qwenLoginError refuses a login step with the status the client receives.
type qwenLoginError struct {
	status  int
	message string
}

func (e *qwenLoginError) Error() string { return e.message }

func respondQwenLoginError(w http.ResponseWriter, err error) {
	var refusal *qwenLoginError
	if errors.As(err, &refusal) {
		httpwire.RespondJSONError(w, refusal.status, refusal.message)
		return
	}
	httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
}

// start registers a login for session.actor and drops that actor's earlier
// logins along with expired ones. A login the actor is still finalizing
// blocks the new one.
func (s *qwenLoginSessions) start(id string, session *qwenLoginSession, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byID == nil {
		s.byID = make(map[string]*qwenLoginSession)
	}
	for previousID, previous := range s.byID {
		if previous.status == "exchanging" {
			if previous.actor == session.actor {
				return &qwenLoginError{http.StatusConflict, "Qwen login is still being finalized"}
			}
			continue
		}
		if previous.actor == session.actor || !now.Before(previous.expiresAt) {
			previous.clearCredentials()
			delete(s.byID, previousID)
		}
	}
	if len(s.byID) >= 128 {
		return &qwenLoginError{http.StatusTooManyRequests, "too many pending Qwen logins"}
	}
	s.byID[id] = session
	return nil
}

// lockedLookup returns actor's login when it is in the wanted status. An
// expired login is marked failed and loses its credentials. The caller holds
// s.mu.
func (s *qwenLoginSessions) lockedLookup(id, actor, want, conflict string, now time.Time) (*qwenLoginSession, error) {
	session := s.byID[id]
	if session == nil || session.actor != actor {
		return nil, &qwenLoginError{http.StatusForbidden, "Qwen login session is unavailable for this principal"}
	}
	if session.status != want {
		return nil, &qwenLoginError{http.StatusConflict, conflict}
	}
	if !now.Before(session.expiresAt) {
		session.status, session.err = "error", "Qwen login expired; sign in again"
		session.clearCredentials()
		return nil, &qwenLoginError{http.StatusGone, session.err}
	}
	return session, nil
}

// beginAuthorize checks the Alibaba Cloud callback against actor's pending
// login and moves it to the token exchange. The verifier is handed out once.
func (s *qwenLoginSessions) beginAuthorize(id, actor, callbackURL string, now time.Time) (session *qwenLoginSession, code, verifier string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, err = s.lockedLookup(id, actor, "pending", "Qwen authorization has already been consumed", now)
	if err != nil {
		return nil, "", "", err
	}
	code, err = parseQwenOAuthCallback(callbackURL, session.state)
	if err != nil {
		return nil, "", "", &qwenLoginError{http.StatusBadRequest, err.Error()}
	}
	session.status = "exchanging"
	verifier, session.verifier = session.verifier, ""
	return session, code, verifier, nil
}

// authorized records the token exchange. It returns the view to answer with,
// or nil when the login links an existing account and can finish now.
func (s *qwenLoginSessions) authorized(session *qwenLoginSession, tokens qwenOAuthTokens, err error) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		session.status, session.err = "error", err.Error()
		session.clearCredentials()
		return qwenLoginView(session)
	}
	session.oauth = &QwenCloudOAuth{tokens: tokens}
	if session.accountID == "" {
		session.status = "awaiting_key"
		return qwenLoginView(session)
	}
	return nil
}

// beginComplete moves actor's authorized login to the final exchange.
func (s *qwenLoginSessions) beginComplete(id, actor string, now time.Time) (*qwenLoginSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, err := s.lockedLookup(id, actor, "awaiting_key", "finish Alibaba Cloud authorization before adding the Token Plan key", now)
	if err != nil {
		return nil, err
	}
	session.status = "exchanging"
	return session, nil
}

// finish records the outcome of a login and drops its credentials.
func (s *qwenLoginSessions) finish(session *qwenLoginSession, accountID string, err error) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	session.clearCredentials()
	if err != nil {
		session.status, session.err = "error", err.Error()
	} else {
		session.status, session.accountID = "complete", accountID
	}
	return qwenLoginView(session)
}

func qwenLoginRandom(size int) (string, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func (h *proxyHandler) qwenLoginAccount(actor, id string) (*Account, error) {
	if h.passport == nil || h.pool == nil {
		return nil, errors.New("account authority unavailable")
	}
	if err := h.passport.authorizeAccount(actor, &Account{Type: AccountTypeQwen, ID: id}, "manage"); err != nil {
		return nil, errors.New("account management denied")
	}
	for _, account := range h.pool.allAccounts() {
		if account.Type == AccountTypeQwen && account.ID == id {
			return account, nil
		}
	}
	return nil, errors.New("Qwen account not found")
}

func (h *proxyHandler) handleQwenLoginInit(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if !h.checkContributionAttempt(w, r) {
		return
	}
	var input struct {
		AccountID string `json:"account_id"`
	}
	if decodeGovernanceJSON(w, r, &input) != nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid Qwen login request")
		return
	}
	actor := providerContributionActor(r)
	if input.AccountID != "" {
		if _, err := h.qwenLoginAccount(actor, input.AccountID); err != nil {
			httpwire.RespondJSONError(w, http.StatusForbidden, err.Error())
			return
		}
	}
	id, err := qwenLoginRandom(24)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "could not create Qwen login session")
		return
	}
	state, err := qwenLoginRandom(32)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "could not create Qwen login state")
		return
	}
	verifier, err := qwenLoginRandom(32)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusInternalServerError, "could not create Qwen authorization verifier")
		return
	}
	now := time.Now()
	session := &qwenLoginSession{actor: actor, state: state, verifier: verifier, accountID: input.AccountID, status: "pending", expiresAt: now.Add(qwenLoginTTL)}
	if err := h.logins.qwen.start(id, session, now); err != nil {
		respondQwenLoginError(w, err)
		return
	}
	challenge := sha256.Sum256([]byte(verifier))
	authorize := qwenCloudSignInOrigin + "/oauth2/v1/auth?" + url.Values{
		"response_type": {"code"}, "client_id": {qwenCloudOAuthClient}, "redirect_uri": {qwenOAuthRedirectURI},
		"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
	}.Encode()
	httpwire.RespondJSON(w, map[string]any{"session_id": id, "oauth_url": authorize})
}

func parseQwenOAuthCallback(raw, state string) (string, error) {
	callback, err := url.Parse(strings.TrimSpace(raw))
	expected, _ := url.Parse(qwenOAuthRedirectURI)
	if err != nil || callback.Scheme != expected.Scheme || callback.Host != expected.Host || callback.Path != expected.Path || callback.User != nil || callback.Fragment != "" || callback.Opaque != "" {
		return "", errors.New("paste the complete Alibaba Cloud authorization callback URL")
	}
	query, err := url.ParseQuery(callback.RawQuery)
	if err != nil || len(query["state"]) != 1 || !secrethash.Equal(query.Get("state"), state) {
		return "", errors.New("Alibaba Cloud callback does not match this sign-in session")
	}
	if query.Has("error") {
		return "", errors.New("Alibaba Cloud authorization was declined; sign in again")
	}
	if len(query["code"]) != 1 || strings.TrimSpace(query.Get("code")) == "" {
		return "", errors.New("Alibaba Cloud callback is missing its authorization code")
	}
	return query.Get("code"), nil
}

func (h *proxyHandler) handleQwenLoginAuthorize(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	var input struct {
		SessionID   string `json:"session_id"`
		CallbackURL string `json:"callback_url"`
	}
	if decodeGovernanceJSON(w, r, &input) != nil || input.SessionID == "" {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "session_id and callback_url are required")
		return
	}
	session, code, verifier, err := h.logins.qwen.beginAuthorize(input.SessionID, providerContributionActor(r), input.CallbackURL, time.Now())
	if err != nil {
		respondQwenLoginError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	tokens, err := h.fetchQwenOAuthTokens(ctx, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {qwenOAuthRedirectURI}, "code_verifier": {verifier},
	}, time.Now())
	if view := h.logins.qwen.authorized(session, tokens, err); view != nil {
		httpwire.RespondJSON(w, view)
		return
	}
	h.finishQwenLogin(w, r, session, "")
}

func qwenLoginView(session *qwenLoginSession) map[string]any {
	return map[string]any{"status": session.status, "account_id": session.accountID, "error": session.err}
}

func (h *proxyHandler) handleQwenLoginComplete(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	var input struct {
		SessionID string `json:"session_id"`
		APIKey    string `json:"api_key"`
	}
	if decodeGovernanceJSON(w, r, &input) != nil || input.SessionID == "" || strings.TrimSpace(input.APIKey) == "" {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "session_id and the existing Token Plan api_key are required")
		return
	}
	session, err := h.logins.qwen.beginComplete(input.SessionID, providerContributionActor(r), time.Now())
	if err != nil {
		respondQwenLoginError(w, err)
		return
	}
	h.finishQwenLogin(w, r, session, strings.TrimSpace(input.APIKey))
}

func (h *proxyHandler) finishQwenLogin(w http.ResponseWriter, r *http.Request, session *qwenLoginSession, key string) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	plan := &QwenTokenPlanConfig{Mode: qwenPersonalBrowser, CloudOAuth: session.oauth}
	accountID := session.accountID
	credits, err := h.queryQwenCredits(ctx, plan, time.Now())
	if err == nil && accountID == "" {
		var snapshot providerModelSnapshot
		provider := h.registry.ForType(AccountTypeQwen)
		if provider == nil {
			err = errors.New("Qwen provider is unavailable")
		} else {
			snapshot, err = fetchProviderModels(ctx, h.transport, provider, &Account{Type: AccountTypeQwen, AccessToken: key})
			if err != nil {
				err = errors.New("Qwen Token Plan key validation or model discovery failed; the account was not added")
			}
		}
		if err == nil {
			accountID, err = h.contributions().save(r, AccountTypeQwen, key, map[string]any{
				"api_key": key, "added_at": time.Now().UTC().Format(time.RFC3339Nano),
				"provider_model_snapshot": snapshot, "token_plan": plan, "token_plan_credits": credits,
			})
		}
	} else if err == nil {
		err = h.linkQwenCloudSession(providerContributionActor(r), accountID, plan, credits)
	}
	httpwire.RespondJSON(w, h.logins.qwen.finish(session, accountID, err))
}

func (h *proxyHandler) linkQwenCloudSession(actor, id string, plan *QwenTokenPlanConfig, credits *QwenCreditSnapshot) error {
	account, err := h.qwenLoginAccount(actor, id)
	if err != nil {
		return err
	}
	account.mu.Lock()
	previousPlan, previousCredits, previousError, previousUsage, previousType := account.qwen.TokenPlan, account.qwen.Credits, account.qwen.CreditsError, account.Usage, account.PlanType
	account.qwen.TokenPlan, account.qwen.Credits, account.qwen.CreditsError = plan, credits, ""
	account.Usage, account.PlanType = qwenCreditUsage(credits, time.Now()), "token_plan_personal"
	if err := saveAccount(h.pool.antigravity, account); err != nil {
		account.qwen.TokenPlan, account.qwen.Credits, account.qwen.CreditsError, account.Usage, account.PlanType = previousPlan, previousCredits, previousError, previousUsage, previousType
		account.mu.Unlock()
		return errors.New("could not save Alibaba Cloud account link")
	}
	account.mu.Unlock()
	return h.passport.db.Update(func(tx *bbolt.Tx) error {
		return h.passport.audit(tx, actor, "account.token_plan_updated", id, "qwen")
	})
}
