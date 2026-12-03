// Command pi-env is the remote execution environment daemon of Pi Durable: it serves the pi-env protocol on stdin and
// stdout (`pi-env serve --token <hex>`), or runs as a Radius relay host (`pi-env agent|enroll|status|uninstall`, Pi 492bd42e57).
//
// Ports packages/env/daemon/src/main.rs
//
// pig divergence (D96): the daemon is this Go program, with Pi's command line and wire protocol, not Pi's Rust binary.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/MichaelKinsy/PiG/env/daemon"
	"github.com/MichaelKinsy/PiG/env/daemon/agent"
	"github.com/MichaelKinsy/PiG/internal/coding/pigversion"
)

const usage = "usage: pi-env serve --token <hex>"

const agentUsage = `usage:
  pi-env install [--gateway URL] [--code CODE | --code-stdin] [--name NAME] [--state DIR] [--no-service]
                 [--service-name NAME]
  pi-env enroll [--gateway URL] [--code CODE | --code-stdin] [--name NAME] [--state DIR]
  pi-env agent [--state DIR]
  pi-env status [--state DIR]
  pi-env uninstall [--state DIR] [--keep-state]`

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, stdin *os.File, stdout, stderr *os.File) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		index := slices.Index(args, "--token")
		if index < 0 || index+1 >= len(args) {
			_, _ = fmt.Fprintln(stderr, usage)
			return 2
		}
		if err := daemon.Serve(stdin, stdout, args[index+1], daemon.Options{Version: pigversion.UpstreamPackageVersion}); err != nil {
			_, _ = fmt.Fprintf(stderr, "pi-env: %v\n", err)
			return 1
		}
		return 0
	case "--version":
		_, _ = fmt.Fprintf(stdout, "pi-env %s\n", pigversion.UpstreamPackageVersion)
		return 0
	case "agent", "enroll", "status", "uninstall":
		return runAgentCommand(args[0], args[1:], stdin, stdout, stderr)
	}
	_, _ = fmt.Fprintln(stderr, usage)
	return 2
}

func runAgentCommand(cmd string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, err := agent.ParseCLIOptions(cmd, args, stdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pi-env %s: %v\n%s\n", cmd, err, agentUsage)
		return 2
	}
	switch cmd {
	case "status":
		report := agent.StatusReport(opts.State, "unknown")
		line, err := agent.MarshalCompactJSON(report)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "pi-env status: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, line)
		return 0
	case "enroll":
		_, res, err := agent.Enroll(context.Background(), agent.EnrollOptions{
			State:   opts.State,
			Gateway: opts.Gateway,
			Code:    opts.Code,
			Name:    opts.Name,
			Stderr:  stderr,
		})
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "pi-env enroll: %v\n", err)
			return 1
		}
		line, err := agent.MarshalCompactJSON(res)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "pi-env enroll: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, line)
		return 0
	case "uninstall":
		if !opts.KeepState {
			if err := os.RemoveAll(opts.State.Dir); err != nil {
				_, _ = fmt.Fprintf(stderr, "pi-env uninstall: %v\n", err)
				return 1
			}
		}
		return 0
	case "agent":
		return runRelayForeground(opts.State, stderr)
	}
	return 2
}

func runRelayForeground(state agent.State, stderr io.Writer) int {
	cfg, err := state.Agent()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pi-env agent: %v\n", err)
		return 1
	}
	if cfg == nil {
		_, _ = fmt.Fprintln(stderr, "pi-env agent: not enrolled (run pi-env enroll first)")
		return 1
	}
	creds, err := state.Credentials()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pi-env agent: %v\n", err)
		return 1
	}
	if creds == nil {
		_, _ = fmt.Fprintln(stderr, "pi-env agent: missing credentials.json")
		return 1
	}
	if _, err := agent.ValidateGateway(cfg.Gateway); err != nil {
		_, _ = fmt.Fprintf(stderr, "pi-env agent: %v\n", err)
		return 1
	}
	fwds, err := agent.OpenForwards(state.Path("forwards.json"), cfg.PublicOrigin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pi-env agent: %v\n", err)
		return 1
	}
	logger := agent.NewLogger(stderr)
	logger.Open(state.Path("agent.log"))
	defer logger.Close()

	ra := &agent.RelayAgent{
		State:    state,
		Config:   cfg,
		Tokens:   agent.NewTokens(state, cfg.Gateway, *creds, nil, logger),
		Forwards: fwds,
		Logger:   logger,
		RunEnvSession: func(r io.Reader, w io.Writer, _ string, onSilence func()) error {
			return daemon.ServeSession(r, w, daemon.Options{
				Version:   pigversion.UpstreamPackageVersion,
				Forwards:  fwds,
				OnSilence: onSilence,
			})
		},
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := ra.RunRelay(ctx); err != nil && ctx.Err() == nil {
		_, _ = fmt.Fprintf(stderr, "pi-env agent: %v\n", err)
		return 1
	}
	return 0
}
