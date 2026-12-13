package main

// Collect live work on every host (agent-coord leases; heavy processes on the
// MacBook) into state.json (collect_hosts.py).

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	collectHostsLease = regexp.MustCompile(`^\s+(L\d+)\s+(held|waiting)\s+([\d.]+)` +
		`(?: cores|-core cap(?:, [\d.]+ used)?)\s+([\d.]+G)\s+(\d+) min\s+(.*)$`)
	collectHostsHostLock = regexp.MustCompile(`^\s+lock\s+(\S+)\s+\d+\s+min\b`)
	collectHostsPidRe    = regexp.MustCompile(`\s*\(pid \d+\).*$`)
	collectHostsFreeRe   = regexp.MustCompile(`\s*--\s*[\d.]+ of \d+ cores free$`)
	collectHostsTagRe    = regexp.MustCompile(`scratch/(certify-[0-9a-f]{9}|rt-[\w-]+|wt-[\w-]+)`)
)

// collectHostsRun is run(cmd, timeout) (patched by tests): stdout on
// success, "" on failure, OSError or timeout.
var collectHostsRun = func(cmd []string, timeout float64) string {
	var out string
	Try(func() {
		r := Run(cmd, RunOpts{Capture: true, Timeout: timeout})
		if r.Code == 0 {
			out = r.Stdout
		}
	}, "OSError", "TimeoutExpired")
	return out
}

// collectHostsTime is time.time (patched by tests).
var collectHostsTime = UnixNow

// pyFormatG is f"{x:g}".
func pyFormatG(v any) string {
	f, _ := AsFloat(v)
	return strconv.FormatFloat(f, 'g', 6, 64)
}

// collectHostsLeases reads a host's agent-coord status; prefix is the ssh
// argv, or nil for the controller.
func collectHostsLeases(prefix []string) *Map {
	cmd := []string{"agent-coord", "status", "--json"}
	if prefix != nil {
		cmd = append(append([]string{}, prefix...), "agent-coord status --json")
	}
	out := collectHostsRun(cmd, 30)
	snapshot, _ := JSONLoadsString(out)
	if sm, ok := snapshot.(*Map); ok {
		if _, isList := sm.Get("leases").([]any); isList {
			now := collectHostsTime()
			rows := []any{}
			for _, ks := range [][2]string{{"leases", "held"}, {"queue", "waiting"}} {
				for _, item := range eventsIter(sm.GetOr(ks[0], []any{})) {
					x := item.(*Map)
					id := Idx(x, "id")
					cores := Idx(x, "cores")
					memV := Idx(x, "mem")
					if x.Has("claimed_mem") {
						memV = x.Get("claimed_mem")
					}
					mem, _ := AsFloat(memV)
					granted := x.GetOr("granted", x.GetOr("asked", now))
					g, _ := AsFloat(granted)
					minutes := max(0, PyRoundInt((now-g)/60))
					unit := x.Get("unit")
					if !Truthy(unit) {
						unit = x.Get("run_unit")
					}
					warnings := []any{}
					if w, ok := x.GetOr("exclusive_warnings", NewMap()).(*Map); ok {
						warnings = w.Values()
					}
					rows = append(rows, NewMap(
						"id", id,
						"state", ks[1],
						"cores", cores,
						"mem", FormatFloat(mem/(1024*1024*1024), 1)+"G",
						"minutes", minutes,
						"label", fmt.Sprintf("%s: %s", PyStr(Idx(x, "agent")), PyStr(Idx(x, "label"))),
						"unit", unit,
						"detached", x.Truthy("run_unit"),
						"restarting", x.Has("missing_since"),
						"warnings", warnings,
					))
				}
			}
			busy := sm.Get("busy_cores")
			names := map[string]bool{}
			for _, n := range eventsIter(sm.GetOr("locks", NewMap())) {
				names[PyStr(n)] = true
			}
			for _, l := range sm.List("leases") {
				for _, n := range eventsIter(eventsGetOr(l, "locks", []any{})) {
					names[PyStr(n)] = true
				}
			}
			locks := make([]string, 0, len(names))
			for n := range names {
				locks = append(locks, n)
			}
			sort.Strings(locks)
			summary := ""
			if busy != nil {
				summary = "cores busy now (measured): " + pyFormatG(busy)
			}
			return NewMap("leases", rows, "locks", ToAny(locks), "summary", summary, "reachable", true)
		}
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
	rows := []any{}
	summary := ""
	for _, line := range splitLines(out) {
		if strings.Contains(line, "cores busy now") {
			summary = strings.TrimSpace(line)
		}
		if m := collectHostsLease.FindStringSubmatch(line); m != nil {
			label := strings.TrimSpace(collectHostsPidRe.ReplaceAllString(m[6], ""))
			label = collectHostsFreeRe.ReplaceAllString(label, "")
			rows = append(rows, NewMap(
				"id", m[1],
				"state", m[2],
				"cores", PyFloat(m[3]),
				"mem", m[4],
				"minutes", PyInt(m[5]),
				"label", label,
			))
		}
	}
	locks := []any{}
	for _, line := range splitLines(out) {
		if m := collectHostsHostLock.FindStringSubmatch(line); m != nil {
			locks = append(locks, m[1])
		}
	}
	return NewMap("leases", rows, "locks", locks, "summary", summary, "reachable", out != "")
}

// pySplitN is str.split(None, maxsplit).
func pySplitN(s string, maxsplit int) []string {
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

func collectHostsProcessProbe(host, probe string, timeout float64) *Map {
	alias := P.Hosts.Map(host).Get("process_probe_ssh")
	ssh := P.SSH(host)
	if Truthy(alias) && len(ssh) > 0 {
		ssh = append(append([]string{}, ssh[:len(ssh)-1]...), PyStr(alias))
	}
	cmd := []string{"sh", "-c", probe}
	if len(ssh) > 0 {
		cmd = append(append([]string{}, ssh...), probe)
	}
	out := collectHostsRun(cmd, timeout)
	rows := []any{}
	lines := splitLines(out)
	for i := 0; i+1 < len(lines); i++ {
		parts := pySplitN(lines[i], 2)
		if len(parts) != 3 {
			continue
		}
		cpu, err := TryValue(func() float64 { return PyFloat(parts[0]) }, "ValueError")
		if err != nil {
			continue
		}
		if cpu >= 50 {
			command := parts[2]
			label := ""
			if m := collectHostsTagRe.FindStringSubmatch(command); m != nil {
				label = m[1] + ": "
			}
			label += filepath.Base(strings.Fields(command)[0])
			rows = append(rows, NewMap(
				"state", "running",
				"cores", PyRound(cpu/100, 1),
				"minutes", parts[1],
				"label", label,
			))
		}
	}
	load := ""
	if len(lines) > 0 {
		load = strings.TrimSpace(lines[len(lines)-1])
	}
	summary := ""
	if load != "" {
		summary = "load " + load
	}
	if len(rows) > 8 {
		rows = rows[:8]
	}
	return NewMap("leases", rows, "summary", summary, "reachable", out != "")
}

func collectHostsMain(args []string) int {
	hosts := NewMap()
	var controller *Map
	for _, key := range P.Hosts.Keys() {
		host := P.Hosts.Map(key)
		switch {
		case host.Truthy("agent_coord"):
			if ssh := P.SSH(key); len(ssh) > 0 {
				hosts.Set(key, collectHostsLeases(ssh))
			} else {
				if controller == nil {
					controller = collectHostsLeases(nil)
				}
				hosts.Set(key, controller)
			}
			if !Truthy(Idx(hosts, key, "reachable")) && host.Truthy("process_probe") {
				probe := collectHostsProcessProbe(key, PyStr(host.Get("process_probe")), 5)
				probe.Set("activity_known", false)
				hosts.Set(key, probe)
			}
		case host.Truthy("process_probe"):
			hosts.Set(key, collectHostsProcessProbe(key, PyStr(host.Get("process_probe")), 40))
		default:
			hosts.Set(key, NewMap("reachable", P.Reachable(key)))
		}
	}
	if controller == nil && hosts.Len() > 0 {
		controller = collectHostsLeases(nil)
	}
	release := LockPath(filepath.Join(P.Data, "state.lock"), true)
	defer release()
	path := filepath.Join(P.Data, "state.json")
	state, ok := Load(path, nil).(*Map)
	if !ok {
		state = NewMap("prs", []any{}, "machines", []any{}, "log", []any{})
	}
	state.Set("hosts", hosts)
	state.Set("controller_locks", controller.GetOr("locks", []any{}))
	now := collectHostsTime()
	state.Set("hosts_at", Strftime("%Y-%m-%d %H:%M:%S", FromUnix(now)))
	coordDeriveMachines(state, P.Hosts, hostActivityUpdateIdle(state, P, &now))
	Save(path, state)
	return 0
}

func init() { registerCommand("hosts", collectHostsMain) }
