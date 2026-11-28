package sse

import (
	"fmt"
	"io"
)

// InterceptWriter wraps a writer and scans the SSE stream for token_count events.
// It passes all data through to the underlying writer while extracting token data inline.
//
// The optional OnEvent hook can divert the stream: returning drop=true
// causes the offending event's bytes to be withheld from the output;
// returning terminate=true tells the writer to stop forwarding any
// further upstream bytes (the writer's caller is responsible for
// emitting any synthetic terminal events directly to the wrapped
// writer afterwards). When OnEvent is set the writer buffers each
// event boundary before flushing, so a drop decision actually
// suppresses the bytes rather than chasing them after they're on the
// wire.
const InterceptMaxBufferedBytes = 64 * 1024

type InterceptWriter struct {
	W           io.Writer
	Callback    func(eventData []byte)
	OnEvent     func(eventData []byte) (drop bool, terminate bool)
	buf         []byte
	framer      Framer
	err         error
	terminated  bool
	lastDropped bool
}

func (sw *InterceptWriter) Write(p []byte) (int, error) {
	if sw.err != nil {
		return 0, sw.err
	}
	if sw.OnEvent == nil {
		// Legacy mode: write-through, then scan after the fact. This
		// matches the long-standing behavior used by every non-Codex
		// caller that just wants usage extraction.
		n, err := sw.W.Write(p)
		// Usage describes upstream work even when the client write fails.
		sw.buf = append(sw.buf, p...)
		sw.scanForEventsLegacy()
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		if err != nil {
			sw.err = err
		}
		return n, sw.err
	}

	// Suppression mode: buffer the bytes first, scan for full event
	// boundaries, and only forward the bytes the inspector approves.
	if sw.terminated {
		// We already decided to stop forwarding; pretend we wrote
		// everything so the upstream copy loop drains and ends
		// without back-pressure stalling the relay.
		return len(p), nil
	}
	sw.buf = append(sw.buf, p...)
	for {
		event, advance, ok := sw.takeNextEvent()
		if !ok {
			if len(sw.buf) > InterceptMaxBufferedBytes {
				sw.err = fmt.Errorf("SSE event exceeded %d bytes without a terminator", InterceptMaxBufferedBytes)
				sw.buf = nil
				return len(p), sw.err
			}
			break
		}
		eventBytes := append([]byte(nil), sw.buf[:advance]...)
		sw.buf = sw.buf[advance:]
		if event == nil {
			// Pseudo-event: the pairing LF of a CRLF terminator that
			// straddled two reads. Its bytes belong to the terminator of
			// the PREVIOUS event, so it inherits that event's drop
			// decision — otherwise suppression would leak a stray blank
			// line depending on how the stream happened to be segmented.
			if !sw.lastDropped {
				Write(sw.W, eventBytes, &sw.err)
				if sw.err != nil {
					return len(p), sw.err
				}
			}
			continue
		}
		drop, terminate := sw.invokeInspect(event)
		sw.lastDropped = drop
		if !drop {
			Write(sw.W, eventBytes, &sw.err)
			if sw.err != nil {
				return len(p), sw.err
			}
		}
		if terminate {
			sw.terminated = true
			sw.buf = nil
			return len(p), nil
		}
	}
	return len(p), nil
}

func (sw *InterceptWriter) takeNextEvent() (event []byte, advance int, ok bool) {
	return sw.framer.Next(sw.buf)
}

func (sw *InterceptWriter) invokeInspect(event []byte) (drop, terminate bool) {
	data := ExtractEventData(event)
	if len(data) == 0 {
		return false, false
	}
	if sw.Callback != nil {
		sw.Callback(data)
	}
	if sw.OnEvent != nil {
		drop, terminate = sw.OnEvent(data)
	}
	return drop, terminate
}

func (sw *InterceptWriter) scanForEventsLegacy() {
	for {
		event, advance, ok := sw.takeNextEvent()
		if !ok {
			return
		}
		sw.processEvent(event)
		sw.buf = sw.buf[advance:]
	}
}

func (sw *InterceptWriter) processEvent(event []byte) {
	if sw.Callback == nil {
		return
	}
	data := ExtractEventData(event)
	if len(data) > 0 {
		sw.Callback(data)
	}
}
