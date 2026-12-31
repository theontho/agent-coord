package main

import (
	"os"
	"testing"
)

func TestWSLCommandDetection(t *testing.T) {
	for _, cmd := range [][]string{
		{"wsl", "-d", "Ubuntu", "--", "make"},
		{"wsl.exe", "echo", "hi"},
		{`C:\Windows\System32\wsl.exe`, "-d", "Arch", "--", "pytest"},
		{"/mnt/c/Windows/System32/WSL.EXE", "--", "ls"},
	} {
		if !isWSLCommand(cmd) {
			t.Errorf("isWSLCommand(%q) = false, want true", cmd)
		}
	}
	for _, cmd := range [][]string{
		nil,
		{},
		{"wslpath", "-w", "."},
		{"pwsh", "-Command", "wsl"},
		{"make", "-j4"},
	} {
		if isWSLCommand(cmd) {
			t.Errorf("isWSLCommand(%q) = true, want false", cmd)
		}
	}
}

func TestWSLLeaseStallDetectorUsesVMCPU(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := 1_700_000_000.0
	f.clock.freeze(now)
	f.clock.freezeMono(1000)

	// wsl.exe itself uses 0 CPU seconds while work runs inside vmmemWSL.
	f.c.cpuSeconds = func(int) (float64, bool) { return 0, true }
	vmCPU := 50.0
	f.c.measure = func() Sample {
		return Sample{
			VMs:       []VM{{PID: 9901, Name: "wsl", Cores: 2.0, Mem: 8 * GiB, CPUSeconds: vmCPU}},
			Busy:      2.0,
			Available: f.available,
		}
	}

	lease := f.ask(2, m("mem", gib(10), "label", "wsl-work", "wsl", true))
	assertEq(t, lease["state"], any("granted"))

	// Seed initial VM CPU counter, then advance past AlertStalledAfter while VM CPU climbs.
	f.c.Tick()
	step := 300.0
	for elapsed := step; elapsed <= AlertStalledAfter+step; elapsed += step {
		f.clock.advance(step)
		f.clock.advanceMono(step)
		vmCPU += 150.0
		f.c.Tick()
	}
	for _, a := range f.c.State.Alerts {
		if a.Kind == alertStalled {
			t.Fatalf("unexpected stalled-lease alert while vmmemWSL was busy: %+v", a)
		}
	}

	// Now freeze VM CPU for AlertStalledAfter + step: stall detector must fire.
	for elapsed := step; elapsed <= AlertStalledAfter+step; elapsed += step {
		f.clock.advance(step)
		f.clock.advanceMono(step)
		f.c.Tick()
	}
	var found bool
	for _, a := range f.c.State.Alerts {
		if a.Kind == alertStalled && a.Subject == lease["id"] {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected stalled-lease alert when vmmemWSL CPU stopped advancing, got %+v", f.c.State.Alerts)
	}
}

func TestWSLLeaseAttributesVMMemoryAndUnblocksOtherJobs(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := 1_700_000_000.0
	f.clock.freeze(now)
	f.clock.freezeMono(1000)

	// Host has 16 GiB lease capacity, 12 GiB held by vmmemWSL, and 4 GiB available.
	f.c.capacity = func() (float64, int64) { return 8, 16 * GiB }
	f.available = 4 * GiB
	f.vms = []VM{{PID: 9902, Name: "wsl", Cores: 2.0, Mem: 12 * GiB, CPUSeconds: 100}}
	f.busy = 2.0
	f.c.footprint = func(int) int64 { return 64 * MiB }

	lease := f.ask(2, m("mem", gib(16), "label", "wsl-build", "wsl", true))
	assertEq(t, lease["state"], any("granted"))
	f.c.Tick()

	// vmmemWSL must not be listed as an unleased VM while the WSL lease runs.
	st := f.c.Handle(m("op", "status"))
	vms, _ := st["vms"].([]VM)
	assertEq(t, len(vms), 0)

	// Total memory usage must be 16 GiB (not 16 GiB + 12 GiB).
	_, usedMem := f.c.usage(nil)
	assertEq(t, usedMem, int64(16*GiB))

	// Sampled memory peak for the WSL lease reflects vmmemWSL's 12 GiB footprint.
	id := lease["id"].(string)
	if f.c.memUse[id] < 12*GiB {
		t.Fatalf("memUse[%s] = %d, want >= 12 GiB", id, f.c.memUse[id])
	}

	// A queued non-WSL job waiting for 6 GiB must NOT be marked stuck behind
	// "memory held outside leases" because the WSL lease owns those 12 GiB.
	other := f.ask(1, m("agent", "b", "mem", gib(6), "label", "host-job"))
	assertEq(t, other["state"], any("waiting"))
	f.clock.advance(StuckAfter + 60)
	f.c.Tick()
	for _, q := range f.c.State.Queue {
		if q.ID == other["id"] && f.c.stuck(q) {
			t.Fatalf("queued non-WSL job wrongly marked stuck while WSL lease covers vmmemWSL")
		}
	}
}

func TestWSLAdmissionCountsExistingIdleVMMemory(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := 1_700_000_000.0
	f.clock.freeze(now)
	f.clock.freezeMono(1000)

	// 16 GiB total lease capacity; idle vmmemWSL already holds 12 GiB, leaving 10 GiB available.
	f.c.capacity = func() (float64, int64) { return 8, 16 * GiB }
	f.available = 10 * GiB
	f.vms = []VM{{PID: 9903, Name: "wsl", Cores: 0, Mem: 12 * GiB, CPUSeconds: 10}}
	f.c.Tick()

	// A non-WSL request asking for 12 GiB cannot fit (12 GiB VM + 12 GiB > 16 GiB).
	nonWSL := f.c.Handle(m("op", "check", "agent", "b", "cores", 2.0, "mem", gib(12), "label", "host"))
	assertEq(t, nonWSL["ok"], any(false))

	// A WSL check/acquire for 15 GiB fits because it absorbs the 12 GiB already held by vmmemWSL
	// and only needs 3 GiB additional RAM against the 10 GiB available.
	wslChk := f.c.Handle(m("op", "check", "agent", "a", "cores", 2.0, "mem", gib(15), "label", "wsl", "wsl", true, "explain", true))
	assertEq(t, wslChk["ok"], any(true))

	wslRun := f.ask(2, m("mem", gib(15), "label", "wsl", "wsl", true))
	assertEq(t, wslRun["state"], any("granted"))
}

func TestWSLLeaseUndersizedStillCountsExcessVMMemory(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.capacity = func() (float64, int64) { return 8, 16 * GiB }
	f.vms = []VM{{PID: 9904, Name: "wsl", Cores: 1.0, Mem: 12 * GiB, CPUSeconds: 20}}
	f.busy = 1.0
	f.c.Tick()

	// Lease only claims 4 GiB while vmmemWSL actually holds 12 GiB:
	// 4 GiB lease claim + 8 GiB unleased excess = 12 GiB total.
	lease := f.ask(1, m("mem", gib(4), "label", "small-wsl", "wsl", true))
	assertEq(t, lease["state"], any("granted"))
	_, usedMem := f.c.usage(nil)
	assertEq(t, usedMem, int64(12*GiB))
}

func TestMultipleWSLLeasesSplitVMResourcesWithoutDoubleCounting(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := 1_700_000_000.0
	f.clock.freeze(now)
	f.clock.freezeMono(1000)

	f.c.capacity = func() (float64, int64) { return 8, 24 * GiB }
	f.available = 16 * GiB
	f.c.footprint = func(int) int64 { return 0 }
	f.c.cpuSeconds = func(int) (float64, bool) { return 0, true }
	vmCPU := 10.0
	f.c.measure = func() Sample {
		return Sample{
			VMs:       []VM{{PID: 9905, Name: "wsl", Cores: 2.0, Mem: 12 * GiB, CPUSeconds: vmCPU}},
			Busy:      2.0,
			Available: f.available,
		}
	}

	l1 := f.ask(2, m("agent", "a", "mem", gib(8), "label", "wsl-1", "wsl", true))
	l2 := f.ask(2, m("agent", "b", "mem", gib(8), "label", "wsl-2", "wsl", true))
	assertEq(t, l1["state"], any("granted"))
	assertEq(t, l2["state"], any("granted"))

	f.c.Tick()
	f.clock.advance(10)
	f.clock.advanceMono(10)
	vmCPU = 30.0
	f.c.Tick()

	id1, id2 := l1["id"].(string), l2["id"].(string)
	assertEq(t, f.c.memUse[id1]+f.c.memUse[id2], int64(12*GiB))
	_, usedMem := f.c.usage(nil)
	assertEq(t, usedMem, int64(16*GiB))
	if f.c.wslLeaseCPU[id1] <= 0 || f.c.wslLeaseCPU[id2] <= 0 {
		t.Fatalf("expected split VM CPU > 0 for both leases, got %v and %v", f.c.wslLeaseCPU[id1], f.c.wslLeaseCPU[id2])
	}
}

func TestWSLRuntimeTreeDetection(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	now := 1_700_000_000.0
	f.clock.freeze(now)
	f.clock.freezeMono(1000)

	f.c.capacity = func() (float64, int64) { return 8, 24 * GiB }
	f.c.footprint = func(int) int64 { return 0 }
	f.c.cpuSeconds = func(int) (float64, bool) { return 0, true }
	f.c.realTrees = false
	f.c.treePIDs = func(pid int) []int { return []int{pid, 55555} }
	f.c.treeHasWSL = func(pids []int) bool {
		for _, p := range pids {
			if p == 55555 {
				return true
			}
		}
		return false
	}
	vmCPU := 10.0
	f.c.measure = func() Sample {
		return Sample{
			VMs:       []VM{{PID: 9906, Name: "wsl", Cores: 1.0, Mem: 10 * GiB, CPUSeconds: vmCPU}},
			Busy:      1.0,
			Available: f.available,
		}
	}

	// Acquired without --wsl (e.g. wrapper script spawning wsl.exe).
	l := f.ask(2, m("mem", gib(12), "label", "wrapper-wsl", "pid", float64(os.Getpid())))
	assertEq(t, l["state"], any("granted"))

	f.c.Tick()
	id := l["id"].(string)
	if !f.c.wslDetected[id] {
		t.Fatalf("expected runtime WSL tree detection for %s", id)
	}
	assertEq(t, f.c.memUse[id], int64(10*GiB))
	assertEq(t, len(f.c.vmsUnleased()), 0)
}
