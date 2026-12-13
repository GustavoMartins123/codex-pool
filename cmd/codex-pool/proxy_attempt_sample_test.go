package main

import (
	"net/http"
	"strings"
	"testing"

	"codex-pool-proxy/internal/wire"
)

func TestSampleUpstreamResponseLimit(t *testing.T) {
	payload := strings.Repeat("p", 300*1024)
	for _, tc := range []struct {
		name           string
		conversationID string
		bodyLogLimit   int64
		want           int
	}{
		{name: "without conversation", want: 16 * 1024},
		{name: "with conversation", conversationID: "conv-sample", want: 256 * 1024},
		{name: "body log limit wins", conversationID: "conv-sample", bodyLogLimit: 512, want: 512},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAttemptHandler(nil, nil)
			if tc.bodyLogLimit > 0 {
				h.cfg.logBodies = true
				h.cfg.bodyLogLimit = tc.bodyLogLimit
			}
			acc := &Account{ID: "codex-sample", Type: AccountTypeCodex, AccessToken: "access"}
			attempt := newBuildAttempt(t, h, acc, "/v1/responses", attemptResponsesBody, wire.TranslateNone)
			attempt.conversationID = tc.conversationID
			resp := attemptResponse(http.StatusOK, nil, payload)

			sample := attempt.sampleUpstreamResponse(nil, resp)
			if sample == nil || sample.Len() != 0 {
				t.Fatalf("sample before reading = %v", sample)
			}
			if body := readAttemptBody(t, resp); body != payload {
				t.Fatalf("body length = %d", len(body))
			}
			if sample.Len() != tc.want {
				t.Fatalf("sample length = %d, want %d", sample.Len(), tc.want)
			}
		})
	}
}

func TestSampleUpstreamResponseSkipsUntranslatedStream(t *testing.T) {
	h := newAttemptHandler(nil, nil)
	acc := &Account{ID: "claude-sample", Type: AccountTypeClaude, AccessToken: "sk-ant-api03-sample"}
	stream := http.Header{"Content-Type": {"text/event-stream"}}

	attempt := newBuildAttempt(t, h, acc, "/v1/messages", `{}`, wire.TranslateNone)
	if sample := attempt.sampleUpstreamResponse(nil, attemptResponse(http.StatusOK, stream, "data: {}\n\n")); sample != nil {
		t.Fatal("an untranslated Claude stream was sampled")
	}

	attempt = newBuildAttempt(t, h, acc, "/v1/messages", `{}`, wire.TranslateResponsesToClaude)
	resp := attemptResponse(http.StatusOK, stream, "data: {}\n\n")
	sample := attempt.sampleUpstreamResponse(nil, resp)
	_ = readAttemptBody(t, resp)
	if sample == nil || sample.String() != "data: {}\n\n" {
		t.Fatalf("translated stream sample = %v", sample)
	}
}
