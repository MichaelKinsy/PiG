package mcpext_test

import (
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/coding/extension"
)

func TestExtensionMcpResourceClientListsAndReadsIgnoringAppResources(t *testing.T) {
	h := setupSession(t, extension.McpExposureCodemode, nil, setupOptions{resources: true, raw: map[string]string{
		"resources/list":           `{"resources":[{"uri":"docs://guide","name":"Guide","mimeType":"text/markdown","size":42},{"uri":"ui://app-panel","name":"Panel","mimeType":"text/html"},{"uri":"docs://embedded","name":"Embedded","mimeType":"text/html; profile=mcp-app"}]}`,
		"resources/templates/list": `{"resourceTemplates":[{"uriTemplate":"docs://page/{slug}","name":"Page","mimeType":"text/markdown"},{"uriTemplate":"ui://widget/{id}","name":"Widget","mimeType":"text/html"}]}`,
		"resources/read":           `{"contents":[{"uri":"docs://guide","mimeType":"text/markdown","text":"# Guide\n","_meta":{"secret":1}},{"uri":"docs://empty","mimeType":"text/plain","text":""}]}`,
	}})
	h.start()

	listed, err := h.ext.ListMcpResources(t.Context(), "", "")
	if err != nil {
		t.Fatalf("ListMcpResources: %v", err)
	}
	if len(listed.Resources) != 1 || listed.Resources[0].Server != "docs" || listed.Resources[0].URI != "docs://guide" || listed.Resources[0].Size == nil || *listed.Resources[0].Size != 42 {
		t.Fatalf("listed resources = %+v, want only docs://guide (size=42)", listed.Resources)
	}

	templates, err := h.ext.ListMcpResourceTemplates(t.Context(), "", "")
	if err != nil {
		t.Fatalf("ListMcpResourceTemplates: %v", err)
	}
	if len(templates.ResourceTemplates) != 1 || templates.ResourceTemplates[0].URITemplate != "docs://page/{slug}" {
		t.Fatalf("listed templates = %+v, want only docs://page/{slug}", templates.ResourceTemplates)
	}

	read, err := h.ext.ReadMcpResource(t.Context(), "docs", "docs://guide")
	if err != nil {
		t.Fatalf("ReadMcpResource: %v", err)
	}
	if read.Server != "docs" || read.URI != "docs://guide" || len(read.Contents) != 2 {
		t.Fatalf("read = %+v", read)
	}
	if read.Contents[0].Text == nil || *read.Contents[0].Text != "# Guide\n" {
		t.Fatalf("read[0] = %+v, want # Guide\\n", read.Contents[0])
	}
	if read.Contents[1].Text == nil || *read.Contents[1].Text != "" {
		t.Fatalf("read[1] = %+v, want non-nil empty Text pointer", read.Contents[1])
	}

	if _, err := h.ext.ListMcpResources(t.Context(), "", "cur"); err == nil || !strings.Contains(err.Error(), "cursor") {
		t.Fatalf("cursor without server: err = %v, want cursor error", err)
	}
	if _, err := h.ext.ReadMcpResource(t.Context(), "missing", "docs://guide"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing server: err = %v, want missing server error", err)
	}
}
