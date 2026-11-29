package sdk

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

// McpResourcesListResult is returned by [Context.ListMcpResources].
type McpResourcesListResult struct {
	Server     string                 `json:"server,omitempty"`
	Resources  []McpResource          `json:"resources"`
	NextCursor *string                `json:"nextCursor,omitempty"`
	Errors     []McpResourceListError `json:"errors,omitempty"`
}

// McpResourceTemplatesListResult is returned by [Context.ListMcpResourceTemplates].
type McpResourceTemplatesListResult struct {
	Server            string                 `json:"server,omitempty"`
	ResourceTemplates []McpResourceTemplate  `json:"resourceTemplates"`
	NextCursor        *string                `json:"nextCursor,omitempty"`
	Errors            []McpResourceListError `json:"errors,omitempty"`
}

// McpResourceContents is one content entry returned by [Context.ReadMcpResource].
type McpResourceContents struct {
	URI      string  `json:"uri"`
	MimeType string  `json:"mimeType,omitempty"`
	Text     *string `json:"text,omitempty"`
	Blob     *string `json:"blob,omitempty"`
}

// McpResourceReadResult is returned by [Context.ReadMcpResource].
type McpResourceReadResult struct {
	Server   string                `json:"server"`
	URI      string                `json:"uri"`
	Contents []McpResourceContents `json:"contents"`
}

type listMcpResourcesArgs struct {
	Server string `json:"server,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

type readMcpResourceArgs struct {
	Server string `json:"server"`
	URI    string `json:"uri"`
}

// ListMcpResources lists resources from one connected MCP server (paginated when cursor is non-empty)
// or across all connected resource-capable MCP servers when server is empty.
func (c Context) ListMcpResources(server, cursor string) (McpResourcesListResult, error) {
	result, err := hostDecoded[McpResourcesListResult](c, "mcp.listResources", listMcpResourcesArgs{Server: server, Cursor: cursor})
	if err != nil {
		return McpResourcesListResult{}, err
	}
	if result.Resources == nil {
		result.Resources = []McpResource{}
	}
	return result, nil
}

// ListMcpResourceTemplates lists resource templates from one connected MCP server (paginated when
// cursor is non-empty) or across all connected resource-capable MCP servers when server is empty.
func (c Context) ListMcpResourceTemplates(server, cursor string) (McpResourceTemplatesListResult, error) {
	result, err := hostDecoded[McpResourceTemplatesListResult](c, "mcp.listResourceTemplates", listMcpResourcesArgs{Server: server, Cursor: cursor})
	if err != nil {
		return McpResourceTemplatesListResult{}, err
	}
	if result.ResourceTemplates == nil {
		result.ResourceTemplates = []McpResourceTemplate{}
	}
	return result, nil
}

// ReadMcpResource reads a resource URI from the named MCP server.
func (c Context) ReadMcpResource(server, uri string) (McpResourceReadResult, error) {
	result, err := hostDecoded[McpResourceReadResult](c, "mcp.readResource", readMcpResourceArgs{Server: server, URI: uri})
	if err != nil {
		return McpResourceReadResult{}, err
	}
	if result.Contents == nil {
		result.Contents = []McpResourceContents{}
	}
	return result, nil
}
