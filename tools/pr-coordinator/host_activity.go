package main

// Track idle episodes from the host collector and dashboard work records.

import (
	"strings"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
)

func hostActivityProbeWindow(project *Project) float64 {
	// Allow for serial probes (up to 40 seconds each) and collector scheduling.
	return float64(40*len(project.Cfg.Hosts)) + 3*project.Cfg.Loops.CollectSeconds
}

// hostActivityBusyHosts returns the set of busy host keys.
func hostActivityBusyHosts(state *Map, hosts []*config.Host) map[string]bool {
	active := map[string]bool{}
	for _, name := range state.List("controller_locks") {
		active[casefold(Str(name))] = true
	}
	for _, r := range state.List("agents") {
		row, _ := r.(*Map)
		if row == nil {
			continue
		}
		status := row.Str("status")
		if Truthy(row.Get("machine")) && (status == "working" || status == "waiting") {
			active[casefold(strings.TrimSpace(row.Str("machine")))] = true
		}
	}
	running := map[string]bool{}
	for _, kind := range []string{"certs", "runs"} {
		for _, r := range state.List(kind) {
			row, _ := r.(*Map)
			if row.Str("status") == "running" {
				running[Str(row.Get("host"))] = true
			}
		}
	}
	live := state.Map("hosts")
	busy := map[string]bool{}
	for _, spec := range hosts {
		key := spec.Key
		if running[key] {
			busy[key] = true
			continue
		}
		aliases := append([]string{key, spec.Display, spec.SSH, spec.ProcessProbeSSH}, spec.Aliases...)
		hit := false
		for _, alias := range aliases {
			if alias != "" && active[casefold(strings.TrimSpace(alias))] {
				hit = true
			}
		}
		if !hit {
			for _, l := range live.Map(key).List("leases") {
				row, _ := l.(*Map)
				st := row.Str("state")
				if st == "held" || st == "running" || row.Truthy("detached") {
					hit = true
				}
			}
		}
		if hit {
			busy[key] = true
		}
	}
	return busy
}

// hostActivityUpdateIdle is called under the state lock. Only a fresh host
// probe (observedAt != nil) can start the clock.
func hostActivityUpdateIdle(state *Map, project *Project, observedAt *float64) map[string]bool {
	hosts := project.Cfg.Hosts
	busy := hostActivityBusyHosts(state, hosts)
	idle, ok := state.Get("host_idle").(*Map)
	if !ok {
		idle = NewMap()
		state.Set("host_idle", idle)
	}
	for _, key := range idle.Keys() {
		if _, configured := project.Host(key); !configured || busy[key] {
			idle.Delete(key)
		}
	}
	if observedAt != nil {
		at := *observedAt
		previous, hasPrev := AsFloat(state.Get("hosts_observed_at"))
		if state.Get("hosts_observed_at") == nil || !hasPrev || !(0 <= at-previous && at-previous <= hostActivityProbeWindow(project)) {
			for _, k := range idle.Keys() {
				idle.Map(k).Delete("since")
			}
		}
		state.Set("hosts_observed_at", at)
		for _, key := range project.HostKeys() {
			if busy[key] {
				continue
			}
			observation := state.Map("hosts").Map(key)
			if observation.Truthy("reachable") && Truthy(observation.GetOr("activity_known", true)) {
				episode, ok := idle.Get(key).(*Map)
				if !ok {
					episode = NewMap()
					idle.Set(key, episode)
				}
				if !episode.Has("since") {
					episode.Set("since", at)
					episode.SetDefault("id", UUID4Hex())
				}
			} else if idle.Has(key) {
				// Losing contact breaks the timer, but does not re-arm an alert.
				idle.Map(key).Delete("since")
			}
		}
	}
	return busy
}

// casefold approximates str.casefold for the ASCII names used here.
func casefold(s string) string { return strings.ToLower(s) }
