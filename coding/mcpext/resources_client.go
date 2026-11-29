package mcpext

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/jsstring/localecompare"
	"github.com/MichaelKinsy/PiG/internal/sortx"
	"github.com/MichaelKinsy/PiG/mcp"
)

var _ extension.McpResourceClient = (*Extension)(nil)

func (e *Extension) waitForPendingResourceServers(ctx context.Context, serverName string) {
	e.mu.Lock()
	var waiting []*server
	for _, s := range e.servers {
		if serverName != "" && s.entry.Name != serverName {
			continue
		}
		if s.enabled() && exposureOf(s.entry) != extension.McpExposureHidden && s.ready != nil {
			waiting = append(waiting, s)
		}
	}
	e.mu.Unlock()
	if len(waiting) > 0 {
		e.waitForServers(ctx, waiting)
	}
}

func (e *Extension) findResourceServer(name string) (McpResourceServer, error) {
	servers := e.resourceServers()
	for _, s := range servers {
		if s.Name() == name {
			return s, nil
		}
	}
	names := make([]string, len(servers))
	for i, s := range servers {
		names[i] = s.Name()
	}
	available := strings.Join(names, ", ")
	if available != "" {
		available = ". Servers with resources: " + available
	}
	return nil, fmt.Errorf(`MCP server "%s" has no resources%s`, name, available)
}

func resourceRequestOptions(server McpResourceServer) mcp.RequestOptions {
	return mcp.RequestOptions{TimeoutMs: int(server.Timeout().Milliseconds())}
}

func convertMcpResource(serverName string, r mcp.Resource) extension.McpResource {
	var size *int64
	if r.Size != nil && !math.IsNaN(*r.Size) && !math.IsInf(*r.Size, 0) {
		v := int64(*r.Size)
		size = &v
	}
	return extension.McpResource{
		Server:      serverName,
		URI:         r.URI,
		Name:        r.Name,
		Title:       r.Title,
		Description: r.Description,
		MimeType:    r.MimeType,
		Size:        size,
	}
}

func convertMcpResourceTemplate(serverName string, r mcp.ResourceTemplate) extension.McpResourceTemplate {
	return extension.McpResourceTemplate{
		Server:      serverName,
		URITemplate: r.URITemplate,
		Name:        r.Name,
		Title:       r.Title,
		Description: r.Description,
		MimeType:    r.MimeType,
	}
}

// ListMcpResources lists resources across one server (paginated when cursor is given) or all connected
// resource-capable servers, omitting MCP App UI resources (ui:// and profile=mcp-app).
func (e *Extension) ListMcpResources(ctx context.Context, serverName, cursor string) (extension.McpResourcesListResult, error) {
	e.waitForPendingResourceServers(ctx, serverName)
	if serverName != "" {
		server, err := e.findResourceServer(serverName)
		if err != nil {
			return extension.McpResourcesListResult{}, err
		}
		var cursorPtr *string
		if cursor != "" {
			cursorPtr = &cursor
		}
		page, err := server.ResourcesPage(ctx, cursorPtr, resourceRequestOptions(server))
		if err != nil {
			return extension.McpResourcesListResult{}, err
		}
		out := make([]extension.McpResource, 0, len(page.Resources))
		for _, r := range page.Resources {
			if !IsMcpAppResource(r.URI, r.MimeType) {
				out = append(out, convertMcpResource(server.Name(), r))
			}
		}
		return extension.McpResourcesListResult{
			Server:     server.Name(),
			Resources:  out,
			NextCursor: nextCursor(page.NextCursor, page.HasNextCursor),
		}, nil
	}
	if cursor != "" {
		return extension.McpResourcesListResult{}, errors.New("cursor can only be used when a server is specified")
	}
	servers := slices.Clone(e.resourceServers())
	sortx.Func(servers, func(a, b McpResourceServer) int { return localecompare.Compare(a.Name(), b.Name()) })
	type outcome struct {
		items []mcp.Resource
		err   error
	}
	outcomes := make([]outcome, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		wg.Go(func() {
			items, err := srv.AllResources(ctx, resourceRequestOptions(srv))
			outcomes[i] = outcome{items: items, err: err}
		})
	}
	wg.Wait()
	items := []extension.McpResource{}
	var errs []extension.McpResourceListError
	for i, o := range outcomes {
		name := servers[i].Name()
		if o.err != nil {
			errs = append(errs, extension.McpResourceListError{Server: name, Error: o.err.Error()})
			continue
		}
		for _, r := range o.items {
			if !IsMcpAppResource(r.URI, r.MimeType) {
				items = append(items, convertMcpResource(name, r))
			}
		}
	}
	return extension.McpResourcesListResult{Resources: items, Errors: errs}, nil
}

// ListMcpResourceTemplates lists resource templates across one server (paginated) or all connected
// resource-capable servers, omitting MCP App UI templates.
func (e *Extension) ListMcpResourceTemplates(ctx context.Context, serverName, cursor string) (extension.McpResourceTemplatesListResult, error) {
	e.waitForPendingResourceServers(ctx, serverName)
	if serverName != "" {
		server, err := e.findResourceServer(serverName)
		if err != nil {
			return extension.McpResourceTemplatesListResult{}, err
		}
		var cursorPtr *string
		if cursor != "" {
			cursorPtr = &cursor
		}
		page, err := server.ResourceTemplatesPage(ctx, cursorPtr, resourceRequestOptions(server))
		if err != nil {
			return extension.McpResourceTemplatesListResult{}, err
		}
		out := make([]extension.McpResourceTemplate, 0, len(page.ResourceTemplates))
		for _, r := range page.ResourceTemplates {
			if !IsMcpAppResource(r.URITemplate, r.MimeType) {
				out = append(out, convertMcpResourceTemplate(server.Name(), r))
			}
		}
		return extension.McpResourceTemplatesListResult{
			Server:            server.Name(),
			ResourceTemplates: out,
			NextCursor:        nextCursor(page.NextCursor, page.HasNextCursor),
		}, nil
	}
	if cursor != "" {
		return extension.McpResourceTemplatesListResult{}, errors.New("cursor can only be used when a server is specified")
	}
	servers := slices.Clone(e.resourceServers())
	sortx.Func(servers, func(a, b McpResourceServer) int { return localecompare.Compare(a.Name(), b.Name()) })
	type outcome struct {
		items []mcp.ResourceTemplate
		err   error
	}
	outcomes := make([]outcome, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		wg.Go(func() {
			items, err := srv.AllResourceTemplates(ctx, resourceRequestOptions(srv))
			outcomes[i] = outcome{items: items, err: err}
		})
	}
	wg.Wait()
	items := []extension.McpResourceTemplate{}
	var errs []extension.McpResourceListError
	for i, o := range outcomes {
		name := servers[i].Name()
		if o.err != nil {
			errs = append(errs, extension.McpResourceListError{Server: name, Error: o.err.Error()})
			continue
		}
		for _, r := range o.items {
			if !IsMcpAppResource(r.URITemplate, r.MimeType) {
				items = append(items, convertMcpResourceTemplate(name, r))
			}
		}
	}
	return extension.McpResourceTemplatesListResult{ResourceTemplates: items, Errors: errs}, nil
}

// ReadMcpResource reads a resource URI from a named MCP server, returning its raw contents with _meta omitted.
func (e *Extension) ReadMcpResource(ctx context.Context, serverName, uri string) (extension.McpResourceReadResult, error) {
	if serverName == "" {
		return extension.McpResourceReadResult{}, errors.New("server must be provided")
	}
	if uri == "" {
		return extension.McpResourceReadResult{}, errors.New("uri must be provided")
	}
	e.waitForPendingResourceServers(ctx, serverName)
	server, err := e.findResourceServer(serverName)
	if err != nil {
		return extension.McpResourceReadResult{}, err
	}
	result, err := server.ReadResource(ctx, uri, resourceRequestOptions(server))
	if err != nil {
		return extension.McpResourceReadResult{}, err
	}
	contents := make([]extension.McpResourceContents, 0, len(result.Contents))
	for _, c := range result.Contents {
		entry := extension.McpResourceContents{
			URI:      c.URI,
			MimeType: c.MimeType,
		}
		if c.Text != nil {
			v := *c.Text
			entry.Text = &v
		}
		if c.Blob != nil {
			v := *c.Blob
			entry.Blob = &v
		}
		contents = append(contents, entry)
	}
	return extension.McpResourceReadResult{
		Server:   server.Name(),
		URI:      uri,
		Contents: contents,
	}, nil
}
