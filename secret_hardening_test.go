package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestValidateSecretStrength(t *testing.T) {
	strong := "3f9a1c7e5b2d8f4061a3c5e7092b4d6f8a1c3e5f7092b4d6e8f0a2c4e6f8b1d3"

	t.Run("strong secrets accepted", func(t *testing.T) {
		t.Setenv("POOL_JWT_SECRET", strong)
		t.Setenv("POOL_AUTH_ENCRYPTION_KEY", strong)
		if err := validateSecretStrength(&config{passport: resolvePassportConfig(ConfigFile{}), adminToken: "9c41e07a2bd8f365"}); err != nil {
			t.Fatalf("strong secrets rejected: %v", err)
		}
	})

	t.Run("weak jwt secret rejected", func(t *testing.T) {
		t.Setenv("POOL_JWT_SECRET", "bigfarts")
		t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "")
		if err := validateSecretStrength(&config{passport: resolvePassportConfig(ConfigFile{})}); err == nil {
			t.Fatal("short POOL_JWT_SECRET must refuse startup")
		}
	})

	t.Run("weak encryption key rejected", func(t *testing.T) {
		t.Setenv("POOL_JWT_SECRET", "")
		t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "short-key")
		if err := validateSecretStrength(&config{passport: resolvePassportConfig(ConfigFile{})}); err == nil {
			t.Fatal("short POOL_AUTH_ENCRYPTION_KEY must refuse startup")
		}
	})

	t.Run("weak admin token rejected", func(t *testing.T) {
		t.Setenv("POOL_JWT_SECRET", "")
		t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "")
		if err := validateSecretStrength(&config{passport: resolvePassportConfig(ConfigFile{}), adminToken: "admin"}); err == nil {
			t.Fatal("short ADMIN_TOKEN must refuse startup")
		}
	})

	t.Run("uniform or placeholder secrets rejected", func(t *testing.T) {
		for _, weak := range []string{strings.Repeat("s", 32), "<openssl-rand-hex-32-output-goes-here>", "changeme-changeme-changeme-changeme"} {
			t.Setenv("POOL_JWT_SECRET", weak)
			t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "")
			err := validateSecretStrength(&config{passport: resolvePassportConfig(ConfigFile{})})
			if err == nil {
				t.Fatalf("weak POOL_JWT_SECRET accepted")
			}
			if strings.Contains(err.Error(), weak[:10]) {
				t.Fatalf("error echoes the secret: %v", err)
			}
		}
	})

	t.Run("version 2 Passport key must be 256-bit material", func(t *testing.T) {
		t.Setenv("POOL_JWT_SECRET", "")
		t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "v2:a-long-passphrase-that-is-not-key-material-at-all")
		if err := validateSecretStrength(&config{passport: resolvePassportConfig(ConfigFile{})}); err == nil {
			t.Fatal("v2 Passport key accepted without 256-bit material")
		}
		t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "v2:"+strong)
		if err := validateSecretStrength(&config{passport: resolvePassportConfig(ConfigFile{})}); err != nil {
			t.Fatalf("v2 Passport key rejected: %v", err)
		}
	})

	t.Run("unset secrets accepted", func(t *testing.T) {
		t.Setenv("POOL_JWT_SECRET", "")
		t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "")
		if err := validateSecretStrength(&config{passport: resolvePassportConfig(ConfigFile{})}); err != nil {
			t.Fatalf("unset secrets rejected: %v", err)
		}
	})
}

// The admin gate must keep working exactly the same with the constant-time
// comparison: matching token passes, mismatched token fails.
func TestAdminTokenComparisonSemantics(t *testing.T) {
	h := &proxyHandler{cfg: &config{adminToken: "operator-break-glass-token"}}

	valid := httptest.NewRequest(http.MethodGet, "/admin/accounts", nil)
	valid.Header.Set("X-Admin-Token", "operator-break-glass-token")
	if !h.checkAdminAuth(httptest.NewRecorder(), valid) {
		t.Fatal("matching admin token was rejected")
	}

	invalid := httptest.NewRequest(http.MethodGet, "/admin/accounts", nil)
	invalid.Header.Set("X-Admin-Token", "operator-break-glass-tokenX")
	if h.checkAdminAuth(httptest.NewRecorder(), invalid) {
		t.Fatal("mismatched admin token was accepted")
	}
}

func TestSecretWarningsNameWeakAndSharedSecretsOnly(t *testing.T) {
	const random = "3f9a1c7e5b2d8f4061a3c5e7092b4d6f8a1c3e5f7092b4d6e8f0a2c4e6f8b1d3"
	otherSum := sha256.Sum256([]byte("other"))
	other := hex.EncodeToString(otherSum[:])
	t.Setenv("POOL_JWT_SECRET", "a-long-passphrase-with-plenty-of-different-letters")
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", random)
	t.Setenv("POOL_CREDENTIAL_KEY", random)
	warnings := strings.Join(secretWarnings(&config{passport: resolvePassportConfig(ConfigFile{})}), "\n")
	for _, want := range []string{"POOL_JWT_SECRET is a passphrase", "POOL_AUTH_ENCRYPTION_KEY uses the version 1 key derivation", "POOL_AUTH_ENCRYPTION_KEY and POOL_CREDENTIAL_KEY share one value"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("missing warning %q in:\n%s", want, warnings)
		}
	}
	for _, secret := range []string{random, "a-long-passphrase"} {
		if strings.Contains(warnings, secret) {
			t.Fatal("warnings include a secret value")
		}
	}

	t.Setenv("POOL_JWT_SECRET", other)
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "v2:"+random)
	t.Setenv("POOL_CREDENTIAL_KEY", "1f2e3d4c5b6a79880f1e2d3c4b5a69788f9e0d1c2b3a49586f7e8d9c0b1a2938")
	if got := secretWarnings(&config{passport: resolvePassportConfig(ConfigFile{})}); len(got) != 0 {
		t.Fatalf("clean configuration warned: %v", got)
	}
}
