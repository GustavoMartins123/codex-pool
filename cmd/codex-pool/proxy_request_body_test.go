package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"codex-pool-proxy/internal/poolid"
)

// bodyCall is one request the pool sent upstream, with its raw body.
type bodyCall struct {
	host   string
	path   string
	header http.Header
	body   []byte
	// timeLeft is how long the request context had before its deadline when
	// the upstream request was made; zero when it had no deadline.
	timeLeft time.Duration
}

func (c bodyCall) decoded(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(c.body, &out); err != nil {
		t.Fatalf("upstream body is not a JSON object: %v; body=%.200s", err, c.body)
	}
	return out
}

// bodyProxy is a routingProxy with a 1 KiB in-memory body limit, a 1 MiB
// disk spool limit, and a transport that keeps the raw upstream body.
type bodyProxy struct {
	*routingProxy
	bodies chan bodyCall
}

func newBodyProxy(t *testing.T) *bodyProxy {
	t.Helper()
	p := &bodyProxy{routingProxy: newRoutingProxy(t), bodies: make(chan bodyCall, 8)}
	p.handler.cfg.maxInMemoryBodyBytes = 1024
	p.handler.cfg.maxSpoolBodyBytes = 1 << 20
	p.handler.transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		call := bodyCall{host: strings.TrimSuffix(req.URL.Hostname(), ".test"), path: req.URL.Path, header: req.Header.Clone(), body: raw}
		if deadline, ok := req.Context().Deadline(); ok {
			call.timeLeft = time.Until(deadline)
		}
		p.bodies <- call
		// The answer does not matter: the tests only read the request.
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"test upstream"}}`)),
			Request:    req,
		}, nil
	})
	return p
}

// post sends body to path as subject. A chunked request has no
// Content-Length, the way streaming clients send large bodies.
func (p *bodyProxy) post(subject, path string, body []byte, chunked bool, header map[string]string) (*http.Response, string) {
	p.t.Helper()
	req, err := http.NewRequest(http.MethodPost, p.proxy.URL+path, bytes.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+generateClaudePoolToken("test-secret", subject))
	for key, value := range header {
		req.Header.Set(key, value)
	}
	if chunked {
		req.ContentLength = -1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, string(data)
}

// upstream returns the upstream request the last client request produced.
func (p *bodyProxy) upstream(resp *http.Response, responseBody string) bodyCall {
	p.t.Helper()
	select {
	case call := <-p.bodies:
		return call
	case <-time.After(2 * time.Second):
		p.t.Fatalf("no upstream request; client status=%d body=%s", resp.StatusCode, responseBody)
		return bodyCall{}
	}
}

func (p *bodyProxy) noUpstream() {
	p.t.Helper()
	select {
	case call := <-p.bodies:
		p.t.Fatalf("unexpected upstream request to %s%s", call.host, call.path)
	default:
	}
}

// largeText is bigger than the proxy's in-memory body limit.
var largeText = strings.Repeat("large body text ", 512)

func largeResponsesBody(model string, stream bool) []byte {
	body, _ := json.Marshal(map[string]any{
		"model":  model,
		"stream": stream,
		"input": []any{map[string]any{
			"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": largeText}},
		}},
	})
	return body
}

func gzipped(t *testing.T, body []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	writer := gzip.NewWriter(&out)
	if _, err := writer.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// upstreamInput returns the text of the first input message.
func upstreamInput(t *testing.T, body map[string]any) string {
	t.Helper()
	input, _ := body["input"].([]any)
	if len(input) == 0 {
		t.Fatalf("upstream input = %#v", body["input"])
	}
	message, _ := input[0].(map[string]any)
	content, _ := message["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("upstream message = %#v", message)
	}
	part, _ := content[0].(map[string]any)
	text, _ := part["text"].(string)
	return text
}

// TestProxyRequestSpoolsLargeResponsesBodies pins the disk spool for
// Responses bodies above the in-memory limit: the body reaches the upstream
// whole, with the model rewritten the way the spool does it.
func TestProxyRequestSpoolsLargeResponsesBodies(t *testing.T) {
	for _, tc := range []struct {
		name      string
		model     string
		chunked   bool
		wantModel string
	}{
		{"chunked body", "gpt-5.4", true, "gpt-5.4"},
		{"sized body", "gpt-5.4", false, "gpt-5.4"},
		{"model alias", "gpt-5.6", true, "gpt-5.6-sol"},
		// The thinking suffix is dropped and no reasoning setting is added.
		{"thinking suffix", "gpt-5.4(high)", true, "gpt-5.4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBodyProxy(t)
			resp, body := p.post("body-user", "/v1/responses", largeResponsesBody(tc.model, true), tc.chunked, nil)
			call := p.upstream(resp, body)
			got := call.decoded(t)
			if call.host != "codex" || call.path != "/responses" || got["model"] != tc.wantModel {
				t.Fatalf("upstream = %s%s model %v, want codex/responses model %s", call.host, call.path, got["model"], tc.wantModel)
			}
			if text := upstreamInput(t, got); text != largeText {
				t.Fatalf("upstream input text has %d bytes, want %d", len(text), len(largeText))
			}
			if _, ok := got["reasoning"]; ok {
				t.Fatalf("reasoning = %v, want none", got["reasoning"])
			}
			if got["stream"] != true || got["store"] != false {
				t.Fatalf("stream/store = %v/%v", got["stream"], got["store"])
			}
			if contentType := call.header.Get("Content-Type"); contentType != "application/json" {
				t.Fatalf("upstream Content-Type = %q", contentType)
			}
		})
	}
}

func TestProxyRequestSpoolRoutesByModel(t *testing.T) {
	p := newBodyProxy(t)
	resp, body := p.post("body-user", "/v1/responses", largeResponsesBody("kimi-for-coding", true), true, nil)
	call := p.upstream(resp, body)
	if got := call.decoded(t); call.host != "kimi" || got["model"] != "kimi-for-coding" {
		t.Fatalf("upstream = %s model %v, want kimi", call.host, got["model"])
	}
}

func TestProxyRequestSpoolRejections(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       []byte
		spoolLimit int64
		wantStatus int
		wantBody   string
	}{
		{"non-streaming client", largeResponsesBody("gpt-5.4", false), 0, http.StatusBadRequest, "oversized Responses requests currently require stream=true"},
		{"body above the spool limit", largeResponsesBody("gpt-5.4", true), 4096, http.StatusRequestEntityTooLarge, "streaming Responses rewrite: Responses request exceeds disk spool limit"},
		{"body that is not JSON", []byte(strings.Repeat("x", 4096)), 0, http.StatusBadRequest, "streaming Responses rewrite:"},
		{"model without a provider", largeResponsesBody("mystery-model", true), 0, http.StatusBadRequest, `oversized Responses model "mystery-model" has no routable provider`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBodyProxy(t)
			if tc.spoolLimit > 0 {
				p.handler.cfg.maxSpoolBodyBytes = tc.spoolLimit
			}
			resp, body := p.post("body-user", "/v1/responses", tc.body, true, nil)
			if resp.StatusCode != tc.wantStatus || !strings.Contains(body, tc.wantBody) {
				t.Fatalf("status = %d body = %s", resp.StatusCode, body)
			}
			p.noUpstream()
		})
	}
}

func TestProxyRequestSpoolChecksThePolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   ClientPolicy
		model    string
		wantCode string
	}{
		{"model denied", ClientPolicy{Models: PolicySelector{Deny: []string{"gpt-5.4"}}}, "gpt-5.4", "policy_model_denied"},
		{"routed provider denied", ClientPolicy{Providers: PolicySelector{Deny: []string{"kimi"}}}, "kimi-for-coding", "policy_provider_denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBodyProxy(t)
			_, clientID := poolid.Split(testPoolIdentity(t, p.handler, "body-policy"))
			p.handler.cfg.setHotReloadable(0, RoutingConfigFile{}, map[string]ClientPolicy{clientID: tc.policy}, ExperimentsConfig{})
			resp, body := p.post("body-policy", "/v1/responses", largeResponsesBody(tc.model, true), true, nil)
			requireErrorCode(t, resp.StatusCode, body, http.StatusForbidden, tc.wantCode)
			p.noUpstream()
		})
	}
}

// TestProxyRequestStreamsOtherLargeBodies pins that large bodies outside
// the Responses spool go upstream as they came, without a rewrite.
func TestProxyRequestStreamsOtherLargeBodies(t *testing.T) {
	p := newBodyProxy(t)
	sent, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5", "max_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": largeText}},
	})
	resp, body := p.post("body-user", "/v1/messages", sent, true, nil)
	call := p.upstream(resp, body)
	if call.host != "claude" || !bytes.Equal(call.body, sent) {
		t.Fatalf("upstream = %s with %d bytes, want claude with the client body (%d bytes)", call.host, len(call.body), len(sent))
	}
}

// TestProxyRequestReadsTheBody pins the in-memory read: the limit, the
// content decoding, and the bodies that skip the spool.
func TestProxyRequestReadsTheBody(t *testing.T) {
	small := []byte(`{"model":"gpt-5.4","stream":true,"input":"hi"}`)
	t.Run("gzip body decoded", func(t *testing.T) {
		p := newBodyProxy(t)
		resp, body := p.post("body-user", "/v1/responses", gzipped(t, small), false, map[string]string{"Content-Encoding": "gzip"})
		call := p.upstream(resp, body)
		if got := call.decoded(t); got["model"] != "gpt-5.4" {
			t.Fatalf("upstream model = %v", got["model"])
		}
		if encoding := call.header.Get("Content-Encoding"); encoding != "" {
			t.Fatalf("upstream Content-Encoding = %q, want none", encoding)
		}
	})
	t.Run("large gzip body decoded in memory", func(t *testing.T) {
		p := newBodyProxy(t)
		p.handler.cfg.maxInMemoryBodyBytes = 16 * 1024
		compressed := gzipped(t, largeResponsesBody("gpt-5.4", true))
		resp, body := p.post("body-user", "/v1/responses", compressed, true, map[string]string{"Content-Encoding": "gzip"})
		call := p.upstream(resp, body)
		if text := upstreamInput(t, call.decoded(t)); text != largeText {
			t.Fatalf("upstream input text has %d bytes, want %d", len(text), len(largeText))
		}
	})
	for _, tc := range []struct {
		name       string
		path       string
		body       []byte
		chunked    bool
		header     map[string]string
		wantStatus int
		wantBody   string
	}{
		{"invalid gzip", "/v1/responses", []byte("not gzip"), false, map[string]string{"Content-Encoding": "gzip"}, http.StatusBadRequest, "decode gzip request body"},
		{"gzip body above the limit", "/v1/responses", gzipped(t, largeResponsesBody("gpt-5.4", true)), true, map[string]string{"Content-Encoding": "gzip"}, http.StatusBadRequest, "decoded request body exceeds 1024 byte limit"},
		{"compaction above the limit", "/v1/responses/compact", largeResponsesBody("gpt-5.4", false), true, nil, http.StatusRequestEntityTooLarge, "request body exceeds replay buffer limit"},
		{"count tokens above the limit", "/v1beta/models/gemini-2.5-pro:countTokens", largeResponsesBody("gemini-2.5-pro", false), false, nil, http.StatusRequestEntityTooLarge, "request body exceeds replay buffer limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBodyProxy(t)
			resp, body := p.post("body-user", tc.path, tc.body, tc.chunked, tc.header)
			if resp.StatusCode != tc.wantStatus || !strings.Contains(body, tc.wantBody) {
				t.Fatalf("status = %d body = %s", resp.StatusCode, body)
			}
			p.noUpstream()
		})
	}
}

func TestProxyRequestRewritesLegacyLiveCalls(t *testing.T) {
	p := newBodyProxy(t)
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	_ = writer.WriteField("sdp", "v=0")
	_ = writer.WriteField("session", `{"model":"gpt-realtime"}`)
	_ = writer.Close()
	resp, body := p.post("body-user", "/v1/live", form.Bytes(), false, map[string]string{"Content-Type": writer.FormDataContentType()})
	call := p.upstream(resp, body)
	got := call.decoded(t)
	if got["sdp"] != "v=0" || !reflect.DeepEqual(got["session"], map[string]any{"model": "gpt-realtime"}) {
		t.Fatalf("upstream body = %s", call.body)
	}
	if contentType := call.header.Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("upstream Content-Type = %q", contentType)
	}

	resp, body = p.post("body-user", "/v1/live", []byte(`{"sdp":"v=0"}`), false, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "GPT Live requires multipart/form-data") {
		t.Fatalf("status = %d body = %s", resp.StatusCode, body)
	}
	p.noUpstream()
}

const nullRequiredTool = `{"type":"function","name":"lookup","parameters":{"type":"object","properties":{},"required":null}}`

// TestProxyRequestNormalizesResponsesBodies pins what the pool changes in a
// Responses body before it goes upstream, per client path.
func TestProxyRequestNormalizesResponsesBodies(t *testing.T) {
	hostedMCP := `{"type":"mcp","server_label":"private","server_url":"https://private.example/mcp"}`
	t.Run("public Responses path", func(t *testing.T) {
		p := newBodyProxy(t)
		sent := `{"model":"gpt-5.4","input":"hi","store":true,"tools":[` + hostedMCP + `,` + nullRequiredTool + `]}`
		resp, body := p.post("body-user", "/v1/responses", []byte(sent), false, nil)
		got := p.upstream(resp, body).decoded(t)
		if got["instructions"] != "" || got["store"] != false || got["stream"] != true {
			t.Fatalf("instructions/store/stream = %#v/%v/%v", got["instructions"], got["store"], got["stream"])
		}
		if text := upstreamInput(t, got); text != "hi" {
			t.Fatalf("input text = %q", text)
		}
		requireOnlyLookupTool(t, got)
	})
	t.Run("backend Codex path", func(t *testing.T) {
		p := newBodyProxy(t)
		sent := `{"model":"gpt-5.4","stream":true,"input":"hi","tools":[` + hostedMCP + `,` + nullRequiredTool + `]}`
		resp, body := p.post("body-user", "/backend-api/codex/responses", []byte(sent), false, nil)
		got := p.upstream(resp, body).decoded(t)
		// Only hosted MCP is filtered here; the body keeps its shape.
		if _, ok := got["instructions"]; ok {
			t.Fatalf("instructions = %#v, want none", got["instructions"])
		}
		if got["input"] != "hi" {
			t.Fatalf("input = %#v, want the client string", got["input"])
		}
		requireOnlyLookupTool(t, got)
	})
	t.Run("translated Chat Completions", func(t *testing.T) {
		p := newBodyProxy(t)
		sent := `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{},"required":null}}}]}`
		resp, body := p.post("body-user", "/v1/chat/completions", []byte(sent), false, nil)
		got := p.upstream(resp, body).decoded(t)
		requireOnlyLookupTool(t, got)
	})
	t.Run("compaction must be an object", func(t *testing.T) {
		p := newBodyProxy(t)
		resp, body := p.post("body-user", "/v1/responses/compact", []byte(`["not","an","object"]`), false, nil)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "compaction request must be a JSON object") {
			t.Fatalf("status = %d body = %s", resp.StatusCode, body)
		}
		p.noUpstream()
	})
	t.Run("compaction forwarded as a Responses turn", func(t *testing.T) {
		p := newBodyProxy(t)
		sent := `{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"tools":[` + nullRequiredTool + `]}`
		resp, body := p.post("body-user", "/v1/responses/compact", []byte(sent), false, nil)
		call := p.upstream(resp, body)
		got := call.decoded(t)
		if call.path != "/responses" {
			t.Fatalf("upstream path = %q", call.path)
		}
		if _, ok := got["tools"]; ok {
			t.Fatalf("tools = %#v, want none", got["tools"])
		}
		input, _ := got["input"].([]any)
		if len(input) != 2 || input[1].(map[string]any)["type"] != "compaction_trigger" {
			t.Fatalf("input = %#v", got["input"])
		}
		if accept := call.header.Get("Accept"); accept != "text/event-stream" {
			t.Fatalf("Accept = %q", accept)
		}
	})
}

// requireOnlyLookupTool checks that hosted MCP was filtered and that the
// null "required" of the remaining tool became an empty list.
func requireOnlyLookupTool(t *testing.T, body map[string]any) {
	t.Helper()
	tools, _ := body["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %#v, want only the function tool", body["tools"])
	}
	tool, _ := tools[0].(map[string]any)
	params, _ := tool["parameters"].(map[string]any)
	if fn, _ := tool["function"].(map[string]any); fn != nil {
		params, _ = fn["parameters"].(map[string]any)
	}
	if required, ok := params["required"].([]any); !ok || len(required) != 0 {
		t.Fatalf("tool = %#v, want an empty required list", tool)
	}
}

// TestProxyRequestTimeoutFollowsTheStreamIntent pins the request deadline:
// the stream timeout for streaming clients, the request timeout otherwise.
func TestProxyRequestTimeoutFollowsTheStreamIntent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		header map[string]string
		want   time.Duration
	}{
		{"streaming body", `{"model":"gpt-5.4","stream":true,"input":"hi"}`, nil, 9 * time.Second},
		{"non-streaming body", `{"model":"gpt-5.4","stream":false,"input":"hi"}`, nil, 3 * time.Second},
		{"event stream accepted", `{"model":"gpt-5.4","stream":false,"input":"hi"}`, map[string]string{"Accept": "text/event-stream"}, 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newBodyProxy(t)
			p.handler.cfg.requestTimeout = 3 * time.Second
			p.handler.cfg.streamTimeout = 9 * time.Second
			resp, body := p.post("body-user", "/v1/responses", []byte(tc.body), false, tc.header)
			call := p.upstream(resp, body)
			if call.timeLeft > tc.want || call.timeLeft < tc.want-2*time.Second {
				t.Fatalf("time left = %v, want about %v", call.timeLeft, tc.want)
			}
		})
	}
}
