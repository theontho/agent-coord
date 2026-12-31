package main

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
)

// Lease is a request in the line (queue) or a granted lease. Optional keys
// are omitted when unset so the state stays close to what older versions
// wrote; fields whose presence matters are pointers.
type Lease struct {
	ID           string           `json:"id"`
	Agent        string           `json:"agent"`
	PID          int              `json:"pid"`
	Cores        float64          `json:"cores"`
	Mem          int64            `json:"mem"`
	Label        string           `json:"label"`
	Exclusive    bool             `json:"exclusive"`
	Asked        float64          `json:"asked"`
	Cwd          string           `json:"cwd"`
	Locks        []string         `json:"locks"`
	Expect       float64          `json:"expect"`
	ExpectSource string           `json:"expect_source"`
	Disk         map[string]int64 `json:"disk"`
	DiskSlotSize int64            `json:"disk_slot_size,omitempty"` // run --disk-slot SIZE
	DiskSlotReq  string           `json:"disk_slot_req,omitempty"`  // run --disk-slot slotN
	DiskSlotKeep bool             `json:"disk_slot_keep,omitempty"` // run --keep
	DiskSlot     string           `json:"disk_slot,omitempty"`      // assigned slot name
	DiskSlotPath string           `json:"disk_slot_path,omitempty"` // assigned slot path

	ExclusiveMemory bool     `json:"exclusive_memory,omitempty"`
	ExclusiveLocks  []string `json:"exclusive_locks,omitempty"`
	IO              bool     `json:"io,omitempty"`
	Reserve         bool     `json:"reserve,omitempty"`
	WSL             bool     `json:"wsl,omitempty"`              // Windows: attribute vmmemWSL CPU and memory to this lease
	FromReservation string   `json:"from_reservation,omitempty"` // started in this --reserve lease's capacity
	Peak            int64    `json:"peak,omitempty"`             // --peak: a measured peak; admission counts it (plus PeakSizingMargin), not Mem
	Repo            string   `json:"repo,omitempty"`
	PrivateTmp      bool     `json:"private_tmp,omitempty"`
	Priority        string   `json:"priority,omitempty"`
	Headroom        float64  `json:"headroom,omitempty"`
	Pidfile         string   `json:"pidfile,omitempty"`
	Unit            string   `json:"unit,omitempty"`
	RunUnit         string   `json:"run_unit,omitempty"`

	Granted      *float64 `json:"granted,omitempty"`
	Running      bool     `json:"running,omitempty"`
	MissingSince *float64 `json:"missing_since,omitempty"`
	Tmp          string   `json:"tmp,omitempty"`

	// Locks taken for a phase of the run (agent-coord phase): name -> whether
	// the lease already held it as a plain lock before the phase.
	PhaseLocks           map[string]bool   `json:"phase_locks,omitempty"`
	ExclusiveUsage       map[string]*Usage `json:"exclusive_usage,omitempty"`
	ExclusiveWarnings    map[string]string `json:"exclusive_warnings,omitempty"`
	ExclusiveOverrunTold bool              `json:"exclusive_overrun_told,omitempty"`
	OverrunTold          string            `json:"overrun_told,omitempty"`
	OverrunReason        string            `json:"overrun_reason,omitempty"`

	BackfillReason  string             `json:"backfill_reason,omitempty"`
	BackfillHead    string             `json:"backfill_head,omitempty"`
	ShortPass       bool               `json:"short_pass,omitempty"`    // passed the head for being short (sharing.go)
	Shared          bool               `json:"shared,omitempty"`        // a CPU weight, no quota (sharing.go)
	ShareCapable    bool               `json:"share_capable,omitempty"` // host enforces work-conserving burst (macOS)
	Reason          string             `json:"reason,omitempty"`
	ReasonKind      string             `json:"reason_kind,omitempty"`
	HeadSince       *float64           `json:"head_since,omitempty"`
	ProjectedStart  *float64           `json:"projected_start,omitempty"`
	ProjectedEnding []string           `json:"projected_ending,omitempty"`
	Corrections     int                `json:"corrections,omitempty"` // a holder's overrun corrections so far (holderEnd)
	Nudged          bool               `json:"nudged,omitempty"`
	StuckTold       bool               `json:"stuck_told,omitempty"`
	SizeTold        bool               `json:"size_told,omitempty"`  // told it would start at its label's peak
	Attempt         int                `json:"attempt,omitempty"`    // run --oom-retry: 2 for the first retry
	BlockTold       bool               `json:"block_told,omitempty"` // an --exclusive holder: told it blocks the line
	Demoted         string             `json:"demoted,omitempty"`    // was --exclusive: why it no longer is
	IOHint          bool               `json:"io_hint,omitempty"`
	WaitKinds       map[string]float64 `json:"wait_kinds,omitempty"`
	WaitKindAt      *WaitKindAt        `json:"wait_kind_at,omitempty"`

	// Elastic (--cores MIN:MAX) leases and projects (elastic.go). Cores is
	// the size in force: MIN while queued, the grant once running.
	Project        string   `json:"project,omitempty"` // the --project name the client sent
	Client         int      `json:"client,omitempty"`  // client protocol version (ClientVersion)
	MinCores       float64  `json:"min_cores,omitempty"`
	MaxCores       float64  `json:"max_cores,omitempty"`
	Elastic        bool     `json:"elastic,omitempty"` // resizable: runs in a scope the service names
	Scope          string   `json:"scope,omitempty"`
	ScopeReady     bool     `json:"scope_ready,omitempty"`
	Slice          string   `json:"slice,omitempty"`         // its project's slice (Linux scopes)
	CPUWeight      string   `json:"cpu_weight,omitempty"`    // its scope's: 100, or idle (run --idle)
	AllowedCPUs    string   `json:"allowed_cpus,omitempty"`  // cpuset pin when cpuset is delegated (Linux)
	SharedCPUs     bool     `json:"shared_cpus,omitempty"`   // timing lease temporarily sharing the last CPU
	InitialQuota   bool     `json:"initial_quota,omitempty"` // shared lease spawned with initial CPUQuota under guarantee barrier
	ResizedAt      *float64 `json:"resized_at,omitempty"`
	ResizeKind     string   `json:"resize_kind,omitempty"`
	ResizeNote     string   `json:"resize_note,omitempty"`
	ResizeFailures int      `json:"resize_failures,omitempty"`
	ResizeRetryAt  float64  `json:"resize_retry_at,omitempty"`
	ShrinkTold     string   `json:"shrink_told,omitempty"`
	UnfairTold     bool     `json:"unfair_told,omitempty"`

	// Liveness and lock generations (locks.go): the PID's start time when
	// recorded (a reused PID is not the holder), and each lock's generation.
	PIDStart string           `json:"pid_start,omitempty"`
	LockGens map[string]int64 `json:"lock_gens,omitempty"`

	// The command "run" started, as its client reported it: if the client
	// dies first, the lease goes on with this process as its holder
	// (Orphaned: since when).
	JobPID   int      `json:"job_pid,omitempty"`
	JobStart string   `json:"job_start,omitempty"`
	Orphaned *float64 `json:"orphaned,omitempty"`

	// Paused for host pressure (pressure.go): since when, for which
	// resource (mem or io), how ("unit NAME" frozen, or "signal": the job's
	// processes stopped, listed with their start times).
	Frozen     *float64       `json:"frozen,omitempty"`
	FrozenFor  string         `json:"frozen_for,omitempty"`
	FrozenHow  string         `json:"frozen_how,omitempty"`
	FrozenPIDs map[int]string `json:"frozen_pids,omitempty"`

	measurementBlockedSince *float64 // host wait begun with no leases; may persist through backfill
	atMin                   bool     // planning only: a backfilled request starts at its MIN
}

// Usage tracks how a lease used an exclusive resource.
type Usage struct {
	Since     float64  `json:"since"`
	Observed  float64  `json:"observed"`
	Active    float64  `json:"active"`
	SampleAt  *float64 `json:"sample_at,omitempty"`
	IdleSince *float64 `json:"idle_since,omitempty"`
	Busy      *bool    `json:"busy,omitempty"`
}

// WaitKindAt is the current wait reason and when it began: [kind, time].
type WaitKindAt struct {
	Kind string
	At   float64
}

func (w WaitKindAt) MarshalJSON() ([]byte, error) { return json.Marshal([]any{w.Kind, w.At}) }

func (w *WaitKindAt) UnmarshalJSON(data []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil || len(pair) != 2 {
		return fmt.Errorf("wait_kind_at: want [kind, time]")
	}
	if err := json.Unmarshal(pair[0], &w.Kind); err != nil {
		return err
	}
	return json.Unmarshal(pair[1], &w.At)
}

// Message is an inbox message.
type Message struct {
	ID   int     `json:"id"`
	Time float64 `json:"time"`
	From string  `json:"from"`
	To   string  `json:"to"`
	Text string  `json:"text"`
}

// Lock is a named resource owned outside any lease (agent-coord lock).
type Lock struct {
	Agent    string   `json:"agent"`
	Reason   string   `json:"reason"`
	Since    float64  `json:"since"`
	PID      *int     `json:"pid"`
	Expires  *float64 `json:"expires"`
	PIDStart string   `json:"pid_start,omitempty"` // PID's start time when locked
	Gen      int64    `json:"gen,omitempty"`       // generation (fencing token): see locks.go
}

// Watcher is an agent-wait process registered without a compute lease.
type Watcher struct {
	ID         string   `json:"id"`
	Agent      string   `json:"agent"`
	Label      string   `json:"label"`
	PID        int      `json:"pid"`
	Start      string   `json:"start"`
	OwnerPID   int      `json:"owner_pid"`
	OwnerStart string   `json:"owner_start"`
	Expires    float64  `json:"expires"`
	Expect     float64  `json:"expect"`
	Cores      float64  `json:"cores"`
	Mem        int64    `json:"mem"`
	KillAfter  *float64 `json:"kill_after,omitempty"`
}

// AgentSeen records when an agent last talked to the service.
type AgentSeen struct {
	LastSeen float64 `json:"last_seen"`
	Cwd      string  `json:"cwd,omitempty"`
	PID      int     `json:"pid,omitempty"` // its CLI's process, from "agent --adopt"
	CLI      string  `json:"cli,omitempty"` // that CLI's name
}

// State is everything the service keeps: state.json, plus messages.jsonl
// and agents.json for its two bulky parts (sidefiles.go).
type State struct {
	Version  int                   `json:"version,omitempty"` // stateVersion (staterecover.go)
	Leases   []*Lease              `json:"leases"`
	Queue    []*Lease              `json:"queue"`
	Messages []*Message            `json:"messages,omitempty"` // messages.jsonl (read from older state files)
	Read     map[string]int        `json:"read"`
	Agents   map[string]*AgentSeen `json:"agents,omitempty"` // agents.json (read from older state files)
	Locks    map[string]*Lock      `json:"locks"`
	Watchers []*Watcher            `json:"watchers"`
	Next     int                   `json:"next"`
	Alerts   []*Alert              `json:"alerts,omitempty"`   // active alerts (alerts.go)
	Failures map[string][]float64  `json:"failures,omitempty"` // unattended runs' recent failures in a row
	Ports    []*PortBlock          `json:"ports,omitempty"`    // held port blocks (ports.go)

	LockGen map[string]int64 `json:"lock_gen,omitempty"` // each lock name's last generation (never reused)
	// KeepTmp: temp directories found at a recovery, and until when (Unix
	// time) nothing deletes them: their jobs may run unknown to the state.
	KeepTmp  map[string]float64  `json:"keep_tmp,omitempty"`
	GenFloor int64               `json:"gen_floor,omitempty"` // generations start above it (set when LockGen was lost)
	Cooling  map[string]*Cooling `json:"cooling,omitempty"`   // locks freed uncleanly, held back for the lock delay
	Sessions map[string]*Session `json:"sessions,omitempty"`  // opt-in per-name session tokens (sessions.go)

	// Counted resources ([resources.NAME] count = N, locks.go): Locks holds
	// a name's first plain holder, as for any lock, and LockSlots the others;
	// SlotCooling is their slots cooling after an unclean loss.
	LockSlots   map[string][]*Lock    `json:"lock_slots,omitempty"`
	SlotCooling map[string][]*Cooling `json:"slot_cooling,omitempty"`

	// Running leases' sampled peaks by lease ID: filled only while encoding
	// and loading (the coordinator keeps them in its own maps).
	Peaks map[string]*LeasePeaks `json:"peaks,omitempty"`

	Penalties map[string]*Penalty `json:"penalties,omitempty"` // agents' penalty records (penalty.go)
	DiskPool  *DiskPoolState      `json:"disk_pool,omitempty"` // pre-provisioned quota'd disk slots (diskpool.go)
}

// LeasePeaks is what a running lease's samples have measured so far.
type LeasePeaks struct {
	Mem           int64            `json:"mem,omitempty"`             // sampled memory peak
	MemScope      int64            `json:"mem_scope,omitempty"`       // run scopes' kernel memory.peak
	Cores         float64          `json:"cores,omitempty"`           // smoothed CPU peak
	OOMKills      int64            `json:"oom_kill,omitempty"`        // its cgroups' oom_kill count
	DiskBase      map[string]int64 `json:"disk_base,omitempty"`       // per mount: free when first seen
	Disk          map[string]int64 `json:"disk,omitempty"`            // per mount: largest drop in free space
	EnergyCPUJ    float64          `json:"energy_cpu_j,omitempty"`    // accumulated CPU energy (J)
	EnergyGPUJ    float64          `json:"energy_gpu_j,omitempty"`    // accumulated GPU energy (J)
	EnergyWh      float64          `json:"energy_wh,omitempty"`       // accumulated energy (Wh)
	WattsSum      float64          `json:"watts_sum,omitempty"`       // sum of apportioned watts samples
	WattsSamples  int64            `json:"watts_samples,omitempty"`   // count of watts samples
	CostUSD       float64          `json:"cost_usd,omitempty"`        // accumulated energy cost
	Currency      string           `json:"currency,omitempty"`        // cost currency symbol
	HasCost       bool             `json:"has_cost,omitempty"`        // price_per_kwh was known
	PeakVRAMBytes int64            `json:"peak_vram_bytes,omitempty"` // peak per-PID VRAM (bytes)
	GPUPctSum     float64          `json:"gpu_pct_sum,omitempty"`     // sum of per-PID GPU % samples
	GPUPctPeak    float64          `json:"gpu_pct_peak,omitempty"`    // peak per-PID GPU %
	GPUPctSamples int64            `json:"gpu_pct_samples,omitempty"` // count of per-PID GPU % samples
}

func newState() *State {
	return &State{Leases: []*Lease{}, Queue: []*Lease{}, Messages: []*Message{},
		Read: map[string]int{}, Agents: map[string]*AgentSeen{}, Locks: map[string]*Lock{},
		Watchers: []*Watcher{}, Next: 1}
}

// VM is a measured guest (QEMU, or WSL2/Hyper-V workers on Windows).
type VM struct {
	PID        int     `json:"pid"`
	Name       string  `json:"name"`
	Cores      float64 `json:"cores"`
	Mem        int64   `json:"mem"`
	CPUSeconds float64 `json:"cpu_seconds,omitempty"`
}

// Sample is one host measurement (see measure).
type Sample struct {
	VMs             []VM
	Busy            float64
	Available       int64
	CommitAvailable int64 // Windows: bytes still committable, not extra RAM
	CPUPSI          *float64
	Pressure        *HostPressure // nil without PSI (pressure.go)
}

// ---------------------------------------------------------------- helpers

func ptr[T any](v T) *T { return &v }

// lastN is the last n items of list (all of them when n <= 0 or there are fewer).
func lastN[T any](list []T, n int) []T {
	if n > 0 && len(list) > n {
		return list[len(list)-n:]
	}
	return list
}

func human(size float64) string { return fmt.Sprintf("%.1fG", size/float64(GiB)) }

// humanCap formats a memory size like human(), except positive sizes under
// 100 MiB (which would otherwise round to "0.0G") use humanBytesShort (e.g. "45M").
func humanCap(size float64) string {
	if size > 0 && size < float64(100*MiB) {
		return humanBytesShort(size)
	}
	return human(size)
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func repoLabel(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "unknown"
	}
	base := filepath.Base(filepath.Clean(dir))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "unknown"
	}
	return base
}

// g formats v: whole numbers below 1e15 as integers, others as %.6g.
func g(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.6g", v)
}

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.RoundToEven(v*p) / p
}

// exclusiveMode is "machine" for --exclusive, "lock" for --exclusive-lock, else "".
func exclusiveMode(x *Lease) string {
	if x.Exclusive {
		return "machine"
	}
	if len(x.ExclusiveLocks) > 0 {
		return "lock"
	}
	return ""
}

func contains[T comparable](list []T, v T) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func intersects(a, b []string) bool {
	for _, x := range a {
		if contains(b, x) {
			return true
		}
	}
	return false
}

func dedupe(list []string) []string {
	out := []string{}
	for _, x := range list {
		if !contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

func remove[T comparable](list []T, v T) []T {
	for i, x := range list {
		if x == v {
			return append(list[:i:i], list[i+1:]...)
		}
	}
	return list
}

// waitKind is a stable category for a wait: the head's kind, or why a later
// request is held back (backfill rules, ship priority, the line).
func waitKind(kind string) string {
	if strings.HasPrefix(kind, "backfill held") {
		if strings.Contains(kind, "(ship priority)") {
			return "priority"
		}
		return "backfill"
	}
	if strings.HasPrefix(kind, "backfill") {
		return "line"
	}
	return kind
}
