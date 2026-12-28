//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	sigStop os.Signal = syscall.SIGSTOP
	sigCont os.Signal = syscall.SIGCONT
)

// userManagerCgroup is this user's systemd manager's cgroup directory
// (user@UID.service), found from the service's own cgroup, or "".
func userManagerCgroup() string {
	parts := strings.Split(cgroupOf(os.Getpid()), "/")
	manager := fmt.Sprintf("user@%d.service", os.Getuid())
	for i, part := range parts {
		if part == manager {
			return filepath.Join(append([]string{CgroupRoot}, parts[1:i+1]...)...)
		}
	}
	return ""
}

// slicePressure is the memory and io pressure of agents.slice and
// leases.slice, where they exist.
func slicePressure() map[string]map[string]*PSI {
	manager := userManagerCgroup()
	if manager == "" {
		return nil
	}
	out := map[string]map[string]*PSI{}
	for _, slice := range []string{"agents.slice", LeasesSlice} {
		if p := cgroupPressure(filepath.Join(manager, slice)); p != nil {
			out[slice] = p
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// freezeUnit freezes or thaws a user unit: systemctl --user freeze|thaw
// (systemd 246), else its cgroup.freeze directly.
func freezeUnit(unit string, freeze bool) bool {
	verb, value := "thaw", "0"
	if freeze {
		verb, value = "freeze", "1"
	}
	timeout := time.Duration(ResizeTimeout * float64(time.Second))
	if _, err := runOutput(timeout, "", "systemctl", "--user", verb, unit); err == nil {
		return true
	}
	out, err := runOutput(timeout, "", "systemctl", "--user", "show", "-p", "ControlGroup", "--value", unit)
	group := strings.TrimSpace(out)
	if err != nil || group == "" || !strings.HasSuffix(group, "/"+unit) {
		return false
	}
	return os.WriteFile(filepath.Join(cgroupPath(group), "cgroup.freeze"), []byte(value), 0o644) == nil
}

var scopeOwners struct {
	sync.Mutex
	names map[string]string // scope -> owner (looked up once per CLI)
}

// cgroupCPUUsageUsec reads only usage_usec from a cgroup v2 group's cpu.stat,
// avoiding the extra memory, io and pressure reads of cgroupStats.
func cgroupCPUUsageUsec(group string) (int64, bool) {
	data, err := os.ReadFile(filepath.Join(cgroupPath(group), "cpu.stat"))
	if err != nil {
		return 0, false
	}
	return parseCPUStatUsageUsec(data)
}

// agentScopeUsage measures the agent CLI scopes for penalties: the CLI's
// own and its tool commands' resident memory, and the scope's CPU time.
func agentScopeUsage() []AgentScopeUse {
	var out []AgentScopeUse
	live := map[string]bool{}
	for _, path := range agentScopes() {
		name := filepath.Base(path)
		m := agentScopePattern.FindStringSubmatch(name)
		rel, err := filepath.Rel(CgroupRoot, path)
		if m == nil || err != nil {
			continue
		}
		cli, _ := strconv.Atoi(m[2])
		use := AgentScopeUse{Scope: name}
		for pid, proc := range scopeProcesses(path, "/"+filepath.ToSlash(rel)) {
			if pid == cli {
				use.CLIMem += proc.rss
			} else {
				use.ToolMem += proc.rss
			}
		}
		if usec, ok := cgroupCPUUsageUsec("/" + filepath.ToSlash(rel)); ok {
			use.CPU = float64(usec) / 1e6
		}
		live[name] = true
		scopeOwners.Lock()
		owner, ok := scopeOwners.names[name]
		scopeOwners.Unlock()
		if !ok {
			owner, _, _ = commandDetails(cli, cli, m[1])
			scopeOwners.Lock()
			if scopeOwners.names == nil {
				scopeOwners.names = map[string]string{}
			}
			scopeOwners.names[name] = owner
			scopeOwners.Unlock()
		}
		use.Owner = owner
		out = append(out, use)
	}
	scopeOwners.Lock()
	for name := range scopeOwners.names {
		if !live[name] {
			delete(scopeOwners.names, name)
		}
	}
	scopeOwners.Unlock()
	return out
}

// sliceCPUSeconds is the CPU time agents.slice and leases.slice have used.
func sliceCPUSeconds() map[string]float64 {
	manager := userManagerCgroup()
	if manager == "" {
		return nil
	}
	out := map[string]float64{}
	for _, slice := range []string{AgentsSlice, LeasesSlice} {
		rel, err := filepath.Rel(CgroupRoot, filepath.Join(manager, slice))
		if err != nil {
			continue
		}
		if usec, ok := cgroupCPUUsageUsec("/" + filepath.ToSlash(rel)); ok && usec > 0 {
			out[slice] = float64(usec) / 1e6
		}
	}
	return out
}

// agentCLIs are the process names of agent CLIs. Those that run under an
// interpreter's name (node, python) are not recognized.
var agentCLIs = map[string]bool{"claude": true, "codex": true, "gemini": true, "copilot": true,
	"opencode": true, "aider": true, "cursor-agent": true, "goose": true, "amp": true, "crush": true, "dsh": true}

// agentsOutside are this user's agent CLIs outside agents.slice.
func agentsOutside() []outsideAgent {
	if userManagerCgroup() == "" {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []outsideAgent
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm"))
		name := strings.TrimSpace(string(comm))
		if err == nil && agentCLIs[name] && outsideSlices(cgroupOf(pid)) {
			out = append(out, outsideAgent{pid, name})
		}
	}
	return out
}
