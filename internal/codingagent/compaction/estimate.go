package compaction

import (
	"encoding/json"
	"slices"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

// estimatedImageChars is Pi's per-image character estimate (ESTIMATED_IMAGE_CHARS).
const estimatedImageChars = 4800

// jsLength returns JavaScript's String.length for s: its UTF-16 code units. Runs of ASCII are counted eight bytes at a time.
func jsLength(s string) int {
	units := 0
	for len(s) > 0 {
		if s[0] < utf8.RuneSelf {
			n := jsstring.ASCIIPrefix(s)
			s = s[n:]
			units += n
			continue
		}
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return units
}

func ceilQuarter(chars int) int { return (chars + 3) / 4 }

// contentBlocksChars sums text lengths and a fixed estimate per image
// (compaction.ts estimateTextAndImageContentChars).
func contentBlocksChars[T any](blocks []T) int {
	chars := 0
	for _, block := range blocks {
		switch block := any(block).(type) {
		case ai.TextContent:
			chars += jsLength(block.Text)
		case ai.ImageContent:
			chars += estimatedImageChars
		}
	}
	return chars
}

// customContentChars sizes a decoded custom-message content value: a string or
// an array of content-block objects.
func customContentChars(content any) int {
	if raw, ok := content.(json.RawMessage); ok {
		// A content array an extension wrote is kept as its JSON text, which holds the members in the order it wrote them.
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return jsLength(text)
		}
		var blocks []json.RawMessage
		if json.Unmarshal(raw, &blocks) != nil {
			return 0
		}
		chars := 0
		for _, block := range blocks {
			chars += rawBlockChars(block)
		}
		return chars
	}
	switch content := content.(type) {
	case string:
		return jsLength(content)
	case []any:
		chars := 0
		for _, block := range content {
			fields, _ := block.(map[string]any)
			switch fields["type"] {
			case "text":
				text, _ := fields["text"].(string)
				chars += jsLength(text)
			case "image":
				chars += estimatedImageChars
			}
		}
		return chars
	}
	return 0
}

// rawBlockChars sizes one content block kept as JSON text: a text block by its text, an image block by the image estimate, anything else (or a block that does not decode) as 0.
func rawBlockChars(block json.RawMessage) int {
	var fields map[string]json.RawMessage
	if json.Unmarshal(block, &fields) != nil {
		return 0
	}
	var kind string
	if json.Unmarshal(fields["type"], &kind) != nil {
		return 0
	}
	switch kind {
	case "text":
		var text string
		if json.Unmarshal(fields["text"], &text) != nil {
			return 0
		}
		return jsLength(text)
	case "image":
		return estimatedImageChars
	}
	return 0
}

// estimateSystemTokens sizes a system message with its sections and added
// tool declarations.
func estimateSystemTokens(system ai.SystemMessage) int {
	chars := 0
	switch content := system.Content.(type) {
	case ai.SystemText:
		chars += jsLength(string(content))
	case ai.SystemTextBlocks:
		chars += contentBlocksChars(content)
	}
	for _, section := range system.Sections {
		if section.Value != nil {
			chars += jsLength(*section.Value)
		}
	}
	if len(system.ToolsAdded) > 0 {
		chars += ai.JSONStringifyLength(system.ToolsAdded)
	}
	return ceilQuarter(chars)
}

// EstimateTokens estimates one context message with the chars/4 heuristic,
// counting JavaScript string lengths (compaction.ts estimateTokens). Unknown
// roles count as zero.
func EstimateTokens(message agent.AgentMessage) int {
	switch {
	case message.System != nil:
		return estimateSystemTokens(*message.System)
	case message.User != nil:
		return ceilQuarter(contentBlocksChars(message.ContentBlocks()))
	case message.Assistant != nil:
		chars := 0
		for _, block := range message.Assistant.Content {
			switch block := block.(type) {
			case ai.TextContent:
				chars += jsLength(block.Text)
			case ai.ThinkingContent:
				chars += jsLength(block.Thinking)
			case ai.ToolCall:
				chars += jsLength(block.Name) + ai.JSONStringifyLength(block.Arguments)
			}
		}
		return ceilQuarter(chars)
	case message.ToolResult != nil:
		return ceilQuarter(contentBlocksChars(message.ToolResult.Content))
	case message.Custom != nil:
		switch role, _ := message.Custom["role"].(string); role {
		case agent.RoleCustom:
			return ceilQuarter(customContentChars(message.Custom["content"]))
		case agent.RoleBashExecution:
			// !! output is excluded from the LLM context (see convertToLlm)
			if excluded, _ := message.Custom["excludeFromContext"].(bool); excluded {
				return 0
			}
			command, _ := message.Custom["command"].(string)
			output, _ := message.Custom["output"].(string)
			return ceilQuarter(jsLength(command) + jsLength(output))
		case agent.RoleBranchSummary, agent.RoleCompactionSummary:
			summary, _ := message.Custom["summary"].(string)
			return ceilQuarter(jsLength(summary))
		}
	}
	return 0
}

// getAssistantUsage returns an assistant message's usage when it is valid:
// not aborted or errored, and with a nonzero context size.
func getAssistantUsage(message agent.AgentMessage) *ai.Usage {
	assistant := message.Assistant
	if assistant == nil || assistant.Usage == nil || assistant.StopReason == ai.StopReasonAborted || assistant.StopReason == ai.StopReasonError {
		return nil
	}
	if agent.CalculateContextTokens(*assistant.Usage) <= 0 {
		return nil
	}
	return assistant.Usage
}

// EstimateContextTokens estimates context size from the last valid assistant
// usage plus an estimate of the messages after it, or from the messages alone
// when no usage exists (compaction.ts estimateContextTokens). LastUsageIndex
// is -1 for Pi's null.
func EstimateContextTokens(messages []agent.AgentMessage) agent.ContextUsageEstimate {
	for i, message := range slices.Backward(messages) {
		usage := getAssistantUsage(message)
		if usage == nil {
			continue
		}
		usageTokens := agent.CalculateContextTokens(*usage)
		promptUsageTokens := agent.CalculatePromptTokens(*usage)
		trailing := estimateMessagesTokens(messages[i+1:])
		return agent.ContextUsageEstimate{
			Tokens:            usageTokens + trailing,
			UsageTokens:       usageTokens,
			TrailingTokens:    trailing,
			LastUsageIndex:    i,
			PromptTokens:      promptUsageTokens + trailing,
			PromptUsageTokens: promptUsageTokens,
		}
	}
	estimated := estimateMessagesTokens(messages)
	return agent.ContextUsageEstimate{Tokens: estimated, TrailingTokens: estimated, LastUsageIndex: -1, PromptTokens: estimated}
}

// EstimateProjectedContextTokens estimates a projected context without
// trusting usage captured before a later context edit or compaction on the
// branch (compaction.ts estimateProjectedContextTokens). Without trusted
// usage, it counts the replayed current system state once plus every
// non-system projected message.
func EstimateProjectedContextTokens(projection codingagent.SessionProjection, branchEntries []codingagent.SessionEntry) agent.ContextUsageEstimate {
	estimate := EstimateContextTokens(projection.Messages)
	if estimate.LastUsageIndex >= 0 {
		usageEntryID := ""
		projectedIndex := 0
		for _, entry := range projection.Entries {
			next := projectedIndex + len(entry.Messages)
			if estimate.LastUsageIndex < next {
				usageEntryID = entry.SourceEntry.Base().ID
				break
			}
			projectedIndex = next
		}
		usageEntryIndex := -1
		if usageEntryID != "" {
			usageEntryIndex = slices.IndexFunc(branchEntries, func(entry codingagent.SessionEntry) bool {
				return entry.Base().ID == usageEntryID
			})
		}
		latestInvalidating := -1
		for i, entry := range slices.Backward(branchEntries) {
			if entry.Base().Type == "compaction" {
				latestInvalidating = i
				break
			}
			if entry.Base().Type != "context_edit" {
				continue
			}
			// pig divergence (D136): an edit of an entry after the usage anchor (such as the omission of a failed retry attempt) leaves the anchor valid; upstream drops it for any later edit and re-estimates the whole history.
			if usageEntryIndex >= 0 && contextEditTargetsAfter(branchEntries, usageEntryIndex, entry) {
				continue
			}
			latestInvalidating = i
			break
		}
		if usageEntryIndex > latestInvalidating {
			return estimate
		}
	}
	tokens := 0
	if current := codingagent.CurrentSystemMessageView(projection.Messages); current != nil {
		tokens = estimateSystemTokens(*current)
	}
	for _, message := range projection.Messages {
		if message.Role() != "system" {
			tokens += EstimateTokens(message)
		}
	}
	return agent.ContextUsageEstimate{Tokens: tokens, TrailingTokens: tokens, LastUsageIndex: -1, PromptTokens: tokens}
}

// providerTokenRatio is the ratio of the provider's real token count to this package's four-characters-per-token estimate, measured on the span the
// context estimate takes from the latest trusted assistant usage: the usage's tokens over the estimate of the messages up to and including that
// assistant message. 0 when the estimate rests on no usage (a session without usage, or usage invalidated by a later compaction or context edit)
// or the span has no estimate. The usage also counts the system prompt, the tool definitions and the reasoning, which the messages do not hold,
// so the ratio is high, never low: the side a request that must not overflow the window needs. The messages are in memory and are already
// walked for the estimate; no session history is read for this.
func providerTokenRatio(projection codingagent.SessionProjection, estimate agent.ContextUsageEstimate) float64 {
	if estimate.LastUsageIndex < 0 || estimate.UsageTokens <= 0 {
		return 0
	}
	span := estimateMessagesTokens(projection.Messages[:estimate.LastUsageIndex+1])
	if span <= 0 {
		return 0
	}
	return float64(estimate.UsageTokens) / float64(span)
}

// contextEditTargetsAfter reports whether a context_edit entry targets a branch entry after index.
func contextEditTargetsAfter(branchEntries []codingagent.SessionEntry, index int, edit codingagent.SessionEntry) bool {
	var parsed codingagent.ContextEditEntry
	if json.Unmarshal(edit.Raw(), &parsed) != nil {
		return false
	}
	target := slices.IndexFunc(branchEntries, func(entry codingagent.SessionEntry) bool { return entry.Base().ID == parsed.TargetID })
	return target > index
}
