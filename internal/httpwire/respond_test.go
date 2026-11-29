package httpwire

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRespondJSON(t *testing.T) {
	rr := httptest.NewRecorder()
	RespondJSON(rr, map[string]any{"ok": true})
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status=%d content-type=%q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if got := rr.Body.String(); got != "{\"ok\":true}\n" {
		t.Fatalf("body = %q", got)
	}
}

func TestRespondJSONError(t *testing.T) {
	rr := httptest.NewRecorder()
	RespondJSONError(rr, http.StatusForbidden, "no access")
	if rr.Code != http.StatusForbidden || rr.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status=%d content-type=%q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if got := rr.Body.String(); got != "{\"error\":\"no access\"}\n" {
		t.Fatalf("body = %q", got)
	}
}
