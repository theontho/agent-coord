package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func platformCPUTopology(prev cpuTopology, _ []int) cpuTopology {
	if prev.counts.total > 0 {
		return prev
	}
	total, err := unix.SysctlUint32("hw.physicalcpu")
	if err != nil || total == 0 {
		return uniformTopology()
	}
	var levels []uint32
	if n, err := unix.SysctlUint32("hw.nperflevels"); err == nil && n > 0 && n <= 16 {
		levels = make([]uint32, n)
		for i := uint32(0); i < n; i++ {
			if c, err := unix.SysctlUint32(fmt.Sprintf("hw.perflevel%d.physicalcpu", i)); err == nil && c > 0 {
				levels[i] = c
			}
		}
	}
	if len(levels) == 0 {
		// Older macOS without hw.nperflevels: fall back to perflevel0 alone.
		if fast, err := unix.SysctlUint32("hw.perflevel0.physicalcpu"); err == nil && fast > 0 {
			levels = []uint32{fast}
		}
	}
	counts, hybrid := darwinCoreCounts(total, levels)
	return cpuTopology{counts: counts, hybrid: hybrid}
}

// darwinCoreCounts turns macOS hw.physicalcpu and hw.perflevelN.physicalcpu
// (ordered fastest-first: e.g. [Super, Performance, Efficiency] on 3-tier
// Apple Silicon, or [Performance, Efficiency] on 2-tier) into coreCounts.
// Class 0 (levels[0]) is the fastest tier, matching Linux and Windows.
func darwinCoreCounts(total uint32, levels []uint32) (coreCounts, bool) {
	if total == 0 {
		return coreCounts{}, false
	}
	if len(levels) == 0 || levels[0] == 0 || levels[0] > total {
		return coreCounts{int(total), int(total)}, false
	}
	fast := levels[0]
	hybrid := len(levels) > 1 || fast < total
	return coreCounts{int(fast), int(total)}, hybrid
}
