package packagemanager

import "fmt"

// InstallOption adjusts how one managed install runs its package manager. With no option an install behaves as Pi's does.
type InstallOption func(*installOptions)

type installOptions struct {
	ignoreScripts        bool
	progress             ProgressCallback
	output               CommandOutput
	minReleaseAgeMinutes int64
}

// Ports packages/coding-agent/src/core/package-manager.ts (PackageCommandOutput, PackageManagerOptions.commandOutput).
// CommandOutput is where git and npm output goes while packages are installed, updated or refreshed (package-manager.ts PackageCommandOutput).
type CommandOutput string

const (
	// CommandOutputInherit writes the output to the terminal, live (`pig install`, `pig update`). It is the default.
	CommandOutputInherit CommandOutput = "inherit"
	// CommandOutputCapture writes nothing to the terminal and keeps git and ssh from prompting, for hosts that draw on it (the interactive TUI). A failure carries the end of the output.
	CommandOutputCapture CommandOutput = "capture"
)

// WithCommandOutput chooses where the install's git and npm output goes (package-manager.ts PackageManagerOptions.commandOutput). Without it the output is inherited.
func WithCommandOutput(output CommandOutput) InstallOption {
	return func(options *installOptions) { options.output = output }
}

// WithIgnoreScripts runs the package manager with `--ignore-scripts`, so no lifecycle script of the installed Package or of its dependencies runs during the install. Npm, pnpm and bun accept the same flag.
//
// pig additive (D194): Piglet resolution installs Packages without running lifecycle scripts unless the user opts in.
func WithIgnoreScripts() InstallOption {
	return func(options *installOptions) { options.ignoreScripts = true }
}

// WithMinReleaseAge instructs npm or pnpm to refuse versions published more
// recently than minutes ago. Values <= 0 have no effect.
func WithMinReleaseAge(minutes int64) InstallOption {
	return func(options *installOptions) {
		if minutes > 0 {
			options.minReleaseAgeMinutes = minutes
		}
	}
}

// WithProgressReporter receives the progress events a managed Git install raises while it runs, such as the warning for a failed `git clean`. Pi's package manager emits them through the callback set with setProgressCallback.
func WithProgressReporter(progress ProgressCallback) InstallOption {
	return func(options *installOptions) { options.progress = progress }
}

func resolveInstallOptions(opts []InstallOption) installOptions {
	var options installOptions
	for _, opt := range opts {
		opt(&options)
	}
	return options
}

// ignoreScriptsArgs is the argument that every supported package manager reads as "run no lifecycle scripts".
func (options installOptions) ignoreScriptsArgs() []string {
	if options.ignoreScripts {
		return []string{"--ignore-scripts"}
	}
	return nil
}

// minReleaseAgeArgs returns the cooldown flag supported by manager, if requested.
func (options installOptions) minReleaseAgeArgs(manager string) []string {
	if options.minReleaseAgeMinutes <= 0 {
		return nil
	}
	switch manager {
	case "pnpm":
		return []string{fmt.Sprintf("--config.minimumReleaseAge=%d", options.minReleaseAgeMinutes)}
	case "bun":
		return []string{fmt.Sprintf("--minimum-release-age=%d", options.minReleaseAgeMinutes*60)}
	default:
		// npm's --min-release-age is expressed in days; round up so a 24h cooldown is at least 1 day.
		days := (options.minReleaseAgeMinutes + 1439) / 1440 //portlint:allow numbers intentional integer ceiling division for npm --min-release-age whole days (PiG-only cooldown option)
		return []string{fmt.Sprintf("--min-release-age=%d", days)}
	}
}
