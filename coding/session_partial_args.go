package coding

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// pig additive (D19): fire-and-forget coalescing interval for opt-in subprocess partial-tool-argument notifications.
const partialArgsThrottleInterval = 50 * time.Millisecond

type partialArgsTracker struct {
	mu   sync.Mutex
	last map[string]partialArgsState
}

type partialArgsState struct {
	at   time.Time
	json []byte
}

func (s *Session) refreshPartialArgToolsLocked() {
	has := false
	for _, tool := range s.tools {
		if def, ok := s.toolDefinitionLocked(tool.Name()); ok && def.StreamsPartialArgs && def.OnPartialArgs != nil {
			has = true
			break
		}
	}
	s.hasPartialArgTools.Store(has)
}

// dispatchPartialToolArgs delivers coalesced partial JSON tool arguments to tools that opted into
// StreamsPartialArgs. Fast-path returns immediately with zero allocation when no active tool opted in.
func (s *Session) dispatchPartialToolArgs(ev agent.MessageUpdateEvent) {
	if !s.hasPartialArgTools.Load() {
		return
	}
	var (
		contentIndex int
		partial      *ai.AssistantMessage
		completeCall *ai.ToolCall
		complete     bool
	)
	switch ae := ev.AssistantMessageEvent.(type) {
	case ai.ToolCallStartEvent:
		contentIndex, partial = ae.ContentIndex, ae.Partial
	case ai.ToolCallDeltaEvent:
		contentIndex, partial = ae.ContentIndex, ae.Partial
	case ai.ToolCallEndEvent:
		contentIndex, partial, completeCall, complete = ae.ContentIndex, ae.Partial, &ae.ToolCall, true
	default:
		return
	}

	var (
		tc   ai.ToolCall
		have bool
	)
	if completeCall != nil {
		tc, have = *completeCall, true
	} else if partial != nil && contentIndex >= 0 && contentIndex < len(partial.Content) {
		if block, ok := partial.Content[contentIndex].(ai.ToolCall); ok {
			tc, have = block, true
		}
	}
	if !have || tc.Name == "" {
		return
	}
	callID, toolName := tc.ID, tc.Name

	s.toolRegistryMu.RLock()
	def, ok := s.toolDefinitionLocked(toolName)
	s.toolRegistryMu.RUnlock()
	if !ok || !def.StreamsPartialArgs || def.OnPartialArgs == nil {
		return
	}

	encoded, err := tc.ArgumentsJSON()
	if err != nil {
		return
	}
	raw := json.RawMessage(encoded)
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}

	now := time.Now() //portlint:allow clock coalescing throttle for fire-and-forget partial tool argument previews
	s.partialArgs.mu.Lock()
	if s.partialArgs.last == nil {
		s.partialArgs.last = make(map[string]partialArgsState)
	}
	key := callID
	if key == "" {
		key = toolName
	}
	if complete {
		delete(s.partialArgs.last, key)
	} else {
		prev, had := s.partialArgs.last[key]
		if had && bytes.Equal(prev.json, raw) {
			s.partialArgs.mu.Unlock()
			return
		}
		if had && now.Sub(prev.at) < partialArgsThrottleInterval {
			s.partialArgs.mu.Unlock()
			return
		}
		s.partialArgs.last[key] = partialArgsState{at: now, json: raw}
	}
	s.partialArgs.mu.Unlock()

	evt := extension.ToolPartialArgsEvent{
		ToolCallID:   callID,
		ToolName:     toolName,
		ContentIndex: contentIndex,
		PartialArgs:  raw,
		Complete:     complete,
	}
	var callCtx context.Context
	if s.agent != nil {
		callCtx = s.Signal()
	}
	if callCtx == nil {
		//portlint:allow ctxbackground fallback when dispatchPartialToolArgs is called outside an active run
		callCtx = context.Background()
	}
	// Fire-and-forget: never block provider streaming.
	def.OnPartialArgs(callCtx, evt)
}
