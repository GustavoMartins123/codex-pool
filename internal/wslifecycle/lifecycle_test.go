package wslifecycle

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type fakeWebSocketPinger struct {
	err    error
	called chan struct{}
}

func (f *fakeWebSocketPinger) Ping(context.Context) error {
	select {
	case f.called <- struct{}{}:
	default:
	}
	return f.err
}

func TestWebSocketHeartbeatReportsPingFailure(t *testing.T) {
	want := errors.New("ping failed")
	pinger := &fakeWebSocketPinger{err: want, called: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh, stop := StartHeartbeat(ctx, pinger, time.Millisecond, "upstream")
	defer stop()
	select {
	case err := <-errCh:
		if !errors.Is(err, want) {
			t.Fatalf("heartbeat error = %v, want %v", err, want)
		}
	case <-time.After(time.Second):
		t.Fatal("heartbeat failure was not reported")
	}
}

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

func TestWebSocketDrainClosesIdleAndWaitsForActiveTurn(t *testing.T) {
	registry := NewRegistry()
	idleConn := newFakeWebSocketCloser()
	activeConn := newFakeWebSocketCloser()
	idle := registry.Register(idleConn)
	active := registry.Register(activeConn)
	active.SetActive(true)

	registry.BeginDrain()
	select {
	case <-idleConn.closed:
	case <-time.After(time.Second):
		t.Fatal("idle websocket was not closed for restart")
	}
	select {
	case <-activeConn.closed:
		t.Fatal("active websocket closed before its turn completed")
	case <-time.After(20 * time.Millisecond):
	}

	registry.Unregister(idle)
	active.SetActive(false)
	select {
	case <-activeConn.closed:
	case <-time.After(time.Second):
		t.Fatal("active websocket was not closed after its turn completed")
	}
	registry.Unregister(active)

	waitCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !registry.Wait(waitCtx) {
		t.Fatal("websocket registry did not finish draining")
	}
	if idleConn.code != websocket.StatusServiceRestart || activeConn.code != websocket.StatusServiceRestart {
		t.Fatalf("restart close codes = idle %d active %d, want 1012", idleConn.code, activeConn.code)
	}
}
