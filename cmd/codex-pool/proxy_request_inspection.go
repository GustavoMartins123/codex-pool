package main

import (
	"encoding/json"
	"net/http"
	"strings"

	"codex-pool-proxy/internal/httpwire"
	"codex-pool-proxy/internal/requestjson"
	"codex-pool-proxy/internal/requesttimeout"
)

// requestInspection is what the pool reads from a client request before it
// rewrites the body. Routing and the request timeout describe this original
// request, not the normalized one.
type requestInspection struct {
	body           []byte         // the decoded body the fields below were read from
	object         map[string]any // the parsed body; nil when it is not a JSON object
	jsonErr        error          // why the body did not parse; nil when it did
	model          string         // the client's model, trimmed
	stream         bool           // whether the client asked for a stream
	intent         requesttimeout.Intent
	conversationID string
	// requestedModel is the model to route on: the client's model, the model
	// of a Code Assist count-tokens request, or the model in a Gemini path.
	requestedModel string
}

// inspectProxyRequest reads the client's intent from body, or from sample when
// the body was not buffered.
//
// The conversation comes from the first of: the body, the conversation
// headers, the Claude Code session header, and an ID derived from a Gemini
// request. A count-tokens request belongs to no conversation. A traffic shadow
// leg gets its own conversation namespace, so it never pins, rewrites handoff
// state or appends history to the production conversation.
func inspectProxyRequest(r *http.Request, body, sample []byte, userID string, countTokens bool, shadow trafficShadowIdentity, internalShadow bool) requestInspection {
	inspect := body
	if len(inspect) == 0 {
		inspect = sample
	}
	inspect = httpwire.BodyForInspection(r, inspect)
	var object map[string]any
	jsonErr := json.Unmarshal(inspect, &object)
	if jsonErr != nil {
		object = nil
	}
	model, _ := object["model"].(string)
	model = strings.TrimSpace(model)
	stream, _ := object["stream"].(bool)
	out := requestInspection{
		body:    inspect,
		object:  object,
		jsonErr: jsonErr,
		model:   model,
		stream:  stream,
		intent:  requesttimeout.Intent{Stream: stream, Image: requestjson.HasImageGenerationTool(object)},
	}

	conversationID := requestjson.ConversationIDFromObject(object)
	if conversationID == "" {
		conversationID = extractConversationIDFromHeaders(r.Header)
	}
	if conversationID == "" {
		for _, key := range []string{"X-Claude-Code-Session-Id", "x-claude-code-session-id"} {
			if v := strings.TrimSpace(r.Header.Get(key)); v != "" {
				conversationID = v
				break
			}
		}
	}
	if conversationID == "" {
		conversationID = derivedGeminiConversationID(r.URL.Path, userID, object)
	}
	if countTokens {
		conversationID = ""
	}
	if internalShadow && conversationID != "" {
		conversationID = "shadow:" + shadow.experiment + "\x00" + conversationID
	}
	out.conversationID = conversationID

	out.requestedModel = model
	if countTokens && r.URL.Path == "/v1internal:countTokens" {
		request, _ := object["request"].(map[string]any)
		countModel, _ := request["model"].(string)
		out.requestedModel = strings.TrimPrefix(countModel, "models/")
	} else if countTokens || out.requestedModel == "" {
		out.requestedModel = antigravityModelFromGeminiPath(r.URL.Path)
	}
	return out
}
