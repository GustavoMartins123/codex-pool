package main

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

type conversationMessageRange struct {
	start int
	end   int
}

func conversationAtomicRanges(messages []Message) []conversationMessageRange {
	type pair struct {
		callIndex   int
		resultIndex int
	}
	pairs := make(map[string]pair)
	for messageIndex, message := range messages {
		for _, part := range message.Parts {
			if part.ToolID == "" {
				continue
			}
			current := pairs[part.ToolID]
			switch part.Type {
			case "tool_call":
				current.callIndex = messageIndex + 1
			case "tool_result":
				current.resultIndex = messageIndex + 1
			}
			pairs[part.ToolID] = current
		}
	}

	var linked []conversationMessageRange
	for _, current := range pairs {
		if current.callIndex == 0 || current.resultIndex == 0 {
			continue
		}
		callIndex := current.callIndex - 1
		resultIndex := current.resultIndex - 1
		if resultIndex < callIndex {
			continue
		}
		start := callIndex
		if trigger := precedingToolTriggerIndex(messages, callIndex); trigger >= 0 {
			start = trigger
		}
		linked = append(linked, conversationMessageRange{start: start, end: resultIndex})
	}

	var ranges []conversationMessageRange
	for index := 0; index < len(messages); {
		end := index
		for {
			expanded := false
			for _, candidate := range linked {
				if candidate.start <= end && candidate.end >= index && candidate.end > end {
					end = candidate.end
					expanded = true
				}
			}
			if !expanded {
				break
			}
		}
		ranges = append(ranges, conversationMessageRange{start: index, end: end})
		index = end + 1
	}
	return ranges
}

func messageCharacterSize(message Message) int {
	size := len(message.Role) + 8
	for _, part := range message.Parts {
		size += len(part.Text) + len(part.ToolName) + len(part.Arguments) + len(part.ImageURL) + len(part.MimeType) + len(part.Data) + 16
	}
	return size
}

func rangeCharacterSize(messages []Message, value conversationMessageRange) int {
	size := 0
	for index := value.start; index <= value.end; index++ {
		size += messageCharacterSize(messages[index])
	}
	return size
}

func messageHasToolParts(message Message) bool {
	for _, part := range message.Parts {
		if part.Type == "tool_call" || part.Type == "tool_result" {
			return true
		}
	}
	return false
}

func trimTextOnlyMessage(message Message, characterBudget int) (Message, bool) {
	if characterBudget <= len(message.Role)+8 || messageHasToolParts(message) {
		return Message{}, false
	}
	remaining := characterBudget - len(message.Role) - 8
	reversed := make([]MessagePart, 0, len(message.Parts))
	for index := len(message.Parts) - 1; index >= 0 && remaining > 16; index-- {
		part := message.Parts[index]
		if part.Type != "text" {
			continue
		}
		size := len(part.Text) + 16
		if size <= remaining {
			reversed = append(reversed, part)
			remaining -= size
			continue
		}
		keep := remaining - 16
		if keep > len(part.Text) {
			keep = len(part.Text)
		}
		if keep > 0 {
			part.Text = part.Text[len(part.Text)-keep:]
			reversed = append(reversed, part)
		}
		remaining = 0
	}
	if len(reversed) == 0 {
		return Message{}, false
	}
	parts := make([]MessagePart, len(reversed))
	for index := range reversed {
		parts[len(reversed)-1-index] = reversed[index]
	}
	return Message{Role: message.Role, Parts: parts}, true
}

func estimateContextTokens(messages []Message) int {
	characters := 0
	for _, message := range messages {
		characters += len(message.Role) + 8
		for _, part := range message.Parts {
			characters += len(part.Text) + len(part.ToolName) + len(part.Arguments) + len(part.ImageURL) + len(part.MimeType) + len(part.Data) + 16
		}
	}
	return (characters + 3) / 4
}

func compactConversationMessages(messages []Message) ([]Message, string, bool) {
	return compactConversationMessagesWithRecentTokens(messages, contextHandoffRecentTokens)
}

func compactConversationMessagesWithRecentTokens(messages []Message, recentTokens int) ([]Message, string, bool) {
	return compactConversationMessagesWithRecentTokensAndThreshold(messages, recentTokens, contextHandoffCompactTokens)
}

func compactConversationMessagesWithRecentTokensAndThreshold(messages []Message, recentTokens, threshold int) ([]Message, string, bool) {
	if recentTokens <= 0 {
		recentTokens = contextHandoffRecentTokens
	}
	if estimateContextTokens(messages) <= threshold {
		return messages, "", false
	}

	recent, recentStart := trimConversationMessagesWithStart(messages, recentTokens*4)
	if len(recent) == 0 {
		return messages, "", false
	}

	var summary strings.Builder
	summary.WriteString("Earlier conversation compacted by codex-pool:\n")
	for _, message := range messages[:recentStart] {
		for _, part := range message.Parts {
			if part.Type != "text" || part.Text == "" {
				continue
			}
			line := message.Role + ": " + part.Text + "\n"
			remaining := contextHandoffSummaryChars - summary.Len()
			if remaining <= 0 {
				break
			}
			if len(line) > remaining {
				line = line[:remaining]
			}
			summary.WriteString(line)
		}
		if summary.Len() >= contextHandoffSummaryChars {
			break
		}
	}
	summaryText := strings.TrimSpace(summary.String())
	compacted := []Message{{
		Role:  "system",
		Parts: []MessagePart{{Type: "text", Text: summaryText}},
	}}
	compacted = append(compacted, recent...)
	return compacted, summaryText, true
}

func trimAntigravityToolResults(messages []Message, maxTokens int) ([]Message, bool) {
	if maxTokens <= 0 {
		return messages, false
	}
	maxCharacters := maxTokens * 4
	const suffix = "\n[tool output truncated by codex-pool]"
	if maxCharacters <= len(suffix) {
		return messages, false
	}
	changed := false
	for messageIndex := range messages {
		for partIndex := range messages[messageIndex].Parts {
			part := &messages[messageIndex].Parts[partIndex]
			if part.Type != "tool_result" || len(part.Text) <= maxCharacters {
				continue
			}
			keep := maxCharacters - len(suffix)
			for keep > 0 && keep < len(part.Text) && !utf8.RuneStart(part.Text[keep]) {
				keep--
			}
			part.Text = part.Text[:keep] + suffix
			changed = true
		}
	}
	return messages, changed
}

func trimConversationMessagesWithStart(messages []Message, characterBudget int) ([]Message, int) {
	if characterBudget <= 0 || len(messages) == 0 {
		return nil, len(messages)
	}
	ranges := conversationAtomicRanges(messages)
	remaining := characterBudget
	selectedRange := len(ranges)
	var leadingTrimmed *Message

	for rangeIndex := len(ranges) - 1; rangeIndex >= 0; rangeIndex-- {
		current := ranges[rangeIndex]
		size := rangeCharacterSize(messages, current)
		if size <= remaining {
			remaining -= size
			selectedRange = rangeIndex
			continue
		}

		if current.start == current.end && !messageHasToolParts(messages[current.start]) {
			if trimmed, ok := trimTextOnlyMessage(messages[current.start], remaining); ok {
				leadingTrimmed = &trimmed
				selectedRange = rangeIndex
			}
		}
		break
	}

	if selectedRange == len(ranges) {
		// Correctness wins over the target budget: retain the latest atomic
		// tool exchange whole rather than creating a dangling call/result.
		last := ranges[len(ranges)-1]
		out := make([]Message, last.end-last.start+1)
		copy(out, messages[last.start:last.end+1])
		for index := range out {
			out[index].Parts = append([]MessagePart(nil), out[index].Parts...)
		}
		return out, last.start
	}

	start := ranges[selectedRange].start
	var out []Message
	if leadingTrimmed != nil {
		out = append(out, *leadingTrimmed)
		start = ranges[selectedRange].start
		selectedRange++
	}
	for rangeIndex := selectedRange; rangeIndex < len(ranges); rangeIndex++ {
		current := ranges[rangeIndex]
		for messageIndex := current.start; messageIndex <= current.end; messageIndex++ {
			copyMessage := messages[messageIndex]
			copyMessage.Parts = append([]MessagePart(nil), copyMessage.Parts...)
			out = append(out, copyMessage)
		}
	}
	return out, start
}

func trimConversationMessages(messages []Message, characterBudget int) []Message {
	out, _ := trimConversationMessagesWithStart(messages, characterBudget)
	return out
}

func compactAntigravityRequestBody(rt *antigravityRuntime, path string, body []byte) ([]byte, bool, error) {
	return compactAntigravityRequestBodyWithRecentTokens(rt, path, body, antigravityNormalRecentTokens)
}

func compactAntigravityRequestBodyWithRecentTokens(rt *antigravityRuntime, path string, body []byte, recentTokens int) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, nil
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return body, false, nil
	}
	object := contextRequestObject(root)
	format := detectContextWireFormat(path, object)
	if format == contextFormatUnknown {
		return body, false, nil
	}
	messages, _ := sanitizeConversationToolPairs(normalizeConversationMessages(format, object))
	if len(messages) == 0 {
		return body, false, nil
	}
	originalTokens := estimateAntigravityRequestTokens(rt, path, body)
	if originalTokens == 0 {
		originalTokens = estimateContextTokens(messages)
	}
	if originalTokens <= antigravityWireCompactTokens {
		return body, false, nil
	}
	if recentTokens <= 0 {
		recentTokens = antigravityEmergencyRecentTokens
	}
	targets := []int{recentTokens}
	if recentTokens > antigravityEmergencyRecentTokens {
		targets = append(targets, antigravityNormalMinRecentTokens, antigravityEmergencyRecentTokens)
	}
	var lastBody []byte
	for _, target := range targets {
		var candidateRoot map[string]any
		if json.Unmarshal(body, &candidateRoot) != nil {
			continue
		}
		candidateObject := contextRequestObject(candidateRoot)
		candidateMessages, _ := sanitizeConversationToolPairs(normalizeConversationMessages(format, candidateObject))
		toolResultLimit := antigravityNormalToolResultTokens
		if target <= antigravityEmergencyRecentTokens {
			toolResultLimit = antigravityEmergencyToolResultTokens
		}
		candidateMessages, toolResultsTrimmed := trimAntigravityToolResults(candidateMessages, toolResultLimit)
		compacted, _, compactedOK := compactConversationMessagesWithRecentTokensAndThreshold(candidateMessages, target, 0)
		if !compactedOK && !toolResultsTrimmed {
			continue
		}
		if !compactedOK {
			compacted = candidateMessages
		} else {
			compacted, _ = trimAntigravityToolResults(compacted, toolResultLimit)
		}
		compacted, _ = sanitizeConversationToolPairs(compacted)
		renderConversationMessages(format, candidateObject, compacted)
		encoded, err := json.Marshal(candidateRoot)
		if err != nil {
			return body, false, err
		}
		candidateTokens := estimateAntigravityRequestTokens(rt, path, encoded)
		if candidateTokens == 0 {
			candidateTokens = estimateContextTokens(compacted)
		}
		if candidateTokens >= originalTokens {
			continue
		}
		lastBody = encoded
		if candidateTokens <= antigravityWireCompactTokens {
			return encoded, true, nil
		}
	}
	if lastBody != nil {
		return lastBody, true, nil
	}
	return body, false, nil
}
