package admission

import (
	"errors"
	"testing"
)

func TestDecideRejectsShadowPrincipalBeforeAdmission(t *testing.T) {
	decision, err := Decide(Request{
		Method:          "POST",
		UserID:          "live-user",
		ShadowPrincipal: "other-user",
		InternalShadow:  true,
	})
	if !errors.Is(err, ErrShadowPrincipalMismatch) {
		t.Fatalf("error = %v, want shadow mismatch", err)
	}
	if decision != (Decision{}) {
		t.Fatalf("decision = %+v after rejection", decision)
	}
}

func TestDecideKeepsQueueAndPolicyOrdering(t *testing.T) {
	for _, tc := range []struct {
		name           string
		method         string
		websocket      bool
		internalShadow bool
		wantQueue      bool
		wantReadOnly   bool
	}{
		{name: "request", method: "POST", wantQueue: true},
		{name: "get", method: "GET"},
		{name: "websocket", method: "GET", websocket: true},
		{name: "shadow request", method: "POST", internalShadow: true, wantQueue: true, wantReadOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision, err := Decide(Request{
				Method:           tc.method,
				WebSocketUpgrade: tc.websocket,
				UserID:           "user",
				ShadowPrincipal:  "user",
				InternalShadow:   tc.internalShadow,
			})
			if err != nil {
				t.Fatal(err)
			}
			if decision.Queue != tc.wantQueue || decision.ReadOnlyPolicy != tc.wantReadOnly {
				t.Fatalf("decision = %+v, want queue=%v read_only=%v", decision, tc.wantQueue, tc.wantReadOnly)
			}
		})
	}
}

func TestDecideClassifiesEarlyResponses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		method  string
		path    string
		context bool
		want    EarlyResponse
	}{
		{name: "context", method: "POST", path: "/alpha/history", context: true, want: EarlyResponseContext},
		{name: "pool models", method: "GET", path: "/api/pool/models", want: EarlyResponsePoolModels},
		{name: "openai models", method: "GET", path: "/v1/models", want: EarlyResponseOpenAIModels},
		{name: "gemini models", method: "GET", path: "/v1beta/models", want: EarlyResponseGeminiModels},
		{name: "post models", method: "POST", path: "/v1/models", want: EarlyResponseNone},
		{name: "ordinary request", method: "POST", path: "/v1/responses", want: EarlyResponseNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision, err := Decide(Request{
				Method:      tc.method,
				Path:        tc.path,
				ContextPath: tc.context,
				UserID:      "user",
			})
			if err != nil {
				t.Fatal(err)
			}
			if decision.EarlyResponse != tc.want {
				t.Fatalf("early response = %d, want %d", decision.EarlyResponse, tc.want)
			}
		})
	}
}
