package transport

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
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

func TestCloneAntigravityHTTP2IsolatesConnectionPoolsAndUsesHTTP2(t *testing.T) {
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

	cloneA := CloneAntigravityHTTP2(base)
	cloneB := CloneAntigravityHTTP2(base)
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
		resp.Body.Close()
	}

	if len(protos) != 3 || protos[0] != 2 || protos[1] != 2 || protos[2] != 2 {
		t.Fatalf("protocols = %v, want [2 2 2] (HTTP/2)", protos)
	}
	if remotes[0] != remotes[1] {
		t.Fatalf("same account clone did not reuse HTTP/2 connection: %v", remotes)
	}
	if remotes[2] == remotes[0] {
		t.Fatalf("distinct account clones shared the same TLS/HTTP2 connection: %v", remotes)
	}
}
