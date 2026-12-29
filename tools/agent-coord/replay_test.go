package main

import "testing"

func replayedRun(agent, label string, asked, wait, run, cores float64) map[string]any {
	return m("event", "ended", "agent", agent, "label", label, "time", asked+wait+run, "wait", wait, "run", run,
		"cores", cores, "cpu_s", cores*run, "mem", float64(GiB), "mem_peak", float64(GiB)/2)
}

func TestReplayReproducesASimpleQueue(t *testing.T) {
	t.Parallel()
	// Two jobs that fill the machine, asked for together, and one its agent
	// asked for a minute after the second ended.
	jobs := replayJobs([]map[string]any{
		replayedRun("a", "x", 1e6, 0, 600, 8), replayedRun("b", "y", 1e6+1, 599, 600, 8), replayedRun("b", "z", 1e6+1260, 0, 60, 1),
	}, nil)
	assertEq(t, len(jobs), 3)
	assertEq(t, jobs[2].after == jobs[1], true)
	none := func(float64) float64 { return 0 }
	assertEq(t, replay(jobs, replayPolicies["fixed"], 8, 16*GiB, none, t.TempDir()), 0)
	if w := jobs[1].wait; w < 590 || w > 640 {
		t.Fatalf("second job waited %v", w)
	}
	if gap := jobs[2].asked - (jobs[1].started + jobs[1].took); gap < 59 || gap > 61 {
		t.Fatalf("third job came %v s after the second", gap)
	}
	// Under default current policy (ShareCPU=1), the second long job shares after ShareMaxHold instead of queuing 600s.
	shared := replayJobs([]map[string]any{
		replayedRun("a", "x", 1e6, 0, 600, 8), replayedRun("b", "y", 1e6+1, 599, 600, 8),
	}, nil)
	assertEq(t, replay(shared, replayPolicies["current"], 8, 16*GiB, none, t.TempDir()), 0)
	if w := shared[1].wait; w < ShareMaxHold-10 || w > ShareMaxHold+30 {
		t.Fatalf("shared second job waited %v, want ~%v", w, ShareMaxHold)
	}
	// On twice the machine nobody waits.
	again := replayJobs([]map[string]any{replayedRun("a", "x", 1e6, 0, 600, 8), replayedRun("b", "y", 1e6+1, 599, 600, 8)}, nil)
	replay(again, replayPolicies["current"], 16, 32*GiB, none, t.TempDir())
	if w := again[1].wait; w > 60 {
		t.Fatalf("waited %v on a machine with room for both", w)
	}
	// Load outside leases slows what runs.
	slow := replayJobs([]map[string]any{replayedRun("a", "x", 1e6, 0, 600, 4)}, nil)
	replay(slow, replayPolicies["current"], 4, 16*GiB, func(float64) float64 { return 4 }, t.TempDir())
	if took := slow[0].took; took < 1190 || took > 1210 {
		t.Fatalf("took %v beside as much outside load", took)
	}
}

func TestOutsideLoadIsTheHoursMean(t *testing.T) {
	t.Parallel()
	load := outsideLoad([]map[string]any{m("time", 7200.0, "busy", 5.0, "leased", 1.0), m("time", 7300.0, "busy", 2.0, "leased", 2.0)}, 3)
	assertEq(t, load(7500), 2.0)
	assertEq(t, load(20000), 3.0)
}

func TestReplayStuckQueueMarksFollowUpsUnrun(t *testing.T) {
	j1 := &replayJob{
		asked: 1000, run: 60, used: 1, mem: GiB,
		request: m("op", "acquire", "agent", "a", "label", "step1", "cores", 4.0, "mem", gib(1), "locks", []any{"missing-lock"}),
	}
	j2 := &replayJob{
		asked: 1070, run: 30, used: 1, mem: GiB, after: j1, gap: 10,
		request: m("op", "acquire", "agent", "a", "label", "step2", "cores", 1.0, "mem", gib(1)),
	}
	j3 := &replayJob{
		asked: 1110, run: 20, used: 1, mem: GiB, after: j2, gap: 10,
		request: m("op", "acquire", "agent", "a", "label", "step3", "cores", 1.0, "mem", gib(1)),
	}
	j1.next = []*replayJob{j2}
	j2.next = []*replayJob{j3}

	never := replay([]*replayJob{j1, j2, j3}, func(c *Coordinator) {
		c.State.Locks["missing-lock"] = &Lock{Agent: "other", Reason: "stuck", Since: 900}
	}, 8, 16*GiB, func(float64) float64 { return 0 }, t.TempDir())

	assertEq(t, never, 3)
	assertEq(t, j1.took, -1.0)
	assertEq(t, j2.took, -1.0)
	assertEq(t, j3.took, -1.0)
}
