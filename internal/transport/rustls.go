package transport

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"
	"weak"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

const (
	rustlsH1CacheTTL       = 5 * time.Minute
	rustlsPendingH1Timeout = 2 * time.Second
)

var errRustlsNegotiatedHTTP1 = errors.New("rustls: server negotiated http/1.1")

// rustlsSpec returns a ClientHelloSpec matching modern rustls (reqwest/rustls)
// with ALPN advertising HTTP/2 before HTTP/1.1.
func rustlsSpec() *utls.ClientHelloSpec {
	return rustlsSpecWithALPN([]string{"h2", "http/1.1"})
}

// rustlsHTTP1Spec returns the same modern rustls ClientHelloSpec restricted to
// HTTP/1.1 ALPN for RFC 6455 WebSocket upgrades and HTTP/1.1-only dials.
func rustlsHTTP1Spec() *utls.ClientHelloSpec {
	return rustlsSpecWithALPN([]string{"http/1.1"})
}

func rustlsSpecWithALPN(alpn []string) *utls.ClientHelloSpec {
	return &utls.ClientHelloSpec{
		TLSVersMin: utls.VersionTLS12,
		TLSVersMax: utls.VersionTLS13,
		CipherSuites: []uint16{
			utls.TLS_AES_256_GCM_SHA384,
			utls.TLS_AES_128_GCM_SHA256,
			utls.TLS_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
			utls.FAKE_TLS_EMPTY_RENEGOTIATION_INFO_SCSV,
		},
		Extensions: []utls.TLSExtension{
			&utls.SupportedVersionsExtension{Versions: []uint16{utls.VersionTLS13, utls.VersionTLS12}},
			&utls.StatusRequestExtension{},
			&utls.SupportedCurvesExtension{Curves: []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384}},
			&utls.SessionTicketExtension{},
			&utls.ExtendedMasterSecretExtension{},
			&utls.KeyShareExtension{KeyShares: []utls.KeyShare{{Group: utls.X25519}}},
			&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
				utls.ECDSAWithP384AndSHA384, utls.ECDSAWithP256AndSHA256, utls.Ed25519,
				utls.PSSWithSHA512, utls.PSSWithSHA384, utls.PSSWithSHA256,
				utls.PKCS1WithSHA512, utls.PKCS1WithSHA384, utls.PKCS1WithSHA256,
			}},
			&utls.SNIExtension{},
			&utls.ALPNExtension{AlpnProtocols: append([]string(nil), alpn...)},
			&utls.SupportedPointsExtension{SupportedPoints: []byte{0}},
			&utls.PSKKeyExchangeModesExtension{Modes: []uint8{utls.PskModeDHE}},
		},
	}
}

type rustlsConn struct{ *utls.UConn }

func (c *rustlsConn) ConnectionState() tls.ConnectionState {
	return toStdTLSConnectionState(c.UConn.ConnectionState())
}

func toStdTLSConnectionState(cs utls.ConnectionState) tls.ConnectionState {
	return tls.ConnectionState{
		Version:                     cs.Version,
		HandshakeComplete:           cs.HandshakeComplete,
		DidResume:                   cs.DidResume,
		CipherSuite:                 cs.CipherSuite,
		NegotiatedProtocol:          cs.NegotiatedProtocol,
		NegotiatedProtocolIsMutual:  cs.NegotiatedProtocolIsMutual,
		ServerName:                  cs.ServerName,
		PeerCertificates:            cs.PeerCertificates,
		VerifiedChains:              cs.VerifiedChains,
		SignedCertificateTimestamps: cs.SignedCertificateTimestamps,
		OCSPResponse:                cs.OCSPResponse,
	}
}

// getCodexProxyURL returns the proxy URL for Codex requests from env var.
// Format: http://user:pass@host:port
func getCodexProxyURL() *url.URL {
	proxyStr := os.Getenv("CODEX_PROXY_URL")
	if proxyStr == "" {
		return nil
	}
	u, err := url.Parse(proxyStr)
	if err != nil {
		return nil
	}
	return u
}

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	cp := *u
	if u.User != nil {
		user := *u.User
		cp.User = &user
	}
	return &cp
}

func canonicalHTTPSAddr(hostport string) string {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.Trim(hostport, "[]")
		port = "443"
	} else if port == "" {
		port = "443"
	}
	return net.JoinHostPort(strings.ToLower(host), port)
}

// rustlsDialer creates TLS connections with a rustls-like ClientHello fingerprint.
type rustlsDialer struct {
	dialer   *net.Dialer
	proxyURL *url.URL
	owner    *http.Transport
	specFunc func() *utls.ClientHelloSpec
}

func newRustlsDialerForTransport(owner *http.Transport, proxyURL *url.URL, specFunc func() *utls.ClientHelloSpec) *rustlsDialer {
	if specFunc == nil {
		specFunc = rustlsHTTP1Spec
	}
	return &rustlsDialer{
		dialer: &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		},
		proxyURL: cloneURL(proxyURL),
		owner:    owner,
		specFunc: specFunc,
	}
}

func (d *rustlsDialer) tlsConfig() *tls.Config {
	if d == nil || d.owner == nil {
		return nil
	}
	return d.owner.TLSClientConfig
}

func (d *rustlsDialer) handshakeTimeout() time.Duration {
	if d == nil || d.owner == nil {
		return 0
	}
	return d.owner.TLSHandshakeTimeout
}

func (d *rustlsDialer) DialTLSContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.dialTLS(ctx, network, addr, d.specFunc())
}

func (d *rustlsDialer) dialTLS(ctx context.Context, network, addr string, spec *utls.ClientHelloSpec) (*rustlsConn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host = strings.Trim(addr, "[]")
		port = "443"
		addr = net.JoinHostPort(host, port)
	} else if port == "" {
		port = "443"
		addr = net.JoinHostPort(host, port)
	}

	var rawConn net.Conn

	if d.proxyURL != nil {
		proxyAddr := d.proxyURL.Host
		if d.proxyURL.Port() == "" {
			proxyPort := "80"
			if strings.EqualFold(d.proxyURL.Scheme, "https") {
				proxyPort = "443"
			}
			proxyAddr = net.JoinHostPort(d.proxyURL.Hostname(), proxyPort)
		}

		proxyConn, err := d.dialer.DialContext(ctx, "tcp", proxyAddr)
		if err != nil {
			return nil, fmt.Errorf("dial proxy: %w", err)
		}
		if strings.EqualFold(d.proxyURL.Scheme, "https") {
			tlsProxyConn := tls.Client(proxyConn, &tls.Config{
				ServerName: d.proxyURL.Hostname(),
				MinVersion: tls.VersionTLS12,
			})
			if err := tlsProxyConn.HandshakeContext(ctx); err != nil {
				proxyConn.Close()
				return nil, fmt.Errorf("TLS handshake with proxy: %w", err)
			}
			proxyConn = tlsProxyConn
		}

		deadline, hasDeadline := ctx.Deadline()
		if hasDeadline {
			_ = proxyConn.SetDeadline(deadline)
		}

		connectReq := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", addr, addr)
		if d.proxyURL.User != nil {
			auth := d.proxyURL.User.Username()
			if pass, ok := d.proxyURL.User.Password(); ok {
				auth += ":" + pass
			}
			connectReq += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(auth)) + "\r\n"
		}
		connectReq += "\r\n"

		if _, err := proxyConn.Write([]byte(connectReq)); err != nil {
			proxyConn.Close()
			return nil, fmt.Errorf("write CONNECT: %w", err)
		}

		br := bufio.NewReader(proxyConn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			proxyConn.Close()
			return nil, fmt.Errorf("read CONNECT response: %w", err)
		}
		resp.Body.Close()
		if hasDeadline {
			_ = proxyConn.SetDeadline(time.Time{})
		}

		if resp.StatusCode != http.StatusOK {
			proxyConn.Close()
			return nil, fmt.Errorf("CONNECT failed: %s", resp.Status)
		}

		rawConn = proxyConn
	} else {
		rawConn, err = d.dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
	}

	uCfg := &utls.Config{
		ServerName:         host,
		InsecureSkipVerify: false,
		ClientSessionCache: nil,
	}
	if baseCfg := d.tlsConfig(); baseCfg != nil {
		if baseCfg.ServerName != "" {
			uCfg.ServerName = baseCfg.ServerName
		}
		uCfg.RootCAs = baseCfg.RootCAs
		uCfg.InsecureSkipVerify = baseCfg.InsecureSkipVerify
		uCfg.VerifyPeerCertificate = baseCfg.VerifyPeerCertificate
		uCfg.Time = baseCfg.Time
		if baseCfg.VerifyConnection != nil {
			verifyConn := baseCfg.VerifyConnection
			uCfg.VerifyConnection = func(cs utls.ConnectionState) error {
				return verifyConn(toStdTLSConnectionState(cs))
			}
		}
	}

	uConn := utls.UClient(rawConn, uCfg, utls.HelloCustom)
	if err := uConn.ApplyPreset(spec); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("apply preset: %w", err)
	}

	hsCtx := ctx
	var cancel context.CancelFunc
	if timeout := d.handshakeTimeout(); timeout > 0 {
		hsCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := uConn.HandshakeContext(hsCtx); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("TLS handshake: %w", err)
	}

	return &rustlsConn{UConn: uConn}, nil
}

type pendingH1Conn struct {
	conn  net.Conn
	timer *time.Timer
}

// rustlsHTTPSRoundTripper is registered on an *http.Transport via
// RegisterProtocol("https", ...) as a single-exported-field struct whose field
// implements CloseIdleConnections(). net/http.Transport discovers that field
// via reflection (same hook as golang.org/x/net/http2's noDialH2RoundTripper)
// so Transport.CloseIdleConnections closes the private HTTP/2 pool too.
type rustlsHTTPSRoundTripper struct {
	Tr *rustlsHTTPSProtocol
}

func (r rustlsHTTPSRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return r.Tr.RoundTrip(req)
}

type rustlsHTTPSProtocol struct {
	owner    *http.Transport
	h2Dialer *rustlsDialer
	h1Dialer *rustlsDialer
	h2       *http2.Transport

	mu        sync.Mutex
	h1Only    map[string]time.Time
	pendingH1 map[string][]*pendingH1Conn
}

func newRustlsHTTPSProtocol(owner *http.Transport, proxyURL *url.URL) *rustlsHTTPSProtocol {
	p := &rustlsHTTPSProtocol{
		owner:    owner,
		h2Dialer: newRustlsDialerForTransport(owner, proxyURL, rustlsSpec),
		h1Dialer: newRustlsDialerForTransport(owner, proxyURL, rustlsHTTP1Spec),
	}
	h2 := &http2.Transport{
		DialTLSContext:     p.dialForH2,
		DisableCompression: owner.DisableCompression,
		IdleConnTimeout:    owner.IdleConnTimeout,
	}
	if limit := owner.MaxResponseHeaderBytes; limit > 0 {
		const h2max = 1<<32 - 1
		if limit >= h2max {
			h2.MaxHeaderListSize = h2max
		} else {
			h2.MaxHeaderListSize = uint32(limit)
		}
	}
	p.h2 = h2
	return p
}

// rustlsBodyGuard prevents golang.org/x/net/http2 from closing the caller's
// req.Body when dialing discovers an HTTP/1.1-only server and hands control
// back to net/http.Transport via http.ErrSkipAltProtocol. Go 1.27 tracks
// alt-protocol Close calls and rejects non-rewindable bodies if Close ran.
type rustlsBodyGuard struct {
	body       io.ReadCloser
	mu         sync.Mutex
	allowClose bool
	deferred   bool
	closed     bool
}

func (g *rustlsBodyGuard) Read(p []byte) (int, error) {
	return g.body.Read(p)
}

func (g *rustlsBodyGuard) Close() error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	if !g.allowClose {
		g.deferred = true
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	g.mu.Unlock()
	return g.body.Close()
}

func (g *rustlsBodyGuard) release(closeNow bool) {
	g.mu.Lock()
	g.allowClose = true
	shouldClose := !g.closed && (closeNow || g.deferred)
	if shouldClose {
		g.closed = true
	}
	g.mu.Unlock()
	if shouldClose {
		_ = g.body.Close()
	}
}

func (p *rustlsHTTPSProtocol) RoundTrip(req *http.Request) (*http.Response, error) {
	key := canonicalHTTPSAddr(req.URL.Host)
	if p.isKnownHTTP1(key) {
		return nil, http.ErrSkipAltProtocol
	}
	h2Req := req
	var guard *rustlsBodyGuard
	if (p.owner != nil && p.owner.DisableKeepAlives && !req.Close) || (req.Body != nil && req.Body != http.NoBody) {
		cp := *req
		if p.owner != nil && p.owner.DisableKeepAlives && !cp.Close {
			cp.Close = true
		}
		if cp.Body != nil && cp.Body != http.NoBody {
			guard = &rustlsBodyGuard{body: cp.Body}
			cp.Body = guard
		}
		h2Req = &cp
	}
	resp, err := p.h2.RoundTrip(h2Req)
	if errors.Is(err, errRustlsNegotiatedHTTP1) {
		return nil, http.ErrSkipAltProtocol
	}
	if guard != nil {
		guard.release(err != nil)
	} else if err != nil && req.Body != nil {
		_ = req.Body.Close()
	}
	return resp, err
}

func (p *rustlsHTTPSProtocol) dialForH2(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
	conn, err := p.h2Dialer.dialTLS(ctx, network, addr, rustlsSpec())
	if err != nil {
		return nil, err
	}
	if conn.ConnectionState().NegotiatedProtocol == "h2" {
		return conn, nil
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	key := canonicalHTTPSAddr(addr)
	p.markHTTP1(key)
	p.stashH1Conn(key, conn)
	return nil, errRustlsNegotiatedHTTP1
}

func (p *rustlsHTTPSProtocol) dialHTTP1TLS(ctx context.Context, network, addr string) (net.Conn, error) {
	if conn := p.popH1Conn(canonicalHTTPSAddr(addr)); conn != nil {
		return conn, nil
	}
	return p.h1Dialer.DialTLSContext(ctx, network, addr)
}

func (p *rustlsHTTPSProtocol) isKnownHTTP1(key string) bool {
	p.mu.Lock()
	expiresAt, ok := p.h1Only[key]
	if ok && time.Now().After(expiresAt) {
		delete(p.h1Only, key)
		ok = false
	}
	p.mu.Unlock()
	return ok
}

func (p *rustlsHTTPSProtocol) markHTTP1(key string) {
	p.mu.Lock()
	if p.h1Only == nil {
		p.h1Only = make(map[string]time.Time)
	}
	p.h1Only[key] = time.Now().Add(rustlsH1CacheTTL)
	p.mu.Unlock()
}

func (p *rustlsHTTPSProtocol) stashH1Conn(key string, conn net.Conn) {
	entry := &pendingH1Conn{conn: conn}
	p.mu.Lock()
	if p.pendingH1 == nil {
		p.pendingH1 = make(map[string][]*pendingH1Conn)
	}
	entry.timer = time.AfterFunc(rustlsPendingH1Timeout, func() {
		p.expirePendingH1(key, entry)
	})
	p.pendingH1[key] = append(p.pendingH1[key], entry)
	p.mu.Unlock()
}

func (p *rustlsHTTPSProtocol) expirePendingH1(key string, target *pendingH1Conn) {
	var toClose net.Conn
	p.mu.Lock()
	list := p.pendingH1[key]
	for i, entry := range list {
		if entry == target {
			list = append(list[:i], list[i+1:]...)
			if len(list) == 0 {
				delete(p.pendingH1, key)
			} else {
				p.pendingH1[key] = list
			}
			toClose = entry.conn
			break
		}
	}
	p.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

func (p *rustlsHTTPSProtocol) popH1Conn(key string) net.Conn {
	p.mu.Lock()
	list := p.pendingH1[key]
	if len(list) == 0 {
		p.mu.Unlock()
		return nil
	}
	entry := list[0]
	if len(list) == 1 {
		delete(p.pendingH1, key)
	} else {
		p.pendingH1[key] = list[1:]
	}
	p.mu.Unlock()
	entry.timer.Stop()
	return entry.conn
}

func (p *rustlsHTTPSProtocol) CloseIdleConnections() {
	p.h2.CloseIdleConnections()
	var toClose []net.Conn
	p.mu.Lock()
	for _, list := range p.pendingH1 {
		for _, entry := range list {
			entry.timer.Stop()
			toClose = append(toClose, entry.conn)
		}
	}
	clear(p.pendingH1)
	clear(p.h1Only)
	p.mu.Unlock()
	for _, conn := range toClose {
		_ = conn.Close()
	}
}

type rustlsTransportMeta struct {
	proxyURL *url.URL
}

var (
	rustlsRegistryMu sync.Mutex
	rustlsRegistry   = make(map[weak.Pointer[http.Transport]]rustlsTransportMeta)

	rustlsH2FallbackDialPC = reflect.ValueOf(((*rustlsHTTPSProtocol)(nil)).dialHTTP1TLS).Pointer()
	rustlsH1DialPC         = reflect.ValueOf(((*rustlsDialer)(nil)).DialTLSContext).Pointer()
)

func registerRustlsTransport(tr *http.Transport, proxyURL *url.URL) {
	if tr == nil {
		return
	}
	wp := weak.Make(tr)
	meta := rustlsTransportMeta{proxyURL: cloneURL(proxyURL)}
	rustlsRegistryMu.Lock()
	_, existed := rustlsRegistry[wp]
	rustlsRegistry[wp] = meta
	rustlsRegistryMu.Unlock()
	if !existed {
		runtime.AddCleanup(tr, unregisterRustlsTransport, wp)
	}
}

func unregisterRustlsTransport(wp weak.Pointer[http.Transport]) {
	rustlsRegistryMu.Lock()
	delete(rustlsRegistry, wp)
	rustlsRegistryMu.Unlock()
}

func isRustlsDialTLSFunc(fn func(context.Context, string, string) (net.Conn, error)) bool {
	if fn == nil {
		return false
	}
	pc := reflect.ValueOf(fn).Pointer()
	return pc == rustlsH2FallbackDialPC || pc == rustlsH1DialPC
}

func lookupRustlsTransport(tr *http.Transport) (rustlsTransportMeta, bool) {
	if tr == nil {
		return rustlsTransportMeta{}, false
	}
	wp := weak.Make(tr)
	rustlsRegistryMu.Lock()
	meta, ok := rustlsRegistry[wp]
	rustlsRegistryMu.Unlock()
	if ok {
		return rustlsTransportMeta{proxyURL: cloneURL(meta.proxyURL)}, true
	}
	if isRustlsDialTLSFunc(tr.DialTLSContext) {
		return rustlsTransportMeta{proxyURL: getCodexProxyURL()}, true
	}
	return rustlsTransportMeta{}, false
}

func configureRustlsTransport(tr *http.Transport, proxyURL *url.URL) {
	proto := newRustlsHTTPSProtocol(tr, proxyURL)
	tr.DialTLSContext = proto.dialHTTP1TLS
	tr.RegisterProtocol("https", rustlsHTTPSRoundTripper{Tr: proto})
	registerRustlsTransport(tr, proxyURL)
}

func configureRustlsHTTP1Transport(tr *http.Transport, proxyURL *url.URL) {
	dialer := newRustlsDialerForTransport(tr, proxyURL, rustlsHTTP1Spec)
	tr.DialTLSContext = dialer.DialTLSContext
	registerRustlsTransport(tr, proxyURL)
}

// NewRustls creates an http.Transport with rustls-like TLS fingerprint and
// HTTP/2 + HTTP/1.1 ALPN negotiation.
func NewRustls() *http.Transport {
	return createRustlsTransport(getCodexProxyURL())
}

// createRustlsTransport creates an http.Transport with rustls-like TLS fingerprint.
func createRustlsTransport(proxyURL *url.URL) *http.Transport {
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0,
		ExpectContinueTimeout: 5 * time.Second,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   50,
		ForceAttemptHTTP2:     true,
	}
	configureRustlsTransport(tr, proxyURL)
	return tr
}

// RustlsHybrid uses rustls fingerprint for chatgpt.com, standard for others.
type RustlsHybrid struct {
	rustls   *http.Transport
	standard http.RoundTripper
	mu       sync.Mutex
}

func NewRustlsHybrid(standard http.RoundTripper) *RustlsHybrid {
	return &RustlsHybrid{
		rustls:   createRustlsTransport(getCodexProxyURL()),
		standard: standard,
	}
}

func (h *RustlsHybrid) RoundTrip(req *http.Request) (*http.Response, error) {
	host := strings.ToLower(req.URL.Hostname())
	if host == "" {
		host = strings.ToLower(req.URL.Host)
	}
	if host == "chatgpt.com" || strings.HasSuffix(host, ".chatgpt.com") || host == "auth.openai.com" {
		return h.rustls.RoundTrip(req)
	}
	return h.standard.RoundTrip(req)
}

func (h *RustlsHybrid) CloseIdleConnections() {
	if h == nil {
		return
	}
	if h.rustls != nil {
		h.rustls.CloseIdleConnections()
	}
	if closer, ok := h.standard.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

var _ http.RoundTripper = (*RustlsHybrid)(nil)
