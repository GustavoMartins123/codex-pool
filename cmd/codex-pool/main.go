package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"codex-pool-proxy/internal/bruteforce"
	"codex-pool-proxy/internal/claudecode"
	"codex-pool-proxy/internal/clientip"
	"codex-pool-proxy/internal/effortcap"
	"codex-pool-proxy/internal/errclass"
	"codex-pool-proxy/internal/logredact"
	"codex-pool-proxy/internal/modelalias"
	"codex-pool-proxy/internal/pacing"
	"codex-pool-proxy/internal/pooltoken"
	"codex-pool-proxy/internal/pricing"
	"codex-pool-proxy/internal/recenterrors"
	"codex-pool-proxy/internal/routing"
	"codex-pool-proxy/internal/sse"
	"codex-pool-proxy/internal/wire"
	"codex-pool-proxy/internal/wslifecycle"
)

func main() {
	// Before anything can log: the pool has hundreds of log call sites and the
	// stdlib logger offers no per-call redaction hook, so the output stream
	// itself is wrapped. logredact.Install is idempotent.
	logredact.Install()
	if err := prepareStartupEnvironment(os.Args[1:], os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		log.Fatalf("startup environment: %v", err)
	}
	shutdownCtx, stopShutdownSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopShutdownSignals()
	cfg := buildConfig()
	if err := runProxy(shutdownCtx, cfg); err != nil {
		log.Fatal(err)
	}
}

type proxyHandler struct {
	passportConfig      passportConfig
	ipAccess            clientip.Policy
	qwenCloudTokens     qwenCloudTokenCache
	logins              providerLogins
	antigravityReplay   antigravityReplayCache
	claudeIdentity      claudecode.Identity
	verificationRuntime verificationRuntimeCache

	requestQueue         *fairQueue
	cfg                  *config
	transport            http.RoundTripper
	codexTransport       http.RoundTripper
	antigravityTransport http.RoundTripper
	refreshTransport     http.RoundTripper // Separate transport for refresh ops (may use proxy)
	codexTransports      codexTransportPool
	pool                 *poolState
	passport             *PassportStore
	registry             *ProviderRegistry
	store                *usageStore
	nativeContext        *nativeContext
	contextHandoff       *conversationHandoffStore
	duckAnalytics        *DuckAnalytics
	pricing              *pricing.PricingData
	aliases              *modelalias.Aliases
	effortCap            *effortcap.Cap
	bruteForce           *bruteforce.Tracker
	signIn               *passportSignIn
	metrics              *metrics
	routeTraces          *routeTraceStore
	experiments          *experimentTracker
	trafficShadow        *trafficShadowRuntime
	poolAuto             *PoolAutoOrchestrator
	recent               *recenterrors.Ring
	inflight             int64
	startTime            time.Time
	pacer                *pacing.Pacer // Per-session request pacing
	webSocketRegistryMu  sync.Mutex
	webSockets           *wslifecycle.Registry
	runnerBroker         *sessionBroker
	eventHeartbeat       time.Duration // SSE re-auth interval override for tests; zero uses 15s
	// Large JSON rewrites temporarily hold several copies of a request. This
	// deliberately serializes only those requests on a small production host.
	largeReplayBodies chan struct{}

	refreshCoordinator accountRefreshCoordinator

	usagePollMu sync.Mutex
	signals     *signalRoom

	turnStates codexTurnStates

	fanoutToken fanoutToken
}

const largeReplayBodyThreshold = 8 * 1024 * 1024

// acquireLargeReplayBody serializes requests whose JSON rewrite retains large
// raw, decoded, and re-marshaled copies simultaneously. Small requests remain
// fully concurrent. A missing channel keeps lightweight test handlers working.
func (h *proxyHandler) acquireLargeReplayBody(ctx context.Context, contentLength int64) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if h == nil || h.largeReplayBodies == nil || contentLength >= 0 && contentLength <= largeReplayBodyThreshold {
		return func() {}, nil
	}
	select {
	case h.largeReplayBodies <- struct{}{}:
		return sync.OnceFunc(func() { <-h.largeReplayBodies }), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *proxyHandler) pickUpstream(path string, headers http.Header) (ProviderDriver, *url.URL) {
	// Check headers first - Anthropic requests have X-Api-Key or anthropic-* headers
	if headers.Get("X-Api-Key") != "" {
		// X-Api-Key is used by Anthropic Claude API
		if provider := h.registry.ForType(AccountTypeClaude); provider != nil {
			return provider, provider.UpstreamURL(path)
		}
		return nil, nil
	}
	// Check for any anthropic-* headers (version, beta, etc.)
	for key := range headers {
		if strings.HasPrefix(strings.ToLower(key), "anthropic-") {
			if provider := h.registry.ForType(AccountTypeClaude); provider != nil {
				return provider, provider.UpstreamURL(path)
			}
			return nil, nil
		}
	}

	provider := h.registry.ForPath(path)
	if provider == nil {
		return nil, nil
	}
	return provider, provider.UpstreamURL(path)
}

func (h *proxyHandler) isOperatorOrAdmin(r *http.Request) bool {
	if h == nil || r == nil {
		return false
	}
	if h.verifyBreakGlass(r) == breakGlassValid {
		return true
	}
	if h.passport != nil {
		if principal, _ := h.passport.authenticate(r); principal != nil && principal.Kind == PrincipalOperator {
			return true
		}
	}
	return false
}

func extractConversationIDFromHeaders(headers http.Header) string {
	for _, key := range []string{
		"session_id",
		"Session_id",
		"Session-Id",
		"Thread-Id",
		"conversation_id",
		"Conversation_id",
		"prompt_cache_key",
		"x-codex-conversation-id",
	} {
		if value := strings.TrimSpace(headers.Get(key)); value != "" {
			return value
		}
		for actualKey, values := range headers {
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

// pinConversationToCyberAccess pins owner's conversation to a cyber_access
// account; the pin binds only owner's requests.
func (h *proxyHandler) pinConversationToCyberAccess(owner, conversationID string, accountType AccountType, requiredPlan, clientIP, currentAccountID, reqID string) bool {
	if conversationID == "" || accountType != AccountTypeCodex {
		return false
	}
	exclude := map[string]bool{}
	if currentAccountID != "" {
		exclude[currentAccountID] = true
	}
	acc := h.pool.selectRoute(routing.Request{
		Mode: routing.MatchCyberAccess, Exclude: exclude, Provider: string(accountType),
		RequiredPlan: requiredPlan, ClientIP: clientIP,
	}).Account
	if acc == nil {
		if h.cfg.debug.Load() {
			log.Printf("[%s] cyber_policy seen for conversation %s, but no cyber_access account is available", reqID, conversationID)
		}
		return false
	}
	if err := h.pool.pinForUser(owner, conversationID, acc.ID); err != nil {
		return false
	}
	if h.cfg.debug.Load() {
		log.Printf("[%s] pinned conversation %s to cyber_access account %s after cyber_policy", reqID, conversationID, acc.ID)
	}
	return true
}

// shouldRetryBufferedSSEForCyberPolicy decides whether a buffered
// SSE-translation response that hit cyber_policy mid-stream should be
// discarded and retried against a cyber_access account on the next
// attempt of the request loop. Returns true only when (a) we already
// pinned the conversation to a cyber account during this attempt's SSE
// callback (meaning a candidate exists), (b) we actually saw a
// cyber_policy event (gated by acc not being CyberAccess), and (c) the
// caller has retries left. The buffered translator output is empty in
// this case anyway, so retrying is strictly better UX than writing the
// empty translation.
func (h *proxyHandler) shouldRetryBufferedSSEForCyberPolicy(cyberPinned bool, attempt, attempts int, acc *Account, reqID, label string) bool {
	if !cyberPinned || attempt >= attempts || acc == nil || acc.codex.CyberAccess {
		return false
	}
	log.Printf("[%s] buffered %s SSE saw cyber_policy on account %s; retrying on cyber_access account", reqID, label, acc.ID)
	if h.metrics != nil {
		h.metrics.incCyberPolicy(acc.ID, "retry_buffered")
	}
	return true
}

// wrapBufferedSSEWithCyberDetector returns a writer that forwards SSE
// bytes to the buffered translator under, but also drops cyber_policy
// events and flips *cyberPinned when one is seen. Used by the
// non-streaming buffered paths where we can't synthesize a refusal
// inline (the buffered translator owns the final shape) — the loop's
// retry mechanism then discards the buffer and tries a cyber account.
func (h *proxyHandler) wrapBufferedSSEWithCyberDetector(under io.Writer, accountType AccountType, acc *Account, owner, conversationID, requiredPlan, originIP, reqID string, cyberPinned *bool) io.Writer {
	if accountType != AccountTypeCodex || acc == nil || acc.codex.CyberAccess {
		return under
	}
	return &sse.InterceptWriter{
		W: under,
		OnEvent: func(eventData []byte) (bool, bool) {
			if !errclass.IsCyberPolicy(eventData) {
				return false, false
			}
			if h.metrics != nil {
				h.metrics.incCyberPolicy(acc.ID, "suppressed_buffered")
			}
			if h.pinConversationToCyberAccess(owner, conversationID, accountType, requiredPlan, originIP, acc.ID, reqID) {
				if cyberPinned != nil {
					*cyberPinned = true
				}
			}
			return true, true
		},
	}
}

func removeConflictingProxyHeaders(h http.Header) {
	// Remove ALL Cloudflare headers (Cf-*), pool-internal control/auth headers
	// (X-Pool-*, X-Codex-Pool-*), and reverse-proxy forwarding headers
	// (X-Forwarded-*) so neither proxy infrastructure nor pool metadata leaks
	// to upstream providers.
	for key := range h {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "cf-") ||
			strings.HasPrefix(lower, "x-pool-") ||
			strings.HasPrefix(lower, "x-codex-pool-") ||
			strings.HasPrefix(lower, "x-forwarded-") {
			h.Del(key)
		}
	}
	h.Del("Cdn-Loop")
	// Remove proxy/forwarding headers added by Caddy or Cloudflare
	h.Del("Forwarded")
	h.Del("X-Real-Ip")
	h.Del("Via")
	h.Del("True-Client-Ip")
	// Pool credentials and pool-internal selectors authenticate or route the
	// client inside the pool and never reach an upstream. Account cookies are
	// added after this cleanup.
	h.Del("Cookie")
	h.Del("X-Admin-Token")
	h.Del("X-Codex-Conversation-Id")
}

// removePoolQueryCredential drops a pool Gemini API key passed as ?key=,
// which authenticated the client to the pool. A provider's own key in that
// parameter is left in place.
func removePoolQueryCredential(u *url.URL) {
	if u == nil || u.RawQuery == "" {
		return
	}
	q := u.Query()
	keys := q["key"]
	if len(keys) == 0 {
		return
	}
	kept := keys[:0]
	for _, key := range keys {
		if !strings.HasPrefix(key, pooltoken.GeminiAPIKeyPrefix) {
			kept = append(kept, key)
		}
	}
	if len(kept) == len(keys) {
		return
	}
	if len(kept) == 0 {
		q.Del("key")
	} else {
		q["key"] = kept
	}
	u.RawQuery = q.Encode()
}

func normalizePath(basePath, incoming string) string {
	if basePath == "" || basePath == "/" {
		return incoming
	}
	if strings.HasPrefix(incoming, basePath) {
		trimmed := strings.TrimPrefix(incoming, basePath)
		if !strings.HasPrefix(trimmed, "/") {
			trimmed = "/" + trimmed
		}
		return trimmed
	}
	return incoming
}

func singleJoin(basePath, reqPath string) string {
	if basePath == "" || basePath == "/" {
		return reqPath
	}
	if strings.HasSuffix(basePath, "/") && strings.HasPrefix(reqPath, "/") {
		return basePath + strings.TrimPrefix(reqPath, "/")
	}
	if !strings.HasSuffix(basePath, "/") && !strings.HasPrefix(reqPath, "/") {
		return basePath + "/" + reqPath
	}
	return basePath + reqPath
}

// looksLikeProviderCredential checks if a token looks like a real provider credential
// that should be passed through directly rather than replaced with pool credentials.
func looksLikeProviderCredential(authHeader string) (bool, AccountType) {
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return false, ""
	}
	token := strings.TrimPrefix(authHeader, "Bearer ")
	if token == "" {
		return false, ""
	}

	// Pool-generated Claude tokens should NOT be passed through. The retired
	// legacy prefix is matched literally so stale tokens never reach upstream.
	if strings.HasPrefix(token, pooltoken.ClaudeTokenPrefix) || strings.HasPrefix(token, "sk-ant-api-pool-") {
		return false, ""
	}

	// Claude/Anthropic API keys: sk-ant-api* or sk-ant-oat* (OAuth tokens)
	if strings.HasPrefix(token, "sk-ant-") {
		return true, AccountTypeClaude
	}

	// OpenAI-style API keys: sk-proj-*, sk-* (but not sk-ant-)
	if strings.HasPrefix(token, "sk-proj-") || (strings.HasPrefix(token, "sk-") && !strings.HasPrefix(token, "sk-ant-")) {
		return true, AccountTypeCodex
	}

	// Google OAuth tokens typically start with ya29. (access tokens)
	// But NOT pool tokens which are ya29.pool-*
	if strings.HasPrefix(token, "ya29.") && !strings.HasPrefix(token, "ya29.pool-") {
		return true, AccountTypeGemini
	}

	return false, ""
}

// isClaudePoolToken checks if the auth header contains a pool-generated Claude token.
// Returns (isPoolToken, userID) if valid.
func isClaudePoolToken(secret, authHeader string) (bool, string) {
	if secret == "" {
		return false, ""
	}
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return false, ""
	}
	token := strings.TrimPrefix(authHeader, "Bearer ")
	userID, _, valid := pooltoken.ParseClaudeToken(secret, token)
	return valid, userID
}

// labelEventStream names the content type of an event stream that the
// upstream sent without one (the Codex backend does), so clients do not get
// the text/plain the HTTP server would sniff from the first bytes.
func labelEventStream(header http.Header) {
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "text/event-stream")
	}
}

func applyStreamingResponseHeaders(header http.Header) {
	labelEventStream(header)
	header.Set("X-Accel-Buffering", "no")
	header.Set("Connection", "keep-alive")
	cacheControl := header.Get("Cache-Control")
	if cacheControl == "" {
		header.Set("Cache-Control", "no-cache, no-transform")
	} else if !strings.Contains(strings.ToLower(cacheControl), "no-transform") {
		header.Set("Cache-Control", cacheControl+", no-transform")
	}
}

func shouldSampleResponseBodyForRequest(provider Codec, acc *Account, path string, resp *http.Response, translateDir wire.TranslateDirection, conversationID string, logBodies bool) bool {
	if provider == nil || resp == nil {
		return true
	}
	if logBodies || translateDir != wire.TranslateNone || conversationID != "" {
		return true
	}
	if !provider.DetectsSSE(path, resp.Header.Get("Content-Type")) {
		return true
	}
	if provider.WireFormat() == WireResponses {
		if acc != nil && !acc.codex.CyberAccess {
			return true
		}
		return conversationID == ""
	}
	return false
}
