package codingagent

import (
	"os"

	"github.com/MichaelKinsy/PiG/internal/lazyregexp"
)

var wslReleasePattern = lazyregexp.NewJSIgnoreCase(`microsoft|wsl`)

// IsWSL reports whether the process runs under Windows Subsystem for Linux,
// where Windows executables are reachable through interop. Ports
// utils/wsl.ts isWSL (Pi e4ed3d610b, #12634): WSL_DISTRO_NAME, WSL_INTEROP,
// or WSLENV, else a /proc/version that names Microsoft or WSL. getenv and
// readFile are injected so tests never read the host.
func IsWSL(getenv func(string) string, readFile func(string) ([]byte, error)) bool {
	if getenv("WSL_DISTRO_NAME") != "" || getenv("WSL_INTEROP") != "" || getenv("WSLENV") != "" {
		return true
	}
	release, err := readFile("/proc/version")
	if err != nil {
		return false
	}
	return wslReleasePattern.Match(release)
}

// isHostWSL applies IsWSL to this process.
func isHostWSL() bool {
	return IsWSL(os.Getenv, os.ReadFile)
}
