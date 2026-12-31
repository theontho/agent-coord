package main

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// sampleTelemetry records cgroup counters of each lease's job (found in
// its process tree), its CPU total and its peak cores over PeakWindow
// windows; tree CPU seconds (every) where no cgroup is known. Called
// outside the lock except for the final update.
func (c *Coordinator) sampleTelemetry(mono float64, every map[string]float64) {
	type lease struct {
		id      string
		pid     int
		managed bool
	}
	c.mu.Lock()
	leases := []lease{}
	for _, x := range c.State.Leases {
		if x.PID > 0 && x.MissingSince == nil {
			leases = append(leases, lease{x.ID, x.PID, x.RunUnit != ""})
		}
	}
	known := map[string]map[string]bool{}
	for _, l := range leases {
		known[l.id] = map[string]bool{}
		for group := range c.telGroups[l.id] {
			known[l.id][group] = true
		}
	}
	foundAt := map[string]float64{}
	for k, v := range c.telFoundAt {
		foundAt[k] = v
	}
	c.mu.Unlock()
	found := map[string]map[string]bool{}
	for _, l := range leases {
		at, ok := foundAt[l.id]
		if !ok || mono-at >= TrackInterval {
			found[l.id] = c.leaseCgroups(l.pid, l.managed)
		}
	}
	type key struct{ id, group string }
	stats := map[key]map[string]int64{}
	for _, l := range leases {
		for group := range known[l.id] {
			stats[key{l.id, group}] = c.cgroupStats(group)
		}
		for group := range found[l.id] {
			if _, done := stats[key{l.id, group}]; !done {
				stats[key{l.id, group}] = c.cgroupStats(group)
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	live := map[string]bool{}
	for _, x := range c.State.Leases {
		live[x.ID] = true
	}
	for _, l := range leases {
		if !live[l.id] {
			continue
		}
		if groups, ok := found[l.id]; ok {
			c.telFoundAt[l.id] = mono
			if c.telGroups[l.id] == nil {
				c.telGroups[l.id] = map[string]bool{}
			}
			for group := range groups {
				c.telGroups[l.id][group] = true
			}
		}
		tel := c.tel[l.id]
		if tel == nil {
			tel = &telemetry{Groups: map[string]map[string]int64{}}
			c.tel[l.id] = tel
		}
		for group := range c.telGroups[l.id] {
			if s := stats[key{l.id, group}]; s != nil {
				tel.Groups[group] = s // a gone group keeps its last
			}
		}
		var kills int64
		for _, gr := range tel.Groups {
			kills += gr["oom_kill"]
		}
		if kills > c.oomKills[l.id] {
			c.oomKills[l.id] = kills // kept across a restart (#41)
		}
		var cpu float64
		if len(tel.Groups) > 0 {
			var usec int64
			for _, gr := range tel.Groups {
				usec += gr["usage_usec"]
			}
			cpu = float64(usec) / 1e6
		} else if seconds, ok := every[l.id]; ok {
			// A process tree's CPU time drops when a child exits and its time
			// leaves the tree (never reaped into it, or not counted on this
			// platform): add only increases, so the total never goes back.
			if tel.CPU0 == nil {
				tel.CPU0 = ptr(seconds)
			}
			if tel.CPU != nil {
				cpu = *tel.CPU
			}
			cpu += math.Max(0, seconds-*tel.CPU0)
			*tel.CPU0 = seconds
		} else {
			continue
		}
		tel.CPU = ptr(cpu)
		if tel.Window == nil || cpu < tel.Window[1] {
			tel.Window = &[2]float64{mono, cpu}
		} else if mono-tel.Window[0] >= PeakWindow {
			tel.Peak = math.Max(tel.Peak, (cpu-tel.Window[1])/(mono-tel.Window[0]))
			tel.Window = &[2]float64{mono, cpu}
		}
	}
}

// sampleGPU records GPU utilization and memory, every GPUSample, while a
// lease holds the gpu lock.
func (c *Coordinator) sampleGPU(mono float64) {
	if mono-c.gpuAt < GPUSample {
		return
	}
	c.mu.Lock()
	holders := []string{}
	for _, x := range c.State.Leases {
		if contains(x.Locks, "gpu") {
			holders = append(holders, x.ID)
		}
	}
	c.mu.Unlock()
	if len(holders) == 0 {
		return
	}
	c.gpuAt = mono
	util, mem, ok := c.gpuStats()
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range holders {
		tel := c.tel[id]
		if tel == nil {
			tel = &telemetry{Groups: map[string]map[string]int64{}}
			c.tel[id] = tel
		}
		gpu := [4]float64{}
		if tel.GPU != nil {
			gpu = *tel.GPU
		}
		tel.GPU = &[4]float64{gpu[0] + 1, gpu[1] + util, math.Max(gpu[2], util), math.Max(gpu[3], float64(mem))}
	}
}

func (c *Coordinator) wallTime() time.Time {
	sec, frac := math.Modf(c.now())
	return time.Unix(int64(sec), int64(frac*1e9))
}

// sampleBedsideProcs queries bedside Protocol 4 `p <pids>` on a bounded
// cadence (~8 s) while active leases exist, aggregating per-PID GPU % and VRAM
// (col 25 gpu_mem) onto each lease's telemetry. In daemon mode (resizeAsync or
// coalesce), the query runs asynchronously single-flight so a hanging bedside
// peer never stalls Tick().
func (c *Coordinator) sampleBedsideProcs(mono float64) {
	if c.bedside == nil || mono-c.bedsideProcAt < BedsideProcSample {
		return
	}
	snap, ok := c.bedside.LiveSnapshot()
	if !ok || snap.Stale(c.wallTime()) {
		return
	}
	async := c.resizeAsync || c.coalesce
	if async && !c.bedsideProcInFlight.CompareAndSwap(false, true) {
		return
	}
	type leaseRef struct {
		id  string
		pid int
	}
	c.mu.Lock()
	var active []leaseRef
	for _, x := range c.State.Leases {
		if x.PID > 0 && x.MissingSince == nil {
			active = append(active, leaseRef{x.ID, x.PID})
		}
	}
	stopping := c.stopping
	c.mu.Unlock()
	if len(active) == 0 {
		if async {
			c.bedsideProcInFlight.Store(false)
		}
		return
	}
	c.bedsideProcAt = mono

	// Collect root PIDs first, then descendants, capped at bedsideMaxPIDs (256).
	pidOwner := make(map[int]string, len(active)*4)
	pidList := make([]int, 0, len(active)*4)
	addPID := func(pid int, leaseID string) {
		if pid <= 0 || len(pidList) >= bedsideMaxPIDs {
			return
		}
		if _, exists := pidOwner[pid]; exists {
			return
		}
		pidOwner[pid] = leaseID
		pidList = append(pidList, pid)
	}
	for _, l := range active {
		addPID(l.pid, l.id)
	}
	tree := c.treePIDs
	if c.realTrees {
		tree = c.walks.tree
	}
	for _, l := range active {
		if len(pidList) >= bedsideMaxPIDs {
			break
		}
		for _, p := range tree(l.pid) {
			addPID(p, l.id)
			if len(pidList) >= bedsideMaxPIDs {
				break
			}
		}
	}
	if len(pidList) == 0 {
		if async {
			c.bedsideProcInFlight.Store(false)
		}
		return
	}

	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if stopping != nil {
			go func() {
				select {
				case <-stopping:
					cancel()
				case <-ctx.Done():
				}
			}()
		}
		procs, err := c.bedside.QueryProcs(ctx, pidList)
		cancel()
		if err != nil || len(procs) == 0 {
			return
		}

		vramByLease := map[string]int64{}
		gpuByLease := map[string]float64{}
		gpuSeen := map[string]bool{}
		for _, p := range procs {
			leaseID, ok := pidOwner[p.PID]
			if !ok {
				continue
			}
			if p.GPUMemBytes != nil && *p.GPUMemBytes > 0 {
				vramByLease[leaseID] += *p.GPUMemBytes
			}
			if p.GPUPct != nil {
				gpuByLease[leaseID] += math.Max(0, *p.GPUPct)
				gpuSeen[leaseID] = true
			}
		}

		c.mu.Lock()
		defer c.mu.Unlock()
		live := map[string]bool{}
		for _, x := range c.State.Leases {
			live[x.ID] = true
		}
		for _, l := range active {
			if !live[l.id] {
				continue
			}
			vram := vramByLease[l.id]
			seen := gpuSeen[l.id]
			if vram == 0 && !seen {
				continue
			}
			tel := c.tel[l.id]
			if tel == nil {
				tel = &telemetry{Groups: map[string]map[string]int64{}}
				c.tel[l.id] = tel
			}
			if vram > tel.PeakVRAMBytes {
				tel.PeakVRAMBytes = vram
			}
			if seen {
				pct := clamp(gpuByLease[l.id], 0, 100)
				tel.GPUPctNow = pct
				tel.HasGPUPctNow = true
				tel.GPUPctSum += pct
				tel.GPUPctSamples++
				if pct > tel.GPUPctPeak {
					tel.GPUPctPeak = pct
				}
			}
		}
	}

	if async {
		c.bedsideWG.Add(1)
		go func() {
			defer c.bedsideWG.Done()
			defer c.bedsideProcInFlight.Store(false)
			run()
		}()
		return
	}
	run()
}

// sampleBedsideEnergy apportions host CPU package power and GPU power from
// bedside's latest live snapshot across running leases, accumulating EnergyWh,
// average watts, and cost. Ignores snapshots older than bedsideStaleAfter (10 s).
func (c *Coordinator) sampleBedsideEnergy(mono float64) {
	if c.bedside == nil {
		return
	}
	snap, ok := c.bedside.LiveSnapshot()
	if !ok || snap.Stale(c.wallTime()) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	type item struct {
		lease      *Lease
		tel        *telemetry
		dt         float64
		jobCPUUs   float64
		hasGPULock bool
	}
	var items []item
	var totalJobCPUUs float64
	var smTotal float64
	var gpuLockHolders int

	for _, x := range c.State.Leases {
		if x.PID <= 0 || x.MissingSince != nil {
			continue
		}
		tel := c.tel[x.ID]
		if tel == nil {
			tel = &telemetry{Groups: map[string]map[string]int64{}}
			c.tel[x.ID] = tel
		}
		hasGPULock := contains(x.Locks, "gpu") || contains(x.ExclusiveLocks, "gpu")
		if hasGPULock {
			gpuLockHolders++
		}
		if tel.HasGPUPctNow && tel.GPUPctNow > 0 {
			smTotal += tel.GPUPctNow
		}
		var cpuNow float64
		if tel.CPU != nil {
			cpuNow = *tel.CPU
		}
		if tel.LastEnergyAt == 0 {
			tel.LastEnergyAt = mono
			tel.LastEnergyCPU = cpuNow
			continue
		}
		dt := mono - tel.LastEnergyAt
		if dt <= 0 || dt > 60 {
			tel.LastEnergyAt = mono
			tel.LastEnergyCPU = cpuNow
			continue
		}
		var jobCPUUs float64
		if tel.CPU != nil {
			jobCPUUs = math.Max(0, cpuNow-tel.LastEnergyCPU) * 1e6
		}
		tel.LastEnergyAt = mono
		tel.LastEnergyCPU = cpuNow
		totalJobCPUUs += jobCPUUs
		items = append(items, item{
			lease:      x,
			tel:        tel,
			dt:         dt,
			jobCPUUs:   jobCPUUs,
			hasGPULock: hasGPULock,
		})
	}
	if len(items) == 0 {
		return
	}

	cores := float64(snap.Cores)
	if cores <= 0 {
		cores = c.capacityCores()
	}

	for _, it := range items {
		hostBusyUs := (snap.CPUPct / 100.0) * cores * it.dt * 1e6
		if totalJobCPUUs > hostBusyUs {
			hostBusyUs = totalJobCPUUs
		}
		cpuW := 0.0
		if snap.HasPkgW && snap.PkgW > 0 && hostBusyUs > 0 && it.jobCPUUs > 0 {
			cpuW = snap.PkgW * clamp(it.jobCPUUs/hostBusyUs, 0, 1)
		}
		gpuW := 0.0
		gpuApplies := false
		if snap.HasGPUW && snap.GPUW > 0 {
			if smTotal > 0 && it.tel.HasGPUPctNow && it.tel.GPUPctNow > 0 {
				gpuW = snap.GPUW * clamp(it.tel.GPUPctNow/smTotal, 0, 1)
				gpuApplies = true
			} else if smTotal == 0 && gpuLockHolders > 0 && it.hasGPULock {
				gpuW = snap.GPUW / float64(gpuLockHolders)
				gpuApplies = true
			}
		}
		if !snap.HasPkgW && !gpuApplies {
			continue
		}
		totalW := cpuW + gpuW
		it.tel.EnergyCPUJ += cpuW * it.dt
		it.tel.EnergyGPUJ += gpuW * it.dt
		it.tel.EnergyWh = (it.tel.EnergyCPUJ + it.tel.EnergyGPUJ) / 3600.0
		it.tel.WattsNow = totalW
		it.tel.WattsSum += totalW
		it.tel.WattsSamples++
		if snap.HasPrice && snap.PricePerKWh > 0 {
			it.tel.HasCost = true
			if snap.Currency != "" {
				it.tel.Currency = snap.Currency
			} else if it.tel.Currency == "" {
				it.tel.Currency = "$"
			}
			it.tel.CostUSD = (it.tel.EnergyWh / 1000.0) * snap.PricePerKWh
		}
	}
}

func (c *Coordinator) sampleLeaseCPU(now float64, samples map[string]float64) {
	previous := c.cpuSample
	c.cpuSample = &cpuSample{now, samples}
	c.measuredCores = map[string]float64{}
	c.rawCores = map[string]float64{}
	if previous == nil || now <= previous.At {
		c.ownCores = map[string]float64{}
		return
	}
	own, sizes := map[string]float64{}, map[string]float64{}
	for _, x := range c.State.Leases {
		after, ok1 := samples[x.ID]
		before, ok2 := previous.Secs[x.ID]
		if !ok1 || !ok2 {
			continue
		}
		raw := math.Max(0, after-before) / (now - previous.At)
		c.rawCores[x.ID] = raw // uncapped: idle and growth decisions
		c.measuredCores[x.ID] = math.Min(x.Cores, raw)
		// Smoothed like busy, starting from 0 as the host-wide figure
		// effectively does: never subtract more than it holds.
		smoothed := c.ownCores[x.ID]
		own[x.ID] = smoothed + BusySmoothing*(raw-smoothed)
		// Its size, smoothed the same way: after a shrink, the busy figure
		// still holds its earlier use for a while.
		was, ok := c.sizeAvg[x.ID]
		if !ok {
			was = x.Cores
		}
		sizes[x.ID] = was + BusySmoothing*(x.Cores-was)
	}
	c.ownCores = own
	c.sizeAvg = sizes
}

func (c *Coordinator) hintIO(now float64) bool {
	lowSince := map[lowKey]float64{}
	changed := false
	for _, x := range c.State.Leases {
		if x.IO || x.IOHint || x.Elastic || c.now()-granted(x, c.now()) < Warmup {
			continue
		}
		cpu, haveCPU := c.measuredCores[x.ID]
		var mem int64
		if x.Mem != 0 {
			mem = c.leaseFootprint(x)
		}
		type low struct{ resource, detail string }
		lows := []low{}
		if x.Cores >= 2 && haveCPU && cpu < 0.15*x.Cores {
			lows = append(lows, low{"cpu", fmt.Sprintf("%.2f of %s cores", cpu, g(x.Cores))})
		}
		if float64(mem) < 0.15*float64(x.Mem) {
			lows = append(lows, low{"mem", fmt.Sprintf("%s of %s RAM", human(float64(mem)), human(float64(x.Mem)))})
		}
		due := []string{}
		for _, l := range lows {
			key := lowKey{x.ID, l.resource}
			since, ok := c.lowSince[key]
			if !ok {
				since = now
			}
			lowSince[key] = since
			if now-since >= IOHintAfter {
				due = append(due, l.detail)
			}
		}
		if len(due) > 0 {
			x.IOHint = true
			c.post("agent-coord", x.Agent, fmt.Sprintf(
				"%s (%s) is using %s held. If this is a download or other IO-bound job, use --io "+
					"(or --cores 1); if it needs less RAM, use a smaller --mem.",
				x.ID, x.Label, strings.Join(due, ", ")))
			changed = true
		}
	}
	c.lowSince = lowSince
	return changed
}

type leaseMemory struct {
	Use  int64
	Peak *int64
}

// leaseMemory is (in use, kernel scope peak) of pid's process tree: the
// larger of its resident-plus-swapped footprint and its run scopes'
// unreclaimable use.
func (c *Coordinator) leaseMemory(pid int) leaseMemory {
	use := c.footprint(pid)
	scopeUse, peak, ok := c.scopeMemory(pid)
	if !ok {
		return leaseMemory{use, nil}
	}
	return leaseMemory{max(use, scopeUse), peak}
}

func samplePeaksOwnFallback(pidList []int, memory map[int]leaseMemory, trees map[int]map[int]bool) map[int]int64 {
	own := make(map[int]int64, len(pidList))
	for _, pid := range pidList {
		inner := []int{}
		for _, q := range pidList {
			if q != pid && trees[pid][q] {
				inner = append(inner, q)
			}
		}
		var sub int64
		for _, q := range inner {
			top := true
			for _, r := range inner {
				if r != q && trees[r][q] {
					top = false
					break
				}
			}
			if top {
				sub += memory[q].Use
			}
		}
		own[pid] = max(0, memory[pid].Use-sub)
	}
	return own
}

// samplePeaks records each lease's memory use (beside the available
// sample), its peaks and when its peak last rose by a ramp step, and its peak
// CPU use.
func (c *Coordinator) samplePeaks(wall, mono float64, cpu map[string]float64,
	memory map[int]leaseMemory, trees map[int]map[int]bool) {
	leases := c.State.Leases
	first := make(map[int]*Lease, len(leases))
	var shared map[int][]*Lease
	pidList := make([]int, 0, len(leases))
	for _, x := range leases {
		if prev, ok := first[x.PID]; !ok {
			first[x.PID] = x
			pidList = append(pidList, x.PID)
		} else {
			if shared == nil {
				shared = map[int][]*Lease{}
			}
			if _, has := shared[x.PID]; !has {
				shared[x.PID] = []*Lease{prev, x}
			} else {
				shared[x.PID] = append(shared[x.PID], x)
			}
		}
	}
	own := make(map[int]int64, len(pidList))
	if len(pidList) <= 1 || len(trees) == 0 {
		for _, pid := range pidList {
			own[pid] = max(0, memory[pid].Use)
		}
	} else {
		// Sort leased PIDs by tree size ascending so every nested lease is
		// processed before any enclosing ancestor. Each enclosing parent
		// subtracts only the unclaimed outermost nested trees inside it.
		// If independently cached tree walks produce an out-of-order or cyclic
		// snapshot (a leased descendant appears in tree before being processed),
		// fall back to direct outermost-child subtraction.
		slices.SortFunc(pidList, func(a, b int) int {
			la, lb := len(trees[a]), len(trees[b])
			if la != lb {
				return la - lb
			}
			return a - b
		})
		roots := make(map[int]bool, len(pidList))
		seen := make(map[int]bool, len(pidList))
		consistent := true
		for _, pid := range pidList {
			tree := trees[pid]
			var sub int64
			if len(tree) > 1 || (len(tree) == 1 && !tree[pid]) {
				if len(tree) < len(first) {
					for member := range tree {
						if member == pid {
							continue
						}
						if roots[member] {
							sub += memory[member].Use
							delete(roots, member)
						} else if first[member] != nil && !seen[member] {
							consistent = false
							break
						}
					}
				} else {
					for _, q := range pidList {
						if q == pid || !tree[q] {
							continue
						}
						if roots[q] {
							sub += memory[q].Use
							delete(roots, q)
						} else if !seen[q] {
							consistent = false
							break
						}
					}
				}
			}
			if !consistent {
				own = samplePeaksOwnFallback(pidList, memory, trees)
				break
			}
			own[pid] = max(0, memory[pid].Use-sub)
			roots[pid] = true
			seen[pid] = true
		}
	}
	use := make(map[string]int64, len(leases))
	for _, pid := range pidList {
		if group := shared[pid]; len(group) > 0 {
			budget := own[pid] // leases on one process count its use once
			for i, x := range group {
				take := budget
				if i != len(group)-1 {
					take = min(x.Mem, budget)
				}
				use[x.ID] = take
				budget -= take
			}
		} else {
			use[first[pid].ID] = own[pid]
		}
	}
	if wslShares := c.wslMemShares(leases); len(wslShares) > 0 {
		for _, x := range leases {
			use[x.ID] += wslShares[x.ID]
		}
	}
	keepKeys(c.memUse, use)
	keepKeys(c.memPeak, use)
	keepKeys(c.memStep, use)
	keepKeys(c.scopePeak, use)
	keepKeys(c.coresPeak, use)
	keepKeys(c.peakOwn, use)
	keepKeys(c.oomKills, use)
	keepKeys(c.seedPeak, use)
	for _, x := range leases {
		c.memUse[x.ID] = use[x.ID]
		peak := max(c.memPeak[x.ID], use[x.ID])
		c.memPeak[x.ID] = peak
		step, ok := c.memStep[x.ID]
		if !ok || float64(peak-step.Peak) > math.Max(MemRampStep*float64(x.Mem), float64(MemRampMin)) {
			c.memStep[x.ID] = memStep{peak, wall}
		}
		if p := memory[x.PID].Peak; p != nil {
			c.scopePeak[x.ID] = max(c.scopePeak[x.ID], *p)
			if c.seedPeak[x.ID] {
				// Restored without a saved peak: the kernel kept the scope's
				// peak across the restart. It includes page cache, so it
				// errs high rather than under-sizing; at most --mem.
				c.memPeak[x.ID] = max(c.memPeak[x.ID], min(*p, max(x.Mem, peak)))
			}
		}
		if _, sampled := memory[x.PID]; sampled {
			delete(c.seedPeak, x.ID)
		}
	}
	previous := c.peakCPU
	c.peakCPU = &cpuSample{mono, cpu}
	if previous == nil || mono <= previous.At {
		return
	}
	for id, seconds := range cpu {
		before, ok := previous.Secs[id]
		if _, live := use[id]; !ok || !live {
			continue
		}
		rate := math.Max(0, seconds-before) / (mono - previous.At)
		smoothed := c.peakOwn[id] + BusySmoothing*(rate-c.peakOwn[id])
		c.peakOwn[id] = smoothed
		c.coresPeak[id] = math.Max(c.coresPeak[id], smoothed)
	}
}

// Tick measures the host and every lease, then admits what fits.
func (c *Coordinator) Tick() {
	sample := c.measure()
	select {
	case <-c.stopping:
		return
	default:
	}
	stamp := c.mono()
	c.refreshTracking(stamp)
	sampleExclusive := stamp-c.exclusiveSampleAt >= ExclusiveSample
	type pair struct {
		id  string
		pid int
	}
	c.mu.Lock()
	leases, targets := []pair{}, []pair{}
	diskMounts := map[string]bool{}
	targetSeen := map[string]bool{}
	explicitWSL := map[string]bool{}
	watchGPU := false
	for _, x := range c.State.Leases {
		for m := range x.Disk {
			diskMounts[m] = true
		}
		if x.PID > 0 && x.MissingSince == nil {
			leases = append(leases, pair{x.ID, x.PID})
			if x.WSL {
				explicitWSL[x.ID] = true
			}
			if x.IO || x.WSL || len(c.exclusiveResources(x)) > 0 || x.MinCores > 0 || (x.Cores >= 2 && !x.IOHint) {
				targets = append(targets, pair{x.ID, x.PID})
				targetSeen[x.ID] = true
			}
		}
		if sampleExclusive && (x.Exclusive || contains(x.ExclusiveLocks, "gpu")) {
			watchGPU = true
		}
	}
	for _, x := range c.State.Queue {
		for m := range x.Disk {
			diskMounts[m] = true
		}
	}
	// A waiting measurement must distinguish all backfill CPU from outside
	// load, even for one-core jobs. The PID counters and trees are read for
	// every lease below, so this adds no host probes.
	if len(targets) < len(leases) && slices.ContainsFunc(c.State.Queue, func(x *Lease) bool { return x.ExclusiveMemory }) {
		targets = leases
		for _, l := range leases {
			targetSeen[l.id] = true
		}
	}
	c.mu.Unlock()
	if c.diskProbeTimedOut != nil && len(diskMounts) > 0 {
		c.prewarmMounts(sortedKeys(diskMounts))
	}
	now := c.mono()
	hasWSLVM := false
	for _, vm := range sample.VMs {
		if isWSLVM(vm) {
			hasWSLVM = true
			break
		}
	}
	pids := map[int]bool{}
	for _, l := range leases {
		pids[l.pid] = true
	}
	type cpu struct {
		secs float64
		ok   bool
	}
	byPID := map[int]cpu{}
	for pid := range pids {
		secs, ok := c.cpuSeconds(pid)
		byPID[pid] = cpu{secs, ok}
	}
	trees := map[int]map[int]bool{}
	treeSlices := map[int][]int{}
	if len(pids) > 1 || (hasWSLVM && len(pids) > 0) {
		for pid := range pids {
			set := map[int]bool{}
			tree := c.treePIDs
			if c.realTrees {
				tree = c.walks.tree
			}
			list := tree(pid)
			treeSlices[pid] = list
			for _, p := range list {
				set[p] = true
			}
			trees[pid] = set
		}
	}
	wslDetectedNow := map[string]bool{}
	wslLeaseSet := map[string]bool{}
	for _, l := range leases {
		if explicitWSL[l.id] {
			wslLeaseSet[l.id] = true
			continue
		}
		if hasWSLVM && c.treeHasWSL != nil && c.treeHasWSL(treeSlices[l.pid]) {
			wslDetectedNow[l.id] = true
			wslLeaseSet[l.id] = true
			if !targetSeen[l.id] {
				targets = append(targets, l)
				targetSeen[l.id] = true
			}
		}
	}
	samples, every := map[string]float64{}, map[string]float64{}
	for _, l := range targets {
		if v := byPID[l.pid]; v.ok {
			samples[l.id] = v.secs
		}
	}
	for _, l := range leases {
		if v := byPID[l.pid]; v.ok {
			every[l.id] = v.secs
		}
	}
	// Attribute vmmemWSL CPU seconds across active WSL leases so stall detection
	// and CPU telemetry reflect work inside the WSL2 VM rather than wsl.exe.
	c.mu.Lock()
	wslDelta := 0.0
	dt := 0.0
	if !math.IsInf(c.wslCPUAt, -1) && now > c.wslCPUAt {
		dt = now - c.wslCPUAt
	}
	c.wslCPUAt = now
	seenWSLPIDs := map[int]bool{}
	for _, vm := range sample.VMs {
		if !isWSLVM(vm) {
			continue
		}
		seenWSLPIDs[vm.PID] = true
		if vm.CPUSeconds > 0 {
			if prev, ok := c.wslVMPrev[vm.PID]; ok {
				if vm.CPUSeconds > prev {
					wslDelta += vm.CPUSeconds - prev
				}
			} else if vm.Cores > 0 && dt > 0 {
				wslDelta += vm.Cores * dt
			}
			c.wslVMPrev[vm.PID] = vm.CPUSeconds
		} else if vm.Cores > 0 && dt > 0 {
			wslDelta += vm.Cores * dt
		}
	}
	for pid := range c.wslVMPrev {
		if !seenWSLPIDs[pid] {
			delete(c.wslVMPrev, pid)
		}
	}
	keepKeys(c.wslLeaseCPU, wslLeaseSet)
	if len(wslLeaseSet) > 0 {
		share := wslDelta / float64(len(wslLeaseSet))
		for id := range wslLeaseSet {
			c.wslLeaseCPU[id] += share
			every[id] += c.wslLeaseCPU[id]
			if targetSeen[id] {
				samples[id] += c.wslLeaseCPU[id]
			}
		}
	}
	c.mu.Unlock()
	memory := map[int]leaseMemory{}
	for pid := range pids {
		memory[pid] = c.leaseMemory(pid)
	}
	var gpu *float64
	if watchGPU {
		if v, ok := c.gpuSample(); ok {
			gpu = ptr(v)
		}
	}
	c.FinishJobs()
	c.cleanDiskSlots()
	penalized := c.samplePenalties(now)
	if c.jobTelemetry {
		c.sampleTelemetry(now, every)
		c.sampleBedsideProcs(now)
		c.sampleBedsideEnergy(now)
		c.sampleGPU(now)
	}
	var slices map[string]float64
	if c.hostSampleDue(now) {
		slices = c.sliceCPU()
	}
	look := now-c.outsideAt >= OutsideEvery || now < c.outsideAt
	var outside []outsideAgent
	if look {
		outside = c.findOutside()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if look {
		c.noteOutside(now, outside)
	}
	c.trees = map[string]map[int]bool{}
	for _, l := range targets {
		if tree, ok := trees[l.pid]; ok && byPID[l.pid].ok {
			c.trees[l.id] = tree
		}
	}
	c.vms = sample.VMs
	c.wslDetected = wslDetectedNow
	c.sampleLeaseCPU(now, samples)
	c.samplePeaks(c.now(), now, every, memory, trees)
	c.sampleDisk()
	c.saveLearned(false)
	c.recordMemory(sample, stamp)
	c.cpuPSI = sample.CPUPSI
	c.pressure = sample.Pressure
	// Smoothed over ~10 s: a moment's burst shouldn't hold the line.
	c.busy += BusySmoothing * (sample.Busy - c.busy)
	c.sampleHost(now, sample, slices)
	c.reloadConfig()
	c.reloadDiskPool()
	pruned := c.prune()
	changed := pruned || c.sweepDiskSlots() || penalized
	if pruned {
		c.syncExitWatches()
	}
	if c.relievePressure() {
		changed = true
	}
	if sampleExclusive {
		c.exclusiveSampleAt = stamp
		if c.monitorExclusive(c.now(), gpu) {
			changed = true
		}
	}
	if c.hintIO(now) {
		changed = true
	}
	if c.capExclusive(c.now()) {
		changed = true
	}
	c.stateGen++
	if c.admit() {
		changed = true
		c.stateGen++
	}
	c.syncSlices()
	if c.rebalance() {
		changed = true
		c.stateGen++
	}
	if c.checkAlerts(every) {
		changed = true
	}
	c.recordAdmitState()
	if !changed && now-c.peaksAt >= PeakSaveEvery {
		// The peaks just sampled ride along with the state (#41).
		changed = len(c.State.Leases) > 0
	}
	if changed {
		c.peaksAt = now
		c.save()
	}
}

// keepKeys deletes from m every key that is not in keep.
func keepKeys[V, W any](m map[string]V, keep map[string]W) {
	for id := range m {
		if _, ok := keep[id]; !ok {
			delete(m, id)
		}
	}
}
