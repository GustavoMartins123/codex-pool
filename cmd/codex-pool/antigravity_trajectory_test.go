package main

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"codex-pool-proxy/internal/jsonvalue"
)

func trajectoryContent(role string, parts ...string) any {
	out := make([]any, 0, len(parts))
	for _, kind := range parts {
		switch kind {
		case "text":
			out = append(out, map[string]any{"text": "x"})
		case "call":
			out = append(out, map[string]any{"functionCall": map[string]any{"name": "view_file", "args": map[string]any{}}})
		case "result":
			out = append(out, map[string]any{"functionResponse": map[string]any{"name": "view_file", "response": map[string]any{"output": "ok"}}})
		}
	}
	return map[string]any{"role": role, "parts": out}
}

// The shapes and expected values are those agy 1.5.26 sent in captured
// sessions: requestId step = steps, last_step_index = steps-1 and the
// request_id label suffix = generations.
func TestAntigravityTrajectoryStepsMatchAgyCaptures(t *testing.T) {
	user := trajectoryContent("user", "text")
	model := trajectoryContent("model", "text")
	call := trajectoryContent("model", "call")
	parallelCall := trajectoryContent("model", "call", "call")
	result := trajectoryContent("model", "result")
	parallelResult := trajectoryContent("model", "result", "result")
	clientResult := trajectoryContent("user", "result", "result")
	for _, tc := range []struct {
		name               string
		contents           []any
		steps, generations int
	}{
		{"first turn", []any{user, user}, 2, 0},
		{"second turn", []any{user, user, model, user, user}, 5, 1},
		{"third turn", []any{user, user, model, user, user, model, user, user}, 8, 2},
		{"after one tool", []any{user, user, call, result}, 4, 1},
		{"after two sequential tools", []any{user, user, call, result, call, result}, 6, 2},
		{"after two parallel tools", []any{user, user, parallelCall, parallelResult}, 5, 1},
		{"client tool results in a user turn", []any{user, parallelCall, clientResult}, 4, 1},
		{"mixed tool results and text", []any{user, call, trajectoryContent("user", "result", "text")}, 4, 1},
		{"empty", nil, 0, 0},
	} {
		steps, generations := antigravityTrajectorySteps(tc.contents)
		if steps != tc.steps || generations != tc.generations {
			t.Errorf("%s: steps=%d generations=%d, want %d %d", tc.name, steps, generations, tc.steps, tc.generations)
		}
	}
}

func TestAntigravityWireBodyTakesAgyShapePerAttempt(t *testing.T) {
	prepared, err := json.Marshal(map[string]any{
		"model": "gemini-4-hydrogen-high", "userAgent": "antigravity", "requestType": "agent", "project": "aicode-consumers",
		"requestId": "agent/cascade-1/1000/trajectory-1/0",
		"request": map[string]any{
			"contents": []any{
				trajectoryContent("user", "text"),
				trajectoryContent("model", "call", "call"),
				trajectoryContent("user", "result", "result"),
			},
			"labels":           map[string]any{"cascade_id": "cascade-1", "trajectory_id": "trajectory-1"},
			"generationConfig": map[string]any{"maxOutputTokens": 262144, "temperature": 0.25},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	original := append([]byte(nil), prepared...)
	now := time.UnixMilli(1796737838766)

	first := decodeMap(t, antigravityWireBody(prepared, now, 0))
	if got := jsonvalue.String(first["requestId"]); got != "agent/cascade-1/1796737838766/trajectory-1/4" {
		t.Fatalf("requestId = %q", got)
	}
	request := jsonvalue.Map(first["request"])
	labels := jsonvalue.Map(request["labels"])
	if labels["last_step_index"] != "3" || labels["request_id"] != "trajectory-1-1" || labels["cascade_id"] != "cascade-1" {
		t.Fatalf("labels = %#v", labels)
	}
	contents := jsonvalue.Slice(request["contents"])
	if jsonvalue.String(jsonvalue.Map(contents[2])["role"]) != "model" {
		t.Fatalf("tool results must travel as a model content like agy: %#v", contents[2])
	}
	if jsonvalue.String(jsonvalue.Map(contents[0])["role"]) != "user" {
		t.Fatal("a user turn changed role")
	}
	config := jsonvalue.Map(request["generationConfig"])
	if config["maxOutputTokens"] != float64(262144) || config["temperature"] != 0.25 {
		t.Fatalf("numbers changed on the wire: %#v", config)
	}

	retry := decodeMap(t, antigravityWireBody(prepared, now.Add(2*time.Second), 1))
	retryLabels := jsonvalue.Map(jsonvalue.Map(retry["request"])["labels"])
	if got := jsonvalue.String(retry["requestId"]); got != "agent/cascade-1/1796737840766/trajectory-1/5" {
		t.Fatalf("retry requestId = %q, want the next step and a new timestamp", got)
	}
	if retryLabels["last_step_index"] != "4" || retryLabels["request_id"] != "trajectory-1-1" {
		t.Fatalf("retry labels = %#v", retryLabels)
	}
	if !bytes.Equal(prepared, original) {
		t.Fatal("the prepared body used by the replay cache was modified")
	}
}

func TestAntigravityWireBodyLeavesOtherRequestsAlone(t *testing.T) {
	for _, body := range [][]byte{
		[]byte(`{"requestType":"image_gen","requestId":"image_gen/1/x/12","request":{"contents":[{"role":"user","parts":[{"functionResponse":{}}]}]}}`),
		[]byte(`{"request":{"model":"models/gemini","contents":[{"role":"user","parts":[{"text":"count me"}]}]}}`),
		[]byte(`not json`),
	} {
		if got := antigravityWireBody(body, time.Now(), 1); !bytes.Equal(got, body) {
			t.Fatalf("body changed: %s -> %s", body, got)
		}
	}
}
