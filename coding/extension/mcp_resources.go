package extension

import "context"

// McpResource mirrors an MCP resources/list entry, tagged with its server name.
type McpResource struct {
	Server      string `json:"server"`
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	Size        *int64 `json:"size,omitempty"`
}

// McpResourceTemplate mirrors an MCP resources/templates/list entry, tagged with its server name.
type McpResourceTemplate struct {
	Server      string `json:"server"`
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// McpResourceListError reports a server that could not be listed during an all-server listing.
type McpResourceListError struct {
	Server string `json:"server"`
	Error  string `json:"error"`
}

// McpResourcesListResult is the reply of ListMcpResources.
type McpResourcesListResult struct {
	Server     string                 `json:"server,omitempty"`
	Resources  []McpResource          `json:"resources"`
	NextCursor *string                `json:"nextCursor,omitempty"`
	Errors     []McpResourceListError `json:"errors,omitempty"` //portlint:allow emptydrop PiG-only MCP resource listing result omits errors when every server succeeded, matching mcp/resources.ts listing output
}

// McpResourceTemplatesListResult is the reply of ListMcpResourceTemplates.
type McpResourceTemplatesListResult struct {
	Server            string                 `json:"server,omitempty"`
	ResourceTemplates []McpResourceTemplate  `json:"resourceTemplates"`
	NextCursor        *string                `json:"nextCursor,omitempty"`
	Errors            []McpResourceListError `json:"errors,omitempty"` //portlint:allow emptydrop PiG-only MCP resource template listing result omits errors when every server succeeded, matching mcp/resources.ts listing output
}

// McpResourceContents is one content entry returned by MCP resources/read (with _meta omitted).
// Text and Blob use pointers so an empty text resource ({"uri":"...","text":""}) round-trips faithfully.
type McpResourceContents struct {
	URI      string  `json:"uri"`
	MimeType string  `json:"mimeType,omitempty"`
	Text     *string `json:"text,omitempty"`
	Blob     *string `json:"blob,omitempty"`
}

// McpResourceReadResult is the reply of ReadMcpResource.
type McpResourceReadResult struct {
	Server   string                `json:"server"`
	URI      string                `json:"uri"`
	Contents []McpResourceContents `json:"contents"`
}

// McpResourceClient is the host-side provider implemented by the built-in MCP extension
// and registered onto [ExtensionRuntime] so extensions can list and read MCP resources
// directly regardless of tool scope or codemode exposure.
// pig additive (D664): host-owned MCP resource client hook for extension SDK calls.
type McpResourceClient interface {
	ListMcpResources(ctx context.Context, server, cursor string) (McpResourcesListResult, error)
	ListMcpResourceTemplates(ctx context.Context, server, cursor string) (McpResourceTemplatesListResult, error)
	ReadMcpResource(ctx context.Context, server, uri string) (McpResourceReadResult, error)
}

// McpResourceClientRegistrar is implemented by the factory-loader API so the built-in MCP
// extension can register itself onto the session's [ExtensionRuntime] without expanding [API].
type McpResourceClientRegistrar interface {
	RegisterMcpResourceClient(client McpResourceClient)
}

// RegisterMcpResourceClient registers client on api when api implements [McpResourceClientRegistrar].
func RegisterMcpResourceClient(api API, client McpResourceClient) {
	if reg, ok := api.(McpResourceClientRegistrar); ok {
		reg.RegisterMcpResourceClient(client)
	}
}
