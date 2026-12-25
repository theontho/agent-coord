package main

import (
	"os"
	"path/filepath"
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
	// 15.2 GiB host (lin-zenbook): default reserve scales to 15.2 GiB / 8 (~1.9 GiB).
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
