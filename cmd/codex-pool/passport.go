package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.etcd.io/bbolt"
	"golang.org/x/crypto/argon2"

	"codex-pool-proxy/internal/bruteforce"
	"codex-pool-proxy/internal/clientip"
	"codex-pool-proxy/internal/poolid"
	"codex-pool-proxy/internal/secrethash"
	"codex-pool-proxy/internal/secretkey"
)

const (
	bucketPrincipals        = "principals"
	bucketPassportSessions  = "passport_sessions"
	bucketClientCredentials = "client_credentials"
	bucketConfigNonces      = "config_download_nonces"
)

const configDownloadNonceTTL = 10 * time.Minute

type configDownloadNonce struct {
	ClientID    string    `json:"client_id"`
	PrincipalID string    `json:"principal_id"`
	ExpiresAt   time.Time `json:"expires_at"`
}

func (p *PassportStore) revokeClientConfigNonces(clientID string) error {
	return p.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketConfigNonces))
		cursor := bucket.Cursor()
		for k, raw := cursor.First(); k != nil; k, raw = cursor.Next() {
			var existing configDownloadNonce
			if json.Unmarshal(raw, &existing) != nil || existing.ClientID == clientID {
				_ = cursor.Delete()
			}
		}
		return nil
	})
}

func (p *PassportStore) mintConfigDownloadNonce(client *ClientCredential) (string, time.Time, error) {
	nonce, err := secureToken(24)
	if err != nil {
		return "", time.Time{}, err
	}
	expires := time.Now().UTC().Add(configDownloadNonceTTL)
	record := configDownloadNonce{ClientID: client.ID, PrincipalID: client.PrincipalID, ExpiresAt: expires}
	value, err := json.Marshal(record)
	if err != nil {
		return "", time.Time{}, err
	}
	nonceDigest := secrethash.Sum(nonce)
	digest := hex.EncodeToString(nonceDigest[:])
	err = p.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketConfigNonces))
		now := time.Now().UTC()
		cursor := bucket.Cursor()
		for k, raw := cursor.First(); k != nil; k, raw = cursor.Next() {
			var stale configDownloadNonce
			if json.Unmarshal(raw, &stale) != nil || now.After(stale.ExpiresAt) {
				_ = cursor.Delete()
			}
		}
		return bucket.Put([]byte(digest), value)
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return nonce, expires, nil
}

func (p *PassportStore) peekConfigDownloadNonce(nonce string) *ClientCredential {
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return nil
	}
	nonceDigest := secrethash.Sum(nonce)
	digest := hex.EncodeToString(nonceDigest[:])
	var clientID, principalID string
	if p.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket([]byte(bucketConfigNonces)).Get([]byte(digest))
		if raw == nil {
			return nil
		}
		var record configDownloadNonce
		if json.Unmarshal(raw, &record) != nil || time.Now().UTC().After(record.ExpiresAt) {
			return nil
		}
		clientID, principalID = record.ClientID, record.PrincipalID
		return nil
	}) != nil || clientID == "" {
		return nil
	}
	p.mu.RLock()
	stored := p.clients[clientID]
	var client *ClientCredential
	if stored != nil && stored.Status == "active" && stored.PrincipalID == principalID {
		cp := *stored
		client = &cp
	}
	p.mu.RUnlock()
	return client
}

func (p *PassportStore) redeemConfigDownloadNonce(nonce string) *ClientCredential {
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return nil
	}
	nonceDigest := secrethash.Sum(nonce)
	digest := hex.EncodeToString(nonceDigest[:])
	var clientID, principalID string
	if p.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketConfigNonces))
		raw := bucket.Get([]byte(digest))
		if raw == nil {
			return nil
		}
		var record configDownloadNonce
		if json.Unmarshal(raw, &record) != nil || time.Now().UTC().After(record.ExpiresAt) {
			_ = bucket.Delete([]byte(digest))
			return nil
		}
		if err := bucket.Delete([]byte(digest)); err != nil {
			return err
		}
		clientID, principalID = record.ClientID, record.PrincipalID
		return nil
	}) != nil {
		return nil
	}
	if clientID == "" {
		return nil
	}
	p.mu.RLock()
	stored := p.clients[clientID]
	var client *ClientCredential
	if stored != nil && stored.Status == "active" && stored.PrincipalID == principalID {
		cp := *stored
		client = &cp
	}
	p.mu.RUnlock()
	return client
}

type PrincipalKind string
type PrincipalStatus string

const (
	PrincipalOperator  PrincipalKind   = "operator"
	PrincipalMember    PrincipalKind   = "member"
	PrincipalGuest     PrincipalKind   = "guest"
	PrincipalActive    PrincipalStatus = "active"
	PrincipalSuspended PrincipalStatus = "suspended"
)

type Principal struct {
	Policy         ClientPolicy `json:"policy"`
	PolicyRevision uint64       `json:"policy_revision"`
	Budget         PolicyLimits `json:"budget,omitempty"`
	// ContributionBlocked stops a member from adding provider accounts. Members
	// may add their own accounts unless an operator blocks them.
	ContributionBlocked   bool            `json:"contribution_blocked,omitempty"`
	ID                    string          `json:"id"`
	Kind                  PrincipalKind   `json:"kind"`
	Status                PrincipalStatus `json:"status"`
	Note                  string          `json:"note"`
	DisplayName           string          `json:"display_name,omitempty"`
	Username              string          `json:"username,omitempty"`
	Email                 string          `json:"email,omitempty"`
	PasswordHash          string          `json:"password_hash,omitempty"`
	PasswordChangedAt     time.Time       `json:"password_changed_at,omitempty"`
	CredentialsValidAfter time.Time       `json:"credentials_valid_after,omitempty"`
	PlanType              string          `json:"plan_type,omitempty"`
	ExpiresAt             *time.Time      `json:"expires_at,omitempty"`
	CreatedBy             string          `json:"created_by,omitempty"`
	CreatedAt             time.Time       `json:"created_at"`
	LastSeenAt            time.Time       `json:"last_seen_at,omitempty"`
	AvatarUpdatedAt       *time.Time      `json:"avatar_updated_at,omitempty"`
	WebAuthnUserID        []byte          `json:"webauthn_user_id,omitempty"`
	MaxReasoningEffort    string          `json:"max_reasoning_effort,omitempty"`
}

// mayContribute reports whether the principal may add provider accounts:
// every operator, and every member an operator has not blocked.
func (p *Principal) mayContribute() bool {
	return p != nil && (p.Kind == PrincipalOperator || p.Kind == PrincipalMember && !p.ContributionBlocked)
}

type ClientCredential struct {
	ID                 string       `json:"id"`
	PrincipalID        string       `json:"principal_id"`
	Label              string       `json:"label"`
	Purpose            string       `json:"purpose,omitempty"`
	Status             string       `json:"status"`
	ValidAfter         time.Time    `json:"valid_after,omitempty"`
	ExpiresAt          *time.Time   `json:"expires_at,omitempty"`
	DownloadDigest     string       `json:"download_digest"`
	DownloadCiphertext []byte       `json:"download_ciphertext"`
	DownloadToken      string       `json:"-"`
	CreatedAt          time.Time    `json:"created_at"`
	LastSeenAt         time.Time    `json:"last_seen_at,omitempty"`
	Policy             ClientPolicy `json:"policy,omitempty"`
}

type passportSession struct {
	PrincipalID string    `json:"principal_id"`
	ExpiresAt   time.Time `json:"expires_at"`
	CSRFHash    [32]byte  `json:"csrf_hash"`
}

type passportRepository interface {
	View(func(*bbolt.Tx) error) error
	Update(func(*bbolt.Tx) error) error
	Stats() bbolt.Stats
}

type PassportStore struct {
	contributionMu  sync.Mutex
	accountMu       sync.Mutex
	accountInflight map[string]int
	db              passportRepository
	mu              sync.RWMutex
	principals      map[string]*Principal
	clients         map[string]*ClientCredential
	passwordWork    chan struct{}
	aead            cipher.AEAD
	analyticsSalt   string
	policyMu        sync.Mutex
	policyInflight  map[string]int
	policyReserved  map[string]int64
	policyCacheMu   sync.Mutex
	policyCache     *policyCache
	// guestPassMu serializes the member pass cap check with the write that
	// creates or restores a pass.
	guestPassMu sync.Mutex
	// quotaShares attributes account quota windows to grant recipients.
	quotaShares *quotaShareLedger
}

func passportAEAD() (cipher.AEAD, error) {
	return passportAEADForSecret(os.Getenv("POOL_AUTH_ENCRYPTION_KEY"))
}

// passportKeyV2Prefix marks a version 2 Passport key: 256-bit random
// material from which the AES-256-GCM key is derived with HKDF-SHA256. A key
// without the prefix keeps the version 1 derivation (SHA-256 of a fixed label
// and the secret), so records sealed before version 2 stay readable until
// -rotate-passport-key moves them to a version 2 key.
const passportKeyV2Prefix = "v2:"

func passportAEADForSecret(secret string) (cipher.AEAD, error) {
	if secret == "" {
		return nil, errors.New("POOL_AUTH_ENCRYPTION_KEY required")
	}
	var key []byte
	if material, ok := strings.CutPrefix(secret, passportKeyV2Prefix); ok {
		ikm, ok := secretkey.Decode256(material)
		if !ok {
			return nil, fmt.Errorf("POOL_AUTH_ENCRYPTION_KEY: %w", secretkey.ErrNot256)
		}
		derived, err := hkdf.Key(sha256.New, ikm, nil, "codex-pool/passport-seal/v2", 32)
		if err != nil {
			return nil, err
		}
		key = derived
	} else {
		sum := sha256.Sum256([]byte("pool-passport-auth-v1|" + secret))
		key = sum[:]
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func newPassportStore(db passportRepository) (*PassportStore, error) {
	if db == nil {
		return nil, errors.New("passport requires bolt")
	}
	aead, err := passportAEAD()
	if err != nil {
		return nil, err
	}
	return newPassportStoreWithAEAD(db, aead)
}

func newPassportStoreWithAEAD(db passportRepository, aead cipher.AEAD) (*PassportStore, error) {
	p := &PassportStore{db: db, principals: map[string]*Principal{}, clients: map[string]*ClientCredential{}, passwordWork: make(chan struct{}, 4), aead: aead, policyInflight: map[string]int{}, policyReserved: map[string]int64{}, accountInflight: map[string]int{}}
	if err := db.Update(func(tx *bbolt.Tx) error {
		if _, err := tx.CreateBucketIfNotExists([]byte(bucketModelVerifications)); err != nil {
			return err
		}
		for _, n := range []string{bucketAccountGrants, bucketContributionAttempts, bucketAccountResources, bucketPrincipals, bucketPassportSessions, bucketClientCredentials, bucketConfigNonces, bucketPassportAvatars, bucketJoinLinks, bucketJoinLinksByToken, bucketMemberRecoveryLinks, bucketMemberRecoveryLinksByToken, bucketPassportAudit, bucketWebAuthnCredentials, bucketWebAuthnChallenges, bucketPassportPolicyUsage, bruteforce.BanBucket, bucketAccountQuotaLedger} {
			if _, err := tx.CreateBucketIfNotExists([]byte(n)); err != nil {
				return err
			}
		}
		if err := migrateAccountResources(tx); err != nil {
			return err
		}
		if err := initializeAccountGrantIndex(tx); err != nil {
			return err
		}
		joinLinks := tx.Bucket([]byte(bucketJoinLinks))
		joinLinksByToken := tx.Bucket([]byte(bucketJoinLinksByToken))
		if joinLinks != nil && joinLinksByToken != nil {
			// The token index resolves guest passes; a swallowed Put here
			// would boot the server with existing passes unreachable.
			if err := joinLinks.ForEach(func(k, v []byte) error {
				var l JoinLink
				if json.Unmarshal(v, &l) != nil || l.TokenDigest == "" {
					return nil
				}
				if joinLinksByToken.Get([]byte(l.TokenDigest)) == nil {
					return joinLinksByToken.Put([]byte(l.TokenDigest), []byte(l.ID))
				}
				return nil
			}); err != nil {
				return err
			}
		}
		// Backfill the recovery digest index for links written before it
		// existed, so index lookups never miss a live token. The index
		// participates in authentication: backfill errors must fail startup
		// instead of silently breaking redemption for pre-existing links.
		memberLinks := tx.Bucket([]byte(bucketMemberRecoveryLinks))
		memberLinksByToken := tx.Bucket([]byte(bucketMemberRecoveryLinksByToken))
		if memberLinks != nil && memberLinksByToken != nil {
			if err := memberLinks.ForEach(func(k, v []byte) error {
				var l memberRecoveryLink
				if json.Unmarshal(v, &l) != nil || l.TokenDigest == "" {
					return nil
				}
				if memberLinksByToken.Get([]byte(l.TokenDigest)) == nil {
					return memberLinksByToken.Put([]byte(l.TokenDigest), []byte(l.ID))
				}
				return nil
			}); err != nil {
				return err
			}
		}
		state := tx.Bucket([]byte(bucketAnalyticsState))
		if state == nil {
			return errors.New("analytics state bucket missing")
		}
		salt := string(state.Get([]byte("analytics_salt")))
		if salt == "" {
			var err error
			salt, err = secureToken(32)
			if err != nil {
				return err
			}
			if err := state.Put([]byte("analytics_salt"), []byte(salt)); err != nil {
				return err
			}
		}
		p.analyticsSalt = salt
		return nil
	}); err != nil {
		return nil, err
	}
	if err := p.load(); err != nil {
		return nil, err
	}
	if err := p.migratePrincipalPolicyUsage(); err != nil {
		return nil, err
	}
	ledger, err := loadQuotaShareLedger(db, time.Now())
	if err != nil {
		return nil, err
	}
	p.quotaShares = ledger
	return p, nil
}

const legacyRetirementKey = "legacy_credentials_retired"

// retireLegacyCredentials performs the one-shot retirement of the legacy
// pool-user system. Every client whose ID starts with "legacy-" is revoked
// outright by scanning the client bucket — regardless of whether a matching
// pool_users.json entry exists. The file, when present, only imports identity
// metadata for users that do not exist yet. Completion is marked inside the
// same transaction as the revocation, so a failure never leaves the system
// marked as retired, and a later re-added pool_users.json is a no-op.
func (p *PassportStore) retireLegacyCredentials(legacy *PoolUserStore) error {
	alreadyDone := false
	err := p.db.Update(func(tx *bbolt.Tx) error {
		state := tx.Bucket([]byte(bucketAnalyticsState))
		if state == nil {
			return errors.New("analytics state bucket missing")
		}
		if state.Get([]byte(legacyRetirementKey)) != nil {
			alreadyDone = true
			return nil
		}
		cutoff := nextCredentialCutoff(time.Now())
		clients := tx.Bucket([]byte(bucketClientCredentials))
		var legacyIDs []string
		if err := clients.ForEach(func(k, _ []byte) error {
			if strings.HasPrefix(string(k), "legacy-") {
				legacyIDs = append(legacyIDs, string(k))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, id := range legacyIDs {
			var client ClientCredential
			raw := clients.Get([]byte(id))
			if raw == nil || json.Unmarshal(raw, &client) != nil {
				_ = clients.Delete([]byte(id))
				continue
			}
			client.Status = "revoked"
			client.ValidAfter = cutoff
			if err := putJSON(clients, id, &client); err != nil {
				return err
			}
		}
		if legacy != nil {
			principals := tx.Bucket([]byte(bucketPrincipals))
			for _, u := range legacy.List() {
				if principals.Get([]byte(u.ID)) != nil {
					continue
				}
				status := PrincipalActive
				if u.Disabled {
					status = PrincipalSuspended
				}
				pr := Principal{ID: u.ID, Kind: PrincipalGuest, Status: status, Note: "legacy: " + u.Email, Email: u.Email, PlanType: u.PlanType, CreatedAt: u.CreatedAt}
				if err := putJSON(principals, u.ID, &pr); err != nil {
					return err
				}
			}
		}
		if err := state.Put([]byte(legacyRetirementKey), []byte(time.Now().UTC().Format(time.RFC3339))); err != nil {
			return err
		}
		return p.audit(tx, "system", "legacy.credentials_retired", "legacy", strconv.Itoa(len(legacyIDs)))
	})
	if err != nil || alreadyDone {
		return err
	}
	return p.load()
}

func (p *PassportStore) load() error {
	principals := map[string]*Principal{}
	clients := map[string]*ClientCredential{}
	err := p.db.View(func(tx *bbolt.Tx) error {
		if err := tx.Bucket([]byte(bucketPrincipals)).ForEach(func(_, v []byte) error {
			var x Principal
			if err := json.Unmarshal(v, &x); err != nil {
				return err
			}
			principals[x.ID] = &x
			return nil
		}); err != nil {
			return err
		}
		return tx.Bucket([]byte(bucketClientCredentials)).ForEach(func(_, v []byte) error {
			var x ClientCredential
			if err := json.Unmarshal(v, &x); err != nil {
				return err
			}
			clients[x.ID] = &x
			return nil
		})
	})
	if err == nil {
		p.mu.Lock()
		p.principals = principals
		p.clients = clients
		p.mu.Unlock()
	}
	return err
}

func (p *PassportStore) seal(kind, id, principalID, plaintext string) ([]byte, error) {
	nonce := make([]byte, p.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aad := []byte(kind + "|" + id + "|" + principalID)
	return append(nonce, p.aead.Seal(nil, nonce, []byte(plaintext), aad)...), nil
}
func (p *PassportStore) open(kind, id, principalID string, ciphertext []byte) (string, error) {
	if len(ciphertext) < p.aead.NonceSize() {
		return "", errors.New("invalid ciphertext")
	}
	nonce, body := ciphertext[:p.aead.NonceSize()], ciphertext[p.aead.NonceSize():]
	plain, err := p.aead.Open(nil, nonce, body, []byte(kind+"|"+id+"|"+principalID))
	return string(plain), err
}

func secureToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func secureID(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, 3, 64*1024, 4, 32)
	return fmt.Sprintf("$argon2id$v=19$m=65536,t=3,p=4$%s$%s", base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}
func verifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, 3, 64*1024, 4, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// verifyPasswordGuarded routes Argon2 verification through the same bounded
// semaphore as login so public endpoints cannot exhaust CPU and memory with
// parallel password hashes.
func (p *PassportStore) verifyPasswordGuarded(encoded, password string) bool {
	select {
	case p.passwordWork <- struct{}{}:
		defer func() { <-p.passwordWork }()
	default:
		return false
	}
	return verifyPassword(encoded, password)
}

func (p *PassportStore) principal(id string) *Principal {
	p.mu.RLock()
	defer p.mu.RUnlock()
	x := p.principals[id]
	if x == nil {
		return nil
	}
	cp := *x
	return &cp
}

// client returns a copy of the client credential with the given ID, or nil.
func (p *PassportStore) client(id string) *ClientCredential {
	p.mu.RLock()
	defer p.mu.RUnlock()
	x := p.clients[id]
	if x == nil {
		return nil
	}
	cp := *x
	return &cp
}

// clientsOf returns copies of the principal's client credentials.
func (p *PassportStore) clientsOf(principalID string) []*ClientCredential {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*ClientCredential, 0, 4)
	for _, c := range p.clients {
		if c.PrincipalID == principalID {
			cp := *c
			out = append(out, &cp)
		}
	}
	return out
}

// usageIdentities returns every identity usage can be recorded under: each
// principal ID and each principal/client pair.
func (p *PassportStore) usageIdentities() map[string]bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	identities := make(map[string]bool, len(p.principals)+len(p.clients))
	for principalID := range p.principals {
		identities[principalID] = true
	}
	for _, client := range p.clients {
		identities[poolid.Join(client.PrincipalID, client.ID)] = true
	}
	return identities
}

// guestSponsorUnavailable reports whether a guest pass lost its authority
// because the member or operator who issued it is suspended or expired. The
// check runs at authentication time, so reactivating the sponsor restores the
// guests without reviving passes that were suspended individually. Passes
// without a known issuing principal keep their own status as the only gate.
func (p *PassportStore) guestSponsorUnavailable(pr *Principal) bool {
	if pr == nil || pr.Kind != PrincipalGuest || pr.CreatedBy == "" {
		return false
	}
	sponsor := p.principal(pr.CreatedBy)
	if sponsor == nil {
		return false
	}
	return sponsor.Status != PrincipalActive || sponsor.ExpiresAt != nil && time.Now().After(*sponsor.ExpiresAt)
}

func (p *PassportStore) byEmail(email string) *Principal {
	email = strings.ToLower(strings.TrimSpace(email))
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, x := range p.principals {
		if strings.ToLower(x.Email) == email {
			cp := *x
			return &cp
		}
	}
	return nil
}

func (p *PassportStore) markCredentialSeen(principalID, clientID string, now time.Time) {
	now = now.UTC()
	p.mu.RLock()
	principal := p.principals[principalID]
	client := p.clients[clientID]
	recent := principal != nil && client != nil && now.Sub(principal.LastSeenAt) < time.Minute && now.Sub(client.LastSeenAt) < time.Minute
	p.mu.RUnlock()
	if principal == nil || client == nil || recent {
		return
	}

	var persistedPrincipal Principal
	var persistedClient ClientCredential
	if p.db.Update(func(tx *bbolt.Tx) error {
		principalValue := tx.Bucket([]byte(bucketPrincipals)).Get([]byte(principalID))
		clientValue := tx.Bucket([]byte(bucketClientCredentials)).Get([]byte(clientID))
		if principalValue == nil || clientValue == nil || json.Unmarshal(principalValue, &persistedPrincipal) != nil || json.Unmarshal(clientValue, &persistedClient) != nil {
			return errors.New("credential identity unavailable")
		}
		persistedPrincipal.LastSeenAt = now
		persistedClient.LastSeenAt = now
		if err := putJSON(tx.Bucket([]byte(bucketPrincipals)), principalID, &persistedPrincipal); err != nil {
			return err
		}
		return putJSON(tx.Bucket([]byte(bucketClientCredentials)), clientID, &persistedClient)
	}) != nil {
		return
	}
	p.mu.Lock()
	p.principals[principalID] = &persistedPrincipal
	p.clients[clientID] = &persistedClient
	p.mu.Unlock()
}

func (p *PassportStore) byLogin(login string) *Principal {
	login = strings.ToLower(strings.TrimSpace(login))
	if login == "" {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, principal := range p.principals {
		if strings.ToLower(principal.Username) == login || strings.ToLower(principal.Email) == login {
			copy := *principal
			return &copy
		}
	}
	return nil
}

// loginThrottleKey names the account a password attempt targets. Known logins
// map to their principal, so email and username share one counter; unknown
// logins are throttled the same way, so a lockout never reveals which exist.
func (p *PassportStore) loginThrottleKey(login string) string {
	if principal := p.byLogin(login); principal != nil {
		return "principal:" + principal.ID
	}
	return "login:" + strings.ToLower(strings.TrimSpace(login))
}

func (p *PassportStore) createSession(principalID string) (token, csrf string, err error) {
	token, err = secureToken(32)
	if err != nil {
		return
	}
	csrf, err = secureToken(24)
	if err != nil {
		return
	}
	now := time.Now()
	s := passportSession{PrincipalID: principalID, ExpiresAt: now.Add(30 * 24 * time.Hour), CSRFHash: secrethash.Sum(csrf)}
	v, _ := json.Marshal(s)
	h := secrethash.Sum(token)
	err = p.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(bucketPassportSessions))
		cursor := bucket.Cursor()
		for k, raw := cursor.First(); k != nil; k, raw = cursor.Next() {
			var existing passportSession
			if json.Unmarshal(raw, &existing) != nil || !now.Before(existing.ExpiresAt) {
				_ = cursor.Delete()
			}
		}
		return bucket.Put(h[:], v)
	})
	return
}
func (p *PassportStore) renewSession(w http.ResponseWriter, r *http.Request, session *passportSession) {
	if session == nil || time.Until(session.ExpiresAt) > 15*24*time.Hour {
		return
	}
	sessionCookie, err := r.Cookie("pool_session")
	if err != nil {
		return
	}
	csrfCookie, err := r.Cookie("pool_csrf")
	if err != nil || secrethash.Sum(csrfCookie.Value) != session.CSRFHash {
		return
	}
	updated := *session
	updated.ExpiresAt = time.Now().UTC().Add(30 * 24 * time.Hour)
	value, err := json.Marshal(updated)
	if err != nil {
		return
	}
	digest := secrethash.Sum(sessionCookie.Value)
	if p.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket([]byte(bucketPassportSessions)).Put(digest[:], value) }) != nil {
		return
	}
	*session = updated
	setSessionCookies(w, sessionCookie.Value, csrfCookie.Value)
}

func (p *PassportStore) authenticate(r *http.Request) (*Principal, *passportSession) {
	c, err := r.Cookie("pool_session")
	if err != nil {
		return nil, nil
	}
	h := secrethash.Sum(c.Value)
	var s passportSession
	if p.db.View(func(tx *bbolt.Tx) error {
		v := tx.Bucket([]byte(bucketPassportSessions)).Get(h[:])
		if v == nil {
			return errors.New("missing")
		}
		return json.Unmarshal(v, &s)
	}) != nil || time.Now().After(s.ExpiresAt) {
		return nil, nil
	}
	pr := p.principal(s.PrincipalID)
	if pr == nil || pr.Status != PrincipalActive || (pr.ExpiresAt != nil && time.Now().After(*pr.ExpiresAt)) || (pr.Kind == PrincipalOperator && !principalIsUsableOperator(pr)) || p.guestSponsorUnavailable(pr) {
		return nil, nil
	}
	return pr, &s
}
func setSessionCookies(w http.ResponseWriter, token, csrf string) {
	http.SetCookie(w, &http.Cookie{Name: "pool_session", Value: token, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: 30 * 86400})
	http.SetCookie(w, &http.Cookie{Name: "pool_csrf", Value: csrf, Path: "/", Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: 30 * 86400})
}

// errPasswordVerificationBusy reports that every Argon2 slot is in use. It is
// a capacity signal, not evidence of a wrong password.
var errPasswordVerificationBusy = errors.New("password verification busy")

func (p *PassportStore) verifyLogin(email, password string) (*Principal, error) {
	select {
	case p.passwordWork <- struct{}{}:
		defer func() { <-p.passwordWork }()
	default:
		return nil, errPasswordVerificationBusy
	}
	pr := p.byLogin(email)
	encoded := "$argon2id$v=19$m=65536,t=3,p=4$MDAwMDAwMDAwMDAwMDAwMA$XGlzLL5oqnlF1hNkoqRj3uiKgA4+J5l+6bV9rQ"
	if pr != nil {
		encoded = pr.PasswordHash
	}
	ok := verifyPassword(encoded, password)
	if !ok || pr == nil || pr.Kind == PrincipalGuest || pr.Status != PrincipalActive || (pr.ExpiresAt != nil && time.Now().After(*pr.ExpiresAt)) || (pr.Kind == PrincipalOperator && !principalIsUsableOperator(pr)) {
		return nil, errors.New("invalid credentials")
	}
	return pr, nil
}

func (p *PassportStore) login(email, password string) (*Principal, string, string, error) {
	pr, err := p.verifyLogin(email, password)
	if err != nil {
		return nil, "", "", err
	}
	t, c, e := p.createSession(pr.ID)
	return pr, t, c, e
}

func (p *PassportStore) credentialState(identity string) (*Principal, *ClientCredential, bool) {
	principalID, clientID := poolid.Split(identity)
	pr := p.principal(principalID)
	if pr == nil || pr.Status != PrincipalActive || (pr.ExpiresAt != nil && time.Now().After(*pr.ExpiresAt)) || (pr.Kind == PrincipalOperator && !principalIsUsableOperator(pr)) || p.guestSponsorUnavailable(pr) {
		return nil, nil, false
	}
	p.mu.RLock()
	client := p.clients[clientID]
	if client != nil {
		cp := *client
		client = &cp
	}
	p.mu.RUnlock()
	if client == nil || client.PrincipalID != principalID || client.Status != "active" || (client.ExpiresAt != nil && time.Now().After(*client.ExpiresAt)) {
		return nil, nil, false
	}
	return pr, client, true
}

func (p *PassportStore) authorizeCredential(identity string) (string, string, bool) {
	pr, client, ok := p.credentialState(identity)
	if !ok {
		return "", "", false
	}
	return pr.ID, client.ID, true
}

func (p *PassportStore) authorizeIssuedCredential(identity string, issuedAt time.Time) (string, string, bool) {
	pr, client, ok := p.credentialState(identity)
	if !ok || issuedAt.IsZero() {
		return "", "", false
	}
	issuedUnix := issuedAt.Unix()
	if (!pr.CredentialsValidAfter.IsZero() && issuedUnix < pr.CredentialsValidAfter.Unix()) ||
		(!client.ValidAfter.IsZero() && issuedUnix < client.ValidAfter.Unix()) {
		return "", "", false
	}
	return pr.ID, client.ID, true
}

func (p *PassportStore) clientDownloadToken(c *ClientCredential) (string, error) {
	if c.DownloadToken != "" {
		return c.DownloadToken, nil
	}
	return p.open("client", c.ID, c.PrincipalID, c.DownloadCiphertext)
}

func (p *PassportStore) createClient(principalID, label string, expires *time.Time) (*ClientCredential, error) {
	label = strings.TrimSpace(label)
	if label == "" || len([]rune(label)) > 80 {
		return nil, errors.New("label required (max 80 characters)")
	}
	p.mu.RLock()
	n := 0
	for _, c := range p.clients {
		if c.PrincipalID == principalID && c.Status == "active" {
			n++
		}
	}
	p.mu.RUnlock()
	if n >= 20 {
		return nil, errors.New("client credential limit reached")
	}
	idRaw, err := secureID(9)
	if err != nil {
		return nil, err
	}
	dl, err := secureToken(24)
	if err != nil {
		return nil, err
	}
	c := &ClientCredential{ID: idRaw, PrincipalID: principalID, Label: label, Status: "active", ExpiresAt: expires, DownloadToken: dl, CreatedAt: time.Now().UTC()}
	digest := secrethash.Sum(dl)
	c.DownloadDigest = hex.EncodeToString(digest[:])
	sealed, err := p.seal("client", c.ID, c.PrincipalID, dl)
	if err != nil {
		return nil, err
	}
	c.DownloadCiphertext = sealed
	v, _ := json.Marshal(c)
	if err = p.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket([]byte(bucketClientCredentials)).Put([]byte(c.ID), v) }); err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.clients[c.ID] = c
	p.mu.Unlock()
	return c, nil
}

func encodeSequence(n uint64) []byte { var b [8]byte; binary.BigEndian.PutUint64(b[:], n); return b[:] }
func (h *proxyHandler) originHashSalt() string {
	salt := ""
	if h != nil && h.passport != nil && h.passport.analyticsSalt != "" {
		salt = h.passport.analyticsSalt
	} else {
		salt = clientip.HashSalt("")
	}
	var window time.Duration
	if h != nil && h.cfg != nil {
		window = h.cfg.originHashWindow
	}
	return clientip.WindowSalt(salt, window, time.Now())
}

func tokenFingerprint(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:6])
}
