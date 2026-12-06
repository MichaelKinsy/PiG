package contracts

import (
	"fmt"
	"slices"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

// Ports packages/chord/src/contracts/ordered.ts (ERNDL-1317, D231, D232): `ordered(Row, { key, order, direction })`
// declares a local contract's member whose implementation keeps every row in a declared, total order in memory
// (`self.ordered`), read by lists (`self.list(name, ref.rows, { first })`).

// OrderedOptions is what Ordered takes besides the row schema.
type OrderedOptions struct {
	// Key is the fields that tell rows apart (at least one): a row's identity, kept by a change in place.
	Key []string
	// Order is the fields the rows are sorted by, before the key fields not among them. Empty: by the key alone.
	Order []string
	// Direction is one direction for every field of the order, as a query's ("asc" by default).
	Direction string
}

// OrderedEnd is where a list over an ordered member ends: its end row's values of the effective order, in order.
// Values are string, float64/int64 (JSON numbers), or bool.
type OrderedEnd []delta.JsonValue

// OrderedData is an ordered member as a contract version has it: the rows' schema, the key, the effective order
// (the declared order, then the key fields not in it: total, so a position is one row) and its direction.
type OrderedData struct {
	Item      *Snapshot
	Key       []string
	Order     []string
	Direction string
}

// OrderedMember is an ordered member's declaration: its rows' schema and order, and the comparison Chord sorts by,
// which a provider sorts its rows with.
type OrderedMember struct {
	Schema Schema
	Data   *OrderedData
}

func (*OrderedMember) localMember() {}

// Compare returns negative when a sorts before b, positive after, 0 for one position (rows of one key).
func (m *OrderedMember) Compare(a, b delta.JsonValue) int {
	return CompareRows(m.Data, a, b)
}

// Ordered declares an ordered member of a local contract (D231): rows of row (an Obj(...)) kept in the order of
// options.Order then options.Key (required fields of Str(), Int(), Num(), Bool() or OneOf(...)), options.Direction
// for all of them. Strings compare by UTF-16 code unit, numbers by value, false before true.
func Ordered(row Schema, options OrderedOptions) (*OrderedMember, error) {
	item, err := SnapshotSchema(row, "ordered(row)")
	if err != nil {
		return nil, err
	}
	fields, err := orderFields(item)
	if err != nil {
		return nil, err
	}
	if options.Key == nil {
		return nil, fail("ordered(row, { key }): a list of field names")
	}
	key, err := checkedOrderedFields(options.Key, fields, "key")
	if err != nil {
		return nil, err
	}
	if len(key) == 0 {
		return nil, fail("ordered(row, { key }): at least one key field")
	}
	var declared []string
	if len(options.Order) > 0 {
		declared, err = checkedOrderedFields(options.Order, fields, "order")
		if err != nil {
			return nil, err
		}
	}
	direction := options.Direction
	if direction == "" {
		direction = "asc"
	}
	if direction != "asc" && direction != "desc" {
		return nil, fail(`ordered(row, { direction }): "asc" or "desc", not %s`, quote(direction))
	}
	order := make([]string, 0, len(declared)+len(key))
	order = append(order, declared...)
	for _, field := range key {
		if !slices.Contains(declared, field) {
			order = append(order, field)
		}
	}
	return &OrderedMember{
		Schema: row,
		Data: &OrderedData{
			Item:      item,
			Key:       key,
			Order:     order,
			Direction: direction,
		},
	}, nil
}

// CompareRows compares two rows of data by its effective order.
func CompareRows(data *OrderedData, a, b delta.JsonValue) int {
	for _, field := range data.Order {
		compared := compareOrderValues(rowField(a, field), rowField(b, field))
		if compared != 0 {
			if data.Direction == "asc" {
				return compared
			}
			return -compared
		}
	}
	return 0
}

// CompareToEnd compares a row of data with an end (OrderedEnd): negative when the row sorts before it, 0 at it.
func CompareToEnd(data *OrderedData, row delta.JsonValue, end OrderedEnd) int {
	for at, field := range data.Order {
		compared := compareOrderValues(rowField(row, field), end[at])
		if compared != 0 {
			if data.Direction == "asc" {
				return compared
			}
			return -compared
		}
	}
	return 0
}

// EndOf returns the end a row of data makes: its values of the effective order.
func EndOf(data *OrderedData, row delta.JsonValue) OrderedEnd {
	end := make(OrderedEnd, len(data.Order))
	for at, field := range data.Order {
		end[at] = rowField(row, field)
	}
	return end
}

// SameKey reports whether two rows of data have one key.
func SameKey(data *OrderedData, a, b delta.JsonValue) bool {
	for _, field := range data.Key {
		if !sameOrderScalar(rowField(a, field), rowField(b, field)) {
			return false
		}
	}
	return true
}

// KeyOf returns a row's key as one comparable value for a map: the field itself for a key of one field (numbers
// normalized to float64 so int/int64/float64 compare equal), else its values' JSON.
func KeyOf(data *OrderedData, row delta.JsonValue) any {
	if len(data.Key) == 1 {
		v := rowField(row, data.Key[0])
		if n, ok := asOrderFloat(v); ok {
			return n
		}
		return v
	}
	values := make([]any, len(data.Key))
	for at, field := range data.Key {
		values[at] = rowField(row, field)
	}
	raw, err := jsstring.MarshalJSON(values)
	if err != nil {
		return fmt.Sprint(values)
	}
	return string(raw)
}

// SameOrder reports whether two ordered members have one effective order and direction: an end of one is a position of
// the other.
func SameOrder(a, b *OrderedData) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Direction == b.Direction && slices.Equal(a.Order, b.Order)
}

func rowField(row delta.JsonValue, field string) delta.JsonValue {
	switch obj := row.(type) {
	case *delta.JsonObject:
		if obj == nil {
			return nil
		}
		return obj.Value(field)
	case map[string]any:
		return obj[field]
	}
	return nil
}

func asOrderFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case uint64:
		return float64(n), true
	}
	return 0, false
}

func sameOrderScalar(a, b any) bool {
	if na, ok := asOrderFloat(a); ok {
		if nb, ok := asOrderFloat(b); ok {
			return na == nb
		}
		return false
	}
	return a == b
}

// compareOrderValues compares two scalars of one field: strings by UTF-16 code unit, numbers by value, false before true.
func compareOrderValues(a, b any) int {
	if sa, ok := a.(string); ok {
		if sb, ok := b.(string); ok {
			return compare16(sa, sb)
		}
	}
	if ba, ok := a.(bool); ok {
		if bb, ok := b.(bool); ok {
			if ba == bb {
				return 0
			}
			if !ba {
				return -1
			}
			return 1
		}
	}
	if na, ok := asOrderFloat(a); ok {
		if nb, ok := asOrderFloat(b); ok {
			if na < nb {
				return -1
			}
			if na > nb {
				return 1
			}
			return 0
		}
	}
	return 0
}

func orderFields(item *Snapshot) (map[string]bool, error) {
	normal, ok := item.Normal.(*delta.JsonObject)
	if !ok || normal == nil || normal.Value("type") != "object" {
		return nil, fail("ordered(row): the row is an obj(...)")
	}
	props, ok := normal.Value("properties").(*delta.JsonObject)
	if !ok || props == nil {
		return nil, fail("ordered(row): the row is an obj(...)")
	}
	required := map[string]bool{}
	if req, ok := normal.Value("required").([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				required[s] = true
			}
		}
	}
	fields := map[string]bool{}
	for _, key := range props.Keys() {
		if required[key] && isOrderedScalarSchema(props.Value(key)) {
			fields[key] = true
		}
	}
	return fields, nil
}

func isOrderedScalarSchema(schema delta.JsonValue) bool {
	node, ok := schema.(*delta.JsonObject)
	if !ok || node == nil {
		return false
	}
	if typ, ok := node.Value("type").(string); ok {
		return isOrderedScalarType(typ)
	}
	literals, ok := node.Value("anyOf").([]any)
	if !ok || len(literals) == 0 {
		return false
	}
	first := orderedLiteralType(literals[0])
	if first == "" {
		return false
	}
	for _, each := range literals[1:] {
		if orderedLiteralType(each) != first {
			return false
		}
	}
	return true
}

func orderedLiteralType(schema any) string {
	node, ok := schema.(*delta.JsonObject)
	if !ok || node == nil {
		return ""
	}
	typ, ok := node.Value("type").(string)
	if !ok || !isOrderedScalarType(typ) {
		return ""
	}
	if _, hasConst := node.Get("const"); !hasConst {
		return ""
	}
	return typ
}

func isOrderedScalarType(typ string) bool {
	return typ == "string" || typ == "integer" || typ == "number" || typ == "boolean"
}

func checkedOrderedFields(names []string, fields map[string]bool, what string) ([]string, error) {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if seen[name] {
			return nil, fail("ordered(row, { %s }): %s is named twice", what, quote(name))
		}
		seen[name] = true
		if !fields[name] {
			return nil, fail("ordered(row, { %s }): %s is no required str(), int(), num(), bool() or oneOf(...) field of the row", what, quote(name))
		}
	}
	return slices.Clone(names), nil
}
