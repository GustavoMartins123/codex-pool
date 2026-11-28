package httpwire

import "io"

// LimitedWriter forwards at most N bytes to W and silently discards the
// rest, always reporting the full length so a TeeReader keeps reading.
type LimitedWriter struct {
	W io.Writer
	N int64
}

func (lw *LimitedWriter) Write(p []byte) (int, error) {
	if lw.N <= 0 {
		return len(p), nil
	}
	if int64(len(p)) > lw.N {
		p = p[:lw.N]
	}
	n, err := lw.W.Write(p)
	lw.N -= int64(n)
	return len(p), err
}
