package main

import (
	"strings"
	"testing"
)

// runAgainst runs `agent-coord run ARGS -- true` against fixture f's
// coordinator, the command exiting with codes in turn; it returns the exit
// code, the requests sent and the --mem each attempt ran at.
func runAgainst(t *testing.T, f *fixture, codes []int, kill func(id string), args ...string) (int, []map[string]any, []int64) {
	t.Helper()
	setConst(t, &RuntimeDir, t.TempDir())
	setConst(t, &DarwinCaps, false)
	var mems []int64
	calls := fakeCall(t, func(req map[string]any) map[string]any {
		r := f.c.Handle(req)
		if req["op"] == "acquire" && kill != nil {
			kill(str(r["id"]))
		}
		return r
	})
	old := spawnFn
	spawnFn = func(cmd []string, cores float64, mem int64, e []string, _ SpawnOptions) (child, func(), error) {
		mems = append(mems, mem)
		return fakeChild{codes[len(mems)-1]}, nil, nil
	}
	t.Cleanup(func() { spawnFn = old })
	captureOutput(t)
	argv := append([]string{"--as", "a", "run", "--cores=1", "--mem=2G", "--label=oomy"}, args...)
	return run(append(argv, "--", "true")), *calls, mems
}

// linuxKill makes lease id's scope report an oom_kill (memory.events).
func linuxKill(f *fixture, ids ...string) func(string) {
	killed := map[string]bool{}
	for _, id := range ids {
		killed[id] = true
	}
	f.c.cgroupStats = func(group string) map[string]int64 {
		if killed[group] {
			return map[string]int64{"oom_kill": 1}
		}
		return map[string]int64{}
	}
	return func(id string) { f.c.telGroups[id] = map[string]bool{id: true} }
}

func ops(calls []map[string]any, op string) []map[string]any {
	var out []map[string]any
	for _, c := range calls {
		if c["op"] == op {
			out = append(out, c)
		}
	}
	return out
}

func TestOOMRetryRunsOnceMoreAtALargerMemAfterALinuxMemoryKill(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	code, calls, mems := runAgainst(t, f, []int{-9, 0}, linuxKill(f, "L1"), "--oom-retry", "--notify-on-fail=boss")
	if code != 0 || len(mems) != 2 {
		t.Fatalf("exit %d, attempts %v", code, mems)
	}
	// 2G killed: the bump (2.4G, x 2.3 for a first sample) is over 1.5 x 2G.
	if mems[1] < 3*GiB {
		t.Fatalf("retried at %s", human(float64(mems[1])))
	}
	acquires := ops(calls, "acquire")
	if acquires[1]["attempt"] != 2 || acquires[1]["retry_of"] != "L1" || acquires[1]["mem_from"] != 2*GiB {
		t.Fatalf("retry request %v", acquires[1])
	}
	sends := ops(calls, "send")
	if len(sends) != 1 || !strings.Contains(str(sends[0]["text"]), "RETRYING: oomy (L1 killed for memory") {
		t.Fatalf("notices %v", sends)
	}
	var retried map[string]any
	for _, e := range f.history() {
		if e["event"] == "retried" {
			retried = e
		}
	}
	if second := ops(calls, "release")[1]["id"]; retried == nil || retried["id"] != second || retried["attempt"] != 2.0 || retried["retry_of"] != "L1" ||
		retried["mem_from"] != float64(2*GiB) {
		t.Fatalf("retried event %v", retried)
	}
	if f.c.State.Leases != nil && len(f.c.State.Leases) > 0 {
		t.Fatalf("leases left %v", f.c.State.Leases)
	}
}

func TestOOMRetryIsOptInAndNeverAfterOtherFailures(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	if code, _, mems := runAgainst(t, f, []int{-9, 0}, linuxKill(f, "L1")); code != 137 || len(mems) != 1 {
		t.Fatalf("without --oom-retry: exit %d, attempts %d", code, len(mems))
	}
	if code, _, mems := runAgainst(t, f, []int{1, 0}, nil, "--oom-retry"); code != 1 || len(mems) != 1 {
		t.Fatalf("exit 1: exit %d, attempts %d", code, len(mems))
	}
	// Killed by hand (SIGKILL well below --mem, no oom_kill): not memory.
	if code, _, mems := runAgainst(t, f, []int{-9, 0}, nil, "--oom-retry"); code != 137 || len(mems) != 1 {
		t.Fatalf("plain SIGKILL: exit %d, attempts %d", code, len(mems))
	}
}

func TestOOMRetryCountAndCapacity(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	// --oom-retry=2: up to three attempts, growing each time.
	code, _, mems := runAgainst(t, f, []int{-9, -9, -9}, linuxKill(f, "L1", "L2", "L3"), "--oom-retry=2")
	if code != 137 || len(mems) != 3 || !(mems[0] < mems[1] && mems[1] < mems[2]) {
		t.Fatalf("exit %d, attempts %v", code, mems)
	}
	// Past the lease capacity (16G here): no retry, and one clear message.
	g := newFixture(t)
	g.clock.freeze(1e6)
	setConst(t, &OOMRetryFactor, 9.0)
	code, calls, mems := runAgainst(t, g, []int{-9, 0}, linuxKill(g, "L1"), "--oom-retry", "--notify-on-fail=boss")
	if code != 137 || len(mems) != 1 {
		t.Fatalf("exit %d, attempts %v", code, mems)
	}
	sends := ops(calls, "send")
	if len(sends) != 1 || !strings.Contains(str(sends[0]["text"]), "FAILED") ||
		!strings.Contains(str(sends[0]["text"]), "not retrying: --mem 18.0G would be over the lease capacity (16.0G)") {
		t.Fatalf("notices %v", sends)
	}
}

func TestAMacOSMemoryCapKillIsReportedForARetry(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	r := f.ask(1, m("label", "capped", "mem", float64(2*GiB)))
	f.clock.advance(60)
	out := f.release(r, m("code", 137.0, "signal", 9.0, "why", "memory-cap"))
	if out["memory_kill"] != true || out["mem_capacity"] != 16*GiB {
		t.Fatalf("release %v", out)
	}
	next, why := retryMem(&Args{OOMRetry: 1, Mem: ptr(int64(2 * GiB))}, 1, runOutcome{release: out})
	if why != "" || next < 3*GiB || next != max(3*GiB, out["mem_estimate"].(int64)) {
		t.Fatalf("retry at %d (%s), estimate %v", next, why, out["mem_estimate"])
	}
	// A plain failure's release says nothing of memory.
	r = f.ask(1, m("label", "capped", "mem", float64(2*GiB)))
	if out := f.release(r, m("code", 1.0)); out["memory_kill"] != nil {
		t.Fatalf("release %v", out)
	}
}

func TestARetrysJobRecordCarriesItsAttempt(t *testing.T) {
	f := newFixture(t)
	rec := f.c.jobRecord(&Lease{ID: "L9", Label: "x", Attempt: 2}, 1, 0, 1, map[string]any{"code": 0})
	if rec["at"] != 2 {
		t.Fatalf("record %v", rec)
	}
	a, err := parseArgs([]string{"run", "--label", "x", "--oom-retry", "--", "make"})
	if err != nil || a.OOMRetry != 1 || len(a.Command) != 1 || a.Command[0] != "make" {
		t.Fatalf("%+v %v", a, err)
	}
	if a, err = parseArgs([]string{"run", "--label", "x", "--oom-retry=3", "make"}); err != nil || a.OOMRetry != 3 {
		t.Fatalf("%+v %v", a, err)
	}
}

func TestADetachedLinuxRunKeepsItsUnitAliveForARetry(t *testing.T) {
	useGOOS(t, "linux")
	captureOutput(t)
	runs := fakeDetach(t, nil)
	if code := run([]string{"--as", "a", "run", "--cores=1", "--mem=1G", "--label=x", "--oom-retry=2", "--detach",
		"--unit=bench", "--", "true"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	argv := strings.Join((*runs)[0], " ")
	for _, want := range []string{"OOMPolicy=continue", "--oom-retry=2", "--managed-unit=bench"} {
		if !strings.Contains(argv, want) {
			t.Errorf("missing %q in %s", want, argv)
		}
	}
	if strings.Contains(argv, "OOMPolicy=kill") {
		t.Errorf("OOMPolicy=kill kept: %s", argv)
	}
	// Before a retry, the unit's cap is raised.
	*runs = nil
	if err := raiseUnitMemory(&Args{ManagedUnit: "bench"}, 3*GiB); err != nil || len(*runs) != 1 ||
		strings.Join((*runs)[0], " ") != "systemctl --user set-property --runtime bench.service MemoryMax=3221225472" {
		t.Fatalf("%v %v", err, *runs)
	}
}
