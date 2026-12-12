package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"

	"codex-pool-proxy/internal/httpwire"
	"github.com/google/uuid"
)

const (
	codexDefaultOriginator    = "codex_cli_rs"
	codexDefaultClientVersion = "0.177.1"
	codexDefaultTerminal      = "xterm-256color"
	codexWebSocketsBetaHeader = "responses_websockets=2026-02-06"
)

// codexSessionUUIDNamespace derives stable UUID v5 values when a non-Codex
// caller supplies a non-UUID conversation key (for example from a translated
// client), so Codex upstream session headers always carry valid UUIDs without
// leaking foreign session identifiers.
var codexSessionUUIDNamespace = uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8")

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
	if strings.Contains(path, "/alpha/history/") {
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
	req.Header.Set("User-Agent", codexCLIUserAgent(fp))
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
	case codexRequestResponsesHTTP:
		req.Header.Del("OpenAI-Beta")
		req.Header.Set("Accept", "text/event-stream")
		if req.Header.Get("Content-Type") == "" && req.Body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		ensureCodexResponsesSessionHeaders(req.Header)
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
