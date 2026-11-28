package credstore

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultMigrationRejectsUnauthenticatedFiles(t *testing.T) {
	good, _ := NewKeyedStore(hexKey(t, 1, 'a'), nil)
	encrypted, err := good.Encode([]byte(`{"api_key":"synthetic"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"wrong_current_key", encrypted},
		{"malformed_envelope", []byte(`{"cpvault":1,"kv":1}`)},
		{"unsupported_format", []byte(`{"cpvault":2,"kv":1,"nonce":"x","ct":"x"}`)},
		{"invalid_json", []byte(`{"cpvault":`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vault := keyedTestVault(t, hexKey(t, 1, 'b'), nil)
			dir := t.TempDir()
			path := filepath.Join(dir, "account.json")
			if err := os.WriteFile(path, tc.raw, 0600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := vault.MigrateFiles(dir); err == nil {
				t.Fatal("unauthenticated file accepted")
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, tc.raw) {
				t.Fatal("rejected file was modified")
			}
		})
	}
}

func TestVaultRuntimeRejectsIntroducedPlaintext(t *testing.T) {
	vault := keyedTestVault(t, hexKey(t, 1, 'a'), nil)
	path := filepath.Join(t.TempDir(), "account.json")
	if err := os.WriteFile(path, []byte(`{"api_key":"synthetic"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.ReadAccountFile(path); err == nil {
		t.Fatal("runtime accepted plaintext")
	}
}

func keyedTestVault(t *testing.T, current Key, previous *Key) Vault {
	t.Helper()
	store, err := NewKeyedStore(current, previous)
	if err != nil {
		t.Fatal(err)
	}
	return Vault{Store: store}
}

func hexKey(t *testing.T, version int, char byte) Key {
	t.Helper()
	key, err := ParseKey(version, strings.Repeat(string(char), 64))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestVaultRoundTripThroughAtomicWrite(t *testing.T) {
	vault := keyedTestVault(t, hexKey(t, 1, 'a'), nil)
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")

	if err := vault.AtomicWriteJSON(path, map[string]any{"api_key": "super-secret"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncrypted(raw) {
		t.Fatalf("file on disk must be an encrypted envelope, got: %s", raw)
	}
	if strings.Contains(string(raw), "super-secret") {
		t.Fatal("plaintext secret leaked to disk")
	}
	back, err := vault.ReadAccountFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(back), "super-secret") {
		t.Fatalf("decoded file lost the secret: %s", back)
	}
}

func TestMigrateAndRollbackCredentialFiles(t *testing.T) {
	poolDir := t.TempDir()
	codexDir := filepath.Join(poolDir, "codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(codexDir, "plain.json")
	if err := os.WriteFile(plain, []byte(`{"api_key":"k1"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// An old-version envelope (kv=1) plus a plaintext file.
	v1 := hexKey(t, 1, 'c')
	v2 := hexKey(t, 2, 'd')
	oldStore, err := NewKeyedStore(v1, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldAtRest, err := oldStore.Encode([]byte(`{"api_key":"k2"}`))
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(codexDir, "old.json")
	if err := os.WriteFile(old, oldAtRest, 0o600); err != nil {
		t.Fatal(err)
	}

	vault := keyedTestVault(t, v2, &v1)
	encrypted, rotated, err := vault.MigrateFiles(poolDir)
	if err != nil {
		t.Fatal(err)
	}
	if encrypted != 1 || rotated != 1 {
		t.Fatalf("migration counts = encrypted %d, rotated %d; want 1 and 1", encrypted, rotated)
	}
	for _, path := range []string{plain, old} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !IsEncrypted(raw) {
			t.Fatalf("%s must be encrypted after migration", path)
		}
		if !strings.Contains(string(raw), `"kv":2`) {
			t.Fatalf("%s must be at key version 2", path)
		}
	}

	// Second run is a no-op.
	encrypted, rotated, err = vault.MigrateFiles(poolDir)
	if err != nil || encrypted != 0 || rotated != 0 {
		t.Fatalf("second migration must be a no-op, got encrypted=%d rotated=%d err=%v", encrypted, rotated, err)
	}

	// Rollback: decrypt everything back to plaintext.
	count, err := vault.DecryptFiles(poolDir)
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("decrypted %d files, want 2", count)
	}
	for _, path := range []string{plain, old} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if IsEncrypted(raw) || !strings.Contains(string(raw), `"api_key"`) {
			t.Fatalf("%s must be plaintext after rollback: %s", path, raw)
		}
	}
}

func TestBuildCredentialStoreFromEnv(t *testing.T) {
	t.Setenv("POOL_CREDENTIAL_KEY", "")
	os.Unsetenv("POOL_CREDENTIAL_KEY")
	store, err := KeyedStoreFromEnv()
	if err == nil || store != nil {
		t.Fatalf("missing encryption key: store=%v, err=%v", store, err)
	}

	t.Setenv("POOL_CREDENTIAL_KEY", strings.Repeat("f", 64))
	t.Setenv("POOL_CREDENTIAL_KEY_VERSION", "3")
	t.Setenv("POOL_CREDENTIAL_KEY_PREVIOUS", strings.Repeat("e", 64))
	store, err = KeyedStoreFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if store.CurrentVersion() != 3 {
		t.Fatalf("current version = %d, want 3", store.CurrentVersion())
	}

	t.Setenv("POOL_CREDENTIAL_KEY", "short")
	if _, err := KeyedStoreFromEnv(); err == nil {
		t.Fatal("weak key material must be rejected")
	}
}
