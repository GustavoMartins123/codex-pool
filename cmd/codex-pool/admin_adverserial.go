package main

import (
	"time"
	"context"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/httpwire"
)

func (h *proxyHandler) serveAdverserialAdmin(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/admin/adverserial")
	if path == "" {
		path = "/"
	}

	switch {
	case path == "/" && r.Method == http.MethodGet:
		h.handleAPIKeyList(w, r, AccountTypeAdverserial)
	case path == "/add" && r.Method == http.MethodPost:
		h.handleAdverserialAdd(w, r)
	case strings.HasSuffix(path, "/remove") && r.Method == http.MethodPost:
		id := strings.TrimPrefix(path, "/")
		id = strings.TrimSuffix(id, "/remove")
		h.handleAPIKeyRemove(w, r, AccountTypeAdverserial, id)
	default:
		http.NotFound(w, r)
	}
}

func (h *proxyHandler) handleAdverserialAdd(w http.ResponseWriter, r *http.Request) {
	if !h.checkContributionAttempt(w,r) { return }
	var req struct {
		APIKey string `json:"api_key"`
	}

	if r.Header.Get("Content-Type") == "application/json" {
		if err := decodeJSONBody(w, r, formJSONBodyLimit, &req); err != nil {
			httpwire.RespondJSONError(w, jsonBodyStatus(err), "invalid json: "+err.Error())
			return
		}
	} else {
		req.APIKey = r.FormValue("api_key")
	}

	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "api_key is required")
		return
	}

	validationURL := h.cfg.adverserialBase.String() + "/v1/messages"
	body := map[string]any{
		"model":      adverserialCanonicalModel("lordx64/cyberkimi"),
		"max_tokens": 8,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	}
	bodyBytes, _ := json.Marshal(body)

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	validReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, validationURL, bytes.NewReader(bodyBytes))
	validReq.Header.Set("Authorization", "Bearer "+apiKey)
	validReq.Header.Set("Content-Type", "application/json")
	validReq.Header.Set("anthropic-version", claudecode.AnthropicVersion)

	resp, err := h.transport.RoundTrip(validReq)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusBadGateway, "failed to validate key: "+err.Error())
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid API key (authentication failed)")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		httpwire.RespondJSONError(w, http.StatusBadGateway, fmt.Sprintf("key validation returned status %d", resp.StatusCode))
		return
	}

	h.saveAPIKeyAccountFile(w, r, AccountTypeAdverserial, "adverserial", apiKey)
}
