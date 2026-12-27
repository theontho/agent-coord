package main

import (
	"encoding/json"
	"os"
	"runtime"
	"testing"
	"time"
)

// A lease or lock whose PID now belongs to another process (same PID, other
// start time) is gone, whatever kill(pid, 0) says.
func TestReusedPIDEndsLeaseAndLock(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	start := "100"
	f.c.processStart = func(int) string { return start }
	r := f.ask(1)
	assertEq(t, f.lease(r).PIDStart, "100")
	f.c.Handle(m("op", "lock", "agent", "a", "name", "vm", "reason", "r", "pid", float64(os.Getpid())))
	assertEq(t, f.c.State.Locks["vm"].PIDStart, "100")
	f.status()
	assertEq(t, len(f.c.State.Leases), 1)
	start = "200" // the PID was reused
	f.status()
	assertEq(t, len(f.c.State.Leases), 0)
	if _, held := f.c.State.Locks["vm"]; held {
		t.Fatal("lock of a reused PID still held")
	}
	ended := false
	for _, e := range f.history() {
		ended = ended || (e["event"] == "ended" && e["why"] == "process exited")
	}
	if !ended {
		t.Fatal("no ended event")
	}
}

// State written before start times were recorded keeps the plain PID check.
func TestOldStateWithoutStartTimesLoads(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pid := os.Getpid()
	old := map[string]any{
		"leases": []any{map[string]any{"id": "L1", "agent": "a", "pid": pid, "cores": 1, "mem": GiB,
			"label": "x", "exclusive": false, "asked": 1, "cwd": "", "locks": []any{}, "expect": 60,
			"expect_source": "explicit", "disk": map[string]any{}, "granted": 1}},
		"queue": []any{}, "read": map[string]any{}, "watchers": []any{}, "next": 2,
		"locks": map[string]any{"vm": map[string]any{"agent": "a", "reason": "r", "since": 1, "pid": pid, "expires": nil}},
	}
	data, _ := json.Marshal(old)
	if err := os.WriteFile(f.state, data, 0o600); err != nil {
		t.Fatal(err)
	}
	c := f.make(Options{})
	c.processStart = func(int) string { return "anything" }
	c.Handle(m("op", "status"))
	assertEq(t, len(c.State.Leases), 1)
	assertEq(t, c.State.Locks["vm"].Agent, "a")
}

func TestProcessStartIdentifiesThisProcess(t *testing.T) {
	t.Parallel()
	a, b := processStart(os.Getpid()), processStart(os.Getpid())
	if a == "" || a != b {
		t.Fatalf("start %q then %q", a, b)
	}
	if processStart(deadPID(t)) != "" {
		t.Fatal("a dead process has a start time")
	}
}

// The service notices a SIGKILLed holder at once (pidfd, kqueue or a
// process handle), without waiting for a tick or a request.
func TestKilledHolderIsReleasedAtOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("helper processes use stdin pipes")
	}
	f := newFixture(t)
	done := make(chan struct{})
	defer close(done)
	f.c.watchExits(done)
	if f.c.exits == nil {
		t.Skip("no exit watcher on this OS")
	}
	child := startHelper(t, "alloc")
	defer child.stop()
	pid := child.cmd.Process.Pid
	f.ask(1, m("pid", float64(pid), "label", "victim"))
	f.c.Handle(m("op", "lock", "agent", "a", "name", "gpu", "reason", "r", "pid", float64(pid)))
	assertEq(t, len(f.c.State.Leases), 1)
	killed := time.Now()
	if err := child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for {
		f.c.mu.Lock()
		leases, locks := len(f.c.State.Leases), len(f.c.State.Locks)
		f.c.mu.Unlock()
		if leases == 0 && locks == 0 {
			break
		}
		if time.Since(killed) > 2*time.Second {
			t.Fatalf("still held after %v: %d leases, %d locks", time.Since(killed), leases, locks)
		}
		time.Sleep(time.Millisecond)
	}
	// 100 ms is the target; allow for a loaded test host.
	if took := time.Since(killed); took > 500*time.Millisecond {
		t.Fatalf("released after %v", took)
	}
	t.Logf("released %v after SIGKILL", time.Since(killed))
}
