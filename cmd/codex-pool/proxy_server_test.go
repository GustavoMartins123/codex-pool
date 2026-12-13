package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

func TestBuildProxyServerReleasesUsageStoreOnError(t *testing.T) {
	t.Setenv("ANALYTICS_EMERGENCY_RESERVE_BYTES", "invalid")
	dir := t.TempDir()
	cfg := &config{
		poolDir:       dir,
		storePath:     filepath.Join(dir, "usage.db"),
		retentionDays: 30,
	}

	app, err := buildProxyServer(context.Background(), cfg)
	if app != nil || err == nil || !strings.Contains(err.Error(), "invalid ANALYTICS_EMERGENCY_RESERVE_BYTES") {
		t.Fatalf("build returned app = %t and err = %v, want invalid analytics reserve error", app != nil, err)
	}

	db, err := bbolt.Open(cfg.storePath, 0600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("reopen usage store after failed startup: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPublicHTTPServerRejectsOversizedHeaders(t *testing.T) {
	srv := newPublicHTTPServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	ts := httptest.NewUnstartedServer(srv.Handler)
	ts.Config = srv
	ts.Start()
	defer ts.Close()

	send := func(authorization string) int {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, ts.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", authorization)
		response, err := ts.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if code := send("Bearer " + strings.Repeat("a", 8<<10)); code != http.StatusNoContent {
		t.Fatalf("8 KiB header status = %d, want 204", code)
	}
	if code := send("Bearer ya29.pool-" + strings.Repeat("_", 128<<10)); code != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("128 KiB header status = %d, want 431", code)
	}
}
