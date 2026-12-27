package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// counted gives name count slots in f's configuration.
func counted(f *fixture, name string, count int) {
	f.c.config.Resources[name] = &ResourceConfig{Count: count}
}

func TestCountedLockTakesSlotsAndKeepsOldShape(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1000)
	counted(f, "cb", 2)
	a := f.c.Handle(lockReq("a", "cb"))
	assertEq(t, a["gen"], any(int64(1)))
	assertEq(t, a["held"], any(1))
	assertEq(t, f.c.Handle(lockReq("b", "cb"))["gen"], any(int64(2)))
	full := f.c.Handle(lockReq("c", "cb"))
	assertEq(t, errText(full), "all 2 cb slots are taken: held by a (a work), b (b work)")
	// The first holder stays in Locks (what older versions read).
	assertEq(t, f.c.State.Locks["cb"].Agent, "a")
	assertEq(t, len(f.c.State.LockSlots["cb"]), 1)
	res := f.status()["resources"].(map[string]any)["cb"].(map[string]any)
	assertEq(t, res["held"], any(2))
	assertEq(t, res["count"], any(2))
	// Unlocking the first moves the next into Locks.
	assertEq(t, f.c.Handle(m("op", "unlock", "agent", "a", "name", "cb"))["gen"], any(int64(1)))
	assertEq(t, f.c.State.Locks["cb"].Agent, "b")
	if _, ok := f.c.State.LockSlots["cb"]; ok {
		t.Fatal("empty slot list kept")
	}
	// Locking again (same --pid, or none) is a new grant of the same slot.
	assertEq(t, f.c.Handle(lockReq("b", "cb"))["gen"], any(int64(3)))
	assertEq(t, len(f.c.plainLocks("cb")), 1)
	// Another --pid takes another slot.
	pid := float64(os.Getpid())
	assertEq(t, f.c.Handle(lockReq("b", "cb", "pid", pid))["gen"], any(int64(4)))
	assertEq(t, len(f.c.plainLocks("cb")), 2)
	ambiguous := f.c.Handle(m("op", "unlock", "agent", "b", "name", "cb"))
	assertContains(t, errText(ambiguous), "b holds 2 cb slots (generation 3 (b), 4 (b)); pass --gen")
	assertContains(t, errText(f.c.Handle(m("op", "unlock", "agent", "b", "name", "cb", "gen", 1.0))),
		"stale generation 1: no cb slot has it")
	assertEq(t, f.c.Handle(m("op", "unlock", "agent", "b", "name", "cb", "gen", 4.0))["gen"], any(int64(4)))
	// Extend picks the caller's only slot; others need --force.
	ext := f.c.Handle(lockReq("b", "cb", "extend", true, "ttl", 60.0))
	assertEq(t, ext["gen"], any(int64(3)))
	assertContains(t, errText(f.c.Handle(m("op", "unlock", "agent", "c", "name", "cb"))), "c holds no cb slot")
	assertEq(t, f.c.Handle(m("op", "unlock", "agent", "c", "name", "cb", "force", true))["gen"], any(int64(3)))
	assertEq(t, len(f.c.coolings("cb")), 1)
	// The slots survive a restart.
	assertEq(t, f.c.Handle(lockReq("a", "cb"))["held"], any(1))
	assertContains(t, errText(f.c.Handle(lockReq("b", "cb", "pid", pid))), "1 cooling (force-unlocked 0 s ago; next free in 15 s)")
	f.c.save()
	c := f.make(Options{})
	c.config.Resources["cb"] = &ResourceConfig{Count: 2}
	assertEq(t, len(c.plainLocks("cb")), 1)
	assertEq(t, len(c.coolings("cb")), 1)
}

func TestCountedSlotsCoolOnTheirOwn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1000)
	counted(f, "api", 3)
	f.c.Handle(lockReq("a", "api", "pid", float64(deadPID(t))))
	f.c.Handle(lockReq("a", "api", "ttl", 5.0))
	f.clock.advance(6)
	f.status()
	assertEq(t, len(f.c.coolings("api")), 2)
	if len(f.c.plainLocks("api")) != 0 {
		t.Fatal("dead and lapsed slots still held")
	}
	assertEq(t, f.c.Handle(lockReq("b", "api"))["locked"], any("api"))
	busy := f.c.Handle(lockReq("c", "api"))
	assertContains(t, errText(busy), "all 3 api slots are taken: held by b (b work); 2 cooling")
	assertEq(t, f.c.activeCooling()["api"] != nil, true)
	f.clock.advance(DefaultLockDelay)
	f.status()
	assertEq(t, len(f.c.State.SlotCooling), 0)
	assertEq(t, f.c.Handle(lockReq("c", "api"))["locked"], any("api"))
}

func TestCountedRunLocksWaitForASlotAndExclusiveForAll(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	counted(f, "cb", 2)
	first := f.ask(1, m("agent", "a", "locks", []any{"cb"}))
	second := f.ask(1, m("agent", "b", "locks", []any{"cb"}))
	assertEq(t, state(first), "granted")
	assertEq(t, state(second), "granted")
	third := f.ask(1, m("agent", "c", "locks", []any{"cb"}))
	assertEq(t, state(third), "waiting")
	kind, reason := f.c.why(f.lease(third))
	assertEq(t, kind, "lock:cb")
	assertContains(t, reason, "all 2 cb slots are taken: held by a's lease L1 (a job), b's lease L2 (b job)")
	rules := f.c.explainRules(f.lease(third))
	assertEq(t, rules[1].OK, false)
	assertEq(t, len(rules[1].Holders), 2)
	f.release(first)
	assertEq(t, f.poll(third), "granted")
	excl := f.ask(1, m("agent", "d", "exclusive_locks", []any{"cb"}))
	assertEq(t, state(excl), "waiting")
	assertContains(t, excl["reason"], "cb needs all 2 slots, 2 taken")
	f.release(second)
	f.release(third)
	assertEq(t, f.poll(excl), "granted")
	// The exclusive holder takes every slot; a phase on a counted lease too.
	assertEq(t, state(f.ask(1, m("agent", "e", "locks", []any{"cb"}))), "waiting")
	held, _ := f.c.slotsInUse("cb")
	assertEq(t, held, 2)
}

func TestCountedPhaseNeedsEverySlot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	counted(f, "cb", 2)
	mine := f.ask(1, m("agent", "a", "locks", []any{"cb"}))
	other := f.ask(1, m("agent", "b", "locks", []any{"cb"}))
	phase := f.c.Handle(m("op", "phase", "agent", "a", "id", mine["id"], "name", "cb"))
	assertContains(t, errText(phase), "cb needs all 2 slots, 1 taken")
	f.release(other)
	phase = f.c.Handle(m("op", "phase", "agent", "a", "id", mine["id"], "name", "cb"))
	assertEq(t, phase["locked"], any("cb"))
	assertContains(t, errText(f.c.Handle(lockReq("c", "cb"))), "all 2 cb slots are taken")
}

// A holder that dies frees its slots; an --exclusive-lock holder cools all.
func TestCountedLeaseDeathCoolsItsSlots(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1000)
	counted(f, "cb", 3)
	f.ask(1, m("agent", "a", "exclusive_locks", []any{"cb"}, "pid", float64(deadPID(t))))
	f.status()
	assertEq(t, len(f.c.coolings("cb")), 3)
	f.clock.advance(DefaultLockDelay + 1)
	f.status()
	assertEq(t, len(f.c.coolings("cb")), 0)
}

// Backfill: a request behind others for a counted resource with enough free
// slots isn't held in lock order; for a one-slot lock it is.
func TestCountedLockOrderLetsBackfillPassWithFreeSlots(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, 3} {
		f := newFixture(t)
		counted(f, "cb", count)
		f.ask(4, m("agent", "busy"))
		head := f.ask(8, m("agent", "head", "locks", []any{"cb"}))
		assertEq(t, state(head), "waiting")
		r := f.ask(1, m("agent", "r", "locks", []any{"cb"}))
		ordered := strings.Contains(f.lease(r).BackfillReason, "lock order")
		assertEq(t, ordered, count == 1)
		assertEq(t, len(f.c.lockOrderNames(f.lease(r), f.c.State.Queue[:1])), map[int]int{1: 1, 3: 0}[count])
	}
}

// A head waiting for a slot: only as many holders as must end count as
// freed (the smallest first), so backfill doesn't assume every holder ends.
func TestCountedLockWaitHeadCountsOnlyTheSlotsItNeeds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	counted(f, "cb", 2)
	f.ask(1, m("agent", "small", "locks", []any{"cb"}))
	f.ask(3, m("agent", "big", "locks", []any{"cb"}))
	head := f.ask(4, m("agent", "head", "locks", []any{"cb"}))
	assertEq(t, state(head), "waiting")
	assertEq(t, f.c.lockWait(f.lease(head))["cb"], true)
	ending := f.c.lockEnding(f.lease(head), "cb")
	assertEq(t, len(ending), 1)
	assertEq(t, ending[0].Agent, "small")
	// 4 used - 1 freed + 2 + 4 > 8: would delay the head.
	r := f.ask(2, m("agent", "r"))
	assertEq(t, state(r), "waiting")
	assertContains(t, f.lease(r).BackfillReason, "lock-wait head capacity reservation")
	// 1 more core fits beside the head.
	assertEq(t, state(f.ask(1, m("agent", "r2"))), "granted")
}

func TestCountedPlanCountsSlots(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1000)
	counted(f, "cb", 2)
	f.ask(1, m("agent", "a", "locks", []any{"cb"}, "expect", 600.0))
	f.ask(1, m("agent", "b", "locks", []any{"cb"}, "expect", 1200.0))
	w := f.ask(1, m("agent", "c", "locks", []any{"cb"}, "expect", 60.0))
	planned := f.c.planLine(f.c.State.Queue)[f.lease(w)]
	assertEq(t, planned.Known, true)
	assertEq(t, planned.Start, 1600.0) // when the first holder ends
	// Two plain locks without expiry fill it: no start.
	g := newFixture(t)
	counted(g, "cb", 2)
	g.c.Handle(lockReq("a", "cb"))
	g.c.Handle(lockReq("b", "cb"))
	stuck := g.ask(1, m("agent", "y", "locks", []any{"cb"}))
	assertEq(t, state(stuck), "waiting")
	assertContains(t, g.c.planLine(g.c.State.Queue)[g.lease(stuck)].Note, "lock without expiry")
}

func TestCountedLabelsTakeASlot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.config.Resources["cb"] = &ResourceConfig{Count: 2, Labels: []string{"cargo build", "cargo test"}}
	r := f.ask(1, m("label", "cargo build --release"))
	assertEq(t, strings.Join(f.lease(r).Locks, ","), "cb")
	r = f.ask(1, m("label", "cargo test -p x", "locks", []any{"cb", "gpu"}))
	assertEq(t, strings.Join(f.lease(r).Locks, ","), "cb,gpu")
	assertEq(t, state(f.ask(1, m("label", "cargo test again"))), "waiting")
	assertEq(t, len(f.lease(f.ask(1, m("label", "make"))).Locks), 0)
	assertEq(t, f.check(m("label", "cargo build")), false)
}

func TestCountedResourceConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	text := `[resources.cb]
count = 2
labels = ["cargo build", 'cargo test, all',] # trailing comma
[resources.bad]
count = 2.5
labels = [1, 2]
[resources.zero]
count = 0
[resources.empty]
labels = []
`
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	c := loadConfig(path)
	assertEq(t, c.Resources["cb"].Count, 2)
	assertEq(t, strings.Join(c.Resources["cb"].Labels, "|"), "cargo build|cargo test, all")
	assertEq(t, c.Resources["bad"].Count, 0)
	assertEq(t, len(c.Resources["bad"].Labels), 0)
	assertEq(t, c.Resources["zero"].Count, 0)
	assertEq(t, len(c.Resources["empty"].Labels), 0)
	assertEq(t, len(c.Errors), 3)
	assertContains(t, c.Errors[0], "resources.bad.count = 2.5 is not a whole number from 1 to 1000")
	for _, bad := range []string{`x = [1, [2]]`, `x = ["a`, `x = [1,,2]`} {
		if _, err := parseTOML(bad); err == nil {
			t.Errorf("parsed %s", bad)
		}
	}
}

// Without a count, a name is a plain lock: the old messages and state.
func TestUncountedNamesKeepPlainLockBehaviour(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.Handle(lockReq("a", "gpu"))
	assertEq(t, errText(f.c.Handle(lockReq("b", "gpu"))), "gpu is held by a (a work)")
	assertEq(t, len(f.status()["resources"].(map[string]any)), 0)
	if f.c.State.LockSlots != nil {
		t.Fatal("lock_slots written for a plain lock")
	}
	data, _ := json.Marshal(f.c.State)
	if strings.Contains(string(data), "lock_slots") || strings.Contains(string(data), "slot_cooling") {
		t.Fatalf("state carries new fields: %s", data)
	}
}

func TestStatusShowsSlots(t *testing.T) {
	f := newFixture(t)
	counted(f, "cb", 3)
	f.c.Handle(lockReq("a", "cb"))
	f.c.Handle(lockReq("b", "cb"))
	data, _ := json.Marshal(f.status())
	var status map[string]any
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	fakeCall(t, func(map[string]any) map[string]any { return status })
	o, _ := captureOutput(t)
	assertEq(t, run([]string{"status"}), 0)
	text := o.String()
	assertContains(t, text, "lock   cb#1")
	assertContains(t, text, "lock   cb#2")
	assertContains(t, text, "slots  cb                     2/3 held")
}

// State from before counted resources (one holder per name) loads, and a
// name given a count later takes more holders beside it.
func TestOldStateLoadsForCountedResources(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	old := `{"leases": [], "queue": [], "read": {}, "watchers": [], "next": 3,
"locks": {"cb": {"agent": "a", "reason": "old", "since": 1, "pid": null, "expires": null, "gen": 4}},
"lock_gen": {"cb": 4}}`
	if err := os.WriteFile(f.state, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	c := f.make(Options{})
	assertEq(t, errText(c.Handle(lockReq("b", "cb"))), "cb is held by a (old)")
	c.config.Resources["cb"] = &ResourceConfig{Count: 2}
	assertEq(t, c.Handle(lockReq("b", "cb"))["gen"], any(int64(5)))
	assertEq(t, c.Handle(m("op", "unlock", "agent", "a", "name", "cb"))["gen"], any(int64(4)))
	assertEq(t, c.State.Locks["cb"].Agent, "b")
}
