// SPDX-FileCopyrightText: Copyright (c) 2025 Mario Zechner
// SPDX-License-Identifier: MIT

package coding

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

// Ports packages/coding-agent/test/suite/regressions/request-size-overflow.test.ts (Pi e2e8a4fb23, #4642, #12625):
// real HTTP 413 (Copilot) and HTTP 400 "decoded body exceeds X bytes" (OpenCode Go, whose "Upstream request failed"
// prefix also matches a transient retry pattern) are classified as context overflow, so the agent compacts the
// image-heavy history and retries instead of resending or dying on the error.
func TestRequestSizeOverflowRecoveryUpstream(t *testing.T) {
	const (
		copilot413      = `github-copilot API error (413): {"message":"failed to parse request","code":""}`
		opencodeGo400   = `400: {"param":null,"type":"invalid_request_error","code":"invalid_request_error","message":"Upstream request failed: [invalid_request_error] decoded body exceeds 50331648 bytes (request_id: gw-ede9672ddf8c-33635dd)"}`
		opencodeGoLimit = 50_331_648
		recentPrompt    = "Continue the task using the recent notes."
	)
	requestBytes := func(request []ai.Message) int {
		data, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		return len(data)
	}
	// Synthetic base64 only; no image decoding or network calls are involved.
	imageData := strings.Repeat("A", 384*1024)

	for _, tc := range []struct {
		provider     string
		errorMessage string
	}{
		{provider: "github-copilot", errorMessage: copilot413},
		{provider: "opencode-go", errorMessage: opencodeGo400},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			var retried string
			h := newCompactionSuiteHarness(t, harnessOptions{contextWindow: 1_000_000},
				func(request []ai.Message) *ai.AssistantMessage {
					if got := requestBytes(request); got <= opencodeGoLimit {
						t.Errorf("first request is %d bytes, want more than %d", got, opencodeGoLimit)
					}
					// Zero usage, as in the affected session.
					return fauxError(tc.errorMessage)(request)
				},
				// The overflow recovery summarization runs on the compacted, image-free context.
				fauxReply("The old images have been reviewed. Continue with the recent task.", ai.StopReasonStop, 0),
				func(request []ai.Message) *ai.AssistantMessage {
					data, _ := json.Marshal(request)
					if strings.Contains(string(data), `"type":"image"`) {
						t.Error("the retried request still carries the images")
					}
					retried = "seen"
					return fauxReply("Continued after compaction", ai.StopReasonStop, 0)(request)
				},
			)
			s := h.session
			timestamp := time.Now().UnixMilli() - 10_000
			assistant := func(text string, blocks ...ai.AssistantContentBlock) agent.AgentMessage {
				message := queueAssistant(s, text, 0, 0, ai.StopReasonStop, timestamp)
				if len(blocks) > 0 {
					message.Content, message.StopReason = blocks, ai.StopReasonToolUse
				}
				return agent.AgentMessage{Assistant: message}
			}
			images := make([]ai.ToolResultMessageContent, 0, 140)
			for range 140 {
				images = append(images, ai.ImageContent{MimeType: "image/png", Data: imageData})
			}
			persistQueueMessage(t, s, queueUser("Review the old images", timestamp))
			persistQueueMessage(t, s, assistant("", ai.ToolCall{ID: "read-images", Name: "read", Arguments: map[string]any{"path": "old-images"}}))
			persistQueueMessage(t, s, agent.AgentMessage{ToolResult: &agent.ToolResultMessage{Role: "toolResult", ToolCallID: "read-images", ToolName: "read", Content: images, Timestamp: timestamp}})
			persistQueueMessage(t, s, assistant("Finished reviewing the old images"))
			// Keep a completed recent turn so recovery does not summarize the entire current request when it omits the failed attempt.
			// The old images are outside the default 20k-token retained tail.
			persistQueueMessage(t, s, queueUser("Recent task notes: "+strings.Repeat("x", 80_000), timestamp))
			persistQueueMessage(t, s, assistant("Ready to continue"))
			s.RefreshContext()

			var starts, ends []agent.AgentEvent
			unsubscribe := s.Subscribe(func(event agent.AgentEvent) {
				switch event.(type) {
				case agent.CompactionStartEvent:
					starts = append(starts, event)
				case agent.CompactionEndEvent:
					ends = append(ends, event)
				}
			})
			defer unsubscribe()

			if _, err := s.Send(t.Context(), recentPrompt); err != nil {
				t.Fatal(err)
			}

			if h.provider.callCount() != 3 || retried == "" {
				t.Fatalf("model calls = %d, retried request seen = %q, want 3 and a retry", h.provider.callCount(), retried)
			}
			if len(starts) != 1 || starts[0].(agent.CompactionStartEvent).Reason != "overflow" {
				t.Fatalf("compaction_start events = %+v", starts)
			}
			if end := ends[len(ends)-1].(agent.CompactionEndEvent); end.Reason != "overflow" || end.Aborted || !end.WillRetry {
				t.Fatalf("compaction_end = %+v", end)
			}
			// The session continued to a final answer instead of resending the oversized request.
			if got := suiteLastText(s); got != "Continued after compaction" {
				t.Fatalf("last assistant text = %q", got)
			}
		})
	}
}
