//go:build linux

package main

import "golang.org/x/sys/unix"

const (
	tuiIoctlGetTermios = unix.TCGETS
	tuiIoctlSetTermios = unix.TCSETS
)
