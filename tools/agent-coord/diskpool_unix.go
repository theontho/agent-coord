//go:build linux || darwin

package main

import (
	"errors"
	"os"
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
