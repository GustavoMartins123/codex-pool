package main

import (
	"testing"

	"codex-pool-proxy/internal/wire"
)

func TestTranslationFor(t *testing.T) {
	const (
		openAI    = wire.FormatOpenAI
		claude    = wire.FormatClaude
		unknown   = wire.FormatUnknown
		responses = WireResponses
		openAIAPI = WireOpenAI
		anthropic = WireAnthropic
	)
	for _, tc := range []struct {
		path           string
		source, target wire.RequestFormat
		providerWire   WireFormat
		want           wire.TranslateDirection
	}{
		// A Messages client against the Codex Responses upstream or a Chat
		// Completions provider.
		{"/v1/messages", claude, openAI, responses, wire.TranslateClaudeToResponses},
		{"/v1/messages", claude, openAI, openAIAPI, wire.TranslateClaudeToOAI},
		// A Chat Completions client against an Anthropic provider.
		{"/v1/chat/completions", openAI, claude, anthropic, wire.TranslateOAIToClaude},
		// Image requests go to the Responses image tool.
		{"/v1/images/generations", unknown, openAI, responses, wire.TranslateImagesToResponses},
		{"/v1/images/edits", unknown, openAI, responses, wire.TranslateImagesToResponses},
		{"/v1/images/generations", unknown, openAI, openAIAPI, wire.TranslateNone},
		// Chat Completions and legacy Completions against the Responses upstream.
		{"/v1/chat/completions", openAI, openAI, responses, wire.TranslateChatToResponses},
		{"/v1/completions", openAI, openAI, responses, wire.TranslateCompletionsToResponses},
		{"/v1/chat/completions", openAI, openAI, openAIAPI, wire.TranslateNone},
		// Responses clients against an Anthropic-format provider.
		{"/v1/responses", unknown, claude, anthropic, wire.TranslateResponsesToClaude},
		{"/responses", unknown, claude, anthropic, wire.TranslateResponsesToClaude},
		// Matching protocols are not translated.
		{"/v1/responses", unknown, openAI, responses, wire.TranslateNone},
		{"/v1/messages", claude, claude, anthropic, wire.TranslateNone},
	} {
		if got := translationFor(tc.path, tc.source, tc.target, tc.providerWire); got != tc.want {
			t.Errorf("translationFor(%q, %v, %v, %q) = %v, want %v", tc.path, tc.source, tc.target, tc.providerWire, got, tc.want)
		}
	}
}

func TestTranslateRequestBodyPaths(t *testing.T) {
	for _, tc := range []struct {
		dir      wire.TranslateDirection
		path     string
		body     string
		wantPath string
	}{
		{wire.TranslateNone, "/v1/responses", `{"model":"gpt-5.4"}`, "/v1/responses"},
		{wire.TranslateChatToResponses, "/v1/chat/completions", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}]}`, "/v1/responses"},
		{wire.TranslateCompletionsToResponses, "/v1/completions", `{"model":"gpt-5.4","prompt":"hi"}`, "/v1/responses"},
		{wire.TranslateClaudeToResponses, "/v1/messages", `{"model":"gpt-5.4","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, "/v1/responses"},
		{wire.TranslateClaudeToOAI, "/v1/messages", `{"model":"gpt-5.4","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, "/v1/chat/completions"},
		{wire.TranslateOAIToClaude, "/v1/chat/completions", `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`, "/v1/messages"},
		{wire.TranslateResponsesToClaude, "/v1/responses", `{"model":"claude-sonnet-4-5","input":"hi"}`, "/v1/messages"},
		{wire.TranslateImagesToResponses, "/v1/images/generations", `{"model":"gpt-image-2","prompt":"a cat","response_format":"b64_json"}`, "/v1/responses"},
	} {
		body, path, _, err := translateRequestBody(tc.dir, tc.path, "application/json", []byte(tc.body))
		if err != nil {
			t.Errorf("%v: %v", tc.dir, err)
			continue
		}
		if path != tc.wantPath || len(body) == 0 {
			t.Errorf("%v: path = %q, body = %s, want path %q", tc.dir, path, body, tc.wantPath)
		}
	}
	if _, _, _, err := translateRequestBody(wire.TranslateChatToResponses, "/v1/chat/completions", "application/json", []byte("not json")); err == nil {
		t.Error("a malformed Chat Completions body translated without an error")
	}
}
