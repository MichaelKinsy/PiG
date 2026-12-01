package contracts

import (
	"slices"

	"github.com/MichaelKinsy/PiG/chord/delta"
)

// Ports packages/chord/src/contracts/cache-forms.ts (ERNDL-1354, design §10 "Cached tables"):
// declarations over a row's own columns, never functions. ByEq files rows sharing column values;
// ByPrefix files rows under every `/`-ending prefix of a text column (including its own value)
// within equal values of Eq columns; OrderedForm pairs a ByEq grouping with Order columns and Direction.

// CacheValue is a scalar value a form's Where compares and a read takes: string, int/int64/float64, or bool.
type CacheValue = any

// IndexWhere is an index's equality filter: rows whose own columns hold these values.
type IndexWhere map[string]CacheValue

// IndexOptions configures ByEq besides its columns.
type IndexOptions struct {
	Where IndexWhere
}

// PrefixOptions configures ByPrefix besides its prefix column.
type PrefixOptions struct {
	Eq    []string
	Where IndexWhere
}

// IndexForm is an index declaration: *ByEqForm or *ByPrefixForm.
type IndexForm interface {
	indexForm()
}

// ByEqForm is an index of the rows sharing the values of Columns.
type ByEqForm struct {
	Columns []string
	Where   IndexWhere
}

func (*ByEqForm) indexForm() {}

// ByPrefixForm is an index of the rows under each `/`-ending prefix of Column (its own value included)
// within equal values of Eq columns.
type ByPrefixForm struct {
	Column string
	Eq     []string
	Where  IndexWhere
}

func (*ByPrefixForm) indexForm() {}

// OrderedForm is an ordered index's declaration: the entries' ByEq, the order's columns and its one direction.
type OrderedForm struct {
	By        *ByEqForm
	Order     []string
	Direction string
}

// ByEq declares a byEq index over columns.
func ByEq(columns ...string) *ByEqForm {
	return &ByEqForm{Columns: slices.Clone(columns)}
}

// ByEqWhere declares a byEq index over columns with an equality where filter.
func ByEqWhere(where IndexWhere, columns ...string) *ByEqForm {
	return &ByEqForm{Columns: slices.Clone(columns), Where: where}
}

// ByPrefix declares a byPrefix index over column with optional Eq columns and Where filter.
func ByPrefix(column string, options PrefixOptions) *ByPrefixForm {
	return &ByPrefixForm{
		Column: column,
		Eq:     slices.Clone(options.Eq),
		Where:  options.Where,
	}
}

// FormNormal returns the normal form of form as plain JSON (where sorted by column).
func FormNormal(form IndexForm) delta.JsonValue {
	switch f := form.(type) {
	case *ByEqForm:
		cols := make([]any, len(f.Columns))
		for i, c := range f.Columns {
			cols[i] = c
		}
		return delta.JsonObjectOf("eq", cols, "where", whereNormal(f.Where))
	case *ByPrefixForm:
		eq := make([]any, len(f.Eq))
		for i, c := range f.Eq {
			eq[i] = c
		}
		return delta.JsonObjectOf("prefix", f.Column, "eq", eq, "where", whereNormal(f.Where))
	default:
		return nil
	}
}

// OrderedNormal returns the normal form of ordered form: its by's, its order and its direction ("asc" default).
func OrderedNormal(form OrderedForm) delta.JsonValue {
	order := make([]any, len(form.Order))
	for i, c := range form.Order {
		order[i] = c
	}
	dir := form.Direction
	if dir == "" {
		dir = "asc"
	}
	return delta.JsonObjectOf("by", FormNormal(form.By), "order", order, "direction", dir)
}

func whereNormal(where IndexWhere) []any {
	if len(where) == 0 {
		return []any{}
	}
	keys := make([]string, 0, len(where))
	for k := range where {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, compare16)
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = []any{k, where[k]}
	}
	return out
}
