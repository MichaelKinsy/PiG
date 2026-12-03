package codingagent

// Ports packages/coding-agent/src/core/session-manager.ts

// The host side of an extension's ctx.sessionManager reads. Upstream hands
// extensions its SessionManager (packages/coding-agent/src/core/
// session-manager.ts), typed as ReadonlySessionManager. The Node runtime
// answers the reads from its replicated session log with Pi's own projection
// code; the Go, Rust and Python SDKs ask the host, which answers here with the
// same algorithms over the same raw entries.

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/subprocess"
	"github.com/MichaelKinsy/PiG/extensions/sdk/json"
	"github.com/MichaelKinsy/PiG/internal/jsnumber"
	"github.com/MichaelKinsy/PiG/internal/jsonstringify"
	"github.com/MichaelKinsy/PiG/internal/orderedjson"
	"github.com/MichaelKinsy/PiG/internal/resolvepath"
	"github.com/MichaelKinsy/PiG/internal/sessionentry"
)

// ExtensionSessionView names the session an extension reads and the facts
// the session file does not hold: the session manager's cwd, its session
// directory, and whether it persists (upstream SessionManager cwd,
// sessionDir and persist).
type ExtensionSessionView struct {
	Session    *Session
	CWD        string
	SessionDir string
}

// persisted mirrors upstream SessionManager.isPersisted: a --no-session
// session has no file.
func (v ExtensionSessionView) persisted() bool {
	return v.Session != nil && v.Session.Path() != ""
}

// customSessionDir mirrors upstream SessionManager.getCustomSessionDir.
func (v ExtensionSessionView) customSessionDir() string {
	if v.Session != nil && v.Session.GetCustomSessionDir() != "" {
		return v.Session.GetCustomSessionDir()
	}
	if v.Session != nil && v.SessionDir == "" {
		return v.Session.GetCustomSessionDir()
	}
	if v.SessionDir != "" {
		return resolveCustomSessionDir(v.SessionDir, defaultSessionDir(v.CWD))
	}
	return ""
}

// usesDefaultSessionDir mirrors upstream SessionManager.usesDefaultSessionDir (Pi 9063e9d1f0, #12702).
func (v ExtensionSessionView) usesDefaultSessionDir() bool {
	return v.customSessionDir() == ""
}

// sessionDir mirrors upstream SessionManager.getSessionDir: the configured or
// default directory of a persisted session, empty for an in-memory one.
func (v ExtensionSessionView) sessionDir() string {
	if !v.persisted() {
		return ""
	}
	if v.SessionDir != "" {
		return v.SessionDir
	}
	return defaultSessionDir(v.CWD)
}

// ExtensionSessionInfo is the header part of ReadonlySessionManager the
// Node runtime replicates with each state push.
func ExtensionSessionInfo(view ExtensionSessionView) map[string]any {
	info := map[string]any{
		"cwd":                   view.CWD,
		"sessionDir":            view.sessionDir(),
		"persisted":             view.persisted(),
		"usesDefaultSessionDir": view.usesDefaultSessionDir(),
		"header":                nil,
	}
	if view.Session != nil {
		info["header"] = view.Session.GetHeader()
	}
	return info
}

// ExtensionSessionInfoMemo keeps the encoding of ExtensionSessionInfo between state pushes. The info is a pure function of the values read live on each call (cwd, session directory, whether the session persists, the header), so the memo is keyed by all of them and a change to any one rebuilds it.
type ExtensionSessionInfoMemo struct {
	mu         sync.Mutex
	valid      bool
	cwd        string
	dir        string
	persisted  bool
	hasSession bool
	header     SessionHeader
	encoded    json.RawMessage
}

// Encoded returns the encoding of ExtensionSessionInfo(view).
func (m *ExtensionSessionInfoMemo) Encoded(view ExtensionSessionView) (json.RawMessage, error) {
	dir, persisted := view.sessionDir(), view.persisted()
	var header SessionHeader
	if view.Session != nil {
		header = view.Session.GetHeader()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.valid && m.cwd == view.CWD && m.dir == dir && m.persisted == persisted && m.hasSession == (view.Session != nil) && m.header.SameRecord(header) {
		return m.encoded, nil
	}
	//portlint:allow mapkeyorder PiG-only wire snapshot of SessionManager getters (session-manager.ts:1148 usesDefaultSessionDir and siblings); every SDK reads it member by member (runtime.mjs:319-332, extensions/sdk/session_manager.go)
	encoded, err := json.Marshal(ExtensionSessionInfo(view))
	if err != nil {
		return nil, err
	}
	m.valid, m.cwd, m.dir, m.persisted, m.hasSession, m.header, m.encoded = true, view.CWD, dir, persisted, view.Session != nil, header, encoded
	return encoded, nil
}

// sessionReadEntry is the part of a raw session entry the reads inspect.
type sessionReadEntry struct {
	raw       json.RawMessage
	parsed    *orderedjson.Object
	Type      string  `json:"type"`
	ID        string  `json:"id"`
	ParentID  *string `json:"parentId"`
	Timestamp string  `json:"timestamp"`
	TargetID  string  `json:"targetId"`
	Label     *string `json:"label"`
}

type sessionReadLog struct {
	entries []*sessionReadEntry
	byID    map[string]*sessionReadEntry
	leafID  *string
	// path, when set, is the current branch as GetContextBranch returns it: the projection reads take it instead of walking parent links.
	path []*sessionReadEntry
}

func newSessionReadLog(sess *Session) (sessionReadLog, error) {
	if sess == nil {
		return sessionReadLog{byID: map[string]*sessionReadEntry{}}, nil
	}
	return newSessionReadLogOf(sess, sess.entryHandles())
}

// newSessionReadLogOf is the log of the given entries of sess, which must hold every entry the read inspects.
func newSessionReadLogOf(sess *Session, entries []SessionEntry) (sessionReadLog, error) {
	log := sessionReadLog{byID: map[string]*sessionReadEntry{}}
	raws, err := sessionentry.ReadRaws(entries)
	if err != nil {
		return log, err
	}
	for i, raw := range raws {
		parsed := &sessionReadEntry{}
		// A lazy entry is a message whose record the load validated and the read verified; the members the reads take from other types are
		// not read from a message. A record Pi keeps whatever JSON.parse made of it (an array, or an object whose id is a number) has no other
		// member the reads take as a string.
		if !sessionentry.IsLazy(entries[i]) && json.Unmarshal(raw, parsed) != nil {
			*parsed = sessionReadEntry{}
		}
		// The session's decode keeps the JavaScript values of id and parentId that are no strings, so the reads key and walk entries as Pi does.
		base := entries[i].Base()
		parsed.Type, parsed.ID, parsed.ParentID, parsed.Timestamp = base.Type, base.ID, base.ParentID, base.Timestamp
		// Upstream's SessionManager holds JSON.parse of each line, so a consumer sees the entry as JSON.stringify writes it: members in insertion order with integer-like keys first, numbers and strings in their JavaScript form.
		// A record JSON.stringify writes unchanged is the read's own copy (a lazy entry's read buffer or the session's immutable record), so it is
		// not copied again.
		if trimmed := bytes.TrimSpace(raw); jsonstringify.IsCanonical(trimmed) {
			parsed.raw = trimmed
		} else {
			canonical, err := jsonstringify.Canonicalize(raw)
			if err != nil {
				return log, fmt.Errorf("decode retained session entry: %w", err)
			}
			parsed.raw = json.RawMessage(canonical)
		}
		log.entries = append(log.entries, parsed)
		log.byID[parsed.ID] = parsed
	}
	log.leafID = sess.GetLeafID()
	return log, nil
}

// labels mirrors upstream's labelsById and labelTimestampsById: the last
// label entry for a target wins, and an empty label clears it.
func (l sessionReadLog) labels() (map[string]string, map[string]string) {
	labels, timestamps := map[string]string{}, map[string]string{}
	for _, entry := range l.entries {
		if entry.Type != "label" {
			continue
		}
		if entry.Label != nil && *entry.Label != "" {
			labels[entry.TargetID] = *entry.Label
			timestamps[entry.TargetID] = entry.Timestamp
		} else {
			delete(labels, entry.TargetID)
			delete(timestamps, entry.TargetID)
		}
	}
	return labels, timestamps
}

// branch mirrors upstream SessionManager.getBranch(fromId).
func (l sessionReadLog) branch(fromID *string) []*sessionReadEntry {
	start := l.leafID
	if fromID != nil {
		start = fromID
	}
	var path []*sessionReadEntry
	if start == nil || !sessionentry.Truthy(*start) {
		return path
	}
	for current := l.byID[*start]; current != nil; {
		path = append(path, current)
		if current.ParentID == nil || !sessionentry.Truthy(*current.ParentID) {
			break
		}
		current = l.byID[*current.ParentID]
	}
	slices.Reverse(path)
	return path
}

// sessionPath mirrors upstream buildSessionPath for the current leaf: no
// leaf means an empty path.
func (l sessionReadLog) sessionPath() []*sessionReadEntry {
	if l.path != nil {
		return l.path
	}
	if l.leafID == nil {
		return nil
	}
	leaf := l.byID[*l.leafID]
	if leaf == nil && len(l.entries) > 0 {
		leaf = l.entries[len(l.entries)-1]
	}
	if leaf == nil {
		return nil
	}
	return l.branch(&leaf.ID)
}

// contextEntries mirrors upstream buildContextEntries.
func (l sessionReadLog) contextEntries() []*sessionReadEntry {
	path := l.sessionPath()
	compactionIndex := -1
	for index, entry := range path {
		if entry.Type == "compaction" {
			compactionIndex = index
		}
	}
	if compactionIndex < 0 {
		return path
	}
	compaction := path[compactionIndex]
	var fields struct {
		FirstKeptEntryID string `json:"firstKeptEntryId"`
	}
	_ = json.Unmarshal(compaction.raw, &fields)
	out := []*sessionReadEntry{compaction}
	foundFirstKept := false
	for _, entry := range path[:compactionIndex] {
		if entry.ID == fields.FirstKeptEntryID {
			foundFirstKept = true
		}
		if foundFirstKept && !isRawSystemMessageEntry(entry) {
			out = append(out, entry)
		}
	}
	return append(out, path[compactionIndex+1:]...)
}

func isRawSystemMessageEntry(entry *sessionReadEntry) bool {
	if entry.Type != "message" {
		return false
	}
	var fields struct {
		Message struct {
			Role string `json:"role"`
		} `json:"message"`
	}
	_ = json.Unmarshal(entry.raw, &fields)
	return fields.Message.Role == "system"
}

// jsTimestamp is upstream's new Date(timestamp).getTime(): milliseconds, or
// NaN (JSON null) for a timestamp Date cannot parse.
func jsTimestamp(timestamp string) any {
	ms := ai.DateParse(timestamp)
	if math.IsNaN(ms) {
		return nil
	}
	return ms
}

// object is the entry's JSON as an insertion-ordered object, parsed once per read; callers do not modify it.
func (e *sessionReadEntry) object() *orderedjson.Object {
	if e.parsed == nil {
		object, err := orderedjson.Parse(e.raw)
		if err != nil {
			object = orderedjson.New()
		}
		e.parsed = object
	}
	return e.parsed
}

// entryObject is raw JSON as an insertion-ordered object.
func entryObject(raw json.RawMessage) *orderedjson.Object {
	object, err := orderedjson.Parse(raw)
	if err != nil {
		return orderedjson.New()
	}
	return object
}

// member is one member's raw JSON; absent (undefined) is nil.
func member(object *orderedjson.Object, key string) json.RawMessage {
	raw, _ := object.Get(key)
	return raw
}

// isNullish is JavaScript's `== null` for a member: absent or JSON null.
func isNullish(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

// jsTruthy is JavaScript truthiness of a parsed JSON value.
func jsTruthy(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case 'n', 'f':
		return false
	case '"':
		return string(raw) != `""`
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return jsnumber.FromJSON(raw) != 0
	}
	return true
}

func memberString(object *orderedjson.Object, key string) string {
	var value string
	_ = json.Unmarshal(member(object, key), &value)
	return value
}

// setIfDefined sets key to the raw value of source's member when source has it, as an object literal member whose value is not undefined.
func setIfDefined(target *orderedjson.Object, key string, raw json.RawMessage) {
	if len(raw) > 0 {
		target.Set(key, raw)
	}
}

func marshalObject(object *orderedjson.Object) json.RawMessage {
	encoded, _ := object.MarshalJSON()
	return encoded
}

func jsTimestampRaw(timestamp string) json.RawMessage {
	encoded, _ := json.Marshal(jsTimestamp(timestamp))
	return encoded
}

// contextMessages mirrors upstream sessionEntryToContextMessages. Each message is raw JSON written in the member order upstream's object literals and spreads give it (core/messages.ts:100-137).
func contextMessages(entry *sessionReadEntry) []json.RawMessage {
	object := entry.object()
	switch entry.Type {
	case "message":
		raw := member(object, "message")
		message, err := orderedjson.Parse(raw)
		if err != nil {
			// `entry.message` is not an object: upstream's message.role is not a role, so the value is the message.
			if len(raw) == 0 {
				raw = json.RawMessage("null")
			}
			return []json.RawMessage{raw}
		}
		if isNullish(member(message, "content")) {
			switch memberString(message, "role") {
			case "system":
				message.Set("content", json.RawMessage(`""`))
				return []json.RawMessage{marshalObject(message)}
			case "user", "assistant", "toolResult":
				message.Set("content", json.RawMessage(`[]`))
				return []json.RawMessage{marshalObject(message)}
			}
		}
		return []json.RawMessage{raw}
	case "custom_message":
		message := orderedjson.New()
		message.Set("role", json.RawMessage(`"custom"`))
		setIfDefined(message, "customType", member(object, "customType"))
		if content := member(object, "content"); !isNullish(content) {
			message.Set("content", content)
		} else {
			message.Set("content", json.RawMessage(`[]`))
		}
		setIfDefined(message, "display", member(object, "display"))
		setIfDefined(message, "details", member(object, "details"))
		message.Set("timestamp", jsTimestampRaw(entry.Timestamp))
		return []json.RawMessage{marshalObject(message)}
	case "branch_summary":
		// upstream tests `entry.summary` for truthiness (session-manager.ts:458), so a summary that is not a string still contributes.
		if summary := member(object, "summary"); jsTruthy(summary) {
			message := orderedjson.New()
			message.Set("role", json.RawMessage(`"branchSummary"`))
			message.Set("summary", summary)
			setIfDefined(message, "fromId", member(object, "fromId"))
			message.Set("timestamp", jsTimestampRaw(entry.Timestamp))
			return []json.RawMessage{marshalObject(message)}
		}
	case "compaction":
		summary := orderedjson.New()
		summary.Set("role", json.RawMessage(`"compactionSummary"`))
		setIfDefined(summary, "summary", member(object, "summary"))
		setIfDefined(summary, "tokensBefore", member(object, "tokensBefore"))
		summary.Set("timestamp", jsTimestampRaw(entry.Timestamp))
		if system := member(object, "systemMessage"); jsTruthy(system) {
			return []json.RawMessage{system, marshalObject(summary)}
		}
		return []json.RawMessage{marshalObject(summary)}
	}
	return []json.RawMessage{}
}

// projectRawContextEntry mirrors upstream projectContextEntry: a context_edit
// replaces the content of the messages its target contributes, or omits them.
func projectRawContextEntry(entry *sessionReadEntry, edit *sessionReadEntry) []json.RawMessage {
	messages := contextMessages(entry)
	if edit == nil {
		return messages
	}
	replacement := member(edit.object(), "replacement")
	if isNullish(replacement) {
		return []json.RawMessage{}
	}
	content := member(entryObject(replacement), "content")
	out := make([]json.RawMessage, len(messages))
	for index, raw := range messages {
		message, err := orderedjson.Parse(raw)
		role := memberString(message, "role")
		if err != nil || (role != "user" && role != "assistant" && role != "toolResult" && role != "custom") {
			out[index] = raw
			continue
		}
		// `{...message, content}`: the member keeps its position, or follows the message's; an undefined content is not written.
		switch {
		case len(content) == 0:
			message.Delete("content")
		case content[0] == '"' && (role == "assistant" || role == "toolResult"):
			block := orderedjson.New()
			block.Set("type", json.RawMessage(`"text"`))
			block.Set("text", content)
			message.Set("content", json.RawMessage("["+string(marshalObject(block))+"]"))
		default:
			message.Set("content", content)
		}
		out[index] = marshalObject(message)
	}
	return out
}

// sessionModel is upstream's `{ provider, modelId }`; an undefined member is not written.
type sessionModel struct {
	Provider json.RawMessage `json:"provider,omitempty"`
	ModelID  json.RawMessage `json:"modelId,omitempty"`
}

// projectedSessionEntry is upstream's ProjectedSessionEntry.
type projectedSessionEntry struct {
	SourceEntry json.RawMessage   `json:"sourceEntry"`
	Messages    []json.RawMessage `json:"messages"`
}

// sessionContext is upstream's SessionContext, in its member order.
type sessionContext struct {
	Messages      []json.RawMessage `json:"messages"`
	ThinkingLevel json.RawMessage   `json:"thinkingLevel,omitempty"`
	Model         *sessionModel     `json:"model"`
}

// sessionProjection is upstream's SessionProjection, in its member order.
type sessionProjection struct {
	Entries       []projectedSessionEntry `json:"entries"`
	Messages      []json.RawMessage       `json:"messages"`
	ThinkingLevel json.RawMessage         `json:"thinkingLevel,omitempty"`
	Model         *sessionModel           `json:"model"`
}

// projection mirrors upstream buildSessionProjection.
func (l sessionReadLog) projection() sessionProjection {
	path := l.sessionPath()
	thinkingLevel, model := json.RawMessage(`"off"`), (*sessionModel)(nil)
	for _, entry := range path {
		switch entry.Type {
		case "thinking_level_change":
			thinkingLevel = member(entry.object(), "thinkingLevel")
		case "model_change":
			object := entry.object()
			model = &sessionModel{Provider: member(object, "provider"), ModelID: member(object, "modelId")}
		case "message":
			message, err := orderedjson.Parse(member(entry.object(), "message"))
			if err == nil && memberString(message, "role") == "assistant" {
				model = &sessionModel{Provider: member(message, "provider"), ModelID: member(message, "model")}
			}
		}
	}
	contextEntries := l.contextEntries()
	edits := map[string]*sessionReadEntry{}
	for _, entry := range contextEntries {
		if entry.Type == "context_edit" {
			edits[entry.TargetID] = entry
		}
	}
	projected := make([]projectedSessionEntry, 0, len(contextEntries))
	messages := []json.RawMessage{}
	for index, entry := range contextEntries {
		entryMessages := []json.RawMessage{}
		if entry.Type != "compaction" || index == 0 {
			entryMessages = projectRawContextEntry(entry, edits[entry.ID])
		}
		projected = append(projected, projectedSessionEntry{SourceEntry: entry.raw, Messages: entryMessages})
		messages = append(messages, entryMessages...)
	}
	return sessionProjection{Entries: projected, Messages: messages, ThinkingLevel: thinkingLevel, Model: model}
}

// extensionSessionTreeNode is upstream's SessionTreeNode, in its member order.
type extensionSessionTreeNode struct {
	Entry          json.RawMessage             `json:"entry"`
	Children       []*extensionSessionTreeNode `json:"children"`
	Label          *string                     `json:"label,omitempty"`
	LabelTimestamp *string                     `json:"labelTimestamp,omitempty"`
}

// tree mirrors upstream SessionManager.getTree.
func (l sessionReadLog) tree() []*extensionSessionTreeNode {
	type node struct {
		entry    *sessionReadEntry
		children []*node
	}
	labels, timestamps := l.labels()
	nodes := make(map[string]*node, len(l.entries))
	for _, entry := range l.entries {
		nodes[entry.ID] = &node{entry: entry}
	}
	var roots []*node
	for _, entry := range l.entries {
		current := nodes[entry.ID]
		if entry.ParentID == nil || *entry.ParentID == entry.ID {
			roots = append(roots, current)
			continue
		}
		if parent := nodes[*entry.ParentID]; parent != nil {
			parent.children = append(parent.children, current)
		} else {
			roots = append(roots, current)
		}
	}
	timeOf := func(n *node) float64 {
		if value, ok := jsTimestamp(n.entry.Timestamp).(float64); ok {
			return value
		}
		return math.NaN()
	}
	var encode func(n *node) *extensionSessionTreeNode
	encode = func(n *node) *extensionSessionTreeNode {
		// JavaScript's sort compares with NaN as equal, keeping order.
		slices.SortStableFunc(n.children, func(a, b *node) int {
			left, right := timeOf(a), timeOf(b)
			switch {
			case left < right:
				return -1
			case left > right:
				return 1
			default:
				return 0
			}
		})
		out := &extensionSessionTreeNode{Entry: n.entry.raw, Children: make([]*extensionSessionTreeNode, 0, len(n.children))}
		for _, child := range n.children {
			out.Children = append(out.Children, encode(child))
		}
		if label, ok := labels[n.entry.ID]; ok {
			timestamp := timestamps[n.entry.ID]
			out.Label, out.LabelTimestamp = &label, &timestamp
		}
		return out
	}
	out := make([]*extensionSessionTreeNode, 0, len(roots))
	for _, root := range roots {
		out = append(out, encode(root))
	}
	return out
}

func rawEntries(entries []*sessionReadEntry) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.raw)
	}
	return out
}

// ExtensionSessionRead answers one ReadonlySessionManager read by its
// upstream method name. A result of nil is upstream's undefined or null.
func ExtensionSessionRead(view ExtensionSessionView, method string, args json.RawMessage) (any, error) {
	var params struct {
		ID       *string `json:"id"`
		FromID   *string `json:"fromId"`
		ParentID *string `json:"parentId"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &params); err != nil {
			return nil, fmt.Errorf("sessionRead %s: %w", method, err)
		}
	}
	switch method {
	case "info":
		return ExtensionSessionInfo(view), nil
	case "getCwd":
		return view.CWD, nil
	case "getSessionDir":
		return view.sessionDir(), nil
	case "getCustomSessionDir":
		if dir := view.customSessionDir(); dir != "" {
			return dir, nil
		}
		return nil, nil
	case "isPersisted":
		return view.persisted(), nil
	case "usesDefaultSessionDir":
		return view.usesDefaultSessionDir(), nil
	case "getSessionId":
		if view.Session == nil {
			return "", nil
		}
		return view.Session.ID(), nil
	case "getSessionFile":
		if !view.persisted() {
			return nil, nil
		}
		return view.Session.Path(), nil
	case "getSessionName":
		if view.Session != nil {
			if name := view.Session.GetSessionName(); name != "" {
				return name, nil
			}
		}
		return nil, nil
	case "getLeafId":
		if view.Session == nil {
			return nil, nil
		}
		if leaf := view.Session.GetLeafID(); leaf != nil && sessionentry.IsJSValue(*leaf) {
			if value, ok := sessionentry.ValueJSON(*leaf); ok {
				return value, nil
			}
			return nil, nil
		}
		return view.Session.GetLeafID(), nil
	case "getHeader":
		if view.Session == nil {
			return nil, nil
		}
		return view.Session.GetHeader(), nil
	}
	log, err := sessionReadLogFor(view.Session, method, params.ID, params.FromID, params.ParentID)
	if err != nil {
		return nil, err
	}
	return answerSessionRead(log, method, params.ID, params.FromID, params.ParentID)
}

// answerSessionRead answers a read that inspects entries from log.
func answerSessionRead(log sessionReadLog, method string, id, fromID, parentID *string) (any, error) {
	params := struct{ ID, FromID, ParentID *string }{id, fromID, parentID}
	switch method {
	case "getEntries":
		return rawEntries(log.entries), nil
	case "getLeafEntry":
		if log.leafID != nil {
			if entry := log.byID[*log.leafID]; entry != nil {
				return entry.raw, nil
			}
		}
		return nil, nil
	case "getEntry":
		if params.ID != nil {
			if entry := log.byID[*params.ID]; entry != nil {
				return entry.raw, nil
			}
		}
		return nil, nil
	case "getLabel":
		if params.ID == nil {
			return nil, nil
		}
		labels, _ := log.labels()
		if label, ok := labels[*params.ID]; ok {
			return label, nil
		}
		return nil, nil
	case "getChildren":
		children := []json.RawMessage{}
		for _, entry := range log.entries {
			if (entry.ParentID == nil && params.ParentID == nil) || (entry.ParentID != nil && params.ParentID != nil && *entry.ParentID == *params.ParentID) {
				children = append(children, entry.raw)
			}
		}
		return children, nil
	case "getBranch":
		return rawEntries(log.branch(params.FromID)), nil
	case "getTree":
		return log.tree(), nil
	case "buildContextEntries":
		return rawEntries(log.contextEntries()), nil
	case "buildSessionProjection":
		return log.projection(), nil
	case "buildSessionContext":
		projection := log.projection()
		return sessionContext{Messages: projection.Messages, ThinkingLevel: projection.ThinkingLevel, Model: projection.Model}, nil
	}
	return nil, fmt.Errorf("sessionRead: unknown method %q", method)
}

// ExtensionSessionDir is the session directory a mode passes for its
// sessions: the --session-dir or configured directory as upstream
// SessionManager keeps it (utils/paths.ts normalizePath: a leading ~ and a
// file:// URL expand, any other path stays as given), or empty for the
// default.
func ExtensionSessionDir(override string) string {
	if normalized, err := resolvepath.Normalize(override); err == nil {
		return normalized
	}
	return ExpandTildePath(override)
}

// HostActionBinder is what a mode's extension bridge offers the host actions bound on it (subprocess.UIBridge.SetHostAction).
type HostActionBinder interface {
	SetHostAction(key string, fn any)
}

// BindAppendEntryAction binds the host's appendEntry action, which every mode serves: upstream's pi.appendEntry and ctx.sessionManager.appendCustomEntry both
// write the session's log (agent-session.ts _bindExtensionCore). current names the Session to append to, or the error that rejects the action before one
// exists. appended, when set, runs after a successful append for the mode's own effect (RPC's entry_appended event, the interactive transcript) and gets the
// direct append request, which only ctx.sessionManager.appendCustomEntry carries.
func BindAppendEntryAction(bridge HostActionBinder, current func() (*Session, error), appended func(entry CustomEntry, direct *subprocess.DirectEntryAppend) error) {
	bridge.SetHostAction("appendEntry", func(customType string, data any, direct *subprocess.DirectEntryAppend) error {
		sess, err := current()
		if err != nil {
			return err
		}
		entry, err := AppendExtensionEntry(sess, customType, data, direct)
		if err != nil {
			return err
		}
		if appended == nil {
			return nil
		}
		return appended(entry, direct)
	})
}

// BindAppendUsageAction binds the host's appendUsage action (upstream pi.appendUsage, Pi #12654).
func BindAppendUsageAction(bridge HostActionBinder, current func() (*Session, error), appended func(entry UsageEntry) error) {
	bridge.SetHostAction("appendUsage", func(record extension.UsageRecord) error {
		sess, err := current()
		if err != nil {
			return err
		}
		if sess == nil {
			return fmt.Errorf("session not available")
		}
		entry, err := sess.AppendUsage(record.Kind, record.Provider, record.Model, record.Usage, record.Note)
		if err != nil {
			return err
		}
		if appended == nil {
			return nil
		}
		return appended(entry)
	})
}

// AppendExtensionEntry validates or allocates the identity and appends under one Session mutation lock. A rejected direct identity cannot overwrite an existing entry.
func AppendExtensionEntry(sess *Session, customType string, data any, direct *subprocess.DirectEntryAppend) (CustomEntry, error) {
	if sess == nil {
		return CustomEntry{}, fmt.Errorf("session not available")
	}
	sess.leafAppendMu.Lock()
	defer sess.leafAppendMu.Unlock()
	id, timestamp, err := ExtensionEntryIdentity(sess, direct)
	if err != nil {
		return CustomEntry{}, err
	}
	entry := CustomEntry{Type: "custom", ID: id, ParentID: sess.GetLeafID(), Timestamp: timestamp, CustomType: customType, Data: data}
	if err := sess.AppendEntry(entry); err != nil {
		return CustomEntry{}, err
	}
	return entry, nil
}

// ExtensionEntryIdentity returns the id and timestamp of a custom entry an
// extension appends: those ctx.sessionManager.appendCustomEntry already
// generated in the extension process and returned, or new ones for
// pi.appendEntry. Upstream generates the id in the log's own process, checked
// against every existing id, so an id the log already holds is refused.
func ExtensionEntryIdentity(sess *Session, direct *subprocess.DirectEntryAppend) (string, string, error) {
	if direct == nil {
		if sess != nil {
			id, err := sess.generateEntryID()
			return id, RFC3339NowNano(), err
		}
		id, err := generateEntryID()
		return id, RFC3339NowNano(), err
	}
	if direct.ID == "" {
		return "", "", fmt.Errorf("entry id must not be empty")
	}
	if sess != nil {
		if _, exists := sess.GetEntry(direct.ID); exists {
			return "", "", fmt.Errorf("entry id %s already exists", direct.ID)
		}
	}
	if _, err := time.Parse(time.RFC3339Nano, direct.Timestamp); err != nil {
		return "", "", fmt.Errorf("entry timestamp %q: %w", direct.Timestamp, err)
	}
	return direct.ID, direct.Timestamp, nil
}

// sessionReadLogFor builds the log of the entries method reads: one entry, the labels, the children, a branch or the context branch, else
// every entry. A read of a long session then decodes only what it returns.
func sessionReadLogFor(sess *Session, method string, id, fromID, parentID *string) (sessionReadLog, error) {
	if sess == nil {
		return newSessionReadLog(nil)
	}
	var entries []SessionEntry
	switch method {
	case "getLeafEntry":
		if entry, ok := sess.GetLeafEntry(); ok {
			entries = []SessionEntry{entry}
		}
	case "getEntry":
		if id != nil {
			if entry, ok := sess.GetEntry(*id); ok {
				entries = []SessionEntry{entry}
			}
		}
	case "getLabel":
		entries = sess.getEntriesOfType("label")
	case "getChildren":
		entries = sess.getChildrenOf(parentID)
	case "getBranch":
		start := sess.GetLeafID()
		if fromID != nil {
			start = fromID
		}
		if start != nil {
			entries = sess.branchHandles(*start)
		}
	case "buildContextEntries", "buildSessionProjection", "buildSessionContext":
		log, err := newSessionReadLogOf(sess, sess.GetContextBranch())
		if err != nil {
			return log, err
		}
		log.path = log.entries
		if log.path == nil {
			log.path = []*sessionReadEntry{}
		}
		return log, nil
	default:
		return newSessionReadLog(sess)
	}
	return newSessionReadLogOf(sess, entries)
}
