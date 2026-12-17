//go:build darwin

package prcoord

import "golang.org/x/sys/unix"

const (
	tuiIoctlGetTermios = unix.TIOCGETA
	tuiIoctlSetTermios = unix.TIOCSETA
)
