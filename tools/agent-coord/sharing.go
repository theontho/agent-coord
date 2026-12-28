package main

import (
	"fmt"
	"math"
	"sort"
	"strconv"
)

// Short jobs and shared CPU.
//
// short_pass = true (config.toml, on by default): a request whose label's
// runs all ended within ShortRun may pass a waiting head (shortPass), within
// a share of the machine, so the head is delayed by little.
//
// share_cpu = true (config.toml, on by default, Linux): leases that need no
// guarantee get a CPU weight by their --cores instead of a quota, so a lone
// job may use idle cores and a crowd shares them by weight. Their CPU
// admission is then only a gate on jobs not known to be short, held while the
// machine is busy, for at most ShareMaxHold. Memory, disk, locks and the line
// are as before. While an unpinned timing or --reserve run holds the
// machine, the others get their quota back.

const (
	ShortRun      = 120.0 // seconds: a label whose runs end within this is short
	ShortPassRuns = 3     // runs that say so
	// What running short passers (the new one included) may hold together.
	ShortPassCores = 0.5
	ShortPassMem   = 0.25

	// ShareGate, of the cores: above it, only short jobs start at once. Use
	// is measured, so at 1.25 only a crowd of jobs that just started closes
	// it. In replays 0.7 (Borg-style headroom) delayed jobs up to four times
	// as long as quotas do, and 1.25 about as long or much less.
	ShareGate    = 1.25
	ShareMaxHold = 120.0 // seconds a request is held by the gate at most
)

// predictedShort says whether x's label has been quick lately (once enough
// runs have established its real duration, even if the caller padded --expect).
func (c *Coordinator) predictedShort(x *Lease) bool {
	if x.Label == "" {
		return false
	}
	runs := c.runs(x.Agent, x.Label)
	if len(runs) < ShortPassRuns {
		return false
	}
	expect, _ := c.estimate(x.Agent, x.Label)
	return expect <= ShortRun
}

// shortPassEligible checks the size-independent parts of shortPass: config,
// prediction, no overrunning same-kind short-pass lease, and memory ceiling.
// Only the core-count ceiling can change when running elastic leases shrink.
func (c *Coordinator) shortPassEligible(req *Lease) bool {
	if c.config.ShortPass == 0 || len(req.Disk) > 0 || req.Reserve || timing(req) || !c.predictedShort(req) {
		return false
	}
	now := c.now()
	_, capMem := c.capacity()
	mem := c.memNeed(req)
	for _, x := range c.State.Leases {
		if !x.ShortPass {
			continue
		}
		if now-granted(x, now) > ShortRun && labelKind(x.Label) == labelKind(req.Label) {
			return false
		}
		mem += c.memNeed(x)
	}
	return mem <= int64(ShortPassMem*float64(capMem))
}

// shortPass says whether req may pass a waiting head for being short. A
// passer that outruns ShortRun keeps its share taken, and its label passes
// no more until it ends (its run then teaches the label's real length).
func (c *Coordinator) shortPass(req *Lease) bool {
	if !c.shortPassEligible(req) {
		return false
	}
	if req.Shared {
		return true
	}
	capCores, _ := c.capacity()
	cores := c.cpuNeed(req)
	for _, x := range c.State.Leases {
		if x.ShortPass {
			cores += c.cpuNeed(x)
		}
	}
	return cores <= ShortPassCores*capCores+1e-9
}

// shareable says whether x may run on a weight or work-conserving cap alone,
// with nothing promised about its cores.
func (c *Coordinator) shareable(x *Lease) bool {
	return c.config.ShareCPU != 0 && (x.Slice != "" || x.ShareCapable) && !x.IO && !x.Reserve && x.MaxCores == 0 && !timing(x)
}

// guaranteed says whether a lease that was promised cores is running.
func (c *Coordinator) guaranteed() bool {
	for _, x := range c.State.Leases {
		if !x.IO && (timing(x) || x.Reserve) {
			return true
		}
	}
	return false
}

// shareHold is why the gate holds shared request req, or "". used is the
// machine's measured use plus what just started.
func (c *Coordinator) shareHold(req *Lease, used float64) string {
	cores, _ := c.capacity()
	gate := ShareGate * cores
	if used+math.Min(c.cpuNeed(req), gate/2) <= gate || c.predictedShort(req) || c.now()-req.Asked >= ShareMaxHold {
		return ""
	}
	return fmt.Sprintf("%.1f of %s cores busy; starts when that drops or after %.0f s", used, g(cores), ShareMaxHold)
}

// shareWeight is a shared lease's CPUWeight: 100 per core asked for.
func shareWeight(cores float64) int { return int(clamp(math.Round(100*cores), 1, 10000)) }

// unpinnedGuaranteed says whether a lease that needs a CPU quota barrier is
// running: --reserve leases, or timing leases not yet isolated onto dedicated
// CPUs (both timing and sibling AllowedCPUs masks applied via setProperty).
func (c *Coordinator) unpinnedGuaranteed() bool {
	hasPinned := false
	for _, x := range c.State.Leases {
		if x.IO {
			continue
		}
		if x.Reserve {
			return true
		}
		if timing(x) {
			u := leaseUnit(x)
			if !c.delegated.HasCPUSet || x.SharedCPUs || x.AllowedCPUs == "" || u == "" {
				return true
			}
			if c.sliceSet[u+"\x00AllowedCPUs"] != "AllowedCPUs="+x.AllowedCPUs {
				return true
			}
			hasPinned = true
		}
	}
	if !hasPinned {
		return false
	}
	for _, x := range c.State.Leases {
		if u := leaseUnit(x); u != "" && !isTimingPinTarget(x) {
			if x.AllowedCPUs == "" || c.sliceSet[u+"\x00AllowedCPUs"] != "AllowedCPUs="+x.AllowedCPUs {
				return true
			}
		}
	}
	return false
}

// shareQuotas gives running shared leases their quota back while an unpinned
// lease with guaranteed cores runs, and takes it away again after.
func (c *Coordinator) shareQuotas() []sliceProp {
	var out []sliceProp
	guaranteed := c.unpinnedGuaranteed()
	for _, x := range c.State.Leases {
		unit := leaseUnit(x)
		if !x.Shared || unit == "" || x.MissingSince != nil || c.now()-granted(x, c.now()) < ShareSettle {
			continue // its scope may not exist yet or already exited
		}
		if guaranteed {
			out = append(out, sliceProp{unit, "CPUQuota", cpuQuota(x.Cores)})
		} else if _, set := c.sliceSet[unit+"\x00CPUQuota"]; set || x.InitialQuota || granted(x, c.now()) < c.born {
			// A quota set by the client at spawn or before this service started is not in sliceSet.
			out = append(out, sliceProp{unit, "CPUQuota", "CPUQuota="})
		}
	}
	return out
}

// ShareSettle is how long after its grant a lease's scope surely exists.
const ShareSettle = 5.0

// threadVariables are what build and test tools size their worker pools
// from. Many read no CPU quota (and none can read a weight), so without
// these they start one worker per core of the machine inside a small lease.
var threadVariables = []string{
	"GOMAXPROCS",
	"CARGO_BUILD_JOBS", "RUST_TEST_THREADS", "RAYON_NUM_THREADS", "TOKIO_WORKER_THREADS",
	"PYTHON_CPU_COUNT", "PYTEST_XDIST_AUTO_NUM_WORKERS", "LOKY_MAX_CPU_COUNT",
	"OMP_NUM_THREADS", "OPENBLAS_NUM_THREADS",
	"CMAKE_BUILD_PARALLEL_LEVEL",
}

// threadEnv sets threadVariables to the lease's cores, except those the
// caller has set.
func threadEnv(env []string, cores float64) []string {
	n := strconv.Itoa(max(int(cores), 1))
	for _, name := range threadVariables {
		if getEnv(env, name) == "" {
			env = setEnv(env, name, n)
		}
	}
	return env
}

// -- blocked time (report)

// runBands group jobs by how long they ran.
var runBands = []struct {
	name string
	upTo float64
}{{"under 2m", 120}, {"2-10m", 600}, {"10-60m", 3600}, {"over 1h", math.Inf(1)}}

// blockedTime is what agents waited for: per band of run length, the jobs,
// their queue wait and run hours and the mean stretch ((wait + run) / run),
// and per agent the hours blocked on jobs.
func blockedTime(records []map[string]any) (bands, agents []map[string]any) {
	type sum struct{ n, wait, run, stretch float64 }
	byBand := make([]sum, len(runBands))
	byAgent := map[string]*sum{}
	for _, r := range records {
		wait, run := numOr(r, "w", 0), numOr(r, "r", 0)
		if truthy(r["rs"]) {
			continue // capacity held for others, not a job
		}
		for i, band := range runBands {
			if run < band.upTo {
				s := &byBand[i]
				s.n, s.wait, s.run = s.n+1, s.wait+wait, s.run+run
				s.stretch += (wait + run) / math.Max(run, 1)
				break
			}
		}
		name := str(r["as"])
		if byAgent[name] == nil {
			byAgent[name] = &sum{}
		}
		s := byAgent[name]
		s.n, s.wait, s.run = s.n+1, s.wait+wait, s.run+run
	}
	for i, s := range byBand {
		if s.n > 0 {
			bands = append(bands, map[string]any{"band": runBands[i].name, "jobs": int(s.n),
				"wait_h": round(s.wait/3600, 2), "run_h": round(s.run/3600, 2), "stretch": round(s.stretch/s.n, 2)})
		}
	}
	for _, name := range sortedKeys(byAgent) {
		s := byAgent[name]
		agents = append(agents, map[string]any{"as": name, "jobs": int(s.n), "wait_h": round(s.wait/3600, 2),
			"blocked_h": round((s.wait+s.run)/3600, 2)})
	}
	sort.SliceStable(agents, func(i, j int) bool { return fv(agents[i]["blocked_h"]) > fv(agents[j]["blocked_h"]) })
	return bands, agents
}

func printBlockedTime(records []map[string]any) {
	bands, agents := blockedTime(records)
	out("")
	out("%-12s %6s %8s %8s  %s", "RAN", "JOBS", "WAIT_H", "RUN_H", "(WAIT+RUN)/RUN")
	for _, b := range bands {
		out("%-12s %6d %8.1f %8.1f  %.1f", b["band"], b["jobs"], b["wait_h"], b["run_h"], b["stretch"])
	}
	if len(agents) > 5 {
		agents = agents[:5]
	}
	for i, a := range agents {
		if i == 0 {
			out("most time blocked on jobs (waiting and running):")
		}
		out("  %-28s %6.1f h, %.1f h of it waiting, %d jobs", truncateRunes(str(a["as"]), 28), a["blocked_h"], a["wait_h"], a["jobs"])
	}
}

func init() {
	configSettings["share_cpu"] = configSetting{0, 1, false, func(c *ElasticConfig) *float64 { return &c.ShareCPU }}
	configSettings["short_pass"] = configSetting{0, 1, false, func(c *ElasticConfig) *float64 { return &c.ShortPass }}
	booleanSettings["share_cpu"], booleanSettings["short_pass"] = true, true
	configSettings["memory_high"] = configSetting{0, 1, false, func(c *ElasticConfig) *float64 { return &c.MemoryHigh }}
}
