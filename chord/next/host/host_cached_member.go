package host

import (
	"fmt"
	"slices"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/store"
	"github.com/MichaelKinsy/PiG/chord/sqlite"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

// Ports packages/chord/src/host/cached-member.ts (ERNDL-1354, design §11 "Cached tables"):
// checking a local object's `cached` member implementation and providing reference read handles for step checks.

type resolvedCachedKind int

const (
	resolvedCachedCaches resolvedCachedKind = iota
	resolvedCachedLoading
	resolvedCachedFailed
)

// ResolvedCached is where a `cached` member stands (the serving instance's caches, or loading/failed).
type ResolvedCached struct {
	Kind   resolvedCachedKind
	Caches map[string]*store.TableCache
	Err    error
}

type ownCaches interface {
	owns(value any) (*store.TableCache, bool)
}

func checkCached(cached *contracts.NamedMap[*contracts.CachedData], own func(member string) any, owned ownCaches) (map[string]map[string]*store.TableCache, error) {
	checked := make(map[string]map[string]*store.TableCache, cached.Len())
	for member, cd := range cached.All() {
		impl := own(member)
		if _, isRef := impl.(*ReferenceCached); isRef {
			return nil, fmt.Errorf("%s: a cached member is this factory's own caches, not a reference's read handle", member)
		}
		fields, ok := impl.(map[string]*store.TableCache)
		if !ok {
			if anyMap, okAny := impl.(map[string]any); okAny {
				fields = make(map[string]*store.TableCache, len(anyMap))
				for k, v := range anyMap {
					cache, okOwn := owned.owns(v)
					if !okOwn {
						return nil, fmt.Errorf("%s.%s: a cache is what this factory's self.cache returned", member, k)
					}
					fields[k] = cache
				}
			} else {
				return nil, fmt.Errorf("%s: a cached member is an object of this factory's self.cache handles by name", member)
			}
		}
		for name := range fields {
			if !cd.Facts.Has(name) {
				return nil, fmt.Errorf("%s.%s: not a cache of the member's facts", member, name)
			}
		}
		caches := make(map[string]*store.TableCache, cd.Facts.Len())
		for name, fact := range cd.Facts.All() {
			raw, exists := fields[name]
			if !exists {
				return nil, fmt.Errorf("%s.%s: a cache is what this factory's self.cache returned", member, name)
			}
			cache, okOwn := owned.owns(raw)
			if !okOwn {
				return nil, fmt.Errorf("%s.%s: a cache is what this factory's self.cache returned", member, name)
			}
			if err := checkCachedFact(cache, fact, member+"."+name); err != nil {
				return nil, err
			}
			caches[name] = cache
		}
		checked[member] = caches
	}
	return checked, nil
}

func checkCachedFact(cache *store.TableCache, fact *contracts.FactData, what string) error {
	schema, hasSchema := cache.RowSchema()
	if !hasSchema {
		return fmt.Errorf("%s: the cache maps its rows to records without a schema: give its map a schema", what)
	}
	rowSnap, err := contracts.SnapshotSchema(schema, what)
	if err != nil {
		return err
	}
	if !data.SameJson(rowSnap.Normal, fact.Row.Normal, "") {
		gotJSON, _ := jsstring.MarshalJSON(rowSnap.Normal)
		wantJSON, _ := jsstring.MarshalJSON(fact.Row.Normal)
		return fmt.Errorf("%s: the cache's rows are %s, the facts declare %s", what, string(gotJSON), string(wantJSON))
	}
	if !slices.Equal(cache.Key, fact.Key) {
		return fmt.Errorf("%s: the cache's key is %v, the facts declare %v", what, cache.Key, fact.Key)
	}
	if !data.SameJson(cache.Forms.Where, fact.Where, "") {
		heldJSON, _ := jsstring.MarshalJSON(cache.Forms.Where)
		declJSON, _ := jsstring.MarshalJSON(fact.Where)
		return fmt.Errorf("%s: the cache holds the rows where %s, the facts declare %s", what, string(heldJSON), string(declJSON))
	}
	for _, pair := range []struct {
		kind     string
		declared map[string]delta.JsonValue
		owned    map[string]delta.JsonValue
	}{
		{"index", fact.Indexes, cache.Forms.Indexes},
		{"ordered index", fact.Ordered, cache.Forms.Ordered},
	} {
		for name, form := range pair.declared {
			its, ok := pair.owned[name]
			if !ok {
				return fmt.Errorf(`%s: the cache has no %s "%s" the facts declare`, what, pair.kind, name)
			}
			if !data.SameJson(its, form, "") {
				gotJSON, _ := jsstring.MarshalJSON(its)
				wantJSON, _ := jsstring.MarshalJSON(form)
				return fmt.Errorf(`%s: %s "%s" is %s, the facts declare %s`, what, pair.kind, name, string(gotJSON), string(wantJSON))
			}
		}
	}
	return nil
}

// ReferenceCached is a reference's `cached` member: implements store.Viewable for reading all caches
// via CheckRead.Facts(ref.Cached("facts")), or a single cache via CheckRead.Cache(ref.Cached("facts").Cache("links")).
type ReferenceCached struct {
	binding *binding
	member  string
	caches  map[string]*ReferenceCache
}

var _ store.Viewable = (*ReferenceCached)(nil)

func newReferenceCached(b *binding, member string, names []string) *ReferenceCached {
	rc := &ReferenceCached{
		binding: b,
		member:  member,
		caches:  make(map[string]*ReferenceCache, len(names)),
	}
	for _, name := range names {
		rc.caches[name] = &ReferenceCache{parent: rc, name: name}
	}
	return rc
}

// Cache returns the single-cache read handle for name, or nil if not declared in the member's facts.
func (rc *ReferenceCached) Cache(name string) *ReferenceCache {
	return rc.caches[name]
}

func (rc *ReferenceCached) resolve() (map[string]*store.TableCache, error) {
	resolved := rc.binding.resolveCached(rc.member)
	if resolved.Kind == resolvedCachedCaches {
		return resolved.Caches, nil
	}
	msg := fmt.Sprintf(`%s: cached "%s" has no live instance to read`, rc.binding.label(), rc.member)
	return nil, data.NewChordError(data.ChordErrorInit{Code: data.CodeUnavailable, Message: msg}, resolved.Err)
}

// ViewAt implements store.Viewable: returns map[string]*store.CacheView through the step's group overlay.
func (rc *ReferenceCached) ViewAt(transaction sqlite.SqliteExecutor, scope *store.CheckScope) (any, error) {
	caches, err := rc.resolve()
	if err != nil {
		return nil, err
	}
	views := make(map[string]*store.CacheView, len(caches))
	for name, cache := range caches {
		v, err := cache.ViewAt(transaction, scope)
		if err != nil {
			return nil, err
		}
		views[name] = v.(*store.CacheView)
	}
	return views, nil
}

// ReferenceCache is a single named cache handle on a ReferenceCached member.
type ReferenceCache struct {
	parent *ReferenceCached
	name   string
}

var _ store.Viewable = (*ReferenceCache)(nil)

// ViewAt implements store.Viewable: returns *store.CacheView for this named cache.
func (c *ReferenceCache) ViewAt(transaction sqlite.SqliteExecutor, scope *store.CheckScope) (any, error) {
	caches, err := c.parent.resolve()
	if err != nil {
		return nil, err
	}
	cache := caches[c.name]
	if cache == nil {
		return nil, data.Invalid(data.ReasonMember, fmt.Sprintf(`%s: no cached table "%s"`, c.parent.binding.label(), c.name))
	}
	return cache.ViewAt(transaction, scope)
}
