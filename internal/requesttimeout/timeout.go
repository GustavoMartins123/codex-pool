// Package requesttimeout picks how long the proxy waits for an upstream
// answer, from the client request and the configured defaults.
package requesttimeout

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"codex-pool-proxy/internal/requestjson"
)

// FromBody picks the request timeout. If the client sent X-Stainless-Timeout
// (Anthropic SDK), use that. Otherwise fall back to streaming vs non-streaming defaults.
func FromBody(r *http.Request, reqTimeout, streamTimeout time.Duration, body []byte) time.Duration {
	var obj any
	if json.Unmarshal(body, &obj) != nil {
		obj = nil
	}
	request, _ := obj.(map[string]any)
	stream, _ := request["stream"].(bool)
	return For(r, reqTimeout, streamTimeout, Intent{
		Stream: stream,
		Image:  requestjson.HasImageGenerationTool(obj),
	})
}

// Intent is what the request body says about the expected answer.
type Intent struct {
	Stream bool
	Image  bool
}

// For picks the timeout for a request whose intent is already known.
func For(r *http.Request, reqTimeout, streamTimeout time.Duration, intent Intent) time.Duration {
	const codexExpectedStreamTimeout = 5 * time.Minute

	isStreaming := intent.Stream || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
	isImageGeneration := intent.Image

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
