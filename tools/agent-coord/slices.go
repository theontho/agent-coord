package main

// Where lease scopes live in the systemd user manager (Linux), and the unit
// properties they get. The tree:
//
//	agents.slice                 agent CLIs (agent-coord agent), RAM ceiling
//	leases.slice                 every lease: CPUWeight lease_cpu_weight (low)
//	└─ leases-PROJECT.slice      one per project: CPUWeight 100 x its weight
//	   └─ agent-coord-L…scope   one lease (or a --detach service)
//
// Weights are work-conserving: a lease takes any CPU nobody else wants, and
// under contention the agent CLIs (weight 100) come first, then projects
// split the leases' part by their configured weights.

import (
	"fmt"
	"hash/fnv"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LeasesSlice is the parent of the project slices.
const LeasesSlice = "leases.slice"

// AgentsSlice holds interactive agent CLI scopes.
const AgentsSlice = "agents.slice"

// MaxAgentsMemoryLow caps agents.slice's MemoryLow fraction well below RAM:
// the kernel warns that overcommitted memory protection can cause constant OOMs.
const MaxAgentsMemoryLow = 0.50

// anySlice is a slice name the service may give its client.
var anySlice = regexp.MustCompile(`^leases-[A-Za-z0-9:_.\\-]+\.slice$`)

// systemdEscape escapes s as systemd-escape does for a unit name part:
// "/" becomes "-", ASCII letters, digits, ":", "_" and "." (not leading)
// stay, every other byte is \xNN.
func systemdEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '/':
			b.WriteByte('-')
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == ':' || c == '_' ||
			c == '.' && i > 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String()
}

// projectSlice is the slice of project's leases. Long names are cut and
// keep a hash, within systemd's 255-byte unit name limit.
func projectSlice(project string) string {
	if project == "" {
		project = "default"
	}
	escaped := systemdEscape(strings.Trim(project, "/"))
	if escaped == "" {
		escaped = "default"
	}
	if len(escaped) > 160 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(project))
		cut := escaped[:150]
		if i := strings.LastIndexByte(cut[147:], '\\'); i >= 0 {
			cut = cut[:147+i] // never split an \xNN
		}
		escaped = fmt.Sprintf("%s_%08x", cut, h.Sum32())
	}
	return "leases-" + escaped + ".slice"
}

// sliceWeight is a project slice's CPUWeight: 100 x the project's weight.
func sliceWeight(weight float64) int {
	return int(math.Min(10000, math.Max(1, math.Round(100*weight))))
}

// systemdVersionFn is systemdVersion, replaceable in tests.
var systemdVersionFn = systemdVersion

var (
	versionOnce sync.Once
	versionNum  int
)

// systemdVersion is systemd-run's version, or 0 when unknown.
func systemdVersion() int {
	versionOnce.Do(func() {
		out, err := runOutput(5*time.Second, "", "systemd-run", "--version")
		if err == nil {
			versionNum = parseSystemdVersion(out)
		}
	})
	return versionNum
}

func parseSystemdVersion(out string) int {
	fields := strings.Fields(out)
	if len(fields) < 2 || fields[0] != "systemd" {
		return 0
	}
	n, _ := strconv.Atoi(fields[1])
	return n
}

// limitOptions are a lease unit's properties beyond its size.
type limitOptions struct {
	scope           bool // a scope (else a service)
	exclusiveMemory bool
	idle            bool   // run --idle: CPU only when the project's other leases leave it
	allowedCPUs     string // cpuset pin when cpuset is delegated (e.g. "0-3")
	share           int    // a CPUWeight in place of the quota (sharing.go); 0: the quota
}

// systemdLimits are a lease unit's properties: its CPU and memory caps
// (MemoryHigh is off by default — memory_high = 0 — and only set when
// configured or at 90% of --mem for --exclusive-memory so ordinary jobs do not
// thrash in reclaim before MemoryMax), no swap, the whole unit killed together on OOM (OOMPolicy=kill:
// memory.oom.group; on scopes from systemd 253, else the run client writes
// memory.oom.group itself), --idle's CPUWeight, and AllowedCPUs when pinned.
func systemdLimits(cores float64, mem int64, o limitOptions) []string {
	out := []string{"-p", cpuQuota(cores), "-p", fmt.Sprintf("MemoryMax=%d", mem)}
	if o.share > 0 {
		out = out[2:]
	}
	// memory_high in the config: the share of --mem where reclaim starts.
	fraction := loadConfig(ConfigFile).MemoryHigh
	if o.exclusiveMemory && (fraction == 0 || fraction > 0.9) {
		fraction = 0.9 // the smaller live reserve relies on early reclaim
	}
	if high := int64(float64(mem/10) * 10 * fraction); high > 0 && high < mem {
		out = append(out, "-p", fmt.Sprintf("MemoryHigh=%d", high))
	}
	out = append(out, "-p", "MemorySwapMax=0")
	version := systemdVersionFn()
	if !o.scope || version >= 253 {
		out = append(out, "-p", "OOMPolicy=kill")
	}
	if o.idle {
		weight := "idle" // cpu.idle, systemd 252
		if version < 252 {
			weight = "1"
		}
		out = append(out, "-p", "CPUWeight="+weight)
	} else if o.share > 0 {
		out = append(out, "-p", fmt.Sprintf("CPUWeight=%d", o.share))
	}
	if o.allowedCPUs != "" && anyCPUSet.MatchString(o.allowedCPUs) {
		out = append(out, "-p", "AllowedCPUs="+o.allowedCPUs)
	}
	return out
}

// oomWatch is what watchOOM saw of a lease scope (Linux).
type oomWatch struct {
	mu          sync.Mutex
	kills, peak int64
	done        chan struct{}
}

// result waits for the watch to end (after its stop closed) and gives the
// OOM kills in the scope and its memory peak; zero for a nil watch.
func (w *oomWatch) result() (kills, peak int64) {
	if w == nil {
		return 0, 0
	}
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.kills, w.peak
}

// SliceRetry is how long a slice whose weight could not be set waits
// before the next try (seconds).
const SliceRetry = 60.0

// sliceProp is one runtime unit property assignment managed by syncSlices.
type sliceProp struct {
	unit, prop, assignment string
}

// syncSlices gives leases.slice its configured CPU weight, agents.slice its
// configured MemoryLow protection, each project slice in use 100 x its
// project's weight, plus (when delegated) IOWeight / IODeviceLatencyTargetSec
// and cpuset AllowedCPUs pinning for timing runs, where any of those differ
// from what was last set (a config change, a new project, a restart of the
// service).
func (c *Coordinator) syncSlices() {
	if c.setProperty == nil || c.sliceBusy {
		return
	}
	c.refreshDelegation()
	want := map[string]sliceProp{}
	add := func(p sliceProp) {
		want[p.unit+"\x00"+p.prop] = p
	}
	add(sliceProp{LeasesSlice, "CPUWeight", fmt.Sprintf("CPUWeight=%d", int(c.config.LeaseCPUWeight))})
	if total := c.memTotal(); total > 0 {
		frac := math.Min(math.Max(c.config.AgentsMemoryLow, 0), MaxAgentsMemoryLow)
		add(sliceProp{AgentsSlice, "MemoryLow", fmt.Sprintf("MemoryLow=%d", int64(math.Round(frac*float64(total))))})
	}
	for _, list := range [][]*Lease{c.State.Leases, c.State.Queue} {
		for _, x := range list {
			if x.Slice != "" {
				add(sliceProp{x.Slice, "CPUWeight", fmt.Sprintf("CPUWeight=%d", sliceWeight(c.weight(c.project(x))))})
			}
		}
	}
	for _, p := range c.ioSliceProps() {
		add(p)
	}
	for unit, assignment := range c.assignCPUPins() {
		add(sliceProp{unit, "AllowedCPUs", assignment})
	}
	// Prune tracked properties for lease units that are no longer running.
	liveUnits := map[string]bool{}
	for _, x := range c.State.Leases {
		if u := leaseUnit(x); u != "" {
			liveUnits[u] = true
		}
	}
	for key := range c.sliceSet {
		unit, _, _ := strings.Cut(key, "\x00")
		if !strings.HasSuffix(unit, ".slice") && !liveUnits[unit] {
			delete(c.sliceSet, key)
			delete(c.sliceFailed, key)
			delete(c.sliceFailCount, key)
		}
	}

	now := c.now()
	applyProps := func(props map[string]sliceProp) {
		var todo []string
		for _, key := range sortedKeys(props) {
			p := props[key]
			if c.sliceSet[key] != p.assignment && now-c.sliceFailed[key] >= SliceRetry {
				todo = append(todo, key)
			}
		}
		if len(todo) == 0 {
			return
		}
		apply := func() map[string]bool {
			ok := map[string]bool{}
			for _, key := range todo {
				p := props[key]
				ok[key] = c.setProperty(p.unit, p.assignment)
			}
			return ok
		}
		record := func(ok map[string]bool) {
			for key, done := range ok {
				p := props[key]
				if done {
					c.sliceSet[key] = p.assignment
					delete(c.sliceFailed, key)
					delete(c.sliceFailCount, key)
				} else {
					c.sliceFailed[key] = now
					c.sliceFailCount[key]++
					if strings.HasSuffix(p.unit, ".slice") || c.sliceFailCount[key] >= 2 {
						c.stderr("agent-coord: could not set %s %s", p.unit, p.assignment)
					}
				}
			}
		}
		if !c.resizeAsync {
			record(apply())
			return
		}
		c.sliceBusy = true
		go func() {
			ok := apply()
			c.mu.Lock()
			defer c.mu.Unlock()
			c.sliceBusy = false
			record(ok)
		}()
	}

	if !c.resizeAsync {
		// Apply AllowedCPUs pins first so shareQuotas sees verified isolation in this tick.
		applyProps(want)
		quotas := map[string]sliceProp{}
		for _, p := range c.shareQuotas() {
			quotas[p.unit+"\x00"+p.prop] = p
		}
		applyProps(quotas)
		return
	}
	for _, p := range c.shareQuotas() {
		add(p)
	}
	applyProps(want)
}

func init() {
	configSettings["lease_cpu_weight"] = configSetting{1, 10000, false,
		func(c *ElasticConfig) *float64 { return &c.LeaseCPUWeight }}
	configSettings["agents_memory_low"] = configSetting{0, MaxAgentsMemoryLow, false,
		func(c *ElasticConfig) *float64 { return &c.AgentsMemoryLow }}
}
