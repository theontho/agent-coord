package main

import (
	"fmt"
	"strings"
)

// agents-outside (Linux): agent CLIs running outside agents.slice, whether
// started without "agent-coord agent" or moved out of their scope since.
// What they run directly is then under no shared RAM ceiling and no penalty
// tier reaches it.

const (
	alertOutside = "agents-outside"
	// OutsideEvery is how often the service looks; an agent has that long to
	// adopt itself at session start before it counts.
	OutsideEvery = 120.0
)

// agentCLIs are the process names of agent CLIs. Those that run under an
// interpreter's name (node, python) are not recognized.
var agentCLIs = map[string]bool{"claude": true, "codex": true, "gemini": true, "copilot": true,
	"opencode": true, "aider": true, "cursor-agent": true, "goose": true, "amp": true, "crush": true, "dsh": true}

type outsideAgent struct {
	PID  int
	Name string
}

// outsideSlices says whether a process in cgroup belongs in agents.slice but
// is not there: one of a login session or the user's manager, not in a lease
// and not in a container.
func outsideSlices(cgroup string) bool {
	if !strings.HasPrefix(cgroup, "/user.slice/") {
		return false
	}
	for _, part := range strings.Split(cgroup, "/") {
		if part == AgentsSlice || part == LeasesSlice || strings.HasPrefix(part, ScopePrefix) ||
			strings.HasPrefix(part, "docker") || strings.HasPrefix(part, "libpod") {
			return false
		}
	}
	return true
}

// noteOutside keeps the agents seen outside on two looks in a row.
func (c *Coordinator) noteOutside(mono float64, seen []outsideAgent) {
	before := map[int]bool{}
	for _, a := range c.outsideSeen {
		before[a.PID] = true
	}
	c.outsideAt, c.outsideSeen = mono, seen
	c.outside = nil
	for _, a := range seen {
		if before[a.PID] {
			c.outside = append(c.outside, a)
		}
	}
}

func (c *Coordinator) outsideAlert(raise func(*Alert, string), still func(string, string) bool) {
	if len(c.outside) == 0 || still(alertOutside, "host") {
		return
	}
	names := []string{}
	for i, a := range c.outside {
		if i == 5 {
			names = append(names, fmt.Sprintf("and %d more", len(c.outside)-i))
			break
		}
		names = append(names, fmt.Sprintf("%s (PID %d)", a.Name, a.PID))
	}
	raise(&Alert{Kind: alertOutside, Subject: "host", Since: c.now() - OutsideEvery, Detail: fmt.Sprintf(
		"%d agent CLI(s) run outside %s, so nothing limits what they start: %s. Start them with "+
			"agent-coord agent -- CLI, or run agent-coord agent --adopt from them", len(c.outside), AgentsSlice,
		strings.Join(names, ", "))}, "")
}
