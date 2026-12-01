package configschema_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/internal/codingagent/configschema"
)

// Ports packages/coding-agent/test/config-schemas.test.ts mcp.json tests (Pi 9171697c0d, #12706).
func TestMcpSchemaValidatesDocumentsAndOverrideFields(t *testing.T) {
	raw := renderedSchemas(t)["schemas/mcp.schema.json"]
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["$id"] != "https://pi.dev/schemas/mcp.schema.json" {
		t.Fatalf("$id = %v", parsed["$id"])
	}
	// Verify project override entry names exactly enabled, exposure, and toolExposure.
	props := parsed["properties"].(map[string]any)
	mcpServers := props["mcpServers"].(map[string]any)
	patProps := mcpServers["patternProperties"].(map[string]any)
	entryAnyOf := patProps["^[A-Za-z0-9_-]+$"].(map[string]any)["anyOf"].([]any)
	var overrideProps []string
	for _, alt := range entryAnyOf {
		m := alt.(map[string]any)
		if _, hasReq := m["required"]; !hasReq {
			for k := range m["properties"].(map[string]any) {
				overrideProps = append(overrideProps, k)
			}
		}
	}
	slices.Sort(overrideProps)
	if !slices.Equal(overrideProps, []string{"enabled", "exposure", "toolExposure"}) {
		t.Fatalf("override properties = %v, want [enabled exposure toolExposure]", overrideProps)
	}

	// Validate representative valid and invalid documents with the Go schema validator.
	schema := configschema.McpConfigSchema()
	validDocs := []string{
		`{}`,
		`{"$schema":"https://pi.dev/schemas/mcp.schema.json","mcpServers":{"filesystem":{"command":"npx","args":["-y","@modelcontextprotocol/server-filesystem","."]},"docs":{"url":"https://example.com/mcp","headers":{"Authorization":"Bearer ${DOCS_TOKEN}"},"oauth":{"clientId":"my-client","callbackPort":8765},"exposure":"deferred","toolExposure":{"search":"direct","delete_*":"hidden"}},"internal-tools":{"enabled":false}},"autoEnableCodemode":false}`,
		`{"mcpServers":{"s":{"type":"streamable-http","url":"https://example.com/mcp","auth":{"provider":"anthropic"}}}}`,
	}
	for _, doc := range validDocs {
		if errs, err := schema.Errors([]byte(doc)); err != nil || len(errs) != 0 {
			t.Errorf("valid doc rejected: %s -> errs=%v err=%v", doc, errs, err)
		}
	}
	invalidDocs := []string{
		`{"mcpServers":{"server":{"command":42}}}`,
		`{"mcpServers":{"server":{"command":"server","exposure":"codemod"}}}`,
		`{"mcpServers":{"server":{"command":"server","timeout":0}}}`,
		`{"mcpServers":{"server":{"command":"server","exposur":"direct"}}}`,
		`{"mcpSevers":{"server":{"command":"server"}}}`,
		`{"mcpServers":{"bad name":{"command":"server"}}}`,
		`{"mcpServers":{"server":{"url":"https://example.com/mcp","auth":{"provider":""}}}}`,
		`{"mcpServers":{"server":{"url":"https://example.com/mcp","oauth":{"callbackPort":0}}}}`,
		`{"mcpServers":{"server":{"url":"https://example.com/mcp","command":"server"}}}`,
	}
	for _, doc := range invalidDocs {
		if errs, err := schema.Errors([]byte(doc)); err != nil || len(errs) == 0 {
			t.Errorf("invalid doc accepted: %s -> errs=%v err=%v", doc, errs, err)
		}
	}
}
