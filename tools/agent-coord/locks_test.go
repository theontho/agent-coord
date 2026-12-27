package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func lockReq(agent, name string, kv ...any) map[string]any {
	req := m("op", "lock", "agent", agent, "name", name, "reason", agent+" work")
	for k, v := range m(kv...) {
		req[k] = v
	}
	return req
}

func errText(r reply) string { s, _ := r["error"].(string); return s }

func TestLockGenerationsAreMonotonicAcrossKindsAndRestarts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	assertEq(t, f.c.Handle(lockReq("a", "gpu"))["gen"], any(int64(1)))
	f.c.Handle(m("op", "unlock", "agent", "a", "name", "gpu"))
	assertEq(t, f.c.Handle(lockReq("a", "gpu"))["gen"], any(int64(2)))
	assertEq(t, f.c.Handle(lockReq("a", "gpu"))["gen"], any(int64(3)), "locking again is a new grant")
	f.c.Handle(m("op", "unlock", "agent", "a", "name", "gpu"))
	r := f.ask(1, m("locks", []any{"gpu", "vm"}))
	assertEq(t, r["state"], any("granted"))
	gens := f.lease(r).LockGens
	assertEq(t, gens["gpu"], int64(4))
	assertEq(t, gens["vm"], int64(1))
	assertEq(t, genText(toMap(f.c.ticket(r["id"].(string)))["lock_gens"].(map[string]any)), "gpu:4,vm:1")
	// A phase lock is a grant too.
	phase := f.c.Handle(m("op", "phase", "agent", "a", "id", r["id"], "name", "nas"))
	assertEq(t, phase["gen"], any(int64(1)))
	f.release(r)
	// The counters outlive a restart.
	c := f.make(Options{})
	assertEq(t, c.Handle(lockReq("a", "gpu"))["gen"], any(int64(5)))
}

// The bug generations close: a TTL lapses, the same name locks again,
// and the first holder's leftover unlock would free its successor's lock.
func TestStaleGenerationCannotUnlockOrExtendSuccessor(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1000)
	first := f.c.Handle(lockReq("a", "gpu", "ttl", 60.0))
	assertEq(t, first["gen"], any(int64(1)))
	f.clock.advance(61)
	f.status()
	if _, held := f.c.State.Locks["gpu"]; held {
		t.Fatal("lapsed lock still held")
	}
	f.clock.advance(DefaultLockDelay + 1)
	second := f.c.Handle(lockReq("a", "gpu", "ttl", 600.0))
	assertEq(t, second["gen"], any(int64(2)))
	stale := f.c.Handle(m("op", "unlock", "agent", "a", "name", "gpu", "gen", 1.0))
	if !strings.Contains(errText(stale), "stale generation 1") {
		t.Fatalf("stale unlock: %v", stale)
	}
	stale = f.c.Handle(m("op", "unlock", "agent", "b", "name", "gpu", "gen", 1.0, "force", true))
	if !strings.Contains(errText(stale), "stale generation 1") {
		t.Fatalf("stale forced unlock: %v", stale)
	}
	stale = f.c.Handle(m("op", "lock", "agent", "a", "name", "gpu", "extend", true, "gen", 1.0, "ttl", 60.0))
	if !strings.Contains(errText(stale), "stale generation 1") {
		t.Fatalf("stale extend: %v", stale)
	}
	assertEq(t, f.c.State.Locks["gpu"].Gen, int64(2))
	// The current generation extends (keeping it) and unlocks.
	ext := f.c.Handle(m("op", "lock", "agent", "a", "name", "gpu", "extend", true, "gen", 2.0, "ttl", 3600.0))
	assertEq(t, ext["gen"], any(int64(2)))
	assertEq(t, *f.c.State.Locks["gpu"].Expires, f.c.now()+3600)
	assertEq(t, f.c.Handle(m("op", "unlock", "agent", "a", "name", "gpu", "gen", 2.0))["unlocked"], any("gpu"))
	// Without --gen, unlock keeps working as before (older clients).
	f.c.Handle(lockReq("a", "gpu"))
	assertEq(t, f.c.Handle(m("op", "unlock", "agent", "a", "name", "gpu"))["unlocked"], any("gpu"))
}

func TestExtendNeedsAHeldLockAndATTL(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	assertError(t, f.c.Handle(m("op", "lock", "agent", "a", "name", "gpu", "extend", true, "ttl", 60.0)))
	f.c.Handle(lockReq("a", "gpu"))
	assertError(t, f.c.Handle(m("op", "lock", "agent", "a", "name", "gpu", "extend", true)))
	assertError(t, f.c.Handle(m("op", "lock", "agent", "b", "name", "gpu", "extend", true, "ttl", 60.0)))
	assertError(t, f.c.Handle(m("op", "unlock", "agent", "a", "name", "gpu", "gen", "x")))
}

// An unclean loss (dead holder, lapsed TTL, force) cools the lock; a clean
// unlock or release frees it at once.
func TestLockDelayOnlyAfterUncleanLoss(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1000)
	// Clean unlock: free at once.
	f.c.Handle(lockReq("a", "gpu"))
	f.c.Handle(m("op", "unlock", "agent", "a", "name", "gpu"))
	assertEq(t, f.c.Handle(lockReq("b", "gpu"))["gen"], any(int64(2)))
	f.c.Handle(m("op", "unlock", "agent", "b", "name", "gpu"))
	// Clean release of a lease holding it: free at once.
	r := f.ask(1, m("locks", []any{"gpu"}))
	f.release(r)
	assertEq(t, f.c.Handle(lockReq("b", "gpu"))["locked"], any("gpu"))
	f.c.Handle(m("op", "unlock", "agent", "b", "name", "gpu"))

	// The holder dies: cooling.
	f.c.Handle(lockReq("a", "gpu", "pid", float64(deadPID(t))))
	f.status()
	busy := f.c.Handle(lockReq("b", "gpu"))
	if !strings.Contains(errText(busy), "gpu is cooling (holder died 0 s ago; free in 15 s)") {
		t.Fatalf("lock while cooling: %v", busy)
	}
	waiting := f.ask(1, m("agent", "b", "locks", []any{"gpu"}))
	assertEq(t, waiting["state"], any("waiting"))
	f.clock.advance(5)
	kind, reason := f.c.why(f.lease(waiting))
	assertEq(t, kind, "lock:gpu")
	assertEq(t, reason, "gpu is cooling (holder died 5 s ago; free in 10 s)")
	assertEq(t, len(f.status()["cooling"].(map[string]*Cooling)), 1)
	f.clock.advance(10)
	f.status()
	assertEq(t, f.poll(waiting), "granted")
	assertEq(t, len(f.c.State.Cooling), 0)
	f.release(waiting)

	// A lease whose process died cools its locks too.
	dead := f.ask(1, m("locks", []any{"vm"}, "pid", float64(deadPID(t))))
	_ = dead
	f.status()
	assertEq(t, f.c.cooling("vm") != "", true)

	// Forced unlock cools; per-name delay applies.
	f.c.config.Resources["nas"] = &ResourceConfig{LockDelay: ptr(30.0)}
	f.c.Handle(lockReq("a", "nas"))
	f.c.Handle(m("op", "unlock", "agent", "b", "name", "nas", "force", true))
	assertEq(t, f.c.State.Cooling["nas"].Until, f.c.now()+30)
	assertEq(t, f.c.State.Cooling["nas"].Why, "force-unlocked")

	// lock_delay = 0 turns it off.
	f.c.config.LockDelay = 0
	f.c.Handle(lockReq("a", "disk", "ttl", 1.0))
	f.clock.advance(2)
	assertEq(t, f.c.Handle(lockReq("b", "disk"))["locked"], any("disk"))
}

func TestLockDelayConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	text := "lock_delay = 20\n[resources.gpu]\nlock_delay = 45\n[resources.vm]\nlock_delay = 90\n[resources.x]\nbogus = 1\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	c := loadConfig(path)
	assertEq(t, c.LockDelay, 20.0)
	assertEq(t, *c.Resources["gpu"].LockDelay, 45.0)
	if c.Resources["vm"].LockDelay != nil || len(c.Errors) != 2 {
		t.Fatalf("errors %v", c.Errors)
	}
	assertEq(t, DefaultElasticConfig().LockDelay, DefaultLockDelay)
}

func TestReleaseChecksOwnership(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1000)
	r := f.ask(1, m("locks", []any{"gpu"}, "label", "train"))
	refused := f.release(r, m("agent", "b"))
	if !strings.Contains(errText(refused), "L1 is a's lease (train); --force") {
		t.Fatalf("release by another agent: %v", refused)
	}
	// Its own run client (by PID), its owner, and old clients (no name) may.
	assertEq(t, f.release(r, m("agent", "someone", "pid", float64(os.Getpid())))["released"], any(true))
	r = f.ask(1)
	assertEq(t, f.release(r, m("agent", "a"))["released"], any(true))
	r = f.ask(1)
	assertEq(t, f.release(r)["released"], any(true))
	// Forced: the owner is told and the lease's locks cool.
	r = f.ask(1, m("locks", []any{"gpu"}))
	assertEq(t, f.release(r, m("agent", "b", "force", true))["released"], any(true))
	assertEq(t, f.c.State.Cooling["gpu"].Why, "force-released")
	inbox := f.c.Handle(m("op", "inbox", "agent", "a"))["messages"].([]*Message)
	assertEq(t, inbox[len(inbox)-1].Text, "I force-released your lease L4 (a job).")
}

func TestAPlainLockDoesNotTakeAQueuedRequestsLock(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.ask(8)
	waiting := f.ask(2, m("agent", "b", "locks", []any{"gpu"}))
	assertEq(t, f.poll(waiting), "waiting")
	lock := func(extra ...any) reply {
		return f.c.Handle(m(append([]any{"op", "lock", "agent", "c", "name", "gpu", "reason", "r"}, extra...)...))
	}
	assertContains(t, str(lock()["error"]), str(waiting["id"]))
	if r := lock("ttl", 60.0); r["error"] != nil {
		t.Fatalf("with a TTL: %v", r)
	}
	f.c.Handle(m("op", "unlock", "agent", "c", "name", "gpu"))
	if r := lock("force", true); r["error"] != nil {
		t.Fatalf("with --force: %v", r)
	}
}
