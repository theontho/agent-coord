package main

// agent-coord agent -- CMD: start an agent CLI inside agents.slice (Linux),
// so the slice's RAM ceiling and the per-command memory guard cover it.
// Everywhere else, or when systemd cannot place it, CMD runs as it would
// without the wrapper.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const agentHelp = `usage: agent-coord agent [--name NAME] -- CMD [ARG ...]
       agent-coord agent --adopt|--status [--pid PID] [--name NAME]

Run an agent CLI (claude, codex, copilot, gemini, pi, ...) in its own scope in
agents.slice, the Linux slice with the shared RAM ceiling for agent sessions,
then exec CMD with its arguments, terminal, signals and exit status unchanged.
The scope is agent-NAME-PID.scope; NAME defaults to CMD's file name.

Nothing is placed when the process already runs in agents.slice (or in a lease
scope). Without a systemd user manager and cgroup v2 (macOS, Windows,
containers), or when systemd refuses to place it, CMD runs directly after one
warning (once per reason until the runtime directory is cleared).

An agent that is already running can move itself there with --adopt
("agent-coord agent --adopt --help").
`

// Hooks replaced in tests.
var (
	agentCgroupFile = "/proc/self/cgroup"
	agentLookPath   = exec.LookPath
	agentProbe      = probeCommand
	agentExec       = execReplace // replaces this process (on Windows: runs CMD and exits with its status)
)

// cmdAgent is "agent-coord agent": it returns only when it cannot start CMD.
func cmdAgent(argv []string) int {
	if isAdoptCall(argv) {
		return cmdAgentAdopt(argv)
	}
	name, command, err := parseAgentArgs(argv)
	if errors.Is(err, errHelp) {
		fmt.Fprint(stdout, agentHelp)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "usage: agent-coord agent [--name NAME] -- CMD [ARG ...]\nagent-coord agent: error: %v\n", err)
		return 2
	}
	path, err := agentLookPath(command[0])
	if err != nil {
		fmt.Fprintf(stderr, "agent-coord agent: %s: %v\n", command[0], err)
		return 127
	}
	if name == "" {
		name = command[0]
	}
	prefix, reason := agentPlacement(agentUnitName(name, getpid()))
	argv0, args := path, command
	if prefix != nil {
		if argv0, err = agentLookPath(prefix[0]); err != nil {
			prefix, reason = nil, "systemd-run not found"
			argv0 = path
		} else {
			args = append(prefix, command...)
		}
	}
	if reason != "" {
		warnAgentOnce(reason)
	}
	err = agentExec(argv0, args)
	fmt.Fprintf(stderr, "agent-coord agent: %s: %v\n", command[0], err)
	return 126
}

func parseAgentArgs(argv []string) (name string, command []string, err error) {
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		switch {
		case arg == "--":
			command = argv[i+1:]
		case arg == "-h" || arg == "--help":
			return "", nil, errHelp
		case arg == "--name":
			if i+1 >= len(argv) || argv[i+1] == "--" {
				return "", nil, errors.New("argument --name: expected one argument")
			}
			i++
			name = argv[i]
			continue
		case strings.HasPrefix(arg, "--name="):
			name = arg[len("--name="):]
			continue
		case looksLikeOption(arg):
			return "", nil, fmt.Errorf("unrecognized arguments: %s (put CMD after --)", arg)
		default:
			command = argv[i:]
		}
		break
	}
	if len(command) == 0 {
		return "", nil, errors.New("the following arguments are required: CMD")
	}
	return name, command, nil
}

// agentUnitName is the scope's unit name, agent-NAME-PID, with NAME reduced
// to lowercase letters and dashes (the form the command memory guard reads).
func agentUnitName(name string, pid int) string {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(filepath.ToSlash(name))), ".exe")
	var b strings.Builder
	for _, r := range base {
		if r >= 'a' && r <= 'z' {
			b.WriteRune(r)
		} else if !strings.HasSuffix(b.String(), "-") {
			b.WriteByte('-')
		}
	}
	clean := strings.Trim(b.String(), "-")
	if len(clean) > 48 {
		clean = strings.TrimRight(clean[:48], "-")
	}
	switch {
	case clean == "":
		clean = "cli"
	case clean == "coord" || strings.HasPrefix(clean, "coord-"):
		clean = "cli-" + clean // agent-coord-* scopes are leases
	}
	return fmt.Sprintf("agent-%s-%d", clean, pid)
}

// agentPlacement is the systemd-run prefix that starts CMD in a scope named
// unit in agents.slice; nil when it needs none (already placed) or cannot,
// with the reason in the second case.
func agentPlacement(unit string) ([]string, string) {
	if goos != "linux" {
		return nil, "no agents.slice on " + goos + " (Linux only)"
	}
	if _, err := os.Stat(filepath.Join(CgroupRoot, "cgroup.controllers")); err != nil {
		return nil, "no cgroup v2 hierarchy at " + CgroupRoot
	}
	group := cgroupV2Path(agentCgroupFile)
	if group == "" {
		return nil, "this process has no cgroup v2 path"
	}
	if agentPlaced(group) {
		return nil, "" // already in agents.slice, or capped by a lease scope
	}
	if _, err := agentLookPath("systemd-run"); err != nil {
		return nil, "systemd-run not found"
	}
	if _, err := agentUserBus(); err != nil {
		return nil, err.Error()
	}
	base := []string{"systemd-run", "--user", "--scope", "--quiet", "--collect"}
	// Some managers reach the bus but cannot move a process out of a login
	// session: try a throwaway scope first, so CMD never fails to start. The
	// first try also tells whether systemd-run knows --expand-environment
	// (systemd 254; it expands $VARs in a scope's command line) and takes
	// ManagedOOMPreference=avoid (systemd-oomd kills other cgroups first;
	// needs xattrs on cgroupfs); older ones go without both.
	probe := []string{"--slice=agents.slice", "--unit=probe-" + unit, "--", "true"}
	extra := []string{"--expand-environment=no", "-p", "ManagedOOMPreference=avoid"}
	err := agentProbe(concat(base, extra, probe))
	if err != nil {
		extra = nil
		if err = agentProbe(concat(base, probe)); err != nil {
			return nil, "systemd could not place it in agents.slice (" + err.Error() + ")"
		}
	}
	return concat(base, extra, []string{"--slice=agents.slice", "--unit=" + unit, "--"}), ""
}

// cgroupV2Path is the cgroup v2 path ("0::" line) in a /proc/PID/cgroup
// file, or "" when it has none or cannot be read.
func cgroupV2Path(file string) string {
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::") {
			return line[3:]
		}
	}
	return ""
}

// agentPlaced tells whether a cgroup path is in agents.slice or in a lease
// scope (which has its own caps).
func agentPlaced(group string) bool {
	for _, part := range strings.Split(group, "/") {
		if part == "agents.slice" || strings.HasPrefix(part, ScopePrefix) && strings.HasSuffix(part, ".scope") {
			return true
		}
	}
	return false
}

// agentUserBus is the systemd user manager's bus socket, or why there is none.
func agentUserBus() (string, error) {
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = "/run/user/" + strconv.Itoa(os.Getuid())
	}
	bus := filepath.Join(runtimeDir, "bus")
	if _, err := os.Stat(bus); err != nil {
		return "", errors.New("no systemd user manager (no " + bus + ")")
	}
	return bus, nil
}

func concat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// probeCommand runs argv without a terminal; its error carries stderr's
// first line.
func probeCommand(argv []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		if line, _, _ := strings.Cut(strings.TrimSpace(errOut.String()), "\n"); line != "" {
			return errors.New(line)
		}
		return err
	}
	return nil
}

// warnAgentOnce prints reason unless the last warning (recorded in the
// runtime directory) gave the same one.
func warnAgentOnce(reason string) {
	marker := filepath.Join(RuntimeDir, "agent-unplaced")
	if data, err := os.ReadFile(marker); err == nil && string(data) == reason {
		return
	}
	fmt.Fprintf(stderr, "agent-coord agent: running without agents.slice: %s\n", reason)
	if os.MkdirAll(RuntimeDir, 0o700) == nil {
		_ = os.WriteFile(marker, []byte(reason), 0o600)
	}
}
