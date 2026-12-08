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

func TestCompareOrdersCLIVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
		ok   bool
	}{
		{"1.5.26", "1.5.26", 0, true},
		{"1.5.27", "1.5.26", 1, true},
		{"1.5.26", "1.5.27", -1, true},
		{"1.10.0", "1.9.9", 1, true},
		{"2.0", "1.99.99", 1, true},
		{"1.5", "1.5.0", 0, true},
		{"1.5.27-rc.1", "1.5.27", -1, true},
		{"1.5.27", "1.5.27-rc.1", 1, true},
		{"1.5.27-rc.2", "1.5.27-rc.1", 1, true},
		{"1.5.26+build.7", "1.5.26", 0, true},
		{"latest", "1.5.26", 0, false},
		{"1.5.26", "", 0, false},
	} {
		got, ok := Compare(tc.a, tc.b)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Compare(%q, %q) = %d %v, want %d %v", tc.a, tc.b, got, ok, tc.want, tc.ok)
		}
	}
}

func TestLatestReportsTheManifestVersionUntilItExpires(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"1.5.27"}`))
	}))
	defer server.Close()
	state := NewState(FallbackClientVersion, time.Hour)
	now := time.Now()
	if _, _, ok := state.Latest(now); ok {
		t.Fatal("Latest reported a version before any refresh")
	}
	if err := state.Refresh(context.Background(), server.Client(), server.URL, now); err != nil {
		t.Fatal(err)
	}
	version, checkedAt, ok := state.Latest(now.Add(time.Minute))
	if !ok || version != "1.5.27" || !checkedAt.Equal(now) {
		t.Fatalf("Latest = %q %v %v", version, checkedAt, ok)
	}
	if _, _, ok := state.Latest(now.Add(time.Hour)); ok {
		t.Fatal("Latest outlived its TTL")
	}
}
