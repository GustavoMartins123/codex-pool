package runner

import (
	"crypto/tls"
	"net"
	"net/netip"
	"testing"
	"time"
)

// handshakeCurve completes a TLS handshake between the bootstrap server
// config and a client offering curves, and returns the agreed group.
func handshakeCurve(t *testing.T, server *tls.Config, curves []tls.CurveID, maxVersion uint16) tls.CurveID {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	errs := make(chan error, 1)
	go func() { errs <- tls.Server(serverConn, server).Handshake() }()
	client := tls.Client(clientConn, &tls.Config{InsecureSkipVerify: true, CurvePreferences: curves, MaxVersion: maxVersion, NextProtos: []string{"http/1.1"}})
	if err := client.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	return client.ConnectionState().CurveID
}

func TestBootstrapTLSNegotiatesHybridPostQuantumKeyExchange(t *testing.T) {
	now := time.Now()
	identity, err := newBootstrapIdentity([]netip.Addr{netip.MustParseAddr("127.0.0.1")}, now, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	server := identity.serverConfig()
	if server.CurvePreferences != nil {
		t.Fatal("pinning CurvePreferences turns off the default hybrid post-quantum group")
	}
	if got := handshakeCurve(t, server, nil, 0); got != tls.X25519MLKEM768 {
		t.Fatalf("TLS 1.3 client with default groups agreed %v, want X25519MLKEM768", got)
	}
	// Clients without the hybrid group still connect with a classical one.
	if got := handshakeCurve(t, server, []tls.CurveID{tls.X25519}, 0); got != tls.X25519 {
		t.Fatalf("classical client agreed %v", got)
	}
	if got := handshakeCurve(t, server, nil, tls.VersionTLS12); got == tls.X25519MLKEM768 || got == 0 {
		t.Fatalf("TLS 1.2 client agreed %v", got)
	}
}
