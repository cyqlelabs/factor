//go:build windows

package desktop

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockRegion is the byte the lock covers: one far past anything the file
// holds. A lock on Windows is mandatory rather than advisory — a locked byte
// cannot be read by anyone else — and the refused process has to read the
// owner record at the start of the file to say who has the screen, so the
// lock is taken where the record never reaches. Locking past the end of a
// file is allowed and extends nothing.
func lockRegion() *windows.Overlapped { return &windows.Overlapped{OffsetHigh: 1} }

// lockFile takes an exclusive lock without waiting. It belongs to the handle,
// so two handles in one process contend exactly as two processes do, and the
// system releases it when the process ends, however it ends.
func lockFile(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, lockRegion())
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errLockHeld
	}
	return err
}

func unlockFile(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, lockRegion())
}
