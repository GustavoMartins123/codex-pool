package main

import (
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeWebSocketCloser struct {
	mu     sync.Mutex
	code   websocket.StatusCode
	reason string
	closed chan struct{}
}

func newFakeWebSocketCloser() *fakeWebSocketCloser {
	return &fakeWebSocketCloser{closed: make(chan struct{}, 1)}
}

func (f *fakeWebSocketCloser) Close(code websocket.StatusCode, reason string) error {
	f.mu.Lock()
	f.code = code
	f.reason = reason
	f.mu.Unlock()
	select {
	case f.closed <- struct{}{}:
	default:
	}
	return nil
}

func TestServeUntilShutdownForcesActiveSessionAfterGrace(t *testing.T) {
	h := &proxyHandler{}
	registry := h.webSocketRegistry()
	conn := newFakeWebSocketCloser()
	session := registry.Register(conn)
	session.SetActive(true)
	shutdown := make(chan struct{})
	close(shutdown)

	started := time.Now()
	err := serveUntilShutdown(&http.Server{Addr: "127.0.0.1:0", Handler: http.NewServeMux()}, h, shutdown, 25*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed < 20*time.Millisecond {
		t.Fatalf("shutdown forced active session before grace elapsed: %s", elapsed)
	}
	select {
	case <-conn.closed:
	case <-time.After(time.Second):
		t.Fatal("active websocket was not force-closed after shutdown grace")
	}
	registry.Unregister(session)
}

func reserveTestLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func waitForTestServer(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 20*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("server on %s did not start listening in time", addr)
}

func TestServeUntilShutdownDrainsActiveHTTPStreamWithoutWebSockets(t *testing.T) {
	addr := reserveTestLoopbackAddr(t)
	entered := make(chan struct{})
	release := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: first\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		close(entered)
		<-release
		_, _ = io.WriteString(w, "data: second\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	})

	h := &proxyHandler{}
	shutdown := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveUntilShutdown(&http.Server{Addr: addr, Handler: mux}, h, shutdown, 500*time.Millisecond)
	}()
	waitForTestServer(t, addr)

	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	type result struct {
		body string
		err  error
	}
	respCh := make(chan result, 1)
	go func() {
		resp, err := client.Get("http://" + addr + "/stream")
		if err != nil {
			respCh <- result{err: err}
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		respCh <- result{body: string(raw), err: err}
	}()

	<-entered
	close(shutdown)

	// Without waiting for srv.Shutdown, the old code closed the server in 0ms
	// whenever no websockets were registered, cutting off active SSE streams.
	select {
	case err := <-done:
		t.Fatalf("shutdown returned before active HTTP stream finished: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(release)

	res := <-respCh
	if res.err != nil {
		t.Fatalf("active HTTP stream failed during shutdown drain: %v", res.err)
	}
	if !strings.Contains(res.body, "data: first") || !strings.Contains(res.body, "data: second") {
		t.Fatalf("stream truncated during shutdown drain: %q", res.body)
	}
	if err := <-done; err != nil {
		t.Fatalf("serveUntilShutdown returned error: %v", err)
	}
}

func TestServeUntilShutdownClosesStalledHTTPRequestAfterGrace(t *testing.T) {
	addr := reserveTestLoopbackAddr(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	mux := http.NewServeMux()
	mux.HandleFunc("/stall", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(entered)
		<-release
	})

	h := &proxyHandler{}
	shutdown := make(chan struct{})
	done := make(chan error, 1)
	grace := 40 * time.Millisecond
	go func() {
		done <- serveUntilShutdown(&http.Server{Addr: addr, Handler: mux}, h, shutdown, grace)
	}()
	waitForTestServer(t, addr)

	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	readErrCh := make(chan error, 1)
	go func() {
		resp, err := client.Get("http://" + addr + "/stall")
		if err != nil {
			readErrCh <- err
			return
		}
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
		readErrCh <- err
	}()

	<-entered
	started := time.Now()
	close(shutdown)

	if err := <-done; err != nil {
		t.Fatalf("serveUntilShutdown returned error after grace expiry: %v", err)
	}
	if elapsed := time.Since(started); elapsed < grace-10*time.Millisecond {
		t.Fatalf("stalled HTTP request was closed before grace elapsed: %s", elapsed)
	}
	select {
	case <-readErrCh:
	case <-time.After(time.Second):
		t.Fatal("stalled HTTP client connection did not terminate after server close")
	}
}
