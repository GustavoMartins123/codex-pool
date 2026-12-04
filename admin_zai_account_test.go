package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

// zaiNoQuotaBody is how Z.ai refuses a valid key whose account has neither
// an active Coding Plan nor balance.
const zaiNoQuotaBody = `{"type":"error","error":{"type":"rate_limit_error","code":"1113","message":"[1113][Insufficient balance or no resource package. Please recharge.][req-1]"},"request_id":"req-1"}`

func TestZAIErrorCode(t *testing.T) {
	for body, want := range map[string]string{
		zaiNoQuotaBody: "1113",
		`{"error":{"code":"1113","message":"Insufficient balance"}}`: "1113",
		`{"error":{"code":1305,"message":"overloaded"}}`:             "1305",
		`{"code":500,"msg":"no coding plan","success":false}`:        "500",
		`{"error":{"message":"no code"}}`:                            "",
		`<html>bad gateway</html>`:                                   "",
	} {
		if got := zaiErrorCode([]byte(body)); got != want {
			t.Errorf("zaiErrorCode(%s) = %q, want %q", body, got, want)
		}
	}
}

func TestZAIKeyWithoutPlanOrBalanceIsAClientError(t *testing.T) {
	base, _ := url.Parse("https://api.z.ai/api/anthropic")
	h := &proxyHandler{cfg: &config{poolDir: t.TempDir(), zaiBase: base}, registry: NewProviderRegistry(nil, nil, nil, NewZAIProvider(base)), transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return zaiTestResponse(http.StatusTooManyRequests, zaiNoQuotaBody), nil
	})}
	attachContributionFixture(t, h, "operator")
	rec := httptest.NewRecorder()
	request := contributionRequestActor(httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/add", strings.NewReader(`{"api_key":"key-id.secret"}`)), "operator")
	request.Header.Set("Content-Type", "application/json")
	h.handleZAIAdd(rec, request)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), zaiNoQuotaMessage) || !strings.Contains(rec.Body.String(), "Insufficient balance") {
		t.Fatalf("key add without plan or balance = %d %s", rec.Code, rec.Body.String())
	}
	if err := h.validateZAICodingPlanKey(t.Context(), "key-id.secret"); err == nil || !strings.Contains(err.Error(), zaiNoQuotaMessage) {
		t.Fatalf("plan key check without plan or balance = %v", err)
	}
}

func TestZAIRequestAcceptsStringSuccessCodes(t *testing.T) {
	answer := ""
	h := &proxyHandler{transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return zaiTestResponse(http.StatusOK, answer), nil
	})}
	var data struct {
		Value int `json:"value"`
	}
	for _, body := range []string{`{"code":"200","data":{"value":1}}`, `{"code":"0","data":{"value":1}}`, `{"code":200,"data":{"value":1}}`} {
		answer, data.Value = body, 0
		if err := h.zaiRequest(context.Background(), http.MethodGet, "https://api.z.ai/x", "", nil, &data); err != nil || data.Value != 1 {
			t.Fatalf("%s: value %d, err %v", body, data.Value, err)
		}
	}
	for _, body := range []string{`{"code":"500","msg":"refused","data":{"value":1}}`, `{"code":200,"success":false,"data":{"value":1}}`, `{"data":{"value":1}}`} {
		answer = body
		if err := h.zaiRequest(context.Background(), http.MethodGet, "https://api.z.ai/x", "", nil, &data); err == nil {
			t.Fatalf("%s was accepted", body)
		}
	}
}

func TestZAIPersonalProject(t *testing.T) {
	project := func(id, name, kind string) zaiCustomerProject {
		return zaiCustomerProject{ID: id, Name: name, Type: json.RawMessage(kind)}
	}
	cases := []struct {
		name          string
		organizations []zaiCustomerOrganization
		org, project  string
		ok            bool
	}{
		{"single personal project", []zaiCustomerOrganization{{ID: "org-1", Projects: []zaiCustomerProject{project("p-1", "", "1")}}}, "org-1", "p-1", true},
		{"team projects are skipped", []zaiCustomerOrganization{{ID: "org-1", Projects: []zaiCustomerProject{project("team", "", `"2"`), project("p-1", "", "1")}}}, "org-1", "p-1", true},
		{"only team projects", []zaiCustomerOrganization{{ID: "org-1", Projects: []zaiCustomerProject{project("team", "", "2")}}}, "", "", false},
		{"default organization and project win", []zaiCustomerOrganization{
			{ID: "org-a", Name: "Side", Projects: []zaiCustomerProject{project("p-a", "", "1")}},
			{ID: "org-b", Name: "默认机构", Projects: []zaiCustomerProject{project("p-b1", "Other", "1"), project("p-b2", "默认项目", "1")}},
		}, "org-b", "p-b2", true},
		{"first project without defaults", []zaiCustomerOrganization{
			{ID: "org-a", Projects: []zaiCustomerProject{project("p-a1", "", "1"), project("p-a2", "", "1")}},
			{ID: "org-b", Projects: []zaiCustomerProject{project("p-b", "", "1")}},
		}, "org-a", "p-a1", true},
		{"entries without IDs are skipped", []zaiCustomerOrganization{
			{ID: " ", Name: "默认机构", Projects: []zaiCustomerProject{project("p-x", "", "1")}},
			{ID: "org-1", Projects: []zaiCustomerProject{project("", "默认项目", "1"), project(" p-1 ", "", "")}},
		}, "org-1", "p-1", true},
		{"no organizations", nil, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			org, project, ok := zaiPersonalProject(tc.organizations)
			if org != tc.org || project != tc.project || ok != tc.ok {
				t.Fatalf("zaiPersonalProject = %q %q %v, want %q %q %v", org, project, ok, tc.org, tc.project, tc.ok)
			}
		})
	}
}

func TestZAIOAuthRenewsRefusedBusinessTokenAndCreatesCodingPlanKey(t *testing.T) {
	base, err := url.Parse("https://api.z.ai/api/anthropic")
	if err != nil {
		t.Fatal(err)
	}
	logins := 0
	created := false
	h := &proxyHandler{
		cfg:      &config{poolDir: t.TempDir(), zaiBase: base},
		registry: NewProviderRegistry(nil, nil, nil, NewZAIProvider(base)),
		pool:     newPoolState(nil, false),
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v1/oauth/cli/poll/flow-123":
				return zaiTestResponse(200, `{"code":0,"data":{"status":"ready","token":"jwt","zai":{"access_token":"oauth-token"},"user":{"user_id":"user-1","email":"user@example.com"}}}`), nil
			case "/api/auth/z/login":
				logins++
				if logins == 1 {
					return zaiTestResponse(200, `{"code":0,"data":{"access_token":"stale-business-token"}}`), nil
				}
				return zaiTestResponse(200, `{"code":"200","data":{"access_token":"business-token"}}`), nil
			case "/api/biz/customer/getCustomerInfo":
				switch req.Header.Get("Authorization") {
				case "stale-business-token", "Bearer stale-business-token":
					return zaiTestResponse(http.StatusUnauthorized, `{"code":401,"msg":"token expired"}`), nil
				case "business-token":
					return zaiTestResponse(200, `{"code":0,"data":{"organizations":[{"organizationId":"org-1","organizationName":"默认机构","projects":[{"projectId":"team-1","projectType":2},{"projectId":"project-1","projectName":"默认项目","projectType":"1"}]}]}}`), nil
				}
				t.Fatalf("customer info sent Authorization %q", req.Header.Get("Authorization"))
			case "/api/biz/v1/organization/org-1/projects/project-1/api_keys":
				if req.Header.Get("Authorization") != "Bearer business-token" {
					t.Fatalf("key management sent Authorization %q", req.Header.Get("Authorization"))
				}
				if req.Method == http.MethodGet {
					return zaiTestResponse(200, `{"code":0,"data":[{"name":"other","apiKey":"other-id"}]}`), nil
				}
				body, _ := io.ReadAll(req.Body)
				var create struct {
					Name       string `json:"name"`
					UsageScene int    `json:"usageScene"`
				}
				if err := json.Unmarshal(body, &create); err != nil || create.Name != zaiKeyName || create.UsageScene != zaiCodingPlanUsageScene {
					t.Fatalf("key creation body %s", body)
				}
				created = true
				return zaiTestResponse(200, `{"code":0,"data":{"apiKey":"key-id"}}`), nil
			case "/api/biz/v1/organization/org-1/projects/project-1/api_keys/key-id/access_tokens":
				return zaiProjectTokenResponse(t, req, "business-token", "project-token"), nil
			case "/api/biz/subscription/list":
				if req.Header.Get("Authorization") != "Bearer project-token" {
					return zaiTestResponse(http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`), nil
				}
				return zaiTestResponse(200, `{"code":200,"data":[{"productId":"coding-plan","status":"VALID","inCurrentPeriod":true}]}`), nil
			case "/api/anthropic/v1/messages":
				if req.Header.Get("Authorization") != "Bearer project-token" {
					t.Fatal("model request did not use the linked account key")
				}
				return zaiTestResponse(200, `{"content":[]}`), nil
			}
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
			return nil, nil
		}),
	}
	request := httptest.NewRequest(http.MethodPost, "/api/pool/accounts/zai/login/poll", nil)
	request = request.WithContext(context.WithValue(request.Context(), providerContributionActorKey{}, "member-a"))
	attachContributionFixture(t, h, "member-a")
	result, err := h.pollZAILogin(request, "flow-123", "poll-token")
	if err != nil {
		t.Fatal(err)
	}
	if logins != 2 || !created {
		t.Fatalf("business logins %d, key created %v", logins, created)
	}
	data, err := h.cfg.vault.ReadAccountFile(filepath.Join(h.cfg.poolDir, "zai", result.accountID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var account ZAIAuthJSON
	if err := json.Unmarshal(data, &account); err != nil {
		t.Fatal(err)
	}
	if account.APIKey != "project-token" || account.BusinessToken != "business-token" || account.OAuthToken != "oauth-token" {
		t.Fatal("linked account did not keep the renewed business token and the project token")
	}
	if account.OrganizationID != "org-1" || account.ProjectID != "project-1" || account.KeyID != "key-id" || account.APIKeyExpiresAt == "" {
		t.Fatalf("linked account did not keep the key location: %+v", account)
	}
}

func TestZAICustomerInfoFallsBackToBearerToken(t *testing.T) {
	var sent []string
	h := &proxyHandler{transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/biz/customer/getCustomerInfo":
			sent = append(sent, req.Header.Get("Authorization"))
			if req.Header.Get("Authorization") != "Bearer business-token" {
				return zaiTestResponse(http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`), nil
			}
			return zaiTestResponse(200, `{"code":0,"data":{"organizations":[{"organizationId":"org-1","projects":[{"projectId":"project-1","projectType":1}]}]}}`), nil
		case "/api/biz/v1/organization/org-1/projects/project-1/api_keys":
			return zaiTestResponse(200, `{"code":0,"data":[{"name":"codex-pool","apiKey":"key-id"}]}`), nil
		}
		t.Fatalf("unexpected request: %s", req.URL)
		return nil, nil
	})}
	location, err := h.zaiAccountKeyLocation(context.Background(), "business-token")
	if err != nil || location != (zaiKeyLocation{organizationID: "org-1", projectID: "project-1", keyID: "key-id"}) {
		t.Fatalf("location %+v, err %v", location, err)
	}
	if strings.Join(sent, "|") != "business-token|Bearer business-token" {
		t.Fatalf("customer info Authorization attempts: %v", sent)
	}
}

func TestZAIOAuthStopsAfterSecondRefusedBusinessToken(t *testing.T) {
	logins := 0
	h := &proxyHandler{transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/v1/oauth/cli/poll/flow-123":
			return zaiTestResponse(200, `{"code":0,"data":{"status":"ready","token":"jwt","zai":{"access_token":"oauth-token"},"user":{"user_id":"user-1"}}}`), nil
		case "/api/auth/z/login":
			logins++
			return zaiTestResponse(200, `{"code":0,"data":{"access_token":"business-token"}}`), nil
		case "/api/biz/customer/getCustomerInfo":
			return zaiTestResponse(http.StatusUnauthorized, `{"code":401,"msg":"token expired"}`), nil
		}
		t.Fatalf("unexpected request: %s", req.URL)
		return nil, nil
	})}
	_, err := h.pollZAILogin(httptest.NewRequest(http.MethodPost, "/", nil), "flow-123", "poll-token")
	if !zaiUnauthorized(err) || logins != 2 {
		t.Fatalf("err %v after %d business logins, want a 401 after 2", err, logins)
	}
}
