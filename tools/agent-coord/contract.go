package main

import (
	"io"
	"os"
)

// This file fixes the seams between the parts of agent-coord.
//
// Platform layer (platform*.go, per-OS files with build tags) provides:
//
//	alive(pid int) bool
//	processStart(pid int) string                 // start time (identity against PID reuse); "" if gone/zombie
//	signalProcess(pid int, start string, sig os.Signal, scope string) // no-op unless identity (and scope) match
//	procFacts(pid int) (procFact, bool)          // parent, real user, identity (safesignal_*.go)
//	safeSignal(pid int, start string, sig os.Signal) error // the only way to signal: see safesignal.go
//	unitPID(name string) int                     // systemd --user MainPID / launchd pid; 0 if none
//	unitName(name string) (string, error)        // validate; add ".service" on Linux
//	readPidfile(path string) int
//	gpuUtilization() (float64, bool)
//	gpuStats() (util float64, mem int64, ok bool)
//	memTotal() int64
//	memAvailable() int64
//	capacity() (float64, int64)                  // cores, memTotal()-ReserveMem
//	treePIDs(pid int) []int                      // pid first, then descendants
//	treeFootprint(pid int) int64                 // resident + swapped of the tree
//	treeCPUSeconds(pid int) (float64, bool)      // live tree (plus reaped children on Linux)
//	footprintPIDs, cpuSecondsPIDs                // the same, of an already walked tree
//	scopeMemoryPIDs(pids []int) (use int64, peak *int64, ok bool) // Linux run scopes; ok=false elsewhere
//	cpuPressure() *float64                       // PSI "some" avg10; nil without PSI
//	leaseCgroupsPIDs(pids []int, managed bool) map[string]bool
//	cgroupStats(group string) map[string]int64   // nil once the group is gone
//	measure(sample float64) Sample
//	loadAverage() []float64                      // nil where unknown
//	mountOf(path string) string
//	diskFree(mount string) int64
//	archiveMounts() []string
//	archiveWrites(cmd []string, cwd string, mounts []string) []string
//	treeBytes(path string) int64
//	removeTree(path string)
//	ownedDir(path string) bool
//	privateTmp(leaseID, root string) string      // "" if not safely possible
//	gitRepo(cwd string) string
//	defaultAgent() string
//	noCoreDumps()
//	newCommandGuard() CommandGuard               // nil where unsupported (non-Linux)
//	spawnLimited(cmd []string, cores float64, mem int64, env []string, opts SpawnOptions) (*os.Process, func(), error)
//	lowPriority(cmd []string) []string           // POSIX only
//	systemdLimits(cores float64, mem int64) []string
//	startCaps(root int, cores float64, mem int64, notify func(kind, text string)) Caps // nil off macOS / disabled
//	spawnBackground(cmd []string, cwd string, log *os.File) error // Windows detached start
//
// Coordinator (coordinator*.go) provides:
//
//	newCoordinator(stateFile string, opts Options) *Coordinator
//	(*Coordinator).Handle(req map[string]any) map[string]any
//	(*Coordinator).Tick()
//	(*Coordinator).FinishJobs()
//	(*Coordinator).Prime(s Sample)               // first measurement before serving
//	compactJobs(dir, current string, keep int) error
//
// History/report (history.go) provides:
//
//	historyFiles(path string) []string
//	readHistory(since float64, path string) []map[string]any
//	peaks(events []map[string]any, prefix string, last int) map[string]map[string]any
//	readJobs(since float64, dir string) []map[string]any
//	jobsFromHistory(events []map[string]any) []map[string]any
//	summarizeJobs(records []map[string]any, by string) []map[string]any

// GuardHit is one tool command stopped by the command memory guard.
type GuardHit struct {
	Scope, Owner, Cwd, Command string
	RSS, Limit                 int64
}

// CommandGuard stops agent tool commands over their RAM ceiling (Linux).
type CommandGuard interface {
	Sample(protected map[int]bool) []GuardHit
}

// Caps applies sampled CPU/memory caps to a run's process tree (macOS).
type Caps interface {
	Resume()     // continue every stopped process (before forwarding a signal)
	Close()      // stop sampling and resume
	Why() string // "memory-cap" when the job was stopped for memory
	Peak() int64 // peak footprint seen
}

// SpawnOptions are the extras spawnLimited takes.
type SpawnOptions struct {
	Unit           string   // systemd scope unit name (Linux)
	Slice          string   // its slice (Linux; "" for the manager's default)
	Idle           bool     // CPUWeight=idle (Linux); CPU weight 1 (Windows)
	AllowedCPUs    string   // AllowedCPUs= cpuset pin when cpuset is delegated (Linux)
	Share          int      // CPUWeight in place of the quota (Linux, share_cpu); 0: the quota
	Lease          string   // the lease ID (Windows: to find timing runs among the others)
	Stdout, Stderr *os.File // nil: inherit
	NoScope        bool     // already inside a managed systemd service: low priority only
	RequireCap     bool     // no uncapped fallback for an exclusive memory measurement
}

// Options are the coordinator's measurement and policy hooks; zero values
// mean the real platform functions and the environment's settings. Tests
// inject fakes here.
type Options struct {
	Measure      func() Sample
	Capacity     func() (float64, int64)
	HistoryFile  string
	Footprint    func(pid int) int64
	CPUSeconds   func(pid int) (float64, bool)
	TreePIDs     func(pid int) []int
	ScopeMemory  func(pid int) (int64, *int64, bool)
	GPUSample    func() (float64, bool)
	CommandGuard CommandGuard
	LeaseCgroups func(pid int, managed bool) map[string]bool
	CgroupStats  func(group string) map[string]int64
	GPUStats     func() (float64, int64, bool)
	DiskFree     func(mount string) int64
	JobsDir      string
	TmpRoot      string
	ConfigFile   string // elastic-lease settings (TOML); "" for none

	// Resize changes a running scope's CPU cap (unit name, cores) and says
	// whether it worked; nil: no scope can be resized. With ResizeAsync (the
	// service) calls run on a worker (Coordinator.runResizer).
	Resize      func(scope string, cores float64) bool
	ResizeAsync bool

	// SetProperty sets a unit property at runtime (Linux: the lease slices'
	// CPU weights) and says whether it worked; nil: none are set. With
	// ResizeAsync the calls run on their own goroutine.
	SetProperty func(unit, assignment string) bool

	// Delegation reads the user manager's delegated cgroup v2 controllers
	// (Linux); BlockInfo reads a mount's block scheduler. Nil uses the
	// platform defaults.
	Delegation func() DelegationInfo
	BlockInfo  func(mount string) *BlockInfo

	// Freeze freezes (or thaws) a user unit for pressure (Linux; nil: only
	// unscoped jobs can be paused, by signal). AgentScopes measures the
	// agent CLI scopes for penalties (Linux; nil: no penalties).
	Freeze      func(unit string, freeze bool) bool
	AgentScopes func() []AgentScopeUse

	MeasuredMem   *bool
	LearnedCPU    *bool
	CPUOvercommit *float64
	WarmupOnce    *bool
	JobTelemetry  *bool

	// Bedside supplies optional Protocol 4 live power/GPU telemetry; nil disables it
	// (serveContext starts a real BedsideClient when BedsideEnabled is true).
	Bedside BedsideSource

	// Clocks: wall seconds since the epoch, and monotonic seconds.
	Now  func() float64
	Mono func() float64

	// Process liveness hooks and in-memory mode (used by tests to avoid
	// spawning real processes or writing state/history to disk).
	Alive        func(pid int) bool
	ProcessStart func(pid int) string
	MemoryOnly   bool
	Out          io.Writer // optional output writer for serveContext (defaults to stdout)
}
