package sse

import (
	"io"
	"net/http"
	"sync"
	"time"
)

// FlushWriter forwards writes to W and flushes them through F, batching
// flushes to at most one per FlushInterval when the interval is positive.
type FlushWriter struct {
	W             http.ResponseWriter
	F             http.Flusher
	FlushInterval time.Duration

	mu        sync.Mutex
	lastFlush time.Time
	pending   bool
	stopped   bool
	err       error
	timer     *time.Timer
	done      chan struct{}
	exited    chan struct{}
}

func (fw *FlushWriter) Write(p []byte) (int, error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if fw.err != nil {
		return 0, fw.err
	}
	if fw.stopped {
		return 0, io.ErrClosedPipe
	}

	n, err := fw.W.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		fw.err = err
		return n, err
	}
	if n == 0 {
		return n, nil
	}

	wasPending := fw.pending
	fw.pending = true
	if fw.FlushInterval <= 0 || fw.lastFlush.IsZero() {
		return n, fw.flushLocked()
	}
	remaining := fw.FlushInterval - time.Since(fw.lastFlush)
	if remaining <= 0 {
		return n, fw.flushLocked()
	}
	// Anchor the deadline to the last flush, not each new token.
	if !wasPending {
		if fw.timer == nil {
			fw.timer = time.NewTimer(remaining)
			fw.done = make(chan struct{})
			fw.exited = make(chan struct{})
			go fw.run()
		} else {
			fw.timer.Reset(remaining)
		}
	}
	return n, nil
}

func (fw *FlushWriter) run() {
	defer close(fw.exited)
	for {
		select {
		case <-fw.done:
			return
		case <-fw.timer.C:
			fw.mu.Lock()
			if !fw.stopped {
				fw.flushLocked()
			}
			fw.mu.Unlock()
		}
	}
}

// flush shares the response lock with writes and the deadline timer.
func (fw *FlushWriter) flush() error {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if fw.stopped {
		if fw.err != nil {
			return fw.err
		}
		return io.ErrClosedPipe
	}
	return fw.flushLocked()
}

func (fw *FlushWriter) flushLocked() error {
	if fw.timer != nil {
		fw.timer.Stop()
	}
	if fw.err != nil || !fw.pending {
		return fw.err
	}
	fw.pending = false
	fw.err = flushHTTP(fw.F)
	if fw.FlushInterval > 0 {
		fw.lastFlush = time.Now()
	}
	return fw.err
}

func flushHTTP(f http.Flusher) error {
	if f, ok := f.(interface{ FlushError() error }); ok {
		return f.FlushError()
	}
	if f != nil {
		f.Flush()
	}
	return nil
}

// Stop drains pending bytes and joins the timer before the handler can return.
func (fw *FlushWriter) Stop() error {
	fw.mu.Lock()
	if !fw.stopped {
		fw.stopped = true
		fw.flushLocked()
		if fw.done != nil {
			close(fw.done)
		}
	}
	err, exited := fw.err, fw.exited
	fw.mu.Unlock()
	if exited != nil {
		<-exited
	}
	return err
}
