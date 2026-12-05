package host

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/registries"
	"github.com/MichaelKinsy/PiG/chord/next/state"
)

// Ports packages/chord/src/host/facet.ts. Facets (§16): a plugin's setup for one host, typed by the app's principal
// type. A setup only declares: the types and registries it serves, its contributions to registries (slice 8) and the
// host's presence lists; it has no documents, routines or natives, so a facet cannot fail after `load`.
//
// Forced Go differences. The principal type parameter `P` of Facet, FacetHost and defineFacet is type-level only (owner
// class a: TypeScript type-level checks; Go carries principals as data.Principal, and a facet is checked by nothing at
// runtime in Pi either). `serve`'s overloads are one method taking the implementation untyped, as Pi's implementation
// signature does (DESIGN-go-layout.md section 5): a type is a *contracts.Contract with its factory, a registry is a
// registries.Registry[any, any] (convert a typed token with registries.Registry[any, any](token): the type parameters are
// unused by its fields) with a registries.RegistryProvider[any, any] (RegistryProvider.Erase). `serve` and `contribute`
// throw in Pi: they return the error. A setup returns the error its throw would be. A Chord watchable contribution is
// `any`, as registries' contribute takes it.

// FacetHost is what a setup serves types and registries with (valid only while the setup runs), and the host's presence
// lists.
type FacetHost interface {
	// Serve serves a type on this host with a factory (`Serve(Type *contracts.Contract, factory any, options
	// ServeOptions)`: a remote type's factory gets the principal its object is for), or serves a registry (`Serve(R
	// registries.Registry[any, any], provider registries.RegistryProvider[any, any], ServeOptions{})`: its defining
	// plugin's facet, the one provider (D1): `compose` builds the value from the table, `accepts` adapts older versions;
	// a second serve of a registry is refused at `load`). It returns an error outside the facet's setup.
	Serve(Type any, implementation any, options ServeOptions) error
	// References is `host.references(Type)`: the references to objects of Type on this host (§19), for factories to
	// derive from.
	References(Type *contracts.Contract) state.SourceHandle
	// PrincipalKey is the principal key of principal on this host (HostOptions.PrincipalKey, canonical JSON by default;
	// §4, ERNDL-1320), valid for the host's life, in factories too.
	PrincipalKey(principal data.Principal, ctx context.Context) string
}

// ServeOptions is what `host.serve` takes besides the type and the factory.
type ServeOptions struct {
	// Admit is the type's admission (slice 14 §2.1; remote types whose contract declares an `admission`, and only those:
	// either without the other, or on a `local` type, is a declaration error): run first in every attempt, it reads data
	// about the caller and returns a watchable of `Allow(value)` or `Deny(reason)`; the factory (an AdmittedFactory) is handed
	// the value.
	Admit Admit
	// Accepts are the older versions of the type this provider still binds, with the mappings their edits need (Q10,
	// `checkAccepts`): an older consumer's state members mapped per binding, its calls' arguments and results mapped. Checked
	// at declaration: a declaration error fails the load or the reload of its plugin.
	Accepts contracts.AcceptsTable
	// Linger is how long a live object with params stays live after its last reference is released (0 by default, nil):
	// a reference within that time reuses it, with its documents and dependencies.
	Linger *time.Duration
	// Untraced makes the calls of the served type record no span (`serve`'s `untraced`): a span per call of the telemetry
	// ingest would be telemetry about telemetry, written back with the next batch. Its metrics are still counted.
	Untraced bool
}

// FacetSelf is what a facet's setup declares with besides the host: its contributions to registries (R21).
type FacetSelf interface {
	// Contribute contributes value to registry R while this plugin is loaded: a plain value, or a Chord watchable of one
	// (followed: its change recomposes). At most one per registry. It returns an error outside the facet's setup, and
	// for a second contribution to R.
	Contribute(R registries.Registry[any, any], value any) error
}

// servedEntryKind tells what a servedEntry served.
type servedEntryKind string

const (
	// servedType is a served type: its contract, factory and options.
	servedType servedEntryKind = "type"
	// servedRegistry is a served registry: its provider.
	servedRegistry servedEntryKind = "registry"
)

// servedEntry is what a setup served, by kind: a type (contract, factory and options), or a registry (registry and
// provider).
type servedEntry struct {
	kind servedEntryKind
	// contract, factory and options are set for a type.
	contract *contracts.Contract
	// factory is the factory as the setup served it, of either kind (the host dispatches on its contract's kind).
	factory any
	options ServeOptions
	// registry and provider are set for a registry.
	registry registries.Registry[any, any]
	provider registries.RegistryProvider[any, any]
}

// facetContribution is a contribution a setup declared.
type facetContribution struct {
	registry registries.Registry[any, any]
	value    any
}

// Facet is a plugin's facet for hosts of the app's principal type (type only: nothing is checked at runtime).
//
// A reload compares facets by identity (Pi's `loaded.facet === facet`: the same facet object is unchanged, another one is
// changed, even with the same code). Pi's facet is the object `defineFacet` returns; a Facet is the handle of the one
// definition DefineFacet makes, so every copy of it is the same facet and nothing else can be: it has no exported field,
// so no literal can make a facet that is never "the same" as itself. The zero Facet has no setup (a load or reload with it
// reports the plugin failed).
type Facet struct {
	definition *facetDefinition
}

// facetDefinition is what DefineFacet makes once per facet: its setup, and its address as the facet's identity.
type facetDefinition struct {
	// setup declares the facet's types, registries and contributions; its error is its throw.
	setup func(host FacetHost, self FacetSelf) error
}

// DefineFacet defines a facet; base code binds the principal type once, next to its principal type (type-level in Pi).
func DefineFacet(setup func(host FacetHost, self FacetSelf) error) Facet {
	return Facet{definition: &facetDefinition{setup: setup}}
}

// Renew is a new facet of the same setup: the Go form of evaluating a plugin's module again (the code is compiled in, so the
// setup is the same function). It is not the same facet as f (`Host.Reload` counts it changed), and not shared with it. The zero
// Facet (the error-path value of facet constructors) has no setup to evaluate again: its renewal is the zero Facet.
func (f Facet) Renew() Facet {
	if f.definition == nil {
		return Facet{}
	}
	return DefineFacet(f.definition.setup)
}

// same is Pi's `facet === other`: both are one DefineFacet's.
func (f Facet) same(other Facet) bool {
	return f.definition != nil && f.definition == other.definition
}

// hasSetup reports whether the facet was made by DefineFacet with a setup.
func (f Facet) hasSetup() bool { return f.definition != nil && f.definition.setup != nil }

// facetSetUp is what setUp returns: the types and registries a facet served, and its contributions, in order.
type facetSetUp struct {
	served        []servedEntry
	contributions []facetContribution
}

// setUp runs a facet's setup and returns the types and registries it served and its contributions, in order; references
// is the host's.
func setUp(
	name string,
	facet Facet,
	references func(typ *contracts.Contract) state.SourceHandle,
	principalKey func(principal data.Principal, ctx context.Context) string,
) (facetSetUp, error) {
	scope := &facetScope{name: name, open: true, references: references, principalKey: principalKey}
	err := func() error {
		defer func() { scope.open = false }()
		return facet.definition.setup(scope, scope)
	}()
	return facetSetUp{served: scope.served, contributions: scope.contributions}, err
}

// facetScope is the host and the self a setup gets: both valid only while it runs.
type facetScope struct {
	name          string
	open          bool
	references    func(Type *contracts.Contract) state.SourceHandle
	principalKey  func(principal data.Principal, ctx context.Context) string
	served        []servedEntry
	contributions []facetContribution
}

func (f *facetScope) assertOpen(what string) error {
	if !f.open {
		return fmt.Errorf("%s: %s is valid only in the facet's setup", f.name, what)
	}
	return nil
}

// Serve implements FacetHost.
func (f *facetScope) Serve(typ any, implementation any, options ServeOptions) error {
	if err := f.assertOpen("host.serve"); err != nil {
		return err
	}
	// Served types and registries are dispatched by their kind; a factory matches its own contract, a provider its own
	// registry.
	switch served := typ.(type) {
	case registries.Registry[any, any]:
		provider, ok := implementation.(registries.RegistryProvider[any, any])
		if !ok {
			return fmt.Errorf("%s: host.serve of registry %s takes a registries.RegistryProvider[any, any], not %T", f.name, served.Name, implementation)
		}
		f.served = append(f.served, servedEntry{kind: servedRegistry, registry: served, provider: provider})
	case *contracts.Contract:
		f.served = append(f.served, servedEntry{kind: servedType, contract: served, factory: implementation, options: options})
	default:
		return errors.New(f.name + ": host.serve takes a contract or a registry, not " + fmt.Sprintf("%T", typ))
	}
	return nil
}

// References implements FacetHost.
func (f *facetScope) References(typ *contracts.Contract) state.SourceHandle {
	return f.references(typ)
}

// PrincipalKey implements FacetHost.
func (f *facetScope) PrincipalKey(principal data.Principal, ctx context.Context) string {
	if f.principalKey != nil {
		return f.principalKey(principal, ctx)
	}
	return data.PrincipalKey(principal, ctx, nil)
}

// Contribute implements FacetSelf.
func (f *facetScope) Contribute(registry registries.Registry[any, any], value any) error {
	if err := f.assertOpen("self.contribute"); err != nil {
		return err
	}
	for _, each := range f.contributions {
		if each.registry.Name == registry.Name {
			return fmt.Errorf("%s: registry %s is contributed to twice", f.name, registry.Name)
		}
	}
	f.contributions = append(f.contributions, facetContribution{registry: registry, value: value})
	return nil
}
