package coding

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

func TestSessionDispatchPartialToolArgs(t *testing.T) {
	var mu sync.Mutex
	var got []extension.ToolPartialArgsEvent

	s := &Session{}
	def := extension.ToolDefinition{
		Name:               "preview_tool",
		Description:        "preview",
		Parameters:         json.RawMessage(`{"type":"object"}`),
		StreamsPartialArgs: true,
		OnPartialArgs: func(_ context.Context, evt extension.ToolPartialArgsEvent) {
			mu.Lock()
			got = append(got, evt)
			mu.Unlock()
		},
	}
	s.toolRegistry = sessionToolRegistry{
		entries: []sessionToolEntry{
			{registration: extension.RegisteredTool{Definition: def}},
		},
		index: map[string]int{"preview_tool": 0},
	}
	s.hasPartialArgTools.Store(true)

	partial := &ai.AssistantMessage{
		Content: []ai.AssistantContentBlock{
			ai.ToolCall{ID: "tc-1", Name: "preview_tool", Arguments: map[string]any{"q": "hel"}},
		},
	}
	s.dispatchPartialToolArgs(agent.MessageUpdateEvent{
		AssistantMessageEvent: ai.ToolCallDeltaEvent{ContentIndex: 0, Delta: "hel", Partial: partial},
	})
	// Final ToolCallEndEvent always flushes with Complete=true even within throttle window.
	s.dispatchPartialToolArgs(agent.MessageUpdateEvent{
		AssistantMessageEvent: ai.ToolCallEndEvent{
			ContentIndex: 0,
			ToolCall:     ai.ToolCall{ID: "tc-1", Name: "preview_tool", Arguments: map[string]any{"q": "hello"}},
			Partial:      partial,
		},
	})

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("partial events = %d, want 2: %+v", len(got), got)
	}
	if got[0].Complete || string(got[0].PartialArgs) != `{"q":"hel"}` {
		t.Fatalf("event[0] = %+v (%s)", got[0], got[0].PartialArgs)
	}
	if !got[1].Complete || string(got[1].PartialArgs) != `{"q":"hello"}` {
		t.Fatalf("event[1] = %+v (%s)", got[1], got[1].PartialArgs)
	}
}
