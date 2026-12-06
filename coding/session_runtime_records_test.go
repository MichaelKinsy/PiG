package coding

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

func recordRuntimeOriginal(t *testing.T, site int) {
	t.Helper()
	if os.Getenv("PIG_RUNTIME_REPLACEMENT_PROBE") == "" {
		return
	}
	titles := map[int]string{
		126: "persists message_end assistant replacements to the session manager",
		167: "settles the active response before session replacement",
		217: "keeps a custom session directory across resume, new session and fork",
		236: "clones a session continued in another cwd into that cwd",
		254: "leaves no copy behind when an import fails on a missing session cwd",
		278: "preserves an existing session when importing a file with the same name",
		311: "emits session_before_switch and session_start for new and resume flows",
		356: "honors session_before_switch cancellation for new and resume",
		391: "emits session_before_fork and session_start and honors cancellation",
		440: "reports why an unflushed session cannot be forked",
		453: "duplicates the current active branch when forking at the current position",
		493: "duplicates the current active branch in-memory when forking at the current position",
		605: "throws when forking with an invalid entry id",
		610: "updates the runtime session cwd on cross-cwd session replacement",
		682: "restores model and thinking state from the destination session",
	}
	title, exists := titles[site]
	if !exists {
		t.Fatalf("unknown original case site %d", site)
	}
	t.Cleanup(func() {
		if t.Failed() {
			return
		}
		data, err := json.Marshal([]any{"runtime", site, title})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println("RUNTIME_ORIGINAL " + string(data))
	})
}
