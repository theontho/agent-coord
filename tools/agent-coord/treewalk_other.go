//go:build !darwin && !linux

package main

// tableWalk is treePIDs on platforms that do not cache a process table.
func tableWalk() func(pid int) []int { return treePIDs }
