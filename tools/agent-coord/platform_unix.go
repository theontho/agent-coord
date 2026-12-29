//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const oNonblock = syscall.O_NONBLOCK

// notifySignal is what run --notify-signal sends its command on a grant change.
var notifySignal os.Signal = syscall.SIGUSR1

func alive(pid int) bool {
	if pid <= 0 || pid >= 1<<31 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// ownedDir says whether path is a real directory (not a link) of this
// user's, closed to everyone else.
func ownedDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && info.Mode().Perm()&0o077 == 0
}

func allocated(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Blocks) * 512
	}
	return info.Size()
}

// noCoreDumps sets a soft RLIMIT_CORE of 0 for this process and the job it
// starts (inherited through systemd-run --scope, nice and ionice).
func noCoreDumps() {
	var lim unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_CORE, &lim) != nil {
		return
	}
	lim.Cur = 0
	_ = unix.Setrlimit(unix.RLIMIT_CORE, &lim)
}

var (
	systemdPIDPattern = regexp.MustCompile(`\s*(\d+)\s*`)
	launchdPIDPattern = regexp.MustCompile(`(?m)^\s*pid = (\d+)\s*$`)
)

// unitPID is the main PID of a systemd --user service (Linux) or launchd
// job (macOS), or 0.
func unitPID(name string) int {
	var out string
	var err error
	pattern := systemdPIDPattern
	if darwin {
		pattern = launchdPIDPattern
		out, err = runOutput(2*time.Second, "", "launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), name))
	} else {
		out, err = runOutput(2*time.Second, "", "systemctl", "--user", "show", "--property=MainPID", "--value", "--", name)
	}
	if err != nil {
		return 0
	}
	return parseUnitPID(out, pattern)
}

func parseUnitPID(out string, pattern *regexp.Regexp) int {
	m := pattern.FindStringSubmatch(out)
	if m == nil {
		return 0
	}
	pid, _ := strconv.Atoi(m[1])
	return pid
}

func availableMemory() (int64, int64) { return memAvailable(), 0 }

// limited runs cmd at low priority; on Linux in a systemd scope named
// opts.Unit in slice opts.Slice (so the service can measure it) capped at
// cores and mem.
func limited(cmd []string, cores float64, mem int64, opts SpawnOptions) []string {
	low := lowPriority(cmd)
	if darwin {
		return low
	}
	if !opts.RequireCap && !hasScopes() {
		fmt.Fprintln(os.Stderr, "agent-coord: no systemd user session; running uncapped at low priority")
		return low
	}
	out := []string{"systemd-run", "--user", "--scope", "--quiet", "--collect"}
	if opts.Unit != "" {
		out = append(out, "--unit="+opts.Unit)
	}
	if opts.Slice != "" {
		out = append(out, "--slice="+opts.Slice)
	}
	out = append(out, systemdLimits(cores, mem, limitOptions{scope: true, exclusiveMemory: opts.RequireCap,
		idle: opts.Idle, allowedCPUs: opts.AllowedCPUs, share: opts.Share})...)
	return append(append(out, "--"), low...)
}

// spawnLimited starts cmd capped at cores and mem; the caller waits.
func spawnLimited(cmd []string, cores float64, mem int64, env []string, opts SpawnOptions) (*os.Process, func(), error) {
	argv := lowPriority(cmd)
	if !opts.NoScope {
		argv = limited(cmd, cores, mem, opts)
	}
	c := exec.Command(argv[0], argv[1:]...)
	c.Env = env
	c.Stdin = os.Stdin
	c.Stdout = stdio(opts.Stdout, os.Stdout)
	c.Stderr = stdio(opts.Stderr, os.Stderr)
	if err := c.Start(); err != nil {
		return nil, func() {}, err
	}
	return c.Process, func() {}, nil
}

func spawnBackground(cmd []string, cwd string, log *os.File) error {
	return errors.New("background spawning is for Windows")
}

// configureCommandTimeout isolates cmd in its own process group so context
// cancellation kills descendants holding stdout/stderr open (e.g. ssh
// ProxyCommand), and bounds WaitDelay if an inherited descriptor lingers.
func configureCommandTimeout(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		// Verify pid via checkSignal before signaling its process group.
		// errProcessGone means the group leader already exited (zombie awaiting
		// Wait, so the pgid is still pinned to this child), in which case
		// descendants in -pid may still hold stdout/stderr open.
		if err := checkSignal(pid, ""); err != nil && !errors.Is(err, errProcessGone) {
			return err
		}
		if err := rawSignal(-pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return safeSignal(pid, "", syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 250 * time.Millisecond
}

var darwinQoSWarning sync.Once

func lowPriority(cmd []string) []string {
	if darwin {
		// Never taskpolicy -b (background priority starves; see DarwinQoS).
		return darwinLowPriority(cmd, DarwinQoS, func(text string) {
			darwinQoSWarning.Do(func() { errln("agent-coord: %s", text) })
		})
	}
	return append([]string{"nice", "-n", "19", "ionice", "-c", "3"}, cmd...)
}

func treeFootprint(pid int) int64 { return footprintPIDs(treePIDs(pid)) }

// footprintPIDs is the memory (resident plus swapped / footprint) of pids (a walked tree).
func footprintPIDs(pids []int) int64 {
	var total int64
	for _, p := range pids {
		total += footprint(p)
	}
	return total
}

// treeCPUSeconds is the CPU time of the live process tree.
func treeCPUSeconds(pid int) (float64, bool) { return cpuSecondsPIDs(treePIDs(pid)) }

// cpuSecondsPIDs is treeCPUSeconds of a walked tree (root first).
func cpuSecondsPIDs(pids []int) (float64, bool) {
	root, ok := cpuSeconds(pids[0], true)
	if !ok {
		return 0, false
	}
	for _, child := range pids[1:] {
		if v, ok := cpuSeconds(child, true); ok {
			root += v
		}
	}
	return root, true
}
