package coding

import (
	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/subprocess"
	icodingagent "github.com/MichaelKinsy/PiG/internal/codingagent"
)

// AppendCustomEntry records extension-owned data as a custom entry on the active branch and reports it as an
// `entry_appended` event, like the entries the core appends for its own state. It is the session behind upstream's
// `pi.appendEntry()`, for built-in extensions that reach the session through `ctx.sessionManager`.
//
// upstream: agent-session.ts (appendCustomEntry through the extension runner's appendEntry action)
func (s *Session) AppendCustomEntry(customType string, data any) (string, error) {
	return s.AppendExtensionEntry(customType, data, nil)
}

// AppendExtensionEntry records an extension host's appendEntry request on the active branch. A nil direct allocates an ID and timestamp; otherwise it preserves the supplied identity and rejects an empty or duplicate ID or an invalid RFC3339 timestamp. Identity validation, parent selection and append share the Session log's mutation lock.
// It emits entry_appended after a successful append when direct is nil or direct.Event is true. A direct append with Event false only writes the log, as ctx.sessionManager.appendCustomEntry does.
// Filesystem errors retain the native writer's semantics: the entry may already be in memory, but no entry_appended event is emitted.
// pig additive (D19): embedding hosts can persist the subprocess bridge's entry identity through the native Session writer.
func (s *Session) AppendExtensionEntry(customType string, data any, direct *subprocess.DirectEntryAppend) (string, error) {
	in := s.inner.Load()
	appended, err := icodingagent.AppendExtensionEntry(in, customType, data, direct)
	if err != nil {
		return "", err
	}
	if direct == nil || direct.Event {
		if entry, ok := in.GetEntry(appended.ID); ok {
			s.emitEvent(agent.EntryAppendedEvent{Entry: entry.Raw()})
		}
	}
	return appended.ID, nil
}

// AppendUsage records model usage that the session's own messages do not carry (such as a subagent's run) and emits
// `entry_appended`, so session totals and the footer count it without sending it to the LLM (Pi 49e0b00656, #12654).
//
// upstream: agent-session.ts appendUsage
func (s *Session) AppendUsage(record extension.UsageRecord) (icodingagent.UsageEntry, error) {
	in := s.inner.Load()
	entry, err := in.AppendUsage(record.Kind, record.Provider, record.Model, record.Usage, record.Note)
	if err != nil {
		return icodingagent.UsageEntry{}, err
	}
	if stored, ok := in.GetEntry(entry.ID); ok {
		s.emitEvent(agent.EntryAppendedEvent{Entry: stored.Raw()})
	}
	return entry, nil
}
