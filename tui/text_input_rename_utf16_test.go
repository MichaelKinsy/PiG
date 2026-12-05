package tui

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

// Pi input.ts setValue puts the cursor at the UTF-16 end of the new value (#12677).
func TestInputSetTextMovesCursorToUTF16End(t *testing.T) {
	for _, tc := range []struct {
		name, initial, replacement, key, want string
	}{
		{"fresh", "", "Old", "X", "OldX"},
		{"after typing", "a", "Old", "X", "OldX"},
		{"shorter replacement", "long", "a", "X", "aX"},
		{"empty", "a", "", "X", "X"},
		{"astral replacement", "a", "😀", "X", "😀X"},
		{"backspace astral", "a", "😀", "\x7f", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := NewInput(InputOptions{})
			input.HandleInput(tc.initial)
			input.SetText(tc.replacement)
			input.HandleInput(tc.key)
			if got := input.Text(); got != tc.want {
				t.Fatalf("text bytes=% x, want % x", got, tc.want)
			}
			record, err := json.Marshal([]any{tc.name, jsstring.ToUTF16(input.Text())})
			if err != nil {
				t.Fatal(err)
			}
			fmt.Printf("INPUT_UTF16 %s\n", record)
		})
	}
}
