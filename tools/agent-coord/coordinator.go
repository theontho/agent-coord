package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

// runKey keys learned run samples: one agent's runs of a label, or (Any)
// every agent's.
type runKey struct {
	Agent string
	Any   bool
	Label string
	Repo  string // a project's runs across its labels (CPU only)
}

func agentKey(agent, label string) runKey { return runKey{Agent: agent, Label: label} }
func anyKey(label string) runKey          { return runKey{Any: true, Label: label} }
func projectKey(project string) runKey    { return runKey{Any: true, Repo: project} }

// telemetry is what a lease's job record gathers while it runs.
type telemetry struct {
	Groups map[string]map[string]int64
	Peak   float64
	CPU    *float64
	CPU0   *float64    // the tree's CPU time at the last sample (without cgroups)
	Window *[2]float64 // (mono, cpu) at the window's start
	GPU    *[4]float64 // samples, utilization sum, peak utilization, peak memory (nvidia-smi fallback)

	// Bedside live energy/power attribution (accumulated per tick when bedside is fresh).
	EnergyCPUJ    float64
	EnergyGPUJ    float64
	EnergyWh      float64
	WattsSum      float64
	WattsSamples  int64
	WattsNow      float64
	CostUSD       float64
	Currency      string
	HasCost       bool
	LastEnergyAt  float64
	LastEnergyCPU float64

	// Bedside per-PID GPU/VRAM telemetry (from p <pids>).
	PeakVRAMBytes int64
	GPUPctSum     float64
	GPUPctPeak    float64
	GPUPctSamples int64
	GPUPctNow     float64
	HasGPUPctNow  bool
}

func (t *telemetry) wattsAvg() (float64, bool) {
	if t == nil || t.WattsSamples <= 0 {
		return 0, false
	}
	return t.WattsSum / float64(t.WattsSamples), true
}

func (t *telemetry) gpuSummary() (avgPct, peakPct float64, peakVRAM int64, hasUtil, hasVRAM bool) {
	if t == nil {
		return 0, 0, 0, false, false
	}
	if t.GPUPctSamples > 0 {
		avgPct = t.GPUPctSum / float64(t.GPUPctSamples)
		peakPct = t.GPUPctPeak
		hasUtil = true
	} else if t.GPU != nil && t.GPU[0] > 0 {
		avgPct = t.GPU[1] / t.GPU[0]
		peakPct = t.GPU[2]
		hasUtil = true
	}
	peakVRAM = t.PeakVRAMBytes
	if t.GPU != nil && int64(t.GPU[3]) > peakVRAM {
		peakVRAM = int64(t.GPU[3])
	}
	hasVRAM = peakVRAM > 0
	return avgPct, peakPct, peakVRAM, hasUtil, hasVRAM
}

type cpuSample struct {
	At   float64
	Secs map[string]float64
}

type memStep struct {
	Peak int64
	At   float64
}

type pendingJob struct {
	Record map[string]any
	Path   string
}

type lowKey struct{ ID, Resource string }

type memEstCacheEntry struct {
	ptr  *sizeSample
	n    int
	last sizeSample
	est  sizeEstimate
}

type cpuEstCacheEntry struct {
	ptr   *sizeSample
	n     int
	last  sizeSample
	claim float64
	ok    bool
}

type portRange struct {
	base  int
	count int
}

// Coordinator holds all state, guarded by one lock; saved to the state file
// on every change.
type Coordinator struct {
	mu sync.Mutex

	stateFile, historyFile, jobsDir, tmpRoot string

	measure           func() Sample
	capacity          func() (float64, int64)
	customCapacity    bool
	footprint         func(pid int) int64
	cpuSeconds        func(pid int) (float64, bool)
	treePIDs          func(pid int) []int
	scopeMemory       func(pid int) (int64, *int64, bool)
	gpuSample         func() (float64, bool)
	commandGuard      CommandGuard
	leaseCgroups      func(pid int, managed bool) map[string]bool
	cgroupStats       func(group string) map[string]int64
	gpuStats          func() (float64, int64, bool)
	diskFree          func(mount string) int64
	diskProbeTimedOut func(mount string) bool
	walks             *walkCache // shares one tree walk per lease per tick (real hooks only)
	realTrees         bool       // treePIDs is the platform's: Tick may use walks for it

	// Process hooks (tests replace them).
	alive           func(pid int) bool
	processStart    func(pid int) string
	signalProcess   func(pid int, start string, sig os.Signal, scope string)
	unitPID         func(name string) int
	readPidfile     func(path string) int
	mountOf         func(path string) string
	mountOfTimedOut func(path string) bool
	privateTmp      func(leaseID, root string) string
	treeHasWSL      func(pids []int) bool
	loadAverage     func() []float64
	now             func() float64
	mono            func() float64
	stderr          func(format string, args ...any)

	measuredMem   bool
	learnedCPU    bool
	cpuOvercommit float64
	warmupOnce    bool
	jobTelemetry  bool
	watchers      bool // watcher registration (Linux)
	memoryOnly    bool // skip disk state/history persistence (for tests)

	State *State
	saved []byte

	// Coalesced state writes (the service; #25): save only marks the state
	// dirty. A mutating request (or one after an unwritten grant) encodes
	// it under the lock and waits outside it until the writer has it on
	// disk; the flusher writes the rest within SaveCoalesce.
	coalesce  bool
	dirty     bool
	mustFlush bool // a grant not yet on disk: the next reply waits for it
	writer    stateWriter
	peaksAt   float64 // when peaks last marked the state for saving

	// Liveness of exit-watched holders (exitwatch.go): pid -> last check.
	aliveAt       map[int]aliveMark
	exitGen       atomic.Int64 // bumped by fallback/test full exit invalidations
	exitedMu      sync.Mutex
	exitedPIDs    map[int]struct{}
	hasExitedPIDs atomic.Bool
	seedPeak      map[string]bool  // restored leases with no saved memory peak (#41)
	oomKills      map[string]int64 // largest oom_kill count seen per lease

	vms          []VM
	wslDetected  map[string]bool
	wslLeaseCPU  map[string]float64
	wslVMPrev    map[int]float64
	wslCPUAt     float64
	busy         float64 // cores busy host-wide (smoothed)
	available    *int64  // memory available, as last measured
	memorySample memorySample
	cpuPSI       *float64

	tel                 map[string]*telemetry
	telGroups           map[string]map[string]bool
	telFoundAt          map[string]float64
	gpuAt               float64
	bedside             BedsideSource
	bedsideProcAt       float64
	bedsideProcInFlight atomic.Bool
	bedsideWG           sync.WaitGroup

	pending   []pendingJob
	jobsMonth string

	samples         map[runKey][]float64 // nil until loaded (learned.go)
	peakSamples     map[runKey][]sizeSample
	coresSamples    map[runKey][]sizeSample
	lastRun         map[runKey]float64 // time of each key's newest run
	learnedFile     string             // the saved summary (learned.json)
	learnedTo       float64            // newest history event folded in
	learnedDirty    bool
	learnedAt       time.Time // last saved
	learnedWriteMu  sync.Mutex
	learnedSaving   bool
	learnedWG       sync.WaitGroup
	allLabelsMedian float64
	allLabelsValid  bool
	allLabelsHas    bool
	memEstCache     map[runKey]memEstCacheEntry
	cpuEstCache     map[runKey]cpuEstCacheEntry

	// Read-only RPC fast-path and cached planLine / snapshot state.
	stateGen          uint64
	lastAdmitGen      uint64
	lastAdmitAt       float64
	lastAdmitBusy     float64
	lastAdmitHasAvail bool
	lastAdmitAvail    int64
	lastAdmitCores    float64
	lastAdmitMem      int64
	lastAdmitConfig   *ElasticConfig
	hasAdmitted       bool

	planCache           map[*Lease]Planned
	planCacheGen        uint64
	planCacheAt         float64
	planCacheSec        int64
	planCacheBusy       float64
	planCacheHasAvail   bool
	planCacheAvail      int64
	planCacheCores      float64
	planCacheMem        int64
	planCacheConfig     *ElasticConfig
	planCacheQueueLen   int
	planCacheHead       *Lease
	planCacheLeaseLen   int
	planCacheFirstLease *Lease
	planCacheLastLease  *Lease

	roSnap         *leaseSnapshot
	roSnapGen      uint64
	roSnapAt       float64
	roSnapSec      int64
	roSnapBusy     float64
	roSnapHasAvail bool
	roSnapAvail    int64
	roSnapCores    float64
	roSnapMem      int64
	roSnapConfig   *ElasticConfig
	roSnapLeaseLen int
	roSnapFirst    *Lease
	roSnapLast     *Lease

	// Async history zstd rotation (coalesce mode).
	rotMu sync.Mutex
	rotWG sync.WaitGroup

	// Port allocation cursor, short-TTL externally-busy cache, and in-flight
	// unlocked probe reservations (ports.go).
	portCursor    int
	portPoolCfg   PortConfig
	busyPortBases map[int]float64
	probingPorts  map[uint64]portRange
	probingSeq    uint64
	probingCh     chan struct{}
	portProbeMu   sync.Mutex

	// In-memory timestamps of recent LockGen activity for LRU compaction (locks.go).
	lockGenUsedAt map[string]float64

	// Learned sizes and measured disk growth (sizing.go).
	diskSamples map[runKey]map[string][]sizeSample // disk growth per mount
	diskBase    map[string]map[string]int64        // lease: mount: free when first seen
	diskGrowth  map[string]map[string]int64        // lease: mount: largest drop in free space

	used   map[string]float64 // per project: decayed core-seconds as of usedAt (fairshare.go)
	usedAt float64

	memUse    map[string]int64
	memPeak   map[string]int64
	memStep   map[string]memStep
	scopePeak map[string]int64
	coresPeak map[string]float64
	peakCPU   *cpuSample
	peakOwn   map[string]float64

	footprints map[int]int64 // per admission pass
	side       sideFiles     // messages.jsonl and agents.json (sidefiles.go)
	staleAt    float64       // last forgetStale
	// Real hooks only: each pid's footprint as the last tick (or the first
	// pass to need it) read it, so admission after every request reuses the
	// tick's reading instead of re-reading /proc for every leased process.
	measured map[int]stampedFootprint

	cpuSample     *cpuSample
	measuredCores map[string]float64
	ownCores      map[string]float64
	trees         map[string]map[int]bool
	lowSince      map[lowKey]float64

	trackAt           float64
	exclusiveSampleAt float64

	// Alerts (alerts.go): the last lease start, since when requests have
	// waited on a mostly idle machine, and each lease's last CPU activity.
	lastStart      float64
	idleQueueSince *float64
	stall          map[string]stallMark

	// Elastic leases (elastic.go): the configuration, per-lease uncapped
	// CPU use over the last sample and its smoothed size, idle marks, and
	// scope resizes (resize: unit name, cores -> success; with resizeAsync
	// the calls run on the worker, never under the lock).
	config         *ElasticConfig
	configFile     string
	configMtime    time.Time
	configLoaded   bool
	rawCores       map[string]float64
	sizeAvg        map[string]float64
	idle           map[string]idleMark
	resize         func(scope string, cores float64) bool
	resizeAsync    bool
	resizes        map[string]*resizeEntry
	resizeJobs     []resizeJob
	resizeWake     chan struct{}
	setProperty    func(unit, assignment string) bool
	sliceSet       map[string]string  // unit+"\x00"+prop -> the assignment last set
	sliceFailed    map[string]float64 // unit+"\x00"+prop -> when setting it last failed
	sliceFailCount map[string]int     // unit+"\x00"+prop -> consecutive failures
	sliceBusy      bool
	delegation     func() DelegationInfo
	blockInfo      func(mount string) *BlockInfo
	delegated      DelegationInfo
	delegatedAt    float64
	delegatedReady bool
	delegatedFn    uintptr
	topology       cpuTopology
	emptySlot      func(path string) error
	diskPoolLoaded bool
	diskPoolPath   string
	diskPoolMtime  time.Time

	// Pressure (pressure.go) and penalties (penalty.go).
	freeze      func(unit string, freeze bool) bool
	agentScopes func() []AgentScopeUse
	pressure    *HostPressure
	sliceCPU    func() map[string]float64 // CPU seconds used by agents.slice and leases.slice
	findOutside func() []outsideAgent     // agent CLIs outside agents.slice (outside.go)
	outsideAt   float64
	outsideSeen []outsideAgent
	outside     []outsideAgent
	hostMark    *hostMark             // the last host sample (hostsample.go)
	thawFailed  map[string]int        // lease ID -> failed attempts to resume it
	thawing     map[string]bool       // lease IDs with an async thaw in flight
	unitQueues  map[string][]unitTask // per-unit FIFO queue for async unit operations
	press       pressureState
	pen         penaltyState
	unitWG      sync.WaitGroup
	signalWG    sync.WaitGroup
	prevWG      sync.WaitGroup
	signalSeq   map[string]uint64
	signalQueue map[string]*signalLeaseQueue

	// Reading and saving the state (staterecover.go): set when this start
	// could not read it, why the last write failed, and when the last good
	// copy was made.
	recovered     *recoveredState
	born          float64     // when this process started
	slotsToClean  atomic.Bool // a slot was just left to cleanDiskSlots
	cleaningSlots atomic.Bool // cleanDiskSlots is at work
	stateErr      atomic.Pointer[string]
	prevAt        atomic.Int64

	// Long polls (awaitChange): closed when the request starts or ends, and
	// when the service stops (nil: never).
	nudgedAt map[string]float64 // agent -> when it was last told that others wait
	waking   map[string]chan struct{}
	stopping <-chan struct{}

	// Holder-death detection (exitwatch.go): the watcher and the PIDs it
	// watches (PID -> recorded start time); nil until watchExits.
	exits       exitWatcher
	exitWatched map[int]string

	// Test hooks: when set and they answer ok, they replace the method.
	hooks struct {
		admit         func() (changed, ok bool)
		mayPass       func(req *Lease) (allowed, ok bool)
		projection    func(head *Lease) (start *float64, ending []*Lease, ok bool)
		exclusiveIdle func(x *Lease, resource string, now float64) (idle, ok bool)
		post          func(sender, to, text string) (swallow bool)
	}
}

func wallClock() float64 { return float64(time.Now().UnixNano()) / 1e9 }

var monoStart = time.Now()

func monoClock() float64 { return time.Since(monoStart).Seconds() + 1e6 }

func newCoordinator(stateFile string, o Options) *Coordinator {
	c := &Coordinator{
		stateFile: stateFile, historyFile: o.HistoryFile, jobsDir: o.JobsDir, tmpRoot: o.TmpRoot,
		measure: o.Measure, capacity: o.Capacity, footprint: o.Footprint, cpuSeconds: o.CPUSeconds,
		treePIDs: o.TreePIDs, scopeMemory: o.ScopeMemory, gpuSample: o.GPUSample,
		commandGuard: o.CommandGuard, leaseCgroups: o.LeaseCgroups, cgroupStats: o.CgroupStats,
		gpuStats: o.GPUStats, diskFree: o.DiskFree, now: o.Now, mono: o.Mono,
		measuredMem: MeasuredMem, learnedCPU: LearnedCPU, cpuOvercommit: CPUOvercommit,
		warmupOnce: WarmupOnce, jobTelemetry: JobTelemetry, watchers: linux, memoryOnly: o.MemoryOnly,
		alive: alive, processStart: processStart, signalProcess: signalProcess,
		unitPID: unitPID, readPidfile: readPidfile, mountOf: mountOf, privateTmp: privateTmp,
		treeHasWSL:  treeHasWSL,
		loadAverage: loadAverage,
		wslDetected: map[string]bool{}, wslLeaseCPU: map[string]float64{}, wslVMPrev: map[int]float64{},
		wslCPUAt: math.Inf(-1),
		stderr:   func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
		tel:      map[string]*telemetry{}, telGroups: map[string]map[string]bool{},
		telFoundAt: map[string]float64{}, gpuAt: math.Inf(-1),
		bedside: o.Bedside, bedsideProcAt: math.Inf(-1),
		memUse: map[string]int64{}, memPeak: map[string]int64{}, memStep: map[string]memStep{},
		aliveAt: map[int]aliveMark{}, seedPeak: map[string]bool{}, oomKills: map[string]int64{},
		scopePeak: map[string]int64{}, coresPeak: map[string]float64{}, peakOwn: map[string]float64{},
		measuredCores: map[string]float64{}, ownCores: map[string]float64{},
		trees: map[string]map[int]bool{}, lowSince: map[lowKey]float64{},
		trackAt: math.Inf(-1), exclusiveSampleAt: math.Inf(-1), stall: map[string]stallMark{},
		peakSamples: map[runKey][]sizeSample{}, coresSamples: map[runKey][]sizeSample{},
		diskSamples: map[runKey]map[string][]sizeSample{},
		diskBase:    map[string]map[string]int64{}, diskGrowth: map[string]map[string]int64{},
		config: DefaultElasticConfig(), configFile: o.ConfigFile,
		rawCores: map[string]float64{}, sizeAvg: map[string]float64{}, idle: map[string]idleMark{},
		resize: o.Resize, resizeAsync: o.ResizeAsync, resizes: map[string]*resizeEntry{},
		resizeWake: make(chan struct{}, 1),
	}
	if o.Alive != nil {
		c.alive = o.Alive
	}
	if o.ProcessStart != nil {
		c.processStart = o.ProcessStart
	}
	c.setProperty, c.sliceSet, c.sliceFailed, c.sliceFailCount = o.SetProperty, map[string]string{}, map[string]float64{}, map[string]int{}
	c.delegation, c.blockInfo = o.Delegation, o.BlockInfo
	if c.delegation == nil {
		c.delegation = func() DelegationInfo { return readDelegation(delegateCgroup()) }
	}
	if c.blockInfo == nil {
		c.blockInfo = blockInfoForMount
	}
	if c.mono == nil {
		c.mono = monoClock
	}
	c.emptySlot = emptyDirContents
	c.refreshDelegation()
	c.freeze, c.agentScopes = o.Freeze, o.AgentScopes
	c.thawFailed = map[string]int{}
	c.sliceCPU = sliceCPUSeconds
	c.findOutside = agentsOutside
	c.waking, c.nudgedAt = map[string]chan struct{}{}, map[string]float64{}
	if c.resize == nil {
		c.resize = func(string, float64) bool { return false } // no scope can be resized
	}
	c.reloadConfig()
	if o.MeasuredMem != nil {
		c.measuredMem = *o.MeasuredMem
	}
	if o.LearnedCPU != nil {
		c.learnedCPU = *o.LearnedCPU
	}
	if o.CPUOvercommit != nil {
		c.cpuOvercommit = math.Max(1, *o.CPUOvercommit)
	}
	if o.WarmupOnce != nil {
		c.warmupOnce = *o.WarmupOnce
	}
	if o.JobTelemetry != nil {
		c.jobTelemetry = *o.JobTelemetry
	}
	dir := filepath.Dir(stateFile)
	if c.historyFile == "" {
		c.historyFile = filepath.Join(dir, filepath.Base(HistoryFile))
	}
	if c.jobsDir == "" {
		c.jobsDir = filepath.Join(dir, "jobs")
	}
	if c.tmpRoot == "" {
		// Only the shared service's state uses the shared temp root: a
		// trial instance (or a test) never sweeps the live jobs' directories.
		if stateFile == defaultStateFile {
			c.tmpRoot = TmpRoot
		} else {
			c.tmpRoot = filepath.Join(dir, "tmp")
		}
	}
	if c.measure == nil {
		c.measure = func() Sample { return measure(1.0) }
	}
	if c.capacity == nil {
		c.capacity = func() (float64, int64) {
			total := memTotal()
			return float64(runtime.NumCPU()), max(0, total-c.reserveFor(total))
		}
	} else {
		c.customCapacity = true
	}
	// One tick reads each lease's tree for CPU, memory, its run scopes and
	// nested leases: walk it once and share the walk (a walk reads every
	// thread's children file, and on macOS the whole process table).
	c.walks = &walkCache{walk: tableWalk()}
	if c.footprint == nil {
		c.measured = map[int]stampedFootprint{}
		c.footprint = func(pid int) int64 {
			v := footprintPIDs(c.walks.tree(pid))
			now := time.Now()
			c.walks.mu.Lock()
			for p, m := range c.measured {
				if now.Sub(m.at).Seconds() >= FootprintReuse {
					delete(c.measured, p)
				}
			}
			c.measured[pid] = stampedFootprint{now, v}
			c.walks.mu.Unlock()
			return v
		}
	}
	if c.cpuSeconds == nil {
		c.cpuSeconds = func(pid int) (float64, bool) { return cpuSecondsPIDs(c.walks.tree(pid)) }
	}
	if c.treePIDs == nil {
		c.treePIDs = treePIDs
		c.realTrees = true
	}
	if c.scopeMemory == nil {
		c.scopeMemory = func(pid int) (int64, *int64, bool) { return scopeMemoryPIDs(c.walks.tree(pid)) }
	}
	if c.gpuSample == nil {
		c.gpuSample = gpuUtilization
	}
	if c.leaseCgroups == nil {
		c.leaseCgroups = func(pid int, managed bool) map[string]bool {
			if pid <= 0 {
				return map[string]bool{}
			}
			return leaseCgroupsPIDs(c.walks.tree(pid), managed)
		}
	}
	if c.cgroupStats == nil {
		c.cgroupStats = cgroupStats
	}
	if c.gpuStats == nil {
		c.gpuStats = gpuStats
	}
	if c.diskFree == nil {
		c.diskFree = diskFree
	}
	if c.resizeAsync {
		// The service never waits for a mount with its lock held.
		dp := newMountProbe(c.diskFree)
		mp := newMountOfProbe(c.mountOf)
		c.diskFree, c.diskProbeTimedOut = dp.free, dp.timedOut
		c.mountOf, c.mountOfTimedOut = mp.lookup, mp.timedOut
	}
	if c.now == nil {
		c.now = wallClock
	}
	if c.mono == nil {
		c.mono = monoClock
	}
	c.born = c.now()
	c.loadState()
	if c.recovered != nil {
		c.keepTmpAfterRecovery()
	}
	c.loadSideFiles()
	for _, x := range c.State.Leases {
		for _, usage := range x.ExclusiveUsage {
			usage.SampleAt, usage.IdleSince, usage.Busy = nil, nil, nil
		}
	}
	c.prune()
	c.sweepPorts()
	if c.memoryOnly {
		c.resetLearned()
		return c
	}
	c.reloadDiskPool()
	if c.recovered != nil {
		c.keepSlotsAfterRecovery()
		return c
	}
	c.sweepDiskSlots()
	c.sweepTmp()
	return c
}

func canonicalizeDiskMap(m map[string]int64, sum bool) map[string]int64 {
	if len(m) == 0 {
		return m
	}
	out := make(map[string]int64, len(m))
	for k, v := range m {
		canon := normalizeWindowsMount(k)
		if sum {
			out[canon] += v
		} else if cur, ok := out[canon]; !ok || v > cur {
			out[canon] = v
		}
	}
	return out
}

// normalize fills what an older or partial state file left out.
func (c *Coordinator) normalize() {
	s := c.State
	if s.Leases == nil {
		s.Leases = []*Lease{}
	}
	if s.Queue == nil {
		s.Queue = []*Lease{}
	}
	if s.Messages == nil {
		s.Messages = []*Message{}
	}
	if s.Read == nil {
		s.Read = map[string]int{}
	}
	if s.Agents == nil {
		s.Agents = map[string]*AgentSeen{}
	}
	if s.Locks == nil {
		s.Locks = map[string]*Lock{}
	}
	if s.Watchers == nil {
		s.Watchers = []*Watcher{}
	}
	if s.Next == 0 {
		s.Next = 1
	}
	for _, x := range append(append([]*Lease{}, s.Leases...), s.Queue...) {
		if x.Locks == nil {
			x.Locks = []string{}
		}
		if x.Disk == nil {
			x.Disk = map[string]int64{}
		} else if len(x.Disk) > 0 {
			x.Disk = canonicalizeDiskMap(x.Disk, true)
		}
	}
}

// Prime sets the first measurement, before serving: admission needs real
// numbers, and the smoothed CPU starts from a real reading rather than zero.
func (c *Coordinator) Prime(s Sample) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vms = s.VMs
	c.recordMemory(s, c.mono())
	c.cpuPSI = s.CPUPSI
	c.pressure = s.Pressure
	c.busy = s.Busy
	c.stateGen++
}

func (c *Coordinator) recordAdmitState() {
	cores, mem := c.capacity()
	c.lastAdmitGen = c.stateGen
	c.lastAdmitAt = c.now()
	c.lastAdmitBusy = c.busy
	c.lastAdmitHasAvail = c.available != nil
	if c.available != nil {
		c.lastAdmitAvail = *c.available
	} else {
		c.lastAdmitAvail = 0
	}
	c.lastAdmitCores = cores
	c.lastAdmitMem = mem
	c.lastAdmitConfig = c.config
	c.hasAdmitted = true
}

func (c *Coordinator) admitStateFresh(now float64) bool {
	if !c.hasAdmitted || c.stateGen != c.lastAdmitGen || c.busy != c.lastAdmitBusy || c.config != c.lastAdmitConfig {
		return false
	}
	if (c.available != nil) != c.lastAdmitHasAvail {
		return false
	}
	if c.available != nil && *c.available != c.lastAdmitAvail {
		return false
	}
	if now != c.lastAdmitAt && !(c.coalesce && math.Floor(now) == math.Floor(c.lastAdmitAt)) {
		return false
	}
	cores, mem := c.capacity()
	return cores == c.lastAdmitCores && mem == c.lastAdmitMem
}

// roSnapshot returns a cached leaseSnapshot for read-only ops (poll) when
// neither state nor measurements nor clock bucket changed.
func (c *Coordinator) roSnapshot() *leaseSnapshot {
	now := c.now()
	sec := int64(math.Floor(now))
	cores, mem := c.capacity()
	hasAvail := c.available != nil
	var avail int64
	if hasAvail {
		avail = *c.available
	}
	nLeases := len(c.State.Leases)
	var first, last *Lease
	if nLeases > 0 {
		first, last = c.State.Leases[0], c.State.Leases[nLeases-1]
	}
	timeOK := now == c.roSnapAt || (c.coalesce && sec == c.roSnapSec)
	if c.roSnap != nil &&
		c.roSnapGen == c.stateGen &&
		timeOK &&
		c.roSnapBusy == c.busy &&
		c.roSnapHasAvail == hasAvail &&
		c.roSnapAvail == avail &&
		c.roSnapCores == cores &&
		c.roSnapMem == mem &&
		c.roSnapConfig == c.config &&
		c.roSnapLeaseLen == nLeases &&
		c.roSnapFirst == first &&
		c.roSnapLast == last {
		return c.roSnap
	}
	ac := newAdmitCache()
	s := ac.snapshot(c)
	c.roSnap = s
	c.roSnapGen = c.stateGen
	c.roSnapAt = now
	c.roSnapSec = sec
	c.roSnapBusy = c.busy
	c.roSnapHasAvail = hasAvail
	c.roSnapAvail = avail
	c.roSnapCores = cores
	c.roSnapMem = mem
	c.roSnapConfig = c.config
	c.roSnapLeaseLen = nLeases
	c.roSnapFirst = first
	c.roSnapLast = last
	return s
}

// -- persistence and housekeeping

// save writes the state if it changed (caller holds c.mu); in the service
// it only marks the state dirty.
func (c *Coordinator) save() {
	if c.memoryOnly {
		return
	}
	if c.coalesce {
		c.dirty = true
		return
	}
	if data := c.snapshot(); data != nil && c.writeState(data) {
		c.saved = data
	}
}

// snapshot saves the side files and returns the encoded state, or nil when
// it is what was last encoded (caller holds c.mu).
func (c *Coordinator) snapshot() []byte {
	if c.memoryOnly {
		return nil
	}
	c.saveSideFiles()
	serialized, err := c.encodeState()
	if err != nil || bytes.Equal(serialized, c.saved) {
		return nil
	}
	return serialized
}

// stage encodes a dirty state and sidefiles for the writer and returns its
// sequence number, 0 when nothing is new (caller holds c.mu; the service only).
func (c *Coordinator) stage() int64 {
	if c.memoryOnly || !c.dirty {
		return 0
	}
	c.dirty, c.mustFlush = false, false
	side := c.stageSideFiles()
	serialized, err := c.encodeState()
	var data []byte
	if err == nil && !bytes.Equal(serialized, c.saved) {
		data = serialized
		c.saved = data // what was last staged, in the service
	}
	if data == nil && side.empty() {
		return 0
	}
	return c.writer.offerBatch(data, side)
}

// flushState writes a dirty state and staged sidefiles now (outside c.mu while writing).
func (c *Coordinator) flushState() {
	if c.memoryOnly {
		return
	}
	c.mu.Lock()
	seq := c.stage()
	c.mu.Unlock()
	c.writer.flushBatch(seq, c.writeState, c.writeSideBatchTracked)
}

// stateWriter writes staged states and sidefiles one at a time, newest first:
// a request that waited while another wrote usually finds its state already
// written (group commit), and a write never holds the coordinator's lock.
type stateWriter struct {
	mu            sync.Mutex // guards pending fields and staged
	pending       []byte
	pendingAgents []byte
	pendingMsgs   []byte
	pendingAppend [][]byte
	staged        int64
	wmu           sync.Mutex // held across a write; guards written
	written       int64
}

func (w *stateWriter) offer(data []byte) int64 {
	return w.offerBatch(data, sideWriteBatch{})
}

func (w *stateWriter) offerBatch(data []byte, side sideWriteBatch) int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.staged++
	if data != nil {
		w.pending = data
	}
	if side.agents != nil {
		w.pendingAgents = side.agents
	}
	if side.msgRewrite != nil {
		w.pendingMsgs = side.msgRewrite
		w.pendingAppend = nil
	}
	if len(side.msgAppends) > 0 {
		w.pendingAppend = append(w.pendingAppend, side.msgAppends...)
	}
	return w.staged
}

// flush returns once the state staged as seq (or a newer one) is written,
// or its write failed; seq 0 retries what is staged and unwritten.
func (w *stateWriter) flush(seq int64, write func([]byte) bool) {
	w.flushBatch(seq, write, nil)
}

func (w *stateWriter) flushBatch(seq int64, write func([]byte) bool, writeSide func(sideWriteBatch) bool) {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if seq != 0 && w.written >= seq {
		return
	}
	w.mu.Lock()
	data, staged := w.pending, w.staged
	side := sideWriteBatch{
		agents:     w.pendingAgents,
		msgRewrite: w.pendingMsgs,
		msgAppends: w.pendingAppend,
	}
	w.pendingAgents = nil
	w.pendingMsgs = nil
	w.pendingAppend = nil
	w.mu.Unlock()
	if staged <= w.written && data == nil && side.empty() {
		return
	}
	sideOK := true
	if writeSide != nil && !side.empty() {
		sideOK = writeSide(side)
	}
	if data == nil {
		if sideOK && staged > w.written {
			w.written = staged
		}
		return
	}
	if write(data) {
		w.written = staged
		w.mu.Lock()
		if w.staged == staged {
			w.pending = nil
		}
		w.mu.Unlock()
	}
}

// writeState replaces the state file with data (a temp file, then rename).
// A failure is kept for an alert (stateAlerts) until a write succeeds.
func (c *Coordinator) writeState(data []byte) bool {
	if c.memoryOnly {
		return false
	}
	err := c.replaceState(data)
	if err != nil {
		c.stderr("agent-coord: state: %v", err)
		c.stateErr.Store(ptr(err.Error()))
		return false
	}
	c.stateErr.Store(nil)
	stateWrites.Add(1)
	c.refreshPrev(data)
	return true
}

func (c *Coordinator) replaceState(data []byte) error {
	if err := os.MkdirAll(filepath.Dir(c.stateFile), 0o700); err != nil {
		return err
	}
	tmp := strings.TrimSuffix(c.stateFile, filepath.Ext(c.stateFile)) + ".tmp"
	// Inbox messages may include command arguments.
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, c.stateFile)
}

// entry is one history event's common fields for a lease.
func (c *Coordinator) entry(event string, x *Lease) map[string]any {
	var mode any
	if m := exclusiveMode(x); m != "" {
		mode = m
	}
	locks := x.Locks
	if locks == nil {
		locks = []string{}
	}
	e := map[string]any{"time": round(c.now(), 1), "event": event, "id": x.ID,
		"agent": x.Agent, "label": x.Label, "cores": x.Cores, "mem": x.Mem,
		"locks": locks, "exclusive": mode, "io": x.IO}
	if len(x.ExclusiveLocks) > 0 {
		e["exclusive_locks"] = x.ExclusiveLocks
	}
	if x.Headroom != 0 {
		e["headroom"] = x.Headroom
	}
	if len(x.Disk) > 0 {
		e["disk"] = x.Disk
	}
	if x.Expect != 0 {
		e["expect"] = x.Expect
	}
	if x.ExpectSource != "" {
		e["expect_source"] = x.ExpectSource
	}
	if x.BackfillReason != "" {
		e["backfill_reason"] = x.BackfillReason
	}
	if x.BackfillHead != "" {
		e["backfill_head"] = x.BackfillHead
	}
	if x.ShortPass {
		e["short_pass"] = true
	}
	if x.Shared {
		e["shared"] = true
	}
	if x.Reserve {
		e["reserve"] = true
	}
	if x.Priority != "" {
		e["priority"] = x.Priority
	}
	e["project"] = c.project(x)
	if x.MaxCores > 0 {
		e["min_cores"], e["max_cores"] = x.MinCores, x.MaxCores
	}
	if x.Elastic {
		e["elastic"] = true
	}
	return e
}

// log appends one lease event to the history (labels only, no commands or
// environment), rotating it by size. Never fails a request.
// log records a lease's history event and returns it.
func (c *Coordinator) log(event string, x *Lease, extra map[string]any) map[string]any {
	e := c.entry(event, x)
	if event == "started" {
		c.lastStart = c.now()
	}
	for k, v := range extra {
		e[k] = v
	}
	c.record(e)
	return e
}

func (c *Coordinator) record(e map[string]any) {
	if c.samples != nil {
		c.remember(e)
		c.learnedTo = math.Max(c.learnedTo, numOr(e, "time", 0))
	}
	c.appendHistory(e)
}

func (c *Coordinator) logWatcher(event string, w *Watcher, extra map[string]any) {
	e := map[string]any{"time": round(c.now(), 1), "event": event, "id": w.ID,
		"agent": w.Agent, "label": w.Label, "cores": w.Cores, "mem": w.Mem,
		"locks": []string{}, "exclusive": nil, "io": false}
	if w.Expect != 0 {
		e["expect"] = w.Expect
	}
	for k, v := range extra {
		e[k] = v
	}
	c.record(e)
}

func (c *Coordinator) appendHistory(e map[string]any) {
	if c.memoryOnly {
		return
	}
	line, err := json.Marshal(e)
	if err == nil {
		if c.coalesce && !windows {
			err = c.appendRotatedAsync(c.historyFile, line)
		} else {
			err = appendRotated(c.historyFile, line)
		}
	}
	if err != nil {
		c.stderr("agent-coord: history: %v", err)
	}
}

// appendRotatedAsync rotates path by renaming under c.mu (microseconds) and
// zstd-compressing the rotated segment asynchronously off c.mu.
func (c *Coordinator) appendRotatedAsync(path string, line []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	keep := HistoryKeep
	if st, err := os.Stat(path); err == nil && st.Size() >= HistoryMaxBytes && keep > 0 {
		for n := keep; n >= 2; n-- {
			src, ext := findRotatedSlot(path, n-1)
			if src == "" {
				continue
			}
			removeOtherRotatedExts(path, n, ext)
			if err := os.Rename(src, fmt.Sprintf("%s.%d%s", path, n, ext)); err != nil {
				return err
			}
		}
		removeOtherRotatedExts(path, 1, "")
		slot1 := path + ".1"
		if err := os.Rename(path, slot1); err != nil {
			return err
		}
		origMtime := st.ModTime()
		origInfo, statErr := os.Stat(slot1)
		if statErr == nil {
			c.rotWG.Add(1)
			go func() {
				defer c.rotWG.Done()
				c.compressRotatedSlotAsync(path, origMtime, origInfo, keep)
			}()
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

func compressReaderZstd(in io.Reader, dstPath string) error {
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	zw, err := zstd.NewWriter(out, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if _, err := io.Copy(zw, in); err != nil {
		zw.Close()
		out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if err := zw.Close(); err != nil {
		out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	return out.Close()
}

func (c *Coordinator) compressRotatedSlotAsync(path string, origMtime time.Time, origInfo os.FileInfo, keep int) {
	c.rotMu.Lock()
	defer c.rotMu.Unlock()
	// Open the exact inode under c.mu so concurrent rotations shifting .1 -> .2
	// cannot race with open().
	c.mu.Lock()
	var srcFile *os.File
	for n := 1; n <= keep; n++ {
		cand := fmt.Sprintf("%s.%d", path, n)
		f, err := os.Open(cand)
		if err != nil {
			continue
		}
		st, err := f.Stat()
		if err == nil && os.SameFile(st, origInfo) {
			srcFile = f
			break
		}
		_ = f.Close()
	}
	c.mu.Unlock()
	if srcFile == nil {
		return
	}
	tmpZst := fmt.Sprintf("%s.zst.async.%d.tmp", path, time.Now().UnixNano())
	err := compressReaderZstd(srcFile, tmpZst)
	_ = srcFile.Close()
	if err != nil {
		_ = os.Remove(tmpZst)
		return
	}
	_ = os.Chtimes(tmpZst, origMtime, origMtime)

	// Re-verify which slot holds origInfo under c.mu before swapping .N -> .N.zst.
	c.mu.Lock()
	defer c.mu.Unlock()
	for n := 1; n <= keep; n++ {
		cand := fmt.Sprintf("%s.%d", path, n)
		if st, err := os.Stat(cand); err == nil && os.SameFile(st, origInfo) {
			dst := fmt.Sprintf("%s.%d.zst", path, n)
			if err := os.Rename(tmpZst, dst); err == nil {
				removeOtherRotatedExts(path, n, ".zst")
				_ = os.Remove(cand)
				return
			}
			break
		}
	}
	_ = os.Remove(tmpZst)
}

// appendRotated appends a line to path, rotating it at HistoryMaxBytes and
// zstd-compressing rotated segments (.1.zst .. .N.zst).
func appendRotated(path string, line []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if st, err := os.Stat(path); err == nil && st.Size() >= HistoryMaxBytes && HistoryKeep > 0 {
		for n := HistoryKeep; n >= 2; n-- {
			src, ext := findRotatedSlot(path, n-1)
			if src == "" {
				continue
			}
			removeOtherRotatedExts(path, n, ext)
			if err := os.Rename(src, fmt.Sprintf("%s.%d%s", path, n, ext)); err != nil {
				return err
			}
		}
		if err := rotateCompressSlot1(path, st.ModTime()); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

func findRotatedSlot(path string, n int) (string, string) {
	for _, ext := range []string{".zst", ".gz", ""} {
		cand := fmt.Sprintf("%s.%d%s", path, n, ext)
		if _, err := os.Stat(cand); err == nil {
			return cand, ext
		}
	}
	return "", ""
}

func removeOtherRotatedExts(path string, n int, keepExt string) {
	for _, ext := range []string{".zst", ".gz", ""} {
		if ext == keepExt {
			continue
		}
		_ = os.Remove(fmt.Sprintf("%s.%d%s", path, n, ext))
	}
}

func rotateCompressSlot1(path string, origMtime time.Time) error {
	rotTmp := path + ".rot.tmp"
	if err := os.Rename(path, rotTmp); err != nil {
		return err
	}
	dst := path + ".1.zst"
	tmpZst := dst + ".tmp"
	if err := compressFileZstd(rotTmp, tmpZst); err == nil {
		_ = os.Chtimes(tmpZst, origMtime, origMtime)
		if rerr := os.Rename(tmpZst, dst); rerr == nil {
			removeOtherRotatedExts(path, 1, ".zst")
			_ = os.Remove(rotTmp)
			return nil
		}
	}
	_ = os.Remove(tmpZst)
	removeOtherRotatedExts(path, 1, "")
	return os.Rename(rotTmp, path+".1")
}

func compressFileZstd(srcPath, dstPath string) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	zw, err := zstd.NewWriter(out, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if _, err := io.Copy(zw, in); err != nil {
		zw.Close()
		out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	if err := zw.Close(); err != nil {
		out.Close()
		_ = os.Remove(dstPath)
		return err
	}
	return out.Close()
}

// logEnd records a lease's end and returns its "ended" event (nil when it
// never started).
func (c *Coordinator) logEnd(x *Lease, held bool, extra map[string]any) map[string]any {
	now := c.now()
	var rec, ended map[string]any
	c.wake(x.ID)
	c.thaw(x, "")
	if held {
		c.closeExclusive(x, c.exclusiveResources(x), now)
		granted := now
		if x.Granted != nil {
			granted = *x.Granted
		}
		wait, run := round(granted-x.Asked, 1), round(now-granted, 1)
		e := map[string]any{"wait": wait, "run": run, "held": x.Running}
		for k, v := range c.peaks(x.ID) {
			e[k] = v
		}
		if disk := c.diskPeaks(x); len(disk) > 0 {
			e["disk_peak"] = disk
		}
		finalCG := c.finalTelemetry(x.ID)
		if kills := max(finalCG["oom_kill"], c.oomKills[x.ID]); kills > 0 {
			e["oom_kill"] = kills // learned as a memory kill (sizing.go)
		}
		if rb := finalCG["rbytes"]; rb > 0 {
			e["io_read_bytes"] = rb
		}
		if wb := finalCG["wbytes"]; wb > 0 {
			e["io_write_bytes"] = wb
		}
		if run > 0 {
			if v := finalCG["cpu_some"]; v > 0 {
				e["psi_cpu_avg"] = round(clamp(100.0*(float64(v)/1e6)/run, 0, 100), 2)
			}
			if v := finalCG["memory_some"]; v > 0 {
				e["psi_mem_avg"] = round(clamp(100.0*(float64(v)/1e6)/run, 0, 100), 2)
			}
			if v := finalCG["io_some"]; v > 0 {
				e["psi_io_avg"] = round(clamp(100.0*(float64(v)/1e6)/run, 0, 100), 2)
			}
		}
		if tel := c.tel[x.ID]; tel != nil {
			if tel.EnergyWh > 0 {
				e["energy_wh"] = round(tel.EnergyWh, 3)
			}
			if wa, ok := tel.wattsAvg(); ok && wa > 0 {
				e["watts_avg"] = round(wa, 1)
			}
			if tel.HasCost && tel.CostUSD > 0 {
				rounded := round(tel.CostUSD, 4)
				e["cost_usd"] = rounded
				e["power_cost_usd"] = rounded
				if tel.Currency != "" {
					e["currency"] = tel.Currency
				}
			}
			avgGPU, peakGPU, peakVRAM, hasUtil, hasVRAM := tel.gpuSummary()
			if hasVRAM {
				e["peak_vram_mib"] = round(float64(peakVRAM)/float64(MiB), 1)
			}
			if hasUtil && (avgGPU > 0 || peakGPU > 0) {
				e["gpu_pct_avg"] = round(avgGPU, 1)
				e["gpu_pct_peak"] = round(peakGPU, 1)
			}
		}
		for k, v := range extra {
			e[k] = v
		}
		// CPU seconds used: the largest of what the client's kernel counted,
		// the scope's counters and the sampled tree, since each can miss some
		// (processes nobody waited for; a run shorter than a sample).
		used, known := num(extra["cpu_s"])
		if usec := finalCG["usage_usec"]; usec > 0 {
			used, known = math.Max(used, float64(usec)/1e6), true
		}
		if tel := c.tel[x.ID]; tel != nil && tel.CPU != nil {
			used, known = math.Max(used, *tel.CPU), true
		}
		if known {
			e["cpu_s"] = round(used, 2)
		}
		ended = c.log("ended", x, e)
		c.noteEnd(x, extra)
		c.returnToReservation(x)
		if c.jobTelemetry {
			rec = c.jobRecord(x, now, wait, run, extra)
		}
	} else {
		e := map[string]any{"wait": round(now-x.Asked, 1)}
		for k, v := range extra {
			e[k] = v
		}
		c.log("cancelled", x, e)
	}
	delete(c.tel, x.ID)
	delete(c.telGroups, x.ID)
	delete(c.telFoundAt, x.ID)
	c.releaseLeasePorts(x.ID)
	c.releaseDiskSlot(x, held)
	c.endTmp(x.ID, rec)
	return ended
}

// -- per-job telemetry and temp directories

// endTmp queues the job's record and its private temp directory (moved aside
// at once, so nothing new lands in it) for FinishJobs.
func (c *Coordinator) endTmp(leaseID string, rec map[string]any) {
	if c.memoryOnly {
		return
	}
	path := ""
	if _, keep := c.State.KeepTmp[leaseID]; !keep && leaseIDPattern.MatchString(leaseID) {
		candidate := filepath.Join(c.tmpRoot, leaseID)
		if _, err := os.Lstat(candidate); err == nil {
			path = candidate
			gone := filepath.Join(c.tmpRoot, ".gone-"+leaseID)
			if os.Rename(candidate, gone) == nil {
				path = gone
			}
		}
	}
	if rec != nil || path != "" {
		c.pending = append(c.pending, pendingJob{rec, path})
	}
}

// sweepTmp removes, at start, private temp directories whose lease is gone.
func (c *Coordinator) sweepTmp() {
	if !ownedDir(c.tmpRoot) {
		return
	}
	live := map[string]bool{}
	for _, x := range append(append([]*Lease{}, c.State.Leases...), c.State.Queue...) {
		live[x.ID] = true
	}
	for id, until := range c.State.KeepTmp {
		if c.now() < until {
			live[id] = true
		} else {
			delete(c.State.KeepTmp, id)
		}
	}
	entries, err := os.ReadDir(c.tmpRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".gone-") || (leaseIDPattern.MatchString(name) && !live[name]) {
			removeTree(filepath.Join(c.tmpRoot, name))
		}
	}
}

// FinishJobs measures and removes ended leases' temp directories, then
// writes their job records. Runs outside the lock: a big temp tree takes a
// while.
func (c *Coordinator) FinishJobs() {
	c.mu.Lock()
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()
	for _, p := range pending {
		if p.Path != "" {
			size := treeBytes(p.Path)
			removeTree(p.Path)
			if p.Record != nil {
				p.Record["tb"] = size
			}
		}
		if p.Record != nil {
			c.appendJob(p.Record)
		}
	}
}

// appendJob appends one record to jobs/YYYY-MM.jsonl (UTC month of its
// end); on the first write of a new month, gzips the earlier months' files
// and drops those older than JobsKeepMonths. Never fails a request.
func (c *Coordinator) appendJob(rec map[string]any) {
	if c.memoryOnly {
		return
	}
	t, _ := num(rec["t"])
	month := time.Unix(int64(t), 0).UTC().Format("2006-01")
	err := func() error {
		if err := os.MkdirAll(c.jobsDir, 0o700); err != nil {
			return err
		}
		if month != c.jobsMonth {
			if err := compactJobs(c.jobsDir, month, JobsKeepMonths); err != nil {
				return err
			}
			c.jobsMonth = month
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(c.jobsDir, month+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(append(line, '\n'))
		return err
	}()
	if err != nil {
		c.stderr("agent-coord: jobs: %v", err)
	}
}

// jobRecord is the compact per-job record (short keys; see README "Job
// telemetry").
func (c *Coordinator) jobRecord(x *Lease, now, wait, run float64, extra map[string]any) map[string]any {
	rec := map[string]any{"v": 1, "id": x.ID, "t": round(now, 1), "as": x.Agent, "lb": x.Label}
	if x.Repo != "" {
		rec["repo"] = x.Repo
	}
	rec["c"], rec["m"] = x.Cores, x.Mem
	if x.IO {
		rec["io"] = 1
	}
	if x.Reserve {
		rec["rs"] = 1
	}
	if x.Running {
		rec["hold"] = 1
	}
	if len(x.Locks) > 0 {
		rec["lk"] = x.Locks
	}
	if x.Headroom != 0 {
		rec["hr"] = x.Headroom
	}
	if x.Priority != "" {
		rec["pr"] = x.Priority
	}
	if mode := exclusiveMode(x); mode != "" {
		rec["ex"] = mode
	}
	if x.Attempt > 1 {
		rec["at"] = x.Attempt
	}
	rec["xp"], rec["w"] = round(x.Expect, 1), wait
	granted := now
	if x.Granted != nil {
		granted = *x.Granted
	}
	if kinds := c.waitKinds(x, granted); len(kinds) > 0 {
		rec["wk"] = maxKey(kinds)
		if len(kinds) > 1 {
			wq := map[string]float64{}
			for k, v := range kinds {
				wq[k] = round(v, 1)
			}
			rec["wq"] = wq
		}
	}
	rec["r"] = run
	if code, ok := extra["code"]; ok {
		rec["x"] = code
	}
	if truthy(extra["signal"]) {
		rec["sg"] = extra["signal"]
	} else if isInt(extra["code"]) {
		code, _ := num(extra["code"])
		if _, crash := CrashSignals[int(code)-128]; crash {
			rec["sg"] = int(code) - 128 // a shell's report of a signal death
		}
	}
	if truthy(extra["why"]) {
		rec["why"] = extra["why"]
	}
	if v, ok := c.memPeak[x.ID]; ok {
		rec["mu"] = v
	}
	if v, ok := c.coresPeak[x.ID]; ok {
		rec["cps"] = round(v, 2)
	}
	if disk := c.diskPeaks(x); len(disk) > 0 {
		rec["dp"] = disk
	}
	tel := c.tel[x.ID]
	if tel == nil {
		tel = &telemetry{Groups: map[string]map[string]int64{}}
	}
	groups := []map[string]int64{}
	for _, name := range sortedKeys(tel.Groups) {
		groups = append(groups, tel.Groups[name])
	}
	total := func(key string) int64 {
		var sum int64
		for _, gr := range groups {
			sum += gr[key]
		}
		return sum
	}
	has := func(key string) bool {
		for _, gr := range groups {
			if _, ok := gr[key]; ok {
				return true
			}
		}
		return false
	}
	if len(groups) > 0 {
		tel.CPU = ptr(float64(total("usage_usec")) / 1e6)
		rec["src"] = "cg"
		rec["cu"] = round(float64(total("user_usec"))/1e6, 1)
		rec["cs"] = round(float64(total("system_usec"))/1e6, 1)
		if has("memory_peak") {
			rec["mp"] = total("memory_peak")
		}
		for _, pair := range [][2]string{{"oom", "oo"}, {"oom_kill", "ok"}, {"rbytes", "rb"}, {"wbytes", "wb"}} {
			if has(pair[0]) {
				rec[pair[1]] = total(pair[0])
			}
		}
		pressure := map[string][]float64{}
		for _, r := range []string{"cpu", "memory", "io"} {
			if has(r + "_some") {
				pressure[r[:1]] = []float64{round(float64(total(r+"_some"))/1e6, 1),
					round(float64(total(r+"_full"))/1e6, 1)}
			}
		}
		if len(pressure) > 0 {
			rec["ps"] = pressure
		}
	} else {
		var cpuUsed float64
		hasCPU := false
		if tel.CPU != nil {
			cpuUsed, hasCPU = math.Max(0, *tel.CPU), true
			rec["src"] = "tree"
		}
		if s, ok := num(extra["cpu_s"]); ok && s >= 0 {
			if !hasCPU || s > cpuUsed {
				cpuUsed, hasCPU = s, true
				rec["src"] = "rusage"
			}
		}
		if hasCPU {
			tel.CPU = ptr(cpuUsed)
		}
	}
	if tel.CPU != nil && run > 0 {
		cpuUsed := math.Max(0, *tel.CPU)
		rec["ca"] = round(cpuUsed/run, 2)
		if _, ok := rec["cu"]; !ok {
			rec["cu"] = round(cpuUsed, 1)
		}
	}
	if tel.Peak != 0 {
		rec["cp"] = round(tel.Peak, 2)
	}
	avgGPU, peakGPU, peakVRAM, hasUtil, hasVRAM := tel.gpuSummary()
	if hasUtil || hasVRAM {
		if hasUtil {
			rec["gu"], rec["gx"] = round(avgGPU, 1), round(peakGPU, 1)
		}
		if hasVRAM {
			rec["gm"] = peakVRAM
		}
	}
	if tel.EnergyWh > 0 {
		rec["ew"] = round(tel.EnergyWh, 3)
	}
	if tel.EnergyCPUJ > 0 {
		rec["ewc"] = round(tel.EnergyCPUJ/3600.0, 3)
	}
	if tel.EnergyGPUJ > 0 {
		rec["ewg"] = round(tel.EnergyGPUJ/3600.0, 3)
	}
	if wa, ok := tel.wattsAvg(); ok && wa > 0 {
		rec["wa"] = round(wa, 1)
	}
	if tel.HasCost && tel.CostUSD > 0 {
		rec["cost"] = round(tel.CostUSD, 4)
		if tel.Currency != "" {
			rec["cur"] = tel.Currency
		}
	}
	return rec
}

// maxKey is the key with the largest value (ties: the first in sorted order).
func maxKey(m map[string]float64) string {
	best, bestV := "", math.Inf(-1)
	for _, k := range sortedKeys(m) {
		if m[k] > bestV {
			best, bestV = k, m[k]
		}
	}
	return best
}

func sortedKeys[K cmp.Ordered, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// finalTelemetry reads the lease's cgroups once more (a scope is usually
// collected moments after its job exits) and returns their counters summed.
func (c *Coordinator) finalTelemetry(leaseID string) map[string]int64 {
	if len(c.telGroups[leaseID]) == 0 {
		return nil
	}
	tel := c.tel[leaseID]
	if tel == nil {
		tel = &telemetry{Groups: map[string]map[string]int64{}}
		c.tel[leaseID] = tel
	}
	for group := range c.telGroups[leaseID] {
		if latest := c.cgroupStats(group); latest != nil {
			tel.Groups[group] = latest
		}
	}
	sum := map[string]int64{}
	for _, gr := range tel.Groups {
		for k, v := range gr {
			sum[k] += v
		}
	}
	return sum
}

// peaks are a lease's measured peaks so far, for its "ended" event (sampled
// every tick, so a spike shorter than a tick can be missed; the scope's
// kernel peak catches it but includes page cache).
func (c *Coordinator) peaks(leaseID string) map[string]any {
	out := map[string]any{}
	if v, ok := c.memPeak[leaseID]; ok {
		out["mem_peak"] = v
	}
	if v, ok := c.scopePeak[leaseID]; ok {
		out["mem_peak_scope"] = v
	}
	if v, ok := c.coresPeak[leaseID]; ok {
		out["cores_peak"] = round(v, 2)
	}
	return out
}

// notePIDExited records that pid exited so only its liveness cache entry is
// invalidated instead of wiping all watched PIDs. pid <= 0 falls back to a
// full generation bump.
func (c *Coordinator) notePIDExited(pid int) {
	if pid <= 0 {
		c.exitGen.Add(1)
		return
	}
	c.exitedMu.Lock()
	if c.exitedPIDs == nil {
		c.exitedPIDs = map[int]struct{}{}
	}
	c.exitedPIDs[pid] = struct{}{}
	c.hasExitedPIDs.Store(true)
	c.exitedMu.Unlock()
}

// drainExitedPIDs removes any exited PIDs from c.aliveAt (caller holds c.mu).
func (c *Coordinator) drainExitedPIDs() {
	if !c.hasExitedPIDs.Load() {
		return
	}
	c.exitedMu.Lock()
	for pid := range c.exitedPIDs {
		delete(c.aliveAt, pid)
		delete(c.exitedPIDs, pid)
	}
	c.hasExitedPIDs.Store(false)
	c.exitedMu.Unlock()
}

// holderAlive says whether pid is still the process recorded as a holder:
// alive and, when its start time was recorded, started then (a reused PID,
// even another user's, is not the holder). Older state has no start time
// and keeps the plain check.
func (c *Coordinator) holderAlive(pid int, start string) bool {
	c.drainExitedPIDs()
	watched, isWatched := c.exitWatched[pid]
	isWatched = isWatched && watched == start
	gen := c.exitGen.Load()
	if mark, ok := c.aliveAt[pid]; ok && isWatched && mark.start == start && mark.gen == gen &&
		c.mono()-mark.at < LivenessReuse {
		return true // the kernel would have told us of its exit
	}
	delete(c.aliveAt, pid)
	if !c.alive(pid) || (start != "" && c.processStart(pid) != start) {
		return false
	}
	if isWatched {
		c.aliveAt[pid] = aliveMark{start, gen, c.mono()}
	}
	return true
}

// aliveMark is when an exit-watched holder was last found alive, and the
// exit generation then.
type aliveMark struct {
	start string
	gen   int64
	at    float64
}

// pidStart is pid's start time to record with it ("" if unknown).
func (c *Coordinator) pidStart(pid int) string {
	if pid <= 0 {
		return ""
	}
	return c.processStart(pid)
}

func (c *Coordinator) prune() bool {
	c.drainExitedPIDs()
	changed := false
	now := c.now()
	for _, isLease := range []bool{true, false} {
		list := &c.State.Queue
		if isLease {
			list = &c.State.Leases
		}
		var live []*Lease
		for i, x := range *list {
			managed := x.RunUnit != ""
			if managed && x.MissingSince == nil && !c.holderAlive(x.PID, x.PIDStart) {
				for _, name := range sortedKeys(x.PhaseLocks) {
					c.phaseRelease(x, name)
					c.cool(name, "holder died")
				}
				x.MissingSince = ptr(now)
				c.log("restarting", x, nil)
				changed = true
			}
			tracked := x.Unit != "" || x.Pidfile != "" || managed
			missing := now
			if x.MissingSince != nil {
				missing = *x.MissingSince
			}
			keep := false
			if tracked && now-missing < RestartGrace {
				keep = true
			} else if !tracked && c.holderAlive(x.PID, x.PIDStart) {
				keep = true
			} else if !tracked && c.orphan(x, now) {
				keep = true
				changed = true
			}
			if keep {
				if live != nil {
					live = append(live, x)
				}
				continue
			}
			if live == nil {
				live = make([]*Lease, i, len(*list)-1)
				copy(live, (*list)[:i])
			}
			why := "process exited"
			if tracked {
				why = "registration inactive"
			}
			if isLease {
				for _, name := range x.Locks {
					c.coolSlots(x, name, "holder died")
				}
			}
			c.logEnd(x, isLease, map[string]any{"why": why})
		}
		if live != nil {
			*list = live
			changed = true
		}
	}
	if c.pruneWatchers(now) {
		changed = true
	}
	for _, name := range c.plainLockNames() {
		for _, lock := range c.plainLocks(name) {
			died := lock.PID != nil && *lock.PID != 0 && !c.holderAlive(*lock.PID, lock.PIDStart)
			if died || (lock.Expires != nil && *lock.Expires != 0 && *lock.Expires < now) {
				c.dropPlainLock(name, lock)
				if died {
					c.cool(name, "holder died")
				} else {
					c.cool(name, "TTL lapsed")
				}
				changed = true
			}
		}
	}
	if len(c.State.Cooling) > 0 && c.pruneCooling(now) {
		changed = true
	}
	if len(c.State.SlotCooling) > 0 && c.pruneSlotCooling(now) {
		changed = true
	}
	if len(c.State.Sessions) > 0 && c.pruneSessions(now) {
		changed = true
	}
	if now-c.staleAt >= StaleEvery {
		c.staleAt = now
		changed = c.forgetStale(now) || changed
	}
	if changed {
		c.stateGen++
	}
	return changed
}

// resumeOrphanFn continues a stopped process, replaceable in tests.
var resumeOrphanFn = func(pid int, start string) error { return safeSignal(pid, start, sigCont) }

// orphan keeps a lease whose run client died without ending it (kill -9, a
// crash) while its command is still running: the command becomes the holder,
// so the lease's capacity, locks, temp directory and disk slot stay its own
// until it ends. False when there is no such command.
func (c *Coordinator) orphan(x *Lease, now float64) bool {
	if x.JobPID <= 1 || x.JobPID == x.PID || !c.alive(x.JobPID) || c.processStart(x.JobPID) != x.JobStart {
		return false
	}
	x.PID, x.PIDStart, x.Orphaned = x.JobPID, x.JobStart, ptr(now)
	if darwin {
		// Its client may have stopped it for using too much CPU (caps.go).
		for _, pid := range c.treePIDs(x.PID) {
			if start := c.processStart(pid); start != "" {
				_ = resumeOrphanFn(pid, start)
			}
		}
	}
	c.log("orphaned", x, map[string]any{"pid": x.JobPID})
	c.post("agent-coord", x.Agent, fmt.Sprintf("%s (%s): its agent-coord run process died but the command is still "+
		"running (PID %d), so the lease lasts until it ends. Stop the command to free it; "+
		"agent-coord release %s frees the lease without stopping it.", x.ID, x.Label, x.JobPID, x.ID))
	return true
}

// forgetStale drops what nobody will need again, so the state stays bounded
// however long the service runs: agents unseen for AgentForget that hold
// nothing, messages older than MessageForget, and the inbox positions of
// forgotten agents. Every message left is newer than a returning agent's
// last visit, so it sees none twice.
func (c *Coordinator) forgetStale(now float64) bool {
	changed := false
	busy := map[string]bool{}
	for _, x := range append(append([]*Lease{}, c.State.Leases...), c.State.Queue...) {
		busy[x.Agent] = true
	}
	for _, name := range c.plainLockNames() {
		for _, l := range c.plainLocks(name) {
			busy[l.Agent] = true
		}
	}
	for _, w := range c.State.Watchers {
		busy[w.Agent] = true
	}
	for name, a := range c.State.Agents {
		if !busy[name] && now-a.LastSeen > AgentForget {
			delete(c.State.Agents, name)
			c.side.agentsAt = time.Time{}
			changed = true
		}
	}
	changed = c.forgetPorts() || changed
	for name := range c.State.Read {
		if _, ok := c.State.Agents[name]; !ok && !busy[name] {
			delete(c.State.Read, name)
			changed = true
		}
	}
	keep := 0
	for keep < len(c.State.Messages) && now-c.State.Messages[keep].Time > MessageForget {
		keep++
	}
	if keep > 0 {
		c.State.Messages = append([]*Message{}, c.State.Messages[keep:]...)
		changed = true
	}
	for agent, at := range c.nudgedAt {
		if now-at >= NudgeEvery {
			delete(c.nudgedAt, agent)
		}
	}
	if c.compactLockGen("") {
		changed = true
	}
	return changed
}

func (c *Coordinator) pruneWatchers(now float64) bool {
	if len(c.State.Watchers) == 0 {
		return false
	}
	live := []*Watcher{}
	changed := false
	for _, w := range c.State.Watchers {
		if !c.holderAlive(w.PID, w.Start) {
			if w.KillAfter == nil {
				c.logWatcher("watch_ended", w, map[string]any{"why": "process exited"})
			}
			changed = true
			continue
		}
		if w.KillAfter != nil {
			if now >= *w.KillAfter {
				c.signalProcess(w.PID, w.Start, syscall.Signal(9), "")
				changed = true
				continue
			}
			live = append(live, w)
			continue
		}
		var why string
		if !c.holderAlive(w.OwnerPID, w.OwnerStart) {
			why = "owner exited"
		} else if now >= w.Expires {
			why = "expired"
		} else {
			live = append(live, w)
			continue
		}
		c.signalProcess(w.PID, w.Start, syscall.Signal(15), "")
		// Let agent-wait stop its child command and post a result first.
		w.KillAfter = ptr(now + Tick)
		live = append(live, w)
		c.logWatcher("watch_ended", w, map[string]any{"why": why})
		changed = true
	}
	c.State.Watchers = live
	return changed
}

func (c *Coordinator) refreshTracking(stamp float64) {
	if stamp-c.trackAt < TrackInterval {
		return
	}
	c.trackAt = stamp
	type target struct{ id, unit, pidfile string }
	c.mu.Lock()
	targets := []target{}
	runners := map[int]bool{}
	for _, x := range c.State.Leases {
		if x.Pidfile != "" || x.Unit != "" {
			targets = append(targets, target{x.ID, x.Unit, x.Pidfile})
		}
		// The runner can forward signals into an otherwise protected scope.
		if !x.Running {
			runners[x.PID] = true
		}
	}
	c.mu.Unlock()
	if c.commandGuard != nil {
		for _, hit := range c.commandGuard.Sample(runners) {
			summary := "command RAM ceiling: " + rssOverLimit(float64(hit.RSS), float64(hit.Limit))
			c.stderr("agent-coord: %s: %s", hit.Scope, summary)
			c.mu.Lock()
			c.appendHistory(map[string]any{"time": round(c.now(), 1), "event": "command-memory-limit",
				"agent": hit.Owner, "scope": hit.Scope, "mem_peak": hit.RSS, "mem_limit": hit.Limit})
			c.post("agent-coord", hit.Owner, fmt.Sprintf("%s; stopping %s in %s", summary, hit.Command, quoteText(hit.Cwd)))
			c.save()
			c.mu.Unlock()
		}
	}
	units, files := map[string]int{}, map[string]int{}
	for _, t := range targets {
		if t.unit != "" {
			if _, ok := units[t.unit]; !ok {
				units[t.unit] = c.unitPID(t.unit)
			}
		}
		if t.pidfile != "" {
			if _, ok := files[t.pidfile]; !ok {
				files[t.pidfile] = c.readPidfile(t.pidfile)
			}
		}
	}
	found := map[string]int{}
	for _, t := range targets {
		found[t.id] = 0
		for _, pid := range []int{units[t.unit], files[t.pidfile]} {
			if pid > 0 && c.alive(pid) {
				found[t.id] = pid
				break
			}
		}
	}
	now := c.now()
	changed := false
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.State.Leases {
		pid, ok := found[x.ID]
		if !ok {
			continue
		}
		if pid != x.PID {
			for _, name := range sortedKeys(x.PhaseLocks) {
				c.phaseRelease(x, name)
				c.cool(name, "holder died")
			}
			x.PID, x.PIDStart = pid, c.pidStart(pid)
			c.forgetCPU(x.ID)
			delete(c.measuredCores, x.ID)
			delete(c.trees, x.ID)
			changed = true
		}
		if pid != 0 && x.MissingSince != nil {
			x.MissingSince = nil
			c.log("resumed", x, nil)
			changed = true
		} else if pid == 0 && x.MissingSince == nil {
			x.MissingSince = ptr(now)
			c.log("restarting", x, nil)
			changed = true
		}
	}
	if changed {
		c.stateGen++
		c.save()
		c.syncExitWatches()
	}
}

// forgetCPU drops a lease's CPU samples (its process changed).
func (c *Coordinator) forgetCPU(id string) {
	delete(c.ownCores, id)
	delete(c.rawCores, id)
	delete(c.sizeAvg, id)
	if c.cpuSample != nil {
		delete(c.cpuSample.Secs, id)
	}
	if c.peakCPU != nil {
		delete(c.peakCPU.Secs, id)
	}
}

// quoteText quotes s for a message: in single quotes, or double quotes if s
// has a single quote and no double quote; backslashes, the quote,
// tabs, newlines and other control characters are escaped.
func quoteText(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(quote):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// lockOwner says who holds named resource name (its first holder; "" if
// nobody).
func (c *Coordinator) lockOwner(name, leaseID string) string {
	if holds := c.lockHolds(name, leaseID); len(holds) > 0 {
		return holds[0].who
	}
	return ""
}

func sameSet(a, b []string) bool {
	set := func(l []string) map[string]bool {
		m := map[string]bool{}
		for _, x := range l {
			m[x] = true
		}
		return m
	}
	sa, sb := set(a), set(b)
	if len(sa) != len(sb) {
		return false
	}
	for k := range sa {
		if !sb[k] {
			return false
		}
	}
	return true
}

func sameDisk(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func sameRun(existing, lease *Lease) bool {
	base := []string{}
	for _, name := range existing.Locks {
		if had, phase := existing.PhaseLocks[name]; !phase || had {
			base = append(base, name)
		}
	}
	exclusive := []string{}
	for _, name := range existing.ExclusiveLocks {
		if _, phase := existing.PhaseLocks[name]; !phase {
			exclusive = append(exclusive, name)
		}
	}
	return sameSet(base, lease.Locks) && sameSet(exclusive, lease.ExclusiveLocks) &&
		existing.Agent == lease.Agent && existing.Label == lease.Label &&
		existing.Cores == lease.Cores && existing.Mem == lease.Mem &&
		sameDisk(existing.Disk, lease.Disk) && existing.Exclusive == lease.Exclusive &&
		existing.ExclusiveMemory == lease.ExclusiveMemory &&
		existing.Headroom == lease.Headroom && existing.IO == lease.IO
}

// reservedDisk is what running leases hold on mount: their reservations,
// or the largest drop in its free space measured since one of them started
// when that is more (a job writing past its reservation).
func (c *Coordinator) reservedDisk(mount string) int64 {
	var sum int64
	for _, x := range c.State.Leases {
		sum += x.Disk[mount]
	}
	return max(sum, c.diskMeasured(mount))
}

func (c *Coordinator) seen(agent, cwd string) {
	entry, ok := c.State.Agents[agent]
	if !ok {
		entry = &AgentSeen{}
		c.State.Agents[agent] = entry
		c.side.agentsAt = time.Time{} // a new agent is saved at once
	}
	entry.LastSeen = c.now()
	if cwd != "" && cwd != entry.Cwd {
		entry.Cwd = cwd
		c.side.agentsAt = time.Time{}
	}
}

func (c *Coordinator) post(sender, to, text string) {
	if c.hooks.post != nil && c.hooks.post(sender, to, text) {
		return
	}
	m := &Message{ID: c.State.Next, Time: c.now(), From: sender, To: to, Text: text}
	c.State.Messages = append(c.State.Messages, m)
	c.State.Next++
	c.appendMessage(m)
	if n := len(c.State.Messages); n > MaxMessages {
		c.State.Messages = append([]*Message{}, c.State.Messages[n-MaxMessages:]...)
	}
}

// walkCache keeps each process tree walked in the last WalkReuse seconds, so
// a tick's several readings of a lease share one walk. Request handling that
// needs a fresh tree (a nested lease's parent) calls c.treePIDs directly.
type walkCache struct {
	mu    sync.Mutex
	walk  func(pid int) []int // the platform's treePIDs (tests count calls)
	trees map[int]walked
}

type walked struct {
	at   time.Time
	pids []int
}

// WalkReuse is how long a walked tree is reused: well under one tick.
const WalkReuse = 0.5

func (w *walkCache) tree(pid int) []int {
	now := time.Now()
	w.mu.Lock()
	if t, ok := w.trees[pid]; ok && now.Sub(t.at).Seconds() < WalkReuse {
		w.mu.Unlock()
		return t.pids
	}
	w.mu.Unlock()
	pids := w.walk(pid)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.trees == nil {
		w.trees = map[int]walked{}
	}
	for p, t := range w.trees {
		if now.Sub(t.at).Seconds() >= WalkReuse {
			delete(w.trees, p)
		}
	}
	w.trees[pid] = walked{now, pids}
	return pids
}

type stampedFootprint struct {
	at    time.Time
	bytes int64
}

// FootprintReuse is how long admission reuses a measured footprint; ticks
// refresh it well within that.
const FootprintReuse = 5.0

// recentFootprint is pid's footprint from the last FootprintReuse seconds,
// if real hooks measured one.
func (c *Coordinator) recentFootprint(pid int) (int64, bool) {
	if c.measured == nil {
		return 0, false
	}
	c.walks.mu.Lock()
	defer c.walks.mu.Unlock()
	m, ok := c.measured[pid]
	if !ok || time.Since(m.at).Seconds() >= FootprintReuse {
		delete(c.measured, pid)
		return 0, false
	}
	return m.bytes, true
}

// Flush saves everything still pending (the state, including agents' last
// seen times, and what was learned); the service calls it on the way out.
func (c *Coordinator) Flush() {
	c.mu.Lock()
	stopping := c.stopping
	c.mu.Unlock()
	if stopping != nil {
		select {
		case <-stopping:
			c.bedsideWG.Wait()
		default:
		}
	}
	if c.memoryOnly {
		return
	}
	c.flushLearned()
	c.mu.Lock()
	c.side.agentsAt = time.Time{}
	if !c.coalesce {
		c.save()
		c.mu.Unlock()
		c.rotWG.Wait()
		c.unitWG.Wait()
		c.prevWG.Wait()
		return
	}
	c.dirty = true
	c.mu.Unlock()
	c.flushState()
	c.rotWG.Wait()
	c.unitWG.Wait()
	c.prevWG.Wait()
}

// encodeState is the core of the state (leases, queue, inbox positions,
// locks, watchers, next ID): small, and saved on every change. Messages and
// agents live in their own files (sidefiles.go).
func (c *Coordinator) encodeState() ([]byte, error) {
	core := *c.State
	core.Version, core.Messages, core.Agents = stateVersion, nil, nil
	core.Peaks = c.savedPeaks()
	return json.Marshal(&core)
}

// savedPeaks are the running leases' sampled peaks, saved with the state so
// a service restart does not reset them (#41).
func (c *Coordinator) savedPeaks() map[string]*LeasePeaks {
	out := map[string]*LeasePeaks{}
	for _, x := range c.State.Leases {
		p := &LeasePeaks{Mem: c.memPeak[x.ID], MemScope: c.scopePeak[x.ID], OOMKills: c.oomKills[x.ID]}
		if v, ok := c.coresPeak[x.ID]; ok {
			p.Cores = round(v, 3)
		}
		if base, ok := c.diskBase[x.ID]; ok {
			p.DiskBase = base
			p.Disk = c.diskGrowth[x.ID]
		}
		if tel := c.tel[x.ID]; tel != nil {
			p.EnergyCPUJ = round(tel.EnergyCPUJ, 3)
			p.EnergyGPUJ = round(tel.EnergyGPUJ, 3)
			p.EnergyWh = round(tel.EnergyWh, 4)
			p.WattsSum = round(tel.WattsSum, 3)
			p.WattsSamples = tel.WattsSamples
			p.CostUSD = round(tel.CostUSD, 6)
			p.Currency = tel.Currency
			p.HasCost = tel.HasCost
			p.PeakVRAMBytes = tel.PeakVRAMBytes
			p.GPUPctSum = round(tel.GPUPctSum, 2)
			p.GPUPctPeak = round(tel.GPUPctPeak, 2)
			p.GPUPctSamples = tel.GPUPctSamples
		}
		if p.Mem != 0 || p.MemScope != 0 || p.Cores != 0 || p.OOMKills != 0 || p.DiskBase != nil ||
			p.EnergyWh != 0 || p.PeakVRAMBytes != 0 || p.GPUPctSamples != 0 {
			out[x.ID] = p
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// restorePeaks takes the saved peaks of the leases still held back into
// the sampled ones; a held lease without a saved memory peak (an older
// state file, or a crash before the first save) takes its scope's kernel
// peak at the first sample instead.
func (c *Coordinator) restorePeaks() {
	saved := c.State.Peaks
	c.State.Peaks = nil
	for _, x := range c.State.Leases {
		p := saved[x.ID]
		if p == nil || p.Mem == 0 {
			c.seedPeak[x.ID] = true
		}
		if p == nil {
			continue
		}
		if p.Mem > 0 {
			c.memPeak[x.ID] = p.Mem
		}
		if p.MemScope > 0 {
			c.scopePeak[x.ID] = p.MemScope
		}
		if p.Cores > 0 {
			c.coresPeak[x.ID] = p.Cores
		}
		if p.OOMKills > 0 {
			c.oomKills[x.ID] = p.OOMKills
		}
		if p.DiskBase != nil {
			c.diskBase[x.ID] = canonicalizeDiskMap(p.DiskBase, false)
			if p.Disk != nil {
				c.diskGrowth[x.ID] = canonicalizeDiskMap(p.Disk, false)
			}
		}
		if p.EnergyWh != 0 || p.EnergyCPUJ != 0 || p.EnergyGPUJ != 0 || p.WattsSamples != 0 ||
			p.PeakVRAMBytes != 0 || p.GPUPctSamples != 0 {
			tel := c.tel[x.ID]
			if tel == nil {
				tel = &telemetry{Groups: map[string]map[string]int64{}}
				c.tel[x.ID] = tel
			}
			tel.EnergyCPUJ = p.EnergyCPUJ
			tel.EnergyGPUJ = p.EnergyGPUJ
			tel.EnergyWh = p.EnergyWh
			tel.WattsSum = p.WattsSum
			tel.WattsSamples = p.WattsSamples
			tel.CostUSD = p.CostUSD
			tel.Currency = p.Currency
			tel.HasCost = p.HasCost
			tel.PeakVRAMBytes = p.PeakVRAMBytes
			tel.GPUPctSum = p.GPUPctSum
			tel.GPUPctPeak = p.GPUPctPeak
			tel.GPUPctSamples = p.GPUPctSamples
		}
	}
}
