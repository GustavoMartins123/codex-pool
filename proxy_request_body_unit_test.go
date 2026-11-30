package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/requestlog"
)

// spoolRequest builds a Responses request for path; a chunked one has no
// Content-Length.
func spoolRequest(path string, body []byte, chunked bool) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if chunked {
		r.ContentLength = -1
	}
	return r
}

// spool hands r to the disk spool as userID, starting from the Codex
// provider the path selects.
func (p *bodyProxy) spool(w http.ResponseWriter, r *http.Request, admission *policyAdmission, userID string) bool {
	codex := p.handler.registry.ForType(AccountTypeCodex)
	return p.handler.proxySpooledResponses(w, r, admission, codex, codex.UpstreamURL(r.URL.Path), "req", userID, "origin", requestlog.System())
}

func TestProxySpooledResponsesLeavesOtherBodies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		path     string
		body     []byte
		chunked  bool
		encoding string
	}{
		{"body within the memory limit", "/v1/responses", []byte(`{"model":"gpt-5.4","stream":true,"input":"hi"}`), false, ""},
		{"compressed body", "/v1/responses", largeResponsesBody("gpt-5.4", true), true, "gzip"},
		{"compaction", "/v1/responses/compact", largeResponsesBody("gpt-5.4", true), true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBodyProxy(t)
			r := spoolRequest(tc.path, tc.body, tc.chunked)
			if tc.encoding != "" {
				r.Header.Set("Content-Encoding", tc.encoding)
			}
			w := httptest.NewRecorder()
			if p.spool(w, r, nil, "spool-user") {
				t.Fatalf("the spool took the request: %d %s", w.Code, w.Body.String())
			}
			if w.Body.Len() != 0 {
				t.Fatalf("response written: %d %s", w.Code, w.Body.String())
			}
			// The body is left for the in-memory read.
			if rest, _ := io.ReadAll(r.Body); !bytes.Equal(rest, tc.body) {
				t.Fatalf("body has %d bytes left, want %d", len(rest), len(tc.body))
			}
			p.noUpstream()
		})
	}
}

func TestProxySpooledResponsesServesTheBody(t *testing.T) {
	for _, tc := range []struct {
		name     string
		model    string
		wantHost string
	}{
		{"Codex model", "gpt-5.6", "codex"},
		{"model routed away from Codex", "kimi-for-coding", "kimi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBodyProxy(t)
			userID := testPoolIdentity(t, p.handler, "spool-user")
			w := httptest.NewRecorder()
			if !p.spool(w, spoolRequest("/v1/responses", largeResponsesBody(tc.model, true), true), nil, userID) {
				t.Fatal("the spool left a large Responses body")
			}
			select {
			case call := <-p.bodies:
				if call.host != tc.wantHost || upstreamInput(t, call.decoded(t)) != largeText {
					t.Fatalf("upstream = %s with %d bytes", call.host, len(call.body))
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("no upstream request; response = %d %s", w.Code, w.Body.String())
			}
			// The upstream answer reaches the client.
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "test upstream") {
				t.Fatalf("response = %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestProxySpooledResponsesAnswersRejections(t *testing.T) {
	p := newBodyProxy(t)
	w := httptest.NewRecorder()
	if !p.spool(w, spoolRequest("/v1/responses", largeResponsesBody("gpt-5.4", false), true), nil, "spool-user") {
		t.Fatal("the spool left a large Responses body")
	}
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "require stream=true") {
		t.Fatalf("response = %d %s", w.Code, w.Body.String())
	}
	p.noUpstream()
}

func TestProxySpooledResponsesChecksThePolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   ClientPolicy
		model    string
		wantCode string
	}{
		{"model denied", ClientPolicy{Models: PolicySelector{Deny: []string{"gpt-5.4"}}}, "gpt-5.4", "policy_model_denied"},
		{"routed provider denied", ClientPolicy{Providers: PolicySelector{Deny: []string{"kimi"}}}, "kimi-for-coding", "policy_provider_denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBodyProxy(t)
			passport, client := testPolicyPassport(t)
			p.handler.passport = passport
			admission, err := passport.beginPolicyRequest("policy-user", client.ID, map[string]ClientPolicy{client.ID: tc.policy}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			defer admission.Release()
			w := httptest.NewRecorder()
			if !p.spool(w, spoolRequest("/v1/responses", largeResponsesBody(tc.model, true), true), admission, "policy-user") {
				t.Fatal("the spool left a large Responses body")
			}
			requireErrorCode(t, w.Code, w.Body.String(), http.StatusForbidden, tc.wantCode)
			p.noUpstream()
		})
	}
}

func bodyReader(cfg *config) *proxyHandler {
	return &proxyHandler{cfg: cfg, largeReplayBodies: make(chan struct{}, 1)}
}

func TestReadProxyBody(t *testing.T) {
	h := bodyReader(&config{maxInMemoryBodyBytes: 1024, logBodies: true, bodyLogLimit: 5})
	sent := []byte(`{"model":"gpt-5.4"}`)
	w := httptest.NewRecorder()
	body, sample, release, ok := h.readProxyBody(w, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(sent)))
	if !ok || release == nil || w.Body.Len() != 0 {
		t.Fatalf("ok = %v release = %v response = %d %s", ok, release != nil, w.Code, w.Body.String())
	}
	defer release()
	if !bytes.Equal(body, sent) || string(sample) != `{"mod` {
		t.Fatalf("body = %s sample = %s", body, sample)
	}
}

func TestReadProxyBodyDecodesTheContent(t *testing.T) {
	h := bodyReader(&config{maxInMemoryBodyBytes: 1024})
	sent := []byte(`{"model":"gpt-5.4"}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(gzipped(t, sent)))
	r.Header.Set("Content-Encoding", "gzip")
	r.Header.Set("Content-Length", "99")
	body, sample, release, ok := h.readProxyBody(httptest.NewRecorder(), r)
	if !ok {
		t.Fatal("the gzip body was refused")
	}
	defer release()
	if !bytes.Equal(body, sent) || sample != nil {
		t.Fatalf("body = %s sample = %s", body, sample)
	}
	if r.Header.Get("Content-Encoding") != "" || r.Header.Get("Content-Length") != "" || r.ContentLength != int64(len(sent)) {
		t.Fatalf("headers = %v content length = %d", r.Header, r.ContentLength)
	}
}

func TestReadProxyBodyAnswersFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       []byte
		encoding   string
		wantStatus int
		wantBody   string
	}{
		{"body above the limit", []byte(strings.Repeat("x", 2048)), "", http.StatusRequestEntityTooLarge, "request body exceeds replay buffer limit"},
		{"invalid gzip", []byte("not gzip"), "gzip", http.StatusBadRequest, "decode gzip request body"},
		{"decoded body above the limit", gzipped(t, []byte(strings.Repeat("x", 2048))), "gzip", http.StatusBadRequest, "decoded request body exceeds 1024 byte limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := bodyReader(&config{maxInMemoryBodyBytes: 1024})
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(tc.body))
			r.Header.Set("Content-Encoding", tc.encoding)
			// A body of unknown size takes the large-body slot.
			r.ContentLength = -1
			w := httptest.NewRecorder()
			if _, _, release, ok := h.readProxyBody(w, r); ok || release != nil {
				t.Fatalf("ok = %v release = %v", ok, release != nil)
			}
			if w.Code != tc.wantStatus || !strings.Contains(w.Body.String(), tc.wantBody) {
				t.Fatalf("response = %d %s", w.Code, w.Body.String())
			}
			if held := len(h.largeReplayBodies); held != 0 {
				t.Fatalf("large-body slots held = %d, want 0", held)
			}
		})
	}
}

func TestReadProxyBodyHoldsTheLargeBodySlot(t *testing.T) {
	h := bodyReader(&config{maxInMemoryBodyBytes: 1024})
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.4"}`))
	r.ContentLength = -1
	_, _, release, ok := h.readProxyBody(httptest.NewRecorder(), r)
	if !ok {
		t.Fatal("the body was refused")
	}
	if held := len(h.largeReplayBodies); held != 1 {
		t.Fatalf("large-body slots held = %d, want 1", held)
	}
	release()
	if held := len(h.largeReplayBodies); held != 0 {
		t.Fatalf("large-body slots held after release = %d, want 0", held)
	}
}

func TestReadProxyBodyWithoutAClient(t *testing.T) {
	h := bodyReader(&config{maxInMemoryBodyBytes: 1024})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	if _, _, release, ok := h.readProxyBody(w, r); ok || release != nil {
		t.Fatalf("ok = %v release = %v", ok, release != nil)
	}
	// Nothing is written: the client is gone.
	if w.Body.Len() != 0 {
		t.Fatalf("response = %d %s", w.Code, w.Body.String())
	}
}
