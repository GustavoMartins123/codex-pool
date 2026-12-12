package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"codex-pool-proxy/internal/httpwire"
	"github.com/google/uuid"
)

const (
	codexDefaultOriginator          = "codex_cli_rs"
	codexDefaultClientVersion       = "0.177.1"
	codexDefaultTerminal            = "xterm-256color"
	codexWebSocketsBetaHeader       = "responses_websockets=2026-02-06"
	codexDefaultBetaFeatures        = "remote_compaction_v2"
	codexDefaultExclude             = "tools,usage.attribution"
	codexDefaultExcludeStreamFields = "delta.sequence_number,reasoning.added.encrypted_content"
)

// codexSessionUUIDNamespace derives stable UUID v5 values when a non-Codex
// caller supplies a non-UUID conversation key (for example from a translated
// client), so Codex upstream session headers always carry valid UUIDs without
// leaking foreign session identifiers.
var codexSessionUUIDNamespace = uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8")

// codexInstallationUUIDNamespace derives deterministic per-account UUID v5
// installation IDs for synthesized x-codex-turn-metadata without exposing
// internal account IDs or host details.
var codexInstallationUUIDNamespace = uuid.MustParse("c0de4177-1a57-4a11-9001-000000000177")

// codexContextWindowUUIDNamespace derives stable per-window UUID v5 context
// window identifiers for synthesized x-codex-turn-metadata.
var codexContextWindowUUIDNamespace = uuid.MustParse("c0de4177-c07e-4a11-9002-000000000177")

type codexFingerprintState struct {
	Originator    string `json:"originator"`
	ClientVersion string `json:"client_version"`
	OSInfo        string `json:"os_info"`
	Arch          string `json:"arch"`
	Terminal      string `json:"terminal"`
}

type codexFingerprintStore struct {
	once  sync.Once
	mu    sync.RWMutex
	state codexFingerprintState
}

func (s *codexFingerprintStore) ensure() {
	s.once.Do(func() { s.state = defaultCodexFingerprintState() })
}

func defaultCodexFingerprintState() codexFingerprintState {
	return codexFingerprintState{
		Originator:    getenv("CODEX_ORIGINATOR", codexDefaultOriginator),
		ClientVersion: getenv("CODEX_CLIENT_VERSION", codexDefaultClientVersion),
		OSInfo:        getenv("CODEX_OS_INFO", codexOSInfo()),
		Arch:          getenv("CODEX_ARCH", codexArch()),
		Terminal:      getenv("CODEX_TERMINAL", codexDefaultTerminal),
	}
}

func codexOSInfo() string {
	switch runtime.GOOS {
	case "darwin":
		return "Mac OS 15.4.0"
	case "windows":
		return "Windows 10.0.26100"
	case "linux":
		return "Debian 12"
	default:
		return runtime.GOOS
	}
}

func codexArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "x86"
	default:
		return runtime.GOARCH
	}
}

func (s *codexFingerprintStore) current() codexFingerprintState {
	s.ensure()
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

func (s *codexFingerprintStore) userAgent() string {
	return codexCLIUserAgent(s.current())
}

func (s *codexFingerprintStore) originator() string {
	originator := strings.TrimSpace(s.current().Originator)
	if originator == "" {
		return codexDefaultOriginator
	}
	return originator
}

func codexCLIUserAgent(fp codexFingerprintState) string {
	if ua := strings.TrimSpace(os.Getenv("CODEX_USER_AGENT")); ua != "" {
		return ua
	}
	originator := strings.TrimSpace(fp.Originator)
	if originator == "" {
		originator = codexDefaultOriginator
	}
	version := strings.TrimSpace(fp.ClientVersion)
	if version == "" {
		version = codexDefaultClientVersion
	}
	osInfo := strings.TrimSpace(fp.OSInfo)
	if osInfo == "" {
		osInfo = codexOSInfo()
	}
	arch := strings.TrimSpace(fp.Arch)
	if arch == "" {
		arch = codexArch()
	}
	terminal := strings.TrimSpace(fp.Terminal)
	if terminal == "" {
		terminal = codexDefaultTerminal
	}
	return fmt.Sprintf("%s/%s (%s; %s) %s", originator, version, osInfo, arch, terminal)
}

// codexResponsesUserAgent formats the post-init User-Agent sent by official
// Codex CLI 0.177.1 on session-scoped Responses HTTP and WebSocket requests:
// "<originator>/<version> (<os_info>; <arch>) <terminal> (<originator>; <version>)".
// Boot, OAuth, WHAM, and model discovery requests continue using codexCLIUserAgent.
func codexResponsesUserAgent(fp codexFingerprintState) string {
	if ua := strings.TrimSpace(os.Getenv("CODEX_USER_AGENT")); ua != "" {
		return ua
	}
	originator := strings.TrimSpace(fp.Originator)
	if originator == "" {
		originator = codexDefaultOriginator
	}
	version := strings.TrimSpace(fp.ClientVersion)
	if version == "" {
		version = codexDefaultClientVersion
	}
	return fmt.Sprintf("%s (%s; %s)", codexCLIUserAgent(fp), originator, version)
}

type codexRequestedModelContextKey struct{}

func withCodexRequestedModel(req *http.Request, model string) *http.Request {
	model = strings.TrimSpace(model)
	if req == nil || model == "" {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), codexRequestedModelContextKey{}, model))
}

func codexRequestedModelFromRequest(req *http.Request) string {
	if req == nil {
		return ""
	}
	if model, ok := req.Context().Value(codexRequestedModelContextKey{}).(string); ok {
		if model = strings.TrimSpace(model); model != "" {
			return model
		}
	}
	if req.URL != nil {
		if model := strings.TrimSpace(req.URL.Query().Get("model")); model != "" {
			return model
		}
	}
	return ""
}

type codexRequestKind int

const (
	codexRequestResponsesHTTP codexRequestKind = iota
	codexRequestResponsesWebSocket
	codexRequestModels
	codexRequestWHAM
	codexRequestRealtime
	codexRequestNativeContext
	codexRequestOther
)

func isCodexRealtimeUpstreamPath(path string) bool {
	normalized := httpwire.NormalizePath(path)
	if isCodexRealtimePath(normalized) {
		return true
	}
	return normalized == "/realtime" ||
		strings.HasPrefix(normalized, "/realtime/") ||
		strings.HasSuffix(normalized, "/realtime") ||
		strings.Contains(normalized, "/realtime/")
}

func classifyCodexRequest(req *http.Request, isWebSocket bool) codexRequestKind {
	path := ""
	if req != nil && req.URL != nil {
		path = httpwire.NormalizePath(req.URL.Path)
	}
	if isCodexRealtimeUpstreamPath(path) {
		return codexRequestRealtime
	}
	if isWebSocket || (req != nil && httpwire.IsWebSocketUpgradeRequest(req)) {
		return codexRequestResponsesWebSocket
	}
	if strings.Contains(path, "/alpha/history/") || strings.Contains(path, "/alpha/notes/") {
		return codexRequestNativeContext
	}
	if path == "/models" || strings.HasSuffix(path, "/models") {
		return codexRequestModels
	}
	if strings.Contains(path, "/wham/") || path == "/subscriptions" || strings.HasSuffix(path, "/subscriptions") {
		return codexRequestWHAM
	}
	if path == "" || path == "/responses" || strings.HasSuffix(path, "/responses") || strings.HasSuffix(path, "/responses/compact") {
		return codexRequestResponsesHTTP
	}
	return codexRequestOther
}

// sanitizeCodexUpstreamHeaders drops every incoming header that official Codex
// CLI does not send to OpenAI backends, preventing foreign SDK/browser/pool
// headers (for example x-stainless-*, anthropic-*, x-claude-code-*, x-app,
// x-goog-*, sec-ch-ua*, sec-fetch-*, Origin, Referer, OpenAI-Organization) from
// reaching chatgpt.com or api.openai.com.
func sanitizeCodexUpstreamHeaders(h http.Header, reqPath string, isWebSocket bool) {
	for key := range h {
		if !isAllowedCodexClientHeader(key, reqPath, isWebSocket) {
			delete(h, key)
		}
	}
}

func isAllowedCodexClientHeader(key, reqPath string, isWebSocket bool) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	if strings.HasPrefix(lower, "x-codex-pool-") || lower == "x-codex-conversation-id" {
		return false
	}
	if strings.HasPrefix(lower, "x-codex-") || strings.HasPrefix(lower, "x-openai-") {
		return true
	}
	switch lower {
	case "accept", "accept-encoding", "content-type", "content-length", "content-encoding":
		if isWebSocket && lower != "accept-encoding" {
			return false
		}
		return true
	case "x-client-request-id", "session-id", "session_id", "thread-id",
		"conversation-id", "conversation_id", "prompt_cache_key",
		"openai-subagent":
		return true
	case "openai-alpha":
		return isCodexRealtimeUpstreamPath(reqPath)
	case "openai-beta":
		return isWebSocket && !isCodexRealtimeUpstreamPath(reqPath)
	default:
		return false
	}
}

func firstHeaderValue(h http.Header, keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(h.Get(key)); v != "" {
			return v
		}
		for actualKey, values := range h {
			if !strings.EqualFold(actualKey, key) {
				continue
			}
			for _, value := range values {
				if value = strings.TrimSpace(value); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

// seedCodexResponsesSessionFromConversation populates a stable UUID session
// header when a non-Codex caller has a conversation ID (such as from a
// translated session or prompt_cache_key) but did not send Codex session
// headers.
func seedCodexResponsesSessionFromConversation(h http.Header, conversationID string) {
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return
	}
	if firstHeaderValue(h, "session-id", "session_id", "thread-id", "x-client-request-id") != "" {
		return
	}
	sessionUUID := conversationID
	if _, err := uuid.Parse(sessionUUID); err != nil {
		sessionUUID = uuid.NewSHA1(codexSessionUUIDNamespace, []byte(conversationID)).String()
	}
	h.Set("session-id", sessionUUID)
}

func ensureCodexResponsesSessionHeaders(h http.Header) {
	sessionID := firstHeaderValue(h, "session-id", "session_id", "thread-id", "x-client-request-id", "conversation_id", "conversation-id")
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	if firstHeaderValue(h, "x-client-request-id") == "" {
		h.Set("x-client-request-id", sessionID)
	}
	if firstHeaderValue(h, "session-id", "session_id") == "" {
		h.Set("session-id", sessionID)
	}
	if firstHeaderValue(h, "thread-id") == "" {
		h.Set("thread-id", sessionID)
	}
	if firstHeaderValue(h, "x-codex-window-id") == "" {
		h.Set("x-codex-window-id", sessionID+":0")
	}
}

type codexTurnMetadata struct {
	InstallationID        string `json:"installation_id"`
	SessionID             string `json:"session_id"`
	ThreadID              string `json:"thread_id"`
	AgentName             string `json:"agent_name"`
	TurnID                string `json:"turn_id"`
	RequestKind           string `json:"request_kind"`
	WindowID              string `json:"window_id"`
	WindowNumber          int    `json:"window_number"`
	ContextWindowID       string `json:"context_window_id"`
	HistoryInitialization string `json:"history_initialization"`
	ThreadSource          string `json:"thread_source"`
	Sandbox               string `json:"sandbox"`
	SandboxMode           string `json:"sandbox_mode"`
	AnalyticsEnabled      bool   `json:"analytics_enabled"`
	Model                 string `json:"model,omitempty"`
}

func rawFirstHeaderValue(h http.Header, key string) (string, bool) {
	if h == nil {
		return "", false
	}
	for _, value := range h.Values(key) {
		if strings.TrimSpace(value) != "" {
			return value, true
		}
	}
	for actualKey, values := range h {
		if !strings.EqualFold(actualKey, key) {
			continue
		}
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				return value, true
			}
		}
	}
	return "", false
}

func deleteHeaderFold(h http.Header, key string) {
	if h == nil {
		return
	}
	h.Del(key)
	for actualKey := range h {
		if strings.EqualFold(actualKey, key) {
			delete(h, actualKey)
		}
	}
}

func codexInstallationID(acc *Account) string {
	seed := ""
	if acc != nil {
		seed = strings.TrimSpace(acc.ID)
		if seed == "" {
			acc.mu.Lock()
			seed = strings.TrimSpace(acc.codex.AccountID)
			if seed == "" {
				seed = strings.TrimSpace(acc.codex.IDTokenChatGPTAccountID)
			}
			acc.mu.Unlock()
		}
	}
	if seed == "" {
		seed = "default"
	}
	return uuid.NewSHA1(codexInstallationUUIDNamespace, []byte("installation:"+seed)).String()
}

func stripASCIIControlChars(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func writeJSONASCIIUnicodeEscape(b *strings.Builder, r rune) {
	if r <= 0xFFFF {
		fmt.Fprintf(b, "\\u%04x", r)
		return
	}
	r1, r2 := utf16.EncodeRune(r)
	fmt.Fprintf(b, "\\u%04x\\u%04x", r1, r2)
}

// sanitizeCodexTurnMetadataHeaderValue guarantees that x-codex-turn-metadata
// contains only printable ASCII (0x20..0x7E) so upstream HTTP/2 and proxy
// gateways never reject the request with 400 on non-ASCII workspace paths or
// control characters. Valid printable-ASCII values are returned verbatim.
func sanitizeCodexTurnMetadataHeaderValue(raw string) string {
	if isPrintableASCII(raw) {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw) + 16)
	inString := false
	escaped := false
	for i := 0; i < len(raw); {
		c := raw[i]
		if c < utf8.RuneSelf {
			i++
			if !inString {
				if c < 0x20 || c == 0x7f {
					continue
				}
				if c == '"' {
					inString = true
				}
				b.WriteByte(c)
				continue
			}
			if escaped {
				escaped = false
				if c < 0x20 || c == 0x7f {
					fmt.Fprintf(&b, "\\u%04x", c)
					continue
				}
				b.WriteByte(c)
				continue
			}
			if c == '\\' {
				escaped = true
				b.WriteByte(c)
				continue
			}
			if c == '"' {
				inString = false
				b.WriteByte(c)
				continue
			}
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, "\\u%04x", c)
				continue
			}
			b.WriteByte(c)
			continue
		}

		r, size := utf8.DecodeRuneInString(raw[i:])
		i += size
		if !inString {
			continue
		}
		if escaped {
			escaped = false
		}
		if r == utf8.RuneError && size == 1 {
			continue
		}
		writeJSONASCIIUnicodeEscape(&b, r)
	}
	return b.String()
}

func marshalCodexTurnMetadata(meta codexTurnMetadata) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(meta); err != nil {
		return "", err
	}
	raw := strings.TrimSuffix(buf.String(), "\n")
	return sanitizeCodexTurnMetadataHeaderValue(raw), nil
}

func ensureCodexTurnMetadata(req *http.Request, acc *Account, kind codexRequestKind) {
	if req == nil {
		return
	}
	h := req.Header
	if raw, ok := rawFirstHeaderValue(h, "x-codex-turn-metadata"); ok {
		sanitized := sanitizeCodexTurnMetadataHeaderValue(raw)
		if sanitized != "" {
			if sanitized != raw {
				deleteHeaderFold(h, "x-codex-turn-metadata")
				h.Set("x-codex-turn-metadata", sanitized)
			}
			return
		}
		deleteHeaderFold(h, "x-codex-turn-metadata")
	}

	sessionID := stripASCIIControlChars(firstHeaderValue(h, "session-id", "session_id"))
	threadID := stripASCIIControlChars(firstHeaderValue(h, "thread-id"))
	if threadID == "" {
		threadID = sessionID
	}
	windowID := stripASCIIControlChars(firstHeaderValue(h, "x-codex-window-id"))
	if windowID == "" && sessionID != "" {
		windowID = sessionID + ":0"
	}
	windowNumber := 0
	if idx := strings.LastIndexByte(windowID, ':'); idx >= 0 && idx+1 < len(windowID) {
		if n, err := strconv.Atoi(windowID[idx+1:]); err == nil && n >= 0 {
			windowNumber = n
		}
	}

	requestKind := "turn"
	turnID := uuid.NewString()
	if kind == codexRequestResponsesWebSocket {
		requestKind = "prewarm"
		turnID = ""
	}

	contextWindowSeed := windowID
	if contextWindowSeed == "" {
		contextWindowSeed = sessionID
	}
	contextWindowID := uuid.NewString()
	if contextWindowSeed != "" {
		contextWindowID = uuid.NewSHA1(codexContextWindowUUIDNamespace, []byte("context-window:"+contextWindowSeed)).String()
	}

	meta := codexTurnMetadata{
		InstallationID:        codexInstallationID(acc),
		SessionID:             sessionID,
		ThreadID:              threadID,
		AgentName:             "/root",
		TurnID:                turnID,
		RequestKind:           requestKind,
		WindowID:              windowID,
		WindowNumber:          windowNumber,
		ContextWindowID:       contextWindowID,
		HistoryInitialization: "new",
		ThreadSource:          "user",
		Sandbox:               "none",
		SandboxMode:           "read-only",
		AnalyticsEnabled:      true,
		Model:                 stripASCIIControlChars(codexRequestedModelFromRequest(req)),
	}
	if encoded, err := marshalCodexTurnMetadata(meta); err == nil && encoded != "" {
		h.Set("x-codex-turn-metadata", encoded)
	}
}

func ensureCodexResponsesMetadataHeaders(req *http.Request, acc *Account, kind codexRequestKind) {
	if req == nil {
		return
	}
	h := req.Header
	if firstHeaderValue(h, "x-codex-beta-features") == "" {
		h.Set("x-codex-beta-features", codexDefaultBetaFeatures)
	}
	if firstHeaderValue(h, "x-codex-exclude") == "" {
		h.Set("x-codex-exclude", codexDefaultExclude)
	}
	if firstHeaderValue(h, "x-codex-exclude-stream-fields") == "" {
		h.Set("x-codex-exclude-stream-fields", codexDefaultExcludeStreamFields)
	}
	ensureCodexTurnMetadata(req, acc, kind)
}

func (s *codexFingerprintStore) applyRequest(req *http.Request, acc *Account) {
	s.applyRequestKind(req, acc, classifyCodexRequest(req, httpwire.IsWebSocketUpgradeRequest(req)))
}

func (s *codexFingerprintStore) applyWebSocketRequest(req *http.Request, acc *Account) {
	s.applyRequestKind(req, acc, classifyCodexRequest(req, true))
}

func (s *codexFingerprintStore) applyRequestKind(req *http.Request, acc *Account, kind codexRequestKind) {
	if req == nil || acc == nil || acc.Type != AccountTypeCodex {
		return
	}

	fp := s.current()
	if kind == codexRequestResponsesHTTP || kind == codexRequestResponsesWebSocket {
		req.Header.Set("User-Agent", codexResponsesUserAgent(fp))
	} else {
		req.Header.Set("User-Agent", codexCLIUserAgent(fp))
	}
	for _, key := range []string{
		"sec-ch-ua", "sec-ch-ua-mobile", "sec-ch-ua-platform",
		"sec-fetch-site", "sec-fetch-mode", "sec-fetch-dest",
		"Accept-Language",
	} {
		req.Header.Del(key)
	}

	if kind != codexRequestWHAM {
		req.Header.Set("originator", s.originator())
		if residency := strings.TrimSpace(os.Getenv("CODEX_RESIDENCY")); residency != "" {
			req.Header.Set("x-openai-internal-codex-residency", residency)
		}
	} else {
		req.Header.Del("originator")
	}

	switch kind {
	case codexRequestResponsesWebSocket:
		req.Header.Set("OpenAI-Beta", codexWebSocketsBetaHeader)
		req.Header.Del("Accept")
		req.Header.Del("Content-Type")
		ensureCodexResponsesSessionHeaders(req.Header)
		ensureCodexResponsesMetadataHeaders(req, acc, kind)
	case codexRequestResponsesHTTP:
		req.Header.Del("OpenAI-Beta")
		req.Header.Set("Accept", "text/event-stream")
		if req.Header.Get("Content-Type") == "" && req.Body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		ensureCodexResponsesSessionHeaders(req.Header)
		ensureCodexResponsesMetadataHeaders(req, acc, kind)
	case codexRequestModels:
		req.Header.Del("OpenAI-Beta")
		req.Header.Set("Accept", "*/*")
	case codexRequestWHAM:
		req.Header.Del("OpenAI-Beta")
		req.Header.Set("Accept", "*/*")
		if req.Header.Get("Content-Type") == "" && req.Body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
	case codexRequestRealtime:
		req.Header.Del("OpenAI-Beta")
	case codexRequestNativeContext:
		req.Header.Del("OpenAI-Beta")
		if req.Header.Get("Accept") == "" {
			req.Header.Set("Accept", "application/json")
		}
		if req.Header.Get("Content-Type") == "" && req.Body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
	default:
		req.Header.Del("OpenAI-Beta")
		if req.Header.Get("Accept") == "" {
			req.Header.Set("Accept", "*/*")
		}
		if req.Header.Get("Content-Type") == "" && req.Body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
	}

	applyCodexCookies(req, acc)
}

func applyCodexCookies(req *http.Request, acc *Account) {
	// Always clear any pre-existing Cookie header so cookies from a client or a
	// previous pooled account can never merge onto this account's request.
	req.Header.Del("Cookie")
	if acc == nil {
		return
	}
	acc.mu.Lock()
	cookies := make(map[string]string, len(acc.codex.Cookies))
	for k, v := range acc.codex.Cookies {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			cookies[k] = v
		}
	}
	acc.mu.Unlock()
	if len(cookies) == 0 {
		return
	}
	names := make([]string, 0, len(cookies))
	for name := range cookies {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, (&http.Cookie{Name: name, Value: cookies[name]}).String())
	}
	req.Header.Set("Cookie", strings.Join(parts, "; "))
}

func captureCodexResponseState(rt *antigravityRuntime, acc *Account, resp *http.Response, reqID string) {
	if acc == nil || resp == nil || acc.Type != AccountTypeCodex {
		return
	}
	changed := false
	acc.mu.Lock()
	for _, c := range resp.Cookies() {
		if !isPersistedCodexCookie(c.Name) || c.Value == "" {
			continue
		}
		if acc.codex.Cookies == nil {
			acc.codex.Cookies = map[string]string{}
		}
		if acc.codex.Cookies[c.Name] != c.Value {
			acc.codex.Cookies[c.Name] = c.Value
			changed = true
		}
	}
	acc.mu.Unlock()
	if changed && acc.File != "" {
		if err := saveAccount(rt, acc); err != nil {
			log.Printf("[%s] warning: failed to persist codex cookies for account %s: %v", reqID, acc.ID, err)
		}
	}
}

func isPersistedCodexCookie(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "cf_clearance", "__cf_bm", "_cfuvid":
		return true
	default:
		return false
	}
}
