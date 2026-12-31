package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

type reply = map[string]any

func errorReply(format string, args ...any) reply {
	return reply{"error": fmt.Sprintf(format, args...)}
}

// isReadOnlyOp reports whether op changes nothing that must survive a crash:
// its state writes (reasons, projections, prunes) may wait for the next
// coalesced flush.
func isReadOnlyOp(op string) bool {
	switch op {
	case "poll", "status", "ping", "check", "why", "agents", "usage", "size":
		return true
	}
	return false
}

// Handle answers one request. In the service, a request that changed what
// must survive a crash (a mutating op, or a grant not yet written) replies
// only once the state is on disk.
func (c *Coordinator) Handle(req map[string]any) reply {
	return c.HandleContext(context.Background(), req)
}

// prewarmMounts probes multiple mounts concurrently outside c.mu so stale
// or hung mounts do not serialize or block unrelated requests under the lock.
func (c *Coordinator) prewarmMounts(mounts []string) {
	if len(mounts) == 0 {
		return
	}
	if len(mounts) == 1 {
		c.diskFree(mounts[0])
		return
	}
	var wg sync.WaitGroup
	for _, m := range mounts {
		wg.Add(1)
		go func(mount string) {
			defer wg.Done()
			c.diskFree(mount)
		}(m)
	}
	wg.Wait()
}

func (c *Coordinator) prewarmDiskProbes(req map[string]any) {
	if c.mountOfTimedOut == nil && c.diskProbeTimedOut == nil {
		return
	}
	op, _ := req["op"].(string)
	switch op {
	case "acquire":
		diskMap := sizeMap(req["disk"])
		if len(diskMap) == 0 {
			return
		}
		paths := sortedKeys(diskMap)
		seen := map[string]bool{}
		var mounts []string
		if len(paths) == 1 {
			if m := c.mountOf(paths[0]); m != "" {
				mounts = []string{m}
			}
		} else {
			resolved := make([]string, len(paths))
			var wg sync.WaitGroup
			for i, p := range paths {
				wg.Add(1)
				go func(idx int, path string) {
					defer wg.Done()
					resolved[idx] = c.mountOf(path)
				}(i, p)
			}
			wg.Wait()
			for _, m := range resolved {
				if m != "" && !seen[m] {
					seen[m] = true
					mounts = append(mounts, m)
				}
			}
		}
		if c.diskProbeTimedOut != nil {
			c.prewarmMounts(mounts)
		}
	case "check":
		if c.diskProbeTimedOut == nil {
			return
		}
		diskMap := sizeMap(req["disk"])
		if len(diskMap) > 0 {
			c.prewarmMounts(sortedKeys(diskMap))
		}
	case "status", "why", "release":
		if c.diskProbeTimedOut == nil {
			return
		}
		c.mu.Lock()
		seen := map[string]bool{}
		if op == "status" {
			for _, x := range c.State.Leases {
				for m := range x.Disk {
					seen[m] = true
				}
			}
		}
		if op == "status" || op == "why" || op == "release" {
			for _, x := range c.State.Queue {
				for m := range x.Disk {
					seen[m] = true
				}
			}
		}
		c.mu.Unlock()
		if len(seen) > 0 {
			c.prewarmMounts(sortedKeys(seen))
		}
	}
}

// HandleContext is Handle with a cancellation context for long-poll waits
// (cancelled immediately when the client disconnects).
func (c *Coordinator) HandleContext(ctx context.Context, req map[string]any) reply {
	c.prewarmDiskProbes(req)
	out, staged := c.handle(req)
	if wait := numOr(req, "wait", 0); wait > 0 && req["op"] == "poll" && c.coalesce && out["state"] == "waiting" {
		if c.awaitChangeCtx(ctx, getStr(req, "id", ""), math.Min(wait, MaxPollWait)) {
			out, staged = c.handle(req)
		}
		out["long_poll"] = true // the client need not sleep before it asks again
	}
	if staged != 0 {
		c.writer.flushBatch(staged, c.writeState, c.writeSideBatchTracked)
	}
	if c.slotsToClean.Load() {
		c.cleanDiskSlots()
	}
	return out
}

// MaxPollWait is how long a poll may wait for its request to start: less
// than the client's socket timeout.
const MaxPollWait = 20.0

// awaitChangeCtx waits up to seconds for queued request id to start or go
// away, or for ctx to cancel; false when cancelled or the service is stopping.
func (c *Coordinator) awaitChangeCtx(ctx context.Context, id string, seconds float64) bool {
	if ctx.Err() != nil {
		return false
	}
	c.mu.Lock()
	queued := false
	for _, x := range c.State.Queue {
		if x.ID == id {
			queued = true
			break
		}
	}
	if !queued {
		c.mu.Unlock()
		return true
	}
	woken := c.waking[id]
	if woken == nil {
		woken = make(chan struct{})
		c.waking[id] = woken
	}
	stopping := c.stopping
	c.mu.Unlock()
	timer := time.NewTimer(time.Duration(seconds * float64(time.Second)))
	defer timer.Stop()
	select {
	case <-woken:
	case <-timer.C:
	case <-stopping:
		return false
	case <-ctx.Done():
		return false
	}
	return true
}

// wake answers the polls waiting for request id (caller holds c.mu).
func (c *Coordinator) wake(id string) {
	if woken := c.waking[id]; woken != nil {
		close(woken)
		delete(c.waking, id)
	}
}

// handle answers under the lock, and stages the state when the reply must
// wait for it to be written.
func (c *Coordinator) handle(req map[string]any) (out reply, staged int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			if bad, ok := r.(badRequest); ok {
				out = reply{"error": bad.Error()}
				return
			}
			panic(r)
		}
	}()
	op := getStr(req, "op", "None")
	isPeekInbox := op == "inbox" && (truthy(req["peek"]) || truthy(req["everyone"]))
	agent := "unknown"
	if truthy(req["agent"]) {
		agent = valueText(req["agent"])
		if !isPeekInbox {
			cwd := ""
			if truthy(req["cwd"]) {
				cwd = valueText(req["cwd"])
			}
			c.seen(agent, cwd)
		}
	}
	var handler func(map[string]any, string) reply
	switch op {
	case "acquire":
		handler = c.opAcquire
	case "watch":
		handler = c.opWatch
	case "poll":
		handler = c.opPoll
	case "phase":
		handler = c.opPhase
	case "release":
		handler = c.opRelease
	case "demote":
		handler = c.opDemote
	case "notice":
		handler = c.opNotice
	case "check":
		handler = c.opCheck
	case "lock":
		handler = c.opLock
	case "unlock":
		handler = c.opUnlock
	case "send":
		handler = c.opSend
	case "inbox":
		handler = c.opInbox
	case "ping":
		handler = c.opPing
	case "agents":
		handler = c.opAgents
	case "status":
		handler = c.opStatus
	case "ports":
		handler = c.opPorts
	case "session":
		handler = c.opSession
	case "why":
		handler = c.opWhy
	case "disk_pool":
		handler = c.opDiskPool
	case "usage":
		handler = c.opUsage
	case "size":
		handler = c.opSize
	default:
		return errorReply("unknown op %s", quoteText(op)), 0
	}
	warning := ""
	if contains(sessionOps, op) && !(op == "release" && c.ownRunRelease(req)) && !isPeekInbox {
		var refuse string
		if refuse, warning = c.checkSession(agent, req); refuse != "" {
			return errorReply("%s", refuse), 0
		}
	}
	pruneChanged := false
	prePrune := op == "poll" || op == "status" || op == "phase" || op == "lock" || op == "unlock"
	skipPrune := op == "ping" || op == "agents" || op == "inbox" || op == "size" || op == "why" || op == "usage"
	if prePrune {
		// Lock/poll/status ops act on what still holds: a lapsed TTL or dead holder first.
		pruneChanged = c.prune()
	}
	out = handler(req, agent)
	if _, has := out["warning"]; warning != "" && !has && out["error"] == nil {
		out["warning"] = warning
	}
	if (!prePrune && !skipPrune) || op == "lock" {
		pruneChanged = c.prune() || pruneChanged
	}
	readOnly := (isReadOnlyOp(op) && !(op == "poll" && (truthy(req["scope_ready"]) || truthy(req["job_pid"])))) || isPeekInbox
	if !readOnly {
		c.stateGen++
		if c.admit() {
			c.stateGen++
		}
		c.recordAdmitState()
		c.save()
		c.syncExitWatches()
	} else {
		now := c.now()
		if pruneChanged || !c.admitStateFresh(now) {
			if c.admit() {
				c.stateGen++
			}
			c.recordAdmitState()
			c.save()
			if pruneChanged {
				c.syncExitWatches()
			}
		} else if c.side.agentsAt.IsZero() {
			c.save()
		}
	}
	if c.coalesce && (!readOnly || c.mustFlush) {
		staged = c.stage()
	}
	return out, staged
}

func validExpect(v any) bool {
	f, ok := num(v)
	if _, isBool := v.(bool); isBool {
		return false
	}
	return ok && !math.IsInf(f, 0) && !math.IsNaN(f) && f > 0
}

func knownPriority(p string) bool { return contains(Priorities, p) }

func (c *Coordinator) opAcquire(req map[string]any, agent string) reply {
	if bad := c.validateExclusiveMemory(req); bad != "" {
		return errorReply("%s", bad)
	}
	if truthy(req["io"]) {
		withDefaults := map[string]any{"cores": 1.0, "mem": float64(IODefaultMem)}
		for k, v := range req {
			withDefaults[k] = v
		}
		req = withDefaults
	}
	for _, key := range []string{"cores", "mem", "pid", "label"} {
		if _, ok := req[key]; !ok {
			return errorReply("missing %s", key)
		}
	}
	cores, mem := mustFloat(req, "cores"), mustFloat(req, "mem")
	if cores <= 0 || mem < 0 {
		return errorReply("cores must be positive and mem not negative")
	}
	_, ranged, err := maxCores(req, cores)
	if err != "" {
		return errorReply("%s", err)
	}
	if ranged && (truthy(req["exclusive"]) || truthy(req["exclusive_locks"]) || truthy(req["headroom"]) ||
		truthy(req["io"]) || truthy(req["running"]) || truthy(req["reserve"]) || truthy(req["from_reservation"])) {
		// A reservation's capacity is fixed: a range started in it could not
		// grow without taking from others, nor give back what it took.
		return errorReply("MIN:MAX cores are for ordinary run leases; timing runs (--exclusive, " +
			"--exclusive-lock, --headroom), --io, --reserve, --from-reservation and hold take a fixed --cores")
	}
	scoped := strList(req["exclusive_locks"])
	if len(scoped) > 0 && truthy(req["exclusive"]) {
		return errorReply("--exclusive already excludes everything; drop --exclusive-lock")
	}
	if truthy(req["headroom"]) && getFloat(req, "headroom", 0) < 0 {
		return errorReply("headroom must not be negative")
	}
	expect, hasExpect := req["expect"]
	hasExpect = hasExpect && expect != nil
	if truthy(req["priority"]) && !knownPriority(valueText(req["priority"])) {
		return errorReply("unknown priority %s (known: %s)", quoteText(valueText(req["priority"])), strings.Join(Priorities, ", "))
	}
	if truthy(req["reserve"]) && truthy(req["io"]) {
		return errorReply("--reserve counts cores in full; drop --io")
	}
	if truthy(req["reserve"]) && !hasExpect {
		return errorReply("--reserve needs --expect (reserved leases never learn a run time)")
	}
	estimate, source, bad := c.resolveLeaseExpect(req, agent, valueText(req["label"]))
	if bad != "" {
		return errorReply("%s", bad)
	}
	if hasExpect && truthy(req["exclusive"]) && !truthy(req["running"]) && estimate > ExclusiveMaxExpect {
		return errorReply("--exclusive stops all other work, so it is for runs under %.0f min; for a long timing run "+
			"use --exclusive-lock NAME (e.g. gpu) with --headroom N", ExclusiveMaxExpect/60)
	}
	if truthy(req["peak"]) {
		p, ok := num(req["peak"])
		if !ok || p < 0 || p > mem {
			return errorReply("--peak must be a size no larger than --mem")
		}
	}
	label := valueText(req["label"])
	disk := map[string]int64{}
	for path, size := range sizeMap(req["disk"]) {
		mount := c.mountOf(path)
		if mount == "" {
			if c.mountOfTimedOut != nil && c.mountOfTimedOut(path) {
				return errorReply("--disk %s: path probe timed out after %s (slow I/O or a hung mount?)", path, MountTimeout)
			}
			return errorReply("--disk %s: the path does not respond (a hung mount?)", path)
		}
		disk[mount] += size
	}
	var diskSlotSize int64
	if truthy(req["disk_slot_size"]) {
		if v, ok := num(req["disk_slot_size"]); ok && v > 0 {
			diskSlotSize = int64(v)
		} else {
			return errorReply("--disk-slot size must be positive")
		}
	}
	diskSlotReq := ""
	if truthy(req["disk_slot_req"]) {
		diskSlotReq = strings.TrimSpace(valueText(req["disk_slot_req"]))
	}
	if diskSlotSize > 0 || diskSlotReq != "" {
		if bad := c.validateDiskSlotRequest(diskSlotSize, diskSlotReq); bad != "" {
			return errorReply("%s", bad)
		}
	}
	now := c.now()
	lease := &Lease{
		ID: fmt.Sprintf("L%d", c.State.Next), Agent: agent, PID: int(mustFloat(req, "pid")),
		Cores: cores, Mem: int64(mem), Label: label, Exclusive: truthy(req["exclusive"]),
		Asked: now, Cwd: getStr(req, "cwd", ""), Locks: c.requestLocks(req, scoped, label),
		Expect: estimate, ExpectSource: source, Disk: disk,
		DiskSlotKeep: truthy(req["disk_slot_keep"]),
	}
	lease.PIDStart = c.pidStart(lease.PID)
	// Only set when used, so the state stays readable by older versions.
	if len(scoped) > 0 {
		lease.ExclusiveLocks = scoped
	}
	lease.IO = truthy(req["io"])
	lease.ExclusiveMemory = truthy(req["exclusive_memory"])
	lease.Reserve = truthy(req["reserve"])
	lease.WSL = truthy(req["wsl"])
	running := truthy(req["running"])
	if truthy(req["resizable"]) && !running {
		// The client runs the command in a scope of this name; the service
		// resizes only scopes it named, by that exact name.
		lease.Scope = scopeFor(lease)
	}
	if bad := c.applyLeaseCommonOpts(lease, req, !running, true); bad != "" {
		return errorReply("%s", bad)
	}
	if truthy(req["scoped"]) && !running {
		// The client runs the command in a scope in this slice (Linux).
		lease.Slice, lease.CPUWeight = projectSlice(c.project(lease)), "100"
		if truthy(req["idle"]) {
			lease.CPUWeight = "idle"
		}
	}
	lease.PrivateTmp = truthy(req["private_tmp"]) && !running
	lease.ShareCapable = truthy(req["share_capable"])
	lease.Shared = c.shareable(lease)
	if isInt(req["attempt"]) && !running {
		v, _ := num(req["attempt"])
		lease.Attempt = max(0, int(v))
	}
	for _, key := range []string{"pidfile", "unit", "run_unit"} {
		if truthy(req[key]) {
			v := valueText(req[key])
			switch key {
			case "pidfile":
				lease.Pidfile = v
			case "unit":
				lease.Unit = v
			default:
				lease.RunUnit = v
			}
		}
	}
	if running && lease.Pidfile == "" && lease.Unit == "" && lease.PID <= 1 {
		return errorReply("hold needs the job's own PID, not %d", lease.PID)
	}
	if (lease.Pidfile != "" || lease.Unit != "") && !running {
		return errorReply("PID files and units require an existing hold")
	}
	wanted, bad := portsWanted(req)
	if bad != "" {
		return errorReply("%s", bad)
	}
	// Probe ports BEFORE mutating any state (RunUnit resume, c.State.Next,
	// c.State.Ports, Queue/Leases) because findPorts unlocks c.mu while running
	// TCP bind probes. Re-verify all preconditions under c.mu afterward.
	var portBase int
	hasPortBase := false
	if wanted > 0 && !running {
		skipPortProbe := false
		if !truthy(req["from_reservation"]) && c.tooBig(lease) != "" {
			skipPortProbe = true
		}
		if !skipPortProbe && lease.RunUnit != "" {
			for _, existing := range c.State.Queue {
				if existing.RunUnit == lease.RunUnit {
					skipPortProbe = true
					break
				}
			}
			if !skipPortProbe {
				for _, existing := range c.State.Leases {
					if existing.RunUnit == lease.RunUnit {
						skipPortProbe = true
						break
					}
				}
			}
		}
		if !skipPortProbe {
			var err string
			portBase, err = c.findPorts(wanted)
			if err != "" {
				return errorReply("%s", err)
			}
			hasPortBase = true
		}
	}
	releaseProbedPort := func() {
		if hasPortBase {
			c.notePortFreed(portBase)
			hasPortBase = false
		}
	}
	if unit := lease.RunUnit; unit != "" {
		for _, existing := range append(append([]*Lease{}, c.State.Queue...), c.State.Leases...) {
			if existing.RunUnit != unit {
				continue
			}
			if c.holderAlive(existing.PID, existing.PIDStart) {
				releaseProbedPort()
				return errorReply("unit %s already has a live lease", unit)
			}
			missing := c.now()
			if existing.MissingSince != nil {
				missing = *existing.MissingSince
			}
			if c.now()-missing >= RestartGrace {
				c.prune()
				break
			}
			if !sameRun(existing, lease) {
				releaseProbedPort()
				return errorReply("unit %s has a different pending registration; release it first", unit)
			}
			for _, name := range sortedKeys(existing.PhaseLocks) {
				c.phaseRelease(existing, name)
			}
			existing.PID, existing.PIDStart = lease.PID, lease.PIDStart
			existing.MissingSince = nil
			if c.cpuSample != nil {
				delete(c.cpuSample.Secs, existing.ID)
			}
			if c.peakCPU != nil {
				delete(c.peakCPU.Secs, existing.ID)
			}
			releaseProbedPort()
			c.log("resumed", existing, nil)
			return c.withID(existing.ID)
		}
	}
	// If an expired RunUnit was just pruned above, we skipped probing earlier; probe now (still before mutating Next/Ports).
	if wanted > 0 && !running && !hasPortBase {
		if !truthy(req["from_reservation"]) {
			if tooBig := c.tooBig(lease); tooBig != "" {
				return errorReply("asks for %s", tooBig)
			}
		}
		var err string
		portBase, err = c.findPorts(wanted)
		if err != "" {
			return errorReply("%s", err)
		}
		hasPortBase = true
	}
	now = c.now()
	lease.ID = fmt.Sprintf("L%d", c.State.Next)
	lease.Asked = now
	if lease.Scope != "" {
		lease.Scope = scopeFor(lease)
	}
	if !truthy(req["from_reservation"]) {
		if tooBig := c.tooBig(lease); tooBig != "" && !running {
			releaseProbedPort()
			return errorReply("asks for %s", tooBig)
		}
	}
	if hasPortBase {
		c.State.Ports = append(c.State.Ports, &PortBlock{Base: portBase, Count: wanted, Agent: agent, Lease: lease.ID,
			Cwd: lease.Cwd, Since: round(now, 1)})
	}
	c.State.Next++
	if truthy(req["from_reservation"]) {
		return c.fromReservation(lease, valueText(req["from_reservation"]), running)
	}
	if running {
		// A job already running: record it as it is (it isn't asking to
		// start), so it counts against everything that is waiting.
		c.log("requested", lease, map[string]any{"held": true})
		lease.Granted = ptr(c.now())
		lease.Running = true
		c.grantLocks(lease)
		if lease.PID <= 0 {
			lease.MissingSince = ptr(*lease.Granted)
		}
		c.State.Leases = append(c.State.Leases, lease)
		c.log("started", lease, map[string]any{"wait": 0.0, "held": true})
	} else {
		queue := c.State.Queue
		at := len(queue)
		if lease.Priority != "" {
			at = c.priorityIndex()
		}
		if at == 0 && len(queue) > 0 {
			// The displaced head is no longer next: its head window and
			// pinned projection no longer hold.
			queue[0].HeadSince, queue[0].ProjectedStart, queue[0].ProjectedEnding = nil, nil, nil
		}
		queue = append(queue, nil)
		copy(queue[at+1:], queue[at:])
		queue[at] = lease
		c.State.Queue = queue
		var reason any
		if r := c.blocked(lease); r != "" {
			reason = r
		}
		c.log("requested", lease, map[string]any{"reason": reason})
	}
	c.logRetry(lease, req)
	c.admit()
	out := c.withID(lease.ID)
	out["protocol"] = ProtocolVersion
	if warning := c.sizeWarning(lease); warning != "" {
		out["warning"] = warning
	}
	return out
}

// maxCores is the request's MAX cores (MIN:MAX), if it has one.
func maxCores(req map[string]any, low float64) (float64, bool, string) {
	v, ok := req["max_cores"]
	if !ok || v == nil {
		return 0, false, ""
	}
	high, isNum := num(v)
	if _, isBool := v.(bool); isBool || !isNum || math.IsInf(high, 0) || math.IsNaN(high) || high < low {
		return 0, false, "max cores must be a number no smaller than min cores"
	}
	return high, true, ""
}

func (c *Coordinator) capacityCores() float64 {
	cores, _ := c.capacity()
	return cores
}

func (c *Coordinator) withID(id string) reply {
	out := c.ticket(id)
	out["id"] = id
	return out
}

func (c *Coordinator) opWatch(req map[string]any, agent string) reply {
	if !c.watchers {
		return errorReply("watcher registration requires Linux")
	}
	pid, owner := int(mustFloat(req, "pid")), int(mustFloat(req, "owner_pid"))
	if _, ok := req["expect"]; !ok {
		panic(badRequest{"'expect'"})
	}
	expect := req["expect"]
	label := getStr(req, "label", "")
	if _, ok := req["label"]; !ok {
		panic(badRequest{"'label'"})
	}
	if !strings.HasPrefix(label, "watch:") || strings.TrimSpace(label[6:]) == "" {
		return errorReply("watcher label must start with watch: and have a name")
	}
	if !validExpect(expect) {
		return errorReply("watcher needs a positive finite --expect (hard expiry)")
	}
	if pid <= 1 || owner <= 1 {
		return errorReply("watcher and owner must be real processes, not PID %d", min(pid, owner))
	}
	start, ownerStart := c.processStart(pid), c.processStart(owner)
	if start == "" || ownerStart == "" || pid == owner {
		return errorReply("watcher needs distinct, live watcher and owner PIDs")
	}
	for _, w := range c.State.Watchers {
		if w.PID == pid && w.Start == start {
			return errorReply("watcher PID %d is already registered", pid)
		}
	}
	seconds, _ := num(expect)
	w := &Watcher{ID: fmt.Sprintf("W%d", c.State.Next), Agent: agent, Label: label, PID: pid,
		Start: start, OwnerPID: owner, OwnerStart: ownerStart, Expires: c.now() + seconds, Expect: seconds}
	c.State.Next++
	c.State.Watchers = append(c.State.Watchers, w)
	c.logWatcher("watch_registered", w, nil)
	return reply{"id": w.ID}
}

// heldLease is the running lease id, or nil.
func (c *Coordinator) heldLease(id string) *Lease {
	for _, x := range c.State.Leases {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (c *Coordinator) ticket(id string) reply {
	if x := c.heldLease(id); x != nil {
		out := reply{"state": "granted"}
		if x.ExclusiveMemory {
			out["exclusive_memory"] = true
		}
		if x.MaxCores > 0 { // a MIN:MAX lease: its grant (other replies are as before)
			out["cores"], out["min_cores"], out["max_cores"] = x.Cores, x.MinCores, x.MaxCores
			out["elastic"], out["reason"] = x.Elastic, "granted"
			if x.Scope != "" {
				out["scope"] = x.Scope
			}
			if x.ResizeNote != "" {
				out["reason"] = x.ResizeNote
			}
		}
		if x.MissingSince != nil {
			out["restarting"] = true
		}
		if x.Tmp != "" {
			out["tmp"] = x.Tmp
		}
		if b := c.leasePorts(x.ID); b != nil {
			out["port_base"], out["ports"] = b.Base, b.Count
		}
		if x.Slice != "" {
			out["slice"] = x.Slice
		}
		c.topology.report(out, x)
		if x.AllowedCPUs != "" {
			out["allowed_cpus"] = x.AllowedCPUs
		}
		if x.Shared {
			if !c.guaranteed() {
				out["cpu_share"] = shareWeight(x.Cores) // a weight in place of the quota
				out["cpu_burst"] = true
			} else {
				x.InitialQuota = true
				out["cpu_burst"] = false
			}
		} else if !x.IO {
			out["cpu_burst"] = false
		}
		if x.DiskSlot != "" {
			out["disk_slot"] = x.DiskSlot
			out["disk_slot_path"] = x.DiskSlotPath
			if sz := c.diskSlotSizeOf(x.DiskSlot); sz > 0 {
				out["disk_slot_size"] = sz
			}
		}
		if len(x.LockGens) > 0 {
			out["lock_gens"] = x.LockGens
		}
		return out
	}
	for position, x := range c.State.Queue {
		if x.ID == id {
			cache := &admitCache{snap: c.roSnapshot()}
			reason := c.queueReasonCached(x, cache)
			if position > 0 {
				reason = fmt.Sprintf("%d request(s) ahead in line; %s", position, reason)
			}
			out := reply{"state": "waiting", "reason": reason, "position": position}
			if x.ExclusiveMemory {
				out["exclusive_memory"] = true
			}
			plan := c.planLineCached()
			for k, v := range expectedFields(plan[x], c.now()) {
				out[k] = v
			}
			return out
		}
	}
	return reply{"state": "gone"}
}

func (c *Coordinator) queueReason(x *Lease) string {
	return c.queueReasonCached(x, nil)
}

func (c *Coordinator) queueReasonCached(x *Lease, cache *admitCache) string {
	_, blocked := c.whyKindCached(x, "", cache)
	for _, reason := range []string{blocked, x.BackfillReason, x.Reason} {
		if reason != "" {
			return reason
		}
	}
	return "waiting"
}

// opPoll is a client's poll; a running MIN:MAX client also reports, once,
// that its scope exists (only the lease's own client, by its pid).
func (c *Coordinator) opPoll(req map[string]any, _ string) reply {
	id := getStr(req, "id", "None")
	if truthy(req["scope_ready"]) {
		pid, _ := num(req["pid"])
		if x := c.heldLease(id); x != nil && int(pid) == x.PID && x.PID > 0 {
			x.ScopeReady = true
		}
	}
	if job, ok := num(req["job_pid"]); ok && job > 1 && isInt(req["job_pid"]) {
		pid, _ := num(req["pid"])
		if x := c.heldLease(id); x != nil && int(pid) == x.PID && x.PID > 0 && x.RunUnit == "" {
			if start := c.processStart(int(job)); start != "" {
				x.JobPID, x.JobStart = int(job), start
			}
		}
	}
	return c.ticket(id)
}

func (c *Coordinator) phaseRelease(x *Lease, name string) {
	c.closeExclusive(x, []string{name}, c.now())
	x.ExclusiveLocks = remove(x.ExclusiveLocks, name)
	had := x.PhaseLocks[name]
	delete(x.PhaseLocks, name)
	if !had {
		x.Locks = remove(x.Locks, name)
		delete(x.LockGens, name)
	}
	delete(x.ExclusiveWarnings, "idle:"+name)
	if len(x.ExclusiveLocks) == 0 {
		delete(x.ExclusiveWarnings, "overrun")
	}
}

func (c *Coordinator) opPhase(req map[string]any, agent string) reply {
	id := ""
	if truthy(req["id"]) {
		id = valueText(req["id"])
	}
	reqPID, hasPID := num(req["pid"])
	var lease *Lease
	for i := len(c.State.Leases) - 1; i >= 0; i-- {
		x := c.State.Leases[i]
		if id != "" {
			if x.ID == id && x.Agent == agent {
				lease = x
				break
			}
		} else if x.PID > 0 && hasPID && contains(c.treePIDs(x.PID), int(reqPID)) {
			lease = x
			break
		}
	}
	if lease == nil || lease.MissingSince != nil {
		return errorReply("no matching running lease (use its ID and owner with --as)")
	}
	name := ""
	if v, ok := req["name"]; ok && v != nil {
		name = strings.TrimSpace(valueText(v))
	}
	if name == "" || exclusiveMode(lease) == "machine" {
		return errorReply("phase requires a named lock on a non-machine-exclusive lease")
	}
	if truthy(req["release"]) {
		if _, ok := lease.PhaseLocks[name]; !ok {
			return errorReply("%s is not a phase lock on %s", name, lease.ID)
		}
		c.phaseRelease(lease, name)
		return reply{"id": lease.ID, "released": name}
	}
	if _, ok := lease.PhaseLocks[name]; ok {
		return reply{"id": lease.ID, "locked": name}
	}
	if contains(lease.ExclusiveLocks, name) {
		return errorReply("%s is already exclusive for the entire lease", name)
	}
	if busy := c.lockShort(name, lease.ID, c.lockCount(name)); busy != "" {
		return errorReply("%s", busy)
	}
	hadLock := contains(lease.Locks, name)
	if !hadLock {
		for _, x := range c.State.Queue {
			if contains(x.Locks, name) {
				return errorReply("%s is requested by a queued lease", name)
			}
		}
	}
	wasTiming := isTimingPinTarget(lease)
	lease.ExclusiveLocks = append(lease.ExclusiveLocks, name)
	used, _ := c.usage(nil)
	if cores, _ := c.capacity(); used > cores {
		lease.ExclusiveLocks = remove(lease.ExclusiveLocks, name)
		return errorReply("not enough free cores for an exclusive phase on %s", name)
	}
	if !hadLock {
		lease.Locks = append(lease.Locks, name)
	}
	if lease.PhaseLocks == nil {
		lease.PhaseLocks = map[string]bool{}
	}
	lease.PhaseLocks[name] = hadLock
	if !wasTiming { // the ordinary lease's shared mask is not a dedicated pin
		lease.AllowedCPUs = ""
		c.assignCPUPins()
	}
	c.grantLocks(lease)
	c.usageRecord(lease, name).Since = c.now()
	c.log("exclusive-started", lease, map[string]any{"resource": name})
	return reply{"id": lease.ID, "locked": name, "gen": lease.LockGens[name]}
}

// opRelease ends a lease or queued request. Its owner (by name, or its
// own run client by PID) releases it cleanly; anyone else needs --force,
// which tells the owner and lets its locks cool. A request without a name
// (clients before 2026-12) is taken as the owner's: older run clients
// release their own leases that way.
func (c *Coordinator) opRelease(req map[string]any, agent string) reply {
	id := getStr(req, "id", "None")
	extra := map[string]any{}
	for _, k := range []string{"code", "why", "signal"} {
		if v, ok := req[k]; ok && v != nil {
			extra[k] = v
		}
	}
	if v, ok := num(req["cpu_s"]); ok && v >= 0 && !math.IsInf(v, 0) && !math.IsNaN(v) {
		extra["cpu_s"] = v
	}
	var target *Lease
	for _, x := range append(append([]*Lease{}, c.State.Leases...), c.State.Queue...) {
		if x.ID == id {
			target = x
		}
	}
	if target == nil {
		return errorReply("no lease %s", id)
	}
	pid, _ := num(req["pid"])
	owner := !truthy(req["agent"]) || agent == target.Agent || (target.PID > 0 && int(pid) == target.PID)
	if !owner {
		if !truthy(req["force"]) {
			return errorReply("%s is %s's lease (%s); --force to release it (they are told)", id, target.Agent, target.Label)
		}
		extra["why"] = "released by " + agent
		if c.heldLease(id) != nil {
			for _, name := range target.Locks {
				c.coolSlots(target, name, "force-released")
			}
		}
		c.post(agent, target.Agent, fmt.Sprintf("I force-released your lease %s (%s).", id, target.Label))
	}
	out := reply{"released": true}
	for _, held := range []bool{true, false} {
		list := &c.State.Queue
		if held {
			list = &c.State.Leases
		}
		kept := []*Lease{}
		for _, x := range *list {
			if x.ID == id {
				c.memoryKillReply(x, c.logEnd(x, held, extra), out)
			} else {
				kept = append(kept, x)
			}
		}
		*list = kept
	}
	return out
}

// opNotice is a run client's report on its own lease (macOS caps acting):
// to the lease owner's inbox, from agent-coord.
func (c *Coordinator) opNotice(req map[string]any, _ string) reply {
	id := getStr(req, "id", "None")
	text := strings.TrimSpace(getStr(req, "text", ""))
	lease := c.heldLease(id)
	if lease == nil {
		return errorReply("no lease %s", id)
	}
	if text == "" {
		return errorReply("notice needs text")
	}
	if getStr(req, "event", "") == "penalty" {
		action := getStr(req, "action", "entered")
		tier := int(getFloat(req, "tier", 0))
		level := int(getFloat(req, "level", 0))
		resource := getStr(req, "resource", "")
		e := map[string]any{"time": round(c.now(), 1), "event": "penalty", "agent": lease.Agent,
			"id": lease.ID, "action": action, "tier": tier, "level": level}
		if resource != "" {
			e["resource"] = resource
		}
		c.record(e)
		if action != "decayed" {
			c.post("agent-coord", lease.Agent, text)
		}
		if action == "entered" && tier >= len(PenaltyTiers) {
			c.post("agent-coord", "all", text)
		}
		return reply{"sent": c.State.Next - 1}
	}
	c.post("agent-coord", lease.Agent, text)
	return reply{"sent": c.State.Next - 1}
}

func (c *Coordinator) resolveLeaseExpect(req map[string]any, agent, label string) (float64, string, string) {
	expect, hasExpect := req["expect"]
	hasExpect = hasExpect && expect != nil
	if hasExpect {
		if !validExpect(expect) {
			return 0, "", "expect must be a positive finite duration"
		}
		seconds, _ := num(expect)
		return seconds, "explicit", ""
	}
	seconds, source := c.estimate(agent, label)
	return seconds, source, ""
}

func (c *Coordinator) applyLeaseCommonOpts(lease *Lease, req map[string]any, setPriority, elasticScopeRequired bool) string {
	if truthy(req["headroom"]) {
		lease.Headroom = getFloat(req, "headroom", 0)
	}
	if truthy(req["disk_slot_size"]) {
		if v, ok := num(req["disk_slot_size"]); ok && v > 0 {
			lease.DiskSlotSize = int64(v)
		}
	}
	if truthy(req["disk_slot_req"]) {
		lease.DiskSlotReq = strings.TrimSpace(valueText(req["disk_slot_req"]))
	}
	if truthy(req["peak"]) {
		lease.Peak = min(int64(getFloat(req, "peak", 0)), lease.Mem)
	}
	if truthy(req["priority"]) {
		p := valueText(req["priority"])
		if !knownPriority(p) {
			return fmt.Sprintf("unknown priority %s (known: %s)", quoteText(p), strings.Join(Priorities, ", "))
		}
		if setPriority {
			lease.Priority = p
		}
	}
	if truthy(req["project"]) {
		lease.Project = truncateRunes(valueText(req["project"]), 100)
	}
	if truthy(req["repo"]) {
		lease.Repo = truncateRunes(valueText(req["repo"]), 100)
	}
	if isInt(req["client"]) {
		v, _ := num(req["client"])
		lease.Client = int(v)
	}
	high, ranged, bad := maxCores(req, lease.Cores)
	if bad != "" {
		return bad
	}
	if ranged && high > lease.Cores {
		lease.MinCores, lease.MaxCores = lease.Cores, math.Min(high, c.capacityCores())
		if elasticScopeRequired {
			lease.Elastic = lease.Scope != "" && lease.MaxCores > lease.Cores
		} else {
			lease.Elastic = truthy(req["resizable"]) && lease.MaxCores > lease.Cores
		}
		if lease.MaxCores <= lease.Cores {
			lease.MinCores, lease.MaxCores = 0, 0
		}
	}
	return ""
}

func (c *Coordinator) opCheck(req map[string]any, agent string) reply {
	if bad := c.validateExclusiveMemory(req); bad != "" {
		return errorReply("%s", bad)
	}
	label := getStr(req, "label", "")
	seconds, source, bad := c.resolveLeaseExpect(req, agent, label)
	if bad != "" {
		return errorReply("%s", bad)
	}
	scoped := strList(req["exclusive_locks"])
	io := truthy(req["io"])
	defMem := 0.0
	if io {
		defMem = float64(IODefaultMem)
	}
	probe := &Lease{Cores: getFloat(req, "cores", 1), IO: io, Mem: int64(getFloat(req, "mem", defMem)),
		WSL:             truthy(req["wsl"]),
		ExclusiveMemory: truthy(req["exclusive_memory"]),
		Exclusive:       truthy(req["exclusive"]), Locks: c.requestLocks(req, scoped, label),
		ExclusiveLocks: scoped, Disk: sizeMap(req["disk"]), Expect: seconds, ExpectSource: source,
		Agent: agent, Label: label}
	if bad := c.applyLeaseCommonOpts(probe, req, true, false); bad != "" {
		return errorReply("%s", bad)
	}
	if probe.DiskSlotSize > 0 || probe.DiskSlotReq != "" {
		c.reloadDiskPool()
	}
	reason := c.blocked(probe)
	if reason == "" && len(c.State.Queue) > 0 && !c.mayPass(probe) {
		reason = probe.BackfillReason
		if reason == "" {
			reason = fmt.Sprintf("%d request(s) already waiting", len(c.State.Queue))
		}
	}
	out := reply{"ok": reason == "", "reason": nil, "queue": len(c.State.Queue)}
	if probe.ExclusiveMemory {
		out["exclusive_memory"] = true
	}
	if reason != "" {
		out["reason"] = reason
	} else {
		out["cores"] = c.grantSize(probe)
	}
	// When it would start if it joined the line now (an estimate).
	planned := Planned{Start: c.now(), Known: true, Source: "now"}
	if reason != "" {
		at := len(c.State.Queue)
		if probe.Priority != "" {
			at = c.priorityIndex()
		}
		line := append(append(append([]*Lease{}, c.State.Queue[:at]...), probe), c.State.Queue[at:]...)
		planned = c.planLine(line[:at+1])[probe]
	}
	for k, v := range expectedFields(planned, c.now()) {
		out[k] = v
	}
	if truthy(req["explain"]) { // check --explain: every rule (see explain)
		explained := c.explain(probe, false)
		for _, k := range []string{"rules", "blocking", "suggestions", "starts_now"} {
			out[k] = explained[k]
		}
	}
	cores, mem := c.capacity()
	usedCores, usedMem := c.usage(nil)
	freeMem := mem - usedMem
	if room, over, ok := c.memRoom(nil); ok {
		freeMem = max(freeMem, min(room, over))
	}
	out["free"] = map[string]any{"cores": math.Max(cores-usedCores, 0), "mem": max(freeMem, 0)}
	c.refreshDelegation()
	c.checkCPUs(probe, out)
	if warning := c.sizeWarning(probe); warning != "" {
		out["warning"] = warning
	}
	return out
}

// opLock takes a named lock, or (extend) pushes the TTL of one the caller
// holds. Each grant, including the same agent locking again, gets the
// name's next generation.
func (c *Coordinator) opLock(req map[string]any, agent string) reply {
	name := strings.TrimSpace(getStr(req, "name", ""))
	if name == "" {
		return errorReply("lock needs a name")
	}
	if truthy(req["extend"]) {
		return c.extendLock(req, agent, name)
	}
	if c.lockCount(name) > 1 {
		return c.lockSlot(req, agent, name)
	}
	if lock := c.State.Locks[name]; (lock == nil || lock.Agent != agent) && !truthy(req["ttl"]) && !truthy(req["force"]) {
		// Without a TTL it could hold off a request already in line for good.
		for _, x := range c.State.Queue {
			if contains(x.Locks, name) {
				return errorReply("%s is next for %s's queued %s (%s); give a --ttl, or --force to take it first",
					name, x.Agent, x.ID, x.Label)
			}
		}
	}
	lock, held := c.State.Locks[name]
	if held && lock.Agent != agent {
		return errorReply("%s is held by %s", name, c.lockOwner(name, ""))
	}
	if busy := c.lockShort(name, "", 1); busy != "" && !held {
		return errorReply("%s", busy)
	}
	now := c.now()
	entry := &Lock{Agent: agent, Reason: getStr(req, "reason", ""), Since: now, Gen: c.nextGen(name)}
	if truthy(req["pid"]) {
		entry.PID = ptr(int(getFloat(req, "pid", 0)))
		entry.PIDStart = c.pidStart(*entry.PID)
		if watched, ok := c.exitWatched[*entry.PID]; ok && watched == entry.PIDStart {
			c.holderAlive(*entry.PID, entry.PIDStart)
		}
	}
	if truthy(req["ttl"]) {
		entry.Expires = ptr(now + getFloat(req, "ttl", 0))
	}
	c.State.Locks[name] = entry
	return reply{"locked": name, "gen": entry.Gen}
}

// opUnlock frees a lock. With gen it frees only that generation (even
// with force): a holder that lost the lock cannot free its successor's.
// Forcing another agent's lock tells it and lets the lock cool.
func (c *Coordinator) opUnlock(req map[string]any, agent string) reply {
	name := getStr(req, "name", "")
	gen, hasGen := reqGen(req)
	if len(c.State.LockSlots[name]) > 0 || c.lockCount(name) > 1 {
		return c.unlockSlot(req, agent, name, gen, hasGen)
	}
	lock, ok := c.State.Locks[name]
	if !ok {
		return errorReply("%s isn't locked", name)
	}
	if hasGen && gen != lock.Gen {
		return staleGen(name, gen, lock)
	}
	if lock.Agent != agent && !truthy(req["force"]) {
		return errorReply("%s is held by %s; --force to take it", name, lock.Agent)
	}
	delete(c.State.Locks, name)
	out := reply{"unlocked": name, "gen": lock.Gen}
	if lock.Agent != agent {
		c.post(agent, lock.Agent, fmt.Sprintf("I force-unlocked %s (%s).", name, lock.Reason))
		c.cool(name, "force-unlocked")
	}
	return out
}

func (c *Coordinator) opSend(req map[string]any, agent string) reply {
	text := strings.TrimSpace(getStr(req, "text", ""))
	to := strings.TrimSpace(getStr(req, "to", ""))
	if text == "" || to == "" {
		return errorReply("send needs --to and a message")
	}
	c.post(agent, to, text)
	return reply{"sent": c.State.Next - 1}
}

func (c *Coordinator) opInbox(req map[string]any, agent string) reply {
	peek := truthy(req["peek"])
	everyone := truthy(req["everyone"])
	cursor := c.State.Read[agent]
	if truthy(req["all"]) || everyone {
		cursor = 0
	}
	mine := []*Message{}
	for _, m := range c.State.Messages {
		if everyone {
			if m.ID > cursor {
				mine = append(mine, m)
			}
			continue
		}
		if m.ID > cursor && (m.To == agent || m.To == "all") && m.From != agent {
			mine = append(mine, m)
		}
	}
	if !peek && !everyone && len(mine) > 0 {
		c.State.Read[agent] = max(c.State.Read[agent], mine[len(mine)-1].ID)
	}
	out := reply{"messages": mine}
	if peek || everyone {
		readCopy := make(map[string]int, len(c.State.Read))
		for k, v := range c.State.Read {
			readCopy[k] = v
		}
		out["read"] = readCopy
	}
	return out
}

// opPing answers with the service's PID. With an agent and a pid
// ("agent --adopt"), it also records that agent's CLI process.
func (c *Coordinator) opPing(req map[string]any, agent string) reply {
	if entry := c.State.Agents[agent]; entry != nil && truthy(req["agent"]) {
		if pid, ok := num(req["pid"]); ok && pid > 0 && pid == math.Trunc(pid) {
			cli := getStr(req, "cli", "")
			if entry.PID != int(pid) || entry.CLI != cli {
				entry.PID, entry.CLI = int(pid), cli
				c.side.agentsAt = time.Time{}
			}
		}
	}
	return reply{"pid": os.Getpid(), "protocol": ProtocolVersion, "version": versionString()}
}

func (c *Coordinator) opAgents(_ map[string]any, _ string) reply {
	names := sortedKeys(c.State.Agents)
	sort.SliceStable(names, func(i, j int) bool {
		return c.State.Agents[names[i]].LastSeen > c.State.Agents[names[j]].LastSeen
	})
	agents := make([]map[string]any, 0, len(names))
	for _, name := range names {
		agents = append(agents, agentSeenToMap(name, c.State.Agents[name]))
	}
	return reply{"agents": agents}
}

func (c *Coordinator) opStatus(_ map[string]any, _ string) reply {
	c.refreshDelegation()
	now := c.now()
	if c.sweepPorts() {
		c.stateGen++
	}
	cache := newAdmitCache()
	snap := cache.snapshot(c)
	cores, mem := snap.cores, snap.mem
	usedCores, usedMem := snap.usedCores, snap.usedMem
	var measuredMem any
	if room, over, ok := c.memRoomSnap(snap, 0, nil, nil); ok {
		var used int64
		for _, x := range c.State.Leases {
			used += c.memUse[x.ID]
		}
		measuredMem = map[string]any{"used": used, "growth": snap.totalMemGrowth,
			"margin": c.memMargin(c.memTotal(), snap.totalMemDiscount),
			"free":   max(min(room, over), 0), "overcommit": MemOvercommit}
	}
	measured := func(i int, x *Lease, m map[string]any) map[string]any {
		if use, ok := c.memUse[x.ID]; ok {
			var g int64
			if snap.memRoomReady && i < len(snap.leaseMemGrowth) {
				g = snap.leaseMemGrowth[i]
			} else {
				g = c.growth(x, now)
			}
			m["mem_used"], m["mem_peak"], m["mem_growth"] = use, c.memPeak[x.ID], g
		}
		if tel := c.tel[x.ID]; tel != nil {
			if wa, ok := tel.wattsAvg(); ok && (wa > 0 || tel.WattsNow > 0) {
				if tel.WattsNow > 0 {
					m["watts"] = round(tel.WattsNow, 1)
				} else {
					m["watts"] = round(wa, 1)
				}
				m["watts_avg"] = round(wa, 1)
			}
			if tel.EnergyWh > 0 {
				m["energy_wh"] = round(tel.EnergyWh, 3)
			}
			if tel.HasCost && tel.CostUSD > 0 {
				rounded := round(tel.CostUSD, 4)
				m["cost_usd"] = rounded
				m["power_cost_usd"] = rounded
				if tel.Currency != "" {
					m["currency"] = tel.Currency
				}
			}
			avgGPU, peakGPU, peakVRAM, hasUtil, hasVRAM := tel.gpuSummary()
			if hasVRAM {
				m["peak_vram_mib"] = round(float64(peakVRAM)/float64(MiB), 1)
			}
			if hasUtil && (avgGPU > 0 || peakGPU > 0 || tel.GPUPctNow > 0) {
				if tel.HasGPUPctNow {
					m["gpu_pct"] = round(tel.GPUPctNow, 1)
				}
				m["gpu_pct_avg"] = round(avgGPU, 1)
				m["gpu_pct_peak"] = round(peakGPU, 1)
			}
			var rbytes, wbytes, cpuSome, memSome, ioSome int64
			for _, gr := range tel.Groups {
				rbytes += gr["rbytes"]
				wbytes += gr["wbytes"]
				cpuSome += gr["cpu_some"]
				memSome += gr["memory_some"]
				ioSome += gr["io_some"]
			}
			if rbytes > 0 {
				m["io_read_bytes"] = rbytes
			}
			if wbytes > 0 {
				m["io_write_bytes"] = wbytes
			}
			if elapsed := now - granted(x, now); elapsed > 0 {
				if cpuSome > 0 {
					m["psi_cpu_avg"] = round(clamp(100.0*(float64(cpuSome)/1e6)/elapsed, 0, 100), 2)
				}
				if memSome > 0 {
					m["psi_mem_avg"] = round(clamp(100.0*(float64(memSome)/1e6)/elapsed, 0, 100), 2)
				}
				if ioSome > 0 {
					m["psi_io_avg"] = round(clamp(100.0*(float64(ioSome)/1e6)/elapsed, 0, 100), 2)
				}
			}
		}
		return m
	}
	projectRows, holdingBack := c.projectRows(cache)
	leases := make([]map[string]any, 0, len(c.State.Leases))
	for i, x := range c.State.Leases {
		end, run, source := c.holderEndWithPred(x, now) // before leaseToMap: it may take a correction step
		m := leaseToMap(x)
		c.topology.report(m, x)
		proj := c.project(x)
		m["project"] = proj
		if x.Slice != "" {
			m["slice_weight"] = sliceWeight(c.weight(proj))
		}
		m["predicted_run"], m["prediction_source"] = round(run, 1), source
		m["predicted_end"], m["corrections"] = round(end, 1), x.Corrections
		if names := holdingBack[x.ID]; len(names) > 0 {
			m["holding_back"] = names
		}
		if x.IO {
			m["measured_cores"], m["claimed_mem"] = round(c.cpuClaim(x), 2), c.memClaim(x)
		} else {
			if raw, ok := c.rawCores[x.ID]; ok {
				m["measured_cores"] = round(raw, 2)
			}
			if need := c.memNeed(x); need != x.Mem {
				m["claimed_mem"] = need
			}
		}
		if x.MaxCores > 0 && x.Cores < x.MaxCores && (x.ResizeKind == "preempted" || x.ResizeKind == "idle") {
			m["shrunk"] = true
		}
		leases = append(leases, measured(i, x, m))
	}
	queue := make([]map[string]any, 0, len(c.State.Queue))
	plan := c.planLineCached()
	for _, x := range c.State.Queue {
		m := leaseToMap(x)
		m["project"] = c.project(x)
		m["reason"] = c.queueReasonCached(x, cache)
		for k, v := range expectedFields(plan[x], now) {
			m[k] = v
		}
		queue = append(queue, m)
	}
	mounts := map[string]bool{}
	for _, x := range c.State.Leases {
		for m := range x.Disk {
			mounts[m] = true
		}
	}
	disks := map[string]any{}
	for m := range mounts {
		entry := map[string]any{"free": c.diskFree(m), "reserved": c.reservedDisk(m)}
		if c.blockInfo != nil {
			if bi := c.blockInfo(m); bi != nil {
				if bi.Device != "" {
					entry["device"] = bi.Device
				}
				if bi.Scheduler != "" {
					entry["scheduler"] = bi.Scheduler
				}
				if len(bi.Schedulers) > 0 {
					entry["schedulers"] = bi.Schedulers
				}
				if bi.IOCost {
					entry["iocost"] = true
				}
				if bi.Scheduler != "" || bi.IOCost {
					entry["io_weight_effective"] = bi.IOWeightEffective
				}
				if bi.Note != "" {
					entry["note"] = bi.Note
				}
			}
		}
		disks[m] = entry
	}
	var available any
	if c.available != nil {
		available = *c.available
	}
	var load any
	if l := c.loadAverage(); l != nil {
		load = l
	}
	out := reply{
		"capacity": map[string]any{
			"cores": cores, "mem": mem, "reserve": c.baseReserve(),
			"fast_cores": c.topology.counts.fast, "total_cores": c.topology.counts.total,
		},
		"free":           map[string]any{"cores": cores - usedCores, "mem": mem - usedMem},
		"measured_mem":   measuredMem,
		"leases":         leases,
		"queue":          queue,
		"vms":            c.vmsUnleased(),
		"load":           load,
		"locks":          c.State.Locks,
		"lock_slots":     c.State.LockSlots,
		"resources":      c.resourceStatus(),
		"cooling":        c.activeCooling(),
		"watchers":       c.State.Watchers,
		"disks":          disks,
		"unleased_cores": round(snap.outside-snap.vmCores, 1),
		"busy_cores":     round(c.busy, 1),
		"available":      available,
		"service":        serviceMemory(),
		"projects":       projectRows,
		"config_errors":  orEmpty(c.config.Errors),
		"alerts":         append([]*Alert{}, c.State.Alerts...),
		"ports":          append([]*PortBlock{}, c.State.Ports...),
		"pressure":       c.pressureStatus(),
		"penalties":      c.penaltyStatus(),
		"cgroups":        c.cgroupStatus(mounts),
		"disk_pool":      c.diskPoolStatus(),
	}
	if c.bedside != nil {
		if snap, ok := c.bedside.LiveSnapshot(); ok && !snap.Stale(c.wallTime()) {
			bs := map[string]any{"connected": true}
			if snap.HasCPU {
				bs["cpu_pct"] = round(snap.CPUPct, 1)
			}
			if snap.HasPkgW {
				bs["pkg_w"] = round(snap.PkgW, 1)
			}
			if snap.HasGPUW {
				bs["gpu_w"] = round(snap.GPUW, 1)
			}
			if snap.HasWallW {
				bs["wall_w"] = round(snap.WallW, 1)
			}
			if snap.HasPrice {
				bs["price_per_kwh"] = snap.PricePerKWh
				bs["currency"] = snap.Currency
			}
			out["bedside"] = bs
		}
	}
	return out
}

func (c *Coordinator) opUsage(_ map[string]any, _ string) reply {
	return reply{"error": "usage tracking moved to agent-meter (run 'agent-meter usage --json')"}
}

// projectRows are the active projects for status (weight, share, cores
// held, requests waiting, and a warning when fixed leases of other projects
// keep one below its share while elastic leases are involved), and which
// projects each such fixed lease holds back.
func (c *Coordinator) projectRows(cache *admitCache) ([]map[string]any, map[string][]string) {
	projects := c.projects()
	shares := c.shares(projects)
	usage, factors := c.projectUsage(), c.fairFactors(projects)
	rows := []map[string]any{}
	holdingBack := map[string][]string{}
	involved := c.elasticInvolved(nil)
	for _, name := range sortedKeys(projects) {
		entry := projects[name]
		waitingCores := 0.0
		cpuWait := false
		for _, x := range entry.waiting {
			waitingCores += x.Cores
			if involved && !cpuWait {
				kind, _ := c.whyKindCached(x, "", cache)
				cpuWait = isCPUWait(kind)
			}
		}
		row := map[string]any{"name": name, "weight": c.weight(name), "share": round(shares[name], 2),
			"held": round(entry.held, 2), "waiting": len(entry.waiting), "waiting_cores": waitingCores,
			"usage": round(usage[name]/3600, 2), "fair_factor": round(factors[name], 3)}
		if cpuWait && involved && entry.held < shares[name]-1e-9 {
			if fixed := c.holdingBack(name, projects, shares); len(fixed) > 0 {
				ids := []string{}
				for _, x := range fixed {
					ids = append(ids, x.ID)
					holdingBack[x.ID] = append(holdingBack[x.ID], name)
				}
				row["warning"] = fmt.Sprintf("below its fair share while fixed leases %s hold more than their "+
					"share (fixed leases are never shrunk)", strings.Join(ids, ", "))
			}
		}
		rows = append(rows, row)
	}
	return rows, holdingBack
}

// serviceMemory is the service's own memory (Go runtime figures, bytes):
// heap in use, memory held from the system, and what it has returned.
func serviceMemory() map[string]any {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return map[string]any{"heap_inuse": m.HeapInuse, "sys": m.Sys, "released": m.HeapReleased,
		"retained": m.Sys - m.HeapReleased}
}
