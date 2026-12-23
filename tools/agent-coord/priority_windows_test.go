package main

import (
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
	"unsafe"

	win "golang.org/x/sys/windows"
)

// Exercise the hybrid path even on uniform CI machines.
func TestWindowsHybridJob(t *testing.T) {
	setConst(t, &readCPUTopology, func(cpuTopology, []int) cpuTopology { return cpuTopology{counts: coreCounts{2, 4}} })
	setConst(t, &WindowsCPUMode, "weight")
	env := setEnv(os.Environ(), "AGENT_COORD_TEST_PRIORITY", "root")
	const mem = 512 * MiB
	proc, cleanup, err := spawnLimited([]string{os.Args[0], "-test.run=^TestWindowsPriorityChild$", "-test.v"}, 1, mem, env, SpawnOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	caps := startCaps(proc.Pid, 1, mem, nil)
	if caps == nil {
		t.Fatal("no job")
	}
	defer caps.Close()
	job := caps.(*winCaps).j.job
	var limits win.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := win.QueryInformationJobObject(job, win.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil); err != nil {
		t.Fatal(err)
	}
	const flags = win.JOB_OBJECT_LIMIT_JOB_MEMORY | win.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | win.JOB_OBJECT_LIMIT_PRIORITY_CLASS
	assertEq(t, limits.BasicLimitInformation.LimitFlags&flags, uint32(flags))
	assertEq(t, limits.JobMemoryLimit, uintptr(mem))
	assertEq(t, limits.BasicLimitInformation.PriorityClass, uint32(win.IDLE_PRIORITY_CLASS))
	rate, err := jobRate(job)
	if err != nil {
		t.Fatal(err)
	}
	assertEq(t, rate.ControlFlags, uint32(jobCPURateEnable|jobCPURateWeightBased))
	if state, err := proc.Wait(); err != nil || !state.Success() {
		t.Fatalf("%v: %v", state, err)
	}
}

// The same binary runs as the leased command and again as its child.
func TestWindowsPriorityChild(t *testing.T) {
	role := os.Getenv("AGENT_COORD_TEST_PRIORITY")
	if role == "" {
		t.Skip("helper process")
	}
	class, err := win.GetPriorityClass(win.CurrentProcess())
	if err != nil {
		t.Fatal(err)
	}
	assertEq(t, class, uint32(win.IDLE_PRIORITY_CLASS))
	get := kernel32.NewProc("GetProcessInformation")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		state := powerThrottlingState{Version: 1}
		if ok, _, e := get.Call(uintptr(win.CurrentProcess()), processPowerThrottling, uintptr(unsafe.Pointer(&state)), unsafe.Sizeof(state)); ok == 0 {
			t.Fatal(e)
		}
		if state.ControlMask&executionSpeed != 0 && state.StateMask&executionSpeed == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still throttled: %+v", role, state)
		}
	}
	if role == "root" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWindowsPriorityChild$", "-test.v")
		cmd.Env = setEnv(os.Environ(), "AGENT_COORD_TEST_PRIORITY", "child")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsExclusiveMemoryAssignmentFailureReapsChild(t *testing.T) {
	var suspended uint32
	setConst(t, &assignProcessToJob, func(job, process win.Handle) error {
		var err error
		suspended, err = win.GetProcessId(process)
		if err != nil {
			return err
		}
		return win.ERROR_ACCESS_DENIED
	})
	proc, cleanup, err := spawnLimited([]string{os.Args[0], "-test.run=^$"}, 1, 512*MiB, os.Environ(), SpawnOptions{RequireCap: true})
	defer cleanup()
	if proc != nil {
		_ = proc.Kill()
		_, _ = proc.Wait()
	}
	if !errors.Is(err, win.ERROR_ACCESS_DENIED) || proc != nil || suspended == 0 || alive(int(suspended)) {
		t.Fatalf("assignment failure for suspended PID %d: process %v, err %v", suspended, proc, err)
	}
}

func TestWindowsJobFailureReapsSuspendedProcess(t *testing.T) {
	// Deny PID lookups as well as startup: only the creation handle is usable.
	setConst(t, &windowsParent, func(int) (int, bool) { return 0, false })
	var suspended int
	setConst(t, &startInJob, func(j *winJob, h win.Handle) error {
		suspended = int(j.root)
		return win.ERROR_ACCESS_DENIED
	})
	proc, cleanup, err := spawnLimited([]string{os.Args[0], "-test.run=^$"}, 1, 512*MiB, os.Environ(), SpawnOptions{})
	defer cleanup()
	if err == nil || proc != nil || suspended == 0 || alive(suspended) {
		t.Fatalf("suspended PID %d: process %v, err %v", suspended, proc, err)
	}
}
