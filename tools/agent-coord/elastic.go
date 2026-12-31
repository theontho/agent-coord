package main

// Elastic leases (--cores MIN:MAX), fair shares between projects, and the
// resizing of running leases' scopes.
//
// A MIN:MAX request is admitted (and projected) at MIN and starts with as
// many cores up to its target (MAX within its project's fair share) as a
// fixed request would be admitted with now, less what requests waiting
// behind it need; past its share, while no other project waits, with cores
// free now less grow_margin. While it runs in a systemd scope the service names, the
// service may shrink it toward MIN (for a request waiting only for CPU, or
// when it is idle) and grow it back toward MAX. Fixed, IO and timing leases
// are never shrunk. Without any MIN:MAX lease or request, nothing here
// changes a decision.

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
)

// -- projects and fair shares

// project is the project x counts under: the repository its client derived
// (repo), or a --project name only if it is that name or one listed under
// [projects.NAME] in the config. Requests from older clients carry no
// project of their own and count under their repository, else "default".
func (c *Coordinator) project(x *Lease) string {
	name := x.Project
	if name == "" {
		name = "default"
	}
	repo := x.Repo
	if repo == "" && x.Client >= ClientVersion {
		repo = "default" // a current client that did not say: not a free name
	}
	if _, configured := c.config.Projects[name]; repo != "" && name != repo && !configured {
		return repo
	}
	return name
}

func (c *Coordinator) weight(project string) float64 {
	if w, ok := c.config.Projects[project]; ok {
		return w
	}
	return c.config.DefaultWeight
}

type projectUse struct {
	held    float64 // CPU claims: grants, fixed sizes, measured use for IO
	waiting []*Lease
}

// projects are the active projects (a running or waiting lease).
func (c *Coordinator) projects() map[string]*projectUse {
	out := map[string]*projectUse{}
	entry := func(name string) *projectUse {
		if out[name] == nil {
			out[name] = &projectUse{}
		}
		return out[name]
	}
	for _, x := range c.State.Leases {
		entry(c.project(x)).held += c.cpuClaim(x)
	}
	for _, x := range c.State.Queue {
		e := entry(c.project(x))
		e.waiting = append(e.waiting, x)
	}
	return out
}

// shares are each active project's fair share of the cores: weight / sum of
// the active projects' weights. Idle projects claim nothing.
func (c *Coordinator) shares(projects map[string]*projectUse) map[string]float64 {
	cores, _ := c.capacity()
	total := 0.0
	for p := range projects {
		total += c.weight(p)
	}
	if total == 0 {
		total = 1
	}
	out := map[string]float64{}
	for p := range projects {
		out[p] = cores * c.weight(p) / total
	}
	return out
}

// entitled is what req's project may reach by shrinking other projects'
// elastic leases: its fair share (req's project counts as active).
func (c *Coordinator) entitled(req *Lease, projects map[string]*projectUse) float64 {
	mine := c.project(req)
	if projects[mine] == nil {
		projects[mine] = &projectUse{waiting: []*Lease{req}}
	}
	return c.shares(projects)[mine]
}

// timing says whether x is a timing run: never shrunk, refused MIN:MAX.
func timing(x *Lease) bool { return len(x.ExclusiveLocks) > 0 || x.Headroom != 0 || x.Exclusive }

func isCPUWait(kind string) bool { return contains(CPUWaitKinds, kind) }

// elasticInvolved says whether any MIN:MAX lease or request is around:
// fairness between projects (hints, unfair notes, preemption) is about
// elastic leases; without any, every decision and reply is as before.
func (c *Coordinator) elasticInvolved(req *Lease) bool {
	if req != nil && req.MaxCores > 0 {
		return true
	}
	for _, list := range [][]*Lease{c.State.Leases, c.State.Queue} {
		for _, x := range list {
			if x.MaxCores > 0 {
				return true
			}
		}
	}
	return false
}

// eps is the tolerance of CPU checks: smoothed measurements of elastic
// leases leave hundredths of a core of noise; none without one.
func (c *Coordinator) eps() float64 {
	for _, x := range c.State.Leases {
		if x.Elastic {
			return CPUEps
		}
	}
	return 0
}

// fixedHint, for a CPU wait of a project below its fair share, says what
// holds the cores (other projects' leases: fixed ones never shrunk, elastic
// ones with what they could still give), or that a fixed request is bigger
// than what elastic leases are shrunk to give it.
func (c *Coordinator) fixedHint(req *Lease) string {
	if !c.elasticInvolved(req) {
		return ""
	}
	projects := c.projects()
	mine := c.project(req)
	shares := c.shares(projects)
	held := 0.0
	if p := projects[mine]; p != nil {
		held = p.held
	}
	if held >= shares[mine]-1e-9 {
		return ""
	}
	entitled := c.entitled(req, projects)
	if req.MaxCores == 0 && !timing(req) && held+req.Cores > entitled+1e-9 {
		for _, x := range c.State.Leases {
			if x.Elastic && c.project(x) != mine {
				cores, _ := c.capacity()
				return fmt.Sprintf("; other projects' elastic leases are shrunk only to give project %s its "+
					"fair share (%s of %s cores); a fixed %s waits for the rest, --cores MIN:MAX would start now",
					mine, g(entitled), g(cores), g(req.Cores))
			}
		}
	}
	holders := []*Lease{}
	for _, x := range c.State.Leases {
		if c.project(x) != mine && !x.IO {
			holders = append(holders, x)
		}
	}
	sort.SliceStable(holders, func(i, j int) bool { return holders[i].Cores > holders[j].Cores })
	if len(holders) == 0 {
		return ""
	}
	if len(holders) > 4 {
		holders = holders[:4]
	}
	names := []string{}
	for _, x := range holders {
		var what string
		switch {
		case x.Elastic && x.Cores-x.MinCores > 1e-9:
			what = fmt.Sprintf("elastic, %s cores, %s above its MIN", g(x.Cores), g(x.Cores-x.MinCores))
		case x.Elastic:
			what = "elastic, at its MIN " + g(x.MinCores)
		case timing(x):
			what = fmt.Sprintf("timing run %s, never shrunk", g(x.Cores))
		default:
			what = fmt.Sprintf("fixed %s, never shrunk", g(x.Cores))
		}
		names = append(names, fmt.Sprintf("%s (project %s, %s)", x.ID, c.project(x), what))
	}
	return fmt.Sprintf("; project %s is below its fair share; the cores are held by %s", mine, strings.Join(names, ", "))
}

// holdingBack are fixed (non-elastic, non-IO) leases of other projects over
// their fair share: what keeps project mine from its share.
func (c *Coordinator) holdingBack(mine string, projects map[string]*projectUse, shares map[string]float64) []*Lease {
	out := []*Lease{}
	for _, x := range c.State.Leases {
		p := c.project(x)
		if !x.Elastic && !x.IO && p != mine && projects[p].held > shares[p]+1e-9 {
			out = append(out, x)
		}
	}
	return out
}

// warnedUnfair, once per waiting request, records which fixed leases keep
// its project below its fair share, and tells the holders of ordinary fixed
// leases (not timing runs, which must be fixed) to ask for MIN:MAX.
func (c *Coordinator) warnedUnfair(req *Lease, projects map[string]*projectUse, shares map[string]float64) bool {
	mine := c.project(req)
	p := projects[mine]
	if !c.elasticInvolved(req) || req.UnfairTold || p == nil || p.held >= shares[mine]-1e-9 {
		return false
	}
	fixed := c.holdingBack(mine, projects, shares)
	if len(fixed) == 0 {
		return false
	}
	req.UnfairTold = true
	ids := []string{}
	for _, x := range fixed {
		ids = append(ids, x.ID)
	}
	reason := fmt.Sprintf("project %s is below its fair share (%s of %.1f cores) while fixed leases %s hold more than theirs",
		mine, g(p.held), shares[mine], strings.Join(ids, ", "))
	c.log("unfair", req, map[string]any{"reason": reason, "holders": ids})
	agents := map[string]bool{}
	for _, x := range fixed {
		if !timing(x) {
			agents[x.Agent] = true
		}
	}
	for _, agent := range sortedKeys(agents) {
		c.post("agent-coord", agent, reason+". Fixed leases cannot be shrunk for other projects: unless it is "+
			"a timing run, ask for --cores MIN:MAX next time so the scheduler can share them.")
	}
	return true
}

// -- sizing

func (c *Coordinator) settled(x *Lease, now float64) bool {
	since := now
	if x.ResizedAt != nil {
		since = *x.ResizedAt
	} else if x.Granted != nil {
		since = *x.Granted
	}
	return now-since >= c.config.ResizeInterval
}

// resizableAt is resizable(x) using a caller-supplied timestamp.
func (c *Coordinator) resizableAt(x *Lease, now float64) bool {
	_, pending := c.resizes[x.ID]
	return x.Elastic && !pending && (x.ScopeReady || now-granted(x, now) >= ScopeReadyAfter) &&
		now >= x.ResizeRetryAt
}

// resizable says whether elastic lease x may be resized now: its client
// reported its scope exists (or ScopeReadyAfter passed), no resize of it is
// under way, and no failed one is waiting for its retry.
func (c *Coordinator) resizable(x *Lease) bool {
	return c.resizableAt(x, c.now())
}

// grantedRoom is cores not granted to anyone: capacity less every lease's
// claim (grants, fixed sizes, measured IO), load outside leases, and the
// largest headroom a lease keeps. Elastic sizes above MIN come only out of
// it, so they never make grants add up to more than the machine.
func (c *Coordinator) grantedRoom() float64 {
	cores, _ := c.capacity()
	granted, need := 0.0, 0.0
	for _, x := range c.State.Leases {
		granted += c.cpuClaim(x)
		need = math.Max(need, x.Headroom)
	}
	return cores - granted - c.unleased() - c.vmCores() - need
}

// target is the size a request aims for: a fixed size; a MIN:MAX request
// as much as its project's entitlement leaves (at least MIN, at most MAX);
// MIN when it starts by backfill or cannot be resized.
func (c *Coordinator) target(req *Lease) float64 {
	low, high := req.Cores, req.MaxCores
	if high <= low || !req.Elastic || req.atMin {
		return low
	}
	projects := c.projects()
	room := c.entitled(req, projects) - projects[c.project(req)].held
	return math.Max(low, math.Min(high, math.Floor(room+StepSlack)))
}

// whySnap caches lease-list properties across repeated reason-less admission
// probes (whyKindOnlySnap) while c.State.Leases and lease sizes do not change.
type whySnap struct {
	now                float64
	cores              float64
	mem                int64
	eps                float64
	exclusiveHolder    *Lease
	hasBorrowCandidate bool
	hasGuaranteedLease bool
	maxHeadroom        float64
	warmingGrowth      int64
	unleasedWSLMem     int64

	usageDone   bool
	usedCores   float64
	usedMem     int64
	memRoomDone bool
	memRoomOK   bool
	memRoomMin  int64
	claimedDone bool
	claimed     float64
}

func (c *Coordinator) newWhySnap() *whySnap {
	now := c.now()
	cores, mem := c.capacity()
	ws := &whySnap{now: now, cores: cores, mem: mem, unleasedWSLMem: c.unleasedWSLMem()}
	avail := c.available != nil
	for _, x := range c.State.Leases {
		if ws.exclusiveHolder == nil && x.Exclusive {
			ws.exclusiveHolder = x
		}
		if x.Elastic {
			ws.eps = CPUEps
		}
		if !x.IO && (len(x.ExclusiveLocks) > 0 || x.Headroom != 0 || x.Exclusive) {
			ws.hasGuaranteedLease = true
		}
		if !x.IO && x.Headroom == 0 && !x.Reserve && len(x.ExclusiveLocks) > 0 {
			ws.hasBorrowCandidate = true
		}
		if x.Headroom > ws.maxHeadroom {
			ws.maxHeadroom = x.Headroom
		}
		if avail && isWarming(x, now) {
			ws.warmingGrowth += max(0, c.memClaim(x)-c.leaseFootprint(x))
		}
	}
	return ws
}

func (ws *whySnap) ensureUsage(c *Coordinator) {
	if !ws.usageDone {
		ws.usedCores, ws.usedMem = c.usage(nil)
		ws.usageDone = true
	}
}

// whyKindOnly returns the same wait kind as why(req) without formatting any
// reason or fixedHint strings.
func (c *Coordinator) whyKindOnly(req *Lease) string {
	return c.whyKindOnlySnap(req, c.newWhySnap())
}

// whyKindOnlySnap is whyKindOnly using a reusable snapshot of c.State.Leases.
func (c *Coordinator) whyKindOnlySnap(req *Lease, ws *whySnap) string {
	leases := c.State.Leases
	now := ws.now
	small := c.cpuNeed(req) <= SmallCores && c.memNeed(req) <= SmallMem && !req.Exclusive &&
		len(req.Locks) == 0 && req.Headroom == 0 && len(req.Disk) == 0 &&
		req.DiskSlotSize == 0 && req.DiskSlotReq == ""
	if holder := ws.exclusiveHolder; holder != nil {
		if holder.ExclusiveMemory || !small || !c.exclusiveIdle(holder, "machine", now) {
			return "exclusive"
		}
	}
	if req.Exclusive && len(leases) > 0 {
		return "exclusive"
	}
	if req.ExclusiveMemory {
		if reason := c.measurementBusy(); reason != "" {
			return "exclusive"
		}
	}
	for _, name := range req.Locks {
		if busy := c.lockShort(name, req.ID, c.unitsOf(req, name)); busy != "" {
			return "lock:" + name
		}
	}
	if len(req.Disk) > 0 {
		for _, mount := range sortedKeys(req.Disk) {
			read := c.diskFree(mount)
			free := read - c.reservedDisk(mount) - DiskMargin
			if (read <= 0 && req.Disk[mount] > 0) || req.Disk[mount] > free {
				return "disk"
			}
		}
	}
	if req.DiskSlotSize > 0 || req.DiskSlotReq != "" {
		if slot, _ := c.pickDiskSlot(req); slot == nil {
			return "disk-slot"
		}
	}
	cores, mem := ws.cores, ws.mem
	reqCores := c.cpuClaim(req)
	if math.Max(req.Cores, reqCores+req.Headroom) > cores || req.Mem > mem {
		return "too-big"
	}
	if kind := c.pressureHoldKind(req); kind != "" {
		return kind
	}
	var usedCores float64
	var usedMem int64
	var borrow map[string]bool
	if small && ws.hasBorrowCandidate {
		for _, x := range leases {
			if x.IO || x.Headroom != 0 || x.Reserve || len(x.ExclusiveLocks) == 0 {
				continue
			}
			idle := true
			for _, name := range x.ExclusiveLocks {
				idle = idle && c.exclusiveIdle(x, name, now)
			}
			if idle {
				if borrow == nil {
					borrow = map[string]bool{}
				}
				borrow[x.ID] = true
			}
		}
	}
	if borrow != nil {
		usedCores, usedMem = c.usage(borrow)
	} else {
		ws.ensureUsage(c)
		usedCores, usedMem = ws.usedCores, ws.usedMem
	}
	if req.Shared && !c.guaranteed() {
		if reason := c.shareHold(req, usedCores); reason != "" {
			return "cores"
		}
	} else if !req.IO {
		limit := cores
		if c.cpuOvercommit > 1 && c.cpuPSI != nil && *c.cpuPSI <= CPUPSILimit &&
			!req.Exclusive && len(req.ExclusiveLocks) == 0 && req.Headroom == 0 && !req.Reserve &&
			!ws.hasGuaranteedLease {
			limit = cores * c.cpuOvercommit
		}
		if usedCores+c.cpuNeed(req) > limit+ws.eps {
			return "cores"
		}
	}
	kind := ""
	claim := c.memClaim(req)
	need := c.memNeed(req)
	var claimCredit, needCredit int64
	if req.WSL {
		claimCredit = min(claim, ws.unleasedWSLMem)
		needCredit = min(need, ws.unleasedWSLMem)
	}
	effUsedMem := usedMem - claimCredit
	effClaim := claim - claimCredit
	effNeed := need - needCredit
	if effUsedMem+claim > mem {
		kind = "mem"
	} else if c.available != nil {
		live := c.hostMemory(req)
		live.growth = ws.warmingGrowth
		if effClaim > live.room() {
			kind = "available"
		}
	}
	if kind != "" && req.ExclusiveMemory {
		return kind
	}
	if kind != "" {
		extraDiscount := max(0, effClaim-effNeed)
		var roomOK bool
		var roomMin int64
		if extraDiscount == 0 {
			if !ws.memRoomDone {
				room, over, ok := c.memRoomFor(0, nil)
				ws.memRoomOK = ok
				ws.memRoomMin = min(room, over)
				ws.memRoomDone = true
			}
			roomOK, roomMin = ws.memRoomOK, ws.memRoomMin
		} else {
			room, over, ok := c.memRoomFor(extraDiscount, nil)
			roomOK, roomMin = ok, min(room, over)
		}
		if !roomOK || effNeed > roomMin {
			return kind
		}
	}
	if needHeadroom := math.Max(ws.maxHeadroom, req.Headroom); needHeadroom != 0 {
		if !ws.claimedDone {
			ws.claimed = c.claimed()
			ws.claimedDone = true
		}
		if ws.claimed+reqCores+needHeadroom > cores+ws.eps {
			return "headroom"
		}
	}
	return ""
}

// grantSize is the cores a MIN:MAX request starts with, at least MIN: up to
// its target, the largest size a fixed request would be admitted at now
// (measured use, CPU overcommit under low pressure), leaving what requests
// waiting for CPU behind it need. Past its target (its fair share), toward
// MAX, while no other project's request waits: only cores free now, less
// grow_margin. Where fixed admission cannot overcommit (no pressure reading,
// high pressure, or a lease that needs its cores guaranteed), only cores
// granted to no one. Without a scope it could never be shrunk: MIN.
func (c *Coordinator) grantSize(req *Lease) float64 {
	low, high := req.Cores, req.MaxCores
	if high <= low || !req.Elastic {
		return low
	}
	ws := c.newWhySnap()
	waiting, waitingNeed := 0.0, 0.0
	for _, x := range c.State.Queue {
		if x == req {
			continue
		}
		if kind := c.whyKindOnlySnap(x, ws); kind == "" || isCPUWait(kind) {
			waiting += c.cpuClaim(x)
			waitingNeed += c.cpuNeed(x)
		}
	}
	room := c.grantedRoom() - waiting
	spare := room // beyond the fair share: cores really free, no overcommit
	if cores := ws.cores; c.cpuLimit(req) > cores {
		ws.ensureUsage(c)
		free := cores + ws.eps - ws.usedCores - waitingNeed
		room = math.Max(room, free+c.cpuLimit(req)-cores)
		spare = math.Max(spare, free)
	}
	target := c.target(req)
	if !req.atMin && !c.otherProjectWaits(req) {
		// As growth does: past its share only into free cores, keeping
		// grow_margin free; preemption gives them back to other projects.
		target = math.Max(target, math.Min(high, math.Floor(spare-c.config.GrowMargin+StepSlack)))
	}
	limit := math.Min(target, room)
	loInt := int64(math.Floor(low)) + 1
	hiInt := int64(math.Floor(limit + StepSlack))
	if hiInt >= loInt {
		if c.fitsAtSizeSnap(req, float64(hiInt), ws) {
			return float64(hiInt)
		}
		if hiInt > loInt && c.fitsAtSizeSnap(req, float64(loInt), ws) {
			l, r := loInt, hiInt-1
			for l < r {
				mid := l + (r-l+1)/2
				if c.fitsAtSizeSnap(req, float64(mid), ws) {
					l = mid
				} else {
					r = mid - 1
				}
			}
			return float64(l)
		}
	}
	return low
}

// otherProjectWaits says whether a request of another project than req's is
// in line: then req starts no larger than its fair share.
func (c *Coordinator) otherProjectWaits(req *Lease) bool {
	mine := c.project(req)
	for _, x := range c.State.Queue {
		if x != req && c.project(x) != mine {
			return true
		}
	}
	return false
}

// fitsAtSize says whether req could start now at size cores (ignoring the line).
func (c *Coordinator) fitsAtSize(req *Lease, size float64) bool {
	return c.fitsAtSizeSnap(req, size, nil)
}

func (c *Coordinator) fitsAtSizeSnap(req *Lease, size float64, ws *whySnap) bool {
	probe := *req
	probe.Cores = size
	if ws != nil {
		return c.whyKindOnlySnap(&probe, ws) == ""
	}
	return c.whyKindOnly(&probe) == ""
}

// -- preemption

type shrink struct {
	x     *Lease
	cores float64
}

// preempt shrinks running elastic leases so req (allowed to start at its
// place in line, short only of CPU) can start, at its target size if
// possible and at least at its MIN or fixed size. Returns whether it fits
// now (a shrink run by the worker counts only once done).
//
//   - Other projects' elastic leases give only while req's project stays
//     within its fair share; a timing run may take them down to their MIN
//     whatever its share, as far as it needs to start with its headroom. The
//     project furthest over its share gives first, then the lease with the
//     largest surplus over its MIN, a core at a time.
//   - Leases of req's own project give (toward MIN) only as far as req needs
//     to reach its MIN or fixed size.
//   - Never below MIN; fixed, IO and timing leases never shrink. Nothing
//     changes unless req then fits. A donor whose scope cannot be resized
//     becomes fixed and the plan is made again without it.
func (c *Coordinator) preempt(req *Lease, allowed func(*admitCache) bool) bool {
	if !c.elasticInvolved(req) {
		return false // nothing to shrink, nobody to tell
	}
	fits := func() bool {
		return c.whyKindOnly(req) == "" && (allowed == nil || allowed(nil))
	}
	if len(c.resizes) > 0 {
		// Shrinks already under way: if they will make room, wait for them.
		var enough bool
		c.withPendingApplied(func() { enough = fits() })
		if enough {
			return false
		}
	}
	for range 4 {
		var steps []shrink
		var ok bool
		c.withPendingApplied(func() { steps, ok = c.plan(req, allowed) })
		if !ok {
			return false
		}
		failed := false
		for _, s := range steps {
			note := fmt.Sprintf("preempted by %s (%s: %s, project %s)", req.ID, req.Agent, req.Label, c.project(req))
			if c.resizeLease(s.x, s.cores, "preempted", note) == resizeFailed {
				failed = true
				continue
			}
			if s.x.ShrinkTold == "" { // once per lease: later resizes are in its file
				s.x.ShrinkTold = req.ID
				c.post("agent-coord", s.x.Agent, fmt.Sprintf(
					"FYI: lease %s (%s) was shrunk to %s cores so %s (%s: %s) can start; it grows back toward "+
						"its MAX when cores free up. Nothing to do: the command reads the current count from "+
						"$COMPUTE_LEASE_FILE.", s.x.ID, s.x.Label, g(s.cores), req.ID, req.Agent, req.Label))
			}
		}
		if !failed {
			break
		}
	}
	return c.whyKindOnly(req) == ""
}

// withPendingApplied runs fn (planning) with leases whose shrink is under
// way counted at its size.
func (c *Coordinator) withPendingApplied(fn func()) {
	saved := map[*Lease]float64{}
	for _, x := range c.State.Leases {
		if p := c.resizes[x.ID]; p != nil && p.kind != "undo" && p.cores < x.Cores {
			saved[x] = x.Cores
			x.Cores = p.cores
		}
	}
	defer func() {
		for x, cores := range saved {
			x.Cores = cores
		}
	}()
	fn()
}

// plan is the shrinks preempt applies, or ok=false if they would not let req
// start even at its MIN or fixed size, or if allowed() (its place in line,
// judged with the shrinks in place) says no.
func (c *Coordinator) plan(req *Lease, allowed func(*admitCache) bool) ([]shrink, bool) {
	mine := c.project(req)
	projects := c.projects()
	shares := c.shares(projects)
	entitled := c.entitled(req, projects)
	held := map[string]float64{}
	for p, e := range projects {
		held[p] = e.held
	}
	low := req.Cores
	target := c.target(req)
	now := c.now()
	donors := []*Lease{}
	for _, x := range c.State.Leases {
		if c.resizableAt(x, now) {
			donors = append(donors, x)
		}
	}
	before := make(map[*Lease]float64, len(donors))
	donorProj := make(map[*Lease]string, len(donors))
	for _, x := range donors {
		before[x] = x.Cores
		donorProj[x] = c.project(x)
	}
	defer func() {
		for x, cores := range before {
			x.Cores = cores
		}
	}()

	var ws *whySnap
	var planCache *admitCache
	invalidate := func() {
		ws = nil
		planCache.invalidate()
	}
	fitsSize := func(size float64) bool {
		if ws == nil {
			ws = c.newWhySnap()
		}
		return c.fitsAtSizeSnap(req, size, ws)
	}
	checkAllowed := func() bool {
		if allowed == nil {
			return true
		}
		if planCache == nil {
			planCache = newAdmitCache()
		}
		return allowed(planCache)
	}
	fits := func(size float64) bool {
		return fitsSize(size) && checkAllowed()
	}

	// Fast-fail 1: if req cannot even fit at low when every eligible donor is
	// shrunk to its MinCores, no core-by-core shrink sequence can satisfy it.
	if len(donors) > 0 && !fitsSize(low) {
		minOwnHeld := held[mine]
		for _, x := range donors {
			if donorProj[x] == mine && x.Cores > x.MinCores {
				minOwnHeld -= x.Cores - x.MinCores
			}
		}
		canOthers := timing(req) || minOwnHeld+low <= entitled+1e-9
		for _, x := range donors {
			if donorProj[x] == mine || canOthers {
				if x.MinCores < x.Cores {
					x.Cores = x.MinCores
				}
			}
		}
		canFitLow := c.fitsAtSize(req, low)
		for _, x := range donors {
			x.Cores = before[x]
		}
		if !canFitLow {
			c.warnedUnfair(req, projects, shares)
			return nil, false
		}
	}

	// canMaxShrinkBailout checks whether shrinking all remaining eligible
	// donors to min still leaves allowed() false under strictly monotonic
	// conditions (no hooks, no priority/depth probes, no overdue holders or
	// overruns, unchanged head projection, unchanged unleased load).
	checkedMaxAllowed := false
	maxShrinkStillDisallowed := func() bool {
		if checkedMaxAllowed || allowed == nil || c.hooks.mayPass != nil || c.config.ReservationDepth >= 2 {
			return false
		}
		checkedMaxAllowed = true
		var head *Lease
		if len(c.State.Queue) > 0 {
			head = c.State.Queue[0]
			for _, q := range c.State.Queue {
				if q == req {
					break
				}
				if q.Priority != "" && !q.Exclusive {
					return false
				}
			}
		}
		if planCache == nil {
			planCache = newAdmitCache()
		}
		sBefore := planCache.snapshot(c)
		if len(sBefore.overdueHolders) > 0 {
			return false
		}
		if head != nil {
			for _, x := range c.State.Leases {
				if x.BackfillHead == head.ID && c.leaseEnd(x) <= now {
					return false
				}
			}
		}
		minOwnHeld := held[mine]
		for _, x := range donors {
			if donorProj[x] == mine && x.Cores > x.MinCores {
				minOwnHeld -= x.Cores - x.MinCores
			}
		}
		canOthers := timing(req) || minOwnHeld+low <= entitled+1e-9
		savedCur := make([]float64, len(donors))
		anyShrunk := false
		for i, x := range donors {
			savedCur[i] = x.Cores
			if (donorProj[x] == mine || canOthers) && x.MinCores < x.Cores {
				x.Cores = x.MinCores
				anyShrunk = true
			}
		}
		if !anyShrunk {
			return true
		}
		var savedProjStart *float64
		var savedProjEnding []string
		if head != nil {
			savedProjStart = head.ProjectedStart
			savedProjEnding = head.ProjectedEnding
		}
		savedReason, savedHead, savedShort := req.BackfillReason, req.BackfillHead, req.ShortPass
		planCache.invalidate()
		maxOK := allowed(planCache)
		sMax := planCache.snapshot(c)
		headProjUnchanged := head == nil ||
			(savedProjStart == nil && head.ProjectedStart == nil) ||
			(savedProjStart != nil && head.ProjectedStart != nil && *savedProjStart == *head.ProjectedStart)
		// Always restore state before deciding.
		for i, x := range donors {
			x.Cores = savedCur[i]
		}
		if head != nil {
			head.ProjectedStart = savedProjStart
			head.ProjectedEnding = savedProjEnding
		}
		req.BackfillReason, req.BackfillHead, req.ShortPass = savedReason, savedHead, savedShort
		planCache.invalidate()
		return !maxOK && headProjUnchanged && sMax.outside <= sBefore.outside+1e-9
	}

	surplus := func(x *Lease) float64 { return x.Cores - x.MinCores }
	over := func(x *Lease) float64 { p := donorProj[x]; return held[p] - shares[p] }
	factor := c.fairFactors(projects)
	// Equally far over their shares: the project that used more lately
	// (lower fair-share factor) gives first, then the larger surplus.
	givesFirst := func(y, x *Lease) bool {
		if over(y) != over(x) {
			return over(y) > over(x)
		}
		if fy, fx := factor[donorProj[y]], factor[donorProj[x]]; fy != fx {
			return fy < fx
		}
		return surplus(y) > surplus(x)
	}
	for {
		targetFitsSize := fitsSize(target)
		if targetFitsSize {
			if checkAllowed() {
				break
			}
			// fitsSize(target) is already true, yet allowed() said no: test once
			// whether even shrinking all remaining eligible donors to min helps.
			if maxShrinkStillDisallowed() {
				c.warnedUnfair(req, projects, shares)
				return nil, false
			}
		}
		var others, own []*Lease
		for _, x := range donors {
			if surplus(x) <= 1e-9 {
				continue
			}
			if donorProj[x] != mine {
				others = append(others, x)
			} else {
				own = append(own, x)
			}
		}
		var x *Lease
		switch {
		case len(others) > 0 && (timing(req) || held[mine]+target <= entitled+1e-9):
			// A timing run may take other projects' elastic cores down to
			// their MIN, whatever its share; others only up to theirs.
			for _, y := range others {
				if x == nil || givesFirst(y, x) {
					x = y
				}
			}
		case len(own) > 0 && (target == low || !fits(low)):
			for _, y := range own {
				if x == nil || surplus(y) > surplus(x) {
					x = y
				}
			}
		case target > low:
			target = math.Max(low, target-1)
			continue
		}
		if x == nil {
			break
		}
		step := math.Min(1, surplus(x))
		x.Cores -= step
		held[donorProj[x]] -= step
		invalidate()
	}
	if !fits(low) {
		c.warnedUnfair(req, projects, shares)
		return nil, false
	}
	steps := []shrink{}
	for _, x := range donors {
		if x.Cores != before[x] {
			steps = append(steps, shrink{x, x.Cores})
		}
	}
	return steps, true
}

// topUp: before a MIN:MAX request starts, if it would start below its
// target (its fair share, up to MAX), shrink other projects' elastic leases
// for it as a waiting request would. So asking MIN:MAX never gets a project
// less than asking a fixed size.
func (c *Coordinator) topUp(req *Lease) bool {
	if req.MaxCores == 0 || !req.Elastic || c.grantSize(req) >= c.target(req) {
		return false
	}
	before := map[*Lease]float64{}
	for _, x := range c.State.Leases {
		before[x] = x.Cores
	}
	c.preempt(req, nil)
	for _, x := range c.State.Leases {
		if x.Cores != before[x] {
			return true
		}
	}
	return false
}

// cpuWaiters says whether a request waits for CPU (cores or headroom), or
// fits but waits its turn behind one.
func (c *Coordinator) cpuWaiters() bool {
	if len(c.State.Queue) == 0 {
		return false
	}
	ws := c.newWhySnap()
	for _, x := range c.State.Queue {
		if kind := c.whyKindOnlySnap(x, ws); kind == "" || isCPUWait(kind) {
			return true
		}
	}
	return false
}

// -- evening out, idle shrink and growth (every tick)

type idleMark struct{ since, peak float64 }

type evenDonor struct {
	lease  *Lease
	proj   string
	factor float64
	spare  float64
	taken  float64
	active bool
}

type evenOrder struct {
	lease  *Lease
	proj   string
	ratio  float64
	factor float64
}

// evenOut moves cores toward fair shares between running elastic leases: a
// busy lease of a project under its share takes, a core at a time, from
// elastic leases of projects over theirs (furthest over first), never below
// their share or MIN. The donors' scopes are capped first; the taker grows
// only by what they gave, so grants never add up to more. Leases resized
// within resize_interval are left alone.
func (c *Coordinator) evenOut(elastic []*Lease, warming map[*Lease]bool, now float64) bool {
	projects := c.projects()
	if len(projects) < 2 {
		return false
	}
	shares := c.shares(projects)
	held := make(map[string]float64, len(projects))
	for p, e := range projects {
		held[p] = e.held
	}
	factor := c.fairFactors(projects)
	order := make([]evenOrder, len(elastic))
	donors := make([]evenDonor, 0, len(elastic))
	for i, d := range elastic {
		p := c.project(d)
		f := factor[p]
		order[i] = evenOrder{lease: d, proj: p, ratio: held[p] / c.weight(p), factor: f}
		if spare := d.Cores - d.MinCores; spare >= 1-1e-9 && c.resizableAt(d, now) && c.settled(d, now) {
			donors = append(donors, evenDonor{
				lease:  d,
				proj:   p,
				factor: f,
				spare:  spare,
				active: true,
			})
		}
	}
	if len(donors) == 0 {
		return false
	}
	sort.SliceStable(order, func(i, j int) bool {
		if order[i].ratio != order[j].ratio {
			return order[i].ratio < order[j].ratio
		}
		return order[i].factor > order[j].factor // the one that used less lately first
	})
	changed := false
	for _, item := range order {
		x, mine := item.lease, item.proj
		own, measured := c.rawCores[x.ID]
		if !c.resizableAt(x, now) || warming[x] || !measured || own < c.config.GrowDemand*x.Cores ||
			x.Cores >= x.MaxCores || !c.settled(x, now) {
			continue
		}
		want := math.Floor(math.Min(x.MaxCores-x.Cores, shares[mine]-held[mine]) + 1e-9)
		if want < 1 {
			continue
		}
		total := 0.0
		for total < want {
			best := -1
			var bestOver, bestFactor, bestSpare float64
			for i := range donors {
				d := &donors[i]
				if !d.active || d.proj == mine {
					continue
				}
				remSpare := d.spare - d.taken
				if remSpare < 1-1e-9 {
					continue
				}
				overD := held[d.proj] - shares[d.proj]
				if overD < 1-1e-9 {
					continue
				}
				if best < 0 || overD > bestOver ||
					(overD == bestOver && (d.factor < bestFactor || (d.factor == bestFactor && remSpare > bestSpare))) {
					best = i
					bestOver = overD
					bestFactor = d.factor
					bestSpare = remSpare
				}
			}
			if best < 0 {
				break
			}
			donors[best].taken++
			total++
			held[donors[best].proj]--
		}
		if total == 0 {
			continue
		}
		gain := 0.0
		anyDeactivated := false
		for i := range donors {
			n := donors[i].taken
			if n == 0 {
				continue
			}
			donors[i].taken = 0
			y := donors[i].lease
			switch c.resizeLease(y, y.Cores-n, "preempted", fmt.Sprintf("rebalanced: fair share for project %s (lease %s)", mine, x.ID)) {
			case resizeDone:
				gain += n
			case resizeFailed:
				held[donors[i].proj] += n
			}
			changed = true
			donors[i].spare = y.Cores - y.MinCores
			donors[i].active = donors[i].spare >= 1-1e-9 && c.resizableAt(y, now) && c.settled(y, now)
			if !donors[i].active {
				anyDeactivated = true
			}
		}
		// A shrink still under way (worker) frees its cores later; the taker
		// then gets them through growth, up to its share.
		if gain > 0 {
			if c.resizeLease(x, x.Cores+gain, "grew", "grew: fair share for project "+mine) == resizeDone {
				held[mine] += gain
			}
			changed = true
			for i := range donors {
				if donors[i].lease == x {
					donors[i].spare = x.Cores - x.MinCores
					donors[i].active = donors[i].spare >= 1-1e-9 && c.resizableAt(x, now) && c.settled(x, now)
					if !donors[i].active {
						anyDeactivated = true
					}
					break
				}
			}
		}
		if anyDeactivated {
			kept := donors[:0]
			for _, d := range donors {
				if d.active {
					kept = append(kept, d)
				}
			}
			donors = kept
			if len(donors) == 0 {
				break
			}
		}
	}
	return changed
}

// rebalance offers idle elastic leases down, evens out fair shares, and
// grows busy ones toward MAX when nothing waits for cores.
func (c *Coordinator) rebalance() bool {
	cfg := c.config
	now := c.now()
	elastic := []*Lease{}
	live := map[string]bool{}
	for _, x := range c.State.Leases {
		if x.Elastic {
			elastic = append(elastic, x)
			live[x.ID] = true
		}
	}
	for id := range c.idle {
		if !live[id] {
			delete(c.idle, id)
		}
	}
	if len(elastic) == 0 {
		return false
	}
	changed := false
	warming := map[*Lease]bool{}
	for _, x := range c.State.Leases {
		if !x.Running && now-granted(x, now) < cfg.ResizeWarmup {
			warming[x] = true
		}
	}
	for _, x := range elastic {
		own, measured := c.rawCores[x.ID]
		if warming[x] || !measured || own >= cfg.IdleFraction*x.Cores || !c.resizable(x) {
			delete(c.idle, x.ID)
			continue
		}
		mark, ok := c.idle[x.ID]
		if !ok {
			mark = idleMark{now, own}
		}
		mark.peak = math.Max(mark.peak, own)
		c.idle[x.ID] = mark
		target := math.Max(x.MinCores, math.Ceil(mark.peak/cfg.IdleTargetUse))
		if now-mark.since >= cfg.IdleAfter && c.settled(x, now) && target < x.Cores {
			c.resizeLease(x, target, "idle", fmt.Sprintf("idle shrink: used at most %.1f of %s cores for %.0f min",
				mark.peak, g(x.Cores), (now-mark.since)/60))
			changed = true
		}
	}
	if c.evenOut(elastic, warming, now) {
		changed = true
	}
	if c.cpuWaiters() {
		return changed
	}
	cores, _ := c.capacity()
	used, _ := c.usage(nil)
	// Both what is measured free and what is not granted to anyone, so
	// grants never add up to more than the machine.
	spare := math.Min(cores-used, c.grantedRoom())
	projects := c.projects()
	shares := c.shares(projects)
	order := append([]*Lease{}, elastic...)
	sort.SliceStable(order, func(i, j int) bool {
		return order[i].Cores-order[i].MinCores < order[j].Cores-order[j].MinCores
	})
	for _, x := range order {
		own, measured := c.rawCores[x.ID]
		if !c.resizable(x) || warming[x] || !measured || own < cfg.GrowDemand*x.Cores ||
			x.Cores >= x.MaxCores || !c.settled(x, now) {
			continue
		}
		mine := c.project(x)
		// Up to its project's share, every free core; beyond it, keep
		// grow_margin free (so a newcomer starts without preempting).
		below := 0.0
		if len(projects) > 1 {
			below = math.Max(0, shares[mine]-projects[mine].held)
		}
		room := math.Max(math.Min(spare, below), spare-cfg.GrowMargin)
		step := math.Floor(math.Min(x.MaxCores-x.Cores, room) + StepSlack)
		if step >= 1 && c.resizeLease(x, x.Cores+step, "grew", fmt.Sprintf(
			"grew: using %.1f of %s cores and cores are free", own, g(x.Cores))) != resizeFailed {
			spare -= step
			projects[mine].held += step
			changed = true
		}
	}
	return changed
}

// -- resizing scopes

type resizeResult int

const (
	resizeFailed  resizeResult = iota // x keeps its size
	resizeDone                        // the new size counts
	resizePending                     // on the worker: a shrink counts once done
)

// resizeEntry is a resize under way on the worker: the size it counts at
// when done (for a growth, already counted: the size to go back to if it
// fails, kind "undo").
type resizeEntry struct {
	cores      float64
	kind, note string
}

type resizeJob struct {
	id, scope string
	cores     float64
	entry     *resizeEntry // only this entry is ever cleared by the job
}

// scopeFor is the systemd scope a run client puts lease x's command in: the
// service resizes only that name.
func scopeFor(x *Lease) string { return fmt.Sprintf("%s%s-%d.scope", ScopePrefix, x.ID, x.PID) }

// resizeLease sets elastic lease x to cores, capping its scope before a
// smaller size counts. With resizeAsync (the service) the call runs on the
// worker, never under the lock: a shrink then counts once it is done; a
// growth counts at once and is undone if it fails.
func (c *Coordinator) resizeLease(x *Lease, cores float64, kind, note string) resizeResult {
	if x.Scope == "" || x.Scope != scopeFor(x) {
		c.fix(x, "its scope name is not one the service made")
		return resizeFailed
	}
	if !c.resizeAsync {
		if c.resized(x, cores, kind, note, c.callResize(x.Scope, cores)) {
			return resizeDone
		}
		return resizeFailed
	}
	entry := &resizeEntry{cores, kind, note}
	if cores > x.Cores { // count a growth at once (conservative)
		entry = &resizeEntry{x.Cores, "undo", ""}
		c.applySize(x, cores, kind, note)
	}
	c.resizes[x.ID] = entry
	c.resizeJobs = append(c.resizeJobs, resizeJob{x.ID, x.Scope, cores, entry})
	c.stateGen++
	select {
	case c.resizeWake <- struct{}{}:
	default:
	}
	return resizePending
}

// callResize runs the resize hook; a panic is a failure like any other.
func (c *Coordinator) callResize(scope string, cores float64) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			c.stderr("agent-coord: resize %s: %v", scope, r)
			ok = false
		}
	}()
	return c.resize(scope, cores)
}

func (c *Coordinator) applySize(x *Lease, cores float64, kind, note string) {
	old := x.Cores
	x.Cores = cores
	x.ResizedAt = ptr(c.now())
	x.ResizeKind, x.ResizeNote = kind, note
	delete(c.idle, x.ID)
	c.stateGen++
	c.log("resized", x, map[string]any{"kind": kind, "reason": note, "from": old})
}

// resized applies a resize call's result: the new size counts, or the
// failure is retried after ResizeBackoff (doubling) and the lease fixed only
// after ResizeAttempts failures in a row.
func (c *Coordinator) resized(x *Lease, cores float64, kind, note string, ok bool) bool {
	if ok {
		x.ResizeFailures, x.ResizeRetryAt = 0, 0
		if kind != "undo" {
			c.applySize(x, cores, kind, note)
		} else {
			c.stateGen++
		}
		return true
	}
	x.ResizeFailures++
	c.stateGen++
	if x.ResizeFailures >= ResizeAttempts {
		c.fix(x, fmt.Sprintf("its scope could not be resized (%d attempts)", x.ResizeFailures))
		return false
	}
	wait := ResizeBackoff * math.Pow(2, float64(x.ResizeFailures-1))
	x.ResizeRetryAt = c.now() + wait
	c.log("resized", x, map[string]any{"kind": "retry", "from": x.Cores,
		"reason": fmt.Sprintf("resize to %s cores failed; retried after %s s", g(cores), g(wait))})
	return false
}

// fix makes x a fixed lease at its current size, and tells its holder.
func (c *Coordinator) fix(x *Lease, why string) {
	x.Elastic = false
	x.ResizeKind = "fixed"
	x.ResizeNote = fmt.Sprintf("%s; fixed at %s cores", why, g(x.Cores))
	delete(c.idle, x.ID)
	c.stateGen++
	c.log("resized", x, map[string]any{"kind": "fixed", "reason": x.ResizeNote, "from": x.Cores})
	c.post("agent-coord", x.Agent, fmt.Sprintf("lease %s (%s) can no longer be resized (%s); it keeps %s cores until it ends.",
		x.ID, x.Label, why, g(x.Cores)))
}

// nextResizeJob takes the oldest queued resize, if any.
func (c *Coordinator) nextResizeJob() (resizeJob, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.resizeJobs) == 0 {
		return resizeJob{}, false
	}
	job := c.resizeJobs[0]
	c.resizeJobs[0] = resizeJob{}
	c.resizeJobs = c.resizeJobs[1:]
	if len(c.resizeJobs) == 0 {
		c.resizeJobs = nil
	}
	return job, true
}

type resizeOutcome struct {
	job resizeJob
	ok  bool
}

const resizeWorkers = 8

// applyResizeOutcomeLocked applies one completed resize under c.mu.Lock().
// Only the pending entry this job was queued with is taken; a newer one stays.
func (c *Coordinator) applyResizeOutcomeLocked(job resizeJob, ok bool) {
	var pending *resizeEntry
	if c.resizes[job.id] == job.entry {
		pending = job.entry
		delete(c.resizes, job.id)
	}
	if pending != nil {
		for _, x := range c.State.Leases {
			if x.ID != job.id || x.Scope != job.scope {
				continue
			}
			if pending.kind == "undo" && !ok { // a growth, counted already: take it back
				x.Cores = pending.cores
				x.ResizeKind, x.ResizeNote = "retry", "growth could not be applied"
				delete(c.idle, x.ID)
				c.resized(x, job.cores, pending.kind, pending.note, false)
				continue
			}
			c.resized(x, pending.cores, pending.kind, pending.note, ok)
		}
	}
}

// applyResizeOutcomes applies a batch of completed resize outcomes under a
// single lock acquisition and coalesces prune()+admit()+save(). A panic
// anywhere is logged and any remaining pending entries in the batch are
// cleared so the pool keeps running.
func (c *Coordinator) applyResizeOutcomes(outcomes []resizeOutcome) {
	defer func() {
		if r := recover(); r != nil {
			c.stderr("agent-coord: resize apply failed: %v", r)
			c.mu.Lock()
			for _, o := range outcomes {
				if c.resizes[o.job.id] == o.job.entry {
					delete(c.resizes, o.job.id)
				}
			}
			c.mu.Unlock()
		}
	}()
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.save()
	for _, o := range outcomes {
		c.applyResizeOutcomeLocked(o.job, o.ok)
	}
	if c.prune() {
		c.stateGen++
	}
	if c.admit() {
		c.stateGen++
	}
	c.recordAdmitState()
}

// resizeJob is one queued resize: the systemctl call without the lock, then
// its result applied (and the line re-admitted) with it. Only the pending
// entry this job was queued with is taken; a newer one stays.
func (c *Coordinator) resizeJob(job resizeJob) {
	ok := c.callResize(job.scope, job.cores)
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.save()
	c.applyResizeOutcomeLocked(job, ok)
	if c.prune() {
		c.stateGen++
	}
	if c.admit() {
		c.stateGen++
	}
	c.recordAdmitState()
}

// runResizer is the service's resize worker pool: queued resize calls run
// outside the lock across up to resizeWorkers goroutines (c.resizes[id]
// guarantees at most one in-flight resize per lease), coalescing
// prune()+admit()+save() across ready completions until done is closed.
func (c *Coordinator) runResizer(done <-chan struct{}) {
	work := make(chan resizeJob)
	results := make(chan resizeOutcome, resizeWorkers)
	var wg sync.WaitGroup
	for range resizeWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range work {
				results <- resizeOutcome{job: job, ok: c.callResize(job.scope, job.cores)}
			}
		}()
	}

	inFlight := 0
	drain := func(first *resizeOutcome) {
		var batch []resizeOutcome
		if first != nil {
			batch = make([]resizeOutcome, 1, resizeWorkers)
			batch[0] = *first
			inFlight--
		}
		for {
			select {
			case r := <-results:
				batch = append(batch, r)
				inFlight--
			default:
				if len(batch) > 0 {
					c.applyResizeOutcomes(batch)
				}
				return
			}
		}
	}
	finish := func() {
		close(work)
		wg.Wait()
		drain(nil)
	}
	dispatch := func() bool {
		for inFlight < resizeWorkers {
			select {
			case <-done:
				return false
			default:
			}
			job, ok := c.nextResizeJob()
			if !ok {
				return true
			}
			work <- job
			inFlight++
		}
		return true
	}

	for {
		if !dispatch() {
			finish()
			return
		}
		if inFlight == 0 {
			select {
			case <-done:
				finish()
				return
			case <-c.resizeWake:
			}
			continue
		}
		select {
		case <-done:
			finish()
			return
		case r := <-results:
			drain(&r)
		case <-c.resizeWake:
		}
	}
}
