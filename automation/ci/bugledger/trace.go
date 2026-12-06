// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// trace collects timing for every git invocation and build phase when BUGLEDGER_TRACE is set. The gate keeps the ledger's own output untouched in normal runs.
var trace = struct {
	mu    sync.Mutex
	on    bool
	out   io.Writer
	git   map[string]*traceStat
	phase map[string]*traceStat
	start time.Time
}{
	git:   map[string]*traceStat{},
	phase: map[string]*traceStat{},
	start: time.Now(),
}

type traceStat struct {
	n         int
	total     time.Duration
	max       time.Duration
	maxSample string
}

func init() {
	if os.Getenv("BUGLEDGER_TRACE") != "" {
		trace.on = true
		trace.out = os.Stderr
		_, _ = fmt.Fprintf(trace.out, "bugledger-trace: start\n")
	}
}

func traceGit(kind string, args []string, d time.Duration) {
	if !trace.on {
		return
	}
	// Aggregate by subcommand so retained keys stay bounded: two git show calls with different hashes share one row.
	key := kind
	if len(args) > 0 {
		key = kind + " " + args[0]
	}
	// Long arguments collapse only for the per-invocation line, which names the call rather than the aggregate.
	compact := make([]string, 0, len(args))
	for _, a := range args {
		if len(a) > 40 {
			a = a[:40] + "…"
		}
		compact = append(compact, a)
	}
	line := strings.Join(compact, " ")
	trace.mu.Lock()
	defer trace.mu.Unlock()
	s := trace.git[key]
	if s == nil {
		s = &traceStat{}
		trace.git[key] = s
	}
	s.n++
	s.total += d
	if d > s.max {
		s.max = d
		s.maxSample = line
	}
	_, _ = fmt.Fprintf(trace.out, "bugledger-trace: git %-70s %8s\n", line, d.Round(time.Millisecond))
}

func tracePhase[T any](name string, fn func() (T, error)) (T, error) {
	var zero T
	if !trace.on {
		return fn()
	}
	start := time.Now()
	v, err := fn()
	d := time.Since(start)
	trace.mu.Lock()
	defer trace.mu.Unlock()
	s := trace.phase[name]
	if s == nil {
		s = &traceStat{}
		trace.phase[name] = s
	}
	s.n++
	s.total += d
	if d > s.max {
		s.max = d
	}
	_, _ = fmt.Fprintf(trace.out, "bugledger-trace: phase %-50s %8s err=%v\n", name, d.Round(time.Millisecond), err)
	if err != nil {
		return zero, err
	}
	return v, nil
}

func tracePhaseErr(name string, fn func() error) error {
	_, err := tracePhase(name, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

// traceReport prints the aggregate: phases ordered by total time, then git subcommands.
func traceReport() {
	if !trace.on {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	_, _ = fmt.Fprintln(trace.out, "bugledger-trace: === phases by total ===")
	type named struct {
		name string
		s    *traceStat
	}
	var pl []named
	for k, s := range trace.phase {
		pl = append(pl, named{k, s})
	}
	sort.Slice(pl, func(i, j int) bool { return pl[i].s.total > pl[j].s.total })
	for _, p := range pl {
		_, _ = fmt.Fprintf(trace.out, "bugledger-trace: phase %-50s n=%-4d total=%-10s max=%s\n", p.name, p.s.n, p.s.total.Round(time.Millisecond), p.s.max.Round(time.Millisecond))
	}
	_, _ = fmt.Fprintln(trace.out, "bugledger-trace: === git by total ===")
	var gl []named
	for k, s := range trace.git {
		gl = append(gl, named{k, s})
	}
	sort.Slice(gl, func(i, j int) bool { return gl[i].s.total > gl[j].s.total })
	var grandN int
	var grandT time.Duration
	for _, g := range gl {
		grandN += g.s.n
		grandT += g.s.total
		_, _ = fmt.Fprintf(trace.out, "bugledger-trace: git %-70s n=%-5d total=%-10s max=%s\n", g.name, g.s.n, g.s.total.Round(time.Millisecond), g.s.max.Round(time.Millisecond))
	}
	_, _ = fmt.Fprintf(trace.out, "bugledger-trace: git TOTAL n=%d total=%s wall=%s\n", grandN, grandT.Round(time.Millisecond), time.Since(trace.start).Round(time.Millisecond))
}
