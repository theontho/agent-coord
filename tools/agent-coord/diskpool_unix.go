//go:build linux || darwin

package main

import (
	"errors"
	"syscall"
)

// isQuotaErr reports whether err is EDQUOT or ENOSPC.
func isQuotaErr(err error) bool {
	return errors.Is(err, syscall.EDQUOT) || errors.Is(err, syscall.ENOSPC)
}
