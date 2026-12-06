// Command widgetembed is the program of TestHeadlessEmbedWithViewWidgetsLinksNoEditor: it embeds the extension host and
// enables the view widgets, and not the editor.
package main

import "github.com/Pi-in-Go/PiG/coding/extension/host/subprocess"

func main() {
	subprocess.EnableViewWidgets()
	_ = subprocess.NewUIBridge(func() {})
}
