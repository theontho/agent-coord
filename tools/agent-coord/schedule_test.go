package main

// Run-time predictions for holders (#3) and expected starts (#5).

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// statusEntry is a lease's or queued request's entry in status --json.
func statusEntry(t *testing.T, s reply, key, id string) map[string]any {
	t.Helper()
	for _, x := range s[key].([]map[string]any) {
		if x["id"] == id {
			return x
		}
	}
	t.Fatalf("%s has no %s", key, id)
	return nil
}

func TestHolderPredictionIsMeanOfLastTwoRuns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	x := &Lease{ID: "old", Agent: "a", Label: "build", Cores: 1, Mem: GiB}
	for _, run := range []float64{100, 100, 100, 300, 500} {
		f.logEnded(x, m("run", run, "code", 0))
	}
	run, source := f.c.holderPrediction(&Lease{Agent: "a", Label: "build"})
	assertEq(t, run, 400.0)
	assertEq(t, source, "history")
	// Another agent with no runs of its own: any agent's runs of the label.
	run, source = f.c.holderPrediction(&Lease{Agent: "b", Label: "build"})
	assertEq(t, run, 400.0)
	assertEq(t, source, "history")
	// An explicit --expect is taken at face value.
	run, source = f.c.holderPrediction(&Lease{Agent: "a", Label: "build", Expect: 50, ExpectSource: "explicit"})
	assertEq(t, run, 50.0)
	assertEq(t, source, "explicit")
	// A new label: the median of every label's runs.
	run, source = f.c.holderPrediction(&Lease{Agent: "a", Label: "new"})
	assertEq(t, run, 100.0)
	assertEq(t, source, "all-labels")
	// No history at all.
	g := newFixture(t)
	run, source = g.c.holderPrediction(&Lease{Agent: "a", Label: "build"})
	assertEq(t, run, DefaultExpect)
	assertEq(t, source, "default")
}

func TestOverdueHolderIsCorrectedInSteps(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(100000)
	x := &Lease{ID: "L1", Agent: "a", Label: "x", Granted: ptr(100000.0), Expect: 100, ExpectSource: "explicit"}
	assertEq(t, f.c.holderEnd(x, f.c.now()), 100100.0)
	assertEq(t, x.Corrections, 0)
	// Each time the projection is reached it moves out by +1, +15, +30, +60,
	// +120 min (15 x 2^(i-2) min), instead of staying a minute away.
	end := 100100.0
	for i, step := range []float64{60, 900, 1800, 3600, 7200, 14400} {
		f.clock.freeze(end)
		end += step
		assertEq(t, f.c.holderEnd(x, f.c.now()), end, "step", i+1)
		assertEq(t, x.Corrections, i+1)
	}
	// Between steps the projection stays put.
	f.clock.advance(10)
	assertEq(t, f.c.holderEnd(x, f.c.now()), end)
}

func TestCorrectionsRatchetAndResetWithTheLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	old := &Lease{ID: "old", Agent: "a", Label: "suite", Cores: 1, Mem: GiB}
	for _, run := range []float64{100, 100} {
		f.logEnded(old, m("run", run, "code", 0))
	}
	f.clock.freeze(100000)
	r := f.ask(1, m("label", "suite"))
	assertState(t, r, "granted")
	f.clock.advance(200)
	s := statusEntry(t, f.status(), "leases", r["id"].(string))
	assertEq(t, s["prediction_source"], "history")
	assertEq(t, s["predicted_run"], 100.0)
	assertEq(t, s["corrections"], 2)
	assertEq(t, s["predicted_end"], 100000.0+100+60+900)
	// Shorter runs of the label finish meanwhile: the running lease's
	// corrections only rise.
	for _, run := range []float64{10, 10} {
		f.logEnded(old, m("run", run, "code", 0))
	}
	assertEq(t, f.c.holderEnd(f.lease(r), f.c.now()), 100000.0+10+60+900)
	assertEq(t, f.lease(r).Corrections, 2)
	// It ends after 200 s: the next run starts uncorrected and its
	// prediction includes the real (overrun) run time.
	f.release(r, m("code", 0))
	next := f.ask(1, m("label", "suite"))
	s = statusEntry(t, f.status(), "leases", next["id"].(string))
	assertEq(t, s["corrections"], 0)
	assertEq(t, s["predicted_run"], 105.0) // mean of 10 and 200
}

func TestCorrectionsSurviveARestart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(100000)
	r := f.ask(1, m("expect", 100.0))
	f.clock.advance(500)
	f.c.holderEnd(f.lease(r), f.c.now())
	f.c.save()
	again := f.make(Options{})
	for _, x := range again.State.Leases {
		assertEq(t, x.Corrections, 2)
	}
}

// fillWithHolders grants two 4-core holders on the 8-core fixture expected
// to end at 100600 and 101200, then counts them as busy.
func fillWithHolders(f *fixture) (reply, reply) {
	f.clock.freeze(100000)
	h1 := f.ask(4, m("agent", "h1", "expect", 600.0))
	h2 := f.ask(4, m("agent", "h2", "expect", 1200.0))
	f.setBusy(8)
	f.clock.advance(120)
	return h1, h2
}

func expectedStart(t *testing.T, r reply) float64 {
	t.Helper()
	v, ok := r["expected_start"].(float64)
	if !ok {
		t.Fatalf("no expected start in %v", r)
	}
	return v
}

func TestExpectedStartsBehindTwoHolders(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	h1, _ := fillWithHolders(f)
	r1 := f.ask(4, m("agent", "r1", "expect", 300.0))
	r2 := f.ask(4, m("agent", "r2", "expect", 300.0))
	r3 := f.ask(8, m("agent", "r3", "expect", 300.0))
	assertStrings(t, states([]reply{r1, r2, r3}), []string{"waiting", "waiting", "waiting"})
	poll := func(r reply) reply { return f.c.Handle(map[string]any{"op": "poll", "id": r["id"]}) }
	// r1 when h1 ends; r2 when r1 would end (h2 still runs); r3 needs all 8.
	starts := []float64{expectedStart(t, poll(r1)), expectedStart(t, poll(r2)), expectedStart(t, poll(r3))}
	assertEq(t, starts[0], 100600.0)
	assertEq(t, starts[1], 100900.0)
	assertEq(t, starts[2], 101200.0)
	for i := 1; i < len(starts); i++ {
		if starts[i] < starts[i-1] {
			t.Fatalf("expected starts go back: %v", starts)
		}
	}
	p := poll(r2)
	assertEq(t, p["expected_in"], 100900.0-100120)
	assertEq(t, p["expected_source"], "explicit")
	assertEq(t, p["position"], 1)
	// status --json carries the same numbers.
	s := f.status()
	assertEq(t, statusEntry(t, s, "queue", r3["id"].(string))["expected_start"], 101200.0)
	// h1 ends early: r1 starts, and the others move up.
	f.clock.advance(180) // 100300
	f.setBusy(4)
	f.release(h1, m("code", 0))
	assertEq(t, f.poll(r1), "granted")
	assertEq(t, expectedStart(t, poll(r2)), 100600.0)
	assertEq(t, expectedStart(t, poll(r3)), 101200.0)
	// A check for 8 cores would start once r3 is done.
	c := f.c.Handle(map[string]any{"op": "check", "agent": "x", "cores": 8.0, "mem": float64(GiB), "expect": 60.0})
	assertEq(t, c["ok"], false)
	assertEq(t, expectedStart(t, c), 101500.0)
	// One that fits now starts now.
	f.setBusy(0)
	ok := f.c.Handle(map[string]any{"op": "check", "agent": "x", "io": true, "expect": 60.0})
	assertEq(t, ok["ok"], true)
	assertEq(t, ok["expected_in"], 0.0)
}

func TestHostBlockedHeadStaysInFollowerPlan(t *testing.T) {
	for _, tt := range []struct {
		name        string
		request     map[string]any
		measurement bool
	}{
		{"ordinary", m("mem", 9*GiB), false},
		{"plain exclusive", m("mem", 9*GiB, "exclusive", true), false},
		{"measurement", measurementRequest(), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := Sample{Available: 9*GiB + GiB/2, CommitAvailable: 12 * GiB}
			f := memoryFixture(t, "windows", &s)
			head := f.ask(8, tt.request)
			follower := f.ask(3, m("mem", 4*GiB))
			assertState(t, head, "waiting")
			assertState(t, follower, "waiting")
			if tt.measurement {
				assertEq(t, follower["expected_start"], nil)
				assertEq(t, follower["expected_in"], nil)
				assertContains(t, head["expected_note"], "available memory")
				assertEq(t, follower["expected_note"], head["expected_note"])
			} else {
				assertEq(t, expectedStart(t, follower), f.clock.now()+DefaultExpect)
			}
		})
	}
}

func TestPressureBlockedMeasurementPropagatesUnknownStartUntilItYields(t *testing.T) {
	s := Sample{Available: 12 * GiB, Pressure: &HostPressure{
		Memory: &PSI{Some10: 20, someTotal: ptr(uint64(1))}, IO: &PSI{}}}
	f := memoryFixture(t, "linux", &s)
	head := f.ask(8, measurementRequest())
	follower := f.ask(3)
	assertState(t, follower, "waiting")
	assertEq(t, follower["expected_start"], nil)
	assertContains(t, head["expected_note"], "host conditions")
	assertEq(t, follower["expected_note"], head["expected_note"])
	s.Pressure.Memory.Some10 = 0
	s.Available = 9 * GiB
	f.clock.advance(StuckAfter)
	f.clock.advanceMono(2)
	f.c.Tick()
	assertEq(t, f.poll(follower), "granted")
}

func TestExpectedStartUnknownBehindALockWithoutExpiry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(100000)
	f.c.Handle(map[string]any{"op": "lock", "agent": "vm", "name": "windows-vm", "reason": "debugging"})
	r := f.ask(1, m("locks", []any{"windows-vm"}))
	assertState(t, r, "waiting")
	p := f.c.Handle(map[string]any{"op": "poll", "id": r["id"]})
	if p["expected_start"] != nil {
		t.Fatalf("expected no start, got %v", p)
	}
	assertContains(t, p["expected_note"], "lock without expiry")
	// With a TTL it frees when the lock expires.
	f.c.Handle(map[string]any{"op": "unlock", "agent": "vm", "name": "windows-vm"})
	f.c.Handle(map[string]any{"op": "lock", "agent": "vm", "name": "gpu", "reason": "x", "ttl": 900.0})
	g := f.ask(1, m("agent", "b", "locks", []any{"gpu"}))
	assertState(t, g, "waiting")
	p = f.c.Handle(map[string]any{"op": "poll", "id": g["id"]})
	assertEq(t, expectedStart(t, p), 100900.0)
	assertEq(t, p["expected_source"], "lock-expiry")
}

func TestShortestFirstBackfillIsOptIn(t *testing.T) {
	t.Parallel()
	for _, sjbf := range []bool{false, true} {
		f := newFixture(t)
		if sjbf {
			f.c.config.BackfillShortestFirst = 1
		}
		f.clock.freeze(100000)
		f.ask(6, m("agent", "h1", "expect", 3600.0))
		h2 := f.ask(2, m("agent", "h2", "expect", 3600.0))
		f.setBusy(8)
		f.clock.advance(120)
		assertState(t, f.ask(8, m("agent", "head")), "waiting")
		long := f.ask(2, m("agent", "long", "expect", 3000.0))
		short := f.ask(2, m("agent", "short", "expect", 60.0))
		f.setBusy(6)
		f.release(h2, m("code", 0))
		want := []string{"granted", "waiting"}
		if sjbf {
			want = []string{"waiting", "granted"}
		}
		assertStrings(t, []string{f.poll(long), f.poll(short)}, want)
	}
}

func TestBackfillShortestFirstConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	for text, want := range map[string]float64{"backfill_shortest_first = true\n": 1,
		"backfill_shortest_first = 0\n": 0, "backfill_shortest_first = 1\n": 1} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		config := loadConfig(path)
		assertEq(t, config.BackfillShortestFirst, want, text)
		assertEq(t, len(config.Errors), 0, config.Errors)
	}
	if err := os.WriteFile(path, []byte("backfill_shortest_first = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertEq(t, len(loadConfig(path).Errors), 1)
}

func TestExpectedText(t *testing.T) {
	t.Parallel()
	assertEq(t, expectedText(map[string]any{}), "")
	assertEq(t, expectedText(map[string]any{"expected_in": 720.0}), "expected start ~12m (estimate)")
	assertEq(t, expectedText(map[string]any{"expected_in": 7500.0}), "expected start ~2h05m (estimate)")
	assertEq(t, expectedText(map[string]any{"expected_in": nil, "expected_note": "no projected start"}),
		"expected start ? (no projected start)")
	assertEq(t, expectedMoved(600, 700), false)
	assertEq(t, expectedMoved(600, 300), true)
	assertEq(t, expectedMoved(10, 50), false) // within a minute
}

func TestCheckHostsRanksWaitingHostsByExpectedStart(t *testing.T) {
	stdoutBuf, _ := captureOutput(t)
	saved := commandOutput
	defer func() { commandOutput = saved }()
	commandOutput = func(argv []string, _ time.Duration) (string, error) {
		switch argv[len(argv)-2] {
		case "later": // more free cores, but starts later
			return `{"ok":false,"reason":"r","free":{"cores":6,"mem":1},"queue":3,"expected_in":7200}` + "\n",
				errors.New("exit status 1")
		case "soon":
			return `{"ok":false,"reason":"r","free":{"cores":1,"mem":1},"queue":1,"expected_in":120}` + "\n",
				errors.New("exit status 1")
		case "old": // an older agent-coord: no expected start
			return `{"ok":false,"reason":"r","free":{"cores":9,"mem":1},"queue":1}` + "\n", errors.New("exit status 1")
		}
		return "", errors.New("unreachable")
	}
	a, err := parseArgs([]string{"check", "--cores=4", "--mem=8G", "--hosts", "old,later,soon"})
	if err != nil {
		t.Fatal(err)
	}
	if code, err := cmdCheck(a); err != nil || code != 1 {
		t.Fatalf("code %d err %v", code, err)
	}
	lines := strings.Split(strings.TrimSpace(stdoutBuf.String()), "\n")
	order := []string{}
	for _, l := range lines[1:] {
		order = append(order, strings.Fields(l)[0]+" "+strings.Fields(l)[1])
	}
	assertEq(t, strings.Join(order, ","), "soon ~2m,later ~2h00m,old no")
}

// Reservation depth, planning window and resolution (#6).

func TestReservationDepthProtectsTheSecondRequest(t *testing.T) {
	t.Parallel()
	for _, depth := range []float64{1, 3} {
		f := newFixture(t)
		f.c.config.ReservationDepth = depth
		f.clock.freeze(100000)
		f.ask(6, m("agent", "h", "expect", 3600.0))
		f.setBusy(6)
		f.clock.advance(120)
		assertState(t, f.ask(4, m("agent", "head")), "waiting")
		second := f.ask(4, m("agent", "second"))
		assertState(t, second, "waiting")
		// 2 cores free now. Beside the head (4 + 2 of 8 once h ends) it
		// leaves room, but the head and the second request (8 together)
		// would then have to wait for it.
		c := f.ask(2, m("agent", "candidate", "expect", 7200.0))
		if depth == 1 {
			assertState(t, c, "granted")
			continue
		}
		assertState(t, c, "waiting")
		assertContains(t, f.lease(c).BackfillReason, "+"+second["id"].(string)+" projected start (reservation depth 3)")
	}
}

func TestBackfillWindowBoundsProjections(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.config.BackfillWindow = 3600
	f.clock.freeze(100000)
	f.ask(6, m("agent", "h", "expect", 7200.0)) // ends past the window
	f.setBusy(6)
	f.clock.advance(120)
	head := f.ask(4, m("agent", "head"))
	assertState(t, head, "waiting")
	if f.lease(head).ProjectedStart != nil {
		t.Fatalf("projected start %v past the window", *f.lease(head).ProjectedStart)
	}
	p := f.c.Handle(map[string]any{"op": "poll", "id": head["id"]})
	if p["expected_start"] != nil {
		t.Fatalf("expected start past the window: %v", p)
	}
	assertContains(t, p["expected_note"], "planning window")
	// Inside the window both are known.
	f.c.config.BackfillWindow = 86400
	f.c.admit()
	assertEq(t, *f.lease(head).ProjectedStart, 107200.0)
}

func TestBackfillResolutionRoundsProjectedTimesUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.config.BackfillResolution = 60
	f.clock.freeze(100000)
	f.ask(6, m("agent", "h", "expect", 1000.0))
	f.setBusy(6)
	f.clock.advance(120)
	head := f.ask(4, m("agent", "head", "expect", 100.0))
	behind := f.ask(8, m("agent", "behind"))
	assertEq(t, *f.lease(head).ProjectedStart, 101040.0) // 101000 rounded up
	p := f.c.Handle(map[string]any{"op": "poll", "id": behind["id"]})
	assertEq(t, expectedStart(t, p), 101160.0) // 101040 + 100, rounded up
}

func TestSchedulingConfigKeys(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	text := "reservation_depth = 4\nbackfill_window = 7200\nbackfill_resolution = 60\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	config := loadConfig(path)
	assertEq(t, len(config.Errors), 0, config.Errors)
	assertEq(t, config.ReservationDepth, 4.0)
	assertEq(t, config.BackfillWindow, 7200.0)
	assertEq(t, config.BackfillResolution, 60.0)
	defaults := DefaultElasticConfig()
	assertEq(t, defaults.ReservationDepth, 1.0)
	assertEq(t, defaults.BackfillWindow, 86400.0)
	assertEq(t, defaults.BackfillResolution, 0.0)
	if err := os.WriteFile(path, []byte("reservation_depth = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertEq(t, loadConfig(path).ReservationDepth, 1.0)
}

// benchLine is a coordinator with holders running (3 cores each on 64) and
// queued requests waiting behind a blocked head, half of which could pass
// it if the rules allowed.
func benchLine(b *testing.B, holders, queued int, depth float64) *Coordinator {
	b.Helper()
	dir := b.TempDir()
	f := &fixture{dir: dir, state: filepath.Join(dir, "state.json"), available: 64 * GiB, clock: &clock{}}
	f.c = f.make(Options{})
	f.c.config.ReservationDepth = depth
	f.clock.freeze(100000)
	f.c.capacity = func() (float64, int64) { return 64, 256 * GiB }
	for i := 0; i < holders; i++ {
		f.ask(3, m("agent", "h", "label", "hold job", "expect", float64(600+60*i)))
	}
	f.setBusy(float64(3 * holders))
	f.clock.advance(120)
	f.ask(64, m("agent", "head", "label", "head job"))
	for i := 1; i < queued; i++ {
		f.ask(float64(4+i%2*4), m("agent", "q", "label", "queued job", "expect", 3600.0))
	}
	return f.c
}

// BenchmarkAdmitPass is one admission pass (go test -bench AdmitPass -run X).
func BenchmarkAdmitPass(b *testing.B) {
	for _, depth := range []float64{1, 8} {
		for _, queued := range []int{10, 50, 200} {
			b.Run(fmt.Sprintf("holders=20/queued=%d/depth=%g", queued, depth), func(b *testing.B) {
				c := benchLine(b, 20, queued, depth)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					c.mu.Lock()
					c.admit()
					c.mu.Unlock()
				}
			})
		}
	}
}

// BenchmarkPlanLine is the expected starts of a whole line (status).
func BenchmarkPlanLine(b *testing.B) {
	c := benchLine(b, 20, 200, 1)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.planLine(c.State.Queue)
	}
}

func TestAdmitCacheMatchesUncachedProjectedFitAndInvalidatesOnGrant(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(100000)
	f.c.capacity = func() (float64, int64) { return 16, 64 * GiB }
	f.c.config.ReservationDepth = 3

	// Start 2 holders: one overdue, one running with headroom & expect.
	f.ask(6, m("agent", "h1", "label", "old", "expect", 60.0))
	f.ask(6, m("agent", "h2", "label", "run", "expect", 600.0))
	f.setBusy(12)
	f.clock.advance(120) // h1 is now overdue (120 > 60)

	// Queue a blocked head (needs 12 cores), a small quick job that should backfill
	// (short expect), and a long job that must wait behind head.
	head := f.ask(12, m("agent", "head", "label", "big", "expect", 1200.0))
	if head["state"] != "waiting" {
		t.Fatalf("expected head waiting, got %v", head)
	}
	quick := f.ask(2, m("agent", "q1", "label", "quick", "expect", 30.0))
	long := f.ask(3, m("agent", "q2", "label", "long", "expect", 3600.0))

	// Quick job (<= BackfillCores) backfills immediately, invalidating the cache;
	// long job must still be evaluated against the post-grant lease set.
	if quick["state"] != "granted" {
		t.Fatalf("expected quick job granted, got %v", quick)
	}
	if long["state"] != "waiting" {
		t.Fatalf("expected long job waiting behind overdue holder/head, got %v", long)
	}

	// Verify cached vs uncached projectedFit agreement across ending subsets.
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	cache := newAdmitCache()
	probeHead := &Lease{ID: "P", Cores: 10, Mem: 8 * GiB}
	probeReq := &Lease{ID: "R", Cores: 2, Mem: 4 * GiB}
	subsets := [][]*Lease{
		nil,
		{f.c.State.Leases[0]},
		{f.c.State.Leases[1]},
		append([]*Lease{}, f.c.State.Leases...),
	}
	for i, ending := range subsets {
		for _, req := range []*Lease{nil, probeReq} {
			got := f.c.projectedFitCached(probeHead, ending, req, cache)
			want := f.c.projectedFit(probeHead, ending, req)
			if got != want {
				t.Fatalf("subset %d req=%v: cached=%v want=%v", i, req != nil, got, want)
			}
		}
	}
}

// Tiny jobs pass a waiting head freely only for TinyPassWindows windows;
// after that, only where they do not delay it.
func TestTinyJobsStopPassingAnOldHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.ask(7, m("expect", 7200.0))
	head := f.ask(8, m("agent", "b"))
	assertEq(t, f.poll(head), "waiting")
	tiny := m("agent", "c", "expect", 86400.0)
	assertEq(t, f.poll(f.ask(1, tiny)), "granted")
	f.c.State.Leases = f.c.State.Leases[:1] // it ended
	f.setBusy(7)
	f.clock.advance(TinyPassWindows*BackfillPassWindow + 1)
	late := f.ask(1, tiny)
	assertEq(t, f.poll(late), "waiting")
	short := f.ask(1, m("agent", "d", "expect", 60.0)) // ends before the head can start
	assertEq(t, f.poll(short), "granted", f.lease(short).BackfillReason, f.lease(head).ProjectedStart)
}

func TestWaitKindsThresholdAndMerge(t *testing.T) {
	f := newFixture(t)
	req := &Lease{Asked: 100.0}
	if got := f.c.waitKinds(req, 100.02); len(got) != 0 {
		t.Fatalf("expected empty waitKinds below 0.05s, got %v", got)
	}
	if got := f.c.waitKinds(req, 100.1); got["line"] < 0.09 || len(got) != 1 {
		t.Fatalf("expected line >= 0.09s, got %v", got)
	}
	req2 := &Lease{
		Asked:      100.0,
		WaitKinds:  map[string]float64{"cores": 0.03, "mem": 1.5},
		WaitKindAt: &WaitKindAt{Kind: "cores", At: 105.0},
	}
	got := f.c.waitKinds(req2, 105.03)
	if len(got) != 2 || got["cores"] < 0.059 || got["mem"] != 1.5 {
		t.Fatalf("unexpected merged waitKinds: %v", got)
	}
}

func TestWhyKindMatchesWhy(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1000)
	f.c.capacity = func() (float64, int64) { return 8, 16 * GiB }
	f.ask(6, m("agent", "h", "label", "hold"))
	f.setBusy(6)

	req := &Lease{ID: "q1", Agent: "a", Cores: 4, Mem: 2 * GiB, Label: "job"}
	wantKind, wantReason := f.c.why(req)
	if wantKind != "cores" || wantReason == "" {
		t.Fatalf("unexpected baseline why: (%q, %q)", wantKind, wantReason)
	}
	gotKind, gotReason := f.c.whyKind(req, "mem")
	if gotKind != wantKind || gotReason != wantReason {
		t.Fatalf("whyKind mismatch on kind change: got (%q, %q), want (%q, %q)", gotKind, gotReason, wantKind, wantReason)
	}
	sameKind, sameReason := f.c.whyKind(req, "cores")
	if sameKind != "cores" || sameReason != "" {
		t.Fatalf("whyKind on matching prevKind: got (%q, %q), want (\"cores\", \"\")", sameKind, sameReason)
	}
}

func TestStatusVMsEmptyIsJSONArray(t *testing.T) {
	assertVMsJSON := func(label string, status reply) {
		t.Helper()
		raw, err := json.Marshal(status)
		if err != nil {
			t.Fatalf("%s: marshal status: %v", label, err)
		}
		var got struct {
			VMs json.RawMessage `json:"vms"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("%s: unmarshal status: %v", label, err)
		}
		if string(got.VMs) != "[]" {
			t.Fatalf("%s: status vms JSON = %s, want []", label, got.VMs)
		}
	}

	f := newFixture(t)
	assertVMsJSON("no VMs", f.c.Handle(m("op", "status")))

	f.vms = []VM{{PID: os.Getpid(), Name: "vm", Cores: 2, Mem: GiB}}
	f.c.Tick()
	held := f.c.Handle(m("op", "acquire", "agent", "vm", "pid", float64(os.Getpid()),
		"cores", 2.0, "mem", gib(1), "label", "vm", "running", true))
	assertEq(t, held["state"], any("granted"))
	assertVMsJSON("all VMs leased", f.c.Handle(m("op", "status")))
}
