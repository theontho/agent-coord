//go:build linux || darwin

package main

import (
	"os"
	"syscall"
)

// execReplace replaces this process with path, keeping its PID, terminal,
// signals and exit status.
func execReplace(path string, argv []string) error {
	return syscall.Exec(path, argv, os.Environ())
}
