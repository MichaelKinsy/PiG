package agent

import (
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
)

func TestCalculatePromptTokensExcludesOutput(t *testing.T) {
	usage := ai.Usage{Input: 1000, Output: 400, CacheRead: 2500, CacheWrite: 500, TotalTokens: 4400}
	if got := CalculateContextTokens(usage); got != 4400 {
		t.Fatalf("CalculateContextTokens = %d, want 4400 (Pi parity)", got)
	}
	if got := CalculatePromptTokens(usage); got != 4000 {
		t.Fatalf("CalculatePromptTokens = %d, want 4000", got)
	}

	messages := []AgentMessage{
		{User: &UserMessage{Role: RoleUser, Content: ai.UserText("hello")}},
		{Assistant: &AssistantMessage{
			StopReason: ai.StopReasonStop,
			Usage:      &usage,
		}},
		{User: &UserMessage{Role: RoleUser, Content: ai.UserText("12345678")}}, // 8 chars -> 2 trailing tokens
	}
	est := EstimateContextTokens(messages)
	if est.Tokens != 4402 || est.UsageTokens != 4400 || est.TrailingTokens != 2 {
		t.Fatalf("EstimateContextTokens total fields = %+v, want Tokens=4402 UsageTokens=4400 TrailingTokens=2", est)
	}
	if est.PromptTokens != 4002 || est.PromptUsageTokens != 4000 {
		t.Fatalf("EstimateContextTokens prompt fields = %+v, want PromptTokens=4002 PromptUsageTokens=4000", est)
	}

	// Without assistant usage, PromptTokens equals the heuristic Tokens estimate.
	noUsage := EstimateContextTokens([]AgentMessage{{User: &UserMessage{Role: RoleUser, Content: ai.UserText("12345678")}}})
	if noUsage.LastUsageIndex != -1 || noUsage.PromptTokens != noUsage.Tokens || noUsage.PromptUsageTokens != 0 {
		t.Fatalf("no-usage estimate = %+v, want PromptTokens == Tokens (%d) and PromptUsageTokens == 0", noUsage, noUsage.Tokens)
	}
}
