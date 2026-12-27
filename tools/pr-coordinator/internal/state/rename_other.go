//go:build !windows

package state

import "os"

func renameAtomic(tmp, path string) error {
	return os.Rename(tmp, path)
}
