package sdk

import (
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/extensions/sdk/json"
)

func TestEncodeResponsePreservesPrepareArgumentsErrorDetails(t *testing.T) {
	err := &PrepareArgumentsError{
		Message: "invalid edit",
		Details: map[string]any{"line": 42, "kind": "mismatch"},
	}
	frame, encErr := encodeResponse("req-1", nil, err)
	if encErr != nil {
		t.Fatalf("encodeResponse: %v", encErr)
	}
	raw := string(frame)
	if !strings.Contains(raw, `"invalid edit"`) || !strings.Contains(raw, `"details"`) || !strings.Contains(raw, `"mismatch"`) {
		t.Fatalf("encoded frame missing details: %s", raw)
	}
}

func TestOrderedReplyPreservesModelKeyOrderForPrepareArguments(t *testing.T) {
	params, order, err := unmarshalFrameObject([]byte(`{"z":1,"a":2,"m":3}`))
	if err != nil {
		t.Fatalf("UnmarshalOrdered: %v", err)
	}
	params["a"] = 20
	frame, err := encodeResponse("req-2", orderedReply{value: params, order: order}, nil)
	if err != nil {
		t.Fatalf("encodeResponse: %v", err)
	}
	raw := string(frame)
	want := `{"z":1,"a":20,"m":3}`
	if !strings.Contains(raw, want) {
		t.Fatalf("encoded frame = %s, want %s", raw, want)
	}
}

func TestChildAndParentToolPartialArgsRouteIndependentlyAndRecoverPanics(t *testing.T) {
	ext := New("partial-routing-test")
	var parentCalls []string
	var childCalls []string

	ext.RegisterTool(ToolDefinition{
		Name:        "shared_tool",
		Description: "parent tool",
		Parameters:  map[string]any{"type": "object"},
		Execute:     func(Context, map[string]any) (any, error) { return nil, nil },
		OnPartialArgs: func(_ Context, evt ToolPartialArgsEvent) {
			parentCalls = append(parentCalls, evt.ToolCallID+":"+string(evt.PartialArgs))
			if evt.ToolCallID == "panic-parent" {
				panic("simulated user callback panic")
			}
		},
	})

	child := &AgentSession{
		ext:      ext,
		id:       "child-42",
		partials: map[string]ToolPartialArgsFunc{},
	}
	child.partials["shared_tool"] = func(_ Context, evt ToolPartialArgsEvent) {
		childCalls = append(childCalls, evt.ToolCallID+":"+string(evt.PartialArgs))
	}
	if !ext.children.add(child) {
		t.Fatal("failed to register child session")
	}

	dispatch := func(evt ToolPartialArgsEvent) {
		raw, err := json.Marshal(evt)
		if err != nil {
			t.Fatal(err)
		}
		ext.handleNotifyAt(envelope{
			Type:   msgNotify,
			Notify: &notifyMsg{Method: "tool_partial_args", Args: raw},
		}, 0)
	}

	// Child event must reach only the child callback, never the parent tool of the same name.
	dispatch(ToolPartialArgsEvent{
		ToolCallID:   "c1",
		ToolName:     "shared_tool",
		PartialArgs:  json.RawMessage(`{"from":"child"}`),
		ChildSession: "child-42",
	})
	// Parent event that panics must be recovered without crashing the loop.
	dispatch(ToolPartialArgsEvent{
		ToolCallID:  "panic-parent",
		ToolName:    "shared_tool",
		PartialArgs: json.RawMessage(`{"from":"parent-panic"}`),
	})
	// Subsequent parent event still arrives after recovered panic.
	dispatch(ToolPartialArgsEvent{
		ToolCallID:  "p2",
		ToolName:    "shared_tool",
		PartialArgs: json.RawMessage(`{"from":"parent"}`),
	})

	if len(childCalls) != 1 || childCalls[0] != `c1:{"from":"child"}` {
		t.Fatalf("childCalls = %v, want only child event", childCalls)
	}
	if len(parentCalls) != 2 || parentCalls[0] != `panic-parent:{"from":"parent-panic"}` || parentCalls[1] != `p2:{"from":"parent"}` {
		t.Fatalf("parentCalls = %v, want panic-parent and p2 only", parentCalls)
	}
}
