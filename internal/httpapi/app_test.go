package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"codex-pool-proxy/internal/requestlog"
)

func TestRoutingKeepsOriginalURLAndDecodedSegments(t *testing.T) {
	cases := []struct {
		target string
		id     string
		local  bool
	}{
		{target: "/api/plain/details?view=all", id: "plain", local: true},
		{target: "/api%2fid/details?view=all", id: "id", local: true},
		{target: "/api/./details", id: ".", local: true},
		{target: "/api/%2e%2e/details", id: "..", local: true},
		{target: "/api//details", local: true},
		{target: "/api/a%2fb/details"},
	}
	for _, tc := range cases {
		t.Run(tc.target, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, tc.target, nil)
			originalURL := request.URL
			assertRoute := func(w http.ResponseWriter, r *http.Request, local bool) {
				t.Helper()
				if tc.local != local {
					t.Errorf("matched local route = %t, want %t", local, tc.local)
				}
				if r.URL != originalURL || r.RequestURI != tc.target {
					t.Errorf("request URL or target changed: %s, %q", r.URL, r.RequestURI)
				}
				if id := PathSegment(r, "id"); id != tc.id {
					t.Errorf("id = %q, want %q", id, tc.id)
				}
				w.WriteHeader(http.StatusNoContent)
			}
			app := New(
				func(http.ResponseWriter, *http.Request) {},
				func(_ http.ResponseWriter, r *http.Request) *http.Request { return r },
				func() string { return "test-request" },
				func(w http.ResponseWriter, r *http.Request) { assertRoute(w, r, false) },
			)
			app.HandleFunc("/api/{id}/details", func(w http.ResponseWriter, r *http.Request) {
				assertRoute(w, r, true)
			})
			recorder := httptest.NewRecorder()
			app.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusNoContent {
				t.Errorf("status = %d, want 204", recorder.Code)
			}
		})
	}
}

func TestServeHTTPPutsTheRequestIDInTheContext(t *testing.T) {
	var seen []string
	record := func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, requestlog.RequestID(r.Context()))
		w.WriteHeader(http.StatusNoContent)
	}
	app := New(func(http.ResponseWriter, *http.Request) {}, func(_ http.ResponseWriter, r *http.Request) *http.Request { return r },
		func() string { return "generated-id" }, record)
	app.HandleFunc("/local", record)

	for _, tc := range []struct{ path, header, want string }{
		{"/local", "", "generated-id"},
		{"/local", "client-id", "client-id"},
		{"/gateway/path", "", "generated-id"},
	} {
		request := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.header != "" {
			request.Header.Set("X-Request-ID", tc.header)
		}
		response := httptest.NewRecorder()
		app.ServeHTTP(response, request)
		if got := response.Header().Get(RequestIDHeader); got != tc.want {
			t.Fatalf("%s header request ID = %q, want %q", tc.path, got, tc.want)
		}
		if got := seen[len(seen)-1]; got != tc.want {
			t.Fatalf("%s context request ID = %q, want %q", tc.path, got, tc.want)
		}
	}
}
