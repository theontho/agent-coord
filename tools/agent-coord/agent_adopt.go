package main

// agent-coord agent --adopt / --status: move an agent CLI that is already
// running, with its current process tree, into its own scope in
// agents.slice (Linux), or say whether it is there. Adopting never disturbs
// the agent: when it cannot move it, it says why in one line and exits 0.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const agentAdoptHelp = `usage: agent-coord agent --adopt [--pid PID] [--name NAME] [--as AGENT] [--quiet] [--strict]
       agent-coord agent --status [--pid PID] [--json]

--adopt moves an agent CLI that is already running (and every process of its
current tree in the same cgroup) into a new scope agent-NAME-PID.scope in
agents.slice, the Linux slice with the shared RAM ceiling for agent sessions,
as "agent-coord agent -- CMD" would have placed it. Children it forks later
are placed there too. Run it from the agent (a session-start hook, or a
command the agent runs): the agent is the nearest ancestor that is not a
shell or a wrapper such as env, timeout or nice, stopping at tmux, screen,
sshd, sudo, systemd and a shell that leads its session. --pid names it
instead. NAME defaults to the process's name.

Nothing is moved when the agent already runs in agents.slice or a lease
scope. When it cannot be moved (macOS, Windows, no systemd user manager or
cgroup v2, or systemd refuses), it prints one line and exits 0, so a hook
never fails; --strict exits 1 instead. --quiet prints nothing on success and
each failure reason once. The agent is also recorded with the service (name
from --as, default: $AGENT_COORD_AS, else the worktree's folder name), so
"agent-coord agents" lists it with its PID.

--status exits 0 when the agent runs in agents.slice or a lease scope, 1 when
it does not, and 2 where there is no agents.slice (not Linux, or no cgroup v2).
`

// Hooks replaced in tests.
var (
	agentProcRoot = "/proc"
	agentBusCall  = probeCommand // runs busctl or gdbus
	agentRegister = registerAdopted
	agentSettle   = time.Second // how long a move may take to show in /proc
)

type adoptArgs struct {
	adopt, status, quiet, strict, json bool
	pid                                int
	name, as                           string
}

// isAdoptCall tells whether "agent" was given --adopt or --status (before
// any CMD).
func isAdoptCall(argv []string) bool {
	for i := 0; i < len(argv); i++ {
		switch arg := argv[i]; {
		case arg == "--adopt" || arg == "--status":
			return true
		case arg == "--name" || arg == "--pid" || arg == "--as":
			i++
		case arg == "--" || !looksLikeOption(arg):
			return false
		}
	}
	return false
}

func parseAdoptArgs(argv []string) (adoptArgs, error) {
	var a adoptArgs
	for i := 0; i < len(argv); i++ {
		arg, value, hasValue := argv[i], "", false
		if k, v, ok := strings.Cut(arg, "="); ok && strings.HasPrefix(k, "--") {
			arg, value, hasValue = k, v, true
		}
		takeValue := func() (string, error) {
			if hasValue {
				return value, nil
			}
			if i+1 >= len(argv) {
				return "", fmt.Errorf("argument %s: expected one argument", arg)
			}
			i++
			return argv[i], nil
		}
		var err error
		switch arg {
		case "--adopt":
			a.adopt = true
		case "--status":
			a.status = true
		case "-q", "--quiet":
			a.quiet = true
		case "--strict":
			a.strict = true
		case "--json":
			a.json = true
		case "-h", "--help":
			return a, errHelp
		case "--name":
			a.name, err = takeValue()
		case "--as":
			a.as, err = takeValue()
		case "--pid":
			var v string
			if v, err = takeValue(); err == nil {
				if a.pid, err = strconv.Atoi(v); err != nil || a.pid <= 0 {
					err = fmt.Errorf("argument --pid: not a process ID: %s", v)
				}
			}
		default:
			return a, fmt.Errorf("unrecognized arguments: %s", argv[i])
		}
		if err != nil {
			return a, err
		}
	}
	if a.adopt == a.status {
		return a, errors.New("give one of --adopt or --status")
	}
	if a.json && !a.status {
		return a, errors.New("--json goes with --status")
	}
	return a, nil
}

func cmdAgentAdopt(argv []string) int {
	a, err := parseAdoptArgs(argv)
	if errors.Is(err, errHelp) {
		fmt.Fprint(stdout, agentAdoptHelp)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "usage: agent-coord agent --adopt|--status [--pid PID] [--name NAME]\nagent-coord agent: error: %v\n", err)
		return 2
	}
	if a.status {
		return agentStatus(a)
	}
	return agentAdopt(a)
}

// procInfo is what /proc/PID/stat says about a process.
type procInfo struct {
	pid, ppid, sid int
	comm           string
}

func readProcInfo(pid int) (procInfo, bool) {
	data, err := os.ReadFile(filepath.Join(agentProcRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return procInfo{}, false
	}
	text := string(data)
	open, end := strings.IndexByte(text, '('), strings.LastIndexByte(text, ')')
	if open < 0 || end < open {
		return procInfo{}, false
	}
	fields := strings.Fields(text[end+1:]) // state ppid pgrp session ...
	if len(fields) < 4 {
		return procInfo{}, false
	}
	ppid, _ := strconv.Atoi(fields[1])
	sid, _ := strconv.Atoi(fields[3])
	return procInfo{pid: pid, ppid: ppid, sid: sid, comm: text[open+1 : end]}, true
}

func procCgroupPath(pid int) string {
	return cgroupV2Path(filepath.Join(agentProcRoot, strconv.Itoa(pid), "cgroup"))
}

// Process names (as in /proc/PID/comm, at most 15 bytes) passed over on the
// way up to the agent, and those where the search stops.
var (
	adoptWrappers = map[string]bool{
		"sh": true, "bash": true, "dash": true, "zsh": true, "fish": true, "ksh": true, "mksh": true,
		"tcsh": true, "csh": true, "nu": true, "xonsh": true, "elvish": true, "busybox": true,
		"env": true, "timeout": true, "nice": true, "ionice": true, "nohup": true, "stdbuf": true,
		"setsid": true, "chrt": true, "taskset": true, "time": true, "flock": true,
		"agent-coord": true, "mise": true, "direnv": true,
	}
	adoptStops = map[string]bool{
		"tmux": true, "screen": true, "SCREEN": true, "zellij": true, "abduco": true, "dtach": true,
		"sshd": true, "sshd-session": true, "mosh-server": true, "systemd": true, "init": true,
		"login": true, "su": true, "sudo": true, "sudo-rs": true, "doas": true, "run0": true,
	}
)

// chooseAgent finds the agent among the ancestors of this process.
func chooseAgent() (procInfo, error) {
	self, ok := readProcInfo(getpid())
	if !ok {
		return procInfo{}, fmt.Errorf("cannot read %s/%d/stat", agentProcRoot, getpid())
	}
	pid := self.ppid
	for range 64 {
		p, ok := readProcInfo(pid)
		switch {
		case !ok:
			return procInfo{}, fmt.Errorf("cannot read %s/%d/stat", agentProcRoot, pid)
		case pid <= 1 || adoptStops[p.comm] || strings.HasPrefix(p.comm, "tmux"):
			return procInfo{}, fmt.Errorf("no agent CLI among this command's ancestors (reached %s, pid %d); name it with --pid", p.comm, pid)
		case adoptWrappers[strings.TrimPrefix(p.comm, "-")]:
			if p.pid == p.sid {
				return procInfo{}, fmt.Errorf("no agent CLI among this command's ancestors (reached %s, pid %d, which leads its session); name it with --pid", p.comm, pid)
			}
			pid = p.ppid
		default:
			return p, nil
		}
	}
	return procInfo{}, errors.New("no agent CLI among this command's ancestors; name it with --pid")
}

// adoptTree is root and its descendants that share root's cgroup: those in
// a lease scope or a service of their own stay where they are.
func adoptTree(root procInfo, group string) []int {
	if pids, ok := adoptTreeFromCgroupProcs(root, group); ok {
		return pids
	}
	entries, _ := os.ReadDir(agentProcRoot)
	children := map[int][]int{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if p, ok := readProcInfo(pid); ok {
			children[p.ppid] = append(children[p.ppid], pid)
		}
	}
	pids := []int{root.pid}
	seen := map[int]bool{root.pid: true}
	for queue := []int{root.pid}; len(queue) > 0; queue = queue[1:] {
		for _, child := range children[queue[0]] {
			if seen[child] {
				continue
			}
			seen[child] = true
			queue = append(queue, child)
			if procCgroupPath(child) == group {
				pids = append(pids, child)
			}
		}
	}
	sort.Ints(pids[1:])
	return pids
}

// adoptTreeFromCgroupProcs reads <CgroupRoot>/<group>/cgroup.procs so only
// processes in root's cgroup are statted, avoiding a full /proc scan. Falls
// back (ok=false) when cgroup.procs is unavailable or does not list root.
func adoptTreeFromCgroupProcs(root procInfo, group string) ([]int, bool) {
	if group == "" {
		return nil, false
	}
	path := filepath.Join(CgroupRoot, filepath.FromSlash(strings.TrimLeft(group, "/")), "cgroup.procs")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	inGroup := map[int]bool{}
	for _, f := range strings.Fields(string(data)) {
		if pid, err := strconv.Atoi(f); err == nil && pid > 0 {
			inGroup[pid] = true
		}
	}
	if !inGroup[root.pid] {
		return nil, false
	}
	children := make(map[int][]int, len(inGroup))
	var outsideParents []int
	for pid := range inGroup {
		p, ok := readProcInfo(pid)
		if !ok {
			continue
		}
		children[p.ppid] = append(children[p.ppid], pid)
		if pid != root.pid && p.ppid > 1 && !inGroup[p.ppid] {
			outsideParents = append(outsideParents, p.ppid)
		}
	}
	if len(outsideParents) > 0 {
		visitedAnc := make(map[int]bool, len(outsideParents))
		for _, start := range outsideParents {
			for cur := start; cur > 1 && !inGroup[cur] && !visitedAnc[cur]; {
				visitedAnc[cur] = true
				anc, ok := readProcInfo(cur)
				if !ok {
					break
				}
				children[anc.ppid] = append(children[anc.ppid], cur)
				cur = anc.ppid
			}
		}
	}
	pids := []int{root.pid}
	seen := map[int]bool{root.pid: true}
	for queue := []int{root.pid}; len(queue) > 0; queue = queue[1:] {
		for _, child := range children[queue[0]] {
			if seen[child] {
				continue
			}
			seen[child] = true
			queue = append(queue, child)
			if inGroup[child] && procCgroupPath(child) == group {
				pids = append(pids, child)
			}
		}
	}
	sort.Ints(pids[1:])
	return pids, true
}

// adoptSupport is why there is no agents.slice to check or move into here,
// or "".
func adoptSupport() string {
	if goos != "linux" {
		return "no agents.slice on " + goos + " (Linux only)"
	}
	if _, err := os.Stat(filepath.Join(CgroupRoot, "cgroup.controllers")); err != nil {
		return "no cgroup v2 hierarchy at " + CgroupRoot
	}
	return ""
}

// target is the process to check or move: --pid, or the caller's agent.
func (a adoptArgs) target() (procInfo, string, error) {
	var p procInfo
	if a.pid > 0 {
		var ok bool
		if p, ok = readProcInfo(a.pid); !ok {
			return p, "", fmt.Errorf("no process %d", a.pid)
		}
	} else {
		var err error
		if p, err = chooseAgent(); err != nil {
			return p, "", err
		}
	}
	name := a.name
	if name == "" {
		name = p.comm
	}
	return p, name, nil
}

func agentStatus(a adoptArgs) int {
	report := map[string]any{"supported": true}
	code := func(c int, line string) int {
		if a.json {
			report["in_slice"] = c == 0
			data, _ := json.Marshal(report)
			fmt.Fprintln(stdout, string(data))
		} else {
			fmt.Fprintln(stdout, line)
		}
		return c
	}
	if reason := adoptSupport(); reason != "" {
		report["supported"], report["reason"] = false, reason
		return code(2, "agent-coord agent: "+reason)
	}
	p, name, err := a.target()
	if err != nil {
		report["reason"] = err.Error()
		return code(1, "agent-coord agent: "+err.Error())
	}
	group := procCgroupPath(p.pid)
	report["pid"], report["name"], report["cgroup"] = p.pid, name, group
	if agentPlaced(group) {
		return code(0, fmt.Sprintf("%s (pid %d) runs in %s", name, p.pid, group))
	}
	return code(1, fmt.Sprintf("%s (pid %d) runs outside agents.slice, in %s", name, p.pid, group))
}

func agentAdopt(a adoptArgs) int {
	fail := func(reason string) int {
		if a.quiet {
			warnAgentOnce(reason)
		} else {
			fmt.Fprintf(stderr, "agent-coord agent: running without agents.slice: %s\n", reason)
		}
		if a.strict {
			return 1
		}
		return 0
	}
	say := func(format string, args ...any) {
		if !a.quiet {
			fmt.Fprintf(stdout, "agent-coord agent: "+format+"\n", args...)
		}
	}
	if reason := adoptSupport(); reason != "" {
		return fail(reason)
	}
	p, name, err := a.target()
	if err != nil {
		return fail(err.Error())
	}
	defer func() { // after the move: the agent is never kept waiting on the service
		as := a.as
		if as == "" {
			as = defaultAgent()
		}
		agentRegister(as, name, p.pid)
	}()
	group := procCgroupPath(p.pid)
	switch {
	case group == "":
		return fail(fmt.Sprintf("%s (pid %d) has no cgroup v2 path", name, p.pid))
	case agentPlaced(group):
		say("%s (pid %d) already runs in %s", name, p.pid, group)
		return 0
	case strings.HasSuffix(group, "/init.scope") || strings.HasSuffix(group, "/agent-coord.service"):
		return fail(fmt.Sprintf("%s (pid %d) is in %s, which is not moved", name, p.pid, group))
	}
	bus, err := agentUserBus()
	if err != nil {
		return fail(err.Error())
	}
	unit := agentUnitName(name, p.pid)
	pids := adoptTree(p, group)
	say("adopting %s (pid %d, %d process(es) in %s)", name, p.pid, len(pids), group)
	if err := startAdoptScope(bus, unit+".scope", pids, fmt.Sprintf("%s (adopted by agent-coord)", name)); err != nil {
		return fail("systemd could not place it in agents.slice (" + err.Error() + ")")
	}
	want := "/agents.slice/" + unit + ".scope"
	deadline := time.Now().Add(agentSettle)
	for {
		now := procCgroupPath(p.pid)
		if strings.HasSuffix(now, want) {
			say("moved %s (pid %d) into %s", name, p.pid, now)
			return 0
		}
		if time.Now().After(deadline) {
			return fail(fmt.Sprintf("systemd took the scope but %s (pid %d) is still in %s (journalctl --user -u %s.scope)", name, p.pid, now, unit))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startAdoptScope asks the user manager (StartTransientUnit, as
// systemd-run --scope does) for a scope in agents.slice holding pids, with
// the properties "agent-coord agent -- CMD" gives its scopes. Older
// managers that refuse ManagedOOMPreference get the scope without it.
func startAdoptScope(bus, unit string, pids []int, description string) error {
	type prop struct{ name, sig, value string }
	base := []prop{{"Description", "s", description}, {"Slice", "s", "agents.slice"},
		{"CollectMode", "s", "inactive-or-failed"}}
	oomd := prop{"ManagedOOMPreference", "s", "avoid"}
	var build func([]prop) []string
	if path, err := agentLookPath("busctl"); err == nil {
		build = func(props []prop) []string {
			argv := []string{path, "--user", "--quiet", "call", "org.freedesktop.systemd1",
				"/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "StartTransientUnit",
				"ssa(sv)a(sa(sv))", unit, "fail", strconv.Itoa(len(props) + 1)}
			for _, p := range props {
				argv = append(argv, p.name, p.sig, p.value)
			}
			argv = append(argv, "PIDs", "au", strconv.Itoa(len(pids)))
			for _, pid := range pids {
				argv = append(argv, strconv.Itoa(pid))
			}
			return append(argv, "0")
		}
	} else if path, err := agentLookPath("gdbus"); err == nil {
		if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
			_ = os.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+bus)
		}
		build = func(props []prop) []string {
			var items []string
			for _, p := range props {
				items = append(items, fmt.Sprintf("(%s, <%s>)", gvString(p.name), gvString(p.value)))
			}
			nums := make([]string, len(pids))
			for i, pid := range pids {
				nums[i] = strconv.Itoa(pid)
			}
			items = append(items, "('PIDs', <@au ["+strings.Join(nums, ", ")+"]>)")
			return []string{path, "call", "--session", "--dest", "org.freedesktop.systemd1",
				"--object-path", "/org/freedesktop/systemd1",
				"--method", "org.freedesktop.systemd1.Manager.StartTransientUnit",
				unit, "fail", "[" + strings.Join(items, ", ") + "]", "@a(sa(sv)) []"}
		}
	} else {
		return errors.New("neither busctl nor gdbus found")
	}
	err := agentBusCall(build(append(base, oomd)))
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		err = agentBusCall(build(base))
	}
	return err
}

// gvString is s as a GVariant text-format string.
func gvString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// registerAdopted records the agent and its CLI's PID with the service, so
// "agent-coord agents" lists it. Older services take the ping and record the
// agent without the PID. It waits at most half a second for the service.
func registerAdopted(as, cli string, pid int) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = request(map[string]any{"op": "ping", "agent": as, "cwd": cwd(), "pid": pid, "cli": cli})
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
	}
}
