package contracts

import (
	"slices"

	"github.com/MichaelKinsy/PiG/chord/delta"
)

// Ports packages/chord/src/contracts/cached.ts (ERNDL-1354, design §5 and §10 "Cached tables"):
// a local contract's `cached` member through which other objects on the host read the owner's cached tables.

// FactDeclaration is one cache as a contract declares it: its rows' schema (an Obj(...)), its key, and
// the indexes and ordered indexes readers may read.
type FactDeclaration struct {
	Row Schema
	Key []string
	// Where is the condition on the table's own columns the cache's rows hold (ERNDL-1390).
	Where   IndexWhere
	Indexes map[string]IndexForm
	Ordered map[string]OrderedForm
}

// FactData is a cache as a contract version keeps it: its row snapshot, key, where, and forms in normal form.
type FactData struct {
	Row     *Snapshot
	Key     []string
	Where   delta.JsonValue
	Indexes map[string]delta.JsonValue
	Ordered map[string]delta.JsonValue
	// Normal is `{ row, key, where?, indexes, ordered }` as plain JSON, names sorted: the fingerprint's input.
	Normal delta.JsonValue
}

// CachedData is a `cached` member as a contract version has it: its caches, by name.
type CachedData struct {
	Facts *NamedMap[*FactData]
}

// CachedFacts is a validated record of named caches.
type CachedFacts struct {
	Facts map[string]FactDeclaration
	Data  *CachedData
}

// CachedMember is a `cached` member's declaration in a local contract.
type CachedMember struct {
	Facts *CachedFacts
}

func (*CachedMember) localMember() {}

var (
	cachedKeyTypes   = map[string]bool{"string": true, "integer": true}
	cachedIndexTypes = map[string]bool{"string": true, "integer": true, "boolean": true}
	cachedTextTypes  = map[string]bool{"string": true}
)

// NewCachedFacts validates and declares a record of named caches (Pi's cachedFacts).
func NewCachedFacts(facts map[string]FactDeclaration) (*CachedFacts, error) {
	if len(facts) == 0 {
		return nil, fail("cachedFacts(facts): at least one cache")
	}
	names := make([]string, 0, len(facts))
	for name := range facts {
		names = append(names, name)
	}
	slices.SortFunc(names, compare16)
	data := NewNamedMap[*FactData](len(names))
	for _, name := range names {
		fd, err := buildFactData(facts[name], "cachedFacts."+name)
		if err != nil {
			return nil, err
		}
		data.Set(name, fd)
	}
	return &CachedFacts{Facts: facts, Data: &CachedData{Facts: data}}, nil
}

// Cached declares a `cached` member of a local contract (Pi's cached(facts)).
func Cached(facts *CachedFacts) (*CachedMember, error) {
	if facts == nil || facts.Data == nil {
		return nil, fail("cached(facts): expected cachedFacts(...)")
	}
	return &CachedMember{Facts: facts}, nil
}

func buildFactData(fact FactDeclaration, path string) (*FactData, error) {

	row, err := SnapshotSchema(fact.Row, path+".row")
	if err != nil {
		return nil, err
	}
	fields, err := cachedRowFields(row, path)
	if err != nil {
		return nil, err
	}
	if len(fact.Key) == 0 {
		return nil, fail("%s.key: at least one field", path)
	}
	for _, field := range fact.Key {
		if err := checkCachedField(fields, field, path+".key", cachedKeyTypes, "string, integer"); err != nil {
			return nil, err
		}
	}
	if fact.Where != nil {
		if len(fact.Where) == 0 {
			return nil, fail("%s.where: at least one column", path)
		}
		for col, val := range fact.Where {
			switch v := val.(type) {
			case string, bool, int, int32, int64:
			case float64:
				if float64(int64(v)) != v { //portlint:allow numbers finite integer check via float64(int64(v)) == v
					return nil, fail(`%s.where: "%s" holds no string, integer or boolean`, path, col)
				}
			default:
				return nil, fail(`%s.where: "%s" holds no string, integer or boolean`, path, col)
			}
		}
	}
	whereNorm := WhereNormal(fact.Where)
	indexes := make(map[string]delta.JsonValue, len(fact.Indexes))
	for name, form := range fact.Indexes {
		if err := checkCachedForm(fields, form, path+".indexes."+name); err != nil {
			return nil, err
		}
		indexes[name] = FormNormal(form)
	}
	ordered := make(map[string]delta.JsonValue, len(fact.Ordered))
	for name, form := range fact.Ordered {
		at := path + ".ordered." + name
		if form.By == nil {
			return nil, fail("%s: expected by: byEq(...)", at)
		}
		if err := checkCachedForm(fields, form.By, at+".by"); err != nil {
			return nil, err
		}
		for _, field := range form.Order {
			if err := checkCachedField(fields, field, at+".order", cachedIndexTypes, "string, integer, boolean"); err != nil {
				return nil, err
			}
		}
		ordered[name] = OrderedNormal(form)
	}
	keyVals := make([]any, len(fact.Key))
	for i, k := range fact.Key {
		keyVals[i] = k
	}
	sortedMap := func(m map[string]delta.JsonValue) delta.JsonValue {
		entries := make([]normalEntry, 0, len(m))
		for k, v := range m {
			entries = append(entries, normalEntry{name: k, value: v})
		}
		return sortedDict(entries)
	}
	var normal *delta.JsonObject
	if fact.Where != nil {
		normal = delta.JsonObjectOf(
			"row", row.Normal,
			"key", keyVals,
			"where", whereNorm,
			"indexes", sortedMap(indexes),
			"ordered", sortedMap(ordered),
		)
	} else {
		normal = delta.JsonObjectOf(
			"row", row.Normal,
			"key", keyVals,
			"indexes", sortedMap(indexes),
			"ordered", sortedMap(ordered),
		)
	}
	return &FactData{
		Row:     row,
		Key:     slices.Clone(fact.Key),
		Where:   whereNorm,
		Indexes: indexes,
		Ordered: ordered,
		Normal:  normal,
	}, nil
}

func cachedRowFields(row *Snapshot, path string) (map[string]string, error) {
	normal, ok := row.Normal.(*delta.JsonObject)
	if !ok || normal == nil || normal.Value("type") != "object" {
		return nil, fail("%s.row: expected an obj(...) of the cache's columns", path)
	}
	props, ok := normal.Value("properties").(*delta.JsonObject)
	if !ok || props == nil {
		return nil, fail("%s.row: expected an obj(...) of the cache's columns", path)
	}
	required := map[string]bool{}
	if reqList, ok := normal.Value("required").([]any); ok {
		for _, item := range reqList {
			if s, ok := item.(string); ok {
				required[s] = true
			}
		}
	}
	fields := make(map[string]string, len(required))
	for _, key := range props.Keys() {
		if !required[key] {
			continue
		}
		var typ string
		if propObj, ok := props.Value(key).(*delta.JsonObject); ok && propObj != nil {
			typ, _ = propObj.Value("type").(string)
		}
		fields[key] = typ
	}
	return fields, nil
}

func checkCachedField(fields map[string]string, field, path string, types map[string]bool, label string) error {
	typ, ok := fields[field]
	if !ok {
		return fail(`%s: "%s" is no required field of the row`, path, field)
	}
	if typ == "" || !types[typ] {
		return fail(`%s: "%s" is not of %s`, path, field, label)
	}
	return nil
}

func checkCachedForm(fields map[string]string, form IndexForm, path string) error {
	switch f := form.(type) {
	case *ByEqForm:
		if f == nil || len(f.Columns) == 0 {
			return fail("%s: byEq needs a field", path)
		}
		for _, field := range f.Columns {
			if err := checkCachedField(fields, field, path, cachedIndexTypes, "string, integer, boolean"); err != nil {
				return err
			}
		}
		return nil
	case *ByPrefixForm:
		if f == nil {
			return fail("%s: expected byEq(...) or byPrefix(...)", path)
		}
		if err := checkCachedField(fields, f.Column, path, cachedTextTypes, "string"); err != nil {
			return err
		}
		for _, field := range f.Eq {
			if err := checkCachedField(fields, field, path+".eq", cachedIndexTypes, "string, integer, boolean"); err != nil {
				return err
			}
		}
		return nil
	default:
		return fail("%s: expected byEq(...) or byPrefix(...)", path)
	}
}
