package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/codexrequest"
	"codex-pool-proxy/internal/httpwire"
	"github.com/klauspost/compress/zstd"
)

func TestCodexLoadAccountUsesAccessTokenExpiry(t *testing.T) {
	now := time.Now().UTC()
	accessExp := now.Add(10 * 24 * time.Hour).Unix()
	idExp := now.Add(time.Hour).Unix()
	data, err := json.Marshal(map[string]any{
		"tokens": map[string]any{
			"access_token":  jwtWithExp(accessExp),
			"id_token":      jwtWithExp(idExp),
			"refresh_token": "refresh",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	account, err := NewCodexProvider(nil, nil, nil).LoadAccount("lean.json", "lean.json", data)
	if err != nil {
		t.Fatal(err)
	}
	if account == nil {
		t.Fatal("expected account")
	}
	if got := account.ExpiresAt.Unix(); got != accessExp {
		t.Fatalf("ExpiresAt = %d, want access token exp %d (id token exp %d)", got, accessExp, idExp)
	}
}

func TestParseCodexClaimsNormalizesProLitePlan(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_plan_type":"PROLITE"}}`))
	claims := parseCodexClaims("header." + payload + ".signature")
	if claims.PlanType != "prolite" {
		t.Fatalf("PlanType = %q, want prolite", claims.PlanType)
	}
}

func TestCodexProviderNormalizeResponsesPaths(t *testing.T) {
	base, _ := url.Parse("https://chatgpt.com/backend-api/codex")
	provider := NewCodexProvider(base, base, base)

	cases := map[string]string{
		"/v1/responses":                        "/responses",
		"/responses":                           "/responses",
		"/v1/responses/compact":                "/responses/compact",
		"/v1/responses/resp_123":               "/responses/resp_123",
		"/v1/responses/resp_123/cancel":        "/responses/resp_123/cancel",
		"/v1/responses/resp_123/input_items":   "/responses/resp_123/input_items",
		"/backend-api/codex/responses":         "/codex/responses",
		"/backend-api/codex/responses/compact": "/codex/responses/compact",
	}
	for in, want := range cases {
		if got := provider.NormalizePath(in); got != want {
			t.Fatalf("NormalizePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCodexBackendAPIResponsesKeepsCodexJoinPath(t *testing.T) {
	responsesBase, _ := url.Parse("https://chatgpt.com/backend-api/codex")
	whamBase, _ := url.Parse("https://chatgpt.com/backend-api")
	provider := NewCodexProvider(responsesBase, whamBase, nil)

	path := "/backend-api/codex/responses"
	if !codexrequest.IsResponsesPath(path) {
		t.Fatal("backend-api responses path should be treated as Responses for spool/model-route")
	}
	upstream := provider.UpstreamURL(path)
	if upstream.String() != whamBase.String() {
		t.Fatalf("UpstreamURL = %s, want %s", upstream, whamBase)
	}
	joined := singleJoin(upstream.Path, provider.NormalizePath(path))
	if joined != "/backend-api/codex/responses" {
		t.Fatalf("joined upstream path = %q, want /backend-api/codex/responses", joined)
	}
}

func TestCodexProviderRoutesRealtimeAndLiveToTheirNativeOrigins(t *testing.T) {
	responsesBase, _ := url.Parse("https://chatgpt.com/backend-api/codex")
	realtimeBase, _ := url.Parse("https://api.openai.com")
	whamBase, _ := url.Parse("https://chatgpt.com/backend-api")
	provider := NewCodexProviderWithRealtime(responsesBase, realtimeBase, whamBase, nil)

	for _, path := range []string{"/v1/realtime", "/v1/realtime/calls"} {
		if got := provider.UpstreamURL(path); got.String() != realtimeBase.String() {
			t.Fatalf("UpstreamURL(%q) = %s, want %s", path, got, realtimeBase)
		}
	}
	publicLivePaths := map[string]string{
		"/live":          "/v1/live",
		"/live/call_123": "/v1/live/call_123",
	}
	for path, wantPath := range publicLivePaths {
		if got := provider.UpstreamURL(path); got.String() != realtimeBase.String() {
			t.Fatalf("UpstreamURL(%q) = %s, want %s", path, got, realtimeBase)
		}
		if got := provider.NormalizePath(path); got != wantPath {
			t.Fatalf("NormalizePath(%q) = %s, want %s", path, got, wantPath)
		}
	}
	if got := provider.UpstreamURL("/v1/live"); got.String() != responsesBase.String() {
		t.Fatalf("UpstreamURL(/v1/live) = %s, want %s", got, responsesBase)
	}
	if got := provider.NormalizePath("/v1/live"); got != "/realtime/calls" {
		t.Fatalf("NormalizePath(/v1/live) = %s, want /realtime/calls", got)
	}
	if got := provider.UpstreamURL("/v1/live/rtc_123"); got.String() != realtimeBase.String() {
		t.Fatalf("UpstreamURL(/v1/live/rtc_123) = %s, want %s", got, realtimeBase)
	}
	if got := provider.NormalizePath("/v1/live/rtc_123"); got != "/v1/live/rtc_123" {
		t.Fatalf("NormalizePath(/v1/live/rtc_123) = %s, want /v1/live/rtc_123", got)
	}
	if got := provider.UpstreamURL("/v1/responses"); got.String() != responsesBase.String() {
		t.Fatalf("UpstreamURL(/v1/responses) = %s, want %s", got, responsesBase)
	}
}

func TestCodexProviderDetectsSSEFromContentType(t *testing.T) {
	provider := &CodexProvider{}
	if provider.DetectsSSE("/v1/models", "application/json") {
		t.Fatal("JSON /v1 response should not be treated as SSE")
	}
	if !provider.DetectsSSE("/v1/responses", "") {
		t.Fatal("empty content-type /v1/responses should still default to SSE")
	}
	if !provider.DetectsSSE("/v1/models", "text/event-stream") {
		t.Fatal("text/event-stream should be treated as SSE")
	}
}

func TestCodexProviderLoadAccountReadsCyberAccess(t *testing.T) {
	provider := &CodexProvider{}
	data := []byte(`{
		"cyber_access": true,
		"tokens": {
			"access_token": "access",
			"refresh_token": "refresh",
			"id_token": "id",
			"account_id": "acct_123"
		}
	}`)

	acc, err := provider.LoadAccount("darv.json", "/tmp/darv.json", data)
	if err != nil {
		t.Fatalf("LoadAccount: %v", err)
	}
	if acc == nil {
		t.Fatal("expected account")
	}
	if !acc.codex.CyberAccess {
		t.Fatal("expected cyber access flag")
	}
}

func codexSubscriptionIDToken(activeStart, activeUntil string) string {
	auth := map[string]any{"chatgpt_plan_type": "plus"}
	if activeStart != "" {
		auth["chatgpt_subscription_active_start"] = activeStart
	}
	if activeUntil != "" {
		auth["chatgpt_subscription_active_until"] = activeUntil
	}
	payload, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": auth})
	return "h." + base64.RawURLEncoding.EncodeToString(payload) + ".s"
}

func TestParseCodexClaimsReadsSubscriptionDates(t *testing.T) {
	claims := parseCodexClaims(codexSubscriptionIDToken("2026-11-10T12:00:00Z", "2026-12-10T12:00:00Z"))
	if got := claims.SubscriptionActiveStart.UTC().Format(time.RFC3339); got != "2026-11-10T12:00:00Z" {
		t.Fatalf("SubscriptionActiveStart = %q", got)
	}
	if got := claims.SubscriptionActiveUntil.UTC().Format(time.RFC3339); got != "2026-12-10T12:00:00Z" {
		t.Fatalf("SubscriptionActiveUntil = %q", got)
	}

	broken := parseCodexClaims(codexSubscriptionIDToken("", "not-a-date"))
	if !broken.SubscriptionActiveUntil.IsZero() {
		t.Fatalf("malformed claim should stay zero, got %v", broken.SubscriptionActiveUntil)
	}
}

func TestCodexLoadAccountFillsSubscriptionFromClaims(t *testing.T) {
	provider := NewCodexProvider(nil, nil, nil)
	data, err := json.Marshal(map[string]any{"tokens": map[string]any{
		"access_token":  jwtWithExp(time.Now().Add(time.Hour).Unix()),
		"id_token":      codexSubscriptionIDToken("2026-11-10T12:00:00Z", "2026-12-10T12:00:00Z"),
		"refresh_token": "refresh",
	}})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := provider.LoadAccount("plus.json", "plus.json", data)
	if err != nil || acc == nil {
		t.Fatalf("load: %v", err)
	}
	if acc.codex.SubscriptionActiveUntil.IsZero() || acc.codex.SubscriptionSource != "jwt" {
		t.Fatalf("subscription not applied: until=%v source=%q", acc.codex.SubscriptionActiveUntil, acc.codex.SubscriptionSource)
	}

	plain, err := json.Marshal(map[string]any{"tokens": map[string]any{
		"access_token":  jwtWithExp(time.Now().Add(time.Hour).Unix()),
		"id_token":      jwtWithExp(time.Now().Add(time.Hour).Unix()),
		"refresh_token": "refresh",
	}})
	if err != nil {
		t.Fatal(err)
	}
	seat, err := provider.LoadAccount("seat.json", "seat.json", plain)
	if err != nil || seat == nil {
		t.Fatalf("load seat: %v", err)
	}
	if !seat.codex.SubscriptionActiveUntil.IsZero() || seat.codex.SubscriptionSource != "" {
		t.Fatalf("token without claims should leave subscription empty: until=%v source=%q", seat.codex.SubscriptionActiveUntil, seat.codex.SubscriptionSource)
	}
}

func TestCodexSubscriptionClaimsKeepAPIAuthority(t *testing.T) {
	acc := &Account{}
	apiUntil := time.Now().UTC().Add(10 * 24 * time.Hour).Truncate(time.Second)
	renew := false
	acc.codex.SubscriptionSource = "api"
	acc.codex.SubscriptionActiveUntil = apiUntil
	acc.codex.SubscriptionBillingPeriod = "month"
	acc.codex.SubscriptionWillRenew = &renew

	applyCodexSubscriptionClaims(acc, codexJWTClaims{SubscriptionActiveUntil: apiUntil.Add(-5 * 24 * time.Hour)})
	if !acc.codex.SubscriptionActiveUntil.Equal(apiUntil) {
		t.Fatalf("stale token overwrote endpoint date: %v", acc.codex.SubscriptionActiveUntil)
	}

	renewedUntil := apiUntil.Add(20 * 24 * time.Hour)
	applyCodexSubscriptionClaims(acc, codexJWTClaims{SubscriptionActiveUntil: renewedUntil})
	if !acc.codex.SubscriptionActiveUntil.Equal(renewedUntil) {
		t.Fatalf("newer token date not applied: %v", acc.codex.SubscriptionActiveUntil)
	}
	if acc.codex.SubscriptionSource != "api" || acc.codex.SubscriptionBillingPeriod != "month" || acc.codex.SubscriptionWillRenew == nil || *acc.codex.SubscriptionWillRenew {
		t.Fatalf("endpoint metadata lost: source=%q period=%q renew=%v", acc.codex.SubscriptionSource, acc.codex.SubscriptionBillingPeriod, acc.codex.SubscriptionWillRenew)
	}
}

func TestCodexRefreshAppliesSubscriptionClaims(t *testing.T) {
	file := filepath.Join(t.TempDir(), "plus.json")
	data, err := json.Marshal(map[string]any{"tokens": map[string]any{
		"access_token":  jwtWithExp(time.Now().Add(time.Hour).Unix()),
		"id_token":      jwtWithExp(time.Now().Add(time.Hour).Unix()),
		"refresh_token": "refresh",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	base, _ := url.Parse("https://auth.example")
	provider := NewCodexProvider(base, base, base)
	acc, err := provider.LoadAccount(filepath.Base(file), file, data)
	if err != nil || acc == nil {
		t.Fatalf("load: %v", err)
	}
	acc.vault = plainTestVault()

	refreshed := codexSubscriptionIDToken("2026-11-10T12:00:00Z", "2026-12-10T12:00:00Z")
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := json.Marshal(map[string]string{"access_token": jwtWithExp(time.Now().Add(2 * time.Hour).Unix()), "id_token": refreshed})
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})
	if err := provider.RefreshToken(context.Background(), acc, transport); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got := acc.codex.SubscriptionActiveUntil.UTC().Format(time.RFC3339); got != "2026-12-10T12:00:00Z" {
		t.Fatalf("refreshed subscription until = %q", got)
	}
	if acc.codex.SubscriptionSource != "jwt" {
		t.Fatalf("source = %q, want jwt", acc.codex.SubscriptionSource)
	}
}

func TestCodexExchangeCodeUsesCLIFingerprintHeaders(t *testing.T) {
	var captured *http.Request
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			captured = req.Clone(req.Context())
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"tok","refresh_token":"ref","id_token":"id"}`)),
			}, nil
		}),
	}
	tokens, err := codexExchangeCodeWithClient("auth-code", "pkce-verifier", client)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if tokens.AccessToken != "tok" || captured == nil {
		t.Fatalf("tokens=%+v captured=%v", tokens, captured)
	}
	if got := captured.Header.Get("originator"); got != "codex_cli_rs" {
		t.Fatalf("originator = %q, want codex_cli_rs", got)
	}
	if got := captured.Header.Get("User-Agent"); !strings.HasPrefix(got, "codex_cli_rs/0.177.1 (") || strings.Contains(got, "Go-http-client") || strings.Contains(got, "codex-pool") {
		t.Fatalf("User-Agent = %q, want Codex CLI UA", got)
	}
	if got := captured.Header.Get("Accept"); got != "*/*" {
		t.Fatalf("Accept = %q, want */*", got)
	}
	if got := captured.Header.Get("Accept-Encoding"); got != httpwire.CodexAcceptEncoding {
		t.Fatalf("Accept-Encoding = %q, want %q", got, httpwire.CodexAcceptEncoding)
	}
	if got := captured.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
		t.Fatalf("Content-Type = %q", got)
	}
}

type codexTestCountingReadCloser struct {
	io.Reader
	closes *int
}

func (r *codexTestCountingReadCloser) Close() error {
	if r.closes != nil {
		*r.closes++
	}
	return nil
}

func compressCodexTestPayload(t *testing.T, encoding string, plain []byte) []byte {
	t.Helper()
	switch encoding {
	case "zstd":
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer enc.Close()
		return enc.EncodeAll(plain, nil)
	case "gzip":
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write(plain); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	case "", "identity":
		return append([]byte(nil), plain...)
	default:
		t.Fatalf("unsupported test encoding %q", encoding)
		return nil
	}
}

func compressedCodexTestResponse(t *testing.T, status int, encoding, body string) (*http.Response, *int) {
	t.Helper()
	payload := compressCodexTestPayload(t, encoding, []byte(body))
	closes := new(int)
	header := http.Header{
		"Content-Type":   {"application/json"},
		"Content-Length": {strconv.Itoa(len(payload))},
	}
	if encoding != "" {
		header.Set("Content-Encoding", encoding)
	}
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        header,
		ContentLength: int64(len(payload)),
		Body:          &codexTestCountingReadCloser{Reader: bytes.NewReader(payload), closes: closes},
	}, closes
}

func TestCodexRefreshTokenDecodesCompressedSuccessAndErrorBodies(t *testing.T) {
	base, _ := url.Parse("https://auth.example")
	provider := NewCodexProvider(base, base, base)

	for _, encoding := range []string{"zstd", "gzip"} {
		t.Run("success/"+encoding, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "acct.json")
			if err := os.WriteFile(file, []byte(`{"tokens":{"access_token":"old","refresh_token":"old-ref"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			acc := &Account{
				ID:           "acct",
				Type:         AccountTypeCodex,
				File:         file,
				vault:        plainTestVault(),
				AccessToken:  "old",
				RefreshToken: "old-ref",
			}
			var gotAcceptEncoding string
			var closes *int
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				gotAcceptEncoding = req.Header.Get("Accept-Encoding")
				var resp *http.Response
				resp, closes = compressedCodexTestResponse(t, http.StatusOK, encoding, `{"access_token":"fresh-access","refresh_token":"fresh-refresh"}`)
				return resp, nil
			})
			if err := provider.RefreshToken(context.Background(), acc, transport); err != nil {
				t.Fatalf("RefreshToken(%s): %v", encoding, err)
			}
			if gotAcceptEncoding != httpwire.CodexAcceptEncoding {
				t.Fatalf("Accept-Encoding = %q, want %q", gotAcceptEncoding, httpwire.CodexAcceptEncoding)
			}
			if acc.AccessToken != "fresh-access" || acc.RefreshToken != "fresh-refresh" {
				t.Fatalf("tokens = (%q, %q)", acc.AccessToken, acc.RefreshToken)
			}
			if *closes != 1 {
				t.Fatalf("underlying body closes = %d, want 1", *closes)
			}
		})

		t.Run("error/"+encoding, func(t *testing.T) {
			acc := &Account{ID: "acct", Type: AccountTypeCodex, RefreshToken: "old-ref"}
			var closes *int
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("Accept-Encoding"); got != httpwire.CodexAcceptEncoding {
					t.Fatalf("Accept-Encoding = %q, want %q", got, httpwire.CodexAcceptEncoding)
				}
				var resp *http.Response
				resp, closes = compressedCodexTestResponse(t, http.StatusBadRequest, encoding, `{"error":{"code":"refresh_token_reused","message":"session has ended"}}`)
				return resp, nil
			})
			err := provider.RefreshToken(context.Background(), acc, transport)
			if err == nil || !strings.Contains(err.Error(), "refresh_token_reused") {
				t.Fatalf("RefreshToken error(%s) = %v, want decoded refresh_token_reused", encoding, err)
			}
			if *closes != 1 {
				t.Fatalf("underlying body closes = %d, want 1", *closes)
			}
		})
	}
}

func TestCodexExchangeCodeDecodesCompressedResponses(t *testing.T) {
	for _, encoding := range []string{"zstd", "gzip"} {
		t.Run("success/"+encoding, func(t *testing.T) {
			var gotAcceptEncoding string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAcceptEncoding = r.Header.Get("Accept-Encoding")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", encoding)
				_, _ = w.Write(compressCodexTestPayload(t, encoding, []byte(`{"access_token":"ex-access","refresh_token":"ex-refresh","id_token":"ex-id"}`)))
			}))
			defer srv.Close()

			serverURL, _ := url.Parse(srv.URL)
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					cloned := req.Clone(req.Context())
					cloned.URL.Scheme = serverURL.Scheme
					cloned.URL.Host = serverURL.Host
					return srv.Client().Transport.RoundTrip(cloned)
				}),
			}
			tokens, err := codexExchangeCodeWithClient("auth-code", "pkce-verifier", client)
			if err != nil {
				t.Fatalf("codexExchangeCodeWithClient(%s): %v", encoding, err)
			}
			if gotAcceptEncoding != httpwire.CodexAcceptEncoding {
				t.Fatalf("Accept-Encoding = %q, want %q", gotAcceptEncoding, httpwire.CodexAcceptEncoding)
			}
			if tokens.AccessToken != "ex-access" || tokens.RefreshToken != "ex-refresh" || tokens.IDToken != "ex-id" {
				t.Fatalf("tokens = %+v", tokens)
			}
		})

		t.Run("error/"+encoding, func(t *testing.T) {
			var closes *int
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if got := req.Header.Get("Accept-Encoding"); got != httpwire.CodexAcceptEncoding {
						t.Fatalf("Accept-Encoding = %q, want %q", got, httpwire.CodexAcceptEncoding)
					}
					var resp *http.Response
					resp, closes = compressedCodexTestResponse(t, http.StatusBadRequest, encoding, `{"error":"invalid_grant","error_description":"code expired"}`)
					return resp, nil
				}),
			}
			_, err := codexExchangeCodeWithClient("auth-code", "pkce-verifier", client)
			if err == nil || !strings.Contains(err.Error(), "invalid_grant") {
				t.Fatalf("exchange error(%s) = %v, want decoded invalid_grant", encoding, err)
			}
			if *closes != 1 {
				t.Fatalf("underlying body closes = %d, want 1", *closes)
			}
		})
	}
}
