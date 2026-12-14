//go:build darwin

package main

import "golang.org/x/sys/unix"

const (
	tuiIoctlGetTermios = unix.TIOCGETA
	tuiIoctlSetTermios = unix.TIOCSETA
)
