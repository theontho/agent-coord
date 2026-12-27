package main

// Sampled peaks survive a service restart (#41), and the service's
// coalesced state writes (#25).

import (
	"bytes"
	"encoding/json"
	"os"
	"sync/atomic"
	"testing"
)

// peakFix drives a lease's measured memory, scope peak, CPU, disk and
// cgroup counters across coordinator restarts on one state file.
type peakFix struct {
	*fixture
	use   int64
	scope *int64
	cpu   float64
	free  int64
	kills int64
	on    bool
}

func newPeakFix(t *testing.T) *peakFix {
	f := &peakFix{fixture: newFixture(t), free: 200 * GiB, on: true}
	f.clock.freeze(1e6)
	f.clock.freezeMono(1e6)
	f.c = f.start()
	return f
}

// start builds a coordinator on the fixture's state file (a service start).
func (f *peakFix) start() *Coordinator {
	c := f.make(Options{
		Footprint:   func(int) int64 { return f.use },
		CPUSeconds:  func(int) (float64, bool) { return f.cpu, true },
		ScopeMemory: func(int) (int64, *int64, bool) { return f.use, f.scope, f.scope != nil },
		DiskFree:    func(string) int64 { return f.free },
		LeaseCgroups: func(int, bool) map[string]bool {
			return map[string]bool{"/s": true}
		},
		CgroupStats: func(string) map[string]int64 {
			return map[string]int64{"usage_usec": int64(f.cpu * 1e6), "oom_kill": f.kills}
		},
		JobTelemetry: &f.on,
	})
	c.mountOf = func(p string) string { return p }
	return c
}

func (f *peakFix) tick(use int64, cpuDelta float64) {
	f.use = use
	f.cpu += cpuDelta
	f.clock.advance(Tick)
	f.clock.advanceMono(Tick)
	f.c.Tick()
}

func (f *peakFix) ended() map[string]any {
	for _, e := range f.history() {
		if e["event"] == "ended" {
			return e
		}
	}
	f.t.Fatal("no ended event")
	return nil
}

func TestPeaksSurviveAServiceRestart(t *testing.T) {
	t.Parallel()
	f := newPeakFix(t)
	r := f.ask(4, m("mem", gib(8), "disk", m("/w", gib(50))))
	assertEq(t, f.poll(r), "granted")
	f.tick(GiB, 0)
	for _, use := range []int64{3 * GiB, 5 * GiB, 4 * GiB} {
		f.tick(use, 3*Tick)
	}
	f.free -= 30 * GiB
	f.kills = 1
	f.tick(4*GiB, 3*Tick)
	before := f.c.peaks(f.lease(r).ID)
	cores := before["cores_peak"].(float64)
	if cores <= 0 {
		t.Fatal(before)
	}
	f.c.Flush() // a service stop (skill-dump update)
	f.kills = 0 // the job's scope came back without the count
	f.free += 30 * GiB
	f.c = f.start()
	f.tick(3*GiB, 0)
	f.tick(3*GiB, 0)
	f.release(r)
	e := f.ended()
	assertEq(t, e["mem_peak"].(float64), gib(5))
	assertEq(t, e["cores_peak"].(float64), cores)
	assertEq(t, e["oom_kill"].(float64), 1.0)
	assertEq(t, e["disk_peak"].(map[string]any)["/w"].(float64), gib(30))
	// Ended leases leave nothing behind in the state.
	data, _ := os.ReadFile(f.state)
	if bytes.Contains(data, []byte(`"peaks"`)) {
		t.Fatal(string(data))
	}
}

func TestPeaksAreSavedWithTheStateWhileALeaseRuns(t *testing.T) {
	t.Parallel()
	f := newPeakFix(t)
	r := f.ask(1)
	f.tick(6*GiB, 0)
	f.tick(2*GiB, 0)
	for i := 0; i < int(PeakSaveEvery/Tick)+1; i++ {
		f.tick(2*GiB, 0)
	}
	// No Flush: a crash keeps what the last save had.
	var saved State
	data, _ := os.ReadFile(f.state)
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	p := saved.Peaks[f.lease(r).ID]
	if p == nil || p.Mem != 6*GiB {
		t.Fatalf("%s", data)
	}
}

func TestARestoredLeaseWithoutASavedPeakTakesItsScopePeak(t *testing.T) {
	t.Parallel()
	f := newPeakFix(t)
	r := f.ask(1, m("mem", gib(8)))
	f.tick(2*GiB, 0)
	f.c.Flush()
	// A state file from before peaks were saved.
	var raw map[string]any
	data, _ := os.ReadFile(f.state)
	_ = json.Unmarshal(data, &raw)
	delete(raw, "peaks")
	data, _ = json.Marshal(raw)
	_ = os.WriteFile(f.state, data, 0o600)
	f.scope = ptr(7 * GiB) // the kernel kept the scope's memory.peak
	f.c = f.start()
	f.tick(2*GiB, 0)
	f.scope = ptr(9 * GiB) // only the first sample after the restart seeds
	f.tick(2*GiB, 0)
	f.release(r)
	e := f.ended()
	assertEq(t, e["mem_peak"].(float64), gib(7))
	assertEq(t, e["mem_peak_scope"].(float64), gib(9))
}

func TestOlderStateFilesLoadAndOlderReadersIgnorePeaks(t *testing.T) {
	t.Parallel()
	f := newPeakFix(t)
	r := f.ask(1)
	f.tick(3*GiB, 0)
	f.c.Flush()
	data, _ := os.ReadFile(f.state)
	// An older reader decodes the fields it knows and skips "peaks".
	var older struct {
		Leases []map[string]any `json:"leases"`
		Next   int              `json:"next"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&older); err != nil || len(older.Leases) != 1 || older.Next != 2 {
		t.Fatalf("%v %s", err, data)
	}
	if _, has := older.Leases[0]["peaks"]; has {
		t.Fatal("peaks inside a lease")
	}
	assertEq(t, f.lease(r).ID, str(older.Leases[0]["id"]))
}

// -- coalesced writes (#25)

func countWrites(f func()) int64 {
	before := stateWrites.Load()
	f()
	return stateWrites.Load() - before
}

func TestServiceWritesMutatingRequestsBeforeReplyingAndCoalescesTheRest(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.c.coalesce = true
	r := f.ask(1)
	data, _ := os.ReadFile(f.state)
	if !bytes.Contains(data, []byte(str(r["id"]))) {
		t.Fatalf("acquire replied before its write: %s", data)
	}
	waiting := f.ask(8, m("agent", "b"))
	assertEq(t, state(waiting), "waiting")
	// Polls and status change only what may wait (here the reason, after
	// the capacity shrank): no write per request.
	f.c.capacity = func() (float64, int64) { return 6, 16 * GiB }
	n := countWrites(func() {
		for range 20 {
			f.poll(waiting)
			f.c.Handle(m("op", "status"))
		}
	})
	assertEq(t, n, int64(0))
	if !f.c.dirty {
		t.Fatal("not marked dirty")
	}
	assertEq(t, countWrites(f.c.flushState), int64(1))
	assertEq(t, countWrites(f.c.flushState), int64(0)) // nothing new
	// A lock grant is on disk before its reply.
	assertEq(t, countWrites(func() { f.c.Handle(m("op", "lock", "agent", "a", "name", "gpu")) }), int64(1))
	data, _ = os.ReadFile(f.state)
	if !bytes.Contains(data, []byte(`"gpu"`)) {
		t.Fatalf("%s", data)
	}
}

func TestAGrantByTheTickIsWrittenBeforeTheNextReply(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.c.coalesce = true
	first := f.ask(8)
	second := f.ask(8, m("agent", "b"))
	assertEq(t, state(second), "waiting")
	f.lease(first).PID = 999_999_999 // its holder died: the tick prunes it
	f.c.Tick()                       // and admits second, only marking the state dirty
	if !f.c.mustFlush {
		t.Fatal("grant not marked")
	}
	assertEq(t, f.poll(second), "granted") // a read-only op, yet it waits for the write
	var saved State
	data, _ := os.ReadFile(f.state)
	_ = json.Unmarshal(data, &saved)
	if len(saved.Leases) != 1 || saved.Leases[0].ID != str(second["id"]) {
		t.Fatalf("%s", data)
	}
}

func TestStateWriterWritesTheNewestStagedStateOnce(t *testing.T) {
	t.Parallel()
	var w stateWriter
	var writes []string
	write := func(b []byte) bool { writes = append(writes, string(b)); return true }
	a, b, c := w.offer([]byte("1")), w.offer([]byte("2")), w.offer([]byte("3"))
	w.flush(a, write) // waited behind the others: writes the newest
	w.flush(b, write)
	w.flush(c, write)
	w.flush(0, write)
	if len(writes) != 1 || writes[0] != "3" {
		t.Fatal(writes)
	}
	// A failed write is retried by the next flush.
	fail := func([]byte) bool { return false }
	d := w.offer([]byte("4"))
	w.flush(d, fail)
	w.flush(0, write)
	if len(writes) != 2 || writes[1] != "4" {
		t.Fatal(writes)
	}
}

func TestExitWatchedHoldersAreNotRecheckedOnEveryPrune(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freezeMono(1e6)
	var checks atomic.Int64
	f.c.alive = func(int) bool { checks.Add(1); return true }
	f.c.processStart = func(int) string { return "s" }
	f.c.exitWatched = map[int]string{42: "s"}
	for range 5 {
		if !f.c.holderAlive(42, "s") {
			t.Fatal("dead")
		}
	}
	assertEq(t, checks.Load(), int64(1))
	f.c.exitGen.Add(1) // an exit was reported: check again
	f.c.holderAlive(42, "s")
	assertEq(t, checks.Load(), int64(2))
	f.clock.advanceMono(LivenessReuse) // and at least this often
	f.c.holderAlive(42, "s")
	assertEq(t, checks.Load(), int64(3))
	f.c.holderAlive(7, "") // not watched: every time
	f.c.holderAlive(7, "")
	assertEq(t, checks.Load(), int64(5))
}

func TestCountedSlotsAreWrittenBeforeReplyAndTheirHoldersUseTheLivenessCache(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1000)
	f.clock.freezeMono(1e6)
	counted(f, "cb", 2)
	f.c.coalesce = true
	dead := map[int]bool{}
	var checks atomic.Int64
	f.c.alive = func(pid int) bool { checks.Add(1); return !dead[pid] }
	f.c.processStart = func(int) string { return "" }
	f.c.exitWatched = map[int]string{41: "", 42: ""}
	lock := func(agent string, pid int) reply {
		return f.c.Handle(m("op", "lock", "agent", agent, "name", "cb", "pid", float64(pid)))
	}
	lock("a", 41)
	assertEq(t, countWrites(func() { lock("b", 42) }), int64(1)) // a slot grant: on disk before the reply
	var saved State
	data, _ := os.ReadFile(f.state)
	_ = json.Unmarshal(data, &saved)
	if len(saved.LockSlots["cb"]) != 1 || saved.LockSlots["cb"][0].Agent != "b" {
		t.Fatalf("%s", data)
	}
	// Watched slot holders are not re-read on every request.
	before := checks.Load()
	for range 5 {
		f.c.Handle(m("op", "status"))
	}
	assertEq(t, checks.Load(), before)
	// An exit notification: the dead slot holder is pruned at once.
	dead[42] = true
	f.c.exitGen.Add(1)
	f.c.Handle(m("op", "status"))
	if len(f.c.State.LockSlots["cb"]) != 0 || f.c.State.Locks["cb"].Agent != "a" {
		t.Fatalf("%v %v", f.c.State.LockSlots, f.c.State.Locks)
	}
}
