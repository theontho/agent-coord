//go:build windows

package state

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func renameAtomic(tmp, path string) error {
	return renameWithRetry(tmp, path, os.Rename, isTransientWindowsRenameErr)
}

func isTransientWindowsRenameErr(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
