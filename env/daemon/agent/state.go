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
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path("agent.json"), err)
	}
	required := func(key string) (string, error) {
		if rawVal, ok := m[key]; ok && len(rawVal) > 0 && rawVal[0] == '"' {
			var v string
			if json.Unmarshal(rawVal, &v) == nil {
				return v, nil
			}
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
	if rawVal, ok := m["publicOrigin"]; ok && len(rawVal) > 0 && rawVal[0] == '"' {
		var v string
		if json.Unmarshal(rawVal, &v) == nil {
			cfg.PublicOrigin = &v
		}
	}
	if rawVal, ok := m["name"]; ok && len(rawVal) > 0 && rawVal[0] == '"' {
		var v string
		if json.Unmarshal(rawVal, &v) == nil {
			cfg.Name = &v
		}
	}
	if rawVal, ok := m["service"]; ok && len(rawVal) > 0 && rawVal[0] == '{' {
		var svc struct {
			Kind *string `json:"kind"`
			Name *string `json:"name"`
		}
		if json.Unmarshal(rawVal, &svc) == nil && svc.Kind != nil && svc.Name != nil {
			cfg.Service = &ServiceRecord{Kind: *svc.Kind, Name: *svc.Name}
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
	var m struct {
		AccessToken  *string  `json:"access_token"`
		RefreshToken *string  `json:"refresh_token"`
		ExpiresAt    *float64 `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path("credentials.json"), err)
	}
	if m.AccessToken == nil || m.RefreshToken == nil || m.ExpiresAt == nil || *m.ExpiresAt < 0 || float64(uint64(*m.ExpiresAt)) != *m.ExpiresAt { //portlint:allow numbers validated non-negative expires_at integer
		return nil, errors.New("credentials.json is incomplete")
	}
	return &Credentials{
		AccessToken:  *m.AccessToken,
		RefreshToken: *m.RefreshToken,
		ExpiresAt:    uint64(*m.ExpiresAt), //portlint:allow numbers validated non-negative expires_at integer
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
	var rawMap map[string]json.RawMessage
	if json.Unmarshal(raw, &rawMap) != nil {
		return nil
	}
	m := make(map[string]any, len(rawMap))
	for k, v := range rawMap {
		m[k] = decodeStatusScalar(v)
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
	data, err := json.MarshalIndent(value, "", "  ") //portlint:allow jsonescape local agent state JSON persistence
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

func decodeStatusScalar(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	case 't', 'f':
		var b bool
		if json.Unmarshal(raw, &b) == nil {
			return b
		}
	case 'n':
		return nil
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil {
			out := make(map[string]any, len(obj))
			for k, v := range obj {
				out[k] = decodeStatusScalar(v)
			}
			return out
		}
	case '[':
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) == nil {
			out := make([]any, len(arr))
			for i, v := range arr {
				out[i] = decodeStatusScalar(v)
			}
			return out
		}
	default:
		var f float64
		if json.Unmarshal(raw, &f) == nil {
			return f
		}
	}
	return nil
}
