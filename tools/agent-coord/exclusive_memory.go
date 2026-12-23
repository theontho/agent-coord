package main

import (
	"fmt"
	"math"
)

// An exclusive measurement still has to fit the ordinary total capacity.
// Only its second check, against memory available *now*, gets a smaller
// reserve. Never use estimated peaks or measured overcommit for this path.
func (c *Coordinator) liveReserve(x *Lease) int64 {
	if !x.ExclusiveMemory {
		return ReserveMem
	}
	const floor = 1536 * MiB
	reserve := min(4*GiB, max(floor, c.memTotal()/10))
	if mib := c.config.ExclusiveMemoryReserveMiB; mib != 0 {
		reserve = int64(math.Ceil(mib * float64(MiB)))
	}
	if goos == "linux" {
		// Even with an explicit smaller reserve, leave the floor at
		// MemoryHigh (at most 90% of the cap; see systemdLimits).
		return max(reserve, floor-x.Mem/10)
	}
	return max(floor, reserve)
}

func (c *Coordinator) validateExclusiveMemory(req map[string]any) string {
	if !truthy(req["exclusive_memory"]) {
		return ""
	}
	if !truthy(req["exclusive"]) || getFloat(req, "mem", 0) < float64(16*MiB) ||
		truthy(req["peak"]) || truthy(req["io"]) || truthy(req["reserve"]) ||
		truthy(req["from_reservation"]) || truthy(req["running"]) || truthy(req["max_cores"]) ||
		truthy(req["exclusive_locks"]) {
		return "--exclusive-memory requires a fixed exclusive run with --mem of at least 16M, without --peak, --io or reservations"
	}
	if expect, _ := num(req["expect"]); expect > ExclusiveMaxExpect {
		return "--exclusive-memory is for measurements under an hour"
	}
	switch goos {
	case "linux":
		if (!truthy(req["scoped"]) && !truthy(req["run_unit"])) || !contains(c.delegation().Controllers, "memory") {
			return "--exclusive-memory needs a systemd user scope or managed unit with the cgroup v2 memory controller"
		}
	case "windows":
		// The job object enforces a commit limit; see spawnLimited.
	default:
		return "--exclusive-memory requires a hard memory cap (Linux systemd or Windows job object); sampled caps are insufficient"
	}
	return ""
}

type memorySample struct {
	at, busy   float64
	commit     int64
	someTotal  *uint64
	recentSome *float64
}

func (c *Coordinator) recordMemory(s Sample, at float64) {
	c.available = ptr(s.Available)
	prev := c.memorySample
	m := memorySample{at: at, busy: s.Busy, commit: s.CommitAvailable}
	if s.Pressure != nil && s.Pressure.Memory != nil {
		m.someTotal = s.Pressure.Memory.someTotal
		dt := at - prev.at
		if dt >= 1 && dt <= 2*Tick+1 && prev.someTotal != nil && m.someTotal != nil && *m.someTotal >= *prev.someTotal {
			m.recentSome = ptr(float64(*m.someTotal-*prev.someTotal) / (dt * 1e4))
		}
	}
	c.memorySample = m
}

// Use the same gates as admission, including a request that cannot fit
// beside even light outside CPU use. A holder or a lock is not a host wait.
func (c *Coordinator) measurementBlock(req *Lease) string {
	if len(c.State.Leases) != 0 {
		return ""
	}
	switch kind, _ := c.why(req); kind {
	case "exclusive", "cores", "headroom", "mem-pressure", "io-pressure":
		return "waiting for host conditions to improve; checked each tick"
	case "available":
		return "waiting for available memory; checked each tick"
	}
	return ""
}

// Measure every request's uninterrupted host wait before backfill can add
// holders or reorder candidates. Freeze the set that yields for this pass.
func (c *Coordinator) trackMeasurementWaits(cache *admitCache) bool {
	changed := false
	now := c.now()
	for _, req := range c.State.Queue {
		if !req.ExclusiveMemory {
			continue
		}
		note := c.measurementBlock(req)
		if note == "" {
			req.measurementBlockedSince = nil
			continue
		}
		if req.measurementBlockedSince == nil {
			req.measurementBlockedSince = ptr(now)
		}
		if now-*req.measurementBlockedSince < StuckAfter {
			continue
		}
		if cache.yielding == nil {
			cache.yielding = make(map[*Lease]bool)
		}
		cache.yielding[req] = true
		if !req.StuckTold {
			req.StuckTold = true
			c.post("agent-coord", req.Agent, fmt.Sprintf("%s (%s) is %s; other jobs may now pass it.",
				req.ID, req.Label, note))
			changed = true
		}
	}
	return changed
}

func (c *Coordinator) measurementBusy() string {
	if len(c.vms) != 0 {
		return "--exclusive-memory needs an idle host; wait for the VM workload to end"
	}
	if busy := math.Max(c.memorySample.busy, c.busy); busy > 2 {
		return fmt.Sprintf("--exclusive-memory needs an idle host (%.1f cores busy; wait for at most 2)", busy)
	}
	return ""
}

// A hard cap does not protect the desktop from outside load. Do not trade
// away headroom on a stale sample or when a stall has only just started
// (avg10 lags the cumulative counter). Swap occupancy is not a stall.
func (c *Coordinator) measurementHold() (string, string) {
	m := c.memorySample
	if age := c.mono() - m.at; c.available == nil || age < 0 || age > 2*Tick+1 {
		return "mem-pressure", "waiting for a fresh host memory sample"
	}
	if goos == "linux" {
		if m.recentSome == nil || c.pressure == nil || c.pressure.IO == nil || c.pressure.Memory == nil {
			return "mem-pressure", "--exclusive-memory needs two fresh Linux memory PSI samples and an IO reading"
		}
		p := c.config.Pressure
		limit := math.Min(p.HoldMemory, DefaultPressureConfig().HoldMemory)
		mem := c.memPSI()
		if *m.recentSome > limit || mem.Some10 > limit || mem.Full10 > limit {
			return "mem-pressure", fmt.Sprintf("memory stalls: recent %.1f%%, some/full avg10 %.1f/%.1f%%; wait for all at or below %s%%",
				*m.recentSome, mem.Some10, mem.Full10, g(limit))
		}
		if limit := math.Min(p.HoldIO, DefaultPressureConfig().HoldIO); c.ioPSI().Full10 > limit {
			return "io-pressure", fmt.Sprintf("wait for IO full avg10 at or below %s%%", g(limit))
		}
	}
	return "", ""
}
