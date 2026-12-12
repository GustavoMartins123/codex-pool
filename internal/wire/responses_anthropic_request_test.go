package wire

import (
	"encoding/json"
	"testing"
)

func TestClaudeToResponsesUsesCodexCompatibleRequestShape(t *testing.T) {
	body := []byte(`{
		"model":"gpt-5.6-luna",
		"max_tokens":8,
		"temperature":0.2,
		"top_p":0.8,
		"system":[
			{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.161.abc; cc_entrypoint=cli;"},
			{"type":"text","text":"Keep answers terse."}
		],
		"tool_choice":{"type":"tool","name":"lookup"},
		"tools":[{"name":"lookup","description":"Lookup","input_schema":{"type":"object"}}],
		"messages":[{"role":"user","content":"hello"}]
	}`)

	out, err := AnthropicRequestToResponses(body)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["temperature"]; ok {
		t.Fatalf("reasoning model received temperature: %#v", got)
	}
	if _, ok := got["top_p"]; ok {
		t.Fatalf("reasoning model received top_p: %#v", got)
	}
	if _, ok := got["max_output_tokens"]; ok {
		t.Fatalf("Codex backend does not accept max_output_tokens: %#v", got)
	}
	if got["parallel_tool_calls"] != true || got["store"] != false {
		t.Fatalf("missing Responses defaults: %#v", got)
	}
	choice := got["tool_choice"].(map[string]any)
	if choice["type"] != "function" || choice["name"] != "lookup" {
		t.Fatalf("tool_choice = %#v", choice)
	}
	input := got["input"].([]any)
	developer := input[0].(map[string]any)
	if developer["role"] != "developer" {
		t.Fatalf("first input item = %#v", developer)
	}
	content := developer["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["text"] != "Keep answers terse." {
		t.Fatalf("developer content = %#v", content)
	}
}

func TestClaudeToResponsesMapsServerWebSearchTool(t *testing.T) {
	body := []byte(`{
		"model":"gpt-5.6-luna",
		"tools":[{"type":"web_search_20250305","name":"web_search"}],
		"messages":[{"role":"user","content":"search"}]
	}`)
	out, err := AnthropicRequestToResponses(body)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	tools := got["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["type"] != "web_search" {
		t.Fatalf("tools = %#v", tools)
	}
}

func TestClaudeToResponsesDropsSamplingParamsOnAllCodexModels(t *testing.T) {
	for _, model := range []string{"gpt-6.3-astra", "gpt-6.1-sol", "o3", "gpt-4.1"} {
		t.Run(model, func(t *testing.T) {
			body := []byte(`{
				"model":"` + model + `",
				"max_tokens":64,
				"temperature":0.4,
				"top_p":0.9,
				"messages":[{"role":"user","content":"hi"}]
			}`)
			out, err := AnthropicRequestToResponses(body)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{"temperature", "top_p", "max_tokens", "max_output_tokens"} {
				if _, ok := got[forbidden]; ok {
					t.Fatalf("model %s forwarded %s: %#v", model, forbidden, got)
				}
			}
			include, _ := got["include"].([]any)
			if len(include) != 1 || include[0] != "reasoning.encrypted_content" {
				t.Fatalf("include = %#v", got["include"])
			}
		})
	}
}

func TestClaudeToResponsesExtendedEffortsAndDisableParallelTools(t *testing.T) {
	for _, tc := range []struct {
		name        string
		body        string
		wantEffort  string
		wantSummary string
		wantPar     bool
		wantChoice  any
	}{
		{
			name:       "xhigh effort and disable_parallel_tool_use",
			body:       `{"model":"gpt-6.3-astra","reasoning_effort":"xhigh","tool_choice":{"type":"auto","disable_parallel_tool_use":true},"messages":[{"role":"user","content":"hi"}]}`,
			wantEffort: "xhigh",
			wantPar:    false,
			wantChoice: "auto",
		},
		{
			name:       "max effort via output_config",
			body:       `{"model":"gpt-6.3-astra","output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`,
			wantEffort: "max",
			wantPar:    true,
		},
		{
			name:        "reasoning summary preserved with none effort",
			body:        `{"model":"gpt-5.4","reasoning":{"effort":"none","summary":"auto"},"messages":[{"role":"user","content":"hi"}]}`,
			wantEffort:  "none",
			wantSummary: "auto",
			wantPar:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := AnthropicRequestToResponses([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			reasoning, _ := got["reasoning"].(map[string]any)
			if reasoning["effort"] != tc.wantEffort {
				t.Fatalf("reasoning.effort = %#v, want %q", reasoning["effort"], tc.wantEffort)
			}
			if tc.wantSummary != "" && reasoning["summary"] != tc.wantSummary {
				t.Fatalf("reasoning.summary = %#v, want %q", reasoning["summary"], tc.wantSummary)
			}
			if got["parallel_tool_calls"] != tc.wantPar {
				t.Fatalf("parallel_tool_calls = %#v, want %v", got["parallel_tool_calls"], tc.wantPar)
			}
			if tc.wantChoice != nil && got["tool_choice"] != tc.wantChoice {
				t.Fatalf("tool_choice = %#v, want %#v", got["tool_choice"], tc.wantChoice)
			}
		})
	}
}
