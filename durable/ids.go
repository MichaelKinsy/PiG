package durable

// Ports packages/durable/src/ids.ts
//
// Durable's identifiers: numeric record IDs and seqs given their brands at a trusted boundary, and the strings Storage
// indexes as plain text (task kinds, request IDs, document kinds and keys) with what they may hold.

import (
	"fmt"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

// IdFromNumber applies an ID kind at a trusted numeric allocation or decoding boundary.
func IdFromNumber[I Id](value int64) I {
	return I(value)
}

// SeqFromNumber applies the commit-sequence kind at a trusted storage boundary.
func SeqFromNumber(value int64) Seq {
	return Seq(value)
}

// Identity names an indexed identity string by what it identifies.
type Identity string

const (
	IdentityTaskKind     Identity = "Task kind"
	IdentityRequestID    Identity = "Request ID"
	IdentityDocumentKind Identity = "Document kind"
	IdentityDocumentKey  Identity = "Document key"
)

// IsWellFormedString reports whether value contains no lone UTF-16 surrogates (matching JS String.prototype.isWellFormed).
func IsWellFormedString(value string) bool {
	return !jsstring.HoldsSurrogate(value)
}

// ToWellFormedString replaces any lone UTF-16 surrogates in value with U+FFFD (matching JS String.prototype.toWellFormed).
func ToWellFormedString(value string) string {
	if !jsstring.HoldsSurrogate(value) {
		return value
	}
	units := jsstring.ToUTF16(value)
	var out strings.Builder
	out.Grow(len(value))
	for i := 0; i < len(units); i++ {
		u := units[i]
		if u >= 0xd800 && u <= 0xdbff && i+1 < len(units) && units[i+1] >= 0xdc00 && units[i+1] <= 0xdfff {
			out.WriteRune(utf16.DecodeRune(rune(u), rune(units[i+1])))
			i++
			continue
		}
		if u >= 0xd800 && u <= 0xdfff {
			out.WriteRune(utf8.RuneError)
			continue
		}
		out.WriteRune(rune(u))
	}
	return out.String()
}

// IdentityProblem returns why value cannot be the identity what, or "" when it can. Backends keep identities as plain
// text: a lone surrogate becomes U+FFFD in some SQLite bindings and Chord's store refuses NUL. An empty request ID or
// document key would match Chord's "" for an absent one.
func IdentityProblem(what Identity, value string) string {
	if value == "" && (what == IdentityRequestID || what == IdentityDocumentKey) {
		return fmt.Sprintf("%s must not be empty", what)
	}
	if !IsWellFormedString(value) || strings.ContainsRune(value, 0) {
		encoded := string(jsstring.AppendString(nil, value))
		return fmt.Sprintf("%s %s contains a lone surrogate or NUL", what, encoded)
	}
	return ""
}

// CheckIdentity returns an error for an identity IdentityProblem refuses, where it enters Durable.
func CheckIdentity(what Identity, value string) error {
	if problem := IdentityProblem(what, value); problem != "" {
		return &TypeError{Message: problem}
	}
	return nil
}

// TypeError mirrors a JS TypeError thrown at identity validation boundaries.
type TypeError struct {
	Message string
}

func (e *TypeError) Error() string { return e.Message }
