package tui

import "testing"

// Pi d87e3273f1 (#10618): GNU screen ignores inherited COLORTERM truecolor unless TERM ends with -direct.
func TestDetectCapabilitiesScreenIgnoresInheritedColorTerm(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("HERDR_ENV", "")
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("PI_TRUE_COLOR", "")

	t.Setenv("TERM", "screen.xterm-256color")
	t.Setenv("COLORTERM", "truecolor")
	if caps := DetectCapabilities(func() bool { return false }); caps.TrueColor {
		t.Fatalf("screen.xterm-256color with COLORTERM=truecolor: TrueColor = true, want false")
	}

	t.Setenv("TERM", "screen-direct")
	t.Setenv("COLORTERM", "")
	if caps := DetectCapabilities(func() bool { return false }); !caps.TrueColor {
		t.Fatalf("screen-direct: TrueColor = false, want true")
	}
}
