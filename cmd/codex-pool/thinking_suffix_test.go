package main

import (
	"encoding/json"
	"testing"
)

func TestThinkingSuffixZAIEffortForGLM53(t *testing.T) {
	for _, tc := range []struct {
		model  string
		budget int
		effort string
	}{
		{"glm-5.3", 1024, "low"},
		{"glm-5.3", 8192, "high"},
		{"GLM-5.3", 32768, "high"},
		{"glm-5.3", 65536, "max"},
		{"glm-5.3-flash", 1024, "low"},
		{"glm-5.3-flashx", 40000, "max"},
		{"glm-5.2", 32768, "high"},
	} {
		body := injectThinkingBudget([]byte(`{"model":"`+tc.model+`","max_tokens":10,"output_config":{"format":"json"}}`), AccountTypeZAI, tc.budget)
		var got struct {
			Thinking     map[string]any `json:"thinking"`
			OutputConfig map[string]any `json:"output_config"`
			MaxTokens    int            `json:"max_tokens"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("%s: %v", tc.model, err)
		}
		if got.Thinking["type"] != "enabled" || len(got.Thinking) != 1 {
			t.Errorf("%s(%d): thinking = %v", tc.model, tc.budget, got.Thinking)
		}
		if got.OutputConfig["effort"] != tc.effort || got.OutputConfig["format"] != "json" {
			t.Errorf("%s(%d): output_config = %v, want effort %s", tc.model, tc.budget, got.OutputConfig, tc.effort)
		}
		if got.MaxTokens != 10 {
			t.Errorf("%s: other fields changed: %s", tc.model, body)
		}
	}
}

func TestThinkingSuffixZAIKeepsBudgetForOtherModels(t *testing.T) {
	body := injectThinkingBudget([]byte(`{"model":"glm-5.4"}`), AccountTypeZAI, 8192)
	var got struct {
		Thinking     map[string]any `json:"thinking"`
		OutputConfig map[string]any `json:"output_config"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Thinking["type"] != "enabled" || got.Thinking["budget_tokens"] != float64(8192) || got.OutputConfig != nil {
		t.Fatalf("glm-5.4 body = %s", body)
	}
	if string(injectThinkingBudget([]byte(`not json`), AccountTypeZAI, 8192)) != "not json" {
		t.Fatal("invalid body was rewritten")
	}
}

func TestThinkingSuffixParsesMaxEffortForGLM53(t *testing.T) {
	base, budget, ok := parseThinkingSuffix("glm-5.3(max)")
	if !ok || base != "glm-5.3" || budget != 65536 {
		t.Fatalf("parseThinkingSuffix(glm-5.3(max)) = (%q, %d, %v)", base, budget, ok)
	}
	body := injectThinkingBudget([]byte(`{"model":"glm-5.3"}`), AccountTypeZAI, budget)
	var got struct {
		OutputConfig map[string]any `json:"output_config"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.OutputConfig["effort"] != "max" {
		t.Fatalf("output_config = %v, want effort max", got.OutputConfig)
	}
}
