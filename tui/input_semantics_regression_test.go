package tui

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestInputSetValueMovesCursorToEndAndResetsEditState(t *testing.T) {
	// Pi input.ts setValue (#12677 + 1baa42441c): cursor moves to UTF-16 end, records undo snapshot on change, and clears lastAction.
	t.Run("typing and Backspace continue prefilled value", func(t *testing.T) {
		input := NewInput(InputOptions{})
		input.SetValue("son")
		for _, ch := range []string{"n", "e", "t"} {
			input.HandleInput(ch)
		}
		if got := input.GetValue(); got != "sonnet" {
			t.Fatalf("value = %q, want sonnet", got)
		}
		input.HandleInput("\x7f")
		if got := input.GetValue(); got != "sonne" {
			t.Fatalf("after backspace = %q, want sonne", got)
		}
	})

	t.Run("shorter value replacing longer puts cursor at end", func(t *testing.T) {
		input := NewInput(InputOptions{})
		input.SetValue("hello world")
		input.HandleInput("\x01")
		input.HandleInput("\x1b[C")
		input.SetValue("abc")
		input.HandleInput("d")
		if got := input.GetValue(); got != "abcd" {
			t.Fatalf("value = %q, want abcd", got)
		}
	})

	t.Run("is one undo step and typing after it starts a new one", func(t *testing.T) {
		input := NewInput(InputOptions{})
		for _, r := range "foo bar" {
			input.HandleInput(string(r))
		}
		input.SetValue("")
		input.HandleInput("x")
		input.HandleInput("\x1b[45;5u") // Ctrl+- (undo) removes "x"
		if got := input.GetValue(); got != "" {
			t.Fatalf("first undo = %q, want empty", got)
		}
		input.HandleInput("\x1b[45;5u") // Ctrl+- (undo) restores value before SetValue
		if got := input.GetValue(); got != "foo bar" {
			t.Fatalf("second undo = %q, want foo bar", got)
		}
	})

	t.Run("ends a kill so next kill is a new kill ring entry", func(t *testing.T) {
		input := NewInput(InputOptions{})
		input.SetValue("one two")
		input.HandleInput("\x17") // Ctrl+W kills "two"
		input.SetValue("first")
		input.HandleInput("\x17") // Ctrl+W kills "first"
		input.HandleInput("\x19") // Ctrl+Y
		if got := input.GetValue(); got != "first" {
			t.Fatalf("value = %q, want first", got)
		}
	})

	t.Run("ends a yank so yank-pop after it does nothing", func(t *testing.T) {
		input := NewInput(InputOptions{})
		input.SetValue("one two")
		input.HandleInput("\x17") // Ctrl+W kills "two"
		input.HandleInput("\x01") // Ctrl+A
		input.HandleInput("\x0b") // Ctrl+K kills "one "
		input.HandleInput("\x19") // Ctrl+Y yanks "one "
		input.SetValue("abcdef")
		input.HandleInput("\x1by") // Alt+Y
		if got := input.GetValue(); got != "abcdef" {
			t.Fatalf("value = %q, want abcdef", got)
		}
	})
}

func TestInputRendererEncodesSplitUTF16Cursor(t *testing.T) {
	input := NewInput(InputOptions{})
	input.SetValue("😀")
	input.cursor = 1 // mid-surrogate UTF-16 offset
	input.Focused = true
	var output bytes.Buffer
	renderer := NewWithOutput(&output, 10, 4)
	renderer.Add(input)
	renderer.SetFocus(input)
	renderer.Render()
	if !utf8.Valid(output.Bytes()) {
		t.Fatalf("terminal received WTF-8: %x", output.Bytes())
	}
	if !strings.Contains(output.String(), "> �\x1b[7m�\x1b[27m      ") {
		t.Fatalf("split cursor output=%q", output.String())
	}
}

func TestInputStartsUnfocused(t *testing.T) {
	if NewInput(InputOptions{}).Focused {
		t.Fatal("Input starts unfocused until its TUI assigns focus")
	}
}

func TestInputEmptyAndBoundaryActionsBreakKillAccumulation(t *testing.T) {
	for _, action := range []string{"", "\x1b[3~"} {
		t.Run(action, func(t *testing.T) {
			input := NewInput(InputOptions{})
			input.SetText("first second")
			input.HandleInput("\x05")
			input.HandleInput("\x17")
			input.HandleInput(action)
			input.HandleInput("\x17")
			input.HandleInput("\x19")
			if got := input.Text(); got != "first " {
				t.Fatalf("empty/boundary action did not break kill accumulation: %q", got)
			}
		})
	}
}

func TestInputPasteRemovesOnlyFirstStartMarker(t *testing.T) {
	input := NewInput(InputOptions{})
	input.HandleInput("\x1b[200~outer\x1b[200~inner\x1b[201~")
	if got := input.Text(); got != "outer\x1b[200~inner" {
		t.Fatalf("nested start marker lost: %q", got)
	}
}
