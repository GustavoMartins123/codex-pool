package pooltoken

import (
	"testing"
	"time"
)

func TestSignAndValidateJWT(t *testing.T) {
	secret := "test-secret-key-12345678901234567890"
	claims := map[string]any{
		"exp": time.Now().Add(1 * time.Hour).Unix(),
		"iss": "https://auth.openai.com",
		"sub": "pool|test123",
	}

	token, err := SignJWT(secret, claims)
	if err != nil {
		t.Fatalf("signJWT failed: %v", err)
	}

	// Validate the token
	validated, err := ValidateJWT(secret, token)
	if err != nil {
		t.Fatalf("validatePoolUserJWT failed: %v", err)
	}

	if validated["iss"] != "https://auth.openai.com" {
		t.Errorf("expected iss=https://auth.openai.com, got %v", validated["iss"])
	}
	if validated["sub"] != "pool|test123" {
		t.Errorf("expected sub=pool|test123, got %v", validated["sub"])
	}
}

func TestValidateJWTWrongSecret(t *testing.T) {
	claims := map[string]any{
		"exp": time.Now().Add(1 * time.Hour).Unix(),
		"iss": "https://auth.openai.com",
	}

	token, _ := SignJWT("secret1", claims)
	_, err := ValidateJWT("secret2", token)
	if err == nil {
		t.Error("expected error for wrong secret")
	}
}

func TestValidateExpiredJWT(t *testing.T) {
	secret := "test-secret"
	claims := map[string]any{
		"exp": time.Now().Add(-1 * time.Hour).Unix(), // Expired
		"iss": "https://auth.openai.com",
	}

	token, _ := SignJWT(secret, claims)
	_, err := ValidateJWT(secret, token)
	if err == nil {
		t.Error("expected error for expired token")
	}
}

func TestIsPoolUserToken(t *testing.T) {
	secret := "test-secret-key"
	claims := map[string]any{
		"exp": time.Now().Add(1 * time.Hour).Unix(),
		"iss": "https://auth.openai.com",
		"sub": "pool|abc123",
	}

	token, _ := SignJWT(secret, claims)
	authHeader := "Bearer " + token

	userID, _, isPool := ParseBearer(secret, authHeader)
	if !isPool {
		t.Error("expected isPool=true")
	}
	if userID != "abc123" {
		t.Errorf("expected userID=abc123, got %s", userID)
	}
}

func TestIsPoolUserTokenWrongIssuer(t *testing.T) {
	secret := "test-secret-key"
	claims := map[string]any{
		"exp": time.Now().Add(1 * time.Hour).Unix(),
		"iss": "https://example.com", // Wrong issuer (not https://auth.openai.com)
		"sub": "pool|abc123",
	}

	token, _ := SignJWT(secret, claims)
	authHeader := "Bearer " + token

	_, _, isPool := ParseBearer(secret, authHeader)
	if isPool {
		t.Error("expected isPool=false for wrong issuer")
	}
}
