package host

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/MichaelKinsy/PiG/chord"
	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/documents"
	"github.com/MichaelKinsy/PiG/chord/next/registries"
	"github.com/MichaelKinsy/PiG/chord/next/state"
	"github.com/MichaelKinsy/PiG/chord/next/store"
)

// Ports packages/chord/src/host/staging.ts. Staging (slice 7b §2, per plugin since slice 7c): one plugin's setup run and
// checked (`stagePlugin`), staged plugins merged into one table (`addStaged`), and a recording `self` that runs an object's
// new factory with every declaration check an attempt makes and no effect (`recordFactory`).
//
// Forced Go differences. Pi's `Map`s are insertion ordered: `namedMap` keeps that order. A declaration that throws in Pi
// panics in Go (Self's methods return no error), and the factory runs under tryPlugin, as an attempt's does. Pi's handles of
// a recording `self` are one `Proxy` that gives itself back for every property and call (INERT): Go's are typed inert values
// that are safe to use (a document handle of the recording's own sealed documents, whose reads return `not_ready`, as an
// attempt's in its factory do before activation, and whose changes are refused `released`; a `*store.TableHandle` whose reads
// and queries return errInert; a never-bound `*Reference`, constants, an inert writable, native and job), so a factory
// that reads or calls one while staging neither panics nor reaches anything.

// pluginNamePattern is an npm package name, scoped or not.
var pluginNamePattern = regexp.MustCompile(`^(?:@[a-z0-9~-][a-z0-9._~-]*/)?[a-z0-9~-][a-z0-9._~-]*$`)

// IsPluginName reports whether name is a valid plugin name: an npm package name, scoped or not (the plugins component checks
// it too).
func IsPluginName(name string) bool { return pluginNamePattern.MatchString(name) }

// namedMap is a map by name that iterates in insertion order (Pi's `Map<string, V>`).
type namedMap[V any] struct {
	names  []string
	values map[string]V
}

func newNamedMap[V any]() *namedMap[V] { return &namedMap[V]{values: map[string]V{}} }

func (m *namedMap[V]) get(name string) (V, bool) {
	value, ok := m.values[name]
	return value, ok
}

func (m *namedMap[V]) has(name string) bool {
	_, ok := m.values[name]
	return ok
}

// set sets name; a new name goes last, an old one keeps its place.
func (m *namedMap[V]) set(name string, value V) {
	if _, ok := m.values[name]; !ok {
		m.names = append(m.names, name)
	}
	m.values[name] = value
}

// delete removes name.
func (m *namedMap[V]) delete(name string) {
	if _, ok := m.values[name]; !ok {
		return
	}
	delete(m.values, name)
	for at, each := range m.names {
		if each == name {
			m.names = append(m.names[:at:at], m.names[at+1:]...)
			break
		}
	}
}

func (m *namedMap[V]) len() int { return len(m.names) }

// keys are the names in insertion order (not a copy: do not change it).
func (m *namedMap[V]) keys() []string { return m.names }

// stagedRegistry is a registry a staged plugin serves: the defining plugin, the token and its provider.
type stagedRegistry struct {
	plugin   string
	registry registries.Registry[any, any]
	provider registries.RegistryProvider[any, any]
}

// stagedPlugin is one plugin's setup, run and checked: what it serves and contributes, nothing published yet.
type stagedPlugin struct {
	name string
	// types are the served types by name, each with its plugin, factory, provider (its `accepts` checked) and `linger`.
	types *namedMap[*served]
	// registries are the served registries by name.
	registries *namedMap[stagedRegistry]
	// contributions are the facet contributions, in the setup's order.
	contributions []facetContribution
}

// staged is a plugin set's staged plugins, merged: what they serve, by name, and each plugin's own table.
type staged struct {
	types      *namedMap[*served]
	registries *namedMap[stagedRegistry]
	plugins    *namedMap[*stagedPlugin]
}

// checkPluginNames is the error for the first plugin of facets whose name is no npm package name: a programming error, so
// `load` and `reload` fail before they change anything (decision "Mistakes that wait are reported at once" (d)).
func checkPluginNames(facets []HostFacet) error {
	for _, facet := range facets {
		if !IsPluginName(facet.Name) {
			return fmt.Errorf("%q is not a valid plugin name", facet.Name)
		}
	}
	return nil
}

// emptyStaged is a staged table with nothing in it.
func emptyStaged() *staged {
	return &staged{types: newNamedMap[*served](), registries: newNamedMap[stagedRegistry](), plugins: newNamedMap[*stagedPlugin]()}
}

// stagePlugin runs one plugin's setup and checks what it declared: its name (an npm name, checked by checkPluginNames before), a type or registry it serves
// twice, a remote type on a host without a principal or address, every provider's `accepts` (`checkAccepts`) and every
// registry provider's shape. It returns the first error, naming the plugin.
func stagePlugin(plugin HostFacet, host *chordHost) (*stagedPlugin, error) {
	name := plugin.Name
	types := newNamedMap[*served]()
	registryTable := newNamedMap[stagedRegistry]()
	var contributions []facetContribution
	_, err := tryPlugin(func() (any, error) {
		if !plugin.Facet.hasSetup() {
			return nil, errors.New("the facet has no setup")
		}
		set, err := setUp(name, plugin.Facet, host.References, host.principalKeyOf)
		if err != nil {
			return nil, err
		}
		for _, entry := range set.served {
			if err := stageEntry(name, entry, types, registryTable, host); err != nil {
				return nil, err
			}
		}
		contributions = set.contributions
		return nil, nil
	})
	if err != nil {
		return nil, named(err, fmt.Sprintf("plugin %q", name))
	}
	return &stagedPlugin{name: name, types: types, registries: registryTable, contributions: contributions}, nil
}

// addStaged merges plugin into table; a type or registry another plugin serves there already refuses it (its error
// returned, nothing merged).
func addStaged(table *staged, plugin *stagedPlugin) error {
	for _, name := range plugin.types.keys() {
		if other, ok := table.types.get(name); ok {
			return fmt.Errorf("plugin %q: %s is served twice (plugin %q)", plugin.name, name, other.plugin)
		}
	}
	for _, name := range plugin.registries.keys() {
		if other, ok := table.registries.get(name); ok {
			return fmt.Errorf("plugin %q: registry %s is served twice (plugin %q)", plugin.name, name, other.plugin)
		}
	}
	for _, name := range plugin.types.keys() {
		entry, _ := plugin.types.get(name)
		table.types.set(name, entry)
	}
	for _, name := range plugin.registries.keys() {
		entry, _ := plugin.registries.get(name)
		table.registries.set(name, entry)
	}
	table.plugins.set(plugin.name, plugin)
	return nil
}

// stageEntry stages one served entry of plugin into its tables: a registry's provider, or a type as `served`.
func stageEntry(plugin string, entry servedEntry, types *namedMap[*served], registryTable *namedMap[stagedRegistry], host *chordHost) error {
	if entry.kind == servedRegistry {
		if registryTable.has(entry.registry.Name) {
			return fmt.Errorf("registry %s is served twice", entry.registry.Name)
		}
		if err := registries.CheckProvider(entry.registry.Name, entry.provider); err != nil {
			return err
		}
		registryTable.set(entry.registry.Name, stagedRegistry{plugin: plugin, registry: entry.registry, provider: entry.provider})
		return nil
	}
	contract := entry.contract
	if types.has(contract.Name) {
		return fmt.Errorf("%s is served twice", contract.Name)
	}
	// A client serves only local types (§3): a remote object is owned by a principal of the host serving it.
	if contract.Kind == contracts.KindRemote && host.principal == nil {
		return fmt.Errorf("%s: a host without a principal serves only local types", contract.Name)
	}
	// A remote object lives on the host its `hostAddress` names: only a host with an address can be that host.
	if contract.Kind == contracts.KindRemote && host.address == nil {
		return fmt.Errorf("%s: a host without an address serves only local types", contract.Name)
	}
	provider, err := data.BindProvider(contract, entry.options.Accepts)
	if err != nil {
		return err
	}
	contractData, err := contracts.ContractDataOf(contract)
	if err != nil {
		return err
	}
	admission, err := servedAdmissionOf(contract, contractData.Admission, entry.options.Admit)
	if err != nil {
		return err
	}
	var local LocalFactory
	var remote RemoteFactory
	var admitted AdmittedFactory
	kind := servedLocal
	switch {
	case contract.Kind == contracts.KindLocal:
		factory, ok := entry.factory.(LocalFactory)
		if !ok {
			return fmt.Errorf("%s: a local type is served with a LocalFactory, not %T", contract.Name, entry.factory)
		}
		local = factory
	case admission != nil:
		factory, ok := entry.factory.(AdmittedFactory)
		if !ok {
			return fmt.Errorf("%s: an admitted type is served with an AdmittedFactory, not %T", contract.Name, entry.factory)
		}
		kind, admitted = servedRemote, factory
	default:
		factory, ok := entry.factory.(RemoteFactory)
		if !ok {
			return fmt.Errorf("%s: a remote type is served with a RemoteFactory, not %T", contract.Name, entry.factory)
		}
		kind, remote = servedRemote, factory
	}
	types.set(contract.Name, &served{
		kind:         kind,
		plugin:       plugin,
		provider:     provider,
		linger:       durationOr(entry.options.Linger, 0),
		traced:       !entry.options.Untraced,
		contract:     contract,
		local:        local,
		remote:       remote,
		admitted:     admitted,
		admission:    admission,
		hostLifetime: contract.Kind == contracts.KindLocal && len(contractData.Params.Fields) == 0,
	})
	return nil
}

// servedAdmissionOf is a served type's admission (slice 14 §2.1, slice 15 §1.2; declaration policy): a remote contract
// that declares an `admission`, grantable members or flags is served with `admit`, and only such a contract is; anything
// else refuses the plugin. Its fingerprint covers the admission's schema and the names it may grant: what staging compares.
func servedAdmissionOf(contract *contracts.Contract, declared *contracts.AdmissionData, admit Admit) (*servedAdmission, error) {
	cur, err := contracts.CurrentVersion(contract)
	if err != nil {
		return nil, err
	}
	takes := declared != nil || len(cur.Ticks) > 0
	if !takes && admit == nil {
		return nil, nil
	}
	if contract.Kind == contracts.KindLocal {
		return nil, fmt.Errorf("%s: only a remote type takes an admission (admit)", contract.Name)
	}
	if !takes {
		return nil, fmt.Errorf("%s: admit needs an admission or ticks in the contract", contract.Name)
	}
	if admit == nil {
		return nil, fmt.Errorf("%s: its contract takes an admission (its admission or ticks): serve it with admit", contract.Name)
	}
	var admFp delta.JsonValue
	if declared != nil {
		admFp = declared.Fingerprint
	}
	fp, err := contracts.FingerprintOf(delta.JsonObjectOf("admission", admFp, "ticks", contracts.TicksNormal(cur.Ticks)))
	if err != nil {
		return nil, err
	}
	// Plugin code: what it returns is checked when an attempt runs it.
	return &servedAdmission{admit: admit, fingerprint: fp}, nil
}

// Recorded is what a recorded factory declared: what a reload's fate and checks need, nothing activated.
type Recorded struct {
	documents     []documents.AnyDefinition
	tables        []*store.TableDefinition
	jobs          []*JobDefinition
	contributions []registries.Registry[any, any]
	// requests are its requests: the types it gets (`self.get`, with their checked params) and the registries it reads
	// (`self.registry`).
	requests []request
}

// requestKind tells what a recorded request asks for.
type requestKind uint8

const (
	// requestType is a type and its params (`self.get`).
	requestType requestKind = iota
	// requestRegistry is a registry (`self.registry`).
	requestRegistry
)

// request is a recorded request, with the contract version it was made at: a type and its params, or a registry.
type request struct {
	kind     requestKind
	contract *contracts.Contract
	params   *delta.JsonObject
	registry registries.Registry[any, any]
}

// recordFactory runs served's factory for object (its params and principal) against a recording `self` and returns what it
// declared. Every declaration check an attempt makes runs, without effects (declared twice; persisted data in a type
// without a stable identity, on a host without a store, or claimed by another owner; contributions outside host-lifetime
// objects, or twice; `retryOn` sources that do not outlive the attempt; params; a document or job declared at an older
// version than the object's, or at its version with another schema); an error is the factory's. Handles it hands out are
// inert, except registry values (the host's own, which `retryOn` checks by kind).
func recordFactory(object *chordObject, entry *served, ctx context.Context) (Recorded, error) {
	recording := &recordingSelf{object: object, served: entry, ctx: ctx, declaring: true, documents: newNamedMap[documents.AnyDefinition](),
		tables: newNamedMap[*store.TableDefinition](), jobs: newNamedMap[*JobDefinition](), contributions: newNamedMap[registries.Registry[any, any]]()}
	_, err := tryPlugin(func() (any, error) {
		defer func() { recording.declaring = false }()
		if entry.kind == servedLocal {
			impl, err := entry.local(object.params, recording)
			if err != nil {
				return nil, err
			}
			if err := recording.checkReturned(implementationOf(impl)); err != nil {
				return nil, err
			}
			return impl, nil
		}
		// A remote object's identity has its principal.
		if entry.admission == nil {
			impl, err := entry.remote(object.params, object.principal, recording)
			if err != nil {
				return nil, err
			}
			if err := recording.checkReturned(implementationOf(impl)); err != nil {
				return nil, err
			}
			return impl, nil
		}
		// An admitted type (slice 14 §2.5): its new `admit` runs first, against what an admission declares with; its new factory
		// is rehearsed with the object's admitted value only when it was decided under an admission schema of the new one's
		// fingerprint (otherwise a limit accepted: its declaration errors appear at its activation, its requests are not
		// recorded).
		if _, err := entry.admission.admit(object.params, object.principal, recording); err != nil {
			return nil, err
		}
		if admitted := object.admittedValue(); admitted != nil && admitted.fingerprint == entry.admission.fingerprint {
			impl, err := entry.admitted(object.params, object.principal, admitted.admitted, recording)
			if err != nil {
				return nil, err
			}
			grantedImpl, err := grantedImplementation(entry.contract, implementationOf(impl), admitted.granted)
			if err != nil {
				return nil, err
			}
			if err := recording.checkReturned(grantedImpl); err != nil {
				return nil, err
			}
			return impl, nil
		}
		return nil, nil
	})
	if err != nil {
		return Recorded{}, named(err, fmt.Sprintf("plugin %q, %s", entry.plugin, object.text))
	}
	return recording.recorded(), nil
}

// named is a staging error naming where it happened (what): its message prefixed, the error itself its cause.
func named(err error, what string) error {
	return &namedError{message: what + ": " + err.Error(), cause: err}
}

// namedError is an error with a prefixed message that unwraps to its cause.
type namedError struct {
	message string
	cause   error
}

func (e *namedError) Error() string { return e.message }
func (e *namedError) Unwrap() error { return e.cause }

// recordingSelf is a factory's `self` during staging: it records declarations and checks them; it activates nothing.
type recordingSelf struct {
	declaring     bool
	object        *chordObject
	served        *served
	ctx           context.Context
	documents     *namedMap[documents.AnyDefinition]
	tables        *namedMap[*store.TableDefinition]
	jobs          *namedMap[*JobDefinition]
	contributions *namedMap[registries.Registry[any, any]]
	requests      []request
	// listed are the names of the lists the factory declared; made by the first.
	listed map[string]struct{}
	// inert are the documents of the handles State returns and token their seal token; made by the first.
	inert *documents.Documents
	token *documents.SealToken
	// graph records derive/reader/list/followed-reference nodes for checkListRule during staging.
	graph map[any]*readNode
	// ownOrdered is what this recording's self.Ordered returned (one per recording; D232 6a/6c).
	ownOrdered *OrderedSource
	// caches holds caches declared during staging so specs and cached members are validated without loading (ERNDL-1354).
	caches *attemptCaches
}

func (r *recordingSelf) recordedHandle(node *readNode) chord.Watchable[delta.JsonValue] {
	h := state.ConstantOf[delta.JsonValue](nil)
	if r.graph == nil {
		r.graph = map[any]*readNode{}
	}
	r.graph[h] = node
	return h
}

func (r *recordingSelf) checkReturned(impl implementation) error {
	if impl == nil {
		return nil
	}
	cur, err := contracts.CurrentVersion(r.served.contract)
	if err != nil {
		return err
	}
	stateEntries := make([]memberEntry, 0, cur.Members.State.Len())
	for _, member := range cur.Members.State.Keys() {
		stateEntries = append(stateEntries, memberEntry{name: member, source: impl.own(member)})
	}
	if err := checkListRule(stateEntries, cur.Followed, func(node any) *readNode {
		if r.graph != nil {
			if found, ok := r.graph[node]; ok {
				return found
			}
		}
		if rs, ok := unwrapMember(node).(*referenceSource); ok {
			if fm := rs.followedMember(); fm != nil {
				return followedMemberReadNode(fm.member, fm.reference.label())
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for member := range cur.Members.Ordered.All() {
		value := impl.own(member)
		if _, isRef := value.(*ReferenceOrdered); isRef {
			return reexposedOrdered(member)
		}
		src, ok := value.(*OrderedSource)
		if r.ownOrdered == nil || !ok || src != r.ownOrdered {
			return notOwnOrdered(member)
		}
	}
	if cur.Members.Cached != nil && cur.Members.Cached.Len() > 0 {
		if _, err := checkCached(cur.Members.Cached, impl.own, r.caches); err != nil {
			return err
		}
	}
	return nil
}

var _ StoreSelf = (*recordingSelf)(nil)

func (r *recordingSelf) recorded() Recorded {
	out := Recorded{requests: r.requests}
	for _, name := range r.documents.keys() {
		definition, _ := r.documents.get(name)
		out.documents = append(out.documents, definition)
	}
	for _, name := range r.tables.keys() {
		definition, _ := r.tables.get(name)
		out.tables = append(out.tables, definition)
	}
	for _, name := range r.jobs.keys() {
		definition, _ := r.jobs.get(name)
		out.jobs = append(out.jobs, definition)
	}
	for _, name := range r.contributions.keys() {
		registry, _ := r.contributions.get(name)
		out.contributions = append(out.contributions, registry)
	}
	return out
}

// State implements Self.
func (r *recordingSelf) Document(definition documents.AnyDefinition) any {
	r.assertDeclaring("document")
	what := `document "` + definition.Name + `"`
	if r.documents.has(definition.Name) {
		panic(declarationError("%s: %s is declared twice", r.object.text, what))
	}
	if definition.Persist {
		r.assertClaimable(what, "chord")
	}
	if err := r.object.documents.Check(definition); err != nil {
		panic(err)
	}
	r.documents.set(definition.Name, definition)
	// Pi's INERT answers `self.state(D).value`, `.change(...)` and every other use of the handle, none of which touches
	// anything. The handle here is a real one of the recording's own documents (not the object's: the object's slots
	// stay as they are): a read is the `not_ready` error an attempt's own read in its factory is, before activation, and
	// a change or retire is refused `released` (the documents are sealed).
	handle, err := r.inertDocuments().Declare(definition, r.token, r)
	if err != nil {
		panic(err)
	}
	return handle
}

// inertDocuments is the documents the recording's handles are of: the object's, as a copy that never activates, whose
// transactions are refused (sealed) and whose failures and store are none.
func (r *recordingSelf) inertDocuments() *documents.Documents {
	if r.inert == nil {
		r.inert = documents.NewDocuments(&recordingDocuments{objectDocuments{objectClock{object: r.object}}})
		r.inert.Seal()
		r.token = documents.NewSealToken()
	}
	return r.inert
}

// At implements documents.KeyDeclarer: `state(D).at(key)` of a recorded factory is a source of the recording's own
// documents (Pi's INERT), pinned for no one.
func (r *recordingSelf) At(slot *documents.KeyedSlot, key string) (*documents.KeySource, error) {
	r.assertDeclaring("document(...).at")
	if _, err := slot.Pin(key, r.ctx); err != nil {
		return nil, err
	}
	return slot.KeySourceOf(key), nil
}

// recordingDocuments is the owner of a recording's documents: the object's label, batch and context, but no store and a
// failure that fails nothing.
type recordingDocuments struct{ objectDocuments }

// Store implements documents.DocumentsOwner: none, so nothing persists.
func (*recordingDocuments) Store() (*store.ChordStore, string, bool) { return nil, "", false }

// Fail implements documents.DocumentsOwner: a recorded factory fails nothing.
func (*recordingDocuments) Fail(*data.ChordError) {}

// inertTableOwner is the owner of a recording's table handles: never live, so every read and query returns errInert.
type inertTableOwner struct{ label string }

func (o inertTableOwner) Label() string         { return o.label }
func (o inertTableOwner) Scope() any            { return nil }
func (o inertTableOwner) AssertLive() error     { return errInert }
func (o inertTableOwner) Fail(*data.ChordError) {}

// Table implements StoreSelf.
func (r *recordingSelf) Table(definition *store.TableDefinition) store.Table {
	r.assertDeclaring("table")
	chordStore := r.assertPersistable(`table "` + definition.Name + `"`)
	if r.tables.has(definition.Name) {
		panic(declarationError(`%s: table "%s" is declared twice`, r.object.text, definition.Name))
	}
	object := r.object
	sqlName := store.TableSqlName(object.served.contract.Name, definition.Name)
	if err := chordStore.Claims.AssertTable(sqlName, object); err != nil {
		panic(err)
	}
	exposers := make([]store.Exposer, 0, r.tables.len())
	for _, name := range r.tables.keys() {
		declared, _ := r.tables.get(name)
		exposers = append(exposers, store.Exposer{Name: declared.Name, Exposes: declared.Exposes})
	}
	if err := store.CheckExposedOnce(store.Exposer{Name: definition.Name, Exposes: definition.Exposes}, exposers, object.text); err != nil {
		panic(err)
	}
	r.tables.set(definition.Name, definition)
	// A handle whose reads and queries return errInert (its owner is never live): nothing reaches the store.
	return store.NewTableHandle(definition, sqlName, chordStore, inertTableOwner{label: object.text})
}

// Query implements StoreSelf: a live query over a table this factory declared (its handle is inert: the query names the
// table), limited.
func (r *recordingSelf) Query(_ store.Table, q *store.Query, limit int64) chord.Watchable[delta.JsonValue] {
	r.assertDeclaring("query")
	label := r.object.text
	table, declared := r.tables.get(q.Table.Name)
	if !declared || table != q.Table {
		panic(undeclaredTable(label, "query"))
	}
	if err := store.CheckLiveQuery(table, q, limit, label); err != nil {
		panic(err)
	}
	return state.ConstantOf[delta.JsonValue](nil)
}

// inertNamed is what a recording's `self.queries` returns for each name: what readers take, and `self.query` does not (Pi's
// INERT_NAMED). A page of it reads nothing.
type inertNamed struct{}

func (inertNamed) Page(delta.JsonValue, int64, context.Context, contracts.QueryPageOptions) (contracts.QueryPage[delta.JsonValue], error) {
	return contracts.QueryPage[delta.JsonValue]{}, errInert
}

// Queries implements StoreSelf: the checks an attempt makes on its declarations (`read-declarations.ts`), then inert named
// queries. Staging has no effects: nothing is compiled, read or bound.
// Cache implements StoreSelf during staging (ERNDL-1354): checks the cache spec against the declared table without loading.
func (r *recordingSelf) Cache(given store.Table, spec store.CacheSpec) *store.TableCache {
	r.assertDeclaring("cache")
	label := r.object.text
	handle, ok := given.(*store.TableHandle)
	if !ok || handle == nil {
		panic(undeclaredTable(label, "cache"))
	}
	definition, ok := r.tables.get(handle.Definition.Name)
	if !ok || definition != handle.Definition {
		panic(undeclaredTable(label, "cache"))
	}
	chordStore := r.assertPersistable(`cache of "` + definition.Name + `"`)
	if r.caches == nil {
		r.caches = newAttemptCaches(chordStore, store.NewCommitFeed())
	}
	sqlName := store.TableSqlName(r.served.contract.Name, definition.Name)
	cache, err := r.caches.declare(definition, sqlName, spec, label)
	if err != nil {
		panic(err)
	}
	return cache
}

// SubscribeCommit implements StoreSelf during staging (ERNDL-1389): inert.
func (r *recordingSelf) SubscribeCommit(_ store.CommitListener) {
	r.assertDeclaring("subscribeCommit")
}

func (r *recordingSelf) Queries(given store.Table, _ QueriesOptions, builders map[string]QueryBuilder) map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue] {
	r.assertDeclaring("queries")
	label := r.object.text
	handle, _ := given.(*store.TableHandle)
	// A recorded handle says what it stands for: a table this recording declared.
	if handle == nil {
		panic(undeclaredTable(label, "queries"))
	}
	if _, recorded := handle.Owner.(inertTableOwner); !recorded || !r.tables.has(handle.Definition.Name) {
		panic(undeclaredTable(label, "queries"))
	}
	checked, err := namedBuilders(label, builders)
	if err != nil {
		panic(err)
	}
	named := make(map[string]contracts.NamedQuery[delta.JsonValue, delta.JsonValue], len(checked))
	for _, each := range checked {
		named[each.name] = inertNamed{}
	}
	return named
}

// LiveQuery implements Self: the checks an attempt makes on its declaration (the page size, the query given), no read.
func (r *recordingSelf) LiveQuery(query contracts.NamedQuery[delta.JsonValue, delta.JsonValue], args any, first int64) chord.Watchable[delta.JsonValue] {
	r.assertDeclaring("liveQuery")
	if err := firstOf(r.object.text, "liveQuery", first); err != nil {
		panic(err)
	}
	r.checkNamed(query, "liveQuery")
	return r.recordedHandle(&readNode{kind: readNodeReads, sources: []any{args}})
}

// Count implements Self.
func (r *recordingSelf) Count(query contracts.NamedQuery[delta.JsonValue, delta.JsonValue], args any) chord.Watchable[delta.JsonValue] {
	r.assertDeclaring("count")
	r.checkNamed(query, "count")
	return r.recordedHandle(&readNode{kind: readNodeReads, sources: []any{args}})
}

// List implements Self: the checks an attempt makes on its declaration (the page size, the one source, the name, the query
// given), no read, no bookmark touched.
func (r *recordingSelf) List(name string, sources []ListSource, options ...ListOptions) *ListHandle {
	r.assertDeclaring("list")
	label := r.object.text
	pages, err := pagesOf(label, options)
	if err != nil {
		panic(err)
	}
	source, err := oneSource(label, sources)
	if err != nil {
		panic(err)
	}
	if r.listed == nil {
		r.listed = map[string]struct{}{}
	}
	if err := listName(label, name, r.listed); err != nil {
		panic(err)
	}
	r.checkNamed(source.Query, `list "`+name+`"`)
	val := r.recordedHandle(listReadNode(name, nil))
	h := &ListHandle{value: val}
	if !pages.Whole {
		h.more = func(context.Context) error { return errInert }
	}
	return h
}

// ListOrdered implements Self (ERNDL-1317).
func (r *recordingSelf) ListOrdered(name string, rows OrderedRows, options ...ListOptions) *ListHandle {
	r.assertDeclaring("list")
	label := r.object.text
	pages, err := pagesOf(label, options)
	if err != nil {
		panic(err)
	}
	if r.ownOrdered != nil {
		if src, ok := rows.(*OrderedSource); ok && src == r.ownOrdered {
			panic(ownOrderedRefused(label))
		}
	}
	if _, isRef := rows.(*ReferenceOrdered); !isRef {
		panic(declarationError("%s: self.list: a reference's ordered member, or one source, [[namedQuery, args]]", label))
	}
	if r.listed == nil {
		r.listed = map[string]struct{}{}
	}
	if err := listName(label, name, r.listed); err != nil {
		panic(err)
	}
	val := r.recordedHandle(listReadNode(name, nil))
	h := &ListHandle{value: val}
	if !pages.Whole {
		h.more = func(context.Context) error { return errInert }
	}
	return h
}

// Ordered implements Self (ERNDL-1317).
func (r *recordingSelf) Ordered(_ FollowAttach[[]delta.JsonValue], _ ...OrderedSourceOptions) *OrderedSource {
	r.assertDeclaring("ordered")
	if r.ownOrdered == nil {
		r.ownOrdered = &OrderedSource{}
	}
	return r.ownOrdered
}

// OrderedOver implements Self during staging (ERNDL-1399).
func (r *recordingSelf) OrderedOver(over any, _ OrderedOverAttach, _ ...OrderedSourceOptions) *OrderedSource {
	r.assertDeclaring("ordered")
	if _, ok := over.(inertWritable); !ok {
		panic(notWritableOrdered(r.object.text))
	}
	if r.ownOrdered == nil {
		r.ownOrdered = &OrderedSource{}
	}
	return r.ownOrdered
}

// checkNamed refuses what a reader was given when it cannot be a named query: a table, or no handle of this recording (a
// recorded `Queries`' or an inert reference's).
func (r *recordingSelf) checkNamed(query contracts.NamedQuery[delta.JsonValue, delta.JsonValue], declaration string) {
	switch query.(type) {
	case inertNamed, *ReferenceQuery:
		return
	}
	panic(namedQueryExpected(r.object.text, declaration))
}

// Derive implements Self.
func (r *recordingSelf) Derive(sources []any, _ func(values []any) (delta.JsonValue, error)) chord.Watchable[delta.JsonValue] {
	r.assertDeclaring("derive")
	return r.recordedHandle(&readNode{kind: readNodeReads, sources: sources})
}

// Get implements Self.
func (r *recordingSelf) Get(typ *contracts.Contract, params *delta.JsonObject) *Reference {
	r.assertDeclaring("get")
	checked, err := checkParams(typ, params, r.ctx)
	if err != nil {
		panic(err)
	}
	r.requests = append(r.requests, request{kind: requestType, contract: typ, params: checked.params})
	// A reference nothing binds and nothing indexes: inert, whatever its members are asked (its `at(key)` too: Pi's INERT takes any call).
	host := r.object.host
	inert, err := host.reference(typ, r.object, host.own(), GetOptions{})
	if err != nil {
		panic(err)
	}
	return inert.reference
}

// Registry implements Self: the host's own value (an attempt declares the same one): `retryOn` checks its kind.
func (r *recordingSelf) Registry(registry registries.Registry[any, any]) *registries.RegistryValueSource {
	r.assertDeclaring("registry")
	r.requests = append(r.requests, request{kind: requestRegistry, registry: registry})
	return r.object.host.registryRecord(registry.Name).Value(registry.Version)
}

// Writable implements Self.
func (r *recordingSelf) Writable(any) state.Writable[any] {
	r.assertDeclaring("writable")
	return inertWritable{}
}

// Events implements Self: an inert event source (Pi's INERT): Emit does nothing, On gives a subscription that stops nothing.
func (r *recordingSelf) Events() contracts.EventSource[delta.JsonValue] {
	r.assertDeclaring("events")
	return inertEvents{}
}

// inertEvents is a recording's event source: nothing is emitted or delivered.
type inertEvents struct{}

func (inertEvents) Emit(delta.JsonValue) error { return nil }

func (inertEvents) On(func(contracts.EventDelivery[delta.JsonValue]), context.Context) (contracts.EventSubscription, error) {
	return inertEventSubscription{}, nil
}

type inertEventSubscription struct{}

func (inertEventSubscription) Stop() {}

// RetryOn implements Self.
func (r *recordingSelf) RetryOn(sources ...any) {
	r.assertDeclaring("retryOn")
	for _, source := range sources {
		if _, err := retrySource(unwrapMember(source), r.object.text); err != nil {
			panic(err)
		}
	}
}

// Contribute implements StoreSelf.
func (r *recordingSelf) Contribute(registry registries.Registry[any, any], _ any) {
	r.assertDeclaring("contribute")
	entry := r.served
	label := r.object.text
	// R21: plugin code is bundled without type checks.
	if entry.kind != servedLocal || !entry.hostLifetime {
		panic(declarationError("%s: self.contribute is valid only in a local type with empty params", label))
	}
	if r.contributions.has(registry.Name) {
		panic(declarationError("%s: registry %s is contributed to twice", label, registry.Name))
	}
	r.contributions.set(registry.Name, registry)
}

// Open implements Self.
func (r *recordingSelf) Open(
	func(ctx context.Context) (any, error),
	func(value any, reason NativeCloseReason, ctx context.Context) error,
	...NativeOptions,
) Native[any] {
	r.assertDeclaring("open")
	return inertNative{}
}

// Tx implements Self.
func (r *recordingSelf) Tx(func(tx documents.Tx) (any, error), context.Context) (any, error) {
	panic(declarationError("%s: self.tx runs in calls, not in a factory", r.object.text))
}

// Follow implements Self.
func (r *recordingSelf) Follow(FollowAttach[delta.JsonValue]) chord.Watchable[delta.JsonValue] {
	r.assertDeclaring("follow")
	return state.ConstantOf[delta.JsonValue](nil)
}

// FollowOver implements Self.
func (r *recordingSelf) FollowOver(over any, _ FollowOverAttach[any, delta.JsonValue]) chord.Watchable[delta.JsonValue] {
	r.assertDeclaring("follow")
	if _, err := followedOver(over, r.object.text); err != nil {
		panic(err)
	}
	return state.ConstantOf[delta.JsonValue](nil)
}

// On implements Self.
func (r *recordingSelf) On(JSONSource, OnHandler[delta.JsonValue]) { r.assertDeclaring("on") }

// OnNative implements Self.
func (r *recordingSelf) OnNative(NativeSource, OnNativeHandler[any]) { r.assertDeclaring("on") }

// OnLive implements Self.
func (r *recordingSelf) OnLive(OnLiveHandler) { r.assertDeclaring("onLive") }

// Job implements Self.
func (r *recordingSelf) Job(definition *JobDefinition, _ JobImplementation) JobHandle {
	r.assertDeclaring("job")
	if err := refuseAdmittedJob(r.served, r.object.text); err != nil {
		panic(err)
	}
	if r.jobs.has(definition.Name) {
		panic(declarationError(`%s: job "%s" is declared twice`, r.object.text, definition.Name))
	}
	if definition.Persist != nil {
		r.assertClaimable(`job "`+definition.Name+`"`, "chord.jobs", "chord.job-states")
	}
	if err := r.object.checkJob(definition); err != nil {
		panic(err)
	}
	r.jobs.set(definition.Name, definition)
	return inertJob{batch: r.object.host.batch}
}

// assertPersistable: persisted data needs a stable identity (P3) and the host's store, as an attempt checks; it returns the
// store.
func (r *recordingSelf) assertPersistable(what string) *store.ChordStore {
	object := r.object
	contractData, err := contracts.ContractDataOf(r.served.contract)
	if err != nil {
		panic(err)
	}
	if r.served.kind != servedLocal || len(contractData.Params.Fields) > 0 {
		panic(declarationError("%s: %s: persist needs a stable identity (a local type with empty params)", object.text, what))
	}
	if object.host.store == nil {
		panic(declarationError("%s: %s: persist needs a store", object.text, what))
	}
	return object.host.store
}

// assertClaimable: persisted documents in namespaces: as assertPersistable, and not claimed by another owner.
func (r *recordingSelf) assertClaimable(what string, namespaces ...string) {
	chordStore := r.assertPersistable(what)
	for _, namespace := range namespaces {
		if err := chordStore.Claims.AssertDocuments(r.object.served.contract.Name, namespace, r.object); err != nil {
			panic(err)
		}
	}
}

func (r *recordingSelf) assertDeclaring(declaration string) {
	if !r.declaring {
		panic(declarationError("%s: self.%s is valid only in the factory", r.object.text, declaration))
	}
}

// errInert is what an inert handle's operations return: nothing runs while a factory is recorded.
var errInert = errors.New("a handle of a recorded factory is inert")

// inertWritable is the writable of a recording `self`.
type inertWritable struct{}

func (inertWritable) Value() any { return nil }
func (inertWritable) Watch(context.Context) (chord.NativeWatchHandle[any], error) {
	return nil, errInert
}
func (inertWritable) Set(any) error { return nil }

// inertNative is the native of a recording `self`.
type inertNative struct{}

func (inertNative) Value() (any, error) { return nil, errInert }

// inertJob is the job handle of a recording `self`.
type inertJob struct{ batch *state.Batch }

func (inertJob) Start(any, context.Context, StartOptions) (Run, error) { return nil, errInert }
func (inertJob) Outcome(string, context.Context) (Outcome, error)      { return Outcome{}, errInert }
func (inertJob) Abort(string, context.Context) (AbortResult, error)    { return "", errInert }
func (j inertJob) Running() state.SourceHandle {
	return state.NewDerive(nil, func([]any) (delta.JsonValue, error) { return nil, nil }, j.batch)
}
