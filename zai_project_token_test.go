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

// zaiProjectTokenResponse answers a project token request after checking
// that it carries the business token and identifies the client.
func zaiProjectTokenResponse(t *testing.T, req *http.Request, businessToken, token string) *http.Response {
	t.Helper()
	if req.Method != http.MethodPost {
		t.Fatalf("project token requested with %s", req.Method)
	}
	if req.Header.Get("Authorization") != "Bearer "+businessToken {
		return zaiTestResponse(http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`)
	}
	body, _ := io.ReadAll(req.Body)
	var client struct {
		ClientType    string `json:"clientType"`
		ClientVersion string `json:"clientVersion"`
	}
	if err := json.Unmarshal(body, &client); err != nil || client.ClientType == "" || client.ClientVersion == "" {
		t.Fatalf("project token request body %s", body)
	}
	expiresAt := time.Now().Add(10 * time.Minute).Unix()
	return zaiTestResponse(http.StatusOK, fmt.Sprintf(`{"code":200,"data":{"enable":true,"accessToken":%q,"tokenType":"Bearer","expiresIn":600,"expiresAt":%d}}`, token, expiresAt))
}

func TestIssueZAIProjectToken(t *testing.T) {
	location := zaiKeyLocation{organizationID: "org-1", projectID: "project-1", keyID: "key-id"}
	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"valid", `{"code":200,"data":{"accessToken":"t","tokenType":"Bearer","expiresIn":600,"expiresAt":%d}}`, false},
		{"disabled", `{"code":200,"data":{"enable":false}}`, true},
		{"empty token", `{"code":200,"data":{"enable":true,"accessToken":" ","tokenType":"Bearer","expiresIn":600,"expiresAt":%d}}`, true},
		{"wrong type", `{"code":200,"data":{"enable":true,"accessToken":"t","tokenType":"Basic","expiresIn":600,"expiresAt":%d}}`, true},
		{"no lifetime", `{"code":200,"data":{"enable":true,"accessToken":"t","tokenType":"Bearer","expiresIn":0,"expiresAt":%d}}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if strings.Contains(body, "%d") {
				body = fmt.Sprintf(body, time.Now().Add(time.Hour).Unix())
			}
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/api/biz/v1/organization/org-1/projects/project-1/api_keys/key-id/access_tokens" {
					t.Fatalf("unexpected request: %s", req.URL)
				}
				return zaiTestResponse(http.StatusOK, body), nil
			})}
			issued, err := issueZAIProjectToken(context.Background(), client, location, "business-token")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("accepted %s", body)
				}
				return
			}
			if err != nil || issued.token != "t" {
				t.Fatalf("issued %+v, err %v", issued, err)
			}
			// The shorter of expiresIn and expiresAt wins.
			if left := time.Until(issued.expiresAt); left > 10*time.Minute || left < 9*time.Minute {
				t.Fatalf("token expires in %v, want about ten minutes", left)
			}
		})
	}
}

func TestZAIOAuthFallsBackToFixedKeyWhenProjectTokensAreUnavailable(t *testing.T) {
	h := &proxyHandler{transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/biz/v1/organization/org-1/projects/project-1/api_keys/key-id/access_tokens":
			return zaiTestResponse(http.StatusForbidden, `{"code":403,"msg":"forbidden"}`), nil
		case "/api/biz/v1/organization/org-1/projects/project-1/api_keys/copy/key-id":
			return zaiTestResponse(200, `{"code":0,"data":{"secretKey":"secret"}}`), nil
		}
		return zaiCustomerAndKeys(t, req), nil
	})}
	key, err := h.zaiAccountKey(context.Background(), "business-token")
	if err != nil || key.apiKey != "key-id.secret" || !key.expiresAt.IsZero() {
		t.Fatalf("key %+v, err %v", key, err)
	}
}

func TestZAIOAuthReportsBothRefusals(t *testing.T) {
	h := &proxyHandler{transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/biz/v1/organization/org-1/projects/project-1/api_keys/key-id/access_tokens":
			return zaiTestResponse(http.StatusNotFound, `{"code":404,"msg":"not found"}`), nil
		case "/api/biz/v1/organization/org-1/projects/project-1/api_keys/copy/key-id":
			return zaiTestResponse(http.StatusForbidden, `{"code":403,"msg":"请求地址不允许访问"}`), nil
		}
		return zaiCustomerAndKeys(t, req), nil
	})}
	_, err := h.zaiAccountKey(context.Background(), "business-token")
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("err %v, want both refusals", err)
	}
}

func TestZAIOAuthDoesNotFallBackOnRefusedBusinessToken(t *testing.T) {
	h := &proxyHandler{transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/access_tokens") {
			return zaiTestResponse(http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`), nil
		}
		if strings.Contains(req.URL.Path, "/copy/") {
			t.Fatal("a refused business token fell back to the fixed key")
		}
		return zaiCustomerAndKeys(t, req), nil
	})}
	if _, err := h.zaiAccountKey(context.Background(), "business-token"); !zaiUnauthorized(err) {
		t.Fatalf("err %v, want the 401", err)
	}
}

// zaiCustomerAndKeys answers the customer and key list requests of an
// account with one personal project holding the codex-pool key.
func zaiCustomerAndKeys(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	switch req.URL.Path {
	case "/api/biz/customer/getCustomerInfo":
		return zaiTestResponse(200, `{"code":0,"data":{"organizations":[{"organizationId":"org-1","projects":[{"projectId":"project-1","projectType":1}]}]}}`)
	case "/api/biz/v1/organization/org-1/projects/project-1/api_keys":
		return zaiTestResponse(200, `{"code":0,"data":[{"name":"codex-pool","apiKey":"key-id"}]}`)
	}
	t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
	return nil
}

func zaiProjectTokenAccountFile(expiresAt time.Time) []byte {
	data, _ := json.Marshal(ZAIAuthJSON{
		APIKey: "old-token", AuthType: "oauth", UserID: "user-1", PlanType: "coding_plan",
		BusinessToken: "business-token", ZCodeJWT: "jwt", OAuthToken: "oauth-token",
		OrganizationID: "org-1", ProjectID: "project-1", KeyID: "key-id",
		APIKeyExpiresAt: expiresAt.UTC().Format(time.RFC3339),
	})
	return data
}

func TestZAIProjectTokenAccountLoadsForRenewal(t *testing.T) {
	base, _ := url.Parse("https://api.z.ai/api/anthropic")
	provider := NewZAIProvider(base)
	expiresAt := time.Now().Add(time.Hour).Truncate(time.Second)
	acc, err := provider.LoadAccount("zai_a.json", "zai_a.json", zaiProjectTokenAccountFile(expiresAt))
	if err != nil || acc == nil {
		t.Fatalf("load: %v", err)
	}
	if acc.AccessToken != "old-token" || acc.RefreshToken != "business-token" || !acc.ExpiresAt.Equal(expiresAt) || !acc.zai.projectTokens() || acc.zai.oauthToken != "oauth-token" {
		t.Fatalf("loaded account %+v", acc)
	}
	if accountNeedsRefresh(acc) {
		t.Fatal("a token valid for an hour was due for renewal")
	}
	acc.ExpiresAt = time.Now().Add(time.Minute)
	if !accountNeedsRefresh(acc) {
		t.Fatal("a token expiring within the headroom was not due for renewal")
	}
	acc.LastRefresh = time.Now()
	if accountNeedsRefresh(acc) {
		t.Fatal("renewal ignored the retry interval")
	}

	var incomplete ZAIAuthJSON
	_ = json.Unmarshal(zaiProjectTokenAccountFile(expiresAt), &incomplete)
	incomplete.ProjectID = ""
	data, _ := json.Marshal(incomplete)
	if _, err := provider.LoadAccount("zai_b.json", "zai_b.json", data); err == nil {
		t.Fatal("loaded a project key without its project")
	}

	fixed, err := provider.LoadAccount("zai_c.json", "zai_c.json", []byte(`{"api_key":"key-id.secret"}`))
	if err != nil || fixed.zai.projectTokens() || fixed.RefreshToken != "" || accountNeedsRefresh(fixed) {
		t.Fatalf("fixed key account %+v, err %v", fixed, err)
	}
}

func TestZAIRefreshRenewsProjectTokenAndPersistsIt(t *testing.T) {
	base, _ := url.Parse("https://api.z.ai/api/anthropic")
	provider := NewZAIProvider(base)
	h := &proxyHandler{cfg: &config{poolDir: t.TempDir(), zaiBase: base}, registry: NewProviderRegistry(nil, nil, nil, provider), pool: newPoolState(nil, false)}
	attachContributionFixture(t, h, "member-a")
	request := contributionRequestActor(httptest.NewRequest(http.MethodPost, "/", nil), "member-a")
	var stored ZAIAuthJSON
	_ = json.Unmarshal(zaiProjectTokenAccountFile(time.Now().Add(-time.Minute)), &stored)
	accountID, err := h.contributions().save(request, AccountTypeZAI, "user-1", stored)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.cfg.poolDir, "zai", accountID+".json")
	data, err := h.cfg.vault.ReadAccountFile(path)
	if err != nil {
		t.Fatal(err)
	}
	acc, err := provider.LoadAccount(accountID+".json", path, data)
	if err != nil {
		t.Fatal(err)
	}
	acc.vault = h.cfg.vault

	logins := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/biz/v1/organization/org-1/projects/project-1/api_keys/key-id/access_tokens":
			return zaiProjectTokenResponse(t, req, "renewed-business-token", "new-token"), nil
		case "/api/auth/z/login":
			logins++
			return zaiTestResponse(200, `{"code":0,"data":{"access_token":"renewed-business-token"}}`), nil
		}
		t.Fatalf("unexpected request: %s", req.URL)
		return nil, nil
	})
	if err := provider.RefreshToken(context.Background(), acc, transport); err != nil {
		t.Fatal(err)
	}
	if logins != 1 || acc.AccessToken != "new-token" || acc.RefreshToken != "renewed-business-token" || time.Until(acc.ExpiresAt) < 9*time.Minute {
		t.Fatalf("renewed account: logins %d, token %q, business %q, expires %v", logins, acc.AccessToken, acc.RefreshToken, acc.ExpiresAt)
	}
	if err := saveAccount(nil, acc); err != nil {
		t.Fatal(err)
	}
	data, err = h.cfg.vault.ReadAccountFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := provider.LoadAccount(accountID+".json", path, data)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.AccessToken != "new-token" || reloaded.RefreshToken != "renewed-business-token" || !reloaded.ExpiresAt.Equal(acc.ExpiresAt.Truncate(time.Second)) || reloaded.zai.location != acc.zai.location {
		t.Fatalf("persisted account %+v", reloaded)
	}
}

func TestZAIRefreshLeavesFixedKeysAlone(t *testing.T) {
	acc := &Account{Type: AccountTypeZAI, AccessToken: "key-id.secret"}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("fixed key account sent %s", req.URL)
		return nil, nil
	})
	if err := NewZAIProvider(nil).RefreshToken(context.Background(), acc, transport); err != nil || acc.AccessToken != "key-id.secret" {
		t.Fatalf("token %q, err %v", acc.AccessToken, err)
	}
}

func TestRefusedZAIProjectTokenIsRenewedNotRetired(t *testing.T) {
	u := &usagePoller{pool: newPoolState(nil, false)}
	acc := &Account{Type: AccountTypeZAI, ID: "zai_a", RefreshToken: "business-token", ExpiresAt: time.Now().Add(time.Hour), LastRefresh: time.Now(), RefreshBlocked: true,
		zai: zaiAccountState{location: zaiKeyLocation{organizationID: "org-1", projectID: "project-1", keyID: "key-id"}}}
	u.retireZAIKey(acc, "401 Unauthorized")
	if acc.Dead || !acc.ExpiresAt.IsZero() || !acc.LastRefresh.IsZero() || acc.RefreshBlocked || !accountNeedsRefresh(acc) {
		t.Fatalf("project token account after refusal: dead %v, expires %v, blocked %v", acc.Dead, acc.ExpiresAt, acc.RefreshBlocked)
	}
}
