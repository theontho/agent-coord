package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLearnedMemoryAdmissionAndBreakout(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	f.clock.freezeMono(1000)
	var liveFootprint int64
	f.c = f.make(Options{
		Capacity:  func() (float64, int64) { return 8, 12 * GiB },
		Measure:   func() Sample { return Sample{Available: 14 * GiB} },
		Footprint: func(int) int64 { return liveFootprint },
	})
	f.c.Tick()
	f.c.runs("a", "x")
	for i := 0; i < MemHistoryRuns; i++ {
		f.c.remember(map[string]any{
			"event": "ended", "code": 0, "run": 60.0, "agent": "a", "label": "tiny-mem",
			"cores": 2.0, "mem": float64(6 * GiB), "mem_peak": float64(500 * MiB), "time": 1000.0 + float64(i),
		})
	}
	probe := &Lease{Agent: "a", Label: "tiny-mem", Cores: 2, Mem: 6 * GiB}
	need := f.c.memNeed(probe)
	if need >= 6*GiB || need <= 0 {
		t.Fatalf("expected learned memNeed < 6G, got %s", human(float64(need)))
	}

	// Explain reports the learned memory need while showing the --mem cap.
	check := f.c.Handle(m("op", "check", "agent", "a", "label", "tiny-mem", "cores", 2.0, "mem", float64(6*GiB), "explain", true))
	assertEq(t, check["ok"], any(true))
	assertContains(t, rulesOf(t, check)["memory"].Detail, "learned from the label; --mem 6.0G")

	// Three 6G leases would not fit at 6G each on a 12G host, but fit at their learned need.
	l1 := f.ask(1, m("label", "tiny-mem", "mem", float64(6*GiB)))
	l2 := f.ask(1, m("label", "tiny-mem", "mem", float64(6*GiB)))
	l3 := f.ask(1, m("label", "tiny-mem", "mem", float64(6*GiB)))
	assertState(t, l1, "granted")
	assertState(t, l2, "granted")
	assertState(t, l3, "granted")

	// Hard cap remains 6G in state/lease.
	assertEq(t, f.c.State.Leases[0].Mem, 6*GiB)

	// If a running lease exceeds its label ceiling, memNeed immediately reverts to x.Mem.
	liveFootprint = need + 200*MiB
	f.clock.advance(2)
	f.clock.advanceMono(2)
	f.c.Tick()
	if got := f.c.memNeed(f.c.State.Leases[0]); got != 6*GiB {
		t.Fatalf("after breakout expected memNeed=%s, got %s", human(float64(6*GiB)), human(float64(got)))
	}

	// --reserve, --exclusive-memory, and MeasuredMem=false still count full x.Mem.
	assertEq(t, f.c.memNeed(&Lease{Agent: "a", Label: "tiny-mem", Mem: 6 * GiB, Reserve: true}), 6*GiB)
	assertEq(t, f.c.memNeed(&Lease{Agent: "a", Label: "tiny-mem", Mem: 6 * GiB, ExclusiveMemory: true}), 6*GiB)
	off := false
	cOff := f.make(Options{MeasuredMem: &off})
	cOff.runs("a", "x")
	for i := 0; i < MemHistoryRuns; i++ {
		cOff.remember(map[string]any{
			"event": "ended", "code": 0, "run": 60.0, "agent": "a", "label": "tiny-mem",
			"cores": 2.0, "mem": float64(6 * GiB), "mem_peak": float64(500 * MiB), "time": 1000.0 + float64(i),
		})
	}
	assertEq(t, cOff.memNeed(probe), 6*GiB)
}

func TestIdleHostMemMarginIsZeroAndDiscountedKeepsMargin(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	f.clock.freezeMono(1000)
	avail := 12 * GiB
	use := map[int]int64{}
	f.c = f.make(Options{
		Capacity:  func() (float64, int64) { return 8, 28 * GiB },
		Measure:   func() Sample { return Sample{Available: avail} },
		Footprint: func(pid int) int64 { return use[pid] },
	})
	f.c.Tick()

	// With 0 leases running, discount == 0 so margin == 0 and memRoom equals avail - reserve (8G).
	room, _, ok := f.c.memRoom(nil)
	if !ok || room != avail-ReserveMem {
		t.Fatalf("idle memRoom=%s ok=%v, want %s", human(float64(room)), ok, human(float64(avail-ReserveMem)))
	}
	status := f.c.Handle(m("op", "status"))
	assertEq(t, status["measured_mem"].(map[string]any)["margin"].(int64), int64(0))

	// A young unsampled/ramping lease has growth == size-use (discount == 0), so margin stays 0.
	r := f.ask(1, m("mem", float64(8*GiB), "pid", float64(os.Getpid())))
	assertState(t, r, "granted")
	use[os.Getpid()] = GiB
	f.clock.advance(10)
	f.clock.advanceMono(10)
	f.c.Tick()
	status = f.c.Handle(m("op", "status"))
	assertEq(t, status["measured_mem"].(map[string]any)["margin"].(int64), int64(0))

	// Once settled, growth drops to half of remaining (3.5G) -> discount is 3.5G > MemMargin*32G (3.2G),
	// so margin reaches the full MemMargin cap.
	f.clock.advance(MemRamp + 30)
	f.clock.advanceMono(MemRamp + 30)
	f.c.Tick()
	status = f.c.Handle(m("op", "status"))
	wantMargin := int64(MemMargin * float64(32*GiB))
	assertEq(t, status["measured_mem"].(map[string]any)["margin"].(int64), wantMargin)
}

func TestReserveMemScalesOn16GBHostAndSupportsConfig(t *testing.T) {
	// 15.2 GiB host: default reserve scales to 15.2 GiB / 8 (~1.9 GiB).
	f := newFixture(t)
	total15 := int64(15928600 * 1024)
	avail := int64(8.5 * float64(GiB))
	f.c = f.make(Options{
		Capacity: func() (float64, int64) { return 18, total15 - ReserveMem },
		Measure:  func() Sample { return Sample{Available: avail} },
	})
	f.c.Tick()
	if got, want := f.c.baseReserve(), total15/8; got != want {
		t.Fatalf("15.2G baseReserve=%d, want %d", got, want)
	}
	// An ordinary 3-core, 6 GiB request starts immediately with 8.5 GiB available (8.5 - 1.9 = 6.6 >= 6.0).
	assertState(t, f.ask(3, m("mem", float64(6*GiB), "label", "q3043b-linux")), "granted")

	// Config override reserve_mem_mib takes precedence.
	cfgPath := filepath.Join(f.dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("reserve_mem_mib = 3072\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.c.configFile = cfgPath
	f.c.reloadConfig()
	assertEq(t, f.c.baseReserve(), int64(3072*MiB))

	// 32 GiB and 62 GiB hosts keep the 4 GiB default reserve.
	if got := defaultReserveMem(32 * GiB); got != ReserveMem {
		t.Fatalf("32G reserve=%d, want %d", got, ReserveMem)
	}
	if got := defaultReserveMem(62 * GiB); got != ReserveMem {
		t.Fatalf("62G reserve=%d, want %d", got, ReserveMem)
	}
}

func TestShortRunsTeachProjectCPUAndFasterLabelLearn(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.c.runs("a", "x")

	// Label learns within CPULearnRuns (5).
	for i := 0; i < CPULearnRuns; i++ {
		r := f.ask(4, m("label", "fast-lint"))
		f.clock.advance(10)
		f.release(r, m("code", 0.0, "cpu_s", 2.0)) // 0.2 cores
	}
	got, ok := f.c.learnedCores(&Lease{Agent: "a", Label: "fast-lint", Cores: 4, Client: ClientVersion})
	if !ok || got != CPULearnFloor {
		t.Fatalf("label learnedCores=%v ok=%v, want %v", got, ok, CPULearnFloor)
	}

	// Short runs (< CPULearnMinRun) also feed project CPU history, reaching CPULearnProjectRuns (5).
	for i := 0; i < CPULearnProjectRuns; i++ {
		r := f.ask(4, m("label", "short-"+itoa(i), "repo", "myproj"))
		f.clock.advance(10)
		f.release(r, m("code", 0.0, "cpu_s", 3.0)) // 0.3 cores
	}
	newLabel := &Lease{Agent: "a", Label: "unseen-label", Cores: 4, Repo: "myproj", Client: ClientVersion}
	got, ok = f.c.learnedCores(newLabel)
	if !ok || got != CPULearnFloor {
		t.Fatalf("project learnedCores=%v ok=%v, want %v", got, ok, CPULearnFloor)
	}
}

func TestSmallBackfillUsesLearnedNeed(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.c = f.make(Options{Capacity: func() (float64, int64) { return 18, 16 * GiB }})
	f.c.runs("a", "x")
	for i := 0; i < max(CPULearnRuns, MemHistoryRuns); i++ {
		f.c.remember(map[string]any{
			"event": "ended", "code": 0, "run": 60.0, "agent": "a", "label": "light",
			"cores": 8.0, "cores_peak": 1.5, "mem": float64(10 * GiB), "mem_peak": float64(1 * GiB),
			"time": 1000.0 + float64(i),
		})
	}

	// Running holder blocks an exclusive head.
	f.ask(4, m("agent", "holder"))
	excl := f.ask(4, m("agent", "excl", "exclusive", true))
	assertState(t, excl, "waiting")

	// Small request (<= SmallCores, SmallMem) passes within ExclusivePassWindow.
	assertState(t, f.ask(2, m("agent", "b", "mem", float64(2*GiB))), "granted")

	// An oversized request (8c, 10G) whose learned cpuNeed <= SmallCores and memNeed <= SmallMem also passes.
	assertState(t, f.ask(8, m("agent", "c", "label", "light", "mem", float64(10*GiB))), "granted")
}

func TestDarwinCapsWorkConservingBurst(t *testing.T) {
	saved := capsCPUWindow
	capsCPUWindow = 3
	defer func() { capsCPUWindow = saved }()

	idle := true
	caps := newLeaseCaps(1.0, 4*GiB, 10.0)
	caps.AllowCPUBurst = func() bool { return idle }

	// Step across > capsCPUWindow while consuming 4.0 cores; host idle lets it burst at full duty.
	for i := 0; i <= 5; i++ {
		actions := caps.Step(float64(i), map[any]ProcSample{
			"p": {CPU: float64(i) * 4.0, Mem: 100 * MiB},
		})
		if caps.Throttled || caps.Duty != 1.0 {
			t.Fatalf("t=%d throttled=%v duty=%v actions=%v while host idle", i, caps.Throttled, caps.Duty, actions)
		}
	}

	// Host turns busy: sustained over-use now triggers throttling.
	idle = false
	var throttled bool
	for i := 6; i <= 12; i++ {
		actions := caps.Step(float64(i), map[any]ProcSample{
			"p": {CPU: float64(i) * 4.0, Mem: 100 * MiB},
		})
		for _, a := range actions {
			if a.Kind == "throttle" {
				throttled = true
			}
		}
	}
	if !throttled || !caps.Throttled || caps.Duty >= 1.0 {
		t.Fatalf("expected throttle when host busy; throttled=%v caps.Throttled=%v duty=%v", throttled, caps.Throttled, caps.Duty)
	}

	// Host becomes idle again: burst unthrottles immediately back to duty 1.0.
	idle = true
	actions := caps.Step(13.0, map[any]ProcSample{
		"p": {CPU: 13.0 * 4.0, Mem: 100 * MiB},
	})
	unthrottled := false
	for _, a := range actions {
		if a.Kind == "unthrottle" {
			unthrottled = true
		}
	}
	if !unthrottled || caps.Throttled || caps.Duty != 1.0 {
		t.Fatalf("expected immediate unthrottle when host idle; unthrottled=%v throttled=%v duty=%v", unthrottled, caps.Throttled, caps.Duty)
	}
}

func TestSharedCPULearnsUncappedPeak(t *testing.T) {
	// Shared leases can burst above --cores; endedCPUSample must keep the raw peak without Cap=true.
	s, ok := endedCPUSample(map[string]any{
		"cores": 2.0, "cores_peak": 6.4, "run": 120.0, "shared": true, "time": 1000.0,
	})
	if !ok {
		t.Fatal("expected endedCPUSample ok for shared lease")
	}
	if s.Cap || s.V != 6.4 {
		t.Fatalf("shared endedCPUSample=%+v, want V=6.4 Cap=false", s)
	}

	// Non-shared capped run still records Cap=true and clamps to cores.
	fixed, ok := endedCPUSample(map[string]any{
		"cores": 2.0, "cores_peak": 6.4, "run": 120.0, "time": 1000.0,
	})
	if !ok || !fixed.Cap || fixed.V != 2.0 {
		t.Fatalf("fixed endedCPUSample=%+v ok=%v, want V=2.0 Cap=true", fixed, ok)
	}
}

func TestAutosizeNoDoubleInflation(t *testing.T) {
	f := newFixture(t)
	f.c.runs("a", "x")
	f.c.remember(map[string]any{
		"event": "ended", "code": 0, "run": 60.0, "agent": "a", "label": "once",
		"cores": 4.0, "cores_peak": 1.0, "mem": float64(4 * GiB), "mem_peak": float64(GiB), "time": 1000.0,
	})
	r := f.c.Handle(m("op", "size", "agent", "a", "label", "once"))
	mem := r["mem"].(int64)
	est, ok := f.c.memEstimate(&Lease{Agent: "a", Label: "once"})
	if !ok {
		t.Fatal("expected memEstimate")
	}
	if mem < int64(est.Value) {
		t.Fatalf("autosize mem %s < est.Value %s", human(float64(mem)), human(est.Value))
	}
	// Peak=1G -> AutoMemSlack*1G*1.15 = 2.3G (whereas est.Value at n=1 is 2*1.15G = 2.3G,
	// previously multiplied again by 2.0 to 4.6G).
	if mem > int64(2.5*float64(GiB)) {
		t.Fatalf("autosize mem %s double-inflated (> 2.5G for 1G peak)", human(float64(mem)))
	}
}

func TestSharedLeasesStayUnthrottledWhenTimingIsCPUSetPinned(t *testing.T) {
	setConst(t, &readCPUTopology, func(_ cpuTopology, ids []int) cpuTopology { return cpuTopology{cpus: ids} })
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.c.born = 1e6
	f.c.config.ShareCPU = 1
	delegated := DelegationInfo{
		HasCPUSet: true,
		CPUs:      []int{0, 1, 2, 3, 4, 5, 6, 7},
		CPUsSpec:  "0-7",
	}
	f.c.delegation = func() DelegationInfo { return delegated }
	f.c.refreshDelegation()
	var calls []string
	f.c.setProperty = func(unit, assignment string) bool { calls = append(calls, unit+" "+assignment); return true }

	a := f.ask(2, m("agent", "a", "scoped", true))
	uA := leaseUnit(f.lease(a))
	f.clock.advance(Warmup + ShareSettle)
	f.c.Tick()

	// Dedicated timing run with AllowedCPUs pin leaves sibling shared lease without CPUQuota.
	bench := f.ask(2, m("agent", "b", "scoped", true, "exclusive_locks", []any{"gpu"}))
	assertEq(t, f.poll(bench), "granted")
	if f.lease(bench).AllowedCPUs == "" {
		t.Fatal("expected dedicated AllowedCPUs on bench")
	}
	calls = nil
	f.c.Tick()
	if text := strings.Join(calls, "\n"); strings.Contains(text, uA+" CPUQuota=") {
		t.Fatalf("pinned timing lease should not impose CPUQuota on sibling shared lease: %s", text)
	}

	// Unpinned --reserve lease (no dedicated cpuset isolation) still restores CPUQuota on sibling.
	res := f.ask(1, m("agent", "c", "scoped", true, "reserve", true, "expect", 120.0))
	assertEq(t, f.poll(res), "granted")
	calls = nil
	f.c.Tick()
	assertContains(t, strings.Join(calls, "\n"), uA+" CPUQuota=200%")
}

func TestSyncSlicesSkipsMissingLeaseAndSuppressesFirstTransientError(t *testing.T) {
	setConst(t, &readCPUTopology, func(_ cpuTopology, ids []int) cpuTopology { return cpuTopology{cpus: ids} })
	f := newFixture(t)
	f.clock.freeze(1e6)
	var calls []string
	f.c.setProperty = func(unit, assignment string) bool {
		calls = append(calls, unit+" "+assignment)
		return false
	}
	var logs []string
	f.c.stderr = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}

	f.c.delegation = func() DelegationInfo {
		return DelegationInfo{HasCPUSet: true, CPUs: []int{0, 1, 2, 3, 4, 5, 6, 7}, CPUsSpec: "0-7"}
	}
	f.c.refreshDelegation()
	shared := f.ask(2, m("agent", "a", "scoped", true))
	bench := f.ask(2, m("agent", "b", "scoped", true, "headroom", 1.0))
	uShared := leaseUnit(f.lease(shared))

	// First failure on a lease unit is silent; second failure after SliceRetry logs.
	calls, logs = nil, nil
	f.c.syncSlices()
	if len(calls) == 0 {
		t.Fatal("expected setProperty calls")
	}
	for _, msg := range logs {
		if strings.Contains(msg, uShared) {
			t.Fatalf("first transient lease-unit failure should be suppressed, got %q", msg)
		}
	}
	f.clock.advance(SliceRetry + 1)
	logs = nil
	f.c.syncSlices()
	assertContains(t, strings.Join(logs, "\n"), uShared)

	// Marking missing skips future property updates for that unit.
	f.lease(shared).MissingSince = ptr(f.c.now())
	f.lease(bench).MissingSince = ptr(f.c.now())
	calls = nil
	f.clock.advance(SliceRetry + 1)
	f.c.syncSlices()
	for _, c := range calls {
		if strings.Contains(c, uShared) {
			t.Fatalf("missing lease should not get setProperty calls: %v", calls)
		}
	}
}

func TestPredictedShortAndBackfillIgnorePaddedExplicitExpect(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	assertEq(t, f.c.config.ShortPass, 1.0) // enabled by default
	f.teach("quick-ci", 30, ShortPassRuns)

	// Fill machine with a long holder and block an incompatible head.
	f.ask(4, m("agent", "h", "expect", 3600.0))
	f.clock.advance(Warmup + 1)
	f.setBusy(4)
	head := f.ask(8, m("agent", "head", "expect", 3600.0))
	assertState(t, head, "waiting")

	// Even with a padded explicit --expect 900, 3+ short runs let quick-ci count as short.
	padded := f.ask(2, m("agent", "b", "label", "quick-ci", "expect", 900.0))
	assertState(t, padded, "granted")
	assertEq(t, f.lease(padded).ShortPass, true)
}

func TestDarwinCapsWorkConservingMemBurst(t *testing.T) {
	savedKill := DarwinMemKill
	savedHard := DarwinMemHardKill
	DarwinMemKill = 1.2
	DarwinMemHardKill = 2.0
	defer func() {
		DarwinMemKill = savedKill
		DarwinMemHardKill = savedHard
	}()

	// Wait until an active penalty tier is entered before allowing spare-RAM burst.
	spareRAM := false
	caps := newLeaseCaps(8, 100*MiB, 8) // whole-machine cores so CPU never throttles
	caps.MemPolicy = PenaltyPolicy{Threshold: 1.0, After: 0.1, Decay: 100.0}
	caps.MemTiers = []PenaltyTier{{0.8, 30}}
	caps.AllowMemBurst = func(int64) bool { return spareRAM }

	equalKinds(t, caps.Step(0, one(0, 110*MiB)), "warn")
	equalKinds(t, caps.Step(2, one(0, 110*MiB)), "penalty")
	if caps.Duty >= 1.0 || caps.MemPenalty.Tier == 0 {
		t.Fatalf("expected active penalty tier when no spare RAM: duty=%v tier=%d", caps.Duty, caps.MemPenalty.Tier)
	}

	// Between KillAt (120 MiB) and HardKillAt (200 MiB) with spare RAM: warns once, lifts active tier throttle, does NOT term.
	spareRAM = true
	equalKinds(t, caps.Step(3, one(0, 150*MiB)), "warn")
	for sec := 4.0; sec <= 6.0; sec++ {
		equalKinds(t, caps.Step(sec, one(0, 160*MiB)))
		if caps.Killing != nil || caps.Duty != 1.0 {
			t.Fatalf("t=%.0f unexpected kill/throttle during spare RAM burst: killing=%v duty=%v tier=%d",
				sec, caps.Killing, caps.Duty, caps.MemPenalty.Tier)
		}
	}

	// If host RAM tightens while above KillAt, terminate immediately.
	spareRAM = false
	equalKinds(t, caps.Step(7, one(0, 160*MiB)), "term")

	// Past HardKillAt (200 MiB), terminate even if spareRAM is true.
	spareRAM = true
	hardCaps := newLeaseCaps(8, 100*MiB, 8)
	hardCaps.AllowMemBurst = func(int64) bool { return true }
	equalKinds(t, hardCaps.Step(0, one(0, 210*MiB)), "term")
}

func TestShareCPUEnabledForDarwinShareCapableLeases(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.setBusy(5)

	// Without scoped or share_capable, plain 4-core lease waits (5+4 > 8).
	plain := f.ask(4, m("agent", "a", "label", "plain"))
	assertState(t, plain, "waiting")
	assertEq(t, f.lease(plain).Shared, false)
	f.release(plain)

	// With share_capable (macOS run), Shared=true and ShareGate (1.25*8=10) admits immediately.
	mac := f.ask(4, m("agent", "b", "label", "mac-job", "share_capable", true))
	assertState(t, mac, "granted")
	assertEq(t, f.lease(mac).Shared, true)
}

func TestBackfillPassesDrainingPlainExclusiveWithoutDelay(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.teach("quick", 60, ShortPassRuns)

	// Running holder finishes at +600s; plain --exclusive waits behind it.
	f.ask(4, m("agent", "h", "expect", 600.0))
	excl := f.ask(4, m("agent", "ex", "exclusive", true))
	assertState(t, excl, "waiting")

	// Non-small (3 cores > SmallCores) short job passes because it finishes before excl's start.
	fast3c := f.ask(3, m("agent", "b", "label", "quick", "expect", 60.0))
	assertState(t, fast3c, "granted")

	// Longer job that would outlive the draining holder is still held.
	slow3c := f.ask(3, m("agent", "c", "label", "slow-long", "expect", 1200.0))
	assertState(t, slow3c, "waiting")
}

func TestJobRecordUsesRusageCPUAndReportClampsNegativeCA(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1000)
	x := &Lease{ID: "L1", Agent: "a", Label: "job", Cores: 4, Mem: 2 * GiB, Asked: 990, Granted: ptr(1000.0)}
	rec := f.c.jobRecord(x, 1020.0, 10.0, 20.0, map[string]any{"cpu_s": 10.0})
	assertEq(t, rec["src"], any("rusage"))
	assertEq(t, rec["cu"], any(10.0))
	assertEq(t, rec["ca"], any(0.5))

	// Negative sampled tree delta never produces negative cu/ca.
	x2 := &Lease{ID: "L2", Agent: "a", Label: "job", Cores: 4, Mem: 2 * GiB, Asked: 990, Granted: ptr(1000.0)}
	f.c.tel["L2"] = &telemetry{CPU: ptr(-0.5), Groups: map[string]map[string]int64{}}
	rec2 := f.c.jobRecord(x2, 1010.0, 0.0, 10.0, nil)
	assertEq(t, rec2["ca"], any(0.0))
	assertEq(t, rec2["cu"], any(0.0))

	// Legacy negative ca records in jobs/*.jsonl clamp to >= 0 in summarizeJobs.
	rows := summarizeJobs([]map[string]any{
		{"id": "1", "lb": "neg", "c": 4.0, "m": float64(GiB), "r": 10.0, "w": 0.0, "x": 0.0, "ca": -0.1, "cp": 0.2},
	}, "label")
	if len(rows) != 1 || rows[0]["cores_used_avg"].(float64) < 0 || rows[0]["efficiency"].(float64) < 0 {
		t.Fatalf("negative report values not clamped: %+v", rows)
	}
}

func TestReplayPreservesExclusiveLockWithoutWholeMachineExclusive(t *testing.T) {
	jobs := replayJobs([]map[string]any{
		m("event", "ended", "id", "L1", "agent", "a", "label", "gpu", "time", 1100.0, "run", 100.0, "wait", 0.0,
			"cores", 4.0, "mem", float64(2*GiB), "exclusive", "lock", "exclusive_locks", []any{"gpu"}),
		m("event", "ended", "id", "L2", "agent", "a", "label", "meas", "time", 1200.0, "run", 50.0, "wait", 0.0,
			"cores", 4.0, "mem", float64(2*GiB), "exclusive", "machine"),
	}, nil)
	if len(jobs) != 2 {
		t.Fatalf("got %d replay jobs", len(jobs))
	}
	assertEq(t, jobs[0].request["exclusive"], any(false))
	locks, _ := jobs[0].request["exclusive_locks"].([]any)
	if len(locks) != 1 || locks[0] != "gpu" {
		t.Fatalf("lost exclusive_locks on lock job: %+v", jobs[0].request)
	}
	assertEq(t, jobs[1].request["exclusive"], any(true))
}

func TestCapSuggestMemBoundsSmallSampleInflation(t *testing.T) {
	cap13 := int64(133 * GiB / 10)
	assertEq(t, capSuggestMem(18*GiB, 76*GiB/10, cap13), cap13)
	assertEq(t, capSuggestMem(18*GiB, 14*GiB, cap13), int64(18*GiB))
	assertEq(t, capSuggestMem(6*GiB, 3*GiB, cap13), int64(6*GiB))
}

func TestPressureTinyRequestUsesLearnedNeed(t *testing.T) {
	f := newPfix(t)
	f.clock.freeze(1e6)
	f.c.runs("a", "x")
	for i := 0; i < max(CPULearnRuns, MemHistoryRuns); i++ {
		f.c.remember(map[string]any{
			"event": "ended", "code": 0, "run": 60.0, "agent": "a", "label": "suite-env",
			"cores": 2.0, "cores_peak": 0.2, "mem": float64(2 * GiB), "mem_peak": float64(200 * MiB),
			"time": 1000.0 + float64(i),
		})
	}
	f.mem.Some10 = f.c.config.Pressure.HoldMemory + 5 // host memory pressure active
	f.c.Tick()

	// Unlearned 2c/2G (> PressureTinyCores/Mem) waits on mem-pressure.
	unlearned := f.ask(2, m("agent", "b", "label", "unseen", "mem", float64(2*GiB)))
	assertState(t, unlearned, "waiting")
	assertEq(t, f.lease(unlearned).ReasonKind, "mem-pressure")

	// Learned suite-env (asked 2c/2G, learned <= PressureTinyCores/Mem) bypasses pressure hold.
	learned := f.ask(2, m("agent", "a", "label", "suite-env", "mem", float64(2*GiB)))
	assertState(t, learned, "granted")
}

func TestBackfillPassesLockWaitingHeadWhenFinishingBeforeLockFrees(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)

	// Holder holds gpu for ~3600s; head (6c/8G) waits for gpu.
	f.ask(1, m("agent", "holder", "locks", []any{"gpu"}, "expect", 3600.0))
	head := f.ask(6, m("agent", "head", "locks", []any{"gpu"}, "mem", float64(8*GiB)))
	assertState(t, head, "waiting")

	// Non-conflicting 4c/6G request wouldn't fit alongside head via leavesRoom (1+6+4 > 8),
	// so it must rely on lockFreeAt (~3600s): 120s passes, 7200s waits.
	longJob := f.ask(4, m("agent", "long", "mem", float64(6*GiB), "expect", 7200.0))
	assertState(t, longJob, "waiting")
	assertContains(t, longJob["reason"].(string), "lock-wait head")

	shortJob := f.ask(4, m("agent", "short", "mem", float64(6*GiB), "expect", 120.0))
	assertState(t, shortJob, "granted")
}

func TestCopilotReviewRegressionsPR118(t *testing.T) {
	// 1. Overdue draining holder or earlier passer cannot enable/extend exclusive finish-before backfill.
	f := newFixture(t)
	f.clock.freeze(1e6)
	h := f.ask(4, m("agent", "h", "expect", 100.0))
	ex := f.ask(4, m("agent", "ex", "exclusive", true))
	assertState(t, ex, "waiting")
	f.clock.advance(120) // h is overdue
	blockedOverdue := f.ask(3, m("agent", "b", "expect", 30.0))
	assertState(t, blockedOverdue, "waiting")
	f.release(blockedOverdue)
	f.release(h)
	f.release(ex)

	// 2. If AllowedCPUs setProperty fails on sibling scope, unpinnedGuaranteed keeps CPUQuota enforced; InitialQuota clears once isolated.
	setConst(t, &readCPUTopology, func(_ cpuTopology, ids []int) cpuTopology { return cpuTopology{cpus: ids} })
	f2 := newFixture(t)
	f2.clock.freeze(1e6)
	f2.c.born = 1e6
	f2.c.config.ShareCPU = 1
	delegated := DelegationInfo{HasCPUSet: true, CPUs: []int{0, 1, 2, 3, 4, 5, 6, 7}, CPUsSpec: "0-7"}
	f2.c.delegation = func() DelegationInfo { return delegated }
	f2.c.refreshDelegation()

	// Start unisolated --reserve first so sibling a receives InitialQuota=true and CPUQuota withheld cpu_share.
	res := f2.ask(1, m("agent", "r", "scoped", true, "reserve", true, "expect", 120.0))
	a := f2.ask(2, m("agent", "a", "scoped", true))
	assertEq(t, a["cpu_share"], any(nil))
	assertEq(t, f2.lease(a).InitialQuota, true)
	uA := leaseUnit(f2.lease(a))
	f2.clock.advance(Warmup + ShareSettle)

	// Fail sibling AllowedCPUs assignment when a pinned timing run replaces reserve: CPUQuota stays on uA.
	f2.release(res)
	f2.c.setProperty = func(unit, prop string) bool {
		return !(unit == uA && strings.HasPrefix(prop, "AllowedCPUs="))
	}
	bench := f2.ask(2, m("agent", "b", "scoped", true, "exclusive_locks", []any{"gpu"}))
	assertEq(t, f2.poll(bench), "granted")
	f2.c.Tick()
	if f2.c.sliceSet[uA+"\x00AllowedCPUs"] != "" || !f2.c.unpinnedGuaranteed() {
		t.Fatal("failed sibling AllowedCPUs must keep unpinnedGuaranteed true")
	}

	// Once AllowedCPUs succeeds and timing ends, InitialQuota is cleared via CPUQuota=.
	f2.release(bench)
	var calls []string
	f2.c.setProperty = func(unit, prop string) bool { calls = append(calls, unit+" "+prop); return true }
	f2.clock.advance(SliceRetry + 1)
	f2.c.Tick()
	assertContains(t, strings.Join(calls, "\n"), uA+" CPUQuota=")
}
