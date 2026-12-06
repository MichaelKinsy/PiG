//go:build !pig_strip_tool_search

package builtin

import (
	"github.com/Pi-in-Go/PiG/coding/extension"
	"github.com/Pi-in-Go/PiG/coding/extension/builtin/toolsearch"
	"github.com/Pi-in-Go/PiG/extensions/sdk/json"
	"github.com/Pi-in-Go/PiG/internal/compiledin"
	"github.com/Pi-in-Go/PiG/internal/pigstrip"
)

// registerToolSearchReference makes the tool-search extension the one an extension names with createToolSearchExtension() in a loader it constructs (internal/compiledin).
func registerToolSearchReference() { compiledin.Register("tool-search", createToolSearchReference) }

func createToolSearchReference(json.RawMessage) (extension.InlineExtension, error) {
	return toolsearch.CreateToolSearchExtension(), nil
}

// toolSearchEntries is the tool-search registry row, absent while tool-search is stripped at runtime as in a build without it.
// pig additive (D92): a runtime stripped tool-search registers nothing, like the pig_strip_tool_search build.
func toolSearchEntries() []Extension {
	if pigstrip.Has(pigstrip.ListExtensions, "tool-search") {
		return nil
	}
	return []Extension{{Name: "tool-search", Replaceable: true, Factory: toolsearch.CreateToolSearchExtension()}}
}
