//go:build !darwin

package main

// tableWalk is treePIDs: only macOS reads the whole process table for a tree.
func tableWalk() func(pid int) []int { return treePIDs }
