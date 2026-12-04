package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

// grantDailyOne shares alice's account with bob under a grant that allows one
// request a day for the given models.
func grantDailyOne(t *testing.T, h *proxyHandler, key *Account, models ...string) {
	t.Helper()
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "governed-attempts-test-key")
	store := testUsageStore(t)
	p, err := newPassportStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	addTestPassportOperator(t, p, "alice")
	addTestPassportOperator(t, p, "bob")
	if err := p.db.Update(func(tx *bbolt.Tx) error {
		return putJSON(tx.Bucket([]byte(bucketAccountResources)), resourceKey(key.Type, key.ID), &accountResource{Version: 2, ID: key.ID, Provider: key.Type, OwnerID: "alice", AddedBy: "alice", Revision: 1, Status: "active"})
	}); err != nil {
		t.Fatal(err)
	}
	h.passport = p
	h.pool.accountAuthority = p
	grant := accountGrant{ID: "daily-one", Provider: key.Type, AccountID: key.ID, RecipientID: "bob", Models: models, Budget: PolicyLimits{DailyRequests: 1}, ExpiresAt: time.Now().UTC().Add(time.Hour), Reason: "team access"}
	if _, err := p.createAccountGrant("alice", 1, grant); err != nil {
		t.Fatal(err)
	}
}

func TestAIStudioAppliesGrantRequestBudget(t *testing.T) {
	t.Setenv("POOL_JWT_SECRET", "aistudio-test-secret")
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		writeGeminiSSE(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}}`)
	}))
	defer upstream.Close()
	key := aistudioTestAccount("key-shared", "AIza-shared")
	h := aistudioTestHandler(t, upstream.URL, key)
	grantDailyOne(t, h, key, "aistudio/gemini-3.8-flash")

	body := `{"model":"aistudio/gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`
	send := func() *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		h.handleAIStudioProxy(rr, r, []byte(body), "aistudio/gemini-3.8-flash", "", "bob", "", "", "req")
		return rr
	}
	if rr := send(); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "hello") {
		t.Fatalf("first granted request: %d %s", rr.Code, rr.Body.String())
	}
	rr := send()
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("second request beyond the grant's daily budget: %d %s", rr.Code, rr.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream saw %d requests, want 1", calls.Load())
	}
}

func TestAntigravityAppliesGrantRequestBudget(t *testing.T) {
	harness, accounts := newAntigravityFailoverHarness(t, map[string]int{"a": http.StatusOK})
	grantDailyOne(t, harness.handler, accounts[0], "antigravity/gemini-3.8-flash-high")
	body := `{"model":"antigravity/gemini-3.8-flash-high","input":"hello","stream":false}`
	send := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		harness.handler.handleAntigravityProxy(w, r, []byte(body), "antigravity/gemini-3.8-flash-high", "", "bob", "origin", "127.0.0.1", "req", "")
		return w
	}
	if w := send(); w.Code != http.StatusOK {
		t.Fatalf("first granted request: %d %s", w.Code, w.Body.String())
	}
	w := send()
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second request beyond the grant's daily budget: %d %s", w.Code, w.Body.String())
	}
	if len(harness.tokens) != 1 {
		t.Fatalf("upstream saw %d requests, want 1", len(harness.tokens))
	}
}
