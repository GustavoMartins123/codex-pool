package main

import (
	"net/http"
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
