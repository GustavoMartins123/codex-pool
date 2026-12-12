package codexrequest

import (
	"encoding/json"
	"testing"
)

func TestIsCodexResponsesPathIncludesBackendAPI(t *testing.T) {
	for _, path := range []string{
		"/responses",
		"/v1/responses",
		"/responses/compact",
		"/v1/responses/compact",
		"/backend-api/codex/responses",
		"/backend-api/codex/responses/compact",
		"/api/codex/responses",
		"/api/codex/responses/foo",
	} {
		if !IsResponsesPath(path) {
			t.Fatalf("IsResponsesPath(%q) = false, want true", path)
		}
	}
	for _, path := range []string{"/v1/messages", "/v1/chat/completions", "/backend-api/codex/models"} {
		if IsResponsesPath(path) {
			t.Fatalf("IsResponsesPath(%q) = true, want false", path)
		}
	}
}

func TestEnsureCodexResponsesInstructionsStripsUnsupportedParams(t *testing.T) {
	t.Parallel()

	body := []byte(`{"model":"gpt-5.4-mini","input":"hi","temperature":0,"max_output_tokens":10,"parallel_tool_calls":true,"prompt_cache_key":"pc_client","prompt_cache_scope":"user|origin"}`)
	out := EnsureInstructions(body)
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	for _, key := range []string{"temperature", "max_output_tokens", "prompt_cache_scope"} {
		if _, ok := got[key]; ok {
			t.Fatalf("%s should not be forwarded to Codex: %#v", key, got)
		}
	}
	if got["instructions"] != "" {
		t.Fatalf("instructions should not be synthesized: %#v", got)
	}
	if stream, _ := got["stream"].(bool); !stream {
		t.Fatalf("stream = %#v, want true", got["stream"])
	}
	if key, _ := got["prompt_cache_key"].(string); key != "pc_client" {
		t.Fatalf("prompt_cache_key = %q, want client value", key)
	}
}

func TestCodexPassthroughNeedsBodyRewrite(t *testing.T) {
	t.Parallel()

	if !NeedsBodyRewrite("/v1/messages") {
		t.Fatal("expected /v1/messages to require rewrite")
	}
	if !NeedsBodyRewrite("/v1/chat/completions") {
		t.Fatal("expected /v1/chat/completions to require rewrite")
	}
	if !NeedsBodyRewrite("/v1/completions") {
		t.Fatal("expected /v1/completions to require rewrite")
	}
	if NeedsBodyRewrite("/v1/models") {
		t.Fatal("did not expect /v1/models to require body rewrite")
	}
}

func TestCodexPassthroughRewrite(t *testing.T) {
	t.Parallel()

	claudeBody := []byte(`{"model":"gpt-5.4","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	path, rewritten, err := Rewrite("/v1/messages", claudeBody)
	if err != nil {
		t.Fatalf("rewrite /v1/messages: %v", err)
	}
	if path != "/v1/responses" {
		t.Fatalf("rewritten path = %q", path)
	}
	var obj map[string]any
	if err := json.Unmarshal(rewritten, &obj); err != nil {
		t.Fatalf("unmarshal rewritten claude body: %v", err)
	}
	if stream, _ := obj["stream"].(bool); !stream {
		t.Fatalf("expected rewritten claude request to force stream=true, got %#v", obj["stream"])
	}

	chatBody := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}]}`)
	path, rewritten, err = Rewrite("/v1/chat/completions", chatBody)
	if err != nil {
		t.Fatalf("rewrite /v1/chat/completions: %v", err)
	}
	if path != "/v1/responses" {
		t.Fatalf("rewritten chat path = %q", path)
	}
	if err := json.Unmarshal(rewritten, &obj); err != nil {
		t.Fatalf("unmarshal rewritten chat body: %v", err)
	}
	if stream, _ := obj["stream"].(bool); !stream {
		t.Fatalf("expected rewritten chat request to force stream=true, got %#v", obj["stream"])
	}

	completionBody := []byte(`{"model":"gpt-5.4-mini","prompt":"hi"}`)
	path, rewritten, err = Rewrite("/v1/completions", completionBody)
	if err != nil {
		t.Fatalf("rewrite /v1/completions: %v", err)
	}
	if path != "/v1/responses" {
		t.Fatalf("rewritten completions path = %q", path)
	}
	if err := json.Unmarshal(rewritten, &obj); err != nil {
		t.Fatalf("unmarshal rewritten completions body: %v", err)
	}
	if stream, _ := obj["stream"].(bool); !stream {
		t.Fatalf("expected rewritten completions request to force stream=true, got %#v", obj["stream"])
	}
}

func TestPrepareResponsesObjectOmitsInstructionsWhenDeveloperMessagePresent(t *testing.T) {
	t.Parallel()

	t.Run("official Codex 0.177.1 shape without top-level instructions", func(t *testing.T) {
		body := []byte(`{
			"model":"gpt-5.4",
			"stream":true,
			"store":false,
			"input":[
				{"type":"message","role":"developer","content":[{"type":"input_text","text":"You are Codex."}]},
				{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}
			],
			"tools":[],
			"tool_choice":"auto",
			"parallel_tool_calls":true,
			"reasoning":{"effort":"high","summary":"auto"},
			"include":["reasoning.encrypted_content"],
			"prompt_cache_key":"pc_codex",
			"client_metadata":{"session_id":"sess_1"}
		}`)
		out := EnsureInstructions(body)
		var got map[string]any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("unmarshal output: %v", err)
		}
		if _, exists := got["instructions"]; exists {
			t.Fatalf("instructions should be omitted when developer message exists: %#v", got)
		}
		include, _ := got["include"].([]any)
		if len(include) != 1 || include[0] != "reasoning.encrypted_content" {
			t.Fatalf("include = %#v, want single reasoning.encrypted_content", got["include"])
		}
		if got["prompt_cache_key"] != "pc_codex" || got["tool_choice"] != "auto" || got["parallel_tool_calls"] != true {
			t.Fatalf("codex fields altered: %#v", got)
		}
		if cm, _ := got["client_metadata"].(map[string]any); cm["session_id"] != "sess_1" {
			t.Fatalf("client_metadata = %#v", got["client_metadata"])
		}
	})

	t.Run("null instructions dropped when developer message exists", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","instructions":null,"input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"sys"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
		var got map[string]any
		if err := json.Unmarshal(EnsureInstructions(body), &got); err != nil {
			t.Fatal(err)
		}
		if _, exists := got["instructions"]; exists {
			t.Fatalf("null instructions should be deleted when developer message exists: %#v", got)
		}
	})

	t.Run("null instructions normalized to empty string without developer message", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","instructions":null,"input":"hi"}`)
		var got map[string]any
		if err := json.Unmarshal(EnsureInstructions(body), &got); err != nil {
			t.Fatal(err)
		}
		if got["instructions"] != "" {
			t.Fatalf("instructions = %#v, want empty string", got["instructions"])
		}
	})

	t.Run("explicit instructions preserved even when developer message exists", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","instructions":"Keep exact rules.","input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"extra"}]}]}`)
		var got map[string]any
		if err := json.Unmarshal(EnsureInstructions(body), &got); err != nil {
			t.Fatal(err)
		}
		if got["instructions"] != "Keep exact rules." {
			t.Fatalf("instructions = %#v, want preserved string", got["instructions"])
		}
	})

	t.Run("non-message item with developer role does not suppress instructions", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","input":[{"type":"additional_tools","role":"developer","tools":[]},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
		var got map[string]any
		if err := json.Unmarshal(EnsureInstructions(body), &got); err != nil {
			t.Fatal(err)
		}
		if got["instructions"] != "" {
			t.Fatalf("instructions = %#v, want empty string", got["instructions"])
		}
	})
}

func TestPrepareResponsesObjectStripsUnsupportedParamsAndAddsReasoningInclude(t *testing.T) {
	t.Parallel()

	body := []byte(`{
		"model":"gpt-5.4",
		"input":"hi",
		"store":true,
		"stream":false,
		"temperature":0.4,
		"top_p":0.9,
		"top_k":40,
		"presence_penalty":0.1,
		"frequency_penalty":0.2,
		"max_tokens":128,
		"max_completion_tokens":128,
		"max_output_tokens":128,
		"max_tool_calls":4,
		"seed":42,
		"n":2,
		"stop":["END"],
		"logit_bias":{"1":-10},
		"logprobs":true,
		"top_logprobs":5,
		"user":"end-user",
		"metadata":{"trace":"abc"},
		"safety_identifier":"safe-1",
		"prompt_cache_scope":"user|origin",
		"prompt_cache_retention":"24h",
		"truncation":"auto",
		"background":true,
		"stream_options":{"include_usage":true},
		"response_format":{"type":"json_object"},
		"prediction":{"type":"content","content":"hi"},
		"modalities":["text"],
		"audio":{"voice":"alloy"},
		"web_search_options":{},
		"reasoning_effort":"high",
		"thinking":{"type":"enabled"},
		"verbosity":"low",
		"reasoning":{"effort":"high"},
		"service_tier":"priority",
		"prompt_cache_key":"pc_1",
		"client_metadata":{"session_id":"s1"},
		"parallel_tool_calls":false,
		"tool_choice":"auto",
		"text":{"verbosity":"medium"}
	}`)

	var got map[string]any
	if err := json.Unmarshal(EnsureInstructions(body), &got); err != nil {
		t.Fatal(err)
	}

	for _, stripped := range []string{
		"temperature", "top_p", "top_k", "presence_penalty", "frequency_penalty",
		"max_tokens", "max_completion_tokens", "max_output_tokens", "max_tool_calls",
		"seed", "n", "stop", "logit_bias", "logprobs", "top_logprobs",
		"user", "metadata", "safety_identifier", "prompt_cache_scope", "prompt_cache_retention",
		"truncation", "background", "stream_options", "response_format",
		"prediction", "modalities", "audio", "web_search_options",
		"reasoning_effort", "thinking", "verbosity",
	} {
		if _, exists := got[stripped]; exists {
			t.Fatalf("%s should be stripped before Codex backend: %#v", stripped, got)
		}
	}

	for _, kept := range []string{
		"model", "instructions", "input", "store", "stream",
		"reasoning", "include", "service_tier", "prompt_cache_key",
		"client_metadata", "parallel_tool_calls", "tool_choice", "text",
	} {
		if _, exists := got[kept]; !exists {
			t.Fatalf("Codex field %s was unexpectedly dropped: %#v", kept, got)
		}
	}

	include, _ := got["include"].([]any)
	if len(include) != 1 || include[0] != "reasoning.encrypted_content" {
		t.Fatalf("include = %#v, want [reasoning.encrypted_content]", got["include"])
	}
}

func TestPrepareResponsesObjectIncludeHandlesExistingAndCompactionReasoning(t *testing.T) {
	t.Parallel()

	t.Run("appends encrypted reasoning to existing include", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","input":"hi","reasoning":{"effort":"medium"},"include":["web_search_call.action.sources"]}`)
		var got map[string]any
		if err := json.Unmarshal(EnsureInstructions(body), &got); err != nil {
			t.Fatal(err)
		}
		include, _ := got["include"].([]any)
		if len(include) != 2 || include[0] != "web_search_call.action.sources" || include[1] != "reasoning.encrypted_content" {
			t.Fatalf("include = %#v", got["include"])
		}
	})

	t.Run("compaction-only reasoning does not inject include", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.5","input":"hi","reasoning":{"context":"all_turns"}}`)
		var got map[string]any
		if err := json.Unmarshal(EnsureInstructions(body), &got); err != nil {
			t.Fatal(err)
		}
		if _, exists := got["include"]; exists {
			t.Fatalf("compaction reasoning should not inject include: %#v", got["include"])
		}
	})

	t.Run("null include removed without reasoning", func(t *testing.T) {
		body := []byte(`{"model":"gpt-5.4","input":"hi","include":null}`)
		var got map[string]any
		if err := json.Unmarshal(EnsureInstructions(body), &got); err != nil {
			t.Fatal(err)
		}
		if _, exists := got["include"]; exists {
			t.Fatalf("null include should be removed: %#v", got)
		}
	})
}

func TestCodexRewriteSanitizesAndNormalizesTranslatedRequests(t *testing.T) {
	t.Parallel()

	t.Run("completions strips unsupported user parameter", func(t *testing.T) {
		_, rewritten, err := Rewrite("/v1/completions", []byte(`{"model":"gpt-5.4-mini","prompt":"hi","user":"end-user-1","max_tokens":10,"temperature":0.5}`))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(rewritten, &got); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"user", "max_tokens", "temperature"} {
			if _, exists := got[key]; exists {
				t.Fatalf("%s should not survive completions rewrite: %#v", key, got)
			}
		}
	})

	t.Run("messages strips sampling params on non-gpt-5 models and normalizes tool schema", func(t *testing.T) {
		_, rewritten, err := Rewrite("/v1/messages", []byte(`{
			"model":"gpt-6.3-astra",
			"max_tokens":64,
			"temperature":0.2,
			"top_p":0.9,
			"tools":[{"name":"lookup","input_schema":{"type":"object","required":null}}],
			"messages":[{"role":"user","content":"hi"}]
		}`))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(rewritten, &got); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"temperature", "top_p", "max_tokens", "max_output_tokens"} {
			if _, exists := got[key]; exists {
				t.Fatalf("%s should not survive messages rewrite: %#v", key, got)
			}
		}
		tools := got["tools"].([]any)
		params := tools[0].(map[string]any)["parameters"].(map[string]any)
		if params["additionalProperties"] != false || params["properties"] == nil {
			t.Fatalf("tool schema not normalized: %#v", params)
		}
		if req, ok := params["required"].([]any); !ok || len(req) != 0 {
			t.Fatalf("required = %#v, want empty array", params["required"])
		}
	})
}
