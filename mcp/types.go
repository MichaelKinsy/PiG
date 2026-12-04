package mcp

import (
	"bytes"
	"encoding/json"
)

// Ports packages/mcp/src/protocol/types.ts.

// LatestProtocolVersion is the protocol version the client requests.
const LatestProtocolVersion = "2025-11-25"

// SupportedProtocolVersions are the versions the client accepts from a server.
// Servers that do not support the requested version answer with their own
// latest one, so older versions stay accepted for servers built on older SDKs.
var SupportedProtocolVersions = []SupportedProtocolVersion{LatestProtocolVersion, "2025-06-18", "2025-03-26", "2024-11-05"}

// SupportedProtocolVersion is one of SupportedProtocolVersions (types.ts:10).
type SupportedProtocolVersion string

// StatelessProtocolVersion is the stateless protocol revision: no `initialize` handshake and no session;
// every request carries the protocol version and the client's info and capabilities in `_meta`.
const StatelessProtocolVersion = "2026-07-28"

// McpProtocolMode selects how a client picks the protocol: `"auto"` (`initialize` first, falling back to
// `server/discover` only when rejected) or `"2026-07-28"` (stateless revision only).
type McpProtocolMode string

const (
	McpProtocolModeAuto      McpProtocolMode = "auto"
	McpProtocolModeStateless McpProtocolMode = StatelessProtocolVersion
)

// LoggingLevel is an MCP logging severity level (RFC 5424).
type LoggingLevel string

// Implementation names a client or server implementation.
type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Title   string `json:"title,omitempty"`
}

// Root is a filesystem root the client offers to servers.
type Root struct {
	URI  string `json:"uri"`
	Name string `json:"name,omitempty"`
}

// ListChangedCapability is a capability with an optional listChanged flag.
type ListChangedCapability struct {
	ListChanged *bool `json:"listChanged,omitempty"`
}

// ResourcesCapability is the server's resources capability.
type ResourcesCapability struct {
	Subscribe   *bool `json:"subscribe,omitempty"`
	ListChanged *bool `json:"listChanged,omitempty"`
}

// ClientCapabilities are the capabilities the client declares in initialize.
type ClientCapabilities struct {
	Experimental map[string]any            `json:"experimental,omitempty"` //portlint:allow emptydrop MCP protocol optional capability field
	Extensions   map[string]map[string]any `json:"extensions,omitempty"`   //portlint:allow emptydrop MCP protocol optional capability field
	Roots        *ListChangedCapability    `json:"roots,omitempty"`
	Sampling     map[string]any            `json:"sampling,omitempty"`    //portlint:allow emptydrop MCP protocol optional capability field
	Elicitation  map[string]any            `json:"elicitation,omitempty"` //portlint:allow emptydrop MCP protocol optional capability field
}

// MarshalJSON emits a non-nil empty map as an empty object: `{sampling: {}}` declares the capability, and encoding/json's
// omitempty would drop it.
func (c ClientCapabilities) MarshalJSON() ([]byte, error) {
	wire := struct {
		Experimental any                    `json:"experimental,omitempty"`
		Extensions   any                    `json:"extensions,omitempty"`
		Roots        *ListChangedCapability `json:"roots,omitempty"`
		Sampling     any                    `json:"sampling,omitempty"`
		Elicitation  any                    `json:"elicitation,omitempty"`
	}{Roots: c.Roots}
	if c.Experimental != nil {
		wire.Experimental = c.Experimental
	}
	if c.Extensions != nil {
		wire.Extensions = c.Extensions
	}
	if c.Sampling != nil {
		wire.Sampling = c.Sampling
	}
	if c.Elicitation != nil {
		wire.Elicitation = c.Elicitation
	}
	return json.Marshal(wire)
}

// ServerCapabilities are the capabilities a server declares. A non-nil field
// means the server declared the capability, even as an empty object.
type ServerCapabilities struct {
	Experimental map[string]any            `json:"experimental,omitempty"` //portlint:allow emptydrop MCP protocol optional capability field
	Extensions   map[string]map[string]any `json:"extensions,omitempty"`   //portlint:allow emptydrop MCP protocol optional capability field
	Logging      map[string]any            `json:"logging,omitempty"`      //portlint:allow emptydrop MCP protocol optional capability field
	Prompts      *ListChangedCapability    `json:"prompts,omitempty"`
	Resources    *ResourcesCapability      `json:"resources,omitempty"`
	Tools        *ListChangedCapability    `json:"tools,omitempty"`
	Completions  map[string]any            `json:"completions,omitempty"` //portlint:allow emptydrop MCP protocol optional capability field
}

// InitializeParams are the params of the initialize request.
type InitializeParams struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ClientCapabilities `json:"capabilities"`
	ClientInfo      Implementation     `json:"clientInfo"`
}

// InitializeResult is the result of the initialize request.
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      Implementation     `json:"serverInfo"`
	Instructions    *string            `json:"instructions,omitempty"`
}

// DiscoverResult is the answer to `server/discover` (MCP 2026-07-28).
type DiscoverResult struct {
	SupportedVersions []string           `json:"supportedVersions"`
	Capabilities      ServerCapabilities `json:"capabilities"`
	Instructions      *string            `json:"instructions,omitempty"`
	Meta              map[string]any     `json:"_meta,omitempty"` //portlint:allow emptydrop MCP protocol optional _meta field
}

// SubscriptionFilter selects notification types a `subscriptions/listen` stream delivers (MCP 2026-07-28).
type SubscriptionFilter struct {
	ToolsListChanged      *bool    `json:"toolsListChanged,omitempty"`
	PromptsListChanged    *bool    `json:"promptsListChanged,omitempty"`
	ResourcesListChanged  *bool    `json:"resourcesListChanged,omitempty"`
	ResourceSubscriptions []string `json:"resourceSubscriptions,omitempty"` //portlint:allow emptydrop MCP protocol optional resourceSubscriptions field
}

// InputRequest is a request the server needs answered before it can complete a stateless request (MCP 2026-07-28).
type InputRequest struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// ProgressNotification is the params of notifications/progress.
type ProgressNotification struct {
	ProgressToken JSONRPCID `json:"progressToken"`
	Progress      float64   `json:"progress"`
	Total         *float64  `json:"total,omitempty"`
	Message       string    `json:"message,omitempty"`
}

// CancelledNotification is the params of notifications/cancelled.
type CancelledNotification struct {
	RequestID JSONRPCID `json:"requestId"`
	Reason    string    `json:"reason,omitempty"`
}

// ToolAnnotations are a tool's hints. A hint that the server sent with a
// non-boolean value is left nil.
type ToolAnnotations struct {
	Title           string
	ReadOnlyHint    *bool
	DestructiveHint *bool
	IdempotentHint  *bool
	OpenWorldHint   *bool
}

// UnmarshalJSON reads the annotations and drops hints that are not booleans.
func (a *ToolAnnotations) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := deepFallback(json.Unmarshal(data, &fields), data, &fields, func(shallow []byte) error { return json.Unmarshal(shallow, &fields) }); err != nil {
		return err
	}
	*a = ToolAnnotations{}
	var title string
	if json.Unmarshal(fields["title"], &title) == nil {
		a.Title = title
	}
	hint := func(name string) *bool {
		var v bool
		switch string(bytes.TrimSpace(fields[name])) {
		case "true":
			v = true
		case "false":
		default:
			return nil
		}
		return &v
	}
	a.ReadOnlyHint, a.DestructiveHint = hint("readOnlyHint"), hint("destructiveHint")
	a.IdempotentHint, a.OpenWorldHint = hint("idempotentHint"), hint("openWorldHint")
	return nil
}

// MarshalJSON writes the annotations that are set.
func (a ToolAnnotations) MarshalJSON() ([]byte, error) {
	out := map[string]any{}
	if a.Title != "" {
		out["title"] = a.Title
	}
	for name, value := range map[string]*bool{
		"readOnlyHint": a.ReadOnlyHint, "destructiveHint": a.DestructiveHint,
		"idempotentHint": a.IdempotentHint, "openWorldHint": a.OpenWorldHint,
	} {
		if value != nil {
			out[name] = *value
		}
	}
	return json.Marshal(out)
}

// ToolExecution is a tool's execution metadata.
type ToolExecution struct {
	TaskSupport string `json:"taskSupport,omitempty"`
}

// Tool is a tool a server lists in tools/list. Fields the protocol does not
// define are not kept.
type Tool struct {
	Name  string `json:"name"`
	Title string `json:"title,omitempty"`
	// HasTitle is set when the server sent a non-null `title`, possibly empty. A title of a tool built in Go is present
	// when it is not empty.
	HasTitle     bool             `json:"-"`
	Description  string           `json:"description,omitempty"`
	InputSchema  json.RawMessage  `json:"inputSchema"`
	OutputSchema json.RawMessage  `json:"outputSchema,omitempty"`
	Annotations  *ToolAnnotations `json:"annotations,omitempty"`
	Execution    *ToolExecution   `json:"execution,omitempty"`
	Meta         json.RawMessage  `json:"_meta,omitempty"`
}

// UnmarshalJSON reads a tool and records whether the server sent a `title`.
func (t *Tool) UnmarshalJSON(data []byte) error {
	type plain Tool
	var wire struct {
		plain
		Title *string `json:"title"`
	}
	if err := deepFallback(json.Unmarshal(data, &wire), data, &wire, func(shallow []byte) error { return json.Unmarshal(shallow, &wire) }); err != nil {
		return err
	}
	*t = Tool(wire.plain)
	if wire.Title != nil {
		t.Title, t.HasTitle = *wire.Title, true
	}
	return nil
}

// ListToolsResult is one page of tools/list.
type ListToolsResult struct {
	Tools      []Tool          `json:"tools"`
	NextCursor string          `json:"nextCursor,omitempty"`
	Meta       json.RawMessage `json:"_meta,omitempty"`
}

// Resource is a resource a server lists in resources/list.
type Resource struct {
	URI         string              `json:"uri"`
	Name        string              `json:"name"`
	Title       string              `json:"title,omitempty"`
	Description string              `json:"description,omitempty"`
	MimeType    string              `json:"mimeType,omitempty"`
	Size        *float64            `json:"size,omitempty"`
	Annotations *ContentAnnotations `json:"annotations,omitempty"`
	Meta        json.RawMessage     `json:"_meta,omitempty"`
	// Raw is the list entry as the server sent it, with `name` defaulted to the URI; empty for a Resource built in Go.
	Raw json.RawMessage `json:"-"`
}

// ResourceTemplate is a family of resources addressed by an RFC 6570 URI
// template, from resources/templates/list.
type ResourceTemplate struct {
	URITemplate string              `json:"uriTemplate"`
	Name        string              `json:"name"`
	Title       string              `json:"title,omitempty"`
	Description string              `json:"description,omitempty"`
	MimeType    string              `json:"mimeType,omitempty"`
	Annotations *ContentAnnotations `json:"annotations,omitempty"`
	Meta        json.RawMessage     `json:"_meta,omitempty"`
	// Raw is the list entry as the server sent it, with `name` defaulted to the URI template; empty for a
	// ResourceTemplate built in Go.
	Raw json.RawMessage `json:"-"`
}

// ListResourcesResult is one page of resources/list.
type ListResourcesResult struct {
	Resources  []Resource `json:"resources"`
	NextCursor string     `json:"nextCursor,omitempty"`
	// HasNextCursor reports that the page has a cursor, which may be the empty string: Pi's resource listing shows any cursor that is not undefined.
	// The client sets it only for a non-empty cursor, as Pi's client drops a null or empty one (packages/mcp/src/client.ts:104).
	HasNextCursor bool            `json:"-"`
	Meta          json.RawMessage `json:"_meta,omitempty"`
}

// ListResourceTemplatesResult is one page of resources/templates/list.
type ListResourceTemplatesResult struct {
	ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	NextCursor        string             `json:"nextCursor,omitempty"`
	// HasNextCursor reports that the page has a cursor, which may be the empty string: Pi's resource listing shows any cursor that is not undefined.
	// The client sets it only for a non-empty cursor, as Pi's client drops a null or empty one (packages/mcp/src/client.ts:104).
	HasNextCursor bool            `json:"-"`
	Meta          json.RawMessage `json:"_meta,omitempty"`
}

// ReadResourceResult is the result of resources/read.
type ReadResourceResult struct {
	Contents []ResourceContents `json:"contents"`
	Meta     json.RawMessage    `json:"_meta,omitempty"`
}
