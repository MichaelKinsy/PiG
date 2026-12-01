package tui

// keys_decode.go: printable key decoding helpers for TUI components.
//
// Ports the printable CSI-u / modifyOtherKeys decoding slice from
// packages/tui/src/keys.ts used by pi-tui's Input component.

import (
	"strings"
	"unicode"

	"github.com/MichaelKinsy/PiG/internal/lazyregexp"

	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

const (
	kittyModifierShift = 1
	kittyModifierAlt   = 2
	kittyModifierCtrl  = 4
	kittyModifierSuper = 8
	kittyLockMask      = 64 + 128
)

const kittyPrintableAllowedModifiers = kittyModifierShift | kittyLockMask

var kittyCSIURegex = lazyregexp.New(`^\x1b\[(\d+)(?::(\d*))?(?::(\d+))?(?:;(\d+))?(?::(\d+))?u$`)
var modifyOtherKeysRegex = lazyregexp.New(`^\x1b\[27;(\d+);(\d+)~$`)

// Kitty reserves this Private Use Area range for functional keys (F13-F35, media keys, modifier keys, ...). CSI-u codepoints in it are never text.
const (
	kittyFunctionalPUAStart = 57344
	kittyFunctionalPUAEnd   = 63743
)

var kittyFunctionalKeyEquivalents = map[int]int{
	57399: 48, // KP_0 -> 0
	57400: 49, // KP_1 -> 1
	57401: 50,
	57402: 51,
	57403: 52,
	57404: 53,
	57405: 54,
	57406: 55,
	57407: 56,
	57408: 57,
	57409: 46, // .
	57410: 47, // /
	57411: 42, // *
	57412: 45, // -
	57413: 43, // +
	57415: 61, // =
	57416: 44, // ,
	57417: -4, // left
	57418: -3, // right
	57419: -1, // up
	57420: -2, // down
	57421: -12,
	57422: -13,
	57423: -14,
	57424: -15,
	57425: -11,
	57426: -10,
}

func normalizeKittyFunctionalCodepoint(codepoint int) int {
	if mapped, ok := kittyFunctionalKeyEquivalents[codepoint]; ok {
		return mapped
	}
	return codepoint
}

// DecodeKittyPrintable decodes a printable Kitty CSI-u sequence into the
// corresponding character. Mirrors upstream decodeKittyPrintable().
func DecodeKittyPrintable(data string) (string, bool) {
	match := kittyCSIURegex.FindStringSubmatch(data)
	if match == nil {
		return "", false
	}
	codepoint := keyCodepoint(keyNumber(match[1]))
	shiftedKey, hasShiftedKey := 0, match[2] != ""
	if hasShiftedKey {
		shiftedKey = keyCodepoint(keyNumber(match[2]))
	}
	modValue := 1.0
	if match[4] != "" {
		modValue = keyNumber(match[4])
	}
	modifier := jsInt32(modValue - 1)
	if modifier&^kittyPrintableAllowedModifiers != 0 {
		return "", false
	}
	if modifier&(kittyModifierAlt|kittyModifierCtrl) != 0 {
		return "", false
	}
	effectiveCodepoint := codepoint
	if modifier&kittyModifierShift != 0 {
		if hasShiftedKey {
			effectiveCodepoint = shiftedKey
		} else if codepoint >= 'a' && codepoint <= 'z' {
			// pig divergence (D185): Shift+letter with no shifted alternate (\x1b[97;2u)
			// decodes as the uppercase letter; Pi keeps the base letter. Without it a
			// terminal that omits the shifted key loses every capital letter.
			effectiveCodepoint = codepoint - 32
		}
	}
	effectiveCodepoint = normalizeKittyFunctionalCodepoint(effectiveCodepoint)
	// Drop unmapped Kitty functional keys (F13-F35, media keys, ...).
	if effectiveCodepoint >= kittyFunctionalPUAStart && effectiveCodepoint <= kittyFunctionalPUAEnd {
		return "", false
	}
	return printableCodepoint(effectiveCodepoint)
}

type parsedModifyOtherKeysSequence struct {
	codepoint int
	modifier  int
}

func parseModifyOtherKeysSequence(data string) (parsedModifyOtherKeysSequence, bool) {
	match := modifyOtherKeysRegex.FindStringSubmatch(data)
	if match == nil {
		return parsedModifyOtherKeysSequence{}, false
	}
	return parsedModifyOtherKeysSequence{codepoint: keyCodepoint(keyNumber(match[2])), modifier: jsInt32(keyNumber(match[1]) - 1)}, true
}

func decodeModifyOtherKeysPrintable(data string) (string, bool) {
	parsed, ok := parseModifyOtherKeysSequence(data)
	if !ok {
		return "", false
	}
	modifier := parsed.modifier &^ kittyLockMask
	if modifier&^kittyModifierShift != 0 {
		return "", false
	}
	return printableCodepoint(parsed.codepoint)
}

// isControlCodepoint reports C0 (< 32), DEL (0x7f), and C1 (0x80-0x9f) control codepoints (keys.ts isControlCodepoint).
func isControlCodepoint(codepoint int) bool {
	return codepoint < 32 || codepoint == 0x7f || (codepoint >= 0x80 && codepoint <= 0x9f)
}

// String.fromCodePoint accepts UTF-16 surrogate values; only out-of-range values and control characters (C0, DEL, C1) are rejected by printable decoding.
func printableCodepoint(codepoint int) (string, bool) {
	if isControlCodepoint(codepoint) || codepoint > unicode.MaxRune {
		return "", false
	}
	if codepoint >= 0xd800 && codepoint <= 0xdfff {
		return jsstring.FromUTF16([]uint16{uint16(codepoint)}), true
	}
	return string(rune(codepoint)), true
}

// DecodePrintableKey decodes printable terminal sequences from either Kitty
// CSI-u or xterm modifyOtherKeys formats.
func DecodePrintableKey(data string) (string, bool) {
	if s, ok := DecodeKittyPrintable(data); ok {
		return s, true
	}
	return decodeModifyOtherKeysPrintable(data)
}

// ShouldDeliverKey reports whether a raw input chunk may be handed to a focused
// component's HandleInput. Kitty key releases are dropped unless the component
// implements KeyReleaseReceiver and opts in.
//
// This is the single decision point for focused-component key delivery, and
// every such handoff must route through it. A component that acts on a release
// fires each keystroke twice, because extendedKeyInit pushes \x1b[>7u, whose
// flag 2 makes the terminal report press, repeat, and release. Scattering the
// check across dispatch sites is what let extension dialogs move a selector
// cursor two rows per arrow press: the filter existed, but an earlier return
// bypassed it.
//
// Raw-input consumers are a different contract and must not use this: terminal
// input listeners, alt-screen viewport handling, and extension shortcut
// listeners all see unfiltered input by design, matching upstream's
// addInputListener and handleViewportInput.
//
// Mirrors upstream tui.ts:887 (isKeyRelease(data) && !wantsKeyRelease -> drop).
func ShouldDeliverKey(component Component, data string) bool {
	if !IsKeyRelease(data) {
		return true
	}
	receiver, ok := component.(KeyReleaseReceiver)
	return ok && receiver.WantsKeyRelease()
}

// IsKeyRelease reports whether a raw input chunk is a Kitty key-release event
// (flag 2, ":3" variants). Bracketed-paste content is never treated as a
// release even when it contains ":3" byte patterns. Mirrors upstream isKeyRelease.
//
// Prefer ShouldDeliverKey when routing input to a focused component; call this
// directly only from a raw-input consumer.
func IsKeyRelease(data string) bool {
	if strings.Contains(data, "\x1b[200~") {
		return false
	}
	return strings.Contains(data, ":3u") ||
		strings.Contains(data, ":3~") ||
		strings.Contains(data, ":3A") ||
		strings.Contains(data, ":3B") ||
		strings.Contains(data, ":3C") ||
		strings.Contains(data, ":3D") ||
		strings.Contains(data, ":3H") ||
		strings.Contains(data, ":3F") ||
		strings.Contains(data, ":3P") ||
		strings.Contains(data, ":3Q") ||
		strings.Contains(data, ":3S")
}

// KeyID is upstream's KeyId (keys.ts:152): a key name such as "enter", "ctrl+c" or "ctrl+shift+f5". Upstream's template-literal union is
// open here; use the Key helper to build identifiers.
type KeyID = string

// KeyEventType is the Kitty key event kind of an input sequence (keys.ts:505). Upstream's parser records it only in write-only module
// state (keys.ts:521 _lastEventType); IsKeyRepeat and IsKeyRelease answer the observable questions.
type KeyEventType string

// The KeyEventType values.
const (
	KeyEventPress   KeyEventType = "press"
	KeyEventRepeat  KeyEventType = "repeat"
	KeyEventRelease KeyEventType = "release"
)

// IsKeyRepeat reports whether a raw input chunk is a Kitty key-repeat event (flag 2, ":2" variants). Bracketed-paste content is never treated as a repeat even when it contains ":2" byte patterns. Mirrors upstream isKeyRepeat.
func IsKeyRepeat(data string) bool {
	if strings.Contains(data, "\x1b[200~") {
		return false
	}
	return strings.Contains(data, ":2u") ||
		strings.Contains(data, ":2~") ||
		strings.Contains(data, ":2A") ||
		strings.Contains(data, ":2B") ||
		strings.Contains(data, ":2C") ||
		strings.Contains(data, ":2D") ||
		strings.Contains(data, ":2H") ||
		strings.Contains(data, ":2F") ||
		strings.Contains(data, ":2P") ||
		strings.Contains(data, ":2Q") ||
		strings.Contains(data, ":2S")
}
