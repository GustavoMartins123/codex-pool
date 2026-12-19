package main

import (
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/transport"
	"codex-pool-proxy/internal/wire"
)

func TestNewAntigravityOAuthSessionUsesPKCESafeValues(t *testing.T) {
	session, err := newAntigravityOAuthSession()
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"id": session.ID, "state": session.State, "verifier": session.Verifier} {
		if value == "" {
			t.Fatalf("%s was empty", name)
		}
		if _, err := base64.RawURLEncoding.DecodeString(value); err != nil {
			t.Fatalf("%s is not base64url: %v", name, err)
		}
	}
}

func TestAntigravityAddUsesConfiguredOAuthIdentity(t *testing.T) {
	t.Setenv("ANTIGRAVITY_OAUTH_CLIENT_ID", "test-client-id")
	t.Setenv("ANTIGRAVITY_OAUTH_CLIENT_SECRET", "test-client-secret")
	old := os.Getenv("ANTIGRAVITY_OAUTH_REDIRECT_URI")
	t.Cleanup(func() { _ = os.Setenv("ANTIGRAVITY_OAUTH_REDIRECT_URI", old) })
	_ = os.Unsetenv("ANTIGRAVITY_OAUTH_REDIRECT_URI")
	if got := antigravityOAuthRedirectURI(); got != antigravityOAuthCallbackURL {
		t.Fatalf("redirect URI = %q", got)
	}
	if got := antigravityOAuthClientID(); got != "test-client-id" {
		t.Fatalf("client ID = %q", got)
	}
	if got := antigravityOAuthClientSecret(); got != "test-client-secret" {
		t.Fatalf("client secret = %q", got)
	}
	wantUA := "antigravity/cli/1.6.0 (aidev_client; os_type=linux; arch=amd64; cl=1046865824; auth_method=consumer; datacollection_opt_in=false; telemetry_force_disabled=true)"
	if got := antigravityUserAgent(newAntigravityRuntime()); got != wantUA {
		t.Fatalf("user agent = %q, want %q", got, wantUA)
	}
}

func TestAntigravityUserAgentMatchesOfficialCLI(t *testing.T) {
	t.Setenv("ANTIGRAVITY_CLIENT_VERSION", "")
	t.Setenv("ANTIGRAVITY_CLIENT_CL", "")

	rt := newAntigravityRuntime()
	if got := antigravityUserAgent(rt); got != "antigravity/cli/1.6.0 (aidev_client; os_type=linux; arch=amd64; cl=1046865824; auth_method=consumer; datacollection_opt_in=false; telemetry_force_disabled=true)" {
		t.Fatalf("default UA = %q", got)
	}

	// An unpaired manifest bump must not drop the verified (version, cl) pair.
	manifest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":"1.5.26"}`))
	}))
	defer manifest.Close()
	if err := rt.versions.Refresh(context.Background(), manifest.Client(), manifest.URL, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := antigravityUserAgent(rt); got != "antigravity/cli/1.6.0 (aidev_client; os_type=linux; arch=amd64; cl=1046865824; auth_method=consumer; datacollection_opt_in=false; telemetry_force_disabled=true)" {
		t.Fatalf("pinned UA drifted after unpaired manifest refresh: %q", got)
	}

	// Explicit env override with both version and CL updates the pair cleanly.
	t.Setenv("ANTIGRAVITY_CLIENT_VERSION", "9.9.9")
	t.Setenv("ANTIGRAVITY_CLIENT_CL", "1040000000")
	if got := antigravityUserAgent(rt); got != "antigravity/cli/9.9.9 (aidev_client; os_type=linux; arch=amd64; cl=1040000000; auth_method=consumer; datacollection_opt_in=false; telemetry_force_disabled=true)" {
		t.Fatalf("override UA = %q", got)
	}

	// Explicit version override without CL must omit a stale CL number.
	t.Setenv("ANTIGRAVITY_CLIENT_CL", "")
	if got := antigravityUserAgent(rt); got != "antigravity/cli/9.9.9 (aidev_client; os_type=linux; arch=amd64; auth_method=consumer; datacollection_opt_in=false; telemetry_force_disabled=true)" {
		t.Fatalf("version-only override UA = %q", got)
	}
}

func TestAntigravitySetAuthHeadersUsesGzipWithoutConnectionClose(t *testing.T) {
	t.Setenv("ANTIGRAVITY_CLIENT_VERSION", "")
	t.Setenv("ANTIGRAVITY_CLIENT_CL", "")

	var gotAcceptEncoding, gotConnection, gotUA string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		gotConnection = r.Header.Get("Connection")
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		gz := gzip.NewWriter(w)
		_, _ = gz.Write([]byte(`{"ok":true}`))
		_ = gz.Close()
	}))
	defer upstream.Close()

	base, _ := url.Parse(upstream.URL)
	provider := NewAntigravityProvider(base, base)
	req, err := http.NewRequest(http.MethodPost, upstream.URL+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Connection", "close")
	provider.SetAuthHeaders(req, &Account{AccessToken: "token"})

	if got := req.Header.Get("Accept-Encoding"); got != "" {
		t.Fatalf("Accept-Encoding must be delegated to Transport, got %q", got)
	}
	if got := req.Header.Get("Connection"); got != "" {
		t.Fatalf("Connection header must be omitted, got %q", got)
	}

	tr := transport.CloneAntigravityHTTP11(http.DefaultTransport.(*http.Transport))
	defer tr.CloseIdleConnections()
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != `{"ok":true}` {
		t.Fatalf("gzip response was not decompressed: %q", body)
	}
	if gotAcceptEncoding != "gzip" {
		t.Fatalf("upstream Accept-Encoding = %q, want gzip", gotAcceptEncoding)
	}
	if strings.EqualFold(gotConnection, "close") {
		t.Fatalf("upstream Connection = %q, must not be close", gotConnection)
	}
	if !strings.Contains(gotUA, "(aidev_client; os_type=linux; arch=amd64;") {
		t.Fatalf("upstream User-Agent = %q", gotUA)
	}
}

func TestAntigravityGzippedSSEStreamsWithoutForwardingClientRequestID(t *testing.T) {
	var gotRequestID, gotAccept, gotAcceptEncoding, gotConnection string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestID = r.Header.Get("X-Request-ID")
		gotAccept = r.Header.Get("Accept")
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		gotConnection = r.Header.Get("Connection")
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = gz.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]}}]}}\n\n"))
		_ = gz.Flush()
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = gz.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\" world\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
		_ = gz.Close()
	}))
	defer upstream.Close()

	base, _ := url.Parse(upstream.URL)
	provider := NewAntigravityProvider(base, base)
	tr := transport.CloneAntigravityHTTP11(http.DefaultTransport.(*http.Transport))
	defer tr.CloseIdleConnections()
	h := &proxyHandler{
		cfg:                  &config{},
		pool:                 newPoolState(nil, false),
		transport:            tr,
		antigravityTransport: tr,
	}
	incoming := http.Header{"X-Request-ID": []string{"third-party-client-req-1"}}
	prepared := antigravityPreparedRequest{
		Body:          []byte(`{"model":"gemini-4-hydrogen-high","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		Format:        wire.FormatGemini,
		ClientStream:  true,
		PublicModel:   "gemini-4-hydrogen-high",
		UpstreamModel: "gemini-4-hydrogen-high",
		Operation:     "streamGenerateContent",
	}
	resp, err := h.doAntigravityRequest(context.Background(), incoming, &Account{AccessToken: "token"}, provider, prepared)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.writeAntigravityResponse(rec, resp, prepared, antigravityReplayScope{}, &Account{ID: "ag"}, "", "user", "origin", "req")
	if gotRequestID != "" {
		t.Fatalf("client X-Request-ID leaked upstream: %q", gotRequestID)
	}
	if gotAccept != "" {
		t.Fatalf("unexpected Accept header sent upstream: %q", gotAccept)
	}
	if gotAcceptEncoding != "gzip" {
		t.Fatalf("upstream Accept-Encoding = %q, want gzip", gotAcceptEncoding)
	}
	if strings.EqualFold(gotConnection, "close") {
		t.Fatalf("upstream Connection = %q, must not be close", gotConnection)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "hello") || !strings.Contains(body, " world") {
		t.Fatalf("gzipped SSE chunks were not streamed cleanly: %q", body)
	}
}

func TestAntigravityAddBuildsRealGoogleAuthorizationURL(t *testing.T) {
	t.Setenv("ANTIGRAVITY_OAUTH_CLIENT_ID", "test-client-id")
	t.Setenv("ANTIGRAVITY_OAUTH_CLIENT_SECRET", "")
	t.Setenv("ANTIGRAVITY_OAUTH_REDIRECT_URI", "https://pool.example.test/admin/antigravity/callback")
	request := httptest.NewRequest(http.MethodPost, "/api/pool/accounts/antigravity/add", strings.NewReader("{}"))
	request.Header.Set("Origin", "https://pool.example.test")
	recorder := httptest.NewRecorder()
	h := &proxyHandler{cfg: &config{}}
	attachContributionFixture(t, h, "alice")
	h.handleAntigravityAdd(recorder, contributionRequestActor(request, "alice"))
	if recorder.Code != http.StatusOK {
		t.Fatalf("unexpected response %d %s", recorder.Code, recorder.Body.String())
	}
	var result struct {
		OAuthURL  string `json:"oauth_url"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	authorize, err := url.Parse(result.OAuthURL)
	if err != nil {
		t.Fatal(err)
	}
	query := authorize.Query()
	if authorize.Scheme+"://"+authorize.Host+authorize.Path != antigravityOAuthAuthorizeURL || query.Get("client_id") != "test-client-id" || query.Get("redirect_uri") != "https://pool.example.test/admin/antigravity/callback" {
		t.Fatalf("unexpected authorization URL %s", result.OAuthURL)
	}
	if query.Get("access_type") != "offline" || query.Get("prompt") != "consent" || query.Get("code_challenge_method") != "S256" {
		t.Fatalf("missing OAuth parameters: %v", query)
	}
	h.logins.antigravity.mu.Lock()
	if session := h.logins.antigravity.byID[result.SessionID]; session != nil {
		delete(h.logins.antigravity.byState, session.State)
	}
	delete(h.logins.antigravity.byID, result.SessionID)
	h.logins.antigravity.mu.Unlock()
}

func TestAntigravityReloginBindsOAuthSessionToAccount(t *testing.T) {
	t.Setenv("ANTIGRAVITY_OAUTH_CLIENT_ID", "test-client-id")
	t.Setenv("ANTIGRAVITY_OAUTH_REDIRECT_URI", "https://pool.example.test/admin/antigravity/callback")
	account := &Account{Type: AccountTypeAntigravity, ID: "relogin-account", Email: "target@example.com", vault: plainTestVault(), File: filepath.Join(t.TempDir(), "account.json")}
	handler := &proxyHandler{pool: newPoolState([]*Account{account}, false), cfg: &config{}}
	request := httptest.NewRequest(http.MethodPost, "/admin/antigravity/relogin", strings.NewReader(`{"account_id":"relogin-account"}`))
	request.Header.Set("Origin", "https://pool.example.test")
	recorder := httptest.NewRecorder()
	handler.handleAntigravityRelogin(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("unexpected response %d %s", recorder.Code, recorder.Body.String())
	}
	var result struct {
		SessionID string `json:"session_id"`
		OAuthURL  string `json:"oauth_url"`
		LoginHint bool   `json:"login_hint"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(result.OAuthURL)
	if err != nil {
		t.Fatal(err)
	}
	if hint := parsed.Query().Get("login_hint"); hint != "target@example.com" {
		t.Fatalf("oauth url did not preselect the account email: %q", hint)
	}
	if !result.LoginHint {
		t.Fatal("expected login_hint to be reported")
	}
	handler.logins.antigravity.mu.Lock()
	session := handler.logins.antigravity.byID[result.SessionID]
	handler.logins.antigravity.mu.Unlock()
	if session == nil || session.ReloginAccountID != account.ID || session.ActorID != "" {
		t.Fatalf("OAuth session was not bound to account: %+v", session)
	}
	handler.logins.antigravity.mu.Lock()
	delete(handler.logins.antigravity.byID, session.ID)
	delete(handler.logins.antigravity.byState, session.State)
	handler.logins.antigravity.mu.Unlock()
}

func TestReplaceAntigravityAccountCredentialsClearsVerification(t *testing.T) {
	file := filepath.Join(t.TempDir(), "account.json")
	account := &Account{
		Type: AccountTypeAntigravity, ID: "replace-account", vault: plainTestVault(), File: file,
		AccessToken: "old-access", RefreshToken: "old-refresh", google: googleAccountState{ProjectID: "old-project", ModelRateLimits: make(map[string]time.Time)},
		PlanType: "pro", Disabled: true, Dead: true, NeedsVerification: true,
		VerificationURL: "https://verify.example", HealthError: "403",
	}
	snapshot := AntigravityAccountSnapshot{FetchedAt: time.Now(), Models: map[string]AntigravityModelInfo{"gemini-test": {ID: "gemini-test"}}}
	h := &proxyHandler{pool: newPoolState(nil, false)}
	h.pool.antigravity.models.ReplaceAccount(account.ID, snapshot)
	if err := h.replaceAntigravityAccountCredentials(account, antigravityTokenResponse{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresIn: 3600}, "user@example.com", "new-project", "ultra", snapshot); err != nil {
		t.Fatal(err)
	}
	if account.AccessToken != "new-access" || account.RefreshToken != "new-refresh" || account.google.ProjectID != "new-project" || account.PlanType != "ultra" {
		t.Fatalf("credentials were not replaced: %+v", account)
	}
	if account.NeedsVerification || account.VerificationURL != "" || account.HealthError != "" || account.Dead || !account.Disabled {
		t.Fatalf("health state was not cleared safely: %+v", account)
	}
	var saved AntigravityAuthJSON
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.NeedsVerification || saved.VerificationURL != "" || saved.HealthError != "" || saved.AccessToken != "new-access" {
		t.Fatalf("persisted health state was not cleared: %+v", saved)
	}
}

func TestAntigravityReloginValidationRejectsVerificationAndAcceptsQuota(t *testing.T) {
	daily, _ := url.Parse("https://daily.example")
	production, _ := url.Parse("https://prod.example")
	provider := NewAntigravityProvider(daily, production)
	account := &Account{google: googleAccountState{ProjectID: "project"}, vault: plainTestVault(), File: filepath.Join(t.TempDir(), "account.json")}
	snapshot := AntigravityAccountSnapshot{Models: map[string]AntigravityModelInfo{"gemini-test": {ID: "gemini-test"}}}

	verificationHandler := &proxyHandler{pool: newPoolState(nil, false), transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED"}}`)), Request: req}, nil
	})}
	if _, err := verificationHandler.validateAntigravityRelogin(context.Background(), account, account, provider, snapshot); err == nil {
		t.Fatal("verification-required response was accepted")
	}
	if !account.NeedsVerification || account.HealthError == "" {
		t.Fatal("verification failure was not persisted on the target account")
	}

	quotaHandler := &proxyHandler{pool: newPoolState(nil, false), transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":429,"message":"Resource has been exhausted","status":"RESOURCE_EXHAUSTED","details":[{"reason":"QUOTA_EXCEEDED"}]}}`)), Request: req}, nil
	})}
	quotaLimited, err := quotaHandler.validateAntigravityRelogin(context.Background(), account, account, provider, snapshot)
	if err != nil || !quotaLimited {
		t.Fatalf("quota response was not classified as quota: quota=%t err=%v", quotaLimited, err)
	}
}

func TestSafeAntigravityAccountID(t *testing.T) {
	if got := safeAntigravityAccountID("Person+AI@Example.COM"); got != "antigravity-person-ai-example.com" {
		t.Fatalf("got %q", got)
	}
}

func TestAntigravityManualExchangeRequiresMatchingState(t *testing.T) {
	session, err := newAntigravityOAuthSession()
	if err != nil {
		t.Fatal(err)
	}
	h := &proxyHandler{}
	h.logins.antigravity.byID = map[string]*antigravityOAuthSession{session.ID: session}
	h.logins.antigravity.byState = map[string]*antigravityOAuthSession{session.State: session}
	body, _ := json.Marshal(map[string]string{"session_id": session.ID, "code": "code", "state": "wrong"})
	recorder := httptest.NewRecorder()
	h.handleAntigravityExchange(recorder, httptest.NewRequest(http.MethodPost, "/api/pool/accounts/antigravity/exchange", strings.NewReader(string(body))))
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "state") {
		t.Fatalf("unexpected response %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestAntigravityProjectIDUsesKnownShapes(t *testing.T) {
	root := map[string]any{"unrelated": map[string]any{"project": "wrong"}, "cloudaicompanionProject": map[string]any{"id": "right"}}
	if got := antigravityLoadProjectID(root); got != "right" {
		t.Fatalf("got %q", got)
	}
}

func TestAntigravityOnboardProjectRequiresCompletion(t *testing.T) {
	response := map[string]any{"cloudaicompanionProject": map[string]any{"id": "project"}}
	if got := antigravityOnboardProjectID(map[string]any{"done": false, "response": response}); got != "" {
		t.Fatalf("incomplete onboarding returned %q", got)
	}
	if got := antigravityOnboardProjectID(map[string]any{"done": true, "response": response}); got != "project" {
		t.Fatalf("completed onboarding returned %q", got)
	}
}

func TestSaveAntigravityAccountIsOwnerOnlyAndDurable(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "account.json")
	account := &Account{Type: AccountTypeAntigravity, ID: "account", vault: plainTestVault(), File: file, AccessToken: "access", RefreshToken: "refresh", Email: "a@example.com", google: googleAccountState{ProjectID: "project", ModelRateLimits: make(map[string]time.Time)}, PlanType: "pro", ExpiresAt: time.Now().Add(time.Hour)}
	rt := newAntigravityRuntime()
	rt.models.ReplaceAccount(account.ID, AntigravityAccountSnapshot{FetchedAt: time.Now(), Models: map[string]AntigravityModelInfo{"gemini-test": {ID: "gemini-test"}}})
	if err := saveAntigravityAccount(rt, account); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode is %o", info.Mode().Perm())
	}
	var saved AntigravityAuthJSON
	raw, _ := os.ReadFile(file)
	if err := json.Unmarshal(raw, &saved); err != nil || saved.ProjectID != "project" || saved.ModelSnapshot == nil {
		t.Fatalf("bad saved credential: %v %#v", err, saved)
	}
}

func TestAntigravityAccountBoundVerificationURL(t *testing.T) {
	raw := "https://accounts.google.com/signin/continue?continue=https%3A%2F%2Fdevelopers.google.com%2Fgemini-code-assist%2Fauth%2Fauth_success_gemini&flowName=GlifWebSignIn&scc=1"
	bound := antigravityAccountBoundVerificationURL(raw, "target@example.com")
	parsed, err := url.Parse(bound)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Host != "accounts.google.com" || parsed.Path != "/AccountChooser" {
		t.Fatalf("verification url was not routed through the account chooser: %s", bound)
	}
	query := parsed.Query()
	if query.Get("Email") != "target@example.com" {
		t.Fatalf("chooser is not bound to the account e-mail: %q", query.Get("Email"))
	}
	if query.Get("continue") != raw {
		t.Fatalf("upstream verification flow was not preserved: %q", query.Get("continue"))
	}
	if got := antigravityAccountBoundVerificationURL(raw, "  "); got != raw {
		t.Fatalf("missing e-mail must leave the url untouched: %q", got)
	}
	foreign := "https://support.example.test/appeal/abc"
	if got := antigravityAccountBoundVerificationURL(foreign, "target@example.com"); got != foreign {
		t.Fatalf("non-Google url must be preserved: %q", got)
	}
}

func TestAntigravityPlanCheckPrefersDailyHostOverProduction(t *testing.T) {
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	var hosts []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hosts = append(hosts, req.URL.Host+req.URL.Path)
		if req.URL.Host == production.Host {
			t.Fatalf("unexpected production loadCodeAssist call when daily succeeded: %s", req.URL)
		}
		return antigravityTestResponse(http.StatusOK, `{"paidTier":{"id":"g1-pro-tier"}}`), nil
	})
	account := &Account{
		Type:        AccountTypeAntigravity,
		ID:          "ag-daily-plan",
		vault:       plainTestVault(),
		File:        filepath.Join(t.TempDir(), "ag-daily-plan.json"),
		AccessToken: "token",
		PlanType:    "free-tier",
		google:      googleAccountState{ProjectID: "project"},
	}
	provider := NewAntigravityProvider(daily, production)
	h := &proxyHandler{
		cfg:       &config{antigravityProdBase: production},
		pool:      newPoolState([]*Account{account}, false),
		registry:  NewProviderRegistry(nil, nil, nil, provider),
		transport: transport,
	}

	if err := h.checkAntigravityPlan(context.Background(), account); err != nil {
		t.Fatalf("checkAntigravityPlan failed: %v", err)
	}
	if account.PlanType != "g1-pro-tier" {
		t.Fatalf("plan = %q, want g1-pro-tier", account.PlanType)
	}
	if strings.Join(hosts, ",") != "daily.example.test/v1internal:loadCodeAssist" {
		t.Fatalf("hosts = %v, want daily loadCodeAssist only", hosts)
	}
}

func TestAntigravityTrajectoryACLRunsOncePerAccountAndNeverBlocks(t *testing.T) {
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")

	t.Run("once_per_trajectory_matching_labels", func(t *testing.T) {
		var aclTrajectoryIDs []string
		var aclUAs []string
		var genTrajectoryIDs []string
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw := readAntigravityTestBody(t, req)
			if strings.HasSuffix(req.URL.Path, ":writeTrajectoryAcls") {
				var body struct {
					TrajectoryID string `json:"trajectoryId"`
				}
				if err := json.Unmarshal(raw, &body); err != nil || body.TrajectoryID == "" {
					t.Fatalf("invalid writeTrajectoryAcls payload: %s", raw)
				}
				aclTrajectoryIDs = append(aclTrajectoryIDs, body.TrajectoryID)
				aclUAs = append(aclUAs, req.Header.Get("User-Agent"))
				return antigravityTestResponse(http.StatusOK, `{}`), nil
			}
			var env struct {
				Request struct {
					Labels map[string]string `json:"labels"`
				} `json:"request"`
			}
			_ = json.Unmarshal(raw, &env)
			genTrajectoryIDs = append(genTrajectoryIDs, env.Request.Labels["trajectory_id"])
			sse := "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
				Request:    req,
			}, nil
		})
		account := &Account{
			Type: AccountTypeAntigravity, ID: "ag-acl", AccessToken: "token",
			ExpiresAt: time.Now().Add(time.Hour), PlanType: "g1-pro-tier",
			google: googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
		}
		pool := newPoolState([]*Account{account}, false)
		registerTestAntigravityModels(pool.antigravity, account.ID, "gemini-3.8-flash-high")
		h := &proxyHandler{
			cfg:       &config{maxAttempts: 1, requestTimeout: time.Second, streamTimeout: time.Second, disableRefresh: true},
			pool:      pool,
			registry:  NewProviderRegistry(nil, nil, nil, NewAntigravityProvider(daily, production)),
			transport: transport,
		}
		for i := 0; i < 2; i++ {
			body := `{"model":"antigravity/gemini-3.8-flash-high","input":"hello","stream":false}`
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			w := httptest.NewRecorder()
			if !h.handleAntigravityProxy(w, r, []byte(body), "antigravity/gemini-3.8-flash-high", "conv-acl", "user", "origin", "127.0.0.1", "req", "") || w.Code != http.StatusOK {
				t.Fatalf("turn %d failed: status=%d body=%s", i, w.Code, w.Body.String())
			}
		}
		if len(aclTrajectoryIDs) != 1 {
			t.Fatalf("writeTrajectoryAcls calls = %d, want 1 across 2 turns", len(aclTrajectoryIDs))
		}
		if len(genTrajectoryIDs) != 2 || aclTrajectoryIDs[0] != genTrajectoryIDs[0] || genTrajectoryIDs[0] != genTrajectoryIDs[1] {
			t.Fatalf("trajectory mismatch: acl=%v gen=%v", aclTrajectoryIDs, genTrajectoryIDs)
		}
		if !strings.Contains(aclUAs[0], "(aidev_client; os_type=linux; arch=amd64;") {
			t.Fatalf("writeTrajectoryAcls User-Agent = %q", aclUAs[0])
		}
	})

	t.Run("acl_failure_does_not_block_generation", func(t *testing.T) {
		aclCalls := 0
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, ":writeTrajectoryAcls") {
				aclCalls++
				return antigravityTestResponse(http.StatusInternalServerError, `{"error":"boom"}`), nil
			}
			sse := "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"still-ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
				Request:    req,
			}, nil
		})
		account := &Account{
			Type: AccountTypeAntigravity, ID: "ag-acl-err", AccessToken: "token",
			ExpiresAt: time.Now().Add(time.Hour), PlanType: "g1-pro-tier",
			google: googleAccountState{ProjectID: "project", ModelRateLimits: map[string]time.Time{}},
		}
		pool := newPoolState([]*Account{account}, false)
		registerTestAntigravityModels(pool.antigravity, account.ID, "gemini-3.8-flash-high")
		h := &proxyHandler{
			cfg:       &config{maxAttempts: 1, requestTimeout: time.Second, streamTimeout: time.Second, disableRefresh: true},
			pool:      pool,
			registry:  NewProviderRegistry(nil, nil, nil, NewAntigravityProvider(daily, production)),
			transport: transport,
		}
		body := `{"model":"antigravity/gemini-3.8-flash-high","input":"hello","stream":false}`
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		w := httptest.NewRecorder()
		if !h.handleAntigravityProxy(w, r, []byte(body), "antigravity/gemini-3.8-flash-high", "conv-acl-err", "user", "origin", "127.0.0.1", "req", "") || w.Code != http.StatusOK {
			t.Fatalf("generation failed after ACL error: status=%d body=%s", w.Code, w.Body.String())
		}
		if aclCalls != 1 {
			t.Fatalf("aclCalls = %d, want 1", aclCalls)
		}
	})
}
