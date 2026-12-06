//go:build !windows

package node

import (
	"os"
	"syscall"
)

// openReadOnly opens path for reading. It is nonblocking, so opening a FIFO does not wait for a writer; with noFollow
// it fails with ELOOP (EMLINK on some BSDs) for a symbolic link as the final path component.
func openReadOnly(path string, noFollow bool) (*os.File, error) {
	flags := os.O_RDONLY | syscall.O_NONBLOCK
	if noFollow {
		flags |= syscall.O_NOFOLLOW
	}
	return os.OpenFile(path, flags, 0)
}

// openDirectoryForFlush opens directory path read-only with O_DIRECTORY so non-directories (including FIFOs) fail with
// ENOTDIR at open time (Pi 1e0cc0cc03, #12683).
func openDirectoryForFlush(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
}
