package transport

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/http2"
)

func TestCloneCodexAccountIsolatesConnectionPools(t *testing.T) {
	var mu sync.Mutex
	var protos []int
	var remotes []string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		protos = append(protos, r.ProtoMajor)
		remotes = append(remotes, r.RemoteAddr)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	base := server.Client().Transport.(*http.Transport).Clone()
	_ = http2.ConfigureTransport(base)

	cloneA := CloneCodexAccount(base)
	cloneB := CloneCodexAccount(base)
	defer cloneA.CloseIdleConnections()
	defer cloneB.CloseIdleConnections()

	if cloneA == base || cloneB == base || cloneA == cloneB {
		t.Fatal("expected distinct transport clones per Codex account")
	}
	if cloneA.MaxIdleConns > 8 || cloneA.MaxIdleConnsPerHost > 4 {
		t.Fatalf("idle limits too high for per-account clone: maxIdle=%d perHost=%d", cloneA.MaxIdleConns, cloneA.MaxIdleConnsPerHost)
	}

	clientA := &http.Client{Transport: cloneA}
	clientB := &http.Client{Transport: cloneB}
	for _, client := range []*http.Client{clientA, clientA, clientB} {
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	if len(protos) != 3 || protos[0] != 2 || protos[1] != 2 || protos[2] != 2 {
		t.Fatalf("protocols = %v, want HTTP/2 preserved on HTTP/2 base", protos)
	}
	if remotes[0] != remotes[1] {
		t.Fatalf("same account clone did not reuse its TLS connection: %v", remotes)
	}
	if remotes[2] == remotes[0] {
		t.Fatalf("distinct account clones shared the same TLS connection: %v", remotes)
	}
}

func TestCloneCodexAccountWebSocketForcesHTTP11AndIsolatesPools(t *testing.T) {
	var mu sync.Mutex
	var alpn []string
	var remotes []string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		remotes = append(remotes, r.RemoteAddr)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		alpn = append(alpn, strings.Join(hello.SupportedProtos, ","))
		mu.Unlock()
		return nil, nil
	}}
	server.StartTLS()
	defer server.Close()

	base := server.Client().Transport.(*http.Transport).Clone()
	_ = http2.ConfigureTransport(base)

	wsA := CloneCodexAccountWebSocket(base)
	wsB := CloneCodexAccountWebSocket(base)
	defer wsA.CloseIdleConnections()
	defer wsB.CloseIdleConnections()

	if wsA == base || wsB == base || wsA == wsB {
		t.Fatal("expected distinct WebSocket transport clones per account")
	}
	if wsA.ForceAttemptHTTP2 || wsA.TLSClientConfig == nil || strings.Join(wsA.TLSClientConfig.NextProtos, ",") != "http/1.1" {
		t.Fatalf("WebSocket clone must force http/1.1: force=%v cfg=%v", wsA.ForceAttemptHTTP2, wsA.TLSClientConfig)
	}

	for _, tr := range []*http.Transport{wsA, wsB} {
		resp, err := (&http.Client{Transport: tr}).Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	for _, offered := range alpn {
		if offered != "http/1.1" {
			t.Fatalf("ClientHello ALPN = %q, want http/1.1", offered)
		}
	}
	if len(remotes) != 2 || remotes[0] == remotes[1] {
		t.Fatalf("distinct WebSocket clones shared a connection: %v", remotes)
	}
}

func TestNewStandardCodexAppliesProxyWithoutMutatingBase(t *testing.T) {
	t.Setenv("CODEX_PROXY_URL", "http://127.0.0.1:8080")
	base := &http.Transport{Proxy: http.ProxyFromEnvironment}
	cloned := NewStandardCodex(base)
	if cloned == base {
		t.Fatal("expected a clone")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/responses", nil)
	got, err := cloned.Proxy(req)
	if err != nil || got == nil || got.String() != "http://127.0.0.1:8080" {
		t.Fatalf("proxy = %v err=%v", got, err)
	}
	baseProxy, err := base.Proxy(req)
	if err != nil || (baseProxy != nil && baseProxy.String() == "http://127.0.0.1:8080") {
		t.Fatalf("base transport proxy was mutated: %v err=%v", baseProxy, err)
	}
}
