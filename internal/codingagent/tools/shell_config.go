// Shell config resolver for the bash tool and user bash.
//
// Mirrors upstream packages/coding-agent/src/utils/shell.ts::getShellConfig.
// Resolution order:
//
//  1. settings.shellPath (must exist, else "Custom shell path not found")
//  2. platform default (defaultShellConfig):
//       unix:    /bin/bash, then bash on PATH, then sh
//       windows: Git Bash (%ProgramFiles%\Git\bin\bash.exe, then x86), then
//                bash.exe on PATH, else a helpful "install Git Bash" error
//
// Upstream never consults $SHELL: the tool runs bash syntax, so the user's
// login shell (zsh, fish) is not a substitute.

package tools

import (
	"fmt"

	"github.com/MichaelKinsy/PiG/internal/nodefs"
	"github.com/MichaelKinsy/PiG/internal/shellconfig"
)

// ShellConfig is the resolved (binary, leading-args) pair used to invoke
// shell commands. The actual command string is appended as the final
// argument when spawning, unless CommandTransport is "stdin".
type ShellConfig = shellconfig.Config

// ShellCommandEnvVar is the environment variable carrying the command for "env" transport (upstream SHELL_COMMAND_ENV_VAR).
const ShellCommandEnvVar = shellconfig.CommandEnvVar

// SettingsView is the minimum settings surface needed to resolve a
// ShellConfig. Defining it here (rather than importing internal/codingagent)
// keeps the tools package free of upward dependencies.
type SettingsView interface {
	GetShellPath() (string, error)
}

// GetShellConfig mirrors upstream getShellConfig(customShellPath) (utils/shell.ts): the shell binary and its leading arguments for a custom shell path, or the platform default when the path is empty. A custom path that does not exist is an error.
func GetShellConfig(customShellPath string) (ShellConfig, error) {
	return getShellConfig(customShellPath, nodefs.Access)
}

// getShellConfig is [GetShellConfig] with the existence check as a parameter. Upstream checks with accessSync(F_OK), not
// existsSync, which on Windows rejects a runnable Microsoft Store alias (nodejs/node#36790).
func getShellConfig(customShellPath string, exists func(string) bool) (ShellConfig, error) {
	if customShellPath != "" {
		if exists(customShellPath) {
			return shellconfig.ForBash(customShellPath), nil
		}
		return ShellConfig{}, fmt.Errorf("Custom shell path not found: %s", customShellPath)
	}
	return defaultShellConfig()
}

// resolveShellConfig is GetShellConfig(settings.getShellPath()), read when a command runs so that an invalid shell path fails that command. settings may be nil.
func resolveShellConfig(settings SettingsView) (ShellConfig, error) {
	custom := ""
	if settings != nil {
		var err error
		if custom, err = settings.GetShellPath(); err != nil {
			return ShellConfig{}, err
		}
	}
	return GetShellConfig(custom)
}

// defaultShellConfig is upstream getShellConfig's platform default.
func defaultShellConfig() (ShellConfig, error) { return shellconfig.Default() }
