package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInspectProxyRequest(t *testing.T) {
	geminiBody := `{"contents":[{"role":"user","parts":[{"text":"first question"}]},{"role":"model","parts":[{"text":"answer"}]}]}`
	geminiID := derivedGeminiConversationID("/v1beta/models/gemini-3.8-flash-high:generateContent", "user-1", map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "first question"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "answer"}}},
		},
	})
	if geminiID == "" {
		t.Fatal("fixture: the Gemini body derives no conversation ID")
	}
	for _, tc := range []struct {
		name           string
		path           string
		headers        map[string]string
		body, sample   string
		countTokens    bool
		shadow         bool
		wantModel      string
		wantRoute      string
		wantStream     bool
		wantImage      bool
		wantID         string
		wantJSONFailed bool
	}{
		{
			name:       "Responses body",
			path:       "/v1/responses",
			body:       `{"model":" gpt-5.4 ","stream":true,"prompt_cache_key":"conv-1","tools":[{"type":"image_generation"}]}`,
			wantModel:  "gpt-5.4",
			wantRoute:  "gpt-5.4",
			wantStream: true,
			wantImage:  true,
			wantID:     "conv-1",
		},
		{
			name:      "the sample stands in for an unbuffered body",
			path:      "/v1/responses",
			sample:    `{"model":"gpt-5.4","conversation_id":"from-sample"}`,
			wantModel: "gpt-5.4",
			wantRoute: "gpt-5.4",
			wantID:    "from-sample",
		},
		{
			name:      "Claude Code session header",
			path:      "/v1/messages",
			headers:   map[string]string{"X-Claude-Code-Session-Id": "claude-session"},
			body:      `{"model":"claude-sonnet-4-5"}`,
			wantModel: "claude-sonnet-4-5",
			wantRoute: "claude-sonnet-4-5",
			wantID:    "claude-session",
		},
		{
			name:      "Gemini path model and derived conversation",
			path:      "/v1beta/models/gemini-3.8-flash-high:generateContent",
			body:      geminiBody,
			wantRoute: "gemini-3.8-flash-high",
			wantID:    geminiID,
		},
		{
			name:        "Code Assist count tokens has no conversation",
			path:        "/v1internal:countTokens",
			headers:     map[string]string{"Session_id": "ignored"},
			body:        `{"request":{"model":"models/gemini-3.8-flash-high","contents":[]}}`,
			countTokens: true,
			wantRoute:   "gemini-3.8-flash-high",
		},
		{
			name:        "Gemini count tokens routes on the path model",
			path:        "/v1beta/models/gemini-3.8-flash-high:countTokens",
			body:        `{"model":"other-model"}`,
			countTokens: true,
			wantModel:   "other-model",
			wantRoute:   "gemini-3.8-flash-high",
		},
		{
			name:      "traffic shadow namespace",
			path:      "/v1/responses",
			body:      `{"model":"gpt-5.4","prompt_cache_key":"conv-1"}`,
			shadow:    true,
			wantModel: "gpt-5.4",
			wantRoute: "gpt-5.4",
			wantID:    "shadow:canary\x00conv-1",
		},
		{
			name:           "a body that is not JSON",
			path:           "/v1/responses",
			headers:        map[string]string{"Conversation_id": "from-header"},
			body:           `not json`,
			wantID:         "from-header",
			wantJSONFailed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			for key, value := range tc.headers {
				r.Header.Set(key, value)
			}
			got := inspectProxyRequest(r, []byte(tc.body), []byte(tc.sample), "user-1", tc.countTokens, trafficShadowIdentity{experiment: "canary"}, tc.shadow)
			if got.model != tc.wantModel || got.requestedModel != tc.wantRoute {
				t.Errorf("model = %q, requested model = %q, want %q and %q", got.model, got.requestedModel, tc.wantModel, tc.wantRoute)
			}
			if got.stream != tc.wantStream || got.intent.Stream != tc.wantStream || got.intent.Image != tc.wantImage {
				t.Errorf("stream = %t, intent = %+v, want stream %t and image %t", got.stream, got.intent, tc.wantStream, tc.wantImage)
			}
			if got.conversationID != tc.wantID {
				t.Errorf("conversation = %q, want %q", got.conversationID, tc.wantID)
			}
			if (got.jsonErr != nil) != tc.wantJSONFailed || (got.object == nil) != tc.wantJSONFailed {
				t.Errorf("json error = %v, object nil = %t, want failure %t", got.jsonErr, got.object == nil, tc.wantJSONFailed)
			}
		})
	}
}
