package compaction

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const collectStream = "event: response.created\n" +
	"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_collect\",\"object\":\"response\",\"output\":[]}}\n\n" +
	"event: response.output_item.done\n" +
	"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"opaque\"}}\n\n" +
	"event: response.completed\n" +
	"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_collect\",\"object\":\"response\",\"status\":\"completed\",\"output\":[]}}\n\n"

func collectResponse(status int, contentType, body string) *http.Response {
	header := http.Header{}
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func TestCollectHTTPResponseReadsStreams(t *testing.T) {
	// The Codex backend omits the Content-Type on its event streams.
	for _, contentType := range []string{"", "text/event-stream", "text/event-stream; charset=utf-8"} {
		t.Run("content-type="+contentType, func(t *testing.T) {
			resp := collectResponse(http.StatusOK, contentType, collectStream)
			if err := CollectHTTPResponse(resp, func() {}); err != nil {
				t.Fatal(err)
			}
			if got := resp.Header.Get("Content-Type"); got != "application/json" {
				t.Fatalf("Content-Type = %q", got)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			var compact map[string]any
			if err := json.Unmarshal(body, &compact); err != nil {
				t.Fatalf("body is not JSON: %v: %s", err, body)
			}
			if compact["id"] != "resp_collect" {
				t.Fatalf("compact response = %s", body)
			}
		})
	}
}

func TestCollectHTTPResponseRejectsExplicitNonStreams(t *testing.T) {
	resp := collectResponse(http.StatusOK, "application/json", `{"id":"resp_json"}`)
	if err := CollectHTTPResponse(resp, func() {}); err == nil || !strings.Contains(err.Error(), "did not return an event stream") {
		t.Fatalf("error = %v", err)
	}
}

func TestCollectHTTPResponsePassesErrorsThrough(t *testing.T) {
	resp := collectResponse(http.StatusTooManyRequests, "application/json", `{"error":"rate limited"}`)
	if err := CollectHTTPResponse(resp, func() {}); err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(resp.Body); string(body) != `{"error":"rate limited"}` {
		t.Fatalf("error body changed: %s", body)
	}
}
