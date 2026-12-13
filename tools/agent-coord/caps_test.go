package main

import (
	"math"
	"os"
	"strings"
	"testing"
	"unsafe"
)

func kinds(actions []CapAction) []string {
	out := []string{}
	for _, a := range actions {
		out = append(out, a.Kind)
	}
	return out
}

func equalKinds(t *testing.T, actions []CapAction, want ...string) {
	t.Helper()
	got := kinds(actions)
	if len(got) != len(want) {
		t.Fatalf("actions %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("actions %v, want %v", got, want)
		}
	}
}

func one(cpu float64, mem int64) map[any]ProcSample { return map[any]ProcSample{1: {cpu, mem}} }

func TestLeaseCapsWarnsOnceOverMemThenTermsAndKillsPastTheMargin(t *testing.T) {
	caps := newLeaseCaps(2, GiB, 8)
	equalKinds(t, caps.Step(0, one(0, GiB/2)))
	equalKinds(t, caps.Step(1, one(0, GiB+1)), "warn")
	equalKinds(t, caps.Step(2, one(0, GiB+2)))
	// Summed over the tree.
	equalKinds(t, caps.Step(3, map[any]ProcSample{1: {0, GiB / 2}, 2: {0, GiB}}), "term")
	if caps.Peak != GiB+GiB/2 {
		t.Fatalf("peak %d", caps.Peak)
	}
	equalKinds(t, caps.Step(4, one(0, 0)))
	equalKinds(t, caps.Step(3+capsMemGrace, one(0, 0)), "kill")
	equalKinds(t, caps.Step(20, map[any]ProcSample{})) // nothing left to kill
}

func TestLeaseCapsMarginIsConfigurableAndNeverBelowMem(t *testing.T) {
	saved := DarwinMemKill
	defer func() { DarwinMemKill = saved }()
	DarwinMemKill = 0.5
	if got := newLeaseCaps(1, GiB, 8).KillAt; got != GiB {
		t.Fatalf("kill at %d", got)
	}
	DarwinMemKill = 2.0
	if got := newLeaseCaps(1, GiB, 8).KillAt; got != 2*GiB {
		t.Fatalf("kill at %d", got)
	}
}

// runFor feeds one sample a second of a tree wanting demand cores, which
// gets Duty of it.
func runFor(caps *LeaseCaps, start float64, seconds int, demand, cpu float64) ([]CapAction, float64, float64) {
	var actions []CapAction
	t := start
	for i := 0; i < seconds; i++ {
		t++
		cpu += demand * caps.Duty
		actions = append(actions, caps.Step(t, one(cpu, 0))...)
	}
	return actions, cpu, t
}

func TestLeaseCapsBriefBurstsAreNotThrottled(t *testing.T) {
	caps := newLeaseCaps(2, GiB, 8)
	caps.Step(0, one(0, 0))
	actions, cpu, now := runFor(caps, 0, 2, 6, 0) // 12 + 8 core-s in 10 s
	more, _, _ := runFor(caps, now, 8, 1, cpu)
	equalKinds(t, append(actions, more...))
	if caps.Duty != 1.0 {
		t.Fatalf("duty %v", caps.Duty)
	}
}

func TestLeaseCapsSustainedOveruseIsThrottledThenReleased(t *testing.T) {
	caps := newLeaseCaps(2, GiB, 8)
	caps.Step(0, one(0, 0))
	actions, cpu, now := runFor(caps, 0, 12, 8, 0)
	equalKinds(t, actions, "throttle")
	actions, cpu, now = runFor(caps, now, 20, 8, cpu)
	equalKinds(t, actions)
	if math.Abs(caps.Duty*8-2) > 0.2 {
		t.Fatalf("duty %v: not back to its 2 cores", caps.Duty)
	}
	actions, _, _ = runFor(caps, now, 10, 1, cpu)
	equalKinds(t, actions, "unthrottle")
	if caps.Duty != 1.0 {
		t.Fatalf("duty %v", caps.Duty)
	}
}

func TestLeaseCapsExitedAndNewProcessesDoNotCountAsCPU(t *testing.T) {
	caps := newLeaseCaps(1, GiB, 8)
	caps.Step(0, one(100, 0))
	for i := 1; i < 15; i++ { // a new process each second, with prior CPU time
		caps.Step(float64(i), map[any]ProcSample{i + 1: {500, 0}})
	}
	if caps.Duty != 1.0 {
		t.Fatalf("duty %v", caps.Duty)
	}
}

func TestLeaseCapsWholeMachineLeaseIsNeverThrottled(t *testing.T) {
	caps := newLeaseCaps(8, GiB, 8)
	caps.Step(0, one(0, 0))
	actions, _, _ := runFor(caps, 0, 30, 8, 0)
	equalKinds(t, actions)
}

func TestLeaseCapsMemoryPenaltyTiersThrottleBeforeKillAndDecay(t *testing.T) {
	caps := newLeaseCaps(8, GiB, 8) // whole-machine lease: CPU never throttles, memory tiers still apply
	caps.MemPolicy = PenaltyPolicy{Threshold: 1.0, After: 1.0, Decay: 100.0}
	caps.MemTiers = []PenaltyTier{{0.8, 30}, {0.5, 60}, {0.3, 120}}

	// Brief 1s spike over --mem warns once without entering a penalty tier.
	equalKinds(t, caps.Step(0, one(0, GiB/2)))
	equalKinds(t, caps.Step(1, one(0, GiB+GiB/8)), "warn") // +0.125 badness
	if caps.Duty != 1.0 || caps.MemPenalty.Tier != 0 {
		t.Fatalf("brief spike entered tier: duty=%v tier=%d", caps.Duty, caps.MemPenalty.Tier)
	}

	// Sustained 1.125x --mem (below KillAt=1.2x) accrues badness and enters P1 (80% duty).
	var got []CapAction
	now := 1.0
	for i := 0; i < 8; i++ {
		now++
		got = append(got, caps.Step(now, one(0, GiB+GiB/8))...)
	}
	equalKinds(t, got, "penalty")
	if caps.MemPenalty.Tier != 1 || caps.Duty != 0.8 {
		t.Fatalf("expected P1 (duty 0.8), got tier=%d duty=%v", caps.MemPenalty.Tier, caps.Duty)
	}

	// Tier holds for its 30 s duration, then lifts when time passes.
	now += 30
	equalKinds(t, caps.Step(now, one(0, GiB/2)), "penalty-lifted")
	if caps.MemPenalty.Tier != 0 || caps.MemPenalty.Level != 1 || caps.Duty != 1.0 {
		t.Fatalf("after lift: tier=%d level=%d duty=%v", caps.MemPenalty.Tier, caps.MemPenalty.Level, caps.Duty)
	}

	// Second sustained offence escalates to P2 (50% duty).
	got = nil
	for i := 0; i < 8; i++ {
		now++
		got = append(got, caps.Step(now, one(0, GiB+GiB/8))...)
	}
	equalKinds(t, got, "penalty")
	if caps.MemPenalty.Tier != 2 || caps.Duty != 0.5 {
		t.Fatalf("expected P2 (duty 0.5), got tier=%d duty=%v", caps.MemPenalty.Tier, caps.Duty)
	}

	// After P2 lifts and stays calm past Decay, offence level decays.
	now += 60
	equalKinds(t, caps.Step(now, one(0, GiB/2)), "penalty-lifted")
	now += 100
	equalKinds(t, caps.Step(now, one(0, GiB/2)), "penalty-decayed")
	if caps.MemPenalty.Level != 1 {
		t.Fatalf("expected decayed level 1, got %d", caps.MemPenalty.Level)
	}

	// Crossing KillAt still sends TERM immediately.
	equalKinds(t, caps.Step(now+1, one(0, GiB+GiB/2)), "term")
}

func TestLeaseCapsMemoryPenaltyCombinesWithCPUThrottle(t *testing.T) {
	caps := newLeaseCaps(2, GiB, 8)
	caps.MemPolicy = PenaltyPolicy{Threshold: 1.0, After: 0.5, Decay: 100.0}
	caps.MemTiers = []PenaltyTier{{0.8, 30}, {0.5, 60}, {0.3, 120}}
	caps.Step(0, one(0, GiB+GiB/8))
	for i := 1; i <= 5; i++ {
		caps.Step(float64(i), one(0, GiB+GiB/8))
	}
	if caps.MemPenalty.Tier != 1 || caps.Duty != 0.8 {
		t.Fatalf("expected P1 duty 0.8, got tier=%d duty=%v", caps.MemPenalty.Tier, caps.Duty)
	}
	// Exceeding CPU quota while in P1 takes the stricter (lower) duty.
	_, _, now := runFor(caps, 5, 12, 8, 0)
	if !caps.Throttled || caps.Duty >= 0.8 {
		t.Fatalf("expected CPU throttle tighter than P1, throttled=%v duty=%v", caps.Throttled, caps.Duty)
	}
	// When CPU demand drops, CPU unthrottles while P1 still caps duty at 0.8.
	runFor(caps, now, 10, 0.5, 100)
	if caps.Throttled || caps.Duty != 0.8 {
		t.Fatalf("expected P1 duty 0.8 after CPU unthrottle, throttled=%v duty=%v", caps.Throttled, caps.Duty)
	}
}

func TestDarwinLowPriorityNeverBackground(t *testing.T) {
	var warned []string
	warn := func(s string) { warned = append(warned, s) }
	for qos, want := range map[string]string{
		"":            "nice -n 19 make",
		"off":         "nice -n 19 make",
		"utility":     "nice -n 19 taskpolicy -c utility make",
		" Utility ":   "nice -n 19 taskpolicy -c utility make",
		"background":  "nice -n 19 make",
		"maintenance": "nice -n 19 make",
		"-b":          "nice -n 19 make",
	} {
		warned = nil
		got := strings.Join(darwinLowPriority([]string{"make"}, qos, warn), " ")
		if got != want {
			t.Errorf("qos %q: %q, want %q", qos, got, want)
		}
		if strings.Contains(got, "-b") || strings.Contains(got, "background") {
			t.Errorf("qos %q: background priority in %q", qos, got)
		}
		bad := qos == "background" || qos == "maintenance" || qos == "-b"
		if bad != (len(warned) == 1) {
			t.Errorf("qos %q: warnings %v", qos, warned)
		}
	}
}

// checkLaunchdPlist fails a property list that sets background priority or
// leaves ProcessType to launchd's default (#26).
func checkLaunchdPlist(t *testing.T, name, plist, wantType string) {
	t.Helper()
	for _, key := range darwinForbiddenPlistKeys {
		if strings.Contains(plist, "<key>"+key+"</key>") {
			t.Errorf("%s sets %s", name, key)
		}
	}
	for _, kind := range darwinForbiddenProcessTypes {
		if strings.Contains(plist, "<string>"+kind+"</string>") {
			t.Errorf("%s uses ProcessType %s", name, kind)
		}
	}
	if strings.Contains(plist, "taskpolicy") {
		t.Errorf("%s runs taskpolicy", name)
	}
	if !strings.Contains(plist, "<key>ProcessType</key><string>"+wantType+"</string>") &&
		!strings.Contains(plist, "<key>ProcessType</key>\n\t<string>"+wantType+"</string>") {
		t.Errorf("%s: no ProcessType %s:\n%s", name, wantType, plist)
	}
}

func TestLaunchdPlistsNeverBackground(t *testing.T) {
	detached := launchdPlist("agent-coord-run-x", []string{"/bin/agent-coord", "run", "--", "make"},
		"/tmp", "/tmp/log", map[string]string{"PATH": "/usr/bin", "AGENT_COORD_DARWIN_QOS": "utility"})
	checkLaunchdPlist(t, "detached run plist", detached, launchdRunProcessType)
	service, err := os.ReadFile("com.theontho.agent-coord.plist")
	if err != nil {
		t.Fatal(err)
	}
	checkLaunchdPlist(t, "service plist", string(service), "Interactive")
}

func TestWindowsCPURate(t *testing.T) {
	defer func(w float64) { WindowsCPUWeight = w }(WindowsCPUWeight)
	WindowsCPUWeight = 2
	if r, ok := windowsCPURate(4, 16, false, false); !ok || r != (jobCPURateControl{0x1 | 0x2, 2}) {
		t.Fatalf("weight: %+v %v", r, ok)
	}
	// A lease of every core still gets its weight (work conserving).
	if r, ok := windowsCPURate(16, 16, false, false); !ok || r.Value != 2 {
		t.Fatalf("whole machine weight: %+v %v", r, ok)
	}
	if r, _ := windowsCPURate(4, 16, true, false); r.Value != 1 {
		t.Fatalf("--idle weight %+v", r)
	}
	for in, want := range map[float64]uint32{0: 1, -3: 1, 5: 5, 9: 9, 40: 9, 2.6: 3} {
		WindowsCPUWeight = in
		if r, _ := windowsCPURate(4, 16, false, false); r.Value != want {
			t.Errorf("weight %v -> %d, want %d", in, r.Value, want)
		}
	}
	if r, ok := windowsCPURate(4, 16, false, true); !ok || r != (jobCPURateControl{0x1 | 0x4, 2500}) {
		t.Fatalf("hard cap: %+v %v", r, ok)
	}
	if r, _ := windowsCPURate(0.0001, 16, false, true); r.Value != 1 {
		t.Fatalf("tiny cap %+v", r)
	}
	if _, ok := windowsCPURate(16, 16, false, true); ok {
		t.Fatal("a hard cap of every core is no cap")
	}
}

func TestWindowsHardCapForTimingNeighbours(t *testing.T) {
	status := func(leases ...map[string]any) map[string]any {
		out := []any{}
		for _, l := range leases {
			out = append(out, l)
		}
		return map[string]any{"leases": out}
	}
	plain := map[string]any{"id": "L1", "exclusive": false, "headroom": 0.0}
	if windowsHardCap("", status(plain), "L2") || windowsHardCap("weight", nil, "L2") {
		t.Fatal("ordinary neighbours need no hard cap")
	}
	for _, timing := range []map[string]any{
		{"id": "L3", "exclusive": true},
		{"id": "L3", "exclusive_locks": []any{"gpu"}},
		{"id": "L3", "headroom": 2.0},
	} {
		if !windowsHardCap("", status(plain, timing), "L2") {
			t.Errorf("timing neighbour %v: no hard cap", timing)
		}
		if windowsHardCap("", status(plain, timing), "L3") {
			t.Errorf("the timing run %v hard caps itself", timing)
		}
	}
	if !windowsHardCap("hardcap", nil, "") || !windowsHardCap(" HardCap ", status(), "L2") {
		t.Fatal("AGENT_COORD_WINDOWS_CPU=hardcap")
	}
}

func TestWindowsMemWarn(t *testing.T) {
	if got := windowsMemWarnAt(1000*MiB, 0.9); got != 900*MiB {
		t.Fatalf("warn at %d", got)
	}
	for _, f := range []float64{0, -1, 1, 1.5} {
		if got := windowsMemWarnAt(1000*MiB, f); got != 0 {
			t.Errorf("fraction %v: %d", f, got)
		}
	}
	kind, text, ok := windowsJobNotice(jobMsgNotificationLimit, 950*MiB, 900*MiB, 1000*MiB)
	if !ok || kind != "warn" || !strings.Contains(text, "90%") || !strings.Contains(text, "uses ") {
		t.Fatalf("notice %q %q %v", kind, text, ok)
	}
	if _, text, ok := windowsJobNotice(jobMsgJobMemoryLimit, 0, 0, 1000*MiB); !ok || !strings.Contains(text, "reached") {
		t.Fatalf("hard limit notice %q", text)
	}
	if _, _, ok := windowsJobNotice(4 /* EXIT_PROCESS */, 0, 0, MiB); ok {
		t.Fatal("process messages are no notice")
	}
}

// The job object structures must match winnt.h on 64-bit Windows.
func TestWindowsJobStructLayouts(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("64-bit layouts")
	}
	for name, got := range map[string]uintptr{
		"JOBOBJECT_CPU_RATE_CONTROL_INFORMATION":   unsafe.Sizeof(jobCPURateControl{}),
		"JOBOBJECT_NOTIFICATION_LIMIT_INFORMATION": unsafe.Sizeof(jobNotificationLimit{}),
		"JOBOBJECT_LIMIT_VIOLATION_INFORMATION":    unsafe.Sizeof(jobLimitViolation{}),
		"JOBOBJECT_ASSOCIATE_COMPLETION_PORT":      unsafe.Sizeof(jobAssociateCompletionPort{}),
	} {
		want := map[string]uintptr{"JOBOBJECT_CPU_RATE_CONTROL_INFORMATION": 8,
			"JOBOBJECT_NOTIFICATION_LIMIT_INFORMATION": 48, "JOBOBJECT_LIMIT_VIOLATION_INFORMATION": 80,
			"JOBOBJECT_ASSOCIATE_COMPLETION_PORT": 16}[name]
		if got != want {
			t.Errorf("%s: %d bytes, want %d", name, got, want)
		}
	}
	if off := unsafe.Offsetof(jobNotificationLimit{}.LimitFlags); off != 40 {
		t.Errorf("notification LimitFlags at %d", off)
	}
	if off := unsafe.Offsetof(jobLimitViolation{}.JobMemory); off != 56 {
		t.Errorf("violation JobMemory at %d", off)
	}
}
