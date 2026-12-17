package prcoord

// Collect live work on every host (agent-coord leases; heavy processes on the
// MacBook) into state.json.

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

var (
	collectHostsLease = regexp.MustCompile(`^\s+(L\d+)\s+(held|waiting)\s+([\d.]+)` +
		`(?: cores|-core cap(?:, [\d.]+ used)?)\s+([\d.]+G)\s+(\d+) min\s+(.*)$`)
	collectHostsHostLock = regexp.MustCompile(`^\s+lock\s+(\S+)\s+\d+\s+min\b`)
	collectHostsPidRe    = regexp.MustCompile(`\s*\(pid \d+\).*$`)
	collectHostsFreeRe   = regexp.MustCompile(`\s*--\s*[\d.]+ of \d+ cores free$`)
	collectHostsTagRe    = regexp.MustCompile(`scratch/(certify-[0-9a-f]{9}|rt-[\w-]+|wt-[\w-]+)`)
)

// collectHostsRun runs cmd with a timeout in seconds (patched by tests):
// its output when it succeeds, else "".
var collectHostsRun = func(cmd []string, timeout float64) string {
	p, err := runCapture(context.Background(), cmd, seconds(timeout))
	if err != nil || p.Code != 0 {
		return ""
	}
	return p.Stdout
}

// collectHostsTime is the current Unix time (patched by tests).
var collectHostsTime = UnixNow

// agentCoordStatus is the part of `agent-coord status --json` read here.
type agentCoordStatus struct {
	Leases    *[]agentCoordLease `json:"leases"`
	Queue     []agentCoordLease  `json:"queue"`
	BusyCores *float64           `json:"busy_cores"`
	Locks     json.RawMessage    `json:"locks"` // name -> details
}

type agentCoordLease struct {
	ID                string            `json:"id"`
	Agent             string            `json:"agent"`
	Label             string            `json:"label"`
	Cores             float64           `json:"cores"`
	Mem               float64           `json:"mem"`
	ClaimedMem        *float64          `json:"claimed_mem"`
	Granted           *float64          `json:"granted"`
	Asked             *float64          `json:"asked"`
	Unit              string            `json:"unit"`
	RunUnit           string            `json:"run_unit"`
	ExclusiveWarnings map[string]string `json:"exclusive_warnings"`
	MissingSince      json.RawMessage   `json:"missing_since"`
	Locks             []string          `json:"locks"`
}

// lockNames returns the names of a locks object (or list).
func lockNames(raw json.RawMessage) []string {
	var byName map[string]json.RawMessage
	if json.Unmarshal(raw, &byName) == nil {
		return slices.Collect(maps.Keys(byName))
	}
	var names []string
	_ = json.Unmarshal(raw, &names)
	return names
}

// collectHostsLeases reads a host's agent-coord status; prefix is the ssh
// argv, or nil for the controller.
func collectHostsLeases(prefix []string) *state.Host {
	cmd := []string{"agent-coord", "status", "--json"}
	if prefix != nil {
		cmd = append(append([]string{}, prefix...), "agent-coord status --json")
	}
	out := collectHostsRun(cmd, 30)
	var status agentCoordStatus
	if json.Unmarshal([]byte(out), &status) == nil && status.Leases != nil {
		now := collectHostsTime()
		var rows []state.Lease
		for _, part := range []struct {
			leases []agentCoordLease
			state  string
		}{{*status.Leases, "held"}, {status.Queue, "waiting"}} {
			for _, x := range part.leases {
				mem := x.Mem
				if x.ClaimedMem != nil {
					mem = *x.ClaimedMem
				}
				since := now
				if x.Granted != nil {
					since = *x.Granted
				} else if x.Asked != nil {
					since = *x.Asked
				}
				var warnings []string
				for _, k := range slices.Sorted(maps.Keys(x.ExclusiveWarnings)) {
					warnings = append(warnings, x.ExclusiveWarnings[k])
				}
				rows = append(rows, state.Lease{
					ID:         x.ID,
					State:      part.state,
					Cores:      x.Cores,
					Mem:        FormatFloat(mem/(1024*1024*1024), 1) + "G",
					Minutes:    state.Minutes{N: max(0, roundInt((now-since)/60))},
					Label:      x.Agent + ": " + x.Label,
					Unit:       cmp.Or(x.Unit, x.RunUnit),
					Detached:   x.RunUnit != "",
					Restarting: len(x.MissingSince) > 0,
					Warnings:   warnings,
				})
			}
		}
		locks := lockNames(status.Locks)
		for _, l := range *status.Leases {
			locks = append(locks, l.Locks...)
		}
		slices.Sort(locks)
		summary := ""
		if status.BusyCores != nil {
			summary = "cores busy now (measured): " + strconv.FormatFloat(*status.BusyCores, 'g', 6, 64)
		}
		return &state.Host{Reachable: true, Leases: rows, Locks: slices.Compact(locks), Summary: summary}
	}
	// Old hosts may not accept --json. If they returned text anyway, use it;
	// otherwise retry the legacy command with only a short probe.
	if out == "" {
		cmd = []string{"agent-coord", "status"}
		if prefix != nil {
			cmd = append(append([]string{}, prefix...), "agent-coord status")
		}
		out = collectHostsRun(cmd, 5)
	}
	host := &state.Host{Reachable: out != ""}
	for _, line := range splitLines(out) {
		if strings.Contains(line, "cores busy now") {
			host.Summary = strings.TrimSpace(line)
		}
		if m := collectHostsLease.FindStringSubmatch(line); m != nil {
			label := strings.TrimSpace(collectHostsPidRe.ReplaceAllString(m[6], ""))
			cores, _ := strconv.ParseFloat(m[3], 64)
			minutes, _ := strconv.Atoi(m[5])
			host.Leases = append(host.Leases, state.Lease{
				ID:      m[1],
				State:   m[2],
				Cores:   cores,
				Mem:     m[4],
				Minutes: state.Minutes{N: minutes},
				Label:   collectHostsFreeRe.ReplaceAllString(label, ""),
			})
		}
		if m := collectHostsHostLock.FindStringSubmatch(line); m != nil {
			host.Locks = append(host.Locks, m[1])
		}
	}
	return host
}

// splitFieldsN splits s at runs of white space into at most maxsplit+1
// fields, the last holding the rest of s.
func splitFieldsN(s string, maxsplit int) []string {
	var out []string
	s = strings.TrimLeft(s, " \t\n\r\v\f")
	for s != "" {
		if len(out) == maxsplit {
			out = append(out, strings.TrimRight(s, " \t\n\r\v\f"))
			break
		}
		i := strings.IndexAny(s, " \t\n\r\v\f")
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i])
		s = strings.TrimLeft(s[i:], " \t\n\r\v\f")
	}
	return out
}

func collectHostsProcessProbe(host, probe string, timeout float64) *state.Host {
	alias := P.HostSpec(host).ProcessProbeSSH
	ssh := P.SSH(host)
	if alias != "" && len(ssh) > 0 {
		ssh = append(append([]string{}, ssh[:len(ssh)-1]...), alias)
	}
	cmd := []string{"sh", "-c", probe}
	if len(ssh) > 0 {
		cmd = append(append([]string{}, ssh...), probe)
	}
	out := collectHostsRun(cmd, timeout)
	result := &state.Host{Reachable: out != ""}
	lines := splitLines(out)
	for i := 0; i+1 < len(lines); i++ {
		parts := splitFieldsN(lines[i], 2)
		if len(parts) != 3 {
			continue
		}
		cpu, err := strconv.ParseFloat(parts[0], 64)
		if err != nil || cpu < 50 {
			continue
		}
		command := parts[2]
		label := ""
		if m := collectHostsTagRe.FindStringSubmatch(command); m != nil {
			label = m[1] + ": "
		}
		label += filepath.Base(strings.Fields(command)[0])
		result.Leases = append(result.Leases, state.Lease{
			State:   "running",
			Cores:   roundTo(cpu/100, 1),
			Minutes: state.Minutes{Text: parts[1]},
			Label:   label,
		})
	}
	if len(lines) > 0 {
		if load := strings.TrimSpace(lines[len(lines)-1]); load != "" {
			result.Summary = "load " + load
		}
	}
	if len(result.Leases) > 8 {
		result.Leases = result.Leases[:8]
	}
	return result
}

func collectHostsMain(args []string) int {
	hosts := map[string]*state.Host{}
	var controller *state.Host
	for _, host := range P.Cfg.Hosts {
		key := host.Key
		switch {
		case host.AgentCoord:
			if ssh := P.SSH(key); len(ssh) > 0 {
				hosts[key] = collectHostsLeases(ssh)
			} else {
				if controller == nil {
					controller = collectHostsLeases(nil)
				}
				hosts[key] = controller
			}
			if !hosts[key].Reachable && host.ProcessProbe != "" {
				probe := collectHostsProcessProbe(key, host.ProcessProbe, 5)
				probe.ActivityKnown = new(false)
				hosts[key] = probe
			}
		case host.ProcessProbe != "":
			hosts[key] = collectHostsProcessProbe(key, host.ProcessProbe, 40)
		default:
			hosts[key] = &state.Host{Reachable: P.Reachable(key)}
		}
	}
	if controller == nil && len(hosts) > 0 {
		controller = collectHostsLeases(nil)
	}
	agents := collectHostsAgents(hosts)
	return fail(updateState(func(s *state.State) error {
		agents.apply(s)
		s.Hosts = hosts
		s.ControllerLocks = nil
		if controller != nil {
			s.ControllerLocks = controller.Locks
		}
		now := collectHostsTime()
		s.HostsAt = Strftime("%Y-%m-%d %H:%M:%S", FromUnix(now))
		coordDeriveMachines(s, P.Cfg.Hosts, hostActivityUpdateIdle(s, P, &now))
		return nil
	}))
}

func init() { registerCommand("hosts", collectHostsMain) }
