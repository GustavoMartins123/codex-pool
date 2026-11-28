package sse

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// IdleTimeoutReader wraps an io.ReadCloser and returns an error if no data
// is received for longer than the configured idle timeout. This prevents
// zombie SSE connections where the upstream stops sending data but never
// closes the TCP connection.
type IdleTimeoutReader struct {
	rc        io.ReadCloser
	timeout   time.Duration
	timer     *time.Timer
	done      chan struct{}
	cancel    func() // cancel the request context
	timedOut  atomic.Bool
	closeOnce sync.Once
}

func NewIdleTimeoutReader(rc io.ReadCloser, timeout time.Duration, cancel func()) *IdleTimeoutReader {
	r := &IdleTimeoutReader{
		rc:      rc,
		timeout: timeout,
		timer:   time.NewTimer(timeout),
		done:    make(chan struct{}),
		cancel:  cancel,
	}
	go r.watchdog()
	return r
}

func (r *IdleTimeoutReader) watchdog() {
	select {
	case <-r.timer.C:
		// Idle timeout expired - cancel the request context which will
		// cause the Read to return with a context error.
		r.timedOut.Store(true)
		if r.cancel != nil {
			r.cancel()
		}
	case <-r.done:
		r.timer.Stop()
	}
}

func (r *IdleTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 {
		// Got data - reset the idle timer
		r.timer.Reset(r.timeout)
	}
	if err != nil {
		// Wrap context.Canceled with a more descriptive message when our idle timer fired
		if r.timedOut.Load() && (err.Error() == "context canceled" || err.Error() == "context deadline exceeded") {
			return n, fmt.Errorf("SSE stream idle for %v, closing", r.timeout)
		}
	}
	return n, err
}

func (r *IdleTimeoutReader) Close() error {
	r.closeOnce.Do(func() {
		close(r.done)
		r.timer.Stop()
	})
	return r.rc.Close()
}
