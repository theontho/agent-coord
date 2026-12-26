package main

// Pressure stall information (PSI, Linux 4.20 and later) as the "machine is
// in trouble" signal (#18). PSI measures the harm directly: the share of
// wall time in which some (or all) runnable tasks waited for memory or IO.
//
//   - Admission: while host memory "some" avg10 is above pressure_hold_memory
//     or io "full" avg10 above pressure_hold_io, new leases wait (kinds
//     mem-pressure and io-pressure) unless they are tiny; under io pressure
//     --io leases wait too, whatever their size. While a lease is paused for
//     pressure nothing new starts either: paused leases resume first.
//   - Pausing: when memory "full" avg10 stays at or above
//     pressure_freeze_memory (or io "full" at pressure_freeze_io) for
//     pressure_freeze_after seconds, the newest eligible lease is paused
//     (its systemd unit frozen: cgroup.freeze; without a unit, its job's
//     processes are stopped with SIGSTOP), one more every
//     pressure_freeze_after while it lasts. Once both are below the hold
//     limits for pressure_thaw_after seconds the oldest paused lease resumes,
//     one per pressure_thaw_after. Timing leases (--exclusive,
//     --exclusive-lock, --headroom), --reserve leases and leases whose
//     processes the service did not start (hold, --pidfile, --unit) are
//     never paused. Nothing is killed: the kernel's MemoryMax, the command
//     RAM ceiling and systemd-oomd stay the last resort.
//
// The limits are read from avg10 every tick (2 s). PSI trigger file
// descriptors would add nothing here: unprivileged triggers only accept
// windows in multiples of 2 s (older kernels, before about 6.5, needed
// CAP_SYS_RESOURCE for any), the tick's own period, so the service samples
// instead, on every kernel with PSI. Without PSI (macOS, Windows, kernels without it or
// booted with psi=0) there is no reading. Only --exclusive-memory on
// Linux requires PSI.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// PSI is one pressure file's averages (percent of wall time over 10, 60 and
// 300 s). CPU pressure has no meaningful "full" line at the system level.
type PSI struct {
	Some10  float64 `json:"some_avg10"`
	Some60  float64 `json:"some_avg60"`
	Some300 float64 `json:"some_avg300"`
	Full10  float64 `json:"full_avg10"`
	Full60  float64 `json:"full_avg60"`
	Full300 float64 `json:"full_avg300"`

	someTotal *uint64 // cumulative stall microseconds, for deltas between host samples
}

// HostPressure is the host's PSI (nil fields where unreadable) and that of
// the agent and lease slices (Linux user manager): slice -> resource -> PSI.
type HostPressure struct {
	CPU    *PSI                       `json:"cpu,omitempty"`
	Memory *PSI                       `json:"memory,omitempty"`
	IO     *PSI                       `json:"io,omitempty"`
	Slices map[string]map[string]*PSI `json:"slices,omitempty"`
}

// PressureDir holds the host's pressure files. AGENT_COORD_PRESSURE_DIR
// points a trial instance (e2e_elastic.sh) at fake ones.
var PressureDir = envOr("AGENT_COORD_PRESSURE_DIR", "/proc/pressure")

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// slicePressureFn reads the agent and lease slices' pressure (Linux).
var slicePressureFn = slicePressure

// parsePSI reads a pressure file: "some avg10=.. avg60=.. avg300=.. total=.."
// and optionally a "full" line.
func parsePSI(data []byte) (*PSI, bool) {
	p := &PSI{}
	found := false
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		var avg [3]*float64
		switch fields[0] {
		case "some":
			avg = [3]*float64{&p.Some10, &p.Some60, &p.Some300}
		case "full":
			avg = [3]*float64{&p.Full10, &p.Full60, &p.Full300}
		default:
			continue
		}
		for _, f := range fields[1:] {
			k, v, ok := strings.Cut(f, "=")
			if !ok {
				return nil, false
			}
			if fields[0] == "some" && k == "total" {
				if us, err := strconv.ParseUint(v, 10, 64); err == nil {
					p.someTotal = &us
				}
			}
			i := map[string]int{"avg10": 0, "avg60": 1, "avg300": 2}
			if n, known := i[k]; known {
				x, err := strconv.ParseFloat(v, 64)
				if err != nil || x < 0 {
					return nil, false
				}
				*avg[n] = x
			}
		}
		found = found || fields[0] == "some"
	}
	return p, found
}

func readPSI(path string) *PSI {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if p, ok := parsePSI(data); ok {
		return p
	}
	return nil
}

// readHostPressure is the host's pressure from dir, or nil without PSI
// (no memory or io pressure readable).
func readHostPressure(dir string) *HostPressure {
	h := &HostPressure{CPU: readPSI(filepath.Join(dir, "cpu")), Memory: readPSI(filepath.Join(dir, "memory")),
		IO: readPSI(filepath.Join(dir, "io"))}
	if h.Memory == nil && h.IO == nil {
		return nil
	}
	h.Slices = slicePressureFn()
	return h
}

// cgroupPressure is a cgroup directory's memory and io pressure (nil
// without either).
func cgroupPressure(dir string) map[string]*PSI {
	out := map[string]*PSI{}
	for _, resource := range []string{"memory", "io"} {
		if p := readPSI(filepath.Join(dir, resource+".pressure")); p != nil {
			out[resource] = p
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PressureConfig is the [pressure] behaviour (flat pressure_* settings in
// the configuration file). Percentages are PSI avg10 values.
type PressureConfig struct {
	On           float64 // pressure = false turns the gate and pausing off
	HoldMemory   float64 // memory "some" avg10 above this: new leases wait
	HoldIO       float64 // io "full" avg10 above this: new leases wait
	FreezeMemory float64 // memory "full" avg10 at or above this, sustained: pause leases
	FreezeIO     float64 // io "full" avg10 at or above this, sustained: pause leases
	FreezeAfter  float64 // seconds the freeze condition must last (and between pauses)
	ThawAfter    float64 // seconds below the hold limits before (and between) resumes
}

// DefaultPressureConfig: holding at memory some 10% matches systemd's own
// MemoryPressureWatch default (200 ms of stall per 2 s); io uses "full",
// since a single task waiting on a sync already raises io "some". Pausing
// at memory full 20% for 30 s acts well before systemd-oomd's default kill
// (60% for 30 s); io full 40% is under the dot-agent-deck incident's 66%.
func DefaultPressureConfig() PressureConfig {
	return PressureConfig{On: 1, HoldMemory: 10, HoldIO: 20, FreezeMemory: 20, FreezeIO: 40,
		FreezeAfter: 30, ThawAfter: 60}
}

// Requests this small (and not --io under io pressure) still start under
// pressure: a test run or a lint step barely adds to it.
var (
	PressureTinyCores = 1.0
	PressureTinyMem   = GiB
)

func init() {
	booleanSettings["pressure"] = true
	for key, s := range map[string]configSetting{
		"pressure":               {0, 1, false, func(c *ElasticConfig) *float64 { return &c.Pressure.On }},
		"pressure_hold_memory":   {0, 100, true, func(c *ElasticConfig) *float64 { return &c.Pressure.HoldMemory }},
		"pressure_hold_io":       {0, 100, true, func(c *ElasticConfig) *float64 { return &c.Pressure.HoldIO }},
		"pressure_freeze_memory": {0, 100, true, func(c *ElasticConfig) *float64 { return &c.Pressure.FreezeMemory }},
		"pressure_freeze_io":     {0, 100, true, func(c *ElasticConfig) *float64 { return &c.Pressure.FreezeIO }},
		"pressure_freeze_after":  {2, 3600, false, func(c *ElasticConfig) *float64 { return &c.Pressure.FreezeAfter }},
		"pressure_thaw_after":    {2, 3600, false, func(c *ElasticConfig) *float64 { return &c.Pressure.ThawAfter }},
	} {
		configSettings[key] = s
	}
}

// pressureState is the pausing policy's memory between ticks (wall clock).
type pressureState struct {
	hotSince  float64 // the freeze condition holds since (0: it does not)
	calmSince float64 // below both hold limits since (0: not)
	lastAct   float64 // last pause or resume
}

func (c *Coordinator) pressureOn() bool { return c.config.Pressure.On != 0 && c.pressure != nil }

// memPSI and ioPSI are the host's readings, zero where missing.
func (c *Coordinator) memPSI() PSI {
	if c.pressure == nil || c.pressure.Memory == nil {
		return PSI{}
	}
	return *c.pressure.Memory
}

func (c *Coordinator) ioPSI() PSI {
	if c.pressure == nil || c.pressure.IO == nil {
		return PSI{}
	}
	return *c.pressure.IO
}

// tinyRequest is a request that may start under pressure, counting learned
// CPU/memory needs rather than inflated --cores/--mem claims.
func (c *Coordinator) tinyRequest(req *Lease) bool {
	return c.cpuNeed(req) <= PressureTinyCores && c.memNeed(req) <= PressureTinyMem && !req.Exclusive &&
		len(req.ExclusiveLocks) == 0 && req.Headroom == 0 && !req.Reserve
}

// pressureHold is (kind, reason) req waits for pressure, or "" kind.
func (c *Coordinator) pressureHold(req *Lease) (string, string) {
	if req.ExclusiveMemory {
		if kind, reason := c.measurementHold(); kind != "" {
			return kind, reason
		}
	}
	if !c.pressureOn() {
		return "", ""
	}
	p := c.config.Pressure
	tiny := c.tinyRequest(req)
	if io := c.ioPSI(); io.Full10 > p.HoldIO && (!tiny || req.IO) {
		return "io-pressure", fmt.Sprintf("host io pressure (full avg10 %.1f%%) is above %s%%", io.Full10, g(p.HoldIO))
	}
	if mem := c.memPSI(); mem.Some10 > p.HoldMemory && !tiny {
		return "mem-pressure", fmt.Sprintf("host memory pressure (some avg10 %.1f%%) is above %s%% (full %.1f%%); rechecked each tick, not a cooldown",
			mem.Some10, g(p.HoldMemory), mem.Full10)
	}
	if tiny {
		return "", ""
	}
	for _, x := range c.State.Leases {
		if x.Frozen != nil {
			return x.FrozenFor + "-pressure", fmt.Sprintf("lease %s is paused for %s pressure; it resumes first",
				x.ID, pressureName(x.FrozenFor))
		}
	}
	return "", ""
}

func pressureName(resource string) string {
	if resource == "mem" {
		return "memory"
	}
	return resource
}

// pressureRule is pressureHold for agent-coord why / check --explain.
func (c *Coordinator) pressureRule(req *Lease) Rule {
	rule := Rule{Rule: "pressure", OK: true, Detail: "no pressure reading (PSI)"}
	if c.pressure != nil {
		rule.Detail = fmt.Sprintf("memory some avg10 %.1f%% (hold above %s%%), io full avg10 %.1f%% (hold above %s%%)",
			c.memPSI().Some10, g(c.config.Pressure.HoldMemory), c.ioPSI().Full10, g(c.config.Pressure.HoldIO))
	}
	if c.config.Pressure.On == 0 {
		rule.Detail = "pressure = false in the configuration"
	}
	if kind, reason := c.pressureHold(req); kind != "" {
		rule.OK, rule.Detail = false, reason
		if !c.tinyRequest(req) && !req.ExclusiveMemory {
			rule.Detail += fmt.Sprintf("; requests up to %s core and %s still start",
				g(PressureTinyCores), human(float64(PressureTinyMem)))
		}
	}
	return rule
}

// freezeTarget is how lease x can be paused: a systemd unit to freeze, or
// "signal" for its job's processes; "" when it may not be paused.
func (c *Coordinator) freezeTarget(x *Lease) string {
	if x.Frozen != nil || x.Granted == nil || x.MissingSince != nil || timing(x) || x.Reserve {
		return ""
	}
	switch {
	case x.RunUnit != "":
		if c.freeze != nil && strings.HasSuffix(x.RunUnit, ".service") && unitNamePattern.MatchString(x.RunUnit) {
			return x.RunUnit
		}
	case x.Slice != "":
		if c.freeze != nil && x.PID > 1 {
			return scopeFor(x)
		}
	case sigStop != nil && !x.Running && x.Unit == "" && x.Pidfile == "" && x.PID > 1:
		return "signal" // run without a scope: stop its job, never the client
	}
	return ""
}

// relievePressure pauses or resumes leases for sustained pressure; called
// each tick with the lock held.
func (c *Coordinator) relievePressure() bool {
	now := c.now()
	st := &c.press
	if !c.pressureOn() {
		*st = pressureState{}
		changed := false
		for _, x := range c.State.Leases {
			if x.Frozen != nil {
				why := "pressure pausing is off"
				if c.pressure == nil {
					why = "no pressure reading"
				}
				c.thaw(x, why)
				changed = true
			}
		}
		return changed
	}
	p := c.config.Pressure
	mem, io := c.memPSI(), c.ioPSI()
	resource, reading := "", ""
	switch {
	case mem.Full10 >= p.FreezeMemory:
		resource, reading = "mem", fmt.Sprintf("memory pressure full avg10 %.1f%%", mem.Full10)
	case io.Full10 >= p.FreezeIO:
		resource, reading = "io", fmt.Sprintf("io pressure full avg10 %.1f%%", io.Full10)
	}
	calm := mem.Some10 <= p.HoldMemory && io.Full10 <= p.HoldIO
	switch {
	case resource != "":
		st.calmSince = 0
		if st.hotSince == 0 {
			st.hotSince = now
		}
		if now-st.hotSince < p.FreezeAfter || now-st.lastAct < p.FreezeAfter {
			return false
		}
		victim := c.freezeVictim()
		if victim == nil {
			return false
		}
		st.lastAct = now
		c.freezeLease(victim, resource, fmt.Sprintf("%s for %.0f s", reading, now-st.hotSince))
		return true
	case calm:
		st.hotSince = 0
		if st.calmSince == 0 {
			st.calmSince = now
		}
		if now-st.calmSince < p.ThawAfter || now-st.lastAct < p.ThawAfter {
			return false
		}
		var first *Lease
		for _, x := range c.State.Leases {
			if x.Frozen != nil && (first == nil || *x.Granted < *first.Granted) {
				first = x
			}
		}
		if first == nil {
			return false
		}
		st.lastAct = now
		c.thaw(first, fmt.Sprintf("pressure below the hold limits for %.0f s", now-st.calmSince))
		return true
	default:
		st.hotSince, st.calmSince = 0, 0
	}
	return false
}

// freezeVictim is the lease to pause next: leases without a --priority
// class first, then the most recently granted.
func (c *Coordinator) freezeVictim() *Lease {
	candidates := []*Lease{}
	for _, x := range c.State.Leases {
		if c.freezeTarget(x) != "" {
			candidates = append(candidates, x)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if (a.Priority == "") != (b.Priority == "") {
			return a.Priority == ""
		}
		return *a.Granted > *b.Granted
	})
	return candidates[0]
}

// freezeLease pauses x for resource pressure.
func (c *Coordinator) freezeLease(x *Lease, resource, reason string) {
	target := c.freezeTarget(x)
	now := c.now()
	x.Frozen, x.FrozenFor = ptr(now), resource
	if target == "signal" {
		x.FrozenPIDs = map[int]string{}
		for _, pid := range c.treePIDs(x.PID) {
			if pid != x.PID && pid > 1 {
				if start := c.processStart(pid); start != "" {
					x.FrozenPIDs[pid] = start
				}
			}
		}
		for _, pid := range sortedKeys(x.FrozenPIDs) {
			c.signalProcess(pid, x.FrozenPIDs[pid], sigStop, "")
		}
		x.FrozenHow = "signal"
	} else {
		x.FrozenHow = "unit " + target
		id := x.ID
		c.unitOp(func() bool { return c.freeze(target, true) }, func(ok bool) {
			if ok {
				return
			}
			for _, y := range c.State.Leases {
				if y.ID == id && y.Frozen != nil && y.FrozenHow == "unit "+target {
					y.Frozen, y.FrozenFor, y.FrozenHow = nil, "", ""
					c.stderr("agent-coord: could not freeze %s", target)
					c.log("thawed", y, map[string]any{"reason": "freezing " + target + " failed"})
					c.save()
				}
			}
		})
	}
	c.log("frozen", x, map[string]any{"reason": reason, "resource": resource, "how": x.FrozenHow})
	c.post("agent-coord", x.Agent, fmt.Sprintf(
		"%s (%s) is paused: %s. It resumes by itself once pressure falls (nothing is killed); "+
			"new leases wait meanwhile. agent-coord status shows the readings.", x.ID, x.Label, reason))
}

// thaw resumes a paused lease (pressure fell, pausing was turned off, or
// with no reason: the lease ends, untold).
func (c *Coordinator) thaw(x *Lease, reason string) {
	if x.Frozen == nil {
		return
	}
	tell := reason != ""
	if !tell {
		reason = "the lease ended"
	}
	paused := c.now() - *x.Frozen
	at, resource, how, pids := *x.Frozen, x.FrozenFor, x.FrozenHow, x.FrozenPIDs
	x.Frozen, x.FrozenFor, x.FrozenHow, x.FrozenPIDs = nil, "", "", nil
	resumed := func() {
		c.log("thawed", x, map[string]any{"reason": reason, "paused": round(paused, 1)})
		if tell {
			c.post("agent-coord", x.Agent, fmt.Sprintf("%s (%s) resumed after %.0f s paused: %s.",
				x.ID, x.Label, paused, reason))
		}
	}
	unit, isUnit := strings.CutPrefix(how, "unit ")
	if !isUnit || c.freeze == nil {
		for _, pid := range sortedKeys(pids) {
			c.signalProcess(pid, pids[pid], sigCont, "")
		}
		resumed()
		return
	}
	if !tell {
		resumed() // before the lease's "ended"
	}
	c.unitOp(func() bool { return c.freeze(unit, false) }, func(ok bool) {
		if ok {
			delete(c.thawFailed, x.ID)
			if tell {
				resumed()
				c.save()
			}
			return
		}
		c.stderr("agent-coord: could not thaw %s", unit)
		if y := c.heldLease(x.ID); y == x && y.Frozen == nil && tell {
			// Still paused: say so, and let relievePressure try again.
			y.Frozen, y.FrozenFor, y.FrozenHow = ptr(at), resource, how
			c.thawFailed[y.ID]++
			c.save()
		}
	})
}

// thawAll resumes every paused lease as the service stops, with nothing left
// to do it later. One that fails stays recorded as paused for the next start.
func (c *Coordinator) thawAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	async := c.resizeAsync
	c.resizeAsync = false // wait for each
	defer func() { c.resizeAsync = async }()
	for _, x := range c.State.Leases {
		if x.Frozen != nil {
			c.thaw(x, "the service is stopping")
			c.dirty = true
		}
	}
}

// unitOp runs a systemctl call: on its own goroutine for the service (never
// under the lock), then done with the lock held; inline in tests.
func (c *Coordinator) unitOp(call func() bool, done func(ok bool)) {
	if !c.resizeAsync {
		done(call())
		return
	}
	go func() {
		ok := call()
		c.mu.Lock()
		defer c.mu.Unlock()
		done(ok)
	}()
}

// pressureAlerts keeps a pressure alert up while leases are paused, and one
// for each that could not be resumed after ThawAlertAfter tries.
func (c *Coordinator) pressureAlerts(raise func(*Alert, string), still func(kind, subject string) bool) {
	for _, id := range sortedKeys(c.thawFailed) {
		x := c.heldLease(id)
		if x == nil {
			delete(c.thawFailed, id)
			continue
		}
		if n := c.thawFailed[id]; n >= ThawAlertAfter && !still(alertThawFailed, id) {
			detail := fmt.Sprintf("%s (%s) is paused and could not be resumed in %d tries (%s)", id, x.Label, n, x.FrozenHow)
			raise(&Alert{Kind: alertThawFailed, Subject: id, Since: c.now(), Agent: x.Agent, Lease: id, Detail: detail},
				detail+". Resume it by hand: systemctl --user thaw "+strings.TrimPrefix(x.FrozenHow, "unit "))
		}
	}
	var paused []string
	since := 0.0
	for _, x := range c.State.Leases {
		if x.Frozen != nil {
			paused = append(paused, fmt.Sprintf("%s (%s, %s pressure)", x.ID, x.Label, pressureName(x.FrozenFor)))
			if since == 0 || *x.Frozen < since {
				since = *x.Frozen
			}
		}
	}
	if len(paused) == 0 || still(alertPressure, "host") {
		return
	}
	mem, io := c.memPSI(), c.ioPSI()
	raise(&Alert{Kind: alertPressure, Subject: "host", Since: since, Detail: fmt.Sprintf(
		"paused for pressure: %s; memory full avg10 %.1f%%, io full avg10 %.1f%%",
		strings.Join(paused, ", "), mem.Full10, io.Full10)}, "")
}

const (
	alertPressure   = "pressure"
	alertThawFailed = "thaw-failed"
	ThawAlertAfter  = 3
)

// pressureStatus is status's "pressure" entry, or nil without PSI.
func (c *Coordinator) pressureStatus() any {
	if c.pressure == nil {
		return nil
	}
	out := map[string]any{"host": c.pressure, "on": c.config.Pressure.On != 0}
	probe := &Lease{Cores: PressureTinyCores + 1, Mem: PressureTinyMem}
	if kind, reason := c.pressureHold(probe); kind != "" {
		out["holding"], out["reason"] = kind, reason
	}
	paused := []string{}
	for _, x := range c.State.Leases {
		if x.Frozen != nil {
			paused = append(paused, x.ID)
		}
	}
	out["paused"] = paused
	return out
}

// printPressure prints status's pressure readings and agents' penalties.
func printPressure(s map[string]any) {
	if p, ok := s["pressure"].(map[string]any); ok {
		host, _ := p["host"].(map[string]any)
		avg := func(resource, line string) string {
			r, ok := host[resource].(map[string]any)
			if !ok {
				return "-"
			}
			return fmt.Sprintf("%.1f%%", fv(r[line+"_avg10"]))
		}
		text := fmt.Sprintf("pressure (avg10): memory some %s full %s, io some %s full %s, cpu some %s",
			avg("memory", "some"), avg("memory", "full"), avg("io", "some"), avg("io", "full"), avg("cpu", "some"))
		if !truthy(p["on"]) {
			text += " (pressure = false: not acted on)"
		} else if reason := str(p["reason"]); reason != "" {
			text += "; new leases wait: " + reason
		}
		out("%s", text)
	}
	if pens, ok := s["penalties"].(map[string]any); ok {
		for _, owner := range sortedKeys(pens) {
			p, _ := pens[owner].(map[string]any)
			if tier := int(fv(p["tier"])); tier > 0 {
				out("penalty P%d: %s until %s (%s)", tier, owner, localTime(fv(p["until"]), "15:04"), str(p["resource"]))
			}
		}
	}
}
