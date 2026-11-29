package codingagent

import (
	"math"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
)

func TestFooterNodePopulatesPromptTokensAndAutoCompactThreshold(t *testing.T) {
	model := &ai.Model{ID: "m", Capabilities: ai.ModelCapabilities{ContextWindow: 200_000}}
	fc := NewFooterComponent(model, "", nil)
	fc.SetAutoCompactEnabled(true)
	fc.SetCompactionReserveTokens(16_384)
	tokens := 50_000
	promptTokens := 42_000
	fc.SetContextUsageDetail(&tokens, &promptTokens, 200_000)

	node, ok := fc.frontendFooter()
	if !ok {
		t.Fatal("expected frontend footer")
	}
	if node.ContextUsage.Tokens != 50_000 || node.ContextUsage.Percent != 25 {
		t.Fatalf("total context usage = %+v, want Tokens=50000 Percent=25", node.ContextUsage)
	}
	if node.ContextUsage.PromptTokens != 42_000 || math.Abs(node.ContextUsage.PromptPercent-21.0) > 1e-9 {
		t.Fatalf("prompt context usage = %+v, want PromptTokens=42000 PromptPercent=21", node.ContextUsage)
	}
	wantThreshold := float64(200_000-16_384) / 200_000.0 * 100
	if math.Abs(node.ContextUsage.AutoCompactThresholdPercent-wantThreshold) > 1e-9 {
		t.Fatalf("AutoCompactThresholdPercent = %v, want %v", node.ContextUsage.AutoCompactThresholdPercent, wantThreshold)
	}

	// Unknown usage zeroes PromptTokens and PromptPercent while keeping threshold.
	fc.SetContextUsageDetail(nil, nil, 200_000)
	node, _ = fc.frontendFooter()
	if !node.ContextUsage.Unknown || node.ContextUsage.PromptTokens != 0 || node.ContextUsage.PromptPercent != 0 {
		t.Fatalf("unknown context usage = %+v, want Unknown=true PromptTokens=0 PromptPercent=0", node.ContextUsage)
	}

	// Disabling auto-compact zeroes AutoCompactThresholdPercent.
	fc.SetAutoCompactEnabled(false)
	node, _ = fc.frontendFooter()
	if node.ContextUsage.AutoCompactThresholdPercent != 0 {
		t.Fatalf("disabled auto-compact threshold = %v, want 0", node.ContextUsage.AutoCompactThresholdPercent)
	}
}
