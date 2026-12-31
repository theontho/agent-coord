//go:build linux

package meter

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// pidInAgentsSlice reports whether pid's cgroup v2 path lies inside
// agents.slice (or an agent-coord managed scope).
func pidInAgentsSlice(pid int) (inSlice bool, cgroup string, supported bool) {
	if pid <= 0 {
		return false, "", true
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return false, "", true
	}
	for _, line := range strings.Split(string(data), "\n") {
		if path, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			cg := strings.TrimSpace(path)
			in := strings.Contains(cg, "/agents.slice") || strings.Contains(cg, "agents.slice/")
			return in, cg, true
		}
	}
	return false, "", true
}

// readAgentsSliceMem reads memory.current and memory.max for the user's
// agents.slice cgroup when available on Linux cgroup v2.
func readAgentsSliceMem() (currentBytes, maxBytes int64, ok bool) {
	uid := os.Getuid()
	candidates := []string{
		fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service/agents.slice", uid, uid),
		"/sys/fs/cgroup/agents.slice",
	}
	for _, dir := range candidates {
		curRaw, err := os.ReadFile(filepath.Join(dir, "memory.current"))
		if err != nil {
			continue
		}
		cur, err := strconv.ParseInt(strings.TrimSpace(string(curRaw)), 10, 64)
		if err != nil {
			continue
		}
		var maxV int64
		if maxRaw, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
			s := strings.TrimSpace(string(maxRaw))
			if s != "max" {
				if v, err := strconv.ParseInt(s, 10, 64); err == nil {
					maxV = v
				}
			}
		}
		return cur, maxV, true
	}
	return 0, 0, false
}
