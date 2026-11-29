package requesttimeout

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientOrDefaultTimeoutDoesNotClampStreams(t *testing.T) {
	t.Parallel()

	streamReq := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	streamReq.Header.Set("X-Stainless-Timeout", "60")
	streamBody := []byte(`{"stream":true}`)
	if got := FromBody(streamReq, 10*time.Second, 0, streamBody); got != 0 {
		t.Fatalf("stream timeout = %v, want no timeout", got)
	}
	if got := FromBody(streamReq, 10*time.Second, 15*time.Minute, streamBody); got != 15*time.Minute {
		t.Fatalf("configured stream timeout = %v, want 15m", got)
	}

	imageReq := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	imageReq.Header.Set("X-Stainless-Timeout", "120")
	imageBody := []byte(`{"tools":[{"type":"image_generation"}]}`)
	if got := FromBody(imageReq, 10*time.Second, 0, imageBody); got != 5*time.Minute {
		t.Fatalf("image timeout = %v, want 5m", got)
	}

	plainReq := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	plainReq.Header.Set("X-Stainless-Timeout", "60")
	if got := FromBody(plainReq, 10*time.Second, 0, []byte(`{"stream":false}`)); got != time.Minute {
		t.Fatalf("plain timeout = %v, want 1m", got)
	}
}

// TestSecurityUnboundedStainlessTimeout demonstrates that clients supplying an
// arbitrarily large X-Stainless-Timeout are clamped to 10 minutes to prevent resource exhaustion.
func TestSecurityUnboundedStainlessTimeout(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	// Attacker requests 86400 seconds (24 hours) timeout
	req.Header.Set("X-Stainless-Timeout", "86400")

	configuredReqTimeout := 30 * time.Second
	configuredStreamTimeout := 5 * time.Minute

	timeout := For(req, configuredReqTimeout, configuredStreamTimeout, Intent{})
	const expectedCap = 10 * time.Minute
	if timeout != expectedCap {
		t.Fatalf("expected X-Stainless-Timeout to be clamped to %v, got %v", expectedCap, timeout)
	}
}
