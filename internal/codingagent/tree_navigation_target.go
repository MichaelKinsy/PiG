package codingagent

import (
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/extensions/sdk/json"
)

// TreeNavigationTarget describes where the leaf moves when navigating the tree to an entry
// (mirrors upstream TreeNavigationTarget in packages/coding-agent/src/core/agent-session.ts).
type TreeNavigationTarget struct {
	// NewLeafID is the new leaf, or nil for the root.
	NewLeafID *string
	// EditorText is the text of a selected user or custom message, put back in the editor.
	EditorText string
}

// ResolveTreeNavigationTarget resolves where the leaf moves when navigating the tree to entry.
// A user or custom message moves the leaf to its parent (nil for root) and returns its text for the editor;
// any other entry becomes the leaf itself.
// Mirrors upstream resolveTreeNavigationTarget (agent-session.ts, Pi 12a7ca7ee5, #12577).
func ResolveTreeNavigationTarget(entry SessionEntry) TreeNavigationTarget {
	if message, ok := AsMessage(entry); ok && message.Message.User != nil {
		var text strings.Builder
		for _, block := range message.Message.ContentBlocks() {
			if textBlock, ok := block.(ai.TextContent); ok {
				text.WriteString(textBlock.Text)
			}
		}
		return TreeNavigationTarget{NewLeafID: entry.Base().ParentID, EditorText: text.String()}
	}
	if entry.Base().Type == "custom_message" {
		return TreeNavigationTarget{NewLeafID: entry.Base().ParentID, EditorText: customMessageEditorText(entry.Raw())}
	}
	id := entry.Base().ID
	return TreeNavigationTarget{NewLeafID: &id}
}

// customMessageEditorText mirrors contentText(entry.content, ""): a string
// content is returned as is, and block content joins its text blocks.
func customMessageEditorText(raw json.RawMessage) string {
	var wire struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &wire) != nil {
		return ""
	}
	var text string
	if json.Unmarshal(wire.Content, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(wire.Content, &blocks) != nil {
		return ""
	}
	var joined strings.Builder
	for _, block := range blocks {
		if block.Type == "text" {
			joined.WriteString(block.Text)
		}
	}
	return joined.String()
}
