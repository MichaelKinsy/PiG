package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/chord/delta"
	"github.com/MichaelKinsy/PiG/chord/next/contracts"
	"github.com/MichaelKinsy/PiG/chord/next/data"
	"github.com/MichaelKinsy/PiG/chord/next/host"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
	"github.com/MichaelKinsy/PiG/telemetry"
)

// Ports packages/chord/src/node/plugins/runtime.ts. The plugin runtime (slice 10 §3, D11): loading and reloading hosts
// with shipped scripts, without building (no esbuild, no watcher), so a worker evaluates what the server built. Pi's runtime
// itself runs, unchanged, in the Node subprocess of the host that loads the plugins (docs/plan/chord-plugins-node-evaluator.md):
// per host it keeps the facet loaded for every plugin and passes the host its complete set at each reload (unchanged plugins,
// the same digest, as the same facets; removed ones left out; a plugin whose build or evaluation failed keeps its loaded
// facet, left out at startup, and is reported with the host's report; at startup one of a required root rejects the load, as
// *PluginError, once the host's load settled), and one reload runs after another per host. This
// file is what the Go side keeps of it: starting that host, shipping scripts to it as data and reading its reports.
// Upstream turns V8's compilation cache off in createPluginRuntime: that runs in the subprocess.

// PluginScript is one plugin's facet of a kind as shipped to a host (plain data): its build and its plugin record.
type PluginScript struct {
	Plugin model.Plugin
	Built  model.BuiltFacet
}

// HostPackages are the host packages a script's imports are answered with, by specifier: the file of the module (an absolute
// path) the subprocess imports once, and shares between the scripts of its host. `@earendil-works/chord` is always
// Pi's own, the subprocess's; naming it here replaces nothing.
type HostPackages map[string]string

// CoreFacet is one of the app's own facets that is JavaScript, named as a plugin is (its name) and made one of two ways: Module is a file the
// subprocess imports, whose default export is the facet; Export is the name of a function of Pi's own package (`@earendil-works/chord`)
// that the host calls to make it (`translationsFacet`), so no file is written for a facet Pi already ships. Exactly one is set.
type CoreFacet struct {
	Name   string
	Module string
	Export string
}

// pig divergence (D607): Pi's load takes a Host, core PluginFacets and module values; this takes the options of the subprocess host's start.
//
// RuntimeLoad is what PluginRuntime.Load takes.
type RuntimeLoad struct {
	Kind string
	// Core are the app's own facets that are JavaScript, loaded into the subprocess host before the plugins. An app's Go facet is
	// loaded on a Go host, and its local types reach the plugins through Bridged.
	Core []CoreFacet
	// Scripts is the complete set of Kind.
	Scripts []PluginScript
	// Modules are the host packages the scripts' imports are answered with; kept for the host's reloads.
	Modules HostPackages
	// Address is the subprocess host's address (`createHost`'s `address`), nil for a client: the one a remote type's
	// `hostAddress` places objects at, and the one the app routes to the host's link.
	Address *contracts.Address
	// Principal is who the subprocess host acts as for its own requests (`createHost`'s `principal`); none for a client. The
	// app stamps the host with it when it attaches the link (RouteOptions.Resolve's, LinkOptions').
	Principal data.Principal
	// Peer is who the Go host that attaches the link is, as the subprocess's host stamps it: the `principal` of its
	// `connect` (trusted), as the server's is to a forked worker. Required.
	Peer data.Principal
	// Heartbeat is the subprocess host's heartbeat (`createHost`'s `heartbeat`): it closes a link silent for Close, 30 s by
	// default, its handshake included, and the process with it. It runs for the link from the first use of NodeHost.Link by
	// the Go host; a host nothing attached has no clock.
	Heartbeat *host.HeartbeatOptions
	// CloseTimeout and ReadyTimeout are the subprocess host's `closeTimeout` and `readyTimeout` (host.HostOptions'): how long
	// a native's close and an ending object's running calls are waited for (30 s by default), and how long an activation
	// attempt and a `get` may take until the object is live (60 s). Nil: the host's defaults.
	CloseTimeout *time.Duration
	ReadyTimeout *time.Duration
	// ReloadDrainTimeout is the subprocess host's `reloadDrainTimeout` (host.HostOptions'): how long a reload's restart keeps an
	// object's old attempt open for old work, at most CloseTimeout (5 s by default). Nil: the host's default.
	ReloadDrainTimeout *time.Duration
	// EventWindow is the subprocess host's `eventWindow` (host.HostOptions'): how many `event` messages of its own it
	// leaves unacknowledged, per link and origin and towards the Go side that holds its plugins' objects (NodeReference's
	// event members); it drops what it emits beyond that, counted. Nil: the host's default, 32.
	EventWindow *int
	// Compression makes the subprocess host compress as Pi's Node hosts do (`createHost({ compression: nodeCompression })`):
	// the JSON parts above 16 KiB it originates are deflated, and the deflated parts it owns inflated in place. The Go
	// host the link is attached to compresses its own parts when it is created with host.HostOptions.Compression
	// (nextnode.NodeCompression): a compressor is a host's, not a link's, and a host without one inflates what it gets.
	Compression bool
	// Store is the subprocess host's store (`createHost`'s `store`); nil: none (StoreOptions).
	Store *StoreOptions
	// GoPackages are the host packages the app offers as Go functions and JSON values (GoPackage): the scripts' imports of
	// each Specifier are answered with a module of asynchronous functions that call the Go functions, and the values. Kept
	// for the host's reloads, as Modules are.
	GoPackages []GoPackage
	// Telemetry is the app's telemetry adapter (`createHost`'s `telemetry`): the subprocess host builds a proxy
	// TelemetryContext whose spans and metrics are ordered data events, and each is replayed into this adapter on the goroutine
	// that reads the channel, so the adapter sees them in the order the host made them. The work of the host (a request that
	// arrives over the link, a reload) runs under the proxy, so a plugin's `ctx.telemetry` spans and measurements land in the
	// adapter, the spans started there roots. `propagation.inject` of a span in the process makes a carrier that
	// NodeHost.ExtractTelemetry resolves to the adapter's own carrier of that span; a carrier that is not of that kind is the
	// adapter's, which extracts it. A span still open when the process ends ends with an error status. Nil: the no-op adapter.
	Telemetry telemetry.TelemetryContext
	// PrincipalKey is the key of a principal in identities (`createHost`'s `principalKey`), so the same function can be the Go
	// host's. The subprocess host calls it synchronously (its worker thread owns a second connection to the Go side): a call
	// takes tens of microseconds (BenchmarkNodeSyncCall), so it keeps the key by the principal's canonical JSON, for the 4096
	// principals it asked for last, and asks once per principal where Pi asks once per principal object. The function must be
	// pure, as Pi's own cache of the key assumes. Nil: canonical JSON, computed in the subprocess.
	PrincipalKey *data.PrincipalKeyFunction
	// RevokedBy is what revokes a principal (`createHost`'s `revokedBy`): the subprocess host calls it synchronously, once per
	// principal object it holds (as Pi's host does, and never memoized), when a revocation reaches it (NodeHost.Revoke, or a Go
	// host's own `Revoke` over a route to this host). A returned error is Pi's throw. Nil: nothing revokes.
	RevokedBy host.RevokedBy[delta.JsonValue]
	// PrincipalAttributes is who a span was for (`createHost`'s `principalAttributes`): the subprocess host calls it synchronously
	// (as PrincipalKey) for the principal of a span it records. Nil: the host's own (`chord.principal`).
	PrincipalAttributes func(principal data.Principal) telemetry.SpanAttributes
	// Bridged are the app's own facets that are loaded on a Go host and serve local types the plugins use: each is a facet
	// of the plugins' closure on the subprocess host, a proxy that serves the same contracts and forwards to the Go host's
	// own objects (BridgedFacet), so a plugin that needs such a type binds to it, and Pi's closure rule and reload rules
	// treat the Go core facets as they treat any facet. NodeHost.SetBridged changes the set for the reloads.
	Bridged []BridgedFacet
	// ParentServes is whether the Go host this host's link attaches to serves a remote type by name: a hold of a remote type
	// placed on this host's own address that Go host serves goes over the link to it, where Pi's one host binds it (the
	// delegation of that host's `Delegate`, in the other direction: D605). The subprocess host asks it synchronously, as
	// PrincipalKey, and keeps each answer until its next load or reload. Nil: every remote type placed on this host's address
	// is this host's own.
	ParentServes func(name string) bool
}

// PluginError is Load's error when a required root did not deliver its plugins: some failed (their build, evaluation or
// setup), or discovery reported problems in it (a missing root, an invalid `package.json`, a name another root has). The
// host's load settled (the others are loaded) and the host is returned with it; the app decides what follows (stopping,
// mostly). Failed is the whole report's list.
type PluginError struct {
	// Required are the required plugins that failed, and why.
	Required []host.PluginFailure
	// Failed is every plugin the load left out, required or not.
	Failed []host.PluginFailure
	// Problems is what discovery reported in required roots.
	Problems []model.DiscoveryProblem
}

// NewPluginError is upstream's `new PluginError(required, failed, problems = [])`.
func NewPluginError(required []host.PluginFailure, failed []host.PluginFailure, problems ...model.DiscoveryProblem) *PluginError {
	return &PluginError{Required: required, Failed: failed, Problems: problems}
}

// Error is `required plugin failed at load: ` and the required plugins that failed, `"name": message`, and the problems,
// `path: error`, each joined by `; `.
func (e *PluginError) Error() string {
	named := make([]string, 0, len(e.Required)+len(e.Problems))
	for _, failure := range e.Required {
		named = append(named, `"`+failure.Plugin+`": `+failure.Error.Error())
	}
	for _, problem := range e.Problems {
		named = append(named, problem.Path+": "+problem.Error)
	}
	return "required plugin failed at load: " + strings.Join(named, "; ")
}

// pig divergence (D607): Pi's runtime is handed a Host and evaluates in its own process; this one starts the Node subprocess that does.
//
// PluginRuntime starts the Node subprocesses that host plugins, and loads and reloads them with complete sets of shipped
// scripts. It is Pi's `createPluginRuntime()`.
type PluginRuntime struct {
	node NodeOptions
	// warm is the spare process (Warm, NodeOptions.KeepWarm).
	warm *warmState
}

// NewPluginRuntime is upstream's `createPluginRuntime()`: how its subprocesses are started is its optional argument (the Go
// side starts them where Pi's runtime runs in the process: the zero NodeOptions without one).
func NewPluginRuntime(node ...NodeOptions) *PluginRuntime {
	runtime := &PluginRuntime{warm: newWarmState()}
	if len(node) > 0 {
		runtime.node = node[0]
	}
	return runtime
}

// loadRequest is the `load` control request of host.mjs.
type loadRequest struct {
	envelope
	Kind      string            `json:"kind"`
	Core      []coreWire        `json:"core"`
	Scripts   []scriptWire      `json:"scripts"`
	Modules   map[string]string `json:"modules"`
	Address   *addressWire      `json:"address,omitempty"`
	Principal data.Principal    `json:"principal,omitempty"`
	Peer      data.Principal    `json:"peer"`
	Heartbeat *heartbeatWire    `json:"heartbeat,omitempty"`
	// CloseTimeout and ReadyTimeout are milliseconds.
	CloseTimeout *int64 `json:"closeTimeout,omitempty"`
	ReadyTimeout *int64 `json:"readyTimeout,omitempty"`
	// ReloadDrainTimeout is milliseconds.
	ReloadDrainTimeout *int64     `json:"reloadDrainTimeout,omitempty"`
	EventWindow        *int       `json:"eventWindow,omitempty"`
	Compression        bool       `json:"compression,omitempty"`
	Store              *storeWire `json:"store,omitempty"`
	callbacksWire
}

// heartbeatWire is a host.HeartbeatOptions in milliseconds, as `createHost`'s `heartbeat`.
type heartbeatWire struct {
	Ping  *int64 `json:"ping,omitempty"`
	Close *int64 `json:"close,omitempty"`
}

type coreWire struct {
	Name   string `json:"name"`
	Module string `json:"module,omitempty"`
	Export string `json:"export,omitempty"`
}

type addressWire struct {
	Kind   string            `json:"kind"`
	Params *delta.JsonObject `json:"params"`
	Key    string            `json:"key"`
}

// scriptWire is a PluginScript as data: what Pi's evaluation reads of the plugin and of its build.
type scriptWire struct {
	Plugin pluginWire `json:"plugin"`
	Built  builtWire  `json:"built"`
}

type pluginWire struct {
	Name         string             `json:"name"`
	Dir          string             `json:"dir"`
	Root         string             `json:"root"`
	Required     bool               `json:"required"`
	Layout       model.PluginLayout `json:"layout"`
	Facets       map[string]string  `json:"facets"`
	Dependencies []string           `json:"dependencies"`
	External     []string           `json:"external"`
}

// builtWire is a BuiltFacet as Pi's data has it: a script has its source and digest, a failed build its errors, an array
// that is there when it is empty too (omitzero drops only the nil one: a failed build sets it, see scriptsWire).
type builtWire struct {
	Kind   model.BuiltKind `json:"kind"`
	Plugin string          `json:"plugin"`
	Facet  string          `json:"facet"`
	Source string          `json:"source,omitempty"`
	Digest string          `json:"digest,omitempty"`
	Errors []string        `json:"errors,omitzero"`
	Api    *apiWire        `json:"api,omitempty"`
}

// apiWire is a BuiltApi: the version is there when the script uses one (upstream's `undefined` is no key).
type apiWire struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

func scriptsWire(scripts []PluginScript) []scriptWire {
	wire := make([]scriptWire, len(scripts))
	for i, script := range scripts {
		plugin := script.Plugin
		wire[i] = scriptWire{
			Plugin: pluginWire{
				Name: plugin.Name, Dir: plugin.Dir, Root: plugin.Root, Required: plugin.Required, Layout: plugin.Layout, Facets: plugin.Facets,
				Dependencies: nonNil(plugin.Dependencies), External: nonNil(plugin.External),
			},
			Built: builtWire{
				Kind: script.Built.Kind, Plugin: script.Built.Plugin, Facet: script.Built.Facet,
				Source: script.Built.Source, Digest: script.Built.Digest, Errors: script.Built.Errors,
			},
		}
		if api := script.Built.Api; api != nil {
			wire[i].Built.Api = &apiWire{Name: api.Name, Version: api.Version}
		}
		if script.Built.Kind == model.BuiltFacetFailed {
			wire[i].Built.Errors = nonNil(script.Built.Errors)
		}
	}
	return wire
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// Load starts a Node subprocess whose host evaluates options.Scripts (the complete set of options.Kind) with options.Modules
// and loads them with options.Core. A plugin whose build or evaluation failed is left out and reported with the host's
// report (the failures of the scripts first), each error a *NodeError whose Stack names the plugin's files and lines. It
// returns the host's error as it is: the subprocess is stopped then. When plugins of a required root (Plugin.Required) are
// among the failed it returns the host, the report and a *PluginError once the host's load settled: the host is loaded, and
// the caller owns it (stops it, mostly).
//
// The host is the child of the Go side, as a forked worker is of its server (next-node/workers/main.ts): it connects the
// link to its parent when the Go side first uses the other end. The app attaches that end, NodeHost.Link, to a Go host as
// Pi's app does: a route of the host's kind (`host.Route`, whose Resolve returns it) or `host.Accept`, at any time after Load
// returns: the heartbeat (RuntimeLoad.Heartbeat) runs from that first use. A NodeHost needs no Go host to load, so one Go
// host can own any number of them, and a Go host that has a parent of its own can load plugins.
func (r *PluginRuntime) Load(options RuntimeLoad, ctx context.Context) (*NodeHost, host.LoadReport, error) {
	if options.Peer == nil {
		return nil, host.LoadReport{}, errors.New("plugins.load: a Peer is required")
	}
	for _, core := range options.Core {
		if (core.Module == "") == (core.Export == "") {
			return nil, host.LoadReport{}, fmt.Errorf("plugins.load: core facet %q needs a Module or an Export, not both or neither", core.Name)
		}
	}
	packages, err := goPackagesWire(options.GoPackages, options.Modules)
	if err != nil {
		return nil, host.LoadReport{}, err
	}
	if err := validBridged(options.Bridged); err != nil {
		return nil, host.LoadReport{}, err
	}
	proxies, err := bridgedScripts(options.Kind, options.Bridged)
	if err != nil {
		return nil, host.LoadReport{}, err
	}
	request := &loadRequest{
		Kind: options.Kind, Core: make([]coreWire, len(options.Core)), Scripts: append(proxies, scriptsWire(options.Scripts)...),
		Modules: map[string]string(options.Modules), Principal: options.Principal, Peer: options.Peer,
	}
	if request.Modules == nil {
		request.Modules = map[string]string{}
	}
	for i, core := range options.Core {
		request.Core[i] = coreWire(core)
	}
	if options.Address != nil {
		request.Address = &addressWire{Kind: options.Address.Kind, Params: options.Address.Params, Key: options.Address.Key}
	}
	if options.Heartbeat != nil {
		request.Heartbeat = &heartbeatWire{}
		if options.Heartbeat.Ping != nil {
			ping := options.Heartbeat.Ping.Milliseconds()
			request.Heartbeat.Ping = &ping
		}
		if options.Heartbeat.Close != nil {
			closing := options.Heartbeat.Close.Milliseconds()
			request.Heartbeat.Close = &closing
		}
	}
	request.Compression = options.Compression
	if options.CloseTimeout != nil {
		closing := options.CloseTimeout.Milliseconds()
		request.CloseTimeout = &closing
	}
	if options.ReadyTimeout != nil {
		ready := options.ReadyTimeout.Milliseconds()
		request.ReadyTimeout = &ready
	}
	if options.ReloadDrainTimeout != nil {
		drain := options.ReloadDrainTimeout.Milliseconds()
		request.ReloadDrainTimeout = &drain
	}
	request.EventWindow = options.EventWindow
	store, err := storeToWire(options.Store)
	if err != nil {
		return nil, host.LoadReport{}, err
	}
	request.Store = store
	h, err := r.start(ctx)
	if err != nil {
		return nil, host.LoadReport{}, err
	}
	h.kind = options.Kind
	if options.CloseTimeout != nil {
		h.closeTimeout = *options.CloseTimeout
	}
	request.callbacksWire = h.enableCallbacks(options, packages)
	// Set before `load` is sent: the Node host's proxies may ask for their Go objects as soon as they activate.
	h.bridge.bridged = slices.Clone(options.Bridged)
	call, err := h.send("load", request)
	if err == nil {
		var reply nodeReply
		if reply, err = h.await(call, ctx); err == nil {
			var report host.LoadReport
			var required []host.PluginFailure
			var runs map[string]string
			if report, required, runs, err = loadReport(reply.Result); err == nil {
				h.runtime = r
				h.setRuns(runs)
				h.link.delivered(ctx)
				if len(required) > 0 {
					// The host's load settled (the others are loaded): the host is the caller's, as upstream's `host` is, to
					// stop or keep.
					return h, report, NewPluginError(required, report.Failed)
				}
				return h, report, nil
			}
		}
	}
	_ = h.Close(context.WithoutCancel(ctx))
	return nil, host.LoadReport{}, err
}

// Reload reloads h (loaded by Load) with scripts, the complete set now, after its earlier reloads: unchanged plugins (the same
// digest) as the same facets, new scripts evaluated, a plugin whose build or evaluation failed passed as its loaded facet (an
// added one left out; both given to the host's closure rule), loaded plugins not in scripts left out. What the host committed
// is the loaded set, also when the reload returns `aborted` after its commit (a *NodeError wrapping the ChordError, whose
// details.committed says what the commit applied). It blocks until the report, and then until the frames the reload caused have been delivered to the Go host the link is attached to (NodeHost.Link): the process wrote them before its reply, the reader handed each to the host before it decoded the reply, and the host's deliveries have entered their listeners when Reload returns, as a host's own Reload leaves its watchers' listeners entered. ctx ends that last wait, not the report.
func (r *PluginRuntime) Reload(h *NodeHost, scripts []PluginScript, ctx context.Context) (host.ReloadReport, error) {
	if h == nil {
		return host.ReloadReport{}, errors.New("plugins.reload: the host was not loaded by this runtime")
	}
	if err := h.refuseSyncCallback(ctx); err != nil {
		return host.ReloadReport{}, err
	}
	call, err := h.reload(scripts)
	if err != nil {
		return host.ReloadReport{}, err
	}
	return h.reloaded(call, ctx)
}

// Runs returns what h (loaded by Load) runs as of this runtime's last settled load or reload: each loaded plugin's name
// and the digest of the script its facet came from (a new map per call). Returns an error if h was not loaded by r (ERNDL-1296).
func (r *PluginRuntime) Runs(h *NodeHost) (map[string]string, error) {
	if h == nil || h.runtime != r {
		return nil, errors.New("plugins.runs: the host was not loaded by this runtime")
	}
	return h.runsSnapshot(), nil
}

// reloadRequest is the `reload` control request of host.mjs.
type reloadRequest struct {
	envelope
	Scripts []scriptWire `json:"scripts"`
}

// reload sends a reload of h; the requests of two calls reach the subprocess in the order of the calls, which its runtime
// runs one after another.
func (h *NodeHost) reload(scripts []PluginScript) (*nodeCall, error) {
	proxies, err := h.bridgedScripts()
	if err != nil {
		return nil, err
	}
	return h.send("reload", &reloadRequest{Scripts: append(proxies, scriptsWire(scripts)...)})
}

// reloaded waits for the report of a reload sent, and then for the frames it caused to be delivered to the Go host the link
// is attached to (nodeLink.delivered). A process that ended is no reply to wait after.
func (h *NodeHost) reloaded(call *nodeCall, ctx context.Context) (host.ReloadReport, error) {
	reply, err := h.await(call, ctx)
	if reply.Runs != nil {
		h.setRuns(reply.Runs)
	}
	if _, ended := errors.AsType[*NodeExit](err); !ended {
		h.link.delivered(ctx)
	}
	if err != nil {
		return host.ReloadReport{}, err
	}
	report, runs, err := reloadReport(reply.Result)
	if err != nil {
		return host.ReloadReport{}, err
	}
	if runs != nil {
		h.setRuns(runs)
	}
	return report, nil
}

// failureWire is a host.PluginFailure as host.mjs sends it.
type failureWire struct {
	Plugin string     `json:"plugin"`
	Error  *wireError `json:"error"`
}

func failures(wire []failureWire) []host.PluginFailure {
	out := make([]host.PluginFailure, len(wire))
	for i, failure := range wire {
		out[i] = host.PluginFailure{Plugin: failure.Plugin, Error: failure.Error.err()}
	}
	return out
}

// loadReport is the host's report of a load and, when plugins of a required root failed (the vendored runtime threw its
// PluginError after the host's load settled), those failures.
func loadReport(result json.RawMessage) (host.LoadReport, []host.PluginFailure, map[string]string, error) {
	var wire struct {
		Failed   []failureWire     `json:"failed"`
		Required []failureWire     `json:"required"`
		Runs     map[string]string `json:"runs"`
	}
	if err := json.Unmarshal(result, &wire); err != nil {
		return host.LoadReport{}, nil, nil, err
	}
	return host.LoadReport{Failed: failures(wire.Failed)}, failures(wire.Required), wire.Runs, nil
}

func reloadReport(result json.RawMessage) (host.ReloadReport, map[string]string, error) {
	var wire struct {
		Plugins struct {
			Added   []string `json:"added"`
			Changed []string `json:"changed"`
			Removed []string `json:"removed"`
		} `json:"plugins"`
		Failed  []failureWire `json:"failed"`
		Objects []struct {
			Object string          `json:"object"`
			Kind   string          `json:"kind"`
			Cause  json.RawMessage `json:"cause"`
		} `json:"objects"`
		Runs map[string]string `json:"runs"`
	}
	if err := json.Unmarshal(result, &wire); err != nil {
		return host.ReloadReport{}, nil, err
	}
	report := host.ReloadReport{
		Plugins: host.PluginChanges{Added: nonNil(wire.Plugins.Added), Changed: nonNil(wire.Plugins.Changed), Removed: nonNil(wire.Plugins.Removed)},
		Failed:  failures(wire.Failed),
		Objects: make([]host.ReloadedObject, len(wire.Objects)),
	}
	for i, object := range wire.Objects {
		report.Objects[i] = host.ReloadedObject{Object: object.Object, Kind: host.ReloadedObjectKind(object.Kind)}
		if len(object.Cause) == 0 {
			continue
		}
		var cause struct {
			Kind  data.FailureKind `json:"kind"`
			Error json.RawMessage  `json:"error"`
		}
		if err := json.Unmarshal(object.Cause, &cause); err != nil {
			return host.ReloadReport{}, nil, err
		}
		chord, ok := chordErrorOf(cause.Error)
		if !ok {
			return host.ReloadReport{}, nil, errors.New("a reload's parked object has a cause that is no ChordError")
		}
		report.Objects[i].Cause = data.FailureCause{Kind: cause.Kind, Error: chord}
	}
	return report, wire.Runs, nil
}
