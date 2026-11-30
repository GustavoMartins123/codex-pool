package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"

	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/requestlog"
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
				log.Printf("[%s] oversized Responses model-route: model=%s provider=%s", reqID, spooled.Model, accountType)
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
	log.Printf("[%s] disk-streaming Responses request: bytes=%d model=%s provider=%s transform_ms=%d",
		reqID, spooled.Size, spooled.Model, accountType, rt.Now().Sub(spoolStarted).Milliseconds())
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
