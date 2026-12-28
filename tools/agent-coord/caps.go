package main

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
)

// Tunables of LeaseCaps (variables so tests can shorten them).
var (
	capsCPUWindow    = 10.0
	capsMemGrace     = 5.0
	capsMinDuty      = 0.05
	capsMemPenalty   = PenaltyPolicy{Threshold: 1.0, After: 1.0, Decay: 300.0}
	capsPenaltyTiers = []PenaltyTier{{0.8, 30}, {0.5, 60}, {0.3, 120}}
)

// CapAction is something LeaseCaps wants done: warn, term, kill, throttle or
// unthrottle, with a human-readable reason.
type CapAction struct {
	Kind, Text string
}

// ProcSample is one process's CPU seconds so far and memory footprint.
type ProcSample struct {
	CPU float64
	Mem int64
}

type capsWindowEntry struct{ t, used, dt float64 }

// LeaseCaps holds sampled caps for a lease's process tree where the kernel
// offers none (macOS: no cgroups, and setrlimit/taskpolicy -m memory limits
// are not enforced). Pure policy: feed it samples, apply what it returns.
//
// Memory: past mem it warns once; sustained excess between mem and KillAt
// accrues Arbiter2-style badness (#19) and enters decaying penalty tiers
// (80/50/30% duty cycle via SIGSTOP/SIGCONT) to throttle allocations before
// hitting the hard ceiling. Past mem * DarwinMemKill it sends TERM, then
// KILL to whatever survives capsMemGrace seconds.
// CPU: once the tree has averaged more than cores * DarwinCPUSlack over
// capsCPUWindow seconds, it runs the tree on a duty cycle (stopped for part
// of each period) sized so the average comes back to cores, and lets go when
// demand falls to the lease's size.
type LeaseCaps struct {
	Cores         float64
	Mem           int64
	KillAt        int64
	HardKillAt    int64
	CPUCap        bool
	AllowCPUBurst func() bool
	AllowMemBurst func(excess int64) bool
	Duty          float64
	Peak          int64
	Warned        bool
	SoftMemWarned bool
	Killing       *float64
	Throttled     bool
	MemPenalty    Penalty
	MemPolicy     PenaltyPolicy
	MemTiers      []PenaltyTier

	cpuDuty float64
	prev    map[any]ProcSample
	prevT   float64
	window  []capsWindowEntry
	calm    int
}

// newLeaseCaps makes the policy; totalCores <= 0 means this computer's.
func newLeaseCaps(cores float64, mem int64, totalCores float64) *LeaseCaps {
	if totalCores <= 0 {
		totalCores = float64(runtime.NumCPU())
	}
	softMult := math.Max(DarwinMemKill, 1.0)
	hardMult := math.Max(DarwinMemHardKill, softMult)
	return &LeaseCaps{
		Cores:      cores,
		Mem:        mem,
		KillAt:     int64(float64(mem) * softMult),
		HardKillAt: int64(float64(mem) * hardMult),
		CPUCap:     cores < totalCores,
		Duty:       1.0,
		cpuDuty:    1.0,
		MemPolicy:  capsMemPenalty,
		MemTiers:   capsPenaltyTiers,
	}
}

// Step takes a sample {process key: (cpu seconds, memory footprint)} at time
// t and returns the actions to take.
func (c *LeaseCaps) Step(t float64, sample map[any]ProcSample) []CapAction {
	var actions []CapAction
	var mem int64
	for _, s := range sample {
		mem += s.Mem
	}
	if mem > c.Peak {
		c.Peak = mem
	}
	if c.Killing != nil {
		if t-*c.Killing >= capsMemGrace && len(sample) > 0 {
			actions = append(actions, CapAction{"kill", "still running after TERM"})
		}
		return actions
	}
	memBurstOK := mem > c.Mem && c.AllowMemBurst != nil && (c.HardKillAt <= 0 || mem <= c.HardKillAt) && c.AllowMemBurst(mem-c.Mem)
	if c.Mem < mem && mem <= c.KillAt && !c.Warned {
		c.Warned = true
		actions = append(actions, CapAction{"warn", fmt.Sprintf(
			"uses %s, over its --mem %s; it is stopped at %s",
			humanCap(float64(mem)), humanCap(float64(c.Mem)), humanCap(float64(c.KillAt)))})
	}
	if mem > c.KillAt {
		if memBurstOK {
			if !c.SoftMemWarned {
				c.SoftMemWarned = true
				c.Warned = true
				actions = append(actions, CapAction{"warn", fmt.Sprintf(
					"uses %s, over %s (--mem %s); allowing burst while host has spare RAM (hard stop at %s)",
					humanCap(float64(mem)), humanCap(float64(c.KillAt)), humanCap(float64(c.Mem)), humanCap(float64(c.HardKillAt)))})
			}
		} else {
			c.Killing = ptr(t)
			c.Duty, c.cpuDuty = 1.0, 1.0
			return append(actions, CapAction{"term", fmt.Sprintf("used %s, over %s (--mem %s)",
				humanCap(float64(mem)), humanCap(float64(c.KillAt)), humanCap(float64(c.Mem)))})
		}
	}
	// Memory throttle-before-kill tiers below the kill threshold (#19):
	// brief spikes over --mem accrue little badness; sustained excess enters
	// P1/P2/P3 (80/50/30% duty) using SIGSTOP/SIGCONT, unless the host has
	// spare RAM for a work-conserving burst.
	penaltyDuty := 1.0
	if c.Mem > 0 && c.MemPolicy.After > 0 && c.MemPolicy.Threshold > 0 {
		tiers := c.MemTiers
		if len(tiers) == 0 {
			tiers = capsPenaltyTiers
		}
		ratios := map[string]float64{"mem": float64(mem) / float64(c.Mem)}
		if memBurstOK {
			ratios["mem"] = 0
		}
		// Offset by 1 so relative time t == 0 is distinct from Penalty's zero At.
		switch c.MemPenalty.StepTiers(t+1, ratios, c.MemPolicy, tiers) {
		case "entered":
			tier := c.MemPenalty.Tier
			tr := tiers[tier-1]
			actions = append(actions, CapAction{"penalty", fmt.Sprintf(
				"P%d (level %d): memory %s over --mem %s; throttling to %.0f%% duty for %s",
				tier, c.MemPenalty.Level, humanCap(float64(mem)), humanCap(float64(c.Mem)),
				100*tr.Fraction, durationText(tr.Duration))})
		case "lifted":
			actions = append(actions, CapAction{"penalty-lifted", fmt.Sprintf(
				"level %d: memory %s; penalty lifted", c.MemPenalty.Level, humanCap(float64(mem)))})
		case "decayed":
			actions = append(actions, CapAction{"penalty-decayed", fmt.Sprintf(
				"level %d: penalty history decayed", c.MemPenalty.Level)})
		}
		if !memBurstOK && c.MemPenalty.Tier > 0 {
			penaltyDuty = tiers[c.MemPenalty.Tier-1].Fraction
		}
	}
	prev, prevT := c.prev, c.prevT
	c.prev, c.prevT = sample, t
	if prev == nil || t <= prevT || !c.CPUCap {
		c.Duty = math.Min(c.cpuDuty, penaltyDuty)
		return actions
	}
	if c.AllowCPUBurst != nil && c.AllowCPUBurst() {
		c.cpuDuty = 1.0
		c.calm = 0
		c.window = nil
		if c.Throttled {
			c.Throttled = false
			actions = append(actions, CapAction{"unthrottle", "host has spare CPU"})
		}
		c.Duty = math.Min(c.cpuDuty, penaltyDuty)
		return actions
	}
	used := 0.0
	for key, s := range sample {
		if p, ok := prev[key]; ok {
			used += math.Max(s.CPU-p.CPU, 0)
		}
	}
	dt := t - prevT
	c.window = append(c.window, capsWindowEntry{t, used, dt})
	for len(c.window) > 0 && c.window[0].t <= t-capsCPUWindow {
		c.window = c.window[1:]
	}
	span := 0.0
	for _, w := range c.window {
		span += w.dt
	}
	if c.cpuDuty >= 1.0 {
		rate := 0.0
		if span > 0 {
			total := 0.0
			for _, w := range c.window {
				total += w.used
			}
			rate = total / span
		}
		if span >= capsCPUWindow*0.8 && rate > c.Cores*math.Max(DarwinCPUSlack, 1.0) {
			c.cpuDuty = math.Max(c.Cores/rate, capsMinDuty)
			c.calm = 0
			if !c.Throttled {
				c.Throttled = true
				actions = append(actions, CapAction{"throttle", fmt.Sprintf(
					"averaged %.1f cores over %.0fs, more than its %s", rate, span, g(c.Cores))})
			}
		}
		c.Duty = math.Min(c.cpuDuty, penaltyDuty)
		return actions
	}
	// Throttled: the tree ran Duty of the period, so its demand is rate/Duty.
	effectiveDuty := math.Max(c.Duty, capsMinDuty)
	demand := used / dt / effectiveDuty
	target := 1.0
	if demand > 0 {
		target = c.Cores / demand
	}
	if target >= 1.0 {
		c.calm++
		if c.calm >= 5 {
			c.cpuDuty, c.Throttled = 1.0, false
			c.window = nil
			c.Duty = math.Min(c.cpuDuty, penaltyDuty)
			return append(actions, CapAction{"unthrottle", fmt.Sprintf("demand fell to %.1f cores", demand)})
		}
	} else {
		c.calm = 0
	}
	c.cpuDuty = math.Min(math.Max(0.5*c.cpuDuty+0.5*math.Min(target, 1.0), capsMinDuty), 1.0)
	c.Duty = math.Min(c.cpuDuty, penaltyDuty)
	return actions
}

// ---------------------------------------------------------------- macOS priority

// Priority of leased commands on macOS: nice 19, plus an optional QoS clamp
// (AGENT_COORD_DARWIN_QOS=utility runs them under `taskpolicy -c utility`).
//
// Never background priority: no `taskpolicy -b`, setpriority(PRIO_DARWIN_BG),
// launchd ProcessType=Background or Adaptive (a job without XPC traffic
// stays background), LowPriorityIO or a `-c background`/`maintenance`
// clamp. Those are not caps but a priority with no floor: on a 12-core Mac
// running 28 agent sessions a 3 s probe under `taskpolicy -b` took a median
// 668 s (worst 5,186 s) at load 500 (#26). The duty cycle of LeaseCaps gives
// a bounded share instead, and nice and the utility clamp only demote.
var (
	DarwinQoS        = os.Getenv("AGENT_COORD_DARWIN_QOS")
	darwinQoSWarning sync.Once
)

// darwinQoSClamps are the clamps AGENT_COORD_DARWIN_QOS may name.
var darwinQoSClamps = map[string]bool{"utility": true}

// darwinLowPriority is cmd under nice 19 and the configured QoS clamp; an
// unknown or background clamp is ignored (with a warning from warn).
func darwinLowPriority(cmd []string, qos string, warn func(string)) []string {
	out := []string{"nice", "-n", "19"}
	switch q := strings.ToLower(strings.TrimSpace(qos)); {
	case q == "" || q == "0" || q == "off" || q == "none":
	case darwinQoSClamps[q]:
		out = append(out, "taskpolicy", "-c", q)
	default:
		if warn != nil {
			warn(fmt.Sprintf("AGENT_COORD_DARWIN_QOS=%s ignored: only utility is allowed "+
				"(background and maintenance can starve a job indefinitely)", qos))
		}
	}
	return append(out, cmd...)
}

// darwinForbiddenPlistKeys are launchd keys a leased job's (or the
// service's) property list must never set: background priority starves.
var darwinForbiddenPlistKeys = []string{"LowPriorityIO", "LowPriorityBackgroundIO", "Nice"}

// darwinForbiddenProcessTypes are ProcessType values never used: Background,
// and Adaptive, which without XPC transactions runs as background (priority
// 4, low-priority-cpu; measured on macOS 27).
var darwinForbiddenProcessTypes = []string{"Background", "Adaptive"}

// ---------------------------------------------------------------- Windows job limits

// Windows CPU rate control of a lease's job object
// (JOBOBJECT_CPU_RATE_CONTROL_INFORMATION). Weight-based control is work
// conserving, like cpu.weight on Linux: the job may use idle cores. A hard
// cap is kept where a ceiling is wanted (AGENT_COORD_WINDOWS_CPU=hardcap, or
// while another lease is a timing run: --exclusive, --exclusive-lock or
// --headroom). Weight, hard cap and min/max are mutually exclusive.
const (
	jobCPURateEnable      = 0x1
	jobCPURateWeightBased = 0x2
	jobCPURateHardCap     = 0x4
)

var (
	// WindowsCPUMode is "weight" (default) or "hardcap".
	WindowsCPUMode = os.Getenv("AGENT_COORD_WINDOWS_CPU")
	// WindowsCPUWeight is an ordinary lease's weight, 1-9 (Windows'
	// default for other work is 5); --idle leases get 1.
	WindowsCPUWeight = envFloat("AGENT_COORD_WINDOWS_CPU_WEIGHT", 2)
	// WindowsMemWarn is the fraction of --mem at which a job notification
	// limit warns once (stderr and inbox) before allocations start failing
	// at --mem; 0 turns it off.
	WindowsMemWarn = envFloat("AGENT_COORD_WINDOWS_MEM_WARN", 0.9)
	// WindowsRatePoll is how often (seconds) run checks for timing runs
	// whose neighbours need the hard cap.
	WindowsRatePoll = 10.0
)

// jobCPURateControl is JOBOBJECT_CPU_RATE_CONTROL_INFORMATION; Value is
// CpuRate (hundredths of a percent of the machine) or Weight.
type jobCPURateControl struct {
	ControlFlags uint32
	Value        uint32
}

// windowsCPURate is a lease job's CPU rate control: a hard cap of cores out
// of total when hardCap, else a weight. ok is false for no rate control (a
// hard cap of every core).
func windowsCPURate(cores, total float64, idle, hardCap bool) (jobCPURateControl, bool) {
	if hardCap {
		if total <= 0 || cores >= total {
			return jobCPURateControl{}, false
		}
		return jobCPURateControl{jobCPURateEnable | jobCPURateHardCap,
			uint32(min(max(int(cores/total*10000), 1), 10000))}, true
	}
	weight := 1
	if !idle {
		weight = min(max(int(math.Round(WindowsCPUWeight)), 1), 9)
	}
	return jobCPURateControl{jobCPURateEnable | jobCPURateWeightBased, uint32(weight)}, true
}

// windowsHardCap says whether lease self's job should be hard capped: when
// configured so, or while another lease in status (the service's status
// reply) is a timing run whose cores must stay free.
func windowsHardCap(mode string, status map[string]any, self string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "hardcap", "hard-cap", "hard", "cap":
		return true
	}
	leases, _ := status["leases"].([]any)
	for _, l := range leases {
		m, _ := l.(map[string]any)
		if m == nil || str(m["id"]) == self {
			continue
		}
		if truthy(m["exclusive"]) || len(strList(m["exclusive_locks"])) > 0 || fv(m["headroom"]) > 0 {
			return true
		}
	}
	return false
}

// windowsMemWarnAt is the job notification limit for mem: fraction of it,
// or 0 for none (off, or not below mem).
func windowsMemWarnAt(mem int64, fraction float64) int64 {
	if fraction <= 0 || fraction >= 1 || mem <= 0 {
		return 0
	}
	return int64(float64(mem) * fraction)
}

// Job object messages (JOBOBJECT_ASSOCIATE_COMPLETION_PORT) and limit flags.
const (
	jobMsgJobMemoryLimit    = 10
	jobMsgNotificationLimit = 11
	jobLimitJobMemory       = 0x200
)

// jobNotificationLimit is JOBOBJECT_NOTIFICATION_LIMIT_INFORMATION.
type jobNotificationLimit struct {
	IoReadBytesLimit             uint64
	IoWriteBytesLimit            uint64
	PerJobUserTimeLimit          int64
	JobMemoryLimit               uint64
	RateControlTolerance         uint32
	RateControlToleranceInterval uint32
	LimitFlags                   uint32
}

// jobLimitViolation is JOBOBJECT_LIMIT_VIOLATION_INFORMATION.
type jobLimitViolation struct {
	LimitFlags                uint32
	ViolationLimitFlags       uint32
	IoReadBytes               uint64
	IoReadBytesLimit          uint64
	IoWriteBytes              uint64
	IoWriteBytesLimit         uint64
	PerJobUserTime            int64
	PerJobUserTimeLimit       int64
	JobMemory                 uint64
	JobMemoryLimit            uint64
	RateControlTolerance      uint32
	RateControlToleranceLimit uint32
}

// jobAssociateCompletionPort is JOBOBJECT_ASSOCIATE_COMPLETION_PORT.
type jobAssociateCompletionPort struct {
	CompletionKey  uintptr
	CompletionPort uintptr
}

// windowsJobNotice turns a job object message into a one-time notice:
// (kind, text, ok). used is the job's commit at the message (0: unknown).
func windowsJobNotice(msg uint32, used, warnAt, mem int64) (string, string, bool) {
	switch msg {
	case jobMsgNotificationLimit:
		usedText := ""
		if used > 0 {
			usedText = "uses " + human(float64(used)) + ", "
		}
		return "warn", fmt.Sprintf("%sover %s (%.0f%% of its --mem %s); allocations fail past --mem",
			usedText, human(float64(warnAt)), float64(warnAt)/float64(max(mem, 1))*100, human(float64(mem))), true
	case jobMsgJobMemoryLimit:
		return "warn", fmt.Sprintf("reached its --mem %s; allocations past it fail", human(float64(mem))), true
	}
	return "", "", false
}
