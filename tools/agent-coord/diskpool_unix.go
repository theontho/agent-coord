//go:build linux || darwin

package main

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"syscall"
)

// isQuotaErr reports whether err is EDQUOT or ENOSPC.
func isQuotaErr(err error) bool {
	return errors.Is(err, syscall.EDQUOT) || errors.Is(err, syscall.ENOSPC)
}

// fileOwner is the user a file belongs to.
func fileOwner(info os.FileInfo) (int, bool) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), true
	}
	return 0, false
}

// diskSlotFSStat returns the total and user-available bytes of the filesystem
// containing path via syscall.Statfs, only when mountinfo confirms path itself
// is a dedicated non-bind mountpoint (so shared filesystems never masquerade as
// slot usage).
func diskSlotFSStat(path string) (total, avail int64, ok bool) {
	mount, _, _, _, mountRoot, detected := detectFSInfoAt(path)
	if !detected || mountRoot != "/" || mount != filepath.Clean(resolvePath(expandUser(path))) {
		return 0, 0, false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, false
	}
	bsize := int64(st.Bsize)
	if bsize <= 0 || st.Blocks == 0 || st.Bavail > st.Blocks || st.Blocks > math.MaxInt64/uint64(bsize) {
		return 0, 0, false
	}
	return int64(st.Blocks) * bsize, int64(st.Bavail) * bsize, true
}
