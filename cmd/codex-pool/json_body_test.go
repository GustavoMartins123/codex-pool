package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// oversizedJSON is a syntactically valid JSON object larger than every limit
// of decodeJSONBody.
func oversizedJSON(size int) *bytes.Reader {
	return bytes.NewReader([]byte(`{"api_key":"` + strings.Repeat("a", size) + `"}`))
}

func TestDecodeJSONBodyRefusesOversizedBodies(t *testing.T) {
	var v map[string]any
	rr := httptest.NewRecorder()
	err := decodeJSONBody(rr, httptest.NewRequest(http.MethodPost, "/", oversizedJSON(formJSONBodyLimit)), formJSONBodyLimit, &v)
	if err == nil || jsonBodyStatus(err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: err %v, status %d", err, jsonBodyStatus(err))
	}
	err = decodeJSONBody(rr, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"api_key":`)), formJSONBodyLimit, &v)
	if err == nil || jsonBodyStatus(err) != http.StatusBadRequest {
		t.Fatalf("malformed body: err %v, status %d", err, jsonBodyStatus(err))
	}
	if err := decodeJSONBody(rr, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"api_key":"k"}`)), formJSONBodyLimit, &v); err != nil || v["api_key"] != "k" {
		t.Fatalf("small body: %v %v", err, v)
	}
}

func TestHandlersAnswerOversizedJSONWith413(t *testing.T) {
	h := &proxyHandler{cfg: &config{}}
	attachContributionFixture(t, h, "operator")

	addKey := httptest.NewRequest(http.MethodPost, "/admin/kimi/add", oversizedJSON(2<<20))
	addKey.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.handleKimiAdd(rr, contributionRequestActor(addKey, "operator"))
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("Kimi key add with an oversized body = %d %s", rr.Code, rr.Body.String())
	}

	poll := httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/poll", oversizedJSON(2<<20))
	poll = poll.WithContext(context.WithValue(poll.Context(), providerContributionActorKey{}, "operator"))
	rr = httptest.NewRecorder()
	h.handleZAILoginPoll(rr, poll)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("Z.ai login poll with an oversized body = %d %s", rr.Code, rr.Body.String())
	}
}
