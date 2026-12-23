package main

import (
	"strings"
	"testing"
)

func TestProjectSliceNames(t *testing.T) {
	for project, want := range map[string]string{
		"agent-coord":  `leases-agent\x2dcoord.slice`,
		"":             "leases-default.slice",
		"/":            "leases-default.slice",
		"a/b c":        `leases-a-b\x20c.slice`,
		".hidden":      `leases-\x2ehidden.slice`,
		"v1.2_x:y":     "leases-v1.2_x:y.slice",
		"café":         `leases-caf\xc3\xa9.slice`,
		"evil$(x)\n;*": `leases-evil\x24\x28x\x29\x0a\x3b\x2a.slice`,
	} {
		got := projectSlice(project)
		if got != want {
			t.Errorf("%q: %s, want %s", project, got, want)
		}
		if !anySlice.MatchString(got) {
			t.Errorf("%q: %s is not a slice name the client takes", project, got)
		}
	}
	long := projectSlice(strings.Repeat("é", 200))
	other := projectSlice(strings.Repeat("é", 199) + "e")
	if len(long) > 255 || long == other || !anySlice.MatchString(long) || strings.Contains(long, `\x_`) {
		t.Errorf("long names: %s (%d bytes) vs %s", long, len(long), other)
	}
	for _, bad := range []string{"leases.slice", "leases-a.scope", "../x.slice", "leases-a b.slice"} {
		if anySlice.MatchString(bad) {
			t.Errorf("anySlice took %q", bad)
		}
	}
	if sliceWeight(1) != 100 || sliceWeight(2.5) != 250 || sliceWeight(0.001) != 1 || sliceWeight(1000) != 10000 {
		t.Error("sliceWeight")
	}
}

type propertyCall struct{ unit, assignment string }

func TestLeasesGoInProjectSlicesWeightedByProject(t *testing.T) {
	f := newEfix(t)
	f.c.delegation = func() DelegationInfo { return DelegationInfo{} } // no host-specific IO properties
	var calls []propertyCall
	failing := map[string]bool{}
	f.c.setProperty = func(unit, assignment string) bool {
		calls = append(calls, propertyCall{unit, assignment})
		return !failing[unit]
	}
	a := f.ask(2, 0, "p", m("scoped", true))
	b := f.ask(1, 0, "q", m("scoped", true, "idle", true))
	c := f.ask(1, 0, "r") // an older client, or no systemd scope: no slice
	assertEq(t, f.lease(a).Slice, "leases-p.slice")
	assertEq(t, f.lease(a).CPUWeight, "100")
	assertEq(t, f.lease(b).CPUWeight, "idle")
	assertEq(t, f.ticket(a)["slice"], any("leases-p.slice"))
	assertEq(t, f.lease(c).Slice, "")
	if _, ok := f.ticket(c)["slice"]; ok {
		t.Error("a slice for an unscoped lease")
	}
	f.c.Tick()
	want := []propertyCall{
		{"agents.slice", "MemoryLow=" + itoa(int(0.20*float64(f.c.memTotal())))},
		{"leases-p.slice", "CPUWeight=100"},
		{"leases-q.slice", "CPUWeight=100"},
		{"leases.slice", "CPUWeight=20"},
	}
	assertEq(t, len(calls), len(want))
	for i := range want {
		assertEq(t, calls[i], want[i])
	}
	f.c.Tick() // nothing changed: nothing set
	assertEq(t, len(calls), 4)

	// A config change re-weights the slices in use and updates agents.slice MemoryLow;
	// overcommitted values (> 0.50) are rejected and keep the default.
	f.writeConfig("lease_cpu_weight = 5\nagents_memory_low = 0.25\n[projects.q]\nweight = 3\n")
	failing["leases.slice"] = true
	calls = nil
	f.c.Tick()
	assertEq(t, len(calls), 3)
	assertEq(t, calls[0], propertyCall{"agents.slice", "MemoryLow=" + itoa(int(0.25*float64(f.c.memTotal())))})
	assertEq(t, calls[1], propertyCall{"leases-q.slice", "CPUWeight=300"})
	assertEq(t, calls[2], propertyCall{"leases.slice", "CPUWeight=5"})
	f.now += 10
	f.c.Tick() // a failure is retried after SliceRetry, not every sample
	assertEq(t, len(calls), 3)
	delete(failing, "leases.slice")
	f.now += SliceRetry
	f.c.Tick()
	assertEq(t, len(calls), 4)

	status := f.c.Handle(m("op", "status"))
	for _, l := range status["leases"].([]map[string]any) {
		switch l["id"] {
		case a["id"]:
			assertEq(t, l["slice_weight"], any(100))
		case b["id"]:
			assertEq(t, l["slice_weight"], any(300))
			assertEq(t, l["cpu_weight"], any("idle"))
		}
	}

	// Rejecting agents_memory_low > 0.50 keeps protection well under RAM.
	f.writeConfig("agents_memory_low = 0.8\n")
	calls = nil
	f.c.Tick()
	assertEq(t, f.c.config.AgentsMemoryLow, 0.20)
	assertEq(t, len(f.c.config.Errors) > 0, true)
	assertEq(t, calls[0], propertyCall{"agents.slice", "MemoryLow=" + itoa(int(0.20*float64(f.c.memTotal())))})
}

func TestRunPutsItsScopeInTheGrantedSlice(t *testing.T) {
	for _, linux := range []bool{true, false} {
		useGOOS(t, map[bool]string{true: "linux", false: "darwin"}[linux])
		setConst(t, &hasScopesFn, func() bool { return linux })
		setConst(t, &RuntimeDir, t.TempDir())
		var watched []string
		setConst(t, &watchOOMFn, func(pid int, scope string, stop <-chan struct{}) *oomWatch {
			watched = append(watched, scope)
			w := &oomWatch{done: make(chan struct{}), kills: 1, peak: 2 * GiB}
			close(w.done)
			return w
		})
		calls := fakeCall(t, func(req map[string]any) map[string]any {
			if req["op"] == "acquire" {
				return map[string]any{"id": "L1", "state": "granted", "slice": `leases-p\x2dq.slice`}
			}
			return map[string]any{}
		})
		var opts SpawnOptions
		setConst(t, &spawnFn, func(cmd []string, c float64, mem int64, e []string, o SpawnOptions) (child, func(), error) {
			opts = o
			return fakeChild{-9}, nil, nil
		})
		setConst(t, &noCoreDumpsFn, func() {})
		_, errs := captureOutput(t)
		code := run([]string{"--as", "a", "run", "--cores=1", "--mem=2G", "--label=x", "--idle", "--", "true"})
		acquire := (*calls)[0]
		if acquire["scoped"] != linux || acquire["idle"] != true {
			t.Fatalf("acquire %v", acquire)
		}
		if opts.Slice != `leases-p\x2dq.slice` || !opts.Idle {
			t.Errorf("spawn options %+v", opts)
		}
		var release map[string]any
		for _, c := range *calls {
			if c["op"] == "release" {
				release = c
			}
		}
		if linux {
			// The kernel OOM-killed the scope: the whole job, reported as such.
			if code != 137 || release["why"] != "oom" || len(watched) != 1 ||
				!strings.Contains(errs.String(), "killed at --mem 2.0G (peak 2.0G)") {
				t.Errorf("exit %d, release %v, watched %v, stderr %s", code, release, watched, errs)
			}
		} else if release["why"] != nil || len(watched) != 0 {
			t.Errorf("release %v, watched %v", release, watched)
		}
	}
}
