package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestAntigravityLoginTransportIsAnIsolatedHTTP11Pool(t *testing.T) {
	base := &http.Transport{ForceAttemptHTTP2: true}
	h := &proxyHandler{antigravityTransport: base, transport: base}
	first, closeFirst := h.antigravityLoginTransport()
	defer closeFirst()
	second, closeSecond := h.antigravityLoginTransport()
	defer closeSecond()
	clone, ok := first.(*http.Transport)
	if !ok || first == http.RoundTripper(base) || first == second {
		t.Fatalf("each sign-in needs its own transport, got %T (same as base: %v, same as another sign-in: %v)", first, first == http.RoundTripper(base), first == second)
	}
	if clone.ForceAttemptHTTP2 || clone.TLSClientConfig == nil || strings.Join(clone.TLSClientConfig.NextProtos, ",") != "http/1.1" {
		t.Fatalf("sign-in transport must offer only http/1.1: force=%v protos=%v", clone.ForceAttemptHTTP2, clone.TLSClientConfig)
	}

	mock := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("mock") })
	if got, closeMock := (&proxyHandler{transport: mock}).antigravityLoginTransport(); got == nil {
		t.Fatal("a non-*http.Transport base must be used as is")
	} else {
		closeMock()
	}
}

func TestAntigravitySignInCallsUseTheTransportTheyAreGiven(t *testing.T) {
	failing := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("shared transport used for %s", req.URL)
		return nil, errors.New("shared transport")
	})
	var hosts []string
	login := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hosts = append(hosts, req.URL.Host+req.URL.Path)
		switch {
		case strings.Contains(req.URL.Path, "/token"):
			return antigravityTestResponse(http.StatusOK, `{"access_token":"a","refresh_token":"r","expires_in":3600}`), nil
		case strings.Contains(req.URL.Path, "userinfo"):
			return antigravityTestResponse(http.StatusOK, `{"email":"person@example.test"}`), nil
		default:
			return antigravityTestResponse(http.StatusOK, antigravityFamilyUltraLoadFixture), nil
		}
	})
	daily := mustParse("https://daily.example.test")
	h := &proxyHandler{
		cfg:       &config{antigravityProdBase: mustParse("https://prod.example.test")},
		pool:      newPoolState(nil, false),
		registry:  NewProviderRegistry(nil, nil, nil, NewAntigravityProvider(daily, mustParse("https://prod.example.test"))),
		transport: failing,
	}
	t.Setenv("ANTIGRAVITY_OAUTH_CLIENT_ID", "client")
	if _, err := h.exchangeAntigravityCode(context.Background(), login, "code", "verifier", "http://localhost:51121/oauth-callback"); err != nil {
		t.Fatal(err)
	}
	if email, err := h.fetchAntigravityEmail(context.Background(), login, "a"); err != nil || email != "person@example.test" {
		t.Fatalf("email = %q err=%v", email, err)
	}
	project, plan, err := h.discoverAntigravityProject(context.Background(), login, "a")
	if err != nil || project != "aicode-consumers" || plan != "g1-ultra-tier" {
		t.Fatalf("project=%q plan=%q err=%v", project, plan, err)
	}
	if len(hosts) != 3 {
		t.Fatalf("sign-in calls = %v", hosts)
	}
}

func TestAntigravityVerifyUsesTheAccountTransport(t *testing.T) {
	account := antigravityVerifyTestAccount(t, "ag-transport")
	h, daily, production := antigravityVerifyFixtureHandler(t, []*Account{account}, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("verify used the shared transport for %s", req.URL)
		return nil, errors.New("shared transport")
	}))
	h.antigravityTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return antigravityTestResponse(http.StatusOK, antigravityHealthyQuotaFixture), nil
	})
	if result := h.verifyAntigravityAccount(context.Background(), account, daily, production); result.Status != "healthy" {
		t.Fatalf("status = %q %q", result.Status, result.Detail)
	}
}
