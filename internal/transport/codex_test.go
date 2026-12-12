package transport

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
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

func TestCloneCodexAccountRustlsIsolatesH2PoolsAndReusesPerAccount(t *testing.T) {
	var mu sync.Mutex
	var alpn [][]string
	var protos []int
	var remotes []string
	var resumed []bool

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		protos = append(protos, r.ProtoMajor)
		remotes = append(remotes, r.RemoteAddr)
		if r.TLS != nil {
			resumed = append(resumed, r.TLS.DidResume)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			alpn = append(alpn, append([]string(nil), hello.SupportedProtos...))
			mu.Unlock()
			return nil, nil
		},
	}
	server.StartTLS()
	defer server.Close()

	base := NewRustls()
	base.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	base.TLSClientConfig.ClientSessionCache = tls.NewLRUClientSessionCache(16)
	defer base.CloseIdleConnections()

	cloneA := CloneCodexAccount(base)
	cloneB := CloneCodexAccount(base)
	defer cloneA.CloseIdleConnections()
	defer cloneB.CloseIdleConnections()

	if cloneA == base || cloneB == base || cloneA == cloneB {
		t.Fatal("expected distinct rustls transport clones per Codex account")
	}
	if cloneA.TLSClientConfig == nil || cloneA.TLSClientConfig.ClientSessionCache != nil {
		t.Fatal("cloneA must clear ClientSessionCache")
	}
	if cloneB.TLSClientConfig == nil || cloneB.TLSClientConfig.ClientSessionCache != nil {
		t.Fatal("cloneB must clear ClientSessionCache")
	}
	if cloneA.MaxIdleConns > 8 || cloneA.MaxIdleConnsPerHost > 4 {
		t.Fatalf("idle limits too high for per-account rustls clone: maxIdle=%d perHost=%d", cloneA.MaxIdleConns, cloneA.MaxIdleConnsPerHost)
	}

	clientA := &http.Client{Transport: cloneA}
	clientB := &http.Client{Transport: cloneB}
	for i, client := range []*http.Client{clientA, clientA, clientB, clientB} {
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// Closing idle connections on account A must close A's H2 conn without disturbing B.
	cloneA.CloseIdleConnections()
	for i, client := range []*http.Client{clientA, clientB} {
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatalf("post-close request %d failed: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(protos, []int{2, 2, 2, 2, 2, 2}) {
		t.Fatalf("protocols = %v, want all HTTP/2", protos)
	}
	for i, offered := range alpn {
		if !reflect.DeepEqual(offered, []string{"h2", "http/1.1"}) {
			t.Fatalf("handshake %d ALPN = %v, want [h2 http/1.1]", i, offered)
		}
	}
	if remotes[0] != remotes[1] {
		t.Fatalf("cloneA did not reuse its own H2 connection: %v", remotes)
	}
	if remotes[2] != remotes[3] {
		t.Fatalf("cloneB did not reuse its own H2 connection: %v", remotes)
	}
	if remotes[0] == remotes[2] {
		t.Fatalf("distinct rustls account clones shared the same TLS connection: %v", remotes)
	}
	if remotes[4] == remotes[0] {
		t.Fatalf("cloneA.CloseIdleConnections did not release cloneA's H2 connection: %v", remotes)
	}
	if remotes[5] != remotes[2] {
		t.Fatalf("cloneA.CloseIdleConnections affected cloneB's H2 connection: %v", remotes)
	}
	for i, didResume := range resumed {
		if didResume {
			t.Fatalf("request %d unexpectedly resumed a TLS session", i)
		}
	}
}

func TestCloneCodexAccountRustlsAfterStdClonePreservesH2Isolation(t *testing.T) {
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

	base := NewRustls().Clone()
	base.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()

	cloneA := CloneCodexAccount(base)
	cloneB := CloneCodexAccount(base)
	defer cloneA.CloseIdleConnections()
	defer cloneB.CloseIdleConnections()

	for _, tr := range []*http.Transport{cloneA, cloneA, cloneB} {
		resp, err := (&http.Client{Transport: tr}).Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(protos, []int{2, 2, 2}) {
		t.Fatalf("protocols = %v, want [2 2 2]", protos)
	}
	if remotes[0] != remotes[1] || remotes[2] == remotes[0] {
		t.Fatalf("unexpected connection reuse/isolation: %v", remotes)
	}
}

func TestCloneCodexAccountWebSocketRustlsForcesHTTP11AndIsolatesPools(t *testing.T) {
	var mu sync.Mutex
	var alpn [][]string
	var protos []int
	var remotes []string

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		protos = append(protos, r.ProtoMajor)
		remotes = append(remotes, r.RemoteAddr)
		mu.Unlock()
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			_ = c.Write(r.Context(), mt, data)
			_ = c.Close(websocket.StatusNormalClosure, "")
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			alpn = append(alpn, append([]string(nil), hello.SupportedProtos...))
			mu.Unlock()
			return nil, nil
		},
	}
	server.StartTLS()
	defer server.Close()

	base := NewRustls()
	base.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer base.CloseIdleConnections()

	wsA := CloneCodexAccountWebSocket(base)
	wsB := CloneCodexAccountWebSocket(base)
	defer wsA.CloseIdleConnections()
	defer wsB.CloseIdleConnections()

	if wsA == base || wsB == base || wsA == wsB {
		t.Fatal("expected distinct WebSocket rustls clones per account")
	}
	if wsA.ForceAttemptHTTP2 || wsA.TLSClientConfig == nil || strings.Join(wsA.TLSClientConfig.NextProtos, ",") != "http/1.1" {
		t.Fatalf("WebSocket rustls clone must force http/1.1: force=%v cfg=%v", wsA.ForceAttemptHTTP2, wsA.TLSClientConfig)
	}

	// Plain HTTP requests through WebSocket clones must offer only http/1.1 ALPN and isolate pools.
	for _, tr := range []*http.Transport{wsA, wsB} {
		resp, err := (&http.Client{Transport: tr}).Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// Real RFC 6455 WebSocket upgrades must succeed over rustls with http/1.1 ALPN only.
	wsURL := "wss" + strings.TrimPrefix(server.URL, "https")
	for i, tr := range []*http.Transport{wsA, wsB} {
		conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: tr},
		})
		if err != nil {
			t.Fatalf("websocket dial %d failed: %v", i, err)
		}
		if err := conn.Write(context.Background(), websocket.MessageText, []byte("ping")); err != nil {
			conn.CloseNow()
			t.Fatalf("websocket write %d failed: %v", i, err)
		}
		_, msg, err := conn.Read(context.Background())
		if err != nil {
			conn.CloseNow()
			t.Fatalf("websocket read %d failed: %v", i, err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
		if string(msg) != "ping" {
			t.Fatalf("websocket echo %d = %q, want ping", i, msg)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(alpn) == 0 {
		t.Fatal("expected TLS handshakes to be recorded")
	}
	for i, offered := range alpn {
		if !reflect.DeepEqual(offered, []string{"http/1.1"}) {
			t.Fatalf("handshake %d ClientHello ALPN = %v, want [http/1.1]", i, offered)
		}
	}
	for i, proto := range protos {
		if proto != 1 {
			t.Fatalf("request %d ProtoMajor = %d, want 1", i, proto)
		}
	}
	if len(remotes) < 4 {
		t.Fatalf("expected at least 4 requests, got %v", remotes)
	}
	if remotes[0] == remotes[1] {
		t.Fatalf("distinct WebSocket clones shared a TLS connection on HTTP: %v", remotes[:2])
	}
	if remotes[2] == remotes[3] {
		t.Fatalf("distinct WebSocket clones shared a TLS connection on WS upgrade: %v", remotes[2:4])
	}
}

func TestNewStandardCodexWithRustlsPreservesConnectProxy(t *testing.T) {
	base := NewRustls()
	t.Setenv("CODEX_PROXY_URL", "http://127.0.0.1:8080")

	cloned := NewStandardCodex(base)
	if cloned == base {
		t.Fatal("expected a distinct clone")
	}
	if cloned.Proxy != nil {
		t.Fatal("rustls clone must keep Transport.Proxy nil so uTLS CONNECT dialer is not bypassed")
	}
	meta, ok := lookupRustlsTransport(cloned)
	if !ok || meta.proxyURL == nil || meta.proxyURL.String() != "http://127.0.0.1:8080" {
		t.Fatalf("rustls clone proxy meta = %+v ok=%v, want http://127.0.0.1:8080", meta, ok)
	}
	baseMeta, ok := lookupRustlsTransport(base)
	if !ok || (baseMeta.proxyURL != nil && baseMeta.proxyURL.String() == "http://127.0.0.1:8080") {
		t.Fatalf("base rustls transport proxy metadata was mutated: %+v", baseMeta)
	}
}
