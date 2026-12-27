package main

// Fair share from decayed recent use (#7).

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func closeTo(t *testing.T, got, want float64, msg ...any) {
	t.Helper()
	if math.Abs(got-want) > 1e-6*math.Max(1, math.Abs(want)) {
		t.Fatalf("got %v, want %v %v", got, want, msg)
	}
}

func TestUsageDecaysWithItsHalfLife(t *testing.T) {
	t.Parallel()
	h := 7200.0
	// One core for one half-life: the integral of 2^(-t/h) over [0, h].
	closeTo(t, usedSince(1, h, h), h/math.Ln2/2)
	closeTo(t, usedSince(4, 0, h), 0)
	closeTo(t, decayed(h, h), 0.5)
	closeTo(t, decayed(-5, h), 1)
}

// projectLease is a finished lease of project.
func projectLease(project string, cores float64) *Lease {
	return &Lease{ID: "old", Agent: project, Label: project + " job", Cores: cores, Mem: GiB, Project: project,
		Repo: project, Client: ClientVersion}
}

func TestProjectUsageIsLearnedPersistedAndRebuilt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(100000)
	f.c.loadSamples()
	h := f.c.halfLife()
	f.logEnded(projectLease("heavy", 4), m("run", 3600.0, "code", 0))
	f.logEnded(projectLease("light", 1), m("run", 600.0, "code", 1)) // failed runs used the CPU too
	f.logEnded(projectLease("io", 1), m("run", 3600.0, "code", 0, "io", true))
	want := map[string]float64{"heavy": usedSince(4, 3600, h), "light": usedSince(1, 600, h)}
	used := f.c.projectUsage()
	closeTo(t, used["heavy"], want["heavy"])
	closeTo(t, used["light"], want["light"])
	assertEq(t, used["io"], 0.0)
	// A running lease adds its use so far.
	r := f.ask(2, m("agent", "heavy", "project", "heavy", "repo", "heavy", "client", float64(ClientVersion)))
	assertState(t, r, "granted")
	f.clock.advance(h)
	used = f.c.projectUsage()
	closeTo(t, used["heavy"], want["heavy"]/2+usedSince(2, h, h))
	closeTo(t, used["light"], want["light"]/2)
	f.release(r, m("code", 0))
	// Saved in learned.json; read back by a restarted service.
	f.c.saveLearned(true)
	again := f.make(Options{})
	closeTo(t, again.projectUsage()["heavy"], f.c.projectUsage()["heavy"])
	// Rebuilt from the history when learned.json is gone.
	if err := os.Remove(filepath.Join(f.dir, "learned.json")); err != nil {
		t.Fatal(err)
	}
	rebuilt := f.make(Options{})
	closeTo(t, rebuilt.projectUsage()["heavy"], f.c.projectUsage()["heavy"])
	closeTo(t, rebuilt.projectUsage()["light"], f.c.projectUsage()["light"])
}

func TestFairFactor(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(100000)
	f.c.loadSamples()
	projects := map[string]*projectUse{"a": {}, "b": {}}
	factors := f.c.fairFactors(projects)
	assertEq(t, factors["a"], 1.0) // nothing used: 2^0
	f.logEnded(projectLease("a", 4), m("run", 600.0, "code", 0))
	factors = f.c.fairFactors(projects)
	closeTo(t, factors["a"], 0.25) // all of the use on half the weight: 2^-(1/0.5)
	assertEq(t, factors["b"], 1.0)
	f.logEnded(projectLease("b", 4), m("run", 600.0, "code", 0))
	factors = f.c.fairFactors(projects)
	closeTo(t, factors["a"], 0.5)
	closeTo(t, factors["b"], 0.5)
}

// Two projects equally over their shares with equal surplus: the one with
// more recent use gives a core up first.
func TestPreemptionPrefersTheProjectThatUsedMoreLately(t *testing.T) {
	t.Parallel()
	for _, history := range []bool{false, true} {
		f := newEfix(t)
		f.cores = 12
		a := f.ask(2, 6, "a")
		b := f.ask(2, 6, "b")
		assertFloats(t, f.sizes(a, b), 6, 6)
		if history {
			f.c.log("ended", projectLease("b", 8), m("run", 3600.0, "code", 0))
		}
		f.advance(64, nil)
		assertState(t, f.ask(1, 0, "c"), "granted")
		if history {
			assertFloats(t, f.sizes(a, b), 6, 5)
		} else {
			assertFloats(t, f.sizes(a, b), 5, 6) // line order, as before
		}
	}
}

func TestStatusShowsProjectUsage(t *testing.T) {
	t.Parallel()
	f := newEfix(t)
	f.c.loadSamples()
	f.c.log("ended", projectLease("a", 4), m("run", 3600.0, "code", 0))
	f.ask(2, 0, "a")
	f.ask(2, 0, "b")
	rows := f.c.Handle(m("op", "status"))["projects"].([]map[string]any)
	assertEq(t, rows[0]["name"], "a")
	if fv(rows[0]["usage"]) <= 0 || fv(rows[0]["fair_factor"]) >= 1 || rows[1]["fair_factor"] != 1.0 {
		t.Fatalf("projects %v", rows)
	}
}

func TestUsageHalfLifeConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("usage_half_life = 3600\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertEq(t, loadConfig(path).UsageHalfLife, 3600.0)
	assertEq(t, DefaultElasticConfig().UsageHalfLife, 7200.0)
}
