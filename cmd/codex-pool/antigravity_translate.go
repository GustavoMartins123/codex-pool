package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"codex-pool-proxy/internal/errclass"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/jsonvalue"
	"codex-pool-proxy/internal/logredact"
	"codex-pool-proxy/internal/ratelimit"
	"codex-pool-proxy/internal/routing"
	"codex-pool-proxy/internal/wire"
)

// The Antigravity wire contract and translation behavior are adapted from
// router-for-me/CLIProxyAPI at c8803713c972af0076f55933fdeed4db81d72d24.
// CLIProxyAPI is MIT licensed; see THIRD_PARTY_NOTICES.md.

type antigravityPreparedRequest struct {
	Body                 []byte
	Format               wire.RequestFormat
	ClientStream         bool
	PublicModel          string
	UpstreamModel        string
	Operation            string
	TrajectoryID         string
	Tools                wire.ResponsesToolContext
	EstimatedInputTokens int
	Provider             AccountType // upstream account type; empty means Antigravity
}

func (prepared antigravityPreparedRequest) provider() AccountType {
	if prepared.Provider == "" {
		return AccountTypeAntigravity
	}
	return prepared.Provider
}

func shouldRouteAntigravityModel(rt *antigravityRuntime, model string) bool {
	model = strings.TrimSpace(model)
	if strings.HasPrefix(model, "antigravity/") {
		return true
	}
	for _, provider := range []AccountType{AccountTypeCodex, AccountTypeClaude, AccountTypeKimi, AccountTypeMinimax, AccountTypeZAI, AccountTypeXiaomi, AccountTypeAdverserial} {
		if _, ok := modelForProvider(provider, model); ok {
			return false
		}
	}
	if isGrokModel(model) {
		return false
	}
	return isAntigravityModel(rt, model)
}

// routesToAntigravity reports whether a request for model belongs to the
// Antigravity accounts. An Antigravity CLI in gateway mode names the models
// of its catalog bare, so claude-opus-5-5 would otherwise take the Claude
// provider's model route.
func (h *proxyHandler) routesToAntigravity(r *http.Request, model string) bool {
	if isAntigravityGatewayRequest(r) && h.pool != nil {
		return isAntigravityModel(h.pool.antigravity, model)
	}
	return shouldRouteAntigravityModel(h.pool.antigravity, model)
}

// antigravityTieredModel maps a client's model id to the Antigravity catalog
// id. The Antigravity CLI sends the base model with the tier as a thinking
// level (gemini-4-neon plus thinkingLevel XHIGH for gemini-4-neon-xhigh) and
// names preview builds (gemini-3.1-flash-lite-preview for
// gemini-3.1-flash-lite). Without the mapping the id is not an Antigravity
// model and the request falls through to a provider with no accounts. Models
// already in the catalog, or with no known variant, are returned unchanged.
func antigravityTieredModel(rt *antigravityRuntime, model string, body []byte) string {
	model = strings.TrimSpace(model)
	if model == "" || rt == nil || rt.models == nil || isAntigravityModel(rt, model) {
		return model
	}
	// Gemini SDK clients also name preview builds, such as the Antigravity
	// CLI's safety monitors asking for gemini-3.1-flash-lite-preview while the
	// catalog lists gemini-3.1-flash-lite. A tiered id is preferred so the
	// requested thinking level is kept.
	bases := []string{model}
	if base := strings.TrimSuffix(model, "-preview"); base != model && base != "" {
		bases = append(bases, base)
	}
	level := strings.ToLower(geminiThinkingLevel(body))
	var candidates []string
	for _, base := range bases {
		if level != "" {
			candidates = append(candidates, base+"-"+level)
		}
	}
	candidates = append(candidates, bases[1:]...)
	for _, candidate := range candidates {
		if isAntigravityModel(rt, candidate) {
			return candidate
		}
	}
	return model
}

// geminiThinkingLevel reads generationConfig.thinkingConfig.thinkingLevel from
// a raw generateContent body or the Code Assist {request:{...}} envelope.
func geminiThinkingLevel(body []byte) string {
	var root map[string]any
	if len(body) == 0 || json.Unmarshal(body, &root) != nil {
		return ""
	}
	for _, request := range []map[string]any{root, jsonvalue.Map(root["request"]), jsonvalue.Map(root["generateContentRequest"])} {
		if request == nil {
			continue
		}
		for _, configKey := range []string{"generationConfig", "generation_config"} {
			config := jsonvalue.Map(request[configKey])
			for _, thinkingKey := range []string{"thinkingConfig", "thinking_config"} {
				thinking := jsonvalue.Map(config[thinkingKey])
				if level := strings.TrimSpace(jsonvalue.FirstString(thinking, "thinkingLevel", "thinking_level")); level != "" {
					return level
				}
			}
		}
	}
	return ""
}

func antigravityModelFromGeminiPath(path string) string {
	marker := "/v1beta/models/"
	index := strings.Index(path, marker)
	if index < 0 {
		return ""
	}
	model := path[index+len(marker):]
	if colon := strings.IndexByte(model, ':'); colon >= 0 {
		model = model[:colon]
	}
	return strings.TrimSpace(model)
}

func prepareAntigravityRequest(rt *antigravityRuntime, path string, body []byte, requestedModel, projectID, conversationID string) (antigravityPreparedRequest, error) {
	publicModel := strings.TrimSpace(requestedModel)
	if publicModel == "" {
		publicModel = antigravityModelFromGeminiPath(path)
	}
	if publicModel == "" {
		return antigravityPreparedRequest{}, errors.New("Antigravity model is required")
	}
	upstreamModel := antigravityCanonicalModel(rt, publicModel)
	if strings.HasSuffix(path, ":countTokens") {
		return prepareAntigravityCountTokens(path, body, publicModel, upstreamModel)
	}
	if strings.TrimSpace(projectID) == "" {
		return antigravityPreparedRequest{}, errors.New("Antigravity project ID is required")
	}
	var trajectoryID, checkpointModel string
	prepared, err := prepareGeminiNativeRequest(path, body, publicModel, upstreamModel, conversationID, func(gemini map[string]any) map[string]any {
		if antigravityTitleRequest(gemini) {
			checkpointModel = antigravityCheckpointModel(rt, upstreamModel)
			return antigravityCheckpointEnvelope(rt, gemini, checkpointModel, projectID)
		}
		lowerModel := strings.ToLower(upstreamModel)
		requestType := "agent"
		if strings.Contains(lowerModel, "image") {
			requestType = "image_gen"
		}
		// Agent calls carry the catalog's generation settings, as the CLI
		// sends them. Image generation, and a model without catalog values,
		// keep the client's limit, clamped to the model's.
		if requestType != "agent" || !applyAntigravityCatalogGeneration(gemini, rt.modelMaxOutputTokens(upstreamModel), rt.modelThinkingLevel(upstreamModel)) {
			normalizeAntigravityMaxOutputTokens(rt, upstreamModel, gemini)
		}
		nowMS := time.Now().UnixMilli()
		var requestID string
		if requestType == "image_gen" {
			requestID = fmt.Sprintf("image_gen/%d/%s/12", nowMS, uuid.NewString())
		} else {
			sessionID := strings.TrimSpace(jsonvalue.String(gemini["sessionId"]))
			cascadeID := antigravityDerivedUUID("cascade", sessionID)
			trajectoryID = antigravityDerivedUUID("trajectory", sessionID)
			requestID = fmt.Sprintf("agent/%s/%d/%s/0", cascadeID, nowMS, trajectoryID)
			usedClaude := strings.Contains(lowerModel, "claude")
			usedNonGemini := !strings.HasPrefix(lowerModel, "gemini")
			labels := map[string]any{
				"cascade_id":               cascadeID,
				"root_cascade_id":          cascadeID,
				"trajectory_id":            trajectoryID,
				"trajectory_source":        "CORTEX_TRAJECTORY_SOURCE_CLI",
				"used_claude":              strconv.FormatBool(usedClaude),
				"used_claude_conservative": strconv.FormatBool(usedClaude),
				"used_non_gemini_model":    strconv.FormatBool(usedNonGemini),
			}
			if modelEnum := rt.modelEnum(upstreamModel); modelEnum != "" {
				labels["model_enum"] = modelEnum
			}
			gemini["labels"] = labels
			keepAntigravityAgentRequestFields(gemini)
		}
		envelope := map[string]any{
			"model": upstreamModel, "userAgent": "antigravity", "requestType": requestType,
			"project": projectID, "requestId": requestID, "request": gemini,
		}
		applyAntigravityTrajectory(envelope, time.UnixMilli(nowMS), 0)
		return envelope
	})
	if err != nil {
		return antigravityPreparedRequest{}, err
	}
	prepared.TrajectoryID = trajectoryID
	if checkpointModel != "" {
		prepared.UpstreamModel = checkpointModel
	}
	return prepared, nil
}

// antigravityCheckpointTitleModel is where the official CLI sends its
// conversation titles: the model of its flash-lite experience.
const antigravityCheckpointTitleModel = "gemini-3.5-flash-lite"

// antigravityTitleRequest recognizes agy's conversation title call: one user
// turn, no tools, under the title generator instruction.
func antigravityTitleRequest(gemini map[string]any) bool {
	if len(jsonvalue.Slice(gemini["contents"])) != 1 || gemini["tools"] != nil {
		return false
	}
	for _, rawPart := range jsonvalue.Slice(jsonvalue.Map(gemini["systemInstruction"])["parts"]) {
		if text := strings.TrimSpace(jsonvalue.String(jsonvalue.Map(rawPart)["text"])); text != "" {
			return strings.HasPrefix(text, "You are a conversation title generator.")
		}
	}
	return false
}

// antigravityCheckpointModel is the CLI's title model when the catalog lists
// it, and otherwise the model the client asked for.
func antigravityCheckpointModel(rt *antigravityRuntime, requested string) string {
	if rt != nil && rt.models != nil && isAntigravityModel(rt, antigravityCheckpointTitleModel) {
		return antigravityCheckpointTitleModel
	}
	return requested
}

// antigravityCheckpointEnvelope sends a title call the way the official CLI
// does: requestType "checkpoint" with a random checkpoint/<uuid> request id,
// no trajectory labels, tools or output limit, and a LOW thinking level unless
// the catalog names another one for the model.
func antigravityCheckpointEnvelope(rt *antigravityRuntime, gemini map[string]any, model, projectID string) map[string]any {
	level := rt.modelThinkingLevel(model)
	if level <= 0 {
		level = 1
	}
	request := map[string]any{
		"contents":         gemini["contents"],
		"generationConfig": map[string]any{"thinkingConfig": map[string]any{"includeThoughts": true, "thinkingLevel": antigravityWireThinkingLevel(level)}},
		"sessionId":        gemini["sessionId"],
	}
	if system := jsonvalue.Map(gemini["systemInstruction"]); system != nil {
		system["role"] = "user"
		request["systemInstruction"] = system
	}
	return map[string]any{
		"model": model, "userAgent": "antigravity", "requestType": "checkpoint",
		"project": projectID, "requestId": "checkpoint/" + uuid.NewString(), "request": request,
	}
}

func antigravityIntValue(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v < -1e15 || v > 1e15 {
			return 0, false
		}
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

// normalizeAntigravityMaxOutputTokens keeps generationConfig.maxOutputTokens
// aligned with the official Antigravity CLI, while clamping to the catalog
// model's reported output limit and dropping non-positive or thinkingBudget-
// conflicting values that Google's Code Assist API rejects with HTTP 400.
func normalizeAntigravityMaxOutputTokens(rt *antigravityRuntime, upstreamModel string, gemini map[string]any) {
	generationConfig := jsonvalue.Map(gemini["generationConfig"])
	if generationConfig == nil {
		return
	}
	rawMax, exists := generationConfig["maxOutputTokens"]
	if !exists {
		return
	}
	maxOut, ok := antigravityIntValue(rawMax)
	if !ok || maxOut <= 0 {
		delete(generationConfig, "maxOutputTokens")
		return
	}
	if limit := rt.modelMaxOutputTokens(upstreamModel); limit > 0 && maxOut > limit {
		maxOut = limit
		generationConfig["maxOutputTokens"] = maxOut
	}
	if !strings.Contains(strings.ToLower(upstreamModel), "claude") {
		if thinking := jsonvalue.Map(generationConfig["thinkingConfig"]); thinking != nil {
			rawBudget, hasBudget := thinking["thinkingBudget"]
			if !hasBudget {
				rawBudget = thinking["thinking_budget"]
			}
			if budget, ok := antigravityIntValue(rawBudget); ok && budget > 0 && maxOut <= budget {
				delete(generationConfig, "maxOutputTokens")
			}
		}
	}
}

// applyAntigravityCatalogGeneration replaces the client's generation settings
// with the two the official CLI sends, both taken from the model's
// fetchAvailableModels entry: maxOutputTokens (262144 for Gemini 4, 128000
// for Claude) and a thinkingConfig of includeThoughts plus the catalog
// thinkingLevel. agy sends nothing else there, whatever the user or a
// --json-schema asked for: no temperature, topP, topK, stop sequences or
// response schema. It reports false, changing nothing, when the catalog has
// neither value for the model.
func applyAntigravityCatalogGeneration(gemini map[string]any, maxOutputTokens, level int) bool {
	if maxOutputTokens <= 0 && level <= 0 {
		return false
	}
	config := make(map[string]any, 2)
	if maxOutputTokens > 0 {
		config["maxOutputTokens"] = maxOutputTokens
	}
	if level > 0 {
		config["thinkingConfig"] = map[string]any{"includeThoughts": true, "thinkingLevel": antigravityWireThinkingLevel(level)}
	}
	gemini["generationConfig"] = config
	return true
}

// antigravityAgentRequestFields are the request fields the official CLI sends
// on an agent generate call.
var antigravityAgentRequestFields = map[string]bool{
	"contents": true, "generationConfig": true, "labels": true,
	"sessionId": true, "systemInstruction": true, "tools": true,
}

// keepAntigravityAgentRequestFields trims an agent request to the CLI's
// fields, dropping toolConfig, safetySettings, cachedContent and anything else
// a client sent, and gives the system instruction the CLI's "user" role. The
// CLI never sends a toolConfig, so function calling runs in Gemini's default
// AUTO mode even when a client asks to force a call.
func keepAntigravityAgentRequestFields(gemini map[string]any) {
	for key := range gemini {
		if !antigravityAgentRequestFields[key] {
			delete(gemini, key)
		}
	}
	if system := jsonvalue.Map(gemini["systemInstruction"]); system != nil {
		system["role"] = "user"
	}
}

// antigravityWireThinkingLevel encodes a catalog thinking level the way the
// CLI's protobuf JSON does: levels its enum names travel as names, others
// (the extra-high tiers' 100) as numbers. Captured from agy 1.5.27:
// gemini-4-carbon-low sends "LOW", gemini-4-neon-medium "MEDIUM",
// gemini-4-hydrogen-high "HIGH" and gemini-4-neon-xhigh 100.
func antigravityWireThinkingLevel(level int) any {
	switch level {
	case 1:
		return "LOW"
	case 2:
		return "MEDIUM"
	case 3:
		return "HIGH"
	default:
		return level
	}
}

// Code Assist counts the supplied contents verbatim. Generation adds a
// session ID and can rewrite tool turns, both of which change this request.
func prepareAntigravityCountTokens(path string, body []byte, publicModel, upstreamModel string) (antigravityPreparedRequest, error) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return antigravityPreparedRequest{}, fmt.Errorf("invalid countTokens request: %w", err)
	}
	var nested json.RawMessage
	if path == "/v1internal:countTokens" {
		nested = request["request"]
		if nested == nil {
			return antigravityPreparedRequest{}, errors.New("countTokens requires request")
		}
	} else if nested = request["generateContentRequest"]; nested != nil && request["contents"] != nil {
		return antigravityPreparedRequest{}, errors.New("countTokens accepts either contents or generateContentRequest")
	}
	if nested != nil {
		request = nil
		if err := json.Unmarshal(nested, &request); err != nil {
			return antigravityPreparedRequest{}, fmt.Errorf("invalid nested countTokens request: %w", err)
		}
	}
	if len(request["contents"]) == 0 {
		return antigravityPreparedRequest{}, errors.New("countTokens requires contents")
	}
	request["model"], _ = json.Marshal("models/" + upstreamModel)
	encoded, err := json.Marshal(map[string]any{"request": request})
	return antigravityPreparedRequest{Body: encoded, Format: wire.FormatGemini, PublicModel: publicModel, UpstreamModel: upstreamModel, Operation: "countTokens"}, err
}

// prepareGeminiNativeRequest translates a client request (Gemini, Chat
// Completions, Anthropic Messages or Responses) into a native Gemini
// generateContent request. envelope wraps it the way the upstream expects; the
// wrapped body keeps "model" and "request" so the signature replay cache can
// scope it.
func prepareGeminiNativeRequest(path string, body []byte, publicModel, upstreamModel, conversationID string, envelope func(map[string]any) map[string]any) (antigravityPreparedRequest, error) {
	format := wire.FormatGemini
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		format = wire.FormatClaude
	case isAntigravityResponsesPath(path):
		format = wire.FormatResponses
	case strings.HasPrefix(path, "/v1/chat/completions"):
		format = wire.FormatOpenAI
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return antigravityPreparedRequest{}, fmt.Errorf("invalid JSON request: %w", err)
	}
	clientStream, _ := root["stream"].(bool)
	operation := "streamGenerateContent"
	if strings.Contains(path, "countTokens") {
		operation = "countTokens"
		clientStream = false
	}
	if format == wire.FormatGemini {
		clientStream = strings.Contains(path, "streamGenerateContent") || strings.HasPrefix(path, "/v1internal:") || clientStream
	}
	gemini, tools, err := wire.ClientRequestToGemini(root, format, upstreamModel)
	if err != nil {
		return antigravityPreparedRequest{}, err
	}
	gemini["sessionId"] = antigravityFormatSessionID(conversationID, gemini)
	encoded, err := json.Marshal(envelope(gemini))
	return antigravityPreparedRequest{Body: encoded, Format: format, ClientStream: clientStream, PublicModel: publicModel, UpstreamModel: upstreamModel, Operation: operation, Tools: tools}, err
}

func antigravitySessionID(request map[string]any) string {
	seed := firstGeminiUserText(request)
	if seed == "" {
		seed = uuid.NewString()
	}
	return antigravitySessionIDFromSeed(seed)
}

// firstGeminiUserText returns the first text part of the first user turn. It
// stays the same for every turn of one conversation, which is why it seeds the
// upstream session and the derived conversation id.
func firstGeminiUserText(request map[string]any) string {
	contents, _ := request["contents"].([]any)
	for _, content := range contents {
		entry, _ := content.(map[string]any)
		if entry["role"] != "user" {
			continue
		}
		parts, _ := entry["parts"].([]any)
		for _, part := range parts {
			if text, _ := jsonvalue.Map(part)["text"].(string); text != "" {
				return text
			}
		}
	}
	return ""
}

// derivedGeminiConversationID gives native Gemini requests that carry no
// conversation id one derived from the caller and the first user turn. Gemini
// SDK clients such as the Antigravity CLI send no session id in the body or
// headers, so without it every turn picked a new account. The upstream session
// id is already seeded from the same first turn, so this scopes account
// pinning, context handoff and signature replay no wider than before.
func derivedGeminiConversationID(path, userID string, object map[string]any) string {
	if !strings.Contains(path, "/v1beta/models/") && !strings.HasPrefix(path, "/v1internal:") {
		return ""
	}
	request := object
	if inner := jsonvalue.Map(object["request"]); inner != nil {
		if _, ok := inner["contents"]; ok {
			request = inner
		}
	}
	seed := firstGeminiUserText(request)
	if seed == "" {
		return ""
	}
	if antigravityOneShotRequest(antigravityModelFromGeminiPath(path), seed, request) {
		return ""
	}
	sum := sha256.Sum256([]byte(userID + "\x00" + seed))
	return "gemini-first-turn:" + hex.EncodeToString(sum[:16])
}

// antigravityOneShotRequest recognizes agy's background calls that are not
// conversations: each is a single user turn without tools that carries
// everything it needs, so it gets no conversation id and therefore no pins,
// handoff state or signature replay.
//   - Monitor evaluations send a changing trajectory each time, with no system
//     instruction.
//   - Conversation titles send the user's first message under a fixed title
//     generator instruction. Without this, every new agy conversation also
//     opened a second conversation for its title, with two pins of its own.
func antigravityOneShotRequest(model, seed string, request map[string]any) bool {
	if len(jsonvalue.Slice(request["contents"])) != 1 || request["tools"] != nil {
		return false
	}
	system := jsonvalue.Map(request["systemInstruction"])
	if system == nil {
		system = jsonvalue.Map(request["system_instruction"])
	}
	if system == nil {
		return model == "gemini-4-hydrogen-sonar" || (model == "gemini-3.1-flash-lite-preview" && strings.HasPrefix(seed, "You are a safety and security rater overseeing Jetski,"))
	}
	for _, rawPart := range jsonvalue.Slice(system["parts"]) {
		if text := strings.TrimSpace(jsonvalue.String(jsonvalue.Map(rawPart)["text"])); text != "" {
			return strings.HasPrefix(text, "You are a conversation title generator.")
		}
	}
	return false
}

func antigravityDerivedUUID(namespace, seed string) string {
	if strings.TrimSpace(seed) == "" {
		return uuid.NewString()
	}
	sum := sha256.Sum256([]byte(namespace + "\x00" + seed))
	var raw [16]byte
	copy(raw[:], sum[:16])
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	id, err := uuid.FromBytes(raw[:])
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}

// isAntigravitySessionID accepts the CLI's session ids: a non-zero signed
// 64-bit decimal. The CLI draws them at random, so about half are negative.
func isAntigravitySessionID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "+") {
		return false
	}
	val, err := strconv.ParseInt(id, 10, 64)
	return err == nil && val != 0
}

// antigravitySessionIDFromSeed derives a stable session id spread over the
// whole signed 64-bit range, like the CLI's random ones.
func antigravitySessionIDFromSeed(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	value := int64(binary.BigEndian.Uint64(sum[:8]))
	if value == 0 {
		value = 1
	}
	return strconv.FormatInt(value, 10)
}

func antigravityFormatSessionID(conversationID string, request map[string]any) string {
	conversationID = strings.TrimSpace(conversationID)
	if isAntigravitySessionID(conversationID) {
		return conversationID
	}
	if conversationID != "" {
		return antigravitySessionIDFromSeed(conversationID)
	}
	return antigravitySessionID(request)
}

func cloneAnyMap(input map[string]any) map[string]any {
	result := make(map[string]any, len(input))
	for key, value := range input {
		result[key] = value
	}
	return result
}

func (h *proxyHandler) handleAntigravityProxy(w http.ResponseWriter, r *http.Request, body []byte, requestedModel, conversationID, userID, originID, clientIP, reqID string, routingProfile RoutingProfile) bool {
	if !h.routesToAntigravity(r, requestedModel) {
		return false
	}
	canonical := antigravityCanonicalModel(h.pool.antigravity, requestedModel)
	provider, _ := h.registry.ForType(AccountTypeAntigravity).(*AntigravityProvider)
	if provider == nil {
		httpwire.RespondJSONError(w, http.StatusServiceUnavailable, "Antigravity provider is not configured")
		return true
	}
	exclude := make(map[string]bool)
	var lastError error
	var lastRateLimitBody []byte
	var lastRateLimitUntil time.Time
	// The last account-specific failure (unrecoverable 401, 5xx) is relayed
	// when every account fails, instead of a generic capacity error.
	var lastFailureStatus int
	var lastFailureBody []byte
	serverFailures := 0
	attempts := h.cfg.maxAttempts
	if attempts < 1 {
		attempts = 1
	}
	if accountCount := h.pool.countByType(AccountTypeAntigravity); accountCount > attempts {
		attempts = accountCount
	}
	contextCompactionRetry := false
	governed, r := h.beginGovernedAttempts(r, userID, conversationID, canonical)
	defer governed.finish()
	for attempt := 0; attempt < attempts; attempt++ {
		selection := h.pool.selectRoute(routing.Request{
			Mode: routing.MatchModelFamily, Provider: string(AccountTypeAntigravity),
			UserID: userID, ConversationID: conversationID, Exclude: exclude,
			Model: canonical, ClientIP: clientIP, Profile: string(routingProfile), Trace: true,
		})
		account := selection.Account
		if account == nil {
			if selection.Err != nil {
				respondPolicyError(w, selection.Err)
				return true
			}
			if err := h.checkAccountRoutingAccess(userID, AccountTypeAntigravity, canonical); err != nil {
				respondPolicyError(w, err)
				return true
			}
			break
		}
		primaryReason := "quota_headroom"
		if len(selection.Reasons) > 0 {
			primaryReason = selection.Reasons[len(selection.Reasons)-1]
		}
		trace := &RouteTrace{
			RequestID:      reqID,
			Transition:     h.transitionForTrace(userID, conversationID, AccountTypeAntigravity, w.Header()),
			Timestamp:      time.Now().UTC(),
			Policy:         selection.Policy,
			Selected:       RouteTarget{Provider: "antigravity", Model: canonical},
			Score:          selection.Score,
			Reasons:        selection.Reasons,
			Alternatives:   selection.Alternatives,
			AccountID:      account.ID,
			ScoreBreakdown: selection.Breakdown,
			ClientIP:       clientIP,
			UserID:         userID,
			Attempts:       attempt + 1,
		}
		h.routeTraces.Record(trace)
		setPoolRouteHeaders(w.Header(), "antigravity", canonical, selection.Policy, primaryReason, attempt+1, reqID)
		exclude[account.ID] = true
		if !h.cfg.disableRefresh && accountNeedsRefresh(account) {
			if err := h.refresher().refresh(r.Context(), account); err != nil {
				if isPermanentRefreshTokenError(err) {
					markAntigravityAuthFailure(h.pool.antigravity, account, err.Error())
					lastError = fmt.Errorf("Antigravity account %s refresh failed: %v", account.ID, err)
					continue
				}
			}
		}
		account.mu.Lock()
		projectID := account.google.ProjectID
		account.mu.Unlock()
		nativeSeed := conversationID
		freshSession := false
		if conversationID != "" {
			nativeSeed, freshSession = h.contextHandoff.NativeSessionSeed(conversationScopedKey(userID, conversationID), AccountTypeAntigravity)
		}
		prepared, err := prepareAntigravityRequest(h.pool.antigravity, r.URL.Path, body, requestedModel, projectID, nativeSeed)
		if err != nil {
			httpwire.RespondJSONError(w, http.StatusBadRequest, err.Error())
			return true
		}
		var replayScope antigravityReplayScope
		var transitionEpoch uint64
		if conversationID != "" {
			state, _ := h.contextHandoff.State(conversationScopedKey(userID, conversationID))
			transitionEpoch = state.TransitionEpoch
		}
		if prepared.Operation != "countTokens" {
			prepared.Body, replayScope, _ = h.antigravityScopedReplay(prepared.Body, conversationID, transitionEpoch, freshSession)
		}
		prepared.EstimatedInputTokens = estimateAntigravitySerializedTokens(prepared.Body)
		if conversationID != "" {
			var envelope map[string]any
			if json.Unmarshal(prepared.Body, &envelope) == nil {
				request, _ := envelope["request"].(map[string]any)
				h.contextHandoff.BindNativeSession(conversationScopedKey(userID, conversationID), AccountTypeAntigravity, jsonvalue.String(request["sessionId"]))
			}
		}
		// Grant budgets and account concurrency apply here as on the generic
		// path; a refusal moves on to the next account.
		attemptCtx, err := governed.acquire(account)
		if err != nil {
			lastError = err
			continue
		}
		if prepared.Operation != "countTokens" && prepared.TrajectoryID != "" {
			h.ensureAntigravitySessionBoot(attemptCtx, account, provider, projectID)
			h.ensureAntigravityTrajectoryACL(attemptCtx, account, provider, prepared.TrajectoryID)
		}
		attemptStarted := time.Now()
		atomic.AddInt64(&account.Inflight, 1)
		resp, err := h.doAntigravityRequestWithTransientRetry(attemptCtx, r.Header, account, provider, prepared)
		atomic.AddInt64(&account.Inflight, -1)
		if err != nil {
			h.pool.recordRoutingOutcome(account.ID, time.Since(attemptStarted), 0, http.StatusServiceUnavailable, time.Now())
			lastError = err
			continue
		}
		trace.DurationMs = float64(time.Since(attemptStarted).Milliseconds())
		trace.StatusCode = resp.StatusCode
		if trace.Transition != nil {
			h.contextHandoff.MarkTransitionOutcome(conversationScopedKey(userID, conversationID), trace.Transition.Epoch, resp.StatusCode, "", false)
			trace.Transition.StatusCode = resp.StatusCode
		}
		h.routeTraces.Record(trace)
		h.pool.recordRoutingOutcome(account.ID, time.Since(attemptStarted), 0, resp.StatusCode, time.Now())
		if resp.StatusCode == http.StatusTooManyRequests && freshSession && conversationID != "" {
			errBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if readErr != nil {
				antigravityWriteError(w, prepared.Format, http.StatusBadGateway, []byte(readErr.Error()))
				return true
			}
			resp.Body = io.NopCloser(bytes.NewReader(errBody))
			resp.ContentLength = int64(len(errBody))
			providerErr := errclass.ClassifyAntigravity(resp.StatusCode, errBody)
			if trace.Transition != nil {
				trace.Transition.ErrorClass = providerErr.Class
				h.contextHandoff.MarkTransitionOutcome(conversationScopedKey(userID, conversationID), trace.Transition.Epoch, resp.StatusCode, providerErr.Class, false)
			}
			state, ok := h.contextHandoff.State(conversationScopedKey(userID, conversationID))
			if ok && (providerErr.Class == errclass.ProviderSession || providerErr.Class == errclass.ProviderContext || providerErr.Class == errclass.ProviderUnknown) {
				transition := &TransitionAttempt{
					Owner: userID, ConversationID: conversationID, Epoch: state.TransitionEpoch,
					From: state.LastTransitionFrom, To: AccountTypeAntigravity,
				}
				if h.contextHandoff.RecoverNativeSession(transition) {
					if trace.Transition != nil {
						trace.Transition.Epoch = transition.Epoch
						trace.Transition.RecoveryRetry = true
					}
					_ = resp.Body.Close()
					nativeSeed, _ = h.contextHandoff.NativeSessionSeed(conversationScopedKey(userID, conversationID), AccountTypeAntigravity)
					prepared, err = prepareAntigravityRequest(h.pool.antigravity, r.URL.Path, body, requestedModel, projectID, nativeSeed)
					if err != nil {
						antigravityWriteError(w, antigravityFormatForPath(r.URL.Path), http.StatusBadRequest, []byte(err.Error()))
						return true
					}
					prepared.Body, replayScope, _ = h.antigravityScopedReplay(prepared.Body, conversationID, transition.Epoch, true)
					prepared.EstimatedInputTokens = estimateAntigravitySerializedTokens(prepared.Body)
					var envelope map[string]any
					if json.Unmarshal(prepared.Body, &envelope) == nil {
						request, _ := envelope["request"].(map[string]any)
						h.contextHandoff.BindNativeSession(conversationScopedKey(userID, conversationID), AccountTypeAntigravity, jsonvalue.String(request["sessionId"]))
					}
					log.Printf("conversation=%s transition=%s->antigravity epoch=%d recovery_retry=true error_class=%s", conversationID, transition.From, transition.Epoch, providerErr.Class)
					if prepared.Operation != "countTokens" && prepared.TrajectoryID != "" {
						h.ensureAntigravityTrajectoryACL(r.Context(), account, provider, prepared.TrajectoryID)
					}
					atomic.AddInt64(&account.Inflight, 1)
					resp, err = h.doAntigravityRequestWithTransientRetry(r.Context(), r.Header, account, provider, prepared)
					atomic.AddInt64(&account.Inflight, -1)
					if err != nil {
						lastError = err
						continue
					}
					trace.StatusCode = resp.StatusCode
					if trace.Transition != nil {
						trace.Transition.StatusCode = resp.StatusCode
						h.contextHandoff.MarkTransitionOutcome(conversationScopedKey(userID, conversationID), transition.Epoch, resp.StatusCode, "", true)
					}
					h.routeTraces.Record(trace)
					h.pool.recordRoutingOutcome(account.ID, time.Since(attemptStarted), 0, resp.StatusCode, time.Now())
				}
			}
		}
		if resp.StatusCode == http.StatusUnauthorized {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if err := h.refresher().refreshAfterAuthFailure(r.Context(), account); err != nil {
				// This credential cannot serve the request; another account may.
				if isPermanentRefreshTokenError(err) || !antigravityAccountHasRefreshToken(account) {
					markAntigravityAuthFailure(h.pool.antigravity, account, err.Error())
				}
				lastFailureStatus, lastFailureBody = http.StatusUnauthorized, errBody
				lastError = fmt.Errorf("Antigravity account %s rejected its credentials: %v", account.ID, err)
				continue
			}
			atomic.AddInt64(&account.Inflight, 1)
			resp, err = h.doAntigravityRequestWithTransientRetry(r.Context(), r.Header, account, provider, prepared)
			atomic.AddInt64(&account.Inflight, -1)
			if err != nil {
				lastError = err
				continue
			}
			if resp.StatusCode == http.StatusUnauthorized {
				errBody, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				_ = resp.Body.Close()
				markAntigravityAuthFailure(h.pool.antigravity, account, antigravityErrorSummary(errBody))
				lastFailureStatus, lastFailureBody = http.StatusUnauthorized, errBody
				lastError = fmt.Errorf("Antigravity account %s rejected refreshed credentials", account.ID)
				continue
			}
		}
		if resp.StatusCode == http.StatusBadRequest && prepared.Operation != "countTokens" && !contextCompactionRetry {
			errBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if readErr != nil {
				antigravityWriteError(w, prepared.Format, http.StatusBadGateway, []byte(readErr.Error()))
				return true
			}
			providerErr := errclass.ClassifyAntigravity(resp.StatusCode, errBody)
			if providerErr.Class == errclass.ProviderContext {
				compacted, didCompact, compactErr := compactAntigravityRequestBodyWithRecentTokens(h.pool.antigravity, r.URL.Path, body, antigravityEmergencyRecentTokens)
				if compactErr == nil && didCompact {
					h.antigravityClearNativeReplayOnError(replayScope, resp.StatusCode, errBody)
					logAntigravityUpstreamError(reqID, r.URL.Path, prepared.Format, canonical, resp.StatusCode, errBody, providerErr)
					body = compacted
					contextCompactionRetry = true
					log.Printf("[%s] provider=antigravity context_compaction_retry=true", reqID)
					delete(exclude, account.ID)
					if attempt == 0 {
						attempts++
					} else {
						attempt--
					}
					continue
				}
			}
			resp.Body = io.NopCloser(bytes.NewReader(errBody))
			resp.ContentLength = int64(len(errBody))
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			h.antigravityClearNativeReplayOnError(replayScope, resp.StatusCode, errBody)
			providerErr := errclass.ClassifyAntigravity(resp.StatusCode, errBody)
			logAntigravityUpstreamError(reqID, r.URL.Path, prepared.Format, canonical, resp.StatusCode, errBody, providerErr)
			if providerErr.Class == errclass.ProviderProtocol || providerErr.Class == errclass.ProviderPolicy {
				antigravityWriteError(w, prepared.Format, resp.StatusCode, errBody)
				return true
			}
			if providerErr.Class == errclass.ProviderQuota {
				until := providerErr.ResetAt
				if wait, ok := parseRetryAfter(resp.Header); ok && time.Now().Add(wait).After(until) {
					until = time.Now().Add(wait)
				}
				if until.IsZero() {
					until = time.Now().Add(backoffDuration(attempt))
				}
				setAntigravityQuotaCooldown(h.pool.antigravity, account, canonical, errBody, until)
				recordAntigravityAccountUsed(account, time.Now())
				lastRateLimitBody = append(lastRateLimitBody[:0], errBody...)
				lastRateLimitUntil = until
				lastError = fmt.Errorf("Antigravity %s is rate limited until %s", canonical, until.Format(time.RFC3339))
				continue
			}
			lastRateLimitBody = append(lastRateLimitBody[:0], errBody...)
			lastError = fmt.Errorf("Antigravity %s returned %d (%s): %s", canonical, resp.StatusCode, providerErr.Class, logredact.SafeText(errBody))
			continue
		}
		if resp.StatusCode == http.StatusForbidden {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			h.antigravityClearNativeReplayOnError(replayScope, resp.StatusCode, errBody)
			logAntigravityUpstreamError(reqID, r.URL.Path, prepared.Format, canonical, resp.StatusCode, errBody, errclass.ClassifyAntigravity(resp.StatusCode, errBody))
			recordAntigravityForbidden(h.pool.antigravity, account, errBody)
			lastError = fmt.Errorf("Antigravity account %s was rejected: %s", account.ID, logredact.SafeText(errBody))
			continue
		}
		if resp.StatusCode >= 500 {
			// Upstream failures are account-scoped until proven otherwise:
			// rotate instead of failing a request other accounts can serve.
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			h.antigravityClearNativeReplayOnError(replayScope, resp.StatusCode, errBody)
			logAntigravityUpstreamError(reqID, r.URL.Path, prepared.Format, canonical, resp.StatusCode, errBody, errclass.ClassifyAntigravity(resp.StatusCode, errBody))
			lastFailureStatus, lastFailureBody = resp.StatusCode, errBody
			lastError = fmt.Errorf("Antigravity %s returned %d on account %s", canonical, resp.StatusCode, account.ID)
			// A failure the request itself causes would repeat on every
			// account; bound how many accounts it may consume.
			if serverFailures++; serverFailures >= antigravityMaxServerFailover {
				break
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			h.antigravityClearNativeReplayOnError(replayScope, resp.StatusCode, errBody)
			logAntigravityUpstreamError(reqID, r.URL.Path, prepared.Format, canonical, resp.StatusCode, errBody, errclass.ClassifyAntigravity(resp.StatusCode, errBody))
			antigravityWriteError(w, prepared.Format, resp.StatusCode, errBody)
			return true
		}
		clearAntigravityModelCooldown(h.pool.antigravity, account, canonical)
		clearAntigravityHealth(h.pool.antigravity, account)
		recordAntigravityAccountUsed(account, time.Now())
		if prepared.Operation == "countTokens" {
			defer resp.Body.Close()
			responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			if readErr != nil {
				antigravityWriteError(w, prepared.Format, http.StatusBadGateway, []byte(readErr.Error()))
				return true
			}
			var count struct {
				TotalTokens *int64 `json:"totalTokens"`
			}
			if json.Unmarshal(responseBody, &count) != nil || count.TotalTokens == nil || *count.TotalTokens < 0 {
				antigravityWriteError(w, prepared.Format, http.StatusBadGateway, []byte("invalid upstream countTokens response"))
				return true
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(responseBody)
			return true
		}
		if conversationID != "" {
			h.pool.pinForUser(userID, conversationID, account.ID)
		}
		h.writeAntigravityResponse(w, resp, prepared, replayScope, account, conversationID, userID, originID, reqID)
		return true
	}
	if len(lastRateLimitBody) > 0 {
		if !lastRateLimitUntil.IsZero() {
			seconds := int64(time.Until(lastRateLimitUntil).Seconds())
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
		}
		antigravityWriteError(w, antigravityFormatForPath(r.URL.Path), http.StatusTooManyRequests, lastRateLimitBody)
		return true
	}
	if lastFailureStatus != 0 {
		antigravityWriteError(w, antigravityFormatForPath(r.URL.Path), lastFailureStatus, lastFailureBody)
		return true
	}
	if lastError == nil {
		lastError = fmt.Errorf("no eligible Antigravity account is available for %s", requestedModel)
	}
	if blocked, ok := governanceRefusal(lastError); ok {
		antigravityWriteError(w, antigravityFormatForPath(r.URL.Path), blocked.Status, []byte(blocked.Message))
		return true
	}
	antigravityWriteError(w, antigravityFormatForPath(r.URL.Path), http.StatusServiceUnavailable, []byte(lastError.Error()))
	return true
}

// antigravityMaxServerFailover bounds how many accounts a request may try
// after upstream 5xx answers.
const antigravityMaxServerFailover = 3

func recordAntigravityForbidden(rt *antigravityRuntime, account *Account, body []byte) {
	applyAntigravityForbidden(account, body)
	_ = saveAccount(rt, account)
}

func applyAntigravityForbidden(account *Account, body []byte) {
	needsVerification, banned, verificationURL := classifyAntigravityForbidden(body)
	account.mu.Lock()
	defer account.mu.Unlock()
	account.NeedsVerification = needsVerification
	account.VerificationURL = verificationURL
	account.HealthError = strings.TrimSpace(string(body))
	if banned {
		account.Dead = true
	}
	if !needsVerification && !banned {
		account.RateLimitUntil = time.Now().Add(30 * time.Minute)
	}
}

// clearAntigravityHealth drops verification and health markers once the
// daily host has served the account again.
func clearAntigravityHealth(rt *antigravityRuntime, account *Account) {
	account.mu.Lock()
	hadHealthError := account.NeedsVerification || account.VerificationURL != "" || account.HealthError != ""
	account.NeedsVerification, account.VerificationURL, account.HealthError = false, "", ""
	account.mu.Unlock()
	if hadHealthError {
		_ = saveAccount(rt, account)
	}
}

var antigravityVerificationURLPattern = regexp.MustCompile(`https://[^\s"'<>]+`)

func classifyAntigravityForbidden(body []byte) (needsVerification, banned bool, verificationURL string) {
	lower := strings.ToLower(string(body))
	needsVerification = strings.Contains(lower, "validation_required") || strings.Contains(lower, "verify your account") || strings.Contains(lower, "validation_url")
	banned = strings.Contains(lower, "terms of service") || strings.Contains(lower, "terms violation") || strings.Contains(lower, "policy violation") || strings.Contains(lower, "disabled in this account for violation")
	var root any
	if json.Unmarshal(body, &root) == nil {
		var walk func(any) string
		walk = func(value any) string {
			switch node := value.(type) {
			case map[string]any:
				for _, key := range []string{"validation_url", "appeal_url"} {
					if text, _ := node[key].(string); text != "" {
						return text
					}
				}
				for _, child := range node {
					if found := walk(child); found != "" {
						return found
					}
				}
			case []any:
				for _, child := range node {
					if found := walk(child); found != "" {
						return found
					}
				}
			}
			return ""
		}
		verificationURL = walk(root)
		var tosViolation func(any) bool
		tosViolation = func(value any) bool {
			switch node := value.(type) {
			case map[string]any:
				if reason, _ := node["reason"].(string); strings.EqualFold(reason, "TOS_VIOLATION") {
					return true
				}
				for _, child := range node {
					if tosViolation(child) {
						return true
					}
				}
			case []any:
				for _, child := range node {
					if tosViolation(child) {
						return true
					}
				}
			}
			return false
		}
		if tosViolation(root) {
			banned = true
		}
	}
	if verificationURL == "" {
		verificationURL = antigravityVerificationURLPattern.FindString(string(body))
	}
	return needsVerification, banned, verificationURL
}

func antigravityFormatForPath(path string) wire.RequestFormat {
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		return wire.FormatClaude
	case isAntigravityResponsesPath(path):
		return wire.FormatResponses
	case strings.HasPrefix(path, "/v1/chat/completions"):
		return wire.FormatOpenAI
	default:
		return wire.FormatGemini
	}
}

func antigravityErrorSummary(body []byte) string {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		text := strings.TrimSpace(string(body))
		if len(text) > 256 {
			text = text[:256]
		}
		return logredact.SafeText([]byte(text))
	}
	errObj := jsonvalue.Map(obj["error"])
	if errObj == nil {
		return "unstructured_error"
	}
	parts := make([]string, 0, 5)
	for _, key := range []string{"code", "status", "type", "message"} {
		if value := wire.GeminiErrorField(errObj[key]); value != "" {
			parts = append(parts, key+"="+value)
		}
	}
	if len(parts) == 0 {
		return "structured_error"
	}
	summary := strings.Join(parts, " ")
	if len(summary) > 512 {
		summary = summary[:512]
	}
	return logredact.SafeText([]byte(summary))
}

func logAntigravityUpstreamError(reqID, path string, format wire.RequestFormat, model string, status int, body []byte, providerErr errclass.ProviderError) {
	log.Printf("[%s] provider=antigravity path=%s format=%s model=%s status=%d error_class=%s retryable=%t quota_affected=%t summary=%s", reqID, path, format, model, status, providerErr.Class, providerErr.Retryable, providerErr.Class == errclass.ProviderQuota, antigravityErrorSummary(body))
}

func isAntigravityResponsesPath(path string) bool {
	path = strings.TrimSuffix(path, "/")
	for _, prefix := range []string{"/responses", "/v1/responses", "/api/codex/responses", "/backend-api/codex/responses"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

func (h *proxyHandler) doAntigravityRequest(ctx context.Context, incoming http.Header, account *Account, provider *AntigravityProvider, prepared antigravityPreparedRequest) (*http.Response, error) {
	if admission, ok := ctx.Value(policyAdmissionContextKey{}).(*policyAdmission); ok && admission != nil {
		if err := h.checkAccountUse(admission.principalID, account); err != nil {
			return nil, err
		}
	}
	tryBase := func(base *url.URL) (*http.Response, error) {
		u := *base
		operation := prepared.Operation
		if operation == "" {
			operation = "streamGenerateContent"
		}
		u.Path = singleJoin(u.Path, "/v1internal:"+operation)
		if operation == "streamGenerateContent" {
			query := u.Query()
			query.Set("alt", "sse")
			u.RawQuery = query.Encode()
		}
		body := prepared.Body
		compressed := false
		if operation == "streamGenerateContent" {
			var buffer bytes.Buffer
			writer := gzip.NewWriter(&buffer)
			if _, err := writer.Write(body); err != nil {
				_ = writer.Close()
				return nil, fmt.Errorf("compress Antigravity request: %w", err)
			}
			if err := writer.Close(); err != nil {
				return nil, fmt.Errorf("compress Antigravity request: %w", err)
			}
			body = buffer.Bytes()
			compressed = true
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
		provider.SetAuthHeaders(req, account)
		if compressed {
			req.Header.Set("Content-Encoding", "gzip")
		}
		transport := h.antigravityRoundTripper(account)
		return transport.RoundTrip(req)
	}
	resp, err := tryBase(provider.dailyBase)
	if err == nil && resp.StatusCode == http.StatusTooManyRequests {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		if errclass.ClassifyAntigravity(resp.StatusCode, body).Class != errclass.ProviderQuota {
			return resp, nil
		}
	}
	if err == nil && resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
		return resp, nil
	}
	var daily *http.Response
	if resp != nil {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr == nil {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			daily = resp
		}
	}
	fallback, fallbackErr := tryBase(provider.prodBase)
	if daily == nil || fallbackErr != nil || fallback.StatusCode != http.StatusForbidden {
		return fallback, fallbackErr
	}
	// Production can demand account verification while the daily host keeps
	// serving the same account. The daily answer is the one that describes
	// this account's state, so a production 403 must not replace it.
	_ = fallback.Body.Close()
	return daily, nil
}

const antigravityTrajectoryACLTimeout = 3 * time.Second

// ensureAntigravityTrajectoryACL mirrors the official Antigravity CLI's
// best-effort writeTrajectoryAcls call once per (account, trajectoryId) before
// the first generate request on that trajectory. Failures never block generation.
func (h *proxyHandler) ensureAntigravityTrajectoryACL(ctx context.Context, account *Account, provider *AntigravityProvider, trajectoryID string) {
	if account == nil || provider == nil || provider.dailyBase == nil {
		return
	}
	trajectoryID = strings.TrimSpace(trajectoryID)
	if trajectoryID == "" {
		return
	}
	var rt *antigravityRuntime
	if h.pool != nil {
		rt = h.pool.antigravity
	}
	now := time.Now()
	if rt != nil && account.ID != "" && rt.hasTrajectoryACL(account.ID, trajectoryID, now) {
		return
	}
	transport := h.antigravityRoundTripper(account)
	if transport == nil {
		return
	}
	payload, err := json.Marshal(map[string]string{"trajectoryId": trajectoryID})
	if err != nil {
		return
	}
	u := *provider.dailyBase
	u.Path = singleJoin(u.Path, "/v1internal:writeTrajectoryAcls")
	aclCtx, cancel := context.WithTimeout(ctx, antigravityTrajectoryACLTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(aclCtx, http.MethodPost, u.String(), bytes.NewReader(payload))
	if err != nil {
		return
	}
	provider.SetAuthHeaders(req, account)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && rt != nil && account.ID != "" {
		rt.markTrajectoryACL(account.ID, trajectoryID, time.Now())
	}
}

func (h *proxyHandler) doAntigravityRequestWithTransientRetry(ctx context.Context, incoming http.Header, account *Account, provider *AntigravityProvider, prepared antigravityPreparedRequest) (*http.Response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		wire := prepared
		wire.Body = antigravityWireBody(prepared.Body, time.Now(), attempt)
		resp, err := h.doAntigravityRequest(ctx, incoming, account, provider, wire)
		if err != nil || resp == nil {
			return resp, err
		}
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
			return resp, nil
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		delay, retry := antigravityInstantRetryDelay(body, time.Now())
		if antigravityShouldRetryNoCapacity(resp.StatusCode, body) {
			delay, retry = 250*time.Millisecond, true
		}
		if !retry || attempt+1 >= 2 {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			return resp, nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, fmt.Errorf("Antigravity transient retry exhausted")
}

func antigravityInstantRetryDelay(body []byte, now time.Time) (time.Duration, bool) {
	if errclass.ClassifyAntigravity(http.StatusTooManyRequests, body).Class != errclass.ProviderQuota || !strings.Contains(strings.ToLower(string(body)), "rate_limit_exceeded") {
		return 0, false
	}
	until, ok := ratelimit.AntigravityRetry(body, now)
	if !ok {
		return 0, false
	}
	delay := until.Sub(now)
	if delay < 0 || delay >= 3*time.Second {
		return 0, false
	}
	if delay > 0 {
		delay += 800 * time.Millisecond
	}
	return delay, true
}

func antigravityShouldRetryNoCapacity(statusCode int, body []byte) bool {
	return statusCode == http.StatusServiceUnavailable && strings.Contains(strings.ToLower(string(body)), "no capacity available")
}

func (h *proxyHandler) writeAntigravityResponse(w http.ResponseWriter, resp *http.Response, prepared antigravityPreparedRequest, replayScope antigravityReplayScope, account *Account, conversationID, userID, originID, reqID string) {
	defer resp.Body.Close()
	w.Header().Set("X-Accel-Buffering", "no")
	if !prepared.ClientStream {
		result, usage, err := collectAntigravitySSE(resp.Body)
		if err != nil {
			antigravityWriteError(w, prepared.Format, http.StatusBadGateway, []byte(err.Error()))
			return
		}
		wrapped, marshalErr := json.Marshal(map[string]any{"response": result})
		if marshalErr != nil {
			antigravityWriteError(w, prepared.Format, http.StatusBadGateway, []byte(marshalErr.Error()))
			return
		}
		h.antigravityCaptureNativeReplay(replayScope, prepared.Body, wrapped)
		body, err := wire.GeminiResponseToClient(wrapped, prepared.Format, prepared.PublicModel, prepared.Tools)
		if err != nil {
			antigravityWriteError(w, prepared.Format, http.StatusBadGateway, []byte(err.Error()))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
		if conversationID != "" {
			h.contextHandoff.MarkNativeSessionEstablished(conversationScopedKey(userID, conversationID), prepared.provider())
			if text := responseTextFromObject(result); text != "" {
				h.contextHandoff.RecordAssistantText(conversationScopedKey(userID, conversationID), prepared.provider(), text)
			}
		}
		h.recordAntigravityTokenDrift(reqID, prepared, usage)
		h.recordAntigravityUsage(account, usage, prepared.PublicModel, userID, originID, reqID, prepared.provider())
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	translator := wire.NewGeminiToClientStream(w, prepared.Format, prepared.PublicModel, prepared.Tools)
	var usage *RequestUsage
	var assistantText strings.Builder
	validResponseSeen := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var wrapper map[string]any
		if json.Unmarshal([]byte(data), &wrapper) != nil {
			continue
		}
		response, _ := wrapper["response"].(map[string]any)
		if response == nil {
			response = wrapper
		}
		if _, ok := response["candidates"]; ok {
			validResponseSeen = true
		}
		h.antigravityCaptureNativeReplay(replayScope, prepared.Body, []byte(data))
		_, _ = translator.Write([]byte("data: " + data + "\n\n"))
		if value := antigravityUsage(response); value != nil {
			usage = value
		}
		assistantText.WriteString(responseTextFromObject(response))
		if flusher != nil {
			flusher.Flush()
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
	if conversationID != "" && validResponseSeen && scanner.Err() == nil {
		h.contextHandoff.MarkNativeSessionEstablished(conversationScopedKey(userID, conversationID), prepared.provider())
	}
	if conversationID != "" {
		h.contextHandoff.RecordAssistantText(conversationScopedKey(userID, conversationID), prepared.provider(), assistantText.String())
	}
	h.recordAntigravityTokenDrift(reqID, prepared, usage)
	h.recordAntigravityUsage(account, usage, prepared.PublicModel, userID, originID, reqID, prepared.provider())
}

func (h *proxyHandler) recordAntigravityTokenDrift(reqID string, prepared antigravityPreparedRequest, usage *RequestUsage) {
	if usage == nil || usage.InputTokens <= 0 || prepared.EstimatedInputTokens <= 0 {
		return
	}
	residual := usage.InputTokens - int64(prepared.EstimatedInputTokens)
	if residual > 0 {
		h.metrics.recordAntigravityInputResidual(residual)
	}
	log.Printf("[%s] provider=%s estimated_input_tokens=%d upstream_input_tokens=%d residual=%d", reqID, prepared.provider(), prepared.EstimatedInputTokens, usage.InputTokens, residual)
}

func (h *proxyHandler) recordAntigravityUsage(account *Account, usage *RequestUsage, model, userID, originID, reqID string, provider AccountType) {
	if usage == nil {
		return
	}
	if account != nil {
		usage.AccountID = account.ID
		usage.PlanType = account.PlanType
	}
	usage.Model, usage.UserID, usage.OriginID, usage.RequestID, usage.AccountType = model, userID, originID, reqID, provider
	h.recordUsage(account, *usage)
}

func collectAntigravitySSE(reader io.Reader) (map[string]any, *RequestUsage, error) {
	merged := map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{}}}}}
	parts := []any{}
	var usage *RequestUsage
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var wrapper map[string]any
		if json.Unmarshal([]byte(data), &wrapper) != nil {
			continue
		}
		response, _ := wrapper["response"].(map[string]any)
		if response == nil {
			response = wrapper
		}
		parts = append(parts, antigravityResponseParts(response)...)
		if value := antigravityUsage(response); value != nil {
			usage = value
			merged["usageMetadata"] = response["usageMetadata"]
		}
		if candidates, _ := response["candidates"].([]any); len(candidates) > 0 {
			candidate, _ := candidates[0].(map[string]any)
			if reason := candidate["finishReason"]; reason != nil {
				mergedCandidates, _ := merged["candidates"].([]any)
				mergedCandidate, _ := mergedCandidates[0].(map[string]any)
				mergedCandidate["finishReason"] = reason
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, usage, err
	}
	candidates, _ := merged["candidates"].([]any)
	candidate, _ := candidates[0].(map[string]any)
	content, _ := candidate["content"].(map[string]any)
	content["parts"] = parts
	return merged, usage, nil
}

func antigravityResponseParts(response map[string]any) []any {
	candidates, _ := response["candidates"].([]any)
	if len(candidates) == 0 {
		return nil
	}
	candidate, _ := candidates[0].(map[string]any)
	content, _ := candidate["content"].(map[string]any)
	parts, _ := content["parts"].([]any)
	return parts
}

func antigravityUsage(response map[string]any) *RequestUsage {
	provider := &AntigravityProvider{}
	return provider.ParseUsage(response)
}

func antigravityWriteError(w http.ResponseWriter, format wire.RequestFormat, status int, body []byte) {
	payload := wire.GeminiErrorToClient(body, format, status)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}
