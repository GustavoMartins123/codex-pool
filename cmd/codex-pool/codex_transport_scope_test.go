package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

func TestCodexTransportPoolIsolatesPerAccountHTTPAndWebSocket(t *testing.T) {
	base := &http.Transport{ForceAttemptHTTP2: true}
	h := &proxyHandler{codexTransport: base, transport: base}
	accA := &Account{ID: "codex-a", Type: AccountTypeCodex}
	accB := &Account{ID: "codex-b", Type: AccountTypeCodex}

	httpA1 := h.codexRoundTripper(accA)
	httpA2 := h.codexRoundTripper(accA)
	httpB := h.codexRoundTripper(accB)
	if httpA1 == http.RoundTripper(base) || httpB == http.RoundTripper(base) {
		t.Fatal("account transports must not return the shared base transport")
	}
	if httpA1 != httpA2 {
		t.Fatal("same Codex account should reuse its isolated HTTP transport")
	}
	if httpA1 == httpB {
		t.Fatal("distinct Codex accounts must not share an HTTP transport")
	}

	wsA1 := h.codexWebSocketClient(accA)
	wsA2 := h.codexWebSocketClient(accA)
	wsB := h.codexWebSocketClient(accB)
	if wsA1 == nil || wsA2 == nil || wsB == nil {
		t.Fatal("expected isolated WebSocket *http.Client per Codex account")
	}
	if wsA1.Transport != wsA2.Transport {
		t.Fatal("same Codex account should reuse its isolated WebSocket transport")
	}
	if wsA1.Transport == wsB.Transport || wsA1.Transport == httpA1 || wsA1.Transport == http.RoundTripper(base) {
		t.Fatal("distinct Codex accounts and HTTP/WS modes must not share transports")
	}
	wsTransport, ok := wsA1.Transport.(*http.Transport)
	if !ok || wsTransport.ForceAttemptHTTP2 || wsTransport.TLSClientConfig == nil || strings.Join(wsTransport.TLSClientConfig.NextProtos, ",") != "http/1.1" {
		t.Fatalf("WebSocket transport must enforce http/1.1: %#v", wsA1.Transport)
	}

	mock := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("mock") })
	mockHandler := &proxyHandler{transport: mock}
	if got := mockHandler.codexRoundTripper(accA); got == nil {
		t.Fatal("non-*http.Transport mock must pass through unchanged")
	}
	if got := mockHandler.codexWebSocketClient(accA); got != nil {
		t.Fatalf("non-*http.Transport mock should not wrap WebSocket client, got %v", got)
	}
}

func TestCodexLoginTransportIsIsolatedPerSignIn(t *testing.T) {
	refreshBase := &http.Transport{ForceAttemptHTTP2: true}
	codexBase := &http.Transport{ForceAttemptHTTP2: true}
	h := &proxyHandler{refreshTransport: refreshBase, codexTransport: codexBase, transport: codexBase}

	first, closeFirst := h.codexLoginTransport()
	defer closeFirst()
	second, closeSecond := h.codexLoginTransport()
	defer closeSecond()

	if _, ok := first.(*http.Transport); !ok || first == http.RoundTripper(refreshBase) || first == http.RoundTripper(codexBase) || first == second {
		t.Fatalf("each Codex sign-in needs its own isolated transport: %T", first)
	}

	mock := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("mock") })
	if got, closeMock := (&proxyHandler{transport: mock}).codexLoginTransport(); got == nil {
		t.Fatal("non-*http.Transport base must pass through")
	} else {
		closeMock()
	}
}

func TestCodexRefreshTransportIsolatesPerAccountSeparatelyFromInference(t *testing.T) {
	refreshBase := &http.Transport{ForceAttemptHTTP2: true}
	codexBase := &http.Transport{ForceAttemptHTTP2: true}
	h := &proxyHandler{refreshTransport: refreshBase, codexTransport: codexBase, transport: codexBase}
	accA := &Account{ID: "codex-ref-a", Type: AccountTypeCodex}
	accB := &Account{ID: "codex-ref-b", Type: AccountTypeCodex}

	refA1 := h.codexRefreshRoundTripper(accA, refreshBase)
	refA2 := h.codexRefreshRoundTripper(accA, refreshBase)
	refB := h.codexRefreshRoundTripper(accB, refreshBase)
	infA := h.codexRoundTripper(accA)

	if refA1 == http.RoundTripper(refreshBase) || refB == http.RoundTripper(refreshBase) {
		t.Fatal("refresh must not use the shared refresh base directly")
	}
	if refA1 != refA2 {
		t.Fatal("same account should reuse its isolated refresh transport")
	}
	if refA1 == refB || refA1 == infA {
		t.Fatal("refresh transport must be isolated per account and separate from inference transport")
	}
}

func TestCodexControlPlaneIsolatesTLSConnectionsAcrossAccounts(t *testing.T) {
	var mu sync.Mutex
	remotesByAccount := map[string][]string{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acct := r.Header.Get("ChatGPT-Account-ID")
		mu.Lock()
		remotesByAccount[acct] = append(remotesByAccount[acct], r.RemoteAddr)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/wham/usage"):
			_, _ = io.WriteString(w, `{"rate_limit":{"primary_window":{"used_percent":10,"reset_at":1800000000,"limit_window_seconds":18000}}}`)
		case strings.HasSuffix(r.URL.Path, "/subscriptions"):
			_, _ = io.WriteString(w, `{"plan_type":"pro","active_start":"2026-10-01T00:00:00Z","active_until":"2026-12-31T00:00:00Z","billing_period":"monthly","will_renew":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	baseURL, _ := url.Parse(server.URL + "/backend-api")
	baseTransport := server.Client().Transport.(*http.Transport).Clone()
	_ = http2.ConfigureTransport(baseTransport)
	dir := t.TempDir()
	fileA := filepath.Join(dir, "codex-tls-a.json")
	fileB := filepath.Join(dir, "codex-tls-b.json")
	_ = os.WriteFile(fileA, []byte(`{"tokens":{"access_token":"tok-a","refresh_token":"ref-a","account_id":"acct_tls_a"}}`), 0o600)
	_ = os.WriteFile(fileB, []byte(`{"tokens":{"access_token":"tok-b","refresh_token":"ref-b","account_id":"acct_tls_b"}}`), 0o600)
	accA := &Account{ID: "codex-tls-a", Type: AccountTypeCodex, File: fileA, vault: plainTestVault(), AccessToken: "tok-a", codex: codexAccountState{AccountID: "acct_tls_a"}}
	accB := &Account{ID: "codex-tls-b", Type: AccountTypeCodex, File: fileB, vault: plainTestVault(), AccessToken: "tok-b", codex: codexAccountState{AccountID: "acct_tls_b"}}

	failingShared := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("Codex control-plane call fell back to shared transport: %s", req.URL)
		return nil, errors.New("shared transport used")
	})
	h := &proxyHandler{
		cfg:            &config{whamBase: baseURL, disableRefresh: true},
		pool:           newPoolState([]*Account{accA, accB}, false),
		registry:       NewProviderRegistry(NewCodexProvider(baseURL, baseURL, baseURL), nil, nil),
		transport:      failingShared,
		codexTransport: baseTransport,
	}

	now := time.Now()
	poller := h.usagePoller()
	if err := poller.fetchUsage(now, accA); err != nil {
		t.Fatalf("fetchUsage A1: %v", err)
	}
	if err := poller.fetchCodexSubscription(accA); err != nil {
		t.Fatalf("fetchCodexSubscription A: %v", err)
	}
	if err := poller.fetchUsage(now, accB); err != nil {
		t.Fatalf("fetchUsage B: %v", err)
	}
	if err := poller.fetchCodexSubscription(accB); err != nil {
		t.Fatalf("fetchCodexSubscription B: %v", err)
	}

	mu.Lock()
	remotesA := append([]string(nil), remotesByAccount["acct_tls_a"]...)
	remotesB := append([]string(nil), remotesByAccount["acct_tls_b"]...)
	mu.Unlock()
	if len(remotesA) != 2 || len(remotesB) != 2 {
		t.Fatalf("unexpected hit counts: A=%v B=%v", remotesA, remotesB)
	}
	if remotesA[0] != remotesA[1] {
		t.Fatalf("account A did not reuse its own TLS connection across WHAM/subscriptions: %v", remotesA)
	}
	if remotesB[0] != remotesB[1] {
		t.Fatalf("account B did not reuse its own TLS connection across WHAM/subscriptions: %v", remotesB)
	}
	if remotesA[0] == remotesB[0] {
		t.Fatalf("distinct Codex accounts shared a TLS connection: A=%v B=%v", remotesA, remotesB)
	}
}

func TestCodexVerifyUsesCodexAccountTransport(t *testing.T) {
	baseURL, _ := url.Parse("https://chatgpt.com/backend-api")
	acc := &Account{ID: "codex-verify-tr", Type: AccountTypeCodex, AccessToken: "tok", codex: codexAccountState{AccountID: "acct-verify"}}
	failingShared := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("Codex verify used shared transport: %s", req.URL)
		return nil, errors.New("shared transport")
	})
	codexSpy := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"rate_limit":{"primary_window":{"used_percent":5,"reset_at":1800000000,"limit_window_seconds":18000}}}`)),
		}, nil
	})
	h := &proxyHandler{
		cfg:            &config{whamBase: baseURL, disableRefresh: true},
		pool:           newPoolState([]*Account{acc}, false),
		registry:       NewProviderRegistry(NewCodexProvider(baseURL, baseURL, baseURL), nil, nil),
		transport:      failingShared,
		codexTransport: codexSpy,
	}
	res := h.verifyAccountAccess(context.Background(), acc)
	if res.Status != "healthy" {
		t.Fatalf("verify status = %q detail = %q, want healthy", res.Status, res.Detail)
	}
}
