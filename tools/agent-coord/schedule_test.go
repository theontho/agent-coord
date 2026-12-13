package main

// Run-time predictions for holders (#3) and expected starts (#5).

import (
	"errors"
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

func TestExpectedStartUnknownBehindALockWithoutExpiry(t *testing.T) {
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
