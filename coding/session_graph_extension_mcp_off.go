//go:build pig_strip_mcp

package coding

import (
	"github.com/Pi-in-Go/PiG/coding/extension"
	"github.com/Pi-in-Go/PiG/coding/extension/host/subprocess"
)

func (f graphExtensionFactory) mcpFactory(subprocess.SessionGraphScope, string) (extension.InlineExtension, error) {
	return nil, f.absentError()
}
