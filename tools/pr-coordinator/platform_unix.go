//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// flock takes an exclusive lock on f; without wait it fails at once with
// errLockHeld when another process holds it.
func flock(f *os.File, wait bool) error {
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
			return fmt.Errorf("%w: %s", errLockHeld, f.Name())
		}
		return &os.PathError{Op: "flock", Path: f.Name(), Err: err}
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
