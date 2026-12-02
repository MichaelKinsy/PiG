package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/chord"
	chordctx "github.com/MichaelKinsy/PiG/chord/context"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/internal/parking"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/documents"
	"github.com/MichaelKinsy/PiG/chord/next/registries"
	"github.com/MichaelKinsy/PiG/chord/next/state"
	"github.com/MichaelKinsy/PiG/chord/next/store"
	chordtelemetry "github.com/MichaelKinsy/PiG/chord/next/telemetry"
	"github.com/MichaelKinsy/PiG/telemetry"
)

// Ports packages/chord/src/host/attempt.ts. Attempts (§6, §13, §14, §15): one activation of an object, a fresh
// instance each time. It is the `self` its factory declares with (handles to the object's documents and jobs, under its
// seal token); it runs the activation steps, each failing with its own kind; it takes the live object's calls and starts
// its routines and jobs; and it ends with its seal (slice 6a §1.3), the drain and the closes of its natives. A reload's
// restart drains it (decision "Reload restarts every affected object; old work finishes on old code"): its routines stop,
// it serves old work under its own contract, and it is sealed once that work settled.
//
// Async contract. `activate` returns a promise (a keyedPromise settled in a section): the steps Pi awaits are
// continuations on the host's Loop in Pi's microtask order (`await undefined` is a `Queue`, an awaited Promise a `then`),
// and each step of Pi that blocks on a store, a native or a followed runtime (`documents.load`, `prepareTables`,
// `job.load`, `native.open`, `follow.attach`) is an owned task of the loop (`awaitTask`) that settles its promise in a
// section. `call` admits the call in the caller's section and runs the handler (a blocking Go function) on an owned task;
// its result settles later. `close` blocks (the drain, the natives' closes, the job writes) and is called outside a section.
//
// `drainCalls` (the async method a reload awaits) is called in a section: it takes the list of work to wait for at each
// round, as Pi does, and returns a promise that settles in a section. `checked`
// is the promise of the first dependency check. `pinKey` blocks, outside a section.
//
// Forced Go differences.
//   - `Self`'s declarations throw in Pi outside the factory, on a repeated name, a refused claim and so on: they panic with
//     the error Pi throws, and the factory runs under tryPlugin, which returns it as the activation's `broken` cause.
//   - The factory of a local type and of a remote one are LocalFactory and RemoteFactory (`Factory<C, P>`'s two arms); they
//     return a contracts.Implementation (members by name). `Self` is one interface for the plain and the store arm:
//     `StoreSelf`'s extras are on the same attempt, and the type of the factory's `self` (Pi: by the contract's params)
//     is a type-level check: a factory of a type with params that calls them is refused at run time by the same
//     `persist needs a stable identity` check that guards its data.
//   - `HandleOf<D>` is `any` (a *documents.Singleton or a *documents.Keyed by the definition's `Keyed`); `self.derive` and
//     the other sources are `chord.Watchable[delta.JsonValue]` through Expose, which is also how any state source is an
//     implementation's state member. `self.registry` returns the registry's value source itself. Pi's generics are
//     type-level (owner class a): the value types are `any`.
//   - Pi's `Context` aborts through an AbortController's signal: the attempt's `abort` is the cancel function of its
//     `opening` context, called at once by `abandon`; contexts derived from it abort on a goroutine of their own.
//   - The attempt's running work is a slice of nativeWork (insertion order), the drain waits on them.
//   - Pi's `Work` maps (calls, routine calls, job invocations) are workSets: insertion-ordered lists of nativeWork with
//     the bookkeeping each runs once; one seal token per attempt is `token`.

// LocalFactory is a local type's factory: synchronous and declarative, run once per attempt. It returns the members of its
// contract as an Implementation (Variant empty). The type of `self` for a type with empty params is StoreSelf: assert it.
//
// It is an alias of the function type, so a function literal served as `any` is a LocalFactory for the host's type
// switch.
type LocalFactory = func(params *delta.JsonObject, self Self) (contracts.MembersImplementation, error)

// RemoteFactory is a remote type's factory: it also gets the principal in its object's identity and returns one variant,
// `{ variant, members }` as an Implementation.
//
// An alias of the function type, as LocalFactory.
type RemoteFactory = func(params *delta.JsonObject, principal data.Principal, self Self) (contracts.MembersImplementation, error)

// Self is what a factory declares with. Declarations (`State`, `Derive`, `Get`, `Registry`, `Writable`, `RetryOn`, `Open`,
// `On`, `OnLive`, `Job`) are valid only while it runs: elsewhere they panic with the error Pi throws.
type Self interface {
	RoutineDeclarations
	// State is this object's documents of definition, in memory for its life (across its attempts): a *documents.Singleton,
	// or a *documents.Keyed when the definition is keyed.
	Document(definition documents.AnyDefinition) any
	// Derive is a value computed from sources (JSON watchables and native ones: a writable, a registry value, `ref.state`)
	// by the pure, synchronous compute; always JSON.
	Derive(sources []any, compute func(values []any) (delta.JsonValue, error)) chord.Watchable[delta.JsonValue]
	// Get is a reference to another object, live once this object is, released when it ends.
	Get(typ *contracts.Contract, params *delta.JsonObject) *Reference
	// Registry is registry R's composed value as this plugin's version of R sees it: a declared dependency, as Get is (the
	// attempt parks until it has a usable value: `failed { waiting }` while it has none, woken when it has). Read Value at
	// use; once live, a later failure of the registry keeps its last good value while every contribution it was built from
	// is still in the table.
	Registry(registry registries.Registry[any, any]) *registries.RegistryValueSource
	// Writable is an in-process value this attempt sets (identity compared): a contribution, a derive source and an `On`
	// source, never a state member; its watches end with the attempt, and Set after its end returns `released`.
	Writable(initial any) state.Writable[any]
	// Events is an event source of this attempt (decision "Events: fire-and-forget members"), implementing an event member
	// (Implementation.Events): Emit delivers a JSON value once to each reference bound to the object before it, at the
	// event flush (a microtask), after the state published before it; never kept, never folded, dropped for a holder that
	// cannot keep up. Emits are no transaction work (`Tx(...)`, then Emit); after the attempt's seal Emit returns
	// `released`.
	Events() contracts.EventSource[delta.JsonValue]
	// RetryOn declares wake signals: a new value of any of sources (registry values; constants never change) retries this
	// object while it is failed, as `ref.retry()` does, and once more at once if its current activation fails. Followed from
	// the factory's return until the next attempt's declaration or the object's end; failures wake nothing.
	RetryOn(sources ...any)
	// Open is a native, opened during activation after the references are live and the earlier natives are open, and closed
	// in reverse when the attempt ends. open gets a context aborted when the attempt is abandoned; close one aborted at the
	// close timeout. Return `data.Broken(err)` from open when retrying is pointless.
	Open(
		open func(ctx context.Context) (any, error),
		closer func(value any, reason NativeCloseReason, ctx context.Context) error,
		options ...NativeOptions,
	) Native[any]
	// Tx runs fn as one transaction of this object (§9).
	Tx(fn func(tx documents.Tx) (any, error), ctx context.Context) (any, error)
	// Follow is a source following another runtime's synchronous observer (Durable's views, slice 6b §3): attach runs
	// during activation once the natives opened (an error or no attachment fails the activation `transient`), and the
	// observer is detached when the attempt ends. Its runtime failing fails this object `transient`; its `ended` is final,
	// the source keeping its last value. A state member, a derive source, an `On` source. A method handler that waits for the
	// followed runtime calls chordctx.Suspend first (see FollowObserver).
	Follow(attach FollowAttach[delta.JsonValue]) chord.Watchable[delta.JsonValue]
	// FollowOver is a followed source over a changing source (ERNDL-1191): attach runs for each non-nil value of over
	// (a registry value or a writable).
	FollowOver(over any, attach FollowOverAttach[any, delta.JsonValue]) chord.Watchable[delta.JsonValue]
	// LiveQuery is a named query read live (slice 14 §3): the first `first` rows of query for args, and whether a further row
	// exists, as a JSON watchable `{ rows, more }`. args is a JSON value or a watchable of it: the member shows the previous
	// rows until the read for the new arguments has run. Opened once this object's dependencies are live; a commit that can
	// change its rows runs it again in its step. Another object's query is read through its reference
	// (`self.Get(Store, {}).Queries(member)[name]`), the owner's own through what `Queries` returned.
	LiveQuery(query contracts.NamedQuery[delta.JsonValue, delta.JsonValue], args any, first int64) chord.Watchable[delta.JsonValue]
	// Count is the exact number of rows of a named query for args, live (slice 14 §3.1). Expensive, know what you are doing:
	// every run reads every matching row, nothing caps it, and it runs again on every write to its tables except an `update`
	// that assigns none of its condition's columns. Count what a key or an index bounds.
	Count(query contracts.NamedQuery[delta.JsonValue, delta.JsonValue], args any) chord.Watchable[delta.JsonValue]
	// List is a list a screen loads more of (slice 14 §4): the rows of a named query in pages of options.First between fixed
	// bookmarks, so loaded rows stay live, `More` sends only the new rows, and a row that moves leaves no gap and no
	// duplicate. name is the list's within this object: its bookmarks survive a reload by it. One source; its arguments may
	// be a watchable of them.
	List(name string, sources []ListSource, options ...ListOptions) *ListHandle
	// ListOrdered is a list over a reference's ordered member (ERNDL-1317): rows from the start of its order through the
	// list's end, read from its provider's rows in memory. Refuses this object's own self.Ordered source.
	ListOrdered(name string, rows OrderedRows, options ...ListOptions) *ListHandle
	// Ordered is the implementation of an ordered member (ERNDL-1317): another runtime's rows in the member's order,
	// attached only while a list reads it.
	Ordered(attach FollowAttach[[]delta.JsonValue], options ...OrderedSourceOptions) *OrderedSource
	// OrderedOver is an ordered member over a changing writable input (ERNDL-1399).
	OrderedOver(over any, attach OrderedOverAttach, options ...OrderedSourceOptions) *OrderedSource
	// Job is this object's job definition (§15), once per job name: Run runs each started run outside transactions, Finish
	// records its outcome in one. Starts are taken once the object is live.
	Job(definition *JobDefinition, implementation JobImplementation) JobHandle
}

// StoreSelf is what the factory of a `local` type with empty params declares with: one object per host and type, so its
// data may persist (P3).
type StoreSelf interface {
	Self
	// Table is this object's table definition in the host's store, once per table name.
	Table(definition *store.TableDefinition) store.Table
	// Cache declares a synchronous in-memory cache of a table this factory declared (ERNDL-1354).
	Cache(table store.Table, spec store.CacheSpec) *store.TableCache
	// SubscribeCommit calls listener once per adopted commit that changed any of this object's caches (ERNDL-1389).
	SubscribeCommit(listener store.CommitListener)
	// Query is a live query (decision "Live queries over an object's own tables"): the rows of q (at most limit, in its
	// order) over table, a table this factory declared, as a JSON watchable (a state member, a derive source). Run before
	// the object goes live, and again in the commit step of every commit of this object that writes table (one query per
	// such commit, bounded by limit; not for tables written hundreds of times a second). A limit is required
	// (`invalid/args`).
	Query(table store.Table, q *store.Query, limit int64) chord.Watchable[delta.JsonValue]
	// Queries is named queries over table, a table this factory declared (slice 14 §3.1): one per entry of builders, each a
	// pure function of its arguments returning a query of the table. What it returns implements a `queries` member of the
	// contract (Implementation.Members.Queries: the queries listed there; the others are private to this object and bring
	// their argument schema). options.Map turns a row (and a joined query's partner) into the item readers get, from the
	// columns Reads (and PartnerReads) list: a change of another column is no change of the item.
	Queries(table store.Table, options QueriesOptions, builders map[string]QueryBuilder) map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue]
	// Contribute contributes value to registry R from the moment this object is live until it ends, fails or restarts (R21:
	// a host-lifetime object): a plain value, or a Chord watchable of one (followed: its change recomposes). At most one
	// per registry.
	Contribute(registry registries.Registry[any, any], value any)
}

// notLive is the error of an object, or a getter, that waited ms without the object going live.
func notLive(label string, ms time.Duration) *data.ChordError {
	return data.NewChordError(data.ChordErrorInit{
		Code:    data.CodeUnavailable,
		Message: label + ": did not become live within " + strconv.FormatInt(ms.Milliseconds(), 10) + " ms",
	}, nil)
}

// activationKind is how an attempt's activation ended.
type activationKind uint8

const (
	// activationLive: the attempt is live.
	activationLive activationKind = iota
	// activationFailed: it failed with cause.
	activationFailed
	// activationEnded: it was abandoned because its object ended, with err.
	activationEnded
)

type demandWait struct {
	dropped *keyedPromise[struct{}]
	current bool
}

// activation is how an attempt's activation ended; only the fields of its kind are set. Pi's `NotLive` is an activation
// of kind failed or ended.
type activation struct {
	kind  activationKind
	cause data.FailureCause
	err   *data.ChordError
}

// registryDeclarations are an attempt's registry reads, contributions and wake signals, and its writables (slice 8).
type registryDeclarations struct {
	// reads release its registry reads (with its references): a read keeps an older version's mapping.
	reads []func()
	// retrySources are its wake signals (`self.retryOn`), handed to its object right after the factory.
	retrySources []retrySourceType
	// writables are its writables, whose watches end with it.
	writables []interface{ Detach(err error) }
	// declared are its contributions as declared, resolved during activation into contributions.
	declared      []declaredContribution
	contributions []*registries.RegistryContribution
}

type declaredContribution struct {
	registry registries.Registry[any, any]
	value    any
}

// declaredReference is a reference this attempt declared with `self.get` (params checked), bound during activation.
type declaredReference struct {
	binding  *binding
	contract *contracts.Contract
	params   checkedParams
}

// declaredTable is a table this attempt declared, by SQL name.
type declaredTable struct {
	handle *store.TableHandle
	name   string
	sql    string
}

// runningWork is a handler, routine call or job run in the drain, with its bookkeeping.
type runningWork struct {
	work    *nativeWork
	cleanup func()
}

// workSet is running work of one kind (calls, routine calls, job invocations), in the order it was admitted, with the
// bookkeeping each runs once (Pi's `Work`).
type workSet struct{ list []*runningWork }

// works are the pieces of work in the set, as the drain waits on them.
func (w *workSet) works() []*nativeWork {
	if w == nil {
		return nil
	}
	works := make([]*nativeWork, 0, len(w.list))
	for _, each := range w.list {
		works = append(works, each.work)
	}
	return works
}

// cleanUp runs the bookkeeping of the work still in w (stuck past the drain) and forgets it.
func cleanUp(w *workSet) {
	if w == nil {
		return
	}
	stuck := w.list
	w.list = nil
	for _, each := range stuck {
		if each.cleanup != nil {
			each.cleanup()
		}
	}
}

// routineRun is its routines once started: aborted when they stop (its seal, a reload's handover or restart), and their
// running calls.
type routineRun struct {
	ctx   context.Context
	abort func(cause error)
	calls *workSet
}

// reloaded is what a reload did to an attempt: `started` (a reload started it), `callsDrained` (a restart drains its calls:
// old work runs on it until its seal, and its end's drain does not wait for them again), `routinesStopped` (its routines
// stopped, and do not start late).
type reloaded struct{ started, callsDrained, routinesStopped bool }

// firstCheck is its first dependency check, for a reload (its report, a swap's handover): waited for by someone (waiting),
// or done (done) with why it parked (cause; nil: it did not). Made by the first who asks or by the check.
type firstCheck struct {
	done    bool
	waiting *keyedPromise[*data.FailureCause]
	cause   *data.FailureCause
}

// pinnedKey is a key of a keyed member pinned on one instance, loaded: its source (mapped when older), and the release
// (once).
type pinnedKey struct {
	source  state.DeriveSource
	release func()
}

// attempt is one attempt of an object. Activation: factory, documents hydrated (the object's slots), references bound, then
// parked until every dependency is live (no timer: the deadline paused), then its own steps: natives opened one after
// another, followed sources attached, members checked, derives computed; bounded by the host's `readyTimeout`. Ending:
// sealed at once (calls aborted, its transactions refused and the one holding the line discarded, its job invocations cut
// off), then the drain, the closes in reverse, derives detached; its object releases its references. Documents and job runs
// stay on the object.
type attempt struct {
	// decision is an admitted type's decision, from its `admit` until its object releases it (`releaseAdmission`); allowed is
	// what its admission allowed, followedVerdict what it follows (the last verdict it read, by identity). Pi's `#decision`,
	// `#admitted` and `#followed`.
	decision        *Decision
	allowed         *verdict
	followedVerdict *verdict
	// trace is what its activation span links to and its number; activation its current `chord.activate` span (nil when
	// the host records nothing); parkedAt when it parked, for the park's duration.
	trace      attemptTrace
	activation *chordtelemetry.OpenSpan
	parkedAt   time.Time

	object *chordObject
	// served is the type its object was served as when it was made: its provider's `accepts` map its older consumers.
	served *served
	// adapted are its shared mappings for the consumers of older versions (Q10), by version, in the order they were made.
	adapted []*adaptedMembers
	// ctx is the object's context: the natives' closes run under it.
	ctx context.Context
	// abort aborts opening when the attempt is abandoned or ends: openers, activation's waits and calls run under it.
	abort func(cause error)
	// opening is the object's context under this attempt's signal.
	opening context.Context
	// opener is opening carrying its object (`openingKey`): the context its natives open under.
	opener context.Context
	// token is the seal token its handles and transactions carry (the seal fence).
	token *documents.SealToken
	// routineRun is its routines once they started (most attempts have none); nil is Pi's undefined.
	routineRun *routineRun
	// declared are the documents it declared, in declaration order ("declared twice" is per attempt).
	declared      []documents.AnyDefinition
	declaredNames map[string]struct{}
	// pins are its factory's `at(key)` pins: the object holds them from its factory's return to the next one's (rule 6).
	pins      []func()
	declaring bool
	// isLive: it went live: its derives' failures are reported from then on (`derive_failed`).
	isLive bool
	// members are the checked implementation, once activation checked them.
	members *members
	// current holds the attempt's exposed current methods and state members for method replacements (ERNDL-1358),
	// populated only when the served provider has at least one method replacement.
	current contracts.ReplacementMembers
	// facade is what this attempt follows of references it re-exposes named queries through (ERNDL-1290, D115).
	facade  *queryFacade
	derives []*state.Derive
	// follows are its followed sources, attached in declaration order after the natives.
	follows          []*followSource
	followWaitingFor string
	routines         routines
	jobs             []*job
	jobNames         map[string]struct{}
	// tables are the tables it declared, by name.
	tables     []declaredTable
	tableNames map[string]struct{}
	caches     *attemptCaches
	commits    *store.CommitFeed
	// queries are its own live queries, run at activation (after the tables are prepared; with followed members at its
	// reader step, and then only while followed, ERNDL-1242), detached at its end.
	queries []*ownLiveQuery
	// readers are its readers of named queries (`LiveQuery`, `Count`, `List`), opened once its dependencies are live.
	readers []*reader
	// demandWait is set while the reader step waits on followed reads/queries and ended when holders drop demand.
	demandWait *demandWait
	// lifeFollows are the plain state members and non-followed-only readers followed for this attempt's life (ERNDL-1242).
	lifeFollows []state.SourceHandle
	// demanded are the followed members currently demanded by this object's holders.
	demanded map[string]state.SourceHandle
	// listed are the names of the lists its factory declared: one list per name.
	listed map[string]struct{}
	// readerWake follows a reader this attempt is parked on: its next adoption (a good run heals it) checks again.
	readerWake *readerWake
	// references are those this attempt declared with `self.get`.
	references []declaredReference
	// dependencies are its dependencies (`self.get` references and `self.registry` values) in declaration order: the parked
	// cause and `parked_long` name the first that blocks. Made by the first; let go after the dependency check (a live
	// attempt keeps none).
	dependencies []dependency
	natives      []nativeSlot
	// running are running calls' handlers, routine calls and job runs, each with its bookkeeping (call counts, `ctx.get`
	// references): an ending attempt waits for them (the drain); the bookkeeping runs once, when its work settles or at
	// teardown for work stuck past the drain (decision "The seal fence" (4)). One list and one reaction per piece of work.
	running workSet
	// runs are its running job invocations, as running: the drain at its end waits for them; a swap does not (they finish
	// on their old code, slice 7b §8). Made by the first.
	runs *workSet
	// abandoned is what activation returns once the attempt was abandoned: a timeout, a cycle through its object, or its
	// end; nil is Pi's undefined.
	abandoned *activation
	// parked are its dependencies while it is parked on them (the dependency check).
	parked    []dependency
	isParking bool
	// moved: a dependency changed since the last check: the parked attempt checks again (one check per batch of changes).
	moved bool
	// changed is what a parked attempt waiting for a change waits on; resolved after the change's batch.
	changed *keyedPromise[struct{}]
	// endedEarly is a followed source's end while this attempt activated: it fails as it goes live (if its activation
	// returned).
	endedEarly *data.ChordError
	// registry are its registry reads, contributions, wake signals and writables, made by the first: most attempts have none.
	registry *registryDeclarations
	// sourceOwner is what its own event sources check (its seal) and count with, made by the first `self.events()`.
	sourceOwner    *eventSourceOwner
	orderedSources []*OrderedSource
	// sources are its own event sources, detached at its end; made by the first.
	sources []*ownEventSource
	// check is its first dependency check; nil is Pi's undefined.
	check *firstCheck
	// reloaded is what a reload did to it, made by the first such step (most attempts never meet one).
	reloaded *reloaded
}

var (
	_ StoreSelf                        = (*attempt)(nil)
	_ documents.KeyDeclarer            = (*attempt)(nil)
	_ registries.RegistryWaiter        = (*attempt)(nil)
	_ store.TableOwner                 = (*attemptTableOwner)(nil)
	_ chord.Watchable[delta.JsonValue] = (*exposedWatchable)(nil)
)

func newAttempt(object *chordObject, ctx context.Context) *attempt {
	opening, abort := chordctx.WithCancel(ctx)
	// Its opener's calls are known as its object's: their gate waits are the object's edges for reload cycles. A separate
	// context: the abort order of `opening` is read through its own type (chordctx.AbortOrder), which a value wrapper hides.
	a := &attempt{
		object: object, served: object.served, ctx: ctx, abort: abort, opening: opening, opener: chordctx.WithValue(opening, openingKey, object),
		token:         documents.NewSealToken(),
		declaredNames: map[string]struct{}{}, jobNames: map[string]struct{}{}, tableNames: map[string]struct{}{},
		listed: map[string]struct{}{},
	}
	a.readerWake = &readerWake{attempt: a}
	return a
}

func (a *attempt) loop() sectionLoop { return a.object.host.loop() }

// declarationError is the Error Pi's declaration throws.
func declarationError(format string, args ...any) error { return fmt.Errorf(format, args...) }

// State implements Self.
func (a *attempt) Document(definition documents.AnyDefinition) any {
	a.assertDeclaring("document")
	what := `document "` + definition.Name + `"`
	if _, twice := a.declaredNames[definition.Name]; twice {
		panic(declarationError("%s: %s is declared twice", a.object.text, what))
	}
	if definition.Persist {
		a.assertPersistable(what)
		a.mustClaim(a.object.claimDocuments("chord"))
	}
	handle, err := a.object.documents.Declare(definition, a.token, a)
	if err != nil {
		panic(err)
	}
	a.declaredNames[definition.Name] = struct{}{}
	a.declared = append(a.declared, definition)
	return handle
}

// At is `handle.at(key)`: pins key of slot while this attempt's factory's pins are held, and returns its source.
func (a *attempt) At(slot *documents.KeyedSlot, key string) (*documents.KeySource, error) {
	a.assertDeclaring("document(...).at")
	release, err := slot.Pin(key, a.opening)
	if err != nil {
		return nil, err
	}
	a.pins = append(a.pins, release)
	return slot.KeySourceOf(key), nil
}

// Table implements StoreSelf.
func (a *attempt) Table(definition *store.TableDefinition) store.Table {
	a.assertDeclaring("table")
	object := a.object
	chordStore := a.assertPersistable(`table "` + definition.Name + `"`)
	if _, twice := a.tableNames[definition.Name]; twice {
		panic(declarationError(`%s: table "%s" is declared twice`, object.text, definition.Name))
	}
	exposers := make([]store.Exposer, 0, len(a.tables))
	for _, declared := range a.tables {
		exposers = append(exposers, store.Exposer{Name: declared.name, Exposes: declared.handle.Definition.Exposes})
	}
	if err := store.CheckExposedOnce(store.Exposer{Name: definition.Name, Exposes: definition.Exposes}, exposers, object.text); err != nil {
		panic(err)
	}
	sqlName := store.TableSqlName(object.served.contract.Name, definition.Name)
	a.mustClaim(object.claimTable(sqlName))
	handle := store.NewTableHandle(definition, sqlName, chordStore, &attemptTableOwner{attempt: a})
	a.tableNames[definition.Name] = struct{}{}
	a.tables = append(a.tables, declaredTable{handle: handle, name: definition.Name, sql: sqlName})
	return handle
}

// Cache implements StoreSelf (ERNDL-1354): declares an in-memory cache over a table declared by this factory.
func (a *attempt) Cache(given store.Table, spec store.CacheSpec) *store.TableCache {
	a.assertDeclaring("cache")
	label := a.object.text
	handle, ok := given.(*store.TableHandle)
	if !ok || handle == nil {
		panic(undeclaredTable(label, "cache"))
	}
	found := false
	for _, each := range a.tables {
		if each.handle == handle {
			found = true
			break
		}
	}
	if !found {
		panic(undeclaredTable(label, "cache"))
	}
	if a.caches == nil {
		a.caches = newAttemptCaches(handle.Store, a.commitFeed())
	}
	cache, err := a.caches.declare(handle.Definition, handle.Sql.Table, spec, label)
	if err != nil {
		panic(err)
	}
	return cache
}

// SubscribeCommit implements StoreSelf (ERNDL-1389).
func (a *attempt) SubscribeCommit(listener store.CommitListener) {
	a.assertDeclaring("subscribeCommit")
	a.commitFeed().Listen(listener)
}

func (a *attempt) commitFeed() *store.CommitFeed {
	if a.commits == nil {
		a.commits = store.NewCommitFeed()
	}
	return a.commits
}

// attemptTableOwner is the attempt as the owner of its table handles.
type attemptTableOwner struct{ attempt *attempt }

// Label names the object in messages.
func (o *attemptTableOwner) Label() string { return o.attempt.object.text }

// Scope is the object's documents: a transaction of another object refuses the handle.
func (o *attemptTableOwner) Scope() any { return o.attempt.object.documents }

// AssertLive returns `released` once the object ended. Table reads call it from a handler's goroutine, outside the host's
// sections, where the object's end (a section) may write the state it reads: it takes a section of its own (Go form of
// Pi's single thread; Run is inline when the caller is in one).
func (o *attemptTableOwner) AssertLive() error {
	var err error
	o.attempt.object.documents.Do(func() { err = o.attempt.object.documents.AssertLive() })
	return err
}

// Fail fails the object `broken` with a row the code cannot read.
func (o *attemptTableOwner) Fail(err *data.ChordError) {
	o.attempt.object.failLive(o.attempt, liveFailure{kind: data.FailureBroken, err: err})
}

// ownQuery is one of an attempt's own live queries (`self.query`) and what it reads.
// attemptQueryOwner is the attempt's object as the owner of a live query: failures after its activation are reported.
type attemptQueryOwner struct {
	attempt *attempt
	// query is what `query_failed` names: the table's name for `self.query`.
	query string
}

// Label names the object in messages.
func (o *attemptQueryOwner) Label() string { return o.attempt.object.text }

// Report reports a run's failure as `query_failed`.
func (o *attemptQueryOwner) Report(err error) {
	o.attempt.object.host.report(HostError{Kind: ErrQueryFailed, Object: o.attempt.object.text, Query: o.query, Error: err})
}

// Query implements StoreSelf: a live query is run before the object goes live (after its tables are prepared), again in
// the commit step of every commit of the object that writes its table, and detached when its attempt ends.
func (a *attempt) Query(given store.Table, q *store.Query, limit int64) chord.Watchable[delta.JsonValue] {
	a.assertDeclaring("query")
	object := a.object
	// Plugin code may pass any table: only a handle this attempt declared is taken (its object's own table).
	table := a.declaredHandle(given)
	if table == nil {
		panic(undeclaredTable(object.text, "query"))
	}
	if err := store.CheckLiveQuery(table.Definition, q, limit, object.text); err != nil {
		panic(err)
	}
	definition := table.Definition
	// The owner's window: its value the rows themselves.
	owner := &attemptQueryOwner{attempt: a, query: definition.Name}
	live := store.NewLiveQuery(store.ReadSite{Store: table.Store, Batch: object.host.batch}, owner, store.LiveShape{
		Kind: "rows",
		// Checked above: a positive integer.
		Range:   store.Range{Limit: int(limit)},
		Present: func(rows []delta.JsonValue, _ bool) delta.JsonValue { return rows },
	})
	target := store.LiveTarget{
		// The query is of `table`'s (checked above); every column of the row is read.
		Spec: store.QuerySpec{Query: q, Table: table.Sql.Table, Projection: store.Projection{}, Owner: table},
		// A table's rows hold its columns' values: scalars and JSON.
		Decode: func(stored store.StoredRead, ctx context.Context) (delta.JsonValue, error) {
			return store.DecodedRowJSON(definition, stored, ctx)
		},
	}
	spawn := func(task func()) { goTask(a.loop(), task, task) }
	a.queries = append(a.queries, newOwnLiveQuery(live, target, owner, spawn))
	return Expose(live)
}

// declaredHandle is given as a handle this attempt declared (its object's own table); nil for any other table.
func (a *attempt) declaredHandle(given store.Table) *store.TableHandle {
	table, _ := given.(*store.TableHandle)
	for _, each := range a.tables {
		if table != nil && each.handle == table {
			return table
		}
	}
	return nil
}

// Queries implements StoreSelf: one OwnQuery per builder, the member check's to take.
func (a *attempt) Queries(given store.Table, options QueriesOptions, builders map[string]QueryBuilder) map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue] {
	a.assertDeclaring("queries")
	label := a.object.text
	// Plugin code may pass any table: only a handle this attempt declared is taken (its object's own table).
	handle := a.declaredHandle(given)
	if handle == nil {
		panic(undeclaredTable(label, "queries"))
	}
	checked, err := namedBuilders(label, builders)
	if err != nil {
		panic(err)
	}
	named := make(map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue], len(checked))
	for _, each := range checked {
		named[each.name] = newOwnQuery(label, each.name, handle, each.builder, options, each.args)
	}
	return named
}

// LiveQuery implements Self.
func (a *attempt) LiveQuery(query contracts.NamedQuery[delta.JsonValue, delta.JsonValue], args any, first int64) chord.Watchable[delta.JsonValue] {
	a.assertDeclaring("liveQuery")
	at := a.readerSite()
	reader, live, err := rowsReader(at, query, args, first)
	if err != nil {
		panic(err)
	}
	a.readers = append(a.readers, reader)
	// Its value is what `Present` builds from the query's items.
	return Expose(live)
}

// Count implements Self.
func (a *attempt) Count(query contracts.NamedQuery[delta.JsonValue, delta.JsonValue], args any) chord.Watchable[delta.JsonValue] {
	a.assertDeclaring("count")
	reader, live, err := liveReader(a.readerSite(), "count", query, args, store.LiveShape{Kind: "count"})
	if err != nil {
		panic(err)
	}
	a.readers = append(a.readers, reader)
	// A count's value is its number.
	return Expose(live)
}

// List implements Self.
func (a *attempt) List(name string, sources []ListSource, options ...ListOptions) *ListHandle {
	a.assertDeclaring("list")
	at := a.readerSite()
	pages, err := pagesOf(at.Label, options)
	if err != nil {
		panic(err)
	}
	source, err := oneSource(at.Label, sources)
	if err != nil {
		panic(err)
	}
	// Checked last: a list refused for another reason does not take its name.
	if err := listName(at.Label, name, a.listed); err != nil {
		panic(err)
	}
	reader, list, err := listReader(at, name, source, pages, a.object.listMemory(name), func() bool { return !a.token.Sealed() })
	if err != nil {
		panic(err)
	}
	a.readers = append(a.readers, reader)
	// Its value is `{ rows, moreAfter }` of the query's items.
	h := &ListHandle{value: Expose(list), list: list}
	if !pages.Whole {
		h.more = list.more
	}
	return h
}

// ListOrdered implements Self (ERNDL-1317).
func (a *attempt) ListOrdered(name string, rows OrderedRows, options ...ListOptions) *ListHandle {
	a.assertDeclaring("list")
	host := a.object.host
	label := a.object.text
	pages, err := pagesOf(label, options)
	if err != nil {
		panic(err)
	}
	member, ok := rows.(*ReferenceOrdered)
	if !ok || member == nil {
		if _, isOwn := rows.(*OrderedSource); isOwn {
			panic(ownOrderedRefused(label))
		}
		panic(declarationError("%s: self.list: a reference's ordered member, or one source, [[namedQuery, args]]", label))
	}
	if err := listName(label, name, a.listed); err != nil {
		panic(err)
	}
	spawn := func(task func()) { goTask(a.loop(), task, task) }
	site := orderedSiteOf(host, label, a.dependencyMoved, spawn)
	reader, ol := orderedListReader(site, name, member, pages, a.object.listMemory(name), func() bool { return !a.token.Sealed() })
	a.readers = append(a.readers, reader)
	h := &ListHandle{value: Expose(ol)}
	if !pages.Whole {
		h.more = ol.more
	}
	return h
}

// Ordered implements Self (ERNDL-1317).
func (a *attempt) Ordered(attach FollowAttach[[]delta.JsonValue], options ...OrderedSourceOptions) *OrderedSource {
	a.assertDeclaring("ordered")
	host := a.object.host
	label := a.object.text
	liveCtx := chordctx.WithAbortSignal(a.ctx, a.opening)
	var project OrderedProjection
	if len(options) > 0 {
		project = options[0].Project
	}
	source := newOrderedSource(attach, orderedOwner{
		label:   label,
		ctx:     liveCtx,
		loop:    host.loop(),
		metrics: host.telemetry.Metrics(),
		batch:   host.batch,
		report:  func(err error) { host.report(HostError{Kind: ErrFollowFailed, Object: label, Error: err}) },
	}, project)
	a.orderedSources = append(a.orderedSources, source)
	return source
}

// OrderedOver implements Self (ERNDL-1399).
func (a *attempt) OrderedOver(over any, attach OrderedOverAttach, options ...OrderedSourceOptions) *OrderedSource {
	a.assertDeclaring("ordered")
	host := a.object.host
	label := a.object.text
	writable, ok := over.(*state.WritableSource[any])
	if !ok || writable == nil {
		panic(notWritableOrdered(label))
	}
	var project OrderedProjection
	if len(options) > 0 {
		project = options[0].Project
	}
	liveCtx := chordctx.WithAbortSignal(a.ctx, a.opening)
	source := newOrderedSourceOver(writable, attach, orderedOwner{
		label:   label,
		ctx:     liveCtx,
		loop:    host.loop(),
		metrics: host.telemetry.Metrics(),
		batch:   host.batch,
		report:  func(err error) { host.report(HostError{Kind: ErrFollowFailed, Object: label, Error: err}) },
	}, project)
	a.orderedSources = append(a.orderedSources, source)
	return source
}

// readerSite is where this attempt's readers live. A reader's drain is `void this.#reading.read(...)` (query-reader.ts:123): a
// chain of awaits of store reads, so it is a task the loop counts (goTask), which a test's join waits for.
func (a *attempt) readerSite() ReaderSite {
	object := a.object
	spawn := func(task func()) { goTask(a.loop(), task, task) }
	at, err := readerSite(object.host, object.text, a.dependencyMoved, spawn)
	if err != nil {
		panic(err)
	}
	return at
}

// readerWake is the attempt as a dependent of the readers it is parked on.
type readerWake struct{ attempt *attempt }

// Invalidate implements state.Dependent: a reader's source changed; the parked attempt checks again.
func (w *readerWake) Invalidate() { w.attempt.dependencyMoved() }

// SourceRetired implements state.Dependent: a retired source changes nothing here.
func (*readerWake) SourceRetired(map[state.Dependent]struct{}) {}

// Derive implements Self.
func (a *attempt) Derive(sources []any, compute func(values []any) (delta.JsonValue, error)) chord.Watchable[delta.JsonValue] {
	a.assertDeclaring("derive")
	unwrapped := make([]any, len(sources))
	for index, source := range sources {
		unwrapped[index] = unwrapMember(source)
	}
	derive := state.NewDerive(unwrapped, compute, a.object.host.batch)
	a.derives = append(a.derives, derive)
	return Expose(derive)
}

// Get implements Self.
func (a *attempt) Get(typ *contracts.Contract, params *delta.JsonObject) *Reference {
	a.assertDeclaring("get")
	host := a.object.host
	checked, err := checkParams(typ, params, a.opening)
	if err != nil {
		panic(err)
	}
	bound, err := host.reference(typ, a.object, a.caller(), GetOptions{})
	if err != nil {
		panic(err)
	}
	a.references = append(a.references, declaredReference{binding: bound, contract: typ, params: checked})
	a.dependencies = append(a.dependencies, dependency{kind: dependencyReference, binding: bound})
	return bound.reference
}

// Registry implements Self.
func (a *attempt) Registry(registry registries.Registry[any, any]) *registries.RegistryValueSource {
	a.assertDeclaring("registry")
	value := a.object.host.registryRecord(registry.Name).Value(registry.Version)
	a.dependencies = append(a.dependencies, dependency{kind: dependencyRegistry, value: value})
	return value
}

// Writable implements Self.
func (a *attempt) Writable(initial any) state.Writable[any] {
	a.assertDeclaring("writable")
	writable := state.NewWritableSource[any](initial, &attemptWritableOwner{attempt: a}, a.object.host.batch)
	declarations := a.declarations()
	declarations.writables = append(declarations.writables, writable)
	return writable
}

// Events implements Self.
func (a *attempt) Events() contracts.EventSource[delta.JsonValue] {
	a.assertDeclaring("events")
	object := a.object
	if a.sourceOwner == nil {
		a.sourceOwner = &eventSourceOwner{
			events: object.host.eventFlow,
			sealed: func() error {
				if a.token.Sealed() {
					return object.ended()
				}
				return nil
			},
		}
	}
	source := newOwnEventSource(a.sourceOwner)
	a.sources = append(a.sources, source)
	// Its values are JSON the object emits, never validated (as state).
	return source
}

// attemptWritableOwner is the attempt as the owner of its writables: the object's context, and usable until it is sealed.
type attemptWritableOwner struct{ attempt *attempt }

func (o *attemptWritableOwner) Context() context.Context { return o.attempt.ctx }

// InSection reports whether the caller runs in a section of the host's loop.
func (o *attemptWritableOwner) InSection() bool { return o.attempt.object.host.batch.InSection() }

// Do runs work as one section of the host's loop (nested when the caller is in one).
func (o *attemptWritableOwner) Do(work func()) { o.attempt.object.host.enter(work) }

func (o *attemptWritableOwner) AssertUsable() error {
	if o.attempt.token.Sealed() {
		return o.attempt.object.ended()
	}
	return nil
}

// RetryOn implements Self.
func (a *attempt) RetryOn(sources ...any) {
	a.assertDeclaring("retryOn")
	declarations := a.declarations()
	for _, source := range sources {
		wake, err := retrySource(unwrapMember(source), a.object.text)
		if err != nil {
			panic(err)
		}
		declarations.retrySources = append(declarations.retrySources, wake)
	}
}

// Contribute implements StoreSelf.
func (a *attempt) Contribute(registry registries.Registry[any, any], value any) {
	a.assertDeclaring("contribute")
	object := a.object
	// R21: the types allow it only to host-lifetime objects; plugin code is bundled without type checks.
	if object.served.kind != servedLocal || !object.served.hostLifetime {
		panic(declarationError("%s: self.contribute is valid only in a local type with empty params", object.text))
	}
	declarations := a.declarations()
	for _, each := range declarations.declared {
		if each.registry.Name == registry.Name {
			panic(declarationError("%s: registry %s is contributed to twice", object.text, registry.Name))
		}
	}
	value = unwrapMember(value)
	declarations.declared = append(declarations.declared, declaredContribution{registry: registry, value: value})
}

// Open implements Self.
func (a *attempt) Open(
	open func(ctx context.Context) (any, error),
	closer func(value any, reason NativeCloseReason, ctx context.Context) error,
	options ...NativeOptions,
) Native[any] {
	a.assertDeclaring("open")
	host := a.object.host
	closeTimeout := host.timeouts.close
	if len(options) > 0 && options[0].CloseTimeout != nil {
		closeTimeout = *options[0].CloseTimeout
	}
	owner := nativeOwner{
		object: a.object.text, position: len(a.natives) + 1, context: a.ctx, report: host.report, loop: host.loop(),
		typ: a.served.contract.Name, hostKey: host.spanHost, telemetry: host.telemetry,
	}
	native := newNativeHandle[any](open, closer, closeTimeout, owner)
	a.natives = append(a.natives, native)
	return native
}

// Tx implements Self. The callback holds the transaction as the documents.Tx interface, what `self.tx` gives it; the
// object's runtime (Documents.Tx) works on the concrete *Transaction. The adapter closure does not escape (Documents.Tx
// only calls fn), so it costs no allocation.
func (a *attempt) Tx(fn func(tx documents.Tx) (any, error), ctx context.Context) (any, error) {
	return a.object.documents.Tx(func(tx *documents.Transaction) (any, error) { return fn(tx) }, a.token, ctx)
}

// Follow implements Self.
func (a *attempt) Follow(attach FollowAttach[delta.JsonValue]) chord.Watchable[delta.JsonValue] {
	a.assertDeclaring("follow")
	object := a.object
	owner := followOwner{label: object.text, ctx: a.ctx, ended: a.followEnded}
	source := newFollowSource(attach, owner, object.host.batch, object.host.loop())
	a.follows = append(a.follows, source)
	return Expose(source)
}

// FollowOver implements Self (ERNDL-1191): follows a changing registry value or writable.
func (a *attempt) FollowOver(over any, attach FollowOverAttach[any, delta.JsonValue]) chord.Watchable[delta.JsonValue] {
	a.assertDeclaring("follow")
	object := a.object
	label := object.text
	host := object.host
	src, err := followedOver(over, label)
	if err != nil {
		panic(err)
	}
	liveCtx := chordctx.WithAbortSignal(a.ctx, a.opening)
	attached := followOver(src, attach, followOverOwner{
		label:   label,
		ctx:     liveCtx,
		loop:    host.loop(),
		metrics: host.telemetry.Metrics(),
		live:    func() bool { return a.isLive },
		report:  func(err error) { host.report(HostError{Kind: ErrFollowFailed, Object: label, Error: err}) },
		waiting: func(what string) { a.followWaitingFor = what },
	})
	owner := followOwner{label: label, ctx: a.ctx, ended: a.followEnded}
	source := newFollowSource(attached, owner, host.batch, host.loop())
	a.follows = append(a.follows, source)
	return Expose(source)
}

// On implements Self.
func (a *attempt) On(source JSONSource, fn OnHandler[delta.JsonValue]) {
	a.assertDeclaring("on")
	a.routines.on(source, fn)
}

// OnNative implements Self.
func (a *attempt) OnNative(source NativeSource, fn OnNativeHandler[any]) {
	a.assertDeclaring("on")
	a.routines.onNative(source, fn)
}

// OnLive implements Self.
func (a *attempt) OnLive(fn OnLiveHandler) {
	a.assertDeclaring("onLive")
	a.routines.onLive(fn)
}

// Job implements Self.
func (a *attempt) Job(definition *JobDefinition, implementation JobImplementation) JobHandle {
	a.assertDeclaring("job")
	if err := refuseAdmittedJob(a.served, a.object.text); err != nil {
		panic(err)
	}
	object := a.object
	if _, twice := a.jobNames[definition.Name]; twice {
		panic(declarationError(`%s: job "%s" is declared twice`, object.text, definition.Name))
	}
	if definition.Persist != nil {
		a.assertPersistable(`job "` + definition.Name + `"`)
		a.mustClaim(object.claimDocuments("chord.jobs"))
		a.mustClaim(object.claimDocuments("chord.job-states"))
	}
	owner := jobOwner{
		host: object.host, caller: a.caller(), context: a.ctx, signal: a.opening, token: a.token,
		documents: object.documents, admit: a.admit, admitRun: a.admitRun,
	}
	records, err := object.jobRecords(definition)
	if err != nil {
		panic(err)
	}
	made := newJob(records, implementation, owner)
	a.jobNames[definition.Name] = struct{}{}
	a.jobs = append(a.jobs, made)
	return made
}

// activate activates once ending (the previous instance's teardown, nil when none runs) has finished; readyTimeout bounds
// both (an attempt abandoned while it waits has opened nothing). The factory runs in this section when nothing is
// waited for.
func (a *attempt) activate(ending *keyedPromise[struct{}]) *keyedPromise[activation] {
	a.startActivation(a.trace.trigger)
	host := a.object.host
	ready := host.timeouts.ready
	result := newKeyedPromise[activation](a.loop())
	dl := newDeadline(host.loop(), ready, func() {
		err := notLive(a.object.text, ready)
		if a.followWaitingFor != "" {
			err = data.NewChordError(data.ChordErrorInit{
				Code:    data.CodeUnavailable,
				Message: err.Message + " (waiting for " + a.followWaitingFor + ")",
			}, nil)
		}
		a.abandon(activation{kind: activationFailed, cause: data.FailureCause{
			Kind: data.FailureTransient, Error: err,
		}})
	})
	finish := func(outcome activation) {
		dl.clear()
		// Ended before its first dependency check (its factory threw, it was abandoned): nothing parked.
		a.settleCheck(nil)
		result.resolve(outcome)
	}
	proceed := func() {
		if ending == nil {
			a.activateSteps(dl, finish)
			return
		}
		ending.thenWithContext(a.opening, func(_ struct{}, err error) {
			if err != nil {
				// An ending never rejects: only an abandonment (the deadline) ends this wait early.
				finish(*a.abandoned)
				return
			}
			a.activateSteps(dl, finish)
		})
	}
	// An admitted type's admission runs before that wait (slice 14 §2.2): only its factory waits for the previous instance's
	// teardown.
	if entry := a.served; entry.kind == servedRemote && entry.admission != nil {
		a.runAdmission(entry.admission, dl).then(func(refused *activation, _ error) {
			if refused != nil {
				finish(*refused)
				return
			}
			a.admitEvent("allow")
			proceed()
		})
		return result
	}
	proceed()
	return result
}

// abandon abandons the activation with outcome (once): its waits stop and the openers' contexts are aborted.
func (a *attempt) abandon(outcome activation) {
	if a.abandoned != nil {
		return
	}
	a.abandoned = &outcome
	var reason error
	if outcome.kind == activationEnded {
		reason = outcome.err
	} else {
		reason = outcome.cause.Error
	}
	a.token.EndsWith(a.opening)
	a.abort(reason)
	a.stopRoutinesWith(reason)
	a.endFacade()
}

// endFacade stops following re-exposed query sources and tells holders that its re-exposed members stopped serving (D115).
func (a *attempt) endFacade() {
	facade := a.facade
	if facade == nil {
		return
	}
	a.facade = nil
	facade.stop()
	a.object.queriesChanged(QueriesChange{Kind: QueriesGone, Members: facade.members})
}

// followEnded: a followed runtime ended its observer (R4): `failed` fails this attempt `transient`, live or activating;
// `ended` does only while it activates (it would go live over a source that ended). An activation that already returned
// fails as it goes live.
func (a *attempt) followEnded(end chord.WatchEnd) {
	if end.Kind == chord.WatchEnded && a.isLive {
		return
	}
	label := a.object.text
	var err *data.ChordError
	if end.Kind == chord.WatchFailed {
		err = data.AsChordError(end.Error, label)
	} else {
		err = data.NewChordError(data.ChordErrorInit{Code: data.CodeUnavailable, Message: label + ": a followed source ended while it activated"}, nil)
	}
	if a.isLive {
		a.object.failLive(a, liveFailure{kind: data.FailureTransient, err: err})
		return
	}
	if a.endedEarly == nil {
		a.endedEarly = err
	}
	a.abandon(activation{kind: activationFailed, cause: data.FailureCause{Kind: data.FailureTransient, Error: err}})
}

// live: the object went live: its jobs take starts and its routines start, in this turn; both stop when it is sealed.
func (a *attempt) live() {
	a.isLive = true
	for _, follow := range a.follows {
		follow.live()
	}
	if early := a.endedEarly; early != nil {
		a.object.failLive(a, liveFailure{kind: data.FailureTransient, err: early})
		return
	}
	for _, each := range a.jobs {
		each.live()
	}
	if !a.routines.empty() {
		a.startRoutines()
	}
}

// startRoutines starts its routines, unless it was sealed meanwhile.
func (a *attempt) startRoutines() {
	if a.abandoned != nil || (a.reloaded != nil && a.reloaded.routinesStopped) {
		return
	}
	object := a.object
	run := &routineRun{calls: &workSet{}}
	run.ctx, run.abort = chordctx.WithCancel(a.ctx)
	a.routineRun = run
	a.routines.start(routineOwner{
		label: object.text, typ: a.served.contract.Name, host: object.host, caller: a.caller(), context: run.ctx,
		admit: func(cleanup func()) func(err error) { return a.admitTo(run.calls, cleanup) },
	})
}

// stopRoutinesWith stops its routines with reason (or they may not start any more: startRoutines asks the abandonment too).
func (a *attempt) stopRoutinesWith(reason error) {
	if a.routineRun != nil {
		a.token.EndsWith(a.routineRun.ctx)
		a.routineRun.abort(reason)
	}
}

// stopRoutines: its routines stop (their ctx aborted); their running calls are waited for by the drain.
func (a *attempt) stopRoutines() {
	a.reload().routinesStopped = true
	a.stopRoutinesWith(data.NewChordError(data.ChordErrorInit{
		Code: data.CodeReleased, Reason: data.ReasonEnded, Message: a.object.text + ": reloaded",
	}, nil))
}

// beginDrain: a restart drains it: from now on it serves old work (calls caused by calls on old attempts, routed by its
// object) until its seal, counted as the host's old work.
func (a *attempt) beginDrain() {
	a.reload().callsDrained = true
	a.object.host.oldWork.open()
}

// draining is whether a restart drains it and it is not sealed yet: old work runs on it.
func (a *attempt) draining() bool {
	return a.reloaded != nil && a.reloaded.callsDrained && a.abandoned == nil
}

// drainCalls waits until no call or routine call runs on it, routed old work included (it joins while the drain runs), or
// until due (the loop's `Now`, milliseconds; `drain_timeout` reported). Its end's drain then waits for them no more. The
// list of calls is read in a section at each round; the promise settles in one.
func (a *attempt) drainCalls(due int64) *keyedPromise[struct{}] {
	host := a.object.host
	loop := host.loop()
	result := newKeyedPromise[struct{}](loop)
	var round func()
	round = func() {
		calls := a.running.works()
		if a.routineRun != nil {
			calls = append(calls, a.routineRun.calls.works()...)
		}
		if len(calls) == 0 {
			result.resolve(struct{}{})
			return
		}
		left := due - loop.Now()
		if left <= 0 {
			host.report(HostError{Kind: ErrDrainTimeout, Object: a.object.text})
			result.resolve(struct{}{})
			return
		}
		a.drainedWithin(calls, time.Duration(left)*time.Millisecond).then(func(outcome withinResult, _ error) {
			if outcome == withinTimeout {
				host.report(HostError{Kind: ErrDrainTimeout, Object: a.object.text})
				result.resolve(struct{}{})
				return
			}
			round()
		})
	}
	round()
	return result
}

// drainedWithin is `drained` of the work in calls, bounded by ms: the promise settles in a section (at once when there is no
// work).
func (a *attempt) drainedWithin(calls []*nativeWork, ms time.Duration) *keyedPromise[withinResult] {
	host := a.object.host
	if len(calls) == 0 {
		settled := newKeyedPromise[withinResult](host.loop())
		settled.resolve(withinSettled)
		return settled
	}
	return awaitTask(host, func() (withinResult, error) { return drained(host.loop(), calls, ms), nil })
}

// startedByReload: a reload started it: once live, its object retries its blocked job runs (slice 7b §8).
func (a *attempt) startedByReload() { a.reload().started = true }

// reloadStarted is whether a reload started it.
func (a *attempt) reloadStarted() bool { return a.reloaded != nil && a.reloaded.started }

// reload is what a reload did to it, made by the first such step.
func (a *attempt) reload() *reloaded {
	if a.reloaded == nil {
		a.reloaded = &reloaded{}
	}
	return a.reloaded
}

// declaresJob is whether its factory declared job name.
func (a *attempt) declaresJob(name string) bool {
	_, declared := a.jobNames[name]
	return declared
}

// opensNatives is whether its factory opens natives (`self.open`): a reload restarts it instead of swapping it.
func (a *attempt) opensNatives() bool { return len(a.natives) > 0 }

// checked is its first dependency check: why it parked (`parkedCause`), nil when it went on (its dependencies live) or its
// activation ended before (a reload's report and a swap's handover wait for it).
func (a *attempt) checked() *keyedPromise[*data.FailureCause] {
	check := a.check
	if check != nil && check.done {
		done := newKeyedPromise[*data.FailureCause](a.loop())
		done.resolve(check.cause)
		return done
	}
	if check != nil {
		return check.waiting
	}
	waiting := newKeyedPromise[*data.FailureCause](a.loop())
	a.check = &firstCheck{waiting: waiting}
	return waiting
}

// settleCheck: its first dependency check is done: parked for cause, or not (nil); once.
func (a *attempt) settleCheck(cause *data.FailureCause) {
	check := a.check
	if check != nil && check.done {
		return
	}
	a.check = &firstCheck{done: true, cause: cause}
	if check != nil {
		check.waiting.resolve(cause)
	}
}

// isParked is whether it is parked on its dependencies (the dependency check runs).
func (a *attempt) isParked() bool { return a.isParking }

// contributionList are its contributions, resolved by its activation: in the registries' tables while its object is live.
func (a *attempt) contributionList() []*registries.RegistryContribution {
	if a.registry == nil {
		return nil
	}
	return a.registry.contributions
}

// grantedSet is what its caller was granted (contracts.NoGrants when not admitted or none granted).
func (a *attempt) grantedSet() map[string]bool {
	if a.allowed != nil && a.allowed.granted != nil {
		return a.allowed.granted
	}
	return contracts.NoGrants
}

// stateMembers are the state members, as Chord follows them.
func (a *attempt) stateMembers() []stateMember {
	listed := make([]stateMember, 0, a.members.state.Len())
	for name, source := range a.members.state.All() {
		listed = append(listed, stateMember{name: name, source: source})
	}
	return listed
}

// call calls a method for from, bound at version: a method outside the variant fails `invalid/member` first (for an older
// version after its table's checks), then the arguments are checked against that version (L1) and, for an older one (Q10),
// mapped forwards, the handler's result mapped back, or the provider's replacement of a removed method run instead; a
// refused method fails `contract_mismatch`. The handler runs under a ctx aborted by the caller and by this attempt's end,
// admitted to the drain before it runs. Either rejects the caller at once; the handler runs on, its transactions refused,
// and the drain waits for it. Its `ctx.get` references are released when it settles. The admission is this section's; the
// result settles later.
func (a *attempt) call(method string, args any, ctx context.Context, parent telemetry.TelemetrySpan, from caller, version int) *parkedCallResult {
	result := newParkedCallResult()
	if ctx.Err() != nil {
		result.settle(nil, context.Cause(ctx))
		return result
	}
	object := a.object
	host := object.host
	// Its own served type: an old attempt answers old work by the contract it was made with.
	entry := a.served
	own, hasOwn := a.members.methods.Get(method)
	if !hasOwn {
		at, _ := contracts.VersionAt(entry.contract, version)
		refused := version == entry.contract.Version
		if at != nil && at.Grantable[method] {
			refused = !contracts.GrantedAt(entry.contract, version, a.grantedSet())[method]
		}
		if at != nil && refused {
			result.settle(nil, lacking(object.text, entry.contract, method, "method", at))
			return result
		}
	}
	checked, err := data.CheckArgs(entry.provider, method, args, version, ctx)
	if err != nil {
		result.settle(nil, err)
		return result
	}
	handler := own
	if checked.Kind == data.CheckedCall {
		call := checked.Call
		current := a.current
		handler = func(callArgs delta.JsonValue, ctx context.Context) (delta.JsonValue, error) {
			return call(callArgs, ctx, current)
		}
	} else if !hasOwn {
		result.settle(nil, lacking(object.text, entry.contract, method, "method", nil))
		return result
	}
	linked := withLinkedAbortSignal(a.opening, ctx)
	callContext := linked.context
	// A local object's handlers act as the host, its principal and its incarnation (§4); a remote one's as their caller.
	// The caller stays the reference's (presence, §19).
	acting := caller{principal: host.principal, incarnation: host.incarnation}
	if entry.kind == servedRemote {
		acting = from
	}
	// Its span only when something records (§30: nothing else is made per call).
	var span *chordtelemetry.OpenSpan
	if entry.traced && !chordtelemetry.Untraced(parent) {
		span = a.methodSpan(parent, method, acting, ctx)
		callContext = chordctx.WithTelemetry(callContext, span.Span())
	}
	handlerCtx := newCallContext(callContext, acting, host, a)
	// Admitted to the drain before the handler runs: the handler may end its own object before it returns.
	host.count(activityCalls, 1)
	host.metrics.UpDownCounter("chord.calls.in_flight").Add(1, nil)
	settle := a.admit(func() {
		host.count(activityCalls, -1)
		host.metrics.UpDownCounter("chord.calls.in_flight").Add(-1, nil)
		linked.release()
		handlerCtx.settle()
	})
	// The caller's wait ends at once when the call's context is aborted: awaitWithContext(running, callContext).
	stopWait := onAbort(host.loop(), callContext, func() { result.settle(nil, context.Cause(callContext)) })
	loop := host.loop()
	// The handler's synchronous part runs inside this section, as Pi's does: the section is lent to it (Loop.Lend) until it
	// returns or parks (Park of its ctx, at the first wait for something that is not a section of the host).
	signal := parking.New()
	handlerCtx.signal = signal
	loop.Lend(signal, func(abandoned bool) {
		// Plugin code, not type-checked: a panic becomes the rejection. A handler that ended its goroutine (runtime.Goexit)
		// without returning is Pi's handler that throws: the call is rejected. Settling twice is harmless (a Promise settles
		// once), which lets this run for a handler that left in the middle of its settlement.
		var value any
		var err error
		if abandoned {
			err = errHandlerGoexit
		} else {
			value, err = tryPlugin(func() (any, error) { return handler(checked.Args, handlerCtx) })
		}
		signal.Return()
		loop.Run(func() {
			stopWait()
			settle(err)
			// The span ends with the handler's own promise (`span.endWhen(running.promise, ...)`), not with the caller's wait: a
			// caller that left at an abort leaves the span open until the handler returns, and a handler that returns ok after
			// the abort ends it ok.
			if span != nil {
				span.EndWith(err, "method_failed", callContext)
			}
			// An abort that came before the handler returned wins, as Pi's `awaitWithContext` rejects at the abort: the listener
			// (onAbort) queues its settlement at the abort, a microtask, which may not have run yet.
			// The child context follows a source of another package (a deadline) on a goroutine of its own, so the sources are read
			// at once: an abort of the attempt (a followed Session that closed) that came before the handler returned is already one here.
			if cause := linked.aborted(); cause != nil {
				result.settle(nil, cause)
				return
			}
			// The handler's result is the current version's: its mapping back is the provider's (results are not validated).
			if err == nil && checked.Kind == data.CheckedMethod && checked.Result != nil {
				back := checked.Result
				value, err = tryPlugin(func() (any, error) { return back(value) })
			}
			result.settle(value, err)
		})
	})
	return result
}

// methodSpan is the `chord.method` span of a call of method acting as acting, under parent.
func (a *attempt) methodSpan(parent telemetry.TelemetryContext, method string, acting caller, ctx context.Context) *chordtelemetry.OpenSpan {
	object := a.object
	kind := "none"
	if acting.principal != nil {
		if text, ok := acting.principal.Value("kind").(string); ok {
			kind = text
		}
	}
	attributes := telemetry.SpanAttributes{
		telemetry.Attr("chord.host", object.host.spanHost),
		telemetry.Attr("type", a.served.contract.Name),
		telemetry.Attr("member", method),
		telemetry.Attr("object", chordtelemetry.Capped(object.text)),
		telemetry.Attr("principal.kind", chordtelemetry.Capped(kind)),
	}
	attributes = append(attributes, object.host.PrincipalAttributes(acting.principal, ctx)...)
	return chordtelemetry.NewOpenSpan(parent, "chord.method", attributes)
}

// keyedMember is the keyed member `member`'s ultimate slot (slice 6a §12, rule 22: through re-exposures); an unknown one
// fails `invalid/member`.
func (a *attempt) keyedMember(member string) (*documents.KeyedSlot, error) {
	keyed, found := a.members.keyed.Get(member)
	if !found {
		return nil, data.Invalid(data.ReasonMember, a.object.text+` has no keyed member "`+member+`"`)
	}
	if keyed.kind == keyedOwn {
		return keyed.slot, nil
	}
	return keyed.binding.keyedSlot(keyed.member)
}

// resolveQuery reports where the named query `name` of its queries member `member` stands: its own declaration, or
// through a re-exposed member what its reference resolves (through every facade, ERNDL-1290).
func (a *attempt) resolveQuery(member, name string) ResolvedQuery {
	impl := a.members.queries[member]
	if impl != nil && impl.kind == queriesReexposed {
		return impl.binding.resolveQuery(impl.member, name)
	}
	var query *OwnQuery
	if impl != nil {
		query = impl.queries[name]
	}
	if query == nil {
		return ResolvedQuery{
			Kind: ResolvedQueryFailed,
			Err:  data.Invalid(data.ReasonMember, a.object.text+` has no query "`+member+`.`+name+`"`),
		}
	}
	return query.Resolve()
}

// resolveOrdered reports where its ordered member `member` stands (ERNDL-1317).
// resolveCached reports where its cached member `member` stands (ERNDL-1354).
func (a *attempt) resolveCached(member string) ResolvedCached {
	var caches map[string]*store.TableCache
	if a.members != nil {
		caches = a.members.cached[member]
	}
	if caches == nil {
		return ResolvedCached{
			Kind: resolvedCachedFailed,
			Err:  data.Invalid(data.ReasonMember, a.object.text+` has no cached member "`+member+`"`),
		}
	}
	return ResolvedCached{Kind: resolvedCachedCaches, Caches: caches}
}

func (a *attempt) resolveOrdered(member string) ResolvedOrdered {
	var source *OrderedSource
	if a.members != nil {
		source = a.members.ordered[member]
	}
	if source == nil {
		return ResolvedOrdered{
			Kind: resolvedOrderedFailed,
			Err:  data.Invalid(data.ReasonMember, a.object.text+` has no ordered member "`+member+`"`),
		}
	}
	return ResolvedOrdered{Kind: resolvedOrderedSource, Source: source}
}

// memberAt is state member `member` as a consumer of version follows it: its own member at its version, else its shared
// mapping for that version (`adaptedMembers`); `invalid/member` outside the variant, `contract_mismatch` for a version or
// member its provider refuses.
func (a *attempt) memberAt(member string, version int) (state.DeriveSource, error) {
	if version == a.served.contract.Version {
		return a.member(member)
	}
	return a.adaptedAt(version).member(member)
}

// keyMapping is how a consumer of version reads keyed member `member`'s documents: mapped when older (nil: as they are).
func (a *attempt) keyMapping(member string, version int) (contracts.Mapping, error) {
	if version == a.served.contract.Version {
		return nil, nil
	}
	return a.adaptedAt(version).keyed(member)
}

// pinKey pins key of keyed member `member` on this instance, loaded (its own slot's document, or the re-exposed reference's
// key), as a consumer of version reads it (mapped when older); release lets it go. It blocks, outside a section.
func (a *attempt) pinKey(member, key string, version int, ctx context.Context) (pinnedKey, error) {
	host := a.object.host
	var keyed *keyedBinding
	var found bool
	host.enter(func() { keyed, found = a.members.keyed.Get(member) })
	if !found {
		return pinnedKey{}, data.Invalid(data.ReasonMember, a.object.text+` has no keyed member "`+member+`"`)
	}
	var raw pinnedKey
	var err error
	if keyed.kind == keyedOwn {
		raw, err = pinOwn(host, keyed.slot, key, ctx)
	} else {
		raw, err = keyed.binding.pinKey(keyed.member, key, ctx)
	}
	if err != nil {
		return pinnedKey{}, err
	}
	if version == a.served.contract.Version {
		return raw, nil
	}
	var mapped pinnedKey
	//portlint:allow sectioncheck not exposed: served is set once when the attempt is made (a.served = object.served) and never again, so the version the guard compared cannot change before this section
	host.enter(func() {
		if mapped, err = a.adaptedAt(version).key(member, raw.source); err != nil {
			raw.release()
		}
	})
	if err != nil {
		return pinnedKey{}, err
	}
	return pinnedKey{source: mapped.source, release: func() {
		mapped.release()
		raw.release()
	}}, nil
}

// pinOwn pins key on slot and loads it when it is not in memory; a failed load releases the pin. It blocks, outside a
// section.
func pinOwn(host *chordHost, slot *documents.KeyedSlot, key string, ctx context.Context) (pinnedKey, error) {
	var release func()
	var err error
	host.enter(func() { release, err = slot.Pin(key, ctx) })
	if err != nil {
		return pinnedKey{}, err
	}
	if err = slot.Ensure(key, ctx); err != nil {
		host.enter(release)
		return pinnedKey{}, err
	}
	var source state.DeriveSource
	host.enter(func() { source = slot.Source(key) })
	// The slot dropped its sources while the key loaded (its object ended): no key is pinned any more, as Pi's `ensure`
	// would find it ended.
	if source == nil {
		host.enter(release)
		return pinnedKey{}, slot.Owner().Released()
	}
	return pinnedKey{source: source, release: release}, nil
}

// dropVersion: no consumer of version is left: its shared mapping goes.
func (a *attempt) dropVersion(version int) {
	for at, each := range a.adapted {
		if each.version == version {
			a.adapted = slices.Delete(a.adapted, at, at+1)
			each.detach(a.object.ended())
			return
		}
	}
}

// adaptedAt is its mapping for version, made by the first use, reading this instance's own members and provider.
func (a *attempt) adaptedAt(version int) *adaptedMembers {
	for _, each := range a.adapted {
		if each.version == version {
			return each
		}
	}
	host, label := a.object.host, a.object.text
	made := newAdaptedMembers(adaptedInstance{
		served: a.served, granted: a.grantedSet(), label: label, batch: host.batch, member: a.member,
		report: func(member string, err error) {
			host.report(HostError{Kind: ErrDeriveFailed, Object: label, Member: member, Error: err})
		},
		event: a.eventOf,
		reportEvent: func(member string, err error) {
			host.report(HostError{Kind: ErrEventMappingFailed, Object: label, Member: member, Version: version, Error: err})
		},
		metrics: host.metrics,
	}, version)
	a.adapted = append(a.adapted, made)
	return made
}

// eventOf is event member `member`'s node of the current version; nil when its variant has none (or before the members
// check).
func (a *attempt) eventOf(member string) *eventNode {
	if a.members == nil {
		return nil
	}
	if event, found := a.members.events.Get(member); found {
		return event.node
	}
	return nil
}

// eventNode is event member `member`'s node as a binding of `version` taps it: its own at its version, else its shared
// mapping for that version; nil outside the variant (or removed since that version), before the members check, and for a
// version its provider does not serve (`attachable`).
func (a *attempt) eventNode(member string, version int) *eventNode {
	if version == a.served.contract.Version {
		return a.eventOf(member)
	}
	return a.adaptedAt(version).event(member)
}

// attachedGranted is what the instance a reference attaches to was granted.
func (a *attempt) attachedGranted() map[string]bool {
	return a.grantedSet()
}

// member is the state member `member`, as Chord follows it; one it lacks fails (`forbidden` when not granted, else `invalid/member`).
func (a *attempt) member(member string) (state.DeriveSource, error) {
	source, found := a.members.state.Get(member)
	if !found {
		return nil, lacking(a.object.text, a.served.contract, member, "state member", nil)
	}
	return source, nil
}

// seal ends the attempt at once (the seal fence): calls, openers and routines aborted with err (their callers rejected with
// it), its transactions refused and the one holding the line discarded, its job invocations cut off (an in-memory run ends
// `aborted` with runs as its reason: `reload` for a native restart, slice 7b §8); documents stay readable.
func (a *attempt) seal(err *data.ChordError, runs cutReason) {
	// A drained old attempt stops counting as old work at its seal (once: an abandoned attempt is not draining).
	if a.draining() {
		a.object.host.oldWork.close()
	}
	a.abandon(activation{kind: activationEnded, err: err})
	a.object.documents.Fence(a.token)
	for _, each := range a.jobs {
		each.seal(err, runs)
	}
}

// close tears a sealed attempt down: waits for its running handlers, routine calls and runs up to the host's `closeTimeout`
// (the drain), then closes its natives in reverse with reason. It returns the closes that threw. It blocks, outside a
// section.
func (a *attempt) close(reason NativeCloseReason) []*closeFailed {
	host := a.object.host
	var drain []*nativeWork
	host.enter(func() { drain = a.drainList() })
	if drained(host.loop(), drain, host.timeouts.close) == withinTimeout {
		host.enter(func() { host.report(HostError{Kind: ErrDrainTimeout, Object: a.object.text}) })
	}
	// The close writer: the persisted runs the seal stopped, and the held state changes (slice 6b §4.2).
	for _, each := range a.jobs {
		each.writeAtClose(a.ctx)
	}
	// Work stuck past the drain keeps running, but no longer counts as a call or holds its `ctx.get` references.
	host.enter(func() {
		cleanUp(&a.running)
		if a.routineRun != nil {
			cleanUp(a.routineRun.calls)
		}
		cleanUp(a.runs)
	})
	var failures []*closeFailed
	for _, native := range slices.Backward(a.natives) {
		if failure := native.close(reason); failure != nil {
			failures = append(failures, failure)
		}
	}
	return failures
}

// drainList is the drain at its end, bounded by `closeTimeout`: its running calls (unless a reload's drainCalls waited for
// them already), routine calls and job invocations. In a section.
func (a *attempt) drainList() []*nativeWork {
	var list []*nativeWork
	if a.reloaded == nil || !a.reloaded.callsDrained {
		list = a.running.works()
	}
	if a.routineRun != nil {
		list = append(list, a.routineRun.calls.works()...)
	}
	return append(list, a.runs.works()...)
}

// detach detaches its derives (once their object no longer needs them: reads fail `released`, their watches end), its
// mappings for older versions, its followed sources (their observers detached, their watches ended) and its writables
// (their watches ended).
func (a *attempt) detach() {
	ended := a.object.ended()
	for _, each := range a.adapted {
		each.detach(ended)
	}
	a.adapted = nil
	a.unfollowMembers()
	for _, derive := range a.derives {
		derive.Detach(ended)
	}
	for _, each := range a.queries {
		each.detach(ended)
	}
	for _, each := range a.readers {
		each.Close(ended)
	}
	// The named queries it offered are offered no more (slice 14 §3.2): their readers' reads leave the store's index before a
	// successor prepares the tables, and read the successor's queries when it is live.
	for _, each := range a.tables {
		each.handle.Store.Reads.Retire(each.handle)
	}
	if a.caches != nil {
		a.caches.end(ended)
	}
	if a.commits != nil {
		a.commits.End()
	}
	for _, follow := range a.follows {
		follow.detach()
	}
	for _, source := range a.sources {
		source.detach()
	}
	for _, source := range a.orderedSources {
		source.detach()
	}
	if a.members != nil {
		for _, event := range a.members.events.All() {
			if event.reexposed != nil {
				event.reexposed.detach()
			}
		}
	}
	if a.registry != nil {
		for _, writable := range a.registry.writables {
			writable.Detach(ended)
		}
	}
}

// releaseReferences releases its references and registry reads.
func (a *attempt) releaseReferences() {
	for _, each := range a.references {
		each.binding.release()
	}
	if a.registry != nil {
		reads := a.registry.reads
		a.registry.reads = nil
		for _, release := range reads {
			release()
		}
	}
}

// declaredTable is its declaration of table `table` (SQL name), if it declared one.
func (a *attempt) declaredTable(table string) *store.TableDefinition {
	for _, each := range a.tables {
		if each.sql == table {
			return each.handle.Definition
		}
	}
	return nil
}

// activateSteps is `#activate`: the activation steps; each catches its own failures with their kind (the table in slice
// 2's spec). finish gets the outcome.
func (a *attempt) activateSteps(dl *deadline, finish func(activation)) {
	object := a.object
	host := object.host
	var implementation implementation
	var dependencies []dependency
	setup := func() error {
		var err error
		if implementation, err = a.declare(); err != nil {
			return err
		}
		// Right after the factory, before anything can fail: a failed attempt keeps its wake signals.
		if a.registry != nil {
			object.retryOn(a.registry.retrySources)
		} else {
			object.retryOn(nil)
		}
		return nil
	}
	// bind runs the steps after the awaited loads: the references are bound, once all are bound a dependency made here may
	// have bound back to this object meanwhile.
	bind := func() error {
		for _, each := range a.references {
			if _, err := host.bind(each.binding, each.contract, each.params, a.opening); err != nil {
				return err
			}
		}
		for _, each := range a.references {
			if goal := each.binding.target(); goal != nil {
				if err := object.assertNoCycle(goal, a.opening); err != nil {
					return err
				}
			}
		}
		// Needed only up to the dependency check: a live attempt keeps none.
		dependencies = a.dependencies
		a.dependencies = nil
		for _, each := range dependencies {
			// Read from here until its references are released: an older version's mapping is kept meanwhile.
			if each.kind == dependencyRegistry {
				declarations := a.declarations()
				declarations.reads = append(declarations.reads, each.value.Read())
			}
		}
		return nil
	}
	ownSteps := func() {
		// Abandoned while it waited (its object ended, a hold released at once): it checks no member and follows nothing (ERNDL-1290).
		if a.abandoned != nil {
			finish(*a.abandoned)
			return
		}
		a.ownSteps(implementation, dl, finish)
	}
	afterBind := func() {
		// Parked only when something is not live yet (most activations find their dependencies live).
		if (len(dependencies) > 0 && checkDependencies(dependencies).kind != checkLive) || a.pinsKeys() {
			a.park(dependencies, a.checkDependencies(dependencies), dl, func(parked *activation) {
				if parked != nil {
					finish(*parked)
					return
				}
				ownSteps()
			})
			return
		}
		a.settleCheck(nil)
		// Its own steps start in a later turn: an object ended in the turn it was made opens nothing.
		a.loop().Queue(ownSteps)
	}
	fail := func(err error) { finish(a.broken(err)) }
	afterLoads := func() {
		if err := bind(); err != nil {
			fail(err)
			return
		}
		afterBind()
	}
	loadJobs := func() {
		a.loadJobs(0, func(err error) {
			if err != nil {
				fail(err)
				return
			}
			afterLoads()
		})
	}
	// loaded ends the load phase (the host data gate's) and goes on to the jobs.
	loaded := func() {
		host.hostData.leave()
		loadJobs()
	}
	// failedLoading ends the load phase of a load that failed.
	failedLoading := func(err error) {
		host.hostData.leave()
		fail(err)
	}
	afterDocuments := func() {
		if len(a.tables) == 0 {
			// An attempt that declares no table drops the sets its object had bound.
			if chordStore := host.store; chordStore != nil {
				if err := a.bindSets(nil, chordStore); err != nil {
					failedLoading(err)
					return
				}
			}
			loaded()
			return
		}
		a.prepareTables(dl).then(func(_ struct{}, err error) {
			if err != nil {
				failedLoading(err)
				return
			}
			afterCaches := func() {
				if a.followsMembers() {
					loaded()
					return
				}
				a.loadQueries(0, func(err error) {
					if err != nil {
						failedLoading(err)
						return
					}
					loaded()
				})
			}
			if a.caches == nil {
				afterCaches()
				return
			}
			awaitTask(host, func() (struct{}, error) { return struct{}{}, a.caches.load(host.batch.ReportListener, a.opening) }).then(func(_ struct{}, err error) {
				if err != nil {
					failedLoading(err)
					return
				}
				afterCaches()
			})
		})
	}
	// loadPhase is the load phase: no host data operation of the host runs meanwhile (its gate), so what loads is current.
	loadPhase := func() {
		// The object holds the pins from now on.
		if err := object.documents.Hydrate(a.declared, a.takePins(), a.opening); err != nil {
			failedLoading(err)
			return
		}
		needsLoad := false
		for _, definition := range a.declared {
			if definition.Persist {
				needsLoad = true
			}
		}
		if !needsLoad {
			afterDocuments()
			return
		}
		awaitTask(host, func() (struct{}, error) { return struct{}{}, object.documents.Load(a.opening) }).then(
			func(_ struct{}, err error) {
				if err != nil {
					failedLoading(err)
					return
				}
				afterDocuments()
			})
	}
	if err := setup(); err != nil {
		fail(err)
		return
	}
	if entering := host.hostData.enter(); entering != nil {
		entering.then(func(struct{}, error) { loadPhase() })
		return
	}
	loadPhase()
}

// loadQueries runs the live queries once, before the object goes live (`for (const query of queries) await
// query.load(opening)`): one after the other.
func (a *attempt) loadQueries(index int, done func(err error)) {
	if index == len(a.queries) {
		done(nil)
		return
	}
	each := a.queries[index]
	each.markReading()
	awaitTask(a.object.host, func() (struct{}, error) { return struct{}{}, each.load(a.opening) }).then(
		func(_ struct{}, err error) {
			if err != nil {
				done(err)
				return
			}
			a.loadQueries(index+1, done)
		})
}

// loadJobs loads a persisted job's runs, once per object: rebuilt before anything runs (`for (const job of jobs) await
// job.load(opening)`): one after the other.
func (a *attempt) loadJobs(index int, done func(err error)) {
	if index == len(a.jobs) {
		done(nil)
		return
	}
	each := a.jobs[index]
	awaitTask(a.object.host, func() (struct{}, error) { return struct{}{}, each.load(a.opening) }).then(
		func(_ struct{}, err error) {
			if err != nil {
				done(err)
				return
			}
			a.loadJobs(index+1, done)
		})
}

// takePins hands the factory's pins to the object (`this.#pins.splice(0)`).
func (a *attempt) takePins() []func() {
	pins := a.pins
	a.pins = nil
	return pins
}

// park parks until step finds nothing to wait for (dependency model §3), with no timer: the deadline paused, `parked_long`'s
// report the only clock. step runs at every change of what the attempt waits on (after its batch): its dependencies, a
// pinned key, its readers; it calls settle once with what it found, which is shown on its object. done gets nil once the
// attempt may go on, else how it ends: abandoned, or broken (a cycle, an ended dependency, its readers' own code).
func (a *attempt) park(dependencies []dependency, step func(long *parkedLong, settle func(parkResult)), dl *deadline, done func(*activation)) {
	object := a.object
	dl.pause()
	a.parked = dependencies
	a.isParking = true
	object.waitsFor(dependencies)
	// Waiters on a registry are woken when its value turns usable or its failure changes.
	var waits []func()
	for _, each := range dependencies {
		if each.kind == dependencyRegistry {
			waits = append(waits, each.value.Wait(a))
		}
	}
	long := newParkedLong(a.loop(), object)
	finished := func(outcome *activation) {
		a.parkEnded()
		long.stop()
		for _, release := range waits {
			release()
		}
		a.parked = nil
		a.isParking = false
		object.waitsFor(nil)
		dl.resume()
		done(outcome)
	}
	var iterate func()
	waitForChange := func() {
		a.nextChange(func(ok bool) {
			if !ok {
				finished(a.abandoned)
				return
			}
			iterate()
		})
	}
	iterate = func() {
		a.moved = false
		step(long, func(found parkResult) {
			if a.abandoned != nil {
				finished(a.abandoned)
				return
			}
			switch found.kind {
			case parkingBroken:
				finished(&activation{kind: activationFailed, cause: data.FailureCause{Kind: data.FailureBroken, Error: found.err}})
				return
			case parkingReady:
				// Changed while it checked (its keys loaded, its readers opened): checked again.
				if !a.moved {
					// Its own steps follow: `loading` until its outcome (a failure shows as the failure, not this).
					object.unparked(a)
					a.unparkedTrace()
					finished(nil)
					return
				}
			case parkingParked:
				object.parked(a, found.shown, found.firstPass)
				if found.cause != nil {
					a.settleCheck(found.cause)
				}
				a.parkedOn(found.shown)
			}
			waitForChange()
		})
	}
	iterate()
}

// checkDependencies is one check of its factory's dependencies while it parks on them: once all are live, the keys the
// factory pinned on them are loaded (a failed load parks it `waiting` until the next change or a retry).
func (a *attempt) checkDependencies(dependencies []dependency) func(long *parkedLong, settle func(parkResult)) {
	return func(long *parkedLong, settle func(parkResult)) {
		found := checkDependencies(dependencies)
		if found.kind != checkParked {
			a.settleCheck(nil)
		}
		switch found.kind {
		case checkBroken:
			settle(parkResult{kind: parkingBroken, err: found.err})
		case checkParked:
			long.blockedBy(found.blocker)
			cause := parkedCause(found)
			settle(parkResult{kind: parkingParked, shown: found.shown, firstPass: found.firstPass, cause: &cause})
		default:
			pinKeys(a.loop(), a.bindings(), long, a.opening).then(func(pinned *failed, _ error) {
				if pinned == nil {
					settle(parkResult{kind: parkingReady})
					return
				}
				settle(parkResult{kind: parkingParked, shown: pinned, firstPass: true})
			})
		}
	}
}

// bindings are the references its factory declared.
func (a *attempt) bindings() []*binding {
	bindings := make([]*binding, len(a.references))
	for index, each := range a.references {
		bindings[index] = each.binding
	}
	return bindings
}

// nextChange waits for the next change of a dependency (at once when one came during the check); ok is false when the
// attempt was abandoned meanwhile (its end, the only thing that stops the wait).
func (a *attempt) nextChange(done func(ok bool)) {
	if a.moved {
		a.loop().Queue(func() { done(true) })
		return
	}
	changed := newKeyedPromise[struct{}](a.loop())
	a.changed = changed
	changed.thenWithContext(a.opening, func(_ struct{}, err error) {
		if a.changed == changed {
			a.changed = nil
		}
		done(err == nil)
	})
}

// dependencyMoved: a dependency of this parked attempt changed (its state, its cause, its first outcome): it checks again
// after the batch that changed it, once however many changed. A change while it checks or loads pinned keys is remembered
// (`moved`); one outside parking costs a flag.
func (a *attempt) dependencyMoved() {
	if a.moved {
		return
	}
	a.moved = true
	if a.changed != nil {
		a.loop().Queue(func() {
			if a.changed != nil {
				a.changed.resolve(struct{}{})
			}
		})
	}
}

// DependencyMoved implements registries.RegistryWaiter.
func (a *attempt) DependencyMoved() { a.dependencyMoved() }

// Closed implements registries.RegistryWaiter: a registry it is parked on closed with its host: the parked attempt ends
// with err.
func (a *attempt) Closed(err *data.ChordError) {
	a.abandon(activation{kind: activationEnded, err: err})
}

// pinsKeys is whether its factory pinned keys on its dependencies' keyed members (`at(key)`), which load while it is parked.
func (a *attempt) pinsKeys() bool {
	for _, each := range a.references {
		if each.binding.pinsKeys() {
			return true
		}
	}
	return false
}

// retryDependencies is `ref.retry()` on its parked object (`failed { waiting }`): passed on to every failed dependency (a
// broken or transient one retries, a parked one passes it on, a request waiting in an index is left alone), as a step of
// walk; then it checks again (a key that failed to load is loaded again).
func (a *attempt) retryDependencies(walk *retryWalk) {
	for _, each := range a.parked {
		if each.kind == dependencyReference && each.binding.refState().Kind == RefStateFailed {
			each.binding.retry(walk)
		}
	}
	a.dependencyMoved()
}

// ownSteps are the steps after the dependency check (its own: the member check, derives attached, the readers of named
// queries, natives, followed sources, derives computed), under the deadline. A dependency that leaves `live` meanwhile
// changes nothing (R18 after live).
func (a *attempt) ownSteps(implementation implementation, dl *deadline, finish func(activation)) {
	host := a.object.host
	failedWith := func(cause data.FailureCause) {
		if a.abandoned != nil {
			finish(*a.abandoned)
			return
		}
		finish(activation{kind: activationFailed, cause: cause})
	}
	afterFollows := func() {
		follows := a.followsMembers()
		for _, derive := range a.derives {
			if follows {
				// One whose compute throws breaks the attempt; StartNone over an unfollowed member computes once valued (ERNDL-1242).
				if start := derive.Start(); start.Kind == state.StartFailed {
					finish(a.broken(start.Error))
					return
				}
				continue
			}
			// Without followed members, any failing read (including an unbound key's not_ready) breaks the attempt.
			if _, err := derive.Value(); err != nil {
				finish(a.broken(err))
				return
			}
		}
		if a.abandoned != nil {
			finish(*a.abandoned)
			return
		}
		finish(activation{kind: activationLive})
	}
	var attachFrom func(index int)
	attachFrom = func(index int) {
		if index == len(a.follows) {
			afterFollows()
			return
		}
		// An attempt abandoned meanwhile attaches nothing.
		if a.abandoned != nil {
			finish(*a.abandoned)
			return
		}
		follow := a.follows[index]
		awaitTask(host, func() (struct{}, error) { return struct{}{}, follow.attach(a.opening) }).
			thenWithContext(a.opening, func(_ struct{}, err error) {
				if err != nil {
					failedWith(data.FailureCause{Kind: data.FailureTransient, Error: data.AsChordError(err, a.object.text)})
					return
				}
				attachFrom(index + 1)
			})
	}
	var openFrom func(index int)
	openFrom = func(index int) {
		if index == len(a.natives) {
			attachFrom(0)
			return
		}
		// An attempt abandoned before this open (ended while it waited) closed its natives already: none opens late.
		if a.abandoned != nil {
			finish(*a.abandoned)
			return
		}
		native := a.natives[index]
		awaitTask(host, func() (struct{}, error) { return struct{}{}, native.open(a.opener) }).
			thenWithContext(a.opening, func(_ struct{}, err error) {
				if err != nil {
					failedWith(data.OpenFailure(err, a.object.text))
					return
				}
				openFrom(index + 1)
			})
	}
	if err := a.checkMembers(implementation); err != nil {
		finish(a.broken(err))
		return
	}
	// Before the natives: an attempt that waits on a reader holds none (design §6), as one parked on a dependency.
	if a.followsMembers() {
		a.followedSteps(dl, func(outcome *activation) {
			if outcome != nil {
				finish(*outcome)
				return
			}
			openFrom(0)
		})
		return
	}
	if len(a.readers) == 0 {
		openFrom(0)
		return
	}
	a.awaitReaders(a.readers, false, dl, func(outcome *activation) {
		if outcome != nil {
			finish(*outcome)
			return
		}
		openFrom(0)
	})
}

// awaitReaders opens its readers of named queries and waits until each has a value (slice 14 §3.2), after its derives are
// attached (the ones computing arguments are computed here) and before the others are computed (they may read a live
// query). A reader that cannot read yet, or whose first run failed, parks the attempt on it (`loading`, or
// `failed { waiting }`): its next adoption (`readerWake`) or a move of what it reads checks again. Arguments its provider
// refuses and a builder that throws fail the attempt `broken`. done gets nil once all have values, else how the attempt
// ends.
func (a *attempt) followsMembers() bool {
	cur, err := contracts.CurrentVersion(a.object.served.contract)
	return err == nil && len(cur.Followed) > 0
}

func (a *attempt) newDemandWait() *demandWait {
	wait := &demandWait{dropped: newKeyedPromise[struct{}](a.loop()), current: true}
	a.demandWait = wait
	return wait
}

func (a *attempt) demand(member string, followed bool) {
	if a.members == nil {
		return
	}
	src, ok := a.members.state.Get(member)
	if !ok {
		return
	}
	handle, ok := src.(state.SourceHandle)
	if !ok {
		return
	}
	cur, err := contracts.CurrentVersion(a.object.served.contract)
	if err != nil || !cur.Followed[member] {
		return
	}
	if followed {
		if a.demanded[member] != nil {
			return
		}
		if a.demanded == nil {
			a.demanded = map[string]state.SourceHandle{}
		}
		a.demanded[member] = handle
		handle.Follow()
		return
	}
	if _, had := a.demanded[member]; !had {
		return
	}
	delete(a.demanded, member)
	handle.Unfollow()
	if a.isLive {
		return
	}
	a.dependencyMoved()
	if wait := a.demandWait; wait != nil {
		wait.current = false
		wait.dropped.resolve(struct{}{})
	}
}

func (a *attempt) unfollowMembers() {
	life := a.lifeFollows
	demanded := a.demanded
	a.lifeFollows = nil
	a.demanded = nil
	for _, src := range life {
		src.Unfollow()
	}
	for _, src := range demanded {
		src.Unfollow()
	}
}

func (a *attempt) followMembers(followed map[string]bool, followedReach map[any]struct{}) {
	var follows []state.SourceHandle
	for _, r := range a.readers {
		if _, onlyFollowed := followedReach[r.sourceKey()]; !onlyFollowed {
			follows = append(follows, r.source())
		}
	}
	for _, q := range a.queries {
		if _, onlyFollowed := followedReach[q.live]; !onlyFollowed {
			follows = append(follows, q.live)
		}
	}
	for member, src := range a.members.state.All() {
		if followed[member] {
			continue
		}
		if handle, ok := src.(state.SourceHandle); ok {
			follows = append(follows, handle)
		}
	}
	for _, src := range follows {
		src.Follow()
	}
	a.lifeFollows = follows
	if demand := a.object.memberDemand(); demand != nil {
		for _, member := range demand.members() {
			a.demand(member, true)
		}
	}
}

func (a *attempt) wantedReaders() []*reader {
	var wanted []*reader
	for i := len(a.readers) - 1; i >= 0; i-- {
		if a.readers[i].wanted(a.opening) {
			wanted = append(wanted, a.readers[i])
		}
	}
	slices.Reverse(wanted)
	return wanted
}

func (a *attempt) followedSteps(dl *deadline, done func(*activation)) {
	var loadOwn func(index int)
	loadOwn = func(index int) {
		if index == len(a.queries) {
			for _, q := range a.queries {
				q.arm(a.opening)
			}
			if len(a.readers) == 0 {
				done(nil)
				return
			}
			wanted := a.wantedReaders()
			if len(wanted) == 0 {
				for _, r := range a.readers {
					r.Arm(a.opening)
				}
				done(nil)
				return
			}
			a.awaitReaders(wanted, true, dl, func(outcome *activation) {
				if outcome != nil {
					done(outcome)
					return
				}
				for _, r := range a.readers {
					r.Arm(a.opening)
				}
				done(nil)
			})
			return
		}
		q := a.queries[index]
		if q.live.Followers() == 0 {
			loadOwn(index + 1)
			return
		}
		q.markReading()
		loading := awaitTask(a.object.host, func() (struct{}, error) { return struct{}{}, q.load(a.opening) })
		var waitLoad func()
		waitLoad = func() {
			wait := a.newDemandWait()
			settled := false
			loading.then(func(_ struct{}, err error) {
				if settled {
					return
				}
				settled = true
				if a.demandWait == wait {
					a.demandWait = nil
				}
				if err != nil {
					broken := a.broken(err)
					done(&broken)
					return
				}
				loadOwn(index + 1)
			})
			wait.dropped.then(func(_ struct{}, _ error) {
				if settled {
					return
				}
				if a.demandWait == wait {
					a.demandWait = nil
				}
				if q.live.Followers() > 0 {
					waitLoad()
					return
				}
				settled = true
				loading.then(func(_ struct{}, err error) { q.reportAbandoned(err) })
				loadOwn(index + 1)
			})
		}
		waitLoad()
	}
	loadOwn(0)
}

func (a *attempt) awaitReaders(readers []*reader, followedMode bool, dl *deadline, done func(*activation)) {
	label := a.object.text + ": a live query"
	open := func(long *parkedLong, settle func(parkResult)) {
		if !followedMode {
			openReaders(a.object.host, readers, a.readerWake, long, label, a.opening, nil, settle)
			return
		}
		for i := len(readers) - 1; i >= 0; i-- {
			if readers[i].source().Followers() == 0 {
				readers[i].Pause()
			}
		}
		var active []*reader
		for _, r := range readers {
			if r.source().Followers() > 0 {
				active = append(active, r)
			}
		}
		wait := a.newDemandWait()
		settled := false
		finishStep := func(res parkResult) {
			if settled {
				return
			}
			settled = true
			if a.demandWait == wait {
				a.demandWait = nil
			}
			settle(res)
		}
		wait.dropped.then(func(_ struct{}, _ error) {
			finishStep(parkResult{kind: parkingParked, shown: refLoading, firstPass: false})
		})
		openReaders(a.object.host, active, a.readerWake, long, label, a.opening, func() bool { return wait.current }, finishStep)
	}
	a.park(nil, open, dl, func(outcome *activation) {
		for _, each := range readers {
			each.source().DependentSet().Delete(a.readerWake)
		}
		done(outcome)
	})
}

// checkMembers is the member check and the derives' attachment: what the factory returned is checked against the contract,
// the contributions resolved, the derives attached (a throwing derive fails the attempt, reported by its `activation_failed`
// alone).
func (a *attempt) checkMembers(impl implementation) error {
	object := a.object
	checked, err := checkImplementation(object.served.contract, impl, a.sourceOwner, a.orderedSources, a.caches, a.grantedSet())
	if err != nil {
		return err
	}
	a.members = checked
	if a.served.provider.Replaces {
		a.current = replacementMembersOf(impl)
	}
	// Fed by their references from now on (the object's bindings tap them once it is live).
	for _, event := range checked.events.All() {
		if event.reexposed != nil {
			event.reexposed.attach()
		}
	}
	// Told to its holders as they come: an attempt not yet live leaves its readers' path not bound (they wait, D125),
	// and one that ended follows nothing (endFacade).
	if facade := newQueryFacade(checked.queries, func(change QueriesChange) { object.queriesChanged(change) }); facade != nil {
		a.facade = facade
	}
	if a.registry != nil {
		contributions, err := a.resolveContributions(a.registry)
		if err != nil {
			return err
		}
		a.registry.contributions = contributions
	}
	host, label := object.host, object.text
	err = attachDerives(a.derives, checked.state, func(member string, exposed bool) func(error) {
		return func(err error) {
			// During activation a throwing derive fails the attempt, which `activation_failed` reports alone.
			if !a.isLive {
				return
			}
			failure := HostError{Kind: ErrDeriveFailed, Object: label, Error: err}
			if exposed {
				failure.Member = member
			}
			host.report(failure)
		}
	})
	if err != nil {
		return err
	}
	cur, err := contracts.CurrentVersion(object.served.contract)
	if err != nil {
		return err
	}
	listRule := len(a.listed) > 0 || getsFollowed(a.references)
	if !listRule && len(cur.Followed) == 0 {
		return nil
	}
	entries := make([]memberEntry, 0, checked.state.Len())
	for member, src := range checked.state.All() {
		entries = append(entries, memberEntry{name: member, source: src})
	}
	nodes := attemptReadNodes(a.readers)
	if listRule {
		if err := checkListRule(entries, cur.Followed, nodes); err != nil {
			return err
		}
	}
	if len(cur.Followed) > 0 {
		a.followMembers(cur.Followed, followedReads(entries, cur.Followed, nodes))
	}
	return nil
}

// resolveContributions are its declared contributions, as Chord follows them (its references are live now), by its plugin
// and type.
func (a *attempt) resolveContributions(declarations *registryDeclarations) ([]*registries.RegistryContribution, error) {
	object := a.object
	contributor := registries.Contributor{Plugin: object.served.plugin, Type: object.served.contract.Name}
	resolved := make([]*registries.RegistryContribution, 0, len(declarations.declared))
	for _, each := range declarations.declared {
		record := object.host.registryRecord(each.registry.Name)
		contribution, err := contributionOf(record, contributor, each.registry.Version, each.value)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, contribution)
	}
	return resolved, nil
}

// prepareTables brings the declared tables to their definitions before the references are bound (slice 6a §9): created
// fresh or migrated eagerly, with the `readyTimeout` deadline paused meanwhile (resumed with the budget it had left).
func (a *attempt) prepareTables(dl *deadline) *keyedPromise[struct{}] {
	declared := make([]store.DeclaredTable, 0, len(a.tables))
	for _, each := range a.tables {
		declared = append(declared, store.DeclaredTable{Definition: each.handle.Definition, Table: each.sql})
	}
	fence := store.CommitFence{
		Admit: func() bool {
			admitted := false
			a.object.host.enter(func() { admitted = !a.token.Sealed() && a.abandoned == nil })
			return admitted
		},
		Adopt: func(int64, []int64, int) error { return nil },
	}
	chordStore := a.tables[0].handle.Store
	// Every read over a table that is created or migrated now waits until it is ready (slice 14 §5): a migration's chunks
	// are not one commit, and a failed one leaves the table held.
	for _, each := range a.tables {
		recorded := chordStore.Table(each.handle.Sql.Table)
		if recorded == nil || recorded.Version != each.handle.Definition.Version || recorded.State != store.StateReady {
			chordStore.Reads.Hold(each.handle.Sql.Table)
		}
	}
	dl.pause()
	prepared := awaitTask(a.object.host, func() (struct{}, error) {
		return struct{}{}, store.PrepareTables(declared, a.tables[0].handle.Store, fence, a.object.text, a.opening)
	})
	result := newKeyedPromise[struct{}](a.loop())
	prepared.then(func(_ struct{}, err error) {
		dl.resume()
		if err == nil {
			err = a.bindSets(a.tables, chordStore)
		}
		result.settle(struct{}{}, err)
	})
	return result
}

// bindSets makes the bindings of column sets follow this attempt's declarations (the committed code, slice 14 §5): each set
// a table exposes is bound to it, a set its object bound before and no table exposes now is dropped; then the tables are
// ready, and the reads over them compile again and run once. An attempt that declares no table drops what its object had
// bound. A set another table exposes is refused, naming both (the tables stay held).
func (a *attempt) bindSets(tables []declaredTable, chordStore *store.ChordStore) error {
	reads := chordStore.Reads
	exposed := map[string]struct{}{}
	for _, each := range tables {
		set := each.handle.Definition.Exposes
		if set == nil {
			continue
		}
		exposed[set.Name] = struct{}{}
		if err := reads.Bind(set.Name, store.Bound{Table: each.handle.Sql.Table, Definition: each.handle.Definition}, a.object); err != nil {
			return err
		}
	}
	for _, set := range reads.BoundBy(a.object) {
		if _, kept := exposed[set]; !kept {
			reads.Unbind(set, a.object)
		}
	}
	for _, each := range tables {
		reads.Ready(each.handle.Sql.Table)
	}
	return nil
}

// declare runs the factory with declarations open; the member check establishes what it returned. A throwing factory
// releases its pins.
func (a *attempt) declare() (implementation, error) {
	a.declaring = true
	defer func() { a.declaring = false }()
	object := a.object
	value, err := tryPlugin(func() (any, error) {
		if object.served.kind == servedLocal {
			return object.served.local(object.params, a)
		}
		// A remote object's identity has its principal; an admitted one's factory gets what its admission allowed.
		if object.served.admission != nil {
			return object.served.admitted(object.params, object.principal, a.allowed.admitted, a)
		}
		return object.served.remote(object.params, object.principal, a)
	})
	if err != nil {
		for _, release := range a.pins {
			release()
		}
		return nil, err
	}
	impl := implementationOf(value.(contracts.MembersImplementation))
	if object.served.kind == servedRemote {
		impl, err = grantedImplementation(object.served.contract, impl, a.grantedSet())
		if err != nil {
			for _, release := range a.pins {
				release()
			}
			return nil, err
		}
	}
	return impl, nil
}

// implementationOf is what a factory returned as the member check takes it: the members by name, state members,
// grantable state builders, methods, keyed members, event members, grantable event builders, and queries, each in name order.
func implementationOf(members contracts.MembersImplementation) implementation {
	var result implementation
	add := func(name string, value any) {
		result = append(result, implementationMember{name: name, value: unwrapMember(value)})
	}
	for _, name := range sortedKeys(members.State) {
		add(name, members.State[name])
	}
	for _, name := range sortedKeys(members.StateBuild) {
		result = append(result, implementationMember{name: name, value: members.StateBuild[name]})
	}
	for _, name := range sortedKeys(members.Methods) {
		add(name, members.Methods[name])
	}
	for _, name := range sortedKeys(members.Keyed) {
		add(name, members.Keyed[name])
	}
	for _, name := range sortedKeys(members.Events) {
		add(name, members.Events[name])
	}
	for _, name := range sortedKeys(members.EventsBuild) {
		result = append(result, implementationMember{name: name, value: members.EventsBuild[name]})
	}
	for _, name := range sortedKeys(members.Queries) {
		add(name, members.Queries[name])
	}
	for _, name := range sortedKeys(members.Ordered) {
		add(name, members.Ordered[name])
	}
	for _, name := range sortedKeys(members.Cached) {
		add(name, members.Cached[name])
	}
	return result
}

func sortedKeys[V any](members map[string]V) []string {
	names := make([]string, 0, len(members))
	for name := range members {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// assertPersistable: persisted data needs a stable identity (P3: a `local` type with empty params, also checked by the
// types) and the host's store; it returns the store.
func (a *attempt) assertPersistable(what string) *store.ChordStore {
	object := a.object
	served := object.served
	contractData, err := contracts.ContractDataOf(served.contract)
	if err != nil {
		panic(err)
	}
	if served.kind != servedLocal || len(contractData.Params.Fields) > 0 {
		panic(declarationError("%s: %s: persist needs a stable identity (a local type with empty params)", object.text, what))
	}
	if object.host.store == nil {
		panic(declarationError("%s: %s: persist needs a store", object.text, what))
	}
	return object.host.store
}

// mustClaim panics with a refused claim (`invalid/args`), which fails the declaring factory.
func (a *attempt) mustClaim(err error) {
	if err != nil {
		panic(err)
	}
}

// admit adds running work (a call, a finish, a reservation) to the drain, with cleanup run once: when it settles (a microtask
// after settle was called), or at teardown if it never does. cleanup may be nil.
func (a *attempt) admit(cleanup func()) (settle func(err error)) {
	return a.admitTo(&a.running, cleanup)
}

// admitRun adds a job run's invocation to the drain at its end (a swap does not wait for it: they finish on their old code,
// slice 7b §8), as admit.
func (a *attempt) admitRun(cleanup func()) (settle func(err error)) {
	if a.runs == nil {
		a.runs = &workSet{}
	}
	return a.admitTo(a.runs, cleanup)
}

// admitTo adds running work to the set of its kind (its calls, routine calls or job invocations: the drain), with cleanup
// run once: when it settles (a microtask after settle was called), or at teardown if it never does.
func (a *attempt) admitTo(set *workSet, cleanup func()) (settle func(err error)) {
	work := &runningWork{work: newNativeWork(), cleanup: cleanup}
	set.list = append(set.list, work)
	return func(err error) {
		work.work.settle(err)
		// `running.then(settled, settled)`: out of the list already means the teardown ran the cleanup.
		a.loop().Queue(func() {
			if at := slices.Index(set.list, work); at >= 0 {
				set.list = slices.Delete(set.list, at, at+1)
				if work.cleanup != nil {
					work.cleanup()
				}
			}
		})
	}
}

// caller is whom this object's own work acts for: a remote object as its principal, a local one as the host; from this host.
func (a *attempt) caller() caller {
	object := a.object
	if object.served.kind == servedRemote {
		return caller{principal: object.principal, incarnation: object.host.incarnation}
	}
	return caller{principal: object.host.principal, incarnation: object.host.incarnation}
}

// broken is the outcome of an activation step that failed `broken` with err, or the abandonment that came first.
func (a *attempt) broken(err error) activation {
	if a.abandoned != nil {
		return *a.abandoned
	}
	return activation{kind: activationFailed, cause: data.FailureCause{Kind: data.FailureBroken, Error: data.AsChordError(err, a.object.text)}}
}

func (a *attempt) declarations() *registryDeclarations {
	if a.registry == nil {
		a.registry = &registryDeclarations{}
	}
	return a.registry
}

func (a *attempt) assertDeclaring(declaration string) {
	if !a.declaring {
		panic(declarationError("%s: self.%s is valid only in the factory", a.object.text, declaration))
	}
}

// awaitTask is `await work()` for work that blocks (a store, a native, a followed runtime): work runs on an owned task of the
// host's loop, outside a section, and its outcome settles the returned promise in a section (the resumption). The loop counts
// the task from here to the end of the section that resumes the promise (a test's join waits for it, host_loop_seam.go),
// unless it waits parked on something the loop does not run (chordctx.Receive, a native's work still running).
//
// Pi continues an `await` in the turn in which the awaited promise resolved: no other task runs between the last statement of
// the awaited function and its awaiter's continuation. Here the last statement of work and the section that settles the promise
// are two sections with others between: work's outcome is what work did (an error, the failures of a close), never a reading of
// the host's state that its reaction acts on. A function that ends by reading the host's state after its last await is
// awaitTail. The sites of both are classified in host_await_guard_test.go.
func awaitTask[T any](host *chordHost, work func() (T, error)) *keyedPromise[T] {
	promise := newKeyedPromise[T](host.loop())
	goTask(host.loop(), work, func() {
		value, err := work()
		host.enter(func() { promise.settle(value, err) })
	})
	return promise
}

// awaitTail is awaitTask for an async function that reads the host's state after its last await (Pi's `open`: `await
// this.#reading.read(...)`, then the check of the reading): work blocks, on an owned task outside a section, and returns
// that code as tail; tail runs in the section that settles the promise, before its reactions run as microtasks of that
// section, so what it read is what the reaction acts on. The forced Go mechanic: a Go task that blocks and then reads in a
// section of its own leaves a gap before the section that settles its promise, where Pi has none. A tail that fails returns
// its failure as its value.
func awaitTail[T any](host *chordHost, work func() (tail func() T)) *keyedPromise[T] {
	promise := newKeyedPromise[T](host.loop())
	goTask(host.loop(), work, func() {
		tail := work()
		host.enter(func() { promise.resolve(tail()) })
	})
	return promise
}

// runParallel runs every work at once and returns when all returned (`Promise.all` of promises that never reject). Each work
// is a task of the loop of its own (a test's `delivered()` waits for it as for any), and the caller, a task as well, waits parked
// for them.
func runParallel(loop sectionLoop, works []func()) {
	var wait sync.WaitGroup
	var running atomic.Int64
	wait.Add(len(works))
	running.Store(int64(len(works)))
	for _, work := range works {
		goTask(loop, work, func() {
			defer wait.Done()
			defer running.Add(-1)
			work()
		})
	}
	resume := parking.Idle(func() bool { return running.Load() == 0 })
	wait.Wait()
	resume()
}

// joinArrow joins labels with ` → ` (a dependency cycle's message).
func joinArrow(labels []string) string {
	var text strings.Builder
	for index, label := range labels {
		if index > 0 {
			text.WriteString(" → ")
		}
		text.WriteString(label)
	}
	return text.String()
}

// errNotWatchable is returned for a source that has no Chord watch.
var errNotWatchable = errors.New("not a Chord watchable")

// exposedWatchable is a state source of this package as a `chord.Watchable[delta.JsonValue]`: what `Self.Derive` returns and
// what any state source is as an Implementation's state member (Expose). Its Value is the source's value, nil while it
// fails (Pi's getter throws); Watch is the source's own.
type exposedWatchable struct{ source any }

// Expose is a Chord JSON source of this package (a *documents.Singleton, a derive, a reference member, a followed source, a
// constant) as a `chord.Watchable[delta.JsonValue]`: it is how a factory puts it in Implementation.State, and a source of
// another derive, routine or contribution. Chord follows what it wraps, not the wrapper.
func Expose(source any) chord.Watchable[delta.JsonValue] { return &exposedWatchable{source: source} }

// Value is the source's value; nil while it fails.
func (e *exposedWatchable) Value() delta.JsonValue {
	resolved, err := resolveWatchable(e.source)
	if err != nil || resolved == nil {
		return nil
	}
	value, err := resolved.Value()
	if err != nil {
		return nil
	}
	return value
}

// Watch is the source's watch.
func (e *exposedWatchable) Watch(ctx context.Context) (chord.WatchHandle[delta.JsonValue], error) {
	watcher, ok := e.source.(JSONSource)
	if !ok {
		return nil, errNotWatchable
	}
	return watcher.Watch(ctx)
}

// exposedKeyed is a keyed document handle (or a reference's keyed member) as a `contracts.KeyedWatchable`.
type exposedKeyed struct{ handle any }

// ExposeKeyed is a keyed document handle (a *documents.Keyed, a reference's keyed member) as a
// `contracts.KeyedWatchable[delta.JsonValue]`: how a factory puts it in Implementation.Keyed.
func ExposeKeyed(handle any) contracts.KeyedWatchable[delta.JsonValue] {
	return &exposedKeyed{handle: handle}
}

func (e *exposedKeyed) keyed() documents.KeyedHandle {
	handle, ok := e.handle.(documents.KeyedHandle)
	if !ok {
		panic(errNotWatchable)
	}
	return handle
}

// Get is the document at key; found is false when absent.
func (e *exposedKeyed) Get(ctx context.Context, key any) (delta.JsonValue, bool, error) {
	value, err := e.keyed().Get(ctx, key)
	if err != nil || value == nil {
		return nil, false, err
	}
	return value, true, nil
}

// Watch is a watch of the document at key that follows its address.
func (e *exposedKeyed) Watch(ctx context.Context, key any) (chord.WatchHandle[delta.JsonValue], error) {
	return e.keyed().Watch(ctx, key)
}

// At is, in a factory only, the document at key as a watchable.
func (e *exposedKeyed) At(key any) chord.Watchable[delta.JsonValue] {
	source, err := e.keyed().At(key)
	if err != nil {
		panic(err)
	}
	return Expose(source)
}

// unwrapMember is what an exposed source wraps: Chord follows the source, not its wrapper; any other value is itself.
func unwrapMember(value any) any {
	switch wrapped := value.(type) {
	case *exposedWatchable:
		return wrapped.source
	case *exposedKeyed:
		return wrapped.handle
	case stateWatchable:
		// `ref.state` for a caller outside the host's sections wraps its source in a section; a derive reads the source
		// itself, in the sections it computes in.
		return wrapped.inner
	}
	return value
}
