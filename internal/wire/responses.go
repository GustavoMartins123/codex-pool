package wire

import (
	"encoding/json"
	"fmt"
	"strings"

	"codex-pool-proxy/internal/jsonvalue"
)

// OpenAIChatRequestToResponses converts an OpenAI Chat Completions request
// body to the Responses API format used by the Codex backend.
func OpenAIChatRequestToResponses(body []byte) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("parse chat completions request: %w", err)
	}

	out := map[string]any{}

	// model -> model
	if m, ok := req["model"].(string); ok {
		out["model"] = m
	}

	// messages -> input + instructions
	messages, _ := req["messages"].([]any)
	var input []any
	var instructions string
	for _, msg := range messages {
		m, ok := msg.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)

		switch role {
		case "system", "developer":
			// System messages become instructions
			if text := extractTextContent(m); text != "" {
				if instructions != "" {
					instructions += "\n"
				}
				instructions += text
			}

		case "user":
			item := map[string]any{
				"type": "message",
				"role": "user",
			}
			content := convertOAIContentToResponsesContent(m["content"])
			item["content"] = content
			input = append(input, item)

		case "assistant":
			if text := extractTextContent(m); text != "" {
				input = append(input, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "output_text", "text": text},
					},
				})
			}
			if toolCalls, ok := m["tool_calls"].([]any); ok && len(toolCalls) > 0 {
				for _, tc := range toolCalls {
					call, ok := tc.(map[string]any)
					if !ok {
						continue
					}
					fn, _ := call["function"].(map[string]any)
					if fn == nil {
						continue
					}
					callID, _ := call["id"].(string)
					name, _ := fn["name"].(string)
					args, _ := fn["arguments"].(string)
					input = append(input, map[string]any{
						"type":      "function_call",
						"call_id":   callID,
						"name":      name,
						"arguments": args,
					})
				}
			} else if fn, ok := m["function_call"].(map[string]any); ok && fn != nil {
				name, _ := fn["name"].(string)
				args, _ := fn["arguments"].(string)
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   "fc_" + name,
					"name":      name,
					"arguments": args,
				})
			} else if extractTextContent(m) == "" {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": convertOAIContentToResponsesContent(m["content"]),
				})
			}

		case "tool":
			// Tool result -> function_call_output
			callID, _ := m["tool_call_id"].(string)
			text := extractTextContent(m)
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  text,
			})
		case "function":
			name, _ := m["name"].(string)
			text := extractTextContent(m)
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": "fc_" + name,
				"output":  text,
			})
		}
	}

	// Codex backend requires the instructions field, even if empty.
	out["instructions"] = instructions
	if len(input) > 0 {
		out["input"] = input
	}

	// Codex backend requires stream=true always; the proxy handles
	// non-streaming by buffering SSE events and assembling a final response.
	out["stream"] = true

	// tools/functions -> Responses tools
	if responsesTools := convertOpenAIToolsToResponses(req); len(responsesTools) > 0 {
		out["tools"] = responsesTools
	}

	// tool_choice -> Responses tool_choice
	if v, ok := req["tool_choice"]; ok {
		if choice := convertOpenAIToolChoiceToResponses(v); choice != nil {
			out["tool_choice"] = choice
		}
	}

	if v, ok := req["parallel_tool_calls"].(bool); ok {
		out["parallel_tool_calls"] = v
	}

	if reasoning := extractOpenAIReasoning(req); reasoning != nil {
		out["reasoning"] = reasoning
	}
	if include, ok := req["include"].([]any); ok && len(include) > 0 {
		out["include"] = include
	}
	EnsureCodexReasoningInclude(out)

	if format := convertOpenAIResponseFormatToResponses(req["response_format"]); format != nil {
		out["text"] = map[string]any{"format": format}
	}

	// stop -> stop (pass through if present, but Responses API doesn't typically use it)

	// Codex backend requires store=false
	out["store"] = false

	// Pass through any Codex-specific fields
	for _, key := range []string{"conversation_id", "prompt_cache_key", "previous_response_id"} {
		if v, ok := req[key]; ok {
			out[key] = v
		}
	}

	// NOTE: max_tokens / max_completion_tokens and sampling params like
	// temperature/top_p are intentionally not forwarded. The ChatGPT Codex
	// backend rejects those OpenAI API fields instead of ignoring them.
	SanitizeCodexResponsesParams(out)

	return json.Marshal(out)
}

func convertOpenAIToolsToResponses(req map[string]any) []any {
	var responsesTools []any
	if tools, ok := req["tools"].([]any); ok {
		for _, t := range tools {
			tool, ok := t.(map[string]any)
			if !ok {
				continue
			}
			if hosted := normalizeOpenAIHostedWebSearchTool(tool); hosted != nil {
				responsesTools = append(responsesTools, hosted)
				continue
			}
			if typ, _ := tool["type"].(string); typ != "function" {
				continue
			}
			fn, _ := tool["function"].(map[string]any)
			if fn == nil {
				continue
			}
			if rt := convertOpenAIFunctionTool(fn); rt != nil {
				responsesTools = append(responsesTools, rt)
			}
		}
	}
	if functions, ok := req["functions"].([]any); ok {
		for _, raw := range functions {
			fn, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if rt := convertOpenAIFunctionTool(fn); rt != nil {
				responsesTools = append(responsesTools, rt)
			}
		}
	}
	return responsesTools
}

func convertOpenAIFunctionTool(fn map[string]any) map[string]any {
	name, _ := fn["name"].(string)
	if name == "" {
		return nil
	}
	rt := map[string]any{"type": "function", "name": name}
	if desc, _ := fn["description"].(string); desc != "" {
		rt["description"] = desc
	}
	if params, _ := fn["parameters"].(map[string]any); params != nil {
		rt["parameters"] = PrepareCodexJSONSchema(params)
	}
	if strict, ok := fn["strict"].(bool); ok {
		rt["strict"] = strict
	}
	return rt
}

func convertOpenAIResponseFormatToResponses(raw any) map[string]any {
	format, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	typ, _ := format["type"].(string)
	switch typ {
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		jsonSchema, _ := format["json_schema"].(map[string]any)
		if jsonSchema == nil {
			return nil
		}
		out := map[string]any{"type": "json_schema"}
		for _, key := range []string{"name", "description", "strict"} {
			if v, ok := jsonSchema[key]; ok {
				out[key] = v
			}
		}
		if schema, _ := jsonSchema["schema"].(map[string]any); schema != nil {
			out["schema"] = PrepareCodexJSONSchema(schema)
		}
		return out
	default:
		return nil
	}
}

func normalizeOpenAIToolSchema(schema map[string]any) map[string]any {
	return PrepareCodexJSONSchema(schema)
}

// NormalizeResponsesSchemaBody rewrites a Responses request body so no
// schema carries a null "required". Clients built on MCP tool registries and
// TypeScript JSON-schema helpers emit "required": null for a schema with no
// mandatory fields, which Codex and Grok reject. Applied after translation so
// it also covers bodies rebuilt from Claude or Chat Completions input.
func NormalizeResponsesSchemaBody(body []byte) []byte {
	var obj map[string]any
	if len(body) == 0 || json.Unmarshal(body, &obj) != nil {
		return body
	}

	changed := false
	if text, _ := obj["text"].(map[string]any); text != nil {
		if format, _ := text["format"].(map[string]any); format != nil {
			if schema, _ := format["schema"].(map[string]any); schema != nil && normalizeRequiredArrays(schema) {
				changed = true
			}
		}
	}
	if tools, _ := obj["tools"].([]any); tools != nil {
		for _, raw := range tools {
			tool, _ := raw.(map[string]any)
			if tool == nil {
				continue
			}
			if params, _ := tool["parameters"].(map[string]any); params != nil && normalizeRequiredArrays(params) {
				changed = true
			}
			if fn, _ := tool["function"].(map[string]any); fn != nil {
				if params, _ := fn["parameters"].(map[string]any); params != nil && normalizeRequiredArrays(params) {
					changed = true
				}
			}
		}
	}
	if !changed {
		return body
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return encoded
}

// normalizeRequiredArrays replaces a null "required" at any depth and
// reports whether anything changed, so callers can skip re-encoding.
func normalizeRequiredArrays(value any) bool {
	switch node := value.(type) {
	case map[string]any:
		changed := false
		if required, ok := node["required"]; ok && required == nil {
			node["required"] = []any{}
			changed = true
		}
		for _, child := range node {
			if normalizeRequiredArrays(child) {
				changed = true
			}
		}
		return changed
	case []any:
		changed := false
		for _, child := range node {
			if normalizeRequiredArrays(child) {
				changed = true
			}
		}
		return changed
	default:
		return false
	}
}

func PrepareCodexJSONSchema(schema map[string]any) map[string]any {
	return prepareCodexJSONSchemaValue(schema).(map[string]any)
}

func prepareCodexJSONSchemaValue(v any) any {
	switch node := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(node)+2)
		for k, child := range node {
			if k == "required" && child == nil {
				out[k] = []any{}
				continue
			}
			out[k] = prepareCodexJSONSchemaValue(child)
		}
		if typ, _ := out["type"].(string); typ == "object" {
			if _, ok := out["properties"]; !ok {
				out["properties"] = map[string]any{}
			}
			if _, ok := out["additionalProperties"]; !ok {
				out["additionalProperties"] = false
			}
		}
		return out
	case []any:
		out := make([]any, len(node))
		for i, child := range node {
			out[i] = prepareCodexJSONSchemaValue(child)
		}
		return out
	default:
		return v
	}
}

func normalizeOpenAIHostedWebSearchTool(tool map[string]any) map[string]any {
	typ, _ := tool["type"].(string)
	if typ != "web_search" && typ != "web_search_preview" {
		return nil
	}
	out := map[string]any{"type": "web_search"}
	if size, _ := tool["search_context_size"].(string); size == "low" || size == "medium" || size == "high" {
		out["search_context_size"] = size
	}
	if loc, ok := tool["user_location"].(map[string]any); ok {
		out["user_location"] = loc
	}
	return out
}

func convertOpenAIToolChoiceToResponses(choice any) any {
	switch c := choice.(type) {
	case string:
		return c
	case map[string]any:
		if typ, _ := c["type"].(string); typ == "web_search" || typ == "web_search_preview" {
			return map[string]any{"type": "web_search"}
		}
		fn, _ := c["function"].(map[string]any)
		name, _ := fn["name"].(string)
		if name == "" && c["type"] == "function" {
			name, _ = c["name"].(string)
		}
		if name == "" {
			return nil
		}
		return map[string]any{"type": "function", "name": name}
	default:
		return nil
	}
}

// convertOAIContentToResponsesContent converts OpenAI message content to Responses API content format.
func convertOAIContentToResponsesContent(content any) []any {
	switch c := content.(type) {
	case string:
		return []any{
			map[string]any{"type": "input_text", "text": c},
		}
	case []any:
		var result []any
		for _, part := range c {
			p, ok := part.(map[string]any)
			if !ok {
				continue
			}
			partType, _ := p["type"].(string)
			switch partType {
			case "text":
				text, _ := p["text"].(string)
				result = append(result, map[string]any{"type": "input_text", "text": text})
			case "image_url":
				var url string
				switch imageURL := p["image_url"].(type) {
				case string:
					url = imageURL
				case map[string]any:
					url, _ = imageURL["url"].(string)
				}
				if url != "" {
					result = append(result, map[string]any{
						"type":      "input_image",
						"image_url": url,
					})
				}
			default:
				// Pass through unknown types
				result = append(result, p)
			}
		}
		return result
	default:
		return []any{}
	}
}

func OpenAICompletionsRequestToResponses(body []byte) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("parse completions request: %w", err)
	}

	out := map[string]any{}
	if m, ok := req["model"].(string); ok {
		out["model"] = m
	}
	out["instructions"] = ""
	out["input"] = completionsPromptToInput(req["prompt"])
	out["stream"] = true
	out["store"] = false

	for _, key := range []string{"user", "conversation_id", "prompt_cache_key", "previous_response_id"} {
		if v, ok := req[key]; ok {
			out[key] = v
		}
	}
	return json.Marshal(out)
}

func completionsPromptToInput(prompt any) []any {
	toItem := func(text string) map[string]any {
		return map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": text},
			},
		}
	}

	switch p := prompt.(type) {
	case string:
		return []any{toItem(p)}
	case []any:
		var input []any
		for _, raw := range p {
			switch v := raw.(type) {
			case string:
				input = append(input, toItem(v))
			case float64:
				input = append(input, toItem(fmt.Sprintf("%g", v)))
			case []any:
				var parts []string
				for _, token := range v {
					parts = append(parts, fmt.Sprint(token))
				}
				input = append(input, toItem(strings.Join(parts, " ")))
			}
		}
		if len(input) > 0 {
			return input
		}
	}
	return []any{toItem("")}
}

func ResponsesResponseToOpenAICompletions(body []byte) ([]byte, error) {
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse responses api response: %w", err)
	}

	text, finishReason := responseTextAndFinishReason(resp)
	usage := completionsUsageFromResponses(resp)
	out := map[string]any{
		"id":      stringField(resp, "id", "cmpl-translated"),
		"object":  "text_completion",
		"created": jsonvalue.Int64(resp["created_at"]),
		"model":   stringField(resp, "model", "unknown"),
		"choices": []any{
			map[string]any{
				"text":          text,
				"index":         0,
				"logprobs":      nil,
				"finish_reason": finishReason,
			},
		},
	}
	if usage != nil {
		out["usage"] = usage
	}
	return json.Marshal(out)
}

func responseTextAndFinishReason(resp map[string]any) (string, string) {
	var text string
	if output, ok := resp["output"].([]any); ok {
		for _, item := range output {
			o, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if content, ok := o["content"].([]any); ok {
				for _, raw := range content {
					block, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					if blockType, _ := block["type"].(string); blockType == "output_text" {
						if s, ok := block["text"].(string); ok {
							text += s
						}
					}
				}
			}
		}
	}

	finishReason := "stop"
	if status, ok := resp["status"].(string); ok && status == "incomplete" {
		if details, ok := resp["incomplete_details"].(map[string]any); ok {
			if reason, _ := details["reason"].(string); reason == "max_output_tokens" {
				finishReason = "length"
			}
		}
	}
	return text, finishReason
}

func completionsUsageFromResponses(resp map[string]any) map[string]any {
	u, ok := resp["usage"].(map[string]any)
	if !ok {
		return nil
	}
	return openAIUsageFromResponsesUsage(u)
}

func openAIUsageFromResponsesUsage(u map[string]any) map[string]any {
	promptTokens := jsonvalue.Int64(u["input_tokens"])
	completionTokens := jsonvalue.Int64(u["output_tokens"])
	totalTokens := jsonvalue.Int64(u["total_tokens"])
	if totalTokens == 0 {
		totalTokens = promptTokens + completionTokens
	}
	usage := map[string]any{
		"prompt_tokens":     promptTokens,
		"completion_tokens": completionTokens,
		"total_tokens":      totalTokens,
	}
	if details, ok := u["input_tokens_details"].(map[string]any); ok {
		if cached := jsonvalue.Int64(details["cached_tokens"]); cached > 0 {
			usage["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
		}
	}
	if details, ok := u["output_tokens_details"].(map[string]any); ok {
		outDetails := map[string]any{}
		if reasoning := jsonvalue.Int64(details["reasoning_tokens"]); reasoning > 0 {
			outDetails["reasoning_tokens"] = reasoning
		}
		if len(outDetails) > 0 {
			usage["completion_tokens_details"] = outDetails
		}
	}
	return usage
}

func stringField(m map[string]any, key, fallback string) string {
	if v, _ := m[key].(string); v != "" {
		return v
	}
	return fallback
}

// ResponsesResponseToOpenAIChat converts a non-streaming Responses API response
// to an OpenAI Chat Completions response.
func ResponsesResponseToOpenAIChat(body []byte) ([]byte, error) {
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse responses api response: %w", err)
	}

	id, _ := resp["id"].(string)
	model, _ := resp["model"].(string)

	// Build the message from output items
	var contentText string
	var toolCalls []any
	toolCallIdx := 0

	if output, ok := resp["output"].([]any); ok {
		for _, item := range output {
			o, ok := item.(map[string]any)
			if !ok {
				continue
			}
			itemType, _ := o["type"].(string)
			switch itemType {
			case "message":
				if content, ok := o["content"].([]any); ok {
					for _, c := range content {
						block, ok := c.(map[string]any)
						if !ok {
							continue
						}
						if blockType, _ := block["type"].(string); blockType == "output_text" {
							if text, ok := block["text"].(string); ok {
								contentText += text
							}
						}
					}
				}
			case "function_call":
				callID, _ := o["call_id"].(string)
				name, _ := o["name"].(string)
				args, _ := o["arguments"].(string)
				toolCalls = append(toolCalls, map[string]any{
					"id":    callID,
					"type":  "function",
					"index": toolCallIdx,
					"function": map[string]any{
						"name":      name,
						"arguments": args,
					},
				})
				toolCallIdx++
			}
		}
	}

	// Determine finish reason
	finishReason := "stop"
	if status, ok := resp["status"].(string); ok {
		switch status {
		case "completed":
			finishReason = "stop"
		case "incomplete":
			if details, ok := resp["incomplete_details"].(map[string]any); ok {
				if r, _ := details["reason"].(string); r == "max_output_tokens" {
					finishReason = "length"
				}
			}
		}
	}
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}

	message := map[string]any{
		"role":    "assistant",
		"content": contentText,
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}

	// Build usage
	var usage map[string]any
	if u, ok := resp["usage"].(map[string]any); ok {
		usage = openAIUsageFromResponsesUsage(u)
	}

	out := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": jsonvalue.Int64(resp["created_at"]),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finishReason,
			},
		},
	}
	if usage != nil {
		out["usage"] = usage
	}

	return json.Marshal(out)
}

// ResponsesRequestToAnthropic converts a Responses API request body
// to Claude Messages API format. Used when Codex CLI sends to /responses
// but the model is routed to a Claude account.
func ResponsesRequestToAnthropic(body []byte, resolveModel func(string) string) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("parse responses request: %w", err)
	}

	claude := map[string]any{}

	// model
	if m, ok := req["model"].(string); ok {
		claude["model"] = resolveModel(m)
	}

	// instructions -> system
	if instr, ok := req["instructions"].(string); ok && instr != "" {
		claude["system"] = instr
	}

	// input -> messages
	var claudeMsgs []map[string]any
	var developerTexts []string
	switch inp := req["input"].(type) {
	case string:
		// Simple string input
		claudeMsgs = append(claudeMsgs, map[string]any{
			"role":    "user",
			"content": inp,
		})
	case []any:
		for index, item := range inp {
			it, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("input[%d] must be an object", index)
			}
			itemType, _ := it["type"].(string)
			switch itemType {
			case "", "message":
				role, _ := it["role"].(string)
				if role != "developer" && role != "system" && role != "user" && role != "assistant" {
					return nil, fmt.Errorf("input[%d] has an unsupported message role", index)
				}
				var content any
				switch raw := it["content"].(type) {
				case string:
					content = raw
				case []any:
					blocks, err := convertResponsesContentToClaude(raw)
					if err != nil {
						return nil, fmt.Errorf("input[%d]: %w", index, err)
					}
					content = blocks
				default:
					return nil, fmt.Errorf("input[%d] message content must be a string or an array", index)
				}
				// developer/system messages go into Claude's system prompt
				if role == "developer" || role == "system" {
					if text, ok := content.(string); ok {
						developerTexts = append(developerTexts, text)
					} else {
						for _, part := range content.([]any) {
							developerTexts = append(developerTexts, part.(map[string]any)["text"].(string))
						}
					}
					continue
				}
				msg := map[string]any{"role": role, "content": content}
				claudeMsgs = append(claudeMsgs, msg)
			case "function_call":
				// Append as tool_use block to the previous assistant message,
				// or create a new assistant message.
				callID, _ := it["call_id"].(string)
				name, _ := it["name"].(string)
				argsStr, _ := it["arguments"].(string)
				var argsObj map[string]any
				if json.Unmarshal([]byte(argsStr), &argsObj) != nil || argsObj == nil {
					return nil, fmt.Errorf("input[%d] function arguments must be a JSON object", index)
				}
				if callID == "" || name == "" {
					return nil, fmt.Errorf("input[%d] function call requires call_id and name", index)
				}
				block := map[string]any{
					"type":  "tool_use",
					"id":    callID,
					"name":  "mcp_" + name,
					"input": argsObj,
				}
				// Try to merge into previous assistant message
				merged := false
				if len(claudeMsgs) > 0 {
					last := claudeMsgs[len(claudeMsgs)-1]
					if lastRole, _ := last["role"].(string); lastRole == "assistant" {
						if blocks, ok := last["content"].([]any); ok {
							last["content"] = append(blocks, block)
							merged = true
						}
					}
				}
				if !merged {
					claudeMsgs = append(claudeMsgs, map[string]any{
						"role":    "assistant",
						"content": []any{block},
					})
				}
			case "function_call_output":
				callID, _ := it["call_id"].(string)
				output, ok := it["output"].(string)
				if !ok || callID == "" {
					return nil, fmt.Errorf("input[%d] function output requires call_id and string output", index)
				}
				block := map[string]any{
					"type":        "tool_result",
					"tool_use_id": callID,
					"content":     output,
				}
				// Merge into previous user message with tool_result blocks
				merged := false
				if len(claudeMsgs) > 0 {
					last := claudeMsgs[len(claudeMsgs)-1]
					if lastRole, _ := last["role"].(string); lastRole == "user" {
						if blocks, ok := last["content"].([]any); ok {
							last["content"] = append(blocks, block)
							merged = true
						}
					}
				}
				if !merged {
					claudeMsgs = append(claudeMsgs, map[string]any{
						"role":    "user",
						"content": []any{block},
					})
				}
			default:
				return nil, fmt.Errorf("input[%d] has an unsupported Responses item type for Claude", index)
			}
		}
	default:
		return nil, fmt.Errorf("Responses input must be a string or an array")
	}
	if err := validateResponsesClaudeToolPairing(claudeMsgs); err != nil {
		return nil, err
	}
	claudeMsgs = MergeConsecutiveAnthropicMessages(claudeMsgs)
	claudeMsgs = NormalizeAnthropicToolPairing(claudeMsgs)
	claudeMsgs = MergeConsecutiveAnthropicMessages(claudeMsgs)
	claude["messages"] = claudeMsgs

	if sysPrompt, ok := claude["system"].(string); ok && sysPrompt != "" {
		if len(developerTexts) > 0 {
			claude["system"] = strings.Join(append([]string{sysPrompt}, developerTexts...), "\n\n")
		}
	} else if len(developerTexts) > 0 {
		claude["system"] = strings.Join(developerTexts, "\n\n")
	}

	// max_output_tokens -> max_tokens
	if v, ok := req["max_output_tokens"]; ok {
		claude["max_tokens"] = v
	} else {
		claude["max_tokens"] = 16384
	}

	// Direct copy
	for _, key := range []string{"temperature", "top_p", "stream"} {
		if v, ok := req[key]; ok {
			claude[key] = v
		}
	}

	// tools -> convert from Responses API format to Claude format
	toolNames := make(map[string]bool)
	if rawTools, exists := req["tools"]; exists {
		tools, ok := rawTools.([]any)
		if !ok {
			return nil, fmt.Errorf("Responses tools must be an array")
		}
		var claudeTools []any
		for index, t := range tools {
			tool, ok := t.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("tools[%d] must be an object", index)
			}
			if tool["type"] != "function" {
				return nil, fmt.Errorf("tools[%d]: Claude Responses translation supports function tools only", index)
			}
			name, _ := tool["name"].(string)
			if name == "" || toolNames[name] {
				return nil, fmt.Errorf("tools[%d] requires a unique nonempty name", index)
			}
			toolNames[name] = true
			desc, _ := tool["description"].(string)
			params, _ := tool["parameters"].(map[string]any)
			ct := map[string]any{
				"name": "mcp_" + name,
			}
			if desc != "" {
				ct["description"] = desc
			}
			if params == nil {
				return nil, fmt.Errorf("tools[%d] requires an object parameters schema", index)
			}
			ct["input_schema"] = params
			claudeTools = append(claudeTools, ct)
		}
		claude["tools"] = claudeTools
	}
	if err := translateResponsesClaudeToolChoice(req, claude, toolNames); err != nil {
		return nil, err
	}

	return MarshalAnthropicRequest(claude)
}

func translateResponsesClaudeToolChoice(req, claude map[string]any, toolNames map[string]bool) error {
	parallel, hasParallel := req["parallel_tool_calls"].(bool)
	if _, exists := req["parallel_tool_calls"]; exists && !hasParallel {
		return fmt.Errorf("parallel_tool_calls must be a boolean")
	}
	var choice map[string]any
	if raw, exists := req["tool_choice"]; exists {
		switch value := raw.(type) {
		case string:
			switch value {
			case "auto", "none":
				choice = map[string]any{"type": value}
			case "required":
				if len(toolNames) == 0 {
					return fmt.Errorf("required tool_choice needs at least one function tool")
				}
				choice = map[string]any{"type": "any"}
			default:
				return fmt.Errorf("unsupported tool_choice for Claude")
			}
		case map[string]any:
			name, _ := value["name"].(string)
			if value["type"] != "function" || !toolNames[name] {
				return fmt.Errorf("tool_choice must name a declared function tool")
			}
			choice = map[string]any{"type": "tool", "name": "mcp_" + name}
		default:
			return fmt.Errorf("unsupported tool_choice for Claude")
		}
	} else if hasParallel && !parallel && len(toolNames) > 0 {
		choice = map[string]any{"type": "auto"}
	}
	if choice != nil {
		if hasParallel && !parallel && choice["type"] != "none" {
			choice["disable_parallel_tool_use"] = true
		}
		claude["tool_choice"] = choice
	}
	return nil
}

func validateResponsesClaudeToolPairing(messages []map[string]any) error {
	calls, results := make(map[string]bool), make(map[string]bool)
	for _, message := range messages {
		for _, block := range claudeContentBlocks(message["content"]) {
			switch block["type"] {
			case "tool_use":
				id, _ := block["id"].(string)
				if calls[id] {
					return fmt.Errorf("duplicate function call_id in Responses input")
				}
				calls[id] = true
			case "tool_result":
				id, _ := block["tool_use_id"].(string)
				if !calls[id] || results[id] {
					return fmt.Errorf("function output must follow a unique matching call in Responses input")
				}
				results[id] = true
			}
		}
	}
	for id := range calls {
		if !results[id] {
			return fmt.Errorf("function call is missing its output in Responses input")
		}
	}
	return nil
}

// NormalizeAnthropicToolPairing makes every tool_result immediately follow its
// matching tool_use. Dangling tool calls and orphan results are discarded.
func NormalizeAnthropicToolPairing(messages []map[string]any) []map[string]any {
	results := make(map[string]map[string]any)
	for _, message := range messages {
		if role, _ := message["role"].(string); role != "user" {
			continue
		}
		for _, block := range claudeContentBlocks(message["content"]) {
			if blockType, _ := block["type"].(string); blockType != "tool_result" {
				continue
			}
			if toolUseID, _ := block["tool_use_id"].(string); toolUseID != "" {
				results[toolUseID] = block
			}
		}
	}

	normalized := make([]map[string]any, 0, len(messages))
	for _, message := range messages {
		role, _ := message["role"].(string)
		blocks := claudeContentBlocks(message["content"])
		switch role {
		case "assistant":
			var toolUses []map[string]any
			var otherBlocks []map[string]any
			for _, block := range blocks {
				if blockType, _ := block["type"].(string); blockType == "tool_use" {
					toolUses = append(toolUses, block)
				} else {
					otherBlocks = append(otherBlocks, block)
				}
			}
			if len(toolUses) == 0 {
				normalized = append(normalized, message)
				continue
			}

			keptToolUses := make([]map[string]any, 0, len(toolUses))
			for _, toolUse := range toolUses {
				toolUseID, _ := toolUse["id"].(string)
				if _, ok := results[toolUseID]; ok {
					keptToolUses = append(keptToolUses, toolUse)
				}
			}
			if len(keptToolUses) == 0 {
				if len(otherBlocks) > 0 {
					normalized = append(normalized, claudeMessageFromBlocks("assistant", otherBlocks))
				}
				continue
			}

			assistantBlocks := append(otherBlocks, keptToolUses...)
			normalized = append(normalized, claudeMessageFromBlocks("assistant", assistantBlocks))

			resultBlocks := make([]map[string]any, 0, len(keptToolUses))
			for _, toolUse := range keptToolUses {
				toolUseID, _ := toolUse["id"].(string)
				resultBlocks = append(resultBlocks, results[toolUseID])
			}
			normalized = append(normalized, claudeMessageFromBlocks("user", resultBlocks))

		case "user":
			var nonResultBlocks []map[string]any
			hasResult := false
			for _, block := range blocks {
				if blockType, _ := block["type"].(string); blockType == "tool_result" {
					hasResult = true
					continue
				}
				nonResultBlocks = append(nonResultBlocks, block)
			}
			if !hasResult {
				normalized = append(normalized, message)
			} else if len(nonResultBlocks) > 0 {
				normalized = append(normalized, claudeMessageFromBlocks("user", nonResultBlocks))
			}

		default:
			normalized = append(normalized, message)
		}
	}
	return normalized
}

func MergeConsecutiveAnthropicMessages(messages []map[string]any) []map[string]any {
	if len(messages) <= 1 {
		return messages
	}

	merged := make([]map[string]any, 0, len(messages))
	for _, message := range messages {
		role, _ := message["role"].(string)
		if len(merged) == 0 {
			merged = append(merged, message)
			continue
		}
		lastRole, _ := merged[len(merged)-1]["role"].(string)
		if lastRole != role {
			merged = append(merged, message)
			continue
		}

		blocks := append(claudeContentBlocks(merged[len(merged)-1]["content"]), claudeContentBlocks(message["content"])...)
		merged[len(merged)-1] = claudeMessageFromBlocks(role, blocks)
	}
	return merged
}

func claudeMessageFromBlocks(role string, blocks []map[string]any) map[string]any {
	content := make([]any, len(blocks))
	for i, block := range blocks {
		content[i] = block
	}
	return map[string]any{
		"role":    role,
		"content": content,
	}
}

func claudeContentBlocks(content any) []map[string]any {
	switch value := content.(type) {
	case string:
		return []map[string]any{{"type": "text", "text": value}}
	case []any:
		blocks := make([]map[string]any, 0, len(value))
		for _, rawBlock := range value {
			if block, ok := rawBlock.(map[string]any); ok {
				blocks = append(blocks, block)
			}
		}
		return blocks
	default:
		return nil
	}
}

// convertResponsesContentToClaude converts Responses API content blocks to Claude content blocks.
func convertResponsesContentToClaude(content []any) ([]any, error) {
	var blocks []any
	for _, part := range content {
		p, ok := part.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("Responses content parts must be objects")
		}
		partType, _ := p["type"].(string)
		switch partType {
		case "input_text", "output_text":
			text, ok := p["text"].(string)
			if !ok {
				return nil, fmt.Errorf("Responses text content must be a string")
			}
			blocks = append(blocks, map[string]any{"type": "text", "text": text})
		default:
			return nil, fmt.Errorf("unsupported Responses content part for Claude")
		}
	}
	return blocks, nil
}

// AnthropicResponseToResponses converts a non-streaming Claude Messages API response
// to Responses API format.
func AnthropicResponseToResponses(body []byte) ([]byte, error) {
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse claude response: %w", err)
	}

	id, _ := resp["id"].(string)
	model, _ := resp["model"].(string)

	var output []any
	if content, ok := resp["content"].([]any); ok {
		var textParts []string
		for _, c := range content {
			block, ok := c.(map[string]any)
			if !ok {
				continue
			}
			blockType, _ := block["type"].(string)
			switch blockType {
			case "text":
				text, _ := block["text"].(string)
				textParts = append(textParts, text)
			case "tool_use":
				toolID, _ := block["id"].(string)
				name, _ := block["name"].(string)
				name = strings.TrimPrefix(name, "mcp_")
				inputObj, _ := block["input"].(map[string]any)
				argsBytes, _ := json.Marshal(inputObj)
				output = append(output, map[string]any{
					"type":      "function_call",
					"call_id":   toolID,
					"name":      name,
					"arguments": string(argsBytes),
				})
			}
		}
		if len(textParts) > 0 {
			msgItem := map[string]any{
				"type": "message",
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "output_text", "text": strings.Join(textParts, "\n\n")},
				},
			}
			// Insert message item before function_calls
			output = append([]any{msgItem}, output...)
		}
	}

	status := "completed"
	stopReason, _ := resp["stop_reason"].(string)
	if stopReason == "max_tokens" {
		status = "incomplete"
	}

	result := map[string]any{
		"id":     id,
		"object": "response",
		"model":  model,
		"status": status,
		"output": output,
	}

	if usage, ok := resp["usage"].(map[string]any); ok {
		result["usage"] = map[string]any{
			"input_tokens":  jsonvalue.Int64(usage["input_tokens"]),
			"output_tokens": jsonvalue.Int64(usage["output_tokens"]),
			"total_tokens":  jsonvalue.Int64(usage["input_tokens"]) + jsonvalue.Int64(usage["output_tokens"]),
		}
	}

	return json.Marshal(result)
}

// AnthropicRequestToResponses converts a Claude Messages API request body
// to the Responses API format used by the Codex backend. Used when Claude Code
// sends /v1/messages with a Codex model (e.g. gpt-5.3-codex).
func AnthropicRequestToResponses(body []byte) ([]byte, error) {
	var claude map[string]any
	if err := json.Unmarshal(body, &claude); err != nil {
		return nil, fmt.Errorf("parse claude request: %w", err)
	}

	out := map[string]any{}

	// model
	if m, ok := claude["model"].(string); ok {
		out["model"] = m
	}

	// messages -> input
	var input []any
	if systemParts := convertClaudeSystemToResponsesInput(claude["system"]); len(systemParts) > 0 {
		input = append(input, map[string]any{
			"type":    "message",
			"role":    "developer",
			"content": systemParts,
		})
	}
	if rawMsgs, ok := claude["messages"].([]any); ok {
		for _, rm := range rawMsgs {
			m, ok := rm.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			content := m["content"]

			switch role {
			case "user":
				item := map[string]any{
					"type": "message",
					"role": "user",
				}
				item["content"] = convertClaudeContentToResponsesInput(content)
				input = append(input, item)

			case "assistant":
				blocks, isArray := content.([]any)
				if !isArray {
					// String content
					if s, ok := content.(string); ok && s != "" {
						item := map[string]any{
							"type": "message",
							"role": "assistant",
							"content": []any{
								map[string]any{"type": "output_text", "text": s},
							},
						}
						input = append(input, item)
					}
					continue
				}
				// Array of content blocks - separate text and tool_use
				var textParts []string
				var toolUseBlocks []map[string]any
				for _, b := range blocks {
					block, ok := b.(map[string]any)
					if !ok {
						continue
					}
					blockType, _ := block["type"].(string)
					switch blockType {
					case "text":
						if t, ok := block["text"].(string); ok && t != "" {
							textParts = append(textParts, t)
						}
					case "tool_use":
						toolUseBlocks = append(toolUseBlocks, block)
					case "thinking", "redacted_thinking":
						// Skip thinking blocks
					}
				}
				// Emit assistant message with text if present
				if len(textParts) > 0 {
					item := map[string]any{
						"type": "message",
						"role": "assistant",
						"content": []any{
							map[string]any{"type": "output_text", "text": strings.Join(textParts, "\n\n")},
						},
					}
					input = append(input, item)
				}
				// Emit function_call items for each tool_use
				for _, tu := range toolUseBlocks {
					callID, _ := tu["id"].(string)
					name, _ := tu["name"].(string)
					inputObj := tu["input"]
					argsBytes, _ := json.Marshal(inputObj)
					input = append(input, map[string]any{
						"type":      "function_call",
						"call_id":   callID,
						"name":      name,
						"arguments": string(argsBytes),
					})
				}
			}

			// Handle tool_result content blocks in user messages
			if role == "user" {
				if blocks, ok := content.([]any); ok {
					hasToolResult := false
					for _, b := range blocks {
						block, ok := b.(map[string]any)
						if !ok {
							continue
						}
						if blockType, _ := block["type"].(string); blockType == "tool_result" {
							hasToolResult = true
							break
						}
					}
					if hasToolResult {
						// Remove the last user message we just added (it was for the whole content)
						// and instead emit individual items
						if len(input) > 0 {
							input = input[:len(input)-1]
						}
						for _, b := range blocks {
							block, ok := b.(map[string]any)
							if !ok {
								continue
							}
							blockType, _ := block["type"].(string)
							switch blockType {
							case "tool_result":
								callID, _ := block["tool_use_id"].(string)
								resultContent := AnthropicToolResultText(block["content"])
								input = append(input, map[string]any{
									"type":    "function_call_output",
									"call_id": callID,
									"output":  resultContent,
								})
							case "text":
								if t, ok := block["text"].(string); ok && t != "" {
									input = append(input, map[string]any{
										"type": "message",
										"role": "user",
										"content": []any{
											map[string]any{"type": "input_text", "text": t},
										},
									})
								}
							}
						}
					}
				}
			}
		}
	}

	if len(input) > 0 {
		out["input"] = input
	}

	// Codex backend requires stream=true always
	out["stream"] = true

	// Sampling params (temperature, top_p) and max_tokens are never forwarded
	// because ChatGPT's /backend-api/codex/responses rejects them on all models.
	if reasoning := extractClaudeReasoning(claude); reasoning != nil {
		out["reasoning"] = reasoning
	}

	// tools -> convert from Claude format to Responses API format
	if tools, ok := claude["tools"].([]any); ok && len(tools) > 0 {
		var responsesTools []any
		for _, t := range tools {
			tool, ok := t.(map[string]any)
			if !ok {
				continue
			}
			toolType, _ := tool["type"].(string)
			if strings.HasPrefix(toolType, "web_search") {
				responsesTools = append(responsesTools, map[string]any{"type": "web_search"})
				continue
			}
			name, _ := tool["name"].(string)
			if name == "" {
				continue
			}
			desc, _ := tool["description"].(string)
			params, _ := tool["input_schema"].(map[string]any)
			rt := map[string]any{
				"type": "function",
				"name": name,
			}
			if desc != "" {
				rt["description"] = desc
			}
			if params != nil {
				rt["parameters"] = params
			}
			responsesTools = append(responsesTools, rt)
		}
		out["tools"] = responsesTools
	}

	parallelToolCalls := true
	if toolChoice, ok := claude["tool_choice"].(map[string]any); ok {
		if disableParallel, ok := toolChoice["disable_parallel_tool_use"].(bool); ok && disableParallel {
			parallelToolCalls = false
		}
		switch choiceType, _ := toolChoice["type"].(string); choiceType {
		case "auto":
			out["tool_choice"] = "auto"
		case "any":
			out["tool_choice"] = "required"
		case "none":
			out["tool_choice"] = "none"
		case "tool":
			if name, _ := toolChoice["name"].(string); name != "" {
				out["tool_choice"] = map[string]any{"type": "function", "name": name}
			}
		}
	}

	out["include"] = []string{codexReasoningEncryptedContentInclude}
	out["parallel_tool_calls"] = parallelToolCalls
	out["text"] = map[string]any{"verbosity": "medium"}
	// Codex backend requires store=false
	out["store"] = false

	SanitizeCodexResponsesParams(out)

	return json.Marshal(out)
}

func convertClaudeSystemToResponsesInput(system any) []any {
	var blocks []any
	switch value := system.(type) {
	case string:
		if value != "" && !strings.HasPrefix(value, "x-anthropic-billing-header: ") {
			blocks = append(blocks, map[string]any{"type": "input_text", "text": value})
		}
	case []any:
		for _, raw := range value {
			block, ok := raw.(map[string]any)
			if !ok || block["type"] != "text" {
				continue
			}
			text, _ := block["text"].(string)
			if text == "" || strings.HasPrefix(text, "x-anthropic-billing-header: ") {
				continue
			}
			blocks = append(blocks, map[string]any{"type": "input_text", "text": text})
		}
	}
	return blocks
}

func extractOpenAIReasoning(req map[string]any) map[string]any {
	out := map[string]any{}
	if reasoning, ok := req["reasoning"].(map[string]any); ok {
		if effort, ok := reasoning["effort"].(string); ok {
			if normalized := normalizeResponsesReasoningEffort(effort); normalized != "" {
				out["effort"] = normalized
			}
		}
		if summary, ok := reasoning["summary"].(string); ok {
			if summary = strings.TrimSpace(summary); summary != "" {
				out["summary"] = summary
			}
		}
	}
	if _, hasEffort := out["effort"]; !hasEffort {
		if effort, ok := req["reasoning_effort"].(string); ok {
			if normalized := normalizeResponsesReasoningEffort(effort); normalized != "" {
				out["effort"] = normalized
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractClaudeReasoning(claude map[string]any) map[string]any {
	out := map[string]any{}
	if effort := extractClaudeReasoningEffort(claude); effort != "" {
		out["effort"] = effort
	}
	if reasoning, ok := claude["reasoning"].(map[string]any); ok {
		if summary, ok := reasoning["summary"].(string); ok {
			if summary = strings.TrimSpace(summary); summary != "" {
				out["summary"] = summary
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractClaudeReasoningEffort(claude map[string]any) string {
	if effort, ok := claude["reasoning_effort"].(string); ok {
		return normalizeResponsesReasoningEffort(effort)
	}
	if reasoning, ok := claude["reasoning"].(map[string]any); ok {
		if effort, ok := reasoning["effort"].(string); ok {
			return normalizeResponsesReasoningEffort(effort)
		}
	}
	if outputConfig, ok := claude["output_config"].(map[string]any); ok {
		if effort, ok := outputConfig["effort"].(string); ok {
			return normalizeResponsesReasoningEffort(effort)
		}
	}
	if thinking, ok := claude["thinking"].(map[string]any); ok {
		if effort, ok := thinking["effort"].(string); ok {
			return normalizeResponsesReasoningEffort(effort)
		}
		if budget := numericAny(thinking["budget_tokens"]); budget > 0 {
			return reasoningEffortFromBudget(budget)
		}
	}
	return ""
}

func normalizeResponsesReasoningEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(effort))
	default:
		return ""
	}
}

func reasoningEffortFromBudget(budget float64) string {
	switch {
	case budget >= 10000:
		return "high"
	case budget <= 2000:
		return "low"
	default:
		return "medium"
	}
}

func numericAny(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	default:
		return 0
	}
}

// convertClaudeContentToResponsesInput converts Claude message content
// (string or content blocks) to Responses API input content format.
func convertClaudeContentToResponsesInput(content any) []any {
	switch c := content.(type) {
	case string:
		return []any{
			map[string]any{"type": "input_text", "text": c},
		}
	case []any:
		var result []any
		for _, part := range c {
			p, ok := part.(map[string]any)
			if !ok {
				continue
			}
			partType, _ := p["type"].(string)
			switch partType {
			case "text":
				text, _ := p["text"].(string)
				result = append(result, map[string]any{"type": "input_text", "text": text})
			case "image":
				// Convert Claude base64 image to Responses API format
				if source, ok := p["source"].(map[string]any); ok {
					sourceType, _ := source["type"].(string)
					if sourceType == "base64" {
						mediaType, _ := source["media_type"].(string)
						data, _ := source["data"].(string)
						if mediaType != "" && data != "" {
							dataURL := "data:" + mediaType + ";base64," + data
							result = append(result, map[string]any{
								"type":      "input_image",
								"image_url": dataURL,
							})
						}
					} else if sourceType == "url" {
						url, _ := source["url"].(string)
						result = append(result, map[string]any{
							"type":      "input_image",
							"image_url": url,
						})
					}
				}
			case "tool_result":
				// tool_result blocks are handled separately in the caller
			case "tool_use":
				// tool_use blocks are handled separately in the caller
			}
		}
		if len(result) == 0 {
			return []any{map[string]any{"type": "input_text", "text": ""}}
		}
		return result
	default:
		return []any{}
	}
}
func extractTextContent(msg map[string]any) string {
	switch c := msg["content"].(type) {
	case string:
		return c
	case []any:
		var texts []string
		for _, part := range c {
			p, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := p["type"].(string); t == "text" {
				if text, ok := p["text"].(string); ok {
					texts = append(texts, text)
				}
			}
		}
		if len(texts) > 0 {
			return strings.Join(texts, "\n")
		}
	}
	return ""
}

const codexReasoningEncryptedContentInclude = "reasoning.encrypted_content"

// EnsureCodexReasoningInclude ensures that when a Responses request carries a
// reasoning configuration (effort or summary), include contains
// "reasoning.encrypted_content" to match official Codex CLI stateless turns.
func EnsureCodexReasoningInclude(obj map[string]any) {
	if obj == nil {
		return
	}
	if v, ok := obj["include"]; ok && v == nil {
		delete(obj, "include")
	}
	if !hasCodexReasoningConfig(obj["reasoning"]) {
		return
	}
	switch existing := obj["include"].(type) {
	case nil:
		obj["include"] = []string{codexReasoningEncryptedContentInclude}
	case []string:
		for _, item := range existing {
			if item == codexReasoningEncryptedContentInclude {
				return
			}
		}
		updated := make([]string, len(existing)+1)
		copy(updated, existing)
		updated[len(existing)] = codexReasoningEncryptedContentInclude
		obj["include"] = updated
	case []any:
		for _, item := range existing {
			if s, ok := item.(string); ok && s == codexReasoningEncryptedContentInclude {
				return
			}
		}
		updated := make([]any, len(existing)+1)
		copy(updated, existing)
		updated[len(existing)] = codexReasoningEncryptedContentInclude
		obj["include"] = updated
	default:
		obj["include"] = []string{codexReasoningEncryptedContentInclude}
	}
}

func hasCodexReasoningConfig(raw any) bool {
	reasoning, ok := raw.(map[string]any)
	if !ok || len(reasoning) == 0 {
		return false
	}
	if effort, _ := reasoning["effort"].(string); strings.TrimSpace(effort) != "" {
		return true
	}
	if summary, _ := reasoning["summary"].(string); strings.TrimSpace(summary) != "" {
		return true
	}
	return false
}

// SanitizeCodexResponsesParams strips public OpenAI API and foreign provider
// request fields that ChatGPT's /backend-api/codex/responses endpoint rejects
// and official Codex CLI never sends.
func SanitizeCodexResponsesParams(obj map[string]any) {
	if obj == nil {
		return
	}
	for _, key := range []string{
		"temperature",
		"top_p",
		"top_k",
		"presence_penalty",
		"frequency_penalty",
		"max_tokens",
		"max_completion_tokens",
		"max_output_tokens",
		"max_tool_calls",
		"seed",
		"n",
		"stop",
		"logit_bias",
		"logprobs",
		"top_logprobs",
		"user",
		"metadata",
		"safety_identifier",
		"prompt_cache_scope",
		"prompt_cache_retention",
		"truncation",
		"background",
		"stream_options",
		"response_format",
		"prediction",
		"modalities",
		"audio",
		"web_search_options",
		"reasoning_effort",
		"thinking",
		"verbosity",
	} {
		delete(obj, key)
	}
}
