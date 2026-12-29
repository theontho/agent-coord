package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParsePSI(t *testing.T) {
	t.Parallel()
	p, ok := parsePSI([]byte("some avg10=12.14 avg60=14.51 avg300=17.90 total=12751767552\n" +
		"full avg10=1.62 avg60=1.26 avg300=1.61 total=1848974308\n"))
	if !ok {
		t.Fatal("not parsed")
	}
	assertEq(t, p.Some10, 12.14)
	assertEq(t, p.Some300, 17.90)
	assertEq(t, p.Full10, 1.62)
	assertEq(t, p.Full60, 1.26)
	// Older kernels have no "full" line for cpu.
	p, ok = parsePSI([]byte("some avg10=0.50 avg60=0.10 avg300=0.00 total=1\n"))
	assertEq(t, ok, true)
	assertEq(t, p.Full10, 0.0)
	for _, bad := range []string{"", "full avg10=1 avg60=1 avg300=1 total=1\n", "some avg10=x total=1\n",
		"some avg10\n", "some avg10=-1\n"} {
		if _, ok := parsePSI([]byte(bad)); ok {
			t.Fatalf("parsed %q", bad)
		}
	}
}

func TestReadHostPressureFromFakeProc(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	saved := slicePressureFn
	defer func() { slicePressureFn = saved }()
	slicePressureFn = func() map[string]map[string]*PSI { return nil }
	if readHostPressure(dir) != nil {
		t.Fatal("pressure without files")
	}
	write("cpu", "some avg10=3.00 avg60=0 avg300=0 total=1\nfull avg10=0.00 avg60=0 avg300=0 total=0\n")
	if readHostPressure(dir) != nil {
		t.Fatal("cpu alone is not enough to act on")
	}
	write("memory", "some avg10=11.00 avg60=0 avg300=0 total=1\nfull avg10=4.00 avg60=0 avg300=0 total=1\n")
	write("io", "some avg10=2.00 avg60=0 avg300=0 total=1\nfull avg10=1.50 avg60=0 avg300=0 total=1\n")
	slicePressureFn = func() map[string]map[string]*PSI {
		return map[string]map[string]*PSI{"agents.slice": cgroupPressure(dir)}
	}
	h := readHostPressure(dir)
	assertEq(t, h.CPU.Some10, 3.0)
	assertEq(t, h.Memory.Some10, 11.0)
	assertEq(t, h.IO.Full10, 1.5)
	assertEq(t, h.Slices["agents.slice"] == nil, true) // no memory.pressure or io.pressure there
	write("memory.pressure", "some avg10=1.00 avg60=0 avg300=0 total=1\nfull avg10=0.5 avg60=0 avg300=0 total=1\n")
	assertEq(t, readHostPressure(dir).Slices["agents.slice"]["memory"].Full10, 0.5)
}

// pfix is a fixture whose measurements carry a settable host pressure,
// a fake freezer and fake process signals.
type pfix struct {
	*fixture
	mem, io  *PSI
	froze    []string
	freezeOK bool
	signals  []string
}

func newPfix(t *testing.T) *pfix {
	f := &pfix{fixture: newFixture(t), mem: &PSI{}, io: &PSI{}, freezeOK: true}
	f.c = f.make(Options{
		Measure: func() Sample {
			var h *HostPressure
			if f.mem != nil || f.io != nil {
				h = &HostPressure{Memory: f.mem, IO: f.io}
			}
			return Sample{Busy: f.busy, Available: f.available, Pressure: h}
		},
		Freeze: func(unit string, freeze bool) bool {
			f.froze = append(f.froze, map[bool]string{true: "freeze ", false: "thaw "}[freeze]+unit)
			return f.freezeOK
		},
		TreePIDs: func(pid int) []int { return []int{pid, 7001, 7002} },
	})
	real := f.c.processStart
	f.c.processStart = func(pid int) string {
		if pid == 7001 || pid == 7002 {
			return "start"
		}
		return real(pid)
	}
	f.c.signalProcess = func(pid int, start string, sig os.Signal, scope string) {
		name := map[bool]string{true: "STOP", false: "CONT"}[sig == sigStop]
		f.signals = append(f.signals, name+" "+itoa(pid))
	}
	f.clock.freeze(1e6)
	f.c.Tick()
	return f
}

func (f *pfix) tick(seconds float64) {
	f.clock.advance(seconds)
	f.c.Tick()
}

func (f *pfix) events(name string) []map[string]any {
	out := []map[string]any{}
	for _, e := range f.history() {
		if e["event"] == name {
			out = append(out, e)
		}
	}
	return out
}

func TestPressureHoldsNewLeasesButNotTinyOnes(t *testing.T) {
	t.Parallel()
	f := newPfix(t)
	f.mem.Some10 = 12
	f.c.Tick()
	big := f.ask(2)
	assertEq(t, f.poll(big), "waiting")
	assertEq(t, f.lease(big).ReasonKind, "mem-pressure")
	assertContains(t, f.lease(big).Reason, "memory pressure (some avg10 12.0%) is above 10%")
	tiny := f.ask(1, m("agent", "b", "mem", gib(0.5)))
	assertEq(t, f.poll(tiny), "granted")

	// Explain names the rule; status shows the readings and the hold.
	rules := rulesOf(t, f.c.Handle(m("op", "why", "id", big["id"])))
	assertEq(t, rules["pressure"].OK, false)
	p := f.status()["pressure"].(map[string]any)
	assertEq(t, p["holding"], "mem-pressure")

	// IO pressure also holds --io leases, however small.
	f.mem.Some10, f.io.Full10 = 0, 25
	f.c.Tick()
	assertEq(t, f.lease(big).ReasonKind, "io-pressure")
	io := f.ask(1, m("agent", "c", "io", true, "mem", gib(0.5)))
	assertEq(t, f.poll(io), "waiting")

	// Pressure falls: both start.
	f.io.Full10 = 3
	f.c.Tick()
	assertEq(t, f.poll(big), "granted")
	assertEq(t, f.poll(io), "granted")
	kinds := map[string]bool{}
	for _, e := range f.events("waiting") {
		kinds[str(e["kind"])] = true
	}
	assertEq(t, kinds["mem-pressure"] && kinds["io-pressure"], true)
}

func TestPressureGateOffOrWithoutPSI(t *testing.T) {
	t.Parallel()
	f := newPfix(t)
	f.mem.Some10 = 50
	f.c.config.Pressure.On = 0
	f.c.Tick()
	assertEq(t, f.poll(f.ask(2)), "granted")
	assertEq(t, f.status()["pressure"].(map[string]any)["on"], false)

	g := newPfix(t)
	g.mem, g.io = nil, nil // no PSI (macOS, Windows, old kernels)
	g.c.Tick()
	assertEq(t, g.poll(g.ask(2)), "granted")
	if g.status()["pressure"] != nil {
		t.Fatal("pressure status without PSI")
	}
}

func TestSustainedPressureFreezesTheNewestLeaseThenThawsIt(t *testing.T) {
	t.Parallel()
	f := newPfix(t)
	old := f.ask(2, m("agent", "old", "scoped", true))
	f.tick(1)
	timing := f.ask(1, m("agent", "bench", "scoped", true, "exclusive_locks", []any{"gpu"}, "locks", []any{"gpu"}))
	f.tick(1)
	newer := f.ask(2, m("agent", "new", "scoped", true))
	for _, r := range []reply{old, timing, newer} {
		assertEq(t, f.poll(r), "granted")
	}

	f.mem.Full10, f.mem.Some10 = 25, 30
	f.tick(2)
	f.tick(20)
	assertEq(t, f.lease(newer).Frozen == nil, true) // not sustained yet
	f.tick(10)
	x := f.lease(newer)
	if x.Frozen == nil {
		t.Fatal("newest lease not frozen")
	}
	assertEq(t, x.FrozenFor, "mem")
	assertStrings(t, f.froze, []string{"freeze " + scopeFor(x)})
	assertEq(t, messagesTo(f.fixture, "new", "is paused"), 1)
	assertEq(t, len(f.events("frozen")), 1)

	// Still severe: one more after another window, never the timing lease.
	f.tick(10)
	assertEq(t, f.lease(old).Frozen == nil, true)
	f.tick(20)
	assertEq(t, f.lease(old).Frozen != nil, true)
	f.tick(60)
	assertEq(t, f.lease(timing).Frozen == nil, true)
	status := f.status()
	assertEq(t, len(status["pressure"].(map[string]any)["paused"].([]string)), 2)
	alerts := status["alerts"].([]*Alert)
	assertEq(t, len(alerts), 1)
	assertEq(t, alerts[0].Kind, alertPressure)

	// Between the limits: nothing changes, and new leases wait for the
	// paused ones to resume first.
	f.mem.Full10, f.mem.Some10 = 5, 8
	f.tick(120)
	assertEq(t, len(f.events("thawed")), 0)
	waiting := f.ask(2, m("agent", "later"))
	assertEq(t, f.poll(waiting), "waiting")
	assertEq(t, f.lease(waiting).ReasonKind, "mem-pressure")
	assertContains(t, f.lease(waiting).Reason, "is paused for memory pressure; it resumes first")

	// Calm: the oldest resumes first, one per window.
	f.mem.Full10, f.mem.Some10 = 0, 1
	f.tick(2)
	f.tick(60)
	assertEq(t, f.lease(old).Frozen == nil, true)
	assertEq(t, f.lease(newer).Frozen != nil, true)
	f.tick(30)
	assertEq(t, f.lease(newer).Frozen != nil, true)
	f.tick(30)
	assertEq(t, f.lease(newer).Frozen == nil, true)
	assertEq(t, messagesTo(f.fixture, "new", "resumed"), 1)
	assertEq(t, len(f.events("thawed")), 2)
	assertEq(t, f.froze[len(f.froze)-1], "thaw "+scopeFor(f.lease(newer)))
	f.tick(2)
	assertEq(t, f.poll(waiting), "granted")
	assertEq(t, len(f.status()["alerts"].([]*Alert)), 0)
}

func TestAPausedLeaseThawsWhenReleasedOrPausingIsTurnedOff(t *testing.T) {
	t.Parallel()
	f := newPfix(t)
	a := f.ask(2, m("agent", "a", "scoped", true))
	b := f.ask(2, m("agent", "b", "scoped", true))
	f.io.Full10 = 50
	f.tick(2)
	f.tick(30)
	f.tick(30)
	assertEq(t, f.lease(a).Frozen != nil && f.lease(b).Frozen != nil, true)
	f.release(b)
	assertEq(t, f.froze[len(f.froze)-1], "thaw "+scopeFor(&Lease{ID: b["id"].(string), PID: os.Getpid()}))
	assertEq(t, messagesTo(f.fixture, "b", "resumed"), 0) // ending: not told
	f.c.config.Pressure.On = 0
	f.tick(2)
	assertEq(t, f.lease(a).Frozen == nil, true)
	assertEq(t, messagesTo(f.fixture, "a", "pressure pausing is off"), 1)
}

func TestUnscopedRunsArePausedBySignalAndOthersNever(t *testing.T) {
	if sigStop == nil {
		t.Skip("no stop signal (Windows): leases are never paused")
	}
	f := newPfix(t)
	held := f.ask(2, m("agent", "h", "running", true)) // a running process: never paused
	run := f.ask(2, m("agent", "r"))                   // run without a scope
	f.mem.Full10 = 40
	f.tick(2)
	f.tick(30)
	x := f.lease(run)
	assertEq(t, x.FrozenHow, "signal")
	assertStrings(t, f.signals, []string{"STOP 7001", "STOP 7002"})
	f.tick(30)
	assertEq(t, f.lease(held).Frozen == nil, true)
	f.mem.Full10 = 0
	f.tick(2)
	f.tick(60)
	assertEq(t, f.lease(run).Frozen == nil, true)
	assertStrings(t, f.signals[2:], []string{"CONT 7001", "CONT 7002"})
}

func TestAFailedFreezeIsUndone(t *testing.T) {
	t.Parallel()
	f := newPfix(t)
	f.freezeOK = false
	r := f.ask(2, m("scoped", true))
	f.mem.Full10 = 40
	f.tick(2)
	f.tick(30)
	assertEq(t, f.lease(r).Frozen == nil, true)
	e := f.events("thawed")
	assertEq(t, len(e), 1)
	assertContains(t, str(e[0]["reason"]), "failed")
}

func TestPausedLeasesSurviveARestart(t *testing.T) {
	t.Parallel()
	f := newPfix(t)
	r := f.ask(2, m("scoped", true))
	f.mem.Full10 = 40
	f.tick(2)
	f.tick(30)
	data, _ := os.ReadFile(f.state)
	if !strings.Contains(string(data), `"frozen_for":"mem"`) {
		t.Fatalf("not saved: %s", data)
	}
	f.c = f.make(Options{Measure: f.c.measure, Freeze: f.c.freeze})
	assertEq(t, f.lease(r).FrozenHow, "unit "+scopeFor(f.lease(r)))
}

func TestAFailedThawIsRetriedAndAlerted(t *testing.T) {
	t.Parallel()
	f := newPfix(t)
	r := f.ask(2, m("scoped", true))
	f.mem.Full10 = 40
	f.tick(2)
	f.tick(30)
	if f.lease(r).Frozen == nil {
		t.Fatal("not paused")
	}
	f.freezeOK = false
	f.mem.Full10 = 0
	f.tick(2)
	for range ThawAlertAfter {
		f.tick(60)
		if f.lease(r).Frozen == nil {
			t.Fatal("counted as resumed although the thaw failed")
		}
	}
	f.tick(2)
	if f.c.findAlert(alertThawFailed, str(r["id"])) < 0 {
		t.Fatalf("no alert after %d failures", f.c.thawFailed[str(r["id"])])
	}
	assertEq(t, len(f.events("thawed")), 0)
	f.freezeOK = true
	f.tick(60)
	assertEq(t, f.lease(r).Frozen == nil, true)
	assertEq(t, len(f.events("thawed")), 1)
	f.tick(2)
	assertEq(t, f.c.findAlert(alertThawFailed, str(r["id"])), -1)
}

func TestAStoppingServiceResumesPausedLeases(t *testing.T) {
	t.Parallel()
	f := newPfix(t)
	r := f.ask(2, m("scoped", true))
	f.mem.Full10 = 40
	f.tick(2)
	f.tick(30)
	f.c.resizeAsync = true
	f.c.thawAll()
	assertEq(t, f.lease(r).Frozen == nil, true)
	assertEq(t, f.froze[len(f.froze)-1], "thaw "+scopeFor(f.lease(r)))
}

func TestPressureAsyncThawHoldsAndSerializesPerUnit(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1000)
	f.c.prevAt.Store(time.Now().UnixNano())
	f.c.resizeAsync = true
	f.c.pressure = &HostPressure{Memory: &PSI{Some10: 50}}
	scope := "agent-coord-L1-100.scope"
	x := &Lease{
		ID: "L1", Agent: "a", Label: "work", Cores: 2, Mem: GiB,
		Granted: ptr(900.0), Slice: "leases.slice", Scope: scope, PID: 100,
	}
	f.c.State.Leases = append(f.c.State.Leases, x)

	freezeEntered := make(chan struct{})
	freezeRelease := make(chan struct{})
	thawEntered := make(chan struct{})
	thawRelease := make(chan struct{})
	var mu sync.Mutex
	var order []string

	f.c.freeze = func(unit string, freeze bool) bool {
		mu.Lock()
		if freeze {
			order = append(order, "freeze-start")
			mu.Unlock()
			close(freezeEntered)
			<-freezeRelease
			mu.Lock()
			order = append(order, "freeze-end")
			mu.Unlock()
			return true
		}
		order = append(order, "thaw-start")
		mu.Unlock()
		close(thawEntered)
		<-thawRelease
		mu.Lock()
		order = append(order, "thaw-end")
		mu.Unlock()
		return true
	}

	f.c.mu.Lock()
	f.c.freezeLease(x, "mem", "high mem")
	f.c.mu.Unlock()
	<-freezeEntered

	// Queue thaw while freeze is still running.
	f.c.mu.Lock()
	f.c.thaw(x, "pressure fell")
	// While freeze/thaw are in flight, x.Frozen must remain set so pressureHold still blocks large requests.
	assertEq(t, x.Frozen != nil, true)
	kind, _ := f.c.pressureHold(&Lease{Agent: "b", Cores: 4, Mem: 4 * GiB})
	assertEq(t, kind, "mem-pressure")
	f.c.mu.Unlock()

	select {
	case <-thawEntered:
		t.Fatal("thaw started concurrently before freeze finished")
	case <-time.After(20 * time.Millisecond):
	}

	close(freezeRelease)
	<-thawEntered
	// While thaw is running, x.Frozen is still set.
	f.c.mu.Lock()
	assertEq(t, x.Frozen != nil, true)
	f.c.mu.Unlock()

	close(thawRelease)
	f.c.unitWG.Wait()

	f.c.mu.Lock()
	assertEq(t, x.Frozen == nil, true)
	f.c.mu.Unlock()

	mu.Lock()
	defer mu.Unlock()
	assertStrings(t, order, []string{"freeze-start", "freeze-end", "thaw-start", "thaw-end"})
}
