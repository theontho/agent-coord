package main

import (
	"fmt"
	"math"
)

// Expected start times for waiting requests (like squeue --start).
//
// plan walks the line in order and lets each request start at the first
// moment, no earlier than the one ahead of it, when it fits beside what is
// still running: holders end at their projected ends (holderEnd, with
// overrun corrections), and each planned request runs for its own estimate
// (Expect: --expect or the label's conservative estimate). Nothing overtakes
// in the plan, so later requests never get an earlier start than the ones
// ahead; backfill can only make a start earlier. Fits use reservations
// (every lease at its claim, outside load as measured now), not measured
// memory, so the numbers are estimates that lean late. The head starts no
// earlier than its pinned projected start (see projection).

// Planned is a waiting request's expected start, or why there is none.
type Planned struct {
	Start  float64 // epoch seconds; valid when Known
	Known  bool
	Source string // what the start rests on: explicit, history, all-labels, default, corrected, lock-expiry, lock-cooling, projection, now
	Note   string // why it is unknown
}

// planJob is a holder, a planned request or a timed lock, while it occupies
// capacity.
type planJob struct {
	end       float64
	cores     float64
	mem       int64
	headroom  float64
	exclusive bool
	lease     bool // a holder or planned request, not a timed lock
	wsl       bool
	locks     []string
	disk      map[string]int64
	source    string
}

// planner is the capacity in use over time, swept forward.
type planner struct {
	c                *Coordinator
	now, at          float64
	cores            float64
	mem              int64
	outsideCores     float64
	outsideMem       int64
	wslVMMem         int64
	usedCores        float64
	usedMem          int64
	usedWSLMem       int64
	exclusive        int
	leases           int // holders and planned requests running
	locks            map[string]int
	disk             map[string]int64
	headrooms        map[float64]int
	lockedForever    map[string]int // slots of plain locks with no expiry, outside any lease
	jobs             []planJob
	lastSource       string
	hostBlocked      bool // a measurement still holds the line, with no predictable start
	window           float64
	diskFreeByMount  map[string]int64
	diskFreeMeasured map[string]bool
	diskUnreadable   map[string]bool
}

func (c *Coordinator) newPlannerWithCap(queueLen int) *planner {
	now := c.now()
	cores, mem := c.capacity()
	p := &planner{c: c, now: now, at: now, cores: cores, mem: mem,
		outsideCores: c.unleased() + c.vmCores(), outsideMem: c.otherVMMem(), wslVMMem: c.wslVMMemTotal(),
		jobs:       make([]planJob, 0, len(c.State.Leases)+queueLen),
		lastSource: "now", window: c.planWindow()}
	for _, x := range c.State.Leases {
		rawEnd, _, source := c.holderEndWithPred(x, now)
		end := c.bucket(rawEnd)
		if x.Corrections > 0 {
			source = "corrected"
		}
		p.add(planJob{end: end, cores: c.cpuClaim(x), mem: c.memClaim(x), headroom: x.Headroom,
			exclusive: x.Exclusive, lease: true, wsl: c.isWSLLease(x), locks: c.slotNames(x), disk: x.Disk, source: source})
	}
	if len(c.State.Cooling) > 0 || len(c.State.SlotCooling) > 0 {
		cooling := make(map[string]bool, len(c.State.Cooling)+len(c.State.SlotCooling))
		for name := range c.State.Cooling {
			cooling[name] = true
		}
		for name := range c.State.SlotCooling {
			cooling[name] = true
		}
		for _, name := range sortedKeys(cooling) {
			// A lock (slot) cooling after an unclean loss frees when its delay ends.
			for _, cool := range c.coolings(name) {
				p.add(planJob{end: cool.Until, locks: []string{name}, source: "lock-cooling"})
			}
		}
	}
	for _, name := range c.plainLockNames() {
		for _, lock := range c.plainLocks(name) {
			if lock.Expires == nil {
				if p.lockedForever == nil {
					p.lockedForever = map[string]int{}
				}
				p.lockedForever[name]++
				continue
			}
			p.add(planJob{end: math.Max(*lock.Expires, now), locks: []string{name}, source: "lock-expiry"})
		}
	}
	return p
}

func (p *planner) pushJob(j planJob) {
	p.jobs = append(p.jobs, j)
	i := len(p.jobs) - 1
	for i > 0 {
		parent := (i - 1) / 2
		if p.jobs[parent].end <= p.jobs[i].end {
			break
		}
		p.jobs[parent], p.jobs[i] = p.jobs[i], p.jobs[parent]
		i = parent
	}
}

func (p *planner) popJob() planJob {
	top := p.jobs[0]
	last := len(p.jobs) - 1
	p.jobs[0] = p.jobs[last]
	p.jobs[last] = planJob{}
	p.jobs = p.jobs[:last]
	n := len(p.jobs)
	i := 0
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		small := left
		if right := left + 1; right < n && p.jobs[right].end < p.jobs[left].end {
			small = right
		}
		if p.jobs[i].end <= p.jobs[small].end {
			break
		}
		p.jobs[i], p.jobs[small] = p.jobs[small], p.jobs[i]
		i = small
	}
	return top
}

func (p *planner) add(j planJob) {
	if j.lease {
		p.leases++
	}
	p.usedCores += j.cores
	p.usedMem += j.mem
	if j.wsl {
		p.usedWSLMem += j.mem
	}
	if j.exclusive {
		p.exclusive++
	}
	if len(j.locks) > 0 {
		if p.locks == nil {
			p.locks = map[string]int{}
		}
		for _, name := range j.locks {
			p.locks[name]++
		}
	}
	if len(j.disk) > 0 {
		if p.disk == nil {
			p.disk = map[string]int64{}
		}
		for mount, size := range j.disk {
			p.disk[mount] += size
		}
	}
	if j.headroom != 0 {
		if p.headrooms == nil {
			p.headrooms = map[float64]int{}
		}
		p.headrooms[j.headroom]++
	}
	p.pushJob(j)
}

// advance ends the earliest job(s), moving the clock to their end; false
// when nothing is left to end.
func (p *planner) advance() bool {
	if len(p.jobs) == 0 {
		return false
	}
	first := p.jobs[0].end
	for len(p.jobs) > 0 && p.jobs[0].end <= first {
		j := p.popJob()
		if j.lease {
			p.leases--
		}
		p.usedCores -= j.cores
		p.usedMem -= j.mem
		if j.wsl {
			p.usedWSLMem -= j.mem
		}
		if j.exclusive {
			p.exclusive--
		}
		for _, name := range j.locks {
			if p.locks[name]--; p.locks[name] <= 0 {
				delete(p.locks, name)
			}
		}
		for mount, size := range j.disk {
			p.disk[mount] -= size
		}
		if j.headroom != 0 {
			if p.headrooms[j.headroom]--; p.headrooms[j.headroom] <= 0 {
				delete(p.headrooms, j.headroom)
			}
		}
		p.lastSource = j.source
	}
	p.at = math.Max(p.at, first)
	return true
}

// advanceTo ends every job that ends by t and moves the clock to t.
func (p *planner) advanceTo(t float64) {
	for len(p.jobs) > 0 && p.jobs[0].end <= t {
		p.advance()
	}
	p.at = math.Max(p.at, t)
}

func (p *planner) diskFree(mount string) int64 {
	if !p.diskFreeMeasured[mount] {
		// Free space now plus what running leases have reserved on it: the
		// reservations are counted as the jobs in the plan.
		if p.diskFreeByMount == nil {
			p.diskFreeByMount = map[string]int64{}
			p.diskFreeMeasured = map[string]bool{}
			p.diskUnreadable = map[string]bool{}
		}
		read := p.c.diskFree(mount)
		if read <= 0 {
			p.diskUnreadable[mount] = true
			p.diskFreeByMount[mount] = 0
		} else {
			p.diskFreeByMount[mount] = read + p.c.reservedDisk(mount)
		}
		p.diskFreeMeasured[mount] = true
	}
	return p.diskFreeByMount[mount]
}

// fits says whether req fits now in the plan; with empty, as if every job
// had ended (whether it can ever fit).
func (p *planner) fits(req *Lease, empty bool) bool {
	c := p.c
	usedCores, usedMem := p.usedCores, p.usedMem
	headroom := req.Headroom
	if empty {
		usedCores, usedMem = 0, 0
	} else {
		for h := range p.headrooms {
			headroom = math.Max(headroom, h)
		}
		if p.exclusive > 0 || (req.Exclusive && p.leases > 0) {
			return false
		}
	}
	for _, name := range req.Locks {
		used := p.lockedForever[name]
		if !empty {
			used += p.locks[name]
		}
		if used+c.unitsOf(req, name) > c.lockCount(name) {
			return false
		}
	}
	for mount, size := range req.Disk {
		used := int64(0)
		if !empty {
			used = p.disk[mount]
		}
		avail := p.diskFree(mount)
		if (size > 0 && p.diskUnreadable[mount]) || size > avail-used-DiskMargin {
			return false
		}
	}
	need := c.cpuNeed(req)
	if !req.IO && p.outsideCores+usedCores+need > p.cores+c.eps() {
		return false
	}
	if headroom != 0 && p.outsideCores+usedCores+c.cpuClaim(req)+headroom > p.cores+c.eps() {
		return false
	}
	memNeed := c.memClaim(req)
	usedWSL := p.usedWSLMem
	if empty {
		usedWSL = 0
	}
	totalWSL := usedWSL
	if req.WSL {
		totalWSL += memNeed
	}
	unleasedWSL := max(0, p.wslVMMem-totalWSL)
	return p.outsideMem+unleasedWSL+usedMem+memNeed <= p.mem
}

// place finds req's start (no earlier than the clock) and adds it to the plan.
func (p *planner) place(req *Lease, pinned *float64) Planned {
	if p.c.tooBig(req) != "" {
		return Planned{Note: "larger than this computer"}
	}
	if req.ID != "" && p.c.stuck(req) { // a check's probe has not waited
		if req.ExclusiveMemory {
			return Planned{Note: "stuck: host not ready for measurement; others may pass it"}
		}
		return Planned{Note: "stuck: short of memory held outside leases; others may pass it"}
	}
	// The reservation plan still places ordinary and plain --exclusive
	// requests at their claims. An isolated measurement needs a quiet host;
	// until it yields, its unknown start also holds up the rest of the line.
	if req.ExclusiveMemory && p.leases == 0 && p.at == p.now {
		if note := p.c.measurementBlock(req); note != "" {
			p.hostBlocked = true
			return Planned{Note: note}
		}
	}
	if !p.fits(req, true) {
		return Planned{Note: "would not fit even if every lease ended (memory or disk held outside leases, or a lock without expiry)"}
	}
	start := p.at
	for !p.fits(req, false) {
		if !p.advance() {
			return Planned{Note: "no projected start"}
		}
	}
	source := "now"
	if p.at > start || p.at > p.now {
		source = p.lastSource
	}
	if pinned != nil && *pinned > p.at {
		// The head's projection (measured use) is later than this plan's.
		p.advanceTo(*pinned)
		source = "projection"
	}
	if p.window > 0 && p.at > p.now+p.window {
		return Planned{Note: fmt.Sprintf("beyond the %s planning window", approxDuration(p.window))}
	}
	start = p.at
	expect := expectOf(req)
	p.add(planJob{end: p.c.bucket(start + expect), cores: p.c.cpuNeed(req), mem: p.c.memClaim(req), headroom: req.Headroom,
		exclusive: req.Exclusive, lease: true, wsl: req.WSL, locks: p.c.slotNames(req), disk: req.Disk, source: req.ExpectSource})
	return Planned{Start: start, Known: true, Source: source}
}

// planLine is the expected start of every request in queue, in line order.
func (c *Coordinator) planLine(queue []*Lease) map[*Lease]Planned {
	p := c.newPlannerWithCap(len(queue))
	out := make(map[*Lease]Planned, len(queue))
	for i, req := range queue {
		var pinned *float64
		if i == 0 && len(c.State.Queue) > 0 && req == c.State.Queue[0] {
			pinned = req.ProjectedStart
		}
		planned := p.place(req, pinned)
		if p.hostBlocked || (!planned.Known && planned.Note != "" && p.window > 0 && p.at > p.now+p.window) {
			for _, rest := range queue[i:] {
				out[rest] = planned
			}
			break
		}
		out[req] = planned
	}
	return out
}

// planLineCached caches planLine(c.State.Queue) keyed by (stateGen, floor(now),
// busy, available, capacity, queue/lease shape) so read-only poll storms and
// status calls reuse one sweep.
func (c *Coordinator) planLineCached() map[*Lease]Planned {
	queue := c.State.Queue
	if len(queue) == 0 {
		return nil
	}
	now := c.now()
	sec := int64(math.Floor(now))
	cores, mem := c.capacity()
	hasAvail := c.available != nil
	var avail int64
	if hasAvail {
		avail = *c.available
	}
	head := queue[0]
	var firstLease, lastLease *Lease
	nLeases := len(c.State.Leases)
	if nLeases > 0 {
		firstLease, lastLease = c.State.Leases[0], c.State.Leases[nLeases-1]
	}
	timeOK := now == c.planCacheAt || (c.coalesce && sec == c.planCacheSec)
	if c.planCache != nil &&
		c.planCacheGen == c.stateGen &&
		timeOK &&
		c.planCacheBusy == c.busy &&
		c.planCacheHasAvail == hasAvail &&
		c.planCacheAvail == avail &&
		c.planCacheCores == cores &&
		c.planCacheMem == mem &&
		c.planCacheConfig == c.config &&
		c.planCacheQueueLen == len(queue) &&
		c.planCacheHead == head &&
		c.planCacheLeaseLen == nLeases &&
		c.planCacheFirstLease == firstLease &&
		c.planCacheLastLease == lastLease {
		return c.planCache
	}
	plan := c.planLine(queue)
	c.planCache = plan
	c.planCacheGen = c.stateGen
	c.planCacheAt = now
	c.planCacheSec = sec
	c.planCacheBusy = c.busy
	c.planCacheHasAvail = hasAvail
	c.planCacheAvail = avail
	c.planCacheCores = cores
	c.planCacheMem = mem
	c.planCacheConfig = c.config
	c.planCacheQueueLen = len(queue)
	c.planCacheHead = head
	c.planCacheLeaseLen = nLeases
	c.planCacheFirstLease = firstLease
	c.planCacheLastLease = lastLease
	return plan
}

// planWindow is how far ahead starts are planned (backfill_window).
func (c *Coordinator) planWindow() float64 { return c.config.BackfillWindow }

// bucket rounds a projected time up to backfill_resolution, so plans do not
// churn by seconds (Slurm's bf_resolution).
func (c *Coordinator) bucket(t float64) float64 {
	if r := c.config.BackfillResolution; r > 0 {
		return math.Ceil(t/r) * r
	}
	return t
}

// expected is the reply fields for a planned start.
func expectedFields(p Planned, now float64) map[string]any {
	if !p.Known {
		return map[string]any{"expected_start": nil, "expected_in": nil, "expected_source": nil,
			"expected_note": p.Note}
	}
	return map[string]any{"expected_start": round(p.Start, 1), "expected_in": round(math.Max(0, p.Start-now), 1),
		"expected_source": p.Source}
}

// approxDuration is a short rough duration: <1m, ~12m, ~2h05m.
func approxDuration(seconds float64) string {
	switch {
	case seconds < 60:
		return "<1m"
	case seconds < 3600:
		return fmt.Sprintf("~%dm", int(math.Round(seconds/60)))
	}
	minutes := int(math.Round(seconds / 60))
	return fmt.Sprintf("~%dh%02dm", minutes/60, minutes%60)
}

// expectedMoved says whether an expected wait moved by more than 25% from the
// one last printed (what is left of it now), and by a minute at least.
func expectedMoved(was, now float64) bool {
	return math.Abs(now-was) > math.Max(0.25*was, 60)
}
