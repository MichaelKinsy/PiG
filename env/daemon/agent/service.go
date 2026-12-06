package agent

// Ports packages/env/daemon/src/agent/service.rs: user service installation, stop,
// status, and uninstall (launchd on macOS, systemd-user on Linux, schtasks on Windows, none fallback).

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// ServiceKindNone indicates no user service manager was installed.
	ServiceKindNone    = "none"
	ServiceKindSystemd = "systemd-user"
	ServiceKindLaunchd = "launchd"
)

// InstalledService describes the user service set up by InstallService.
type InstalledService struct {
	Record ServiceRecord
	Notes  []string
	Linger *bool
}

// BinaryPath returns `<state>/bin/pi-env` (or `pi-env.exe` on Windows).
func (s State) BinaryPath() string {
	name := "pi-env"
	if runtime.GOOS == "windows" {
		name = "pi-env.exe"
	}
	return filepath.Join(s.Dir, "bin", name)
}

// CopySelfBinary copies the currently running executable to `<state>/bin/pi-env` via a new file + rename,
// so a running agent's binary is never overwritten in place.
func (s State) CopySelfBinary() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding current executable: %w", err)
	}
	dst := s.BinaryPath()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	srcFile, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer func() { _ = srcFile.Close() }()

	tmp := fmt.Sprintf("%s.tmp%d", dst, os.Getpid())
	dstFile, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	copyErr := func() error {
		if _, err := io.Copy(dstFile, srcFile); err != nil {
			return err
		}
		if err := dstFile.Sync(); err != nil {
			return err
		}
		return dstFile.Close()
	}()
	if copyErr != nil {
		_ = dstFile.Close()
		_ = os.Remove(tmp)
		return copyErr
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// SkippedServiceNotes returns instructions for `install --no-service`.
func SkippedServiceNotes(s State) []string {
	cmd := agentShellCommand(s)
	if runtime.GOOS == "windows" {
		return []string{"The service was skipped (--no-service). Start the agent with: " + cmd}
	}
	return []string{"The service was skipped (--no-service). Start the agent with: nohup " + cmd + " >/dev/null 2>&1 &"}
}

// InstallService installs and starts the user service for state (launchd on macOS, systemd-user on Linux,
// or ServiceKindNone with manual instructions when no service manager is available).
func InstallService(s State, name string) (InstalledService, error) {
	switch runtime.GOOS {
	case "darwin":
		return installLaunchd(s, name)
	case "linux":
		return installSystemd(s, name)
	default:
		if name == "" {
			name = "pi-env"
		}
		return InstalledService{
			Record: ServiceRecord{Kind: ServiceKindNone, Name: name},
			Notes:  manualServiceNotes(s),
		}, nil
	}
}

// StopService stops the installed service.
func StopService(s State, record ServiceRecord) {
	switch record.Kind {
	case ServiceKindLaunchd:
		bootoutLaunchd(record.Name)
	case ServiceKindSystemd:
		_, _ = runServiceCmd("systemctl", "--user", "stop", record.Name+".service")
	default:
		stopAgentPID(s)
	}
}

// UninstallService stops and removes the installed service.
func UninstallService(s State, record ServiceRecord) error {
	switch record.Kind {
	case ServiceKindLaunchd:
		bootoutLaunchd(record.Name)
		if err := os.Remove(launchdPlistPath(record.Name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	case ServiceKindSystemd:
		unit := record.Name + ".service"
		_, _ = runServiceCmd("systemctl", "--user", "disable", "--now", unit)
		if err := os.Remove(systemdUnitPath(record.Name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		_, _ = runServiceCmd("systemctl", "--user", "daemon-reload")
		return nil
	default:
		stopAgentPID(s)
		return nil
	}
}

// ServiceStatus returns "running", "stopped", "not_installed", or "unknown".
func ServiceStatus(s State, record *ServiceRecord) string {
	if record == nil || record.Kind == ServiceKindNone {
		if pid, ok := runningAgentPID(s); ok && pid > 0 {
			return "running"
		}
		return "stopped"
	}
	switch record.Kind {
	case ServiceKindLaunchd:
		for _, domain := range launchdDomains() {
			if out, err := runServiceCmd("launchctl", "print", domain+"/"+record.Name); err == nil {
				if strings.Contains(out, "state = running") {
					return "running"
				}
				return "stopped"
			}
		}
		return "not_installed"
	case ServiceKindSystemd:
		out, err := runServiceCmd("systemctl", "--user", "is-active", record.Name+".service")
		state := strings.TrimSpace(out)
		if err == nil && state == "active" {
			return "running"
		}
		if _, statErr := os.Stat(systemdUnitPath(record.Name)); os.IsNotExist(statErr) {
			return "not_installed"
		}
		return "stopped"
	default:
		return "unknown"
	}
}

// RenderLaunchdPlist renders the macOS LaunchAgent plist XML for label and state.
func RenderLaunchdPlist(s State, label string) string {
	args := []string{s.BinaryPath(), "agent", "--state", s.Dir}
	var argXML strings.Builder
	for _, a := range args {
		fmt.Fprintf(&argXML, "\t\t<string>%s</string>\n", escapeXML(a))
	}
	return fmt.Sprintf(
		"<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n"+
			"<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n"+
			"<plist version=\"1.0\">\n<dict>\n"+
			"\t<key>Label</key>\n\t<string>%s</string>\n"+
			"\t<key>ProgramArguments</key>\n\t<array>\n%s\t</array>\n"+
			"\t<key>RunAtLoad</key>\n\t<true/>\n"+
			"\t<key>KeepAlive</key>\n\t<true/>\n"+
			"\t<key>ThrottleInterval</key>\n\t<integer>5</integer>\n"+
			"</dict>\n</plist>\n",
		escapeXML(label), argXML.String(),
	)
}

// RenderSystemdUnit renders the Linux systemd user unit file for state.
func RenderSystemdUnit(s State) string {
	return fmt.Sprintf(
		"[Unit]\nDescription=pi-env agent (Radius)\nAfter=network-online.target\nWants=network-online.target\n\n"+
			"[Service]\nExecStart=%s agent --state %s\nRestart=always\nRestartSec=2\n\n"+
			"[Install]\nWantedBy=default.target\n",
		systemdQuote(s.BinaryPath()), systemdQuote(s.Dir),
	)
}

func installLaunchd(s State, name string) (InstalledService, error) {
	if name == "" {
		name = "dev.pi.env"
	}
	plist := launchdPlistPath(name)
	if err := WriteAtomic(plist, []byte(RenderLaunchdPlist(s, name)), false); err != nil {
		return InstalledService{}, err
	}
	bootoutLaunchd(name)
	var lastErr error
	for range 20 {
		for _, domain := range launchdDomains() {
			if _, err := runServiceCmd("launchctl", "bootstrap", domain, plist); err == nil {
				return InstalledService{Record: ServiceRecord{Kind: ServiceKindLaunchd, Name: name}}, nil
			} else {
				lastErr = err
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return InstalledService{}, lastErr
}

func installSystemd(s State, name string) (InstalledService, error) {
	if name == "" {
		name = "pi-env"
	}
	if _, err := runServiceCmd("systemctl", "--user", "show-environment"); err != nil {
		return InstalledService{
			Record: ServiceRecord{Kind: ServiceKindNone, Name: name},
			Notes:  manualServiceNotes(s),
		}, nil
	}
	if err := WriteAtomic(systemdUnitPath(name), []byte(RenderSystemdUnit(s)), false); err != nil {
		return InstalledService{}, err
	}
	unit := name + ".service"
	for _, args := range [][]string{
		{"--user", "daemon-reload"},
		{"--user", "enable", unit},
		{"--user", "restart", unit},
	} {
		if _, err := runServiceCmd("systemctl", args...); err != nil {
			return InstalledService{}, err
		}
	}
	user := os.Getenv("USER")
	_, lingerErr := runServiceCmd("loginctl", "enable-linger", user)
	lingerOK := lingerErr == nil
	var notes []string
	if lingerErr != nil {
		notes = append(notes, fmt.Sprintf(
			"Could not enable lingering (%v): the agent runs only while you are logged in. Ask an administrator to run: loginctl enable-linger %s",
			lingerErr, user,
		))
	}
	return InstalledService{
		Record: ServiceRecord{Kind: ServiceKindSystemd, Name: name},
		Notes:  notes,
		Linger: &lingerOK,
	}, nil
}

func manualServiceNotes(s State) []string {
	cmd := agentShellCommand(s)
	return []string{
		"No user service manager found. Start the agent with: nohup " + cmd + " >/dev/null 2>&1 &",
		"To start it at boot, add to your crontab (crontab -e): @reboot " + cmd + " >/dev/null 2>&1",
	}
}

func agentShellCommand(s State) string {
	return shellQuote(s.BinaryPath()) + " agent --state " + shellQuote(s.Dir)
}

func shellQuote(text string) string {
	if runtime.GOOS == "windows" {
		return `"` + text + `"`
	}
	safe := true
	for i := range len(text) {
		b := text[i]
		if (b < 'a' || b > 'z') && (b < 'A' || b > 'Z') && (b < '0' || b > '9') &&
			strings.IndexByte("/._-+:@", b) < 0 {
			safe = false
			break
		}
	}
	if safe && len(text) > 0 {
		return text
	}
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

func systemdQuote(text string) string {
	escaped := strings.ReplaceAll(text, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

func escapeXML(text string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(text)
}

func launchdPlistPath(label string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func systemdUnitPath(name string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "systemd", "user", name+".service")
}

func launchdDomains() []string {
	uid := os.Getuid()
	return []string{fmt.Sprintf("gui/%d", uid), fmt.Sprintf("user/%d", uid)}
}

func bootoutLaunchd(label string) {
	for _, domain := range launchdDomains() {
		_, _ = runServiceCmd("launchctl", "bootout", domain+"/"+label)
	}
}

func runningAgentPID(s State) (int, bool) {
	st := s.Status()
	if st == nil || st["relay"] == "stopped" {
		return 0, false
	}
	pidF, ok := st["pid"].(float64)
	if !ok || pidF <= 0 {
		return 0, false
	}
	pid := int(pidF) //portlint:allow numbers validated OS PID integer
	if pid == os.Getpid() {
		return 0, false
	}
	return pid, true
}

func stopAgentPID(s State) {
	pid, ok := runningAgentPID(s)
	if !ok {
		return
	}
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Signal(os.Interrupt)
	}
}

func runServiceCmd(program string, args ...string) (string, error) {
	//nolint:gosec // G204: service manager commands (launchctl, systemctl, loginctl) are fixed OS binaries with validated service names.
	cmd := exec.Command(program, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
