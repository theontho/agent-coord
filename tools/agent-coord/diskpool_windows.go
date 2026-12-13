//go:build windows

package main

// isQuotaErr reports whether err is EDQUOT or ENOSPC (Linux disk-pool only).
func isQuotaErr(err error) bool { return false }
