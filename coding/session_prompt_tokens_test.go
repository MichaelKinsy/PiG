package coding

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/extensions/sdk/frontend"
)

func TestSessionContextUsagePromptTokensOmittedFromPiJSONWire(t *testing.T) {
	tokens := 5000
	percent := 5.0
	u := &SessionContextUsage{
		Tokens:        &tokens,
		ContextWindow: 100000,
		Percent:       &percent,
	}
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatalf("marshal SessionContextUsage: %v", err)
	}
	if strings.Contains(string(raw), "promptTokens") || strings.Contains(string(raw), "PromptTokens") {
		t.Fatalf("Pi wire JSON must not include PromptTokens: %s", string(raw))
	}
	cloned := u.clone()
	if cloned.Tokens == nil || *cloned.Tokens != 5000 || cloned.Tokens == u.Tokens {
		t.Fatalf("clone did not deep-copy Tokens: got %v", cloned.Tokens)
	}
	_ = frontend.ContextUsage{PromptTokens: 4000, PromptPercent: 4.0, AutoCompactThresholdPercent: 83.616}
}
