package main

// Optional Linux cgroup v2 controller delegation (io and cpuset).
//
// Upstream systemd user@.service delegates only pids, memory and cpu to user
// managers. A one-time root drop-in (installed via sudo-session with
// "agent-coord delegate setup") adds io and cpuset. At runtime agent-coord
// reads its user manager's cgroup.controllers and enables:
//   - io:     low IOWeight on leases.slice (work-conserving, effective under
//             BFQ or iocost) and IODeviceLatencyTargetSec (io.latency) on
//             agents.slice to protect interactive agent CLIs. Bandwidth caps
//             (io.max) are not used by default because they throttle even
//             when the disk is idle.
//   - cpuset: AllowedCPUs pinning for --exclusive-lock / --headroom timing
//             runs, keeping sibling non-timing leases off those cores while
//             the timing run is active.

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DelegateDropInDir is the systemd system drop-in directory for user@.service.
	DelegateDropInDir = "/etc/systemd/system/user@.service.d"
	// DelegateDropInFile is the drop-in written by "agent-coord delegate setup".
	DelegateDropInFile = DelegateDropInDir + "/agent-coord-delegate.conf"
	// DelegateDropInBody is the exact drop-in content written by setup.
	DelegateDropInBody = "# Installed by agent-coord delegate setup (undo: agent-coord delegate undo)\n" +
		"[Service]\n" +
		"Delegate=pids memory cpu io cpuset\n"

	// DefaultLeaseIOWeight is leases.slice's IOWeight when io is delegated
	// (agent CLIs in agents.slice keep the default 100).
	DefaultLeaseIOWeight = 20
	// DefaultAgentsIOLatencyMS is agents.slice's IODeviceLatencyTargetSec
	// target in milliseconds when io is delegated (0 disables).
	DefaultAgentsIOLatencyMS = 50
)

// anyCPUSet validates a Linux cpuset list such as "0-3" or "0,2-3".
var anyCPUSet = regexp.MustCompile(`^[0-9]+(?:-[0-9]+)?(?:,[0-9]+(?:-[0-9]+)?)*$`)

// Hooks replaceable in tests.
var (
	delegateDropInPath = DelegateDropInFile
	delegateEuid       = os.Geteuid
	delegateRun        = func(name string, args ...string) (string, error) {
		return runOutput(15*time.Second, "", name, args...)
	}
	sysBlockRoot   = "/sys/block"
	mountInfoPath  = "/proc/self/mountinfo"
	delegateCgroup = detectUserManagerCgroup
	evalSymlinksFn = filepath.EvalSymlinks
)

func init() {
	configSettings["lease_io_weight"] = configSetting{1, 10000, false,
		func(c *ElasticConfig) *float64 { return &c.LeaseIOWeight }}
	configSettings["agents_io_latency_ms"] = configSetting{0, 10000, false,
		func(c *ElasticConfig) *float64 { return &c.AgentsIOLatencyMS }}
}

// DelegationInfo describes the cgroup v2 controllers delegated to this user's
// systemd user manager.
type DelegationInfo struct {
	CgroupPath  string   `json:"cgroup_path,omitempty"`
	Controllers []string `json:"controllers"`
	HasIO       bool     `json:"io"`
	HasCPUSet   bool     `json:"cpuset"`
	CPUs        []int    `json:"-"`
	CPUsSpec    string   `json:"cpus,omitempty"`
}

// BlockInfo describes a mount's underlying block device and IO scheduler.
type BlockInfo struct {
	Device            string   `json:"device,omitempty"`
	Block             string   `json:"block,omitempty"`
	Scheduler         string   `json:"scheduler,omitempty"`
	Schedulers        []string `json:"schedulers,omitempty"`
	IOCost            bool     `json:"iocost,omitempty"`
	IOWeightEffective bool     `json:"io_weight_effective"`
	Note              string   `json:"note,omitempty"`
}

// detectUserManagerCgroup is the cgroup v2 directory of user@<uid>.service,
// or "" outside Linux / systemd.
func detectUserManagerCgroup() string {
	if goos != "linux" {
		return ""
	}
	uid := os.Getuid()
	manager := fmt.Sprintf("user@%d.service", uid)
	if data, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if cg, ok := strings.CutPrefix(line, "0::"); ok {
				parts := strings.Split(strings.TrimSpace(cg), "/")
				for i, part := range parts {
					if part == manager {
						return filepath.Join(append([]string{CgroupRoot}, parts[1:i+1]...)...)
					}
				}
			}
		}
	}
	p := filepath.Join(CgroupRoot, "user.slice", fmt.Sprintf("user-%d.slice", uid), manager)
	if _, err := os.Stat(filepath.Join(p, "cgroup.controllers")); err == nil {
		return p
	}
	return ""
}

// readDelegation reads cgroup.controllers (and cpuset.cpus.effective when
// cpuset is delegated) from the user manager's cgroup directory.
func readDelegation(cgPath string) DelegationInfo {
	if cgPath == "" {
		return DelegationInfo{}
	}
	data, err := os.ReadFile(filepath.Join(cgPath, "cgroup.controllers"))
	if err != nil {
		return DelegationInfo{}
	}
	fields := strings.Fields(string(data))
	sort.Strings(fields)
	info := DelegationInfo{CgroupPath: cgPath, Controllers: fields}
	for _, f := range fields {
		switch f {
		case "io":
			info.HasIO = true
		case "cpuset":
			info.HasCPUSet = true
		}
	}
	if info.HasCPUSet {
		for _, name := range []string{"cpuset.cpus.effective", "cpuset.cpus"} {
			if raw, err := os.ReadFile(filepath.Join(cgPath, name)); err == nil {
				if cpus := parseCPUSet(string(raw)); len(cpus) > 0 {
					info.CPUs = cpus
					info.CPUsSpec = formatCPUSet(cpus)
					break
				}
			}
		}
	}
	return info
}

// parseCPUSet parses a Linux CPU list ("0-3,6,8-9") into sorted unique IDs.
func parseCPUSet(spec string) []int {
	seen := map[int]bool{}
	var out []int
	for _, part := range strings.Split(strings.TrimSpace(spec), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if loStr, hiStr, ok := strings.Cut(part, "-"); ok {
			lo, err1 := strconv.Atoi(strings.TrimSpace(loStr))
			hi, err2 := strconv.Atoi(strings.TrimSpace(hiStr))
			if err1 != nil || err2 != nil || lo < 0 || hi < lo || hi-lo > 4096 {
				continue
			}
			for i := lo; i <= hi; i++ {
				if !seen[i] {
					seen[i] = true
					out = append(out, i)
				}
			}
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			continue
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

// formatCPUSet formats sorted CPU IDs as a compact Linux cpuset list ("0-3,6").
func formatCPUSet(cpus []int) string {
	if len(cpus) == 0 {
		return ""
	}
	sorted := append([]int(nil), cpus...)
	sort.Ints(sorted)
	var parts []string
	start, prev := sorted[0], sorted[0]
	flush := func() {
		if start == prev {
			parts = append(parts, strconv.Itoa(start))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
		}
	}
	for _, c := range sorted[1:] {
		if c == prev {
			continue
		}
		if c == prev+1 {
			prev = c
			continue
		}
		flush()
		start, prev = c, c
	}
	flush()
	return strings.Join(parts, ",")
}

// ---------------------------------------------------------------- block scheduler detection

type mountEntry struct {
	point, fsType, source, superOpts, root string
}

func parseMountInfo(data string) []mountEntry {
	var out []mountEntry
	for _, line := range strings.Split(data, "\n") {
		left, right, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		lf := strings.Fields(left)
		rf := strings.Fields(right)
		if len(lf) < 5 || len(rf) < 2 {
			continue
		}
		opts := ""
		if len(rf) >= 3 {
			opts = rf[2]
		}
		out = append(out, mountEntry{
			point:     strings.ReplaceAll(lf[4], `\040`, " "),
			fsType:    rf[0],
			source:    rf[1],
			superOpts: opts,
			root:      lf[3],
		})
	}
	return out
}

// mountEntryFor returns the mountinfo entry for mount (exact match preferred,
// else longest prefix match).
func mountEntryFor(mount string, entries []mountEntry) (mountEntry, bool) {
	clean := filepath.Clean(mount)
	var best mountEntry
	bestLen := -1
	sep := string(filepath.Separator)
	for _, e := range entries {
		p := filepath.Clean(e.point)
		if p == clean {
			return e, true
		}
		prefix := p
		if !strings.HasSuffix(prefix, sep) {
			prefix += sep
		}
		if strings.HasPrefix(clean, prefix) && len(p) > bestLen {
			best = e
			bestLen = len(p)
		}
	}
	return best, bestLen >= 0
}

// stripPartition strips a trailing partition suffix from a Linux device name
// when sysfs partition lookup is unavailable.
func stripPartition(name string) string {
	for _, prefix := range []string{"nvme", "mmcblk", "loop", "nbd"} {
		if strings.HasPrefix(name, prefix) {
			if i := strings.LastIndexByte(name, 'p'); i > len(prefix) && allDigits(name[i+1:]) {
				return name[:i]
			}
			return name
		}
	}
	trimmed := strings.TrimRight(name, "0123456789")
	if trimmed != "" && trimmed != name {
		return trimmed
	}
	return name
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// resolveBlockDevice maps a device name (e.g. dm-0, nvme0n1p2, sda1) to the
// underlying whole-disk name in sysBlockRoot that owns a queue/scheduler.
func resolveBlockDevice(devName string) string {
	return resolveBlockDeviceDepth(devName, map[string]bool{}, 0)
}

func resolveBlockDeviceDepth(devName string, visited map[string]bool, depth int) string {
	if devName == "" || depth > 4 || visited[devName] {
		return ""
	}
	visited[devName] = true
	disk := findDiskInSysBlock(devName)
	if disk == "" {
		return ""
	}
	if sched, err := os.ReadFile(filepath.Join(sysBlockRoot, disk, "queue", "scheduler")); err == nil &&
		strings.TrimSpace(string(sched)) != "" {
		return disk
	}
	// Virtual/stacked device (e.g. dm-0 for LUKS/LVM): follow slaves/ to the
	// underlying physical block device.
	if slaves, err := os.ReadDir(filepath.Join(sysBlockRoot, disk, "slaves")); err == nil && len(slaves) > 0 {
		names := make([]string, 0, len(slaves))
		for _, s := range slaves {
			names = append(names, s.Name())
		}
		sort.Strings(names)
		for _, slave := range names {
			if resolved := resolveBlockDeviceDepth(slave, visited, depth+1); resolved != "" {
				return resolved
			}
		}
	}
	return disk
}

func findDiskInSysBlock(devName string) string {
	if _, err := os.Stat(filepath.Join(sysBlockRoot, devName)); err == nil {
		return devName
	}
	entries, err := os.ReadDir(sysBlockRoot)
	if err == nil {
		for _, e := range entries {
			if _, err := os.Stat(filepath.Join(sysBlockRoot, e.Name(), devName)); err == nil {
				return e.Name()
			}
		}
	}
	if base := stripPartition(devName); base != devName {
		if _, err := os.Stat(filepath.Join(sysBlockRoot, base)); err == nil {
			return base
		}
	}
	return ""
}

// parseBlockScheduler parses /sys/block/<dev>/queue/scheduler (e.g.
// "none mq-deadline [kyber] bfq") into (active, all).
func parseBlockScheduler(text string) (string, []string) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", nil
	}
	active := ""
	all := make([]string, 0, len(fields))
	for _, f := range fields {
		if strings.HasPrefix(f, "[") && strings.HasSuffix(f, "]") && len(f) > 2 {
			name := f[1 : len(f)-1]
			active = name
			all = append(all, name)
		} else {
			all = append(all, f)
		}
	}
	if active == "" && len(all) == 1 {
		active = all[0]
	}
	return active, all
}

// hasIOCost reports whether cgroup v2 io.cost.qos is enabled for disk.
func hasIOCost(disk string) bool {
	devID, err := os.ReadFile(filepath.Join(sysBlockRoot, disk, "dev"))
	if err != nil {
		return false
	}
	majMin := strings.TrimSpace(string(devID))
	if majMin == "" {
		return false
	}
	qos, err := os.ReadFile(filepath.Join(CgroupRoot, "io.cost.qos"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(qos), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == majMin {
			for _, f := range fields[1:] {
				if f == "enable=1" {
					return true
				}
			}
		}
	}
	return false
}

const BlockInfoTTL = 30 * time.Second

type blockInfoCacheKey struct {
	mount, mountInfo, sysBlock, cgroupRoot string
}

type blockInfoCacheEntry struct {
	bi *BlockInfo
	at time.Time
}

var (
	blockInfoCacheMu sync.Mutex
	blockInfoCache   = map[blockInfoCacheKey]blockInfoCacheEntry{}
)

// blockInfoForMount returns block device and scheduler details for mount, or
// nil outside Linux (or when mountinfo cannot be read). Results are cached
// for BlockInfoTTL.
func blockInfoForMount(mount string) *BlockInfo {
	key := blockInfoCacheKey{
		mount:      mount,
		mountInfo:  mountInfoPath,
		sysBlock:   sysBlockRoot,
		cgroupRoot: CgroupRoot,
	}
	now := time.Now()
	blockInfoCacheMu.Lock()
	if entry, ok := blockInfoCache[key]; ok && now.Sub(entry.at) < BlockInfoTTL {
		blockInfoCacheMu.Unlock()
		return entry.bi
	}
	blockInfoCacheMu.Unlock()

	bi := computeBlockInfoForMount(mount)

	blockInfoCacheMu.Lock()
	if len(blockInfoCache) >= 256 {
		for k, v := range blockInfoCache {
			if now.Sub(v.at) >= BlockInfoTTL {
				delete(blockInfoCache, k)
			}
		}
		if len(blockInfoCache) >= 256 {
			clear(blockInfoCache)
		}
	}
	blockInfoCache[key] = blockInfoCacheEntry{bi: bi, at: now}
	blockInfoCacheMu.Unlock()
	return bi
}

func computeBlockInfoForMount(mount string) *BlockInfo {
	data, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return nil
	}
	entry, ok := mountEntryFor(mount, parseMountInfo(string(data)))
	if !ok {
		return nil
	}
	if !strings.HasPrefix(entry.source, "/dev/") {
		return &BlockInfo{
			Note: fmt.Sprintf("filesystem %s has no Linux block queue scheduler", entry.fsType),
		}
	}
	resolved := entry.source
	if target, err := evalSymlinksFn(entry.source); err == nil && target != "" {
		resolved = target
	}
	disk := resolveBlockDevice(filepath.Base(resolved))
	if disk == "" {
		return &BlockInfo{Device: resolved}
	}
	bi := &BlockInfo{Device: "/dev/" + disk, Block: disk}
	if raw, err := os.ReadFile(filepath.Join(sysBlockRoot, disk, "queue", "scheduler")); err == nil {
		bi.Scheduler, bi.Schedulers = parseBlockScheduler(string(raw))
	}
	bi.IOCost = hasIOCost(disk)
	bi.IOWeightEffective = bi.Scheduler == "bfq" || bi.IOCost
	if !bi.IOWeightEffective && bi.Scheduler != "" {
		bi.Note = fmt.Sprintf("scheduler %s does not honour IOWeight (needs bfq or iocost); "+
			"IODeviceLatencyTargetSec still applies", bi.Scheduler)
	}
	return bi
}

// ---------------------------------------------------------------- coordinator integration

// DelegationTTL is how long refreshDelegation reuses cached delegation and
// CPU topology probes before re-reading cgroup/sysfs files.
const DelegationTTL = 5.0

// refreshDelegation re-reads the user manager's delegated cgroup controllers
// (cached for DelegationTTL seconds unless the delegation hook changed or
// CPU topology scores were incomplete during hotplug).
func (c *Coordinator) refreshDelegation() {
	if c.delegation == nil {
		c.delegated = DelegationInfo{}
		c.delegatedReady = false
		c.delegatedFn = 0
		return
	}
	fnPtr := reflect.ValueOf(c.delegation).Pointer()
	var now float64
	if c.mono != nil {
		now = c.mono()
	}
	if c.delegatedReady && c.delegatedFn == fnPtr && !c.topology.incomplete &&
		c.mono != nil && now-c.delegatedAt < DelegationTTL && now >= c.delegatedAt {
		return
	}
	c.delegated = c.delegation()
	c.topology = readCPUTopology(c.topology, c.delegated.CPUs)
	c.delegatedFn = fnPtr
	if c.mono != nil {
		c.delegatedAt = now
		c.delegatedReady = true
	}
}

// isTimingPinTarget says whether x is a timing run that shares the host with
// other leases (--exclusive-lock or --headroom) and should be pinned when
// cpuset is delegated.
func isTimingPinTarget(x *Lease) bool {
	return len(x.ExclusiveLocks) > 0 || x.Headroom > 0
}

// leaseUnit is the systemd unit the coordinator can set runtime properties on
// for lease x, or "" when x does not run in a coordinator-managed unit.
func leaseUnit(x *Lease) string {
	if x.RunUnit != "" {
		return x.RunUnit
	}
	if x.Scope != "" {
		return x.Scope
	}
	if x.Slice != "" && x.PID > 0 {
		return scopeFor(x)
	}
	return ""
}

// timingPins returns the dedicated logical CPUs unavailable to a check probe.
func (c *Coordinator) timingPins() map[int]bool {
	used := map[int]bool{}
	for _, x := range c.State.Leases {
		if isTimingPinTarget(x) && !x.SharedCPUs && leaseUnit(x) != "" {
			for _, cpu := range parseCPUSet(x.AllowedCPUs) {
				used[cpu] = true
			}
		}
	}
	return used
}

// assignCPUPins computes AllowedCPUs assignments for active leases when cpuset
// is delegated: timing runs (--exclusive-lock / --headroom) get dedicated CPUs
// (keeping their existing pin while running), and sibling non-timing leases
// are restricted to the remaining CPUs. When no timing run is active, any
// previously set AllowedCPUs is cleared.
//
// Returns a map of unit -> "AllowedCPUs=..." (or "AllowedCPUs=" to clear) for
// units whose AllowedCPUs should be applied via setProperty.
func (c *Coordinator) assignCPUPins() map[string]string {
	out := map[string]string{}
	if !c.delegated.HasCPUSet {
		return out
	}
	var timingLeases []*Lease
	for _, x := range c.State.Leases {
		if x.MissingSince == nil && isTimingPinTarget(x) && leaseUnit(x) != "" {
			timingLeases = append(timingLeases, x)
		}
	}
	if len(timingLeases) == 0 {
		for _, x := range c.State.Leases {
			if x.AllowedCPUs != "" {
				x.AllowedCPUs, x.SharedCPUs = "", false
				if u := leaseUnit(x); u != "" && x.MissingSince == nil {
					out[u] = "AllowedCPUs="
				}
			}
		}
		return out
	}

	// Sort deterministically by lease ID so assignments stay reproducible.
	sort.SliceStable(timingLeases, func(i, j int) bool { return timingLeases[i].ID < timingLeases[j].ID })
	// Keep valid pins before allocating new ones. Repair overlaps in old
	// state, but don't move a benchmark because a CPU temporarily went offline.
	used := map[int]bool{}
	for _, x := range timingLeases {
		ids := parseCPUSet(x.AllowedCPUs)
		// Older services could save an entire ordinary shared mask when
		// entering a timing phase. It was never a valid dedicated pin.
		oversizedPhase := len(x.PhaseLocks) > 0 && len(ids) > int(math.Ceil(x.Cores))
		if x.SharedCPUs || oversizedPhase || slices.ContainsFunc(ids, func(id int) bool { return used[id] }) {
			x.AllowedCPUs, x.SharedCPUs = "", false
			continue
		}
		for _, id := range ids {
			used[id] = true
		}
	}
	for _, x := range timingLeases {
		if x.AllowedCPUs != "" {
			continue
		}
		picked := c.topology.timingCPUs(used, x.Cores)
		for _, cpu := range picked {
			used[cpu] = true
		}
		x.AllowedCPUs = formatCPUSet(picked)
	}
	otherSpec := formatCPUSet(c.topology.freeCPUs(used))
	for _, x := range c.State.Leases {
		u := leaseUnit(x)
		if u == "" || x.MissingSince != nil {
			continue
		}
		if isTimingPinTarget(x) && x.AllowedCPUs != "" {
			out[u] = "AllowedCPUs=" + x.AllowedCPUs
		} else if len(used) > 0 && otherSpec != "" {
			x.AllowedCPUs = otherSpec
			x.SharedCPUs = isTimingPinTarget(x)
			out[u] = "AllowedCPUs=" + otherSpec
		}
	}
	return out
}

// rootBlockInfo returns block device info for the user's home mount (or /).
func (c *Coordinator) rootBlockInfo() *BlockInfo {
	if c.blockInfo == nil {
		return nil
	}
	mount := "/"
	if c.mountOf != nil {
		if m := c.mountOf(homeDir()); m != "" {
			mount = m
		}
	}
	bi := c.blockInfo(mount)
	if (bi == nil || bi.Device == "") && mount != "/" {
		bi = c.blockInfo("/")
	}
	return bi
}

// ioSliceProps returns IO controller properties for leases.slice and
// agents.slice when the io controller is delegated. Bandwidth caps (io.max)
// are deliberately not set by default because they are not work-conserving.
func (c *Coordinator) ioSliceProps() []sliceProp {
	if !c.delegated.HasIO {
		return nil
	}
	var out []sliceProp
	if w := int(c.config.LeaseIOWeight); w > 0 {
		out = append(out, sliceProp{LeasesSlice, "IOWeight", fmt.Sprintf("IOWeight=%d", w)})
	}
	if ms := int(math.Round(c.config.AgentsIOLatencyMS)); ms > 0 {
		if bi := c.rootBlockInfo(); bi != nil && bi.Device != "" {
			out = append(out, sliceProp{AgentsSlice, "IODeviceLatencyTargetSec",
				fmt.Sprintf("IODeviceLatencyTargetSec=%s %dms", bi.Device, ms)})
		}
	}
	return out
}

// cgroupStatus returns the "cgroups" object for status --json, or nil when no
// cgroup v2 user manager is detected.
func (c *Coordinator) cgroupStatus(mounts map[string]bool) any {
	d := c.delegated
	if d.CgroupPath == "" && len(d.Controllers) == 0 {
		return nil
	}
	controllers := d.Controllers
	if controllers == nil {
		controllers = []string{}
	}
	ioInfo := map[string]any{
		"delegated": d.HasIO,
		"io_max":    false, // intentionally not enabled by default (not work-conserving)
	}
	if d.HasIO {
		ioInfo["lease_io_weight"] = int(c.config.LeaseIOWeight)
		ms := int(math.Round(c.config.AgentsIOLatencyMS))
		ioInfo["agents_io_latency_ms"] = ms
		if bi := c.rootBlockInfo(); bi != nil {
			ioInfo["root_block"] = bi
			if ms > 0 && bi.Device != "" {
				ioInfo["agents_io_latency_device"] = bi.Device
			}
		}
	}
	cpusetInfo := map[string]any{
		"delegated": d.HasCPUSet,
	}
	if d.HasCPUSet {
		if d.CPUsSpec != "" {
			cpusetInfo["cpus"] = d.CPUsSpec
		}
		pinned := map[string]string{}
		for _, x := range c.State.Leases {
			if x.AllowedCPUs != "" {
				pinned[x.ID] = x.AllowedCPUs
			}
		}
		if len(pinned) > 0 {
			cpusetInfo["pinned"] = pinned
		}
	}
	out := map[string]any{
		"cgroup_path": d.CgroupPath,
		"controllers": controllers,
		"io":          ioInfo,
		"cpuset":      cpusetInfo,
	}
	if c.blockInfo != nil && len(mounts) > 0 {
		mountBlocks := map[string]*BlockInfo{}
		for m := range mounts {
			if bi := c.blockInfo(m); bi != nil {
				mountBlocks[m] = bi
			}
		}
		if len(mountBlocks) > 0 {
			out["mounts"] = mountBlocks
		}
	}
	return out
}

// ---------------------------------------------------------------- CLI: agent-coord delegate

// cmdDelegate handles "agent-coord delegate setup|undo|status".
func cmdDelegate(a *Args) (int, error) {
	switch a.DelegateAction {
	case "setup":
		return delegateSetup(a.DryRun)
	case "undo":
		return delegateUndo(a.DryRun)
	case "status":
		return delegateStatus(a.JSON)
	default:
		return 0, &usageError{"agent-coord delegate", "expected setup, undo or status"}
	}
}

func delegateSetup(dryRun bool) (int, error) {
	path := delegateDropInPath
	out("# %s", path)
	out("%s", strings.TrimRight(DelegateDropInBody, "\n"))
	if dryRun {
		out("")
		out("dry-run: would write %s and run: systemctl daemon-reload", path)
		return 0, nil
	}
	if goos != "linux" {
		return 0, fail("agent-coord delegate setup: systemd cgroup v2 delegation is Linux-only")
	}
	if delegateEuid() != 0 {
		return 0, fail("agent-coord delegate setup needs root; run with:\n  sudo-session run -- agent-coord delegate setup\n(or pass --dry-run to preview)")
	}
	existing, err := os.ReadFile(path)
	if err == nil && string(existing) == DelegateDropInBody {
		out("")
		out("already installed (unchanged): %s", path)
		return 0, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, fail("agent-coord delegate setup: mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := atomicWriteFile(path, []byte(DelegateDropInBody), 0o644); err != nil {
		return 0, fail("agent-coord delegate setup: install %s: %v", path, err)
	}
	if _, err := delegateRun("systemctl", "daemon-reload"); err != nil {
		return 0, fail("agent-coord delegate setup: wrote %s, but systemctl daemon-reload failed: %v", path, err)
	}
	out("")
	out("installed %s and ran systemctl daemon-reload.", path)
	out("re-login (or restart your user@.service) for cgroup.controllers to include io and cpuset, then restart agent-coord.")
	return 0, nil
}

func delegateUndo(dryRun bool) (int, error) {
	path := delegateDropInPath
	if dryRun {
		out("dry-run: would remove %s (and empty %s) and run: systemctl daemon-reload", path, filepath.Dir(path))
		return 0, nil
	}
	if goos != "linux" {
		return 0, fail("agent-coord delegate undo: systemd cgroup v2 delegation is Linux-only")
	}
	if delegateEuid() != 0 {
		return 0, fail("agent-coord delegate undo needs root; run with:\n  sudo-session run -- agent-coord delegate undo\n(or pass --dry-run to preview)")
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			out("already removed: %s", path)
			return 0, nil
		}
		return 0, fail("agent-coord delegate undo: remove %s: %v", path, err)
	}
	_ = os.Remove(filepath.Dir(path)) // only succeeds if empty
	if _, err := delegateRun("systemctl", "daemon-reload"); err != nil {
		return 0, fail("agent-coord delegate undo: removed %s, but systemctl daemon-reload failed: %v", path, err)
	}
	out("removed %s and ran systemctl daemon-reload.", path)
	out("re-login (or restart your user@.service) to revert delegated controllers.")
	return 0, nil
}

func delegateStatus(asJSON bool) (int, error) {
	path := delegateDropInPath
	installed := false
	if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), "Delegate=") {
		installed = true
	}
	info := readDelegation(delegateCgroup())
	var rootBlock *BlockInfo
	if goos == "linux" {
		rootBlock = blockInfoForMount("/")
	}
	result := map[string]any{
		"drop_in":     path,
		"installed":   installed,
		"cgroup_path": info.CgroupPath,
		"controllers": orEmpty(info.Controllers),
		"io":          info.HasIO,
		"cpuset":      info.HasCPUSet,
		"cpus":        info.CPUsSpec,
		"root_block":  rootBlock,
	}
	if asJSON {
		out("%s", marshalIndent(result))
		return 0, nil
	}
	state := "absent"
	if installed {
		state = "installed"
	}
	out("drop-in: %s (%s)", path, state)
	if len(info.Controllers) == 0 {
		out("delegated controllers: none detected")
	} else {
		out("delegated controllers: %s", strings.Join(info.Controllers, " "))
	}
	out("io features: %v  cpuset pinning: %v", info.HasIO, info.HasCPUSet)
	if info.CPUsSpec != "" {
		out("effective cpus: %s", info.CPUsSpec)
	}
	if rootBlock != nil {
		if rootBlock.Scheduler != "" {
			out("root block: %s scheduler %s (IOWeight effective: %v)",
				rootBlock.Device, rootBlock.Scheduler, rootBlock.IOWeightEffective)
		}
		if rootBlock.Note != "" {
			out("note: %s", rootBlock.Note)
		}
	}
	return 0, nil
}
