package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"codex-pool-proxy/internal/credstore"
)

const (
	statusJWTSecret     = "6d1e4b8a2f7c9035e1b4a8d2f6c9073e5a1d4b8f2c6e9a037d1b5e8a2f4c6d90"
	statusCredentialKey = "a4c8e2b6d0f3a7c1e5b9d3f7a1c5e9b3d7f1a5c9e3b7d1f5a9c3e7b1d5f9a3c7"
)

func cryptoStatusFixture(t *testing.T) (*config, *bbolt.DB) {
	t.Helper()
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", v2PassportSecret)
	t.Setenv("POOL_CREDENTIAL_KEY", statusCredentialKey)
	t.Setenv("POOL_CREDENTIAL_KEY_VERSION", "")
	t.Setenv("POOL_CREDENTIAL_KEY_PREVIOUS", "")
	t.Setenv("POOL_JWT_SECRET", statusJWTSecret)
	poolDir := t.TempDir()
	key, err := credstore.ParseKey(1, statusCredentialKey)
	if err != nil {
		t.Fatal(err)
	}
	store, err := credstore.NewKeyedStore(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := store.Encode([]byte(`{"access_token":"upstream-secret-token"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(poolDir, "codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(poolDir, "codex", "a.json"), sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(poolDir, "codex", "b.json"), []byte(`{"access_token":"plain-upstream-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "proxy.db")
	current := passportStoreFor(t, v2PassportSecret)
	stranger := passportStoreFor(t, v1PassportSecret)
	seedSealedClients(t, path, map[string]*PassportStore{"good": current, "lost": stranger})
	db, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := legacyTokenWindowStart(db, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	cfg := &config{poolDir: poolDir, storePath: path, adminToken: "9c41e07a2bd8f365", passport: resolvePassportConfig(ConfigFile{})}
	return cfg, db
}

func TestCryptoInventoryReportsStateWithoutSecrets(t *testing.T) {
	cfg, db := cryptoStatusFixture(t)
	inv := buildCryptoInventory(cfg, db, time.Now())
	raw, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{statusJWTSecret, statusCredentialKey, testPassportV2Material, "9c41e07a2bd8f365", "upstream-secret-token", "plain-upstream-token"} {
		if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte(secret[:12])) {
			t.Fatalf("inventory exposes a secret: %s", raw)
		}
	}
	classes := map[string]secretInventory{}
	for _, s := range inv.Secrets {
		classes[s.Name] = s
	}
	if classes["POOL_AUTH_ENCRYPTION_KEY"].Derivation != "hkdf-sha256-v2" || classes["POOL_CREDENTIAL_KEY"].Derivation != "raw-256" || classes["POOL_JWT_SECRET"].Class != "random-256" {
		t.Fatalf("secrets = %+v", inv.Secrets)
	}
	if got := inv.Sealed["client"]; got == nil || got.Opens != 1 || got.Unreadable != 1 {
		t.Fatalf("sealed clients = %+v", got)
	}
	if inv.Credentials == nil || inv.Credentials.Current != 1 || inv.Credentials.Plaintext != 1 {
		t.Fatalf("credentials = %+v", inv.Credentials)
	}
	if !inv.LegacyTokens.Open || inv.LegacyTokens.WindowStartedAt == nil || inv.LegacyTokens.AcceptedUntil == nil {
		t.Fatalf("legacy tokens = %+v", inv.LegacyTokens)
	}
}

func TestCryptoStatusCommandReadsWithoutWriting(t *testing.T) {
	cfg, db := cryptoStatusFixture(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := dbFileBytes(t, cfg.storePath)
	var out bytes.Buffer
	if err := printCryptoStatus(cfg, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, dbFileBytes(t, cfg.storePath)) {
		t.Fatal("crypto status changed the database")
	}
	var inv cryptoInventory
	if err := json.Unmarshal(out.Bytes(), &inv); err != nil || inv.Sealed["client"] == nil {
		t.Fatalf("status output: %v\n%s", err, out.String())
	}

	// With the server holding the database, the command still reports what
	// it can and says where to read the rest.
	running, err := bbolt.Open(cfg.storePath, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()
	out.Reset()
	if err := printCryptoStatus(cfg, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "/api/console/crypto-status") {
		t.Fatalf("locked database not reported:\n%s", out.String())
	}
}

func TestCryptoStatusEndpointIsForOperators(t *testing.T) {
	p, pool, _ := quotaShareFixture(t)
	addSharingPrincipal(t, p, "mia", PrincipalMember, PrincipalActive, "Mia")
	h := &proxyHandler{passport: p, pool: pool, cfg: &config{poolDir: t.TempDir(), passport: resolvePassportConfig(ConfigFile{})}}
	for actor, want := range map[string]int{"alice": 200, "mia": 403} {
		w := httptest.NewRecorder()
		h.handleCryptoStatus(w, passportContributionRequest("GET", "/api/console/crypto-status", sharingSession(t, p, actor), "", nil))
		if w.Code != want {
			t.Errorf("%s: %d %s", actor, w.Code, w.Body.String())
		}
	}
}
