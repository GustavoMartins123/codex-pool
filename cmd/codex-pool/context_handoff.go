package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"codex-pool-proxy/internal/errclass"
	"codex-pool-proxy/internal/jsonvalue"
	"codex-pool-proxy/internal/wire"
)

const (
	contextHandoffMaxConversations       = 2048
	contextHandoffCompactTokens          = 100_000
	contextHandoffRecentTokens           = 48_000
	antigravityNormalRecentTokens        = 200_000
	antigravityNormalMinRecentTokens     = 150_000
	antigravityEmergencyRecentTokens     = 48_000
	antigravityNormalToolResultTokens    = 32_000
	antigravityEmergencyToolResultTokens = 12_000
	contextHandoffSummaryChars           = 16_000
	antigravityWireCompactTokens         = 700_000
)

// ConversationState is the provider-independent state retained by the pool.
// Provider-local identifiers are deliberately stored outside Messages.
type ConversationState struct {
	ID                 string                                `json:"id"`
	Messages           []Message                             `json:"messages"`
	IR                 wire.Conversation                     `json:"ir"`
	Tools              []ToolCall                            `json:"tools,omitempty"`
	Summary            string                                `json:"summary,omitempty"`
	Metadata           map[string]any                        `json:"metadata,omitempty"`
	ProviderState      map[string]ProviderLocalState         `json:"provider_state,omitempty"`
	ProviderSessions   map[AccountType]*ProviderSessionState `json:"provider_sessions,omitempty"`
	ActiveProvider     AccountType                           `json:"active_provider,omitempty"`
	LastTransitionFrom AccountType                           `json:"last_transition_from,omitempty"`
	TransitionEpoch    uint64                                `json:"transition_epoch,omitempty"`
	UpdatedAt          time.Time                             `json:"updated_at"`
}

type Message struct {
	Role  string        `json:"role"`
	Parts []MessagePart `json:"parts"`
}

type MessagePart struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	ToolID    string `json:"tool_id,omitempty"`
	ToolName  string `json:"tool_name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	ImageURL  string `json:"image_url,omitempty"`
	MimeType  string `json:"mime_type,omitempty"`
	Data      string `json:"data,omitempty"`
}

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
	Result    string `json:"result,omitempty"`
}

type ProviderLocalState struct {
	Identifiers map[string]any `json:"identifiers,omitempty"`
}

// ProviderSessionState owns identifiers that have meaning only to one
// upstream. The conversation ID remains stable across provider changes.
type ProviderSessionState struct {
	Provider        AccountType    `json:"provider"`
	NativeSessionID string         `json:"native_session_id,omitempty"`
	ResponseID      string         `json:"response_id,omitempty"`
	CacheKey        string         `json:"cache_key,omitempty"`
	Epoch           uint64         `json:"epoch"`
	Established     bool           `json:"established,omitempty"`
	Metadata        map[string]any `json:"metadata,omitempty"`
}

type contextHandoffResult struct {
	Switched     bool
	From         AccountType
	Mode         TransitionMode
	Compacted    bool
	Warnings     []string
	Epoch        uint64
	RemovedState []string
}

// TransitionDiagnostic contains only protocol metadata. Native IDs and request
// content are intentionally excluded from administrative diagnostics.
type TransitionDiagnostic struct {
	ConversationID string                 `json:"conversation_id"`
	From           AccountType            `json:"from_provider"`
	To             AccountType            `json:"to_provider"`
	Epoch          uint64                 `json:"transition_epoch"`
	Mode           TransitionMode         `json:"handoff_mode"`
	FreshSession   bool                   `json:"fresh_session"`
	RecoveryRetry  bool                   `json:"recovery_retry"`
	RemovedState   []string               `json:"removed_state,omitempty"`
	Warnings       []string               `json:"warnings,omitempty"`
	StatusCode     int                    `json:"status_code,omitempty"`
	ErrorClass     errclass.ProviderClass `json:"error_class,omitempty"`
	Timestamp      time.Time              `json:"timestamp"`
}

type conversationHandoffRecord struct {
	Bytes        int    `json:"-"`
	Fault        string `json:"fault,omitempty"`
	State        ConversationState
	LastProvider AccountType
	Transitions  []TransitionDiagnostic
}

// conversationKey scopes handoff records to the authenticated owner; a
// struct so no field content can collide two conversations into one record.
type conversationKey struct {
	owner          string
	conversationID string
}

func conversationScopedKey(owner, conversationID string) conversationKey {
	if conversationID == "" {
		return conversationKey{}
	}
	return conversationKey{owner: owner, conversationID: conversationID}
}

type conversationHandoffStore struct {
	mu       sync.Mutex
	records  map[conversationKey]conversationHandoffRecord
	registry *ProviderRegistry
}

func newConversationHandoffStore() *conversationHandoffStore {
	return &conversationHandoffStore{records: make(map[conversationKey]conversationHandoffRecord)}
}

func messageFingerprint(message Message) string {
	encoded, _ := json.Marshal(message)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func mergeConversationMessages(previous, current []Message) []Message {
	if len(previous) == 0 {
		return append([]Message(nil), current...)
	}
	if len(current) == 0 {
		return append([]Message(nil), previous...)
	}
	maxOverlap := len(previous)
	if len(current) < maxOverlap {
		maxOverlap = len(current)
	}
	overlap := 0
	for size := maxOverlap; size > 0; size-- {
		matched := true
		for index := 0; index < size; index++ {
			if messageFingerprint(previous[len(previous)-size+index]) != messageFingerprint(current[index]) {
				matched = false
				break
			}
		}
		if matched {
			overlap = size
			break
		}
	}
	merged := append([]Message(nil), previous...)
	return append(merged, current[overlap:]...)
}

func precedingToolTriggerIndex(messages []Message, callIndex int) int {
	for index := callIndex - 1; index >= 0; index-- {
		if len(messages[index].Parts) == 0 {
			continue
		}
		switch messages[index].Role {
		case "system", "developer":
			continue
		case "user", "tool":
			return index
		case "assistant":
			// Responses represents parallel calls as adjacent assistant
			// function_call items. They share the preceding user trigger.
			allCalls := true
			for _, part := range messages[index].Parts {
				if part.Type != "tool_call" {
					allCalls = false
					break
				}
			}
			if allCalls {
				continue
			}
			return -1
		default:
			return -1
		}
	}
	return -1
}

func sanitizeConversationToolPairs(messages []Message) ([]Message, []string) {
	type toolLocation struct {
		callIndex   int
		resultIndex int
	}
	locations := make(map[string]toolLocation)
	toolNames := make(map[string]string)
	for messageIndex, message := range messages {
		for _, part := range message.Parts {
			if part.ToolID == "" {
				continue
			}
			if part.Type == "tool_call" && part.ToolName != "" {
				toolNames[part.ToolID] = part.ToolName
			}
			location := locations[part.ToolID]
			switch part.Type {
			case "tool_call":
				if location.callIndex == 0 && messageIndex != 0 {
					location.callIndex = messageIndex + 1
				} else if messageIndex == 0 {
					location.callIndex = 1
				}
			case "tool_result":
				if location.resultIndex == 0 && messageIndex != 0 {
					location.resultIndex = messageIndex + 1
				} else if messageIndex == 0 {
					location.resultIndex = 1
				}
			}
			locations[part.ToolID] = location
		}
	}

	valid := make(map[string]bool)
	var warnings []string
	for id, location := range locations {
		callIndex := location.callIndex - 1
		resultIndex := location.resultIndex - 1
		if location.callIndex == 0 {
			warnings = appendUniqueString(warnings, "orphan_tool_result_dropped")
			continue
		}
		if location.resultIndex == 0 {
			warnings = appendUniqueString(warnings, "dangling_tool_call_dropped")
			continue
		}
		if resultIndex < callIndex {
			warnings = appendUniqueString(warnings, "invalid_tool_pair_order_dropped")
			continue
		}
		if precedingToolTriggerIndex(messages, callIndex) < 0 {
			warnings = appendUniqueString(warnings, "invalid_tool_call_prefix_dropped")
			continue
		}
		valid[id] = true
	}

	out := make([]Message, 0, len(messages))
	for _, message := range messages {
		copyMessage := Message{Role: message.Role}
		for _, part := range message.Parts {
			switch part.Type {
			case "tool_call":
				if !valid[part.ToolID] {
					continue
				}
			case "tool_result":
				if !valid[part.ToolID] {
					continue
				}
				if part.ToolName == "" {
					part.ToolName = toolNames[part.ToolID]
				}
			}
			copyMessage.Parts = append(copyMessage.Parts, part)
		}
		if len(copyMessage.Parts) > 0 {
			out = append(out, copyMessage)
		}
	}
	return out, warnings
}

func regenerateToolCallIDs(messages []Message, conversationID string, provider AccountType, epoch uint64) ([]Message, []string) {
	idMap := make(map[string]string)
	callIndex := 0
	for messageIndex := range messages {
		for partIndex := range messages[messageIndex].Parts {
			part := &messages[messageIndex].Parts[partIndex]
			if part.Type != "tool_call" {
				continue
			}
			seed := fmt.Sprintf("%s|%s|%d|%d|%s|%s", conversationID, provider, epoch, callIndex, part.ToolName, part.Arguments)
			sum := sha256.Sum256([]byte(seed))
			newID := "call_" + hex.EncodeToString(sum[:8])
			if part.ToolID != "" {
				idMap[part.ToolID] = newID
			}
			part.ToolID = newID
			callIndex++
		}
	}
	var warnings []string
	for messageIndex := range messages {
		filtered := messages[messageIndex].Parts[:0]
		for _, part := range messages[messageIndex].Parts {
			if part.Type == "tool_result" {
				if replacement := idMap[part.ToolID]; replacement != "" {
					part.ToolID = replacement
				} else {
					warnings = appendUniqueString(warnings, "orphan_tool_result_dropped")
					continue
				}
			}
			filtered = append(filtered, part)
		}
		messages[messageIndex].Parts = filtered
	}
	return messages, warnings
}

func toolsFromMessages(messages []Message) []ToolCall {
	calls := make(map[string]*ToolCall)
	var order []string
	for _, message := range messages {
		for _, part := range message.Parts {
			switch part.Type {
			case "tool_call":
				call := &ToolCall{ID: part.ToolID, Name: part.ToolName, Arguments: part.Arguments}
				calls[part.ToolID] = call
				order = append(order, part.ToolID)
			case "tool_result":
				if call := calls[part.ToolID]; call != nil {
					call.Result = part.Text
				}
			}
		}
	}
	out := make([]ToolCall, 0, len(order))
	for _, id := range order {
		if call := calls[id]; call != nil {
			out = append(out, *call)
		}
	}
	return out
}

func appendUniqueString(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func extractProviderLocalState(object map[string]any) ProviderLocalState {
	keys := []string{
		"previous_response_id", "prompt_cache_key", "prompt_cache_id",
		"session_id", "sessionId", "response_id",
	}
	state := ProviderLocalState{Identifiers: make(map[string]any)}
	for _, key := range keys {
		if value, ok := object[key]; ok {
			state.Identifiers[key] = value
		}
	}
	if len(state.Identifiers) == 0 {
		state.Identifiers = nil
	}
	return state
}

func recordProviderSession(state *ConversationState, provider AccountType, local ProviderLocalState) {
	if provider == "" {
		return
	}
	if state.ProviderSessions == nil {
		state.ProviderSessions = make(map[AccountType]*ProviderSessionState)
	}
	session := state.ProviderSessions[provider]
	if session == nil {
		session = &ProviderSessionState{Provider: provider, Epoch: state.TransitionEpoch}
		state.ProviderSessions[provider] = session
	}
	if len(local.Identifiers) == 0 {
		return
	}
	if session.Metadata == nil {
		session.Metadata = make(map[string]any)
	}
	for key, value := range local.Identifiers {
		session.Metadata[key] = value
		switch key {
		case "session_id", "sessionId":
			session.NativeSessionID = jsonvalue.String(value)
		case "previous_response_id", "response_id":
			session.ResponseID = jsonvalue.String(value)
		case "prompt_cache_key", "prompt_cache_id":
			session.CacheKey = jsonvalue.String(value)
		}
	}
}

func stripIncompatibleProviderFields(value any) bool {
	changed := false
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch strings.ToLower(key) {
			case "previous_response_id", "prompt_cache_key", "prompt_cache_id",
				"session_id", "sessionid", "response_id",
				"thought_signature", "thoughtsignature", "encrypted_content",
				"reasoning_metadata":
				delete(typed, key)
				changed = true
				continue
			}
			if stripIncompatibleProviderFields(child) {
				changed = true
			}
		}
	case []any:
		for _, child := range typed {
			if stripIncompatibleProviderFields(child) {
				changed = true
			}
		}
	}
	return changed
}

func removedProviderFieldNames(value any, names []string) []string {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch strings.ToLower(key) {
			case "previous_response_id", "prompt_cache_key", "prompt_cache_id", "session_id", "sessionid", "response_id", "thought_signature", "thoughtsignature", "encrypted_content", "reasoning_metadata":
				names = appendUniqueString(names, key)
			}
			names = removedProviderFieldNames(child, names)
		}
	case []any:
		for _, child := range typed {
			names = removedProviderFieldNames(child, names)
		}
	}
	return names
}

func detectContextWarnings(object map[string]any, switched bool) []string {
	if !switched {
		return nil
	}
	var warnings []string
	for _, key := range []string{"previous_response_id", "prompt_cache_key", "prompt_cache_id"} {
		if _, ok := object[key]; ok {
			warnings = appendUniqueString(warnings, "opaque_provider_state_dropped")
		}
	}
	if tools, ok := object["tools"].([]any); ok {
		for _, raw := range tools {
			tool, _ := raw.(map[string]any)
			toolType := jsonvalue.String(tool["type"])
			if toolType != "" && toolType != "function" {
				warnings = appendUniqueString(warnings, "provider_specific_tool_requires_support")
			}
		}
	}
	return warnings
}

func (s *conversationHandoffStore) Prepare(key conversationKey, target AccountType, path string, body []byte) ([]byte, contextHandoffResult, error) {
	if s == nil || key.conversationID == "" || target == "" || len(body) == 0 {
		return body, contextHandoffResult{}, nil
	}
	// The handoff store is best-effort retention for provider switches;
	// its memory limits protect the process, not the user. Oversized input
	// passes through unrewritten instead of failing the request.
	if len(body) > maxContextBytes || len(key.owner)+len(key.conversationID) > maxPinBytes {
		return body, contextHandoffResult{Warnings: []string{"handoff_input_oversize"}}, nil
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return body, contextHandoffResult{}, nil
	}
	object := contextRequestObject(root)
	format := detectContextWireFormat(path, object)
	if format == contextFormatUnknown {
		return body, contextHandoffResult{}, nil
	}
	current := irLegacyMessages(normalizeConversationIR(format, object, key.conversationID, 0))
	localState := extractProviderLocalState(object)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	record, exists := s.records[key]
	if exists && record.Fault != "" {
		delete(s.records, key)
		record, exists = conversationHandoffRecord{}, false
	}
	if exists {
		var err error
		record, err = cloneHandoffRecord(record)
		if err != nil {
			return nil, contextHandoffResult{}, err
		}
	}
	fromProvider := record.LastProvider
	lastFailedTransition := len(record.Transitions) > 0 && record.Transitions[len(record.Transitions)-1].StatusCode >= 400 && record.Transitions[len(record.Transitions)-1].To == target
	if lastFailedTransition && record.State.LastTransitionFrom != "" {
		fromProvider = record.State.LastTransitionFrom
	}
	switched := exists && fromProvider != "" && fromProvider != target
	mode := TransitionNative
	if switched {
		probe := record.State
		probe.IR = conversationIRFromMessages(mergeConversationMessages(record.State.Messages, current), key.conversationID, record.State.TransitionEpoch+1)
		plan := CanTransition(probe, fromProvider, target, s.registry)
		if !plan.Allowed {
			return nil, contextHandoffResult{Switched: true, From: fromProvider, Mode: plan.Mode, Warnings: plan.Warnings}, fmt.Errorf("provider transition %s->%s is incompatible: %s", fromProvider, target, strings.Join(plan.Warnings, ","))
		}
		mode = plan.Mode
	}
	result := contextHandoffResult{Switched: switched, From: fromProvider, Mode: mode, Warnings: detectContextWarnings(object, switched)}

	messages := current
	previouslyCompacted := exists && record.State.Summary != ""
	if switched {
		if mode == TransitionSummary {
			messages = summaryHandoffMessages(record.State.Messages, current, record.State.Summary)
		} else {
			messages = mergeConversationMessages(record.State.Messages, current)
		}
		result.RemovedState = removedProviderFieldNames(root, nil)
		stripIncompatibleProviderFields(root)
		if len(record.State.Messages) == 0 {
			result.Warnings = appendUniqueString(result.Warnings, "normalized_history_unavailable")
		}
	} else if exists {
		// Native clients often send only a new turn plus a response ID.
		// Preserve the pool's portable history for a later provider fallback.
		messages = mergeConversationMessages(record.State.Messages, current)
	}

	var warnings []string
	messages, warnings = sanitizeConversationToolPairs(messages)
	for _, warning := range warnings {
		result.Warnings = appendUniqueString(result.Warnings, warning)
	}

	var summary string
	var compacted bool
	messages, summary, compacted = compactConversationMessages(messages)

	// Compaction can change the cut boundary. Validate tool pairing again after
	// the cut, then regenerate provider-local IDs only for surviving pairs.
	messages, warnings = sanitizeConversationToolPairs(messages)
	for _, warning := range warnings {
		result.Warnings = appendUniqueString(result.Warnings, warning)
	}
	if switched {
		messages, warnings = regenerateToolCallIDs(messages, key.conversationID, target, record.State.TransitionEpoch+1)
		for _, warning := range warnings {
			result.Warnings = appendUniqueString(result.Warnings, warning)
		}
		renderConversationIR(format, object, conversationIRFromMessages(messages, key.conversationID, record.State.TransitionEpoch+1))
		result.Compacted = compacted || previouslyCompacted
	}

	if !exists {
		record.State = ConversationState{
			ID: key.conversationID, Metadata: make(map[string]any),
			ProviderState:    make(map[string]ProviderLocalState),
			ProviderSessions: make(map[AccountType]*ProviderSessionState),
		}
	}
	if record.State.ProviderState == nil {
		record.State.ProviderState = make(map[string]ProviderLocalState)
	}
	if record.State.ProviderSessions == nil {
		record.State.ProviderSessions = make(map[AccountType]*ProviderSessionState)
	}
	if switched {
		// The incoming request still belongs to the client conversation. Any
		// opaque identifier it carries belongs to the previous upstream.
		if len(localState.Identifiers) > 0 {
			record.State.ProviderState[string(fromProvider)] = localState
			recordProviderSession(&record.State, fromProvider, localState)
		}
		record.State.TransitionEpoch++
		result.Epoch = record.State.TransitionEpoch
		record.State.LastTransitionFrom = fromProvider
		// Re-entry begins a new native epoch; old provider state is retained
		// under its own provider but must not be supplied to this request.
		record.State.ProviderSessions[target] = &ProviderSessionState{Provider: target, Epoch: record.State.TransitionEpoch}
		record.State.ProviderState[string(target)] = ProviderLocalState{}
		record.Transitions = append(record.Transitions, TransitionDiagnostic{
			ConversationID: key.conversationID, From: result.From, To: target,
			Epoch: result.Epoch, Mode: result.Mode, FreshSession: true,
			RemovedState: append([]string(nil), result.RemovedState...),
			Warnings:     append([]string(nil), result.Warnings...), Timestamp: time.Now().UTC(),
		})
		if len(record.Transitions) > 32 {
			record.Transitions = record.Transitions[len(record.Transitions)-32:]
		}
	} else {
		if len(localState.Identifiers) > 0 {
			record.State.ProviderState[string(target)] = localState
		}
		recordProviderSession(&record.State, target, localState)
	}
	record.State.Messages = messages
	record.State.IR = conversationIRFromMessages(messages, key.conversationID, record.State.TransitionEpoch)
	record.State.Tools = toolsFromMessages(messages)
	if summary != "" {
		record.State.Summary = summary
	}
	record.State.ActiveProvider = target
	record.State.UpdatedAt = time.Now().UTC()
	record.LastProvider = target
	if err := s.saveLocked(key, record); err != nil {
		log.Printf("handoff retention skipped for conversation %s: %v", key.conversationID, err)
		result.Warnings = appendUniqueString(result.Warnings, "handoff_retention_skipped")
	}

	// Same-provider requests are never rewritten by the handoff store. Native
	// providers already own their context/compaction semantics; the compacted
	// representation above is only the pool's internal copy for a future switch.
	if !switched {
		return body, result, nil
	}
	rewritten, err := json.Marshal(root)
	if err != nil {
		return nil, result, err
	}
	return rewritten, result, nil
}

func (s *conversationHandoffStore) State(key conversationKey) (ConversationState, bool) {
	if s == nil {
		return ConversationState{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	record, ok := s.records[key]
	if !ok || record.Fault != "" {
		return ConversationState{}, false
	}
	copy, err := cloneHandoffRecord(record)
	return copy.State, err == nil
}

// resolveConversationKey resolves an external conversation ID to its scoped
// record; without an owner, an ID shared by several owners reports the
// collision instead of guessing.
func (s *conversationHandoffStore) resolveConversationKey(owner, conversationID string) (conversationKey, int) {
	if s == nil || conversationID == "" {
		return conversationKey{}, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	if owner != "" {
		key := conversationScopedKey(owner, conversationID)
		if _, ok := s.records[key]; ok {
			return key, 1
		}
		return conversationKey{}, 0
	}
	found, matches := conversationKey{}, 0
	for key := range s.records {
		if key.conversationID == conversationID {
			found = key
			matches++
		}
	}
	if matches != 1 {
		return conversationKey{}, matches
	}
	return found, 1
}

func (s *conversationHandoffStore) TransitionDiagnostics(key conversationKey) []TransitionDiagnostic {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	if key.conversationID != "" {
		return append([]TransitionDiagnostic(nil), s.records[key].Transitions...)
	}
	var events []TransitionDiagnostic
	for _, record := range s.records {
		events = append(events, record.Transitions...)
	}
	return events
}

func (h *proxyHandler) transitionForTrace(owner, conversationID string, target AccountType, headers http.Header) *TransitionDiagnostic {
	if conversationID == "" {
		return nil
	}
	key := conversationScopedKey(owner, conversationID)
	state, ok := h.contextHandoff.State(key)
	if !ok || state.ActiveProvider != target {
		return nil
	}
	if headers.Get("X-Pool-Context-Handoff") != "provider-switch" {
		// Direct Antigravity requests may enter after a prepared handoff without
		// passing through the normal HTTP wrapper.
		session := state.ProviderSessions[target]
		if session == nil || session.Established || state.LastTransitionFrom == "" {
			return nil
		}
	}
	events := h.contextHandoff.TransitionDiagnostics(key)
	if len(events) == 0 || events[len(events)-1].Epoch != state.TransitionEpoch {
		return nil
	}
	event := events[len(events)-1]
	return &event
}

func (s *conversationHandoffStore) MarkTransitionOutcome(key conversationKey, epoch uint64, status int, class errclass.ProviderClass, recovery bool) {
	if s == nil || key.conversationID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	record, ok := s.records[key]
	if ok {
		copy, err := cloneHandoffRecord(record)
		if err != nil {
			return
		}
		record = copy
	}
	if !ok || len(record.Transitions) == 0 {
		return
	}
	for i := len(record.Transitions) - 1; i >= 0; i-- {
		if record.Transitions[i].Epoch <= epoch {
			record.Transitions[i].StatusCode = status
			if class != "" {
				record.Transitions[i].ErrorClass = class
			}
			record.Transitions[i].RecoveryRetry = record.Transitions[i].RecoveryRetry || recovery
			s.saveOutcomeLocked(key, record)
			return
		}
	}
}

func (s *conversationHandoffStore) NativeSessionSeed(key conversationKey, provider AccountType) (string, bool) {
	if s == nil || key.conversationID == "" {
		return key.conversationID, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	record, ok := s.records[key]
	if !ok {
		return key.conversationID, true
	}
	session := record.State.ProviderSessions[provider]
	if session == nil {
		return key.conversationID, true
	}
	if session.NativeSessionID != "" {
		return session.NativeSessionID, !session.Established
	}
	if session.Epoch == 0 {
		return key.conversationID, !session.Established
	}
	return fmt.Sprintf("%s\x00%s\x00%d", key.conversationID, provider, session.Epoch), !session.Established
}

func (s *conversationHandoffStore) BindNativeSession(key conversationKey, provider AccountType, nativeID string) {
	if s == nil || key.conversationID == "" || nativeID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	record, ok := s.records[key]
	if ok {
		copy, err := cloneHandoffRecord(record)
		if err != nil {
			return
		}
		record = copy
	}
	if !ok {
		return
	}
	if session := record.State.ProviderSessions[provider]; session != nil {
		session.NativeSessionID = nativeID
		s.saveOutcomeLocked(key, record)
	}
}

func (s *conversationHandoffStore) MarkNativeSessionEstablished(key conversationKey, provider AccountType) {
	if s == nil || key.conversationID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	record, ok := s.records[key]
	if ok {
		copy, err := cloneHandoffRecord(record)
		if err != nil {
			return
		}
		record = copy
	}
	if !ok {
		return
	}
	if session := record.State.ProviderSessions[provider]; session != nil {
		session.Established = true
		s.saveOutcomeLocked(key, record)
	}
}

func (s *conversationHandoffStore) RecoverNativeSession(attempt *TransitionAttempt) bool {
	if s == nil || attempt == nil || attempt.RecoveryUsed || attempt.ConversationID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	record, ok := s.records[attempt.Key()]
	if ok {
		copy, err := cloneHandoffRecord(record)
		if err != nil {
			return false
		}
		record = copy
	}
	if !ok || record.State.ActiveProvider != attempt.To || record.State.LastTransitionFrom != attempt.From ||
		record.State.TransitionEpoch != attempt.Epoch || attempt.Epoch == 0 {
		return false
	}
	session := record.State.ProviderSessions[attempt.To]
	if session == nil || session.Established || session.Epoch != attempt.Epoch {
		return false
	}
	record.State.TransitionEpoch++
	if len(record.Transitions) > 0 {
		record.Transitions[len(record.Transitions)-1].Epoch = record.State.TransitionEpoch
		record.Transitions[len(record.Transitions)-1].RecoveryRetry = true
	}
	record.State.ProviderSessions[attempt.To] = &ProviderSessionState{Provider: attempt.To, Epoch: record.State.TransitionEpoch}
	record.State.ProviderState[string(attempt.To)] = ProviderLocalState{}
	if err := s.saveLocked(attempt.Key(), record); err != nil {
		return false
	}
	attempt.Epoch = record.State.TransitionEpoch
	attempt.RecoveryUsed = true
	return true
}

func (s *conversationHandoffStore) RecordAssistantText(key conversationKey, provider AccountType, text string) error {
	text = strings.TrimSpace(text)
	if s == nil || key.conversationID == "" || provider == "" || text == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	record, ok := s.records[key]
	if ok {
		copy, err := cloneHandoffRecord(record)
		if err != nil {
			return err
		}
		record = copy
	}
	if !ok {
		record.State = ConversationState{
			ID: key.conversationID, Metadata: make(map[string]any),
			ProviderState:    make(map[string]ProviderLocalState),
			ProviderSessions: make(map[AccountType]*ProviderSessionState),
		}
	}
	message := Message{Role: "assistant", Parts: []MessagePart{{Type: "text", Text: text}}}
	if count := len(record.State.Messages); count > 0 &&
		messageFingerprint(record.State.Messages[count-1]) == messageFingerprint(message) {
		recordProviderSession(&record.State, provider, ProviderLocalState{})
		record.State.UpdatedAt = time.Now().UTC()
		record.State.IR = conversationIRFromMessages(record.State.Messages, key.conversationID, record.State.TransitionEpoch)
		record.State.ActiveProvider = provider
		record.LastProvider = provider
		return s.saveOutcomeLocked(key, record)
	}
	record.State.Messages = append(record.State.Messages, message)
	record.State.Messages, _ = sanitizeConversationToolPairs(record.State.Messages)
	record.State.Messages, record.State.Summary, _ = compactConversationMessages(record.State.Messages)
	record.State.Messages, _ = sanitizeConversationToolPairs(record.State.Messages)
	record.State.Tools = toolsFromMessages(record.State.Messages)
	record.State.IR = conversationIRFromMessages(record.State.Messages, key.conversationID, record.State.TransitionEpoch)
	recordProviderSession(&record.State, provider, ProviderLocalState{})
	record.State.UpdatedAt = time.Now().UTC()
	record.State.ActiveProvider = provider
	record.LastProvider = provider
	return s.saveOutcomeLocked(key, record)
}

func responseTextFromObject(object map[string]any) string {
	var parts []string
	if delta, _ := object["delta"].(string); delta != "" {
		parts = append(parts, delta)
	}
	if delta, ok := object["delta"].(map[string]any); ok {
		if text, _ := delta["text"].(string); text != "" {
			parts = append(parts, text)
		}
	}
	if response, ok := object["response"].(map[string]any); ok {
		if text := responseTextFromObject(response); text != "" {
			parts = append(parts, text)
		}
	}
	if output, ok := object["output"].([]any); ok {
		for _, raw := range output {
			item, _ := raw.(map[string]any)
			if content, ok := item["content"].([]any); ok {
				for _, rawContent := range content {
					block, _ := rawContent.(map[string]any)
					if text, _ := block["text"].(string); text != "" {
						parts = append(parts, text)
					}
				}
			}
		}
	}
	if content, ok := object["content"].([]any); ok {
		for _, raw := range content {
			block, _ := raw.(map[string]any)
			if text, _ := block["text"].(string); text != "" {
				parts = append(parts, text)
			}
		}
	}
	if choices, ok := object["choices"].([]any); ok {
		for _, raw := range choices {
			choice, _ := raw.(map[string]any)
			for _, key := range []string{"delta", "message"} {
				container, _ := choice[key].(map[string]any)
				if text, _ := container["content"].(string); text != "" {
					parts = append(parts, text)
				}
			}
		}
	}
	if candidates, ok := object["candidates"].([]any); ok {
		for _, raw := range candidates {
			candidate, _ := raw.(map[string]any)
			content, _ := candidate["content"].(map[string]any)
			rawParts, _ := content["parts"].([]any)
			for _, rawPart := range rawParts {
				part, _ := rawPart.(map[string]any)
				if thought, _ := part["thought"].(bool); thought {
					continue
				}
				if text, _ := part["text"].(string); text != "" {
					parts = append(parts, text)
				}
			}
		}
	}
	return strings.Join(parts, "")
}

func extractAssistantTextFromResponseSample(sample []byte) string {
	sample = bytes.TrimSpace(sample)
	if len(sample) == 0 {
		return ""
	}
	var direct map[string]any
	if json.Unmarshal(sample, &direct) == nil {
		return strings.TrimSpace(responseTextFromObject(direct))
	}
	var deltas strings.Builder
	var completed string
	scanner := bufio.NewScanner(bytes.NewReader(sample))
	scanner.Buffer(make([]byte, 64*1024), 2<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var event map[string]any
		if json.Unmarshal([]byte(data), &event) != nil {
			continue
		}
		text := responseTextFromObject(event)
		if text == "" {
			continue
		}
		eventType := jsonvalue.String(event["type"])
		if strings.Contains(eventType, "delta") {
			deltas.WriteString(text)
		} else {
			completed = text
		}
	}
	if deltas.Len() > 0 {
		return strings.TrimSpace(deltas.String())
	}
	return strings.TrimSpace(completed)
}

func (h *proxyHandler) prepareProviderContextHandoff(
	w http.ResponseWriter,
	owner, conversationID string,
	target AccountType,
	path string,
	body []byte,
) ([]byte, error) {
	store := h.contextHandoff
	if store == nil {
		if conversationID == "" {
			return body, nil
		}
		return nil, fmt.Errorf("conversation handoff store is not initialized")
	}
	rewritten, result, err := store.Prepare(conversationScopedKey(owner, conversationID), target, path, body)
	if err != nil {
		return nil, err
	}
	if target == AccountTypeAntigravity {
		compacted, didCompact, compactErr := compactAntigravityRequestBody(h.pool.antigravity, path, rewritten)
		if compactErr != nil {
			return nil, compactErr
		}
		if didCompact {
			rewritten = compacted
			result.Compacted = true
			log.Printf("conversation=%s provider=%s context_compacted=true", conversationID, target)
		}
	}
	if result.Switched {
		w.Header().Set("X-Pool-Context-Handoff", "provider-switch")
		w.Header().Set("X-Pool-Transition-Mode", string(result.Mode))
		w.Header().Set("X-Pool-Transition", string(result.From)+"->"+string(target))
		w.Header().Set("X-Pool-Transition-Epoch", fmt.Sprint(result.Epoch))
		w.Header().Set("X-Pool-Native-Session", "fresh")
		log.Printf("conversation=%s transition=%s->%s mode=%s", conversationID, result.From, target, result.Mode)
	}
	if result.Compacted {
		w.Header().Set("X-Pool-Context-Compacted", "true")
	}
	if len(result.Warnings) > 0 {
		w.Header().Set("X-Pool-Context-Warning", strings.Join(result.Warnings, ","))
	}
	return rewritten, nil
}
