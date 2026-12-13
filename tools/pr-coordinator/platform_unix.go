//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

func flock(f *os.File, wait bool) *PyErr {
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if err == syscall.EINTR {
			continue
		}
		if err == nil {
			return nil
		}
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return &PyErr{Type: "BlockingIOError", Msg: fmt.Sprintf("[Errno %d] Resource temporarily unavailable", int(syscall.EAGAIN)), Cause: err}
		}
		return FromOSError(err, f.Name())
	}
}

func setNewSession(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// killGroup is os.killpg(pid, sig); false when the group is gone.
func killGroup(pid int, sig syscall.Signal) bool {
	return syscall.Kill(-pid, sig) == nil
}

var (
	sigTERM = syscall.SIGTERM
	sigKILL = syscall.SIGKILL
)

// isBrokenPipe reports a write to a pipe whose reader has gone.
func isBrokenPipe(err error) bool { return errors.Is(err, syscall.EPIPE) }
