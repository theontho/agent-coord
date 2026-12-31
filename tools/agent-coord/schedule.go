package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

func (c *Coordinator) admit() bool {
	if c.hooks.admit != nil {
		if changed, ok := c.hooks.admit(); ok {
			return changed
		}
	}
	// Cache only within this pass; new measurements are visible next time.
	c.footprints = map[int]int64{}
	defer func() { c.footprints = nil }()
	changed := c.admitPass()
	if changed {
		c.stateGen++
	}
	return changed
}

// admitPass starts requests in order, backfilling around a blocked head
// without postponing its projected start (exclusive windows keep their rules).
func (c *Coordinator) admitPass() bool {
	for _, x := range c.State.Queue {
		if x.DiskSlotSize > 0 || x.DiskSlotReq != "" {
			if c.State.DiskPool == nil {
				c.reloadDiskPoolForce()
			} else {
				c.reloadDiskPool()
			}
			break
		}
	}
	changed := false
	cache := newAdmitCache()
	for len(c.State.Queue) > 0 {
		head := c.State.Queue[0]
		if head.HeadSince == nil {
			head.HeadSince = ptr(c.now())
			changed = true
		}
		kind, reason := c.whyKindCached(head, "", cache)
		genBefore := c.stateGen
		preempted := isCPUWait(kind) && c.preempt(head, nil)
		if preempted || c.stateGen != genBefore {
			cache.invalidate()
			kind, reason = c.whyKindCached(head, "", cache)
			changed = true
		}
		if kind == "" && c.topUp(head) {
			cache.invalidate()
			changed = true
		}
		if kind == "" {
			c.State.Queue = c.State.Queue[1:]
			c.grant(head, c.grantSize(head))
			cache.invalidate()
			changed = true
			continue
		}
		if head.ReasonKind != kind {
			c.noteKind(head, kind, c.now())
			head.Reason, head.ReasonKind = reason, kind
			c.log("waiting", head, map[string]any{"kind": kind, "reason": reason,
				"waited": round(c.now()-head.Asked, 1)})
			changed = true
		}
		if !head.Nudged && c.now()-head.Asked > NudgeAfter {
			head.Nudged = true
			now := c.now()
			if len(c.nudgedAt) > 64 {
				for agent, last := range c.nudgedAt {
					if now-last >= NudgeEvery {
						delete(c.nudgedAt, agent)
					}
				}
			}
			more := ""
			if n := len(c.State.Queue) - 1; n > 0 {
				more = fmt.Sprintf(" %d more wait behind it.", n)
			}
			for _, holder := range c.State.Leases {
				if last, told := c.nudgedAt[holder.Agent]; told && now-last < NudgeEvery {
					continue // it knows others wait; status shows who
				}
				if holder.IO && c.cpuClaim(holder) < holder.Cores/2 {
					continue
				}
				if holder.Elastic {
					continue // told when it is shrunk instead
				}
				c.nudgedAt[holder.Agent] = now
				c.post("agent-coord", holder.Agent, fmt.Sprintf(
					"%s has waited %.0f min for %s cores/%s (%s); you hold lease %s (%s).%s",
					head.Agent, (now-head.Asked)/60, g(head.Cores), human(float64(head.Mem)),
					head.Label, holder.ID, holder.Label, more))
			}
			changed = true
		}
		if c.trackMeasurementWaits(cache) {
			changed = true
		}
		if !head.ExclusiveMemory && !head.StuckTold && cache.isStuck(c, head) {
			head.StuckTold = true
			c.post("agent-coord", head.Agent, fmt.Sprintf(
				"%s (%s) needs %s, more than would be available even if every lease ended; "+
					"other jobs may now pass it. Ask for less, or free the memory held outside leases.",
				head.ID, head.Label, human(float64(head.Mem))))
			changed = true
		}
		if !head.SizeTold && (kind == "mem" || kind == "available") && c.oversized(head) != "" {
			est, _ := c.memEstimate(head)
			if size := int64(est.Value); c.fitsAt(head, size) {
				head.SizeTold = true
				c.post("agent-coord", head.Agent, fmt.Sprintf(
					"%s (%s) waits for %s of memory but would start now at --mem %s: its label peaked at %s.",
					head.ID, head.Label, human(float64(head.Mem)), human(float64(size)), human(est.Peak)))
				changed = true
			}
		}
		before := head.ProjectedStart
		c.projectionCached(head, cache)
		if (before == nil) != (head.ProjectedStart == nil) || (before != nil && *before != *head.ProjectedStart) {
			changed = true
		}
		return c.backfillCached(head, cache) || changed
	}
	return changed
}

// noteKind accounts the time since req's last reason change to that reason.
func (c *Coordinator) noteKind(req *Lease, kind string, now float64) {
	req.WaitKinds = c.waitKinds(req, now)
	if kind != "" {
		req.WaitKindAt = &WaitKindAt{waitKind(kind), now}
	} else {
		req.WaitKindAt = nil
	}
}

// waitKinds is seconds req has waited per reason so far (time before its
// first reason counts as "line").
func (c *Coordinator) waitKinds(req *Lease, now float64) map[string]float64 {
	var curKind string
	var curAt float64
	hasCur := false
	if req.WaitKindAt != nil {
		curKind, curAt, hasCur = req.WaitKindAt.Kind, req.WaitKindAt.At, true
	} else if len(req.WaitKinds) == 0 {
		curKind, curAt, hasCur = "line", req.Asked, true
	}
	curDelta := 0.0
	if hasCur {
		curDelta = math.Max(0, now-curAt)
	}
	if len(req.WaitKinds) == 0 && (!hasCur || curDelta < 0.05) {
		return nil
	}
	kinds := make(map[string]float64, len(req.WaitKinds)+1)
	for k, v := range req.WaitKinds {
		kinds[k] = v
	}
	if hasCur {
		kinds[curKind] += curDelta
	}
	for k, v := range kinds {
		if v < 0.05 {
			delete(kinds, k)
		}
	}
	if len(kinds) == 0 {
		return nil
	}
	return kinds
}

// grant starts req; a MIN:MAX request at cores (0: at its MIN, as when it
// passes a waiting head, whose projection counted it at MIN).
func (c *Coordinator) grant(req *Lease, cores float64) {
	if cores > 0 {
		req.Cores = cores
	}
	req.UnfairTold = false
	now := c.now()
	req.Granted = ptr(now)
	c.grantLocks(req)
	c.noteKind(req, "", now)
	if req.PrivateTmp {
		if path := c.privateTmp(req.ID, c.tmpRoot); path != "" {
			req.Tmp = path
		}
	}
	if req.DiskSlotSize > 0 || req.DiskSlotReq != "" {
		c.claimDiskSlot(req)
	}
	if !strings.HasPrefix(req.BackfillReason, "backfilled:") {
		req.BackfillReason, req.BackfillHead = "", ""
	}
	req.Reason, req.ReasonKind = "", ""
	req.HeadSince, req.ProjectedStart, req.ProjectedEnding = nil, nil, nil
	c.State.Leases = append(c.State.Leases, req)
	c.wake(req.ID)
	if isTimingPinTarget(req) && leaseUnit(req) != "" {
		// A new pin lasts for the whole run. Recheck hotplug since the last tick.
		c.refreshDelegation()
	}
	c.assignCPUPins()
	c.mustFlush = true // its holder starts on the reply: write it first
	c.log("started", req, map[string]any{"wait": round(now-req.Asked, 1)})
}

// lockWait is the named locks head is waiting for (held by someone else,
// or a counted resource without the slots it needs free).
func (c *Coordinator) lockWait(head *Lease) map[string]bool {
	out := map[string]bool{}
	for _, name := range head.Locks {
		if c.lockShort(name, head.ID, c.unitsOf(head, name)) != "" {
			out[name] = true
		}
	}
	return out
}

// lockEnding is the leases that must end before head gets the slots of
// name it waits for. For a counted resource, plain locks and cooling slots
// are taken to free first, then the leases with the smallest claims, so
// the share counted as freed is never more than will be.
func (c *Coordinator) lockEnding(head *Lease, name string) []*Lease {
	cooling := len(c.coolings(name))
	short := c.unitsOf(head, name) - c.lockCount(name) // slots that must free
	free := cooling                                    // slots that free without a lease ending
	short += cooling
	leases := []*Lease{}
	for _, h := range c.lockHolds(name, head.ID) {
		short += h.units
		if h.lease == nil {
			free += h.units
		} else if _, phase := h.lease.PhaseLocks[name]; phase {
			free += h.units // a phase lock frees without its lease ending
		} else {
			leases = append(leases, h.lease)
		}
	}
	short -= free
	sort.SliceStable(leases, func(i, j int) bool { return c.cpuClaim(leases[i]) < c.cpuClaim(leases[j]) })
	out := []*Lease{}
	for _, x := range leases {
		if short <= 0 {
			break
		}
		out = append(out, x)
		short -= c.unitsOf(x, name)
	}
	return out
}

// leavesRoom says whether req can run alongside head once head's lock
// frees: head keeps its place, so backfill never makes it wait for cores or
// memory. Leases holding the awaited lock end when it frees, so their share
// counts as free (for a counted resource, only as many as must end).
func (c *Coordinator) leavesRoom(req, head *Lease, waitingFor map[string]bool) bool {
	cores, mem := c.capacity()
	usedCores, usedMem := c.usage(nil)
	ending := []*Lease{}
	seen := map[*Lease]bool{}
	for _, name := range sortedKeys(waitingFor) {
		for _, x := range c.lockEnding(head, name) {
			if !seen[x] {
				seen[x] = true
				ending = append(ending, x)
			}
		}
	}
	freedCores := 0.0
	var freedMem int64
	for _, x := range ending {
		freedCores += c.cpuClaim(x)
		freedMem += c.memClaim(x)
	}
	needCores := c.cpuClaim(req) + c.cpuClaim(head)
	if usedCores-freedCores+c.cpuNeed(req)+c.cpuNeed(head) > cores+c.eps() {
		return false
	}
	claim := c.memClaim(req) + c.memClaim(head)
	need := c.memNeed(req) + c.memNeed(head)
	reserved := usedMem-freedMem+claim <= mem
	if reserved && c.available != nil {
		freedAvailable := sumValues(c.measuredMemOf(ending))
		reserved = claim <= *c.available+freedAvailable-c.baseReserve()
	}
	if !reserved && !c.memFitsFor(need, max(0, claim-need), ending) {
		return false
	}
	return !(head.Headroom != 0 && c.claimed()-freedCores+needCores+head.Headroom > cores+c.eps())
}

// remember adds a run to the learned samples: a successful one's run time
// and peaks, or a memory-killed one's bumped memory sample (sizing.go).
func (c *Coordinator) remember(e map[string]any) {
	c.foldUsage(e)
	label, _ := e["label"].(string)
	agent, _ := e["agent"].(string)
	at := numOr(e, "time", 0)
	if sample, ok := endedMemSample(e); ok && sample.Bump {
		c.learnedDirty = true
		c.stateGen++
		for _, key := range learnKeys(agent, label) {
			c.lastRun[key] = math.Max(c.lastRun[key], at)
			c.peakSamples[key] = lastN(append(c.peakSamples[key], sample), MemHistoryKeep)
			delete(c.memEstCache, key)
		}
		return
	}
	run, runOK := num(e["run"])
	if !endedOK(e) || !runOK || math.IsInf(run, 0) || math.IsNaN(run) || run <= 0 {
		return
	}
	c.learnedDirty = true
	c.allLabelsValid = false
	c.stateGen++
	memSample, hasMem := endedMemSample(e)
	cpuSample, hasCPU := endedCPUSample(e)
	disk := endedDiskSamples(e)
	for _, key := range learnKeys(agent, label) {
		c.lastRun[key] = math.Max(c.lastRun[key], at)
		c.samples[key] = lastN(append(c.samples[key], run), RunsKept)
		if hasMem {
			c.peakSamples[key] = lastN(append(c.peakSamples[key], memSample), MemHistoryKeep)
			delete(c.memEstCache, key)
		}
		if hasCPU {
			c.coresSamples[key] = lastN(append(c.coresSamples[key], cpuSample), CPULearnKeep)
			delete(c.cpuEstCache, key)
		}
		for mount, sample := range disk {
			if c.diskSamples[key] == nil {
				c.diskSamples[key] = map[string][]sizeSample{}
			}
			c.diskSamples[key][mount] = lastN(append(c.diskSamples[key][mount], sample), MemHistoryKeep)
		}
	}
	project, _ := e["project"].(string)
	if project != "" && project != "default" && hasMem {
		key := projectKey(project) // sizes a label that gave none (autosize.go)
		c.lastRun[key] = math.Max(c.lastRun[key], at)
		c.peakSamples[key] = lastN(append(c.peakSamples[key], memSample), MemHistoryKeep)
		delete(c.memEstCache, key)
	}
	// The project's CPU across all its labels: a fallback for labels with
	// too few runs of their own (most labels are new; see learnedCores).
	if project != "" && project != "default" && hasCPU &&
		!truthy(e["elastic"]) {
		key := projectKey(project)
		c.lastRun[key] = math.Max(c.lastRun[key], at)
		c.coresSamples[key] = lastN(append(c.coresSamples[key], cpuSample), CPULearnKeep)
		delete(c.cpuEstCache, key)
	}
}

func (c *Coordinator) runs(agent, label string) []float64 {
	c.loadSamples()
	if r := c.samples[agentKey(agent, label)]; len(r) > 0 {
		return r
	}
	if r := c.samples[anyKey(label)]; len(r) > 0 {
		return r
	}
	return c.samples[anyKey(labelKind(label))]
}

// estimate is a candidate's run time when it gives no --expect, and its
// source: the 90th percentile of the label's last RunsKept successful runs,
// else DefaultExpect. Underestimating a candidate is what delays the head,
// so candidates stay conservative; holders use holderPrediction.
func (c *Coordinator) estimate(agent, label string) (float64, string) {
	runs := append([]float64{}, c.runs(agent, label)...)
	if len(runs) == 0 {
		return DefaultExpect, "default"
	}
	sort.Float64s(runs)
	return runs[int(math.Ceil(.9*float64(len(runs))))-1], "history"
}

// recentMean is the mean of the newest PredictRuns of runs (oldest first).
func recentMean(runs []float64) float64 {
	last := lastN(runs, PredictRuns)
	sum := 0.0
	for _, r := range last {
		sum += r
	}
	return sum / float64(len(last))
}

func (c *Coordinator) leaseEnd(x *Lease) float64 {
	expect := x.Expect
	if expect == 0 {
		expect = DefaultExpect
	}
	return granted(x, c.now()) + expect
}

func granted(x *Lease, def float64) float64 {
	if x.Granted != nil {
		return *x.Granted
	}
	return def
}

// holderPrediction is how long a running lease is predicted to run from its
// grant, before overrun corrections, and where that comes from:
//
//   - "explicit": its --expect, at face value;
//   - "history": the mean of its label's last PredictRuns successful runs,
//     this agent's, else any agent's (Tsafrir, Etsion and Feitelson: recent
//     runs predict better than the whole history);
//   - "all-labels": the median of every label's kept runs;
//   - "default": DefaultExpect.
//
// allLabelsMedianRun returns the cached median of all Any-keyed learned runs,
// computing it lazily when invalidated.
func (c *Coordinator) allLabelsMedianRun() (float64, bool) {
	if c.allLabelsValid {
		return c.allLabelsMedian, c.allLabelsHas
	}
	total := 0
	for key, samples := range c.samples {
		if key.Any {
			total += len(samples)
		}
	}
	if total == 0 {
		c.allLabelsMedian, c.allLabelsHas, c.allLabelsValid = 0, false, true
		return 0, false
	}
	runs := make([]float64, 0, total)
	for key, samples := range c.samples {
		if key.Any {
			runs = append(runs, samples...)
		}
	}
	sort.Float64s(runs)
	n := len(runs)
	c.allLabelsMedian = (runs[(n-1)/2] + runs[n/2]) / 2
	c.allLabelsHas = true
	c.allLabelsValid = true
	return c.allLabelsMedian, true
}

func (c *Coordinator) holderPrediction(x *Lease) (float64, string) {
	if x.ExpectSource == "explicit" {
		if x.Expect == 0 {
			return DefaultExpect, "explicit"
		}
		return x.Expect, "explicit"
	}
	if runs := c.runs(x.Agent, x.Label); len(runs) > 0 {
		return recentMean(runs), "history"
	}
	// Label-independent fallback, counting each successful run once.
	if med, ok := c.allLabelsMedianRun(); ok {
		return med, "all-labels"
	}
	return DefaultExpect, "default"
}

func (c *Coordinator) holderExpect(x *Lease) float64 {
	expect, _ := c.holderPrediction(x)
	return expect
}

// correctionStep is what the i-th overrun correction (from 1) adds to a
// holder's predicted end: 1 min, then 15 x 2^(i-2) min (15, 30, 60, 120 ...).
func correctionStep(i int) float64 {
	if i <= 1 {
		return 60
	}
	return 15 * 60 * math.Pow(2, float64(i-2))
}

// corrected is the total added by the first n corrections.
func corrected(n int) float64 {
	sum := 0.0
	for i := 1; i <= n; i++ {
		sum += correctionStep(i)
	}
	return sum
}

// holderEndWithPred returns x's projected end together with its predicted run
// duration and source, avoiding duplicate holderPrediction calls.
func (c *Coordinator) holderEndWithPred(x *Lease, now float64) (end, run float64, source string) {
	run, source = c.holderPrediction(x)
	end = granted(x, now) + run
	before := x.Corrections
	for end+corrected(x.Corrections) <= now && x.Corrections < maxCorrections {
		x.Corrections++
	}
	if x.Corrections != before {
		c.stateGen++
	}
	return end + corrected(x.Corrections), run, source
}

// holderEnd is when x is projected to end. A holder that outlives its
// prediction has it raised in steps (correctionStep) rather than being
// treated as always about to end; the steps taken are kept on the lease
// (Corrections), only ever rise while it runs, and go with it when it ends.
// The next run's prediction learns from this one's real run time instead.
func (c *Coordinator) holderEnd(x *Lease, now float64) float64 {
	end, _, _ := c.holderEndWithPred(x, now)
	return end
}

// maxCorrections bounds the steps (they double, so this is never reached).
const maxCorrections = 64

// overdue says whether x has outlived its prediction (before corrections).
func (c *Coordinator) overdue(x *Lease, now float64) bool {
	return granted(x, now)+c.holderExpect(x) <= now
}

// leaseSnapshot caches per-pass properties of c.State.Leases that remain
// invariant across whyKindCached/projectedFit/projection/overruns calls until
// a lease is granted or resized.
type leaseSnapshot struct {
	now            float64
	cores          float64
	mem            int64
	eps            float64
	vmCores        float64
	vmMem          int64
	otherVMMem     int64
	wslVMMemTotal  int64
	unleasedWSLMem int64
	outside        float64 // unleased() + vmCores()
	netBusy        float64 // netBusy(nil)
	available      *int64
	measuredMem    bool
	footprints     map[string]int64
	outOfBusy      map[string]bool

	leases                 []*Lease
	leaseIdx               map[*Lease]int
	leaseMemClaim          []int64
	leaseCPUClaim          []float64
	leaseReserved          []float64
	leaseIO                []bool
	leaseWSL               []bool
	leaseOutOfBusy         []bool
	leaseFootprint         []int64
	leaseOwnFootprint      []int64
	leaseHeadroom          []float64
	overdueHolders         []*Lease
	totalMemClaim          int64
	totalGrowth            int64
	totalIOUsed            float64
	totalReserved          float64
	totalNotOnceCPU        float64
	totalCPUClaim          float64
	maxHeadroom            float64
	maxHeadroomKeeper      *Lease
	exclusiveHolder        *Lease
	hasExclusiveLockLeases bool
	hasGuaranteedLease     bool
	warmingGrowth          int64
	usedCores              float64
	usedMem                int64
	claimed                float64

	// Lazily populated only when small && hasExclusiveLockLeases.
	idleBorrowReady bool
	idleBorrowMap   map[string]bool

	// Lazily populated only when !reserved and measuredMem && available != nil.
	memRoomReady     bool
	leaseMemUse      []int64
	leaseMemNeed     []int64
	leaseMemGrowth   []int64
	leaseMemDiscount []int64
	totalMemNeed     int64
	totalMemGrowth   int64
	totalMemDiscount int64
}

func (s *leaseSnapshot) idleBorrow(c *Coordinator) map[string]bool {
	if s.idleBorrowReady {
		return s.idleBorrowMap
	}
	s.idleBorrowReady = true
	for _, x := range s.leases {
		if x.IO || x.Headroom != 0 || x.Reserve || len(x.ExclusiveLocks) == 0 {
			continue
		}
		idle := true
		for _, name := range x.ExclusiveLocks {
			idle = idle && c.exclusiveIdle(x, name, s.now)
		}
		if idle {
			if s.idleBorrowMap == nil {
				s.idleBorrowMap = map[string]bool{}
			}
			s.idleBorrowMap[x.ID] = true
		}
	}
	return s.idleBorrowMap
}

type projCacheEntry struct {
	start  *float64
	ending []*Lease
}

type admitCache struct {
	yielding    map[*Lease]bool // stuck measurements, for this backfill pass only
	snap        *leaseSnapshot
	overruns    map[*Lease][]*Lease
	projections map[*Lease]projCacheEntry
	overdueFit  map[*Lease][]*Lease
	stuck       map[*Lease]bool
	depthProbes map[string]*Lease
	prioProbes  map[string]*Lease
}

func newAdmitCache() *admitCache {
	return &admitCache{}
}

func (ac *admitCache) invalidate() {
	if ac == nil {
		return
	}
	ac.snap = nil
	clear(ac.overruns)
	clear(ac.projections)
	clear(ac.overdueFit)
	clear(ac.stuck)
	clear(ac.depthProbes)
	clear(ac.prioProbes)
}

func (ac *admitCache) isStuck(c *Coordinator, req *Lease) bool {
	if ac == nil {
		return c.stuck(req)
	}
	if ac.yielding[req] {
		return true
	}
	if ac.stuck == nil {
		ac.stuck = make(map[*Lease]bool, 8)
	}
	if v, ok := ac.stuck[req]; ok {
		return v
	}
	v := c.stuck(req)
	ac.stuck[req] = v
	return v
}

func (ac *admitCache) snapshot(c *Coordinator) *leaseSnapshot {
	if ac != nil && ac.snap != nil {
		return ac.snap
	}
	leases := c.State.Leases
	n := len(leases)
	cores, mem := c.capacity()
	now := c.now()
	vmCores := c.vmCores()
	vmMem := c.vmMem()
	otherVMMem := c.otherVMMem()
	wslVMMemTotal := c.wslVMMemTotal()
	unleasedWSLMem := c.unleasedWSLMem()
	counted := c.countedOnce()
	warmingOnce := c.warmingOnceWith(counted, now)
	var once map[string]bool
	if len(counted) > 0 || len(warmingOnce) > 0 {
		once = make(map[string]bool, len(counted)+len(warmingOnce))
		for id := range counted {
			once[id] = true
		}
		for id := range warmingOnce {
			once[id] = true
		}
	}
	outerOf := c.nesting()
	var footprints map[string]int64
	if c.available != nil && n > 0 {
		footprints = c.measuredMemOf(leases)
	}
	s := &leaseSnapshot{
		now:               now,
		cores:             cores,
		mem:               mem,
		eps:               c.eps(),
		vmCores:           vmCores,
		vmMem:             vmMem,
		otherVMMem:        otherVMMem,
		wslVMMemTotal:     wslVMMemTotal,
		unleasedWSLMem:    unleasedWSLMem,
		outside:           c.unleasedWith(counted, outerOf, vmCores) + vmCores,
		netBusy:           c.netBusyWith(nil, counted, warmingOnce, outerOf, vmCores),
		available:         c.available,
		measuredMem:       c.measuredMem,
		footprints:        footprints,
		outOfBusy:         once,
		leases:            leases,
		leaseIdx:          make(map[*Lease]int, n),
		leaseMemClaim:     make([]int64, n),
		leaseCPUClaim:     make([]float64, n),
		leaseReserved:     make([]float64, n),
		leaseIO:           make([]bool, n),
		leaseWSL:          make([]bool, n),
		leaseOutOfBusy:    make([]bool, n),
		leaseFootprint:    make([]int64, n),
		leaseOwnFootprint: make([]int64, n),
		leaseHeadroom:     make([]float64, n),
	}
	for i, x := range leases {
		s.leaseIdx[x] = i
		mc := c.memClaim(x)
		cc := c.cpuClaim(x)
		s.leaseMemClaim[i] = mc
		s.leaseCPUClaim[i] = cc
		s.leaseIO[i] = x.IO
		s.leaseWSL[i] = c.isWSLLease(x)
		if c.available != nil && s.leaseWSL[i] {
			s.leaseOwnFootprint[i] = min(mc, c.footprintOf(x.PID))
		}
		oob := once[x.ID]
		s.leaseOutOfBusy[i] = oob
		s.leaseHeadroom[i] = x.Headroom
		s.totalMemClaim += mc
		s.totalCPUClaim += cc
		if x.Exclusive && s.exclusiveHolder == nil {
			s.exclusiveHolder = x
		}
		if len(x.ExclusiveLocks) > 0 {
			s.hasExclusiveLockLeases = true
		}
		if !x.IO && (len(x.ExclusiveLocks) > 0 || x.Headroom != 0 || x.Exclusive) {
			s.hasGuaranteedLease = true
		}
		if x.Headroom > s.maxHeadroom {
			s.maxHeadroom = x.Headroom
			s.maxHeadroomKeeper = x
		}
		if x.IO {
			s.totalIOUsed += cc
		}
		if !oob {
			s.totalNotOnceCPU += cc
		}
		isWarm := isWarming(x, now)
		if isWarm && c.available != nil {
			s.warmingGrowth += max(0, mc-c.leaseFootprint(x))
		}
		if !x.IO {
			if isWarm {
				r := c.cpuNeed(x)
				s.leaseReserved[i] = r
				s.totalReserved += r
			} else if len(x.ExclusiveLocks) > 0 || x.Reserve || x.Elastic {
				s.leaseReserved[i] = x.Cores
				s.totalReserved += x.Cores
			}
		}
		if footprints != nil {
			fp := footprints[x.ID]
			s.leaseFootprint[i] = fp
			s.totalGrowth += max(0, mc-fp)
		}
		if c.overdue(x, now) {
			s.overdueHolders = append(s.overdueHolders, x)
		}
	}
	s.usedCores = math.Max(s.netBusy, s.totalIOUsed) + s.totalReserved
	s.usedMem = s.totalMemClaim + s.vmMem
	s.claimed = s.totalCPUClaim + s.outside
	if ac != nil {
		ac.snap = s
	}
	return s
}

func (c *Coordinator) memRoomSnap(s *leaseSnapshot, extraDiscount int64, ending []*Lease, isEnding []bool) (int64, int64, bool) {
	return c.memRoomSnapWithVMMem(s, extraDiscount, ending, isEnding, s.vmMem, false)
}

func (c *Coordinator) memRoomSnapWithVMMem(s *leaseSnapshot, extraDiscount int64, ending []*Lease, isEnding []bool, projVMMem int64, endingWSLNoFree bool) (int64, int64, bool) {
	if !s.measuredMem || s.available == nil {
		return 0, 0, false
	}
	if !s.memRoomReady {
		n := len(s.leases)
		s.leaseMemUse = make([]int64, n)
		s.leaseMemNeed = make([]int64, n)
		s.leaseMemGrowth = make([]int64, n)
		s.leaseMemDiscount = make([]int64, n)
		for i, x := range s.leases {
			s.leaseMemUse[i] = min(c.memUse[x.ID], c.memClaim(x))
			mn := c.memNeed(x)
			s.leaseMemNeed[i] = mn
			g := c.growth(x, s.now)
			d := c.memDiscount(x, g)
			s.leaseMemGrowth[i] = g
			s.leaseMemDiscount[i] = d
			s.totalMemNeed += mn
			s.totalMemGrowth += g
			s.totalMemDiscount += d
		}
		s.memRoomReady = true
	}
	var freed, growth, sizes, discount int64
	if len(ending) == 0 {
		growth = s.totalMemGrowth
		sizes = s.totalMemNeed
		discount = s.totalMemDiscount
	} else {
		for _, x := range ending {
			if idx, ok := s.leaseIdx[x]; ok {
				if endingWSLNoFree && s.leaseWSL[idx] {
					freed += min(s.leaseMemUse[idx], s.leaseOwnFootprint[idx])
				} else {
					freed += s.leaseMemUse[idx]
				}
			} else if endingWSLNoFree && c.isWSLLease(x) {
				freed += min(c.footprintOf(x.PID), c.memClaim(x))
			} else {
				freed += min(c.memUse[x.ID], c.memClaim(x))
			}
		}
		for i := range s.leases {
			if isEnding[i] {
				continue
			}
			growth += s.leaseMemGrowth[i]
			sizes += s.leaseMemNeed[i]
			discount += s.leaseMemDiscount[i]
		}
	}
	total := c.memTotal()
	room := min(*s.available, total) + freed - growth - c.baseReserve() - c.memMargin(total, discount+extraDiscount)
	sizes += projVMMem
	over := int64(MemOvercommit*float64(s.mem)) - sizes
	return room, over, true
}

func (c *Coordinator) memFitsSnapWithVMMem(s *leaseSnapshot, need, extraDiscount int64, ending []*Lease, isEnding []bool, projVMMem int64, endingWSLNoFree bool) bool {
	room, over, ok := c.memRoomSnapWithVMMem(s, extraDiscount, ending, isEnding, projVMMem, endingWSLNoFree)
	return ok && need <= min(room, over)
}

// projectedFit uses admission's measured CPU, full memory claims, and
// reserves any remaining memory growth against the measured available
// sample.
func (c *Coordinator) projectedFit(head *Lease, ending []*Lease, req *Lease) bool {
	return c.projectedFitCached(head, ending, req, nil)
}

func (c *Coordinator) projectedFitCached(head *Lease, ending []*Lease, req *Lease, cache *admitCache) bool {
	s := cache.snapshot(c)
	n := len(s.leases)

	var isEndingBuf [64]bool
	var isEnding []bool
	if len(ending) > 0 {
		if n <= len(isEndingBuf) {
			isEnding = isEndingBuf[:n]
		} else {
			isEnding = make([]bool, n)
		}
		for _, x := range ending {
			if idx, ok := s.leaseIdx[x]; ok {
				isEnding[idx] = true
			}
		}
	}

	need := c.memNeed(head)
	headMemClaim := c.memClaim(head)
	claims := headMemClaim
	if req != nil {
		need += c.memNeed(req)
		claims += c.memClaim(req)
	}

	var remMemClaims, remWSLClaims, remGrowth, freed int64
	var remIOUsed, remReservedCPU, remNotOnceCPU, remCPUClaims, headroom float64
	if len(ending) == 0 {
		remMemClaims = s.totalMemClaim
		for i := 0; i < n; i++ {
			if s.leaseWSL[i] {
				remWSLClaims += s.leaseMemClaim[i]
			}
		}
		remGrowth = s.totalGrowth
		remIOUsed = s.totalIOUsed
		remReservedCPU = s.totalReserved
		remNotOnceCPU = s.totalNotOnceCPU
		remCPUClaims = s.totalCPUClaim
		headroom = s.maxHeadroom
	} else {
		if s.available != nil {
			for _, x := range ending {
				if idx, ok := s.leaseIdx[x]; ok {
					if s.leaseWSL[idx] {
						freed += s.leaseOwnFootprint[idx]
					} else {
						freed += s.leaseFootprint[idx]
					}
				} else if s.footprints != nil {
					if c.isWSLLease(x) {
						freed += min(c.footprintOf(x.PID), c.memClaim(x))
					} else {
						freed += s.footprints[x.ID]
					}
				}
			}
		}
		for i := 0; i < n; i++ {
			if isEnding[i] {
				continue
			}
			mc := s.leaseMemClaim[i]
			remMemClaims += mc
			if s.leaseWSL[i] {
				remWSLClaims += mc
			}
			if s.available != nil {
				remGrowth += max(0, mc-s.leaseFootprint[i])
			}
			cc := s.leaseCPUClaim[i]
			if s.leaseIO[i] {
				remIOUsed += cc
			}
			remReservedCPU += s.leaseReserved[i]
			if !s.leaseOutOfBusy[i] {
				remNotOnceCPU += cc
			}
			remCPUClaims += cc
			if h := s.leaseHeadroom[i]; h > headroom {
				headroom = h
			}
		}
	}
	claims += remMemClaims

	projUnleasedWSL := max(0, s.wslVMMemTotal-remWSLClaims)
	projVMMem := s.otherVMMem + projUnleasedWSL

	var wslReqClaim, wslReqNeed int64
	if head.WSL {
		wslReqClaim += headMemClaim
		wslReqNeed += c.memNeed(head)
	}
	if req != nil && req.WSL {
		wslReqClaim += c.memClaim(req)
		wslReqNeed += c.memNeed(req)
	}
	claimCredit := min(wslReqClaim, projUnleasedWSL)
	needCredit := min(wslReqNeed, projUnleasedWSL)

	newClaims := claims - remMemClaims - claimCredit
	effClaims := claims - claimCredit
	effNeed := need - needCredit
	reserved := effClaims+projVMMem <= s.mem
	if reserved && s.available != nil {
		reserved = newClaims <= *s.available+freed-remGrowth-c.baseReserve()
	}
	if !reserved && !c.memFitsSnapWithVMMem(s, effNeed, max(0, newClaims-effNeed), ending, isEnding, projVMMem, true) {
		return false
	}

	var used float64
	if req == nil {
		// Measured use finds the head's likely start, but subtracting a full
		// ending claim can undercount holders that remain.
		used = s.netBusy
		for _, x := range ending {
			if idx, ok := s.leaseIdx[x]; ok {
				if !s.leaseOutOfBusy[idx] {
					used -= s.leaseCPUClaim[idx]
				}
			} else if !s.outOfBusy[x.ID] {
				used -= c.cpuClaim(x)
			}
		}
	} else {
		used = s.outside + math.Min(remNotOnceCPU, math.Max(0, s.netBusy-s.outside))
	}
	used = math.Max(s.outside+remIOUsed, used) + remReservedCPU
	needCPU := c.cpuNeed(head)
	if req != nil {
		needCPU += c.cpuNeed(req)
	}
	if used+needCPU > s.cores+s.eps {
		return false
	}

	headroom = math.Max(headroom, head.Headroom)
	claimsCPU := remCPUClaims + c.cpuClaim(head)
	if req != nil {
		headroom = math.Max(headroom, req.Headroom)
		claimsCPU += c.cpuClaim(req)
	}
	if headroom != 0 && claimsCPU+s.outside+headroom > s.cores+s.eps {
		return false
	}
	return true
}

func (c *Coordinator) projectionCached(head *Lease, cache *admitCache) (*float64, []*Lease) {
	if c.hooks.projection != nil {
		if start, ending, ok := c.hooks.projection(head); ok {
			return start, ending
		}
	}
	if cache != nil && cache.projections != nil {
		if entry, ok := cache.projections[head]; ok {
			return entry.start, entry.ending
		}
	}
	now := c.now()
	type end struct {
		at float64
		x  *Lease
	}
	ends := make([]end, 0, len(c.State.Leases))
	window := c.planWindow()
	for _, x := range c.State.Leases {
		at := c.bucket(c.holderEnd(x, now))
		if at > now+window {
			continue // past backfill_window: not planned for
		}
		ends = append(ends, end{at, x})
	}
	sort.Slice(ends, func(i, j int) bool { return ends[i].at < ends[j].at })
	starts := make([]float64, 0, len(ends)+1)
	starts = append(starts, now)
	for _, e := range ends {
		if len(starts) == 1 || e.at != starts[len(starts)-1] {
			if e.at != now {
				starts = append(starts, e.at)
			}
		}
	}
	ending := make([]*Lease, 0, len(ends))
	for _, start := range starts {
		ending = ending[:0]
		for _, e := range ends {
			if e.at <= start {
				ending = append(ending, e.x)
			} else {
				break
			}
		}
		if c.projectedFitCached(head, ending, nil, cache) {
			if head.ProjectedStart == nil || start < *head.ProjectedStart {
				head.ProjectedStart = ptr(start)
				ids := make([]string, len(ending))
				for i, x := range ending {
					ids[i] = x.ID
				}
				head.ProjectedEnding = ids
			}
			break
		}
	}
	out := make([]*Lease, 0, len(head.ProjectedEnding))
	for _, x := range c.State.Leases {
		if contains(head.ProjectedEnding, x.ID) {
			out = append(out, x)
		}
	}
	if cache != nil {
		if cache.projections == nil {
			cache.projections = make(map[*Lease]projCacheEntry, 4)
		}
		cache.projections[head] = projCacheEntry{start: head.ProjectedStart, ending: out}
	}
	return head.ProjectedStart, out
}

func (c *Coordinator) overrunsCached(head *Lease, cache *admitCache) []*Lease {
	if cache != nil && cache.overruns != nil {
		if ov, ok := cache.overruns[head]; ok {
			return ov
		}
	}
	var overdue []*Lease
	now := c.now()
	for _, x := range c.State.Leases {
		if x.BackfillHead == head.ID && c.leaseEnd(x) <= now {
			overdue = append(overdue, x)
		}
	}
	var res []*Lease
	if len(overdue) > 0 && c.projectedFitCached(head, overdue, nil, cache) {
		res = overdue
	}
	if cache != nil {
		if cache.overruns == nil {
			cache.overruns = make(map[*Lease][]*Lease, 4)
		}
		cache.overruns[head] = res
	}
	return res
}

func expectOf(x *Lease) float64 {
	if x.Expect == 0 {
		return DefaultExpect
	}
	return x.Expect
}

// backfillExpect returns the runtime prediction for backfill ordering and
// window checks. When a label has at least ShortPassRuns real runs whose
// estimate is under half of a padded explicit --expect, backfill uses the
// learned runtime rather than trusting the padded flag.
func (c *Coordinator) backfillExpect(x *Lease) float64 {
	exp := expectOf(x)
	if x.Label != "" && len(c.runs(x.Agent, x.Label)) >= ShortPassRuns {
		if learned, _ := c.estimate(x.Agent, x.Label); learned > 0 && x.ExpectSource == "explicit" && exp > 2*learned {
			return learned
		}
	}
	return exp
}

func (c *Coordinator) easyCached(req, head *Lease, cache *admitCache) (bool, string) {
	if len(c.overrunsCached(head, cache)) > 0 {
		return false, "backfill held: overrun delays " + head.ID
	}
	if len(req.Disk) > 0 {
		return false, "backfill held: disk reservations do not overtake capacity waits"
	}
	now := c.now()
	start, ending := c.projectionCached(head, cache)
	if start == nil {
		return false, "backfill held: no projected start for " + head.ID
	}
	// Expired estimates cannot tell us which holder ends first. Protect
	// every single departure that would let the head start, even when the
	// pinned projection grouped several holders.
	s := cache.snapshot(c)
	if len(s.overdueHolders) > 0 {
		var fitHolders []*Lease
		var hasCached bool
		if cache != nil && cache.overdueFit != nil {
			fitHolders, hasCached = cache.overdueFit[head]
		}
		if !hasCached {
			var single [1]*Lease
			for _, holder := range s.overdueHolders {
				single[0] = holder
				if c.projectedFitCached(head, single[:], nil, cache) {
					fitHolders = append(fitHolders, holder)
				}
			}
			if cache != nil {
				if cache.overdueFit == nil {
					cache.overdueFit = make(map[*Lease][]*Lease, 4)
				}
				cache.overdueFit[head] = fitHolders
			}
		}
		var single [1]*Lease
		for _, holder := range fitHolders {
			single[0] = holder
			if !c.projectedFitCached(head, single[:], req, cache) {
				return false, "backfill held: would delay " + head.ID + " after an overdue holder ends"
			}
		}
	}
	if now+c.backfillExpect(req) <= *start {
		return true, "backfilled: expected end before " + head.ID + " projected start"
	}
	if c.projectedFitCached(head, ending, req, cache) {
		return true, "backfilled: leaves capacity for " + head.ID + " projected start"
	}
	return false, "backfill held: would delay " + head.ID + " projected start"
}

func (c *Coordinator) backfillCached(head *Lease, cache *admitCache) bool {
	started := false
	for _, holder := range c.overrunsCached(head, cache) {
		if holder.OverrunTold != head.ID {
			holder.OverrunTold = head.ID
			reason := fmt.Sprintf("backfill overrun: lease %s delays %s (%s); no new backfill until capacity frees",
				holder.ID, head.ID, head.Label)
			holder.OverrunReason = reason
			c.post("agent-coord", holder.Agent, reason)
			c.log("overrun", holder, map[string]any{"reason": reason})
			started = true
		}
	}
	candidates := append([]*Lease{}, c.State.Queue[1:]...)
	if c.config.BackfillShortestFirst != 0 {
		// SJBF: shorter predicted runs first; each still has to pass the
		// same rules, so the head is protected as before.
		sort.SliceStable(candidates, func(i, j int) bool { return c.backfillExpect(candidates[i]) < c.backfillExpect(candidates[j]) })
	}
	var warnProjects map[string]*projectUse
	var warnShares map[string]float64
	warnReady := false
	hasFixedOverShare := false
	invalidatePass := func() {
		cache.invalidate()
		warnReady = false
	}
	checkWarnUnfair := func(req *Lease) {
		if req.UnfairTold || !c.elasticInvolved(req) {
			return
		}
		if !warnReady {
			warnProjects = c.projects()
			warnShares = c.shares(warnProjects)
			hasFixedOverShare = false
			for _, x := range c.State.Leases {
				if !x.Elastic && !x.IO {
					p := c.project(x)
					if warnProjects[p].held > warnShares[p]+1e-9 {
						hasFixedOverShare = true
						break
					}
				}
			}
			warnReady = true
		}
		if hasFixedOverShare {
			c.warnedUnfair(req, warnProjects, warnShares)
		}
	}
	for _, req := range candidates {
		req.BackfillReason, req.BackfillHead, req.ShortPass = "", "", false
		kind, reason := c.whyKindCached(req, req.ReasonKind, cache)
		// A backfilled request starts at its MIN: shrink others only for that.
		req.atMin = true
		genBefore := c.stateGen
		preempted := false
		if isCPUWait(kind) {
			if c.mayPassBlockedWithoutCPU(req, cache) {
				checkWarnUnfair(req)
			} else if c.preempt(req, func(pc *admitCache) bool { return c.mayPassCached(req, pc) }) {
				preempted = true
			}
		}
		req.atMin = false
		if c.stateGen != genBefore {
			invalidatePass()
			started = true
		}
		if preempted {
			kind, reason = "", "" // elastic leases were shrunk for it (not only for the head)
		}
		if kind == "" && c.mayPassCached(req, cache) {
			c.State.Queue = remove(c.State.Queue, req)
			c.grant(req, 0)
			invalidatePass()
			started = true
			continue
		}
		if kind == "" {
			reason = req.BackfillReason
			if reason == "" {
				reason = "backfill held: waiting in line"
			}
			kind = reason
		}
		if req.ReasonKind != kind {
			c.noteKind(req, kind, c.now())
			req.Reason, req.ReasonKind = reason, kind
			c.log("waiting", req, map[string]any{"kind": kind, "reason": reason})
			started = true
		}
	}
	return started
}

// mayPassBlockedWithoutCPU reports whether mayPassCached(req, cache) is
// guaranteed to fail for a non-CPU reason that shrinking elastic leases
// cannot resolve (exclusive ordering/window, lock ordering, lock-owning head,
// stuck-head ordering, or expired pass window).
func (c *Coordinator) mayPassBlockedWithoutCPU(req *Lease, cache *admitCache) bool {
	if c.hooks.mayPass != nil {
		return false
	}
	queue := c.State.Queue
	var ahead []*Lease
	if i := indexOf(queue, req); i >= 0 {
		ahead = queue[:i]
	} else if req.Priority != "" {
		ahead = queue[:c.priorityIndex()]
	} else {
		ahead = queue
	}
	if len(ahead) == 0 {
		return false
	}
	if req.Exclusive {
		for _, x := range ahead {
			if !cache.isStuck(c, x) {
				return true
			}
		}
		return false
	}
	if len(req.Locks) > 0 {
		ordered := c.lockOrderNamesCached(req, ahead, cache)
		if len(ordered) > 0 {
			for _, x := range ahead {
				if !cache.isStuck(c, x) && intersects(ordered, x.Locks) {
					return true
				}
			}
		}
	}
	skippedStuck := false
	for _, x := range ahead {
		if cache.isStuck(c, x) {
			skippedStuck = true
			break
		}
	}
	if skippedStuck {
		rest := make([]*Lease, 0, len(ahead))
		for _, x := range ahead {
			if !cache.isStuck(c, x) {
				rest = append(rest, x)
			}
		}
		ahead = rest
	}
	if len(ahead) == 0 {
		return false
	}
	now := c.now()
	reqCores := c.cpuClaim(req)
	small := reqCores <= SmallCores && req.Mem <= SmallMem && len(req.Disk) == 0
	for _, x := range ahead {
		if x.Exclusive && !(small && now-x.Asked < ExclusivePassWindow && !intersects(req.Locks, x.Locks)) {
			return true
		}
	}
	head := ahead[0]
	if head.Exclusive {
		return false
	}
	if len(head.Locks) > 0 {
		return len(c.lockWait(head)) == 0
	}
	tiny := reqCores <= BackfillCores && req.Mem <= BackfillMem && len(req.Disk) == 0
	if skippedStuck {
		return !tiny
	}
	headSince := now
	if head.HeadSince != nil {
		headSince = *head.HeadSince
	}
	if tiny && now-headSince < TinyPassWindows*BackfillPassWindow {
		return false
	}
	if now-headSince < TinyPassWindows*BackfillPassWindow && c.shortPassEligible(req) {
		return false
	}
	return now-headSince >= BackfillPassWindow && !req.IO && !tiny
}

// mayPass says whether req (which fits now) may start ahead of the requests
// before it in line (the whole line, for a check).
//
//   - Exclusive requests may only pass stuck requests.
//   - An --exclusive request waits for every lease to end, so a small one
//     only delays it by its own run time: small ones pass it until it has
//     waited ExclusivePassWindow.
//   - When the head waits only for a named lock, any request that doesn't
//     need that lock may start if it leaves room for the head.
//   - Capacity waits keep the tiny pass rule (for TinyPassWindows windows)
//     alongside EASY backfill: finish before the pinned head start or leave
//     its capacity free. Larger jobs
//     stop passing BackfillPassWindow after head arrival, except --io ones.
//   - With short_pass, a request whose label's runs are short passes like a tiny one, within
//     a share of the machine (shortPass).
//   - A stuck request (see stuck) doesn't count as being ahead.
//
// lockFreeAt returns a conservative lower bound on when all locks in
// waitingFor become available for head, or false if any holder's release time
// is unknown (cooling, phase lock, standalone lock without TTL, or overdue).
func (c *Coordinator) lockFreeAt(head *Lease, waitingFor map[string]bool, now float64) (float64, bool) {
	type releaseEvent struct {
		at    float64
		units int
	}
	earliest := 0.0
	for _, name := range sortedKeys(waitingFor) {
		if len(c.coolings(name)) > 0 {
			return 0, false
		}
		holds := c.lockHolds(name, head.ID)
		used := 0
		var releases []releaseEvent
		for _, h := range holds {
			used += h.units
			switch {
			case h.lock != nil:
				if h.lock.Expires == nil || *h.lock.Expires <= now {
					return 0, false
				}
				releases = append(releases, releaseEvent{at: *h.lock.Expires, units: h.units})
			case h.lease != nil:
				if _, phase := h.lease.PhaseLocks[name]; phase || c.overdue(h.lease, now) {
					return 0, false
				}
				releases = append(releases, releaseEvent{at: c.bucket(c.holderEnd(h.lease, now)), units: h.units})
			default:
				return 0, false
			}
		}
		needSlots := c.unitsOf(head, name) - (c.lockCount(name) - used)
		if needSlots <= 0 {
			return 0, false
		}
		sort.SliceStable(releases, func(i, j int) bool { return releases[i].at < releases[j].at })
		freed := 0
		lockAt := 0.0
		for _, r := range releases {
			freed += r.units
			if freed >= needSlots {
				lockAt = r.at
				break
			}
		}
		if freed < needSlots || lockAt <= now {
			return 0, false
		}
		if lockAt > earliest {
			earliest = lockAt
		}
	}
	return earliest, earliest > now
}

func (c *Coordinator) mayPass(req *Lease) bool {
	return c.mayPassCached(req, nil)
}

func (c *Coordinator) mayPassCached(req *Lease, cache *admitCache) bool {
	if c.hooks.mayPass != nil {
		if answer, ok := c.hooks.mayPass(req); ok {
			return answer
		}
	}
	queue := c.State.Queue
	var ahead []*Lease
	if i := indexOf(queue, req); i >= 0 {
		ahead = queue[:i]
	} else if req.Priority != "" { // a check: it would join the line there
		ahead = queue[:c.priorityIndex()]
	} else {
		ahead = queue
	}
	if len(ahead) == 0 {
		return true
	}
	hold := func(reason string) bool {
		req.BackfillReason = "backfill held: " + reason
		return false
	}
	if req.Exclusive {
		for _, x := range ahead {
			if !cache.isStuck(c, x) {
				return hold("exclusive requests may only pass stuck requests")
			}
		}
		return true
	}
	if len(req.Locks) > 0 {
		ordered := c.lockOrderNamesCached(req, ahead, cache)
		if len(ordered) > 0 {
			for _, x := range ahead {
				if !cache.isStuck(c, x) && intersects(ordered, x.Locks) {
					id := x.ID
					if id == "" {
						id = "queued request"
					}
					return hold("lock order behind " + id)
				}
			}
		}
	}
	skippedStuck := false
	for _, x := range ahead {
		if cache.isStuck(c, x) {
			skippedStuck = true
			break
		}
	}
	if skippedStuck {
		rest := make([]*Lease, 0, len(ahead))
		for _, x := range ahead {
			if !cache.isStuck(c, x) {
				rest = append(rest, x)
			}
		}
		ahead = rest
	}
	if len(ahead) == 0 {
		return true
	}
	now := c.now()
	reqNeed, reqMem := c.cpuNeed(req), c.memNeed(req)
	small := reqNeed <= SmallCores && reqMem <= SmallMem && len(req.Disk) == 0
	for _, x := range ahead {
		if !x.Exclusive {
			continue
		}
		if now-x.Asked >= ExclusivePassWindow || intersects(req.Locks, x.Locks) || len(req.Disk) > 0 {
			return hold("exclusive pass window or size limit")
		}
		if small {
			continue
		}
		// Non-small requests may still pass a draining plain --exclusive head
		// (never --exclusive-memory) if no draining holder has exceeded its
		// prediction and the request finishes before earlier holders drain.
		if !x.ExclusiveMemory && len(c.State.Leases) > 0 && len(c.overrunsCached(x, cache)) == 0 {
			drainAt := 0.0
			anyOverdue := false
			window := c.planWindow()
			for _, l := range c.State.Leases {
				if c.overdue(l, now) {
					anyOverdue = true
					break
				}
				if l.BackfillHead == x.ID {
					continue // earlier passers must not extend x's drain deadline
				}
				if at := c.bucket(c.holderEnd(l, now)); at > drainAt {
					drainAt = at
				}
			}
			if !anyOverdue && drainAt > now && drainAt <= now+window && now+c.backfillExpect(req) <= drainAt {
				continue
			}
		}
		return hold("exclusive pass window or size limit")
	}
	if req.Priority == "" {
		if allowed, reason := c.sparesPriorityCached(req, ahead, cache); !allowed {
			return hold(strings.TrimPrefix(reason, "backfill held: ") + " (ship priority)")
		}
	}
	head := ahead[0]
	if head.Exclusive {
		return true
	}
	if len(head.Locks) > 0 {
		if waitingFor := c.lockWait(head); len(waitingFor) > 0 {
			if len(req.Disk) == 0 && !intersects(req.Locks, head.Locks) {
				if freeAt, ok := c.lockFreeAt(head, waitingFor, now); ok && freeAt <= now+c.planWindow() && now+c.backfillExpect(req) <= freeAt {
					return true
				}
			}
			return c.leavesRoom(req, head, waitingFor) || hold("lock-wait head capacity reservation")
		}
		return hold("lock-owning head waits for capacity")
	}
	tiny := reqNeed <= BackfillCores && reqMem <= BackfillMem && len(req.Disk) == 0
	if skippedStuck {
		return tiny || hold("ordering behind a stuck head")
	}
	// The window bounds how long passing jobs can postpone the head's cores;
	// IO doesn't wait for cores, so only memory (easy) holds it. Tiny jobs
	// pass freely for TinyPassWindows of them, then (a steady stream of them
	// would hold the head's cores for good) only where they don't delay it.
	headSince := now
	if head.HeadSince != nil {
		headSince = *head.HeadSince
	}
	if tiny && now-headSince < TinyPassWindows*BackfillPassWindow {
		return true
	}
	if now-headSince < TinyPassWindows*BackfillPassWindow && c.shortPass(req) {
		req.ShortPass = true
		return true
	}
	if now-headSince >= BackfillPassWindow && !req.IO && !tiny {
		return hold("capacity pass window expired")
	}
	if len(c.overrunsCached(head, cache)) > 0 {
		return hold("overrun delays " + head.ID)
	}
	allowed, reason := c.easyCached(req, head, cache)
	if allowed {
		if spared, why := c.sparesDepthCached(req, ahead, cache); !spared {
			allowed, reason = false, why
		}
	}
	req.BackfillReason = reason
	if allowed {
		req.BackfillHead = head.ID
	}
	return allowed
}

func prefixProbeKey(prefix []*Lease) string {
	var b strings.Builder
	for i, x := range prefix {
		if i > 0 {
			b.WriteByte('+')
		}
		b.WriteString(x.ID)
	}
	return b.String()
}

func (c *Coordinator) sparesDepthCached(req *Lease, ahead []*Lease, cache *admitCache) (bool, string) {
	depth := int(c.config.ReservationDepth)
	if depth < 2 {
		return true, ""
	}
	var waitingBuf [16]*Lease
	var waiting []*Lease
	if depth <= len(waitingBuf) {
		waiting = waitingBuf[:0]
	} else {
		waiting = make([]*Lease, 0, depth)
	}
	for _, x := range ahead {
		if !x.Exclusive {
			waiting = append(waiting, x)
			if len(waiting) >= depth {
				break
			}
		}
	}
	for k := 2; k <= len(waiting); k++ {
		prefix := waiting[:k]
		var probe *Lease
		if cache != nil {
			key := prefixProbeKey(prefix)
			if cache.depthProbes == nil {
				cache.depthProbes = make(map[string]*Lease, depth)
			}
			probe = cache.depthProbes[key]
			if probe == nil {
				probe = c.prefixProbe(prefix)
				cache.depthProbes[key] = probe
			}
		} else {
			probe = c.prefixProbe(prefix)
		}
		if allowed, why := c.easyCached(req, probe, cache); !allowed {
			return false, fmt.Sprintf("%s (reservation depth %d)", why, depth)
		}
	}
	return true, ""
}

// prefixProbe is the requests of prefix as one request (their claims
// together), for checking that backfill spares them all; a prefix too big
// for the machine at once is checked as its last request alone. A copy:
// projections pin themselves on it, and only the head's is kept.
func (c *Coordinator) prefixProbe(prefix []*Lease) *Lease {
	ids := []string{}
	group := &Lease{Label: "requests ahead", Agent: prefix[0].Agent, Locks: []string{}, Disk: map[string]int64{}}
	for _, x := range prefix {
		ids = append(ids, x.ID)
		group.Cores += c.cpuClaim(x)
		group.Mem += c.memClaim(x)
		group.Headroom = math.Max(group.Headroom, x.Headroom)
		group.Locks = append(group.Locks, x.Locks...)
	}
	group.ID = strings.Join(ids, "+")
	if c.tooBig(group) != "" {
		group = prefix[len(prefix)-1]
	}
	copied := *group
	copied.ProjectedStart, copied.ProjectedEnding = nil, nil
	return &copied
}

func indexOf(list []*Lease, x *Lease) int {
	for i, y := range list {
		if y == x {
			return i
		}
	}
	return -1
}

// priorityIndex is where a new priority request joins the line: behind the
// priority requests already waiting and behind any --exclusive request past
// its pass window, ahead of everything else.
func (c *Coordinator) priorityIndex() int {
	now := c.now()
	at := 0
	for i, x := range c.State.Queue {
		if x.Priority != "" || (x.Exclusive && now-x.Asked >= ExclusivePassWindow) {
			at = i + 1
		}
	}
	return at
}

func (c *Coordinator) sparesPriorityCached(req *Lease, ahead []*Lease, cache *admitCache) (bool, string) {
	var waiting []*Lease
	for _, x := range ahead {
		if x.Priority != "" && !x.Exclusive {
			waiting = append(waiting, x)
		}
	}
	if len(waiting) == 0 {
		return true, ""
	}
	if len(req.Disk) > 0 {
		return false, "disk reservations do not overtake priority requests"
	}
	tiny := c.cpuClaim(req) <= BackfillCores && req.Mem <= BackfillMem && expectOf(req) <= PriorityTinyExpect
	queue := c.State.Queue
	reason := ""
	for k := 1; k <= len(waiting); k++ {
		prefix := waiting[:k]
		var probe *Lease
		if k == 1 && len(queue) > 0 && prefix[0] == queue[0] {
			probe = prefix[0] // the line's head: its projection is pinned, as admitPass does
		} else if cache != nil {
			key := prefixProbeKey(prefix)
			if cache.prioProbes == nil {
				cache.prioProbes = make(map[string]*Lease, len(waiting))
			}
			probe = cache.prioProbes[key]
			if probe == nil {
				probe = c.prefixProbe(prefix)
				probe.Label = "priority requests"
				cache.prioProbes[key] = probe
			}
		} else {
			probe = c.prefixProbe(prefix)
			probe.Label = "priority requests"
		}
		allowed, why := c.easyCached(req, probe, cache)
		switch {
		case allowed:
			reason = why
		case tiny && probe.ProjectedStart == nil:
			reason = "backfilled: tiny job beside a priority request without a projected start"
		default:
			return false, why
		}
	}
	req.BackfillReason = reason
	req.BackfillHead = waiting[0].ID
	return true, reason
}

// lockOrderNames is req's locks it must take in line order behind requests
// ahead: every one-slot lock, and each counted resource whose free slots
// don't cover what the requests ahead that want it and req need.
func (c *Coordinator) lockOrderNames(req *Lease, ahead []*Lease) []string {
	return c.lockOrderNamesCached(req, ahead, nil)
}

func (c *Coordinator) lockOrderNamesCached(req *Lease, ahead []*Lease, cache *admitCache) []string {
	if len(req.Locks) == 0 {
		return nil
	}
	out := make([]string, 0, len(req.Locks))
	for _, name := range req.Locks {
		count := c.lockCount(name)
		if count == 1 {
			out = append(out, name)
			continue
		}
		held, cooling := c.slotsInUse(name)
		want := c.unitsOf(req, name)
		for _, x := range ahead {
			if !cache.isStuck(c, x) && contains(x.Locks, name) {
				want += c.unitsOf(x, name)
			}
		}
		if held+cooling+want > count {
			out = append(out, name)
		}
	}
	return out
}
