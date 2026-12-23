package main

import (
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
	"unsafe"

	win "golang.org/x/sys/windows"
)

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
	want := uint32(win.IDLE_PRIORITY_CLASS)
	if os.Getenv("AGENT_COORD_TEST_NORMAL") == "1" {
		want = win.NORMAL_PRIORITY_CLASS
	}
	assertEq(t, class, want)
	if role == "fallback" {
		return
	}
	counts := platformCPUTopology(cpuTopology{}, nil).counts
	if counts.fast < counts.total {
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
	}
	t.Logf("%s priority=%#x cores=%+v", role, class, counts)
	if role == "root" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWindowsPriorityChild$", "-test.v")
		cmd.Env = setEnv(os.Environ(), "AGENT_COORD_TEST_PRIORITY", "child")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsLeasePriority(t *testing.T) {
	setConst(t, &WindowsCPUMode, "weight")
	for _, normal := range []bool{false, true} {
		env := setEnv(os.Environ(), "AGENT_COORD_TEST_PRIORITY", "root")
		if normal {
			env = setEnv(env, "AGENT_COORD_TEST_NORMAL", "1")
		}
		const mem = 512 * MiB
		proc, cleanup, err := spawnLimited([]string{os.Args[0], "-test.run=^TestWindowsPriorityChild$", "-test.v"}, 1, mem, env, SpawnOptions{NormalPriority: normal})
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
		assertEq(t, limits.BasicLimitInformation.PriorityClass, windowsPriority(normal))
		rate, err := jobRate(job)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := windowsCPURate(1, float64(runtime.NumCPU()), false, false)
		assertEq(t, rate, want)
		t.Logf("job priority=%#x limits=%#x memory=%d CPU=%+v", limits.BasicLimitInformation.PriorityClass, limits.BasicLimitInformation.LimitFlags, limits.JobMemoryLimit, rate)
		if state, err := proc.Wait(); err != nil || !state.Success() {
			t.Fatalf("%v: %v", state, err)
		}
	}
}

func TestWindowsJobFailureReapsSuspendedProcess(t *testing.T) {
	var suspended int
	setConst(t, &startInJob, func(j *winJob) error { suspended = int(j.root); return win.ERROR_ACCESS_DENIED })
	for _, normal := range []bool{false, true} {
		suspended = 0
		env := setEnv(os.Environ(), "AGENT_COORD_TEST_PRIORITY", "fallback")
		proc, cleanup, err := spawnLimited([]string{os.Args[0], "-test.run=^TestWindowsPriorityChild$"}, 1, 512*MiB, env, SpawnOptions{NormalPriority: normal})
		defer cleanup()
		if suspended == 0 || alive(suspended) {
			t.Fatalf("suspended PID %d not reaped", suspended)
		}
		if normal {
			if err == nil || proc != nil {
				t.Fatalf("uncapped timing launch: %v %v", proc, err)
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
			if state, err := proc.Wait(); err != nil || !state.Success() {
				t.Fatalf("fallback: %v %v", state, err)
			}
		}
	}
}
