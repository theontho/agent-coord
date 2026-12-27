package prcoord

// Track idle episodes from the host collector and dashboard work records.

import (
	"cmp"
	"strings"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func hostActivityProbeWindow(project *Project) float64 {
	// Allow for bounded parallel probes (up to 40 seconds per batch) and collector scheduling.
	batches := (len(project.Cfg.Hosts) + collectHostsConcurrency - 1) / collectHostsConcurrency
	return float64(40*batches) + 3*project.Cfg.Loops.CollectSeconds
}

// hostNames are the names an agent may report its machine by ("" for some).
func hostNames(spec *config.Host) []string {
	return append([]string{spec.Key, spec.Display, spec.SSH, spec.ProcessProbeSSH}, spec.Aliases...)
}

// hostActivityBusyHosts returns the set of busy host keys.
func hostActivityBusyHosts(s *state.State, cfg *config.Config) map[string]bool {
	var hosts []*config.Host
	if cfg != nil {
		hosts = cfg.Hosts
	}
	active := map[string]bool{}
	for _, name := range s.ControllerLocks {
		active[casefold(name)] = true
	}
	for i := range s.Agents {
		if g := &s.Agents[i]; g.Machine != "" && agentWorking(g) && !agentStale(g, cfg) {
			active[casefold(strings.TrimSpace(g.Machine))] = true
		}
	}
	running := map[string]bool{}
	for _, c := range s.Certs {
		if c.Status == "running" {
			running[c.Host] = true
		}
	}
	for _, r := range s.Runs {
		if r.Status == "running" {
			running[r.Host] = true
		}
	}
	busy := map[string]bool{}
	for _, spec := range hosts {
		key := spec.Key
		if running[key] {
			busy[key] = true
			continue
		}
		for _, alias := range hostNames(spec) {
			if alias != "" && active[casefold(strings.TrimSpace(alias))] {
				busy[key] = true
			}
		}
		if probe := s.Hosts[key]; probe != nil {
			for _, l := range probe.Leases {
				if l.State == "held" || l.State == "running" || l.Detached {
					busy[key] = true
				}
			}
		}
	}
	return busy
}

// hostActivityUpdateIdle updates the hosts' idle episodes and returns the
// busy hosts; it is called under the state lock. Only a fresh host probe
// (observedAt != nil) can start an episode's clock.
func hostActivityUpdateIdle(s *state.State, project *Project, observedAt *float64) map[string]bool {
	busy := hostActivityBusyHosts(s, project.Cfg)
	if s.HostIdle == nil {
		s.HostIdle = map[string]*state.IdleEpisode{}
	}
	idle := s.HostIdle
	for key, episode := range idle {
		if _, configured := project.Host(key); !configured || busy[key] || episode == nil {
			delete(idle, key)
		}
	}
	if observedAt == nil {
		return busy
	}
	at := *observedAt
	if previous := s.HostsObservedAt; previous == nil || !(0 <= at-*previous && at-*previous <= hostActivityProbeWindow(project)) {
		for _, episode := range idle {
			episode.Since = nil
		}
	}
	s.HostsObservedAt = &at
	for _, key := range project.HostKeys() {
		if busy[key] {
			continue
		}
		if probe := s.Hosts[key]; probe != nil && probe.Reachable && probe.Activity() {
			episode := idle[key]
			if episode == nil {
				episode = &state.IdleEpisode{}
				idle[key] = episode
			}
			if episode.Since == nil {
				episode.Since = &at
				episode.ID = cmp.Or(episode.ID, UUID4Hex())
			}
		} else if episode := idle[key]; episode != nil {
			// Losing contact breaks the timer, but does not re-arm an alert.
			episode.Since = nil
		}
	}
	return busy
}

// casefold folds case for caseless comparison of the ASCII names used here.
func casefold(s string) string { return strings.ToLower(s) }
