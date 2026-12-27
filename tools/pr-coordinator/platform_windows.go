//go:build windows

package prcoord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The controller runs on Linux or macOS; these keep the Windows build (a
// remote-worker client) compiling with equivalent semantics where possible.

// flock takes an exclusive lock on f; without wait it fails at once with
// errLockHeld when another process holds it.
func flock(f *os.File, wait bool) error {
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if !wait {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, ol); err != nil {
		if err == windows.ERROR_LOCK_VIOLATION {
			return fmt.Errorf("%w: %s", errLockHeld, f.Name())
		}
		return &os.PathError{Op: "LockFileEx", Path: f.Name(), Err: err}
	}
	return nil
}

func setNewSession(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

// processGroup tracks a started Windows child process via a Job Object (and a
// verified process handle + creation time fallback) so Signal never falls back
// to a raw PID-based os.Process.Kill().
type processGroup struct {
	mu       sync.Mutex
	job      windows.Handle
	proc     windows.Handle
	created  windows.Filetime
	haveTime bool
}

func startProcessGroup(cmd *exec.Cmd) *processGroup {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pg := &processGroup{}
	const access = windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE | windows.PROCESS_QUERY_LIMITED_INFORMATION | windows.SYNCHRONIZE
	h, err := windows.OpenProcess(access, false, uint32(cmd.Process.Pid))
	if err != nil {
		return pg
	}
	pg.proc = h
	var exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &pg.created, &exited, &kernel, &user) == nil {
		pg.haveTime = true
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err == nil {
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
				LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
			},
		}
		if _, err := windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		); err == nil && windows.AssignProcessToJobObject(job, h) == nil {
			pg.job = job
		} else {
			windows.CloseHandle(job)
		}
	}
	return pg
}

func (pg *processGroup) signal(sig syscall.Signal) bool {
	if pg == nil {
		return false
	}
	pg.mu.Lock()
	defer pg.mu.Unlock()
	if pg.job != 0 {
		return windows.TerminateJobObject(pg.job, 1) == nil
	}
	if pg.proc == 0 || !pg.haveTime {
		return false
	}
	// Verify the held process handle has not already exited and still matches
	// the recorded creation timestamp before terminating.
	if ev, err := windows.WaitForSingleObject(pg.proc, 0); err != nil || ev == windows.WAIT_OBJECT_0 {
		return false
	}
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(pg.proc, &created, &exited, &kernel, &user) != nil || created != pg.created {
		return false
	}
	return windows.TerminateProcess(pg.proc, 1) == nil
}

// finish ends what is left of a cancelled group.
func (pg *processGroup) finish(time.Time) { pg.signal(sigKILL) }

func (pg *processGroup) close() {
	if pg == nil {
		return
	}
	pg.mu.Lock()
	defer pg.mu.Unlock()
	if pg.job != 0 {
		_ = windows.CloseHandle(pg.job)
		pg.job = 0
	}
	if pg.proc != 0 {
		_ = windows.CloseHandle(pg.proc)
		pg.proc = 0
	}
}

// signalOwnGroup ends this process; Windows has no signals, and closing the
// parent's job object already ends the programs it started.
func signalOwnGroup(syscall.Signal) { os.Exit(1) }

var (
	sigTERM = syscall.SIGTERM
	sigKILL = syscall.SIGKILL
)

// isBrokenPipe reports a write to a pipe whose reader has gone.
func isBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, windows.ERROR_NO_DATA) || errors.Is(err, windows.ERROR_BROKEN_PIPE)
}

// osProc is a process row returned by listProcesses.
type osProc struct {
	pid, parent int
	args        string
}

// processCommandLine returns the command line of pid, or ("", false) when
// unavailable. Local certification controllers run on Unix; on real Windows
// (ExecRunner) do not invoke Unix-only `ps`, while still allowing in-process
// FakeRunner tests to exercise the command path cross-platform.
func processCommandLine(ctx context.Context, pid int) (string, bool) {
	if _, real := app.Runner.(ExecRunner); real {
		return "", false
	}
	ps, err := runCapture(ctx, []string{"ps", "-p", strconv.Itoa(pid), "-o", "args="}, 10*time.Second)
	if err != nil || ps.Code != 0 {
		return "", false
	}
	return ps.Stdout, true
}

// listProcesses returns the local process table for stale-certification
// cancellation. Local certification controllers run on Unix; on real Windows
// (ExecRunner) do not invoke Unix-only `ps`, while still allowing in-process
// FakeRunner tests to exercise the command path cross-platform.
func listProcesses(ctx context.Context) ([]osProc, error) {
	if _, real := app.Runner.(ExecRunner); real {
		return nil, nil
	}
	listing, err := cancelStaleRun(ctx, []string{"ps", "-eo", "pid=,ppid=,args="})
	if err != nil {
		return nil, err
	}
	return parsePSProcessTable(listing), nil
}

// signalProcess sends sig to pid when supported; Windows does not signal bare
// PIDs without verified process handles.
func signalProcess(pid int, sig syscall.Signal) bool {
	return false
}

// dirOwnedByCurrentUser is unused on Windows where SSH multiplexing is omitted.
func dirOwnedByCurrentUser(os.FileInfo) bool { return false }
