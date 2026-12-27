package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var testPolicy = PenaltyPolicy{Threshold: 0.5, After: 900, Decay: 3 * 3600}

// run steps p every 10 s for seconds at ratio (one resource), returning
// the changes seen.
func runPenalty(p *Penalty, now *float64, seconds, ratio float64) []string {
	var seen []string
	for end := *now + seconds; *now < end; {
		*now += 10
		if c := p.Step(*now, map[string]float64{"mem": ratio}, testPolicy); c != "" {
			seen = append(seen, c)
		}
	}
	return seen
}

func TestPenaltyAccruesOverTimeNotOnSpikes(t *testing.T) {
	t.Parallel()
	p, now := &Penalty{}, 1000.0
	p.Step(now, nil, testPolicy)
	// A link step at twice the threshold for two minutes: some badness, no tier.
	assertEq(t, len(runPenalty(p, &now, 120, 1.0)), 0)
	assertEq(t, p.Badness, 120.0)
	// It drains at half the rate it came.
	runPenalty(p, &now, 100, 0.2)
	assertEq(t, p.Badness, 70.0)
	// Just under the threshold accrues nothing.
	runPenalty(p, &now, 3600, 0.5)
	assertEq(t, p.Tier, 0)
	// Sustained at the limit: P1 after 15 minutes of it.
	p.Badness = 0
	seen := runPenalty(p, &now, 890, 1.0)
	assertEq(t, len(seen), 0)
	assertStrings(t, runPenalty(p, &now, 10, 1.0), []string{"entered"})
	assertEq(t, p.Tier, 1)
	assertEq(t, p.Level, 1)
	assertEq(t, p.Until, now+1800)
	assertEq(t, p.Resource, "mem")
	// At 1.5x the threshold it takes twice as long.
	q, t2 := &Penalty{}, 1000.0
	q.Step(t2, nil, testPolicy)
	assertEq(t, len(runPenalty(q, &t2, 1790, 0.75)), 0)
	assertStrings(t, runPenalty(q, &t2, 10, 0.75), []string{"entered"})
}

func TestPenaltyTiersEscalateAndDecay(t *testing.T) {
	t.Parallel()
	p, now := &Penalty{}, 1000.0
	p.Step(now, nil, testPolicy)
	enter := func(want int) {
		t.Helper()
		seen := runPenalty(p, &now, 900, 1.0)
		assertStrings(t, seen, []string{"entered"})
		assertEq(t, p.Tier, want)
	}
	enter(1)
	// Held: nothing accrues, the tier lasts its 30 minutes.
	assertEq(t, len(runPenalty(p, &now, 1790, 5)), 0)
	assertStrings(t, runPenalty(p, &now, 10, 5), []string{"lifted"})
	assertEq(t, p.Badness, 0.0)
	enter(2)
	assertEq(t, p.Until, now+3600)
	runPenalty(p, &now, 3600, 0)
	enter(3)
	assertEq(t, p.Until, now+7200)
	runPenalty(p, &now, 7200, 0)
	enter(3) // P3 repeats
	runPenalty(p, &now, 7200, 0)
	assertEq(t, p.Tier, 0)
	// One level forgiven per 3 h without accruing.
	assertStrings(t, runPenalty(p, &now, 3*3600, 0), []string{"decayed"})
	assertEq(t, p.Level, 2)
	enter(3)
	runPenalty(p, &now, 7200, 0)
	runPenalty(p, &now, 9*3600, 0)
	assertEq(t, p.Level, 0)
	assertEq(t, p.idle(), true)
}

func TestPenaltyStepCapsAGap(t *testing.T) {
	t.Parallel()
	p := &Penalty{}
	p.Step(1000, nil, testPolicy)
	p.Step(1000+3600, map[string]float64{"cpu": 1}, testPolicy) // a restart an hour later
	assertEq(t, p.Badness, PenaltyMaxStep)
}

// penFix measures fake agent scopes and records unit properties set.
type penFix struct {
	*fixture
	scopes []AgentScopeUse
	props  []string
}

func newPenFix(t *testing.T) *penFix {
	f := &penFix{fixture: newFixture(t)}
	f.c = f.make(Options{
		AgentScopes: func() []AgentScopeUse { return append([]AgentScopeUse{}, f.scopes...) },
		SetProperty: func(unit, assignment string) bool {
			if !strings.HasPrefix(unit, "agent-") {
				return true // the lease slices' weights
			}
			f.props = append(f.props, unit+" "+assignment)
			return true
		},
	})
	f.c.config.Penalty.On = 1 // opt-in
	f.clock.freeze(1e6)
	f.clock.freezeMono(1e6)
	f.c.Tick()
	return f
}

func TestPenaltiesAreOptIn(t *testing.T) {
	t.Parallel()
	assertEq(t, DefaultElasticConfig().Penalty.On, 0.0)
	f := newPenFix(t)
	f.c.config.Penalty.On = 0
	f.scopes = []AgentScopeUse{{Scope: "agent-claude-1.scope", Owner: "wt"}}
	f.run(1800, 8)
	assertEq(t, len(f.c.State.Penalties), 0)
	assertEq(t, len(f.props), 0)
	// Turned on in the file.
	path := filepath.Join(f.dir, "config.toml")
	if err := os.WriteFile(path, []byte("penalty = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertEq(t, loadConfig(path).Penalty.On, 1.0)
}

// run ticks every PenaltySample for seconds, the scope adding cores of CPU.
func (f *penFix) run(seconds, cores float64) {
	for end := *f.clock.wall + seconds; *f.clock.wall < end; {
		f.clock.advance(PenaltySample)
		f.clock.advanceMono(PenaltySample)
		for i := range f.scopes {
			f.scopes[i].CPU += cores * PenaltySample
		}
		f.c.Tick()
	}
}

func TestAgentScopesArePenalizedThenReleased(t *testing.T) {
	t.Parallel()
	f := newPenFix(t)
	f.scopes = []AgentScopeUse{{Scope: "agent-claude-42.scope", Owner: "wt", CLIMem: GiB}}
	f.run(60, 1) // a light agent: nothing
	assertEq(t, len(f.props), 0, f.props)
	// A build at 4 cores (the default penalty_cores) outside any lease.
	f.run(900, 4)
	p := f.c.State.Penalties["wt"]
	assertEq(t, p.Tier, 1)
	assertEq(t, p.Resource, "cpu")
	memLimit := CommandMemFraction * float64(f.c.memTotal())
	assertStrings(t, f.props, []string{"agent-claude-42.scope CPUQuota=320%",
		"agent-claude-42.scope MemoryHigh=" + itoa(int(GiB+int64(0.8*memLimit)))})
	assertEq(t, messagesTo(f.fixture, "wt", "penalty P1 for wt"), 1)
	assertEq(t, messagesTo(f.fixture, "all", "penalty"), 0)
	st := f.status()["penalties"].(map[string]*Penalty)
	assertEq(t, st["wt"].Tier, 1)

	// A second CLI of the same agent gets the same limits; nothing is reset
	// while held.
	f.scopes = append(f.scopes, AgentScopeUse{Scope: "agent-codex-43.scope", Owner: "wt"})
	f.run(10, 0)
	assertEq(t, len(f.props), 4)
	assertEq(t, f.props[2], "agent-codex-43.scope CPUQuota=320%")

	// Lifted after 30 minutes: both scopes reset, the agent told.
	f.run(1800, 0)
	assertEq(t, f.c.State.Penalties["wt"].Tier, 0)
	tail := strings.Join(f.props[4:], "\n")
	for _, want := range []string{"agent-claude-42.scope CPUQuota=", "agent-claude-42.scope MemoryHigh=infinity",
		"agent-codex-43.scope CPUQuota=", "agent-codex-43.scope MemoryHigh=infinity"} {
		assertContains(t, tail, want)
	}
	assertEq(t, len(f.c.State.Penalties["wt"].Applied), 0)
	assertEq(t, messagesTo(f.fixture, "wt", "penalty lifted"), 1)
	actions := []string{}
	for _, e := range f.history() {
		if e["event"] == "penalty" {
			actions = append(actions, str(e["action"]))
		}
	}
	assertStrings(t, actions, []string{"entered", "lifted"})
}

func TestMemoryOverTheCeilingSharePenalizesAndP3TellsEveryone(t *testing.T) {
	t.Parallel()
	f := newPenFix(t)
	memLimit := CommandMemFraction * float64(f.c.memTotal())
	f.scopes = []AgentScopeUse{{Scope: "agent-pi-7.scope", Owner: "hog", ToolMem: int64(memLimit)}}
	f.c.State.Penalties = map[string]*Penalty{"hog": {Level: 2, At: *f.clock.wall}}
	f.run(900, 0)
	p := f.c.State.Penalties["hog"]
	assertEq(t, p.Tier, 3)
	assertEq(t, p.Resource, "mem")
	assertEq(t, messagesTo(f.fixture, "all", "penalty P3 for hog"), 1)
	assertContains(t, strings.Join(f.props, "\n"), "agent-pi-7.scope CPUQuota=120%")
}

func TestPenaltiesOffLiftsAndForgets(t *testing.T) {
	t.Parallel()
	f := newPenFix(t)
	f.scopes = []AgentScopeUse{{Scope: "agent-claude-1.scope", Owner: "wt"}}
	f.run(900, 8)
	assertEq(t, f.c.State.Penalties["wt"].Tier, 1)
	f.c.config.Penalty.On = 0
	f.run(10, 8)
	assertEq(t, f.c.State.Penalties["wt"] == nil, true)
	assertContains(t, f.props[len(f.props)-1], "MemoryHigh=infinity")
	// Without agent scopes (macOS, Windows, tests) nothing is measured.
	g := newFixture(t)
	g.c.Tick()
	assertEq(t, len(g.c.State.Penalties), 0)
}

func TestNoticeRecordsLeasePenaltyEventsAndBroadcastsP3(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := f.ask(2, map[string]any{"agent": "mac-wt", "label": "build"})
	id := str(r["id"])
	f.c.Handle(map[string]any{
		"op": "notice", "id": id, "event": "penalty", "action": "entered",
		"tier": 3, "level": 3, "resource": "mem",
		"text": "penalty L1 (build): P3 (level 3): memory over --mem",
	})
	f.c.Handle(map[string]any{
		"op": "notice", "id": id, "event": "penalty", "action": "lifted",
		"tier": 0, "level": 3, "resource": "mem",
		"text": "penalty lifted for L1 (build): level 3",
	})
	assertEq(t, messagesTo(f, "mac-wt", "P3 (level 3)"), 1)
	assertEq(t, messagesTo(f, "all", "P3 (level 3)"), 1)
	assertEq(t, messagesTo(f, "mac-wt", "penalty lifted"), 1)
	actions := []string{}
	for _, e := range f.history() {
		if e["event"] == "penalty" && str(e["id"]) == id {
			actions = append(actions, str(e["action"]))
		}
	}
	assertStrings(t, actions, []string{"entered", "lifted"})
}
