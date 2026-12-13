//go:build !linux

package main

// Lease scopes and their OOM events are Linux's.
func watchOOM(pid int, scope string, stop <-chan struct{}) *oomWatch { return nil }
