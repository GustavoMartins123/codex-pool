package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/antigravityversion"
)

func antigravityRuntimeWithManifest(t *testing.T, version string) *antigravityRuntime {
	t.Helper()
	rt := newAntigravityRuntime()
	if version == "" {
		return rt
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"` + version + `"}`))
	}))
	defer server.Close()
	if err := rt.versions.Refresh(context.Background(), server.Client(), server.URL, time.Now()); err != nil {
		t.Fatal(err)
	}
	return rt
}

func TestAntigravityClientStatusComparesManifestWithPinnedIdentity(t *testing.T) {
	t.Setenv("ANTIGRAVITY_CLIENT_VERSION", "")
	t.Setenv("ANTIGRAVITY_CLIENT_CL", "")
	pinned := antigravityversion.FallbackClientVersion

	status := antigravityClientStatus(antigravityRuntimeWithManifest(t, ""), time.Now())
	if status.PinnedVersion != pinned || status.PinnedCL != antigravityversion.FallbackClientCL || status.LatestVersion != "" || status.UpdateAvailable || status.CheckedAt != nil {
		t.Fatalf("status before any manifest read = %+v", status)
	}
	status = antigravityClientStatus(antigravityRuntimeWithManifest(t, pinned), time.Now())
	if status.LatestVersion != pinned || status.UpdateAvailable || status.CheckedAt == nil {
		t.Fatalf("status at the pinned release = %+v", status)
	}
	status = antigravityClientStatus(antigravityRuntimeWithManifest(t, "999.0.0"), time.Now())
	if status.LatestVersion != "999.0.0" || !status.UpdateAvailable {
		t.Fatalf("status with a newer release = %+v", status)
	}
	t.Setenv("ANTIGRAVITY_CLIENT_VERSION", "1000.0.0")
	t.Setenv("ANTIGRAVITY_CLIENT_CL", "42")
	status = antigravityClientStatus(antigravityRuntimeWithManifest(t, "999.0.0"), time.Now())
	if status.PinnedVersion != "1000.0.0" || status.PinnedCL != "42" || status.UpdateAvailable {
		t.Fatalf("an overridden identity ahead of the manifest = %+v", status)
	}
}

func TestAntigravityVersionLoggerLogsEachNewReleaseOnce(t *testing.T) {
	t.Setenv("ANTIGRAVITY_CLIENT_VERSION", "")
	t.Setenv("ANTIGRAVITY_CLIENT_CL", "")
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)

	rt := antigravityRuntimeWithManifest(t, antigravityversion.FallbackClientVersion)
	logger := antigravityVersionLogger(rt)
	logger(antigravityversion.FallbackClientVersion)
	if output.Len() != 0 {
		t.Fatalf("logged without a newer release: %s", output.String())
	}
	newer := antigravityRuntimeWithManifest(t, "999.0.0")
	rt.versions = newer.versions
	logger("999.0.0")
	logger("999.0.0")
	if got := strings.Count(output.String(), "CLI 999.0.0 is available"); got != 1 {
		t.Fatalf("logged %d times: %s", got, output.String())
	}
}

func TestPoolStatsReportsAntigravityClientOnlyWithAntigravityAccounts(t *testing.T) {
	t.Setenv("ANTIGRAVITY_CLIENT_VERSION", "")
	t.Setenv("ANTIGRAVITY_CLIENT_CL", "")
	read := func(accounts ...*Account) map[string]json.RawMessage {
		pool := newPoolState(accounts, false)
		pool.antigravity = antigravityRuntimeWithManifest(t, "999.0.0")
		recorder := httptest.NewRecorder()
		(&proxyHandler{pool: pool}).handlePoolStats(recorder, httptest.NewRequest("GET", "/api/pool/stats", nil))
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload
	}
	if _, ok := read(&Account{Type: AccountTypeCodex, ID: "codex"})["antigravity_client"]; ok {
		t.Fatal("a pool without Antigravity accounts reported the Antigravity client")
	}
	var status AntigravityClientStatus
	if err := json.Unmarshal(read(&Account{Type: AccountTypeAntigravity, ID: "ag"})["antigravity_client"], &status); err != nil {
		t.Fatal(err)
	}
	if !status.UpdateAvailable || status.LatestVersion != "999.0.0" || status.PinnedVersion != antigravityversion.FallbackClientVersion {
		t.Fatalf("antigravity_client = %+v", status)
	}
}
