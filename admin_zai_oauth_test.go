package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func zaiTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestZAILoginInitPollAndActor(t *testing.T) {
	var pollToken string
	h := &proxyHandler{cfg: &config{}, transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/v1/oauth/cli/init":
			pollToken = strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			if len(pollToken) != 64 {
				t.Fatal("OAuth init did not send a 32-byte poll token")
			}
			authorize := "https://chat.z.ai/api/oauth/authorize?redirect_uri=https%3A%2F%2Fzcode.z.ai%2Fapi%2Fv1%2Foauth%2Fcli%2Fcallback%2Fzai&state=test-state"
			body, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{
				"flow_id": "flow-123", "poll_token": pollToken, "authorize_url": authorize,
				"expires_at": time.Now().Add(5 * time.Minute).Unix(), "poll_interval_sec": 2,
			}})
			return zaiTestResponse(200, string(body)), nil
		case "/api/v1/oauth/cli/poll/flow-123":
			if req.Header.Get("Authorization") != "Bearer "+pollToken {
				t.Fatal("OAuth poll token changed")
			}
			return zaiTestResponse(200, `{"code":0,"data":{"status":"pending"}}`), nil
		default:
			t.Fatalf("unexpected request: %s", req.URL)
			return nil, nil
		}
	})}
	request := httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/init", strings.NewReader("{}"))
	request = request.WithContext(context.WithValue(request.Context(), providerContributionActorKey{}, "member-a"))
	recorder := httptest.NewRecorder()
	attachContributionFixture(t, h, "member-a")
	h.handleZAILoginInit(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("init status %d: %s", recorder.Code, recorder.Body.String())
	}
	var started struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &started); err != nil || started.SessionID == "" {
		t.Fatalf("missing OAuth session: %v", err)
	}
	t.Cleanup(func() {
		h.logins.zai.Lock()
		delete(h.logins.zai.byID, started.SessionID)
		h.logins.zai.Unlock()
	})
	pollBody := fmt.Sprintf(`{"session_id":%q}`, started.SessionID)
	wrong := httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/poll", strings.NewReader(pollBody))
	wrong = wrong.WithContext(context.WithValue(wrong.Context(), providerContributionActorKey{}, "member-b"))
	denied := httptest.NewRecorder()
	h.handleZAILoginPoll(denied, wrong)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("other member received status %d", denied.Code)
	}
	poll := httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/poll", strings.NewReader(pollBody))
	poll = poll.WithContext(context.WithValue(poll.Context(), providerContributionActorKey{}, "member-a"))
	status := httptest.NewRecorder()
	h.handleZAILoginPoll(status, poll)
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"status":"pending"`) {
		t.Fatalf("unexpected poll result: %d %s", status.Code, status.Body.String())
	}
}

const (
	zaiLoginPAT       = "pat-login"
	zaiLoginTokenPath = "/api/biz/v1/organization/org-1/projects/project-1/api_keys/key-id/access_tokens"
	zaiLoginQuotaBody = `{"code":200,"data":{"level":"pro","limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":12,"nextResetTime":1767225600000}]}}`
)

func zaiLoginTokenResponse(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	if req.Method != http.MethodPost || !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
		t.Fatalf("token request %s with Authorization %q", req.Method, req.Header.Get("Authorization"))
	}
	body, _ := json.Marshal(map[string]any{"code": 200, "data": map[string]any{
		"accessToken": zaiLoginPAT, "tokenType": "Bearer", "expiresIn": 3600, "expiresAt": time.Now().Add(time.Hour).Unix(),
	}})
	return zaiTestResponse(200, string(body))
}

func zaiLoginRoutes(t *testing.T, quota, model func() *http.Response) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/v1/oauth/cli/poll/flow-123":
			return zaiTestResponse(200, `{"code":0,"data":{"status":"ready","token":"jwt","zai":{"access_token":"oauth-token","refresh_token":"oauth-refresh"},"user":{"user_id":"user-1","email":"user@example.com"}}}`), nil
		case "/api/auth/z/login":
			return zaiTestResponse(200, `{"code":0,"data":{"access_token":"business-token"}}`), nil
		case "/api/biz/customer/getCustomerInfo":
			return zaiTestResponse(200, `{"code":0,"data":{"organizations":[{"organizationId":"org-1","projects":[{"projectId":"project-1","projectType":1}]}]}}`), nil
		case "/api/biz/v1/organization/org-1/projects/project-1/api_keys":
			return zaiTestResponse(200, `{"code":0,"data":[{"name":"codex-pool","apiKey":"key-id"}]}`), nil
		case zaiLoginTokenPath:
			return zaiLoginTokenResponse(t, req), nil
		case "/api/monitor/usage/quota/limit":
			if req.Header.Get("Authorization") != zaiLoginPAT {
				t.Fatalf("quota check sent Authorization %q", req.Header.Get("Authorization"))
			}
			return quota(), nil
		case "/api/biz/subscription/list":
			if req.Header.Get("Authorization") != zaiLoginPAT {
				t.Fatalf("subscription check sent Authorization %q", req.Header.Get("Authorization"))
			}
			return zaiTestResponse(200, `{"code":0,"data":[{"productId":"payg","status":"VALID","inCurrentPeriod":true}]}`), nil
		case "/api/anthropic/v1/messages":
			if req.Header.Get("X-Api-Key") != zaiLoginPAT || req.Header.Get("Authorization") != "Bearer "+zaiLoginPAT {
				t.Fatal("model check did not use the new PAT")
			}
			return model(), nil
		}
		if strings.Contains(req.URL.Path, "/copy/") {
			t.Errorf("sign-in requested Copy Secret: %s", req.URL.Path)
		} else {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL)
		}
		return zaiTestResponse(http.StatusNotFound, `{}`), nil
	}
}

func zaiLoginQuota() *http.Response   { return zaiTestResponse(200, zaiLoginQuotaBody) }
func zaiLoginModelOK() *http.Response { return zaiTestResponse(200, `{"content":[]}`) }

func TestZAIOAuthRejectsAccountWithoutIndividualPlan(t *testing.T) {
	base, _ := url.Parse("https://api.z.ai/api/anthropic")
	for name, quota := range map[string]func() *http.Response{
		"quota reports no plan": func() *http.Response { return zaiTestResponse(200, `{"code":200,"data":{"limits":[]}}`) },
		"subscription list":     func() *http.Response { return zaiTestResponse(http.StatusInternalServerError, `{}`) },
	} {
		t.Run(name, func(t *testing.T) {
			h := &proxyHandler{cfg: &config{zaiBase: base}, transport: zaiLoginRoutes(t, quota, zaiLoginModelOK)}
			_, err := h.pollZAILogin(httptest.NewRequest(http.MethodPost, "/", nil), "flow-123", "poll-token")
			if err == nil || !strings.Contains(err.Error(), "no active Individual Coding Plan") {
				t.Fatalf("expected missing plan error, got %v", err)
			}
		})
	}
}

func TestZAIOAuthRejectsPlanKeyWithoutModelAccess(t *testing.T) {
	base, err := url.Parse("https://api.z.ai/api/anthropic")
	if err != nil {
		t.Fatal(err)
	}
	h := &proxyHandler{cfg: &config{zaiBase: base}, transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/biz/subscription/list" {
			return zaiTestResponse(200, `{"code":0,"data":[{"productId":"coding-plan","status":"VALID","inCurrentPeriod":true}]}`), nil
		}
		if req.URL.Path == "/api/anthropic/v1/messages" {
			return zaiTestResponse(429, `{"error":{"code":1113}}`), nil
		}
		t.Fatalf("unexpected request: %s", req.URL)
		return nil, nil
	})}
	if err := h.validateZAICodingPlan(context.Background(), "key-id.secret"); err != nil {
		t.Fatalf("active plan was rejected: %v", err)
	}
	if err := h.validateZAICodingPlanKey(context.Background(), "key-id.secret"); err == nil {
		t.Fatal("PAYG-only key was accepted for Coding Plan traffic")
	}
}

func TestZAIOAuthPersistsLinkedCodingPlanAccount(t *testing.T) {
	base, err := url.Parse("https://api.z.ai/api/anthropic")
	if err != nil {
		t.Fatal(err)
	}
	h := &proxyHandler{
		cfg:       &config{poolDir: t.TempDir(), zaiBase: base},
		registry:  NewProviderRegistry(nil, nil, nil, NewZAIProvider(base)),
		pool:      newPoolState(nil, false),
		transport: zaiLoginRoutes(t, zaiLoginQuota, zaiLoginModelOK),
	}
	attachContributionFixture(t, h, "member-a")
	login := func() (*zaiLoginResult, ZAIAuthJSON, string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/poll", nil)
		request = request.WithContext(context.WithValue(request.Context(), providerContributionActorKey{}, "member-a"))
		result, err := h.pollZAILogin(request, "flow-123", "poll-token")
		if err != nil {
			t.Fatal(err)
		}
		if result == nil || result.accountID == "" || result.email != "user@example.com" {
			t.Fatalf("unexpected login result: %+v", result)
		}
		data, err := h.cfg.vault.ReadAccountFile(filepath.Join(h.cfg.poolDir, "zai", result.accountID+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var account ZAIAuthJSON
		if err := json.Unmarshal(data, &account); err != nil {
			t.Fatal(err)
		}
		return result, account, string(data)
	}

	first, account, raw := login()
	if account.AuthType != zaiAuthProjectToken || account.UserID != "user-1" || account.ZAIAccessToken != "oauth-token" ||
		account.OrganizationID != "org-1" || account.ProjectID != "project-1" || account.APIKeyID != "key-id" ||
		account.PlanType != "coding_plan" || account.PlanLevel != "pro" {
		t.Fatalf("persisted account = %+v", account)
	}
	for _, secret := range []string{zaiLoginPAT, "business-token", `"api_key"`, "business_token", "zcode_jwt", "oauth-refresh"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("account file holds %q: %s", secret, raw)
		}
	}
	if h.pool.count() != 1 {
		t.Fatalf("expected linked account in pool, got %d", h.pool.count())
	}

	for _, acc := range h.pool.allAccounts() {
		markZAIReloginRequired(nil, nil, acc)
	}
	second, account, _ := login()
	if second.accountID != first.accountID || h.pool.count() != 1 || account.NeedsLogin || account.Dead {
		t.Fatalf("relogin: id %s vs %s, pool %d, account %+v", second.accountID, first.accountID, h.pool.count(), account)
	}
	for _, acc := range h.pool.allAccounts() {
		if acc.NeedsLogin || acc.Dead || acc.RefreshToken != "oauth-token" {
			t.Fatalf("pool account after relogin: needs_login=%v dead=%v", acc.NeedsLogin, acc.Dead)
		}
	}
}

func TestZAILoginFlowCheckUsesServerClock(t *testing.T) {
	const pollToken = "poll-token"
	authorize := "https://chat.z.ai/api/oauth/authorize?redirect_uri=https%3A%2F%2Fzcode.z.ai%2Fapi%2Fv1%2Foauth%2Fcli%2Fcallback%2Fzai&state=s"
	now := time.Unix(1_800_000_000, 0)
	serverTime := func(offset time.Duration) *float64 {
		value := float64(now.Add(offset).Unix())
		return &value
	}
	flow := func(edit func(*zaiLoginFlow)) zaiLoginFlow {
		f := zaiLoginFlow{FlowID: "flow", AuthorizeURL: authorize, PollIntervalSec: 2, ServerTime: serverTime(0), ExpiresAt: now.Add(5 * time.Minute).Unix()}
		if edit != nil {
			edit(&f)
		}
		return f
	}
	for _, skew := range []time.Duration{15 * time.Minute, -15 * time.Minute} {
		f := flow(func(f *zaiLoginFlow) {
			f.ServerTime = serverTime(skew)
			f.ExpiresAt = now.Add(skew + 5*time.Minute).Unix()
		})
		lifetime, period, ok := f.check(pollToken, now)
		if !ok || lifetime != 5*time.Minute || period != 2 {
			t.Fatalf("skew %v: lifetime=%v period=%d ok=%v", skew, lifetime, period, ok)
		}
	}
	if lifetime, _, ok := flow(func(f *zaiLoginFlow) { f.ServerTime = nil }).check(pollToken, now); !ok || lifetime != 5*time.Minute {
		t.Fatalf("flow without server_time: lifetime=%v ok=%v", lifetime, ok)
	}
	if _, _, ok := flow(nil).check(pollToken, now); !ok {
		t.Fatal("flow that no longer echoes poll_token was rejected")
	}
	if _, _, ok := flow(func(f *zaiLoginFlow) { f.PollToken = pollToken }).check(pollToken, now); !ok {
		t.Fatal("flow echoing our poll_token was rejected")
	}
	if _, period, ok := flow(func(f *zaiLoginFlow) { f.PollIntervalSec = 30 }).check(pollToken, now); !ok || period != zaiLoginMaxPollPeriod {
		t.Fatalf("long poll interval: period=%d ok=%v", period, ok)
	}
	rejected := map[string]func(*zaiLoginFlow){
		"other poll_token": func(f *zaiLoginFlow) { f.PollToken = "someone-else" },
		"expired":          func(f *zaiLoginFlow) { f.ExpiresAt = now.Add(-time.Second).Unix() },
		"too long":         func(f *zaiLoginFlow) { f.ExpiresAt = now.Add(11 * time.Minute).Unix() },
		"no flow id":       func(f *zaiLoginFlow) { f.FlowID = " " },
		"no interval":      func(f *zaiLoginFlow) { f.PollIntervalSec = 0 },
		"other host":       func(f *zaiLoginFlow) { f.AuthorizeURL = strings.Replace(authorize, "chat.z.ai", "evil.example", 1) },
		"other redirect":   func(f *zaiLoginFlow) { f.AuthorizeURL = strings.Replace(authorize, "zcode.z.ai", "evil.example", 1) },
		"no state":         func(f *zaiLoginFlow) { f.AuthorizeURL = strings.Replace(authorize, "&state=s", "", 1) },
	}
	for name, edit := range rejected {
		if _, _, ok := flow(edit).check(pollToken, now); ok {
			t.Errorf("%s: flow was accepted", name)
		}
	}
}

func TestZAILoginInitAcceptsSkewedServerWithoutPollTokenEcho(t *testing.T) {
	h := &proxyHandler{cfg: &config{}, transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/v1/oauth/cli/init" {
			t.Fatalf("unexpected request: %s", req.URL)
		}
		server := time.Now().Add(20 * time.Minute)
		body, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{
			"flow_id": "flow-skew", "poll_interval_sec": 3,
			"authorize_url": "https://chat.z.ai/api/oauth/authorize?redirect_uri=https%3A%2F%2Fzcode.z.ai%2Fapi%2Fv1%2Foauth%2Fcli%2Fcallback%2Fzai&state=x",
			"server_time":   server.Unix(), "expires_at": server.Add(5 * time.Minute).Unix(),
		}})
		return zaiTestResponse(200, string(body)), nil
	})}
	request := httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/init", strings.NewReader("{}"))
	request = request.WithContext(context.WithValue(request.Context(), providerContributionActorKey{}, "member-a"))
	attachContributionFixture(t, h, "member-a")
	recorder := httptest.NewRecorder()
	h.handleZAILoginInit(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("init status %d: %s", recorder.Code, recorder.Body.String())
	}
	var started struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(recorder.Body.Bytes(), &started)
	h.logins.zai.Lock()
	session := h.logins.zai.byID[started.SessionID]
	delete(h.logins.zai.byID, started.SessionID)
	h.logins.zai.Unlock()
	if session == nil {
		t.Fatal("login session was not stored")
	}
	if left := time.Until(session.expiresAt); left < 4*time.Minute || left > 5*time.Minute+5*time.Second {
		t.Fatalf("session expires in %v, want about 5 minutes", left)
	}
}

func TestZAILoginPollReportsExpiredFlow(t *testing.T) {
	for _, answer := range []struct {
		status int
		body   string
	}{
		{http.StatusBadRequest, `{"code":3004,"msg":"flow expired"}`},
		{http.StatusOK, `{"code":"3004","msg":"flow expired"}`},
	} {
		h := &proxyHandler{cfg: &config{}, transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return zaiTestResponse(answer.status, answer.body), nil
		})}
		h.logins.zai.start("session-1", "member-a", &zaiLoginSession{actor: "member-a", pollToken: "poll", flowID: "flow-1", expiresAt: time.Now().Add(time.Minute), status: "pending"})
		request := httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/poll", strings.NewReader(`{"session_id":"session-1"}`))
		request = request.WithContext(context.WithValue(request.Context(), providerContributionActorKey{}, "member-a"))
		recorder := httptest.NewRecorder()
		h.handleZAILoginPoll(recorder, request)
		var status map[string]any
		_ = json.Unmarshal(recorder.Body.Bytes(), &status)
		if recorder.Code != http.StatusOK || status["status"] != "error" || status["error"] != errZAILoginExpired.Error() {
			t.Fatalf("HTTP %d answer: %d %s", answer.status, recorder.Code, recorder.Body.String())
		}
	}
}

func TestZAILoginPollReadyAcceptsCamelCaseAndRefreshToken(t *testing.T) {
	var poll zaiLoginPoll
	body := `{"status":"ready","token":" jwt ","user":{"user_id":" user-1 ","email":"a@example.com"},"zai":{"accessToken":"oauth-token","refreshToken":"refresh-token"}}`
	if err := json.Unmarshal([]byte(body), &poll); err != nil {
		t.Fatal(err)
	}
	grant, err := poll.ready()
	if err != nil || grant == nil {
		t.Fatalf("ready() = %+v, %v", grant, err)
	}
	if grant.accessToken != "oauth-token" || grant.refreshToken != "refresh-token" || grant.userID != "user-1" || grant.zcodeJWT != "jwt" {
		t.Fatalf("unexpected grant: %+v", grant)
	}
	snake := zaiLoginPoll{Status: "ready", Token: "jwt"}
	snake.User.ID = "user-1"
	snake.Zai.AccessToken = "oauth-token"
	if grant, err := snake.ready(); err != nil || grant.accessToken != "oauth-token" || grant.refreshToken != "" {
		t.Fatalf("snake case grant: %+v, %v", grant, err)
	}
	if grant, err := (zaiLoginPoll{Status: "pending"}).ready(); grant != nil || err != nil {
		t.Fatalf("pending: %+v, %v", grant, err)
	}
	incomplete := zaiLoginPoll{Status: "ready", Token: "jwt"}
	incomplete.User.ID = "user-1"
	if _, err := incomplete.ready(); err == nil {
		t.Fatal("ready answer without a Z.ai token was accepted")
	}
}

func TestZAIBoundReloginRejectsMismatchedAccountAndRecordsAudit(t *testing.T) {
	base, err := url.Parse("https://api.z.ai/api/anthropic")
	if err != nil {
		t.Fatal(err)
	}
	pollUserID := "user-1"
	zai := NewZAIProvider(base)
	h := &proxyHandler{
		cfg:      &config{poolDir: t.TempDir(), zaiBase: base},
		registry: NewProviderRegistry(nil, nil, nil, zai),
		pool:     newPoolState(nil, false),
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/v1/oauth/cli/init" {
				authorize := "https://chat.z.ai/api/oauth/authorize?redirect_uri=https%3A%2F%2Fzcode.z.ai%2Fapi%2Fv1%2Foauth%2Fcli%2Fcallback%2Fzai&state=relogin-state"
				body, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{
					"flow_id": "flow-123", "authorize_url": authorize,
					"expires_at": time.Now().Add(5 * time.Minute).Unix(), "poll_interval_sec": 2,
				}})
				return zaiTestResponse(200, string(body)), nil
			}
			if req.URL.Path == "/api/v1/oauth/cli/poll/flow-123" {
				return zaiTestResponse(200, fmt.Sprintf(`{"code":0,"data":{"status":"ready","token":"jwt","zai":{"access_token":"oauth-new"},"user":{"user_id":%q,"email":"user@example.com"}}}`, pollUserID)), nil
			}
			return zaiLoginRoutes(t, zaiLoginQuota, zaiLoginModelOK)(req)
		}),
	}
	attachContributionFixture(t, h, "member-a")
	h.pool.accountAuthority = h.passport

	// Seed the original sign-in account owned by member-a.
	seedReq := contributionRequestActor(httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/poll", nil), "member-a")
	initial, err := h.pollZAILogin(seedReq, "flow-123", "poll-token")
	if err != nil {
		t.Fatal(err)
	}
	acc := h.pool.account(initial.accountID)
	if acc == nil {
		t.Fatal("initial Z.ai account not found in pool")
	}

	// Simulate an expired login with penalty=100 and a cached PAT entry in memory.
	tokens := zai.projectTokens(h.transport)
	tokens.mu.Lock()
	tokens.accounts[zaiProjectTokenKey(acc)] = &zaiTokenAccount{oauth: "oauth-old"}
	tokens.mu.Unlock()
	markZAIReloginRequired(nil, nil, acc)

	// Block new contributions for member-a: relogin of their own account must still work.
	h.passport.mu.Lock()
	h.passport.principals["member-a"].ContributionBlocked = true
	h.passport.mu.Unlock()

	startRelogin := func(actor, accountID string) *httptest.ResponseRecorder {
		req := contributionRequestActor(httptest.NewRequest(http.MethodPost, "/api/account-relogin/zai", strings.NewReader(fmt.Sprintf(`{"account_id":%q}`, accountID))), actor)
		req.SetPathValue("provider", "zai")
		rec := httptest.NewRecorder()
		h.handleAccountRelogin(rec, req)
		return rec
	}

	// Non-owner cannot start relogin.
	addAuthorityPrincipal(t, h.passport, "member-b", PrincipalMember)
	if rec := startRelogin("member-b", acc.ID); rec.Code != http.StatusForbidden {
		t.Fatalf("non-owner relogin init = %d %s, want 403", rec.Code, rec.Body.String())
	}

	// Owner starts bound relogin.
	rec := startRelogin("member-a", acc.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner relogin init = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var started struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &started)

	// Relogin session cannot be polled on the contribution endpoint.
	wrongPath := contributionRequestActor(httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/poll", strings.NewReader(fmt.Sprintf(`{"session_id":%q}`, started.SessionID))), "member-a")
	wrongRec := httptest.NewRecorder()
	h.handleZAILoginPoll(wrongRec, wrongPath)
	if wrongRec.Code != http.StatusForbidden {
		t.Fatalf("relogin polled via contribution path = %d %s, want 403", wrongRec.Code, wrongRec.Body.String())
	}

	// Signing in with a different Z.ai user must be refused without creating a duplicate.
	pollUserID = "user-other"
	mismatchReq := contributionRequestActor(httptest.NewRequest(http.MethodPost, "/api/account-relogin/zai/poll", strings.NewReader(fmt.Sprintf(`{"session_id":%q}`, started.SessionID))), "member-a")
	mismatchReq.SetPathValue("provider", "zai")
	mismatchReq.SetPathValue("step", "poll")
	mismatchRec := httptest.NewRecorder()
	h.handleAccountRelogin(mismatchRec, mismatchReq)
	var mismatchStatus map[string]any
	_ = json.Unmarshal(mismatchRec.Body.Bytes(), &mismatchStatus)
	if mismatchStatus["status"] != "error" || !strings.Contains(fmt.Sprint(mismatchStatus["error"]), "does not match") {
		t.Fatalf("mismatched relogin = %d %s", mismatchRec.Code, mismatchRec.Body.String())
	}
	if h.pool.count() != 1 || !acc.NeedsLogin || !acc.Dead {
		t.Fatalf("mismatched relogin mutated pool: count=%d needs_login=%v dead=%v", h.pool.count(), acc.NeedsLogin, acc.Dead)
	}

	// Signing in with the matching Z.ai user updates in place, clears penalty/cache, and writes audit.
	pollUserID = "user-1"
	rec2 := startRelogin("member-a", acc.ID)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second relogin init = %d %s", rec2.Code, rec2.Body.String())
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &started)
	okReq := contributionRequestActor(httptest.NewRequest(http.MethodPost, "/api/account-relogin/zai/poll", strings.NewReader(fmt.Sprintf(`{"session_id":%q}`, started.SessionID))), "member-a")
	okReq.SetPathValue("provider", "zai")
	okReq.SetPathValue("step", "poll")
	okRec := httptest.NewRecorder()
	h.handleAccountRelogin(okRec, okReq)
	var okStatus map[string]any
	_ = json.Unmarshal(okRec.Body.Bytes(), &okStatus)
	if okStatus["status"] != "complete" || okStatus["account_id"] != acc.ID {
		t.Fatalf("matching relogin = %d %s", okRec.Code, okRec.Body.String())
	}
	acc.mu.Lock()
	dead, needsLogin, penalty, lastRefresh := acc.Dead, acc.NeedsLogin, acc.Penalty, acc.LastRefresh
	acc.mu.Unlock()
	if dead || needsLogin || penalty != 0 || lastRefresh.IsZero() {
		t.Fatalf("account after relogin: dead=%v needs_login=%v penalty=%v last_refresh=%v", dead, needsLogin, penalty, lastRefresh)
	}
	tokens.mu.Lock()
	_, stillCached := tokens.accounts[zaiProjectTokenKey(acc)]
	tokens.mu.Unlock()
	if stillCached {
		t.Fatal("stale project token cache entry survived relogin")
	}
	entries, err := h.passport.recentAudit(20)
	if err != nil {
		t.Fatal(err)
	}
	foundAudit := false
	for _, entry := range entries {
		if entry.Action == "provider.account_relogin" && entry.SubjectID == acc.ID && entry.Detail == "zai" {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("missing provider.account_relogin audit entry: %+v", entries)
	}

	// Deleting the Z.ai account purges any cached credentials in memory.
	tokens.mu.Lock()
	tokens.accounts[zaiProjectTokenKey(acc)] = &zaiTokenAccount{oauth: "oauth-new"}
	tokens.mu.Unlock()
	delReq := contributionRequestActor(httptest.NewRequest(http.MethodPost, "/api/account-table/"+acc.ID+"/delete", nil), "member-a")
	delRec := httptest.NewRecorder()
	h.handleAccountDelete(delRec, delReq, acc.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", delRec.Code, delRec.Body.String())
	}
	tokens.mu.Lock()
	_, leakedAfterDelete := tokens.accounts[zaiProjectTokenKey(acc)]
	tokens.mu.Unlock()
	if leakedAfterDelete {
		t.Fatal("Z.ai project token cache was not cleared on account delete")
	}
}
