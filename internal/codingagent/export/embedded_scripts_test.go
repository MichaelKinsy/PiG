package export

import (
	"strings"
	"testing"
)

// Pi 41da1a524a (#12609): HTML export must embed template.js and vendor scripts literally without expanding $$ or $&.
func TestExportHTMLPreservesDollarInEmbeddedScripts(t *testing.T) {
	html := toHTML(SessionData{}, "dark")
	for _, asset := range []string{
		"assets/template.js",
		"assets/vendor/marked.min.js",
		"assets/vendor/marked-cjk-friendly.min.js",
		"assets/vendor/highlight.min.js",
	} {
		want := mustReadAsset(asset)
		if !strings.Contains(html, want) {
			t.Errorf("exported HTML did not embed %s verbatim", asset)
		}
	}
}
