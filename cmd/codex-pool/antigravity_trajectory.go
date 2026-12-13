package main

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"codex-pool-proxy/internal/jsonvalue"
)

// antigravityTrajectorySteps counts the trajectory steps the official CLI has
// recorded when it sends a generate call with these contents. Captures of agy
// 1.5.26 show one step per content, except that a tool-result content records
// one step per functionResponse part: a turn that ran two tools in parallel
// adds the model's call plus two result steps. generations counts the earlier
// generate calls, which agy reports as the request_id label suffix: model
// contents that are not tool results.
func antigravityTrajectorySteps(contents []any) (steps, generations int) {
	for _, raw := range contents {
		content := jsonvalue.Map(raw)
		responses, others := 0, 0
		for _, rawPart := range jsonvalue.Slice(content["parts"]) {
			if _, ok := jsonvalue.Map(rawPart)["functionResponse"]; ok {
				responses++
			} else {
				others++
			}
		}
		steps += responses
		if others > 0 || responses == 0 {
			steps++
		}
		if responses == 0 && strings.EqualFold(jsonvalue.String(content["role"]), "model") {
			generations++
		}
	}
	return steps, generations
}

// applyAntigravityTrajectory stamps an agent envelope's requestId
// (agent/<cascade>/<ms>/<trajectory>/<step>) and its step labels the way agy
// does for the current contents. Each retry of the same turn is one more step
// in agy's trajectory, so retries advances the step without changing the
// generation count.
func applyAntigravityTrajectory(envelope map[string]any, now time.Time, retries int) bool {
	if jsonvalue.String(envelope["requestType"]) != "agent" {
		return false
	}
	segments := strings.Split(jsonvalue.String(envelope["requestId"]), "/")
	if len(segments) != 5 || segments[0] != "agent" || segments[1] == "" || segments[3] == "" {
		return false
	}
	request := jsonvalue.Map(envelope["request"])
	if request == nil {
		return false
	}
	steps, generations := antigravityTrajectorySteps(jsonvalue.Slice(request["contents"]))
	steps += retries
	segments[2] = strconv.FormatInt(now.UnixMilli(), 10)
	segments[4] = strconv.Itoa(steps)
	envelope["requestId"] = strings.Join(segments, "/")
	labels := jsonvalue.Map(request["labels"])
	if labels == nil {
		labels = make(map[string]any)
		request["labels"] = labels
	}
	lastStepIndex := steps - 1
	if lastStepIndex < 0 {
		lastStepIndex = 0
	}
	labels["last_step_index"] = strconv.Itoa(lastStepIndex)
	labels["request_id"] = segments[3] + "-" + strconv.Itoa(generations)
	return true
}

// antigravityWireBody returns the body to send for one attempt of an agent
// request. The prepared body stays as the client's history so the signature
// replay cache keeps its positions; only the copy on the wire takes agy's
// shape: tool results travel as model contents, and the requestId timestamp,
// step and labels are those of this attempt. Any other body is sent unchanged.
func antigravityWireBody(body []byte, now time.Time, retries int) []byte {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var envelope map[string]any
	if decoder.Decode(&envelope) != nil || jsonvalue.String(envelope["requestType"]) != "agent" {
		return body
	}
	request := jsonvalue.Map(envelope["request"])
	for _, raw := range jsonvalue.Slice(request["contents"]) {
		content := jsonvalue.Map(raw)
		parts := jsonvalue.Slice(content["parts"])
		if len(parts) == 0 {
			continue
		}
		toolResults := true
		for _, rawPart := range parts {
			if _, ok := jsonvalue.Map(rawPart)["functionResponse"]; !ok {
				toolResults = false
				break
			}
		}
		if toolResults {
			content["role"] = "model"
		}
	}
	if !applyAntigravityTrajectory(envelope, now, retries) {
		return body
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return body
	}
	return encoded
}
