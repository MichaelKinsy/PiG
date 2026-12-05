package ai

import "testing"

// Ports packages/ai/test/openai-completions-reasoning-details.test.ts (Pi a9ee7a3580, #9534 & #12615):
// - signature-only reasoning.text deltas (text omitted or null, non-empty string signature) normalize text to ""
// - consecutive reasoning.text/reasoning.summary entries with different index values stay separate
func TestOpenAICompletionsKeepsSignatureOnlyReasoningText(t *testing.T) {
	const textChunk = `{"type":"reasoning.text","text":"I should call the read tool.","id":"reasoning-text-1","format":"anthropic-claude-v1","index":0}`
	const signatureChunk = `{"type":"reasoning.text","signature":"sha256:signed-text","id":"reasoning-text-1","format":"anthropic-claude-v1","index":0}`
	const merged = `[{"type":"reasoning.text","text":"I should call the read tool.","id":"reasoning-text-1","format":"anthropic-claude-v1","index":0,"signature":"sha256:signed-text"}]`

	m := rfRun(t, "openrouter", rfChunk(`{"reasoning_details":[`+textChunk+`]}`, ""), rfChunk(`{"reasoning_details":[`+signatureChunk+`]}`, ""), rfChunk(`{"content":"done"}`, "stop"))
	thinking := rfThinking(t, m)
	if thinking.ThinkingSignature != merged {
		t.Fatalf("thinkingSignature = %s, want %s", thinking.ThinkingSignature, merged)
	}
	rfJSONEqual(t, "replayed reasoning_details", rfReplay(t, "openrouter", *m).ReasoningDetails, merged)

	// Standalone signature-only delta normalizes text to "" (both missing text and null text).
	const normalizedAlone = `[{"type":"reasoning.text","signature":"sha256:signed-text","id":"reasoning-text-1","format":"anthropic-claude-v1","index":0,"text":""}]`
	alone := rfRun(t, "openrouter", rfChunk(`{"reasoning_details":[`+signatureChunk+`]}`, ""), rfChunk(`{"content":"done"}`, "stop"))
	if got := rfThinking(t, alone).ThinkingSignature; got != normalizedAlone {
		t.Fatalf("signature-only block = %s, want %s", got, normalizedAlone)
	}
	const nullTextSignatureChunk = `{"type":"reasoning.text","text":null,"signature":"sha256:standalone-signature","format":"anthropic-claude-v1","index":0}`
	const normalizedNullText = `[{"type":"reasoning.text","text":"","signature":"sha256:standalone-signature","format":"anthropic-claude-v1","index":0}]`
	aloneNull := rfRun(t, "openrouter", rfChunk(`{"reasoning_details":[`+nullTextSignatureChunk+`]}`, ""), rfChunk(`{"content":"done"}`, "stop"))
	if got := rfThinking(t, aloneNull).ThinkingSignature; got != normalizedNullText {
		t.Fatalf("null-text signature-only block = %s, want %s", got, normalizedNullText)
	}

	// Pi #12615: reasoning.text entries with different indexes stay separate so both signatures survive.
	const idx0 = `{"type":"reasoning.text","index":0,"text":"","signature":"S0","format":"anthropic-claude-v1"}`
	const idx1Text = `{"type":"reasoning.text","index":1,"text":"Checking the calendar.","format":"anthropic-claude-v1"}`
	const idx1Sig = `{"type":"reasoning.text","index":1,"signature":"S1","format":"anthropic-claude-v1"}`
	const wantTwo = `[{"type":"reasoning.text","index":0,"text":"","signature":"S0","format":"anthropic-claude-v1"},{"type":"reasoning.text","index":1,"text":"Checking the calendar.","format":"anthropic-claude-v1","signature":"S1"}]`
	two := rfRun(t, "openrouter",
		rfChunk(`{"reasoning_details":[`+idx0+`]}`, ""),
		rfChunk(`{"reasoning_details":[`+idx1Text+`]}`, ""),
		rfChunk(`{"reasoning_details":[`+idx1Sig+`]}`, ""),
		rfChunk(`{"content":"done"}`, "stop"),
	)
	if got := rfThinking(t, two).ThinkingSignature; got != wantTwo {
		t.Fatalf("two-index reasoning_details = %s, want %s", got, wantTwo)
	}
	rfJSONEqual(t, "replayed two-index reasoning_details", rfReplay(t, "openrouter", *two).ReasoningDetails, wantTwo)

	// A reasoning.text delta with neither text nor a non-empty string signature stays invalid.
	for _, invalid := range []string{`{"type":"reasoning.text","index":0}`, `{"type":"reasoning.text","signature":null}`, `{"type":"reasoning.text","signature":""}`, `{"type":"reasoning.text","signature":5}`} {
		none := rfRun(t, "openrouter", rfChunk(`{"reasoning_details":[`+invalid+`]}`, ""), rfChunk(`{"content":"done"}`, "stop"))
		for _, block := range none.Content {
			if _, ok := block.(ThinkingContent); ok {
				t.Fatalf("%s opened a thinking block: %#v", invalid, none.Content)
			}
		}
	}
}
