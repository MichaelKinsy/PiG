package contracts

import (
	"fmt"
	"maps"
	"slices"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

// Ports packages/chord/src/contracts/fingerprint.ts (the normal form of a contract version and its portable
// 64-bit hash; not a security boundary).

// NormalFormVersion is the version of the normal form; changing the normal form changes it and is a link-protocol
// change. It stays 2 although a remote contract's node changed in slice 15 (grantable members and flags) and with
// D149 (ticks): documents' stored fingerprints carry it, and a remote node of another shape changes the remote
// fingerprints by itself.
const NormalFormVersion = 2

// Materialize materializes a version with its fingerprint: Hash64 of `JSON.stringify({ normalFormVersion, value })`
// over the normal form `{ kind: "local", params, members }` or `{ kind: "remote", params, members, ticks }`, `ticks`
// sorted by name, each `{ name, gives }` with `gives` sorted (a tick's label is not in it; a followed state member's
// node says so).
func Materialize(kind Kind, params *ParamsData, version int, members *MembersData, followed map[string]bool, vt VersionTicks, changes []Change) (VersionData, error) {
	fingerprint, err := FingerprintOf(NormalFormWithFollowed(kind, params, members, vt.Ticks, followed))
	if err != nil {
		return VersionData{}, err
	}
	tickNames := make([]string, len(vt.Ticks))
	for i, t := range vt.Ticks {
		tickNames[i] = t.Name
	}
	grants := make([]string, 0, len(tickNames)+len(vt.Grantable))
	grants = append(grants, tickNames...)
	for member, ok := range vt.Grantable {
		if ok {
			grants = append(grants, member)
		}
	}
	slices.SortFunc(grants, compare16)

	grantableCopy := map[string]bool{}
	if len(vt.Grantable) > 0 {
		grantableCopy = maps.Clone(vt.Grantable)
	}
	followedCopy := map[string]bool{}
	if len(followed) > 0 {
		followedCopy = maps.Clone(followed)
	}
	return VersionData{
		Version:     version,
		Fingerprint: fingerprint,
		Members:     members,
		Ticks:       cloneTickData(vt.Ticks),
		TickNames:   tickNames,
		Grantable:   grantableCopy,
		Followed:    followedCopy,
		Grants:      grants,
		Changes:     slices.Clone(changes),
		TickStep:    cloneTickImages(vt.Step),
		cache:       &versionCache{grantedCache: map[string]*MembersData{}},
	}, nil
}

// TicksNormal formats ticks (sorted by name, their gives sorted) as the normal form has them: names and what they
// give, no labels.
func TicksNormal(ticks []TickData) []any {
	out := make([]any, len(ticks))
	for i, t := range ticks {
		gives := make([]any, len(t.Gives))
		for j, g := range t.Gives {
			gives[j] = g
		}
		out[i] = delta.JsonObjectOf("name", t.Name, "gives", gives)
	}
	return out
}

// NormalForm is the normal form a version's fingerprint hashes without followed state members.
func NormalForm(kind Kind, params *ParamsData, members *MembersData, ticks []TickData) *delta.JsonObject {
	return NormalFormWithFollowed(kind, params, members, ticks, nil)
}

// NormalFormWithFollowed is the normal form a version's fingerprint hashes: `{ kind: "local", params, members }` or
// `{ kind: "remote", params, members, ticks }`, marking followed state members with `followed: true`.
func NormalFormWithFollowed(kind Kind, params *ParamsData, members *MembersData, ticks []TickData, followed map[string]bool) *delta.JsonObject {
	normal := delta.JsonObjectOf("kind", string(kind), "params", params.Normal, "members", membersNormal(members, followed))
	if kind == KindRemote {
		normal.Set("ticks", TicksNormal(ticks))
	}
	return normal
}

// SchemaFingerprint is the fingerprint of schema's normal form (annotations left out, keys sorted), a document's: what
// an app keeps with a stored shape of its own to tell, at its next declaration, the same shape built anew (the same
// fingerprint) from a changed one at the same version. Returns an error naming name for a schema outside Chord's
// vocabulary.
func SchemaFingerprint(schema Schema, name string) (string, error) {
	snapshot, err := SnapshotSchema(schema, name)
	if err != nil {
		return "", err
	}
	return FingerprintOf(snapshot.Normal)
}

// FingerprintOf is Hash64 of `JSON.stringify({ normalFormVersion, value: normal })`: the fingerprint of a normal form.
func FingerprintOf(normal delta.JsonValue) (string, error) {
	text, err := jsstring.MarshalJSON(delta.JsonObjectOf("normalFormVersion", float64(NormalFormVersion), "value", normal))
	if err != nil {
		return "", fmt.Errorf("fingerprint: %w", err)
	}
	return Hash64(string(text)), nil
}

type normalEntry struct {
	name  string
	value any
}

func membersNormal(members *MembersData, followed map[string]bool) delta.JsonValue {
	entries := make([]normalEntry, 0, members.Queries.Len()+members.Ordered.Len()+members.State.Len()+members.Events.Len()+members.Keyed.Len()+members.Methods.Len())
	for member, queries := range members.Queries.All() {
		named := make([]normalEntry, 0, queries.Args.Len())
		for query, schema := range queries.Args.All() {
			named = append(named, normalEntry{query, schema.Normal})
		}
		entries = append(entries, normalEntry{member, delta.JsonObjectOf("queries", queries.Item.Normal, "args", sortedDict(named))})
	}
	for member, ord := range members.Ordered.All() {
		keyVals := make([]any, len(ord.Key))
		for i, k := range ord.Key {
			keyVals[i] = k
		}
		orderVals := make([]any, len(ord.Order))
		for i, o := range ord.Order {
			orderVals[i] = o
		}
		node := delta.JsonObjectOf("ordered", delta.JsonObjectOf("item", ord.Item.Normal, "key", keyVals, "order", orderVals, "direction", ord.Direction))
		entries = append(entries, normalEntry{member, node})
	}
	for member, cd := range members.Cached.All() {
		if cd == nil || cd.Facts == nil {
			continue
		}
		factEntries := make([]normalEntry, 0, cd.Facts.Len())
		for name, fact := range cd.Facts.All() {
			factEntries = append(factEntries, normalEntry{name: name, value: fact.Normal})
		}
		entries = append(entries, normalEntry{member, delta.JsonObjectOf("cached", sortedDict(factEntries))})
	}
	for member, schema := range members.State.All() {
		if followed[member] {
			entries = append(entries, normalEntry{member, delta.JsonObjectOf("state", schema.Normal, "followed", true)})
		} else {
			entries = append(entries, normalEntry{member, delta.JsonObjectOf("state", schema.Normal)})
		}
	}
	for member, schema := range members.Events.All() {
		entries = append(entries, normalEntry{member, delta.JsonObjectOf("event", schema.Normal)})
	}
	for member, schema := range members.Keyed.All() {
		node := delta.JsonObjectOf("keyed", schema.Normal)
		if schema.Key != nil {
			node = delta.JsonObjectOf("keyed", schema.Normal, "key", schema.Key.Kind)
		}
		entries = append(entries, normalEntry{member, node})
	}
	for member, method := range members.Methods.All() {
		entries = append(entries, normalEntry{member, delta.JsonObjectOf("args", method.Args.Normal, "result", method.Result.Normal)})
	}
	return sortedDict(entries)
}

func sortedDict(entries []normalEntry) delta.JsonValue {
	slices.SortStableFunc(entries, func(a, b normalEntry) int { return compare16(a.name, b.name) })
	object := delta.NewJsonObject(len(entries))
	for _, entry := range entries {
		object.Set(entry.name, entry.value)
	}
	return object
}

// Hash64 is 16 hex characters from two 32-bit FNV-1a lanes (different offset bases and primes) over the UTF-8 bytes.
func Hash64(text string) string {
	var low uint32 = 0x811c9dc5
	var high uint32 = 0xcbf29ce4
	for _, b := range jsstring.ToUTF8(text) {
		low = (low ^ uint32(b)) * 0x01000193
		high = (high ^ uint32(b)) * 0x01000197
	}
	return fmt.Sprintf("%08x%08x", high, low)
}
