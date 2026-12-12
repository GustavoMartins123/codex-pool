package transport

import (
	"crypto/tls"
	"net/http"
	"net/url"

	"golang.org/x/net/http2"
)

// NewStandardCodex clones base for Codex traffic and applies CODEX_PROXY_URL
// when configured, leaving the caller's shared transport unmodified.
func NewStandardCodex(base *http.Transport) *http.Transport {
	if base == nil {
		return nil
	}
	if meta, ok := lookupRustlsTransport(base); ok {
		proxyURL := meta.proxyURL
		if envProxy := getCodexProxyURL(); envProxy != nil {
			proxyURL = envProxy
		}
		return cloneRustlsTransport(base, proxyURL)
	}
	clone := cloneWithIsolatedHTTP2(base)
	if proxyURL := getCodexProxyURL(); proxyURL != nil {
		clone.Proxy = http.ProxyURL(proxyURL)
	}
	return clone
}

// CloneCodexAccount clones base for one Codex account so two ChatGPT accounts
// never multiplex HTTP/2 streams, share TLS session tickets, or reuse
// keep-alive TLS connections together.
func CloneCodexAccount(base *http.Transport) *http.Transport {
	if base == nil {
		return nil
	}
	clone := cloneWithIsolatedHTTP2(base)
	if clone.MaxIdleConns == 0 || clone.MaxIdleConns > 8 {
		clone.MaxIdleConns = 8
	}
	if clone.MaxIdleConnsPerHost == 0 || clone.MaxIdleConnsPerHost > 4 {
		clone.MaxIdleConnsPerHost = 4
	}
	return clone
}

// cloneWithIsolatedHTTP2 clones base and rebuilds any HTTP/2 hook (both
// standard x/net/http2 and custom rustls/uTLS transports) so the clone gets
// its own HTTP/2 client connection pool instead of sharing the parent's.
func cloneWithIsolatedHTTP2(base *http.Transport) *http.Transport {
	if meta, ok := lookupRustlsTransport(base); ok {
		return cloneRustlsTransport(base, meta.proxyURL)
	}
	hasExternalH2 := base.TLSNextProto != nil && base.TLSNextProto["h2"] != nil
	clone := base.Clone()
	if clone.TLSClientConfig != nil {
		clone.TLSClientConfig = clone.TLSClientConfig.Clone()
		clone.TLSClientConfig.ClientSessionCache = nil
	}
	if hasExternalH2 {
		clone.TLSNextProto = nil
		_ = http2.ConfigureTransport(clone)
	}
	return clone
}

func cloneRustlsTransport(base *http.Transport, proxyURL *url.URL) *http.Transport {
	clone := base.Clone()
	clone.Proxy = nil
	if clone.TLSClientConfig != nil {
		clone.TLSClientConfig = clone.TLSClientConfig.Clone()
		clone.TLSClientConfig.ClientSessionCache = nil
	}
	clone.TLSNextProto = nil
	clone.Protocols = nil
	clone.ForceAttemptHTTP2 = true
	configureRustlsTransport(clone, proxyURL)
	return clone
}

// CloneCodexAccountWebSocket clones base into an isolated HTTP/1.1 transport
// for RFC 6455 WebSocket upgrades of a single Codex account, preserving custom
// dialers (such as rustls/uTLS) and proxy settings while forcing HTTP/1.1 ALPN.
func CloneCodexAccountWebSocket(base *http.Transport) *http.Transport {
	if base == nil {
		return nil
	}
	meta, isRustls := lookupRustlsTransport(base)
	clone := base.Clone()
	clone.ForceAttemptHTTP2 = false
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	clone.Protocols = &protocols
	clone.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{}
	} else {
		clone.TLSClientConfig = clone.TLSClientConfig.Clone()
	}
	clone.TLSClientConfig.ClientSessionCache = nil
	clone.TLSClientConfig.NextProtos = []string{"http/1.1"}
	if isRustls {
		clone.Proxy = nil
		configureRustlsHTTP1Transport(clone, meta.proxyURL)
	}
	if clone.MaxIdleConns == 0 || clone.MaxIdleConns > 4 {
		clone.MaxIdleConns = 4
	}
	if clone.MaxIdleConnsPerHost == 0 || clone.MaxIdleConnsPerHost > 2 {
		clone.MaxIdleConnsPerHost = 2
	}
	return clone
}
