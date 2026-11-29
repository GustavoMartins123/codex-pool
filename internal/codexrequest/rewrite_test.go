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
