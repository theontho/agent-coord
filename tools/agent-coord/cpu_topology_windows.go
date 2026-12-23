package main

import (
	"encoding/binary"
	"unsafe"

	win "golang.org/x/sys/windows"
)

func platformCPUTopology(prev cpuTopology, _ []int) cpuTopology {
	if prev.counts.total > 0 {
		return prev
	}
	proc := kernel32.NewProc("GetLogicalProcessorInformationEx")
	const relationProcessorCore = 0
	var size uint32
	if _, _, err := proc.Call(relationProcessorCore, 0, uintptr(unsafe.Pointer(&size))); err != win.ERROR_INSUFFICIENT_BUFFER || size == 0 {
		return uniformTopology()
	}
	buf := make([]byte, size)
	if ok, _, _ := proc.Call(relationProcessorCore, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size))); ok == 0 {
		return uniformTopology()
	}
	counts := windowsCoreCounts(buf[:size])
	if counts.total == 0 {
		return uniformTopology()
	}
	return cpuTopology{counts: counts}
}

func windowsCoreCounts(buf []byte) coreCounts {
	// Each physical core has one variable-size record, regardless of the
	// number of group masks. After Relationship and Size (DWORDs) come
	// Flags and EfficiencyClass (bytes). Higher means faster.
	var counts coreCounts
	var best byte
	for len(buf) > 0 {
		if len(buf) < 10 {
			return coreCounts{}
		}
		size := int(binary.LittleEndian.Uint32(buf[4:]))
		if size < 10 || size > len(buf) {
			return coreCounts{}
		}
		class := buf[9]
		if class > best {
			best = class
			counts.fast = 0
		}
		if class == best {
			counts.fast++
		}
		counts.total++
		buf = buf[size:]
	}
	return counts
}
