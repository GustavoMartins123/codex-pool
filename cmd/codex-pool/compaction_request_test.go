package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codex-pool-proxy/internal/requestjson"
)

func TestCompactInvalidRequest(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "compact-invalid-secret")
	token := generateClaudePoolToken("compact-invalid-secret", "compact-user")
	for _, body := range []string{`null`, `[]`, `{`, `{}`, `{"input":null}`, `{"input":42}`} {
		t.Run(body, func(t *testing.T) {
			h := preflightHandler(roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("invalid compact request reached upstream")
				return nil, nil
			}))
			req := httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			rr := httptest.NewRecorder()
			testPoolProxyRequest(t, h, rr, req, "invalid-compact")
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestCompactSessionAffinity(t *testing.T) {
	const session = "123e4567-e89b-12d3-a456-426614174000"
	body := []byte(`{"client_metadata":{"session_id":"` + session + `"},"reasoning":{"context":"all_turns"}}`)
	if got := requestjson.ConversationID(body); got != session {
		t.Fatalf("conversation ID = %q, want client_metadata.session_id", got)
	}
}
