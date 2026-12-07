package antigravityversion

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAntigravityVersionRefreshUsesCLIManifestAndCache(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("Cache-Control = %q", got)
		}
		_, _ = w.Write([]byte(`{"version":"1.5.26","url":"https://example.test/cli.tar.gz","sha512":"abc"}`))
	}))
	defer server.Close()

	state := NewState(FallbackClientVersion, 6*time.Hour)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if got := state.Current(now); got != FallbackClientVersion {
		t.Fatalf("initial version = %q", got)
	}
	if err := state.Refresh(context.Background(), server.Client(), server.URL, now); err != nil {
		t.Fatal(err)
	}
	if got := state.Current(now.Add(5 * time.Hour)); got != "1.5.26" {
		t.Fatalf("cached version = %q", got)
	}
	if got := state.Current(now.Add(7 * time.Hour)); got != FallbackClientVersion {
		t.Fatalf("expired version = %q", got)
	}
}

func TestAntigravityVersionRefreshSupportsYAMLManifestFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("version: 2.9.4\npath: Antigravity-arm64-mac.zip\n"))
	}))
	defer server.Close()

	state := NewState(FallbackClientVersion, 6*time.Hour)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if err := state.Refresh(context.Background(), server.Client(), server.URL, now); err != nil {
		t.Fatal(err)
	}
	if got := state.Current(now.Add(time.Hour)); got != "2.9.4" {
		t.Fatalf("cached version = %q", got)
	}
}

func TestAntigravityVersionRefreshRejectsInvalidManifest(t *testing.T) {
	for _, body := range []string{
		`{"version":"definitely-not-a-version"}`,
		"version: definitely-not-a-version\n",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		state := NewState(FallbackClientVersion, 6*time.Hour)
		err := state.Refresh(context.Background(), server.Client(), server.URL, time.Now())
		server.Close()
		if err == nil {
			t.Fatalf("refresh accepted invalid manifest %q", body)
		}
	}
}
