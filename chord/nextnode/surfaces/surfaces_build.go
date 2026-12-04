package surfaces

import (
	"context"
	"errors"
	"sync"

	"github.com/MichaelKinsy/PiG/chord/next/host"
	next "github.com/MichaelKinsy/PiG/chord/next/surfaces"
	"github.com/MichaelKinsy/PiG/chord/nextnode/http"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
)

// Ports packages/chord/src/node/surfaces/surface-build.ts (ERNDL-1294). A client surface's build: its base bundle and
// its kind's first published set, made off the server's start. What the scripts objects show (building, then each set)
// is followed via ScriptsSource, never pushed.

// SurfaceBuilt is how a surface's build ended: built (its base bundle's hash and the files it read), or failed.
type SurfaceBuilt struct {
	Kind   SurfaceBuiltKind
	Base   string
	Inputs model.BaseInputs
	Error  error
}

// SurfaceBuiltKind is how a surface's build ended.
type SurfaceBuiltKind string

const (
	SurfaceBuiltKindBuilt  SurfaceBuiltKind = "built"
	SurfaceBuiltKindFailed SurfaceBuiltKind = "failed"
)

type surfaceBuildOptions struct {
	kind       string
	entry      string
	resolution BaseResolution
	plugins    *plugins.Plugins
}

type buildOutcome struct {
	base      *BaseBundle
	published *PublishedScripts
	err       error
}

type surfaceBuild struct {
	platform BasePlatform
	prefix   string
	options  surfaceBuildOptions
	ownCtx   context.Context
	ownStop  context.CancelCauseFunc
	source   *ScriptsSource

	done chan struct{}

	mu      sync.Mutex
	running bool
	closed  bool
	outcome *buildOutcome
}

func newSurfaceBuild(platform BasePlatform, prefix string, options surfaceBuildOptions, ctx context.Context) *surfaceBuild {
	if ctx == nil {
		ctx = context.Background() //portlint:allow ctxmapping nil-context fallback for standalone build helper
	}
	ownCtx, ownStop := context.WithCancelCause(ctx)
	return &surfaceBuild{
		platform: platform,
		prefix:   prefix,
		options:  options,
		ownCtx:   ownCtx,
		ownStop:  ownStop,
		source:   NewScriptsSource(next.ScriptsState{Kind: next.ScriptsStateBuilding}),
		done:     make(chan struct{}),
	}
}

func (b *surfaceBuild) built() *SurfaceBuilt {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.outcome == nil {
		return nil
	}
	return publicOutcome(b.outcome)
}

func (b *surfaceBuild) build() SurfaceBuilt {
	b.start()
	<-b.done
	return *b.built()
}

var errClosed = errors.New("chord: the surface closed")

func (b *surfaceBuild) start() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		return
	}
	b.running = true
	if b.closed || b.ownCtx.Err() != nil {
		err := errClosed
		if b.ownCtx.Err() != nil {
			err = context.Cause(b.ownCtx)
		}
		b.outcome = &buildOutcome{err: err}
		close(b.done)
		return
	}
	//portlint:allow golifetime the build is shared by every waiter and ends with the base bundle's or ownCtx cancel; wait joins it
	go func() {
		outcome := b.run(b.ownCtx)
		b.mu.Lock()
		b.outcome = outcome
		b.mu.Unlock()
		close(b.done)
	}()
}

func (b *surfaceBuild) close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.ownStop(errClosed)
	b.source.Clear()
}

func (b *surfaceBuild) wait(ctx context.Context) error {
	b.mu.Lock()
	running := b.running
	b.mu.Unlock()
	if !running {
		return nil
	}
	select {
	case <-b.done:
		return nil
	default:
	}
	select {
	case <-b.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *surfaceBuild) ready(ctx context.Context) (*buildOutcome, error) {
	b.start()
	select {
	case <-b.done:
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.outcome, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (b *surfaceBuild) file(path string, ctx context.Context) (http.HttpResponse, error) {
	outcome, err := b.ready(ctx)
	if err != nil {
		return http.HttpResponse{}, err
	}
	if outcome.err != nil {
		return http.HttpResponse{Kind: http.KindError, Status: 503}, nil
	}
	if found, ok := outcome.base.Files[path]; ok {
		return Served(&found), nil
	}
	return Served(outcome.published.File(path)), nil
}

func (b *surfaceBuild) parts(ctx context.Context) (*buildOutcome, error) {
	outcome, err := b.ready(ctx)
	if err != nil || outcome.err != nil {
		return nil, err
	}
	return outcome, nil
}

func (b *surfaceBuild) step(name string) plugins.RolloutStep {
	return plugins.RolloutStep{
		Name: name, Kinds: []string{b.options.kind},
		Reload: func(_ *plugins.Built, applied map[string][]plugins.PluginScript, ctx context.Context) (plugins.StepResult, error) {
			// Read as the rollout applied its build, before the wait below lets another rollout change the set.
			current, hasCurrent := applied[b.options.kind]
			if !hasCurrent {
				current, hasCurrent = b.options.plugins.Current(b.options.kind)
			}
			outcome, err := b.ready(ctx)
			if err != nil {
				return plugins.StepResult{}, err
			}
			if outcome.err != nil {
				return plugins.StepResult{Hosts: []plugins.RolloutHost{{Kind: plugins.RolloutFailed, Host: name, Error: outcome.err}}}, nil
			}
			scripts := current
			if !hasCurrent {
				scripts, err = b.options.plugins.Scripts(b.options.kind, ctx)
				if err != nil {
					return plugins.StepResult{}, err
				}
			}
			pub := outcome.published.Publish(scripts)
			b.source.Show(outcome.published.Set())
			return plugins.StepResult{Hosts: []plugins.RolloutHost{{
				Kind:   plugins.RolloutReloaded,
				Host:   name,
				Report: host.ReloadReport{Plugins: pub.Plugins, Failed: pub.Failed, Objects: []host.ReloadedObject{}},
			}}}, nil
		},
	}
}

func (b *surfaceBuild) run(ctx context.Context) *buildOutcome {
	scriptsCh := make(chan struct {
		scripts []plugins.PluginScript
		err     error
	}, 1)
	//portlint:allow golifetime bounded by ownCtx and awaited below before run returns
	go func() {
		s, err := b.options.plugins.Scripts(b.options.kind, ctx)
		scriptsCh <- struct {
			scripts []plugins.PluginScript
			err     error
		}{s, err}
	}()
	base, err := BuildBase(b.options.entry, b.platform, b.prefix, b.options.resolution, ctx)
	if err != nil {
		return &buildOutcome{err: err}
	}
	got := <-scriptsCh
	if got.err != nil {
		return &buildOutcome{err: got.err}
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed || ctx.Err() != nil {
		return &buildOutcome{err: errClosed}
	}
	published := NewPublishedScripts(b.prefix, base.Hash)
	published.Publish(got.scripts)
	b.source.Show(published.Set())
	return &buildOutcome{base: base, published: published}
}

func publicOutcome(outcome *buildOutcome) *SurfaceBuilt {
	if outcome.err != nil {
		return &SurfaceBuilt{Kind: SurfaceBuiltKindFailed, Error: outcome.err}
	}
	return &SurfaceBuilt{Kind: SurfaceBuiltKindBuilt, Base: outcome.base.Hash, Inputs: outcome.base.Inputs}
}
