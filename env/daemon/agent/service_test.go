package agent

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderServiceDefinitionsAndNotes(t *testing.T) {
	st := NewState(filepath.Join(t.TempDir(), "my state"))
	plist := RenderLaunchdPlist(st, "dev.pi.env")
	if !strings.Contains(plist, "<string>dev.pi.env</string>") ||
		!strings.Contains(plist, "<key>KeepAlive</key>") ||
		!strings.Contains(plist, "<string>agent</string>") {
		t.Fatalf("unexpected plist:\n%s", plist)
	}

	unit := RenderSystemdUnit(st)
	if !strings.Contains(unit, "ExecStart=") || !strings.Contains(unit, "Restart=always") {
		t.Fatalf("unexpected systemd unit:\n%s", unit)
	}

	notes := SkippedServiceNotes(st)
	if len(notes) != 1 || !strings.Contains(notes[0], "--no-service") {
		t.Fatalf("SkippedServiceNotes = %v", notes)
	}
}
