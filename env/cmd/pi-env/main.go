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
	case "agent", "install", "enroll", "status", "uninstall":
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
		cfg, _ := opts.State.Agent()
		var rec *agent.ServiceRecord
		if cfg != nil {
			rec = cfg.Service
		}
		report := agent.StatusReport(opts.State, agent.ServiceStatus(opts.State, rec))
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
	case "install":
		return runInstallCommand(opts, stderr, stdout)
	case "uninstall":
		if cfg, _ := opts.State.Agent(); cfg != nil && cfg.Service != nil {
			if err := agent.UninstallService(opts.State, *cfg.Service); err != nil {
				_, _ = fmt.Fprintf(stderr, "pi-env uninstall: %v\n", err)
				return 1
			}
		}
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

func runInstallCommand(opts agent.CLIOptions, stderr, stdout io.Writer) int {
	cfg, res, err := agent.Enroll(context.Background(), agent.EnrollOptions{
		State:   opts.State,
		Gateway: opts.Gateway,
		Code:    opts.Code,
		Name:    opts.Name,
		Stderr:  stderr,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pi-env install: %v\n", err)
		return 1
	}
	if err := opts.State.CopySelfBinary(); err != nil {
		_, _ = fmt.Fprintf(stderr, "pi-env install: %v\n", err)
		return 1
	}
	var installed agent.InstalledService
	if opts.NoService {
		installed = agent.InstalledService{
			Record: agent.ServiceRecord{Kind: agent.ServiceKindNone, Name: opts.ServiceName},
			Notes:  agent.SkippedServiceNotes(opts.State),
		}
	} else {
		installed, err = agent.InstallService(opts.State, opts.ServiceName)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "pi-env install: %v\n", err)
			return 1
		}
	}
	cfg.Service = &installed.Record
	if err := opts.State.WriteAgent(cfg); err != nil {
		_, _ = fmt.Fprintf(stderr, "pi-env install: %v\n", err)
		return 1
	}
	for _, note := range installed.Notes {
		_, _ = fmt.Fprintln(stderr, note)
	}
	summary := map[string]any{
		"server_id":       res.ServerID,
		"organization_id": res.OrganizationID,
		"public_origin":   res.PublicOrigin,
		"service":         installed.Record.Kind,
		"notes":           installed.Notes,
		"linger":          installed.Linger,
	}
	line, err := agent.MarshalCompactJSON(summary)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pi-env install: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, line)
	return 0
}
