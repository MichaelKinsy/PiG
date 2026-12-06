// SPDX-License-Identifier: MIT

package agent

import (
	"os"
	"testing"

	"github.com/Pi-in-Go/PiG/internal/testenv"
)

// TestMain fails the package's test run when any test leaks a goroutine.
func TestMain(m *testing.M) { os.Exit(testenv.RunWithoutGoroutineLeaks(m)) }
