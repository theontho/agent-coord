package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Learned sizes (#1, #4, #11): one estimator for memory and disk peaks per
// label, and its CPU variant, shared by admission (labelCeiling, the learned
// CPU claim), the sizing warnings of run/hold/check, history --peaks and
// report. Estimates go up fast and come down slowly (Kubernetes VPA's
// shape, with age counted in runs rather than hours, because agent labels
// run irregularly):
//
//   - A run killed for memory is a lower bound on what it needed: it adds a
//     synthetic sample of max(1.2 x its size at the kill, + 100 MiB) at once.
//   - With 1 to 4 samples the estimate is the largest of them plus the
//     margin, times (1 + 1/n): little history, little confidence.
//   - From 5 samples on, each sample weighs 0.5^(age / half-life), age in
//     runs (newest 0), and the estimate is the weighted 95th percentile plus
//     the margin, never below the largest of the last 3 samples plus the
//     margin. An old outlier (or bump) fades instead of dropping off after a
//     fixed number of runs.
//   - Estimates round up to 5% buckets so they don't churn.

// sizeSample is one learned measurement of a run of a label.
type sizeSample struct {
	V    float64 `json:"v"`
	T    float64 `json:"t,omitempty"`
	Bump bool    `json:"bump,omitempty"` // memory: synthetic, after a memory kill
	Cap  bool    `json:"cap,omitempty"`  // CPU: the run used all its --cores (V is its --cores)
}

// sampleJSON is sizeSample's stored form, without the custom marshaling.
type sampleJSON sizeSample

// MarshalJSON keeps learned.json small: a plain sample is just its value;
// a bump or capped sample is an object with its time.
func (s sizeSample) MarshalJSON() ([]byte, error) {
	if !s.Bump && !s.Cap {
		if !math.IsNaN(s.V) && !math.IsInf(s.V, 0) {
			abs := math.Abs(s.V)
			if abs == 0 || (abs >= 1e-6 && abs < 1e21) {
				return strconv.AppendFloat(make([]byte, 0, 24), s.V, 'f', -1, 64), nil
			}
		}
		return json.Marshal(s.V)
	}
	if !math.IsNaN(s.V) && !math.IsInf(s.V, 0) && !math.IsNaN(s.T) && !math.IsInf(s.T, 0) {
		absV, absT := math.Abs(s.V), math.Abs(s.T)
		vOK := absV == 0 || (absV >= 1e-6 && absV < 1e21)
		tOK := absT == 0 || (absT >= 1e-6 && absT < 1e21)
		if vOK && tOK {
			buf := make([]byte, 0, 64)
			buf = append(buf, `{"v":`...)
			buf = strconv.AppendFloat(buf, s.V, 'f', -1, 64)
			if s.T != 0 {
				buf = append(buf, `,"t":`...)
				buf = strconv.AppendFloat(buf, s.T, 'f', -1, 64)
			}
			if s.Bump {
				buf = append(buf, `,"bump":true`...)
			}
			if s.Cap {
				buf = append(buf, `,"cap":true`...)
			}
			buf = append(buf, '}')
			return buf, nil
		}
	}
	return json.Marshal(sampleJSON(s))
}

func (s *sizeSample) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '{' {
		return json.Unmarshal(data, (*sampleJSON)(s))
	}
	*s = sizeSample{}
	return json.Unmarshal(data, &s.V)
}

const (
	SizeHalfLife      = 10.0 // runs: a sample's weight halves every this many newer runs
	SizeConfidentRuns = 5    // below this, max x (1 + 1/n) instead of the decayed percentile
	SizeRecentRuns    = 3    // the estimate never drops below these last samples (plus margin)
	SizeQuantile      = 0.95
	SizeBucket        = 1.05 // estimates round up to buckets 5% apart
	OOMBumpRatio      = 1.2  // a memory-killed run's sample: max(1.2 x size, size + OOMBumpMin)
	OOMBumpMin        = 100 * MiB
	OOMNearCap        = 0.9 // a SIGKILL whose sampled peak reached this share of --mem was the cap
	// The learned CPU claim (learnedCores): weighted 90th percentile with a
	// shorter half-life, never above the largest of the last CPURecentRuns
	// samples (so a label that now uses less follows within that many runs),
	// and never below the --cores of a run in the last CPUCapHold that used
	// all of them (at least CPUCapped of them).
	CPUHalfLife   = 5.0
	CPURecentRuns = 5
	CPUCapHold    = 3
	CPUCapped     = 0.95
	// run/check hint when --cores is over CPUOversizeFactor times the learned
	// claim and at least CPUOversizeMin cores above it.
	CPUOversizeFactor = 2.0
	CPUOversizeMin    = 2.0
	// run/check warn when --disk is over OversizeFactor times the label's
	// learned disk growth and at least DiskOversizeMin above it.
	DiskOversizeMin = 10 * GiB
)

// sizeEstimate is what estimateSize learned from a label's samples.
type sizeEstimate struct {
	Value  float64 // the suggested size: margin, confidence and bucket included
	Runs   int     // samples it is based on
	Factor float64 // confidence factor, 1 + 1/n below SizeConfidentRuns, else 1
	Recent float64 // largest of the last SizeRecentRuns samples (no margin)
	Bumped bool    // one of the last SizeRecentRuns samples is a memory-kill bump
	Peak   float64 // largest sample (no margin)
}

// weightedQuantile is the q quantile of samples weighted 0.5^(age/halfLife),
// age counted in samples from the newest (0).
func weightedQuantile(samples []sizeSample, q, halfLife float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	type item struct{ v, w float64 }
	var stack [64]item
	var items []item
	if len(samples) <= len(stack) {
		items = stack[:len(samples)]
	} else {
		items = make([]item, len(samples))
	}
	decay := math.Pow(0.5, 1/halfLife)
	w := 1.0
	total := 0.0
	for i := len(samples) - 1; i >= 0; i-- {
		items[i] = item{samples[i].V, w}
		total += w
		w *= decay
	}
	slices.SortStableFunc(items, func(a, b item) int { return cmp.Compare(a.v, b.v) })
	threshold := q*total - 1e-9
	cum := 0.0
	for _, it := range items {
		cum += it.w
		if cum >= threshold {
			return it.v
		}
	}
	return items[len(items)-1].v
}

// bucketUp rounds v up to the next of the buckets base x SizeBucket^k.
func bucketUp(v, base float64) float64 {
	if v <= base {
		return base
	}
	k := math.Ceil(math.Log(v/base)/math.Log(SizeBucket) - 1e-9)
	return math.Ceil(base * math.Pow(SizeBucket, k))
}

// estimateSize is the fast-up, slow-down estimate of samples (oldest
// first) for memory or disk, with margin (0.15 = 15%); false without any.
func estimateSize(samples []sizeSample, margin float64) (sizeEstimate, bool) {
	n := len(samples)
	if n == 0 {
		return sizeEstimate{}, false
	}
	est := sizeEstimate{Runs: n, Factor: 1}
	for i, s := range samples {
		est.Peak = math.Max(est.Peak, s.V)
		if i >= n-SizeRecentRuns {
			est.Recent = math.Max(est.Recent, s.V)
			est.Bumped = est.Bumped || s.Bump
		}
	}
	base := est.Peak
	if n < SizeConfidentRuns {
		est.Factor = 1 + 1/float64(n)
	} else {
		base = math.Max(weightedQuantile(samples, SizeQuantile, SizeHalfLife), est.Recent)
	}
	est.Value = bucketUp(base*(1+margin)*est.Factor, float64(MiB))
	return est, true
}

// cpuEstimate is the learned CPU claim of samples (oldest first): see the
// CPU constants above; false with fewer than CPULearnRuns.
func cpuEstimate(samples []sizeSample, minRuns int) (float64, bool) {
	n := len(samples)
	if n < minRuns || n == 0 {
		return 0, false
	}
	claim := weightedQuantile(samples, 0.9, CPUHalfLife)
	recent := 0.0
	for _, s := range lastN(samples, CPURecentRuns) {
		recent = math.Max(recent, s.V)
	}
	claim = math.Min(claim, recent)
	for _, s := range lastN(samples, CPUCapHold) {
		if s.Cap {
			claim = math.Max(claim, s.V)
		}
	}
	return math.Max(CPULearnFloor, claim*(1+CPULearnMargin)), true
}

// oomBump is the synthetic sample for a run killed for memory at size.
func oomBump(size float64) float64 {
	return math.Max(OOMBumpRatio*size, size+float64(OOMBumpMin))
}

// memoryKill says whether a failed run ended for using too much memory,
// and the size it had reached: its --mem (the cap it was killed at) or its
// sampled peak if larger. Memory kills are the macOS caps' "memory-cap", a
// cgroup OOM kill on Linux (run's "oom", or an oom_kill count from the
// scope's memory.events), or a SIGKILL (exit 137) whose sampled peak
// reached OOMNearCap of --mem. A run that succeeded was not killed, whatever
// its cgroup's counters say (a detached unit's count outlives a retry).
// Windows commit-limit failures can't be told apart yet.
func memoryKill(why string, oomKills float64, sigkill, failed bool, peak, mem float64) (float64, bool) {
	if mem <= 0 || !failed {
		return 0, false
	}
	if why == "memory-cap" || why == "oom" || oomKills > 0 || (sigkill && peak >= OOMNearCap*mem) {
		return math.Max(peak, mem), true
	}
	return 0, false
}

// endedOK says whether an ended event is a successful run worth learning
// from: an exit code of 0, nothing that stopped it, not a hold or reserve.
func endedOK(e map[string]any) bool {
	if e["event"] != "ended" || !isInt(e["code"]) || truthy(e["held"]) || truthy(e["why"]) || truthy(e["reserve"]) {
		return false
	}
	code, _ := num(e["code"])
	return code == 0
}

// endedMemSample is the memory sample an ended event teaches: its peak
// after a successful run, a bump after a memory kill.
func endedMemSample(e map[string]any) (sizeSample, bool) {
	if e["event"] != "ended" || truthy(e["held"]) || truthy(e["reserve"]) {
		return sizeSample{}, false
	}
	at := numOr(e, "time", 0)
	peak := numOr(e, "mem_peak", 0)
	code, _ := num(e["code"])
	signal, _ := num(e["signal"])
	sigkill := signal == 9 || (isInt(e["code"]) && code == 137)
	failed := signal != 0 || code != 0 || truthy(e["why"])
	if size, killed := memoryKill(str(e["why"]), numOr(e, "oom_kill", 0), sigkill, failed, peak,
		numOr(e, "mem", 0)); killed {
		return sizeSample{V: oomBump(size), T: at, Bump: true}, true
	}
	if endedOK(e) && isInt(e["mem_peak"]) {
		return sizeSample{V: peak, T: at}, true
	}
	return sizeSample{}, false
}

// endedCPUSample is the CPU sample of a successful ended event: its peak
// cores, at most its --cores, marked capped when it used them all. A run
// shorter than CPULearnMinRun never reaches its smoothed peak: it counts its
// mean use (CPU seconds over run time), and teaches nothing when that was
// not measured (its --cores are what it asked for, not what it used).
func endedCPUSample(e map[string]any) (sizeSample, bool) {
	if !isNumber(e["cores"]) || truthy(e["io"]) || truthy(e["exclusive"]) {
		return sizeSample{}, false
	}
	peak, hasPeak := num(e["cores_peak"])
	cores, _ := num(e["cores"])
	at := numOr(e, "time", 0)
	if run := numOr(e, "run", 0); run < CPULearnMinRun {
		used, ok := num(e["cpu_s"])
		if !ok || run <= 0 {
			return sizeSample{}, false
		}
		peak = math.Max(peak, used/run)
	} else if !hasPeak {
		return sizeSample{}, false
	}
	if peak >= CPUCapped*cores {
		return sizeSample{V: cores, T: at, Cap: true}, true
	}
	return sizeSample{V: math.Min(peak, cores), T: at}, true
}

// endedDiskSamples are the disk growth samples (per mount) of a successful
// ended event.
func endedDiskSamples(e map[string]any) map[string]sizeSample {
	peaks, _ := e["disk_peak"].(map[string]any)
	if live, ok := e["disk_peak"].(map[string]int64); ok { // not yet through JSON
		peaks = map[string]any{}
		for k, v := range live {
			peaks[k] = float64(v)
		}
	}
	out := map[string]sizeSample{}
	for mount, v := range peaks {
		if f, ok := num(v); ok && f >= 0 {
			out[mount] = sizeSample{V: f, T: numOr(e, "time", 0)}
		}
	}
	return out
}

// memSamples are the learned memory samples for x's label: this agent's
// once it has MemHistoryRuns, else any agent's, else its kind's (labels.go).
func (c *Coordinator) memSamples(x *Lease) []sizeSample {
	c.loadSamples()
	samples, _ := learnedFrom(c.peakSamples, x.Agent, x.Label, MemHistoryRuns)
	return samples
}

// memHistory is memSamples, else the project's samples, and where they are
// from ("" without any).
func (c *Coordinator) memHistory(x *Lease) ([]sizeSample, string) {
	c.loadSamples()
	samples, from := learnedFrom(c.peakSamples, x.Agent, x.Label, MemHistoryRuns)
	if len(samples) == 0 {
		if samples = c.peakSamples[projectKey(c.project(x))]; len(samples) > 0 {
			from = "project"
		}
	}
	return samples, from
}

// learnedFromKey is learnedFrom, also returning the runKey whose slice won.
func learnedFromKey[T any](samples map[runKey][]T, agent, label string, enough int) (runKey, []T, string) {
	var someKey runKey
	var some []T
	from := ""
	if k := agentKey(agent, label); len(samples[k]) > 0 {
		list := samples[k]
		if len(list) >= enough {
			return k, list, "label"
		}
		someKey, some, from = k, list, "label"
	}
	if k := anyKey(label); len(samples[k]) > 0 {
		list := samples[k]
		if len(list) >= enough {
			return k, list, "label"
		}
		if len(list) > len(some) {
			someKey, some, from = k, list, "label"
		}
	}
	if kind := labelKind(label); kind != label {
		if k := anyKey(kind); len(samples[k]) > 0 {
			list := samples[k]
			if len(list) >= enough {
				return k, list, "similar"
			}
			if len(list) > len(some) {
				someKey, some, from = k, list, "similar"
			}
		}
	}
	return someKey, some, from
}

// memEstimate is x's label's learned memory estimate.
func (c *Coordinator) memEstimate(x *Lease) (sizeEstimate, bool) {
	c.loadSamples()
	key, samples, _ := learnedFromKey(c.peakSamples, x.Agent, x.Label, MemHistoryRuns)
	n := len(samples)
	if n == 0 {
		return sizeEstimate{}, false
	}
	firstPtr, last := &samples[0], samples[n-1]
	if entry, ok := c.memEstCache[key]; ok && entry.ptr == firstPtr && entry.n == n && entry.last == last {
		return entry.est, true
	}
	est, ok := estimateSize(samples, PeakSizingMargin)
	if !ok {
		return sizeEstimate{}, false
	}
	if c.memEstCache == nil {
		c.memEstCache = make(map[runKey]memEstCacheEntry, 32)
	}
	c.memEstCache[key] = memEstCacheEntry{ptr: firstPtr, n: n, last: last, est: est}
	return est, true
}

// diskEstimate is x's label's learned disk growth estimate on mount.
func (c *Coordinator) diskEstimate(x *Lease, mount string) (sizeEstimate, bool) {
	c.runs(x.Agent, x.Label)
	samples := c.diskSamples[agentKey(x.Agent, x.Label)][mount]
	if len(samples) < MemHistoryRuns {
		samples = c.diskSamples[anyKey(x.Label)][mount]
	}
	return estimateSize(samples, PeakSizingMargin)
}

// undersized is a warning when x's --mem is below what its label recently
// needed: under the estimate right after a memory kill, or under the largest
// of its last runs' peaks; "" otherwise.
func (c *Coordinator) undersized(x *Lease) string {
	if x.IO || x.Peak > 0 || x.Label == "" {
		return ""
	}
	est, ok := c.memEstimate(x)
	if !ok || float64(x.Mem) >= est.Value {
		return ""
	}
	switch {
	case est.Bumped:
		return fmt.Sprintf("--mem %s is below what %s needs: a recent run was killed for memory; "+
			"--mem %s suggested (%d run(s))", human(float64(x.Mem)), x.Label, human(est.Value), est.Runs)
	case float64(x.Mem) < est.Recent:
		return fmt.Sprintf("--mem %s is below what %s peaked at recently (%s); --mem %s suggested (%d run(s))",
			human(float64(x.Mem)), x.Label, human(est.Recent), human(est.Value), est.Runs)
	}
	return ""
}

// cpuOversized is a hint when x's --cores is over CPUOversizeFactor times
// its label's learned claim (and at least CPUOversizeMin above it).
func (c *Coordinator) cpuOversized(x *Lease) string {
	if x.IO || x.Exclusive || len(x.ExclusiveLocks) > 0 || x.Headroom != 0 || x.Reserve || x.Label == "" {
		return ""
	}
	claim, ok := c.learnedClaim(x)
	if !ok || x.Cores <= CPUOversizeFactor*claim || x.Cores-claim < CPUOversizeMin {
		return ""
	}
	return fmt.Sprintf("--cores %s is over %gx what %s's recent runs used (claim %s cores); --cores %s would do",
		g(x.Cores), CPUOversizeFactor, x.Label, g(round(claim, 1)), g(math.Ceil(claim)))
}

// diskMissized warns when a --disk reservation is below the label's recent
// growth on that mount, or over OversizeFactor times its estimate.
func (c *Coordinator) diskMissized(x *Lease) []string {
	var out []string
	for _, mount := range sortedKeys(x.Disk) {
		size := float64(x.Disk[mount])
		est, ok := c.diskEstimate(x, mount)
		if !ok {
			continue
		}
		switch {
		case size < est.Recent:
			out = append(out, fmt.Sprintf("--disk %s:%s is below what %s recently wrote there (%s); --disk %s:%s suggested",
				mount, human(size), x.Label, human(est.Recent), mount, human(est.Value)))
		case size > OversizeFactor*est.Value && size-est.Value >= float64(DiskOversizeMin):
			out = append(out, fmt.Sprintf("--disk %s:%s is over %gx what %s grew the disk by (%s over %d run(s)); "+
				"--disk %s:%s would do", mount, human(size), OversizeFactor, x.Label, human(est.Peak), est.Runs,
				mount, human(est.Value)))
		}
	}
	return out
}

// sizeWarning is every sizing warning for a request (memory over or under
// its label's estimate, --cores far above its learned claim, --disk off its
// learned growth), one per line, or "".
func (c *Coordinator) sizeWarning(x *Lease) string {
	var out []string
	for _, w := range []string{c.oversized(x), c.undersized(x), c.cpuOversized(x)} {
		if w != "" {
			out = append(out, w)
		}
	}
	out = append(out, c.diskMissized(x)...)
	return strings.Join(out, "\n")
}

// -- disk growth (#11)

// sampleDisk measures, for every lease with a --disk reservation, how far
// each reserved mount's free space has dropped since the lease was first
// seen, keeping the largest drop. Concurrent leases on one mount each see
// the others' writes, so it is an upper bound on what the lease wrote.
func (c *Coordinator) sampleDisk() {
	free := map[string]int64{}
	live := map[string]bool{}
	for _, x := range c.State.Leases {
		if len(x.Disk) == 0 {
			continue
		}
		live[x.ID] = true
		base := c.diskBase[x.ID]
		if base == nil {
			base = map[string]int64{}
			c.diskBase[x.ID] = base
		}
		for mount := range x.Disk {
			f, ok := free[mount]
			if !ok {
				f = c.diskFree(mount)
				free[mount] = f
			}
			if f <= 0 {
				continue // unreadable
			}
			if _, seen := base[mount]; !seen {
				base[mount] = f
			}
			if growth := base[mount] - f; growth > 0 {
				if c.diskGrowth[x.ID] == nil {
					c.diskGrowth[x.ID] = map[string]int64{}
				}
				c.diskGrowth[x.ID][mount] = max(c.diskGrowth[x.ID][mount], growth)
			}
		}
	}
	for id := range c.diskBase {
		if !live[id] {
			delete(c.diskBase, id)
			delete(c.diskGrowth, id)
		}
	}
}

// diskPeaks is a lease's measured disk growth per reserved mount, for its
// ended event and job record (0 where nothing grew).
func (c *Coordinator) diskPeaks(x *Lease) map[string]int64 {
	if _, measured := c.diskBase[x.ID]; !measured {
		return nil
	}
	out := map[string]int64{}
	for mount := range c.diskBase[x.ID] {
		out[mount] = c.diskGrowth[x.ID][mount]
	}
	return out
}

// diskMeasured is the largest drop in mount's free space that any running
// lease on it has seen since it started.
func (c *Coordinator) diskMeasured(mount string) int64 {
	var top int64
	for _, x := range c.State.Leases {
		if _, ok := x.Disk[mount]; ok {
			top = max(top, c.diskGrowth[x.ID][mount])
		}
	}
	return top
}

// diskLow raises disk-low for each mount with running --disk leases whose
// free space is below DiskMargin, naming the leases that grew it most.
func (c *Coordinator) diskLow(raise func(*Alert, string), still func(kind, subject string) bool) {
	leases := map[string][]*Lease{}
	for _, x := range c.State.Leases {
		for mount := range x.Disk {
			leases[mount] = append(leases[mount], x)
		}
	}
	for _, mount := range sortedKeys(leases) {
		free := c.diskFree(mount)
		if free <= 0 || free >= DiskMargin || still(alertDiskLow, mount) {
			continue
		}
		on := leases[mount]
		sort.SliceStable(on, func(i, j int) bool {
			return c.diskGrowth[on[i].ID][mount] > c.diskGrowth[on[j].ID][mount]
		})
		var names []string
		for _, x := range on[:min(3, len(on))] {
			names = append(names, fmt.Sprintf("%s (%s) +%s of %s reserved", x.ID, x.Label,
				human(float64(c.diskGrowth[x.ID][mount])), human(float64(x.Disk[mount]))))
		}
		top := on[0]
		detail := fmt.Sprintf("%s free on %s, under the %s margin; grew most: %s", human(float64(free)), mount,
			human(float64(DiskMargin)), strings.Join(names, ", "))
		raise(&Alert{Kind: alertDiskLow, Subject: mount, Since: c.now(), Agent: top.Agent, Lease: top.ID,
			Detail: detail}, detail+". Free space there, or stop the job before the disk fills.")
	}
}
