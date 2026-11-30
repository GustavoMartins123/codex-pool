// Package requestlog carries the clock and logger used for proxy request logs.
package requestlog

import (
	"context"
	"log"
	"log/slog"
	"time"

	"codex-pool-proxy/internal/logredact"
)

type Runtime struct {
	Now    func() time.Time
	Logger *slog.Logger
}

func System() Runtime {
	return Runtime{
		Now:    time.Now,
		Logger: slog.New(logredact.NewTextHandler(log.Writer())),
	}
}

func (rt Runtime) LogRequest(ctx context.Context, requestID, message string, attrs ...slog.Attr) {
	handler := rt.Logger.Handler()
	if !handler.Enabled(ctx, slog.LevelInfo) {
		return
	}
	record := slog.NewRecord(rt.Now(), slog.LevelInfo, message, 0)
	record.AddAttrs(slog.String("request_id", requestID))
	record.AddAttrs(attrs...)
	_ = handler.Handle(ctx, record)
}

type requestIDKey struct{}

// WithRequestID returns a copy of ctx that carries the pool request ID.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// RequestID returns the pool request ID that ctx carries, or "".
func RequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	requestID, _ := ctx.Value(requestIDKey{}).(string)
	return requestID
}

// NewLogger returns a logger for redacted key=value records. It writes through
// the standard logger's output at the time of each record and adds the
// request_id that the record's context carries, when there is one.
func NewLogger() *slog.Logger {
	return slog.New(requestIDHandler{logredact.NewTextHandler(standardOutput{})})
}

// standardOutput writes to whatever the standard logger writes to when the
// record is written, so a redirected standard logger also receives records.
type standardOutput struct{}

func (standardOutput) Write(p []byte) (int, error) { return log.Writer().Write(p) }

type requestIDHandler struct{ slog.Handler }

func (h requestIDHandler) Handle(ctx context.Context, record slog.Record) error {
	if requestID := RequestID(ctx); requestID != "" {
		record = record.Clone()
		record.AddAttrs(slog.String("request_id", requestID))
	}
	return h.Handler.Handle(ctx, record)
}

func (h requestIDHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return requestIDHandler{h.Handler.WithAttrs(attrs)}
}

func (h requestIDHandler) WithGroup(name string) slog.Handler {
	return requestIDHandler{h.Handler.WithGroup(name)}
}
