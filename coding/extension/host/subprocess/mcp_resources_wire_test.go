package subprocess

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/coding/extension"
)

type stubMcpResourceClient struct {
	resources []extension.McpResource
	templates []extension.McpResourceTemplate
	read      map[string]extension.McpResourceReadResult
}

func (s *stubMcpResourceClient) ListMcpResources(_ context.Context, server, _ string) (extension.McpResourcesListResult, error) {
	if server == "boom" {
		return extension.McpResourcesListResult{}, errors.New("server boom")
	}
	return extension.McpResourcesListResult{Server: server, Resources: s.resources}, nil
}

func (s *stubMcpResourceClient) ListMcpResourceTemplates(_ context.Context, server, _ string) (extension.McpResourceTemplatesListResult, error) {
	return extension.McpResourceTemplatesListResult{Server: server, ResourceTemplates: s.templates}, nil
}

func (s *stubMcpResourceClient) ReadMcpResource(_ context.Context, server, uri string) (extension.McpResourceReadResult, error) {
	if res, ok := s.read[server+"::"+uri]; ok {
		return res, nil
	}
	return extension.McpResourceReadResult{}, errors.New("not found")
}

func TestHostMcpResourceCallsRoundTripAndFallbackWhenUnbound(t *testing.T) {
	h := NewHost(t.TempDir())
	defer h.Shutdown("test")

	// Unbound (e.g., pig_strip_mcp or --no-mcp): all-server list returns empty array, named list/read returns error.
	res, err := h.handleListMcpResources(t.Context(), &CallPayload{Method: CallListMcpResources})
	if err != nil {
		t.Fatalf("unbound list all: %v", err)
	}
	var listed extension.McpResourcesListResult
	if err := json.Unmarshal(res.Result, &listed); err != nil || len(listed.Resources) != 0 {
		t.Fatalf("unbound list all = %s, err=%v", res.Result, err)
	}
	if _, err := h.handleListMcpResources(t.Context(), &CallPayload{Method: CallListMcpResources, Args: json.RawMessage(`{"server":"docs"}`)}); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("unbound list named: err=%v, want not available", err)
	}
	if _, err := h.handleReadMcpResource(t.Context(), &CallPayload{Method: CallReadMcpResource, Args: json.RawMessage(`{"server":"docs","uri":"docs://a"}`)}); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("unbound read: err=%v, want not available", err)
	}

	// Bound client via ExtensionRuntime.
	text := "hello mcp"
	h.Runtime().SetMcpResourceClient(&stubMcpResourceClient{
		resources: []extension.McpResource{{Server: "docs", URI: "docs://a", Name: "A"}},
		templates: []extension.McpResourceTemplate{{Server: "docs", URITemplate: "docs://{id}", Name: "ByID"}},
		read: map[string]extension.McpResourceReadResult{
			"docs::docs://a": {Server: "docs", URI: "docs://a", Contents: []extension.McpResourceContents{{URI: "docs://a", MimeType: "text/plain", Text: &text}}},
		},
	})

	res, err = h.handleListMcpResources(t.Context(), &CallPayload{Method: CallListMcpResources})
	if err != nil {
		t.Fatalf("bound list: %v", err)
	}
	if err := json.Unmarshal(res.Result, &listed); err != nil || len(listed.Resources) != 1 || listed.Resources[0].URI != "docs://a" {
		t.Fatalf("bound list = %s, err=%v", res.Result, err)
	}

	res, err = h.handleListMcpResourceTemplates(t.Context(), &CallPayload{Method: CallListMcpResourceTemplates})
	if err != nil {
		t.Fatalf("bound list templates: %v", err)
	}
	var templates extension.McpResourceTemplatesListResult
	if err := json.Unmarshal(res.Result, &templates); err != nil || len(templates.ResourceTemplates) != 1 || templates.ResourceTemplates[0].URITemplate != "docs://{id}" {
		t.Fatalf("bound templates = %s, err=%v", res.Result, err)
	}

	res, err = h.handleReadMcpResource(t.Context(), &CallPayload{Method: CallReadMcpResource, Args: json.RawMessage(`{"server":"docs","uri":"docs://a"}`)})
	if err != nil {
		t.Fatalf("bound read: %v", err)
	}
	var read extension.McpResourceReadResult
	if err := json.Unmarshal(res.Result, &read); err != nil || len(read.Contents) != 1 || read.Contents[0].Text == nil || *read.Contents[0].Text != "hello mcp" {
		t.Fatalf("bound read = %s, err=%v", res.Result, err)
	}
}
