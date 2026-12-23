package main

import "golang.org/x/sys/unix"

func platformCPUTopology(prev cpuTopology, _ []int) cpuTopology {
	if prev.counts.total > 0 {
		return prev
	}
	total, err := unix.SysctlUint32("hw.physicalcpu")
	if err != nil || total == 0 {
		return uniformTopology()
	}
	// Performance levels are numbered from fastest to slowest. Older
	// machines without levels still report a physical CPU count.
	fast, err := unix.SysctlUint32("hw.perflevel0.physicalcpu")
	if err != nil || fast == 0 || fast > total {
		fast = total
	}
	return cpuTopology{counts: coreCounts{int(fast), int(total)}}
}
