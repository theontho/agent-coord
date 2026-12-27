//go:build !windows

package prcoord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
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

// processGroup tracks a started Unix process group (session leader PID).
type processGroup struct {
	pid int
}

func startProcessGroup(cmd *exec.Cmd) *processGroup {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return &processGroup{pid: cmd.Process.Pid}
}

// signal is os.killpg(pid, sig); false when the group is gone.
func (pg *processGroup) signal(sig syscall.Signal) bool {
	if pg == nil || pg.pid <= 0 {
		return false
	}
	return syscall.Kill(-pg.pid, sig) == nil
}

// finish waits for a group that was told to stop, and kills what is left of
// it at the deadline.
func (pg *processGroup) finish(deadline time.Time) {
	for pg.signal(0) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !pg.signal(syscall.SIGKILL) {
		return
	}
	// The kill takes effect a moment later.
	for end := time.Now().Add(time.Second); pg.signal(0) && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
}

func (pg *processGroup) close() {}

// signalOwnGroup signals this process and, when it leads its process
// group, the programs it started in it.
func signalOwnGroup(sig syscall.Signal) {
	pid := syscall.Getpid()
	if syscall.Getpgrp() == pid {
		pid = -pid
	}
	_ = syscall.Kill(pid, sig)
}

var (
	sigTERM = syscall.SIGTERM
	sigKILL = syscall.SIGKILL
)

// isBrokenPipe reports a write to a pipe whose reader has gone.
func isBrokenPipe(err error) bool { return errors.Is(err, syscall.EPIPE) }

// osProc is a process row returned by listProcesses.
type osProc struct {
	pid, parent int
	args        string
}

// processCommandLine returns the command line of pid via ps.
func processCommandLine(ctx context.Context, pid int) (string, bool) {
	ps, err := runCapture(ctx, []string{"ps", "-p", strconv.Itoa(pid), "-o", "args="}, 10*time.Second)
	if err != nil || ps.Code != 0 {
		return "", false
	}
	return ps.Stdout, true
}

// listProcesses returns the local process table via ps.
func listProcesses(ctx context.Context) ([]osProc, error) {
	listing, err := cancelStaleRun(ctx, []string{"ps", "-eo", "pid=,ppid=,args="})
	if err != nil {
		return nil, err
	}
	return parsePSProcessTable(listing), nil
}

// signalProcess sends sig to pid on Unix.
func signalProcess(pid int, sig syscall.Signal) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, sig) == nil
}

// dirOwnedByCurrentUser reports whether info belongs to the current user.
func dirOwnedByCurrentUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
