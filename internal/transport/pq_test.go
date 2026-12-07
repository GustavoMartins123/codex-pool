package transport

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Upstream calls that do not imitate a specific client use Go's TLS stack,
// which offers the hybrid X25519MLKEM768 group by default. The Antigravity
// HTTP/1.1 clone must keep that default.
func TestAntigravityCloneKeepsHybridPostQuantumKeyExchange(t *testing.T) {
	var agreed tls.CurveID
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agreed = r.TLS.CurveID
	}))
	server.StartTLS()
	defer server.Close()
	base := server.Client().Transport.(*http.Transport)
	clone := CloneAntigravityHTTP11(base)
	if clone.TLSClientConfig.CurvePreferences != nil {
		t.Fatal("the clone pins CurvePreferences")
	}
	response, err := (&http.Client{Transport: clone}).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if agreed != tls.X25519MLKEM768 {
		t.Fatalf("agreed %v, want X25519MLKEM768", agreed)
	}
}

func TestAntigravityHTTP2CloneKeepsHybridPostQuantumKeyExchange(t *testing.T) {
	var agreed tls.CurveID
	var protoMajor int
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agreed = r.TLS.CurveID
		protoMajor = r.ProtoMajor
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	base := server.Client().Transport.(*http.Transport)
	clone := CloneAntigravityHTTP2(base)
	defer clone.CloseIdleConnections()
	if clone.TLSClientConfig != nil && clone.TLSClientConfig.CurvePreferences != nil {
		t.Fatal("the HTTP/2 clone pins CurvePreferences")
	}
	response, err := (&http.Client{Transport: clone}).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if agreed != tls.X25519MLKEM768 {
		t.Fatalf("agreed %v, want X25519MLKEM768", agreed)
	}
	if protoMajor != 2 {
		t.Fatalf("protoMajor = %d, want 2 (HTTP/2)", protoMajor)
	}
}
