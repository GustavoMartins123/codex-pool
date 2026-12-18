package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/poolid"
)

func passportClientAsPoolUser(h *proxyHandler, client *ClientCredential) *PoolUser {
	if client == nil {
		return nil
	}
	if dl, err := h.passport.clientDownloadToken(client); err == nil {
		client.DownloadToken = dl
	}
	if client.DownloadToken == "" {
		return nil
	}
	principalID, clientID, ok := h.passport.authorizeCredential(poolid.Join(client.PrincipalID, client.ID))
	if !ok {
		return nil
	}
	pr := h.passport.principal(principalID)
	issuedAt := time.Now().UTC()
	if pr.CredentialsValidAfter.After(issuedAt) {
		issuedAt = pr.CredentialsValidAfter
	}
	if client.ValidAfter.After(issuedAt) {
		issuedAt = client.ValidAfter
	}
	return &PoolUser{ID: poolid.Join(principalID, clientID), Token: client.DownloadToken, Email: pr.Email, PlanType: pr.PlanType, CreatedAt: client.CreatedAt, credentialIssuedAt: issuedAt}
}

// Config download endpoints (no auth - token IS the auth)

func (h *proxyHandler) serveConfigDownload(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if h.passport == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "pool identities not configured")
		return
	}

	path := r.URL.Path
	var configType string
	var token string

	switch {
	case strings.HasPrefix(path, "/config/codex/"):
		configType = "codex"
		token = strings.TrimPrefix(path, "/config/codex/")
	case strings.HasPrefix(path, "/config/gemini/"):
		configType = "gemini"
		token = strings.TrimPrefix(path, "/config/gemini/")
	case strings.HasPrefix(path, "/config/antigravity/"):
		configType = "antigravity"
		token = strings.TrimPrefix(path, "/config/antigravity/")
	case strings.HasPrefix(path, "/config/claude/"):
		configType = "claude"
		token = strings.TrimPrefix(path, "/config/claude/")
	case strings.HasPrefix(path, "/config/pi/"):
		configType = "pi"
		token = strings.TrimPrefix(path, "/config/pi/")
	case strings.HasPrefix(path, "/config/grok/"):
		configType = "grok"
		token = strings.TrimPrefix(path, "/config/grok/")
	default:
		http.NotFound(w, r)
		return
	}

	token = strings.TrimSuffix(token, "/")
	if token == "" {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "token required")
		return
	}
	if !validSetupToken(token) {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid token")
		return
	}
	publicURL, err := h.getEffectivePublicURL(r)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	var user *PoolUser
	if client := h.passport.redeemConfigDownloadNonce(token); client != nil {
		user = passportClientAsPoolUser(h, client)
	}
	if user == nil {
		httpwire.RespondJSONError(w, http.StatusNotFound, "invalid or revoked token")
		return
	}
	if user.Disabled {
		httpwire.RespondJSONError(w, http.StatusForbidden, "user disabled")
		return
	}

	secret := h.passportConfig.jwtSecret
	if secret == "" {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "JWT secret not configured")
		return
	}

	w.Header().Set("Content-Type", "application/json")

	switch configType {
	case "codex":
		auth, err := generateCodexAuth(secret, user)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		json.NewEncoder(w).Encode(auth)
	case "gemini":
		auth, err := generateGeminiAuth(secret, user)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		json.NewEncoder(w).Encode(auth)
	case "antigravity":
		apiKey := generateGeminiAPIKey(secret, user)
		baseURL := strings.TrimRight(publicURL, "/")
		httpwire.RespondJSON(w, map[string]any{
			"api_key":       apiKey,
			"base_url":      baseURL,
			"settings_file": "~/.gemini/antigravity-cli/settings.json",
			"settings":      antigravityGatewaySettings,
			// Gateway mode makes the CLI list the pool's Antigravity catalog
			// instead of its built-in models; the header marks its requests.
			"env": map[string]string{
				"AGY_LLM_GATEWAY_URL":     baseURL,
				"AGY_LLM_GATEWAY_API_KEY": apiKey,
				"AGY_LLM_GATEWAY_HEADERS": antigravityGatewayHeader + ": antigravity",
			},
		})
	case "claude":
		auth, err := generateClaudeAuth(secret, user)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		json.NewEncoder(w).Encode(auth)
	case "pi":
		codexAuth, err := generateCodexAuth(secret, user)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		auth, err := generateClaudeAuth(secret, user)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		codexAccessToken := ""
		if codexAuth.Tokens != nil {
			codexAccessToken = codexAuth.Tokens.AccessToken
		}
		modelsJSON, err := generatePiModelsJSON(h.pool.antigravity, publicURL, codexAccessToken, auth.AccessToken)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Write(modelsJSON)
	case "grok":
		auth, err := generateClaudeAuth(secret, user)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		httpwire.RespondJSON(w, map[string]any{
			"api_key":        auth.AccessToken,
			"base_url":       strings.TrimRight(publicURL, "/") + "/v1",
			"model":          "grok-4.5",
			"api_backend":    "responses",
			"context_window": 500000,
		})
	}
}
