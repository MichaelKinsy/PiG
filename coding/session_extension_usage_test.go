package coding

import (
	"math"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// TestSessionAppendUsage12654 mirrors packages/coding-agent/test/suite/agent-session-extension-usage.test.ts
// (Pi 49e0b00656, #12654): extension usage of any kind counts in session stats, per-model breakdown,
// and emits entry_appended.
func TestSessionAppendUsage12654(t *testing.T) {
	sess, _ := newWarmingSession(t, "off", SessionOptions{})

	appendedCh := make(chan struct{}, 1)
	unsub := sess.Subscribe(func(ev agent.AgentEvent) {
		if _, ok := ev.(agent.EntryAppendedEvent); ok {
			select {
			case appendedCh <- struct{}{}:
			default:
			}
		}
	})
	defer unsub()

	before := sess.GetSessionStats()
	subagentUsage := ai.Usage{
		Input:       10,
		Output:      20,
		CacheRead:   30,
		CacheWrite:  40,
		TotalTokens: 100,
		Cost:        ai.UsageCost{Input: 0.1, Output: 0.2, CacheRead: 0.3, CacheWrite: 0.4, Total: 1.0},
	}
	entry, err := sess.AppendUsage(extension.UsageRecord{
		Kind:     "subagent",
		Provider: "subagent-provider",
		Model:    "subagent-model",
		Usage:    subagentUsage,
		Note:     "worker run",
	})
	if err != nil {
		t.Fatalf("AppendUsage: %v", err)
	}
	if entry.Kind != "subagent" || entry.Provider != "subagent-provider" || entry.Model != "subagent-model" {
		t.Fatalf("entry = %+v", entry)
	}
	select {
	case <-appendedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for entry_appended event")
	}

	after := sess.GetSessionStats()
	if after.Tokens.Input != before.Tokens.Input+subagentUsage.Input {
		t.Fatalf("input tokens = %d, want %d", after.Tokens.Input, before.Tokens.Input+subagentUsage.Input)
	}
	if after.Tokens.Output != before.Tokens.Output+subagentUsage.Output {
		t.Fatalf("output tokens = %d, want %d", after.Tokens.Output, before.Tokens.Output+subagentUsage.Output)
	}
	if math.Abs(after.Cost-(before.Cost+subagentUsage.Cost.Total)) > 1e-9 {
		t.Fatalf("cost = %v, want %v", after.Cost, before.Cost+subagentUsage.Cost.Total)
	}

	acc := sess.Inner().Accounting()
	found := false
	for _, row := range acc.UsageBreakdown {
		if row.Key == "subagent-provider/subagent-model" && math.Abs(row.Cost-1.0) < 1e-9 && row.Tokens == 100 {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("breakdown missing subagent-provider/subagent-model: %+v", acc.UsageBreakdown)
	}
}
