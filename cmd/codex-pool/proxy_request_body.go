package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"codex-pool-proxy/internal/codexrequest"
	"codex-pool-proxy/internal/compaction"
	"codex-pool-proxy/internal/hostedmcp"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/requestjson"
	"codex-pool-proxy/internal/requestlog"
	"codex-pool-proxy/internal/wire"
)

// proxySpooledResponses serves a large or chunked uncompressed Responses
// body from a disk spool instead of memory, rewriting the model on the way
// and routing by it. It reports whether it took the request; when it did,
// the response is written or the client is gone.
func (h *proxyHandler) proxySpooledResponses(w http.ResponseWriter, r *http.Request, admission *policyAdmission, provider ProviderDriver, targetBase *url.URL, reqID, userID, originID string, rt requestlog.Runtime) bool {
	accountType := provider.Type()
	largeOrChunked := r.ContentLength < 0 || r.ContentLength > h.cfg.maxInMemoryBodyBytes
	encoding := strings.TrimSpace(strings.ToLower(r.Header.Get("Content-Encoding")))
	uncompressedJSON := encoding == "" || encoding == "identity"
	isCompact := strings.HasSuffix(httpwire.NormalizePath(r.URL.Path), "/compact")
	if !largeOrChunked || !uncompressedJSON || isCompact {
		return false
	}
	releaseSpool, err := h.acquireLargeReplayBody(r.Context(), r.ContentLength)
	if err != nil {
		return true
	}
	defer releaseSpool()
	rewriteModel := func(model string) string {
		model = strings.TrimSpace(model)
		if resolved, ok := h.aliases.Resolve(model); ok {
			model = resolved
		}
		if base, _, hasSuffix := parseThinkingSuffix(model); hasSuffix {
			model = base
		}
		if routed, _, canonical := h.resolveStreamedModelRoute(r.URL.Path, model); routed != nil && canonical != "" {
			return canonical
		}
		return model
	}
	spoolStarted := rt.Now()
	spooled, spoolErr := streamCodexResponsesRequest(r.Body, h.cfg.maxSpoolBodyBytes, rewriteModel)
	if spoolErr != nil {
		status := http.StatusBadRequest
		if errors.Is(spoolErr, errResponsesSpoolTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, "streaming Responses rewrite: "+spoolErr.Error(), status)
		return true
	}
	defer spooled.Close()
	if spooled.ClientWantsNonStreaming {
		http.Error(w, "oversized Responses requests currently require stream=true", http.StatusBadRequest)
		return true
	}
	if spooled.Model != "" {
		if !h.enforcePolicy(w, admission, func() error { return admission.CheckModel(spooled.Model) }) {
			return true
		}
		if routed, routeBase, _ := h.resolveStreamedModelRoute(r.URL.Path, spooled.Model); routed != nil {
			provider = routed
			targetBase = routeBase
			accountType = routed.Type()
			if !h.enforcePolicy(w, admission, func() error { return admission.CheckProvider(accountType) }) {
				return true
			}
			if h.cfg.debug.Load() {
				logger.InfoContext(r.Context(), "oversized Responses model route", "model", spooled.Model, "provider", string(accountType))
			}
		} else if provider.WireFormat() == WireResponses && !isOpenAIModel(spooled.Model) {
			http.Error(w, fmt.Sprintf("oversized Responses model %q has no routable provider", spooled.Model), http.StatusBadRequest)
			return true
		}
	}
	if sanitize := requestPreparationFor(provider).sanitizeSpooled; sanitize != nil {
		if err := sanitize(spooled); err != nil {
			http.Error(w, fmt.Sprintf("%s request sanitizing error: %v", accountType, err), http.StatusBadRequest)
			return true
		}
	}
	if provider.WireFormat() == WireResponses {
		r = r.WithContext(context.WithValue(r.Context(), contextSpoolKey{}, spooled))
	}
	r.Body = spooled.File
	// Only the disk-backed body remains; generation must not hold a RAM slot.
	releaseSpool()
	r.ContentLength = spooled.Size
	r.Header.Del("Content-Length")
	r.Header.Set("Content-Type", "application/json")
	logger.InfoContext(r.Context(), "disk-streaming Responses request",
		"bytes", spooled.Size, "model", spooled.Model, "provider", string(accountType), "transform_ms", rt.Now().Sub(spoolStarted).Milliseconds())
	h.proxyRequestStreamed(w, r, reqID, userID, originID, provider, targetBase, rt)
	return true
}

// readProxyBody reads the request body into memory, bounded for replay, and
// decodes its content encoding. A large body holds a large-body slot until
// release is called. When it answers the request itself, or the client is
// gone, it releases what it took and returns ok=false.
func (h *proxyHandler) readProxyBody(w http.ResponseWriter, r *http.Request) (bodyBytes, bodySample []byte, release func(), ok bool) {
	releaseLargeBody, err := h.acquireLargeReplayBody(r.Context(), r.ContentLength)
	if err != nil {
		return nil, nil, nil, false
	}
	defer func() {
		if !ok {
			releaseLargeBody()
		}
	}()
	bodyBytes, bodySample, err = httpwire.ReadBodyForReplay(r.Body, h.cfg.maxInMemoryBodyBytes, h.cfg.logBodies, h.cfg.bodyLogLimit)
	if err != nil {
		if errors.Is(err, httpwire.ErrReplayBodyTooLarge) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return nil, nil, nil, false
	}
	if decoded, changed, err := httpwire.DecodeRequestBody(r.Header.Get("Content-Encoding"), bodyBytes, h.cfg.maxInMemoryBodyBytes); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil, nil, nil, false
	} else if changed {
		bodyBytes = decoded
		r.Header.Del("Content-Encoding")
		r.Header.Del("Content-Length")
		r.ContentLength = int64(len(bodyBytes))
	}
	return bodyBytes, bodySample, releaseLargeBody, true
}

// normalizeResponsesBody prepares the body the upstream receives. For a
// Responses provider it reuses the parsed client body when no translator
// changed the bytes, turns a compaction into a Responses turn, prepares a
// plain public Responses body, or else filters hosted MCP, and keeps the
// prepared object in the request context. Every body then gets its null
// schema "required" lists normalized and the provider's own preparation.
// When it answers the request itself, it returns ok=false.
func normalizeResponsesBody(w http.ResponseWriter, r *http.Request, provider ProviderDriver, translateDir wire.TranslateDirection, requestedModel string, bodyBytes, inspect []byte, originalObject map[string]any) (_ *http.Request, _ []byte, imageGenerationRequest, compactRequest, ok bool) {
	var err error
	compactRequest = provider.WireFormat() == WireResponses && r.Method == http.MethodPost && compaction.IsPath(r.URL.Path)
	if provider.WireFormat() == WireResponses {
		// Byte-oriented translators retain their contracts. Reuse the original
		// tree only when none of them changed the body; decode changed bytes once.
		upstreamObject := originalObject
		if !bytes.Equal(bodyBytes, inspect) {
			upstreamObject = nil
			if json.Unmarshal(bodyBytes, &upstreamObject) != nil {
				upstreamObject = nil
			}
		}
		if compactRequest && upstreamObject == nil {
			http.Error(w, "compaction request must be a JSON object", http.StatusBadRequest)
			return nil, nil, false, false, false
		}
		if upstreamObject != nil && codexrequest.IsResponsesPath(r.URL.Path) {
			changed := false
			if compactRequest {
				if err := compaction.PrepareRequest(r, upstreamObject); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return nil, nil, false, false, false
				}
				changed = true
			} else if translateDir == wire.TranslateNone && (strings.HasPrefix(r.URL.Path, "/v1/responses") || strings.HasPrefix(r.URL.Path, "/responses")) {
				codexrequest.PrepareResponsesObject(upstreamObject)
				changed = true
			} else {
				changed = hostedmcp.StripFromRequest(upstreamObject)
			}
			// Retain the original envelope for revalidation on each account attempt.
			r = r.WithContext(context.WithValue(r.Context(), contextFrameKey{}, upstreamObject))
			if changed {
				bodyBytes, err = json.Marshal(upstreamObject)
				if err != nil {
					http.Error(w, "hosted MCP request filtering error: "+err.Error(), http.StatusBadRequest)
					return nil, nil, false, false, false
				}
			}
		}
		imageGenerationRequest = requestjson.HasImageGenerationTool(upstreamObject)
	}

	bodyBytes = wire.NormalizeResponsesSchemaBody(bodyBytes)
	if prepare := requestPreparationFor(provider).prepareBody; prepare != nil {
		bodyBytes, err = prepare(r.URL.Path, requestedModel, bodyBytes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return nil, nil, false, false, false
		}
	}
	return r, bodyBytes, imageGenerationRequest, compactRequest, true
}
