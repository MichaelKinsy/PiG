// Package agent implements the pi-env Radius relay host state, origin checks,
// anonymous visitor limits, and port forwards store (Pi 492bd42e57).
package agent

// Ports packages/env/daemon/src/agent/state.rs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// AgentConfig is what agent.json holds: where and as whom this machine is enrolled,
// and the service `install` set up.
type AgentConfig struct {
	Gateway        string         `json:"gateway"`
	ServerID       string         `json:"serverId"`
	OrganizationID string         `json:"organizationId"`
	PrincipalID    string         `json:"principalId"`
	PublicOrigin   *string        `json:"publicOrigin"`
	Name           *string        `json:"name"`
	Service        *ServiceRecord `json:"service,omitempty"`
}

// ServiceRecord is the user service `install` set up: its kind (launchd, ...) and its name.
type ServiceRecord struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Credentials are the OAuth credentials of the machine's host grant; ExpiresAt is milliseconds since the epoch.
type Credentials struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresAt    uint64 `json:"expires_at"`
}

// State manages the agent's state directory (~/.pi/env by default).
type State struct {
	Dir string
}

// NewState returns a State rooted at dir (made absolute) or ~/.pi/env when dir is empty.
func NewState(dir string) State {
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		return State{Dir: dir}
	}
	home, _ := os.UserHomeDir()
	return State{Dir: filepath.Join(home, ".pi", "env")}
}

// Create creates the state directory with mode 0700 (owner-only on Unix).
func (s State) Create() error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return fmt.Errorf("%s: %w", s.Dir, err)
	}
	if err := os.Chmod(s.Dir, 0o700); err != nil {
		return fmt.Errorf("%s: %w", s.Dir, err)
	}
	return nil
}

// Path returns the path of name inside the state directory.
func (s State) Path(name string) string { return filepath.Join(s.Dir, name) }

// Agent reads agent.json, returning (nil, nil) if it does not exist.
func (s State) Agent() (*AgentConfig, error) {
	raw, err := s.ReadJSON("agent.json")
	if err != nil || raw == nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path("agent.json"), err)
	}
	required := func(key string) (string, error) {
		if v, ok := m[key].(string); ok {
			return v, nil
		}
		return "", fmt.Errorf("agent.json lacks %s", key)
	}
	gateway, err := required("gateway")
	if err != nil {
		return nil, err
	}
	serverID, err := required("serverId")
	if err != nil {
		return nil, err
	}
	orgID, err := required("organizationId")
	if err != nil {
		return nil, err
	}
	principalID, err := required("principalId")
	if err != nil {
		return nil, err
	}
	cfg := &AgentConfig{
		Gateway:        gateway,
		ServerID:       serverID,
		OrganizationID: orgID,
		PrincipalID:    principalID,
	}
	if v, ok := m["publicOrigin"].(string); ok {
		cfg.PublicOrigin = &v
	}
	if v, ok := m["name"].(string); ok {
		cfg.Name = &v
	}
	if svc, ok := m["service"].(map[string]any); ok {
		kind, okK := svc["kind"].(string)
		name, okN := svc["name"].(string)
		if okK && okN {
			cfg.Service = &ServiceRecord{Kind: kind, Name: name}
		}
	}
	return cfg, nil
}

// WriteAgent writes agent.json atomically.
func (s State) WriteAgent(cfg *AgentConfig) error {
	return s.WriteJSON("agent.json", cfg, false)
}

// Credentials reads credentials.json, returning (nil, nil) if it does not exist.
func (s State) Credentials() (*Credentials, error) {
	raw, err := s.ReadJSON("credentials.json")
	if err != nil || raw == nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path("credentials.json"), err)
	}
	access, okA := m["access_token"].(string)
	refresh, okR := m["refresh_token"].(string)
	expiresF, okE := m["expires_at"].(float64)
	if !okA || !okR || !okE || expiresF < 0 || float64(uint64(expiresF)) != expiresF {
		return nil, errors.New("credentials.json is incomplete")
	}
	return &Credentials{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresAt:    uint64(expiresF),
	}, nil
}

// WriteCredentials writes credentials.json atomically with mode 0600.
func (s State) WriteCredentials(creds *Credentials) error {
	return s.WriteJSON("credentials.json", creds, true)
}

// Status reads status.json, returning nil if absent or unreadable.
func (s State) Status() map[string]any {
	raw, err := s.ReadJSON("status.json")
	if err != nil || raw == nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// WriteStatus writes status.json atomically.
func (s State) WriteStatus(status map[string]any) error {
	return s.WriteJSON("status.json", status, false)
}

// ReadJSON reads name inside the state directory; returns (nil, nil) when not found.
func (s State) ReadJSON(name string) ([]byte, error) {
	path := s.Path(name)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return data, nil
}

// WriteJSON marshals value as indented JSON with a trailing newline and writes it atomically.
func (s State) WriteJSON(name string, value any, private bool) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := s.Path(name)
	if err := WriteAtomic(path, data, private); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// WriteAtomic writes data to a temporary file beside path, fsyncs it, and renames it over path.
// When private is true, the file is created with mode 0600; otherwise 0644.
func WriteAtomic(path string, data []byte, private bool) error {
	if parent := filepath.Dir(path); parent != "" {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	mode := os.FileMode(0o644)
	if private {
		mode = 0o600
	}
	tmp := fmt.Sprintf("%s.tmp%d", path, os.Getpid())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	writeErr := func() error {
		if _, err := f.Write(data); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
		return f.Close()
	}()
	if writeErr != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return writeErr
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
