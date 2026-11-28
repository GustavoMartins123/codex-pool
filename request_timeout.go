package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"codex-pool-proxy/internal/requestjson"
)

// clientOrDefaultTimeout picks the request timeout. If the client sent X-Stainless-Timeout
// (Anthropic SDK), use that. Otherwise fall back to streaming vs non-streaming defaults.
func clientOrDefaultTimeout(r *http.Request, reqTimeout, streamTimeout time.Duration, body []byte) time.Duration {
	var obj any
	if json.Unmarshal(body, &obj) != nil {
		obj = nil
	}
	request, _ := obj.(map[string]any)
	stream, _ := request["stream"].(bool)
	return timeoutForRequestIntent(r, reqTimeout, streamTimeout, requestIntent{
		stream: stream,
		image:  requestjson.HasImageGenerationTool(obj),
	})
}

type requestIntent struct {
	stream bool
	image  bool
}

func timeoutForRequestIntent(r *http.Request, reqTimeout, streamTimeout time.Duration, intent requestIntent) time.Duration {
	const codexExpectedStreamTimeout = 5 * time.Minute

	isStreaming := intent.stream || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
	isImageGeneration := intent.image

	// Streaming requests can run for a long time. Use the configured stream
	// timeout only; a zero value means no hard cap.
	if isStreaming {
		return streamTimeout
	}

	const maxClientRequestTimeout = 10 * time.Minute

	// Honour SDK/client-requested timeouts for non-streaming requests, but do
	// not let short 60s/120s client defaults cut off image generation before
	// Codex's expected 300s window. Bound against arbitrary client values to prevent
	// lingering connection denial-of-service.
	if v := r.Header.Get("X-Stainless-Timeout"); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 {
			requested := time.Duration(secs * float64(time.Second))
			if requested > maxClientRequestTimeout {
				requested = maxClientRequestTimeout
			}
			if isImageGeneration && requested < codexExpectedStreamTimeout {
				return codexExpectedStreamTimeout
			}
			return requested
		}
	}
	if isImageGeneration && reqTimeout > 0 && reqTimeout < codexExpectedStreamTimeout {
		return codexExpectedStreamTimeout
	}
	return reqTimeout
}
