package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeZAITokens struct {
	t *testing.T

	mu        sync.Mutex
	keys      []map[string]any
	issue     func(n int) (int, any)
	logins    atomic.Int32
	locates   atomic.Int32
	creates   atomic.Int32
	issues    atomic.Int32
	issueGate chan struct{}
	headers   map[string]string
	bodies    map[string]map[string]any
}

func newFakeZAITokens(t *testing.T) *fakeZAITokens {
	return &fakeZAITokens{
		t:       t,
		keys:    []map[string]any{{"name": "other", "apiKey": "other-id"}, {"name": "codex-pool", "apiKey": "key-1"}},
		headers: map[string]string{},
		bodies:  map[string]map[string]any{},
		issue: func(n int) (int, any) {
			return 200, map[string]any{"code": 200, "data": map[string]any{
				"enable": true, "accessToken": fmt.Sprintf("pat-%d", n), "tokenType": "Bearer",
				"expiresIn": 3600, "expiresAt": time.Now().Add(time.Hour).Unix(),
			}}
		},
	}
}

func (f *fakeZAITokens) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.headers[r.Method+" "+r.URL.Path] = r.Header.Get("Authorization")
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.bodies[r.Method+" "+r.URL.Path] = body
	keys := f.keys
	f.mu.Unlock()
	write := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	const keysPath = "/api/biz/v1/organization/org-1/projects/proj-1/api_keys"
	switch {
	case r.URL.Path == "/api/auth/z/login":
		n := f.logins.Add(1)
		write(200, map[string]any{"code": 0, "data": map[string]any{"access_token": fmt.Sprintf("business-%d", n), "expires_in": 7200}})
	case r.URL.Path == "/api/biz/customer/getCustomerInfo":
		f.locates.Add(1)
		write(200, map[string]any{"code": 200, "data": map[string]any{"organizations": []any{map[string]any{
			"organizationId": "org-1", "organizationName": "默认机构",
			"projects": []any{map[string]any{"projectId": "team", "projectType": 2}, map[string]any{"projectId": "proj-1", "projectName": "默认项目", "projectType": 1}},
		}}}})
	case r.URL.Path == keysPath && r.Method == http.MethodGet:
		write(200, map[string]any{"code": 200, "data": keys})
	case r.URL.Path == keysPath && r.Method == http.MethodPost:
		f.creates.Add(1)
		write(200, map[string]any{"code": 200, "data": map[string]any{"apiKey": "key-new"}})
	case strings.Contains(r.URL.Path, "/copy/"):
		f.t.Errorf("Copy Secret was requested: %s", r.URL.Path)
		write(500, map[string]any{})
	case strings.HasPrefix(r.URL.Path, keysPath+"/") && strings.HasSuffix(r.URL.Path, "/access_tokens"):
		if f.issueGate != nil {
			<-f.issueGate
		}
		status, answer := f.issue(int(f.issues.Add(1)))
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "0")
		}
		write(status, answer)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		write(404, map[string]any{})
	}
}

func newTestZAIProjectTokens(t *testing.T, fake *fakeZAITokens) (*zaiProjectTokens, *[]time.Duration) {
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	tokens := newZAIProjectTokens(server.URL, server.Client().Transport)
	var waits []time.Duration
	tokens.sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	tokens.jitter = func(time.Duration) time.Duration { return 0 }
	return tokens, &waits
}

func TestZAIProjectTokenUsesExistingKeyWithZCodeHeaders(t *testing.T) {
	fake := newFakeZAITokens(t)
	tokens, _ := newTestZAIProjectTokens(t, fake)
	token, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err != nil {
		t.Fatal(err)
	}
	if token.Token != "pat-1" || token.Location != (zaiTokenLocation{"org-1", "proj-1", "key-1"}) {
		t.Fatalf("unexpected token %+v", token)
	}
	if time.Until(token.ExpiresAt) > time.Hour || time.Until(token.ExpiresAt) < 59*time.Minute {
		t.Fatalf("token expiry %v", token.ExpiresAt)
	}
	const keys = "/api/biz/v1/organization/org-1/projects/proj-1/api_keys"
	want := map[string]string{
		"POST /api/auth/z/login":                "",
		"GET /api/biz/customer/getCustomerInfo": "business-1",
		"GET " + keys:                           "Bearer business-1",
		"POST " + keys + "/key-1/access_tokens": "Bearer business-1",
	}
	for request, authorization := range want {
		if got, ok := fake.headers[request]; !ok || got != authorization {
			t.Errorf("%s Authorization = %q (seen %v), want %q", request, got, ok, authorization)
		}
	}
	if body := fake.bodies["POST "+keys+"/key-1/access_tokens"]; body["clientType"] != zaiProjectTokenClient || body["clientVersion"] != zaiProjectTokenClientVer {
		t.Errorf("token request body %v", body)
	}
	if body := fake.bodies["POST /api/auth/z/login"]; body["token"] != "oauth-1" {
		t.Errorf("business login body %v", body)
	}
	if fake.creates.Load() != 0 {
		t.Error("created a key although codex-pool exists")
	}
}

func TestZAIProjectTokenCreatesCodingPlanKey(t *testing.T) {
	fake := newFakeZAITokens(t)
	fake.keys = []map[string]any{{"name": "zcode-api-key", "apiKey": "zcode-id"}}
	tokens, _ := newTestZAIProjectTokens(t, fake)
	token, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err != nil {
		t.Fatal(err)
	}
	if token.Location.APIKeyID != "key-new" || fake.creates.Load() != 1 {
		t.Fatalf("location %+v, creates %d", token.Location, fake.creates.Load())
	}
	body := fake.bodies["POST /api/biz/v1/organization/org-1/projects/proj-1/api_keys"]
	if body["name"] != "codex-pool" || body["usageScene"] != float64(1) {
		t.Fatalf("create body %v", body)
	}
}

func TestZAIProjectTokenRefusesNamedKeyWithoutID(t *testing.T) {
	fake := newFakeZAITokens(t)
	fake.keys = []map[string]any{{"name": "codex-pool", "apiKey": ""}}
	tokens, _ := newTestZAIProjectTokens(t, fake)
	_, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err == nil || !strings.Contains(err.Error(), "ambiguous_key") || fake.creates.Load() != 0 || fake.issues.Load() != 0 {
		t.Fatalf("err %v, creates %d, issues %d", err, fake.creates.Load(), fake.issues.Load())
	}
}

func TestZAIProjectTokenEnableFlag(t *testing.T) {
	fake := newFakeZAITokens(t)
	fake.issue = func(int) (int, any) {
		return 200, map[string]any{"code": "0", "data": map[string]any{"enable": false}}
	}
	tokens, _ := newTestZAIProjectTokens(t, fake)
	if _, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{}); err == nil || !strings.Contains(err.Error(), "token_disabled") || !zaiTokenRejected(err) {
		t.Fatalf("enable:false gave %v", err)
	}

	omitted := newFakeZAITokens(t)
	omitted.issue = func(int) (int, any) {
		return 200, map[string]any{"code": 0, "data": map[string]any{
			"accessToken": "pat-omitted", "tokenType": "Bearer", "expiresIn": 600, "expiresAt": time.Now().Add(10 * time.Minute).Unix(),
		}}
	}
	tokens, _ = newTestZAIProjectTokens(t, omitted)
	if token, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{}); err != nil || token.Token != "pat-omitted" {
		t.Fatalf("omitted enable gave %+v %v", token, err)
	}
}

func TestZAIProjectTokenNotFoundForgetsKeyID(t *testing.T) {
	fake := newFakeZAITokens(t)
	fake.issue = func(n int) (int, any) {
		if n == 1 {
			return 404, map[string]any{"code": 404}
		}
		return 200, map[string]any{"code": 200, "data": map[string]any{"accessToken": "pat-2", "tokenType": "Bearer", "expiresIn": 3600, "expiresAt": time.Now().Add(time.Hour).Unix()}}
	}
	tokens, _ := newTestZAIProjectTokens(t, fake)
	hint := zaiTokenLocation{"org-1", "proj-1", "stale-key"}
	if _, err := tokens.Resolve(context.Background(), "acc", "oauth-1", hint); err == nil || !strings.Contains(err.Error(), "http_404") {
		t.Fatalf("first resolve: %v", err)
	}
	if fake.locates.Load() != 0 {
		t.Fatal("the persisted key location was not used")
	}
	token, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err != nil || token.Location.APIKeyID != "key-1" || fake.locates.Load() != 1 {
		t.Fatalf("relocated token %+v, err %v, locates %d", token, err, fake.locates.Load())
	}
}

func TestZAIProjectTokenRetriesTransientOnce(t *testing.T) {
	for _, status := range []int{429, 503} {
		fake := newFakeZAITokens(t)
		fail := fake.issue
		fake.issue = func(n int) (int, any) {
			if n == 1 {
				return status, map[string]any{"code": status}
			}
			return fail(n)
		}
		tokens, waits := newTestZAIProjectTokens(t, fake)
		if token, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{}); err != nil || token.Token != "pat-2" {
			t.Fatalf("HTTP %d: %+v %v", status, token, err)
		}
		if fake.issues.Load() != 2 || len(*waits) != 1 || (*waits)[0] < zaiTokenMinRetryWait || (*waits)[0] > zaiTokenMaxRetryWait {
			t.Fatalf("HTTP %d: issues %d waits %v", status, fake.issues.Load(), *waits)
		}

		always := newFakeZAITokens(t)
		always.issue = func(int) (int, any) { return status, map[string]any{"code": status} }
		tokens, _ = newTestZAIProjectTokens(t, always)
		if _, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{}); err == nil || always.issues.Load() != 2 {
			t.Fatalf("HTTP %d twice: err %v issues %d", status, err, always.issues.Load())
		}
	}
}

func TestZAIBusinessTokenRenewedOnceAfterUnauthorized(t *testing.T) {
	fake := newFakeZAITokens(t)
	pass := fake.issue
	fake.issue = func(n int) (int, any) {
		if n == 1 {
			return 401, map[string]any{"code": 401}
		}
		return pass(n)
	}
	tokens, _ := newTestZAIProjectTokens(t, fake)
	token, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err != nil || token.Token != "pat-2" || fake.logins.Load() != 2 {
		t.Fatalf("token %+v err %v logins %d", token, err, fake.logins.Load())
	}

	twice := newFakeZAITokens(t)
	twice.issue = func(int) (int, any) { return 401, map[string]any{"code": 401} }
	tokens, _ = newTestZAIProjectTokens(t, twice)
	if _, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{}); err == nil || !zaiTokenRejected(err) || twice.logins.Load() != 2 || twice.issues.Load() != 2 {
		t.Fatalf("second 401: err %v logins %d issues %d", err, twice.logins.Load(), twice.issues.Load())
	}
}

func TestZAIProjectTokenForbiddenIsNotRetried(t *testing.T) {
	fake := newFakeZAITokens(t)
	fake.issue = func(int) (int, any) { return 403, map[string]any{"code": 403} }
	tokens, waits := newTestZAIProjectTokens(t, fake)
	_, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err == nil || !zaiTokenRejected(err) || fake.issues.Load() != 1 || fake.logins.Load() != 1 || len(*waits) != 0 {
		t.Fatalf("err %v issues %d logins %d waits %v", err, fake.issues.Load(), fake.logins.Load(), *waits)
	}
}

func TestZAIProjectTokenConcurrentCallersShareOneIssue(t *testing.T) {
	fake := newFakeZAITokens(t)
	fake.issueGate = make(chan struct{})
	tokens, _ := newTestZAIProjectTokens(t, fake)
	var wg sync.WaitGroup
	results := make(chan string, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
			if err != nil {
				t.Error(err)
			}
			results <- token.Token
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(fake.issueGate)
	wg.Wait()
	close(results)
	for token := range results {
		if token != "pat-1" {
			t.Fatalf("caller got %q", token)
		}
	}
	if fake.issues.Load() != 1 || fake.logins.Load() != 1 {
		t.Fatalf("issues %d logins %d", fake.issues.Load(), fake.logins.Load())
	}
}

func TestZAIProjectTokenCallerCancelDoesNotCancelSharedIssue(t *testing.T) {
	fake := newFakeZAITokens(t)
	fake.issueGate = make(chan struct{})
	tokens, _ := newTestZAIProjectTokens(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := tokens.Resolve(ctx, "acc", "oauth-1", zaiTokenLocation{})
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("cancelled caller got %v", err)
	}
	close(fake.issueGate)
	token, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err != nil || token.Token != "pat-1" || fake.issues.Load() != 1 {
		t.Fatalf("token %+v err %v issues %d", token, err, fake.issues.Load())
	}
}

func TestZAIProjectTokenErrorsCarryNoUpstreamText(t *testing.T) {
	fake := newFakeZAITokens(t)
	fake.issue = func(int) (int, any) {
		return 400, map[string]any{"code": 1234, "msg": "SECRET-BODY business-1 key-1"}
	}
	tokens, _ := newTestZAIProjectTokens(t, fake)
	_, err := tokens.Resolve(context.Background(), "acc", "oauth-secret", zaiTokenLocation{})
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, leaked := range []string{"SECRET-BODY", "business-1", "key-1", "oauth-secret", "1234"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("error %q contains %q", err, leaked)
		}
	}
	if err.Error() != "Z.ai project token: http_400" {
		t.Fatalf("error %q", err)
	}
}

func TestZAIProjectTokenCachesAndRenewsBeforeExpiry(t *testing.T) {
	fake := newFakeZAITokens(t)
	tokens, _ := newTestZAIProjectTokens(t, fake)
	now := time.Now()
	tokens.now = func() time.Time { return now }
	first, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err != nil {
		t.Fatal(err)
	}
	again, _ := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if again.Token != first.Token || fake.issues.Load() != 1 {
		t.Fatalf("cached token not reused: %q vs %q, issues %d", again.Token, first.Token, fake.issues.Load())
	}
	if want := first.ExpiresAt.Add(-zaiTokenRefreshLead); !first.RenewAt.Equal(want) || !again.RenewAt.Equal(want) {
		t.Fatalf("renew at %v / %v, want %v", first.RenewAt, again.RenewAt, want)
	}
	now = first.ExpiresAt.Add(-zaiTokenRefreshLead + time.Second)
	renewed, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err != nil || renewed.Token == first.Token || fake.issues.Load() != 2 {
		t.Fatalf("token near expiry not renewed: %+v %v issues %d", renewed, err, fake.issues.Load())
	}
	if fake.logins.Load() != 1 || fake.locates.Load() != 1 {
		t.Fatalf("business JWT or location not cached: logins %d locates %d", fake.logins.Load(), fake.locates.Load())
	}
}

func TestZAIProjectTokenKeepsValidTokenWhenRenewalFailsTransiently(t *testing.T) {
	fake := newFakeZAITokens(t)
	pass := fake.issue
	fake.issue = func(n int) (int, any) {
		if n == 2 {
			return 503, map[string]any{"code": 503}
		}
		return pass(n)
	}
	tokens, waits := newTestZAIProjectTokens(t, fake)
	now := time.Now()
	tokens.now = func() time.Time { return now }
	first, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err != nil {
		t.Fatal(err)
	}
	now = first.ExpiresAt.Add(-time.Minute)
	kept, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	if err != nil || kept.Token != first.Token || len(*waits) != 0 {
		t.Fatalf("renewal failure: %+v %v waits %v", kept, err, *waits)
	}
	if want := now.Add(zaiTokenDeferredRetry); !kept.RenewAt.Equal(want) {
		t.Fatalf("deferred renew at %v, want %v", kept.RenewAt, want)
	}
	if _, _ = tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{}); fake.issues.Load() != 2 {
		t.Fatalf("renewal retried without pause: issues %d", fake.issues.Load())
	}
	now = now.Add(zaiTokenDeferredRetry + time.Second)
	if renewed, err := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{}); err != nil || renewed.Token != "pat-3" {
		t.Fatalf("renewal after pause: %+v %v", renewed, err)
	}
}

func TestZAIProjectTokenInvalidateOnlyDropsRefusedToken(t *testing.T) {
	fake := newFakeZAITokens(t)
	tokens, _ := newTestZAIProjectTokens(t, fake)
	first, _ := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{})
	tokens.Invalidate("acc", "some-older-token")
	if again, _ := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{}); again.Token != first.Token {
		t.Fatal("a late refusal of another token dropped the current one")
	}
	tokens.Invalidate("acc", first.Token)
	if again, _ := tokens.Resolve(context.Background(), "acc", "oauth-1", zaiTokenLocation{}); again.Token == first.Token || fake.issues.Load() != 2 {
		t.Fatalf("refused token reused: %q issues %d", again.Token, fake.issues.Load())
	}
}

func TestZAIProjectTokenRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	cases := map[string]time.Duration{
		"":                              0,
		"1":                             time.Second,
		"0.5":                           500 * time.Millisecond,
		"-3":                            0,
		"Sat, 05 Dec 2026 12:01:00 GMT": time.Minute,
		"garbage":                       0,
	}
	for value, want := range cases {
		if got := zaiRetryAfter(value, now); got != want {
			t.Errorf("zaiRetryAfter(%q) = %v, want %v", value, got, want)
		}
	}
}
