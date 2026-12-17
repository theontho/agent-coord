//go:build linux

package prcoord

import "golang.org/x/sys/unix"

const (
	tuiIoctlGetTermios = unix.TCGETS
	tuiIoctlSetTermios = unix.TCSETS
)
