package host

import (
	"context"
	"errors"
	"math"
	"sort"
	"strings"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/store"
)

// Ports packages/chord/src/host/named-query.ts (slice 14 §3.1): what `self.queries(table, options, builders)` returns, one
// OwnQuery per name. A reader asks the provider's declaration, checks its arguments, builds the query and reads it through
// the store.

// PartnerRow is a row of a joined set as a mapping gets it: the projected columns, decoded.
type PartnerRow map[string]any

// QueriesOptions is what `self.queries` takes besides the table and the builders.
type QueriesOptions struct {
	// Map turns a row (and, for a joined query, its partner) into the item readers get; nil: the row itself.
	Map func(row store.Row, partner PartnerRow) (delta.JsonValue, error)
	// Reads are the columns of the table Map gets: only these (a change of another is no change of the item); nil: all.
	Reads []string
	// PartnerReads are the columns of a joined set Map gets; nil: all.
	PartnerReads []string
}

// QueryBuilder is a named query's builder: a pure function of the query's arguments. Args is the schema of its arguments
// for a query private to its owner (Pi's `[argsSchema, builder]`); nil for a query the contract lists (the zero Schema; Pi's plain function:
// the contract has the argument schema).
type QueryBuilder struct {
	Build func(args delta.JsonValue) *store.Query
	Args  contracts.Schema
}

// OwnQuery is a named query as its owner declared it: the table, the builder, the schema its arguments are checked by (the
// contract's when the query is listed there, its own otherwise), the columns its mapping gets and the mapping.
type OwnQuery struct {
	label      string
	Handle     *store.TableHandle
	builder    func(args delta.JsonValue) *store.Query
	projection store.Projection
	mapper     func(row store.Row, partner PartnerRow) (delta.JsonValue, error)
	// shared are its open shared reads by shape and arguments: they go with it (with the provider's attempt).
	shared *store.SharedReads
	// args is the schema of its arguments: its own (a private query), or the contract's once its member was checked.
	args   *contracts.Snapshot
	listed bool
}

var _ contracts.NamedQuery[delta.JsonValue, delta.JsonValue] = (*OwnQuery)(nil)

func newOwnQuery(owner, name string, handle *store.TableHandle, builder func(args delta.JsonValue) *store.Query, options QueriesOptions, args *contracts.Snapshot) *OwnQuery {
	return &OwnQuery{
		label:      owner + `: query "` + name + `"`,
		Handle:     handle,
		builder:    builder,
		projection: store.Projection{Reads: options.Reads, PartnerReads: options.PartnerReads},
		mapper:     options.Map,
		shared:     store.NewSharedReads(),
		args:       args,
	}
}

// Checked is whether its arguments have a schema: its own, or the contract's.
func (q *OwnQuery) Checked() bool { return q.args != nil }

// Listed is the member check's: the contract lists this query with the argument schema args; a listed query brings no
// schema of its own (declaration policy).
func (q *OwnQuery) Listed(args *contracts.Snapshot) error {
	if q.listed {
		return nil
	}
	if q.args != nil {
		return errors.New(q.label + ": the contract has its argument schema; give only the builder")
	}
	q.args = args
	q.listed = true
	return nil
}

// Page implements contracts.NamedQuery: one page, read once, not live.
func (q *OwnQuery) Page(args delta.JsonValue, limit int64, ctx context.Context, options contracts.QueryPageOptions) (contracts.QueryPage[delta.JsonValue], error) {
	return q.PageOf(args, limit, ctx, options.After)
}

// Target is what reading this query for args reads: args checked (a trust boundary), the query built and checked, and how
// a stored row of it decodes.
func (q *OwnQuery) Target(args delta.JsonValue, ctx context.Context) (store.LiveTarget, error) {
	query, err := q.build(args, ctx)
	if err != nil {
		return store.LiveTarget{}, err
	}
	// A schema without a type checks nothing: what is no strict JSON is refused here, in the walk that makes the key.
	key, err := canonicalJSONOnly(args, ctx)
	if err != nil {
		return store.LiveTarget{}, err
	}
	handle := q.Handle
	return store.LiveTarget{
		Spec:    store.QuerySpec{Query: query, Table: handle.Sql.Table, Projection: q.projection, Owner: handle},
		Sharing: &store.Sharing{Shared: q.shared, Args: key},
		Decode: func(stored store.StoredRead, decoding context.Context) (delta.JsonValue, error) {
			return q.decode(query, stored, decoding)
		},
	}, nil
}

// canonicalJSONOnly validates that value is strict JSON (rejecting NaN, Inf, non-JSON types, etc. with invalid/args)
// and returns its canonical JSON string (-0 -> 0, keys sorted in UTF-16 order).
func canonicalJSONOnly(value delta.JsonValue, ctx context.Context) (string, error) {
	if err := checkStrictJSON(value); err != nil {
		return "", err
	}
	return data.CanonicalJson(value, ctx), nil
}

func checkStrictJSON(value any) error {
	switch v := value.(type) {
	case nil, bool, string:
		return nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return data.Invalid(data.ReasonArgs, "query arguments must be JSON: non-finite number")
		}
		return nil
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return nil
	case []delta.JsonValue:
		for _, item := range v {
			if err := checkStrictJSON(item); err != nil {
				return err
			}
		}
		return nil
	case *delta.JsonObject:
		if v == nil {
			return nil
		}
		for _, k := range v.Keys() {
			if err := checkStrictJSON(v.Value(k)); err != nil {
				return err
			}
		}
		return nil
	case map[string]delta.JsonValue:
		for _, item := range v {
			if err := checkStrictJSON(item); err != nil {
				return err
			}
		}
		return nil
	default:
		return data.Invalid(data.ReasonArgs, "query arguments must be JSON")
	}
}

var _ = strings.Builder{}

// PageOf is up to limit items for args after the cursor after, and the cursor of the next page when there is one.
func (q *OwnQuery) PageOf(args delta.JsonValue, limit int64, ctx context.Context, after *string) (contracts.QueryPage[delta.JsonValue], error) {
	handle := q.Handle
	if err := handle.Owner.AssertLive(); err != nil {
		return contracts.QueryPage[delta.JsonValue]{}, err
	}
	query, err := q.build(args, ctx)
	if err != nil {
		return contracts.QueryPage[delta.JsonValue]{}, err
	}
	plan, err := store.NewReadPlan(query, handle.Sql.Table, q.projection, store.ReadRows, handle.Store.Reads)
	if err != nil {
		return contracts.QueryPage[delta.JsonValue]{}, err
	}
	page, err := store.ReadPage(handle.Store, plan, limit, after, ctx)
	if err != nil {
		return contracts.QueryPage[delta.JsonValue]{}, err
	}
	items := make([]delta.JsonValue, 0, len(page.Stored))
	for _, row := range page.Stored {
		item, err := q.decode(query, row, ctx)
		if err != nil {
			return contracts.QueryPage[delta.JsonValue]{}, err
		}
		items = append(items, item)
	}
	return contracts.QueryPage[delta.JsonValue]{Items: items, Next: page.Next}, nil
}

// build is what reading this query for args reads: args checked (a trust boundary), the query built and checked.
func (q *OwnQuery) build(args delta.JsonValue, ctx context.Context) (*store.Query, error) {
	schema := q.args
	// Declaration policy: a query the contract does not list brings its schema (`name: {Args, Build}`).
	if schema == nil {
		return nil, errors.New(q.label + ": a private query brings its argument schema")
	}
	validator, err := data.ValidatorFor(schema, ctx)
	if err != nil {
		return nil, err
	}
	if err := data.Check(validator, args, data.ReasonArgs, ctx); err != nil {
		return nil, err
	}
	// The builder is plugin code: it may throw (panic), what it returns is checked.
	var built *store.Query
	if _, err := tryPlugin(func() (any, error) { built = q.builder(args); return nil, nil }); err != nil {
		return nil, err
	}
	if built == nil || built.Table != q.Handle.Definition {
		return nil, errors.New(q.label + `: the builder returns a query of table "` + q.Handle.Definition.Name + `"`)
	}
	if err := built.Err(); err != nil {
		return nil, err
	}
	return built, nil
}

// decode is a stored row as readers get it: the row (and partner) decoded and mapped. The statement also selects what the
// store needs (the key, the order and match columns): the mapping gets only the columns Reads and PartnerReads list, so a
// column it does not declare is absent, at once and visibly.
func (q *OwnQuery) decode(query *store.Query, stored store.StoredRead, ctx context.Context) (delta.JsonValue, error) {
	reads, partnerReads := q.projection.Reads, q.projection.PartnerReads
	definition := q.Handle.Definition
	own := stored
	if reads != nil {
		own = projected(stored, reads)
	}
	// A table's rows hold its columns' values (scalars and JSON); a mapping's result is the item (its contract's).
	if q.mapper == nil {
		return store.DecodedRowJSON(definition, own, ctx)
	}
	row, err := definition.Rows.Decode(ctx, own)
	if err != nil {
		return nil, err
	}
	partner := PartnerRow{}
	if joined := query.Joined; joined != nil {
		partner, err = partnerRow(joined.Set, partnerReads, stored)
		if err != nil {
			return nil, err
		}
	}
	return q.mapper(row, partner)
}

// projected is the columns names of stored, each `json(...)` one with its version column.
func projected(stored store.StoredRead, names []string) store.StoredRead {
	row := make(store.StoredRead, len(names))
	for _, name := range names {
		row[name] = stored[name]
		if version, present := stored[store.VersionColumn(name)]; present {
			row[store.VersionColumn(name)] = version
		}
	}
	return row
}

// partnerRow is the joined set's columns names (all without) of stored (named `<set>:<column>` there), decoded.
func partnerRow(set *store.ColumnSet, names []string, stored store.StoredRead) (PartnerRow, error) {
	if names == nil {
		for _, column := range set.Columns {
			names = append(names, column.Name)
		}
	}
	row := PartnerRow{}
	for _, name := range names {
		value := stored[store.PartnerName(set.Name, name)]
		// A set's columns are scalar (`DefineColumns` refuses `json(...)`).
		if value == nil {
			continue
		}
		decoded, err := store.DecodeScalar(set.ByName[name], value)
		if err != nil {
			return nil, err
		}
		row[name] = decoded
	}
	return row, nil
}

// QueriesChangeKind is what changed for the readers of a reference's named queries (ERNDL-1290, D115).
type QueriesChangeKind string

const (
	// QueriesInstance: the reference's object has another live instance (every query reads another declaration).
	QueriesInstance QueriesChangeKind = "instance"
	// QueriesMoved: through a facade, the named queries members read another declaration (source's successor is live).
	QueriesMoved QueriesChangeKind = "moved"
	// QueriesGone: through a facade, the named queries members stopped serving (facade's attempt ended).
	QueriesGone QueriesChangeKind = "gone"
)

// QueriesChange is what changed for the readers of a reference's named queries.
type QueriesChange struct {
	Kind    QueriesChangeKind
	Members map[string]struct{}
}

// anotherInstanceChange is shared, never mutated.
var anotherInstanceChange = QueriesChange{Kind: QueriesInstance}

// ResolvedQueryKind tells where resolving a named query's path stands (ERNDL-1290, D125).
type ResolvedQueryKind string

const (
	ResolvedQueryFound   ResolvedQueryKind = "query"
	ResolvedQueryLoading ResolvedQueryKind = "loading"
	ResolvedQueryFailed  ResolvedQueryKind = "failed"
)

// ResolvedQuery is the provider's declaration, or why there is none by state (loading vs failed), never by error code.
type ResolvedQuery struct {
	Kind  ResolvedQueryKind
	Query *OwnQuery
	Err   error
}

// QueryFollower follows what a reference's named queries read: a reader's GivenQuery or a facade's forwarder.
type QueryFollower interface {
	QueriesChanged(change QueriesChange)
}

// queriesImplKind distinguishes own named queries from a re-exposed reference's queries member (a facade).
type queriesImplKind string

const (
	queriesOwn       queriesImplKind = "own"
	queriesReexposed queriesImplKind = "reexposed"
)

// queriesImplementation is what implements a `queries` member: own declarations or a re-exposed reference member.
type queriesImplementation struct {
	kind    queriesImplKind
	queries map[string]*OwnQuery
	binding *binding
	member  string
}

// ReexposeQueries wraps a reference's queries member so a facade can return it in MembersImplementation.Queries
// (ERNDL-1290). It returns a map of the reference's ReferenceQuery handles, which checkQueries recognizes as a
// re-exposed queries member when passed to MembersImplementation.Queries.
func ReexposeQueries(ref *Reference, member string) map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue] {
	if ref == nil {
		return nil
	}
	named := ref.Queries(member)
	if named == nil {
		return nil
	}
	out := make(map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue], len(named))
	for name, q := range named {
		out[name] = q
	}
	return out
}

// resolveQueries inspects value for a `queries` member implementation: either own OwnQuery declarations or a
// reference's queries member re-exposed (a facade).
func resolveQueries(value any) (*queriesImplementation, bool) {
	switch given := value.(type) {
	case map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue]:
		if given == nil {
			return nil, false
		}
		var (
			own    map[string]*OwnQuery
			reBind *binding
			reMem  string
			hasOwn bool
			hasRef bool
		)
		for name, each := range given {
			switch q := each.(type) {
			case *OwnQuery:
				if hasRef {
					return nil, false
				}
				if own == nil {
					own = make(map[string]*OwnQuery, len(given))
				}
				own[name] = q
				hasOwn = true
			case *ReferenceQuery:
				if hasOwn || q == nil {
					return nil, false
				}
				if hasRef {
					if q.binding != reBind || q.member != reMem {
						return nil, false
					}
				} else {
					reBind, reMem = q.binding, q.member
					hasRef = true
				}
			default:
				return nil, false
			}
		}
		if hasRef {
			return &queriesImplementation{kind: queriesReexposed, binding: reBind, member: reMem}, true
		}
		if own == nil {
			own = map[string]*OwnQuery{}
		}
		return &queriesImplementation{kind: queriesOwn, queries: own}, true
	case map[string]*ReferenceQuery:
		if len(given) == 0 {
			return nil, false
		}
		var reBind *binding
		var reMem string
		for _, q := range given {
			if q == nil {
				return nil, false
			}
			if reBind == nil {
				reBind, reMem = q.binding, q.member
			} else if q.binding != reBind || q.member != reMem {
				return nil, false
			}
		}
		return &queriesImplementation{kind: queriesReexposed, binding: reBind, member: reMem}, true
	default:
		return nil, false
	}
}

// ownQueryNames is the names of queries in order: a refusal names the first.
func ownQueryNames(queries map[string]*OwnQuery) []string {
	names := make([]string, 0, len(queries))
	for name := range queries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// NamedQueryHandle is a named query as readers hold it: its owner's declaration (OwnQuery), or a reference's member
// (ReferenceQuery).
type NamedQueryHandle interface {
	contracts.NamedQuery[delta.JsonValue, delta.JsonValue]
	// Label is the query in errors and reports: its name, with its member for a reference's.
	Label() string
	// Resolve reports where its path stands: the provider's declaration, loading, or failed (by state, D125).
	Resolve() ResolvedQuery
	// Provided is the provider's declaration; an error while the provider is not live (a reference's state says why).
	Provided() (*OwnQuery, error)
	// FollowQueries tells follower of changes to what its reference's named queries read, until UnfollowQueries.
	FollowQueries(follower QueryFollower)
	// UnfollowQueries stops telling follower.
	UnfollowQueries(follower QueryFollower)
	// Concerns reports whether change concerns this query.
	Concerns(change QueriesChange) bool
	// Follow calls moved whenever another instance of the provider is live, until the returned release.
	Follow(moved func()) (release func())
}

// Label implements NamedQueryHandle.
func (q *OwnQuery) Label() string { return q.label }

// Resolve implements NamedQueryHandle: itself.
func (q *OwnQuery) Resolve() ResolvedQuery { return ResolvedQuery{Kind: ResolvedQueryFound, Query: q} }

// Provided implements NamedQueryHandle: itself.
func (q *OwnQuery) Provided() (*OwnQuery, error) { return q, nil }

// FollowQueries implements NamedQueryHandle: an own query's provider never moves.
func (q *OwnQuery) FollowQueries(QueryFollower) {}

// UnfollowQueries implements NamedQueryHandle.
func (q *OwnQuery) UnfollowQueries(QueryFollower) {}

// Concerns implements NamedQueryHandle.
func (q *OwnQuery) Concerns(QueriesChange) bool { return false }

// Follow implements NamedQueryHandle: an own query's provider is the one declaring it, which never moves.
func (q *OwnQuery) Follow(func()) (release func()) { return func() {} }

// funcQueryFollower adapts a plain func() callback to QueryFollower (for NamedQueryHandle.Follow).
type funcQueryFollower struct {
	handle *ReferenceQuery
	moved  func()
}

func (f *funcQueryFollower) QueriesChanged(change QueriesChange) {
	if f.handle.Concerns(change) && change.Kind != QueriesGone {
		f.moved()
	}
}

// ReferenceQuery is a named query of a reference's `queries` member: the provider's declaration of that name, while it is
// live.
type ReferenceQuery struct {
	binding *binding
	member  string
	name    string
}

var _ NamedQueryHandle = (*ReferenceQuery)(nil)

// Label implements NamedQueryHandle: read on the host's loop, where the binding's state lives.
func (q *ReferenceQuery) Label() string {
	var label string
	q.binding.loop.Run(func() { label = q.binding.label() })
	return label + `: query "` + q.member + "." + q.name + `"`
}

// Resolve implements NamedQueryHandle: resolved on the host's loop by state.
func (q *ReferenceQuery) Resolve() ResolvedQuery {
	var resolved ResolvedQuery
	q.binding.loop.Run(func() { resolved = q.binding.resolveQuery(q.member, q.name) })
	return resolved
}

// FollowQueries implements NamedQueryHandle.
func (q *ReferenceQuery) FollowQueries(follower QueryFollower) {
	q.binding.loop.Run(func() { q.binding.followQueries(follower) })
}

// UnfollowQueries implements NamedQueryHandle.
func (q *ReferenceQuery) UnfollowQueries(follower QueryFollower) {
	q.binding.loop.Run(func() { q.binding.unfollowQueries(follower) })
}

// Concerns implements NamedQueryHandle: another instance of its object, or a change of its member.
func (q *ReferenceQuery) Concerns(change QueriesChange) bool {
	if change.Kind == QueriesInstance {
		return true
	}
	_, ok := change.Members[q.member]
	return ok
}

// Follow implements NamedQueryHandle: its binding tells of every other live instance or moved member, on the host's loop.
func (q *ReferenceQuery) Follow(moved func()) (release func()) {
	follower := &funcQueryFollower{handle: q, moved: moved}
	q.FollowQueries(follower)
	return func() { q.UnfollowQueries(follower) }
}

// Provided implements NamedQueryHandle: the provider's declaration, resolved on the host's loop as a keyed member's slot is.
func (q *ReferenceQuery) Provided() (*OwnQuery, error) {
	resolved := q.Resolve()
	if resolved.Kind == ResolvedQueryFound {
		return resolved.Query, nil
	}
	return nil, resolved.Err
}

// Page implements contracts.NamedQuery: up to limit items for args (after options.After) of the provider's query.
func (q *ReferenceQuery) Page(args delta.JsonValue, limit int64, ctx context.Context, options contracts.QueryPageOptions) (contracts.QueryPage[delta.JsonValue], error) {
	own, err := q.Provided()
	if err != nil {
		return contracts.QueryPage[delta.JsonValue]{}, err
	}
	return own.PageOf(args, limit, ctx, options.After)
}
