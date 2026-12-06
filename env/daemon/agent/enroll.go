package agent

// Ports enrollment logic (enroll / redeem with claimed & mismatch retries / status JSON)
// from packages/env/daemon/src/agent/mod.rs.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// EnrollOptions configures Enroll.
type EnrollOptions struct {
	State   State
	Gateway string
	Code    string
	Name    string
	Client  *http.Client
	Stderr  io.Writer
	// ShowDevice receives (verificationURL, userCode) during device flow; defaults to writing to Stderr.
	ShowDevice func(verificationURL, userCode string)
}

// EnrollResult is the JSON summary returned by `pi-env enroll`.
type EnrollResult struct {
	ServerID       string  `json:"server_id"`
	OrganizationID string  `json:"organization_id"`
	PublicOrigin   *string `json:"public_origin"`
}

// Enroll enrolls the machine with Radius (by enrollment code or device flow), reusing existing
// state when no code is provided and the gateway matches, and following server_id_claimed /
// server_id_mismatch responses on code redemption.
func Enroll(ctx context.Context, opts EnrollOptions) (*AgentConfig, EnrollResult, error) {
	if err := opts.State.Create(); err != nil {
		return nil, EnrollResult{}, err
	}
	existing, err := opts.State.Agent()
	if err != nil {
		return nil, EnrollResult{}, err
	}
	existingCreds, err := opts.State.Credentials()
	if err != nil {
		return nil, EnrollResult{}, err
	}

	rawGateway := opts.Gateway
	if rawGateway == "" {
		if existing != nil && existing.Gateway != "" {
			rawGateway = existing.Gateway
		} else {
			rawGateway = DefaultGateway
		}
	}
	gateway, err := ValidateGateway(rawGateway)
	if err != nil {
		return nil, EnrollResult{}, err
	}

	// Reuse existing enrollment when no code is given and the gateway is unchanged.
	if opts.Code == "" && existing != nil && existingCreds != nil && existing.Gateway == gateway {
		if opts.Name != "" {
			name := opts.Name
			existing.Name = &name
			if err := opts.State.WriteAgent(existing); err != nil {
				return nil, EnrollResult{}, err
			}
		}
		return existing, EnrollResult{
			ServerID:       existing.ServerID,
			OrganizationID: existing.OrganizationID,
			PublicOrigin:   existing.PublicOrigin,
		}, nil
	}

	serverID := uuid.NewString()
	if opts.Code != "" && existing != nil && existing.Gateway == gateway && existing.ServerID != "" {
		serverID = existing.ServerID
	}

	var grant Grant
	if opts.Code != "" {
		grant, serverID, err = redeemWithFollow(ctx, opts.Client, gateway, opts.Code, serverID, opts.Name, opts.Stderr)
		if err != nil {
			return nil, EnrollResult{}, err
		}
	} else {
		show := opts.ShowDevice
		if show == nil {
			show = func(verifyURL, userCode string) {
				if opts.Stderr != nil {
					_, _ = fmt.Fprintf(opts.Stderr, "Open %s and enter code %s\n", verifyURL, userCode)
				}
			}
		}
		grant, err = DeviceFlow(ctx, opts.Client, gateway, serverID, show)
		if err != nil {
			return nil, EnrollResult{}, err
		}
	}

	if grant.OrganizationID == "" || grant.PrincipalID == "" || grant.RefreshToken == "" {
		return nil, EnrollResult{}, errors.New("enrollment response is missing organization_id, principal_id, or refresh_token")
	}
	if grant.ServerID != "" {
		serverID = grant.ServerID
	}
	var pubOrigin *string
	if grant.PublicOrigin != "" {
		v := grant.PublicOrigin
		pubOrigin = &v
	}
	var namePtr *string
	if opts.Name != "" {
		v := opts.Name
		namePtr = &v
	} else if existing != nil {
		namePtr = existing.Name
	}
	var svc *ServiceRecord
	if existing != nil {
		svc = existing.Service
	}

	cfg := &AgentConfig{
		Gateway:        gateway,
		ServerID:       serverID,
		OrganizationID: grant.OrganizationID,
		PrincipalID:    grant.PrincipalID,
		PublicOrigin:   pubOrigin,
		Name:           namePtr,
		Service:        svc,
	}
	creds := &Credentials{
		AccessToken:  grant.AccessToken,
		RefreshToken: grant.RefreshToken,
		ExpiresAt:    NowMS() + grant.ExpiresIn*1000,
	}
	if err := opts.State.WriteCredentials(creds); err != nil {
		return nil, EnrollResult{}, err
	}
	if err := opts.State.WriteAgent(cfg); err != nil {
		return nil, EnrollResult{}, err
	}
	return cfg, EnrollResult{
		ServerID:       cfg.ServerID,
		OrganizationID: cfg.OrganizationID,
		PublicOrigin:   cfg.PublicOrigin,
	}, nil
}

func redeemWithFollow(ctx context.Context, client *http.Client, gateway, code, serverID, name string, stderr io.Writer) (Grant, string, error) {
	grant, terr := RedeemCode(ctx, client, gateway, code, serverID, name)
	if terr == nil {
		return grant, serverID, nil
	}
	switch terr.Kind {
	case TokenClaimed:
		fresh := uuid.NewString()
		if stderr != nil {
			_, _ = fmt.Fprintf(stderr, "pi-env: server ID %s is already enrolled; enrolling as %s\n", serverID, fresh)
		}
		grant, terr = RedeemCode(ctx, client, gateway, code, fresh, name)
		if terr != nil {
			return Grant{}, "", terr
		}
		return grant, fresh, nil
	case TokenMismatch:
		bound := terr.BoundServerID
		grant, terr = RedeemCode(ctx, client, gateway, code, bound, name)
		if terr != nil {
			return Grant{}, "", terr
		}
		return grant, bound, nil
	default:
		return Grant{}, "", terr
	}
}

// StatusReport builds the JSON status object for `pi-env status`.
func StatusReport(state State, serviceState string) map[string]any {
	cfg, _ := state.Agent()
	creds, _ := state.Credentials()
	enrolled := cfg != nil && creds != nil
	report := map[string]any{
		"enrolled":       enrolled,
		"stateDir":       state.Dir,
		"serverId":       nil,
		"organizationId": nil,
		"gateway":        nil,
		"name":           nil,
		"publicOrigin":   nil,
		"service": map[string]any{
			"kind":  "none",
			"name":  nil,
			"state": serviceState,
		},
		"relay": state.Status(),
	}
	if cfg != nil {
		report["serverId"] = cfg.ServerID
		report["organizationId"] = cfg.OrganizationID
		report["gateway"] = cfg.Gateway
		report["name"] = cfg.Name
		report["publicOrigin"] = cfg.PublicOrigin
		if cfg.Service != nil {
			report["service"] = map[string]any{
				"kind":  cfg.Service.Kind,
				"name":  cfg.Service.Name,
				"state": serviceState,
			}
		}
	}
	return report
}

// ParseCLIOptions parses flags for pi-env agent/install/enroll/status/uninstall.
type CLIOptions struct {
	State       State
	Gateway     string
	Code        string
	Name        string
	NoService   bool
	KeepState   bool
	ServiceName string
}

// ParseCLIOptions parses command arguments according to docs/agent.md.
func ParseCLIOptions(command string, args []string, stdin io.Reader) (CLIOptions, error) {
	allowed := map[string]bool{"--state": true}
	switch command {
	case "install":
		for _, f := range []string{"--gateway", "--code", "--code-stdin", "--name", "--no-service", "--service-name"} {
			allowed[f] = true
		}
	case "enroll":
		for _, f := range []string{"--gateway", "--code", "--code-stdin", "--name"} {
			allowed[f] = true
		}
	case "uninstall":
		allowed["--keep-state"] = true
	}

	var opts CLIOptions
	var stateDir string
	var codeStdin bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !allowed[arg] {
			return CLIOptions{}, fmt.Errorf("unknown option %s", arg)
		}
		needVal := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value", arg)
			}
			i++
			return args[i], nil
		}
		switch arg {
		case "--state":
			v, err := needVal()
			if err != nil {
				return CLIOptions{}, err
			}
			stateDir = v
		case "--gateway":
			v, err := needVal()
			if err != nil {
				return CLIOptions{}, err
			}
			opts.Gateway = v
		case "--code":
			v, err := needVal()
			if err != nil {
				return CLIOptions{}, err
			}
			opts.Code = v
		case "--name":
			v, err := needVal()
			if err != nil {
				return CLIOptions{}, err
			}
			if strings.TrimSpace(v) != "" {
				opts.Name = v
			}
		case "--service-name":
			v, err := needVal()
			if err != nil {
				return CLIOptions{}, err
			}
			opts.ServiceName = v
		case "--code-stdin":
			codeStdin = true
		case "--no-service":
			opts.NoService = true
		case "--keep-state":
			opts.KeepState = true
		}
	}
	if codeStdin {
		if opts.Code != "" {
			return CLIOptions{}, errors.New("--code and --code-stdin exclude each other")
		}
		if stdin != nil {
			raw, err := io.ReadAll(io.LimitReader(stdin, 64*1024))
			if err != nil {
				return CLIOptions{}, fmt.Errorf("reading the code from stdin: %w", err)
			}
			opts.Code = strings.TrimSpace(string(raw))
		}
	}
	opts.State = NewState(stateDir)
	return opts, nil
}

// MarshalCompactJSON encodes v as compact JSON (one line).
func MarshalCompactJSON(v any) (string, error) {
	b, err := json.Marshal(v) //portlint:allow jsonescape HTTP enrollment request body
	if err != nil {
		return "", err
	}
	return string(b), nil
}
