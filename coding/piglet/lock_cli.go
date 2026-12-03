// SPDX-License-Identifier: MIT

package piglet

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

type pigletLockJSONOutput struct {
	Piglet   string          `json:"piglet"`
	LockPath string          `json:"lockPath"`
	Lock     *PigletLockFile `json:"lock"`
	Diff     LockDiff        `json:"diff"`
}

func cmdLock(args []string, stdout, stderr io.Writer) int {
	const usage = "Usage: pig piglet lock <name-or-path> [--workspace <dir>] [--cooldown <duration|0>] [--allow-install-scripts] [--json] [--no-input]"
	var (
		nameOrPath          string
		workspace           string
		allowInstallScripts bool
		jsonMode            bool
		cooldownMinutes     = DefaultLockMinReleaseAgeMinutes
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, inline, hasInline := strings.Cut(arg, "=")
		take := func(flagName string) (string, bool) {
			if hasInline {
				return inline, true
			}
			if i+1 >= len(args) {
				_, _ = fmt.Fprintf(stderr, "error: %s requires a value\n%s\n", flagName, usage)
				return "", false
			}
			i++
			return args[i], true
		}
		switch name {
		case "-h", "--help":
			_, _ = fmt.Fprintln(stdout, usage)
			return 0
		case "--json":
			if hasInline {
				_, _ = fmt.Fprintf(stderr, "error: --json does not accept a value\n%s\n", usage)
				return 2
			}
			jsonMode = true
		case "--no-input":
			if hasInline {
				_, _ = fmt.Fprintf(stderr, "error: --no-input does not accept a value\n%s\n", usage)
				return 2
			}
		case "--allow-install-scripts":
			if hasInline {
				_, _ = fmt.Fprintf(stderr, "error: --allow-install-scripts does not accept a value (omit the flag to keep scripts disabled)\n%s\n", usage)
				return 2
			}
			allowInstallScripts = true
		case "--workspace":
			v, ok := take("--workspace")
			if !ok {
				return 2
			}
			workspace = v
		case "--cooldown":
			v, ok := take("--cooldown")
			if !ok {
				return 2
			}
			mins, err := parseCooldownMinutes(v)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "error: --cooldown %q: %v\n", v, err)
				return 2
			}
			cooldownMinutes = mins
		default:
			if strings.HasPrefix(arg, "-") || nameOrPath != "" {
				_, _ = fmt.Fprintln(stderr, usage)
				return 2
			}
			nameOrPath = arg
		}
	}
	if nameOrPath == "" {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	resolved, err := Resolve(nameOrPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if workspace == "" {
		workspace, _ = os.Getwd()
	}
	result, err := LockPiglet(resolved, LockOptions{
		Workspace:           workspace,
		AllowInstallScripts: allowInstallScripts,
		MinReleaseAge:       cooldownMinutes,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if jsonMode {
		//portlint:allow jsonescape PiG-only `pig piglet lock --json` output with no Pi counterpart (Pi has no Piglets)
		data, err := json.MarshalIndent(pigletLockJSONOutput{
			Piglet:   result.Lock.Piglet,
			LockPath: result.LockPath,
			Lock:     result.Lock,
			Diff:     result.Diff,
		}, "", "  ")
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: encode lock JSON: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, string(data))
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "Locked %s -> %s (%d parent(s), %d package(s))\n",
		result.Lock.Piglet, result.LockPath, len(result.Lock.Parents), len(result.Lock.Packages))
	renderLockDiff(stdout, result.Previous != nil, result.Diff)
	return 0
}

func parseCooldownMinutes(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty cooldown")
	}
	if s == "0" {
		return 0, nil
	}
	// Support plain days suffix (e.g. "1d", "3d") in addition to Go durations ("24h", "30m").
	if before, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseInt(before, 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid day duration")
		}
		return n * 1440, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("cooldown cannot be negative")
	}
	if d == 0 {
		return 0, nil
	}
	mins := int64(d / time.Minute)
	if mins == 0 {
		mins = 1
	}
	return mins, nil
}

func renderLockDiff(w io.Writer, hadPrevious bool, diff LockDiff) {
	if !hadPrevious {
		return
	}
	if diff.Empty() {
		_, _ = fmt.Fprintln(w, "No changes from previous lock.")
		return
	}
	for _, k := range diff.ParentsAdded {
		_, _ = fmt.Fprintf(w, "  + parent %s\n", k)
	}
	for _, k := range diff.ParentsRemoved {
		_, _ = fmt.Fprintf(w, "  - parent %s\n", k)
	}
	for _, c := range diff.ParentsChanged {
		_, _ = fmt.Fprintf(w, "  ~ parent %s: %s -> %s\n", c.Key, c.OldVersion, c.NewVersion)
	}
	for _, k := range diff.PackagesAdded {
		_, _ = fmt.Fprintf(w, "  + package %s\n", k)
	}
	for _, k := range diff.PackagesRemoved {
		_, _ = fmt.Fprintf(w, "  - package %s\n", k)
	}
	for _, c := range diff.PackagesChanged {
		_, _ = fmt.Fprintf(w, "  ~ package %s: %s -> %s\n", c.Key, c.OldVersion, c.NewVersion)
	}
	if diff.Capabilities != nil {
		renderSetChange(w, "extensions", diff.Capabilities.Extensions)
		renderSetChange(w, "skills", diff.Capabilities.Skills)
		renderSetChange(w, "themes", diff.Capabilities.Themes)
		renderSetChange(w, "tools", diff.Capabilities.Tools)
		if diff.Capabilities.Frontend != "" {
			_, _ = fmt.Fprintf(w, "  ~ frontend: %s\n", diff.Capabilities.Frontend)
		}
	}
}

func renderSetChange(w io.Writer, label string, ch SetChange) {
	if len(ch.Added) > 0 {
		_, _ = fmt.Fprintf(w, "  + %s: %s\n", label, strings.Join(ch.Added, ", "))
	}
	if len(ch.Removed) > 0 {
		_, _ = fmt.Fprintf(w, "  - %s: %s\n", label, strings.Join(ch.Removed, ", "))
	}
}
