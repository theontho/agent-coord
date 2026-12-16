//go:build windows

package main

import "os"

// isQuotaErr reports whether err is EDQUOT or ENOSPC (Linux disk-pool only).
func isQuotaErr(err error) bool { return false }

// fileOwner: Windows files have no numeric owner.
func fileOwner(os.FileInfo) (int, bool) { return 0, false }
