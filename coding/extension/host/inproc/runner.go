package inproc

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/host/invocation"
	"github.com/MichaelKinsy/PiG/internal/boundarywire"
	"github.com/MichaelKinsy/PiG/internal/codingagent/prompts"
	"github.com/MichaelKinsy/PiG/internal/eventwire"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
)

// defaultStaleMessage matches the upstream default verbatim. This string
// is user-visible (surfaced in error reporting / diagnostics) and any
// drift would be a fidelity gap.
//
// upstream: runner.ts:461 (`invalidate(message = "...")`)
const defaultStaleMessage = extension.DefaultStaleRuntimeMessage

// coerceResult attempts a direct type assertion of handlerResult to T.
// If that fails and handlerResult is json.RawMessage (the encoding returned
// by subprocess event handlers), it falls back to JSON unmarshal.
// Returns (result, true) on success, (zero, false) on failure.
//
// This bridges the subprocess extension protocol: which returns raw JSON
// from event handlers: with the inproc runner's typed Emit* methods that
// expect concrete Go structs.
func coerceResult[T any](handlerResult any) (T, bool) {
	if typed, ok := handlerResult.(T); ok {
		return typed, true
	}
	if raw, ok := handlerResult.(json.RawMessage); ok {
		var out T
		if err := jsstring.UnmarshalKeepingSurrogates(raw, &out); err == nil {
			return out, true
		}
	}
	if rawPtr, ok := handlerResult.(*json.RawMessage); ok && rawPtr != nil {
		var out T
		if err := json.Unmarshal(*rawPtr, &out); err == nil {
			return out, true
		}
	}
	var zero T
	return zero, false
}

// coerceInputEventResult handles the InputEventResult sealed interface,
// which cannot be generically unmarshalled. Falls back to
// extension.UnmarshalInputEventResult for json.RawMessage.
func coerceInputEventResult(handlerResult any) (extension.InputEventResult, bool) {
	if typed, ok := handlerResult.(extension.InputEventResult); ok {
		return typed, true
	}
	var raw json.RawMessage
	switch v := handlerResult.(type) {
	case json.RawMessage:
		raw = v
	case *json.RawMessage:
		if v != nil {
			raw = *v
		}
	}
	if len(raw) > 0 {
		result, err := extension.UnmarshalInputEventResult(raw)
		if err == nil {
			return result, true
		}
	}
	return nil, false
}

// StaleError carries the invalidation message alongside the canonical
// extension.ErrStaleContext sentinel. Use errors.Is for the sentinel
// check; errors.As for access to the message.
//
// The sentinel lives in the parent `coding/extension` package so every host
// package matches the same identity with errors.Is.
//
// upstream: runner.ts:467-471 (private assertActive throws Error(staleMessage))
type StaleError struct {
	Message string
}

func (e *StaleError) Error() string {
	if e.Message == "" {
		return defaultStaleMessage
	}
	return e.Message
}

// Is implements errors.Is so callers can match the canonical
// extension.ErrStaleContext sentinel.
func (e *StaleError) Is(target error) bool { return target == extension.ErrStaleContext }

// Runner is the in-process Go dispatch runner for extensions.
//
// upstream: runner.ts:219 (export class ExtensionRunner)
type Runner struct {
	// Field names mirror upstream private fields verbatim for sync
	// compatibility; see pig/AGENTS.md "Sync compatibility: the
	// prime directive".

	// extensions is the pre-populated state container slice, produced
	// by the loader. Order is load order; dispatch iterates in this
	// order.
	extensions []extension.Extension

	// cwd is the working directory captured at runner construction -
	// used by extension factories that resolve relative paths. Mirrors
	// upstream runner.ts:230.
	cwd string

	// staleMessage holds the invalidation reason as a *string; nil = active.
	//
	// pig translation rule (NOT a divergence: see docs/parity/DIVERGENCES.md
	// "TS→Go translation rituals"): atomic.Pointer for thread-safe
	// reads from any goroutine. Upstream runs single-threaded JS where
	// a plain mutable property suffices.
	staleMessage atomic.Pointer[string]

	// invalidateOnce guards first-invalidate-wins semantics. Upstream
	// achieves this with `if (!this.staleMessage)` (runner.ts:462); the
	// Go atomic equivalent under racing goroutines is sync.Once.
	invalidateOnce sync.Once

	// retired is set by Invalidate and InvalidateKeepingRuntime, and not by InvalidateForReload: a runner a reload invalidated that is still the Session's runner (the reload failed) is stale but not retired, and its emit methods keep delivering, as Pi's do (see assertEmitOpen).
	retired atomic.Bool

	// commandMu serializes command resolution and diagnostics. RPC clients may
	// query command inventory while another goroutine invokes a command.
	commandMu sync.Mutex

	// activeCommands counts command handlers that have not returned. A host that retires this Runner's extension process waits for it to reach zero so the handler that requested a Session replacement can still receive its result.
	activeCommandsMu   sync.Mutex
	activeCommands     int
	activeCommandsIdle sync.Cond

	// commandDiagnostics accumulates collision warnings from the most
	// recent Commands() call. Cleared at the start of every Commands().
	// Mirrors upstream `private commandDiagnostics: ResourceDiagnostic[]`
	// (runner.ts:243).
	commandDiagnostics []extension.ResourceDiagnostic

	// shortcutDiagnostics accumulates collision warnings from the most
	// recent Shortcuts() call. Cleared at the start of every Shortcuts().
	// Mirrors upstream `private shortcutDiagnostics: ResourceDiagnostic[]`
	// (runner.ts:242).
	shortcutDiagnostics []extension.ResourceDiagnostic

	// errorListenersMu guards errorListeners against concurrent
	// AddErrorListener calls (and concurrent unsubscribe calls). The
	// emit-side iteration takes the read lock so listeners can be
	// fired concurrently with subscription mutations.
	//
	// pig translation rule (NOT a divergence): upstream uses a
	// `Set<ErrorListener>` mutated single-threaded; Go needs an
	// explicit lock because handler dispatch and AddErrorListener can
	// race when called from different goroutines.
	errorListenersMu sync.RWMutex

	// errorListeners is the slice of registered error-listener
	// callbacks. Slice (not map) so iteration order is deterministic
	// (registration order); listeners can register and unregister
	// without affecting other listeners' identities. Mirrors upstream
	// `private errorListeners: Set<ErrorListener> = new Set()`
	// (runner.ts:469).
	errorListeners []*extension.ErrorListener

	// uiContext is the per-mode UI surface (interactive TUI, RPC,
	// print). Default [extension.NoopUIContext] until
	// [Runner.SetUIContext] binds a real one.
	//
	// upstream: runner.ts:225 (`private uiContext: ExtensionUIContext`)
	uiContext extension.UIContext
	uiMu      sync.RWMutex
	mode      extension.ExtensionMode

	// uiPrompts tracks blocking extension UI prompts for ui_prompt_start
	// and ui_prompt_end. See ui_prompt.go.
	//
	// upstream: runner.ts uiPromptDepth / activeUIPrompt
	uiPrompts uiPromptTracker

	// contextActions holds the host-injected context-action callbacks
	// (Model, IsIdle, Shutdown, etc.) that back the corresponding
	// surfaces on extension.Context. Wired via BindCore.
	//
	// Default value (zero ContextActions{}) yields upstream-equivalent
	// no-op defaults via Context's nil-checks (true/false/nil/no-op).
	//
	// upstream: runner.ts:227-241 (private isIdleFn / hasPendingMessagesFn /
	// shutdownHandler / getContextUsageFn / compactFn / getModel /
	// getSystemPromptFn fields default to stubs).
	contextActions extension.ContextActions

	// sessionManager is the log ctx.sessionManager exposes. It is bound apart from contextActions so a Session that swaps its log in place (coding.Session.ReplaceInner) can rebind it while handlers run; see [Runner.BindSessionManager] and [Runner.actions].
	sessionManager atomic.Pointer[extension.ReadonlySessionManager]

	runtime *extension.ExtensionRuntime

	// commandActions holds command-specific callbacks (WaitForIdle,
	// NewSession, Fork, NavigateTree, SwitchSession, Reload) that
	// back [extension.CommandContext] surfaces. Wired via
	// [Runner.BindCommandActions].
	//
	// upstream: runner.ts:628-660 (createCommandContext consumes these)
	commandActions extension.CommandActions
	flagMu         sync.RWMutex

	// mcp delivers mcp_servers_change events and remembers which servers were reported as unhandled. See mcp_servers.go.
	mcp mcpServersState
	// background is cancelled when the runner is invalidated, so events queued for delivery end with it.
	background       context.Context
	cancelBackground context.CancelFunc
}

// Runtime returns the registration state the runner shares with its loader: MCP servers, providers and virtual models.
func (r *Runner) Runtime() *extension.ExtensionRuntime { return r.runtime }

// NewRunner constructs a Runner over the given pre-populated extensions. Supply the loader's shared runtime to bind its pending provider registrations; otherwise the runner owns a fresh runtime.
//
// extensions is typically produced by a loader (compiled-in registration
// or the subprocess transport adapter). cwd is captured for relative path
// resolution by extension factories.
//
// upstream: runner.ts:395-408 (constructor)
func NewRunner(extensions []extension.Extension, cwd string, sharedRuntime ...*extension.ExtensionRuntime) *Runner {
	runtime := extension.CreateExtensionRuntime()
	if len(sharedRuntime) != 0 && sharedRuntime[0] != nil {
		runtime = sharedRuntime[0]
	}
	// upstream: loader.ts registerFlag sets a default into runtime.flagValues unless the flag already has a value.
	for _, ext := range extensions {
		for _, flag := range ext.RegisteredFlags() {
			if _, exists := runtime.FlagValues[flag.Name]; !exists && flag.Default != nil {
				runtime.FlagValues[flag.Name] = flag.Default
			}
		}
	}
	for i := range extensions {
		ext := &extensions[i]
		ext.InitializeEventHandlers()
		ext.InitializeDeclarationRegistry()
		ext.InitializeThinkingRuns()
		if ext.SourceInfo == (extension.SourceInfo{}) {
			ext.SourceInfo = defaultExtensionSourceInfo(*ext, cwd)
		}
		ext.SetCommandSourceInfo(ext.SourceInfo)
	}
	r := &Runner{
		extensions: extensions,
		runtime:    runtime,
		cwd:        cwd,
		uiContext:  extension.NoopUIContext,
	}
	r.background, r.cancelBackground = context.WithCancel(context.Background())
	// upstream: runner.ts:411-414 (the constructor sets runtime.reportError so a pi.events handler error reaches emitError until the runner is invalidated: "A handler still running when its session is replaced must not report into the replacement's UI"). A stale runner (InvalidateForReload, Invalidate and InvalidateKeepingRuntime all set staleMessage) drops the report, as Pi's `if (!this.staleMessage)`. This is the events action only: the D107 diagnostic reporter stays bound in BindCore and reaches the error listeners in every state.
	runtime.SetRuntimeErrorReporter(r.reportRuntimeError)
	r.activeCommandsIdle.L = &r.activeCommandsMu
	r.contextActions.GetFlagValue = r.flagValue
	r.contextActions.GetUIContext = r.GetUIContext
	r.contextActions.GetMode = r.getMode
	return r
}

// NewExtensionRunner is Pi's ExtensionRunner constructor (extensions, runtime, cwd, sessionManager, modelRegistry): the runner over the loader's extensions and its shared runtime, with the log ctx.sessionManager exposes and the registry ctx.modelRegistry and provider registration read. A nil runtime gives the runner a fresh one; a nil sessionManager or modelRegistry waits for the binding that supplies it ([Runner.BindSessionManager], [Runner.BindCore]).
//
// upstream: runner.ts:395-408 (constructor)
func NewExtensionRunner(extensions []extension.Extension, runtime *extension.ExtensionRuntime, cwd string, sessionManager extension.SessionManager, modelRegistry extension.ModelRegistry) *Runner {
	r := NewRunner(extensions, cwd, runtime)
	if sessionManager != nil {
		r.BindSessionManager(sessionManager)
	}
	r.contextActions.ModelRegistry = modelRegistry
	return r
}

func defaultExtensionSourceInfo(ext extension.Extension, cwd string) extension.SourceInfo {
	path := extensionPath(ext)
	if path == "" {
		path = ext.Name
	}
	source := "local"
	baseDir := ""
	if strings.HasPrefix(path, "builtin:") {
		source = "builtin"
	} else if path != "" {
		if filepath.IsAbs(path) {
			baseDir = filepath.Dir(path)
		} else if cwd != "" {
			baseDir = filepath.Dir(filepath.Join(cwd, path))
		}
	}
	return extension.SourceInfo{Path: path, Source: source, Scope: "temporary", Origin: "top-level", BaseDir: baseDir}
}

// ExtensionPaths returns the resolved paths of all loaded extensions, in
// load order. Used for diagnostics, "/extensions" listing, and provenance
// tracking.
//
// upstream: runner.ts:146-149 (getExtensionPaths)
func (r *Runner) ExtensionPaths() []string {
	paths := make([]string, 0, len(r.extensions))
	for _, ext := range r.extensions {
		paths = append(paths, ext.ResolvedPath)
	}
	return paths
}

// ExtensionSource is one loaded extension's resolved path and SourceInfo. Hidden extensions are omitted from the
// startup Extensions list (upstream extension.hidden, types.ts:2213).
type ExtensionSource struct {
	ResolvedPath string
	SourceInfo   extension.SourceInfo
	Hidden       bool
}

// ExtensionSources returns the resolved path and SourceInfo of every loaded
// extension in load order, which the interactive loaded-resources listing
// labels and groups as upstream does.
func (r *Runner) ExtensionSources() []ExtensionSource {
	sources := make([]ExtensionSource, 0, len(r.extensions))
	for _, ext := range r.extensions {
		sources = append(sources, ExtensionSource{ResolvedPath: ext.ResolvedPath, SourceInfo: ext.SourceInfo, Hidden: ext.Hidden})
	}
	return sources
}

// ExtensionNames returns human-readable extension names in load order.
func (r *Runner) ExtensionNames() []string {
	names := make([]string, 0, len(r.extensions))
	for _, ext := range r.extensions {
		name := ext.Name
		if name == "" {
			name = ext.Path
		}
		if name == "" {
			name = ext.ResolvedPath
		}
		names = append(names, name)
	}
	return names
}

// ExtensionCount returns the number of loaded extensions.
// SDK-surface accessor: a Go read-only helper so callers get the count without
// exposing the internal extensions slice. Upstream TS callers reach into runner
// state freely; this is a language-surface addition over the same wire protocol,
// not a behavioral divergence.
func (r *Runner) ExtensionCount() int { return len(r.extensions) }

// ─── Stale lifecycle ──────────────────────────────────────────────────────

// Invalidate marks the runner stale and retires it. After this returns, IsStale()
// reports true and assertActive() (via every API method that checks it)
// returns a *StaleError matching ErrStaleContext, and the emit methods that
// check assertEmitOpen return that error. Emit and EmitBoundary still
// deliver events, as upstream emit and emitBoundary do; the ctx getters and
// actions a handler uses report the stale runner.
//
// First-call-wins: subsequent Invalidate calls with different messages
// are no-ops. This mirrors upstream runner.ts:461-466 (`if (!this.staleMessage)`).
// A runner that InvalidateForReload made stale is still retired by a later
// Invalidate or InvalidateKeepingRuntime (Close, dispose, the replace step of a
// good reload): the message stays the first one.
//
// Pass message="" to use the upstream default; pass a custom message to
// surface a specific reason in error reporting.
//
// upstream: runner.ts:461-466 (invalidate)
func (r *Runner) Invalidate(message string) {
	r.invalidate(message, true)
	r.retired.Store(true)
}

// InvalidateKeepingRuntime marks the runner stale and retires it like Invalidate but leaves its ExtensionRuntime active, for a runner whose runtime was handed to its replacement (a reload rebuilds the runner over the host's registrations, which the replacement keeps using). Invalidating that runtime would make the replacement's every context report stale.
func (r *Runner) InvalidateKeepingRuntime(message string) {
	r.invalidate(message, false)
	r.retired.Store(true)
}

// InvalidateForReload is the invalidation Pi's session.reload() makes right after session_shutdown (agent-session.ts:3825-3826), before the steps that can throw: the runner is stale and its runtime stays active, but it is not retired. A reload that fails leaves the Session on this runner, and Pi's emit methods never look at staleness (runner.ts:1135-1560), so its handlers keep receiving the Session's events while the ctx they read throws. A reload that succeeds replaces the runner and retires it with InvalidateKeepingRuntime or Invalidate.
func (r *Runner) InvalidateForReload(message string) {
	r.invalidate(message, false)
}

func (r *Runner) invalidate(message string, invalidateRuntime bool) {
	r.invalidateOnce.Do(func() {
		if message == "" {
			message = extension.DefaultStaleRuntimeMessage
		}
		r.staleMessage.Store(&message)
		if invalidateRuntime {
			r.runtime.Invalidate(message)
		}
		r.cancelBackground()
		r.uiPrompts.mu.Lock()
		if r.uiPrompts.cancel != nil {
			r.uiPrompts.cancel()
		}
		r.uiPrompts.pending = nil
		r.uiPrompts.mu.Unlock()
	})
}

// Shutdown triggers graceful shutdown via the host-installed shutdown
// handler. No-op if no handler is wired (matches upstream default at
// runner.ts:345: `this.shutdownHandler = async () => {};`).
//
// upstream: runner.ts:558 (`shutdown(): void { this.shutdownHandler(); }`)
func (r *Runner) Shutdown() {
	if r.contextActions.Shutdown != nil {
		r.contextActions.Shutdown()
	}
}

// BindCore installs the host-injected callbacks that back the
// dynamic surfaces on extension.Context (Model, IsIdle, Shutdown,
// etc.) plus the agent-loop and provider action sets. It reports queued provider failures through error listeners without stopping the drain; subsequent registration calls use the registry immediately.
//
// Idempotent in spirit but NOT thread-safe relative to in-flight
// dispatches: the host must call this during runtime construction,
// before the runner is exposed to handlers. Per upstream's bindCore
// invariant: "called once during runtime initialization".
//
// upstream: runner.ts:265-294
func (r *Runner) BindCore(
	actions extension.ExtensionActions,
	contextActions extension.ContextActions,
	providerActions *extension.ProviderActions,
) {
	// upstream: runner.ts:410-438 (bindCore copies the ExtensionActions it receives into the runtime every context reads). Contexts call through the runtime at call time, so a later bind is seen; an action the mode also supplies as a context action keeps the context action.
	// upstream: agent-session.ts:3361-3427 (_bindExtensionCore binds getCommands, and a mode's bindExtensions reaches bindCore only through it). A mode binding that omits it keeps the Session's.
	if actions.GetCommands == nil {
		actions.GetCommands = r.runtime.GetCommands
	}
	// upstream: agent-session.ts:3419 (_bindExtensionCore binds setLabel to sessionManager.appendLabelChange); a mode binding that omits it keeps the Session's.
	if actions.SetLabel == nil {
		actions.SetLabel = r.runtime.SetLabel
	}
	if actions.SetLabelNull == nil {
		actions.SetLabelNull = r.runtime.SetLabelNull
	}
	// upstream: agent-session.ts:3339-3355 binds each of these once, for the runtime the extension API reads and for the contexts; a mode that supplies
	// one through its context actions only still has the extension API reach the same function.
	if actions.GetAllTools == nil {
		actions.GetAllTools = contextActions.GetAllTools
	}
	if actions.GetActiveTools == nil {
		actions.GetActiveTools = contextActions.GetActiveTools
	}
	if actions.SetActiveTools == nil {
		actions.SetActiveTools = contextActions.SetActiveTools
	}
	if actions.RefreshTools == nil {
		actions.RefreshTools = contextActions.RefreshTools
	}
	if actions.AppendEntry == nil {
		actions.AppendEntry = contextActions.AppendEntry
	}
	r.runtime.ExtensionActions = actions
	runtime := r.runtime
	if contextActions.GetAllTools == nil && actions.GetAllTools != nil {
		contextActions.GetAllTools = func() []extension.ToolInfo { return runtime.GetAllTools() }
	}
	if contextActions.GetActiveTools == nil && actions.GetActiveTools != nil {
		contextActions.GetActiveTools = func() []string { return runtime.GetActiveTools() }
	}
	if contextActions.SetActiveTools == nil && actions.SetActiveTools != nil {
		contextActions.SetActiveTools = func(names []string) { runtime.SetActiveTools(names) }
	}
	if contextActions.RefreshTools == nil && actions.RefreshTools != nil {
		contextActions.RefreshTools = func() error { return runtime.RefreshTools() }
	}
	if contextActions.AppendEntry == nil && actions.AppendEntry != nil {
		contextActions.AppendEntry = func(customType string, data any) error { return runtime.AppendEntry(customType, data) }
	}
	if contextActions.GetScopedModels == nil {
		contextActions.GetScopedModels = r.contextActions.GetScopedModels
	}
	// upstream: runner.ts:914 (ctx.thinkingLevel reads the runtime's getThinkingLevel, which bindCore copies from the ExtensionActions)
	if contextActions.GetThinkingLevel == nil {
		contextActions.GetThinkingLevel = actions.GetThinkingLevel
	}
	// upstream: runner.ts:362, 398-405, 889-891 (ctx.sessionManager is a constructor field no binding replaces); agent-session.ts:3173-3194, 3301 (a mode's bindExtensions reaches bindCore only through _bindExtensionCore, which binds executeTool, getCallableTools and appendEntry). A mode binding that omits them keeps the Session's.
	if contextActions.ExecuteTool == nil {
		contextActions.ExecuteTool = r.contextActions.ExecuteTool
	}
	if contextActions.GetCallableTools == nil {
		contextActions.GetCallableTools = r.contextActions.GetCallableTools
	}
	if contextActions.AppendEntry == nil {
		contextActions.AppendEntry = r.contextActions.AppendEntry
	}
	// upstream: runner.ts:363, 399-406, 835, 893-895 (the ModelRegistry is a constructor argument of the runner, ctx.modelRegistry reads it, and no bindCore replaces it); runner.ts:468-541 (every bindCore rebinds provider registration to it); agent-session.ts:3185, 3287-3313 (a mode's bindExtensions reaches bindCore only through _bindExtensionCore). A mode binding that omits it keeps the Session's, for ctx.modelRegistry and for the provider registration it backs below.
	if contextActions.ModelRegistry == nil {
		contextActions.ModelRegistry = r.GetModelRegistry()
	}
	// upstream: agent-session.ts:3353 (_bindExtensionCore binds refreshTools); a mode binding that omits it keeps the Session's.
	if contextActions.RefreshTools == nil {
		contextActions.RefreshTools = r.contextActions.RefreshTools
	}
	r.contextActions = contextActions
	r.contextActions.SessionManager = nil
	if contextActions.SessionManager != nil {
		r.BindSessionManager(contextActions.SessionManager)
	}
	r.contextActions.GetUIContext = r.GetUIContext
	r.contextActions.GetMode = r.getMode
	lookup := contextActions.GetFlagValue
	r.contextActions.GetFlagValue = func(name string) any {
		if lookup != nil {
			if value := lookup(name); value != nil {
				return value
			}
		}
		return r.flagValue(name)
	}
	// Upstream's sendUserMessage lives on ExtensionAPI, which every handler
	// receives. Pig delivers it through the per-extension Context, so the
	// handler-facing bundle carries the same action the command path uses.
	if actions.SendUserMessage != nil {
		r.contextActions.SendUserMessage = func(content any, options *extension.SendUserMessageOptions) error {
			return runtime.SendUserMessage(content, options)
		}
	} else {
		r.contextActions.SendUserMessage = nil
	}
	// The shared runtime may already hold actions its host bound (cmd/pig's callbacks start the registration refresh after each registration). The runner composes with them instead of replacing them: the model registry's own methods fill only what no host bound, and an explicit providerActions entry wins, as upstream's providerActions do (runner.ts:481-490).
	host := r.runtime.BoundProviderActions()
	providers := host
	providers.RegisterVirtualModel, providers.UnregisterVirtualModel = nil, nil
	if registry, ok := contextActions.ModelRegistry.(providerRegistry); ok {
		if providers.RegisterProvider == nil {
			providers.RegisterProvider = registry.RegisterExtensionProvider
		}
		if providers.UnregisterProvider == nil {
			providers.UnregisterProvider = registry.UnregisterProvider
		}
	}
	if registry, ok := contextActions.ModelRegistry.(nativeProviderRegistry); ok && providers.RegisterNativeProvider == nil && providers.RegisterNativeProviderCarrier == nil {
		providers.RegisterNativeProviderCarrier = registry.RegisterNativeProvider
	}
	// upstream: runner.ts:497-500, 538-541: a provider action wins over the model registry's own virtual-model methods.
	if registry, ok := contextActions.ModelRegistry.(virtualModelRegistry); ok {
		providers.RegisterVirtualModel = registry.RegisterVirtualModel
		providers.UnregisterVirtualModel = registry.UnregisterVirtualModel
	}
	if providerActions != nil {
		if providerActions.RegisterProvider != nil {
			providers.RegisterProvider = providerActions.RegisterProvider
		}
		if providerActions.UnregisterProvider != nil {
			providers.UnregisterProvider = providerActions.UnregisterProvider
		}
		// An explicit native provider action replaces the host's and the registry's in either form.
		if providerActions.RegisterNativeProvider != nil || providerActions.RegisterNativeProviderCarrier != nil {
			providers.RegisterNativeProvider = providerActions.RegisterNativeProvider
			providers.RegisterNativeProviderCarrier = providerActions.RegisterNativeProviderCarrier
		}
		if providerActions.RegisterVirtualModel != nil {
			providers.RegisterVirtualModel = providerActions.RegisterVirtualModel
		}
		if providerActions.UnregisterVirtualModel != nil {
			providers.UnregisterVirtualModel = providerActions.UnregisterVirtualModel
		}
	}
	// upstream: runner.ts:436 (runtime.createContext = () => this.createContext()); runner.ts:457-462 (change listener).
	r.runtime.SetContextFactory(func() (*extension.Context, error) {
		return extension.NewContext(r.cwd, nil, r.assertActive, r.actions()), nil
	})
	r.runtime.SetMcpServersChangeListener(r.onMcpServersChange)
	// pig additive (D107): host diagnostics outside a handler reach this
	// runner's error listeners.
	r.runtime.SetErrorReporter(r.emitError)
	r.runtime.BindProviderActions(providers, r.emitError)
}

type providerRegistry interface {
	RegisterExtensionProvider(string, extension.ProviderConfig) error
	UnregisterProvider(string)
}

type nativeProviderRegistry interface {
	RegisterNativeProvider(context.Context, *extension.NativeProvider) error
}

type virtualModelRegistry interface {
	RegisterVirtualModel(extension.VirtualModelDefinition) error
	UnregisterVirtualModel(provider, id string)
}

// BindSessionManager rebinds the log ctx.sessionManager exposes to contexts made afterwards. It is safe to call while handlers run.
//
// upstream: runner.ts:889-891 (`get sessionManager()` reads the runner's session manager); a replacement binds a new AgentSession's manager to a new runner (agent-session-runtime.ts), which Go's in-place Session.ReplaceInner has no counterpart for.
func (r *Runner) BindSessionManager(manager extension.ReadonlySessionManager) {
	r.sessionManager.Store(&manager)
}

// actions is the context actions a new context captures: the bound set with the live session manager.
func (r *Runner) actions() extension.ContextActions {
	actions := r.contextActions
	// upstream: loader.ts:475-478 (getMcpServers reads the runtime the loader shares with the runner).
	actions.GetMcpServers = r.runtime.McpServers().List
	if manager := r.sessionManager.Load(); manager != nil {
		actions.SessionManager = *manager
	}
	return actions
}

// BindAbort installs the active Session's non-blocking abort action without replacing the mode's other context actions. Call it before dispatching handlers.
// upstream: packages/coding-agent/src/core/agent-session.ts:_bindExtensionCore
func (r *Runner) BindAbort(abort func()) {
	r.contextActions.Abort = abort
}

// BindSystemPromptOptions installs a live Session options source when the mode has not supplied one. Bind before handler dispatch.
func (r *Runner) BindSystemPromptOptions(get func() *extension.BuildSystemPromptOptions) {
	if r.contextActions.GetSystemPromptOptions == nil {
		r.contextActions.GetSystemPromptOptions = get
	}
}

// BindTools installs the Session's live tool/state views and message delivery action without replacing unrelated mode callbacks. Call it before dispatching handlers.
// upstream: packages/coding-agent/src/core/agent-session.ts:_bindExtensionCore
func (r *Runner) BindTools(actions extension.ContextActions) {
	r.contextActions.GetAllTools = actions.GetAllTools
	r.contextActions.GetActiveTools = actions.GetActiveTools
	r.contextActions.SetActiveTools = actions.SetActiveTools
	if actions.RefreshTools != nil {
		r.contextActions.RefreshTools = actions.RefreshTools
	}
	r.contextActions.GetSystemPrompt = actions.GetSystemPrompt
	if actions.GetModel != nil {
		r.contextActions.GetModel = actions.GetModel
	}
	if actions.SessionManager != nil {
		r.BindSessionManager(actions.SessionManager)
	}
	if actions.ModelRegistry != nil {
		r.contextActions.ModelRegistry = actions.ModelRegistry
	}
	if actions.IsIdle != nil {
		r.contextActions.IsIdle = actions.IsIdle
	}
	if actions.GetSignal != nil {
		r.contextActions.GetSignal = actions.GetSignal
	}
	if actions.HasPendingMessages != nil {
		r.contextActions.HasPendingMessages = actions.HasPendingMessages
	}
	if actions.SendUserMessage != nil {
		r.contextActions.SendUserMessage = actions.SendUserMessage
	}
	// upstream: agent-session.ts:_bindExtensionCore passes executeTool and getCallableTools with the other context actions.
	if actions.ExecuteTool != nil {
		r.contextActions.ExecuteTool = actions.ExecuteTool
	}
	if actions.GetCallableTools != nil {
		r.contextActions.GetCallableTools = actions.GetCallableTools
	}
	if actions.AppendEntry != nil {
		r.contextActions.AppendEntry = actions.AppendEntry
	}
}

// BindCommandActions installs the command-specific actions used by
// [Runner.CreateCommandContext]. Each non-nil action replaces the bound one
// and a nil action keeps it, so the Session's own actions (bound in every
// mode) and a mode's actions compose whichever binds first.
//
// upstream: runner.ts:628 (createCommandContext consumes runner.* fields
// set during bindExtensions)
func (r *Runner) BindCommandActions(actions extension.CommandActions) {
	bound := &r.commandActions
	if actions.WaitForIdle != nil || actions.WaitForIdleContext != nil {
		bound.WaitForIdle, bound.WaitForIdleContext = actions.WaitForIdle, actions.WaitForIdleContext
	}
	if actions.NewSession != nil || actions.NewSessionContext != nil {
		bound.NewSession, bound.NewSessionContext = actions.NewSession, actions.NewSessionContext
	}
	if actions.Fork != nil || actions.ForkContext != nil {
		bound.Fork, bound.ForkContext = actions.Fork, actions.ForkContext
	}
	if actions.NavigateTree != nil || actions.NavigateTreeContext != nil {
		bound.NavigateTree, bound.NavigateTreeContext = actions.NavigateTree, actions.NavigateTreeContext
	}
	if actions.SwitchSession != nil || actions.SwitchSessionContext != nil {
		bound.SwitchSession, bound.SwitchSessionContext = actions.SwitchSession, actions.SwitchSessionContext
	}
	if actions.Reload != nil || actions.ReloadContext != nil {
		bound.Reload, bound.ReloadContext = actions.Reload, actions.ReloadContext
	}
}

// CreateCommandContext builds an [extension.CommandContext] for
// dispatching an extension-registered slash command. The returned
// context embeds the base Context (CWD + all ContextActions surfaces)
// plus the command-specific actions (WaitForIdle, Fork, etc.).
//
// upstream: runner.ts:628-660 (createCommandContext)
func (r *Runner) CreateCommandContext() *extension.CommandContext {
	base := extension.NewContext(r.cwd, nil, r.assertActive, r.actions())
	return extension.NewCommandContext(base, r.commandActions)
}

// SetUIContext replaces the UI binding and mode. An omitted mode means print. Nil UI means no UI, independently of the selected mode. Existing contexts read the new binding. Dialogs on a supplied UI report prompt start and end through this runner.
// upstream: packages/coding-agent/src/core/extensions/runner.ts:setUIContext
func (r *Runner) SetUIContext(uiContext extension.UIContext, mode ...extension.ExtensionMode) {
	selected := extension.ModePrint
	if len(mode) != 0 {
		selected = mode[0]
	}
	ui := extension.NoopUIContext
	if uiContext != nil {
		ui = &uiPromptContext{UIContext: uiContext, runner: r}
	}
	r.uiMu.Lock()
	r.uiContext = ui
	r.mode = selected
	r.uiMu.Unlock()
}

// GetUIContext returns the currently bound UI surface. Always
// non-nil; defaults to [extension.NoopUIContext].
//
// upstream: runner.ts:356-358
func (r *Runner) GetUIContext() extension.UIContext {
	r.uiMu.RLock()
	defer r.uiMu.RUnlock()
	return r.uiContext
}

func (r *Runner) getMode() extension.ExtensionMode {
	r.uiMu.RLock()
	defer r.uiMu.RUnlock()
	return r.mode
}

// HasUI reports whether a non-noop UI context is bound. Mirrors
// upstream's pointer-identity check verbatim (runner.ts:361 -
// `this.uiContext !== noOpUIContext`).
//
// upstream: runner.ts:359-362
func (r *Runner) HasUI() bool {
	return r.GetUIContext() != extension.NoopUIContext
}

// IsStale reports whether Invalidate has been called.
//
// SDK-surface accessor: upstream has no public introspection method: TS callers
// detect staleness only by catching the throw from a guarded API call. This Go
// read-only helper lets hosts check status without an emit call (e.g.
// `coding/Session` lifecycle code asking "is this runner still mine?"). A
// language-surface addition over the same wire protocol, not a behavioral
// divergence.
//
// upstream: derived from the staleMessage check in runner.ts:468.
func (r *Runner) IsStale() bool { return r.staleMessage.Load() != nil }

// StaleMessage returns the invalidation message, or "" if the runner is
// active.
//
// SDK-surface accessor: see IsStale.
func (r *Runner) StaleMessage() string {
	if msg := r.staleMessage.Load(); msg != nil {
		return *msg
	}
	return ""
}

// assertActive returns a *StaleError if Invalidate has been called.
// Every API method that mutates or reads runner state should call this
// first.
//
// upstream: runner.ts:467-471 (private assertActive)
func (r *Runner) assertActive() error {
	if msg := r.staleMessage.Load(); msg != nil {
		return &StaleError{Message: *msg}
	}
	// A runtime the loader or host invalidated directly makes every runner sharing it stale, as upstream's API methods call runtime.assertActive.
	if err := r.runtime.AssertActive(); err != nil {
		return &StaleError{Message: err.Error()}
	}
	return nil
}

// assertEmitOpen is the entry check of the emit methods that carried assertActive before a failed reload had to keep the old instance in service. It fails only for a retired runner: one that Close, dispose or session replacement invalidated, or that a successful reload replaced. A runner that is only stale (InvalidateForReload, then the reload failed) delivers.
//
// Pi has no such check (runner.ts:1135-1560): after dispose() it clears the listeners and disconnects the agent (agent-session.ts:1477-1496), and after _buildRuntime nothing holds the old runner (agent-session.ts:3844), so no Pi path emits to a retired runner. The check guards pig's own goroutines against a late emit after Close or a replacement: it is not a Pi behaviour. The one production path that reaches it is a run in flight at Dispose: pig's Agent runs on its own goroutine, so Session.Dispose invalidates the runner and clears the listeners before it aborts the run, and a tool_call, tool_result, provider-request or message_end hook of that run can still call the retired runner. A tool_call or provider-request hook then fails that aborted call with the stale error and a message_end hook drops it; none reaches a listener (cleared), so the user sees nothing, as in Pi, whose handlers there run against a stale ctx and whose events no listener receives.
func (r *Runner) assertEmitOpen() error {
	if !r.retired.Load() {
		return nil
	}
	return r.retiredError()
}

// retiredError builds the stale error of a retired runner. It is a separate function so the twelve emit methods that call assertEmitOpen carry a load and a call each, not the construction of the error.
//
//go:noinline
func (r *Runner) retiredError() error {
	message := extension.DefaultStaleRuntimeMessage
	if msg := r.staleMessage.Load(); msg != nil {
		message = *msg
	}
	return &StaleError{Message: message}
}

// Tools returns the tool definitions registered across all extensions,
// deduplicated by tool name with first-wins semantics: when two extensions
// register a tool with the same name, the earlier-loaded extension's
// registration is kept and the later one is silently skipped.
//
// upstream: runner.ts:369-379 (getAllRegisteredTools)
func (r *Runner) Tools() []extension.RegisteredTool {
	seen := make(map[string]struct{})
	var out []extension.RegisteredTool
	for _, ext := range r.extensions {
		for _, tool := range ext.RegisteredTools() {
			name := tool.Definition.Name
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, tool)
		}
	}
	return out
}

// ToolSourceInfo returns the SourceInfo of the extension whose tool
// [Runner.Tools] reports under toolName. Upstream registerTool stamps the
// registering extension's sourceInfo onto the tool (loader.ts), and
// getAllTools reports it. [extension.RegisteredTool.SourceInfo] carries
// PiG's per-tool source attribution for Piglet scoping instead (D23).
//
// upstream: runner.ts getAllRegisteredTools (RegisteredTool.sourceInfo)
func (r *Runner) ToolSourceInfo(toolName string) (extension.SourceInfo, bool) {
	for _, ext := range r.extensions {
		if _, ok := ext.RegisteredTool(toolName); ok {
			return ext.SourceInfo, true
		}
	}
	return extension.SourceInfo{}, false
}

// GetToolDefinition returns the definition for the named tool. The
// boolean reports whether the tool was found. First-wins by name across
// extensions (mirrors the dedup rule in [Runner.Tools]).
//
// upstream: runner.ts:382-390 (getToolDefinition)
func (r *Runner) GetToolDefinition(toolName string) (extension.ToolDefinition, bool) {
	for _, ext := range r.extensions {
		if tool, ok := ext.RegisteredTool(toolName); ok {
			return tool.Definition, true
		}
	}
	return extension.ToolDefinition{}, false
}

// Commands returns the resolved slash commands across all extensions,
// with first-wins suffix-disambiguated invocation names. Two commands
// with the same name `foo` produce invocation names `foo:1` and `foo:2`
// (occurrence order = load order); a unique name keeps the bare form.
//
// Side effect: clears the command diagnostics buffer (mirrors upstream
// `getRegisteredCommands` runner.ts:541-544 which assigns
// `this.commandDiagnostics = []` before running resolveRegisteredCommands).
//
// upstream: runner.ts:505-544 (resolveRegisteredCommands + getRegisteredCommands)
func (r *Runner) Commands() []extension.ResolvedCommand {
	r.commandMu.Lock()
	defer r.commandMu.Unlock()
	r.commandDiagnostics = nil
	return r.resolveCommands()
}

// CommandsVersion reports a counter that moves whenever Commands can return something different: the sum of the extensions' command versions, which only grow. The boolean is false when an extension's commands have no version.
func (r *Runner) CommandsVersion() (uint64, bool) {
	var total uint64
	for i := range r.extensions {
		version, ok := r.extensions[i].CommandsVersion()
		if !ok {
			return 0, false
		}
		total += version
	}
	return total, true
}

// Command returns the resolved command whose invocation name matches.
// The boolean reports whether it was found.
//
// upstream: runner.ts:550-552 (getCommand). Upstream re-resolves on
// every call: so does this. No caching.
func (r *Runner) Command(invocationName string) (extension.ResolvedCommand, bool) {
	r.commandMu.Lock()
	defer r.commandMu.Unlock()
	for _, c := range r.resolveCommands() {
		if c.InvocationName == invocationName {
			return c, true
		}
	}
	return extension.ResolvedCommand{}, false
}

// ExecuteCommand resolves and invokes an extension slash command through the
// active runner and its command context. Handler errors are reported through
// the runner error channel and still count as handled, matching pinned Pi.
func (r *Runner) ExecuteCommand(ctx context.Context, invocationName, args string) bool {
	command, ok := r.Command(invocationName)
	if !ok {
		return false
	}
	if command.Handler == nil {
		return true
	}
	commandContext := r.CreateCommandContext()
	callContext := extension.WithContext(ctx, commandContext.Context)
	callContext = extension.WithCommandContext(callContext, commandContext)
	r.beginCommand()
	defer r.endCommand()
	if err := command.Handler(callContext, args); err != nil {
		r.recordHandlerError(ctx, "command:"+invocationName, "command", err)
	}
	return true
}

func (r *Runner) beginCommand() {
	r.activeCommandsMu.Lock()
	r.activeCommands++
	r.activeCommandsMu.Unlock()
}

func (r *Runner) endCommand() {
	r.activeCommandsMu.Lock()
	r.activeCommands--
	if r.activeCommands == 0 {
		r.activeCommandsIdle.Broadcast()
	}
	r.activeCommandsMu.Unlock()
}

// ActiveCommands reports how many command handlers are running.
func (r *Runner) ActiveCommands() int {
	r.activeCommandsMu.Lock()
	defer r.activeCommandsMu.Unlock()
	return r.activeCommands
}

// WaitForCommands blocks until no command handler is running or ctx ends. A handler that awaits a Session replacement is still running while the replacement retires this Runner, so callers wait from a goroutine they own.
func (r *Runner) WaitForCommands(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		r.activeCommandsMu.Lock()
		r.activeCommandsIdle.Broadcast()
		r.activeCommandsMu.Unlock()
	})
	defer stop()
	r.activeCommandsMu.Lock()
	defer r.activeCommandsMu.Unlock()
	for r.activeCommands > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.activeCommandsIdle.Wait()
	}
	return nil
}

// CommandDiagnostics returns the warnings/errors collected during the
// most recent Commands() call. Empty until Commands() runs at least
// once.
//
// upstream: runner.ts:546-548 (getCommandDiagnostics)
func (r *Runner) CommandDiagnostics() []extension.ResourceDiagnostic {
	r.commandMu.Lock()
	defer r.commandMu.Unlock()
	return append([]extension.ResourceDiagnostic(nil), r.commandDiagnostics...)
}

// resolveCommands walks every extension's Commands map, gathers the
// raw RegisteredCommand list, then assigns disambiguated invocation
// names (mirrors upstream resolveRegisteredCommands runner.ts:505-539
// verbatim).
//
// Algorithm (faithful port):
//
//  1. Pass 1: walk all extensions, accumulate commands and per-name counts.
//  2. Pass 2: for each command, occurrence = (seen[name] += 1).
//     - If the name has count > 1 (collides): try invocationName = "name:occurrence".
//     - Else: try the bare name.
//     - If the candidate is already taken (rare: happens if name itself
//     looks like "foo:1" pre-collision), increment suffix until free.
func (r *Runner) resolveCommands() []extension.ResolvedCommand {
	var commands []extension.RegisteredCommand
	counts := map[string]int{}
	for _, ext := range r.extensions {
		for _, cmd := range ext.RegisteredCommands() {
			commands = append(commands, cmd)
			counts[cmd.Name]++
		}
	}

	seen := map[string]int{}
	taken := map[string]struct{}{}
	out := make([]extension.ResolvedCommand, 0, len(commands))
	for _, cmd := range commands {
		seen[cmd.Name]++
		occurrence := seen[cmd.Name]

		var invocationName string
		if counts[cmd.Name] > 1 {
			invocationName = fmt.Sprintf("%s:%d", cmd.Name, occurrence)
		} else {
			invocationName = cmd.Name
		}
		// Pathological case: candidate already taken (name itself was
		// "foo:1" pre-collision). Walk the suffix until free.
		suffix := occurrence
		for _, dup := taken[invocationName]; dup; _, dup = taken[invocationName] {
			suffix++
			invocationName = fmt.Sprintf("%s:%d", cmd.Name, suffix)
		}
		taken[invocationName] = struct{}{}

		out = append(out, extension.ResolvedCommand{
			RegisteredCommand: cmd,
			InvocationName:    invocationName,
		})
	}
	return out
}

// Flags returns declarations from the first extension registering each name.
// upstream: packages/coding-agent/src/core/extensions/runner.ts:getFlags
func (r *Runner) Flags() map[string]extension.ExtensionFlag {
	out := map[string]extension.ExtensionFlag{}
	for _, ext := range r.extensions {
		for _, flag := range ext.RegisteredFlags() {
			if _, dup := out[flag.Name]; dup {
				continue
			}
			out[flag.Name] = flag
		}
	}
	return out
}

// SetFlagValue stores a runtime CLI override. Flag values are booleans or strings.
// Ports packages/coding-agent/src/core/extensions/runner.ts
// upstream: packages/coding-agent/src/core/extensions/runner.ts:setFlagValue
func (r *Runner) SetFlagValue(name string, value any) {
	r.flagMu.Lock()
	defer r.flagMu.Unlock()
	r.runtime.FlagValues[name] = value
}

// GetFlagValues returns a copy of the runtime flags, including registered defaults.
// upstream: packages/coding-agent/src/core/extensions/runner.ts:getFlagValues
func (r *Runner) GetFlagValues() map[string]any {
	r.flagMu.RLock()
	defer r.flagMu.RUnlock()
	return maps.Clone(r.runtime.FlagValues)
}

func (r *Runner) flagValue(name string) any {
	r.flagMu.RLock()
	defer r.flagMu.RUnlock()
	return r.runtime.FlagValues[name]
}

// HasHandlers reports whether any extension declares a non-empty handler
// list for the given event type. Used by the host to skip emit calls for
// events nobody listens to (perf), and by test/diagnostics to introspect
// runner state.
//
// upstream: runner.ts:485-493 (hasHandlers)
func (r *Runner) HasHandlers(eventType string) bool {
	for i := range r.extensions {
		if r.extensions[i].HasEventHandlers(eventType) {
			return true
		}
	}
	return false
}

// HasHandlersThatMayAwait is HasHandlers for the handlers that can pend: one registered with Extension.AddEventHandlerReturningWithoutAwait returns without awaiting, so the
// runner's await of it settles in microtasks and the event loop takes no turn (Pi core/extensions/runner.ts:1103-1110); every other handler, a subprocess extension's among
// them, can pend. A runner with only handlers of the first kind for an event answers false.
func (r *Runner) HasHandlersThatMayAwait(eventType string) bool {
	for i := range r.extensions {
		if r.extensions[i].HasEventHandlersThatMayAwait(eventType) {
			return true
		}
	}
	return false
}

// Shortcuts returns all extension shortcuts after applying built-in conflicts.
// Reserved editor-global bindings reject an extension shortcut. Other built-in
// conflicts warn and allow the extension. Extension-to-extension conflicts use
// normalized last-wins semantics.
type builtInKeyBinding struct {
	keybinding       string
	restrictOverride bool
}

var reservedKeybindings = map[string]struct{}{
	"app.interrupt": {}, "app.clear": {}, "app.exit": {}, "app.suspend": {},
	"app.thinking.cycle": {}, "app.model.cycleForward": {}, "app.model.cycleBackward": {},
	"app.model.select": {}, "app.tools.expand": {}, "app.thinking.toggle": {},
	"app.editor.external": {}, "app.message.copy": {}, "app.message.followUp": {},
	"tui.input.submit": {}, "tui.select.confirm": {}, "tui.select.cancel": {},
	"tui.input.copy": {}, "tui.editor.deleteToLineEnd": {},
}

// ShortcutEntry is one extension shortcut under its normalized key.
type ShortcutEntry struct {
	Key      extension.KeyID
	Shortcut extension.ExtensionShortcut
}

// Shortcuts is getShortcuts (runner.ts:673): the entries of Pi's Map in iteration order. A key keeps the position of its first registration and takes the value of its last.
func (r *Runner) Shortcuts(resolvedKeybindings map[string][]string) []ShortcutEntry {
	r.shortcutDiagnostics = nil
	builtinKeybindings := map[extension.KeyID]builtInKeyBinding{}
	if resolvedKeybindings != nil {
		// buildBuiltinKeybindings iterates the table in insertion order, which lists every tui.* keybinding before the app.* ones; a map has no order, so the actions are visited tui.* first and by name within each group.
		actions := slices.Sorted(maps.Keys(resolvedKeybindings))
		rank := func(action string) int {
			if strings.HasPrefix(action, "tui.") {
				return 0
			}
			return 1
		}
		slices.SortStableFunc(actions, func(a, b string) int { return cmp.Compare(rank(a), rank(b)) })
		for _, action := range actions {
			_, restricted := reservedKeybindings[action]
			for _, key := range resolvedKeybindings[action] {
				normalized := extension.KeyID(jsstring.ToLower(key))
				existing, exists := builtinKeybindings[normalized]
				if exists && existing.restrictOverride && !restricted {
					continue
				}
				builtinKeybindings[normalized] = builtInKeyBinding{keybinding: action, restrictOverride: restricted}
			}
		}
	}
	out := []ShortcutEntry{}
	position := map[extension.KeyID]int{}
	for _, ext := range r.extensions {
		for _, shortcut := range ext.RegisteredShortcuts() {
			keys := []extension.KeyID{shortcut.Shortcut}
			if shortcut.Action != "" && resolvedKeybindings != nil {
				if rebound, ok := resolvedKeybindings[shortcut.Action]; ok {
					keys = make([]extension.KeyID, 0, len(rebound))
					for _, rk := range rebound {
						keys = append(keys, extension.KeyID(rk))
					}
				}
			}
			for _, key := range keys {
				resolvedShortcut := shortcut
				resolvedShortcut.Shortcut = key
				normalized := extension.KeyID(jsstring.ToLower(string(key)))
				if builtin, ok := builtinKeybindings[normalized]; ok {
					if builtin.restrictOverride {
						r.shortcutDiagnostics = append(r.shortcutDiagnostics, extension.ResourceDiagnostic{
							Type:    extension.DiagnosticWarning,
							Message: fmt.Sprintf("Extension shortcut '%s' from %s conflicts with built-in shortcut. Skipping.", key, resolvedShortcut.ExtensionPath),
							Path:    resolvedShortcut.ExtensionPath,
						})
						continue
					}
					if !resolvedShortcut.Global && builtin.keybinding != resolvedShortcut.Action {
						r.shortcutDiagnostics = append(r.shortcutDiagnostics, extension.ResourceDiagnostic{
							Type:    extension.DiagnosticWarning,
							Message: fmt.Sprintf("Extension shortcut conflict: '%s' is built-in shortcut for %s and %s. Using %s.", key, builtin.keybinding, resolvedShortcut.ExtensionPath, resolvedShortcut.ExtensionPath),
							Path:    resolvedShortcut.ExtensionPath,
						})
					}
				}
				if index, duplicate := position[normalized]; duplicate {
					existing := out[index].Shortcut
					r.shortcutDiagnostics = append(r.shortcutDiagnostics, extension.ResourceDiagnostic{
						Type:    extension.DiagnosticWarning,
						Message: fmt.Sprintf("Extension shortcut conflict: '%s' registered by both %s and %s. Using %s.", key, existing.ExtensionPath, resolvedShortcut.ExtensionPath, resolvedShortcut.ExtensionPath),
						Path:    resolvedShortcut.ExtensionPath,
					})
				}
				if index, duplicate := position[normalized]; duplicate {
					out[index].Shortcut = resolvedShortcut
				} else {
					position[normalized] = len(out)
					out = append(out, ShortcutEntry{Key: normalized, Shortcut: resolvedShortcut})
				}
			}
		}
	}
	return out
}

// ShortcutDiagnostics returns the warnings accumulated during the most
// recent Shortcuts() call. Empty until Shortcuts() runs at least once.
//
// upstream: runner.ts:457-459 (getShortcutDiagnostics)
func (r *Runner) ShortcutDiagnostics() []extension.ResourceDiagnostic {
	return r.shortcutDiagnostics
}

// MessageRenderer returns the renderer for the given custom message type
// if any extension registered one. First match across extensions wins
// (load order).
//
// upstream: runner.ts:495-503 (getMessageRenderer)
func (r *Runner) MessageRenderer(customType string) extension.MessageRenderer {
	for _, ext := range r.extensions {
		if renderer, ok := ext.MessageRendererFor(customType); ok {
			return renderer
		}
	}
	return nil
}

// GetMarkdownTransformers returns the Markdown transformers extensions
// registered, in extension load order. Each one leaves the Markdown of the
// surfaces its registration does not list unchanged (default: user, assistant
// and thinking).
//
// upstream: runner.ts getMarkdownTransformers
func (r *Runner) GetMarkdownTransformers() []extension.MarkdownTransformer {
	count := 0
	for i := range r.extensions {
		if r.extensions[i].MarkdownTransformerRegistration() != nil {
			count++
		}
	}
	if count == 0 {
		return nil
	}
	// The list is the one allocation, whatever the number of transformers: a registration holds its wrapper. Pi makes one arrow function per transformer on every call (runner.ts getMarkdownTransformers) from the registration's two members, which do not change, and a Go function has no identity, so a wrapper made by the call and the registration's cannot be told apart.
	transformers := make([]extension.MarkdownTransformer, 0, count)
	for i := range r.extensions {
		if registration := r.extensions[i].MarkdownTransformerRegistration(); registration != nil {
			transformers = append(transformers, registration.Scoped())
		}
	}
	return transformers
}

// OwnsThinkingRuns reports whether any of the runner's extensions owns the thinking runs of assistant messages: the flags of the
// extensions are ORed, and an extension that unloaded or reloaded left the runner with its flag.
// pig additive (D214)
func (r *Runner) OwnsThinkingRuns() bool {
	for i := range r.extensions {
		if r.extensions[i].OwnsThinkingRuns() {
			return true
		}
	}
	return false
}

// ObserveThinkingRuns calls fn after the ownership of thinking runs of any of the runner's extensions changes, until stop is called.
// pig additive (D214)
func (r *Runner) ObserveThinkingRuns(fn func()) (stop func()) {
	stops := make([]func(), len(r.extensions))
	for i := range r.extensions {
		stops[i] = r.extensions[i].ObserveThinkingRuns(fn)
	}
	return func() {
		for _, stop := range stops {
			stop()
		}
	}
}

// ResolveToolRenderers returns the renderers of calls to toolName: extension
// resolvers in load order, then base.
//
// upstream: runner.ts resolveToolRenderers
func (r *Runner) ResolveToolRenderers(toolName string, base func() *extension.ToolRenderers) *extension.ToolRenderers {
	var resolvers []extension.ToolRendererResolver
	for _, ext := range r.extensions {
		resolvers = append(resolvers, ext.ToolRenderers...)
	}
	var resolve func(index int) *extension.ToolRenderers
	resolve = func(index int) *extension.ToolRenderers {
		if index < len(resolvers) {
			return resolvers[index](toolName, func() *extension.ToolRenderers { return resolve(index + 1) })
		}
		return base()
	}
	return resolve(0)
}

// EntryRenderer returns the renderer for the given custom entry type if any
// extension registered one. First match across extensions wins (load order).
//
// upstream: runner.ts (getEntryRenderer)
func (r *Runner) EntryRenderer(customType string) extension.EntryRenderer {
	for _, ext := range r.extensions {
		if renderer, ok := ext.EntryRendererFor(customType); ok {
			return renderer
		}
	}
	return nil
}

// AddErrorListener registers a synchronous callback. Each call creates an
// independent registration. The returned function removes only that registration.
func (r *Runner) AddErrorListener(listener extension.ErrorListener) func() {
	if listener == nil {
		return func() {}
	}

	ref := &listener
	r.errorListenersMu.Lock()
	r.errorListeners = append(r.errorListeners, ref)
	r.errorListenersMu.Unlock()

	var removed atomic.Bool
	return func() {
		if removed.Swap(true) {
			return
		}
		r.errorListenersMu.Lock()
		defer r.errorListenersMu.Unlock()
		for i, l := range r.errorListeners {
			if l == ref {
				r.errorListeners = append(r.errorListeners[:i], r.errorListeners[i+1:]...)
				return
			}
		}
	}
}

// EmitError reports err to the error listeners. Hosts use it for failures
// they detect around extension dispatch. Mirrors upstream runner.emitError,
// which agent-session calls for boundary, command, and skill failures.
func (r *Runner) EmitError(err *extension.ExtensionError) { r.emitError(err) }

// emitError calls a stable listener snapshot synchronously.
func (r *Runner) emitError(err *extension.ExtensionError) {
	if err == nil {
		return
	}
	r.errorListenersMu.RLock()
	listeners := make([]*extension.ErrorListener, len(r.errorListeners))
	copy(listeners, r.errorListeners)
	r.errorListenersMu.RUnlock()

	for _, listener := range listeners {
		(*listener)(err)
	}
}

// DispatchContext builds a context.Context enriched with the runner's
// extension.Context. Used by the command bridge (interactive.go) to
// call new-style command handlers from the legacy slash dispatch path.
//
// upstream: runner.ts:566-630 (createContext factory, invoked per-event)
func (r *Runner) DispatchContext(ctx context.Context) context.Context {
	return r.dispatchContext(ctx)
}

// dispatchContext returns a context.Context with the per-extension
// extension.Context attached. The Context carries the runner's CWD and
// assertActive guard so that every getter on the Context rejects calls
// on a stale runner.
//
// upstream: runner.ts:673 (const ctx = this.createContext())
//
// The attached Context exposes the actions bound to this Runner. Unbound
// optional actions retain their documented zero-value behavior.
func (r *Runner) dispatchContext(ctx context.Context) context.Context {
	extCtx := extension.NewContext(r.cwd, nil, r.assertActive, r.actions())
	return extension.WithContext(ctx, extCtx)
}

type eventHandlerSnapshot struct {
	ext      *extension.Extension
	handlers []extension.HandlerFn
}

// jsonEventHandlerSnapshot is eventHandlerSnapshot with, for each handler, whether it reads its event only as JSON.
type jsonEventHandlerSnapshot struct {
	ext      *extension.Extension
	handlers []extension.HandlerFn
	jsonOnly []bool
}

// snapshotJSONEventHandlers is snapshotEventHandlers for a dispatch that shares work among the handlers that read the event only as JSON: a boundary dispatch decodes a preview's sources only for a handler that reads Go values (boundarywire), and an event that no handler changed keeps its encoding (eventwire).
func snapshotJSONEventHandlers(extensions []extension.Extension, event string) []jsonEventHandlerSnapshot {
	snapshots := make([]jsonEventHandlerSnapshot, 0, len(extensions))
	for i := range extensions {
		ext := &extensions[i]
		if handlers, jsonOnly := ext.JSONEventHandlers(event); len(handlers) != 0 {
			snapshots = append(snapshots, jsonEventHandlerSnapshot{ext: ext, handlers: handlers, jsonOnly: jsonOnly})
		}
	}
	return snapshots
}

// snapshotEventHandlers captures every extension before the first callback runs. Registration changes affect only a subsequent or nested dispatch.
// upstream: packages/coding-agent/src/core/extensions/runner.ts:snapshotEventHandlers
//
//pig:hotpath
func snapshotEventHandlers(extensions []extension.Extension, event string) []eventHandlerSnapshot {
	snapshots := make([]eventHandlerSnapshot, 0, len(extensions))
	for i := range extensions {
		ext := &extensions[i]
		if handlers := ext.EventHandlers(event); len(handlers) != 0 {
			snapshots = append(snapshots, eventHandlerSnapshot{ext: ext, handlers: handlers})
		}
	}
	return snapshots
}

// EmitProjectTrust dispatches project_trust in extension and registration
// order, passing each handler the event, the dispatch context and trust (runner.ts emitProjectTrustEvent ctx). Undecided handlers
// fall through; the first decisive result wins.
// Handler failures are collected and do not stop later handlers, matching the
// pre-runtime upstream helper.
func EmitProjectTrust(r *Runner, ctx context.Context, event extension.ProjectTrustEvent, trust extension.ProjectTrustContext) (*extension.ProjectTrustEventResult, []extension.ExtensionError, error) {
	if err := r.assertActive(); err != nil {
		return nil, nil, err
	}
	dispatchCtx := r.dispatchContext(ctx)
	errors := make([]extension.ExtensionError, 0)
	for _, snapshot := range snapshotEventHandlers(r.extensions, "project_trust") {
		ext := snapshot.ext
		for _, handler := range snapshot.handlers {
			result, err := callHandler(handler, event, dispatchCtx, trust)
			if err != nil {
				errors = append(errors, extension.ExtensionError{
					ExtensionPath: extensionPath(*ext),
					Event:         "project_trust",
					Error:         err.Error(),
					Stack:         extension.ErrorStack(err),
				})
				continue
			}
			if result == nil {
				// Pi reads handlerResult.trusted without a guard, so a handler that returns nothing fails with a TypeError that the dispatch reports like any other handler failure.
				failure := &handlerPanicError{message: "Cannot read properties of undefined (reading 'trusted')", stack: string(debug.Stack())}
				errors = append(errors, extension.ExtensionError{
					ExtensionPath: extensionPath(*ext),
					Event:         "project_trust",
					Error:         failure.Error(),
					Stack:         failure.ErrorStack(),
				})
				continue
			}
			coerced, ok := coerceResult[extension.ProjectTrustEventResult](result)
			if !ok {
				errors = append(errors, extension.ExtensionError{
					ExtensionPath: extensionPath(*ext),
					Event:         "project_trust",
					Error:         fmt.Sprintf("project_trust handler returned %T", result),
				})
				continue
			}
			if coerced.Trusted == extension.ProjectTrustUndecided {
				continue
			}
			return &coerced, errors, nil
		}
	}
	return nil, errors, nil
}

// extensionPath is the path ExtensionError reports: upstream uses ext.path.
func extensionPath(ext extension.Extension) string {
	if ext.Path != "" {
		return ext.Path
	}
	return ext.ResolvedPath
}

// recordHandlerError wraps a handler-returned error into ExtensionError
// and dispatches it via emitError. The stack is the failure's own, as
// upstream's `err.stack` (see [extension.ErrorStack]); the host's dispatch
// stack says nothing about the extension and is never reported.
//
// A call the host cut short is not reported: the error is the dispatch
// context's own cancellation, or the transport marks it
// [extension.ErrHandlerStopped] because the host stopped the extension.
// Failures whose diagnostic the subprocess lifecycle handler owns are not reported either.
func (r *Runner) recordHandlerError(ctx context.Context, extPath, eventType string, err error) {
	if err == nil || errors.Is(err, extension.ErrHandlerStopped) || (ctx.Err() != nil && errors.Is(err, ctx.Err())) {
		return
	}
	// pig divergence (D56): a failed subprocess connection has one lifecycle diagnostic, not another notification for every interrupted handler.
	if _, owned := errors.AsType[*invocation.LifecycleError](err); owned {
		return
	}
	stack := ""
	// upstream: packages/coding-agent/src/core/agent-session.ts:_tryExecuteExtensionCommand omits the stack from command errors.
	if eventType != "command" {
		stack = extension.ErrorStack(err)
	}
	r.emitError(&extension.ExtensionError{
		ExtensionPath: extPath,
		Event:         eventType,
		Error:         err.Error(),
		Stack:         stack,
	})
}

// BoundaryDispatchResult is the chained, validated result of turn_end or
// agent_before_settle handlers.
type BoundaryDispatchResult struct {
	Entries  []extension.SessionBoundaryDraft
	Continue bool
	Context  extension.BoundaryContextPreview
	Valid    bool
}

// EmitBoundary awaits boundary handlers in extension and registration order.
// Each handler observes the previous proposal and a freshly projected preview;
// invalid drafts are reported and may be repaired by a later handler.
func (r *Runner) EmitBoundary(
	ctx context.Context,
	baseEvent extension.BoundaryBaseEvent,
	buildContext func([]extension.SessionBoundaryDraft) (extension.BoundaryContextPreview, error),
) (BoundaryDispatchResult, error) {
	// Upstream emitBoundary delivers after invalidation; only the ctx getters
	// and actions a handler uses report the stale runner (runner.ts:809-888).
	eventType, outcome, err := boundaryBaseFields(baseEvent)
	if err != nil {
		return BoundaryDispatchResult{}, err
	}
	entries := []extension.SessionBoundaryDraft{}
	shouldContinue := false
	preview, err := buildContext(entries)
	if err != nil {
		return BoundaryDispatchResult{}, err
	}
	valid := true
	dispatchCtx := r.dispatchContext(ctx)
	wire := boundarywire.FromContext(ctx)
	for _, snapshot := range snapshotJSONEventHandlers(r.extensions, eventType) {
		ext := snapshot.ext
		for i, handler := range snapshot.handlers {
			event, state := withBoundaryState(baseEvent, extension.BoundaryState{Entries: entries, Continue: shouldContinue, Context: preview, Outcome: outcome})
			var handlerResult any
			var handlerErr error
			if wire != nil && !snapshot.jsonOnly[i] {
				handlerErr = wire.Deliver(preview)
			}
			if handlerErr == nil {
				handlerResult, handlerErr = callHandler(handler, event, dispatchCtx)
			}
			entries = state.Entries
			if handlerErr != nil {
				r.recordHandlerError(ctx, ext.Path, eventType, handlerErr)
			} else if handlerResult != nil {
				result, ok := coerceResult[extension.BoundaryResult](handlerResult)
				if !ok {
					if ptr, ptrOK := coerceResult[*extension.BoundaryResult](handlerResult); ptrOK && ptr != nil {
						result, ok = *ptr, true
					}
				}
				if !ok {
					r.recordHandlerError(ctx, ext.Path, eventType, fmt.Errorf("handler returned %T, expected extension.BoundaryResult", handlerResult))
				} else {
					if result.Entries != nil {
						entries = *result.Entries
					}
					if result.Continue != nil {
						shouldContinue = *result.Continue
					}
				}
			}
			projected, projectErr := buildContext(entries)
			if projectErr != nil {
				valid = false
				r.emitError(&extension.ExtensionError{
					ExtensionPath: extensionPath(*ext),
					Event:         eventType,
					Error:         "Invalid boundary entries: " + projectErr.Error(),
				})
				continue
			}
			preview = projected
			valid = true
		}
	}
	if !valid {
		return BoundaryDispatchResult{Context: preview}, nil
	}
	return BoundaryDispatchResult{Entries: entries, Continue: shouldContinue, Context: preview, Valid: true}, nil
}

func boundaryBaseFields(event extension.BoundaryBaseEvent) (string, extension.AgentActivityOutcome, error) {
	switch event := event.(type) {
	case extension.TurnEndEvent:
		if event.BoundaryState != nil {
			return event.Type, event.Outcome, nil
		}
	case *extension.AgentBeforeSettleEvent:
		if event != nil {
			return event.Type, event.Outcome, nil
		}
	}
	return "", "", errors.New("boundary event has no activity outcome")
}

func withBoundaryState(base extension.BoundaryBaseEvent, state extension.BoundaryState) (any, *extension.BoundaryState) {
	switch event := base.(type) {
	case extension.TurnEndEvent:
		event.BoundaryState = &state
		return event, &state
	case *extension.AgentBeforeSettleEvent:
		current := &extension.AgentBeforeSettleEvent{Type: event.Type, BoundaryState: state}
		return current, &current.BoundaryState
	}
	panic("invalid boundary event")
}

// EmitToolCall dispatches a ToolCallEvent to each handler in load order.
// It returns the first blocking result or the last non-blocking result.
// Handler errors stop dispatch and return to the caller, as in upstream.
func (r *Runner) EmitToolCall(ctx context.Context, event extension.ToolCallEvent) (*extension.ToolCallEventResult, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}
	if event == nil {
		return nil, nil
	}

	dispatchCtx, wire := eventwire.WithDispatch(r.dispatchContext(ctx))
	var result *extension.ToolCallEventResult

	for _, snapshot := range snapshotJSONEventHandlers(r.extensions, "tool_call") {
		ext, handlers := snapshot.ext, snapshot.handlers
		if len(handlers) == 0 {
			continue
		}
		for i, handler := range handlers {
			// A subprocess handler that assigned event.input left the next handlers that input (eventwire.Dispatch.Detach); the call's own input stays.
			current := event
			if detached, ok := wire.Detached().(extension.CustomToolCallEvent); ok {
				current = detached
			}
			handlerResult, err := callHandler(handler, current, dispatchCtx)
			if !snapshot.jsonOnly[i] {
				// A handler that holds the event's Go values may have edited its input.
				wire.Changed()
			}
			if err != nil {
				return nil, err
			}
			if handlerResult == nil {
				continue
			}
			typed, ok := coerceResult[*extension.ToolCallEventResult](handlerResult)
			if !ok {
				r.recordHandlerError(ctx, ext.Path, "tool_call",
					fmt.Errorf("handler returned %T, expected *extension.ToolCallEventResult", handlerResult))
				continue
			}
			result = typed
			if typed.Block {
				return typed, nil
			}
		}
	}
	return result, nil
}

// AwaitEventLoopTurns gives each extension that handles event and runs on an event loop of its own (Extension.EventLoopTurn) one turn of that loop, concurrently, and returns when every one took it. Pi runs its tools on the extensions' event loop, so the callbacks an event handler queued run before the tool's result; this keeps that order when the tool ran elsewhere.
// pig additive (D19): a turn that fails is not waited for; the extension's next dispatch reports its connection.
func (r *Runner) AwaitEventLoopTurns(ctx context.Context, event string) {
	var turns sync.WaitGroup
	for _, snapshot := range snapshotEventHandlers(r.extensions, event) {
		if turn := snapshot.ext.EventLoopTurn; turn != nil {
			turns.Go(func() { _ = turn(ctx) })
		}
	}
	turns.Wait()
}

// EmitToolResult dispatches a ToolResultEvent to every "tool_result"
// handler across all extensions, in load order. Each handler can mutate
// `content` / `details` / `isError`; mutations chain through subsequent
// handlers (the next handler sees the previous handler's output, not
// the original input). Returns the combined modification, or nil if no
// handler modified anything.
//
// Returns (nil, *StaleError) if the runner is retired (see assertEmitOpen).
//
// upstream: runner.ts:707-755 (emitToolResult)
//
// pig-specific: handler errors route via emitError (matches upstream's
// explicit try/catch in this method, runner.ts:733-740).
func (r *Runner) EmitToolResult(ctx context.Context, event extension.ToolResultEvent) (*extension.ToolResultEventResult, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}
	if event == nil {
		return nil, nil
	}

	dispatchCtx := r.dispatchContext(ctx)
	started := extension.DispatchStartedFromContext(ctx)

	// Upstream spreads the event into currentEvent and writes each handler's
	// content/details/isError/usage into it, so every handler sees its
	// predecessors' values. The chained values are rebuilt into the event's
	// own variant before each handler.
	curContent, curDetails, curIsError, curUsage, curStructured := extractToolResultFields(event)
	// caller is what the object the caller handed over holds: an edit a handler makes to that object (a block of the content, a member of the details) is in it, and a member a handler assigns another value is not (see [extension.ToolResultEdits]).
	caller := toolResultMembers{curContent, curDetails, curIsError, curUsage, curStructured}
	owns := toolResultOwns{content: true, details: true, structured: true, usage: true}
	deep := false
	var edits *extension.ToolResultEdits
	modified := false

	for _, snapshot := range snapshotEventHandlers(r.extensions, "tool_result") {
		ext, handlers := snapshot.ext, snapshot.handlers
		if len(handlers) == 0 {
			continue
		}
		for _, handler := range handlers {
			if edits == nil {
				edits = new(extension.ToolResultEdits)
			}
			event = withToolResultFields(event, curContent, curDetails, curIsError, curUsage, curStructured, edits)
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if started != nil {
				// The handler ran to its first await, which is when Pi starts the next call's hooks; a handler in an extension process reported it when its request was written.
				started()
			}
			// upstream: runner.ts emitToolResult hands every handler the one currentEvent, so an edit a handler makes in place is what the next handler sees, even when the handler then throws. An extension process reports the members it left different from the ones it received.
			if len(edits.Changed) > 0 {
				cur := toolResultMembers{curContent, curDetails, curIsError, curUsage, curStructured}
				deep = applyToolResultEdits(edits, &cur, &caller, &owns) || deep
				curContent, curDetails, curIsError, curUsage, curStructured = cur.content, cur.details, cur.isError, cur.usage, cur.structured
				*edits = extension.ToolResultEdits{}
			}
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "tool_result", err)
				continue
			}
			if handlerResult == nil {
				continue
			}
			typed, ok := coerceResult[*extension.ToolResultEventResult](handlerResult)
			if !ok {
				r.recordHandlerError(ctx, ext.Path, "tool_result",
					fmt.Errorf("handler returned %T, expected *extension.ToolResultEventResult", handlerResult))
				continue
			}

			if typed.Content != nil {
				curContent = typed.Content
				// upstream: structured content that is not replaced along with the content may no longer match it (runner.ts:1187).
				if typed.StructuredContent == nil {
					curStructured = nil
				}
				modified = true
			}
			if typed.Details != nil {
				curDetails = typed.Details
				modified = true
			}
			// upstream: `if (handlerResult.isError !== undefined)`. An omitted
			// isError keeps the chained flag.
			if typed.IsError != nil {
				curIsError = *typed.IsError
				modified = true
			}
			if typed.StructuredContent != nil {
				curStructured = typed.StructuredContent
				modified = true
			}
			if typed.Usage != nil {
				curUsage = typed.Usage
				modified = true
			}
		}
	}

	if !modified {
		if !deep {
			return nil, nil
		}
		// An edit made in place to the object the caller handed over is in the caller's result, which Pi's emit leaves it to read.
		return &extension.ToolResultEventResult{
			Content:           caller.content,
			Details:           caller.details,
			StructuredContent: caller.structured,
			IsError:           &caller.isError,
			Usage:             toolResultUsage(caller.usage),
		}, nil
	}
	return &extension.ToolResultEventResult{
		Content:           curContent,
		Details:           curDetails,
		StructuredContent: curStructured,
		IsError:           &curIsError,
		Usage:             toolResultUsage(curUsage),
	}, nil
}

// toolResultMembers are the members of a tool_result event a handler can change.
type toolResultMembers struct {
	content    []any
	details    any
	isError    bool
	usage      any
	structured json.RawMessage
}

// toolResultOwns says which members of the chain's current event are still the objects the caller handed over.
type toolResultOwns struct{ content, details, structured, usage bool }

// applyToolResultEdits writes the members a handler of an extension process left changed into cur, the chain's current event, and reports whether one of them is an edit to an object the caller handed over (which is then in caller too). A member the handler replaced with another object is no longer the caller's.
func applyToolResultEdits(edits *extension.ToolResultEdits, cur, caller *toolResultMembers, owns *toolResultOwns) (deep bool) {
	for _, name := range edits.Changed {
		shared := slices.Contains(edits.Shared, name)
		switch name {
		case "content":
			cur.content = edits.Members.Content
			if shared && owns.content {
				caller.content, deep = cur.content, true
			} else {
				owns.content = false
			}
		case "details":
			cur.details = edits.Members.Details
			if shared && owns.details {
				caller.details, deep = cur.details, true
			} else {
				owns.details = false
			}
		case "isError":
			cur.isError = edits.Members.IsError != nil && *edits.Members.IsError
		case "structuredContent":
			cur.structured = edits.Members.StructuredContent
			if shared && owns.structured {
				caller.structured, deep = cur.structured, true
			} else {
				owns.structured = false
			}
		case "usage":
			cur.usage = nil
			if edits.Members.Usage != nil {
				cur.usage = edits.Members.Usage
			}
			if shared && owns.usage {
				caller.usage, deep = cur.usage, true
			} else {
				owns.usage = false
			}
		}
	}
	return deep
}

// toolResultUsage is the chained usage as the typed override: the event carries the tool's own usage as a *ai.Usage or an
// ai.Usage, and a handler returns a *ai.Usage.
func toolResultUsage(usage any) *ai.Usage {
	switch value := usage.(type) {
	case *ai.Usage:
		return value
	case ai.Usage:
		return &value
	}
	return nil
}

// EmitInput dispatches an input event to every "input" handler across
// all extensions, in load order. streamingBehavior identifies a prompt queued
// as a steer or follow-up; an empty value represents idle input. The dispatch
// is a chain-transform with **handled-short-circuit** semantics:
//
//   - InputEventResultContinue   no-op (next handler sees same text/images)
//   - InputEventResultTransform  text/images update for next handler
//   - InputEventResultHandled    halts dispatch, surfaces "input was consumed"
//
// Return contract:
//   - If any handler returned Handled, that result is returned (chain stops).
//   - Otherwise, if any handler transformed text or images, returns a
//     Transform result with the final chained values.
//   - Otherwise returns Continue.
//
// Returns (nil, *StaleError) if the runner is retired (see assertEmitOpen).
//
// Handler errors are routed via emitError and the chain continues
// (matches upstream's explicit try/catch at runner.ts:1004-1011).
//
// upstream: runner.ts:1196-1228 (emitInput)
func (r *Runner) EmitInput(ctx context.Context, text string, images []extension.ImageContent, source extension.InputSource, streamingBehavior string) (extension.InputEventResult, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}

	dispatchCtx := r.dispatchContext(ctx)
	currentText := text
	currentImages := images
	imagesChanged := false // pig: explicit flag instead of upstream's reference-equality.

	for _, snapshot := range snapshotEventHandlers(r.extensions, "input") {
		ext, handlers := snapshot.ext, snapshot.handlers
		if len(handlers) == 0 {
			continue
		}
		for _, handler := range handlers {
			event := extension.InputEvent{
				Type:              "input",
				Text:              currentText,
				Images:            currentImages,
				Source:            source,
				StreamingBehavior: streamingBehavior,
			}
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "input", err)
				continue
			}
			if handlerResult == nil {
				continue
			}
			typed, ok := coerceInputEventResult(handlerResult)
			if !ok {
				r.recordHandlerError(ctx, ext.Path, "input",
					fmt.Errorf("handler returned %T, expected extension.InputEventResult", handlerResult))
				continue
			}

			switch v := typed.(type) {
			case extension.InputEventResultHandled:
				return v, nil
			case extension.InputEventResultTransform:
				currentText = v.Text
				// upstream: `result.images ?? currentImages` -
				// nil/undefined Images means "keep current".
				if v.Images != nil {
					currentImages = v.Images
					imagesChanged = true
				}
			case extension.InputEventResultContinue:
				// no-op
			}
		}
	}

	if currentText != text || imagesChanged {
		return extension.InputEventResultTransform{
			Text:   currentText,
			Images: currentImages,
		}, nil
	}
	return extension.InputEventResultContinue{}, nil
}

// EmitContext threads a messages slice through every "context"
// handler. Each handler can return a ContextEventResult with a new
// `Messages` slice; subsequent handlers see the previous handler's
// output. The runner returns the final chained slice.
//
// Upstream uses `structuredClone(messages)` to defensively deep-copy the
// input. Pig preserves the concrete Go values while recursively copying their
// pointers, interfaces, structs, slices, and maps.
//
// Returns (nil, *StaleError) if the runner is retired (see assertEmitOpen).
//
// Handler errors route via emitError; chain continues.
//
// upstream: runner.ts:809-839 (emitContext)
func cloneAgentMessages(messages []extension.AgentMessage) []extension.AgentMessage {
	cloned := make([]extension.AgentMessage, len(messages))
	for i, message := range messages {
		cloned[i] = cloneMessageValue(reflect.ValueOf(message)).Interface().(extension.AgentMessage)
	}
	return cloned
}

func cloneMessageValue(value reflect.Value) reflect.Value {
	if !value.IsValid() {
		return value
	}
	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		cloned := cloneMessageValue(value.Elem())
		out := reflect.New(value.Type()).Elem()
		out.Set(cloned)
		return out
	case reflect.Pointer:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		out := reflect.New(value.Type().Elem())
		out.Elem().Set(cloneMessageValue(value.Elem()))
		return out
	case reflect.Map:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		out := reflect.MakeMapWithSize(value.Type(), value.Len())
		iter := value.MapRange()
		for iter.Next() {
			out.SetMapIndex(cloneMessageValue(iter.Key()), cloneMessageValue(iter.Value()))
		}
		return out
	case reflect.Slice:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		out := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		for i := range value.Len() {
			out.Index(i).Set(cloneMessageValue(value.Index(i)))
		}
		return out
	case reflect.Array:
		out := reflect.New(value.Type()).Elem()
		for i := range value.Len() {
			out.Index(i).Set(cloneMessageValue(value.Index(i)))
		}
		return out
	case reflect.Struct:
		out := reflect.New(value.Type()).Elem()
		out.Set(value)
		for i := range value.NumField() {
			if out.Field(i).CanSet() && value.Field(i).CanInterface() {
				out.Field(i).Set(cloneMessageValue(value.Field(i)))
			}
		}
		return out
	default:
		return value
	}
}

func (r *Runner) EmitContext(ctx context.Context, messages []extension.AgentMessage) ([]extension.AgentMessage, error) {
	out, _, owned, err := r.emitContext(ctx, messages)
	if err == nil && !owned {
		// No handler needed a copy, so out is messages itself; upstream hands back a structuredClone.
		out = cloneAgentMessages(out)
	}
	return out, err
}

// EmitContextTracked is EmitContext that also reports whether any handler
// replaced the conversation list. Upstream compares list and message
// identity after each handler: an in-place edit, or a returned list holding
// the same message objects in the same order, leaves the conversation
// "unchanged", so the caller keeps every system message where it was
// (restoreSystemMessages). Only a replacement collapses them into one leading
// system message.
//
// upstream: runner.ts emitContext, sameMessages, restoreSystemMessages
func (r *Runner) EmitContextTracked(ctx context.Context, messages []extension.AgentMessage) ([]extension.AgentMessage, bool, error) {
	out, replaced, _, err := r.emitContext(ctx, messages)
	return out, replaced, err
}

// emitContext is EmitContextTracked that also reports whether the returned list is the runner's own: it is not when every handler read its event only as JSON and none replied with a list, so there was nothing to copy and the list is messages itself.
func (r *Runner) emitContext(ctx context.Context, messages []extension.AgentMessage) (out []extension.AgentMessage, replaced, owned bool, err error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, false, false, err
	}

	dispatchCtx, wire := eventwire.WithDispatch(r.dispatchContext(ctx))
	// current is the caller's own list until a handler that reads Go values is about to run or a reply replaces it: a subprocess handler reads the event only as JSON and cannot edit the caller's messages, so a dispatch of such handlers never copies them (upstream structuredClone protects the caller from a handler's edits).
	current := messages

	for _, snapshot := range snapshotJSONEventHandlers(r.extensions, "context") {
		ext, handlers := snapshot.ext, snapshot.handlers
		if len(handlers) == 0 {
			continue
		}
		for i, handler := range handlers {
			if err := ctx.Err(); err != nil {
				return nil, false, false, err
			}
			jsonOnly := snapshot.jsonOnly[i]
			if !jsonOnly && !owned {
				current, owned = cloneAgentMessages(current), true
			}
			// Handlers see their own list: an in-place reorder is a change to
			// that list (compared with the snapshot below), and a handler that
			// fails loses its list changes, as upstream's filtered
			// visibleMessages array does. Field edits reach the shared messages.
			snapshot := current
			given := current
			if !jsonOnly {
				given = slices.Clone(current)
			}
			event := extension.ContextEvent{Type: "context", Messages: given}
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if !jsonOnly {
				// A handler that holds the event's Go values may have edited the messages.
				wire.Changed()
			}
			if contextErr := ctx.Err(); contextErr != nil {
				return nil, false, false, contextErr
			}
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "context", err)
				// upstream: the handler's list is a filtered copy over the one set of message objects, so its edit to a message stays after a throw and its change to the list does not. An extension process reports the messages it was handed as it left them beside its error.
				if raw, ok := handlerResult.(json.RawMessage); ok {
					if typed, ok := coerceResult[*extension.ContextEventResult](raw); ok && len(typed.Messages) == len(snapshot) {
						current, owned = typed.Messages, true
						wire.Changed()
					}
				}
				continue
			}
			var returned []extension.AgentMessage
			if handlerResult != nil {
				typed, ok := coerceResult[*extension.ContextEventResult](handlerResult)
				if !ok {
					r.recordHandlerError(ctx, ext.Path, "context",
						fmt.Errorf("handler returned %T, expected *extension.ContextEventResult", handlerResult))
					continue
				}
				returned = typed.Messages
			}
			if returned != nil {
				// handlerResult.messages
				if !contextListUnchanged(handlerResult, returned, snapshot) {
					replaced = true
				}
				current, owned = returned, true
				wire.Changed()
				continue
			}
			// No returned list: upstream uses event.messages when the handler
			// changed that list in place. A JSON-only handler's list is the one it
			// was given.
			if !jsonOnly && !sameMessageList(given, snapshot) {
				replaced = true
				current = given
			}
		}
	}
	return current, replaced, owned, nil
}

// contextListUnchanged reports whether a context handler's returned list is
// the list it was given, as upstream sameMessages decides by identity. A
// subprocess SDK decides identity on its side of the wire and reports it as
// _pigContextUnchanged; a missing report counts as a replacement.
func contextListUnchanged(handlerResult any, returned, given []extension.AgentMessage) bool {
	if len(returned) != len(given) {
		return false
	}
	var raw []byte
	switch value := handlerResult.(type) {
	case json.RawMessage:
		raw = value
	case *json.RawMessage:
		if value != nil {
			raw = *value
		}
	}
	if raw != nil {
		var report struct {
			Unchanged *bool `json:"_pigContextUnchanged"`
		}
		return json.Unmarshal(raw, &report) == nil && report.Unchanged != nil && *report.Unchanged
	}
	return sameMessageList(returned, given)
}

// sameMessageList is upstream sameMessages: same length, same message
// identities in the same order.
func sameMessageList(left, right []extension.AgentMessage) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !sameMessageIdentity(reflect.ValueOf(left[i]), reflect.ValueOf(right[i])) {
			return false
		}
	}
	return true
}

// sameMessageIdentity is JavaScript object identity for Go message values:
// references (pointers, maps, slices) must be the same reference, and a
// struct is the same message when every field is. agent.AgentMessage holds
// its message by pointer, so an in-place edit keeps identity while a rebuilt
// message does not.
func sameMessageIdentity(a, b reflect.Value) bool {
	if !a.IsValid() || !b.IsValid() {
		return a.IsValid() == b.IsValid()
	}
	if a.Type() != b.Type() {
		return false
	}
	switch a.Kind() {
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return sameMessageIdentity(a.Elem(), b.Elem())
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return a.Pointer() == b.Pointer() && (a.Kind() != reflect.Slice || a.Len() == b.Len())
	case reflect.Struct:
		for i := range a.NumField() {
			if !sameMessageIdentity(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for i := range a.Len() {
			if !sameMessageIdentity(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	default:
		// The remaining kinds are scalars, which compare by value.
		return a.Equal(b)
	}
}

// EmitContextWithSystem runs the second request-time phase: every
// "context_with_system" handler sees the full transcript, system messages
// included, and its returned messages are used as returned. Removing the
// leading system message is reported but honored. Handler errors are reported
// and the chain continues.
//
// upstream: runner.ts emitContext, context_with_system phase
func (r *Runner) EmitContextWithSystem(ctx context.Context, messages []extension.AgentMessage) ([]extension.AgentMessage, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}
	dispatchCtx, wire := eventwire.WithDispatch(r.dispatchContext(ctx))
	// The transform is request-only (upstream structuredClone before both phases), so a handler that reads Go values and may edit messages in place gets a copy. A subprocess handler reads the event only as JSON and cannot edit the caller's messages: a dispatch of such handlers never copies them.
	current := messages
	owned := false
	for _, snapshot := range snapshotJSONEventHandlers(r.extensions, "context_with_system") {
		ext := snapshot.ext
		for i, handler := range snapshot.handlers {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			jsonOnly := snapshot.jsonOnly[i]
			if !jsonOnly && !owned {
				current, owned = cloneAgentMessages(current), true
			}
			hadLeadingSystem := len(current) > 0 && current[0].Role() == "system"
			event := extension.ContextWithSystemEvent{Type: "context_with_system", Messages: current}
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if !jsonOnly {
				// A handler that holds the event's Go values may have edited the messages.
				wire.Changed()
			}
			if contextErr := ctx.Err(); contextErr != nil {
				return nil, contextErr
			}
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "context_with_system", err)
				continue
			}
			if handlerResult != nil {
				typed, ok := coerceResult[*extension.ContextEventResult](handlerResult)
				if !ok {
					r.recordHandlerError(ctx, ext.Path, "context_with_system",
						fmt.Errorf("handler returned %T, expected *extension.ContextEventResult", handlerResult))
					continue
				}
				if typed.Messages != nil {
					current, owned = typed.Messages, true
					wire.Changed()
				}
			}
			if hadLeadingSystem && (len(current) == 0 || current[0].Role() != "system") {
				r.recordHandlerError(ctx, ext.Path, "context_with_system", errLeadingSystemRemoved)
			}
		}
	}
	return current, nil
}

var errLeadingSystemRemoved = errors.New("Handler removed the leading system message; the request has no prompt or initial tool declarations. Keep it at index 0 or replace a dropped prefix with getCurrentSystemMessage().")

// EmitBeforeProviderRequest threads a provider-request payload through
// every "before_provider_request" handler. Each handler can return a
// new payload; subsequent handlers see the previous handler's output.
// The runner returns the final chained payload.
//
// Returns (nil, *StaleError) if the runner is retired (see assertEmitOpen).
//
// Handler errors route via emitError; chain continues.
//
// upstream: runner.ts:841-873 (emitBeforeProviderRequest)
//
// pig note: the payload type is `any` because upstream types it as
// `unknown` (provider-specific). Callers cast back to the concrete
// provider request type after this returns.
func (r *Runner) EmitBeforeProviderRequest(ctx context.Context, payload any) (any, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}

	dispatchCtx := r.dispatchContext(ctx)
	current := payload

	for _, snapshot := range snapshotEventHandlers(r.extensions, "before_provider_request") {
		ext, handlers := snapshot.ext, snapshot.handlers
		if len(handlers) == 0 {
			continue
		}
		for _, handler := range handlers {
			event := extension.BeforeProviderRequestEvent{
				Type:    "before_provider_request",
				Payload: current,
			}
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "before_provider_request", err)
				// Upstream's catch keeps currentPayload as the handler left it: an in-place edit before a throw is in the request. An extension in another process reports the payload it left beside its error (raw JSON); a result a native handler returns beside its error is no result in Pi, where a throw returns nothing.
				if _, edited := handlerResult.(json.RawMessage); !edited {
					continue
				}
			}
			// Upstream: `if (handlerResult !== undefined) currentPayload = handlerResult`.
			// In Go, nil is the closest equivalent of undefined; a handler
			// that genuinely wants to set payload to a typed nil should
			// return a non-nil any wrapping it.
			if handlerResult != nil {
				current = handlerResult
			}
		}
	}
	return current, nil
}

// EmitMessageEnd dispatches message_end to every handler in load order. Each
// handler sees the event with the latest message; a handler may return a replacement with the
// same role. It returns the final replacement, or nil (upstream undefined) when no handler replaced
// the message. Handler errors and role changes are reported and skipped.
//
// upstream: runner.ts:1043-1080 (emitMessageEnd)
func (r *Runner) EmitMessageEnd(ctx context.Context, event extension.MessageEndEvent) (*extension.AgentMessage, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}
	dispatchCtx := r.dispatchContext(ctx)
	current := event.Message
	modified := false
	for _, snapshot := range snapshotEventHandlers(r.extensions, "message_end") {
		ext := snapshot.ext
		for _, handler := range snapshot.handlers {
			currentEvent := event
			currentEvent.Message = current
			handlerCtx := dispatchCtx
			if modified {
				// A handler after a replacement holds the replacement, which is no object Pi shares with any other payload (runner.ts emitMessageEnd).
				handlerCtx = extension.WithMessageSequences(dispatchCtx, nil)
			}
			handlerResult, err := callHandler(handler, currentEvent, handlerCtx)
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "message_end", err)
				continue
			}
			if handlerResult == nil {
				continue
			}
			typed, ok := coerceResult[*extension.MessageEndEventResult](handlerResult)
			if !ok || typed == nil || typed.Message == nil {
				continue
			}
			if typed.Message.Role() != current.Role() {
				r.recordHandlerError(ctx, ext.Path, "message_end", errors.New("message_end handlers must return a message with the same role"))
				continue
			}
			current = *typed.Message
			modified = true
		}
	}
	if !modified {
		return nil, nil
	}
	return &current, nil
}

// EmitBeforeProviderHeaders lets every "before_provider_headers" handler
// mutate the outgoing request headers in place; a nil value deletes a header.
// What a handler returns is ignored, as in Pi. A handler in another process
// cannot share the map, so its reply carries the headers it left (raw JSON,
// also beside its error) and they replace the current headers; the result a
// native handler returns is no result. Handler errors are reported and the
// chain continues.
//
// upstream: runner.ts:1399-1425 (emitBeforeProviderHeaders)
func (r *Runner) EmitBeforeProviderHeaders(ctx context.Context, headers extension.ProviderHeaders) (extension.ProviderHeaders, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}
	if headers == nil {
		headers = extension.ProviderHeaders{}
	}
	dispatchCtx := r.dispatchContext(ctx)
	for _, snapshot := range snapshotEventHandlers(r.extensions, "before_provider_headers") {
		ext := snapshot.ext
		for _, handler := range snapshot.handlers {
			event := extension.BeforeProviderHeadersEvent{Type: "before_provider_headers", Headers: headers}
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "before_provider_headers", err)
			}
			// Upstream's catch keeps the headers as the handler left them: an in-place edit before a throw is in the request. Only an extension in another process reports them (raw JSON).
			if _, left := handlerResult.(json.RawMessage); !left {
				continue
			}
			replacement, ok := coerceResult[extension.ProviderHeaders](handlerResult)
			if !ok {
				r.recordHandlerError(ctx, ext.Path, "before_provider_headers",
					fmt.Errorf("handler returned %T, expected the mutated headers", handlerResult))
				continue
			}
			clear(headers)
			maps.Copy(headers, replacement)
		}
	}
	return headers, nil
}

// EmitUserBash dispatches a user_bash event to every "user_bash" handler. The
// first handler that returns a result wins and later handlers do not run
// (first-wins, opposite of EmitToolCall).
//
// A handler error, or a result that is not exactly one valid operations or
// result object, is reported through emitError and returned, so callers fail
// closed instead of running the command locally (upstream #9068).
//
// Returns (nil, *StaleError) if the runner is retired (see assertEmitOpen).
//
// upstream: runner.ts emitUserBash, isUserBashEventResult
func (r *Runner) EmitUserBash(ctx context.Context, event extension.UserBashEvent) (*extension.UserBashEventResult, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}

	dispatchCtx := r.dispatchContext(ctx)

	for _, snapshot := range snapshotEventHandlers(r.extensions, "user_bash") {
		ext := snapshot.ext
		for _, handler := range snapshot.handlers {
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if err == nil && isUndefinedHandlerResult(handlerResult) {
				continue
			}
			var typed *extension.UserBashEventResult
			if err == nil {
				var ok bool
				typed, ok = coerceUserBashEventResult(handlerResult)
				if !ok || !isUserBashEventResult(typed) {
					err = errInvalidUserBashResult
				}
			}
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "user_bash", err)
				return nil, err
			}
			return typed, nil
		}
	}
	return nil, nil
}

var errInvalidUserBashResult = errors.New("Invalid user_bash handler result: return undefined for local execution or exactly one valid { operations } or { result } object")

// isUndefinedHandlerResult reports a handler result that is upstream's
// undefined: nothing returned, or a JSON null from a subprocess extension.
func isUndefinedHandlerResult(result any) bool {
	switch value := result.(type) {
	case nil:
		return true
	case json.RawMessage:
		return len(bytes.TrimSpace(value)) == 0 || string(bytes.TrimSpace(value)) == "null"
	case *json.RawMessage:
		return value == nil || len(bytes.TrimSpace(*value)) == 0 || string(bytes.TrimSpace(*value)) == "null"
	case *extension.UserBashEventResult:
		return value == nil
	}
	return false
}

// coerceUserBashEventResult preserves property presence before decoding optional Go fields.
// Ports packages/coding-agent/src/core/extensions/runner.ts (isUserBashEventResult).
func coerceUserBashEventResult(value any) (*extension.UserBashEventResult, bool) {
	var raw json.RawMessage
	switch v := value.(type) {
	case json.RawMessage:
		raw = v
	case *json.RawMessage:
		if v != nil {
			raw = *v
		}
	}
	if len(raw) > 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, false
		}
		_, hasOperations := fields["operations"]
		_, hasResult := fields["result"]
		if hasOperations == hasResult {
			return nil, false
		}
		if hasResult {
			var result map[string]any
			if err := json.Unmarshal(fields["result"], &result); err != nil || result == nil {
				return nil, false
			}
			exitCode, present := result["exitCode"]
			var undefined bool
			if marker, ok := fields["_pigUserBashExitCodeUndefined"]; ok {
				if err := json.Unmarshal(marker, &undefined); err != nil {
					return nil, false
				}
			}
			if undefined {
				if present {
					return nil, false
				}
				result["exitCode"] = nil
			} else if !present || exitCode == nil {
				return nil, false
			}
			if path, present := result["fullOutputPath"]; present && path == nil {
				return nil, false
			}
			if fullErr, present := result["fullOutputError"]; present && fullErr == nil {
				return nil, false
			}
			return &extension.UserBashEventResult{Result: result}, true
		}
	}
	return coerceResult[*extension.UserBashEventResult](value)
}

// isUserBashEventResult requires exactly one executable operations or complete result object. A present nil native exit code represents the required number-or-undefined property. Raw JSON null remains invalid; the SDK marks undefined before serialization loses property presence.
// upstream: packages/coding-agent/src/core/extensions/runner.ts:isUserBashEventResult
func isUserBashEventResult(result *extension.UserBashEventResult) bool {
	if result == nil || (result.Operations == nil) == (result.Result == nil) {
		return false
	}
	if result.Operations != nil {
		return true
	}
	record, ok := result.Result.(map[string]any)
	if !ok {
		// A Go handler may return a typed result; judge its JSON form, which is
		// what a subprocess extension sends.
		encoded, err := json.Marshal(result.Result)
		if err != nil || json.Unmarshal(encoded, &record) != nil || record == nil {
			return false
		}
		result.Result = record
	}
	if _, ok := record["output"].(string); !ok {
		return false
	}
	if exitCode, present := record["exitCode"]; !present || (exitCode != nil && !isUserBashNumber(exitCode)) {
		return false
	}
	if _, ok := record["cancelled"].(bool); !ok {
		return false
	}
	if _, ok := record["truncated"].(bool); !ok {
		return false
	}
	if path, present := record["fullOutputPath"]; present && path != nil {
		if _, ok := path.(string); !ok {
			return false
		}
	}
	if fullErr, present := record["fullOutputError"]; present && fullErr != nil {
		if _, ok := fullErr.(string); !ok {
			return false
		}
	}
	return true
}

func isUserBashNumber(value any) bool {
	if number, ok := value.(json.Number); ok {
		_, err := number.Float64()
		return err == nil
	}
	switch reflect.ValueOf(value).Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}

// EmitBeforeAgentStart dispatches a before_agent_start event to every
// handler. Specialized aggregator: each handler can (a) push a custom
// message into the result; (b) mutate the system prompt for subsequent
// handlers. Returns the combined result, or nil if no handler modified
// state.
//
// **Upstream-specific shape**: the system prompt is mutable across the
// chain: each handler sees the LATEST mutated value via
// `event.SystemPrompt` and can override it via `result.SystemPrompt`.
// Subsequent handlers see the override. The final SystemPrompt in the
// returned result is the cumulatively-mutated value.
//
// The event and Context getter both expose the latest system prompt. Each
// handler's override becomes the input observed by the next handler.
//
// Every handler receives the same per-run copy of systemPromptOptions. Its
// section and selectedTools edits reach later handlers and the result, and
// they persist when the handler then fails.
//
// Returns (nil, *StaleError) if the runner is retired (see assertEmitOpen).
//
// Handler errors route via emitError; chain continues.
//
// upstream: runner.ts:1427-1477 (emitBeforeAgentStart(trigger, systemPromptOptions)): each handler's event spreads the trigger, a user
// prompt or the custom message that starts the run.
func (r *Runner) EmitBeforeAgentStart(
	ctx context.Context,
	trigger extension.BeforeAgentStartTrigger,
	systemPromptOptions extension.BuildSystemPromptOptions,
) (*extension.BeforeAgentStartCombinedResult, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}

	// runner.ts:1317 normalizeBuildSystemPromptOptions: handlers share one copy of the caller's options, so no edit reaches the caller's base object.
	currentOptions := clonePromptOptions(systemPromptOptions)
	hadSections := len(*currentOptions.Sections) > 0
	original := clonePromptOptions(*currentOptions)
	selectedBefore := slices.Clone(currentOptions.SelectedTools)
	promptCtx, wire := eventwire.WithDispatch(extension.WithBeforeAgentStartOptions(ctx, currentOptions))
	var messages []extension.CustomMessageRef
	systemPromptModified := false
	// runner.ts:1426 renderCurrentSystemPrompt: the prompt every handler and ctx.getSystemPrompt() see is built from the shared options, so an edit to sections, tools or forceSystemPrompt reaches the next reader.
	// The render is a pure function of the options, so a handler that leaves them as they were reads the prompt the last render built; only an edit renders again.
	var lastRender struct {
		options *extension.BuildSystemPromptOptions
		text    string
		err     error
	}
	renderCurrentSystemPrompt := func() (string, error) {
		if lastRender.options != nil && reflect.DeepEqual(*lastRender.options, *currentOptions) {
			return lastRender.text, lastRender.err
		}
		text, err := RenderSystemPrompt(*currentOptions)
		lastRender.options, lastRender.text, lastRender.err = clonePromptOptions(*currentOptions), text, err
		return text, err
	}
	// runner.ts:1430-1433: the event's systemPrompt is a getter of the same render, so a Go handler reads its own edits.
	systemPrompt := extension.NewSystemPrompt(renderCurrentSystemPrompt)
	// A handler that reads its event only as JSON receives the prompt rendered before it runs: a render that fails fails that handler, as reading Pi's getter throws.
	// The render serves the next such handler while no change to the options was recorded (eventwire).
	var renderedVersion uint64
	hasRendered := false
	var forcedByResult string

	for _, snapshot := range snapshotJSONEventHandlers(r.extensions, "before_agent_start") {
		ext, handlers := snapshot.ext, snapshot.handlers
		if len(handlers) == 0 {
			continue
		}
		for i, handler := range handlers {
			actions := r.actions()
			actions.GetSystemPrompt = func() string {
				if err := r.assertActive(); err != nil {
					panic(err)
				}
				text, err := renderCurrentSystemPrompt()
				if err != nil {
					panic(err) // runner.ts:1433: the getter throws and the handler fails
				}
				return text
			}
			extCtx := extension.NewContext(r.cwd, nil, r.assertActive, actions)
			dispatchCtx := extension.WithContext(promptCtx, extCtx)
			version := wire.Version()
			if snapshot.jsonOnly[i] && (!hasRendered || renderedVersion != version) {
				if _, renderErr := renderCurrentSystemPrompt(); renderErr != nil {
					r.recordHandlerError(ctx, ext.Path, "before_agent_start", renderErr)
					continue
				}
				renderedVersion, hasRendered = version, true
			}
			event := extension.BeforeAgentStartEvent{
				Type:                "before_agent_start",
				MessageType:         trigger.MessageType,
				Prompt:              trigger.Prompt,
				Images:              trigger.Images,
				Message:             trigger.Message,
				SystemPrompt:        systemPrompt,
				SystemPromptOptions: *currentOptions,
			}
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if !snapshot.jsonOnly[i] {
				// A handler that holds the shared options may have edited them.
				wire.Changed()
			}
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "before_agent_start", err)
				continue
			}
			if handlerResult == nil {
				continue
			}
			typed, ok := coerceResult[*extension.BeforeAgentStartEventResult](handlerResult)
			if !ok {
				r.recordHandlerError(ctx, ext.Path, "before_agent_start",
					fmt.Errorf("handler returned %T, expected *extension.BeforeAgentStartEventResult", handlerResult))
				continue
			}
			if typed == nil {
				continue
			}
			if typed.Message != nil {
				messages = append(messages, *typed.Message)
			}
			// upstream: `if (result.systemPrompt !== undefined)`.
			if typed.SystemPrompt != nil {
				forcedByResult = *typed.SystemPrompt
				currentOptions.ForceSystemPrompt = new(*typed.SystemPrompt)
				systemPromptModified = true
				wire.Changed()
			}
		}
	}

	// A handler may edit or replace selectedTools; the Session decides whether the edit replaces the live loadout.
	selected, selectedEdited, err := extension.ResolveBeforeAgentStartSelectedTools(promptCtx, selectedBefore)
	if err != nil {
		return nil, err
	}
	currentOptions.SelectedTools = selected
	if currentOptions.Sections == nil {
		currentOptions.Sections = &ai.OrderedSections{}
	}
	hasSections := hadSections || len(*currentOptions.Sections) > 0
	// runner.ts:1462 returns the shared options object after every handler ran, and the run's prompt is built from it: an edit to any field, not only sections and selectedTools, reaches the request.
	optionsEdited := !reflect.DeepEqual(original, currentOptions)
	if len(messages) == 0 && !systemPromptModified && !hasSections && !selectedEdited && !optionsEdited {
		return nil, nil
	}
	combined := &extension.BeforeAgentStartCombinedResult{SelectedToolsEdited: selectedEdited}
	// A returned systemPrompt that a later handler cleared from the options leaves them unedited; they still decide the forced prompt (agent-session.ts:1724).
	if hasSections || selectedEdited || optionsEdited || systemPromptModified {
		combined.SystemPromptOptions = currentOptions
	}
	if len(messages) > 0 {
		combined.Messages = messages
	}
	if systemPromptModified {
		combined.SystemPrompt = &forcedByResult
	}
	return combined, nil
}

// RenderSystemPrompt is Pi's buildSystemPrompt(options) (system-prompt.ts:208): an exact forced prompt, or the base sections for the options with their custom sections applied, rendered as the transcript's system message replays them. An invalid custom section is an error, as Pi's builder throws.
func RenderSystemPrompt(options extension.BuildSystemPromptOptions) (string, error) {
	if options.ForceSystemPrompt != nil {
		return *options.ForceSystemPrompt, nil
	}
	var custom ai.OrderedSections
	if options.Sections != nil {
		custom = *options.Sections
	}
	sections, err := prompts.ApplyCustomSystemPromptSections(prompts.BuildSystemPromptSections(prompts.FromExtensionOptions(options)), custom)
	if err != nil {
		return "", err
	}
	return ai.GetCurrentSystemPrompt([]ai.Message{ai.SystemMessage{Content: ai.SystemText(""), Sections: sections}}), nil
}

// clonePromptOptions copies every collection that a handler can edit, as upstream normalizeBuildSystemPromptOptions does. Sections is always a distinct non-nil collection.
func clonePromptOptions(options extension.BuildSystemPromptOptions) *extension.BuildSystemPromptOptions {
	return new(extension.NormalizeBuildSystemPromptOptions(options))
}

// EmitResourcesDiscover dispatches a resources_discover event to every
// handler and aggregates the returned skill/prompt/theme paths,
// attributing each path to its source extension.
//
// Returns the aggregated result with empty (non-nil) slices when no
// handler returned any paths. Returns (nil, *StaleError) if the runner
// is retired (see assertEmitOpen).
//
// Handler errors route via emitError; chain continues.
//
// upstream: runner.ts:941-988 (emitResourcesDiscover)
func (r *Runner) EmitResourcesDiscover(
	ctx context.Context,
	cwd string,
	reason string,
) (*extension.ResourcesDiscoverAggregateResult, error) {
	if err := r.assertEmitOpen(); err != nil {
		return nil, err
	}

	dispatchCtx := r.dispatchContext(ctx)
	out := &extension.ResourcesDiscoverAggregateResult{
		SkillPaths:  []extension.AttributedResourcePath{},
		PromptPaths: []extension.AttributedResourcePath{},
		ThemePaths:  []extension.AttributedResourcePath{},
	}

	for _, snapshot := range snapshotEventHandlers(r.extensions, "resources_discover") {
		ext, handlers := snapshot.ext, snapshot.handlers
		if len(handlers) == 0 {
			continue
		}
		for _, handler := range handlers {
			event := extension.ResourcesDiscoverEvent{
				Type:   "resources_discover",
				Cwd:    cwd,
				Reason: reason,
			}
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, "resources_discover", err)
				continue
			}
			if handlerResult == nil {
				continue
			}
			typed, ok := coerceResult[*extension.ResourcesDiscoverResult](handlerResult)
			if !ok {
				r.recordHandlerError(ctx, ext.Path, "resources_discover",
					fmt.Errorf("handler returned %T, expected *extension.ResourcesDiscoverResult", handlerResult))
				continue
			}

			for _, p := range typed.SkillPaths {
				out.SkillPaths = append(out.SkillPaths, extension.AttributedResourcePath{
					Path: p, ExtensionPath: ext.Path,
				})
			}
			for _, p := range typed.PromptPaths {
				out.PromptPaths = append(out.PromptPaths, extension.AttributedResourcePath{
					Path: p, ExtensionPath: ext.Path,
				})
			}
			for _, p := range typed.ThemePaths {
				out.ThemePaths = append(out.ThemePaths, extension.AttributedResourcePath{
					Path: p, ExtensionPath: ext.Path,
				})
			}
		}
	}
	return out, nil
}

// extractToolResultFields pulls the chainable fields (content, details,
// isError) out of any ToolResultEvent variant. Used by EmitToolResult
// to seed the mutation chain.
func extractToolResultFields(event extension.ToolResultEvent) (content []any, details any, isError bool, usage any, structured json.RawMessage) {
	switch e := event.(type) {
	case extension.BashToolResultEvent:
		return e.Content, e.Details, e.IsError, e.Usage, e.StructuredContent
	case extension.PowerShellToolResultEvent:
		return e.Content, e.Details, e.IsError, e.Usage, e.StructuredContent
	case extension.ReadToolResultEvent:
		return e.Content, e.Details, e.IsError, e.Usage, e.StructuredContent
	case extension.EditToolResultEvent:
		return e.Content, e.Details, e.IsError, e.Usage, e.StructuredContent
	case extension.WriteToolResultEvent:
		return e.Content, e.Details, e.IsError, e.Usage, e.StructuredContent
	case extension.GrepToolResultEvent:
		return e.Content, e.Details, e.IsError, e.Usage, e.StructuredContent
	case extension.FindToolResultEvent:
		return e.Content, e.Details, e.IsError, e.Usage, e.StructuredContent
	case extension.LsToolResultEvent:
		return e.Content, e.Details, e.IsError, e.Usage, e.StructuredContent
	case extension.CustomToolResultEvent:
		return e.Content, e.Details, e.IsError, e.Usage, e.StructuredContent
	}
	return nil, nil, false, nil, nil
}

// withToolResultFields returns event with the chained content, details,
// isError and usage. A built-in variant keeps its typed details only when a
// handler's replacement converts to them without loss; otherwise the event
// continues as a CustomToolResultEvent with the same toolName carrying the
// replacement exactly, as upstream assigns handlerResult.details as returned.
func withToolResultFields(event extension.ToolResultEvent, content []any, details any, isError bool, usage any, structured json.RawMessage, edits *extension.ToolResultEdits) extension.ToolResultEvent {
	base := func(b extension.ToolResultEventBase) extension.ToolResultEventBase {
		b.Content, b.IsError, b.Usage, b.StructuredContent, b.Edits = content, isError, usage, structured, edits
		return b
	}
	generic := func(b extension.ToolResultEventBase, toolName string) extension.ToolResultEvent {
		return extension.CustomToolResultEvent{ToolResultEventBase: base(b), ToolName: toolName, Details: details}
	}
	switch e := event.(type) {
	case extension.BashToolResultEvent:
		if typed, ok := typedDetails[extension.BashToolDetails](details); ok {
			e.ToolResultEventBase, e.Details = base(e.ToolResultEventBase), typed
			return e
		}
		return generic(e.ToolResultEventBase, e.ToolName)
	case extension.PowerShellToolResultEvent:
		if typed, ok := typedDetails[extension.PowerShellToolDetails](details); ok {
			e.ToolResultEventBase, e.Details = base(e.ToolResultEventBase), typed
			return e
		}
		return generic(e.ToolResultEventBase, e.ToolName)
	case extension.ReadToolResultEvent:
		if typed, ok := typedDetails[extension.ReadToolDetails](details); ok {
			e.ToolResultEventBase, e.Details = base(e.ToolResultEventBase), typed
			return e
		}
		return generic(e.ToolResultEventBase, e.ToolName)
	case extension.EditToolResultEvent:
		if typed, ok := typedDetails[extension.EditToolDetails](details); ok {
			e.ToolResultEventBase, e.Details = base(e.ToolResultEventBase), typed
			return e
		}
		return generic(e.ToolResultEventBase, e.ToolName)
	case extension.WriteToolResultEvent:
		e.ToolResultEventBase, e.Details = base(e.ToolResultEventBase), details
		return e
	case extension.GrepToolResultEvent:
		if typed, ok := typedDetails[extension.GrepToolDetails](details); ok {
			e.ToolResultEventBase, e.Details = base(e.ToolResultEventBase), typed
			return e
		}
		return generic(e.ToolResultEventBase, e.ToolName)
	case extension.FindToolResultEvent:
		if typed, ok := typedDetails[extension.FindToolDetails](details); ok {
			e.ToolResultEventBase, e.Details = base(e.ToolResultEventBase), typed
			return e
		}
		return generic(e.ToolResultEventBase, e.ToolName)
	case extension.LsToolResultEvent:
		if typed, ok := typedDetails[extension.LsToolDetails](details); ok {
			e.ToolResultEventBase, e.Details = base(e.ToolResultEventBase), typed
			return e
		}
		return generic(e.ToolResultEventBase, e.ToolName)
	case extension.CustomToolResultEvent:
		e.ToolResultEventBase, e.Details = base(e.ToolResultEventBase), details
		return e
	}
	return event
}

// typedDetails converts details to *T and reports whether that is lossless:
// the typed value encodes to the same JSON value as details.
func typedDetails[T any](details any) (*T, bool) {
	switch value := details.(type) {
	case nil:
		return nil, true
	case *T:
		return value, true
	}
	raw, err := json.Marshal(details)
	if err != nil {
		return nil, false
	}
	out := new(T)
	if json.Unmarshal(raw, out) != nil {
		return nil, false
	}
	back, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	var want, got any
	if json.Unmarshal(raw, &want) != nil || json.Unmarshal(back, &got) != nil || !reflect.DeepEqual(want, got) {
		return nil, false
	}
	return out, true
}

// Emit dispatches a generic ExtensionEvent to every handler registered
// for the event's type, in load order. Used for events that don't have
// a dedicated EmitXxx method: session_start, session_shutdown,
// session_before_switch/fork/compact/tree, session_compact,
// session_tree, agent_start/end, turn_start/end, message_start/update/end,
// tool_execution_start/update/end, model_select, after_provider_response.
//
// Result type:
//   - For SessionBefore* events (Switch/Fork/Compact/Tree): if any handler
//     returns a result with Cancel=true, dispatch halts and that result is
//     returned. Otherwise the LAST non-nil result is returned. Callers
//     type-assert against the appropriate *SessionBefore*Result.
//   - For all other events: returns nil after running all handlers.
//
// An invalidated runner still delivers the event, as upstream emit does; the
// ctx getters and actions a handler uses report the stale runner.
//
// Handler errors are routed via emitError and the chain continues
// (matches upstream's try/catch at runner.ts:691-699). An invocation acknowledgment marks the first handler's return or runtime suspension; Emit itself still awaits the entire chain.
//
// upstream: runner.ts:988-1017 (emit<TEvent>)
//
// pig note: upstream uses TS conditional types (`RunnerEmitResult<TEvent>`)
// for type-narrowing the result based on the input event type. Go's type
// system can't express this, so the result is `any` and callers
// type-assert. The 4 SessionBefore* event types are documented as the
// only types whose result is non-nil in the godoc above.
func (r *Runner) Emit(ctx context.Context, event extension.ExtensionEvent) (any, error) {
	if event == nil {
		return nil, nil
	}

	eventType, err := readEventType(event)
	if err != nil {
		return nil, err
	}

	dispatchCtx := r.dispatchContext(ctx)
	isSessionBefore := isSessionBeforeEvent(event)
	var result any

	for _, snapshot := range snapshotEventHandlers(r.extensions, eventType) {
		ext, handlers := snapshot.ext, snapshot.handlers
		if len(handlers) == 0 {
			continue
		}
		for _, handler := range handlers {
			handlerResult, err := callHandler(handler, event, dispatchCtx)
			if err != nil {
				r.recordHandlerError(ctx, ext.Path, eventType, err)
				invocation.Acknowledge(dispatchCtx)
				continue
			}
			// Upstream runner.ts:emit suspends at await handler even when the handler returns synchronously.
			invocation.Acknowledge(dispatchCtx)
			if handlerResult == nil {
				continue
			}
			if isSessionBefore {
				result = handlerResult
				if sessionBeforeIsCancel(handlerResult) {
					return handlerResult, nil
				}
			}
		}
	}
	return result, nil
}

// callHandler invokes an extension event handler, converting a panic into an
// error so a single misbehaving extension cannot crash the host process and
// leave the terminal in raw mode. Mirrors upstream runner.ts, which wraps
// every handler dispatch in try/catch and routes throws to emitError
// (runner.ts:702-714). Callers already record the returned error via
// recordHandlerError, so a panicking handler is isolated and surfaced the
// same way a returned error is.
//
//pig:hotpath
func callHandler(handler extension.HandlerFn, args ...any) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			result = nil
			err = &handlerPanicError{
				message: fmt.Sprintf("extension handler panicked: %v", r),
				stack:   string(debug.Stack()),
			}
		}
	}()
	result, err = handler(args...)
	return noResultAsNil(result), err
}

// handlerPanicError is a recovered handler panic. Its stack is the panicking
// goroutine's, the Go counterpart of a thrown JavaScript error's `stack`.
type handlerPanicError struct {
	message string
	stack   string
}

func (e *handlerPanicError) Error() string { return e.message }

// ErrorStack returns the stack as upstream formats `err.stack`: the message
// line first, then the frames.
func (e *handlerPanicError) ErrorStack() string { return e.message + "\n" + e.stack }

// noResultAsNil maps every encoding of "the handler returned nothing" to nil:
// a JSON null from a subprocess handler that returned undefined or None, and a
// typed nil pointer from an in-process handler. Upstream skips an undefined
// handler result, so none of these may reach a typed result dereference.
func noResultAsNil(result any) any {
	switch value := result.(type) {
	case nil:
		return nil
	case json.RawMessage:
		if isJSONNull(value) {
			return nil
		}
	case *json.RawMessage:
		if value == nil || isJSONNull(*value) {
			return nil
		}
	default:
		if v := reflect.ValueOf(result); v.Kind() == reflect.Pointer && v.IsNil() {
			return nil
		}
	}
	return result
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

// readEventType extracts the `Type` string field from an event struct
// via reflection. The field is present on every ExtensionEvent variant
// (mirrors upstream's discriminator). Returns an error if the value
// has no `Type` field of kind string.
//
// pig-internal: this is the one reflection use in the runner's hot
// path. Piglet if it ever shows up in flame graphs; the alternative
// is adding an `EventType() string` method to ~20 event structs which
// is invasive and clutters the wire-format types.
func readEventType(event any) (string, error) {
	v := reflect.ValueOf(event)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return "", fmt.Errorf("event is nil pointer")
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return "", fmt.Errorf("event is %T, expected struct with Type field", event)
	}
	f := v.FieldByName("Type")
	if !f.IsValid() || f.Kind() != reflect.String {
		return "", fmt.Errorf("event %T has no Type string field", event)
	}
	type_ := f.String()
	if type_ == "" {
		return "", fmt.Errorf("event %T has empty Type field", event)
	}
	return type_, nil
}

// isSessionBeforeEvent reports whether the event is one of the 4
// SessionBefore* variants whose dispatch supports a Cancel
// short-circuit.
//
// upstream: runner.ts:664-672 (isSessionBeforeEvent)
func isSessionBeforeEvent(event any) bool {
	switch event.(type) {
	case extension.SessionBeforeSwitchEvent, *extension.SessionBeforeSwitchEvent,
		extension.SessionBeforeForkEvent, *extension.SessionBeforeForkEvent,
		extension.SessionBeforeCompactEvent, *extension.SessionBeforeCompactEvent,
		extension.SessionBeforeTreeEvent, *extension.SessionBeforeTreeEvent:
		return true
	}
	return false
}

// sessionBeforeIsCancel reports whether a handler result for a
// SessionBefore* event signals cancellation. Mirrors upstream's
// `result.cancel` check (runner.ts:687).
func sessionBeforeIsCancel(result any) bool {
	// Handle direct type assertions first.
	switch r := result.(type) {
	case *extension.SessionBeforeSwitchResult:
		return r != nil && r.Cancel
	case extension.SessionBeforeSwitchResult:
		return r.Cancel
	case *extension.SessionBeforeForkResult:
		return r != nil && r.Cancel
	case extension.SessionBeforeForkResult:
		return r.Cancel
	case *extension.SessionBeforeCompactResult:
		return r != nil && r.Cancel
	case extension.SessionBeforeCompactResult:
		return r.Cancel
	case *extension.SessionBeforeTreeResult:
		return r != nil && r.Cancel
	case extension.SessionBeforeTreeResult:
		return r.Cancel
	}
	// Subprocess extensions return json.RawMessage; probe the Cancel field.
	var raw json.RawMessage
	switch v := result.(type) {
	case json.RawMessage:
		raw = v
	case *json.RawMessage:
		if v != nil {
			raw = *v
		}
	}
	if len(raw) > 0 {
		var probe struct {
			Cancel bool `json:"cancel"`
		}
		if json.Unmarshal(raw, &probe) == nil {
			return probe.Cancel
		}
	}
	return false
}

// reportRuntimeError is the runtime's reportError: it reports to the error listeners until the runner is stale.
// upstream: runner.ts:411-414
func (r *Runner) reportRuntimeError(err *extension.ExtensionError) {
	if !r.IsStale() {
		r.emitError(err)
	}
}
