package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex-pool-proxy/internal/credstore"
)

func keyedTestVault(t *testing.T, current credstore.Key, previous *credstore.Key) credstore.Vault {
	t.Helper()
	store, err := credstore.NewKeyedStore(current, previous)
	if err != nil {
		t.Fatal(err)
	}
	return credstore.Vault{Store: store}
}

func plainTestVault() credstore.Vault {
	return credstore.Vault{Store: credstore.PlainStore{}}
}

func hexKey(t *testing.T, version int, char byte) credstore.Key {
	t.Helper()
	key, err := credstore.ParseKey(version, strings.Repeat(string(char), 64))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestLoadPoolDecodesEncryptedCredentials(t *testing.T) {
	poolDir := t.TempDir()
	codexDir := filepath.Join(poolDir, "codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	plaintext := []byte(`{"tokens":{"access_token":"tok-123","account_id":"acct-1"},"email":"a@example.com"}`)

	vault := keyedTestVault(t, hexKey(t, 1, 'b'), nil)
	atRest, err := vault.Store.Encode(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "one.json"), atRest, 0o600); err != nil {
		t.Fatal(err)
	}

	base, _ := url.Parse("https://chatgpt.com/backend-api/codex")
	claudeBase, _ := url.Parse("https://api.anthropic.com")
	geminiBase, _ := url.Parse("https://generativelanguage.googleapis.com")
	registry := NewProviderRegistry(NewCodexProvider(base, base, nil), NewClaudeProvider(claudeBase), NewGeminiProvider(geminiBase, geminiBase))
	accounts, err := loadPool(poolDir, registry, vault)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 {
		t.Fatalf("expected 1 account, got %d", len(accounts))
	}
	if accounts[0].AccessToken != "tok-123" || accounts[0].codex.AccountID != "acct-1" {
		t.Fatalf("account not decoded correctly: %+v", accounts[0])
	}
	otherVault := keyedTestVault(t, hexKey(t, 1, 'c'), nil)
	account := accounts[0]
	account.AccessToken = "updated-token"
	if err := saveAccount(nil, account); err != nil {
		t.Fatal(err)
	}
	assertEncryptedCredentialFile(t, vault, account.File, "updated-token")
	if _, err := otherVault.ReadAccountFile(account.File); err == nil {
		t.Fatal("another application's vault decoded the saved account")
	}
}
