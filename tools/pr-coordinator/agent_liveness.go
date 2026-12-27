package prcoord

// Whether the agents that remote-agent started still run, asked of the
// launcher (tmux, or the Windows agent folders) rather than of the agents: a
// crashed agent reports nothing.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// agentProbeTmux lists "SESSION WINDOW" after a marker that tells an empty
// list from a failed call.
const agentProbeTmux = `command -v tmux >/dev/null || exit 3
echo PRCOORD-TMUX
tmux list-windows -a -F "#{session_name} #{window_name}" 2>/dev/null
exit 0`

// agentWorking reports an agent that says it works or waits.
func agentWorking(g *state.Agent) bool { return g.Status == "working" || g.Status == "waiting" }

// agentStale reports a working agent whose last sign of life, its own report
// or its launcher's, is older than events.agent_stale_hours.
func agentStale(g *state.Agent, cfg *config.Config) bool {
	if cfg == nil || cfg.Events.AgentStaleHours <= 0 || !agentWorking(g) {
		return false
	}
	last, err := time.ParseInLocation("2006-01-02 15:04", g.At, time.Local)
	if err != nil {
		return false
	}
	if g.SeenAt != nil && FromUnix(*g.SeenAt).After(last) {
		last = FromUnix(*g.SeenAt)
	}
	return app.Clock.Now().Sub(last).Hours() > cfg.Events.AgentStaleHours
}

// recordAgentLaunch records that remote-agent started the agent on host.
func recordAgentLaunch(name, host string) {
	recordState(func(s *state.State) {
		at := UnixNow()
		for i := range s.Agents {
			if g := &s.Agents[i]; g.Name == name {
				g.LaunchHost, g.LaunchedAt, g.SeenAt = host, &at, nil
			}
		}
	})
}

// agentLaunched reports an agent whose launcher can tell whether it runs: one
// that remote-agent started on the machine it last reported.
func agentLaunched(g *state.Agent) bool {
	if !agentWorking(g) && g.Status != "starting" || g.LaunchHost == "" || g.LaunchedAt == nil {
		return false
	}
	names := []string{g.LaunchHost}
	if spec, ok := P.Host(g.LaunchHost); ok {
		names = append(names, hostNames(spec)...)
	}
	machine := casefold(strings.TrimSpace(g.Machine))
	return slices.ContainsFunc(names, func(name string) bool { return name != "" && casefold(strings.TrimSpace(name)) == machine })
}

// agentProbe is what the launchers said at a time: for each host that
// answered, the names it knows (true: running, false: it cannot tell).
type agentProbe struct {
	at    float64
	names map[string]map[string]bool
}

// collectHostsAgents asks the reachable hosts that should run agents. A host
// that does not answer is left out. Each unique host is probed at most once
// (bounded parallel pool of 16), even when multiple agents share a dead host.
func collectHostsAgents(hosts map[string]*state.Host) *agentProbe {
	probe := &agentProbe{at: collectHostsTime(), names: map[string]map[string]bool{}}
	s, err := loadState()
	if err != nil {
		return probe
	}
	type target struct {
		key     string
		windows bool
	}
	seen := map[string]bool{}
	var targets []target
	for i := range s.Agents {
		g := &s.Agents[i]
		key := g.LaunchHost
		if seen[key] || !agentLaunched(g) || hosts[key] == nil || !hosts[key].Reachable {
			continue
		}
		spec, ok := P.Host(key)
		if !ok || spec.SSH == "" {
			continue
		}
		seen[key] = true
		targets = append(targets, target{key: key, windows: spec.Windows})
	}
	if len(targets) == 0 {
		return probe
	}
	if len(targets) == 1 {
		if names := agentProbeHost(targets[0].key, targets[0].windows); names != nil {
			probe.names[targets[0].key] = names
		}
		return probe
	}
	results := make([]map[string]bool, len(targets))
	workers := min(len(targets), collectHostsConcurrency)
	jobs := make(chan int, len(targets))
	for i := range targets {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				results[i] = agentProbeHost(targets[i].key, targets[i].windows)
			}
		}()
	}
	wg.Wait()
	for i, t := range targets {
		if results[i] != nil {
			probe.names[t.key] = results[i]
		}
	}
	return probe
}

// agentProbeHost returns the agents on a host, or nil when it cannot tell.
func agentProbeHost(host string, windows bool) map[string]bool {
	names := map[string]bool{}
	if windows {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		root, err := remoteAgentsWindowsAgentRoot(host)
		if err != nil {
			return nil
		}
		list, err := remoteAgentsWindowsListAgents(ctx, host, root, "")
		if err != nil {
			return nil
		}
		for _, a := range list.Agents {
			switch current := a.State(); {
			case current == "running":
				names[a.Name] = true
			case current == "starting" || a.Untrusted != "":
				names[a.Name] = false
			}
		}
		return names
	}
	cmd, _, err := hostCommand(host, []string{"bash", "-c", agentProbeTmux}, "")
	if err != nil {
		return nil
	}
	_, list, ok := strings.Cut(collectHostsRun(cmd, 20), "PRCOORD-TMUX\n")
	if !ok {
		return nil
	}
	for _, line := range splitLines(list) {
		for _, field := range strings.Fields(line) {
			if name, ok := strings.CutPrefix(field, "agent-"); ok {
				names[name] = true
			}
		}
	}
	return names
}

// apply records the agents the launchers saw, and marks those that are gone
// without having reported an end as lost.
func (p *agentProbe) apply(s *state.State) {
	for i := range s.Agents {
		g := &s.Agents[i]
		names := p.names[g.LaunchHost]
		if names == nil || !agentLaunched(g) || *g.LaunchedAt >= p.at {
			continue
		}
		// tmux writes "_" for "." in a session name.
		running, known := names[g.Name]
		if !known {
			running, known = names[strings.ReplaceAll(g.Name, ".", "_")]
		}
		switch {
		case running:
			g.SeenAt = &p.at
		case !known:
			g.Status, g.At = "lost", Now()
			applyLog(s, fmt.Sprintf("agent %s is no longer running on %s and reported no end", g.Name, g.LaunchHost))
		}
	}
}
