package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"codex-pool-proxy/internal/bruteforce"
	"codex-pool-proxy/internal/clientip"
	"codex-pool-proxy/internal/httpwire"
	"github.com/go-webauthn/webauthn/protocol"
	wa "github.com/go-webauthn/webauthn/webauthn"
	"go.etcd.io/bbolt"
)

type storedWebAuthnCredential struct {
	ID          string    `json:"id"`
	PrincipalID string    `json:"principal_id"`
	Label       string    `json:"label"`
	Ciphertext  []byte    `json:"ciphertext"`
	CreatedAt   time.Time `json:"created_at"`
	LastUsedAt  time.Time `json:"last_used_at,omitempty"`
}

type passkeyView struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// passportSignIn signs members in with a password or a passkey and lets them
// register passkeys. It limits attempts per client network and per account. A
// nil passportSignIn answers every request with 503.
type passportSignIn struct {
	passport  *PassportStore
	clients   *bruteforce.Tracker // failed sign-ins per client network, shared with the rest of the gateway
	accounts  *bruteforce.Tracker // failed password sign-ins per account
	metrics   *metrics
	publicURL string // the configured public URL; empty infers it from each request
	issues    issueLimiter
}

func newPassportSignIn(passport *PassportStore, clients, accounts *bruteforce.Tracker, m *metrics, publicURL string) *passportSignIn {
	return &passportSignIn{passport: passport, clients: clients, accounts: accounts, metrics: m, publicURL: publicURL}
}

const passkeyIssueLimit = 15
const passkeyRegisterIssueLimit = 10
const passkeyIssueWindowDuration = 5 * time.Minute

// passwordAttemptLimit caps password sign-in attempts per client network and
// window. It runs before Argon2, so one source cannot keep the verification
// slots busy; busy and failed attempts count alike.
const passwordAttemptLimit = 20

type passkeyIssueWindow struct {
	count int
	until time.Time
}

func (s *passportSignIn) allowPasskeyChallenge(ip string) bool {
	return s.allowPasskeyIssue("login:"+ip, passkeyIssueLimit)
}

func (s *passportSignIn) allowPasswordAttempt(ip string) bool {
	return s.allowPasskeyIssue("password:"+bruteforce.Key(ip), passwordAttemptLimit)
}

func (s *passportSignIn) allowPasskeyRegistration(principalID string) bool {
	return s.allowPasskeyIssue("register:"+principalID, passkeyRegisterIssueLimit)
}

func (s *passportSignIn) allowPasskeyIssue(key string, limit int) bool {
	return s.issues.allow(key, limit)
}

// issueLimiter counts issues per key in fixed windows and stops tracking new
// keys once bruteforce.MaxTrackedClients live windows exist.
type issueLimiter struct {
	mu      sync.Mutex
	windows map[string]passkeyIssueWindow
}

func (l *issueLimiter) allow(key string, limit int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.windows == nil {
		l.windows = make(map[string]passkeyIssueWindow)
	}
	if _, exists := l.windows[key]; !exists && len(l.windows) >= bruteforce.MaxTrackedClients {
		for key, window := range l.windows {
			if !now.Before(window.until) {
				delete(l.windows, key)
			}
		}
		if len(l.windows) >= bruteforce.MaxTrackedClients {
			return false
		}
	}
	window := l.windows[key]
	if !now.Before(window.until) {
		window = passkeyIssueWindow{until: now.Add(passkeyIssueWindowDuration)}
	}
	if window.count >= limit {
		return false
	}
	window.count++
	l.windows[key] = window
	return true
}

type storedWebAuthnChallenge struct {
	ID          string         `json:"id"`
	PrincipalID string         `json:"principal_id,omitempty"`
	Purpose     string         `json:"purpose"`
	Session     wa.SessionData `json:"session"`
	ExpiresAt   time.Time      `json:"expires_at"`
}

type passportWebAuthnUser struct {
	principal   *Principal
	credentials []wa.Credential
}

func (u *passportWebAuthnUser) WebAuthnID() []byte   { return u.principal.WebAuthnUserID }
func (u *passportWebAuthnUser) WebAuthnName() string { return u.principal.Email }
func (u *passportWebAuthnUser) WebAuthnDisplayName() string {
	if u.principal.DisplayName != "" {
		return u.principal.DisplayName
	}
	return u.principal.Email
}
func (u *passportWebAuthnUser) WebAuthnCredentials() []wa.Credential { return u.credentials }

func (s *passportSignIn) webAuthnForRequest(r *http.Request) (*wa.WebAuthn, error) {
	origin, err := effectivePublicURL(s.publicURL, r)
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Hostname() == "" {
		return nil, errors.New("invalid public URL for passkeys")
	}
	return wa.New(&wa.Config{
		RPID:          parsed.Hostname(),
		RPDisplayName: "Codex Pool",
		RPOrigins:     []string{parsed.Scheme + "://" + parsed.Host},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired,
		},
	})
}

func (p *PassportStore) ensureWebAuthnUserID(principalID string) (*Principal, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	principal := p.principals[principalID]
	if principal == nil {
		return nil, errors.New("principal not found")
	}
	if len(principal.WebAuthnUserID) == 0 {
		handle := make([]byte, 32)
		if _, err := rand.Read(handle); err != nil {
			return nil, err
		}
		updated := *principal
		updated.WebAuthnUserID = handle
		if err := p.db.Update(func(tx *bbolt.Tx) error { return putJSON(tx.Bucket([]byte(bucketPrincipals)), principalID, &updated) }); err != nil {
			return nil, err
		}
		p.principals[principalID] = &updated
		principal = &updated
	}
	copy := *principal
	copy.WebAuthnUserID = append([]byte(nil), principal.WebAuthnUserID...)
	return &copy, nil
}

func (p *PassportStore) webAuthnCredentials(principalID string) ([]wa.Credential, error) {
	credentials := []wa.Credential{}
	err := p.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(bucketWebAuthnCredentials)).ForEach(func(_, value []byte) error {
			var record storedWebAuthnCredential
			if json.Unmarshal(value, &record) != nil || record.PrincipalID != principalID {
				return nil
			}
			plaintext, err := p.open("webauthn", record.ID, principalID, record.Ciphertext)
			if err != nil {
				return err
			}
			var credential wa.Credential
			if err := json.Unmarshal([]byte(plaintext), &credential); err != nil {
				return err
			}
			credentials = append(credentials, credential)
			return nil
		})
	})
	return credentials, err
}

func (p *PassportStore) webAuthnUser(principalID string) (*passportWebAuthnUser, error) {
	principal, err := p.ensureWebAuthnUserID(principalID)
	if err != nil {
		return nil, err
	}
	credentials, err := p.webAuthnCredentials(principalID)
	if err != nil {
		return nil, err
	}
	return &passportWebAuthnUser{principal: principal, credentials: credentials}, nil
}

func (p *PassportStore) saveWebAuthnCredential(principalID, label string, credential *wa.Credential) error {
	id := base64.RawURLEncoding.EncodeToString(credential.ID)
	encoded, err := json.Marshal(credential)
	if err != nil {
		return err
	}
	ciphertext, err := p.seal("webauthn", id, principalID, string(encoded))
	if err != nil {
		return err
	}
	record := storedWebAuthnCredential{ID: id, PrincipalID: principalID, Label: strings.TrimSpace(label), Ciphertext: ciphertext, CreatedAt: time.Now().UTC()}
	return p.db.Update(func(tx *bbolt.Tx) error {
		if err := putJSON(tx.Bucket([]byte(bucketWebAuthnCredentials)), principalID+"|"+id, &record); err != nil {
			return err
		}
		return p.audit(tx, principalID, "passkey.added", principalID, record.Label)
	})
}

func (p *PassportStore) updateWebAuthnCredential(principalID string, credential *wa.Credential) error {
	id := base64.RawURLEncoding.EncodeToString(credential.ID)
	key := principalID + "|" + id
	var record storedWebAuthnCredential
	if err := p.db.View(func(tx *bbolt.Tx) error {
		value := tx.Bucket([]byte(bucketWebAuthnCredentials)).Get([]byte(key))
		if value == nil {
			return errors.New("passkey not found")
		}
		return json.Unmarshal(value, &record)
	}); err != nil {
		return err
	}
	encoded, err := json.Marshal(credential)
	if err != nil {
		return err
	}
	record.Ciphertext, err = p.seal("webauthn", id, principalID, string(encoded))
	if err != nil {
		return err
	}
	record.LastUsedAt = time.Now().UTC()
	return p.db.Update(func(tx *bbolt.Tx) error { return putJSON(tx.Bucket([]byte(bucketWebAuthnCredentials)), key, &record) })
}

const maxPendingWebAuthnChallenges = 512

func (p *PassportStore) saveWebAuthnChallenge(principalID, purpose string, session *wa.SessionData) (string, error) {
	id, err := secureToken(18)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	record := storedWebAuthnChallenge{ID: id, PrincipalID: principalID, Purpose: purpose, Session: *session, ExpiresAt: now.Add(5 * time.Minute)}
	err = p.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketWebAuthnChallenges))
		cursor := bucket.Cursor()
		live := 0
		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			var existing storedWebAuthnChallenge
			if json.Unmarshal(v, &existing) != nil || !now.Before(existing.ExpiresAt) {
				_ = cursor.Delete()
				continue
			}
			live++
		}
		if live >= maxPendingWebAuthnChallenges {
			return errors.New("too many pending passkey challenges")
		}
		return putJSON(bucket, id, &record)
	})
	return id, err
}

func (p *PassportStore) takeWebAuthnChallenge(id, purpose string) (*storedWebAuthnChallenge, error) {
	var record storedWebAuthnChallenge
	err := p.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketWebAuthnChallenges))
		value := bucket.Get([]byte(id))
		if value == nil {
			return errors.New("passkey challenge unavailable")
		}
		if err := json.Unmarshal(value, &record); err != nil {
			return err
		}
		return bucket.Delete([]byte(id))
	})
	if err != nil || (purpose != "" && record.Purpose != purpose) || time.Now().After(record.ExpiresAt) {
		return nil, errors.New("passkey challenge unavailable")
	}
	return &record, nil
}

func (p *PassportStore) discoverableWebAuthnUser(rawID, userHandle []byte) (wa.User, error) {
	p.mu.RLock()
	principalIDs := make([]string, 0, len(p.principals))
	for id, principal := range p.principals {
		if len(principal.WebAuthnUserID) == len(userHandle) && subtle.ConstantTimeCompare(principal.WebAuthnUserID, userHandle) == 1 {
			principalIDs = append(principalIDs, id)
		}
	}
	p.mu.RUnlock()
	for _, principalID := range principalIDs {
		user, err := p.webAuthnUser(principalID)
		if err != nil {
			continue
		}
		for _, credential := range user.credentials {
			if bytes.Equal(credential.ID, rawID) {
				return user, nil
			}
		}
	}
	return nil, errors.New("passkey not found")
}

func (p *PassportStore) passkeys(principalID string) ([]passkeyView, error) {
	views := []passkeyView{}
	err := p.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(bucketWebAuthnCredentials)).ForEach(func(_, value []byte) error {
			var record storedWebAuthnCredential
			if json.Unmarshal(value, &record) == nil && record.PrincipalID == principalID {
				view := passkeyView{ID: record.ID, Label: record.Label, CreatedAt: record.CreatedAt}
				if !record.LastUsedAt.IsZero() {
					lastUsed := record.LastUsedAt
					view.LastUsedAt = &lastUsed
				}
				views = append(views, view)
			}
			return nil
		})
	})
	return views, err
}

func (p *PassportStore) deletePasskey(principalID, id string) error {
	key := principalID + "|" + id
	return p.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketWebAuthnCredentials))
		value := bucket.Get([]byte(key))
		if value == nil {
			return errors.New("passkey not found")
		}
		var record storedWebAuthnCredential
		if json.Unmarshal(value, &record) != nil || record.PrincipalID != principalID {
			return errors.New("passkey not found")
		}
		if err := bucket.Delete([]byte(key)); err != nil {
			return err
		}
		return p.audit(tx, principalID, "passkey.removed", principalID, record.Label)
	})
}

func (s *passportSignIn) handlePasskeys(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "accounts unavailable")
		return
	}
	noStore(w)
	principal, session := s.passport.authenticate(r)
	if principal == nil || principal.Kind == PrincipalGuest {
		httpwire.RespondJSONError(w, http.StatusForbidden, "member access required")
		return
	}
	if r.URL.Path == "/api/me/passkeys" {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		views, err := s.passport.passkeys(principal.ID)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusInternalServerError, "passkeys unavailable")
			return
		}
		httpwire.RespondJSON(w, views)
		return
	}
	if r.Method != http.MethodDelete || !passportCSRF(r, session) {
		httpwire.RespondJSONError(w, http.StatusForbidden, "csrf validation failed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/me/passkeys/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if err := s.passport.deletePasskey(principal.ID, id); err != nil {
		httpwire.RespondJSONError(w, http.StatusNotFound, "passkey not found")
		return
	}
	httpwire.RespondJSON(w, map[string]bool{"success": true})
}

func (s *passportSignIn) handleWebAuthnRegisterBegin(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "accounts unavailable")
		return
	}
	noStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	principal, session := s.passport.authenticate(r)
	if principal == nil || principal.Kind == PrincipalGuest {
		httpwire.RespondJSONError(w, http.StatusForbidden, "member access required")
		return
	}
	if !passportCSRF(r, session) {
		httpwire.RespondJSONError(w, http.StatusForbidden, "csrf validation failed")
		return
	}
	if !s.allowPasskeyRegistration(principal.ID) {
		httpwire.RespondJSONError(w, http.StatusTooManyRequests, "too many passkey challenges, try again later")
		return
	}
	var input struct {
		Password string `json:"password"`
		Label    string `json:"label"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&input) != nil || !s.passport.verifyPasswordGuarded(principal.PasswordHash, input.Password) {
		httpwire.RespondJSONError(w, http.StatusUnauthorized, "fresh password verification required")
		return
	}
	web, err := s.webAuthnForRequest(r)
	if err != nil {
		httpwire.RespondJSONError(w, 500, err.Error())
		return
	}
	user, err := s.passport.webAuthnUser(principal.ID)
	if err != nil {
		httpwire.RespondJSONError(w, 500, "passkey unavailable")
		return
	}
	creation, data, err := web.BeginRegistration(user, wa.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired))
	if err != nil {
		httpwire.RespondJSONError(w, 500, "passkey unavailable")
		return
	}
	challengeID, err := s.passport.saveWebAuthnChallenge(principal.ID, "register|"+strings.TrimSpace(input.Label), data)
	if err != nil {
		httpwire.RespondJSONError(w, 500, "passkey unavailable")
		return
	}
	httpwire.RespondJSON(w, map[string]any{"challenge_id": challengeID, "options": creation.Response})
}

func (s *passportSignIn) handleWebAuthnRegisterFinish(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "accounts unavailable")
		return
	}
	noStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	principal, session := s.passport.authenticate(r)
	if principal == nil || principal.Kind == PrincipalGuest || !passportCSRF(r, session) {
		httpwire.RespondJSONError(w, http.StatusForbidden, "member access required")
		return
	}
	challenge, err := s.passport.takeWebAuthnChallenge(r.Header.Get("X-WebAuthn-Challenge"), "")
	if err != nil || challenge.PrincipalID != principal.ID || !strings.HasPrefix(challenge.Purpose, "register|") {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "passkey challenge unavailable")
		return
	}
	web, err := s.webAuthnForRequest(r)
	if err != nil {
		httpwire.RespondJSONError(w, 500, "passkey unavailable")
		return
	}
	user, err := s.passport.webAuthnUser(principal.ID)
	if err != nil {
		httpwire.RespondJSONError(w, 500, "passkey unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	credential, err := web.FinishRegistration(user, challenge.Session, r)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "passkey registration failed")
		return
	}
	label := strings.TrimPrefix(challenge.Purpose, "register|")
	if err := s.passport.saveWebAuthnCredential(principal.ID, label, credential); err != nil {
		httpwire.RespondJSONError(w, 500, "passkey store failed")
		return
	}
	httpwire.RespondJSON(w, map[string]any{"success": true})
}

func (s *passportSignIn) handleWebAuthnLoginBegin(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "accounts unavailable")
		return
	}
	noStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ip := clientip.Get(r)
	if s.clients != nil && s.clients.IsBanned(ip) {
		httpwire.RespondJSONError(w, http.StatusTooManyRequests, "too many failed attempts, try again later")
		return
	}
	if !s.allowPasskeyChallenge(ip) {
		httpwire.RespondJSONError(w, http.StatusTooManyRequests, "too many passkey challenges, try again later")
		return
	}
	if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 64<<10)); err != nil {
		httpwire.RespondJSONError(w, http.StatusRequestEntityTooLarge, "passkey request too large")
		return
	}
	web, err := s.webAuthnForRequest(r)
	if err != nil {
		httpwire.RespondJSONError(w, 500, "passkey unavailable")
		return
	}
	assertion, data, err := web.BeginDiscoverableLogin(wa.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		httpwire.RespondJSONError(w, 500, "passkey unavailable")
		return
	}
	challengeID, err := s.passport.saveWebAuthnChallenge("", "login", data)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusTooManyRequests, "too many pending passkey challenges")
		return
	}
	httpwire.RespondJSON(w, map[string]any{"challenge_id": challengeID, "options": assertion.Response})
}

func (s *passportSignIn) handleWebAuthnLoginFinish(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "accounts unavailable")
		return
	}
	noStore(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !sessionRequestFromThisSite(w, r) {
		return
	}
	challenge, err := s.passport.takeWebAuthnChallenge(r.Header.Get("X-WebAuthn-Challenge"), "login")
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "passkey challenge unavailable")
		return
	}
	web, err := s.webAuthnForRequest(r)
	if err != nil {
		httpwire.RespondJSONError(w, 500, "passkey unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	user, credential, err := web.FinishPasskeyLogin(s.passport.discoverableWebAuthnUser, challenge.Session, r)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusUnauthorized, "passkey sign-in failed")
		return
	}
	passportUser, ok := user.(*passportWebAuthnUser)
	if !ok {
		httpwire.RespondJSONError(w, http.StatusUnauthorized, "passkey sign-in failed")
		return
	}
	// Passkey sign-in mirrors password login eligibility: members/operators
	// only, active, and not expired.
	pr := passportUser.principal
	if pr.Kind == PrincipalGuest || pr.Status != PrincipalActive || (pr.ExpiresAt != nil && time.Now().After(*pr.ExpiresAt)) {
		httpwire.RespondJSONError(w, http.StatusUnauthorized, "passkey sign-in failed")
		return
	}
	if err := s.passport.updateWebAuthnCredential(pr.ID, credential); err != nil {
		httpwire.RespondJSONError(w, 500, "passkey store failed")
		return
	}
	token, csrf, err := s.passport.createSession(pr.ID)
	if err != nil {
		httpwire.RespondJSONError(w, 500, "session unavailable")
		return
	}
	setSessionCookies(w, token, csrf)
	httpwire.RespondJSON(w, map[string]any{"principal": publicPrincipal(pr), "csrf": csrf})
}
