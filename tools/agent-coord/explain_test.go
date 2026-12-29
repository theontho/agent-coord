package main

// agent-coord why and check --explain (#23).

import (
	"encoding/json"
	"strings"
	"testing"
)

func rulesOf(t *testing.T, r reply) map[string]Rule {
	t.Helper()
	out := map[string]Rule{}
	rules, ok := r["rules"].([]Rule)
	if !ok {
		t.Fatalf("no rules in %v", r)
	}
	for _, rule := range rules {
		out[rule.Rule] = rule
	}
	return out
}

func TestWhyListsEveryRuleHoldingARequestBack(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	holder := f.ask(6, m("agent", "bob", "label", "build", "mem", gib(12), "locks", []any{"gpu"}, "expect", 600.0))
	assertState(t, holder, "granted")
	f.setBusy(6)
	f.available = 8 * GiB
	f.configure(8, 16, func(int) int64 { return 6 * GiB })
	f.clock.advance(120)
	r := f.ask(4, m("agent", "alice", "label", "train", "mem", gib(8), "locks", []any{"gpu"}))
	assertState(t, r, "waiting")
	behind := f.ask(1, m("agent", "carol", "mem", gib(1)))
	assertState(t, behind, "granted") // backfilled: fits and leaves the head its room

	w := f.c.Handle(m("op", "why", "id", r["id"]))
	rules := rulesOf(t, w)
	assertStrings(t, strList(w["blocking"]), []string{"lock:gpu", "cores", "memory"})
	assertEq(t, w["starts_now"], false)
	assertEq(t, w["state"], "waiting")
	for _, name := range []string{"exclusive", "size", "headroom", "line", "fair-share"} {
		if !rules[name].OK {
			t.Fatalf("%s should pass: %+v", name, rules[name])
		}
	}
	assertContains(t, rules["lock:gpu"].Detail, "gpu is held by bob's lease")
	assertContains(t, rules["cores"].Detail, "need 4, 1.0 of 8 cores free")
	assertContains(t, rules["memory"].Detail, "need 8.0G: 3.0G free by reservation")
	// The holders responsible, with their predicted ends.
	h := rules["cores"].Holders[0]
	assertEq(t, h.ID, holder["id"].(string))
	assertEq(t, h.Until, 100600.0)
	assertEq(t, rules["lock:gpu"].Holders[0].ID, holder["id"].(string))
	// It starts once the holder ends, and something elsewhere might be sooner.
	assertEq(t, w["expected_start"], 100600.0)
	assertContains(t, strings.Join(strList(w["suggestions"]), "\n"), "check --hosts")
	assertContains(t, strings.Join(strList(w["suggestions"]), "\n"), "--cores 1:4")

	// A request behind it is held by the line as well.
	third := f.ask(4, m("agent", "dave", "mem", gib(1)))
	line := rulesOf(t, f.c.Handle(m("op", "why", "id", third["id"])))["line"]
	assertEq(t, line.OK, false)
	assertContains(t, line.Detail, "1 request(s) ahead; head "+r["id"].(string))

	// Running and unknown leases.
	assertEq(t, f.c.Handle(m("op", "why", "id", holder["id"]))["state"], "granted")
	assertError(t, f.c.Handle(m("op", "why", "id", "L999")))
}

// The first rule explain fails is the one why() reports.
func TestExplainAgreesWithWhy(t *testing.T) {
	kinds := map[string]string{"mem": "memory", "available": "memory", "too-big": "size", "disk": "disk:/data",
		"mem-pressure": "pressure", "io-pressure": "pressure"}
	cases := map[string]func(f *fixture) *Lease{
		"cores": func(f *fixture) *Lease {
			f.ask(6)
			f.setBusy(6)
			return &Lease{Agent: "x", Cores: 4, Mem: GiB}
		},
		"memory": func(f *fixture) *Lease {
			f.ask(1, m("mem", gib(14)))
			return &Lease{Agent: "x", Cores: 1, Mem: 8 * GiB}
		},
		"lock": func(f *fixture) *Lease {
			f.ask(1, m("locks", []any{"vm"}))
			return &Lease{Agent: "x", Cores: 1, Mem: GiB, Locks: []string{"vm"}}
		},
		"exclusive": func(f *fixture) *Lease {
			f.ask(1)
			return &Lease{Agent: "x", Cores: 1, Mem: GiB, Exclusive: true}
		},
		"too big": func(f *fixture) *Lease { return &Lease{Agent: "x", Cores: 64, Mem: GiB} },
		"headroom": func(f *fixture) *Lease {
			f.ask(6)
			return &Lease{Agent: "x", Cores: 1, Mem: GiB, Headroom: 3}
		},
		"disk": func(f *fixture) *Lease {
			f.c.diskFree = func(string) int64 { return 30 * GiB }
			f.c.mountOf = func(string) string { return "/data" }
			return &Lease{Agent: "x", Cores: 1, Mem: GiB, Disk: map[string]int64{"/data": 20 * GiB}}
		},
		"pressure": func(f *fixture) *Lease {
			f.c.pressure = &HostPressure{Memory: &PSI{Some10: 50}}
			f.ask(6)
			return &Lease{Agent: "x", Cores: 4, Mem: 2 * GiB}
		},
		"nothing": func(f *fixture) *Lease { return &Lease{Agent: "x", Cores: 1, Mem: GiB} },
	}
	for name, setup := range cases {
		f := newFixture(t)
		req := setup(f)
		kind, _ := f.c.why(req)
		if k, ok := kinds[kind]; ok {
			kind = k
		}
		first := ""
		for _, rule := range f.c.explainRules(req) {
			if !rule.OK {
				first = rule.Rule
				break
			}
		}
		assertEq(t, first, kind, name)
	}
}

func TestCheckExplainSuggestsASmallerMemFromTheLabel(t *testing.T) {
	f := newFixture(t)
	x := &Lease{ID: "old", Agent: "a", Label: "suite", Cores: 1, Mem: GiB}
	for i := 0; i < 3; i++ {
		f.logEnded(x, m("run", 60.0, "code", 0, "mem_peak", gib(2)))
	}
	f.ask(1, m("agent", "b", "mem", gib(10)))
	f.available = 64 * GiB
	c := f.c.Handle(m("op", "check", "agent", "a", "label", "suite", "cores", 1.0, "mem", gib(12), "explain", true))
	assertEq(t, c["ok"], false)
	assertStrings(t, strList(c["blocking"]), []string{"memory"})
	assertContains(t, strings.Join(strList(c["suggestions"]), "\n"), "--mem 3.2G (its label's learned estimate: peak 2.0G over 3 run(s))")
	// Without --explain the reply is as before.
	plain := f.c.Handle(m("op", "check", "agent", "a", "cores", 1.0, "mem", gib(12)))
	if _, ok := plain["rules"]; ok {
		t.Fatalf("rules without --explain: %v", plain)
	}
}

// serveFixture answers CLI requests from the fixture, through JSON as over
// the socket.
func serveFixture(t *testing.T, f *fixture) {
	fakeCall(t, func(req map[string]any) map[string]any {
		data, _ := json.Marshal(req)
		var decoded map[string]any
		_ = json.Unmarshal(data, &decoded)
		r := f.c.Handle(decoded)
		data, _ = json.Marshal(r)
		var out map[string]any
		_ = json.Unmarshal(data, &out)
		return out
	})
}

func TestWhyAndCheckExplainText(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	f.ask(6, m("agent", "bob", "label", "build", "expect", 600.0))
	f.setBusy(6)
	f.clock.advance(120) // past its warmup
	r := f.ask(4, m("agent", "alice", "label", "train"))
	serveFixture(t, f)
	stdoutBuf, _ := captureOutput(t)
	assertEq(t, run([]string{"why", r["id"].(string)}), 0)
	text := stdoutBuf.String()
	for _, want := range []string{
		r["id"].(string) + " (alice: train): held back by cores",
		"FAIL  cores        need 4, 2.0 of 8 cores free",
		"ok    memory",
		"L1 (bob: build) 6 cores, 1.0G, predicted to end",
		"expected start ~8m (estimate), from explicit",
		"to start sooner:",
		"  --cores 2:4 would start with 2 cores now",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in\n%s", want, text)
		}
	}
	stdoutBuf.Reset()
	assertEq(t, run([]string{"check", "--cores", "4", "--mem", "1G", "--explain"}), 1)
	assertContains(t, stdoutBuf.String(), "this request: held back by cores\n")
	stdoutBuf.Reset()
	assertEq(t, run([]string{"why", "--json", r["id"].(string)}), 0)
	var decoded map[string]any
	if err := json.Unmarshal(stdoutBuf.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	assertEq(t, decoded["starts_now"], false)
}

func TestWhyAgainstAnOlderService(t *testing.T) {
	fakeCall(t, func(map[string]any) map[string]any { return nil })
	old := callFn
	callFn = func(map[string]any, string, float64, bool) (map[string]any, error) {
		return nil, &exitError{msg: `agent-coord: unknown op "why"`, code: 1, service: true}
	}
	t.Cleanup(func() { callFn = old })
	_, stderrBuf := captureOutput(t)
	assertEq(t, run([]string{"why", "L1"}), 1)
	assertContains(t, stderrBuf.String(), "older than this client")
}

// A lock cooling after an unclean loss shows in why, and the request is
// expected to start when it has cooled.
func TestWhyShowsACoolingLock(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	f.c.cool("gpu", "holder died")
	r := f.ask(1, m("locks", []any{"gpu"}))
	assertState(t, r, "waiting")
	w := f.c.Handle(m("op", "why", "id", r["id"]))
	rule := rulesOf(t, w)["lock:gpu"]
	assertEq(t, rule.OK, false)
	assertContains(t, rule.Detail, "gpu is cooling (holder died")
	assertEq(t, w["expected_start"], 100000+DefaultLockDelay)
	assertEq(t, w["expected_source"], "lock-cooling")
}

func TestExplainSmallMatchesWhyForDiskSlotAndLearnedNeed(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1000)
	f.c.hooks.exclusiveIdle = func(*Lease, string, float64) (bool, bool) { return true, true }
	f.ask(4, m("agent", "ex", "label", "solo", "exclusive", true))

	// Disk-slot request with small cores/mem must be blocked by exclusiveRule, matching why().
	diskSlotReq := &Lease{Agent: "b", Cores: 1, Mem: GiB, DiskSlotSize: 10 * GiB}
	whyKind, _ := f.c.why(diskSlotReq)
	assertEq(t, whyKind, "exclusive")
	assertEq(t, f.c.exclusiveRule(diskSlotReq).OK, false)

	// Learned small request (large raw --cores/--mem, small learned need) passes idle exclusive.
	old := &Lease{ID: "Lold", Agent: "c", Label: "tiny-learned", Cores: 4, Mem: 12 * GiB}
	for range CPULearnRuns {
		f.logEnded(old, m("run", 120.0, "code", 0, "cores_peak", 0.5, "mem_peak", gib(1)/2))
	}
	f.c.samples = nil
	learnedReq := &Lease{Agent: "c", Label: "tiny-learned", Cores: 4, Mem: 12 * GiB}
	whyKind, _ = f.c.why(learnedReq)
	assertEq(t, whyKind, "")
	assertEq(t, f.c.exclusiveRule(learnedReq).OK, true)
}

func TestExplainCoresRuleMatchesShareHold(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(1000)
	f.c.config.ShareCPU = 1

	// Busy host above ShareGate * cores: Shared request is held by shareHold.
	f.setBusy(7.5)
	req := &Lease{Agent: "a", Cores: 4, Mem: GiB, Shared: true, Asked: 1000}
	whyKind, whyReason := f.c.why(req)
	assertEq(t, whyKind, "cores")
	rule := f.c.coresRule(req)
	assertEq(t, rule.OK, false)
	assertEq(t, rule.Detail, whyReason)

	// Host well below ShareGate: Shared request asking for more than remaining limit still passes shareHold.
	f.setBusy(4.0)
	reqLarge := &Lease{Agent: "a", Cores: 6, Mem: GiB, Shared: true, Asked: 1000}
	whyKind, _ = f.c.why(reqLarge)
	assertEq(t, whyKind, "")
	assertEq(t, f.c.coresRule(reqLarge).OK, true)
}
