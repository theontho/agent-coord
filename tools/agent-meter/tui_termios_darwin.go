//go:build darwin

package meter

import "golang.org/x/sys/unix"

const (
	tuiIoctlGetTermios = unix.TIOCGETA
	tuiIoctlSetTermios = unix.TIOCSETA
)
