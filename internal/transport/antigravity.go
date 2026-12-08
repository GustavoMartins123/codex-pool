package transport

import (
	"crypto/tls"
	"net/http"
)

func CloneAntigravityHTTP11(base *http.Transport) *http.Transport {
	if base == nil {
		return nil
	}
	clone := base.Clone()
	clone.ForceAttemptHTTP2 = false
	// Clone copies base.Protocols, which takes precedence over TLSNextProto
	// and NextProtos: an HTTP/2-enabled base would still offer and use h2.
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	clone.Protocols = &protocols
	clone.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{}
	} else {
		clone.TLSClientConfig = clone.TLSClientConfig.Clone()
	}
	clone.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return clone
}

// CloneAntigravityAccount clones base for one Antigravity account: an
// independent HTTP/1.1 connection pool, so two Google accounts never share a
// TLS connection. The official CLI offers only "http/1.1" in its TLS ALPN to
// cloudcode-pa, aicode and www.googleapis.com (it offers "h2" only to its
// play.googleapis.com telemetry), so negotiating HTTP/2 with those hosts would
// itself set the pool apart from the client it stands in for.
func CloneAntigravityAccount(base *http.Transport) *http.Transport {
	clone := CloneAntigravityHTTP11(base)
	if clone == nil {
		return nil
	}
	if clone.MaxIdleConns == 0 || clone.MaxIdleConns > 8 {
		clone.MaxIdleConns = 8
	}
	if clone.MaxIdleConnsPerHost == 0 || clone.MaxIdleConnsPerHost > 4 {
		clone.MaxIdleConnsPerHost = 4
	}
	return clone
}
