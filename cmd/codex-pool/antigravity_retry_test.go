package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAntigravityStreamRequestUsesGzipEncoding(t *testing.T) {
	daily, _ := url.Parse("https://daily.example")
	production, _ := url.Parse("https://prod.example")
	var gotEncoding string
	var gotBody []byte
	handler := &proxyHandler{transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		gotEncoding = request.Header.Get("Content-Encoding")
		gotBody, _ = io.ReadAll(request.Body)
		return antigravityTestResponse(http.StatusOK, `{"response":{}}`), nil
	})}
	response, err := handler.doAntigravityRequest(context.Background(), nil, &Account{AccessToken: "token"}, NewAntigravityProvider(daily, production), antigravityPreparedRequest{
		Body:      []byte(`{"hello":"world"}`),
		Operation: "streamGenerateContent",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if gotEncoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", gotEncoding)
	}
	reader, err := gzip.NewReader(bytes.NewReader(gotBody))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(decoded, &got); err != nil {
		t.Fatal(err)
	}
	if got["hello"] != "world" {
		t.Fatalf("decoded body = %s", decoded)
	}
}

func TestAntigravityRequestFallsBackToProductionAfterDailyRateLimit(t *testing.T) {
	daily, _ := url.Parse("https://daily.example")
	production, _ := url.Parse("https://prod.example")
	provider := NewAntigravityProvider(daily, production)
	var hosts []string
	handler := &proxyHandler{transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		hosts = append(hosts, request.URL.Host)
		status := http.StatusTooManyRequests
		body := `{"error":{"message":"rate limited"}}`
		if request.URL.Host == production.Host {
			status = http.StatusOK
			body = `{"ok":true}`
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})}

	response, err := handler.doAntigravityRequest(context.Background(), nil, &Account{AccessToken: "token"}, provider, antigravityPreparedRequest{Body: []byte(`{}`), Operation: "streamGenerateContent"})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	if len(hosts) != 2 || hosts[0] != daily.Host || hosts[1] != production.Host {
		t.Fatalf("hosts = %v, want daily then production", hosts)
	}
}

func TestAntigravityRefreshesBeforeTokenExpiry(t *testing.T) {
	antigravityFresh := &Account{Type: AccountTypeAntigravity, RefreshToken: "refresh", ExpiresAt: time.Now().Add(49 * time.Minute)}
	if accountNeedsRefresh(antigravityFresh) {
		t.Fatal("Antigravity token outside the 10-minute refresh headroom should not refresh")
	}

	antigravityDying := &Account{Type: AccountTypeAntigravity, RefreshToken: "refresh", ExpiresAt: time.Now().Add(9 * time.Minute)}
	if !accountNeedsRefresh(antigravityDying) {
		t.Fatal("Antigravity token inside the 10-minute refresh headroom should refresh")
	}

	codexDying := &Account{Type: AccountTypeCodex, RefreshToken: "refresh", ExpiresAt: time.Now().Add(49 * time.Minute)}
	if !accountNeedsRefresh(codexDying) {
		t.Fatal("Codex access token inside the 6-hour headroom should refresh")
	}

	codexLive := &Account{Type: AccountTypeCodex, RefreshToken: "refresh", ExpiresAt: time.Now().Add(9 * 24 * time.Hour)}
	if accountNeedsRefresh(codexLive) {
		t.Fatal("Codex access token with days of life left should not refresh")
	}
}

func TestRefreshAfterAuthFailureSkipsLiveCodex(t *testing.T) {
	refresher := (&proxyHandler{}).refresher()
	acc := &Account{
		Type:         AccountTypeCodex,
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().Add(9 * 24 * time.Hour),
		LastRefresh:  time.Now().Add(-24 * time.Hour),
	}
	err := refresher.refreshAfterAuthFailure(context.Background(), acc)
	if err == nil || !strings.Contains(err.Error(), "still live") {
		t.Fatalf("err = %v", err)
	}
	if acc.LastRefresh.IsZero() {
		t.Fatal("live Codex refresh must not clear LastRefresh")
	}
}

func TestAntigravityTransientRetryClassification(t *testing.T) {
	now := time.Now()
	instant := []byte(`{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.5s"}]}}`)
	delay, ok := antigravityInstantRetryDelay(instant, now)
	if !ok || delay < 1300*time.Millisecond || delay > 1400*time.Millisecond {
		t.Fatalf("instant retry = %s, %v", delay, ok)
	}
	long := []byte(`{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"5s"}]}}`)
	if _, ok := antigravityInstantRetryDelay(long, now); ok {
		t.Fatal("five-second rate limit should switch accounts")
	}
	if !antigravityShouldRetryNoCapacity(http.StatusServiceUnavailable, []byte(`{"error":{"message":"No capacity available for model gemini-3.1-flash-image on the server"}}`)) {
		t.Fatal("standard no-capacity response should retry")
	}
	if antigravityShouldRetryNoCapacity(http.StatusBadGateway, []byte(`{"error":{"message":"No capacity available"}}`)) {
		t.Fatal("no-capacity retry must be limited to 503")
	}
}
