package main

import (
	"bytes"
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
