package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-pool-proxy/internal/credstore"
	"codex-pool-proxy/internal/poolid"
	"codex-pool-proxy/internal/recenterrors"
)

// TestAntigravityCLISmokeChain simulates the Antigravity CLI (agy) in Gemini
// API key mode: requests go to GOOGLE_GEMINI_BASE_URL/v1beta/... with the
// GEMINI_API_KEY as x-goog-api-key, must authenticate through the passport
// client credential, and must reach the Antigravity upstream account.
func TestAntigravityCLISmokeChain(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	const jwtSecret = "agy-e2e-secret"

	// The same account ID is used for the model snapshot and the pool account
	// so the scheduler resolves models through the real registry association
	// (Supports/DiscoveryAvailability).
	const accountID = "agy-e2e-account"
	rt := newAntigravityRuntime()
	rt.models.ReplaceAccount(accountID, AntigravityAccountSnapshot{
		FetchedAt:  time.Now(),
		Deprecated: map[string]string{"gemini-3.1-pro-high": "gemini-pro-agent"},
		Models: map[string]AntigravityModelInfo{
			"gemini-3.8-flash-high": {ID: "gemini-3.8-flash-high", DisplayName: "Gemini 3.8 Flash (High)"},
			"gemini-pro-agent":      {ID: "gemini-pro-agent", DisplayName: "Gemini 3.1 Pro (High)"},
			"gemini-4-neon-xhigh":   {ID: "gemini-4-neon-xhigh", DisplayName: "Gemini 4 Neon (XHigh)"},
			"gemini-3.1-flash-lite": {ID: "gemini-3.1-flash-lite", DisplayName: "Gemini 3.1 Flash Lite"},
		},
	})

	var mu sync.Mutex
	upstreamCalls := make(map[string]int)
	upstreamModels := make(map[string]bool)
	upstreamAuth := ""
	upstreamModel := ""

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readAntigravityTestBody(t, r)
		var envelope struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &envelope)
		mu.Lock()
		upstreamCalls[r.URL.Path]++
		upstreamModels[envelope.Model] = true
		upstreamAuth = r.Header.Get("Authorization")
		upstreamModel = envelope.Model
		mu.Unlock()
		if r.URL.Path == "/v1internal:countTokens" {
			var count struct {
				Request struct {
					Model    string            `json:"model"`
					Contents []json.RawMessage `json:"contents"`
				} `json:"request"`
			}
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&count); err != nil || count.Request.Model != "models/gemini-3.8-flash-high" || len(count.Request.Contents) != 1 {
				http.Error(w, "invalid Code Assist countTokens request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"totalTokens":7}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"response":{"responseId":"anti-1","candidates":[{"content":{"role":"model","parts":[{"text":"pool-ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}}`+"\n\n")
	}))
	defer upstream.Close()

	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatalf("newPassportStore: %v", err)
	}
	principal, _, client, _, err := passport.createGuest("operator", "agy tester", "A", nil)
	if err != nil {
		t.Fatalf("createGuest: %v", err)
	}
	identity := poolid.Join(principal.ID, client.ID)
	apiKey := generateGeminiAPIKey(jwtSecret, &PoolUser{ID: identity, Email: "agy@pool.local", PlanType: "pro", CreatedAt: time.Now()})

	upstreamBase, _ := url.Parse(upstream.URL)
	antigravity := NewAntigravityProvider(upstreamBase, upstreamBase)
	antigravity.runtime = rt
	registry := NewProviderRegistry(
		NewCodexProvider(upstreamBase, upstreamBase, nil),
		NewClaudeProvider(upstreamBase),
		NewGeminiProvider(upstreamBase, upstreamBase),
		antigravity,
	)
	antiAcc := &Account{Type: AccountTypeAntigravity, ID: accountID, AccessToken: "anti-token", google: googleAccountState{ProjectID: "proj-1"}, PlanType: "pro"}
	h := &proxyHandler{
		passportConfig: passportConfig{jwtSecret: jwtSecret},
		cfg: &config{
			requestTimeout:       5 * time.Second,
			streamTimeout:        5 * time.Second,
			maxInMemoryBodyBytes: 4 << 20,
			maxAttempts:          1,
			disableRefresh:       true,
		},
		transport: http.DefaultTransport,
		pool:      newPoolState([]*Account{antiAcc}, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
		passport:  passport,
	}
	h.pool.antigravity = rt
	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	get := func(path string, key string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, proxy.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set("x-goog-api-key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	post := func(path string, key string, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, proxy.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("x-goog-api-key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Model discovery (agy startup / models listing).
	resp := get("/v1beta/models", apiKey)
	modelsBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1beta/models status = %d body=%s", resp.StatusCode, modelsBody)
	}
	if !strings.Contains(string(modelsBody), "models/gemini-3.8-flash-high") {
		t.Fatalf("model catalog missing antigravity slug:\n%s", modelsBody)
	}

	// 2. Invalid keys are rejected before reaching the upstream.
	bad := get("/v1beta/models", "AIzaSy-pool-bogus.1.bogus")
	badBody, _ := io.ReadAll(bad.Body)
	bad.Body.Close()
	if bad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bogus key status = %d body=%s", bad.StatusCode, badBody)
	}

	// 3. generateContent routes to the upstream account with its credentials.
	contents := `{"contents":[{"role":"user","parts":[{"text":"Reply with exactly: pool-ok"}]}]}`
	resp = post("/v1beta/models/gemini-3.1-pro-high:generateContent", apiKey, contents)
	genBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("generateContent status = %d body=%s", resp.StatusCode, genBody)
	}
	if !strings.Contains(string(genBody), "pool-ok") {
		t.Fatalf("generateContent response missing upstream text:\n%s", genBody)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("generateContent Content-Type = %q", ct)
	}
	mu.Lock()
	if upstreamCalls["/v1internal:streamGenerateContent"] != 1 || upstreamAuth != "Bearer anti-token" {
		t.Fatalf("upstream call = %v auth = %q", upstreamCalls, upstreamAuth)
	}
	if upstreamModel != "gemini-pro-agent" {
		t.Fatalf("deprecated alias gemini-3.1-pro-high resolved upstream to %q, want gemini-pro-agent", upstreamModel)
	}
	mu.Unlock()

	// 4. streamGenerateContent streams the Gemini SSE passthrough.
	resp = post("/v1beta/models/gemini-3.8-flash-high:streamGenerateContent", apiKey, contents)
	streamBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("streamGenerateContent status = %d body=%s", resp.StatusCode, streamBody)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("streamGenerateContent Content-Type = %q", ct)
	}
	if !strings.Contains(string(streamBody), "data: ") || !strings.Contains(string(streamBody), "pool-ok") {
		t.Fatalf("stream response missing SSE payload:\n%s", streamBody)
	}

	// The public and Code Assist endpoints count the same original contents.
	resp = post("/v1beta/models/gemini-3.8-flash-high:countTokens", apiKey, contents)
	countBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("countTokens status = %d body=%s", resp.StatusCode, countBody)
	}
	if !strings.Contains(string(countBody), "totalTokens") {
		t.Fatalf("countTokens response missing token count:\n%s", countBody)
	}
	mu.Lock()
	if upstreamCalls["/v1internal:countTokens"] != 1 {
		t.Fatalf("upstream calls = %v", upstreamCalls)
	}
	mu.Unlock()
	for path, body := range map[string]string{
		"/v1beta/models/gemini-3.8-flash-high:countTokens": `{"generateContentRequest":` + contents + `}`,
		"/v1internal:countTokens":                          `{"request":{"model":"models/gemini-3.8-flash-high","contents":[{"parts":[{"text":"test"}]}]}}`,
	} {
		resp = post(path, apiKey, body)
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || string(got) != `{"totalTokens":7}` {
			t.Fatalf("%s status=%d body=%s err=%v", path, resp.StatusCode, got, err)
		}
	}

	// 6. agy sends the base model and carries the tier as a thinking level.
	tiered := `{"contents":[{"role":"user","parts":[{"text":"Reply with exactly: pool-ok"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"XHIGH"}}}`
	resp = post("/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse", apiKey, tiered)
	tieredBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("base model with thinking level status = %d body=%s", resp.StatusCode, tieredBody)
	}
	mu.Lock()
	if upstreamModel != "gemini-4-neon-xhigh" {
		t.Fatalf("gemini-4-neon with thinkingLevel XHIGH resolved upstream to %q, want gemini-4-neon-xhigh", upstreamModel)
	}
	mu.Unlock()

	resp = post("/v1beta/models/gemini-3.1-flash-lite-preview:streamGenerateContent?alt=sse", apiKey, contents)
	monitorBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(monitorBody), "pool-ok") {
		t.Fatalf("Flash Lite monitor status = %d body=%s", resp.StatusCode, monitorBody)
	}
	mu.Lock()
	monitorModel := upstreamModel
	mu.Unlock()
	if monitorModel != "gemini-3.1-flash-lite" {
		t.Fatalf("Flash Lite monitor reached upstream as %q", monitorModel)
	}

	t.Run("installed CLI during account reload", func(t *testing.T) {
		cli := os.Getenv("AGY_E2E_BINARY")
		if cli == "" {
			t.Skip("set AGY_E2E_BINARY to exercise the installed Antigravity CLI")
		}
		dir := t.TempDir()
		accountDir := filepath.Join(dir, "antigravity")
		if err := os.Mkdir(accountDir, 0700); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := rt.models.AccountSnapshot(accountID)
		data, err := json.Marshal(AntigravityAuthJSON{AccessToken: "test", ProjectID: "proj-1", ModelSnapshot: &snapshot})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(accountDir, accountID+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
		vault := credstore.Vault{Store: inspectingReloadStore{beforeDecode: func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, cli, "-p", "Reply only with pool-ok. Do not use tools.", "--model", "gemini-4-neon-xhigh", "--output-format", "json")
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "GOOGLE_GEMINI_BASE_URL="+proxy.URL, "GEMINI_API_KEY="+apiKey)
			output, err := cmd.Output()
			if err != nil {
				t.Fatalf("agy failed: %v, output: %.600s", err, output)
			}
			if !json.Valid(output) || !bytes.Contains(output, []byte("pool-ok")) {
				t.Fatalf("unexpected agy output: %.600s", output)
			}
		}}}
		if _, err := loadPool(dir, registry, vault); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		// agy 1.6.0 also asks its safety monitors, so the prompt's model has to
		// be among the upstream calls rather than the last one.
		if !upstreamModels["gemini-4-neon-xhigh"] {
			t.Fatalf("agy never reached upstream as gemini-4-neon-xhigh during reload: %v", upstreamModels)
		}
	})

	t.Run("one-shot monitors at conversation capacity", func(t *testing.T) {
		// Fill the principal's slots: monitors must take none, and a new
		// conversation, whose model pin rides on its conversation pin, then
		// evicts exactly the oldest conversation instead of failing.
		slots := func() int {
			h.pool.mu.RLock()
			defer h.pool.mu.RUnlock()
			return len(h.pool.convPin) - len(h.pool.pinRidersLocked(identity, ""))
		}
		for i := 0; slots() < maxPinsPerPrincipal; i++ {
			if err := h.pool.pinForUser(identity, fmt.Sprintf("existing-%d", i), accountID); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 3; i++ {
			body := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"You are a safety and security rater overseeing Jetski, trajectory %d"}]}],"generationConfig":{"thinkingConfig":{}}}`, i)
			resp := post("/v1beta/models/gemini-3.1-flash-lite-preview:streamGenerateContent", apiKey, body)
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || !bytes.Contains(got, []byte("pool-ok")) {
				t.Fatalf("monitor %d: %d %s", i, resp.StatusCode, got)
			}
		}
		// agy titles a new conversation with a one-shot call; it must not
		// open a conversation of its own either.
		for i := 0; i < 3; i++ {
			body := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"first message %d"}]}],"systemInstruction":{"parts":[{"text":"You are a conversation title generator. The message provided is a transcript of a USER's request."}]},"generationConfig":{"thinkingConfig":{}}}`, i)
			resp := post("/v1beta/models/gemini-3.1-flash-lite-preview:streamGenerateContent", apiKey, body)
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || !bytes.Contains(got, []byte("pool-ok")) {
				t.Fatalf("title %d: %d %s", i, resp.StatusCode, got)
			}
		}
		if got := slots(); got != maxPinsPerPrincipal {
			t.Fatalf("monitors or titles took slots: %d, want %d", got, maxPinsPerPrincipal)
		}
		h.pool.mu.RLock()
		oldest := h.pool.oldestPrincipalPinLocked(identity, "")
		h.pool.mu.RUnlock()
		resp := post("/v1beta/models/gemini-4-neon-xhigh:streamGenerateContent", apiKey, strings.ReplaceAll(contents, "pool-ok", "new conversation"))
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !bytes.Contains(got, []byte("pool-ok")) {
			t.Fatalf("a full pin quota refused a new conversation: %d %s", resp.StatusCode, got)
		}
		if got := slots(); got != maxPinsPerPrincipal {
			t.Fatalf("slots = %d, want the quota of %d after evicting the oldest", got, maxPinsPerPrincipal)
		}
		h.pool.mu.RLock()
		defer h.pool.mu.RUnlock()
		if _, ok := h.pool.convPin[oldest]; ok || oldest == "" {
			t.Fatalf("the principal's oldest pin %q was not evicted", oldest)
		}
		modelPins := 0
		for id := range h.pool.convPin {
			if base, ok := antigravityModelPinBase(id); ok {
				if _, pinned := h.pool.convPin[base]; !pinned {
					t.Fatalf("model pin %q outlived its conversation", id)
				}
				modelPins++
			}
		}
		if modelPins == 0 {
			t.Fatal("the new conversation has no model pin")
		}
	})
}

func TestAntigravityTieredModelResolvesThinkingLevel(t *testing.T) {
	rt := newAntigravityRuntime()
	rt.models.ReplaceAccount("acct", AntigravityAccountSnapshot{
		FetchedAt: time.Now(),
		Models: map[string]AntigravityModelInfo{
			"gemini-4-neon-high":     {ID: "gemini-4-neon-high"},
			"gemini-4-neon-xhigh":    {ID: "gemini-4-neon-xhigh"},
			"gemini-3.1-flash-lite":  {ID: "gemini-3.1-flash-lite"},
			"gemini-3.8-flash-low":   {ID: "gemini-3.8-flash-low"},
			"gemini-3.8-flash-high":  {ID: "gemini-3.8-flash-high"},
			"gemini-3.9-pro-preview": {ID: "gemini-3.9-pro-preview"},
		},
	})
	withLevel := func(level string) []byte {
		return []byte(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"` + level + `"}}}`)
	}
	cases := []struct {
		name, model string
		body        []byte
		want        string
	}{
		{"base plus level", "gemini-4-neon", withLevel("XHIGH"), "gemini-4-neon-xhigh"},
		{"code assist envelope", "gemini-4-neon", []byte(`{"request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}}`), "gemini-4-neon-high"},
		{"prefixed base", "antigravity/gemini-4-neon", withLevel("HIGH"), "antigravity/gemini-4-neon-high"},
		{"already tiered", "gemini-4-neon-high", withLevel("XHIGH"), "gemini-4-neon-high"},
		{"unknown tier", "gemini-4-neon", withLevel("LOW"), "gemini-4-neon"},
		{"no thinking level", "gemini-4-neon", []byte(`{"contents":[]}`), "gemini-4-neon"},
		{"other provider model", "gpt-6.2-astra", withLevel("HIGH"), "gpt-6.2-astra"},
		{"preview build", "gemini-3.1-flash-lite-preview", []byte(`{"contents":[]}`), "gemini-3.1-flash-lite"},
		{"preview build with unknown tier", "gemini-3.1-flash-lite-preview", withLevel("MINIMAL"), "gemini-3.1-flash-lite"},
		{"preview build keeps known tier", "gemini-3.8-flash-preview", withLevel("LOW"), "gemini-3.8-flash-low"},
		{"catalog preview id unchanged", "gemini-3.9-pro-preview", withLevel("HIGH"), "gemini-3.9-pro-preview"},
		{"unknown preview unchanged", "gemini-9-preview", withLevel("HIGH"), "gemini-9-preview"},
	}
	for _, c := range cases {
		if got := antigravityTieredModel(rt, c.model, c.body); got != c.want {
			t.Errorf("%s: antigravityTieredModel(%q) = %q, want %q", c.name, c.model, got, c.want)
		}
	}
	if got := antigravityTieredModel(nil, "gemini-4-neon", withLevel("XHIGH")); got != "gemini-4-neon" {
		t.Errorf("nil runtime changed the model to %q", got)
	}
}

func TestDerivedGeminiConversationIDFollowsTheFirstUserTurn(t *testing.T) {
	turn := func(texts ...string) map[string]any {
		contents := make([]any, 0, len(texts))
		for i, text := range texts {
			role := "user"
			if i%2 == 1 {
				role = "model"
			}
			contents = append(contents, map[string]any{"role": role, "parts": []any{map[string]any{"text": text}}})
		}
		return map[string]any{"contents": contents}
	}
	const path = "/v1beta/models/gemini-4-neon:streamGenerateContent"
	first := derivedGeminiConversationID(path, "user-a", turn("fix the build"))
	const flashPath = "/v1beta/models/gemini-3.1-flash-lite-preview:streamGenerateContent"
	if got := derivedGeminiConversationID(flashPath, "user-a", turn("fix the build")); got != first {
		t.Fatalf("ordinary Flash Lite chat lost its conversation: %q", got)
	}
	const sonarPath = "/v1beta/models/gemini-4-hydrogen-sonar:streamGenerateContent"
	if got := derivedGeminiConversationID(sonarPath, "user-a", turn("evaluate this trajectory")); got != "" {
		t.Fatalf("one-shot Sonar evaluation created a conversation: %q", got)
	}
	if got := derivedGeminiConversationID(sonarPath, "user-a", turn("fix the build", "done", "run tests")); got != first {
		t.Fatalf("multi-turn Sonar chat lost its conversation: %q", got)
	}
	if first == "" {
		t.Fatal("no conversation id derived for a native Gemini request")
	}
	if later := derivedGeminiConversationID(path, "user-a", turn("fix the build", "done", "now run the tests")); later != first {
		t.Fatalf("later turn of the same conversation derived %q, want %q", later, first)
	}
	envelope := map[string]any{"model": "gemini-4-neon", "request": turn("fix the build")}
	if got := derivedGeminiConversationID("/v1internal:streamGenerateContent", "user-a", envelope); got != first {
		t.Fatalf("Code Assist envelope derived %q, want %q", got, first)
	}
	if other := derivedGeminiConversationID(path, "user-b", turn("fix the build")); other == first {
		t.Fatal("two callers with the same first turn share a conversation id")
	}
	if other := derivedGeminiConversationID(path, "user-a", turn("write the docs")); other == first {
		t.Fatal("two conversations with different first turns share a conversation id")
	}
	if got := derivedGeminiConversationID("/v1/chat/completions", "user-a", turn("fix the build")); got != "" {
		t.Fatalf("non-Gemini path derived %q", got)
	}
	if got := derivedGeminiConversationID(path, "user-a", map[string]any{"contents": []any{}}); got != "" {
		t.Fatalf("request without a user turn derived %q", got)
	}
}

// TestAntigravityCLIConversationStaysOnItsAccount reproduces the Antigravity
// CLI, which sends no conversation id: a later turn must stay on the account
// that served the first one even when another account now scores higher.
func TestAntigravityCLIConversationStaysOnItsAccount(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	const jwtSecret = "agy-pin-secret"
	rt := newAntigravityRuntime()
	for _, id := range []string{"agy-pin-a", "agy-pin-b"} {
		rt.models.ReplaceAccount(id, AntigravityAccountSnapshot{
			FetchedAt: time.Now(),
			Models:    map[string]AntigravityModelInfo{"gemini-4-neon-xhigh": {ID: "gemini-4-neon-xhigh"}},
		})
	}

	var mu sync.Mutex
	var served []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		served = append(served, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"response":{"responseId":"anti-1","candidates":[{"content":{"role":"model","parts":[{"text":"pool-ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}}`+"\n\n")
	}))
	defer upstream.Close()

	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatalf("newPassportStore: %v", err)
	}
	principal, _, client, _, err := passport.createGuest("operator", "agy pin tester", "A", nil)
	if err != nil {
		t.Fatalf("createGuest: %v", err)
	}
	apiKey := generateGeminiAPIKey(jwtSecret, &PoolUser{ID: poolid.Join(principal.ID, client.ID), Email: "agy@pool.local", PlanType: "pro", CreatedAt: time.Now()})

	upstreamBase, _ := url.Parse(upstream.URL)
	accountA := &Account{Type: AccountTypeAntigravity, ID: "agy-pin-a", AccessToken: "token-a", google: googleAccountState{ProjectID: "proj-a"}, PlanType: "pro"}
	accountB := &Account{Type: AccountTypeAntigravity, ID: "agy-pin-b", AccessToken: "token-b", google: googleAccountState{ProjectID: "proj-b"}, PlanType: "pro"}
	h := &proxyHandler{
		passportConfig: passportConfig{jwtSecret: jwtSecret},
		cfg:            &config{requestTimeout: 5 * time.Second, streamTimeout: 5 * time.Second, maxInMemoryBodyBytes: 4 << 20, maxAttempts: 1, disableRefresh: true},
		transport:      http.DefaultTransport,
		pool:           newPoolState([]*Account{accountA, accountB}, false),
		registry:       NewProviderRegistry(NewCodexProvider(upstreamBase, upstreamBase, nil), NewClaudeProvider(upstreamBase), NewGeminiProvider(upstreamBase, upstreamBase), NewAntigravityProvider(upstreamBase, upstreamBase)),
		metrics:        newMetrics(),
		recent:         recenterrors.New(5),
		passport:       passport,
	}
	h.pool.antigravity = rt
	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	send := func(body string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d body=%s", resp.StatusCode, respBody)
		}
		mu.Lock()
		defer mu.Unlock()
		return served[len(served)-1]
	}
	const level = `"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"XHIGH"}}`
	first := send(`{"contents":[{"role":"user","parts":[{"text":"refactor the parser"}]}],` + level + `}`)

	// Degrade the serving account so new conversations rotate away from it.
	// Without a pin the next turn would move to the other account too.
	servedAccount, otherAccount := accountA, accountB
	if first == "Bearer token-b" {
		servedAccount, otherAccount = accountB, accountA
	}
	servedAccount.mu.Lock()
	servedAccount.Penalty = 10
	servedAccount.mu.Unlock()
	atomic.StoreInt64(&servedAccount.Inflight, 1000)
	defer func() {
		atomic.StoreInt64(&servedAccount.Inflight, 0)
		servedAccount.mu.Lock()
		servedAccount.Penalty = 0
		servedAccount.mu.Unlock()
	}()

	second := send(`{"contents":[{"role":"user","parts":[{"text":"refactor the parser"}]},{"role":"model","parts":[{"text":"done"}]},{"role":"user","parts":[{"text":"now add tests"}]}],` + level + `}`)
	if second != first {
		t.Fatalf("second turn moved from %q to %q (other account %s)", first, second, otherAccount.ID)
	}

	// A different conversation is free to use the better-scored account.
	third := send(`{"contents":[{"role":"user","parts":[{"text":"write the release notes"}]}],` + level + `}`)
	if third != "Bearer "+otherAccount.AccessToken {
		t.Fatalf("new conversation used %q, want the higher-scored %s", third, otherAccount.ID)
	}
}

// TestAntigravityGatewayModeChain simulates the Antigravity CLI (agy) in
// gateway mode: the pool key is a Bearer token, every request is marked as
// Antigravity, the CLI lists only the pool's Antigravity catalog, and a
// catalog model named like a Claude model still reaches the Antigravity
// account.
func TestAntigravityGatewayModeChain(t *testing.T) {
	t.Setenv("POOL_AUTH_ENCRYPTION_KEY", "test-passport-encryption-key")
	const jwtSecret = "agy-gateway-secret"
	const accountID = "agy-gateway-account"
	rt := newAntigravityRuntime()
	rt.models.ReplaceAccount(accountID, AntigravityAccountSnapshot{
		FetchedAt: time.Now(),
		Models: map[string]AntigravityModelInfo{
			"claude-opus-5-5":       {ID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5"},
			"gemini-3.1-flash-lite": {ID: "gemini-3.1-flash-lite", DisplayName: "Gemini 3.1 Flash Lite"},
			"gemini-4-helium-high":  {ID: "gemini-4-helium-high", DisplayName: "Gemini 4 Helium (High)", Recommended: true},
		},
	})

	var mu sync.Mutex
	upstreamCalls := make(map[string]int)
	upstreamModels := make(map[string]bool)
	var upstreamHeaders []http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			Model string `json:"model"`
		}
		body := readAntigravityTestBody(t, r)
		_ = json.Unmarshal(body, &envelope)
		mu.Lock()
		upstreamCalls[r.URL.Path]++
		upstreamModels[envelope.Model] = true
		upstreamHeaders = append(upstreamHeaders, r.Header.Clone())
		mu.Unlock()
		if r.URL.Path == "/v1internal:countTokens" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"totalTokens":7}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"response":{"responseId":"anti-1","candidates":[{"content":{"role":"model","parts":[{"text":"pool-ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}}`+"\n\n")
	}))
	defer upstream.Close()

	store := testUsageStore(t)
	passport, err := newPassportStore(store.db)
	if err != nil {
		t.Fatalf("newPassportStore: %v", err)
	}
	principal, _, client, _, err := passport.createGuest("operator", "agy gateway tester", "A", nil)
	if err != nil {
		t.Fatalf("createGuest: %v", err)
	}
	apiKey := generateGeminiAPIKey(jwtSecret, &PoolUser{ID: poolid.Join(principal.ID, client.ID), Email: "agy@pool.local", PlanType: "pro", CreatedAt: time.Now()})

	upstreamBase, _ := url.Parse(upstream.URL)
	antigravity := NewAntigravityProvider(upstreamBase, upstreamBase)
	antigravity.runtime = rt
	registry := NewProviderRegistry(
		NewCodexProvider(upstreamBase, upstreamBase, nil),
		NewClaudeProvider(upstreamBase),
		NewGeminiProvider(upstreamBase, upstreamBase),
		antigravity,
	)
	antiAcc := &Account{Type: AccountTypeAntigravity, ID: accountID, AccessToken: "anti-token", google: googleAccountState{ProjectID: "proj-1"}, PlanType: "pro"}
	h := &proxyHandler{
		passportConfig: passportConfig{jwtSecret: jwtSecret},
		cfg: &config{
			requestTimeout:       5 * time.Second,
			streamTimeout:        5 * time.Second,
			maxInMemoryBodyBytes: 4 << 20,
			maxAttempts:          1,
			disableRefresh:       true,
		},
		transport: http.DefaultTransport,
		pool:      newPoolState([]*Account{antiAcc}, false),
		registry:  registry,
		metrics:   newMetrics(),
		recent:    recenterrors.New(5),
		passport:  passport,
	}
	h.pool.antigravity = rt
	proxy := httptest.NewServer(testPoolAuthenticatedHandler(t, h))
	defer proxy.Close()

	do := func(method, path, key string, marked bool, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, proxy.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		if marked {
			req.Header.Set(antigravityGatewayHeader, "antigravity")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(got)
	}

	// X-Pool-Client routes inside the pool only: Google sees just the headers
	// the pool puts on its own request. The caller holds mu.
	assertUpstreamCarriesNoPoolHeaders := func(stage string) {
		t.Helper()
		names := make(map[string]bool)
		for _, header := range upstreamHeaders {
			for name, values := range header {
				names[name] = true
				if strings.HasPrefix(strings.ToLower(name), "x-pool-") {
					t.Fatalf("%s: %s reached the upstream", stage, name)
				}
				for _, value := range values {
					if strings.Contains(value, apiKey) {
						t.Fatalf("%s: header %s carried the pool key upstream", stage, name)
					}
				}
			}
		}
		t.Logf("%s: upstream headers %v", stage, slices.Sorted(maps.Keys(names)))
	}

	status, catalog := do(http.MethodGet, "/v1beta/models?pageSize=1000", apiKey, true, "")
	if status != http.StatusOK {
		t.Fatalf("gateway GET /v1beta/models status = %d body=%s", status, catalog)
	}
	var listed struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(catalog), &listed); err != nil {
		t.Fatalf("decode gateway catalog: %v", err)
	}
	var names []string
	for _, model := range listed.Models {
		names = append(names, model.Name)
	}
	if want := []string{"models/gemini-4-helium-high", "models/gemini-3.1-flash-lite", "models/claude-opus-5-5"}; !slices.Equal(names, want) {
		t.Fatalf("gateway catalog = %v, want %v", names, want)
	}
	if status, _ := do(http.MethodGet, "/v1beta/models?pageSize=1000", "AIzaSy-pool-bogus.1.bogus", true, ""); status != http.StatusUnauthorized {
		t.Fatalf("bogus Bearer key status = %d, want 401", status)
	}

	contents := `{"contents":[{"role":"user","parts":[{"text":"Reply with exactly: pool-ok"}]}]}`
	status, stream := do(http.MethodPost, "/v1beta/models/claude-opus-5-5:streamGenerateContent?alt=sse", apiKey, true, contents)
	if status != http.StatusOK || !strings.Contains(stream, "pool-ok") {
		t.Fatalf("claude-opus-5-5 stream status = %d body=%s", status, stream)
	}
	mu.Lock()
	if upstreamCalls["/v1internal:streamGenerateContent"] != 1 || upstreamModels["claude-opus-5-5"] != true {
		t.Fatalf("upstream calls = %v models = %v, want one Antigravity call for claude-opus-5-5", upstreamCalls, upstreamModels)
	}
	assertUpstreamCarriesNoPoolHeaders("http")
	mu.Unlock()

	t.Run("installed CLI", func(t *testing.T) {
		cli := os.Getenv("AGY_E2E_BINARY")
		if cli == "" {
			t.Skip("set AGY_E2E_BINARY to exercise the installed Antigravity CLI")
		}
		// The same isolation as agy-pool: only the gateway variables reach the
		// CLI and --settings undoes any modelProvider of the user's own file.
		settings := filepath.Join(t.TempDir(), "agy-settings.json")
		if err := os.WriteFile(settings, []byte("{\n  \"modelProvider\": null\n}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		env := make([]string, 0, len(os.Environ())+4)
		for _, entry := range os.Environ() {
			if strings.HasPrefix(entry, "AGY_LLM_GATEWAY_") || strings.HasPrefix(entry, "GEMINI_API_KEY=") || strings.HasPrefix(entry, "GOOGLE_GEMINI_BASE_URL=") {
				continue
			}
			env = append(env, entry)
		}
		env = append(env,
			"AGY_LLM_GATEWAY_URL="+proxy.URL,
			"AGY_LLM_GATEWAY_API_KEY="+apiKey,
			"AGY_LLM_GATEWAY_HEADERS="+antigravityGatewayHeader+": antigravity",
		)
		mu.Lock()
		upstreamCalls, upstreamModels, upstreamHeaders = map[string]int{}, map[string]bool{}, nil
		mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, cli, "--settings", settings, "-p", "Reply only with pool-ok. Do not use tools.", "--model", "claude-opus-5-5", "--output-format", "json")
		cmd.Dir = t.TempDir()
		cmd.Env = env
		output, err := cmd.Output()
		if err != nil {
			t.Fatalf("agy failed: %v, output: %.600s", err, output)
		}
		if !json.Valid(output) || !strings.Contains(string(output), "pool-ok") {
			t.Fatalf("unexpected agy output: %.600s", output)
		}
		mu.Lock()
		defer mu.Unlock()
		if !upstreamModels["claude-opus-5-5"] {
			t.Fatalf("agy never reached upstream as claude-opus-5-5: calls=%v models=%v", upstreamCalls, upstreamModels)
		}
		for path := range upstreamCalls {
			if !strings.HasPrefix(path, "/v1internal:") {
				t.Fatalf("agy request left the Antigravity upstream: %s", path)
			}
		}
		assertUpstreamCarriesNoPoolHeaders("installed CLI")
	})
}
