package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/clientip"
	"codex-pool-proxy/internal/codexrequest"
	"codex-pool-proxy/internal/dateline"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/wire"
	"github.com/google/uuid"
)

// accountAttempt holds what one account attempt needs to build, send and
// retry its upstream request. body is the attempt's current request body: each
// build starts from it and leaves the final bytes there, where the trace and
// the response sample read them.
type accountAttempt struct {
	h              *proxyHandler
	ctx            context.Context
	in             *http.Request
	targetBase     *url.URL
	outURL         *url.URL
	provider       ProviderDriver
	acc            *Account
	reqID          string
	translateDir   wire.TranslateDirection
	requestedModel string
	userID         string
	conversationID string
	preparation    requestPreparation
	contextBody    []byte
	contextObject  map[string]any
	body           []byte

	originID             string
	rawIncomingBody      []byte
	claudeToolNameMapper map[string]string
}

// upstreamAttemptURL is the upstream URL of an attempt: the provider's path
// under targetBase, with the query the legacy live path and Claude OAuth
// tokens require.
func upstreamAttemptURL(in *http.Request, targetBase *url.URL, provider ProviderDriver, acc *Account) *url.URL {
	outURL := new(url.URL)
	*outURL = *in.URL
	removePoolQueryCredential(outURL)
	outURL.Scheme = targetBase.Scheme
	outURL.Host = targetBase.Host
	// Use provider's NormalizePath method for path handling
	outURL.Path = singleJoin(targetBase.Path, provider.NormalizePath(in.URL.Path))
	if provider.WireFormat() == WireResponses && isCodexLegacyLivePath(in.URL.Path) {
		q := outURL.Query()
		q.Set("intent", "quicksilver")
		q.Set("architecture", "avas")
		outURL.RawQuery = q.Encode()
	}

	// For Claude OAuth tokens, add beta=true query param (required for OAuth to work)
	if provider.Type() == AccountTypeClaude && strings.HasPrefix(acc.AccessToken, "sk-ant-oat") {
		q := outURL.Query()
		q.Set("beta", "true")
		outURL.RawQuery = q.Encode()
	}

	return outURL
}

// buildUpstreamRequest builds the attempt's upstream request with the
// account's current credentials. A retry after a refresh builds it again.
func (a *accountAttempt) buildUpstreamRequest() (*http.Request, error) {
	h, ctx, in, targetBase, outURL := a.h, a.ctx, a.in, a.targetBase, a.outURL
	provider, acc, translateDir := a.provider, a.acc, a.translateDir
	requestedModel, userID, conversationID := a.requestedModel, a.userID, a.conversationID
	preparation, contextBody, contextObject := a.preparation, a.contextBody, a.contextObject
	if err := h.checkAccountUse(userID, acc); err != nil {
		return nil, err
	}
	authAccount := acc
	if provider.WireFormat() == WireResponses && codexrequest.IsResponsesPath(in.URL.Path) {
		authAccount = contextAuthSnapshot(acc)
		a.body = contextBody
		if contextObject != nil {
			prepared, changed, err := h.prepareContextObject(userID, clientip.Get(in), contextObject, authAccount)
			if err != nil {
				return nil, err
			}
			if changed {
				a.body, err = json.Marshal(prepared)
				if err != nil {
					return nil, errContextInvalid
				}
			}
		} else {
			var err error
			a.body, err = h.prepareContextFrame(userID, clientip.Get(in), contextBody, authAccount)
			if err != nil {
				return nil, err
			}
		}
	}
	var body io.Reader
	if len(a.body) > 0 {
		body = bytes.NewReader(a.body)
	}
	outReq, err := http.NewRequestWithContext(ctx, in.Method, outURL.String(), body)
	if err != nil {
		return nil, err
	}

	outReq.Host = targetBase.Host
	outReq.Header = httpwire.CloneHeader(in.Header)
	httpwire.RemoveHopByHopHeaders(outReq.Header)
	removeConflictingProxyHeaders(outReq.Header)
	// A client echo minted by another account is a proxy-chain-only
	// contradiction upstream never sees from real Codex; strip it before
	// this attempt's account sees it.
	h.guardCodexTurnStateEcho(userID, conversationID, acc, outReq.Header)

	// Always overwrite client-provided auth; the proxy is the single source of truth.
	outReq.Header.Del("Authorization")
	outReq.Header.Del("ChatGPT-Account-ID")
	outReq.Header.Del("X-Api-Key") // Remove Claude API key from client (might be pool token)
	// Remove Gemini API key header (we use Bearer auth for pool accounts)
	outReq.Header.Del("x-goog-api-key")
	if provider.Type() == AccountTypeCodex {
		sanitizeCodexUpstreamHeaders(outReq.Header, in.URL.Path, false)
		if classifyCodexRequest(outReq, false) == codexRequestResponsesHTTP {
			seedCodexResponsesSessionFromConversation(outReq.Header, conversationID)
		}
		if requestedModel != "" {
			outReq = withCodexRequestedModel(outReq, requestedModel)
		}
	}

	authAccount.mu.Lock()
	access := authAccount.AccessToken
	authAccount.mu.Unlock()

	if access == "" {
		return nil, fmt.Errorf("account %s has empty access token", acc.ID)
	}

	// Use provider's SetAuthHeaders method for provider-specific auth
	provider.SetAuthHeaders(outReq, authAccount)
	// Native Realtime and GPT Live reject the Codex Responses websocket beta
	// header. Keep it only on the Responses transport that requires it.
	if provider.WireFormat() == WireResponses && isCodexRealtimePath(in.URL.Path) {
		outReq.Header.Del("OpenAI-Beta")
	}
	if setAttemptHeaders := preparation.attemptHeaders; setAttemptHeaders != nil {
		setAttemptHeaders(outReq.Header, requestedModel, conversationID)
	}

	if provider.Type() == AccountTypeClaude && translateDir == wire.TranslateNone && strings.HasPrefix(access, "sk-ant-oat") {
		outReq.Header.Set("anthropic-beta", claudecode.AppendAnthropicBeta(outReq.Header.Get("anthropic-beta"), claudecode.BetaOAuth))
	}

	// When translating, body size changes — remove the client's Content-Length
	// so Go's HTTP client recalculates it from the actual body.
	if translateDir != wire.TranslateNone {
		outReq.Header.Del("Content-Length")
		outReq.ContentLength = int64(len(a.body))
	}

	// Always request uncompressed responses. SSE is a line-oriented text
	// protocol — gzip/br compression breaks incremental frame parsing in
	// sse.InterceptWriter and causes ZlibError in clients (e.g. Bun's
	// fetch) when compressed chunks split across TCP segments. Deleting
	// the header entirely would let Go's transport auto-add gzip, so we
	// must explicitly set identity.
	outReq.Header.Set("Accept-Encoding", "identity")

	// Force uncompressed response for model catalog so we can inject Claude models
	if strings.Contains(in.URL.Path, "codex/models") {
		outReq.Header.Set("Accept-Encoding", "identity")
	}

	// Adjust headers when doing format translation
	if translateDir == wire.TranslateClaudeToOAI || translateDir == wire.TranslateClaudeToResponses {
		// Client sent Claude headers but upstream is OpenAI/Codex — remove Claude-specific headers
		outReq.Header.Del("anthropic-version")
		outReq.Header.Del("anthropic-beta")
		outReq.Header.Del("anthropic-dangerous-direct-browser-access")
		outReq.Header.Del("Sec-Fetch-Mode")
		outReq.Header.Del("Accept-Language")
		outReq.Header.Del("X-App")
		// Remove x-stainless-* headers (Anthropic SDK internals)
		for key := range outReq.Header {
			if strings.HasPrefix(strings.ToLower(key), "x-stainless-") {
				outReq.Header.Del(key)
			}
		}
		// For Codex Responses API, force SSE accept since Codex always streams
		if translateDir == wire.TranslateClaudeToResponses {
			outReq.Header.Set("Accept", "text/event-stream")
		}
	} else if translateDir == wire.TranslateChatToResponses || translateDir == wire.TranslateCompletionsToResponses || translateDir == wire.TranslateImagesToResponses {
		outReq.Header.Set("Accept", "text/event-stream")
		outReq.Header.Set("Content-Type", "application/json")
	} else if translateDir == wire.TranslateOAIToClaude || translateDir == wire.TranslateResponsesToClaude {
		// All Anthropic-compatible providers need the wire translation, but only
		// native Claude OAuth traffic should impersonate Claude Code.
		acceptHeader := "application/json"
		var bodyObj map[string]any
		if json.Unmarshal(a.body, &bodyObj) == nil {
			if s, ok := bodyObj["stream"].(bool); ok && s {
				acceptHeader = "text/event-stream"
			}
		}

		if provider.Type() == AccountTypeClaude {
			isOAuth := strings.HasPrefix(access, "sk-ant-oat")
			is1M := strings.Contains(strings.ToLower(requestedModel), "[1m]")
			isFastMode := false
			if sp, ok := bodyObj["speed"].(string); ok && sp == "fast" {
				isFastMode = true
			}

			// Pace requests per session to avoid burst patterns.
			sessionID := h.claudeIdentity.SessionHeader(in, userID)
			h.pacer.Wait(sessionID)

			acc.mu.Lock()
			accUUID := acc.claude.UUID
			acc.mu.Unlock()
			h.claudeIdentity.InjectMetadata(bodyObj, accUUID, userID, sessionID)
			if !claudecode.HasSystemBlocks(bodyObj) {
				a.body = claudecode.InjectSystemBlocks(bodyObj, a.body)
				_ = json.Unmarshal(a.body, &bodyObj)
			}
			if reordered, err := wire.MarshalAnthropicRequest(bodyObj); err == nil {
				a.body = reordered
			}

			bodyModel := ""
			if m, ok := bodyObj["model"].(string); ok {
				bodyModel = m
			}
			if bodyModel == "" {
				bodyModel = requestedModel
			}

			outReq.Header.Set("anthropic-version", claudecode.AnthropicVersion)
			hasStructuredOutputs := claudecode.RequestHasStructuredOutputs(bodyObj)
			hasTaskBudget := claudecode.RequestHasTaskBudget(bodyObj)
			outReq.Header.Set("anthropic-beta", claudecode.BetaHeader(bodyModel, isOAuth, is1M, isFastMode, hasStructuredOutputs, hasTaskBudget))
			outReq.Header.Set("anthropic-dangerous-direct-browser-access", "true")
			outReq.Header.Set("User-Agent", claudecode.UserAgent())
			outReq.Header.Set("X-Claude-Code-Session-Id", sessionID)
			outReq.Header.Set("X-App", "cli")
			outReq.Header.Set("x-client-request-id", uuid.NewString())
			outReq.Header.Set("Accept", acceptHeader)
			outReq.Header.Set("Accept-Language", "*")
			outReq.Header.Set("Content-Type", "application/json")
			outReq.Header.Set("Sec-Fetch-Mode", "cors")
			claudecode.StainlessHeaders(outReq.Header.Set)
		} else {
			// ZAI and other Anthropic-compatible providers should receive a clean
			// Messages API request without Claude OAuth fingerprint headers.
			if outReq.Header.Get("anthropic-version") == "" {
				outReq.Header.Set("anthropic-version", claudecode.AnthropicVersion)
			}
			outReq.Header.Set("Accept", acceptHeader)
			outReq.Header.Set("Content-Type", "application/json")
			outReq.Header.Del("anthropic-beta")
			outReq.Header.Del("anthropic-dangerous-direct-browser-access")
			outReq.Header.Del("X-Claude-Code-Session-Id")
			outReq.Header.Del("X-App")
			for key := range outReq.Header {
				if strings.HasPrefix(strings.ToLower(key), "x-stainless-") {
					outReq.Header.Del(key)
				}
			}
		}
		outReq.Header.Del("openai-beta")
		outReq.Header.Del("openai-organization")
	}

	if provider.Type() == AccountTypeClaude &&
		translateDir == wire.TranslateNone &&
		strings.HasPrefix(access, "sk-ant-oat") {
		var bodyObj map[string]any
		if json.Unmarshal(a.body, &bodyObj) == nil && !claudecode.IsGenuineClaudeCodeRequest(in, bodyObj) {
			sessionID := h.claudeIdentity.SessionHeader(in, userID)
			acc.mu.Lock()
			accUUID := acc.claude.UUID
			acc.mu.Unlock()
			h.claudeIdentity.InjectMetadata(bodyObj, accUUID, userID, sessionID)
			if _, ok := bodyObj["tools"]; !ok {
				bodyObj["tools"] = []any{}
			}
			if _, ok := bodyObj["temperature"]; !ok {
				bodyObj["temperature"] = 1
			}
			if !claudecode.HasSystemBlocks(bodyObj) {
				a.body = claudecode.InjectSystemBlocks(bodyObj, a.body)
				_ = json.Unmarshal(a.body, &bodyObj)
			}
			if reordered, err := wire.MarshalAnthropicRequest(bodyObj); err == nil {
				a.body = reordered
			}

			model, _ := bodyObj["model"].(string)
			outReq.Header.Set("anthropic-version", claudecode.AnthropicVersion)
			outReq.Header.Set("anthropic-beta", claudecode.BetaHeader(model, true, false, false, claudecode.RequestHasStructuredOutputs(bodyObj), claudecode.RequestHasTaskBudget(bodyObj)))
			outReq.Header.Set("anthropic-dangerous-direct-browser-access", "true")
			outReq.Header.Set("User-Agent", claudecode.UserAgent())
			outReq.Header.Set("X-Claude-Code-Session-Id", sessionID)
			outReq.Header.Set("X-App", "cli")
			outReq.Header.Set("x-client-request-id", uuid.NewString())
			outReq.Header.Set("Accept-Language", "*")
			outReq.Header.Set("Sec-Fetch-Mode", "cors")
			claudecode.StainlessHeaders(outReq.Header.Set)
		}
	}

	if provider.Type() == AccountTypeClaude && strings.HasPrefix(access, "sk-ant-oat") {
		if normalized, hits, changed := dateline.Normalize(a.body); changed {
			a.body = normalized
			if h.cfg.debug.Load() {
				logger.InfoContext(ctx, "normalized Anthropic dateline fingerprints", "count", len(hits))
			}
		}
	}

	// Body fingerprinting and dateline normalization happen after the request
	// is constructed, so replace the reader with the final bytes.
	if len(a.body) > 0 {
		outReq.Body = io.NopCloser(bytes.NewReader(a.body))
		outReq.ContentLength = int64(len(a.body))
		outReq.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(a.body)), nil
		}
		outReq.Header.Del("Content-Length")
	}

	if h.cfg.debug.Load() {
		logger.InfoContext(ctx, "outgoing headers", "provider", string(provider.Type()), "headers", strings.Join(httpwire.DebugHeaderSummary(outReq.Header), " "))
	}

	// Keep the original User-Agent from the client - don't override it
	return outReq, nil
}
