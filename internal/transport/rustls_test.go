package transport

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	utls "github.com/refraction-networking/utls"
)

func TestRustlsSpecMatchesModernRustlsProfile(t *testing.T) {
	httpSpec := rustlsSpec()
	h1Spec := rustlsHTTP1Spec()

	wantCiphers := []uint16{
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
	}

	for _, tc := range []struct {
		name     string
		spec     *utls.ClientHelloSpec
		wantALPN []string
	}{
		{name: "http", spec: httpSpec, wantALPN: []string{"h2", "http/1.1"}},
		{name: "http1", spec: h1Spec, wantALPN: []string{"http/1.1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.spec.TLSVersMin != utls.VersionTLS12 || tc.spec.TLSVersMax != utls.VersionTLS13 {
				t.Fatalf("TLS versions = [%#x..%#x], want [TLS1.2..TLS1.3]", tc.spec.TLSVersMin, tc.spec.TLSVersMax)
			}
			if !reflect.DeepEqual(tc.spec.CipherSuites, wantCiphers) {
				t.Fatalf("cipher suites mismatch:\n got %v\nwant %v", tc.spec.CipherSuites, wantCiphers)
			}

			var (
				gotVersions []uint16
				gotCurves   []utls.CurveID
				gotShares   []utls.CurveID
				gotSigs     []utls.SignatureScheme
				gotALPN     []string
				gotPSKModes []uint8
				hasSNI      bool
				hasStatus   bool
			)
			for _, ext := range tc.spec.Extensions {
				switch e := ext.(type) {
				case *utls.SupportedVersionsExtension:
					gotVersions = e.Versions
				case *utls.SupportedCurvesExtension:
					gotCurves = e.Curves
				case *utls.KeyShareExtension:
					for _, ks := range e.KeyShares {
						gotShares = append(gotShares, ks.Group)
					}
				case *utls.SignatureAlgorithmsExtension:
					gotSigs = e.SupportedSignatureAlgorithms
				case *utls.SNIExtension:
					hasSNI = true
				case *utls.StatusRequestExtension:
					hasStatus = true
				case *utls.ALPNExtension:
					gotALPN = e.AlpnProtocols
				case *utls.PSKKeyExchangeModesExtension:
					gotPSKModes = e.Modes
				}
			}

			if !reflect.DeepEqual(gotVersions, []uint16{utls.VersionTLS13, utls.VersionTLS12}) {
				t.Fatalf("supported_versions = %v, want [TLS1.3 TLS1.2]", gotVersions)
			}
			if !reflect.DeepEqual(gotCurves, []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384}) {
				t.Fatalf("supported_groups = %v, want [X25519 P256 P384]", gotCurves)
			}
			if !reflect.DeepEqual(gotShares, []utls.CurveID{utls.X25519}) {
				t.Fatalf("key_share = %v, want [X25519]", gotShares)
			}
			if len(gotSigs) == 0 {
				t.Fatal("missing signature_algorithms extension")
			}
			if !hasSNI {
				t.Fatal("missing SNI extension")
			}
			if !hasStatus {
				t.Fatal("missing status_request extension")
			}
			if !reflect.DeepEqual(gotALPN, tc.wantALPN) {
				t.Fatalf("ALPN = %v, want %v", gotALPN, tc.wantALPN)
			}
			if !reflect.DeepEqual(gotPSKModes, []uint8{utls.PskModeDHE}) {
				t.Fatalf("psk_key_exchange_modes = %v, want [PskModeDHE]", gotPSKModes)
			}
		})
	}
}

func TestNewRustlsNegotiatesHTTP2WithRealH2Server(t *testing.T) {
	var mu sync.Mutex
	var offeredALPN [][]string
	var offeredCurves [][]tls.CurveID
	var protos []int
	var remotes []string

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		protos = append(protos, r.ProtoMajor)
		remotes = append(remotes, r.RemoteAddr)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			offeredALPN = append(offeredALPN, append([]string(nil), hello.SupportedProtos...))
			offeredCurves = append(offeredCurves, append([]tls.CurveID(nil), hello.SupportedCurves...))
			mu.Unlock()
			return nil, nil
		},
	}
	server.StartTLS()
	defer server.Close()

	tr := NewRustls()
	tr.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr}
	for i, payload := range []string{"first", "second"} {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		gotBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read body %d: %v", i, err)
		}
		if string(gotBody) != payload {
			t.Fatalf("body %d = %q, want %q", i, gotBody, payload)
		}
		if resp.ProtoMajor != 2 {
			t.Fatalf("resp %d ProtoMajor = %d, want 2", i, resp.ProtoMajor)
		}
		if resp.TLS == nil || resp.TLS.NegotiatedProtocol != "h2" {
			t.Fatalf("resp %d TLS state = %+v, want NegotiatedProtocol=h2", i, resp.TLS)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(offeredALPN) != 1 {
		t.Fatalf("expected 1 TLS handshake (reused H2 conn), got %d", len(offeredALPN))
	}
	if !reflect.DeepEqual(offeredALPN[0], []string{"h2", "http/1.1"}) {
		t.Fatalf("ClientHello ALPN = %v, want [h2 http/1.1]", offeredALPN[0])
	}
	if !reflect.DeepEqual(offeredCurves[0], []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}) {
		t.Fatalf("ClientHello curves = %v, want [X25519 P256 P384]", offeredCurves[0])
	}
	if !reflect.DeepEqual(protos, []int{2, 2}) {
		t.Fatalf("server observed ProtoMajor = %v, want [2 2]", protos)
	}
	if len(remotes) != 2 || remotes[0] != remotes[1] {
		t.Fatalf("expected reused H2 TLS connection, got remotes %v", remotes)
	}
}

func TestNewRustlsFallsBackCleanlyToHTTP11Server(t *testing.T) {
	var mu sync.Mutex
	var offeredALPN [][]string
	var protos []int
	var remotes []string

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		protos = append(protos, r.ProtoMajor)
		remotes = append(remotes, r.RemoteAddr)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	server.EnableHTTP2 = false
	server.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			offeredALPN = append(offeredALPN, append([]string(nil), hello.SupportedProtos...))
			mu.Unlock()
			return nil, nil
		},
	}
	server.StartTLS()
	defer server.Close()

	tr := NewRustls()
	tr.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr}

	// First request uses a non-rewindable streaming body (io.Pipe, no GetBody)
	// to prove HTTP/1.1 fallback after ALPN negotiation does not touch or lose
	// the request body and reuses the already-handshaked TLS connection.
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, "streamed-http1-body")
		_ = pw.Close()
	}()
	req1, err := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", pr)
	if err != nil {
		t.Fatal(err)
	}
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatalf("first HTTP/1.1 fallback request failed: %v", err)
	}
	body1, err := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(body1) != "streamed-http1-body" || resp1.ProtoMajor != 1 {
		t.Fatalf("resp1 = proto %d body %q, want proto 1 body streamed-http1-body", resp1.ProtoMajor, body1)
	}

	// Second request should reuse the keep-alive HTTP/1.1 connection with no second handshake.
	resp2, err := client.Get(server.URL + "/v1/models")
	if err != nil {
		t.Fatalf("second HTTP/1.1 request failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if resp2.ProtoMajor != 1 {
		t.Fatalf("resp2 ProtoMajor = %d, want 1", resp2.ProtoMajor)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(offeredALPN) != 1 {
		t.Fatalf("expected exactly 1 TLS handshake (no double-dial on HTTP/1.1 fallback), got %d", len(offeredALPN))
	}
	if !reflect.DeepEqual(offeredALPN[0], []string{"h2", "http/1.1"}) {
		t.Fatalf("ClientHello ALPN = %v, want [h2 http/1.1]", offeredALPN[0])
	}
	if !reflect.DeepEqual(protos, []int{1, 1}) {
		t.Fatalf("server observed ProtoMajor = %v, want [1 1]", protos)
	}
	if len(remotes) != 2 || remotes[0] != remotes[1] {
		t.Fatalf("expected reused HTTP/1.1 TLS connection, got remotes %v", remotes)
	}
}

type trackingReadCloser struct {
	r      io.Reader
	mu     sync.Mutex
	read   bool
	closed bool
}

func (t *trackingReadCloser) Read(p []byte) (int, error) {
	t.mu.Lock()
	t.read = true
	t.mu.Unlock()
	return t.r.Read(p)
}

func (t *trackingReadCloser) Close() error {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	return nil
}

func TestRustlsHTTPSProtocolLeavesBodyUntouchedOnHTTP1Fallback(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = false
	server.StartTLS()
	defer server.Close()

	tr := NewRustls()
	tr.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer tr.CloseIdleConnections()

	proto := newRustlsHTTPSProtocol(tr, nil)
	defer proto.CloseIdleConnections()

	body := &trackingReadCloser{r: strings.NewReader("payload")}
	req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", body)
	if err != nil {
		t.Fatal(err)
	}
	req.GetBody = nil

	_, err = proto.RoundTrip(req)
	if !errors.Is(err, http.ErrSkipAltProtocol) {
		t.Fatalf("RoundTrip err = %v, want http.ErrSkipAltProtocol", err)
	}
	body.mu.Lock()
	wasRead, wasClosed := body.read, body.closed
	body.mu.Unlock()
	if wasRead || wasClosed {
		t.Fatalf("HTTP/1.1 fallback must leave req.Body untouched (read=%v closed=%v)", wasRead, wasClosed)
	}
}

func TestNewRustlsEnforcesStrictCertVerificationByDefault(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	strict := NewRustls()
	defer strict.CloseIdleConnections()
	resp, err := (&http.Client{Transport: strict}).Get(server.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected default NewRustls() to reject self-signed certificate")
	}

	insecure := NewRustls()
	insecure.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	defer insecure.CloseIdleConnections()
	resp, err = (&http.Client{Transport: insecure}).Get(server.URL)
	if err != nil {
		t.Fatalf("explicit InsecureSkipVerify failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("ProtoMajor = %d, want 2", resp.ProtoMajor)
	}
}

func TestNewRustlsCloseIdleConnectionsClosesH2Pool(t *testing.T) {
	var mu sync.Mutex
	var remotes []string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		remotes = append(remotes, r.RemoteAddr)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	tr := NewRustls()
	tr.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr}
	for i := range 2 {
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatalf("req %d: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	tr.CloseIdleConnections()

	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("req after CloseIdleConnections: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(remotes) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(remotes))
	}
	if remotes[0] != remotes[1] {
		t.Fatalf("expected initial H2 reuse, got %v", remotes[:2])
	}
	if remotes[2] == remotes[0] {
		t.Fatalf("CloseIdleConnections did not close the idle H2 connection: %v", remotes)
	}
}

func TestNewRustlsConcurrentRequestsCoalesceH2AndFallbackH1(t *testing.T) {
	for _, tc := range []struct {
		name      string
		enableH2  bool
		wantProto int
	}{
		{name: "h2", enableH2: true, wantProto: 2},
		{name: "http1", enableH2: false, wantProto: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handshakes atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			server.EnableHTTP2 = tc.enableH2
			server.TLS = &tls.Config{
				GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
					handshakes.Add(1)
					return nil, nil
				},
			}
			server.StartTLS()
			defer server.Close()

			tr := NewRustls()
			tr.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr}

			const n = 8
			var wg sync.WaitGroup
			errCh := make(chan error, n)
			protoCh := make(chan int, n)
			for range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					resp, err := client.Get(server.URL)
					if err != nil {
						errCh <- err
						return
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					protoCh <- resp.ProtoMajor
				}()
			}
			wg.Wait()
			close(errCh)
			close(protoCh)

			for err := range errCh {
				t.Fatalf("concurrent request failed: %v", err)
			}
			for proto := range protoCh {
				if proto != tc.wantProto {
					t.Fatalf("ProtoMajor = %d, want %d", proto, tc.wantProto)
				}
			}
			if tc.enableH2 && handshakes.Load() != 1 {
				t.Fatalf("expected 1 coalesced H2 handshake, got %d", handshakes.Load())
			}
		})
	}
}

func TestNewRustlsRespectsConnectProxy(t *testing.T) {
	var mu sync.Mutex
	var offeredALPN []string
	var protoMajor int

	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		protoMajor = r.ProtoMajor
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "via-proxy")
	}))
	upstream.EnableHTTP2 = true
	upstream.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			offeredALPN = append([]string(nil), hello.SupportedProtos...)
			mu.Unlock()
			return nil, nil
		},
	}
	upstream.StartTLS()
	defer upstream.Close()

	var proxyHits atomic.Int32
	var gotAuth atomic.Value
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()

	go func() {
		for {
			clientConn, err := proxyLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				proxyHits.Add(1)
				gotAuth.Store(req.Header.Get("Proxy-Authorization"))
				targetConn, err := net.Dial("tcp", req.Host)
				if err != nil {
					_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer targetConn.Close()
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					_, _ = io.Copy(targetConn, br)
				}()
				go func() {
					defer wg.Done()
					_, _ = io.Copy(c, targetConn)
				}()
				wg.Wait()
			}(clientConn)
		}
	}()

	t.Setenv("CODEX_PROXY_URL", "http://alice:secret@"+proxyLn.Addr().String())
	tr := NewRustls()
	tr.TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer tr.CloseIdleConnections()

	if tr.Proxy != nil {
		t.Fatal("rustls transport must keep Transport.Proxy nil and dial CONNECT itself")
	}

	resp, err := (&http.Client{Transport: tr}).Get(upstream.URL)
	if err != nil {
		t.Fatalf("proxied rustls request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if string(body) != "via-proxy" {
		t.Fatalf("body = %q, want via-proxy", body)
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("proxy CONNECT hits = %d, want 1", proxyHits.Load())
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret"))
	if got, _ := gotAuth.Load().(string); got != wantAuth {
		t.Fatalf("Proxy-Authorization = %q, want %q", got, wantAuth)
	}
	mu.Lock()
	defer mu.Unlock()
	if protoMajor != 2 {
		t.Fatalf("ProtoMajor = %d, want 2", protoMajor)
	}
	if !reflect.DeepEqual(offeredALPN, []string{"h2", "http/1.1"}) {
		t.Fatalf("ClientHello ALPN = %v, want [h2 http/1.1]", offeredALPN)
	}
}

func TestLookupRustlsTransportDoesNotMatchStandardOrBun(t *testing.T) {
	rustlsTr := NewRustls()
	if _, ok := lookupRustlsTransport(rustlsTr); !ok {
		t.Fatal("expected NewRustls() to be recognized as rustls transport")
	}
	if _, ok := lookupRustlsTransport(rustlsTr.Clone()); !ok {
		t.Fatal("expected NewRustls().Clone() to be recognized as rustls transport")
	}
	if _, ok := lookupRustlsTransport(NewBun()); ok {
		t.Fatal("NewBun() must not be misidentified as rustls transport")
	}
	if _, ok := lookupRustlsTransport(&http.Transport{}); ok {
		t.Fatal("standard http.Transport must not be misidentified as rustls transport")
	}
}
