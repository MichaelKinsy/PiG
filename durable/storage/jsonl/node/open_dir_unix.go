//go:build !windows

package node

import (
	"os"
	"syscall"
)

func openDirectoryForFlush(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
}
