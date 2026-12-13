package main

import (
	"time"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/httpwire"
)

func (h *proxyHandler) serveZAIAdmin(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/admin/zai")
	if path == "" {
		path = "/"
	}

	switch {
	case path == "/" && r.Method == http.MethodGet:
		h.handleAPIKeyList(w, r, AccountTypeZAI)
	case path == "/add" && r.Method == http.MethodPost:
		h.handleZAIAdd(w, r)
	case strings.HasSuffix(path, "/remove") && r.Method == http.MethodPost:
		id := strings.TrimPrefix(path, "/")
		id = strings.TrimSuffix(id, "/remove")
		h.handleAPIKeyRemove(w, r, AccountTypeZAI, id)
	default:
		http.NotFound(w, r)
	}
}

func (h *proxyHandler) handleZAIAdd(w http.ResponseWriter, r *http.Request) {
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

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	quota := h.zaiKeyQuota(ctx, apiKey)
	switch quota.verdict {
	case zaiQuotaPlan:
		h.saveZAIKeyAccount(w, r, apiKey, quota.quota.Level)
		return
	case zaiQuotaNoPlan:
		httpwire.RespondJSONError(w, http.StatusBadRequest, quota.message)
		return
	case zaiQuotaRejected:
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid API key (authentication failed)"+quota.reason)
		return
	}

	validationURL := h.cfg.zaiBase.String() + "/v1/messages"
	body := map[string]any{
		"model":      "glm-5.3",
		"max_tokens": 1,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	}
	bodyBytes, _ := json.Marshal(body)

	validReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, validationURL, strings.NewReader(string(bodyBytes)))
	validReq.Header.Set("X-Api-Key", apiKey)
	validReq.Header.Set("Content-Type", "application/json")
	validReq.Header.Set("anthropic-version", claudecode.AnthropicVersion)

	resp, err := h.transport.RoundTrip(validReq)
	if err != nil {
		httpwire.RespondJSONError(w, http.StatusBadGateway, "failed to validate key: "+err.Error())
		return
	}
	responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		httpwire.RespondJSONError(w, http.StatusBadRequest, "invalid API key (authentication failed)"+zaiReasonSuffix(responseBody))
		return
	}
	if zaiErrorCode(responseBody) == zaiNoQuotaCode {
		httpwire.RespondJSONError(w, http.StatusBadRequest, zaiNoQuotaMessage+zaiReasonSuffix(responseBody))
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		httpwire.RespondJSONError(w, http.StatusBadGateway, fmt.Sprintf("Z.ai refused the key check with HTTP %d%s", resp.StatusCode, zaiReasonSuffix(responseBody)))
		return
	}

	h.saveZAIKeyAccount(w, r, apiKey, "")
}

func (h *proxyHandler) saveZAIKeyAccount(w http.ResponseWriter, r *http.Request, apiKey, planLevel string) {
	accountID, err := h.contributions().save(r, AccountTypeZAI, apiKey, ZAIAuthJSON{
		APIKey:    apiKey,
		PlanType:  "coding_plan",
		PlanLevel: strings.ToLower(strings.TrimSpace(planLevel)),
		AddedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		respondPolicyError(w, err)
		return
	}
	httpwire.RespondJSON(w, map[string]any{"success": true, "account_id": accountID})
}

type zaiQuotaVerdict int

const (
	zaiQuotaUnknown zaiQuotaVerdict = iota
	zaiQuotaPlan
	zaiQuotaNoPlan
	zaiQuotaRejected
)

const zaiNoPlanMessage = "the Z.ai key is valid, but it is not a Coding Plan key; pay-as-you-go keys are not accepted"

type zaiKeyQuotaResult struct {
	verdict zaiQuotaVerdict
	quota   zaiQuota
	message string
	reason  string
}

func (h *proxyHandler) zaiKeyQuota(ctx context.Context, apiKey string) zaiKeyQuotaResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, zaiQuotaURL(h.cfg.zaiBase), nil)
	if err != nil {
		return zaiKeyQuotaResult{}
	}
	req.Header.Set("Authorization", apiKey)
	resp, err := h.transport.RoundTrip(req)
	if err != nil {
		return zaiKeyQuotaResult{}
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	reason := zaiReasonSuffix(body)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return zaiKeyQuotaResult{verdict: zaiQuotaRejected, reason: reason}
	case zaiErrorCode(body) == zaiNoQuotaCode:
		return zaiKeyQuotaResult{verdict: zaiQuotaNoPlan, message: zaiNoQuotaMessage + reason}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return zaiKeyQuotaResult{}
	}
	quota, err := parseZAIQuota(body)
	if err != nil {
		return zaiKeyQuotaResult{}
	}
	if !quota.hasPlan() {
		return zaiKeyQuotaResult{verdict: zaiQuotaNoPlan, message: zaiNoPlanMessage}
	}
	return zaiKeyQuotaResult{verdict: zaiQuotaPlan, quota: quota}
}

// zaiNoQuotaCode is the Z.ai refusal for a valid key whose account has
// neither an active Coding Plan nor balance. Z.ai sends it with HTTP 429,
// but retrying cannot help.
const zaiNoQuotaCode = "1113"

const zaiNoQuotaMessage = "the Z.ai key is valid, but its account has no active Coding Plan or balance"

// zaiErrorCode reads the business code of a Z.ai error body, which Z.ai
// sends as a number or a string, under "error" or at the top level.
func zaiErrorCode(body []byte) string {
	var envelope struct {
		Error struct {
			Code json.RawMessage `json:"code"`
		} `json:"error"`
		Code json.RawMessage `json:"code"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	for _, raw := range []json.RawMessage{envelope.Error.Code, envelope.Code} {
		if code := zaiCodeString(raw); code != "" {
			return code
		}
	}
	return ""
}

// zaiCodeString returns a JSON number or string code as text.
func zaiCodeString(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		return number.String()
	}
	return ""
}

// zaiReasonSuffix extracts the reason Z.ai gives in an error body, so a
// refusal says why (no Coding Plan, no balance, unknown model) and not only
// its status code. Z.ai answers in both the Anthropic and its own envelope.
func zaiReasonSuffix(body []byte) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Msg     string `json:"msg"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	reason := strings.TrimSpace(envelope.Error.Message)
	if reason == "" {
		reason = strings.TrimSpace(envelope.Msg)
	}
	if reason == "" {
		reason = strings.TrimSpace(envelope.Message)
	}
	if reason == "" {
		return ""
	}
	if runes := []rune(reason); len(runes) > 200 {
		reason = string(runes[:200]) + "…"
	}
	return ": " + reason
}
