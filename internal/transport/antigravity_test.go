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

func TestCloneAntigravityTransportForcesHTTP11(t *testing.T) {
	base := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{NextProtos: []string{"h2", "http/1.1"}}}
	clone := CloneAntigravityHTTP11(base)
	if clone == base {
		t.Fatal("transport was not cloned")
	}
	if clone.ForceAttemptHTTP2 {
		t.Fatal("HTTP/2 remains enabled")
	}
	if clone.TLSNextProto == nil {
		t.Fatal("TLSNextProto must be non-nil to disable implicit HTTP/2")
	}
	if len(clone.TLSClientConfig.NextProtos) != 1 || clone.TLSClientConfig.NextProtos[0] != "http/1.1" {
		t.Fatalf("ALPN protocols = %v", clone.TLSClientConfig.NextProtos)
	}
	if base.TLSClientConfig.NextProtos[0] != "h2" {
		t.Fatal("base transport was mutated")
	}
}

func TestCloneAntigravityAccountIsolatesHTTP11ConnectionPools(t *testing.T) {
	var mu sync.Mutex
	var protos []int
	var alpn []string
	var remotes []string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		protos = append(protos, r.ProtoMajor)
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

	// The pool's shared transport is HTTP/2-capable; the clones must not be.
	base := server.Client().Transport.(*http.Transport).Clone()
	_ = http2.ConfigureTransport(base)

	cloneA := CloneAntigravityAccount(base)
	cloneB := CloneAntigravityAccount(base)
	defer cloneA.CloseIdleConnections()
	defer cloneB.CloseIdleConnections()

	if cloneA == base || cloneB == base || cloneA == cloneB {
		t.Fatal("expected distinct transport clones per account")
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

	if len(protos) != 3 || protos[0] != 1 || protos[1] != 1 || protos[2] != 1 {
		t.Fatalf("protocols = %v, want [1 1 1] (HTTP/1.1 like the official CLI)", protos)
	}
	for _, offered := range alpn {
		if offered != "http/1.1" {
			t.Fatalf("ClientHello ALPN = %q, want only http/1.1", offered)
		}
	}
	if remotes[0] != remotes[1] {
		t.Fatalf("same account clone did not reuse its keep-alive connection: %v", remotes)
	}
	if remotes[2] == remotes[0] {
		t.Fatalf("distinct account clones shared the same TLS connection: %v", remotes)
	}
}
