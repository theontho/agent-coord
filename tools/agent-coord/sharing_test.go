package main

import (
	"strings"
	"testing"
)

// teach gives label n runs of seconds each.
func (f *fixture) teach(label string, seconds float64, n int) {
	f.c.loadSamples()
	for range n {
		f.c.remember(m("event", "ended", "code", 0, "run", seconds, "agent", "a", "label", label, "time", f.c.now()))
	}
}

func TestShortJobsPassAWaitingHead(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.c.config.ShortPass = 1
	f.teach("quick", 30, ShortPassRuns)
	f.ask(4, m("expect", 90.0))
	f.clock.advance(Warmup + 1) // measured from here on
	f.setBusy(4)
	head := f.ask(8, m("agent", "b"))
	assertEq(t, f.poll(head), "waiting")
	assertEq(t, f.poll(f.ask(2, m("agent", "c", "label", "slow"))), "waiting") // nothing known: it would delay the head
	first := f.ask(2, m("agent", "c", "label", "quick"))
	assertEq(t, f.poll(first), "granted")
	assertEq(t, f.lease(first).ShortPass, true)
	assertEq(t, f.poll(f.ask(2, m("agent", "d", "label", "quick 2"))), "waiting") // another kind, unknown
	// The passers' share of the machine is bounded.
	wide := f.ask(3, m("agent", "e", "label", "quick"))
	assertEq(t, f.poll(wide), "waiting")
	second := f.ask(2, m("agent", "e", "label", "quick"))
	assertEq(t, f.poll(second), "granted")
	f.release(second)
	// One that outruns the limit stops its label from passing.
	f.clock.advance(ShortRun + 1)
	assertEq(t, f.poll(wide), "waiting")
	f.release(first)
	assertEq(t, f.poll(wide), "granted")
	// And none passes a head that has waited for long.
	for _, x := range append([]*Lease{}, f.c.State.Leases...) {
		if x.ShortPass {
			f.release(reply{"id": x.ID})
		}
	}
	f.clock.advance(TinyPassWindows * BackfillPassWindow)
	assertEq(t, f.poll(f.ask(1.5, m("agent", "i", "label", "quick"))), "waiting")
}

func TestSharedCPUHoldsOnlyLongJobsAndBriefly(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1e6)
	scoped := func(agent, label string, extra ...any) map[string]any {
		return m(append([]any{"agent", agent, "label", label, "scoped", true}, extra...)...)
	}
	f.setBusy(7)
	assertEq(t, f.c.config.ShareCPU, 1) // shared CPU enabled by default
	f.c.config.ShareCPU = 0
	plain := f.ask(4, scoped("a", "before"))
	assertEq(t, f.poll(plain), "waiting")
	assertEq(t, f.lease(plain).Shared, false)
	f.release(plain)

	f.c.config.ShareCPU = 1
	f.teach("quick", 30, ShortPassRuns)
	assertEq(t, f.poll(f.ask(8, scoped("a", "quick"))), "granted") // short: at once, busy or not
	long := f.ask(4, scoped("b", "long"))                          // 7 busy and 8 just started
	assertEq(t, f.poll(long), "waiting")
	f.clock.advance(ShareMaxHold + 1)
	f.c.Tick()
	assertEq(t, f.poll(long), "granted")
	ticket := f.c.Handle(m("op", "poll", "id", long["id"]))
	assertEq(t, ticket["cpu_share"], any(400))
	// What must have its cores still waits for them.
	assertEq(t, f.poll(f.ask(4, scoped("c", "timing", "exclusive_locks", []any{"gpu"}))), "waiting")
}

func TestSharedLeasesGetTheirQuotaBackDuringTimingRuns(t *testing.T) {
	f := newFixture(t)
	noDel := func() DelegationInfo { return DelegationInfo{} }
	f.c.delegation = noDel
	f.c.refreshDelegation()
	f.clock.freeze(1e6)
	f.c.born = 1e6
	f.c.config.ShareCPU = 1
	var calls []string
	f.c.setProperty = func(unit, assignment string) bool { calls = append(calls, unit+" "+assignment); return true }
	a := f.ask(2, m("agent", "a", "scoped", true))
	unit := leaseUnit(f.lease(a))
	f.clock.advance(Warmup + ShareSettle)
	f.c.Tick()
	if text := strings.Join(calls, "\n"); strings.Contains(text, "CPUQuota") {
		t.Fatalf("quota without a timing run: %s", text)
	}
	bench := f.ask(2, m("agent", "b", "scoped", true, "headroom", 1.0))
	assertEq(t, f.poll(bench), "granted")
	f.c.Tick()
	assertContains(t, strings.Join(calls, "\n"), unit+" CPUQuota=200%")
	f.release(bench)
	calls = nil
	f.c.Tick()
	assertContains(t, strings.Join(calls, "\n"), unit+" CPUQuota=")

	// A quota left from before the service restarted goes too, once.
	f.clock.advance(1)
	f.c.save()
	f.c = f.make(Options{Delegation: noDel})
	f.c.config.ShareCPU = 1
	f.c.setProperty = func(unit, assignment string) bool { calls = append(calls, unit+" "+assignment); return true }
	calls = nil
	f.c.Tick()
	f.c.Tick()
	if n := strings.Count(strings.Join(calls, "\n"), unit+" CPUQuota="); n != 1 {
		t.Fatalf("quota cleared %d times after a restart: %v", n, calls)
	}
}

func TestSharedScopesHaveAWeightAndNoQuota(t *testing.T) {
	old := systemdVersionFn
	systemdVersionFn = func() int { return 255 }
	defer func() { systemdVersionFn = old }()
	text := strings.Join(systemdLimits(2, GiB, limitOptions{scope: true, share: 200}), " ")
	if strings.Contains(text, "CPUQuota") || !strings.HasPrefix(text, "-p MemoryMax=") {
		t.Fatal(text)
	}
	assertContains(t, text, "CPUWeight=200")
}

func TestThreadVariablesFollowTheLease(t *testing.T) {
	env := threadEnv([]string{"GOMAXPROCS=3"}, 2.5)
	assertEq(t, getEnv(env, "GOMAXPROCS"), "3") // the caller's own stays
	assertEq(t, getEnv(env, "CARGO_BUILD_JOBS"), "2")
	assertEq(t, getEnv(threadEnv(nil, 0.5), "PYTHON_CPU_COUNT"), "1")
}

func TestAgentsOutsideTheSliceRaiseAnAlert(t *testing.T) {
	for path, want := range map[string]bool{
		"/user.slice/user-1000.slice/session-3.scope":                                        true,
		"/user.slice/user-1000.slice/user@1000.service/app.slice/tmux.scope":                 true,
		"/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-x-1.scope":         false,
		"/user.slice/user-1000.slice/user@1000.service/leases.slice/leases-p.slice/a.scope":  false,
		"/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-ab.scope/container": false,
		"/system.slice/docker-ab.scope":                                                      false,
	} {
		assertEq(t, outsideSlices(path), want, path)
	}
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.clock.freezeMono(1000)
	seen := []outsideAgent{{42, "claude"}}
	f.c.findOutside = func() []outsideAgent { return seen }
	f.c.Tick()
	assertEq(t, f.c.findAlert(alertOutside, "host"), -1) // it may still adopt itself
	f.clock.advanceMono(OutsideEvery)
	f.c.Tick()
	i := f.c.findAlert(alertOutside, "host")
	if i < 0 {
		t.Fatal("no alert")
	}
	assertContains(t, f.c.State.Alerts[i].Detail, "claude (PID 42)")
	seen = nil
	f.clock.advanceMono(OutsideEvery)
	f.c.Tick()
	assertEq(t, f.c.findAlert(alertOutside, "host"), -1)
}

func TestBlockedTimeByRunLength(t *testing.T) {
	bands, agents := blockedTime([]map[string]any{
		m("as", "a", "w", 60.0, "r", 60.0), m("as", "a", "w", 0.0, "r", 60.0),
		m("as", "b", "w", 3600.0, "r", 7200.0), m("as", "b", "w", 9.0, "r", 9.0, "rs", true),
	})
	assertEq(t, len(bands), 2)
	assertEq(t, bands[0]["jobs"], any(2))
	assertEq(t, bands[0]["stretch"], any(1.5))
	assertEq(t, agents[0]["as"], any("b"))
	assertEq(t, agents[0]["blocked_h"], any(3.0))
}
