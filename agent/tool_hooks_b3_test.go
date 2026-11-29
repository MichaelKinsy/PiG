package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
)

type detailedPrepError struct {
	msg     string
	details any
}

func (e *detailedPrepError) Error() string          { return e.msg }
func (e *detailedPrepError) ToolResultDetails() any { return e.details }

type b3TestTool struct {
	name        string
	schema      json.RawMessage
	lenient     bool
	intentField string
	prepareFn   func(json.RawMessage) (json.RawMessage, error)
	gotArgs     json.RawMessage
	executed    bool
}

func (t *b3TestTool) Name() string                     { return t.name }
func (t *b3TestTool) Label() string                    { return t.name }
func (t *b3TestTool) ExecutionMode() ToolExecutionMode { return ToolModeSequential }
func (t *b3TestTool) ArgumentSchema() json.RawMessage  { return t.schema }
func (t *b3TestTool) LenientValidation() bool          { return t.lenient }
func (t *b3TestTool) IntentField() string              { return t.intentField }
func (t *b3TestTool) Schema() ai.ToolSchema {
	return ai.ToolSchema{Name: t.name, Description: "test", Parameters: map[string]any{"type": "object"}}
}
func (t *b3TestTool) PrepareArguments(raw json.RawMessage) (json.RawMessage, error) {
	if t.prepareFn != nil {
		return t.prepareFn(raw)
	}
	return raw, nil
}
func (t *b3TestTool) Execute(_ context.Context, _ string, params json.RawMessage, _ ToolUpdateCallback) (AgentToolResult, error) {
	t.executed = true
	t.gotArgs = append(json.RawMessage(nil), params...)
	return AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "ok"}}}, nil
}

func TestB3ExtractIntentFieldPreservesKeyOrder(t *testing.T) {
	raw := json.RawMessage(`{"z":1,"i":"Searching symbols","a":2,"m":3}`)
	stripped, intent := extractIntentField(raw, "i")
	if intent != "Searching symbols" {
		t.Fatalf("intent = %q, want Searching symbols", intent)
	}
	if string(stripped) != `{"z":1,"a":2,"m":3}` {
		t.Fatalf("stripped = %s, want key order preserved", stripped)
	}

	// Absent field returns original slice untouched.
	noField := json.RawMessage(`{"z":1,"a":2}`)
	got, gotIntent := extractIntentField(noField, "i")
	if gotIntent != "" || string(got) != string(noField) {
		t.Fatalf("absent field: got=%s intent=%q", got, gotIntent)
	}
}

func TestB3PrepareToolCallDetailedErrorAndLenientValidation(t *testing.T) {
	strictSchema := json.RawMessage(`{"type":"object","required":["requiredField"],"properties":{"requiredField":{"type":"string"}}}`)

	t.Run("PrepareArguments DetailedError populates Result.Details", func(t *testing.T) {
		tool := &b3TestTool{
			name:   "prep_err",
			schema: strictSchema,
			prepareFn: func(json.RawMessage) (json.RawMessage, error) {
				return nil, &detailedPrepError{
					msg:     "bad path",
					details: map[string]any{"code": "E_PATH", "hint": "relative"},
				}
			},
		}
		h := &loopHost{tools: func() []AgentTool { return []AgentTool{tool} }}
		outcome := h.prepareToolCall(t.Context(), pendingToolCall{id: "c1", name: "prep_err", args: toolCallArguments(`{}`)})
		if outcome.finalized == nil {
			t.Fatal("expected immediate finalized error")
		}
		details, ok := outcome.finalized.result.Details.(map[string]any)
		if !ok || details["code"] != "E_PATH" || details["hint"] != "relative" {
			t.Fatalf("Details = %#v, want E_PATH/relative", outcome.finalized.result.Details)
		}
	})

	t.Run("LenientValidation passes schema-invalid args through, strict rejects", func(t *testing.T) {
		strictTool := &b3TestTool{name: "strict_t", schema: strictSchema, lenient: false}
		hStrict := &loopHost{tools: func() []AgentTool { return []AgentTool{strictTool} }}
		outStrict := hStrict.prepareToolCall(t.Context(), pendingToolCall{id: "c2", name: "strict_t", args: toolCallArguments(`{"other":1}`)})
		if outStrict.finalized == nil || !outStrict.finalized.isError {
			t.Fatalf("strict tool should fail schema validation: %+v", outStrict)
		}

		lenientTool := &b3TestTool{name: "lenient_t", schema: strictSchema, lenient: true}
		hLenient := &loopHost{tools: func() []AgentTool { return []AgentTool{lenientTool} }}
		outLenient := hLenient.prepareToolCall(t.Context(), pendingToolCall{id: "c3", name: "lenient_t", args: toolCallArguments(`{"other":1}`)})
		if outLenient.prepared == nil {
			t.Fatalf("lenient tool should pass through prepared args: finalized=%+v", outLenient.finalized)
		}
		if string(outLenient.prepared.args) != `{"other":1}` {
			t.Fatalf("lenient args = %s, want {\"other\":1}", outLenient.prepared.args)
		}
	})

	t.Run("IntentField strips intent before emitToolExecutionStart and preserves order", func(t *testing.T) {
		tool := &b3TestTool{name: "intent_t", schema: json.RawMessage(`{"type":"object"}`), intentField: "i"}
		var events []AgentEvent
		h := &loopHost{
			tools: func() []AgentTool { return []AgentTool{tool} },
			sink:  func(ev AgentEvent) error { events = append(events, ev); return nil },
		}
		call := h.stripIntentField(pendingToolCall{id: "c4", name: "intent_t", args: toolCallArguments(`{"z":1,"i":"Read file","a":2}`)})
		h.emitToolExecutionStart(call)
		if len(events) != 1 {
			t.Fatalf("events = %d, want 1", len(events))
		}
		start, ok := events[0].(ToolExecutionStartEvent)
		if !ok {
			t.Fatalf("event = %T, want ToolExecutionStartEvent", events[0])
		}
		if start.Intent != "Read file" || string(start.Args) != `{"z":1,"a":2}` {
			t.Fatalf("start = %+v, args=%s", start, start.Args)
		}
	})
}
