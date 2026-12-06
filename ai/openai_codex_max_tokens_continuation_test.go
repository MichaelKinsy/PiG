package ai

import "testing"

// Pi b9aae35961 (#12444): changing max_output_tokens between turns must keep Codex WebSocket continuation.
func TestCodexWebSocketRestIgnoresMaxOutputTokens(t *testing.T) {
	first, err := readCodexRequest([]byte(`{"model":"gpt-5","instructions":"sys","input":[{"role":"user","content":"hi"}],"max_output_tokens":16000}`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := readCodexRequest([]byte(`{"model":"gpt-5","instructions":"sys","input":[{"role":"user","content":"hi"},{"role":"user","content":"next"}],"max_output_tokens":12000}`))
	if err != nil {
		t.Fatal(err)
	}
	if !sameJSONMembers(first.rest(), second.rest()) {
		t.Fatalf("rest differed when only max_output_tokens changed:\nfirst=%+v\nsecond=%+v", first.rest(), second.rest())
	}
}
