package main

import (
	"fmt"
	"math"
)

// -- admission

func isWSLVM(vm VM) bool { return vm.Name == "wsl" }

func (c *Coordinator) isWSLLease(x *Lease) bool {
	return x.WSL || c.wslDetected[x.ID]
}

func (c *Coordinator) wslLeases() []*Lease {
	var out []*Lease
	for _, x := range c.State.Leases {
		if c.isWSLLease(x) {
			out = append(out, x)
		}
	}
	return out
}

func (c *Coordinator) wslVMMemTotal() int64 {
	if len(c.vms) == 0 {
		return 0
	}
	held := make(map[int]bool, len(c.State.Leases))
	for _, x := range c.State.Leases {
		held[x.PID] = true
	}
	var sum int64
	for _, vm := range c.vms {
		if !held[vm.PID] && isWSLVM(vm) {
			sum += vm.Mem
		}
	}
	return sum
}

func (c *Coordinator) otherVMMem() int64 {
	if len(c.vms) == 0 {
		return 0
	}
	held := make(map[int]bool, len(c.State.Leases))
	for _, x := range c.State.Leases {
		held[x.PID] = true
	}
	var sum int64
	for _, vm := range c.vms {
		if !held[vm.PID] && !isWSLVM(vm) {
			sum += vm.Mem
		}
	}
	return sum
}

func (c *Coordinator) wslMemShares(leases []*Lease) map[string]int64 {
	total := c.wslVMMemTotal()
	if total <= 0 {
		return nil
	}
	var wsl []*Lease
	var weightSum int64
	for _, x := range leases {
		if c.isWSLLease(x) {
			wsl = append(wsl, x)
			weightSum += max(x.Mem, 1)
		}
	}
	if len(wsl) == 0 {
		return nil
	}
	out := make(map[string]int64, len(wsl))
	rem := total
	for i, x := range wsl {
		if i == len(wsl)-1 {
			out[x.ID] = rem
		} else {
			share := int64(math.Round(float64(total) * float64(max(x.Mem, 1)) / float64(weightSum)))
			share = min(rem, max(int64(0), share))
			out[x.ID] = share
			rem -= share
		}
	}
	return out
}

func (c *Coordinator) leaseFootprint(x *Lease) int64 {
	fp := c.footprintOf(x.PID)
	if c.isWSLLease(x) {
		if shares := c.wslMemShares(c.State.Leases); len(shares) > 0 {
			fp += shares[x.ID]
		}
	}
	return fp
}

func (c *Coordinator) unleasedWSLMem() int64 {
	total := c.wslVMMemTotal()
	if total <= 0 {
		return 0
	}
	var leased int64
	for _, x := range c.wslLeases() {
		leased += c.memClaim(x)
	}
	return max(0, total-leased)
}

// vmsUnleased are measured VMs not already counted by a lease (a hold on the VM).
func (c *Coordinator) vmsUnleased() []VM {
	if len(c.vms) == 0 {
		return []VM{}
	}
	held := make(map[int]bool, len(c.State.Leases))
	for _, x := range c.State.Leases {
		held[x.PID] = true
	}
	hasWSL := len(c.wslLeases()) > 0
	out := []VM{}
	for _, vm := range c.vms {
		if !held[vm.PID] && !(hasWSL && isWSLVM(vm)) {
			out = append(out, vm)
		}
	}
	return out
}

func (c *Coordinator) vmCores() float64 {
	sum := 0.0
	for _, vm := range c.vmsUnleased() {
		sum += vm.Cores
	}
	return sum
}

func (c *Coordinator) vmMem() int64 {
	var sum int64
	for _, vm := range c.vmsUnleased() {
		sum += vm.Mem
	}
	if len(c.wslLeases()) > 0 {
		sum += c.unleasedWSLMem()
	}
	return sum
}

// unleased is cores busy with work nobody leased (agents not using
// agent-coord). A lease counted once (see countedOnce) counts here as in
// netBusy: a just-shrunk elastic lease's use still in the smoothed busy
// figure is its own, not someone else's. Every other lease counts its claim.
func (c *Coordinator) unleased() float64 {
	return c.unleasedWith(c.countedOnce(), c.nesting(), c.vmCores())
}

func (c *Coordinator) unleasedWith(once map[string]bool, outerOf map[string]string, vmCores float64) float64 {
	leased := 0.0
	for _, x := range c.State.Leases {
		claim := c.cpuClaim(x)
		if own, ok := c.ownCores[x.ID]; ok && once[x.ID] {
			if _, nested := outerOf[x.ID]; !nested {
				claim = math.Max(claim, math.Min(own, c.sizeAvg[x.ID]))
			}
		}
		leased += claim
	}
	return math.Max(0, c.busy-vmCores-leased)
}

// cpuClaim is the full size for a CPU lease; observed use for IO (zero
// before sampling).
func (c *Coordinator) cpuClaim(x *Lease) float64 {
	if x.IO {
		return c.measuredCores[x.ID]
	}
	return x.Cores
}

// learnedCores is the label's learned CPU claim (see LearnedCPU), or false
// when it has too few measured runs or the lease must count at its size.
func (c *Coordinator) learnedCores(x *Lease) (float64, bool) {
	if !c.learnedCPU || x.IO || x.Reserve || x.Exclusive || len(x.ExclusiveLocks) > 0 ||
		x.Headroom != 0 || x.MaxCores > 0 || x.Label == "" {
		return 0, false
	}
	return c.learnedClaim(x)
}

// learnedClaim is cpuEstimate (sizing.go) over the samples of x's label:
// this agent's, else any agent's, else its kind's, else its project's.
func (c *Coordinator) learnedClaim(x *Lease) (float64, bool) {
	key, samples, _ := c.coresHistoryKey(x)
	n := len(samples)
	if n < CPULearnRuns || n == 0 {
		return 0, false
	}
	firstPtr, last := &samples[0], samples[n-1]
	if entry, ok := c.cpuEstCache[key]; ok && entry.ptr == firstPtr && entry.n == n && entry.last == last {
		return entry.claim, entry.ok
	}
	claim, ok := cpuEstimate(samples, CPULearnRuns)
	if c.cpuEstCache == nil {
		c.cpuEstCache = make(map[runKey]cpuEstCacheEntry, 32)
	}
	c.cpuEstCache[key] = cpuEstCacheEntry{ptr: firstPtr, n: n, last: last, claim: claim, ok: ok}
	return claim, ok
}

// coresHistoryKey is coresHistory, also returning the runKey whose slice won.
func (c *Coordinator) coresHistoryKey(x *Lease) (runKey, []sizeSample, string) {
	c.loadSamples()
	key, samples, from := learnedFromKey(c.coresSamples, x.Agent, x.Label, CPULearnRuns)
	if len(samples) < CPULearnRuns {
		// A new label: its project's recent runs, given more of them.
		if project := c.project(x); project != "default" {
			pk := projectKey(project)
			if all := c.coresSamples[pk]; len(all) >= CPULearnProjectRuns {
				return pk, all, "project"
			}
		}
	}
	return key, samples, from
}

// coresHistory is the CPU samples to size x by, and where they are from:
// "label", "similar" (its kind, labels.go), "project", or "" without any.
func (c *Coordinator) coresHistory(x *Lease) ([]sizeSample, string) {
	_, samples, from := c.coresHistoryKey(x)
	return samples, from
}

// cpuNeed is the cores a lease is admitted and warmed up at: its claim, or
// its label's learned claim when that is smaller.
func (c *Coordinator) cpuNeed(x *Lease) float64 {
	claim := c.cpuClaim(x)
	if learned, ok := c.learnedCores(x); ok {
		return math.Min(claim, learned)
	}
	return claim
}

// cpuLimit is the cores req may be admitted within: the machine's, or
// cpuOvercommit times them while host CPU pressure is low and no running
// lease or req needs its cores guaranteed.
func (c *Coordinator) cpuLimit(req *Lease) float64 {
	cores, _ := c.capacity()
	if c.cpuOvercommit <= 1 || c.cpuPSI == nil || *c.cpuPSI > CPUPSILimit ||
		req.Exclusive || len(req.ExclusiveLocks) > 0 || req.Headroom != 0 || req.Reserve {
		return cores
	}
	for _, x := range c.State.Leases {
		if !x.IO && (len(x.ExclusiveLocks) > 0 || x.Headroom != 0 || x.Exclusive) {
			return cores
		}
	}
	return cores * c.cpuOvercommit
}

// memClaim is the memory admission counts for x: its size, or with --peak
// that peak plus PeakSizingMargin (--mem stays the hard cap).
func (c *Coordinator) memClaim(x *Lease) int64 {
	if x.IO && x.Granted != nil {
		return max(x.Mem, c.footprintOf(x.PID))
	}
	if x.Peak > 0 && !x.IO {
		return min(x.Mem, withMargin(x.Peak))
	}
	return x.Mem
}

// learnedMem is the label's learned memory ceiling when it should govern
// admission instead of a high explicit --mem, or false when the lease must
// count at its memClaim (history off, too few runs, --io, --reserve,
// --exclusive-memory, explicit --peak, or a running lease that already
// exceeded its label's history).
func (c *Coordinator) learnedMem(x *Lease) (int64, bool) {
	if !c.measuredMem || !MemHistory || x.IO || x.Reserve || x.ExclusiveMemory || x.Peak > 0 || x.Label == "" {
		return 0, false
	}
	expected, ok := c.labelCeiling(x)
	if !ok || expected <= 0 {
		return 0, false
	}
	if x.Granted != nil && max(c.memPeak[x.ID], c.memUse[x.ID]) > expected {
		return 0, false
	}
	return expected, true
}

// memNeed is the memory a lease is admitted and counted at: its memClaim, or
// its label's learned ceiling when that is smaller.
func (c *Coordinator) memNeed(x *Lease) int64 {
	claim := c.memClaim(x)
	if learned, ok := c.learnedMem(x); ok {
		return min(claim, learned)
	}
	return claim
}

func withMargin(peak int64) int64 {
	return int64(math.Ceil(float64(peak) * (1 + PeakSizingMargin)))
}

// oversized is a warning when x asks for more than OversizeFactor times
// its label's learned memory estimate (and at least OversizeMin more), or "".
func (c *Coordinator) oversized(x *Lease) string {
	if x.IO || x.Peak > 0 {
		return ""
	}
	est, ok := c.memEstimate(x)
	if !ok || est.Value <= 0 || float64(x.Mem) <= OversizeFactor*est.Value || float64(x.Mem)-est.Value < float64(OversizeMin) {
		return ""
	}
	return fmt.Sprintf("--mem %s is over %gx what %s is estimated to need (peak %s over %d run(s)); --mem %s "+
		"would do, or pass --peak if you measured it elsewhere", human(float64(x.Mem)), OversizeFactor, x.Label,
		human(est.Peak), est.Runs, human(est.Value))
}

// fitsAt says whether x would start now, ignoring the line, at mem.
func (c *Coordinator) fitsAt(x *Lease, mem int64) bool {
	probe := *x
	probe.Mem, probe.Peak = mem, 0
	kind, _ := c.why(&probe)
	return kind == ""
}

// measuredMemOf attributes a PID's footprint only once, even across
// multiple leases.
func (c *Coordinator) measuredMemOf(leases []*Lease) map[string]int64 {
	remaining, out := map[int]int64{}, map[string]int64{}
	wslShares := c.wslMemShares(c.State.Leases)
	for _, x := range leases {
		budget, ok := remaining[x.PID]
		if !ok {
			budget = c.footprintOf(x.PID)
			remaining[x.PID] = budget
		}
		take := min(c.memClaim(x), budget)
		remaining[x.PID] -= take
		out[x.ID] = min(c.memClaim(x), take+wslShares[x.ID])
	}
	return out
}

func sumValues[K comparable](m map[K]int64) int64 {
	var sum int64
	for _, v := range m {
		sum += v
	}
	return sum
}

// -- measured memory admission

func (c *Coordinator) memTotal() int64 {
	if !c.customCapacity {
		return memTotal()
	}
	_, mem := c.capacity()
	return mem + ReserveMem
}

// growth is the memory lease x may still take beyond its use at the last
// sample: back up to its peak in full, then a share of the rest of its size:
// all of it while the lease is young, unsampled or still ramping up (its
// peak rose in the last MemRamp), else MemGrowth of it but at least
// MemGrowthFloor. Never more than its size less its use: the hard cap stops
// it there. A reserved lease (--reserve) holds all of that for its whole life.
func (c *Coordinator) growth(x *Lease, now float64) int64 {
	size := c.memClaim(x)
	use := min(c.memUse[x.ID], size)
	if x.Reserve {
		return size - use
	}
	peak := min(max(c.memPeak[x.ID], use), size)
	left := size - peak
	_, sampled := c.memUse[x.ID]
	if !sampled && !x.ExclusiveMemory {
		if expected, ok := c.labelCeiling(x); ok && expected < size {
			return min(expected, size)
		}
	}
	if sampled {
		if expected, ok := c.labelCeiling(x); ok && peak <= expected {
			// Runs of this label peaked below expected: once sampled, count
			// growth to it (at least the floor), young or not. A lease that
			// goes past it loses this and counts as below.
			return (peak - use) + max(min(left, MemGrowthFloor), min(expected, size)-peak)
		}
	}
	roseAt := math.Inf(-1)
	if step, ok := c.memStep[x.ID]; ok {
		roseAt = step.At
	}
	granted := now
	if x.Granted != nil {
		granted = *x.Granted
	}
	ramping := !sampled || now-granted < MemRamp || now-roseAt < MemRamp
	share := left
	if !ramping {
		share = max(min(left, MemGrowthFloor), int64(MemGrowth*float64(left)))
	}
	return (peak - use) + share
}

// memDiscount is how much of x's hard cap (beyond current use) is left
// unreserved by its growth allowance.
func (c *Coordinator) memDiscount(x *Lease, g int64) int64 {
	size := c.memClaim(x)
	use := min(c.memUse[x.ID], size)
	return max(0, size-use-g)
}

// memMargin bounds the extra safety margin for measured memory admission by
// the total unreserved discount across running leases (zero on an idle host).
func (c *Coordinator) memMargin(total, discount int64) int64 {
	return min(int64(MemMargin*float64(total)), discount)
}

// labelCeiling is the lease's label's learned memory estimate (sizing.go;
// this agent's runs, else any agent's), once it has MemHistoryRuns samples
// or a recent memory kill, or with --peak that peak plus PeakSizingMargin.
func (c *Coordinator) labelCeiling(x *Lease) (int64, bool) {
	if !MemHistory || x.IO {
		return 0, false
	}
	if x.Peak > 0 {
		return withMargin(x.Peak), true
	}
	est, ok := c.memEstimate(x)
	if !ok || (est.Runs < MemHistoryRuns && !est.Bumped) {
		return 0, false
	}
	return int64(est.Value), true
}

// memRoom is (room, overcommit room) for new leases under measured
// admission, with the leases in ending gone (they return what they use), or
// ok=false when it is off or nothing has been measured yet.
//
// room: memory actually available (at most RAM), less every remaining
// lease's growth allowance, the reserve and MemMargin of RAM.
// overcommit room: what MemOvercommit times the lease capacity leaves beside
// the remaining leases' sizes and unleased VMs.
func (c *Coordinator) memRoom(ending []*Lease) (int64, int64, bool) {
	return c.memRoomFor(0, ending)
}

func (c *Coordinator) memRoomFor(extraDiscount int64, ending []*Lease) (int64, int64, bool) {
	if !c.measuredMem || c.available == nil {
		return 0, 0, false
	}
	now := c.now()
	total := c.memTotal()
	gone := map[*Lease]bool{}
	var freed int64
	for _, x := range ending {
		gone[x] = true
		freed += min(c.memUse[x.ID], c.memClaim(x))
	}
	var growth, sizes, discount int64
	for _, x := range c.State.Leases {
		if gone[x] {
			continue
		}
		g := c.growth(x, now)
		growth += g
		discount += c.memDiscount(x, g)
		sizes += c.memNeed(x)
	}
	room := min(*c.available, total) + freed - growth - c.baseReserve() - c.memMargin(total, discount+extraDiscount)
	sizes += c.vmMem()
	_, capMem := c.capacity()
	return room, int64(MemOvercommit*float64(capMem)) - sizes, true
}

// memFitsFor says whether need fits by measured use, crediting extraDiscount
// back into the unreserved safety margin.
func (c *Coordinator) memFitsFor(need, extraDiscount int64, ending []*Lease) bool {
	room, over, ok := c.memRoomFor(extraDiscount, ending)
	return ok && need <= min(room, over)
}

func isWarming(x *Lease, now float64) bool {
	granted := now
	if x.Granted != nil {
		granted = *x.Granted
	}
	return !x.Running && now-granted < Warmup
}

func (c *Coordinator) reservedCPU(leases []*Lease) float64 {
	now := c.now()
	sum := 0.0
	for _, x := range leases {
		warming := isWarming(x, now)
		if x.IO || !(warming || len(x.ExclusiveLocks) > 0 || x.Reserve || x.Elastic) {
			continue
		}
		if warming {
			sum += c.cpuNeed(x)
		} else {
			sum += x.Cores
		}
	}
	return sum
}

// nesting maps each measured lease whose process is inside another measured
// lease's tree (a lease started from within a lease, or two leases on one
// pid) to the outermost such lease: its measurement includes the inner
// one's use.
func (c *Coordinator) nesting() map[string]string {
	if len(c.ownCores) < 2 {
		return nil
	}
	measured := make([]*Lease, 0, min(len(c.State.Leases), len(c.ownCores)))
	for _, x := range c.State.Leases {
		if _, ok := c.ownCores[x.ID]; ok {
			measured = append(measured, x)
		}
	}
	m := len(measured)
	if m < 2 {
		return nil
	}
	// Map PID -> measured indices so single-PID / small process trees run in
	// O(H) instead of O(H^2). Iterate outer index j in ascending order so each
	// inner i picks the smallest matching j, matching the original order.
	pidToIdx := make(map[int][]int, m)
	for i, x := range measured {
		pidToIdx[x.PID] = append(pidToIdx[x.PID], i)
	}
	var bestBuf [64]int
	var best []int
	if m <= len(bestBuf) {
		best = bestBuf[:m]
	} else {
		best = make([]int, m)
	}
	for i := range best {
		best[i] = -1
	}
	found := false
	for j, outer := range measured {
		tree, ok := c.trees[outer.ID]
		if ok {
			if len(tree) <= m {
				for pid := range tree {
					for _, i := range pidToIdx[pid] {
						if i != j && best[i] == -1 && (pid != outer.PID || j < i) {
							best[i] = j
							found = true
						}
					}
				}
			} else {
				for i, x := range measured {
					if i != j && best[i] == -1 && tree[x.PID] && (x.PID != outer.PID || j < i) {
						best[i] = j
						found = true
					}
				}
			}
		} else {
			for _, i := range pidToIdx[outer.PID] {
				if j < i && best[i] == -1 {
					best[i] = j
					found = true
				}
			}
		}
	}
	if !found {
		return nil
	}
	outerOf := make(map[string]string, 4)
	for i, j := range best {
		if j >= 0 {
			outerOf[measured[i].ID] = measured[j].ID
		}
	}
	for inner, root := range outerOf {
		seen := map[string]bool{inner: true}
		for {
			next, ok := outerOf[root]
			if !ok || seen[root] {
				break
			}
			seen[root] = true
			root = next
		}
		outerOf[inner] = root
	}
	return outerOf
}

// countedOnce are leases reserved at their full size all along, unless IO:
// exclusive on a lock (timing runs), reserved, or elastic (at their grant).
// Their own measured use comes out of the measured load.
func (c *Coordinator) countedOnce() map[string]bool {
	var out map[string]bool
	for _, x := range c.State.Leases {
		if !x.IO && (len(x.ExclusiveLocks) > 0 || x.Reserve || x.Elastic) {
			if out == nil {
				out = map[string]bool{}
			}
			out[x.ID] = true
		}
	}
	return out
}

// onceCap is how much of a counted-once lease's measured use is its own: its
// size, or the size it had over the smoothing window (a shrink is not yet
// out of the busy figure either).
func (c *Coordinator) onceCap(x *Lease) float64 {
	return math.Max(x.Cores, c.sizeAvg[x.ID])
}

// netBusy is measured busy cores, less the own use of leases counted once
// (timing runs, reserved and elastic leases), so each counts once, at its
// size, not at its size plus its measured use. Only use up to its size (see
// onceCap) comes off, per outermost process tree: up to the sizes of the
// counted-once leases in it. Busy cores outside every lease's process tree
// are that lease's too, as in unleased(): what is left of them after the
// other CPU leases' unmeasured claims comes off as well, up to each
// counted-once lease's unmeasured size.
func (c *Coordinator) netBusy(released map[string]bool) float64 {
	once := c.countedOnce()
	warming := c.warmingOnceWith(once, c.now())
	return c.netBusyWith(released, once, warming, c.nesting(), c.vmCores())
}

func (c *Coordinator) netBusyWith(released map[string]bool, once, warming map[string]bool, outerOf map[string]string, vmCores float64) float64 {
	if len(released) > 0 && (len(once) > 0 || len(warming) > 0) {
		// Copy only if released would mutate shared maps.
		if len(once) > 0 {
			cp := make(map[string]bool, len(once))
			for k, v := range once {
				if !released[k] {
					cp[k] = v
				}
			}
			once = cp
		}
		if len(warming) > 0 {
			cp := make(map[string]bool, len(warming))
			for k, v := range warming {
				if !released[k] {
					cp[k] = v
				}
			}
			warming = cp
		}
	}
	var inside map[string]float64 // counted-once leases nested in each outermost tree
	if len(outerOf) > 0 && len(once) > 0 {
		for _, x := range c.State.Leases {
			if root, nested := outerOf[x.ID]; nested && once[x.ID] {
				if inside == nil {
					inside = map[string]float64{}
				}
				inside[root] += c.onceCap(x)
			}
		}
	}
	net := c.busy
	attributed, slack, openOnce := 0.0, 0.0, 0.0
	anyOnce := false
	for _, x := range c.State.Leases {
		if _, nested := outerOf[x.ID]; nested {
			continue
		}
		own := c.ownCores[x.ID]
		attributed += own
		if x.IO {
			continue
		}
		used := math.Min(own, x.Cores)
		if warming[x.ID] {
			// Counted at its claim in reservedCPU: only its own use (up to
			// the claim) comes off, never outside load.
			net -= math.Min(own, c.cpuNeed(x))
			continue
		}
		if once[x.ID] {
			limit := c.onceCap(x) + inside[x.ID]
			used = math.Min(own, limit)
			net -= used
			openOnce += limit - used
			anyOnce = true
		} else {
			slack += x.Cores - used
		}
	}
	if anyOnce {
		outside := c.busy - vmCores - attributed
		net -= math.Min(openOnce, math.Max(0, outside-slack))
	}
	return math.Max(0, net)
}

// warmingOnce are warming CPU leases whose own measured use comes out of
// the busy figure (WarmupOnce), since they count at their claim meanwhile.
func (c *Coordinator) warmingOnce() map[string]bool {
	return c.warmingOnceWith(c.countedOnce(), c.now())
}

func (c *Coordinator) warmingOnceWith(once map[string]bool, now float64) map[string]bool {
	if !c.warmupOnce {
		return nil
	}
	var out map[string]bool
	for _, x := range c.State.Leases {
		if !x.IO && !once[x.ID] && isWarming(x, now) {
			if out == nil {
				out = map[string]bool{}
			}
			out[x.ID] = true
		}
	}
	return out
}

// outOfBusy are leases counted in reservedCPU whose own use netBusy takes out.
func (c *Coordinator) outOfBusy() map[string]bool {
	out := c.countedOnce()
	for id := range c.warmingOnce() {
		if out == nil {
			out = map[string]bool{}
		}
		out[id] = true
	}
	return out
}

// warming are leases started in the last Warmup seconds: not yet at full
// speed, so not yet fully in the measurement.
func (c *Coordinator) warming() []*Lease {
	now := c.now()
	var out []*Lease
	for _, x := range c.State.Leases {
		if isWarming(x, now) {
			out = append(out, x)
		}
	}
	return out
}

// usage is (cores, memory) in use. CPU is measured, since leases mostly use
// less than they ask and sharing CPU only slows everyone a little (each
// lease is capped at its size, at nice 19); new leases count at their size
// until they ramp up. Memory counts every lease at its size, since running
// out of it means swapping or killing.
func (c *Coordinator) usage(borrow map[string]bool) (float64, int64) {
	leases := c.State.Leases
	ioUsed := 0.0
	var mem int64
	var rest []*Lease
	if len(borrow) == 0 {
		rest = leases
		for _, x := range leases {
			if x.IO {
				ioUsed += c.cpuClaim(x)
			}
			mem += c.memClaim(x)
		}
	} else {
		rest = make([]*Lease, 0, len(leases))
		for _, x := range leases {
			if x.IO {
				ioUsed += c.cpuClaim(x)
			}
			if !borrow[x.ID] {
				rest = append(rest, x)
			}
			mem += c.memClaim(x)
		}
	}
	cores := math.Max(c.netBusy(borrow), ioUsed) + c.reservedCPU(rest)
	return cores, mem + c.vmMem()
}

func (c *Coordinator) exclusiveResources(x *Lease) []string {
	if x.Exclusive {
		return []string{"machine"}
	}
	return x.ExclusiveLocks
}

func (c *Coordinator) usageRecord(x *Lease, resource string) *Usage {
	if x.ExclusiveUsage == nil {
		x.ExclusiveUsage = map[string]*Usage{}
	}
	u, ok := x.ExclusiveUsage[resource]
	if !ok {
		since := 0.0
		if x.Granted != nil {
			since = *x.Granted
		}
		u = &Usage{Since: since}
		x.ExclusiveUsage[resource] = u
	}
	return u
}

func (c *Coordinator) closeExclusive(x *Lease, resources []string, now float64) {
	for _, resource := range append([]string{}, resources...) {
		u := c.usageRecord(x, resource)
		c.log("exclusive-ended", x, map[string]any{"resource": resource,
			"exclusive_seconds": round(now-u.Since, 1),
			"observed_seconds":  round(u.Observed, 1),
			"active_seconds":    round(u.Active, 1)})
		delete(x.ExclusiveUsage, resource)
	}
}

func (c *Coordinator) exclusiveIdle(x *Lease, resource string, now float64) bool {
	if c.hooks.exclusiveIdle != nil {
		if idle, ok := c.hooks.exclusiveIdle(x, resource, now); ok {
			return idle
		}
	}
	u := x.ExclusiveUsage[resource]
	if u == nil {
		return false // never sampled: now - (-inf) is not within the window
	}
	sampleAt := math.Inf(-1)
	if u.SampleAt != nil {
		sampleAt = *u.SampleAt
	}
	idleSince := now
	if u.IdleSince != nil {
		idleSince = *u.IdleSince
	}
	return now-sampleAt <= 2*ExclusiveSample && now-idleSince >= ExclusiveIdleAfter
}

func (c *Coordinator) monitorExclusive(now float64, gpu *float64) bool {
	changed := false
	for _, x := range c.State.Leases {
		resources := c.exclusiveResources(x)
		if len(resources) == 0 || x.Reserve { // idle by design: no "release it" warnings
			continue
		}
		if x.ExclusiveWarnings == nil {
			x.ExclusiveWarnings = map[string]string{}
		}
		warnings := x.ExclusiveWarnings
		granted := now
		if x.Granted != nil {
			granted = *x.Granted
		}
		if _, told := warnings["overrun"]; x.ExpectSource == "explicit" && now-granted > x.Expect*1.25 && !told {
			reason := fmt.Sprintf("%s (%s) holds exclusive resources and has exceeded --expect "+
				"by more than 25%%; release any unneeded locks.", x.ID, x.Label)
			warnings["overrun"] = reason
			if !x.ExclusiveOverrunTold {
				x.ExclusiveOverrunTold = true
				c.post("agent-coord", x.Agent, reason)
				c.log("exclusive-overrun", x, map[string]any{"reason": reason})
			}
			changed = true
		}
		for _, resource := range append([]string{}, resources...) {
			u := c.usageRecord(x, resource)
			cpu, haveCPU := c.measuredCores[x.ID]
			var busy *bool
			if resource == "gpu" {
				if gpu != nil {
					busy = ptr(*gpu > 1)
				}
			} else if x.Exclusive && haveCPU {
				busy = ptr(cpu >= .05 || (gpu != nil && *gpu > 1))
			}
			before := u.SampleAt
			contiguous := before != nil && now-*before >= 0 && now-*before <= 2*ExclusiveSample &&
				busy != nil && u.Busy != nil
			if contiguous {
				elapsed := now - *before
				u.Observed += elapsed
				if *busy || *u.Busy {
					u.Active += elapsed
				}
			}
			if busy == nil || *busy {
				u.IdleSince = nil
			} else if !contiguous || u.IdleSince == nil {
				u.IdleSince = ptr(now)
			}
			u.SampleAt, u.Busy = ptr(now), busy
			key := "idle:" + resource
			if c.exclusiveIdle(x, resource, now) {
				if _, told := warnings[key]; !told {
					reason := fmt.Sprintf("%s (%s) held %s exclusively with near-zero measured use "+
						"for 15 min; release it if unneeded.", x.ID, x.Label, resource)
					warnings[key] = reason
					c.post("agent-coord", x.Agent, reason)
					c.log("exclusive-idle", x, map[string]any{"resource": resource, "reason": reason})
				}
			} else {
				delete(warnings, key)
			}
			changed = true
		}
	}
	return changed
}

// claimed is cores claimed: full size for CPU leases, measured use otherwise.
func (c *Coordinator) claimed() float64 {
	leased := 0.0
	for _, x := range c.State.Leases {
		leased += c.cpuClaim(x)
	}
	return leased + c.vmCores() + c.unleased()
}

func (c *Coordinator) tooBig(req *Lease) string {
	cores, mem := c.capacity()
	if math.Max(req.Cores, c.cpuClaim(req)+req.Headroom) > cores || req.Mem > mem {
		return fmt.Sprintf("more than this computer has (%s cores, %s)", g(cores), human(float64(mem)))
	}
	return ""
}

// isSmall is why()'s "small" request (it may borrow idle exclusive locks and
// pass an idle --exclusive holder).
func (c *Coordinator) isSmall(req *Lease) bool {
	return c.cpuNeed(req) <= SmallCores && c.memNeed(req) <= SmallMem && !req.Exclusive &&
		len(req.Locks) == 0 && req.Headroom == 0 && len(req.Disk) == 0 &&
		req.DiskSlotSize == 0 && req.DiskSlotReq == ""
}

// why is (kind, reason) req can't start now, ignoring the line, or "" kind.
// kind is a stable category (exclusive, lock:NAME, disk, cores, mem,
// available, headroom, too-big) for the history.
func (c *Coordinator) why(req *Lease) (string, string) {
	return c.whyKind(req, "")
}

// whyKind is why(req), skipping reason formatting when the result matches
// non-empty prevKind.
func (c *Coordinator) whyKind(req *Lease, prevKind string) (string, string) {
	return c.whyKindCached(req, prevKind, nil)
}

// whyKindCached is whyKind reusing H-holder invariant metrics from cache when
// non-nil.
func (c *Coordinator) whyKindCached(req *Lease, prevKind string, cache *admitCache) (string, string) {
	var s *leaseSnapshot
	if cache != nil {
		s = cache.snapshot(c)
	}
	leases := c.State.Leases
	now := c.now()
	if s != nil {
		now = s.now
	}
	small := c.isSmall(req)
	var exHolder *Lease
	if s != nil {
		exHolder = s.exclusiveHolder
	} else {
		for _, holder := range leases {
			if holder.Exclusive {
				exHolder = holder
				break
			}
		}
	}
	if exHolder != nil {
		if exHolder.ExclusiveMemory || !small || !c.exclusiveIdle(exHolder, "machine", now) {
			if prevKind == "exclusive" {
				return "exclusive", ""
			}
			return "exclusive", fmt.Sprintf("%s holds an exclusive lease (%s)", exHolder.Agent, exHolder.Label)
		}
	}
	if req.Exclusive && len(leases) > 0 {
		if prevKind == "exclusive" {
			return "exclusive", ""
		}
		return "exclusive", fmt.Sprintf("%d other lease(s) must end first", len(leases))
	}
	if req.ExclusiveMemory {
		if reason := c.measurementBusy(); reason != "" {
			return "exclusive", reason
		}
	}
	for _, name := range req.Locks {
		if busy := c.lockShort(name, req.ID, c.unitsOf(req, name)); busy != "" {
			return "lock:" + name, busy
		}
	}
	if len(req.Disk) > 0 {
		for _, mount := range sortedKeys(req.Disk) {
			read := c.diskFree(mount)
			free := read - c.reservedDisk(mount) - DiskMargin
			if read <= 0 && req.Disk[mount] > 0 {
				if prevKind == "disk" {
					return "disk", ""
				}
				if c.diskProbeTimedOut != nil && c.diskProbeTimedOut(mount) {
					return "disk", fmt.Sprintf("free space on %s cannot be read (probe timed out after %s; slow I/O or a hung mount?)", mount, MountTimeout)
				}
				return "disk", fmt.Sprintf("free space on %s cannot be read (is the mount responding?)", mount)
			}
			if req.Disk[mount] > free {
				if prevKind == "disk" {
					return "disk", ""
				}
				return "disk", fmt.Sprintf("%s of disk free on %s after reservations and a %s margin",
					human(float64(max(free, 0))), mount, human(float64(DiskMargin)))
			}
		}
	}
	if req.DiskSlotSize > 0 || req.DiskSlotReq != "" {
		if slot, reason := c.pickDiskSlot(req); slot == nil {
			return "disk-slot", reason
		}
	}
	var cores float64
	var mem int64
	var eps float64
	if s != nil {
		cores, mem, eps = s.cores, s.mem, s.eps
	} else {
		cores, mem = c.capacity()
		eps = c.eps()
	}
	if math.Max(req.Cores, c.cpuClaim(req)+req.Headroom) > cores || req.Mem > mem {
		return "too-big", fmt.Sprintf("more than this computer has (%s cores, %s)", g(cores), human(float64(mem)))
	}
	if kind, reason := c.pressureHold(req); kind != "" {
		return kind, reason
	}
	var borrow map[string]bool
	if small && (s == nil || s.hasExclusiveLockLeases) {
		if s != nil {
			borrow = s.idleBorrow(c)
		} else {
			borrow = c.borrowable(req)
		}
	}
	var usedCores float64
	var usedMem int64
	if len(borrow) == 0 && s != nil {
		usedCores, usedMem = s.usedCores, s.usedMem
	} else {
		usedCores, usedMem = c.usage(borrow)
	}
	reqCores := c.cpuClaim(req)
	// IO leases (downloads, uploads, disk streams) don't wait for free cores:
	// they barely use CPU, and their measured use still counts against
	// everyone else (and the io hint still catches misuse).
	if req.Shared && !c.guaranteed() {
		if reason := c.shareHold(req, usedCores); reason != "" {
			return "cores", reason
		}
	} else if !req.IO {
		limit := cores
		if c.cpuOvercommit > 1 && c.cpuPSI != nil && *c.cpuPSI <= CPUPSILimit &&
			!req.Exclusive && len(req.ExclusiveLocks) == 0 && req.Headroom == 0 && !req.Reserve {
			if s != nil {
				if !s.hasGuaranteedLease {
					limit = cores * c.cpuOvercommit
				}
			} else {
				limit = c.cpuLimit(req)
			}
		}
		if usedCores+c.cpuNeed(req) > limit+eps {
			if prevKind == "cores" {
				return "cores", ""
			}
			return "cores", fmt.Sprintf("%.1f of %s cores free", math.Max(cores-usedCores, 0), g(cores)) + c.fixedHint(req)
		}
	}
	// Memory: by reservation (every lease at its size, as always), or by
	// measured use (see memRoom) when that does not fit.
	kind, reason := "", ""
	claim := c.memClaim(req)
	need := c.memNeed(req)
	var claimCredit, needCredit int64
	if req.WSL {
		var unleasedWSL int64
		if s != nil {
			unleasedWSL = s.unleasedWSLMem
		} else {
			unleasedWSL = c.unleasedWSLMem()
		}
		claimCredit = min(claim, unleasedWSL)
		needCredit = min(need, unleasedWSL)
	}
	effUsedMem := usedMem - claimCredit
	effClaim := claim - claimCredit
	effNeed := need - needCredit
	if effUsedMem+claim > mem {
		kind = "mem"
		if prevKind != kind {
			reason = fmt.Sprintf("%s of %s free; need %d MiB more reservation space",
				human(float64(max(mem-effUsedMem, 0))), human(float64(mem)), (effUsedMem+claim-mem+MiB-1)/MiB)
		}
	} else if c.available != nil {
		var live liveMemory
		if s != nil {
			live = c.hostMemory(req)
			live.growth = s.warmingGrowth
		} else {
			live = c.liveMemory(req)
		}
		if effClaim > live.room() {
			kind = "available"
			if prevKind != kind {
				reason = live.detail(effClaim)
			}
		}
	}
	if kind != "" && req.ExclusiveMemory {
		return kind, reason
	}
	if kind != "" {
		extraDiscount := max(0, effClaim-effNeed)
		var room, over int64
		var ok bool
		if s != nil {
			room, over, ok = c.memRoomSnap(s, extraDiscount, nil, nil)
		} else {
			room, over, ok = c.memRoomFor(extraDiscount, nil)
		}
		if !(ok && effNeed <= min(room, over)) {
			if prevKind != kind && ok {
				reason = fmt.Sprintf("%s by reservation; %s by measured use (after growth allowances and a safety margin)",
					reason, human(float64(max(min(room, over), 0))))
			}
			return kind, reason
		}
	}
	keeper := req
	if s != nil {
		if s.maxHeadroomKeeper != nil && s.maxHeadroomKeeper.Headroom > keeper.Headroom {
			keeper = s.maxHeadroomKeeper
		}
	} else {
		for _, x := range leases {
			if x.Headroom > keeper.Headroom {
				keeper = x
			}
		}
	}
	if need := keeper.Headroom; need != 0 {
		var claimed float64
		if s != nil {
			claimed = s.claimed
		} else {
			claimed = c.claimed()
		}
		if claimed+reqCores+need > cores+eps {
			if prevKind == "headroom" {
				return "headroom", ""
			}
			whose := "this request"
			if keeper != req {
				whose = fmt.Sprintf("%s's lease %s (%s)", keeper.Agent, keeper.ID, keeper.Label)
			}
			return "headroom", fmt.Sprintf("%.1f cores unclaimed; %s are kept free for %s",
				math.Max(cores-claimed, 0), g(need), whose) + c.fixedHint(req)
		}
	}
	return "", ""
}

type liveMemory struct {
	available, reserve, growth int64
	resource                   string
}

func (m liveMemory) room() int64 { return m.available - m.reserve - m.growth }

func (m liveMemory) detail(need int64) string {
	text := fmt.Sprintf("%s actually available (%s: %d MiB minus %d MiB reserve and %d MiB warming growth)",
		human(float64(max(m.room(), 0))), m.resource, m.available/MiB, (m.reserve+MiB-1)/MiB, (m.growth+MiB-1)/MiB)
	if missing := need - m.room(); missing > 0 {
		text += fmt.Sprintf("; need %d MiB more %s for this claim", (missing+MiB-1)/MiB, m.resource)
	}
	return text
}

func (c *Coordinator) hostMemory(req *Lease) liveMemory {
	m := liveMemory{available: *c.available, reserve: c.liveReserve(req), resource: "available RAM"}
	if req.ExclusiveMemory && goos == "windows" && c.memorySample.commit < m.available {
		m.available, m.resource = c.memorySample.commit, "commit headroom"
	}
	return m
}

func (c *Coordinator) liveMemory(req *Lease) liveMemory {
	m := c.hostMemory(req)
	// Include any part of a warming lease not yet in the host sample,
	// including grants made earlier in this admission pass.
	for _, x := range c.warming() {
		m.growth += max(0, c.memClaim(x)-c.leaseFootprint(x))
	}
	return m
}

// stuck says whether req has waited StuckAfter for memory that no lease's
// end would free. Each lease is counted as giving back what it really holds,
// at most its size. Plain --exclusive requests wait for every lease anyway
// and keep their own rules.
func (c *Coordinator) stuck(req *Lease) bool {
	if req.ExclusiveMemory {
		return req.measurementBlockedSince != nil &&
			c.now()-*req.measurementBlockedSince >= StuckAfter && c.measurementBlock(req) != ""
	}
	if req.Exclusive || c.available == nil {
		return false
	}
	if c.now()-req.Asked < StuckAfter {
		return false
	}
	need := c.memNeed(req)
	if !c.measuredMem {
		need = c.memClaim(req)
	}
	if req.WSL {
		need -= min(need, c.unleasedWSLMem())
	}
	reserve := c.baseReserve()
	if need <= *c.available-reserve {
		return false // fits now: anything holding it up is not memory
	}
	freed := sumValues(c.measuredMemOf(c.State.Leases))
	return need > *c.available+freed-reserve
}

// blocked is why req can't start now, ignoring the line, or "".
func (c *Coordinator) blocked(req *Lease) string {
	_, reason := c.why(req)
	return reason
}

func (c *Coordinator) footprintOf(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	if c.footprints == nil {
		if v, ok := c.recentFootprint(pid); ok {
			return v
		}
		return c.footprint(pid)
	}
	v, ok := c.footprints[pid]
	if !ok {
		if v, ok = c.recentFootprint(pid); !ok {
			v = c.footprint(pid)
		}
		c.footprints[pid] = v
	}
	return v
}
