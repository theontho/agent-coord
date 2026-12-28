package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func memoryFixture(t *testing.T, platform string, sample *Sample) *fixture {
	t.Helper()
	useGOOS(t, platform)
	f := newFixture(t)
	f.clock.freeze(100000)
	f.clock.freezeMono(1000)
	f.c = f.make(Options{
		Capacity:   func() (float64, int64) { return 18, 15928600*1024 - ReserveMem },
		Measure:    func() Sample { return *sample },
		Delegation: func() DelegationInfo { return DelegationInfo{Controllers: []string{"memory"}} },
	})
	f.c.Prime(*sample)
	f.clock.advanceMono(2)
	f.c.Tick()
	return f
}

func measurementRequest() map[string]any {
	return m("cores", 8, "mem", 9*GiB, "exclusive", true, "exclusive_memory", true, "scoped", true, "expect", nil)
}

func TestBlockedMeasurementYieldsToFittingWork(t *testing.T) {
	for _, tt := range []struct {
		name   string
		sample Sample
	}{
		{"live RAM", Sample{Available: 9*GiB + GiB/2, CommitAvailable: 12 * GiB}},
		{"commit", Sample{Available: 12 * GiB, CommitAvailable: 9*GiB + GiB/2}},
		{"three busy cores", Sample{Available: 12 * GiB, CommitAvailable: 12 * GiB, Busy: 3}},
		{"VM", Sample{Available: 12 * GiB, CommitAvailable: 12 * GiB, VMs: []VM{{PID: 1234, Mem: GiB}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := memoryFixture(t, "windows", &tt.sample)
			head := f.ask(8, measurementRequest())
			assertState(t, head, "waiting")
			work := f.ask(3, m("mem", GiB))
			assertState(t, work, "waiting")
			f.clock.advance(StuckAfter - 1)
			assertEq(t, f.poll(work), "waiting")
			f.clock.advance(1)
			f.c.Tick()
			assertEq(t, f.poll(work), "granted")
			assertEq(t, f.poll(head), "waiting")
			f.release(work)
			f.clock.advance(ExclusivePassWindow + 1)
			tiny := f.ask(1, m("mem", 100*MiB))
			assertState(t, tiny, "granted")
			assertEq(t, messagesTo(f, "a", "other jobs may now pass"), 1)
			tt.sample = Sample{Available: 12 * GiB, CommitAvailable: 12 * GiB}
			f.setBusy(0)
			f.c.Tick()
			assertEq(t, f.poll(head), "waiting")
			f.release(tiny)
			assertEq(t, f.poll(head), "granted")
		})
	}
}

func TestEveryHostBlockedMeasurementYields(t *testing.T) {
	for _, tt := range []struct {
		name  string
		first map[string]any
	}{
		{"two measurements", measurementRequest()},
		{"after ordinary", m("mem", 9*GiB)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := Sample{Available: 9*GiB + GiB/2, CommitAvailable: 12 * GiB}
			f := memoryFixture(t, "windows", &s)
			first := f.ask(8, tt.first)
			f.clock.advance(1)
			second := f.ask(8, measurementRequest(), m("agent", "second"))
			work := f.ask(3)
			f.clock.advance(StuckAfter - 1)
			f.c.Tick()
			assertEq(t, f.poll(work), "waiting")
			f.clock.advance(1)
			f.c.Tick()
			assertEq(t, f.poll(work), "granted")
			assertEq(t, f.poll(first), "waiting")
			assertEq(t, f.poll(second), "waiting")
			f.release(work)
			f.clock.advance(2 * ExclusivePassWindow)
			assertState(t, f.ask(1, m("mem", 100*MiB)), "granted")
			assertEq(t, messagesTo(f, "second", "other jobs may now pass"), 1)
		})
	}
}

func TestAllCoreMeasurementYieldsOnLightlyBusyHost(t *testing.T) {
	s := Sample{Available: 12 * GiB, CommitAvailable: 12 * GiB, Busy: 0.5}
	f := memoryFixture(t, "windows", &s)
	head := f.ask(18, measurementRequest(), m("cores", 18))
	assertState(t, head, "waiting")
	assertContains(t, head["reason"], "17.5 of 18 cores free")
	work := f.ask(3)
	assertState(t, work, "waiting")
	assertContains(t, work["expected_note"], "host conditions")
	f.clock.advance(StuckAfter)
	f.c.Tick()
	assertEq(t, f.poll(work), "granted")
	f.release(work)
	f.clock.advance(2 * ExclusivePassWindow)
	tiny := f.ask(1, m("mem", 100*MiB))
	assertState(t, tiny, "granted")
	f.setBusy(0)
	f.release(tiny)
	assertEq(t, f.poll(head), "granted")
}

func TestReadyExclusivePassesStuckOrdinaryRequest(t *testing.T) {
	for _, tt := range []struct {
		name    string
		request map[string]any
	}{
		{"measurement", measurementRequest()},
		{"plain", m("mem", 4*GiB, "exclusive", true)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := Sample{Available: 10*GiB + 768*MiB, CommitAvailable: 12 * GiB}
			f := memoryFixture(t, "windows", &s)
			head := f.ask(3, m("mem", 9*GiB))
			ready := f.ask(8, tt.request)
			assertState(t, head, "waiting")
			assertState(t, ready, "waiting")
			f.clock.advance(StuckAfter)
			f.c.Tick()
			assertEq(t, f.poll(ready), "granted")
			assertEq(t, f.poll(head), "waiting")
			assertState(t, f.ask(3), "waiting")
		})
	}
}

func TestYieldingMeasurementLetsLaterArrivalsPassUntilHostRecovers(t *testing.T) {
	for _, tt := range []struct {
		name   string
		sample Sample
	}{
		{"RAM", Sample{Available: 9*GiB + GiB/2, CommitAvailable: 12 * GiB}},
		{"commit", Sample{Available: 12 * GiB, CommitAvailable: 9*GiB + GiB/2}},
		{"CPU", Sample{Available: 12 * GiB, CommitAvailable: 12 * GiB, Busy: 3}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := memoryFixture(t, "windows", &tt.sample)
			f.c.footprint = func(int) int64 { return 128 * MiB }
			head := f.ask(8, measurementRequest())
			f.clock.advance(2 * ExclusivePassWindow)
			first := f.ask(3)
			assertState(t, first, "granted")
			f.clock.advance(2)
			f.clock.advanceMono(2)
			f.c.Tick()
			assertEq(t, f.check(m("cores", 3, "mem", GiB)), true)
			later := f.ask(3)
			assertState(t, later, "granted")
			assertEq(t, f.poll(first), "granted")
			assertEq(t, f.poll(head), "waiting")
			assertEq(t, messagesTo(f, "a", "other jobs may now pass"), 1)
			// Still short on RAM, but ending the passing jobs would now
			// return enough measured memory. Stop letting new jobs through.
			tt.sample = Sample{Available: 10*GiB + 448*MiB, CommitAvailable: 12 * GiB}
			f.setBusy(0)
			f.c.Tick()
			assertState(t, f.ask(3), "waiting")
			f.release(first)
			assertEq(t, f.poll(head), "waiting")
			tt.sample.Available = 12 * GiB
			f.c.Tick()
			f.release(later)
			assertEq(t, f.poll(head), "granted")
		})
	}
}

func TestYieldingMeasurementDrainsRotatingOneCoreJobsAfterRecovery(t *testing.T) {
	s := Sample{Available: 12 * GiB, CommitAvailable: 12 * GiB, Busy: 3}
	f := memoryFixture(t, "windows", &s)
	f.c.alive = func(int) bool { return true }
	f.c.processStart = func(int) string { return "live" }
	f.c.footprint = func(int) int64 { return 0 }
	f.c.realTrees, f.c.jobTelemetry = false, false
	f.c.treePIDs = func(pid int) []int { return []int{pid} }
	f.c.cpuSeconds = func(int) (float64, bool) { return f.clock.monotonic(), true }
	advance := func(ticks int) {
		for range ticks {
			f.clock.advance(2)
			f.clock.advanceMono(2)
			f.c.Tick()
		}
	}
	head := f.ask(8, measurementRequest())
	assertState(t, head, "waiting")
	f.clock.advance(ExclusivePassWindow + 1)
	next := func(pid int) reply { return f.ask(1, m("pid", pid, "mem", 100*MiB)) }
	jobs := []reply{next(7001), next(7002), next(7003)}
	s.Busy = 6 // three outside cores plus three leased cores
	for i := range jobs {
		assertState(t, jobs[i], "granted")
		advance(5)
		f.release(jobs[i])
		jobs[i] = next(7101 + i)
		assertState(t, jobs[i], "granted")
	}
	s.Busy = 3 // only the one-core jobs remain
	advance(12)
	f.release(jobs[0])
	replacement := next(7201)
	assertState(t, replacement, "waiting")
	assertEq(t, f.poll(head), "waiting")
	f.release(jobs[1])
	f.release(jobs[2])
	s.Busy = 0
	advance(5)
	assertEq(t, f.poll(head), "granted")
	assertEq(t, f.poll(replacement), "waiting")
}

func TestBlockedMeasurementDoesNotCountTimeBehindHolder(t *testing.T) {
	s := Sample{Available: 9*GiB + GiB/2, CommitAvailable: 12 * GiB}
	f := memoryFixture(t, "windows", &s)
	holder := f.ask(1)
	head := f.ask(8, measurementRequest())
	f.clock.advance(ExclusivePassWindow + 1)
	one := f.ask(3)
	two := f.ask(1, m("mem", 100*MiB))
	f.release(holder)
	assertEq(t, f.poll(one), "waiting")
	assertEq(t, f.poll(two), "waiting")
	f.clock.advance(StuckAfter)
	f.c.Tick()
	assertEq(t, f.poll(head), "waiting")
	assertEq(t, f.poll(one), "granted")
	assertEq(t, f.poll(two), "granted")
}

func TestBlockedMeasurementDoesNotBypassPressureForFollowers(t *testing.T) {
	s := Sample{Available: 12 * GiB, Pressure: &HostPressure{Memory: &PSI{Some10: 30, someTotal: ptr(uint64(1))}, IO: &PSI{}}}
	f := memoryFixture(t, "linux", &s)
	head := f.ask(8, measurementRequest())
	f.clock.advance(ExclusivePassWindow + 1)
	assertState(t, f.ask(3), "waiting")
	assertState(t, f.ask(1, m("mem", 100*MiB)), "granted")
	assertEq(t, f.poll(head), "waiting")
}

func TestExclusiveMemoryQuietHostCapBoundary(t *testing.T) {
	s := Sample{Available: 10593464320, Pressure: &HostPressure{Memory: &PSI{someTotal: ptr(uint64(1))}, IO: &PSI{}}}
	f := memoryFixture(t, "linux", &s)
	f.c.config.ExclusiveMemoryReserveMiB = 512
	probe := measurementRequest()
	assertEq(t, f.check(probe), true)
	probe["mem"] = 10 * GiB
	assertEq(t, f.check(probe), false)
}

func TestExclusiveMemoryIdleAndLoaded(t *testing.T) {
	// Replay the last quiet pre-run sample from a 16 GB Linux host.
	s := Sample{Available: 10414731264, Busy: 0.02, Pressure: &HostPressure{
		Memory: &PSI{Some10: 0.49, Full10: 0.49, someTotal: ptr(uint64(1400000000))}, IO: &PSI{Full10: 1.53}}}
	f := memoryFixture(t, "linux", &s)
	probe := measurementRequest()
	probe["op"], probe["explain"] = "check", true
	r := f.c.Handle(probe)
	assertEq(t, r["ok"], any(false))
	assertEq(t, r["expected_start"], nil)
	assertContains(t, r["reason"].(string), "MiB more available RAM")
	t.Logf("automatic measurement reserve: %s", r["reason"])

	path := filepath.Join(f.dir, "config.toml")
	if err := os.WriteFile(path, []byte("exclusive_memory_reserve_mib = 512\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.c.configFile = path
	f.c.reloadConfig()
	for _, exclusive := range []bool{false, true} {
		shared := f.c.Handle(m("op", "check", "cores", 8, "mem", 9*GiB, "exclusive", exclusive))
		assertEq(t, shared["ok"], any(false))
		assertContains(t, shared["reason"].(string), "1945 MiB reserve")
	}
	r = f.c.Handle(probe)
	assertEq(t, r["ok"], any(true), r)
	assertEq(t, r["starts_now"], any(true))
	t.Logf("idle: %s", rulesOf(t, r)["memory"].Detail)
	assertContains(t, rulesOf(t, r)["memory"].Detail, "615 MiB reserve")
	holder := f.ask(8, measurementRequest())
	assertState(t, holder, "granted")
	assertEq(t, holder["exclusive_memory"], any(true))
	f.c.hooks.exclusiveIdle = func(*Lease, string, float64) (bool, bool) { return true, true }
	s.Available = 14 * GiB
	f.clock.advanceMono(2)
	f.c.Tick()
	small := f.ask(1, m("mem", 16*MiB))
	assertState(t, small, "waiting")
	f.clock.advance(ExclusiveMaxHold + 1)
	f.c.capExclusive(f.clock.now())
	assertError(t, f.c.Handle(m("op", "demote", "id", holder["id"])))
	assertEq(t, f.poll(small), "waiting")
	f.release(holder)
	assertEq(t, f.poll(small), "granted")
	r = f.c.Handle(probe)
	assertEq(t, r["ok"], any(false))
	assertContains(t, r["reason"].(string), "other lease")
	t.Logf("with holder: %s", r["reason"])
	f.release(small)

	s.Available = 5133316096
	s.Pressure.Memory = &PSI{Some10: 41.89, Full10: 41.85, someTotal: ptr(uint64(1400837800))}
	f.clock.advanceMono(2)
	f.c.Tick()
	r = f.c.Handle(probe)
	assertEq(t, r["ok"], any(false))
	assertEq(t, r["expected_start"], nil)
	rules := rulesOf(t, r)
	assertEq(t, rules["memory"].OK || rules["pressure"].OK, false)
	t.Logf("loaded even without a registered holder: %s; %s", r["reason"], rules["memory"].Detail)
}

func TestExclusiveMemoryNeedsFreshQuietSamples(t *testing.T) {
	mem, ok := parsePSI([]byte("some avg10=0.01 avg60=2 avg300=30 total=1900000000\nfull avg10=0.01 avg60=2 avg300=30 total=1800000000"))
	if !ok {
		t.Fatal("invalid pressure fixture")
	}
	s := Sample{Available: 12 * GiB, Pressure: &HostPressure{Memory: mem, IO: &PSI{}}}
	f := memoryFixture(t, "linux", &s)
	assertEq(t, f.check(measurementRequest()), true)
	f.clock.advanceMono(10)
	assertEq(t, f.check(measurementRequest()), false)
	f.c.Tick()
	assertEq(t, f.check(measurementRequest()), false) // previous sample too old
	s.Pressure.Memory.someTotal = ptr(uint64(1900400000))
	f.clock.advanceMono(2)
	f.c.Tick()
	req := f.ask(8, measurementRequest())
	assertState(t, req, "waiting")
	assertContains(t, req["reason"].(string), "recent 20.0%")
	for _, change := range []func(){
		func() { s.Pressure.IO.Full10 = 30 },
		func() { s.Pressure.IO.Full10 = 0; s.Busy = 5 },
		func() { s.Busy = 0; s.VMs = []VM{{PID: 9999, Mem: GiB}} },
		func() { s.VMs = nil; s.Pressure.Memory.Some10 = 40 },
		func() { s.Pressure.Memory.Some10 = 0; s.Available = 9 * GiB },
	} {
		change()
		f.clock.advanceMono(2)
		f.c.Tick()
		assertEq(t, f.poll(req), "waiting")
	}
	s.Available = 12 * GiB
	f.clock.advanceMono(2)
	f.c.Tick()
	assertEq(t, f.poll(req), "granted")
}

func TestExclusiveMemoryRequiresHardCapsAndCommit(t *testing.T) {
	s := Sample{Available: 12 * GiB, CommitAvailable: 10 * GiB}
	f := memoryFixture(t, "windows", &s)
	f.c.config.ExclusiveMemoryReserveMiB = 512
	probe := measurementRequest()
	probe["op"], probe["scoped"] = "check", false
	r := f.c.Handle(probe)
	assertEq(t, r["ok"], any(false))
	assertContains(t, r["reason"].(string), "512 MiB more commit headroom")
	s.CommitAvailable = 12 * GiB
	f.c.Tick()
	assertEq(t, f.check(probe), true)
	s.Available = 5 * GiB
	f.c.Tick()
	assertEq(t, f.check(probe), false)
	useGOOS(t, "darwin")
	assertError(t, f.c.Handle(probe))
	useGOOS(t, "linux")
	assertError(t, f.c.Handle(probe))
	for _, bad := range []map[string]any{m("peak", GiB), m("running", true), m("reserve", true), m("exclusive", false), m("expect", 7200)} {
		assertError(t, f.ask(8, measurementRequest(), bad))
	}
}

func TestExclusiveMemoryCLI(t *testing.T) {
	captureOutput(t)
	calls := fakeCall(t, func(req map[string]any) map[string]any {
		return m("ok", true, "exclusive_memory", true)
	})
	if run([]string{"check", "--cores=8", "--mem=9G", "--exclusive-memory"}) != 0 {
		t.Fatal("check failed")
	}
	req := (*calls)[0]
	assertEq(t, req["exclusive"], any(true))
	assertEq(t, req["exclusive_memory"], any(true))
	for _, extra := range []string{"", "--mem=9G --peak=3G", "--mem=9G --io", "--mem=9G --cores=1:8"} {
		assertEq(t, run(append([]string{"check", "--exclusive-memory"}, strings.Fields(extra)...)), 2)
	}
	assertEq(t, len(*calls), 1)
	fakeCall(t, func(map[string]any) map[string]any { return m("ok", true) })
	if run([]string{"check", "--cores=8", "--mem=9G", "--exclusive-memory"}) == 0 {
		t.Fatal("older service silently accepted a regular exclusive request")
	}
}

func TestExclusiveMemoryDetachedLaunch(t *testing.T) {
	useGOOS(t, "linux")
	captureOutput(t)
	runs := fakeDetach(t, nil)
	code := run([]string{"run", "--label=measure", "--cores=8", "--mem=9G", "--exclusive-memory", "--detach", "--unit=bench", "--", "true"})
	if code != 0 || len(*runs) != 1 || !contains((*runs)[0], "--exclusive-memory") ||
		!contains((*runs)[0], "MemoryMax=9663676416") || !contains((*runs)[0], "MemorySwapMax=0") {
		t.Fatalf("detached measurement: exit %d, runs %v", code, *runs)
	}
}
