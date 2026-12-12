// Package codexrequest adapts client requests to the shapes the Codex
// (ChatGPT OAuth) backend accepts.
package codexrequest

import (
	"encoding/json"
	"strings"

	"codex-pool-proxy/internal/hostedmcp"
	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/wire"
)

func MapResponsesPath(in string) string {
	// Only public/v1 Responses paths map to ChatGPT's /responses join form.
	// /backend-api/codex/responses must keep the /codex/responses suffix so
	// CodexProvider.NormalizePath + whamBase still produce
	// https://chatgpt.com/backend-api/codex/responses (not /backend-api/responses).
	switch {
	case strings.HasPrefix(in, "/v1/responses/compact") || strings.HasPrefix(in, "/responses/compact"):
		return "/responses/compact"
	case in == "/v1/responses" || in == "/responses":
		return "/responses"
	default:
		return ""
	}
}

// IsResponsesPath reports Codex-shaped Responses endpoints, including the
// private ChatGPT backend path clients often configure as OPENAI_BASE_URL.
// Oversized/chunked requests on these paths must still model-route: without
// that, Grok/Kimi/etc. are forwarded to ChatGPT and fail with
// "not supported when using Codex with a ChatGPT account".
func IsResponsesPath(path string) bool {
	path = httpwire.NormalizePath(path)
	if path == "/responses" || path == "/v1/responses" ||
		strings.HasPrefix(path, "/responses/") || strings.HasPrefix(path, "/v1/responses/") {
		return true
	}
	if path == "/backend-api/codex/responses" || strings.HasPrefix(path, "/backend-api/codex/responses/") {
		return true
	}
	if path == "/api/codex/responses" || strings.HasPrefix(path, "/api/codex/responses/") {
		return true
	}
	return false
}

func NeedsBodyRewrite(path string) bool {
	return strings.HasPrefix(path, "/v1/messages") ||
		strings.HasPrefix(path, "/v1/chat/completions") ||
		strings.HasPrefix(path, "/v1/completions")
}

func EnsureInstructions(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	PrepareResponsesObject(obj)
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

func PrepareResponsesObject(obj map[string]any) {
	if obj == nil {
		return
	}
	if v, ok := obj["instructions"]; !ok || v == nil {
		if hasDeveloperMessage(obj["input"]) {
			delete(obj, "instructions")
		} else {
			obj["instructions"] = ""
		}
	}
	obj["store"] = false
	obj["stream"] = true
	prepareSchemas(obj)
	wire.SanitizeCodexResponsesParams(obj)
	wire.EnsureCodexReasoningInclude(obj)
	if input, ok := obj["input"].(string); ok {
		obj["input"] = []any{
			map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]any{"type": "input_text", "text": input},
				},
			},
		}
	}
	hostedmcp.StripFromRequest(obj)
}

func hasDeveloperMessage(input any) bool {
	items, ok := input.([]any)
	if !ok {
		return false
	}
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		itemType, _ := item["type"].(string)
		if itemType != "" && itemType != "message" {
			continue
		}
		if role, _ := item["role"].(string); role == "developer" {
			return true
		}
	}
	return false
}

func prepareSchemas(obj map[string]any) {
	if text, _ := obj["text"].(map[string]any); text != nil {
		if format, _ := text["format"].(map[string]any); format != nil {
			if schema, _ := format["schema"].(map[string]any); schema != nil {
				format["schema"] = wire.PrepareCodexJSONSchema(schema)
			}
		}
	}
	if tools, ok := obj["tools"].([]any); ok {
		for _, raw := range tools {
			tool, _ := raw.(map[string]any)
			if tool == nil {
				continue
			}
			if params, _ := tool["parameters"].(map[string]any); params != nil {
				tool["parameters"] = wire.PrepareCodexJSONSchema(params)
			}
			if fn, _ := tool["function"].(map[string]any); fn != nil {
				if params, _ := fn["parameters"].(map[string]any); params != nil {
					fn["parameters"] = wire.PrepareCodexJSONSchema(params)
				}
			}
		}
	}
}

func Rewrite(path string, body []byte) (rewrittenPath string, rewrittenBody []byte, err error) {
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		rewritten, err := wire.AnthropicRequestToResponses(body)
		if err != nil {
			return path, nil, err
		}
		return "/v1/responses", sanitizeRewrittenBody(rewritten), nil
	case strings.HasPrefix(path, "/v1/chat/completions"):
		rewritten, err := wire.OpenAIChatRequestToResponses(body)
		if err != nil {
			return path, nil, err
		}
		return "/v1/responses", sanitizeRewrittenBody(rewritten), nil
	case strings.HasPrefix(path, "/v1/completions"):
		rewritten, err := wire.OpenAICompletionsRequestToResponses(body)
		if err != nil {
			return path, nil, err
		}
		return "/v1/responses", sanitizeRewrittenBody(rewritten), nil
	default:
		return path, body, nil
	}
}

func sanitizeRewrittenBody(body []byte) []byte {
	var obj map[string]any
	if len(body) == 0 || json.Unmarshal(body, &obj) != nil {
		return body
	}
	prepareSchemas(obj)
	wire.SanitizeCodexResponsesParams(obj)
	wire.EnsureCodexReasoningInclude(obj)
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}
