//go:build linux

package meter

import "golang.org/x/sys/unix"

const (
	tuiIoctlGetTermios = unix.TCGETS
	tuiIoctlSetTermios = unix.TCSETS
)
