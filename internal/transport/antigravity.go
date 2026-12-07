package transport

import (
	"crypto/tls"
	"net/http"

	"golang.org/x/net/http2"
)

func CloneAntigravityHTTP11(base *http.Transport) *http.Transport {
	if base == nil {
		return nil
	}
	clone := base.Clone()
	clone.ForceAttemptHTTP2 = false
	clone.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{}
	} else {
		clone.TLSClientConfig = clone.TLSClientConfig.Clone()
	}
	clone.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return clone
}

// CloneAntigravityHTTP2 clones base with an independent HTTP/2 connection pool
// and Go's default TLS stack (including hybrid post-quantum X25519MLKEM768).
// Giving each Antigravity account its own clone matches the official Go CLI's
// HTTP/2 wire profile without coalescing multiple Google accounts onto one TLS
// connection.
func CloneAntigravityHTTP2(base *http.Transport) *http.Transport {
	if base == nil {
		return nil
	}
	clone := base.Clone()
	clone.ForceAttemptHTTP2 = true
	clone.TLSNextProto = nil
	if clone.TLSClientConfig != nil {
		clone.TLSClientConfig = clone.TLSClientConfig.Clone()
		clone.TLSClientConfig.NextProtos = nil
	}
	if clone.MaxIdleConns == 0 || clone.MaxIdleConns > 8 {
		clone.MaxIdleConns = 8
	}
	if clone.MaxIdleConnsPerHost == 0 || clone.MaxIdleConnsPerHost > 4 {
		clone.MaxIdleConnsPerHost = 4
	}
	_ = http2.ConfigureTransport(clone)
	return clone
}
