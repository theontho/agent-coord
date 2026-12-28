package main

import (
	"math"
	"runtime"
)

var readCPUTopology = platformCPUTopology

type coreCounts struct{ fast, total int }

// Class zero is the fastest. Linux pins logical CPUs but reports each
// physical core only once, even when both threads are in the mask.
type cpuCore struct{ id, class int }
type cpuTopology struct {
	counts coreCounts
	//lint:ignore U1000 used on linux
	online     []int
	cpus       []int
	cores      map[int]cpuCore
	hybrid     bool
	incomplete bool // retry after hotplug if sysfs scores are not ready yet
}

func uniformTopology() cpuTopology {
	n := runtime.NumCPU()
	return cpuTopology{counts: coreCounts{n, n}}
}

func (t cpuTopology) count(cpus []int) (coreCounts, bool) {
	var counts coreCounts
	seen := map[int]bool{}
	first, mixed := -1, false
	for _, cpu := range cpus {
		core, ok := t.cores[cpu]
		if !ok || seen[core.id] {
			continue
		}
		seen[core.id] = true
		counts.total++
		if core.class == 0 {
			counts.fast++
		}
		if first < 0 {
			first = core.class
		} else if core.class != first {
			mixed = true
		}
	}
	return counts, mixed
}

func (t cpuTopology) freeCPUs(used map[int]bool) []int {
	var free []int
	for _, cpu := range t.cpus {
		if !used[cpu] {
			free = append(free, cpu)
		}
	}
	return free
}

// Keep the last logical CPU for other work, as on uniform machines. Prefer
// a single class of whole cores, then a single class including SMT threads.
func (t cpuTopology) timingCPUs(used map[int]bool, cores float64) []int {
	free := t.freeCPUs(used)
	if len(free) < 2 {
		return nil
	}
	take := min(max(1, int(math.Ceil(cores))), len(free)-1)
	if !t.hybrid {
		return free[:take]
	}
	busy := map[int]bool{}
	for cpu := range used {
		if core, ok := t.cores[cpu]; ok {
			busy[core.id] = true
		}
	}
	type candidates struct{ whole, siblings []int }
	var classes []candidates
	for _, cpu := range free {
		core := t.cores[cpu]
		for len(classes) <= core.class {
			classes = append(classes, candidates{})
		}
		group := &classes[core.class]
		if busy[core.id] {
			group.siblings = append(group.siblings, cpu)
		} else {
			group.whole = append(group.whole, cpu)
			busy[core.id] = true
		}
	}
	var mixed []int
	for _, group := range classes {
		if len(group.whole) >= take {
			return group.whole[:take]
		}
		mixed = append(mixed, group.whole...)
	}
	for _, group := range classes {
		if len(group.whole)+len(group.siblings) >= take {
			return append(group.whole, group.siblings...)[:take]
		}
		mixed = append(mixed, group.siblings...)
	}
	return mixed[:take]
}

func (t cpuTopology) report(out reply, x *Lease) {
	counts, mixed := t.counts, false
	if x.AllowedCPUs != "" {
		counts, mixed = t.count(parseCPUSet(x.AllowedCPUs))
	}
	out["fast_cores"], out["total_cores"] = counts.fast, counts.total
	if isTimingPinTarget(x) && x.AllowedCPUs != "" {
		if mixed {
			out["mixed_core_classes"] = true
		} else if counts.total > 0 && counts.fast == 0 {
			out["slow_cores_only"] = true
		}
	}
}

// Preview the same pool a new scoped run would get, without changing pins.
func (c *Coordinator) checkCPUs(probe *Lease, out reply) {
	if c.delegated.HasCPUSet {
		used := c.timingPins()
		if isTimingPinTarget(probe) {
			probe.AllowedCPUs = formatCPUSet(c.topology.timingCPUs(used, probe.Cores))
		}
		if probe.AllowedCPUs == "" && len(used) > 0 {
			probe.AllowedCPUs = formatCPUSet(c.topology.freeCPUs(used))
		}
	}
	c.topology.report(out, probe)
}
