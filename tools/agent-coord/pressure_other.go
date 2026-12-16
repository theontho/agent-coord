//go:build !linux

package main

// PSI, cgroup freezing and agent CLI scopes are Linux-only: elsewhere there
// is no pressure reading, so admission and pausing behave as without PSI.

func slicePressure() map[string]map[string]*PSI { return nil }
func agentScopeUsage() []AgentScopeUse          { return nil }
func freezeUnit(unit string, freeze bool) bool  { return false }
func sliceCPUSeconds() map[string]float64       { return nil }
func agentsOutside() []outsideAgent             { return nil }
