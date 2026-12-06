package harness

import (
	"os"
	"testing"

	"github.com/Pi-in-Go/PiG/internal/testenv"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.RunWithoutGoroutineLeaks(m, endCrashedProcesses))
}
