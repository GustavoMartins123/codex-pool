package requestlog

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
)

func TestRequestIDRoundTripsThroughContext(t *testing.T) {
	if got := RequestID(context.Background()); got != "" {
		t.Fatalf("empty context request ID = %q", got)
	}
	ctx := WithRequestID(context.Background(), "req-1")
	if got := RequestID(ctx); got != "req-1" {
		t.Fatalf("request ID = %q, want req-1", got)
	}
}

func TestNewLoggerAddsRequestIDAndFollowsTheStandardLogger(t *testing.T) {
	logger := NewLogger()

	// The logger is built before the standard logger is redirected, and its
	// records still reach the new destination.
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })

	logger.InfoContext(WithRequestID(context.Background(), "req-7"), "usage fetch", "account", "codex-1")
	logger.With("component", "poller").Info("poll skipped")

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %q, want 2", lines)
	}
	if !strings.Contains(lines[0], `msg="usage fetch"`) || !strings.Contains(lines[0], "account=codex-1") || !strings.Contains(lines[0], "request_id=req-7") {
		t.Fatalf("first record = %q", lines[0])
	}
	if strings.Contains(lines[1], "request_id") || !strings.Contains(lines[1], "component=poller") {
		t.Fatalf("second record = %q", lines[1])
	}
}

func TestNewLoggerRedactsCredentials(t *testing.T) {
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })

	NewLogger().Info("refresh failed", "error", `{"refresh_token":"secret-refresh-value"}`)
	if strings.Contains(out.String(), "secret-refresh-value") {
		t.Fatalf("credential leaked: %q", out.String())
	}
}
