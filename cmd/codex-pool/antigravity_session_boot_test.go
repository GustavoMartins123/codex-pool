package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAntigravitySessionBootDue(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name               string
		lastBoot, lastUsed time.Time
		want               bool
	}{
		{"never booted", time.Time{}, now, true},
		{"booted and in use", now.Add(-10 * time.Minute), now.Add(-time.Minute), false},
		{"booted, not used since", now.Add(-10 * time.Minute), time.Time{}, false},
		{"idle since last use", now.Add(-2 * time.Hour), now.Add(-antigravitySessionBootIdle), true},
		{"busy past the session age", now.Add(-antigravitySessionBootMaxAge), now, true},
	} {
		if got := antigravitySessionBootDue(tc.lastBoot, tc.lastUsed, now); got != tc.want {
			t.Errorf("%s: due=%v, want %v", tc.name, got, tc.want)
		}
	}
}

type bootRecord struct {
	method, call, userAgent, contentType, auth string
	body                                       map[string]any
}

func sessionBootTestHandler(t *testing.T, boot bool, failBoot bool) (*proxyHandler, func() []bootRecord) {
	t.Helper()
	daily, _ := url.Parse("https://daily.example.test")
	production, _ := url.Parse("https://prod.example.test")
	aicode, _ := url.Parse("https://aicode.example.test")
	userInfo, _ := url.Parse("https://www.example.test/oauth2/v2/userinfo")
	var mu sync.Mutex
	var records []bootRecord
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var raw []byte
		if req.Body != nil {
			raw, _ = io.ReadAll(req.Body)
		}
		call := req.URL.Host + req.URL.Path
		if i := strings.LastIndex(req.URL.Path, ":"); i >= 0 {
			call = req.URL.Path[i+1:]
		}
		if req.URL.Host == "www.example.test" {
			call = "userinfo"
		}
		record := bootRecord{method: req.Method, call: call, userAgent: req.Header.Get("User-Agent"), contentType: req.Header.Get("Content-Type"), auth: req.Header.Get("Authorization")}
		_ = json.Unmarshal(raw, &record.body)
		mu.Lock()
		records = append(records, record)
		mu.Unlock()
		switch call {
		case "streamGenerateContent":
			sse := "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse)), Request: req}, nil
		case "writeTrajectoryAcls":
			return antigravityTestResponse(http.StatusOK, `{}`), nil
		}
		if failBoot {
			return nil, errors.New("boot endpoint down")
		}
		return antigravityTestResponse(http.StatusOK, `{}`), nil
	})
	account := &Account{
		Type: AccountTypeAntigravity, ID: "ag-boot", AccessToken: "token",
		ExpiresAt: time.Now().Add(time.Hour), PlanType: "g1-pro-tier",
		google: googleAccountState{ProjectID: "aicode-consumers", ModelRateLimits: map[string]time.Time{}},
	}
	pool := newPoolState([]*Account{account}, false)
	registerTestAntigravityModels(pool.antigravity, account.ID, "gemini-3.8-flash-high")
	h := &proxyHandler{
		cfg: &config{
			maxAttempts: 1, requestTimeout: time.Second, streamTimeout: time.Second, disableRefresh: true,
			antigravitySessionBoot: boot, antigravityAICodeBase: aicode, googleUserInfoURL: userInfo,
		},
		pool:      pool,
		registry:  NewProviderRegistry(nil, nil, nil, NewAntigravityProvider(daily, production)),
		transport: transport,
	}
	return h, func() []bootRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]bootRecord(nil), records...)
	}
}

func sessionBootTurn(t *testing.T, h *proxyHandler, conversation string) {
	t.Helper()
	body := `{"model":"antigravity/gemini-3.8-flash-high","input":"hello","stream":false}`
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	w := httptest.NewRecorder()
	if !h.handleAntigravityProxy(w, r, []byte(body), "antigravity/gemini-3.8-flash-high", conversation, "user", "origin", "127.0.0.1", "req", "") || w.Code != http.StatusOK {
		t.Fatalf("turn failed: status=%d body=%s", w.Code, w.Body.String())
	}
}

func bootCalls(records []bootRecord) []string {
	out := make([]string, 0, len(records))
	for _, record := range records {
		out = append(out, record.call)
	}
	return out
}

func TestAntigravitySessionBootReplaysAgyStartupBeforeFirstGenerate(t *testing.T) {
	h, records := sessionBootTestHandler(t, true, false)
	sessionBootTurn(t, h, "conv-boot")
	sessionBootTurn(t, h, "conv-boot")
	sessionBootTurn(t, h, "conv-other")

	got := records()
	// Groups as captured from agy 1.5.26; calls inside a group overlap.
	groups := [][]string{
		{"loadCodeAssist", "userinfo"},
		{"fetchAdminControls", "fetchAvailableModels", "fetchUserInfo", "retrieveUserQuotaSummary"},
		{"listExperiments", "loadCodeAssist"},
		{"fetchConfig", "fetchConfig", "fetchUserInfo", "userinfo"},
		{"loadCodeAssist"},
		{"writeTrajectoryAcls"},
		{"streamGenerateContent"},
		{"streamGenerateContent"},
		{"writeTrajectoryAcls"},
		{"streamGenerateContent"},
	}
	position := 0
	for i, want := range groups {
		if position+len(want) > len(got) {
			t.Fatalf("group %d missing; calls = %v", i, bootCalls(got))
		}
		section := bootCalls(got[position : position+len(want)])
		sort.Strings(section)
		if strings.Join(section, ",") != strings.Join(want, ",") {
			t.Fatalf("group %d = %v, want %v; calls = %v", i, section, want, bootCalls(got))
		}
		position += len(want)
	}
	if position != len(got) {
		t.Fatalf("extra calls: %v", bootCalls(got[position:]))
	}

	for _, record := range got[:13] {
		if record.auth != "Bearer token" {
			t.Fatalf("%s sent Authorization %q", record.call, record.auth)
		}
		switch record.call {
		case "userinfo":
			if record.method != http.MethodGet || record.userAgent != "" {
				t.Fatalf("userinfo must be a GET with Go's default User-Agent like agy's OAuth client: %+v", record)
			}
		case "fetchConfig":
			if record.method != http.MethodGet || record.contentType != "" || !strings.Contains(record.userAgent, "(aidev_client;") {
				t.Fatalf("fetchConfig = %+v", record)
			}
		case "loadCodeAssist":
			metadata, _ := record.body["metadata"].(map[string]any)
			if record.method != http.MethodPost || metadata["ideType"] != "ANTIGRAVITY" {
				t.Fatalf("loadCodeAssist = %+v", record)
			}
		case "fetchUserInfo":
			if !strings.Contains(record.userAgent, "datacollection_opt_in=false") || strings.Contains(record.userAgent, "telemetry_force_disabled=true") {
				t.Fatalf("fetchUserInfo User-Agent = %q", record.userAgent)
			}
		default:
			if record.method != http.MethodPost || record.body["project"] != "aicode-consumers" || !strings.Contains(record.userAgent, "(aidev_client;") || record.contentType != "application/json" {
				t.Fatalf("%s = %+v", record.call, record)
			}
		}
	}
}

func TestAntigravitySessionBootFailureNeverBlocksGeneration(t *testing.T) {
	h, records := sessionBootTestHandler(t, true, true)
	sessionBootTurn(t, h, "conv-boot")
	calls := bootCalls(records())
	if calls[len(calls)-1] != "streamGenerateContent" || len(calls) != 15 {
		t.Fatalf("calls = %v", calls)
	}
}

func TestAntigravitySessionBootDisabled(t *testing.T) {
	h, records := sessionBootTestHandler(t, false, false)
	sessionBootTurn(t, h, "conv-boot")
	if calls := bootCalls(records()); strings.Join(calls, ",") != "writeTrajectoryAcls,streamGenerateContent" {
		t.Fatalf("calls with the boot disabled = %v", calls)
	}
}

func TestAntigravitySessionBootFetchesTheProfilePictureAfterUserinfo(t *testing.T) {
	for _, tc := range []struct {
		picture string
		want    int
	}{
		{"https://lh3.googleusercontent.com/a/ACg8ocJfixture=s96-c", 2},
		{"https://evil.example.test/a/picture", 0},
		{"http://lh3.googleusercontent.com/a/plain-http", 0},
	} {
		h, _ := sessionBootTestHandler(t, true, false)
		base := h.transport
		var mu sync.Mutex
		var order []string
		var avatars []*http.Request
		h.transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			switch {
			case strings.HasSuffix(req.URL.Host, "googleusercontent.com") || req.URL.Host == "evil.example.test":
				order = append(order, "avatar")
				avatars = append(avatars, req)
				mu.Unlock()
				return antigravityTestResponse(http.StatusOK, "\x89PNG"), nil
			case req.URL.Host == "www.example.test":
				order = append(order, "userinfo")
				mu.Unlock()
				return antigravityTestResponse(http.StatusOK, `{"email":"person@example.test","picture":"`+tc.picture+`"}`), nil
			}
			mu.Unlock()
			return base.RoundTrip(req)
		})
		sessionBootTurn(t, h, "conv-avatar")

		mu.Lock()
		if len(avatars) != tc.want {
			t.Fatalf("%s: avatar fetches = %d, want %d (order %v)", tc.picture, len(avatars), tc.want, order)
		}
		for i, req := range avatars {
			if req.Method != http.MethodGet || req.URL.String() != tc.picture || req.Header.Get("Authorization") != "" || req.Header.Get("User-Agent") != "" {
				t.Fatalf("avatar request %d = %s %s auth=%q ua=%q", i, req.Method, req.URL, req.Header.Get("Authorization"), req.Header.Get("User-Agent"))
			}
		}
		for i, step := range order {
			if step == "avatar" && (i == 0 || order[i-1] != "userinfo") {
				t.Fatalf("avatar fetched without a userinfo right before it: %v", order)
			}
		}
		mu.Unlock()
	}
}
