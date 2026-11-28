package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"codex-pool-proxy/internal/hostedmcp"
	"codex-pool-proxy/internal/sse"
	"codex-pool-proxy/internal/wire"
)

func TestStreamingMixedEndings(t *testing.T) {
	for _, a := range []string{"\n", "\r\n", "\r"} {
		for _, b := range []string{"\n", "\r\n", "\r"} {
			first := "event: response.output_text.delta" + a + `data: {"type":"response.output_text.delta","delta":"FIRST"}` + a + a
			second := "event: response.output_text.delta" + b + `data: {"type":"response.output_text.delta","delta":"SECOND"}` + b + b
			stream := first + second
			for split := 0; split <= len(stream); split++ {
				var out bytes.Buffer
				w := wire.NewResponsesToOpenAIChatStream(&out, wire.StreamOptions{})
				for _, p := range []string{stream[:split], stream[split:]} {
					if _, err := io.WriteString(w, p); err != nil {
						t.Fatal(err)
					}
				}
				if !strings.Contains(out.String(), "FIRST") || !strings.Contains(out.String(), "SECOND") {
					t.Fatalf("endings %q/%q split %d: %s", a, b, split, out.String())
				}
				var seen []string
				inspect := &sse.InterceptWriter{W: io.Discard, Callback: func(p []byte) { seen = append(seen, string(p)) }}
				_, _ = io.WriteString(inspect, stream[:split])
				_, _ = io.WriteString(inspect, stream[split:])
				if len(seen) != 2 {
					t.Fatalf("inspection endings %q/%q split %d: %v", a, b, split, seen)
				}
			}
		}
	}
}

func TestStreamingHostedFilterSplits(t *testing.T) {
	for _, a := range []string{"\n", "\r\n", "\r"} {
		for _, b := range []string{"\n", "\r\n", "\r"} {
			stream := "event: response.output_item.added" + a + `data: {"type":"response.output_item.added","item":{"type":"mcp_call","id":"hidden-item"}}` + a + a + "data: {\"type\":\"response.output_text.delta\",\"delta\":\"visible\"}" + b + b
			for split := 0; split <= len(stream); split++ {
				var out bytes.Buffer
				w := &hostedmcp.ResponseFilterWriter{W: &out}
				_, err := io.WriteString(w, stream[:split])
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.WriteString(w, stream[split:])
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(out.String(), "hidden-item") || !strings.Contains(out.String(), "visible") {
					t.Fatalf("endings %q/%q split %d: %s", a, b, split, out.String())
				}
			}
		}
	}
}

type streamFailureSink struct {
	err   error
	calls int
}

func (s *streamFailureSink) Write(p []byte) (int, error) {
	s.calls++
	if s.err != nil {
		return 0, s.err
	}
	return len(p) - 1, nil
}

func TestStreamingDownstreamErrors(t *testing.T) {
	response := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"
	claude := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\"}}\n\n"
	chat := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n"
	cases := []struct {
		name, input string
		new         func(io.Writer) io.Writer
	}{
		{"inspection", response, func(w io.Writer) io.Writer { return &sse.InterceptWriter{W: w} }},
		{"suppression", response, func(w io.Writer) io.Writer {
			return &sse.InterceptWriter{W: w, OnEvent: func([]byte) (bool, bool) { return false, false }}
		}},
		{"hosted-filter", response, func(w io.Writer) io.Writer { return &hostedmcp.ResponseFilterWriter{W: w} }},
		{"responses-chat", response, func(w io.Writer) io.Writer { return wire.NewResponsesToOpenAIChatStream(w, wire.StreamOptions{}) }},
		{"responses-completions", response, func(w io.Writer) io.Writer {
			return wire.NewResponsesToOpenAICompletionsStream(w, wire.StreamOptions{})
		}},
		{"responses-claude", response, func(w io.Writer) io.Writer { return wire.NewResponsesToAnthropicStream(w, wire.StreamOptions{}) }},
		{"claude-responses", claude, func(w io.Writer) io.Writer { return wire.NewAnthropicToResponsesStream(w, wire.StreamOptions{}) }},
		{"claude-chat", claude, wire.NewAnthropicToChatStream},
		{"chat-claude", chat, wire.NewChatToAnthropicStream},
	}
	for _, tc := range cases {
		for _, failure := range []error{errors.New("client disconnected"), nil} {
			t.Run(fmt.Sprint(tc.name, "/", failure), func(t *testing.T) {
				sink := &streamFailureSink{err: failure}
				w := tc.new(sink)
				want := failure
				if want == nil {
					want = io.ErrShortWrite
				}
				_, err := io.WriteString(w, tc.input+tc.input)
				if !errors.Is(err, want) {
					t.Fatalf("got %v want %v", err, want)
				}
				n, err := io.WriteString(w, tc.input)
				if n != 0 || !errors.Is(err, want) || sink.calls != 1 {
					t.Fatalf("sticky failure: n=%d err=%v writes=%d", n, err, sink.calls)
				}
			})
		}
	}
}

func TestStreamingLargeFragmentedEvent(t *testing.T) {
	text := strings.Repeat("x", 1200000)
	event := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + text + "\"}\n\n"
	for _, size := range []int{len(event), 32 * 1024} {
		var out bytes.Buffer
		w := wire.NewResponsesToOpenAIChatStream(&out, wire.StreamOptions{})
		for pos := 0; pos < len(event); pos += size {
			if _, err := io.WriteString(w, event[pos:min(pos+size, len(event))]); err != nil {
				t.Fatal(err)
			}
		}
		if !strings.Contains(out.String(), text) {
			t.Fatalf("lost large event with chunk size %d", size)
		}
	}
}

func TestStreamingRawFraming(t *testing.T) {
	endings := []string{"\n", "\r\n", "\r"}
	for _, a := range endings {
		for _, b := range endings {
			for _, c := range endings {
				stream := "event: test" + a + "data: first" + b + "data: second" + c + c
				for split := 0; split <= len(stream); split++ {
					var out bytes.Buffer
					var seen []string
					w := &sse.InterceptWriter{W: &out, OnEvent: func(p []byte) (bool, bool) { seen = append(seen, string(p)); return false, false }}
					_, err := io.WriteString(w, stream[:split])
					if err != nil {
						t.Fatal(err)
					}
					_, err = io.WriteString(w, stream[split:])
					if err != nil {
						t.Fatal(err)
					}
					if out.String() != stream || len(seen) != 1 || seen[0] != "first\nsecond" {
						t.Fatalf("endings %q/%q/%q split %d output=%q data=%q", a, b, c, split, out.String(), seen)
					}
				}
			}
		}
	}
}

func TestStreamingBytewiseFraming(t *testing.T) {
	stream := "data: first\r\n\r\ndata: second\r\rdata: third\n\n"
	var out bytes.Buffer
	var seen []string
	w := &sse.InterceptWriter{W: &out, OnEvent: func(p []byte) (bool, bool) { seen = append(seen, string(p)); return false, false }}
	for i := range stream {
		if _, err := w.Write([]byte{stream[i]}); err != nil {
			t.Fatal(err)
		}
	}
	if out.String() != stream || strings.Join(seen, ",") != "first,second,third" {
		t.Fatalf("output=%q data=%v", out.String(), seen)
	}
}

func TestStreamingSiblingFraming(t *testing.T) {
	cases := []struct {
		name, data string
		new        func(*bytes.Buffer) io.Writer
	}{
		{"responses-completions", `{"type":"response.output_text.delta","delta":"TOKEN"}`, func(out *bytes.Buffer) io.Writer {
			return wire.NewResponsesToOpenAICompletionsStream(out, wire.StreamOptions{})
		}},
		{"responses-claude", `{"type":"response.output_text.delta","delta":"TOKEN"}`, func(out *bytes.Buffer) io.Writer {
			return wire.NewResponsesToAnthropicStream(out, wire.StreamOptions{})
		}},
		{"claude-responses", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"TOKEN"}}`, func(out *bytes.Buffer) io.Writer {
			return wire.NewAnthropicToResponsesStream(out, wire.StreamOptions{})
		}},
		{"claude-chat", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"TOKEN"}}`, func(out *bytes.Buffer) io.Writer {
			return wire.NewAnthropicToChatStream(out)
		}},
		{"chat-claude", `{"choices":[{"delta":{"role":"assistant","content":"TOKEN"}}]}`, func(out *bytes.Buffer) io.Writer {
			return wire.NewChatToAnthropicStream(out)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := "data: " + strings.ReplaceAll(tc.data, "TOKEN", "FIRST") + "\r\n\r\ndata: " + strings.ReplaceAll(tc.data, "TOKEN", "SECOND") + "\r\r"
			// Claude translators accept the public event name in the SSE field.
			if strings.HasPrefix(tc.name, "claude-") {
				stream = strings.ReplaceAll(stream, "data: ", "event: content_block_delta\rdata: ")
			}
			for split := 0; split <= len(stream); split++ {
				var out bytes.Buffer
				w := tc.new(&out)
				_, err := io.WriteString(w, stream[:split])
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.WriteString(w, stream[split:])
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(out.String(), "FIRST") || !strings.Contains(out.String(), "SECOND") {
					t.Fatalf("split %d: %s", split, out.String())
				}
			}
		})
	}
}

func TestStreamingLargeInspection(t *testing.T) {
	text := strings.Repeat("x", 1200000)
	stream := "data: " + text + "\n\n"
	var seen []string
	w := &sse.InterceptWriter{W: io.Discard, Callback: func(p []byte) { seen = append(seen, string(p)) }}
	for pos := 0; pos < len(stream); pos += 32 * 1024 {
		if _, err := io.WriteString(w, stream[pos:min(pos+32*1024, len(stream))]); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 1 || seen[0] != text {
		t.Fatal("fragmented inspection event lost")
	}
}

func TestStreamingIncompleteTerminal(t *testing.T) {
	for _, reason := range []string{"max_output_tokens", "content_filter"} {
		terminal := `data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"` + reason + `"},"usage":{"input_tokens":7,"output_tokens":3}}}` + "\n\n"
		stream := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n" + terminal + terminal + "data: [DONE]\n\n"
		var out bytes.Buffer
		w := wire.NewResponsesToOpenAIChatStream(&out, wire.StreamOptions{})
		if _, err := io.WriteString(w, stream); err != nil {
			t.Fatal(err)
		}
		finish := reason
		if reason == "max_output_tokens" {
			finish = "length"
		}
		if strings.Count(out.String(), "data: [DONE]") != 1 || !strings.Contains(out.String(), `"finish_reason":"`+finish+`"`) || !strings.Contains(out.String(), `"prompt_tokens":7`) || !strings.Contains(out.String(), `"completion_tokens":3`) {
			t.Fatal(out.String())
		}
	}
}
