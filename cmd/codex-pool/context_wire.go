package main

import (
	"codex-pool-proxy/internal/jsonvalue"
	"codex-pool-proxy/internal/wire"
	"encoding/json"
	"strings"
)

type contextWireFormat int

const (
	contextFormatUnknown contextWireFormat = iota
	contextFormatResponses
	contextFormatOpenAI
	contextFormatClaude
	contextFormatGemini
)

func contextRequestObject(root map[string]any) map[string]any {
	if response, ok := root["response"].(map[string]any); ok {
		if eventType, _ := root["type"].(string); eventType == "response.create" {
			return response
		}
	}
	if request, ok := root["request"].(map[string]any); ok {
		if _, hasContents := request["contents"]; hasContents {
			return request
		}
	}
	return root
}

func detectContextWireFormat(path string, object map[string]any) contextWireFormat {
	if _, ok := object["input"]; ok || strings.Contains(path, "/responses") {
		return contextFormatResponses
	}
	if _, ok := object["contents"]; ok {
		return contextFormatGemini
	}
	if _, ok := object["messages"]; ok {
		if strings.HasPrefix(path, "/v1/messages") {
			return contextFormatClaude
		}
		if _, ok := object["system"]; ok {
			return contextFormatClaude
		}
		return contextFormatOpenAI
	}
	return contextFormatUnknown
}

func appendTextPart(parts []MessagePart, text string) []MessagePart {
	text = strings.TrimSpace(text)
	if text == "" {
		return parts
	}
	return append(parts, MessagePart{Type: "text", Text: text})
}

func imagePartFromURL(value string) MessagePart {
	part := MessagePart{Type: "image", ImageURL: strings.TrimSpace(value)}
	if strings.HasPrefix(part.ImageURL, "data:") {
		if header, data, ok := strings.Cut(part.ImageURL, ","); ok && strings.HasSuffix(header, ";base64") {
			part.MimeType = strings.TrimPrefix(strings.TrimSuffix(header, ";base64"), "data:")
			part.Data = data
		}
	}
	return part
}

func imagePartURL(part MessagePart) string {
	if part.ImageURL != "" {
		return part.ImageURL
	}
	if part.Data != "" && part.MimeType != "" {
		return "data:" + part.MimeType + ";base64," + part.Data
	}
	return ""
}

func contextText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []any:
		var parts []string
		for _, item := range typed {
			switch block := item.(type) {
			case string:
				if strings.TrimSpace(block) != "" {
					parts = append(parts, block)
				}
			case map[string]any:
				if text, _ := block["text"].(string); strings.TrimSpace(text) != "" {
					parts = append(parts, text)
				} else if text, _ := block["content"].(string); strings.TrimSpace(text) != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		if typed == nil {
			return ""
		}
		encoded, _ := json.Marshal(typed)
		return string(encoded)
	}
}

func contextArguments(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	encoded, _ := json.Marshal(value)
	if len(encoded) == 0 || string(encoded) == "null" {
		return "{}"
	}
	return string(encoded)
}

func normalizeResponsesContext(object map[string]any) []Message {
	var messages []Message
	if instructions := contextText(object["instructions"]); instructions != "" {
		messages = append(messages, Message{Role: "system", Parts: []MessagePart{{Type: "text", Text: instructions}}})
	}
	switch input := object["input"].(type) {
	case string:
		messages = append(messages, Message{Role: "user", Parts: []MessagePart{{Type: "text", Text: input}}})
	case []any:
		for _, raw := range input {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			itemType, _ := item["type"].(string)
			switch itemType {
			case "message", "":
				role, _ := item["role"].(string)
				var parts []MessagePart
				switch content := item["content"].(type) {
				case string:
					parts = appendTextPart(parts, content)
				case []any:
					for _, rawBlock := range content {
						block, _ := rawBlock.(map[string]any)
						switch jsonvalue.String(block["type"]) {
						case "input_text", "output_text", "text":
							parts = appendTextPart(parts, jsonvalue.String(block["text"]))
						case "input_image", "output_image", "image_url":
							url := jsonvalue.String(block["image_url"])
							if nested, ok := block["image_url"].(map[string]any); ok {
								url = jsonvalue.String(nested["url"])
							}
							if url != "" {
								parts = append(parts, imagePartFromURL(url))
							}
						case "reasoning_visible":
							parts = append(parts, MessagePart{Type: "reasoning_visible", Text: jsonvalue.String(block["text"])})
						}
					}
				}
				if role != "" && len(parts) > 0 {
					messages = append(messages, Message{Role: role, Parts: parts})
				}
			case "function_call":
				messages = append(messages, Message{Role: "assistant", Parts: []MessagePart{{
					Type: "tool_call", ToolID: jsonvalue.String(item["call_id"]),
					ToolName: jsonvalue.String(item["name"]), Arguments: contextArguments(item["arguments"]),
				}}})
			case "function_call_output":
				messages = append(messages, Message{Role: "tool", Parts: []MessagePart{{
					Type: "tool_result", ToolID: jsonvalue.String(item["call_id"]), Text: contextText(item["output"]),
				}}})
			}
		}
	}
	return messages
}

func normalizeMessageList(object map[string]any, claude bool) []Message {
	var messages []Message
	if claude {
		if system := contextText(object["system"]); system != "" {
			messages = append(messages, Message{Role: "system", Parts: []MessagePart{{Type: "text", Text: system}}})
		}
	}
	rawMessages, _ := object["messages"].([]any)
	for _, raw := range rawMessages {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := item["role"].(string)
		message := Message{Role: role}
		switch content := item["content"].(type) {
		case string:
			message.Parts = appendTextPart(message.Parts, content)
		case []any:
			for _, rawPart := range content {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				partType, _ := part["type"].(string)
				switch partType {
				case "text", "input_text", "output_text":
					message.Parts = appendTextPart(message.Parts, jsonvalue.String(part["text"]))
				case "tool_use":
					message.Parts = append(message.Parts, MessagePart{
						Type: "tool_call", ToolID: jsonvalue.String(part["id"]),
						ToolName: jsonvalue.String(part["name"]), Arguments: contextArguments(part["input"]),
					})
				case "tool_result":
					message.Parts = append(message.Parts, MessagePart{
						Type: "tool_result", ToolID: jsonvalue.String(part["tool_use_id"]), Text: contextText(part["content"]),
					})
				case "image", "input_image", "image_url":
					if source, ok := part["source"].(map[string]any); ok {
						if jsonvalue.String(source["type"]) == "base64" {
							message.Parts = append(message.Parts, MessagePart{Type: "image", MimeType: jsonvalue.String(source["media_type"]), Data: jsonvalue.String(source["data"])})
						} else if url := jsonvalue.String(source["url"]); url != "" {
							message.Parts = append(message.Parts, imagePartFromURL(url))
						}
					} else if nested, ok := part["image_url"].(map[string]any); ok {
						message.Parts = append(message.Parts, imagePartFromURL(jsonvalue.String(nested["url"])))
					} else if url := jsonvalue.String(part["image_url"]); url != "" {
						message.Parts = append(message.Parts, imagePartFromURL(url))
					}
				}
			}
		}
		if calls, ok := item["tool_calls"].([]any); ok {
			for _, rawCall := range calls {
				call, _ := rawCall.(map[string]any)
				function, _ := call["function"].(map[string]any)
				message.Parts = append(message.Parts, MessagePart{
					Type: "tool_call", ToolID: jsonvalue.String(call["id"]),
					ToolName: jsonvalue.String(function["name"]), Arguments: contextArguments(function["arguments"]),
				})
			}
		}
		if role == "tool" {
			message.Parts = append(message.Parts, MessagePart{
				Type: "tool_result", ToolID: jsonvalue.String(item["tool_call_id"]), Text: contextText(item["content"]),
			})
		}
		if role != "" && len(message.Parts) > 0 {
			messages = append(messages, message)
		}
	}
	return messages
}

func normalizeGeminiContext(object map[string]any) []Message {
	var messages []Message
	instruction, ok := object["systemInstruction"].(map[string]any)
	if !ok {
		// Gemini accepts the proto field name as well as the JSON name.
		instruction, ok = object["system_instruction"].(map[string]any)
	}
	if ok {
		if text := contextText(instruction["parts"]); text != "" {
			messages = append(messages, Message{Role: "system", Parts: []MessagePart{{Type: "text", Text: text}}})
		}
	}
	contents, _ := object["contents"].([]any)
	for _, raw := range contents {
		content, _ := raw.(map[string]any)
		role := jsonvalue.String(content["role"])
		if role == "model" {
			role = "assistant"
		}
		message := Message{Role: role}
		parts, _ := content["parts"].([]any)
		for _, rawPart := range parts {
			part, _ := rawPart.(map[string]any)
			if text := jsonvalue.String(part["text"]); text != "" {
				message.Parts = appendTextPart(message.Parts, text)
			}
			if inline, ok := part["inlineData"].(map[string]any); ok {
				message.Parts = append(message.Parts, MessagePart{Type: "image", MimeType: jsonvalue.String(inline["mimeType"]), Data: jsonvalue.String(inline["data"])})
			}
			if file, ok := part["fileData"].(map[string]any); ok {
				message.Parts = append(message.Parts, imagePartFromURL(jsonvalue.String(file["fileUri"])))
			}
			if call, ok := part["functionCall"].(map[string]any); ok {
				message.Parts = append(message.Parts, MessagePart{
					Type: "tool_call", ToolID: jsonvalue.String(call["id"]),
					ToolName: jsonvalue.String(call["name"]), Arguments: contextArguments(call["args"]),
				})
			}
			if response, ok := part["functionResponse"].(map[string]any); ok {
				message.Parts = append(message.Parts, MessagePart{
					Type: "tool_result", ToolID: jsonvalue.String(response["id"]),
					ToolName: jsonvalue.String(response["name"]), Text: contextText(response["response"]),
				})
			}
		}
		if role != "" && len(message.Parts) > 0 {
			messages = append(messages, message)
		}
	}
	return messages
}

func normalizeConversationMessages(format contextWireFormat, object map[string]any) []Message {
	switch format {
	case contextFormatResponses:
		return normalizeResponsesContext(object)
	case contextFormatOpenAI:
		return normalizeMessageList(object, false)
	case contextFormatClaude:
		return normalizeMessageList(object, true)
	case contextFormatGemini:
		return normalizeGeminiContext(object)
	default:
		return nil
	}
}

func renderResponsesContext(object map[string]any, messages []Message) {
	var input []any
	// These client tool declarations are not conversation messages. Preserve them
	// when rebuilding history so the next provider can still issue real tool calls.
	for _, raw := range jsonvalue.Slice(object["input"]) {
		if item := jsonvalue.Map(raw); item["type"] == "additional_tools" {
			input = append(input, raw)
		}
	}
	var instructions []string
	for _, message := range messages {
		if message.Role == "system" || message.Role == "developer" {
			for _, part := range message.Parts {
				if part.Type == "text" && part.Text != "" {
					instructions = append(instructions, part.Text)
				}
			}
			continue
		}
		var content []any
		var actions []any
		for _, part := range message.Parts {
			switch part.Type {
			case "text", "reasoning_visible":
				contentType := "input_text"
				if message.Role == "assistant" {
					contentType = "output_text"
				}
				content = append(content, map[string]any{"type": contentType, "text": part.Text})
			case "image":
				if url := imagePartURL(part); url != "" {
					content = append(content, map[string]any{"type": "input_image", "image_url": url})
				}
			case "tool_call":
				actions = append(actions, map[string]any{
					"type": "function_call", "call_id": part.ToolID,
					"name": part.ToolName, "arguments": part.Arguments,
				})
			case "tool_result":
				actions = append(actions, map[string]any{
					"type": "function_call_output", "call_id": part.ToolID, "output": part.Text,
				})
			}
		}
		if len(content) > 0 {
			input = append(input, map[string]any{"type": "message", "role": message.Role, "content": content})
		}
		input = append(input, actions...)
	}
	if len(instructions) > 0 {
		object["instructions"] = strings.Join(instructions, "\n\n")
	}
	object["input"] = input
}

func renderOpenAIContext(object map[string]any, messages []Message) {
	var output []any
	for _, message := range messages {
		if message.Role == "tool" {
			for _, part := range message.Parts {
				if part.Type == "tool_result" {
					output = append(output, map[string]any{
						"role": "tool", "tool_call_id": part.ToolID, "content": part.Text,
					})
				}
			}
			continue
		}
		item := map[string]any{"role": message.Role}
		var text []string
		var imageBlocks []any
		var calls []any
		for _, part := range message.Parts {
			switch part.Type {
			case "text", "reasoning_visible":
				text = append(text, part.Text)
			case "image":
				if url := imagePartURL(part); url != "" {
					imageBlocks = append(imageBlocks, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
				}
			case "tool_call":
				calls = append(calls, map[string]any{
					"id": part.ToolID, "type": "function",
					"function": map[string]any{"name": part.ToolName, "arguments": part.Arguments},
				})
			}
		}
		item["content"] = strings.Join(text, "\n")
		if len(imageBlocks) > 0 {
			blocks := make([]any, 0, len(imageBlocks)+1)
			if joined := strings.Join(text, "\n"); joined != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": joined})
			}
			blocks = append(blocks, imageBlocks...)
			item["content"] = blocks
		}
		if len(calls) > 0 {
			item["tool_calls"] = calls
		}
		if item["content"] != "" || len(calls) > 0 {
			output = append(output, item)
		}
	}
	object["messages"] = output
}

func renderClaudeContext(object map[string]any, messages []Message) {
	var system []string
	var output []map[string]any
	for _, message := range messages {
		if message.Role == "system" || message.Role == "developer" {
			for _, part := range message.Parts {
				if part.Type == "text" {
					system = append(system, part.Text)
				}
			}
			continue
		}
		role := message.Role
		if role == "tool" {
			role = "user"
		}
		var blocks []any
		for _, part := range message.Parts {
			switch part.Type {
			case "text", "reasoning_visible":
				blocks = append(blocks, map[string]any{"type": "text", "text": part.Text})
			case "image":
				if part.Data != "" && part.MimeType != "" {
					blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": part.MimeType, "data": part.Data}})
				} else if part.ImageURL != "" {
					blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": part.ImageURL}})
				}
			case "tool_call":
				var arguments any
				if json.Unmarshal([]byte(part.Arguments), &arguments) != nil {
					arguments = map[string]any{}
				}
				blocks = append(blocks, map[string]any{
					"type": "tool_use", "id": part.ToolID, "name": part.ToolName, "input": arguments,
				})
			case "tool_result":
				blocks = append(blocks, map[string]any{
					"type": "tool_result", "tool_use_id": part.ToolID, "content": part.Text,
				})
			}
		}
		if len(blocks) > 0 {
			output = append(output, map[string]any{"role": role, "content": blocks})
		}
	}
	if len(system) > 0 {
		object["system"] = strings.Join(system, "\n\n")
	}
	output = wire.MergeConsecutiveAnthropicMessages(output)
	output = wire.NormalizeAnthropicToolPairing(output)
	output = wire.MergeConsecutiveAnthropicMessages(output)
	wire := make([]any, len(output))
	for index, message := range output {
		wire[index] = message
	}
	object["messages"] = wire
}

func renderGeminiContext(object map[string]any, messages []Message) {
	var system []any
	var contents []any
	for _, message := range messages {
		if message.Role == "system" || message.Role == "developer" {
			for _, part := range message.Parts {
				if part.Type == "text" {
					system = append(system, map[string]any{"text": part.Text})
				}
			}
			continue
		}
		role := message.Role
		if role == "assistant" {
			role = "model"
		}
		if role == "tool" {
			role = "user"
		}
		var parts []any
		for _, part := range message.Parts {
			switch part.Type {
			case "text", "reasoning_visible":
				parts = append(parts, map[string]any{"text": part.Text})
			case "image":
				if part.Data != "" && part.MimeType != "" {
					parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": part.MimeType, "data": part.Data}})
				} else if part.ImageURL != "" {
					parts = append(parts, map[string]any{"fileData": map[string]any{"fileUri": part.ImageURL}})
				}
			case "tool_call":
				var arguments any
				if json.Unmarshal([]byte(part.Arguments), &arguments) != nil {
					arguments = map[string]any{}
				}
				parts = append(parts, map[string]any{"functionCall": map[string]any{
					"id": part.ToolID, "name": part.ToolName, "args": arguments,
				}})
			case "tool_result":
				parts = append(parts, map[string]any{"functionResponse": map[string]any{
					"id": part.ToolID, "name": part.ToolName, "response": map[string]any{"result": part.Text},
				}})
			}
		}
		if len(parts) > 0 {
			contents = append(contents, map[string]any{"role": role, "parts": parts})
		}
	}
	if len(system) > 0 {
		object["systemInstruction"] = map[string]any{"parts": system}
		// normalizeGeminiContext already folded a snake_case instruction into
		// the system messages; keeping it would send the field twice, which
		// protobuf JSON parsers reject as a duplicate field.
		delete(object, "system_instruction")
	}
	object["contents"] = contents
}

func renderConversationMessages(format contextWireFormat, object map[string]any, messages []Message) {
	switch format {
	case contextFormatResponses:
		renderResponsesContext(object, messages)
	case contextFormatOpenAI:
		renderOpenAIContext(object, messages)
	case contextFormatClaude:
		renderClaudeContext(object, messages)
	case contextFormatGemini:
		renderGeminiContext(object, messages)
	}
}
