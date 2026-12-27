package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLabelKinds(t *testing.T) {
	t.Parallel()
	for label, want := range map[string]string{
		"PR 2750 linux cert": "PR # linux cert", "bench 3f9c2ab": "bench #", "go test": "go test",
		"deadbeef": "deadbeef", "feedback loop": "feedback loop", "2750": "2750", "wt-12-r3": "wt-#-r#",
	} {
		if got := labelKind(label); got != want {
			t.Errorf("labelKind(%q) = %q, want %q", label, got, want)
		}
	}
}

func sizedRun(label string, gib, cores float64, at float64) map[string]any {
	return map[string]any{"event": "ended", "code": 0, "run": 120.0, "agent": "a", "label": label, "project": "p",
		"cores": 8.0, "cores_peak": cores, "mem": 16 * float64(GiB), "mem_peak": gib * float64(GiB), "time": at}
}

func TestLabelsThatDifferInNumbersShareTheirHistory(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.c.loadSamples()
	for i, label := range []string{"PR 1 cert", "PR 2 cert", "PR 3 cert", "PR 4 cert", "PR 5 cert"} {
		f.c.remember(sizedRun(label, 2, 3, 1000+float64(i)))
	}
	x := &Lease{Agent: "b", Label: "PR 99 cert", Cores: 8, Mem: 16 * GiB, Client: ClientVersion}
	if got, ok := f.c.learnedCores(x); !ok || got >= 8 {
		t.Fatalf("learned %v %v", got, ok)
	}
	if est, ok := f.c.memEstimate(x); !ok || int64(est.Peak) != 2*GiB {
		t.Fatalf("estimate %+v %v", est, ok)
	}
	if run, from := f.c.estimate("b", "PR 99 cert"); run != 120 || from != "history" {
		t.Fatalf("expect %v %s", run, from)
	}
	// A summary from before kinds gets them from its labels.
	f.c.saveLearned(true)
	path := f.c.learnedPath()
	var disk learnedOnDisk
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &disk); err != nil {
		t.Fatal(err)
	}
	disk.Kinds = false
	keys := []learnedKey{}
	for _, k := range disk.Keys {
		if !strings.Contains(k.Label, "#") {
			keys = append(keys, k)
		}
	}
	disk.Keys = keys
	data, _ = json.Marshal(disk)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.make(Options{}).learnedCores(x); !ok || got >= 8 {
		t.Fatalf("after the upgrade: %v %v", got, ok)
	}
}

func TestSizesAreChosenFromWhatIsKnown(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	size := func(label, repo string) reply {
		return f.c.Handle(m("op", "size", "agent", "b", "label", label, "repo", repo))
	}
	r := size("new", "elsewhere")
	assertEq(t, r["cores"], any(AutoCores))
	assertEq(t, r["mem"], any(AutoMem))
	assertEq(t, r["mem_from"], any("default"))
	f.c.loadSamples()
	for i := 0; i < CPULearnRuns; i++ {
		f.c.remember(sizedRun("build", 1, 2.5, 1000+float64(i)))
	}
	r = size("build", "elsewhere")
	assertEq(t, r["cores"], any(3.0))
	assertEq(t, r["cores_from"], any("label"))
	if mem := r["mem"].(int64); mem < 2*GiB || mem > 4*GiB {
		t.Fatalf("mem %v", r)
	}
	assertEq(t, size("new", "p")["mem_from"], any("project"))
	// Runs that used all they had ask for twice as much next time.
	for i := 0; i < CPULearnRuns; i++ {
		e := sizedRun("capped", 1, 2, 2000+float64(i))
		e["cores"] = 2.0
		f.c.remember(e)
	}
	if got := size("capped", "elsewhere")["cores"].(float64); got < 4 {
		t.Fatalf("capped label got %v cores", got)
	}
	// Never more than the machine leases.
	f.c.remember(sizedRun("huge", 100, 100, 3000))
	r = size("huge", "elsewhere")
	if r["mem"].(int64) > 16*GiB || r["cores"].(float64) > 8 {
		t.Fatalf("over capacity: %v", r)
	}
}

func TestCheckWithoutSizesAsksForThem(t *testing.T) {
	_, errs := captureOutput(t)
	calls := fakeCall(t, func(req map[string]any) map[string]any {
		if req["op"] == "size" {
			return map[string]any{"cores": 3.0, "cores_from": "label", "mem": float64(2 * GiB), "peak": float64(GiB), "mem_from": "project"}
		}
		return map[string]any{"ok": true}
	})
	if code := run([]string{"--as", "a", "check", "--label", "x"}); code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	got := (*calls)[1]
	assertEq(t, got["cores"], any(3.0))
	assertEq(t, got["mem"], any(2*GiB))
	assertContains(t, errs.String(), "--cores 3 (from its earlier runs), --mem 2.0G (from this project's runs)")
}

func TestHostSamplesOnceAMinute(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.clock.freezeMono(100)
	cpu := 0.0
	f.c.sliceCPU = func() map[string]float64 { return map[string]float64{AgentsSlice: cpu} }
	f.c.Tick()
	f.setBusy(4)
	for range 12 {
		f.clock.advance(10)
		f.clock.advanceMono(10)
		cpu += 20
		f.c.Tick()
	}
	samples := readHistory(0, filepath.Join(f.dir, "host.jsonl"))
	assertEq(t, len(samples), 2)
	assertEq(t, samples[1]["agents_slice"], any(2.0))
	assertEq(t, fv(samples[1]["busy"]) > 0, true)
	for _, e := range f.history() {
		if e["event"] == "host" {
			t.Fatal("host samples are in the job history")
		}
	}
}

func TestHoldersHearOfWaitersOncePerInterval(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1e6)
	f.ask(8, m("agent", "holder"))
	f.setBusy(8)
	for _, who := range []string{"b", "c"} {
		r := f.ask(8, m("agent", who))
		f.age(r, NudgeAfter+1, "asked")
		f.c.Tick()
		f.c.State.Queue = f.c.State.Queue[:0]
	}
	assertEq(t, messagesTo(f, "holder", "has waited"), 1)
	f.clock.advance(NudgeEvery + 1)
	f.age(f.ask(8, m("agent", "d")), NudgeAfter+1, "asked")
	f.c.Tick()
	assertEq(t, messagesTo(f, "holder", "has waited"), 2)
}
