package main

import (
	"time"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"codex-pool-proxy/internal/httpwire"
)

func (h *proxyHandler) serveOpencodeGoAdmin(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/admin/opencode-go")
	if path == "" {
		path = "/"
	}

	switch {
	case path == "/" && r.Method == http.MethodGet:
		h.handleAPIKeyList(w, r, AccountTypeOpencodeGo)
	case path == "/add" && r.Method == http.MethodPost:
		h.handleOpencodeGoAdd(w, r)
	case strings.HasSuffix(path, "/remove") && r.Method == http.MethodPost:
		id := strings.TrimPrefix(path, "/")
		id = strings.TrimSuffix(id, "/remove")
		h.handleAPIKeyRemove(w, r, AccountTypeOpencodeGo, id)
	default:
		http.NotFound(w, r)
	}
}

func (h *proxyHandler) handleOpencodeGoAdd(w http.ResponseWriter, r *http.Request) {
	if !h.checkContributionAttempt(w,r) { return }
	var req struct {
		APIKey string `json:"api_key"`
	}

	if r.Header.Get("Content-Type") == "application/json" {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid json: "+err.Error())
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

	// Validate the key against the free /usage endpoint: 200 proves the key
	// is live, 401/403 means bad key or no Go subscription. No spend.
	validationURL := strings.TrimRight(h.cfg.opencodeGoBase.String(), "/") + "/usage"
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	validReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, validationURL, nil)
	validReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := h.transport.RoundTrip(validReq)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusBadGateway, "failed to validate key: "+err.Error())
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid API key (authentication failed or no Go subscription)")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		httpwire.RespondJSONError(w, http.StatusBadGateway, fmt.Sprintf("key validation returned status %d", resp.StatusCode))
		return
	}

	h.saveAPIKeyAccountFile(w, r, AccountTypeOpencodeGo, "opencode_go", apiKey)
}
