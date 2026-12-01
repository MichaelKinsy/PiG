package codingagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"

	"github.com/gofrs/flock"

	"github.com/MichaelKinsy/PiG/internal/fsretry"
)

// maxStandaloneUpdateLockAttempts bounds how often acquisition reopens the
// sidecar after a concurrent holder removed it.
// pig divergence (D39): Pi's proper-lockfile directory lock never locks a removed file, so it has no reopen bound; the OS-lock sidecar does.
const maxStandaloneUpdateLockAttempts = 16

var errStandaloneUpdateBusy = errors.New("another standalone pig update is already running")

// tryLockStandaloneUpdateSidecar opens the sidecar at path, creating it when
// absent, and tries to take its OS lock without waiting. On Windows an open
// that races a release's deletion of the sidecar fails transiently (the
// delete-pending file refuses new opens), so a transient failure is retried
// within fsretry's budget. Tests replace it to interleave a concurrent
// release between the open and the lock.
var tryLockStandaloneUpdateSidecar = func(ctx context.Context, path string) (*flock.Flock, bool, error) {
	var lock *flock.Flock
	var locked bool
	err := fsretry.Retry(ctx, nil, func() error {
		if lock != nil {
			_ = lock.Close()
		}
		lock = flock.New(path)
		var err error
		locked, err = lock.TryLock()
		return err
	})
	return lock, locked, err
}

// acquireStandaloneUpdateLock takes the per-executable OS lock at path and
// returns the function that releases it. ctx is the update's context and
// bounds the release's removal retries. Release removes the sidecar, as Pi's
// proper-lockfile release removes its lock (package-manager-cli.ts:219).
//
// The removal order is forced by the platform. Removing a lock file is safe
// only while the holder still owns it and every acquirer checks, after it
// locks, that its descriptor is the file the path names: on POSIX the holder
// unlinks the sidecar before it closes, so a process that opened the old
// inode locks it, sees the path names another file (or none), drops the
// orphan and reopens, and two processes never hold the lock at once. Windows
// cannot delete an open file, so the holder closes first and then removes;
// there the orphan cannot arise at all, because a removal that succeeds
// proves no handle was open, so the file a locker holds is the file the path
// names.
func acquireStandaloneUpdateLock(ctx context.Context, path string) (release func() error, err error) {
	for range maxStandaloneUpdateLockAttempts {
		lock, locked, err := tryLockStandaloneUpdateSidecar(ctx, path)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("lock standalone update: %w", err), lock.Close())
		}
		if !locked {
			return nil, errors.Join(errStandaloneUpdateBusy, lock.Close())
		}
		held, heldErr := lock.Stat()
		named, namedErr := os.Stat(path)
		if heldErr == nil && namedErr == nil && os.SameFile(held, named) {
			return func() error {
				if runtime.GOOS == "windows" {
					// Close releases the OS lock and the handle; only then can
					// the sidecar be deleted. A remove that finds the sidecar
					// open is handed to its current owner: while another
					// acquirer holds the OS lock their release removes it, and
					// an opener's or scanner's microsecond-to-millisecond hold
					// is waited out within fsretry's budget. Reporting such a
					// failure would fail an update that already succeeded, and
					// a sidecar left behind is never contention (the next
					// update reuses and removes it).
					// pig divergence (D39): Pi's proper-lockfile release has no Windows-only removal order.
					closeErr := lock.Close()
					removeErr := fsretry.Retry(ctx, nil, func() error {
						err := os.Remove(path)
						if err == nil || errors.Is(err, os.ErrNotExist) {
							return nil
						}
						if !fsretry.TransientWindowsCode(err) {
							return err
						}
						// The sidecar is open: a holder of the OS lock owns
						// its removal, so hand off; otherwise the opener or
						// scanner clears shortly and the removal is retried.
						probe := flock.New(path)
						locked, probeErr := probe.TryLock()
						_ = probe.Close()
						if probeErr == nil && !locked {
							return nil
						}
						return err
					})
					if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && !fsretry.TransientWindowsCode(removeErr) {
						return errors.Join(removeErr, closeErr)
					}
					return closeErr
				}
				removeErr := os.Remove(path)
				if errors.Is(removeErr, os.ErrNotExist) {
					removeErr = nil
				}
				return errors.Join(removeErr, lock.Close())
			}, nil
		}
		if err := lock.Close(); err != nil {
			return nil, fmt.Errorf("lock standalone update: %w", err)
		}
	}
	return nil, errStandaloneUpdateBusy
}
