package workers

import (
	"slices"

	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins"
	"github.com/MichaelKinsy/PiG/chord/nextnode/plugins/model"
)

// Ports packages/chord/src/node/workers/runs.ts (ERNDL-1309). What a worker runs compared with a rollout's set: a
// starting worker by its start message's set (D144: decided without waiting for `ready`), a ready one by what it said
// it runs (`PluginRuntime.Runs`). The workers component's rollouts decide with these, and so does an app's own runner.

// StartSet is a start message's set as a decision reads it: each script's digest by plugin and each failed build
// (never the builds' sources, so a worker keeps no plugin code for its decisions).
type StartSet struct {
	Digests Runs
	Failed  map[*model.BuiltFacet]struct{}
}

// StartSetOf returns the decision's view of a worker started with scripts.
func StartSetOf(scripts []plugins.PluginScript) StartSet {
	digests := make(Runs, len(scripts))
	failed := map[*model.BuiltFacet]struct{}{}
	for i := range scripts {
		script := &scripts[i]
		if script.Built.Kind == model.BuiltFacetScript {
			digests[script.Plugin.Name] = script.Built.Digest
		} else {
			failed[&script.Built] = struct{}{}
		}
	}
	return StartSet{Digests: digests, Failed: failed}
}

// SameStart reports whether a worker started with start was started with exactly scripts: the same plugins, each
// script at its digest, each failed build the same build.
func SameStart(start StartSet, scripts []plugins.PluginScript) bool {
	if len(start.Digests)+len(start.Failed) != len(scripts) {
		return false
	}
	for i := range scripts {
		script := &scripts[i]
		if script.Built.Kind == model.BuiltFacetScript {
			if d, ok := start.Digests[script.Plugin.Name]; !ok || d != script.Built.Digest {
				return false
			}
			continue
		}
		if _, ok := start.Failed[&script.Built]; !ok {
			// Compare by plugin + facet + errors when BuiltFacet values were copied across slice values.
			found := false
			for f := range start.Failed {
				if f.Plugin == script.Built.Plugin && f.Facet == script.Built.Facet && slices.Equal(f.Errors, script.Built.Errors) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	return true
}

// RunsAll reports whether a worker that says it runs runs runs exactly scripts: the same plugins, each at its script's
// digest. A plugin whose build failed is never run: its set ships every time (a fixed build ships at once).
func RunsAll(runs Runs, scripts []plugins.PluginScript) bool {
	if len(runs) != len(scripts) {
		return false
	}
	for _, script := range scripts {
		if script.Built.Kind != model.BuiltFacetScript {
			return false
		}
		if d, ok := runs[script.Plugin.Name]; !ok || d != script.Built.Digest {
			return false
		}
	}
	return true
}
