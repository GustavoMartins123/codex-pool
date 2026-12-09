package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/jsonvalue"
	"codex-pool-proxy/internal/wire"
)

func decodeMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, raw)
	}
	return value
}

func TestBuildAntigravityOpenAIRequest(t *testing.T) {
	body := []byte(`{
      "model":"gemini-3-flash",
	  "stream":true,
      "messages":[
        {"role":"system","content":"be terse"},
        {"role":"user","content":[{"type":"text","text":"inspect"},{"type":"image_url","image_url":{"url":"data:image/png;base64,YQ=="}}]},
        {"role":"assistant","reasoning_content":"plan","reasoning_signature":"sig","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read file","arguments":"{\"path\":\"a\"}"}}]},
        {"role":"tool","tool_call_id":"call_1","name":"read_file","content":"ok"}
      ],
      "tools":[{"type":"function","function":{"name":"read file","parameters":{"type":"object","properties":{"path":{"type":"string","default":"a"}}}}}],
      "tool_choice":{"type":"function","function":{"name":"read file"}},
      "max_completion_tokens":512
    }`)
	request, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/chat/completions", body, "gemini-3-flash", "project-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if request.PublicModel != "gemini-3-flash" || !request.ClientStream {
		t.Fatalf("unexpected request metadata: %#v", request)
	}
	envelope := decodeMap(t, request.Body)
	if envelope["requestType"] != "agent" || envelope["project"] != "project-1" {
		t.Fatalf("bad envelope: %#v", envelope)
	}
	inner := envelope["request"].(map[string]any)
	if _, ok := inner["safetySettings"]; ok {
		t.Fatal("safety settings must be removed")
	}
	if !isAntigravitySessionID(inner["sessionId"].(string)) {
		t.Fatalf("bad session ID: %v", inner["sessionId"])
	}
	contents := inner["contents"].([]any)
	userParts := contents[0].(map[string]any)["parts"].([]any)
	if _, ok := userParts[1].(map[string]any)["inlineData"]; !ok {
		t.Fatalf("image was not translated: %#v", userParts)
	}
	modelParts := contents[1].(map[string]any)["parts"].([]any)
	thought := modelParts[0].(map[string]any)
	if thought["thought"] != true || thought["thoughtSignature"] != "sig" {
		t.Fatalf("thinking signature lost: %#v", thought)
	}
	call := modelParts[1].(map[string]any)["functionCall"].(map[string]any)
	if call["name"] != "read_file" {
		t.Fatalf("tool name not sanitized: %#v", call)
	}
	if modelParts[1].(map[string]any)["thoughtSignature"] != "skip_thought_signature_validator" {
		t.Fatalf("function call replay signature missing: %#v", modelParts[1])
	}
	cfg := inner["generationConfig"].(map[string]any)
	if cfg["maxOutputTokens"] != float64(512) {
		t.Fatalf("generation config maxOutputTokens = %#v, want 512", cfg["maxOutputTokens"])
	}
}

func TestBuildAntigravityOpenAIRequestBackfillsToolResponseName(t *testing.T) {
	body := []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"run it"},{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"mcp/read file","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call-1","content":"ok"}],"tools":[{"type":"function","function":{"name":"mcp/read file","parameters":{"type":"object"}}}]}`)
	prepared, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/chat/completions", body, "gemini-3-flash", "project", "")
	if err != nil {
		t.Fatal(err)
	}
	inner := decodeMap(t, prepared.Body)["request"].(map[string]any)
	contents := inner["contents"].([]any)
	response := jsonvalue.Map(jsonvalue.Map(contents[len(contents)-1])["parts"].([]any)[0])["functionResponse"].(map[string]any)
	if response["name"] != "mcp_read_file" {
		t.Fatalf("function response name = %#v", response)
	}
}

func TestBuildAntigravityOpenAIRequestResolvesToolResponseNameByCallID(t *testing.T) {
	body := []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"run it"},{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"first_tool","arguments":"{}"}},{"id":"call-2","type":"function","function":{"name":"second_tool","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call-2","name":"call-2","content":"two"},{"role":"tool","tool_call_id":"call-1","name":"call-1","content":"one"}],"tools":[{"type":"function","function":{"name":"first_tool","parameters":{"type":"object"}}},{"type":"function","function":{"name":"second_tool","parameters":{"type":"object"}}}]}`)
	prepared, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/chat/completions", body, "gemini-3-flash", "project", "")
	if err != nil {
		t.Fatal(err)
	}
	inner := decodeMap(t, prepared.Body)["request"].(map[string]any)
	contents := inner["contents"].([]any)
	responses := map[string]map[string]any{}
	for _, raw := range contents {
		for _, rawPart := range jsonvalue.Slice(jsonvalue.Map(raw)["parts"]) {
			if response := jsonvalue.Map(jsonvalue.Map(rawPart)["functionResponse"]); response != nil {
				responses[jsonvalue.String(response["id"])] = response
			}
		}
	}
	if responses["call-2"]["name"] != "second_tool" || responses["call-1"]["name"] != "first_tool" {
		t.Fatalf("tool response names = %#v", responses)
	}
}

func TestBuildAntigravityAnthropicRequestBackfillsToolResultName(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"run it"},{"role":"assistant","content":[{"type":"tool_use","id":"tool-1","name":"mcp/read file","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool-1","content":"ok"}]}],"tools":[{"name":"mcp/read file","input_schema":{"type":"object"}}]}`)
	prepared, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/messages", body, "claude-sonnet-4-6", "project", "")
	if err != nil {
		t.Fatal(err)
	}
	inner := decodeMap(t, prepared.Body)["request"].(map[string]any)
	contents := inner["contents"].([]any)
	response := jsonvalue.Map(jsonvalue.Map(contents[len(contents)-1])["parts"].([]any)[0])["functionResponse"].(map[string]any)
	if response["name"] != "mcp_read_file" {
		t.Fatalf("function response name = %#v", response)
	}
}

func TestBuildAntigravityToolDeclarationDefaultsToObjectSchema(t *testing.T) {
	body := []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"run it"}],"tools":[{"type":"function","function":{"name":"ping"}}],"tool_choice":"required"}`)
	prepared, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/chat/completions", body, "gemini-3-flash", "project", "")
	if err != nil {
		t.Fatal(err)
	}
	inner := decodeMap(t, prepared.Body)["request"].(map[string]any)
	declaration := inner["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)
	parameters, ok := declaration["parameters"].(map[string]any)
	if !ok || parameters["type"] != "object" {
		t.Fatalf("parameters = %#v", declaration["parameters"])
	}
	if properties, ok := parameters["properties"].(map[string]any); !ok || len(properties) != 0 {
		t.Fatalf("default properties = %#v", parameters["properties"])
	}
	if _, exists := declaration["description"]; exists {
		t.Fatalf("null description leaked: %#v", declaration)
	}
}

func TestPrepareAntigravityUnwrapsCodeAssistEnvelope(t *testing.T) {
	body := []byte(`{
		"model":"gemini-3.7-flash",
		"userAgent":"cute-code",
		"requestId":"cute-code-1",
		"request":{
			"contents":[{"role":"user","parts":[{"text":"hi"}]}],
			"generationConfig":{"temperature":0.2}
		}
	}`)
	request, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1internal:streamGenerateContent", body, "gemini-3.7-flash", "project-1", "conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if !request.ClientStream {
		t.Fatal("Code Assist streamGenerateContent must be treated as streaming")
	}
	envelope := decodeMap(t, request.Body)
	inner := envelope["request"].(map[string]any)
	if _, nested := inner["request"]; nested {
		t.Fatalf("Code Assist envelope was nested: %#v", inner)
	}
	if _, leaked := inner["userAgent"]; leaked {
		t.Fatalf("client userAgent leaked into Gemini request: %#v", inner)
	}
	contents := inner["contents"].([]any)
	parts := contents[0].(map[string]any)["parts"].([]any)
	if parts[0].(map[string]any)["text"] != "hi" {
		t.Fatalf("contents lost: %#v", contents)
	}
	if !isAntigravitySessionID(inner["sessionId"].(string)) {
		t.Fatalf("sessionId = %v", inner["sessionId"])
	}
	if envelope["project"] != "project-1" {
		t.Fatalf("project = %v", envelope["project"])
	}
}

func TestBuildAntigravityResponsesAndClaudeRequests(t *testing.T) {
	responses := []byte(`{"model":"gemini-3-flash","instructions":"system","input":[{"type":"reasoning","encrypted_content":"signed","content":[{"type":"output_text","text":"thought"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{\"q\":1}"},{"type":"function_call_output","call_id":"c1","output":"done"}],"tools":[{"type":"web_search_preview"}]}`)
	var inner map[string]any
	for _, path := range []string{"/v1/responses", "/backend-api/codex/responses"} {
		req, err := prepareAntigravityRequest(newAntigravityRuntime(), path, responses, "gemini-3-flash", "p", "")
		if err != nil {
			t.Fatal(err)
		}
		if req.Format != wire.FormatResponses {
			t.Fatalf("%s format = %s", path, req.Format)
		}
		inner = decodeMap(t, req.Body)["request"].(map[string]any)
		contents := inner["contents"].([]any)
		parts := contents[0].(map[string]any)["parts"].([]any)
		if parts[0].(map[string]any)["thought"] != true || parts[1].(map[string]any)["thoughtSignature"] != "skip_thought_signature_validator" {
			t.Fatalf("native reasoning layout missing: %#v", parts)
		}
		callPart := contents[2].(map[string]any)["parts"].([]any)[0].(map[string]any)
		if callPart["thoughtSignature"] != "skip_thought_signature_validator" {
			t.Fatalf("Responses function call replay signature missing: %#v", callPart)
		}
		if _, exists := inner["input"]; exists {
			t.Fatalf("Responses input leaked into Gemini request: %#v", inner)
		}
		if _, exists := inner["tools"]; exists {
			t.Fatalf("Responses built-in tool leaked upstream: %#v", inner["tools"])
		}
	}

	claude := []byte(`{"model":"claude-sonnet-4-6","system":[{"type":"text","text":"system"}],"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig"},{"type":"tool_use","id":"t1","name":"find","input":{"x":1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}],"thinking":{"type":"enabled","budget_tokens":1024},"tools":[{"name":"find","input_schema":{"type":"object"}}]}`)
	req, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/messages", claude, "claude-sonnet-4-6", "p", "")
	if err != nil {
		t.Fatal(err)
	}
	inner = decodeMap(t, req.Body)["request"].(map[string]any)
	thinking := inner["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if thinking["thinkingBudget"] != float64(1024) {
		t.Fatalf("thinking config: %#v", thinking)
	}
}

func TestBuildAntigravityResponsesCleansNestedToolSchemas(t *testing.T) {
	body := []byte(`{
		"model":"gemini-3.1-flash-lite",
		"input":"hi",
		"reasoning":{"effort":"low"},
		"tools":[{"type":"function","name":"run","description":"run it","parameters":{
			"type":"object",
			"properties":{
				"count":{"type":"array","items":{"type":"integer","exclusiveMinimum":0}},
				"mode":{"anyOf":[{"type":"string"},{"const":"auto"}]},
				"const":{"type":"string"}
			},
			"required":["count","mode","missing"],
			"additionalProperties":false
		}}]
	}`)
	request, err := prepareAntigravityRequest(newAntigravityRuntime(), "/backend-api/codex/responses", body, "gemini-3.1-flash-lite", "p", "")
	if err != nil {
		t.Fatal(err)
	}
	inner := decodeMap(t, request.Body)["request"].(map[string]any)
	encoded, err := json.Marshal(inner)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{`"exclusiveMinimum":`, `"anyOf":`, `"additionalProperties":`} {
		if bytes.Contains(encoded, []byte(forbidden)) {
			t.Fatalf("unsupported schema keyword %s leaked upstream: %s", forbidden, encoded)
		}
	}
	declaration := inner["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)
	schema := declaration["parameters"].(map[string]any)
	properties := schema["properties"].(map[string]any)
	if _, exists := properties["const"]; !exists {
		t.Fatalf("property literally named const was removed: %#v", properties)
	}
	required := schema["required"].([]any)
	if len(required) != 2 {
		t.Fatalf("required = %#v", required)
	}
	config := inner["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if config["thinkingLevel"] != "low" || config["includeThoughts"] != true {
		t.Fatalf("reasoning config = %#v", config)
	}
}

func TestBuildAntigravityResponsesDropsBuiltInToolsBesideFunctions(t *testing.T) {
	body := []byte(`{"model":"gemini-3.1-flash-lite","input":"hi","tool_choice":"auto","tools":[{"type":"web_search_preview"},{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`)
	request, err := prepareAntigravityRequest(newAntigravityRuntime(), "/backend-api/codex/responses", body, "gemini-3.1-flash-lite", "p", "")
	if err != nil {
		t.Fatal(err)
	}
	inner := decodeMap(t, request.Body)["request"].(map[string]any)
	tools := inner["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("Responses tools = %#v", tools)
	}
	if _, exists := tools[0].(map[string]any)["googleSearch"]; exists {
		t.Fatalf("Responses built-in tool leaked upstream: %#v", tools)
	}
	toolConfig := inner["toolConfig"].(map[string]any)
	if _, exists := toolConfig["includeServerSideToolInvocations"]; exists {
		t.Fatalf("Responses enabled Gemini tool combination: %#v", toolConfig)
	}
	if _, ok := toolConfig["functionCallingConfig"].(map[string]any); !ok {
		t.Fatalf("function calling config missing: %#v", toolConfig)
	}
	if toolConfig["functionCallingConfig"].(map[string]any)["mode"] != "AUTO" {
		t.Fatalf("mixed tool mode = %#v", toolConfig)
	}
}

func TestBuildAntigravityResponsesMapsFunctionNamesDeterministically(t *testing.T) {
	first := "123:mcp/read file"
	second := "123:mcp@read file"
	body := []byte(`{"model":"gemini-3.5-flash","input":[{"type":"function_call","call_id":"c2","name":"` + second + `","arguments":"{}"},{"type":"function_call","call_id":"c1","name":"` + first + `","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"one"},{"type":"function_call_output","call_id":"c2","output":"two"}],"tools":[{"type":"function","name":"` + first + `","parameters":{"type":"object"}},{"type":"function","name":"` + second + `","parameters":{"type":"object"}},{"type":"function","name":"` + first + `","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":"` + second + `"}}`)
	request, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/responses", body, "gemini-3.5-flash", "p", "")
	if err != nil {
		t.Fatal(err)
	}
	inner := decodeMap(t, request.Body)["request"].(map[string]any)
	declarations := inner["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)
	if len(declarations) != 2 {
		t.Fatalf("declarations = %#v, want two unique tools", declarations)
	}
	firstMapped := jsonvalue.String(declarations[0].(map[string]any)["name"])
	secondMapped := jsonvalue.String(declarations[1].(map[string]any)["name"])
	if firstMapped == secondMapped || !strings.HasPrefix(firstMapped, "_123:mcp_") || !strings.HasPrefix(secondMapped, "_123:mcp_") {
		t.Fatalf("mapped names = %q, %q", firstMapped, secondMapped)
	}
	if len(firstMapped) > 64 || len(secondMapped) > 64 {
		t.Fatalf("mapped names exceed Gemini limit: %d, %d", len(firstMapped), len(secondMapped))
	}
	allowed := inner["toolConfig"].(map[string]any)["functionCallingConfig"].(map[string]any)["allowedFunctionNames"].([]any)
	if allowed[0] != secondMapped {
		t.Fatalf("tool choice = %#v, want %q", allowed, secondMapped)
	}
	contents := inner["contents"].([]any)
	if len(contents) != 4 {
		t.Fatalf("contents = %#v, want calls paired with outputs by call_id", contents)
	}
	for index, callID := range []string{"c2", "c2", "c1", "c1"} {
		parts := contents[index].(map[string]any)["parts"].([]any)
		part := parts[0].(map[string]any)
		var got string
		if call, ok := part["functionCall"].(map[string]any); ok {
			got = jsonvalue.String(call["id"])
		} else {
			got = jsonvalue.String(part["functionResponse"].(map[string]any)["id"])
		}
		if got != callID {
			t.Fatalf("contents[%d] call ID = %q, want %q", index, got, callID)
		}
	}
}

func TestBuildAntigravityResponsesPreservesNativeReasoningHistory(t *testing.T) {
	body := []byte(`{"model":"gemini-3.5-flash","input":[{"type":"reasoning","encrypted_content":"gemini#native-signature","summary":[{"type":"summary_text","text":"first "},{"type":"summary_text","text":"second"}]},{"type":"message","role":"user","content":[{"type":"output_text","text":"visible answer"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)
	request, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/responses", body, "gemini-3.5-flash", "p", "")
	if err != nil {
		t.Fatal(err)
	}
	contents := decodeMap(t, request.Body)["request"].(map[string]any)["contents"].([]any)
	if len(contents) != 2 {
		t.Fatalf("contents = %#v", contents)
	}
	parts := contents[0].(map[string]any)["parts"].([]any)
	if len(parts) != 2 || parts[0].(map[string]any)["text"] != "first second" || parts[0].(map[string]any)["thoughtSignature"] != nil {
		t.Fatalf("thought part = %#v", parts)
	}
	if parts[1].(map[string]any)["text"] != "visible answer" || parts[1].(map[string]any)["thoughtSignature"] != "native-signature" {
		t.Fatalf("signed visible part = %#v", parts[1])
	}
}

func TestBuildAntigravityResponsesMapsRolesMediaReasoningAndSchema(t *testing.T) {
	body := []byte(`{
		"model":"gemini-3.5-flash","instructions":"base",
		"input":[
			{"type":"message","role":"developer","content":[{"type":"input_text","text":"developer"}]},
			{"type":"message","role":"user","content":[
				{"type":"input_text","text":"look"},
				{"type":"input_image","url":"https://example.com/a.png"},
				{"type":"input_audio","data":"YQ==","format":"mp3"},
				{"type":"output_text","text":"old model output"},
				{"type":"input_text","text":"next user input"}
			]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"trailing prefill"}]}
		],
		"reasoning":{"effort":"auto"},
		"text":{"format":{"type":"json_schema","schema":{"type":"object","additionalProperties":false,"properties":{"answer":{"type":"string","minLength":1}}}}}
	}`)
	request, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/responses", body, "gemini-3.5-flash", "p", "")
	if err != nil {
		t.Fatal(err)
	}
	inner := decodeMap(t, request.Body)["request"].(map[string]any)
	systemParts := inner["systemInstruction"].(map[string]any)["parts"].([]any)
	if len(systemParts) != 2 || jsonvalue.Map(systemParts[1])["text"] != "developer" {
		t.Fatalf("system instruction = %#v", systemParts)
	}
	contents := inner["contents"].([]any)
	if len(contents) != 3 || jsonvalue.Map(contents[0])["role"] != "user" || jsonvalue.Map(contents[1])["role"] != "model" || jsonvalue.Map(contents[2])["role"] != "user" {
		t.Fatalf("role-split contents = %#v", contents)
	}
	userParts := jsonvalue.Map(contents[0])["parts"].([]any)
	if jsonvalue.Map(userParts[1])["fileData"] == nil || jsonvalue.Map(userParts[2])["inlineData"].(map[string]any)["mimeType"] != "audio/mpeg" {
		t.Fatalf("media parts = %#v", userParts)
	}
	config := inner["generationConfig"].(map[string]any)
	thinking := config["thinkingConfig"].(map[string]any)
	if thinking["thinkingBudget"] != float64(-1) || thinking["includeThoughts"] != true {
		t.Fatalf("thinking config = %#v", thinking)
	}
	if _, exists := config["responseSchema"]; exists {
		t.Fatalf("responseSchema leaked: %#v", config)
	}
	schema := config["responseJsonSchema"].(map[string]any)
	if schema["additionalProperties"] != false || jsonvalue.Map(jsonvalue.Map(schema["properties"])["answer"])["minLength"] != float64(1) {
		t.Fatalf("responseJsonSchema was altered: %#v", schema)
	}
}

func TestBuildAntigravityResponsesUsesNamedThinkingLevelAndOrphanOutputName(t *testing.T) {
	body := []byte(`{"model":"gemini-3.1-flash-lite","input":[{"type":"function_call_output","call_id":"orphan","output":"done"}],"reasoning":{"effort":"high"}}`)
	request, err := prepareAntigravityRequest(newAntigravityRuntime(), "/v1/responses", body, "gemini-3.1-flash-lite", "p", "")
	if err != nil {
		t.Fatal(err)
	}
	inner := decodeMap(t, request.Body)["request"].(map[string]any)
	thinking := inner["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if thinking["thinkingLevel"] != "high" {
		t.Fatalf("thinking config = %#v", thinking)
	}
	response := jsonvalue.Map(jsonvalue.Map(inner["contents"].([]any)[0])["parts"].([]any)[0])["functionResponse"].(map[string]any)
	if response["name"] != "unknown" {
		t.Fatalf("orphan response = %#v", response)
	}
}

func antigravityFixture() []byte {
	return []byte(`{"response":{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"reason","thought":true,"thoughtSignature":"signed"},{"text":"answer"},{"functionCall":{"id":"c1","name":"lookup","args":{"q":1}}},{"inlineData":{"mimeType":"image/png","data":"YQ=="}}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"thoughtsTokenCount":2,"cachedContentTokenCount":3,"totalTokenCount":15}},"traceId":"trace"}`)
}

func TestTranslateAntigravityResponses(t *testing.T) {
	for _, format := range []wire.RequestFormat{wire.FormatGemini, wire.FormatOpenAI, wire.FormatResponses, wire.FormatClaude} {
		t.Run(format.String(), func(t *testing.T) {
			out, err := wire.GeminiResponseToClient(antigravityFixture(), format, "gemini-3-flash", wire.ResponsesToolContext{})
			if err != nil {
				t.Fatal(err)
			}
			obj := decodeMap(t, out)
			switch format {
			case wire.FormatGemini:
				if _, ok := obj["candidates"]; !ok {
					t.Fatalf("wrapper was not removed: %#v", obj)
				}
			case wire.FormatOpenAI:
				message := obj["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
				if message["reasoning_signature"] != "signed" || len(message["tool_calls"].([]any)) != 1 || len(message["images"].([]any)) != 1 {
					t.Fatalf("OpenAI response lost content: %#v", message)
				}
			case wire.FormatResponses:
				if obj["object"] != "response" || len(obj["output"].([]any)) != 4 {
					t.Fatalf("bad Responses response: %#v", obj)
				}
			case wire.FormatClaude:
				if obj["stop_reason"] != "tool_use" || len(obj["content"].([]any)) != 4 {
					t.Fatalf("bad Claude response: %#v", obj)
				}
			}
		})
	}
}

func TestPrepareAntigravityNormalizesMaxOutputTokens(t *testing.T) {
	rt := newAntigravityRuntime()
	rt.models.ReplaceAccount("ag-1", AntigravityAccountSnapshot{
		FetchedAt: time.Now(),
		Models: map[string]AntigravityModelInfo{
			"gemini-4-neon-xhigh":    {ID: "gemini-4-neon-xhigh", MaxOutputTokens: 262144},
			"gemini-3.1-flash-lite":  {ID: "gemini-3.1-flash-lite", MaxOutputTokens: 65535},
			"gemini-3.1-flash-image": {ID: "gemini-3.1-flash-image", MaxOutputTokens: 32768},
			"gemini-3.8-flash":       {ID: "gemini-3.8-flash", MaxOutputTokens: 65536},
			"claude-opus-5-5-high":   {ID: "claude-opus-5-5-high", MaxOutputTokens: 128000},
		},
	})
	// Second snapshot with higher reported limit verifies minimum positive limit wins.
	rt.models.ReplaceAccount("ag-2", AntigravityAccountSnapshot{
		FetchedAt: time.Now(),
		Models: map[string]AntigravityModelInfo{
			"gemini-3.1-flash-lite": {ID: "gemini-3.1-flash-lite", MaxOutputTokens: 65536},
		},
	})

	cases := []struct {
		name    string
		path    string
		model   string
		body    string
		want    int
		wantSet bool
	}{
		{
			name:    "gemini_native_within_limit_preserved",
			path:    "/v1beta/models/gemini-4-neon-xhigh:streamGenerateContent",
			model:   "gemini-4-neon-xhigh",
			body:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":65536,"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"XHIGH"}}}`,
			want:    65536,
			wantSet: true,
		},
		{
			name:    "gemini_native_at_full_limit_preserved",
			path:    "/v1beta/models/gemini-4-neon-xhigh:streamGenerateContent",
			model:   "gemini-4-neon-xhigh",
			body:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":262144,"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"XHIGH"}}}`,
			want:    262144,
			wantSet: true,
		},
		{
			name:    "flash_lite_clamped_from_65536_to_65535",
			path:    "/v1beta/models/gemini-3.1-flash-lite:streamGenerateContent",
			model:   "gemini-3.1-flash-lite",
			body:    `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":65536}}`,
			want:    65535,
			wantSet: true,
		},
		{
			name:    "image_model_clamped_to_32768",
			path:    "/v1beta/models/gemini-3.1-flash-image:streamGenerateContent",
			model:   "gemini-3.1-flash-image",
			body:    `{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{"maxOutputTokens":65536}}`,
			want:    32768,
			wantSet: true,
		},
		{
			name:    "claude_clamped_to_128000",
			path:    "/v1/messages",
			model:   "claude-opus-5-5-high",
			body:    `{"model":"claude-opus-5-5-high","max_tokens":500000,"messages":[{"role":"user","content":"hi"}]}`,
			want:    128000,
			wantSet: true,
		},
		{
			name:    "non_positive_dropped",
			path:    "/v1/responses",
			model:   "gemini-3.8-flash",
			body:    `{"model":"gemini-3.8-flash","input":"hi","max_output_tokens":0}`,
			wantSet: false,
		},
		{
			name:    "gemini_thinking_budget_conflict_dropped",
			path:    "/v1/chat/completions",
			model:   "gemini-3.8-flash",
			body:    `{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high","max_tokens":1024}`,
			wantSet: false,
		},
		{
			name:    "gemini_above_thinking_budget_preserved",
			path:    "/v1/chat/completions",
			model:   "gemini-3.8-flash",
			body:    `{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low","max_tokens":8192}`,
			want:    8192,
			wantSet: true,
		},
		{
			name:    "claude_with_thinking_budget_preserved",
			path:    "/v1/messages",
			model:   "claude-opus-5-5-high",
			body:    `{"model":"claude-opus-5-5-high","max_tokens":16384,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"hi"}]}`,
			want:    16384,
			wantSet: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := prepareAntigravityRequest(rt, tc.path, []byte(tc.body), tc.model, "project", "session")
			if err != nil {
				t.Fatal(err)
			}
			root := decodeMap(t, prepared.Body)
			request := root["request"].(map[string]any)
			config := jsonvalue.Map(request["generationConfig"])
			got, exists := config["maxOutputTokens"]
			if exists != tc.wantSet {
				t.Fatalf("maxOutputTokens exists=%v (%#v), want exists=%v (config=%#v)", exists, got, tc.wantSet, config)
			}
			if tc.wantSet && got != float64(tc.want) {
				t.Fatalf("maxOutputTokens = %#v, want %d", got, tc.want)
			}
		})
	}
}

func TestAntigravityStreamingTranslations(t *testing.T) {
	for _, format := range []wire.RequestFormat{wire.FormatGemini, wire.FormatOpenAI, wire.FormatResponses, wire.FormatClaude} {
		t.Run(format.String(), func(t *testing.T) {
			var out bytes.Buffer
			writer := wire.NewGeminiToClientStream(&out, format, "gemini-3-flash", wire.ResponsesToolContext{})
			fixture := append([]byte("data: "), antigravityFixture()...)
			fixture = append(fixture, []byte("\n\n")...)
			mid := len(fixture) / 2
			if _, err := writer.Write(fixture[:mid]); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write(fixture[mid:]); err != nil {
				t.Fatal(err)
			}
			got := out.String()
			switch format {
			case wire.FormatGemini:
				if strings.Contains(got, `"response"`) || !strings.Contains(got, `"candidates"`) {
					t.Fatalf("bad Gemini stream: %s", got)
				}
			case wire.FormatOpenAI:
				if !strings.Contains(got, `chat.completion.chunk`) || !strings.Contains(got, `data: [DONE]`) {
					t.Fatalf("bad OpenAI stream: %s", got)
				}
			case wire.FormatResponses:
				completedIndex := strings.LastIndex(got, `event: response.completed`)
				if !strings.Contains(got, `event: response.created`) || completedIndex < 0 || !strings.Contains(got, `response.function_call_arguments.delta`) || !strings.Contains(got, `event: response.content_part.added`) || !strings.Contains(got, `event: response.content_part.done`) || !strings.Contains(got[completedIndex:], `"output":[{`) {
					t.Fatalf("bad Responses stream: %s", got)
				}
			case wire.FormatClaude:
				if !strings.Contains(got, `event: message_start`) || !strings.Contains(got, `thinking_delta`) || !strings.Contains(got, `event: message_stop`) {
					t.Fatalf("bad Claude stream: %s", got)
				}
			}
		})
	}
}

func TestTranslateAntigravityErrorShapes(t *testing.T) {
	body := []byte(`{"error":{"code":429,"message":"quota exhausted","status":"RESOURCE_EXHAUSTED"}}`)
	claude := decodeMap(t, wire.GeminiErrorToClient(body, wire.FormatClaude, 429))
	if claude["error"].(map[string]any)["type"] != "rate_limit_error" {
		t.Fatalf("bad Claude error: %#v", claude)
	}
	openAI := decodeMap(t, wire.GeminiErrorToClient(body, wire.FormatOpenAI, 429))
	if openAI["error"].(map[string]any)["type"] != "rate_limit_error" {
		t.Fatalf("bad OpenAI error: %#v", openAI)
	}
}

func TestTranslateAntigravityErrorPreservesUpstreamCodeAndType(t *testing.T) {
	body := []byte(`{"error":{"code":"INVALID_ARGUMENT","type":"invalid_request_error","message":"Request contains an invalid argument."}}`)
	got := decodeMap(t, wire.GeminiErrorToClient(body, wire.FormatOpenAI, http.StatusBadRequest))
	errObj := got["error"].(map[string]any)
	if errObj["code"] != "invalid_argument" || errObj["type"] != "invalid_request_error" {
		t.Fatalf("upstream error fields were not preserved: %#v", errObj)
	}
	if summary := antigravityErrorSummary(body); !strings.Contains(summary, "code=INVALID_ARGUMENT") || !strings.Contains(summary, "message=Request contains an invalid argument.") {
		t.Fatalf("error summary = %q", summary)
	}
}

func antigravityRequestContents(t *testing.T, path string, body []byte, model string) []any {
	t.Helper()
	request, err := prepareAntigravityRequest(newAntigravityRuntime(), path, body, model, "project-1", "")
	if err != nil {
		t.Fatal(err)
	}
	envelope := decodeMap(t, request.Body)
	return jsonvalue.Slice(envelope["request"].(map[string]any)["contents"])
}

// Gemini rejects any generateContent request whose final content has the model
// role ("Requests ending with a model turn are not supported"). An aborted
// turn replayed by the client ends with signed reasoning parts, so stripping
// plain-text prefill alone is not enough: a trailing user turn must be added.
func TestAntigravityAppendsUserTurnAfterTrailingAbortedReasoning(t *testing.T) {
	body := []byte(`{"model":"gemini-3.5-flash","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},
		{"type":"reasoning","encrypted_content":"gemini#sig-aborted","summary":[{"type":"summary_text","text":"partial thinking"}]}
	]}`)
	contents := antigravityRequestContents(t, "/v1/responses", body, "gemini-3.5-flash")
	if len(contents) < 2 {
		t.Fatalf("contents = %#v", contents)
	}
	last := jsonvalue.Map(contents[len(contents)-1])
	if jsonvalue.String(last["role"]) != "user" {
		t.Fatalf("request still ends with role=%q contents=%#v", jsonvalue.String(last["role"]), contents)
	}
}

func TestAntigravityAppendsUserTurnAfterTrailingSignedText(t *testing.T) {
	body := []byte(`{"model":"gemini-3.5-flash","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},
		{"type":"reasoning","encrypted_content":"gemini#sig-1","summary":[{"type":"summary_text","text":"thinking"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial answer"}]}
	]}`)
	contents := antigravityRequestContents(t, "/v1/responses", body, "gemini-3.5-flash")
	last := jsonvalue.Map(contents[len(contents)-1])
	if jsonvalue.String(last["role"]) != "user" {
		t.Fatalf("request still ends with role=%q contents=%#v", jsonvalue.String(last["role"]), contents)
	}
	// The signed partial answer must survive; only a continuation turn is added.
	signed := false
	for _, raw := range contents {
		for _, rawPart := range jsonvalue.Slice(jsonvalue.Map(raw)["parts"]) {
			if part := jsonvalue.Map(rawPart); part["text"] == "partial answer" && part["thoughtSignature"] == "sig-1" {
				signed = true
			}
		}
	}
	if !signed {
		t.Fatalf("signed partial answer lost: %#v", contents)
	}
}

func TestAntigravitySynthesizesResponsesForTrailingFunctionCalls(t *testing.T) {
	body := []byte(`{"model":"gemini-3.5-flash","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"run it"}]},
		{"type":"function_call","call_id":"call-1","name":"exec_command","arguments":"{\"cmd\":\"pwd\"}"}
	]}`)
	contents := antigravityRequestContents(t, "/v1/responses", body, "gemini-3.5-flash")
	last := jsonvalue.Map(contents[len(contents)-1])
	if jsonvalue.String(last["role"]) != "user" {
		t.Fatalf("request still ends with role=%q contents=%#v", jsonvalue.String(last["role"]), contents)
	}
	parts := jsonvalue.Slice(last["parts"])
	if len(parts) != 1 {
		t.Fatalf("synthesized turn parts = %#v", parts)
	}
	response := jsonvalue.Map(jsonvalue.Map(parts[0])["functionResponse"])
	if response == nil || jsonvalue.String(response["id"]) != "call-1" || jsonvalue.String(response["name"]) == "" || response["response"] == nil {
		t.Fatalf("synthesized function response = %#v", response)
	}
}

func TestAntigravityPlainPrefillIsStillStrippedWithoutUserTurn(t *testing.T) {
	body := []byte(`{"model":"gemini-3.5-flash","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"trailing prefill"}]}
	]}`)
	contents := antigravityRequestContents(t, "/v1/responses", body, "gemini-3.5-flash")
	if len(contents) != 1 || jsonvalue.String(jsonvalue.Map(contents[0])["role"]) != "user" {
		t.Fatalf("plain prefill was not stripped: %#v", contents)
	}
}

func TestAntigravityNativeGeminiRequestGetsTrailingUserTurn(t *testing.T) {
	body := []byte(`{"contents":[
		{"role":"user","parts":[{"text":"hello"}]},
		{"role":"model","parts":[{"text":"cut off mid sentence"}]}
	]}`)
	contents := antigravityRequestContents(t, "/v1beta/models/gemini-2.5-pro:streamGenerateContent", body, "gemini-2.5-pro")
	last := jsonvalue.Map(contents[len(contents)-1])
	if jsonvalue.String(last["role"]) != "user" {
		t.Fatalf("native request still ends with role=%q contents=%#v", jsonvalue.String(last["role"]), contents)
	}
}

func TestPrepareAntigravityMatchesOfficialCLIEnvelopeAndLabels(t *testing.T) {
	rt := newAntigravityRuntime()
	rt.models.ReplaceAccount("ag-1", AntigravityAccountSnapshot{
		FetchedAt: time.Now(),
		Models: map[string]AntigravityModelInfo{
			"gemini-4-hydrogen-high": {
				ID:  "gemini-4-hydrogen-high",
				Raw: map[string]json.RawMessage{"model": json.RawMessage(`"MODEL_PLACEHOLDER_M525"`)},
			},
			"claude-sonnet-4-6": {ID: "claude-sonnet-4-6"},
		},
	})

	reqIDPattern := regexp.MustCompile(`^agent/([0-9a-f-]{36})/([0-9]{13,})/([0-9a-f-]{36})/([0-9]+)$`)

	turn1Body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
	turn2Body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"hi"}]},{"role":"user","parts":[{"text":"next"}]}]}`)
	prepared1, err := prepareAntigravityRequest(rt, "/v1beta/models/gemini-4-hydrogen-high:streamGenerateContent", turn1Body, "gemini-4-hydrogen-high", "aicode-consumers", "conv-123")
	if err != nil {
		t.Fatal(err)
	}
	prepared2, err := prepareAntigravityRequest(rt, "/v1beta/models/gemini-4-hydrogen-high:streamGenerateContent", turn2Body, "gemini-4-hydrogen-high", "aicode-consumers", "conv-123")
	if err != nil {
		t.Fatal(err)
	}

	env1 := decodeMap(t, prepared1.Body)
	env2 := decodeMap(t, prepared2.Body)
	if env1["userAgent"] != "antigravity" || env1["requestType"] != "agent" || env1["project"] != "aicode-consumers" {
		t.Fatalf("unexpected envelope: %#v", env1)
	}
	reqID1 := jsonvalue.String(env1["requestId"])
	match1 := reqIDPattern.FindStringSubmatch(reqID1)
	if len(match1) != 5 || match1[4] != "1" {
		t.Fatalf("turn 1 requestId = %q, want agent/<uuid>/<ms>/<uuid>/1 (one step per content)", reqID1)
	}
	reqID2 := jsonvalue.String(env2["requestId"])
	match2 := reqIDPattern.FindStringSubmatch(reqID2)
	if len(match2) != 5 || match2[4] != "3" {
		t.Fatalf("turn 2 requestId = %q, want agent/<uuid>/<ms>/<uuid>/3", reqID2)
	}
	inner1 := env1["request"].(map[string]any)
	inner2 := env2["request"].(map[string]any)
	sessionID := jsonvalue.String(inner1["sessionId"])
	if !isAntigravitySessionID(sessionID) || sessionID != jsonvalue.String(inner2["sessionId"]) {
		t.Fatalf("sessionId must be positive and deterministic: %q vs %q", sessionID, inner2["sessionId"])
	}
	labels1 := inner1["labels"].(map[string]any)
	labels2 := inner2["labels"].(map[string]any)
	if labels1["cascade_id"] != match1[1] || labels1["root_cascade_id"] != match1[1] || labels1["trajectory_id"] != match1[3] {
		t.Fatalf("labels IDs do not match requestId %q: %#v", reqID1, labels1)
	}
	if labels1["cascade_id"] != labels2["cascade_id"] || labels1["trajectory_id"] != labels2["trajectory_id"] {
		t.Fatalf("conversation UUIDs drifted across turns: %#v vs %#v", labels1, labels2)
	}
	if labels1["request_id"] != match1[3]+"-0" || labels1["trajectory_source"] != "CORTEX_TRAJECTORY_SOURCE_CLI" || labels1["last_step_index"] != "0" {
		t.Fatalf("unexpected turn 1 CLI labels: %#v", labels1)
	}
	if labels2["request_id"] != match2[3]+"-1" || labels2["last_step_index"] != "2" {
		t.Fatalf("multi-turn labels did not advance: %#v", labels2)
	}
	if labels1["used_claude"] != "false" || labels1["used_claude_conservative"] != "false" || labels1["used_non_gemini_model"] != "false" {
		t.Fatalf("unexpected Gemini model flags: %#v", labels1)
	}
	if labels1["model_enum"] != "MODEL_PLACEHOLDER_M525" {
		t.Fatalf("model_enum = %#v, want MODEL_PLACEHOLDER_M525", labels1["model_enum"])
	}

	// Claude model sets claude/non-gemini flags and omits unknown model_enum.
	claudeBody := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`)
	claudePrepared, err := prepareAntigravityRequest(rt, "/v1/messages", claudeBody, "claude-sonnet-4-6", "aicode-consumers", "conv-claude")
	if err != nil {
		t.Fatal(err)
	}
	claudeLabels := decodeMap(t, claudePrepared.Body)["request"].(map[string]any)["labels"].(map[string]any)
	if claudeLabels["used_claude"] != "true" || claudeLabels["used_claude_conservative"] != "true" || claudeLabels["used_non_gemini_model"] != "true" {
		t.Fatalf("unexpected Claude model flags: %#v", claudeLabels)
	}
	if _, exists := claudeLabels["model_enum"]; exists {
		t.Fatalf("unknown model_enum must be omitted: %#v", claudeLabels)
	}

	// Image generation keeps image_gen requestType and omits CLI agent labels.
	imageBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"draw a cat"}]}]}`)
	imagePrepared, err := prepareAntigravityRequest(rt, "/v1beta/models/gemini-3.1-flash-image:generateContent", imageBody, "gemini-3.1-flash-image", "aicode-consumers", "conv-img")
	if err != nil {
		t.Fatal(err)
	}
	imageEnv := decodeMap(t, imagePrepared.Body)
	if imageEnv["requestType"] != "image_gen" || !strings.HasPrefix(jsonvalue.String(imageEnv["requestId"]), "image_gen/") {
		t.Fatalf("image_gen envelope regressed: %#v", imageEnv)
	}
	if _, hasLabels := imageEnv["request"].(map[string]any)["labels"]; hasLabels {
		t.Fatalf("image_gen must not attach agent labels: %#v", imageEnv["request"])
	}

	for _, invalid := range []string{"", "0", "-12345", "+12345", "not-a-number"} {
		if isAntigravitySessionID(invalid) {
			t.Fatalf("isAntigravitySessionID(%q) = true, want false", invalid)
		}
	}
}

func TestAntigravityOneShotRequestRecognizesAgyBackgroundCalls(t *testing.T) {
	single := func(text string) []any {
		return []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": text}}}}
	}
	title := map[string]any{"parts": []any{map[string]any{"text": "You are a conversation title generator. The message provided is a transcript of a USER's request."}}}
	for _, tc := range []struct {
		name    string
		model   string
		request map[string]any
		want    bool
	}{
		{"title", "gemini-3.1-flash-lite-preview", map[string]any{"contents": single("fix the build"), "systemInstruction": title}, true},
		{"title with snake_case system field and another model", "gemini-3.8-flash-low", map[string]any{"contents": single("fix the build"), "system_instruction": title}, true},
		{"sonar monitor", "gemini-4-hydrogen-sonar", map[string]any{"contents": single("evaluate")}, true},
		{"safety rater monitor", "gemini-3.1-flash-lite-preview", map[string]any{"contents": single("You are a safety and security rater overseeing Jetski, step 3")}, true},
		{"title instruction with tools", "gemini-3.1-flash-lite-preview", map[string]any{"contents": single("fix the build"), "systemInstruction": title, "tools": []any{}}, false},
		{"title instruction on a later turn", "gemini-3.1-flash-lite-preview", map[string]any{"contents": append(single("a"), single("b")...), "systemInstruction": title}, false},
		{"agent turn", "gemini-4-neon", map[string]any{"contents": single("<USER_REQUEST>fix</USER_REQUEST>"), "systemInstruction": map[string]any{"parts": []any{map[string]any{"text": "<identity>\nYou are Antigravity"}}}}, false},
		{"plain single turn", "gemini-3.1-flash-lite-preview", map[string]any{"contents": single("hello")}, false},
	} {
		seed := firstGeminiUserText(tc.request)
		if got := antigravityOneShotRequest(tc.model, seed, tc.request); got != tc.want {
			t.Errorf("%s: one-shot=%v, want %v", tc.name, got, tc.want)
		}
	}
	path := "/v1beta/models/gemini-3.1-flash-lite-preview:streamGenerateContent"
	if got := derivedGeminiConversationID(path, "user-a", map[string]any{"contents": single("fix the build"), "systemInstruction": title}); got != "" {
		t.Fatalf("title request got conversation id %q", got)
	}
}

func TestPrepareAntigravitySendsTheCatalogThinkingLevelLikeAgy(t *testing.T) {
	rt := newAntigravityRuntime()
	catalog := map[string]AntigravityModelInfo{}
	for model, level := range map[string]string{
		"gemini-4-carbon-low": "1", "gemini-4-neon-medium": "2", "gemini-4-hydrogen-high": "3", "gemini-4-neon-xhigh": "100",
		"claude-sonnet-5-5-high": "3", "gemini-3.8-flash-high": "",
	} {
		raw := map[string]json.RawMessage{}
		if level != "" {
			raw["thinkingLevel"] = json.RawMessage(level)
		}
		catalog[model] = AntigravityModelInfo{ID: model, Raw: raw}
	}
	rt.models.ReplaceAccount("acct", AntigravityAccountSnapshot{FetchedAt: time.Now(), Models: catalog})

	thinking := func(model, body string) map[string]any {
		t.Helper()
		prepared, err := prepareAntigravityRequest(rt, "/v1beta/models/"+model+":streamGenerateContent", []byte(body), model, "aicode-consumers", "conv-thinking")
		if err != nil {
			t.Fatal(err)
		}
		config := jsonvalue.Map(jsonvalue.Map(decodeMap(t, prepared.Body)["request"])["generationConfig"])
		return jsonvalue.Map(config["thinkingConfig"])
	}
	turn := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"xhigh","thinkingBudget":2048}}}`
	for model, want := range map[string]any{
		"gemini-4-carbon-low": "LOW", "gemini-4-neon-medium": "MEDIUM", "gemini-4-hydrogen-high": "HIGH", "gemini-4-neon-xhigh": float64(100),
	} {
		got := thinking(model, turn)
		if got["thinkingLevel"] != want || got["includeThoughts"] != true {
			t.Fatalf("%s thinkingConfig = %#v, want level %#v with thoughts", model, got, want)
		}
		if _, ok := got["thinkingBudget"]; ok {
			t.Fatalf("%s kept thinkingBudget next to the level: %#v", model, got)
		}
	}
	if got := thinking("gemini-4-neon-xhigh", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`); got["thinkingLevel"] != float64(100) || got["includeThoughts"] != true {
		t.Fatalf("a request without generationConfig got %#v", got)
	}
	if got := thinking("gemini-4-neon-xhigh", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":false}}}`); got["includeThoughts"] != false {
		t.Fatalf("an explicit includeThoughts=false was overridden: %#v", got)
	}
	if got := thinking("gemini-3.8-flash-high", turn); got["thinkingLevel"] != "xhigh" || got["thinkingBudget"] != float64(2048) {
		t.Fatalf("a model without a catalog level lost the client's config: %#v", got)
	}
	if got := thinking("claude-sonnet-5-5-high", turn); got["thinkingLevel"] != "xhigh" {
		t.Fatalf("a Claude model got the catalog level: %#v", got)
	}
}
