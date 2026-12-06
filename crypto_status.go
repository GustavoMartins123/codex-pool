package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"go.etcd.io/bbolt"

	"codex-pool-proxy/internal/credstore"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/pooltoken"
	"codex-pool-proxy/internal/secretkey"
)

// cryptoInventory describes the pool's cryptographic state without any
// secret value: what kind of material each secret is, which key versions
// the credential files and sealed records use, and the legacy token window.
// Building it never writes.
type cryptoInventory struct {
	GeneratedAt  time.Time               `json:"generated_at"`
	Secrets      []secretInventory       `json:"secrets"`
	Warnings     []string                `json:"warnings"`
	LegacyTokens legacyTokenInventory    `json:"legacy_tokens"`
	Credentials  *credentialInventory    `json:"credentials,omitempty"`
	Sealed       map[string]*sealedCount `json:"sealed_records,omitempty"`
	// Unavailable names the parts that could not be read, and why.
	Unavailable []string `json:"unavailable,omitempty"`
}

type secretInventory struct {
	Name  string          `json:"name"`
	Class secretkey.Class `json:"class"`
	// Derivation names how the key in use is derived from the secret.
	Derivation string `json:"derivation,omitempty"`
}

type legacyTokenInventory struct {
	WindowStartedAt *time.Time `json:"window_started_at,omitempty"`
	AcceptedUntil   *time.Time `json:"accepted_until,omitempty"`
	Open            bool       `json:"open"`
}

type credentialInventory struct {
	KeyVersion int      `json:"key_version"`
	Checked    int      `json:"checked"`
	Current    int      `json:"current_key"`
	Previous   int      `json:"previous_key"`
	Plaintext  int      `json:"plaintext"`
	Failures   []string `json:"failures,omitempty"`
}

// sealedCount counts one sealed record kind by whether the configured
// Passport key opens it.
type sealedCount struct {
	Opens      int `json:"opens"`
	Unreadable int `json:"unreadable"`
}

func secretInventoryFor(cfg *config) []secretInventory {
	authKey := os.Getenv("POOL_AUTH_ENCRYPTION_KEY")
	authMaterial, authV2 := strings.CutPrefix(authKey, passportKeyV2Prefix)
	authDerivation := "sha256-label-v1"
	if authV2 {
		authDerivation = "hkdf-sha256-v2"
	}
	credentialKey := strings.TrimSpace(os.Getenv("POOL_CREDENTIAL_KEY"))
	credentialDerivation := "sha256-passphrase"
	if _, ok := secretkey.Decode256(credentialKey); ok && len(credentialKey) == 64 {
		credentialDerivation = "raw-256"
	}
	out := []secretInventory{
		{Name: "POOL_JWT_SECRET", Class: secretkey.Classify(cfg.passport.jwtSecret), Derivation: "hkdf-sha256-per-token-kind-v2"},
		{Name: "POOL_AUTH_ENCRYPTION_KEY", Class: secretkey.Classify(authMaterial), Derivation: authDerivation},
		{Name: "POOL_CREDENTIAL_KEY", Class: secretkey.Classify(credentialKey), Derivation: credentialDerivation},
		{Name: "ADMIN_TOKEN", Class: secretkey.Classify(cfg.adminToken)},
		{Name: "MONITORING_METRICS_TOKEN", Class: secretkey.Classify(cfg.metricsToken)},
	}
	for i := range out {
		if out[i].Class == secretkey.Empty {
			out[i].Derivation = ""
		}
	}
	return out
}

// legacyTokenInventoryFor reads the legacy token window without opening
// it: a database that never ran a version 2 server reports no start.
func legacyTokenInventoryFor(tx *bbolt.Tx, raw string, now time.Time) (legacyTokenInventory, error) {
	var out legacyTokenInventory
	b := tx.Bucket([]byte(bucketCryptoState))
	if b == nil {
		return out, nil
	}
	value := b.Get([]byte(legacyTokenWindowStartKey))
	if value == nil {
		return out, nil
	}
	start, err := time.Parse(time.RFC3339, string(value))
	if err != nil {
		return out, err
	}
	out.WindowStartedAt = &start
	until, err := legacyTokensUntil(raw, start)
	if err != nil {
		return out, err
	}
	if !until.IsZero() {
		out.AcceptedUntil = &until
	}
	out.Open = now.Before(until)
	return out, nil
}

// surveySealedRecords counts, per kind, the sealed records the store opens.
func surveySealedRecords(tx *bbolt.Tx, store *PassportStore) map[string]*sealedCount {
	out := map[string]*sealedCount{}
	for _, sealed := range passportSealedKinds {
		count := &sealedCount{}
		out[sealed.kind] = count
		bucket := tx.Bucket([]byte(sealed.bucket))
		if bucket == nil {
			continue
		}
		_ = bucket.ForEach(func(key, value []byte) error {
			var record map[string]json.RawMessage
			var ciphertext []byte
			if json.Unmarshal(value, &record) != nil {
				count.Unreadable++
				return nil
			}
			if raw, ok := record[sealed.field]; ok && string(raw) != "null" {
				if json.Unmarshal(raw, &ciphertext) != nil {
					count.Unreadable++
					return nil
				}
			}
			if len(ciphertext) == 0 {
				return nil
			}
			id, principalID, err := sealed.bind(record)
			if err == nil {
				_, err = store.open(sealed.kind, id, principalID, ciphertext)
			}
			if err != nil {
				count.Unreadable++
			} else {
				count.Opens++
			}
			return nil
		})
	}
	return out
}

func credentialInventoryFor(poolDir string) (*credentialInventory, error) {
	store, err := credstore.KeyedStoreFromEnv()
	if err != nil {
		return nil, err
	}
	stats, err := credstore.Vault{Store: store}.VerifyFiles(poolDir)
	if err != nil {
		return nil, err
	}
	return &credentialInventory{KeyVersion: store.CurrentVersion(), Checked: stats.Checked, Current: stats.Current, Previous: stats.Previous, Plaintext: stats.Plaintext, Failures: stats.Failures}, nil
}

// buildCryptoInventory assembles the inventory. db may be nil when the
// database cannot be opened; the parts that need it are then listed as
// unavailable.
func buildCryptoInventory(cfg *config, db passportRepository, now time.Time) cryptoInventory {
	inv := cryptoInventory{GeneratedAt: now.UTC(), Secrets: secretInventoryFor(cfg), Warnings: secretWarnings(cfg)}
	if inv.Warnings == nil {
		inv.Warnings = []string{}
	}
	if credentials, err := credentialInventoryFor(cfg.poolDir); err != nil {
		inv.Unavailable = append(inv.Unavailable, "credentials: "+err.Error())
	} else {
		inv.Credentials = credentials
	}
	if db == nil {
		inv.Unavailable = append(inv.Unavailable, "database: in use by the running server; read this from GET /api/console/crypto-status instead")
		inv.LegacyTokens.Open = pooltoken.LegacyAccepted(now)
		return inv
	}
	store, storeErr := newPassportAEADStore()
	if err := db.View(func(tx *bbolt.Tx) error {
		legacy, err := legacyTokenInventoryFor(tx, cfg.passport.legacyTokensUntil, now)
		if err != nil {
			inv.Unavailable = append(inv.Unavailable, "legacy token window: "+err.Error())
		}
		inv.LegacyTokens = legacy
		if storeErr == nil {
			inv.Sealed = surveySealedRecords(tx, store)
		}
		return nil
	}); err != nil {
		inv.Unavailable = append(inv.Unavailable, "database: "+err.Error())
	}
	if storeErr != nil {
		inv.Unavailable = append(inv.Unavailable, "sealed records: "+storeErr.Error())
	}
	return inv
}

func newPassportAEADStore() (*PassportStore, error) {
	aead, err := passportAEAD()
	if err != nil {
		return nil, err
	}
	return &PassportStore{aead: aead}, nil
}

// printCryptoStatus writes the inventory for -crypto-status. It opens the
// database read-only and gives up quickly when the server holds it.
func printCryptoStatus(cfg *config, out io.Writer) error {
	var db passportRepository
	bolt, err := bbolt.Open(cfg.storePath, 0o600, &bbolt.Options{ReadOnly: true, Timeout: time.Second})
	switch {
	case err == nil:
		defer bolt.Close()
		db = bolt
	case errors.Is(err, os.ErrNotExist):
	case errors.Is(err, bbolt.ErrTimeout):
	default:
		return fmt.Errorf("open database: %w", err)
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(buildCryptoInventory(cfg, db, time.Now()))
}

// handleCryptoStatus serves the inventory to operators from the running
// server's own database.
func (h *proxyHandler) handleCryptoStatus(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if h.passport == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "passport unavailable")
		return
	}
	if _, _, ok := h.passport.requireOperator(w, r); !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		httpwire.RespondJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	inv := buildCryptoInventory(h.cfg, h.passport.db, time.Now())
	// The running server's sealed-record view uses its own key in memory.
	_ = h.passport.db.View(func(tx *bbolt.Tx) error {
		inv.Sealed = surveySealedRecords(tx, h.passport)
		return nil
	})
	httpwire.RespondJSON(w, inv)
}
