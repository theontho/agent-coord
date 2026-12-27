package main

import (
	"os"
	"strings"
	"testing"
)

// inBucket fails unless got is want rounded up to its 5% bucket.
func inBucket(t *testing.T, got, want float64) {
	t.Helper()
	if got < want-1 || got > want*SizeBucket+1 {
		t.Fatalf("got %s, want %s rounded up to a 5%% bucket", human(got), human(want))
	}
}

func plain(values ...float64) []sizeSample {
	out := []sizeSample{}
	for _, v := range values {
		out = append(out, sizeSample{V: v})
	}
	return out
}

func repeat(v float64, n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func TestFewRunsAreInflatedByOnePlusOneOverN(t *testing.T) {
	t.Parallel()
	if _, ok := estimateSize(nil, PeakSizingMargin); ok {
		t.Fatal("estimate from no runs")
	}
	g4 := float64(4 * GiB)
	for n, factor := range map[int]float64{1: 2, 2: 1.5, 4: 1.25} {
		est, ok := estimateSize(plain(repeat(g4, n)...), PeakSizingMargin)
		if !ok || est.Runs != n || est.Factor != factor {
			t.Fatalf("n=%d: %+v", n, est)
		}
		inBucket(t, est.Value, g4*1.15*factor)
	}
	// From 5 runs on: no inflation, the largest still counts (weighted p95).
	est, _ := estimateSize(plain(1, 1, 1, 1, g4), PeakSizingMargin)
	if est.Factor != 1 {
		t.Fatalf("%+v", est)
	}
	inBucket(t, est.Value, g4*1.15)
}

func TestAnOldOutlierFadesInsteadOfDroppingOff(t *testing.T) {
	t.Parallel()
	g1 := float64(GiB)
	samples := plain(repeat(g1, 10)...)
	samples = append(samples, sizeSample{V: 4 * g1})
	values := []float64{}
	for i := 0; i < 12; i++ {
		est, _ := estimateSize(samples, PeakSizingMargin)
		values = append(values, est.Value)
		samples = append(samples, sizeSample{V: g1})
	}
	// Held while it is among the last 3 runs, then while its decayed weight
	// stays above 5%; gone well before 10 newer runs, and never back.
	for i := 0; i < 3; i++ {
		inBucket(t, values[i], 4*g1*1.15)
	}
	inBucket(t, values[len(values)-1], g1*1.15)
	for i := 1; i < len(values); i++ {
		if values[i] > values[i-1] {
			t.Fatalf("rose again: %v", values)
		}
	}
}

func TestAnOOMBumpComesBackDownAfterRunsAtHalfItsPeak(t *testing.T) {
	t.Parallel()
	g := float64(GiB)
	samples := plain(repeat(4*g, 5)...)
	bump := oomBump(8 * g) // killed at --mem 8G
	if bump != 9.6*g || oomBump(256*float64(MiB)) != 356*float64(MiB) {
		t.Fatalf("bump %v", bump)
	}
	samples = append(samples, sizeSample{V: bump, Bump: true})
	est, _ := estimateSize(samples, PeakSizingMargin)
	if !est.Bumped {
		t.Fatalf("%+v", est)
	}
	inBucket(t, est.Value, bump*1.15) // at once
	for i := 0; i < 20; i++ {
		samples = append(samples, sizeSample{V: bump / 2})
	}
	est, _ = estimateSize(samples, PeakSizingMargin)
	if want := bump / 2 * 1.15; est.Value > want*1.15 || est.Value < want {
		t.Fatalf("after 20 runs at half: %s, want within 15%% of %s", human(est.Value), human(want))
	}
}

func TestMemoryKillsAreRecognised(t *testing.T) {
	t.Parallel()
	mem := float64(8 * GiB)
	cases := []struct {
		name    string
		why     string
		oom     float64
		sigkill bool
		peak    float64
		killed  bool
	}{
		{"macOS cap", "memory-cap", 0, false, 7 * float64(GiB), true},
		{"Linux run's oom", "oom", 0, true, 7 * float64(GiB), true},
		{"cgroup oom_kill", "", 1, true, 2 * float64(GiB), true},
		{"SIGKILL at the cap", "", 0, true, 7.5 * float64(GiB), true},
		{"SIGKILL well below", "", 0, true, 2 * float64(GiB), false},
		{"plain failure", "", 0, false, 7.9 * float64(GiB), false},
	}
	if _, killed := memoryKill("", 1, false, false, 0, mem); killed {
		t.Fatal("a successful run with an old oom_kill count was a kill")
	}
	for _, c := range cases {
		size, killed := memoryKill(c.why, c.oom, c.sigkill, true, c.peak, mem)
		if killed != c.killed || (killed && size != mem) {
			t.Fatalf("%s: %v %v", c.name, size, killed)
		}
	}
}

func endedEvent(label string, extra ...any) map[string]any {
	e := map[string]any{"event": "ended", "agent": "a", "label": label, "time": 1000.0, "run": 120.0,
		"code": 0.0, "cores": 4.0, "mem": float64(8 * GiB)}
	for k, v := range m(extra...) {
		e[k] = v
	}
	return e
}

func TestAMemoryKillRaisesTheLabelsEstimateAtOnce(t *testing.T) {
	t.Parallel()
	for _, kill := range []map[string]any{
		m("code", 137.0, "signal", 9.0, "oom_kill", 1.0, "mem_peak", float64(6*GiB)),     // Linux scope
		m("code", 137.0, "signal", 9.0, "why", "memory-cap", "mem_peak", float64(8*GiB)), // macOS caps
	} {
		f := newFixture(t)
		f.c.runs("a", "x") // load the (empty) history first
		f.c.remember(endedEvent("big", "mem_peak", float64(4*GiB)))
		probe := &Lease{Agent: "a", Label: "big", Mem: 8 * GiB}
		if _, ok := f.c.labelCeiling(probe); ok {
			t.Fatal("a ceiling from one run")
		}
		e := endedEvent("big")
		for k, v := range kill {
			e[k] = v
		}
		f.c.remember(e)
		samples := f.c.peakSamples[agentKey("a", "big")]
		if len(samples) != 2 || !samples[1].Bump || samples[1].V != 9.6*float64(GiB) {
			t.Fatalf("samples %+v", samples)
		}
		// Saved and loaded with the bump flag.
		f.c.saveLearned(true)
		fresh := f.make(Options{})
		fresh.runs("a", "big")
		if got := fresh.peakSamples[agentKey("a", "big")]; len(got) != 2 || !got[1].Bump {
			t.Fatalf("reloaded %+v", got)
		}
		// The ceiling applies at once, at the bump (few runs: x 1.5).
		ceiling, ok := f.c.labelCeiling(probe)
		if !ok {
			t.Fatal("no ceiling after a kill")
		}
		inBucket(t, float64(ceiling), 9.6*float64(GiB)*1.15*1.5)
		// The next check or run of the label at the same --mem is warned.
		check := f.c.Handle(m("op", "check", "agent", "a", "label", "big", "cores", 1.0, "mem", float64(8*GiB)))
		assertContains(t, check["warning"], "was killed for memory")
		r := f.ask(1, m("label", "big", "mem", float64(12*GiB)))
		assertContains(t, r["warning"], "below what big needs")
	}
}

func TestAKillBelowTheCapOrAFailureTeachesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.runs("a", "x")
	f.c.remember(endedEvent("y", "code", 137.0, "signal", 9.0, "mem_peak", float64(GiB))) // killed by hand
	f.c.remember(endedEvent("y", "code", 1.0, "mem_peak", float64(7*GiB)))                // failed
	if got := f.c.peakSamples[anyKey("y")]; len(got) != 0 {
		t.Fatalf("learned %+v", got)
	}
}

func TestTheEndedEventCarriesTheScopesOOMKills(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := f.ask(1, m("label", "oom", "mem", float64(2*GiB)))
	f.c.telGroups[r["id"].(string)] = map[string]bool{"scope": true}
	f.c.cgroupStats = func(string) map[string]int64 { return map[string]int64{"oom_kill": 1, "memory_peak": 2 * GiB} }
	f.release(r, m("code", 137.0, "signal", 9.0))
	var ended map[string]any
	for _, e := range f.history() {
		if e["event"] == "ended" {
			ended = e
		}
	}
	if ended["oom_kill"] != 1.0 {
		t.Fatalf("ended %v", ended)
	}
	if got := f.c.peakSamples[anyKey("oom")]; len(got) != 1 || !got[0].Bump {
		t.Fatalf("learned %+v", got)
	}
}

func TestTheLearnedCPUClaimFollowsANewLevelWithinFiveRuns(t *testing.T) {
	t.Parallel()
	claimAfter := func(old, now float64) float64 {
		f := newFixture(t)
		f.c.runs("a", "x")
		for i := 0; i < 20; i++ {
			f.c.remember(endedEvent("cpu", "cores", 16.0, "cores_peak", old))
		}
		for i := 0; i < 5; i++ {
			f.c.remember(endedEvent("cpu", "cores", 16.0, "cores_peak", now))
		}
		claim, ok := f.c.learnedCores(&Lease{Agent: "a", Label: "cpu", Cores: 16})
		if !ok {
			t.Fatal("no claim")
		}
		return claim
	}
	for _, levels := range [][2]float64{{8, 4}, {4, 8}} {
		steady := levels[1] * (1 + CPULearnMargin)
		if got := claimAfter(levels[0], levels[1]); got < steady/1.15 || got > steady*1.15 {
			t.Fatalf("%v -> %v: claim %v, steady %v", levels[0], levels[1], got, steady)
		}
	}
}

func TestACappedRunRaisesTheCPUClaimAtOnceAndHoldsIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.runs("a", "x")
	x := &Lease{Agent: "a", Label: "capped", Cores: 16}
	for i := 0; i < 10; i++ {
		f.c.remember(endedEvent("capped", "cores", 16.0, "cores_peak", 2.0))
	}
	low, _ := f.c.learnedCores(x)
	assertNear(t, low, 2*(1+CPULearnMargin), 1e-9)
	f.c.remember(endedEvent("capped", "cores", 8.0, "cores_peak", 7.9)) // used all of its 8
	samples := f.c.coresSamples[agentKey("a", "capped")]
	if last := samples[len(samples)-1]; !last.Cap || last.V != 8 {
		t.Fatalf("sample %+v", last)
	}
	for i := 0; i < CPUCapHold; i++ {
		claim, _ := f.c.learnedCores(x)
		if claim < 8 {
			t.Fatalf("after %d runs: %v", i, claim)
		}
		f.c.remember(endedEvent("capped", "cores", 16.0, "cores_peak", 2.0))
	}
	if claim, _ := f.c.learnedCores(x); claim >= 8 {
		t.Fatalf("still held: %v", claim)
	}
	// Saved with the capped flag.
	f.c.saveLearned(true)
	data, _ := os.ReadFile(f.c.learnedPath())
	if !strings.Contains(string(data), `"cap":true`) {
		t.Fatalf("learned.json: %s", data)
	}
}

func TestCoresFarAboveTheLearnedClaimGetAHint(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.runs("a", "x")
	for i := 0; i < CPULearnRuns; i++ {
		f.c.remember(endedEvent("lean", "cores", 8.0, "cores_peak", 1.5))
	}
	check := f.c.Handle(m("op", "check", "agent", "a", "label", "lean", "cores", 8.0, "mem", float64(GiB)))
	assertContains(t, check["warning"], "--cores 8 is over 2x")
	check = f.c.Handle(m("op", "check", "agent", "a", "label", "lean", "cores", 3.0, "mem", float64(GiB)))
	if check["warning"] != nil {
		t.Fatalf("warned: %v", check["warning"])
	}
}

func TestAVersion1SummaryIsReadAndConverted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	v1 := `{"version":1,"through":0,"keys":[{"agent":"a","label":"old","last":5,"runs":[60],` +
		`"peaks":[1073741824,2147483648],"cores":[1.5]}]}`
	if err := os.WriteFile(f.c.learnedPath(), []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}
	c := f.make(Options{})
	c.runs("a", "old")
	if got := c.peakSamples[agentKey("a", "old")]; len(got) != 2 || got[1].V != float64(2*GiB) || got[1].T != 5 {
		t.Fatalf("peaks %+v", got)
	}
	if got := c.coresSamples[agentKey("a", "old")]; len(got) != 1 || got[0].V != 1.5 {
		t.Fatalf("cores %+v", got)
	}
	if !c.learnedDirty {
		t.Fatal("not saved converted")
	}
	c.saveLearned(true)
	data, _ := os.ReadFile(c.learnedPath())
	if !strings.Contains(string(data), `"version":2`) || !strings.Contains(string(data), `"mem":[1073741824,2147483648]`) {
		t.Fatalf("saved %s", data)
	}
}

func TestReportShowsMemoryReservedButUnused(t *testing.T) {
	var records []map[string]any
	for i := 0; i < 3; i++ { // 8G asked, 2G used, for 1 h each
		records = append(records, reportRecord("t", map[string]any{"mu": float64(2 * GiB), "r": 3600.0}))
	}
	row := summarizeJobs(records, "label")[0]
	if row["mem_unused_gib_h"] != 18.0 || row["mem_unused_frac"] != 0.75 {
		t.Fatalf("unused %v %v", row["mem_unused_gib_h"], row["mem_unused_frac"])
	}
	stdoutBuf, _ := captureOutput(t)
	mostUnused([]map[string]any{row}, 5)
	assertContains(t, stdoutBuf.String(), "18.0 GiB-h   75% unused  t")
}

func TestDiskGrowthIsMeasuredCountedLearnedAndAlerted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1e6)
	free := 200 * GiB
	f.c.diskFree = func(string) int64 { return free }
	f.c.mountOf = func(p string) string { return p }
	f.c.Tick()
	disk := func(size int64) map[string]any { return m("disk", m("/w", float64(size))) }
	r := f.ask(1, m("label", "writer"), disk(20*GiB))
	assertEq(t, f.poll(r), "granted")
	f.c.Tick() // baseline
	free -= 90 * GiB
	f.clock.advance(60)
	f.c.Tick()
	free += 30 * GiB // a drop counts at its largest
	f.c.Tick()
	// Wrote past its 20G reservation: admission counts the 90G measured.
	assertEq(t, f.c.reservedDisk("/w"), 90*GiB)
	other := f.ask(1, m("agent", "b", "label", "other"), disk(40*GiB))
	assertEq(t, f.poll(other), "waiting") // 140 free - 90 - 20 margin < 40 (it would start at 20 reserved)
	f.release(other)
	// Under the margin: disk-low, naming the lease.
	free = 10 * GiB
	f.c.Tick()
	i := f.c.findAlert(alertDiskLow, "/w")
	if i < 0 {
		t.Fatalf("alerts %v", f.c.State.Alerts)
	}
	assertContains(t, f.c.State.Alerts[i].Detail, r["id"].(string)+" (writer) +190.0G of 20.0G reserved")
	f.release(r, m("code", 0.0))
	f.c.Tick()
	if f.c.findAlert(alertDiskLow, "/w") >= 0 {
		t.Fatal("alert not cleared")
	}
	var ended map[string]any
	for _, e := range f.history() {
		if e["event"] == "ended" && e["label"] == "writer" {
			ended = e
		}
	}
	if dp, _ := ended["disk_peak"].(map[string]any); dp["/w"] != float64(190*GiB) {
		t.Fatalf("ended %v", ended)
	}
	// Learned per label and mount, suggested by history --peaks, and
	// warned about on the next request.
	est, ok := f.c.diskEstimate(&Lease{Agent: "a", Label: "writer"}, "/w")
	if !ok || est.Recent != float64(190*GiB) {
		t.Fatalf("estimate %+v", est)
	}
	row := peaks(f.history(), "writer", 0)["writer"]
	sd, _ := row["suggest_disk"].(map[string]any)
	inBucket(t, sd["/w"].(float64), float64(190*GiB)*1.15*2)
	free = 1000 * GiB
	check := f.c.Handle(m("op", "check", "agent", "a", "label", "writer", "cores", 1.0, "mem", float64(GiB),
		"disk", m("/w", float64(20*GiB))))
	assertContains(t, check["warning"], "--disk /w:20.0G is below what writer recently wrote there (190.0G)")
}

func TestDiskFarAboveItsLearnedGrowthIsWarned(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.runs("a", "x")
	for i := 0; i < 5; i++ {
		f.c.remember(endedEvent("dl", "disk_peak", map[string]any{"/w": float64(5 * GiB)}))
	}
	x := &Lease{Agent: "a", Label: "dl", Disk: map[string]int64{"/w": 50 * GiB}}
	if w := f.c.sizeWarning(x); !strings.Contains(w, "--disk /w:50.0G is over 2x") {
		t.Fatalf("warning %q", w)
	}
	x.Disk["/w"] = 8 * GiB
	if w := f.c.sizeWarning(x); w != "" {
		t.Fatalf("warning %q", w)
	}
}
