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
	return c.admitPass()
}

// admitPass starts requests in order, backfilling around a blocked head
// without postponing its projected start (exclusive windows keep their rules).
func (c *Coordinator) admitPass() bool {
	changed := false
	for len(c.State.Queue) > 0 {
		head := c.State.Queue[0]
		if head.HeadSince == nil {
			head.HeadSince = ptr(c.now())
			changed = true
		}
		kind, reason := c.why(head)
		if isCPUWait(kind) && c.preempt(head, nil) {
			kind, reason = c.why(head)
			changed = true
		}
		if kind == "" && c.topUp(head) {
			changed = true
		}
		if kind == "" {
			c.State.Queue = c.State.Queue[1:]
			c.grant(head, c.grantSize(head))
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
			for _, holder := range c.State.Leases {
				if holder.IO && c.cpuClaim(holder) < holder.Cores/2 {
					continue
				}
				if holder.Elastic {
					continue // told when it is shrunk instead
				}
				c.post("agent-coord", holder.Agent, fmt.Sprintf(
					"%s has waited %.0f min for %s cores/%s (%s); you hold lease %s (%s).",
					head.Agent, (c.now()-head.Asked)/60, g(head.Cores), human(float64(head.Mem)),
					head.Label, holder.ID, holder.Label))
			}
			changed = true
		}
		if !head.StuckTold && c.stuck(head) {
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
		c.projection(head)
		if (before == nil) != (head.ProjectedStart == nil) || (before != nil && *before != *head.ProjectedStart) {
			changed = true
		}
		return c.backfill(head) || changed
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
	kinds := map[string]float64{}
	for k, v := range req.WaitKinds {
		kinds[k] = v
	}
	current := req.WaitKindAt
	if current == nil && len(kinds) == 0 {
		current = &WaitKindAt{"line", req.Asked}
	}
	if current != nil {
		kinds[current.Kind] += math.Max(0, now-current.At)
	}
	for k, v := range kinds {
		if v < 0.05 {
			delete(kinds, k)
		}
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
	need := req.Mem + head.Mem
	reserved := usedMem-freedMem+need <= mem
	if reserved && c.available != nil {
		freedAvailable := sumValues(c.measuredMemOf(ending))
		reserved = need <= *c.available+freedAvailable-ReserveMem
	}
	if !reserved && !c.memFits(need, ending) {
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
		for _, key := range []runKey{agentKey(agent, label), anyKey(label)} {
			c.lastRun[key] = math.Max(c.lastRun[key], at)
			c.peakSamples[key] = lastN(append(c.peakSamples[key], sample), MemHistoryKeep)
		}
		return
	}
	run, runOK := num(e["run"])
	if !endedOK(e) || !runOK || !isNumber(e["run"]) || math.IsInf(run, 0) || math.IsNaN(run) || run <= 0 {
		return
	}
	c.learnedDirty = true
	memSample, hasMem := endedMemSample(e)
	cpuSample, hasCPU := endedCPUSample(e)
	disk := endedDiskSamples(e)
	for _, key := range []runKey{agentKey(agent, label), anyKey(label)} {
		c.lastRun[key] = math.Max(c.lastRun[key], at)
		c.samples[key] = lastN(append(c.samples[key], run), RunsKept)
		if hasMem {
			c.peakSamples[key] = lastN(append(c.peakSamples[key], memSample), MemHistoryKeep)
		}
		if hasCPU {
			c.coresSamples[key] = lastN(append(c.coresSamples[key], cpuSample), CPULearnKeep)
		}
		for mount, sample := range disk {
			if c.diskSamples[key] == nil {
				c.diskSamples[key] = map[string][]sizeSample{}
			}
			c.diskSamples[key][mount] = lastN(append(c.diskSamples[key][mount], sample), MemHistoryKeep)
		}
	}
	// The project's CPU across all its labels: a fallback for labels with
	// too few runs of their own (most labels are new; see learnedCores).
	if project, _ := e["project"].(string); project != "" && project != "default" && hasCPU &&
		!truthy(e["elastic"]) && run >= CPULearnMinRun {
		key := projectKey(project)
		c.lastRun[key] = math.Max(c.lastRun[key], at)
		c.coresSamples[key] = lastN(append(c.coresSamples[key], cpuSample), CPULearnKeep)
	}
}

func (c *Coordinator) runs(agent, label string) []float64 {
	c.loadSamples()
	if r := c.samples[agentKey(agent, label)]; len(r) > 0 {
		return r
	}
	return c.samples[anyKey(label)]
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
	runs := []float64{}
	for key, samples := range c.samples {
		if key.Any {
			runs = append(runs, samples...)
		}
	}
	if len(runs) == 0 {
		return DefaultExpect, "default"
	}
	sort.Float64s(runs)
	n := len(runs)
	return (runs[(n-1)/2] + runs[n/2]) / 2, "all-labels"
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

// holderEnd is when x is projected to end. A holder that outlives its
// prediction has it raised in steps (correctionStep) rather than being
// treated as always about to end; the steps taken are kept on the lease
// (Corrections), only ever rise while it runs, and go with it when it ends.
// The next run's prediction learns from this one's real run time instead.
func (c *Coordinator) holderEnd(x *Lease, now float64) float64 {
	end := granted(x, now) + c.holderExpect(x)
	for end+corrected(x.Corrections) <= now && x.Corrections < maxCorrections {
		x.Corrections++
	}
	return end + corrected(x.Corrections)
}

// maxCorrections bounds the steps (they double, so this is never reached).
const maxCorrections = 64

// overdue says whether x has outlived its prediction (before corrections).
func (c *Coordinator) overdue(x *Lease, now float64) bool {
	return granted(x, now)+c.holderExpect(x) <= now
}

// projectedFit uses admission's measured CPU, full memory claims, and
// reserves any remaining memory growth against the measured available
// sample.
func (c *Coordinator) projectedFit(head *Lease, ending []*Lease, req *Lease) bool {
	gone := map[*Lease]bool{}
	for _, x := range ending {
		gone[x] = true
	}
	remaining := []*Lease{}
	for _, x := range c.State.Leases {
		if !gone[x] {
			remaining = append(remaining, x)
		}
	}
	jobs := append(append([]*Lease{}, remaining...), head)
	if req != nil {
		jobs = append(jobs, req)
	}
	cores, mem := c.capacity()
	need := head.Mem
	if req != nil {
		need += req.Mem
	}
	var claims int64
	for _, x := range jobs {
		claims += c.memClaim(x)
	}
	reserved := claims+c.vmMem() <= mem
	if reserved && c.available != nil {
		footprints := c.measuredMemOf(c.State.Leases)
		var freed, growth int64
		for _, x := range ending {
			freed += footprints[x.ID]
		}
		for _, x := range remaining {
			growth += c.memClaim(x) - footprints[x.ID]
		}
		reserved = need <= *c.available+freed-growth-ReserveMem
	}
	if !reserved && !c.memFits(need, ending) {
		return false
	}
	ioUsed := 0.0
	for _, x := range remaining {
		if x.IO {
			ioUsed += c.cpuClaim(x)
		}
	}
	outside := c.unleased() + c.vmCores()
	once := c.outOfBusy() // in reservedCPU, out of netBusy
	net := c.netBusy(nil)
	var used float64
	if req == nil {
		// Measured use finds the head's likely start, but subtracting a full
		// ending claim can undercount holders that remain.
		used = net
		for _, x := range ending {
			if !once[x.ID] {
				used -= c.cpuClaim(x)
			}
		}
	} else {
		claims := 0.0
		for _, x := range remaining {
			if !once[x.ID] {
				claims += c.cpuClaim(x)
			}
		}
		used = outside + math.Min(claims, math.Max(0, net-outside))
	}
	used = math.Max(outside+ioUsed, used) + c.reservedCPU(remaining)
	needCPU := c.cpuNeed(head)
	if req != nil {
		needCPU += c.cpuNeed(req)
	}
	if used+needCPU > cores+c.eps() {
		return false
	}
	headroom, claimsCPU := 0.0, 0.0
	for _, x := range jobs {
		headroom = math.Max(headroom, x.Headroom)
		claimsCPU += c.cpuClaim(x)
	}
	if headroom != 0 && claimsCPU+outside+headroom > cores+c.eps() {
		return false
	}
	return true
}

func (c *Coordinator) projection(head *Lease) (*float64, []*Lease) {
	if c.hooks.projection != nil {
		if start, ending, ok := c.hooks.projection(head); ok {
			return start, ending
		}
	}
	now := c.now()
	type end struct {
		at float64
		x  *Lease
	}
	ends := []end{}
	times := map[float64]bool{}
	window := c.planWindow()
	for _, x := range c.State.Leases {
		at := c.bucket(c.holderEnd(x, now))
		if at > now+window {
			continue // past backfill_window: not planned for
		}
		ends = append(ends, end{at, x})
		times[at] = true
	}
	starts := []float64{}
	for at := range times {
		starts = append(starts, at)
	}
	sort.Float64s(starts)
	for _, start := range append([]float64{now}, starts...) {
		ending := []*Lease{}
		for _, e := range ends {
			if e.at <= start {
				ending = append(ending, e.x)
			}
		}
		if c.projectedFit(head, ending, nil) {
			if head.ProjectedStart == nil || start < *head.ProjectedStart {
				head.ProjectedStart = ptr(start)
				ids := []string{}
				for _, x := range ending {
					ids = append(ids, x.ID)
				}
				head.ProjectedEnding = ids
			}
			break
		}
	}
	out := []*Lease{}
	for _, x := range c.State.Leases {
		if contains(head.ProjectedEnding, x.ID) {
			out = append(out, x)
		}
	}
	return head.ProjectedStart, out
}

func (c *Coordinator) overruns(head *Lease) []*Lease {
	overdue := []*Lease{}
	for _, x := range c.State.Leases {
		if x.BackfillHead == head.ID && c.leaseEnd(x) <= c.now() {
			overdue = append(overdue, x)
		}
	}
	if len(overdue) > 0 && c.projectedFit(head, overdue, nil) {
		return overdue
	}
	return nil
}

func expectOf(x *Lease) float64 {
	if x.Expect == 0 {
		return DefaultExpect
	}
	return x.Expect
}

func (c *Coordinator) easy(req, head *Lease) (bool, string) {
	if len(c.overruns(head)) > 0 {
		return false, "backfill held: overrun delays " + head.ID
	}
	if len(req.Disk) > 0 {
		return false, "backfill held: disk reservations do not overtake capacity waits"
	}
	now := c.now()
	start, ending := c.projection(head)
	if start == nil {
		return false, "backfill held: no projected start for " + head.ID
	}
	// Expired estimates cannot tell us which holder ends first. Protect
	// every single departure that would let the head start, even when the
	// pinned projection grouped several holders.
	for _, holder := range c.State.Leases {
		if c.overdue(holder, now) &&
			c.projectedFit(head, []*Lease{holder}, nil) &&
			!c.projectedFit(head, []*Lease{holder}, req) {
			return false, fmt.Sprintf("backfill held: would delay %s after an overdue holder ends", head.ID)
		}
	}
	if now+expectOf(req) <= *start {
		return true, fmt.Sprintf("backfilled: expected end before %s projected start", head.ID)
	}
	if c.projectedFit(head, ending, req) {
		return true, fmt.Sprintf("backfilled: leaves capacity for %s projected start", head.ID)
	}
	return false, fmt.Sprintf("backfill held: would delay %s projected start", head.ID)
}

// backfill starts the requests behind a blocked head that fit and may pass.
func (c *Coordinator) backfill(head *Lease) bool {
	started := false
	for _, holder := range c.overruns(head) {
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
		sort.SliceStable(candidates, func(i, j int) bool { return expectOf(candidates[i]) < expectOf(candidates[j]) })
	}
	for _, req := range candidates {
		req.BackfillReason, req.BackfillHead = "", ""
		kind, reason := c.why(req)
		// A backfilled request starts at its MIN: shrink others only for that.
		req.atMin = true
		if isCPUWait(kind) && c.preempt(req, func() bool { return c.mayPass(req) }) {
			kind, reason = "", "" // elastic leases were shrunk for it (not only for the head)
		}
		req.atMin = false
		if kind == "" && c.mayPass(req) {
			c.State.Queue = remove(c.State.Queue, req)
			c.grant(req, 0)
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

// mayPass says whether req (which fits now) may start ahead of the requests
// before it in line (the whole line, for a check).
//
//   - Plain --exclusive requests never overtake.
//   - An --exclusive request waits for every lease to end, so a small one
//     only delays it by its own run time: small ones pass it until it has
//     waited ExclusivePassWindow.
//   - When the head waits only for a named lock, any request that doesn't
//     need that lock may start if it leaves room for the head.
//   - Capacity waits keep the tiny pass rule alongside EASY backfill: finish
//     before the pinned head start or leave its capacity free. Larger jobs
//     stop passing BackfillPassWindow after head arrival, except --io ones.
//   - A stuck request (see stuck) doesn't count as being ahead.
func (c *Coordinator) mayPass(req *Lease) bool {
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
		return hold("exclusive requests never overtake")
	}
	ordered := c.lockOrderNames(req, ahead)
	for _, x := range ahead {
		if !c.stuck(x) && intersects(ordered, x.Locks) {
			id := x.ID
			if id == "" {
				id = "queued request"
			}
			return hold("lock order behind " + id)
		}
	}
	now := c.now()
	reqCores := c.cpuClaim(req)
	small := reqCores <= SmallCores && req.Mem <= SmallMem && len(req.Disk) == 0
	for _, x := range ahead {
		if x.Exclusive && !(small && now-x.Asked < ExclusivePassWindow && !intersects(req.Locks, x.Locks)) {
			return hold("exclusive pass window or size limit")
		}
	}
	skippedStuck := false
	rest := []*Lease{}
	for _, x := range ahead {
		if c.stuck(x) {
			skippedStuck = true
		} else {
			rest = append(rest, x)
		}
	}
	ahead = rest
	if len(ahead) == 0 {
		return true
	}
	if req.Priority == "" {
		if allowed, reason := c.sparesPriority(req, ahead); !allowed {
			return hold(strings.TrimPrefix(reason, "backfill held: ") + " (ship priority)")
		}
	}
	head := ahead[0]
	if head.Exclusive {
		return true
	}
	if waitingFor := c.lockWait(head); len(waitingFor) > 0 {
		return c.leavesRoom(req, head, waitingFor) || hold("lock-wait head capacity reservation")
	}
	if len(head.Locks) > 0 {
		return hold("lock-owning head waits for capacity")
	}
	tiny := reqCores <= BackfillCores && req.Mem <= BackfillMem && len(req.Disk) == 0
	if skippedStuck {
		return tiny || hold("ordering behind a stuck head")
	}
	if tiny {
		return true
	}
	// The window bounds how long passing jobs can postpone the head's cores;
	// IO doesn't wait for cores, so only memory (easy) holds it.
	headSince := now
	if head.HeadSince != nil {
		headSince = *head.HeadSince
	}
	if now-headSince >= BackfillPassWindow && !req.IO {
		return hold("capacity pass window expired")
	}
	if len(c.overruns(head)) > 0 {
		return hold("overrun delays " + head.ID)
	}
	allowed, reason := c.easy(req, head)
	if allowed {
		if spared, why := c.sparesDepth(req, ahead); !spared {
			allowed, reason = false, why
		}
	}
	req.BackfillReason = reason
	if allowed {
		req.BackfillHead = head.ID
	}
	return allowed
}

// sparesDepth says whether req, which passes the head by the EASY rule, also
// spares the projected starts of the first reservation_depth requests waiting
// ahead of it (Flux's "hybrid" policy): checked, as for priority requests,
// against each prefix of them in line (the first two together, the first
// three, ...). Exclusive requests wait for every lease anyway and are left
// out. Depth 1 is plain EASY.
func (c *Coordinator) sparesDepth(req *Lease, ahead []*Lease) (bool, string) {
	depth := int(c.config.ReservationDepth)
	waiting := []*Lease{}
	for _, x := range ahead {
		if !x.Exclusive && len(waiting) < depth {
			waiting = append(waiting, x)
		}
	}
	for k := 2; k <= len(waiting); k++ {
		if allowed, why := c.easy(req, c.prefixProbe(waiting[:k])); !allowed {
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
		group.Mem += x.Mem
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

// sparesPriority says whether a non-priority req may start ahead of the
// priority requests waiting in ahead, by the EASY rule against each prefix
// of them in line (the first, the first two together, ...), so it delays
// neither the first nor the later ones; a prefix too big for the machine at
// once is checked as its last request alone. A tiny job (BackfillCores,
// BackfillMem, expected within PriorityTinyExpect) still passes a request
// with no projected start. When it passes, the first priority request is its
// backfill head (overrun tracking).
func (c *Coordinator) sparesPriority(req *Lease, ahead []*Lease) (bool, string) {
	waiting := []*Lease{}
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
		} else {
			probe = c.prefixProbe(prefix)
			probe.Label = "priority requests"
		}
		allowed, why := c.easy(req, probe)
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
	out := []string{}
	for _, name := range req.Locks {
		count := c.lockCount(name)
		if count == 1 {
			out = append(out, name)
			continue
		}
		held, cooling := c.slotsInUse(name)
		want := c.unitsOf(req, name)
		for _, x := range ahead {
			if !c.stuck(x) && contains(x.Locks, name) {
				want += c.unitsOf(x, name)
			}
		}
		if held+cooling+want > count {
			out = append(out, name)
		}
	}
	return out
}
