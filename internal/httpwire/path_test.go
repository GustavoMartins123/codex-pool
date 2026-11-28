package httpwire

import "testing"

func TestNormalizePath(t *testing.T) {
	for in, want := range map[string]string{
		"":                "/",
		"  ":              "/",
		"/":               "/",
		"///":             "/",
		" // ":            "/",
		"/v1/responses/":  "/v1/responses",
		" /v1/messages ":  "/v1/messages",
		"/live//":         "/live",
		"/v1/realtime/x/": "/v1/realtime/x",
	} {
		if got := NormalizePath(in); got != want {
			t.Fatalf("NormalizePath(%q) = %q, want %q", in, got, want)
		}
	}
}
