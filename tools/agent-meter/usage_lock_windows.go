package meter

import (
	"errors"
	"os"

	win "golang.org/x/sys/windows"
)

// tryLockFile takes an exclusive lock on f without waiting. held reports that
// another process has it.
func tryLockFile(f *os.File) (held bool, err error) {
	err = win.LockFileEx(win.Handle(f.Fd()),
		win.LOCKFILE_EXCLUSIVE_LOCK|win.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(win.Overlapped))
	return errors.Is(err, win.ERROR_LOCK_VIOLATION) || errors.Is(err, win.ERROR_IO_PENDING), err
}
