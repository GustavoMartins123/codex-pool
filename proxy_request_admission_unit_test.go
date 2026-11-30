package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/clientip"
)

// admissionRequest builds a request carrying subject's pool credential and
// the caller authenticateProxyCaller would report for it.
func admissionRequest(t *testing.T, h *proxyHandler, method, path, subject string) (*http.Request, proxyCaller) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(admissionResponsesBody))
	r.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("test-secret", subject))
	if err := prepareTestPoolCredential(t, h, r); err != nil {
		t.Fatal(err)
	}
	userID, principalID, clientID, _, allowed := h.authorizePoolCredentialRequest(r)
	if !allowed {
		t.Fatal("fixture credential was not accepted")
	}
	return r, proxyCaller{userID: userID, principalID: principalID, clientID: clientID}
}

func TestAdmitProxyRequestHoldsUntilRelease(t *testing.T) {
	p := newAdmissionProxy(t)
	h := p.handler
	clientID := p.clientID("unit-admitted")
	p.setPolicies(map[string]ClientPolicy{clientID: {Routing: PolicyRouting{Profile: "fast"}, Priority: 20}})
	r, caller := admissionRequest(t, h, http.MethodPost, "/v1/responses", "unit-admitted")
	w := httptest.NewRecorder()
	admitted, admission, release, ok := h.admitProxyRequest(w, r, caller, trafficShadowIdentity{}, false)
	if !ok {
		t.Fatalf("not admitted: status = %d body = %s", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Fatalf("admission wrote a response: %s", w.Body.String())
	}
	if admission == nil || admission.readOnly || policyAdmissionFromRequest(admitted) != admission {
		t.Fatalf("admission = %+v, in context = %+v", admission, policyAdmissionFromRequest(admitted))
	}
	if state, _ := admitted.Context().Value(grantRequestContextKey{}).(*grantRequestState); state == nil {
		t.Fatal("admitted request carries no grant state")
	}
	if got := admitted.Header.Get("X-Pool-Routing"); got != "fast" {
		t.Fatalf("X-Pool-Routing = %q", got)
	}
	if got := admitted.Header.Get("X-Pool-Priority"); got != "20" {
		t.Fatalf("X-Pool-Priority = %q", got)
	}
	if active, _ := queueCounts(h.requestQueue); active != 1 {
		t.Fatalf("queue active = %d while admitted", active)
	}
	if held := policyInflight(h.passport, clientID); held != 1 {
		t.Fatalf("client policy inflight = %d while admitted", held)
	}
	release()
	if active, inflight := queueCounts(h.requestQueue); active != 0 || inflight != 0 {
		t.Fatalf("queue active=%d inflight=%d after release", active, inflight)
	}
	if held := policyInflight(h.passport, clientID); held != 0 {
		t.Fatalf("client policy inflight = %d after release", held)
	}
}

func TestAdmitProxyRequestShadowIsReadOnly(t *testing.T) {
	p := newAdmissionProxy(t)
	h := p.handler
	r, caller := admissionRequest(t, h, http.MethodPost, "/v1/responses", "unit-shadow")
	w := httptest.NewRecorder()
	_, admission, release, ok := h.admitProxyRequest(w, r, caller, trafficShadowIdentity{principal: caller.userID}, true)
	if !ok {
		t.Fatalf("shadow not admitted: status = %d body = %s", w.Code, w.Body.String())
	}
	defer release()
	if admission == nil || !admission.readOnly {
		t.Fatalf("shadow admission = %+v, want read-only", admission)
	}
	if held := policyInflight(h.passport, caller.clientID); held != 0 {
		t.Fatalf("shadow holds client policy inflight = %d", held)
	}
}

func TestAdmitProxyRequestAnswersAndReturnsWhatItTook(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		shadow             trafficShadowIdentity
		internalShadow     bool
		policy             *ClientPolicy
		wantStatus         int
		wantBody           string
	}{
		{name: "foreign traffic shadow", method: http.MethodPost, path: "/v1/responses", shadow: trafficShadowIdentity{principal: "someone-else"}, internalShadow: true, wantStatus: http.StatusForbidden, wantBody: "traffic shadow principal mismatch"},
		{name: "native context", method: http.MethodPost, path: "/v1/alpha/history/v2/unknown", wantStatus: http.StatusNotFound, wantBody: "Context operation not found."},
		{name: "pool models", method: http.MethodGet, path: "/api/pool/models", wantStatus: http.StatusOK, wantBody: `"schema_version"`},
		{name: "OpenAI models", method: http.MethodGet, path: "/v1/models", wantStatus: http.StatusOK, wantBody: `"object":"list"`},
		{name: "Gemini models", method: http.MethodGet, path: "/v1beta/models", wantStatus: http.StatusOK, wantBody: `"models"`},
		{name: "policy blocked", method: http.MethodPost, path: "/v1/responses", policy: &ClientPolicy{Limits: PolicyLimits{RequestsPerMinute: 1}}, wantStatus: http.StatusTooManyRequests, wantBody: `"code":"policy_rate_limit_exceeded"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newAdmissionProxy(t)
			h := p.handler
			if tc.policy != nil {
				p.setPolicies(map[string]ClientPolicy{p.clientID("unit-answered"): *tc.policy})
			}
			r, caller := admissionRequest(t, h, tc.method, tc.path, "unit-answered")
			if tc.policy != nil {
				// Spend the only request the policy allows this minute.
				spent, err := h.passport.beginPolicyRequest(caller.principalID, caller.clientID, h.cfg.hotClientPolicies(), time.Now())
				if err != nil {
					t.Fatal(err)
				}
				spent.Release()
			}
			w := httptest.NewRecorder()
			admitted, admission, release, ok := h.admitProxyRequest(w, r, caller, tc.shadow, tc.internalShadow)
			if ok || admitted != nil || admission != nil || release != nil {
				t.Fatalf("ok=%v request=%v admission=%v release=%v, want an answered request", ok, admitted != nil, admission, release != nil)
			}
			if w.Code != tc.wantStatus || !strings.Contains(w.Body.String(), tc.wantBody) {
				t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
			}
			if active, inflight := queueCounts(h.requestQueue); active != 0 || inflight != 0 {
				t.Fatalf("queue active=%d inflight=%d after answering", active, inflight)
			}
			if held := policyInflight(h.passport, caller.clientID); held != 0 {
				t.Fatalf("client policy inflight = %d after answering", held)
			}
		})
	}
}

// Every pool credential is checked against the Passport first, so only a
// direct call reaches a handler whose Passport is gone.
func TestAdmitProxyRequestWithoutPassport(t *testing.T) {
	h := &proxyHandler{cfg: &config{}, metrics: newMetrics(), requestQueue: newFairQueue()}
	r := httptest.NewRequest(http.MethodGet, "/v1/responses", nil).WithContext(context.Background())
	w := httptest.NewRecorder()
	_, _, _, ok := h.admitProxyRequest(w, r, proxyCaller{userID: "user", principalID: "user", clientID: "client"}, trafficShadowIdentity{}, false)
	if ok || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "passport unavailable") {
		t.Fatalf("ok=%v status = %d body = %s", ok, w.Code, w.Body.String())
	}
}

func TestRecordRequestOrigin(t *testing.T) {
	for _, privacy := range []bool{false, true} {
		h := &proxyHandler{cfg: &config{ipPrivacy: privacy}, store: testUsageStore(t)}
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Set("User-Agent", "origin-test-agent")
		r = clientip.With(r, "203.0.113.7")
		originID, originIP := h.recordRequestOrigin(r, "origin-user")
		if originID != clientip.OriginID(r, h.originHashSalt()) || !strings.HasPrefix(originID, "ip_") || originIP != "203.0.113.7" {
			t.Fatalf("privacy=%v origin = %q, %q", privacy, originID, originIP)
		}
		var stored []OriginMetadata
		eventually(t, "origin metadata", func() bool {
			var err error
			stored, err = h.store.getAllOriginMetadata()
			if err != nil {
				t.Fatal(err)
			}
			return len(stored) > 0
		})
		wantIP := "203.0.113.7"
		if privacy {
			wantIP = ""
		}
		got := stored[0]
		if len(stored) != 1 || got.OriginID != originID || got.RawIP != wantIP || got.LastUserID != "origin-user" || got.LastUserAgent != "origin-test-agent" || got.LastPath != "/v1/chat/completions" {
			t.Fatalf("privacy=%v stored = %+v", privacy, stored)
		}
	}
}

func TestRecordRequestOriginWithoutClientIP(t *testing.T) {
	h := &proxyHandler{cfg: &config{}, store: testUsageStore(t)}
	originID, originIP := h.recordRequestOrigin(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "origin-user")
	if originID != "" || originIP != "" {
		t.Fatalf("origin = %q, %q without a client IP", originID, originIP)
	}
	// Without a store the origin is still reported.
	h.store = nil
	if originID, _ := h.recordRequestOrigin(clientip.With(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "203.0.113.7"), "origin-user"); originID == "" {
		t.Fatal("no origin without a store")
	}
}
