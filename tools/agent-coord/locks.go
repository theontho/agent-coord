package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// Named locks: generations (fencing tokens) and the lock delay.
//
// Every grant of a name (a plain lock, a lease's --lock or --exclusive-lock,
// a phase lock) takes the next number of that name's counter, which is kept
// in state.json and never reused. unlock --gen and lock --extend --gen
// refuse a stale one, so a holder that lost its lock (TTL, death, force)
// cannot release or extend its successor's.
//
// A lock freed uncleanly (its holder died, its TTL lapsed, it was forced)
// cools for lock_delay seconds before anyone may take it: GPU memory and a
// VM's processes are released after the holder exits, not with it. A
// clean unlock or release frees it at once (Chubby's and Consul's
// lock-delay).

const (
	DefaultLockDelay        = 15.0 // seconds; Consul's default
	MaxLockDelay            = 60.0 // Chubby's bound
	LockGenCompactLimit     = 64   // keep up to this many most-recently-used inactive LockGen entries
	LockGenCompactHighWater = 128  // trigger compaction when State.LockGen exceeds this size
)

// Cooling is a lock freed uncleanly, held back until Until.
type Cooling struct {
	Since float64 `json:"since"`
	Until float64 `json:"until"`
	Why   string  `json:"why"`
}

// nextGen is name's next generation.
func (c *Coordinator) nextGen(name string) int64 {
	if c.State.LockGen == nil {
		c.State.LockGen = map[string]int64{}
	}
	c.State.LockGen[name] = max(c.State.LockGen[name], c.State.GenFloor) + 1
	gen := c.State.LockGen[name]
	if c.lockGenUsedAt == nil {
		c.lockGenUsedAt = map[string]float64{}
	}
	c.lockGenUsedAt[name] = c.now()
	if len(c.State.LockGen) > LockGenCompactHighWater {
		c.compactLockGen(name)
	}
	return gen
}

// compactLockGen folds older inactive lock names' generations into GenFloor so
// ephemeral lock names cannot grow State.LockGen without bound while keeping
// every future generation strictly monotonic. Active, queued, cooling,
// configured, and the LockGenCompactLimit most-recently-used inactive locks
// retain explicit per-name LockGen entries (preserving safety even on downgrade
// to older binaries that ignore GenFloor).
func (c *Coordinator) compactLockGen(keepName string) bool {
	if len(c.State.LockGen) <= LockGenCompactLimit {
		return false
	}
	active := make(map[string]bool, len(c.State.Locks)+len(c.State.LockSlots)+len(c.State.Cooling)+len(c.State.SlotCooling)+8)
	if keepName != "" {
		active[keepName] = true
	}
	for name := range c.State.Locks {
		active[name] = true
	}
	for name := range c.State.LockSlots {
		active[name] = true
	}
	for name := range c.State.Cooling {
		active[name] = true
	}
	for name := range c.State.SlotCooling {
		active[name] = true
	}
	if c.config != nil {
		for name := range c.config.Resources {
			active[name] = true
		}
	}
	for _, x := range c.State.Leases {
		for _, name := range x.Locks {
			active[name] = true
		}
	}
	for _, x := range c.State.Queue {
		for _, name := range x.Locks {
			active[name] = true
		}
	}
	type candidate struct {
		name string
		at   float64
		gen  int64
	}
	var inactive []candidate
	for name, gen := range c.State.LockGen {
		if active[name] {
			continue
		}
		inactive = append(inactive, candidate{name: name, at: c.lockGenUsedAt[name], gen: gen})
	}
	excess := len(inactive) - LockGenCompactLimit
	if excess <= 0 {
		return false
	}
	// Evict oldest-used inactive entries first (tie-break by gen, then name).
	sort.Slice(inactive, func(i, j int) bool {
		if inactive[i].at != inactive[j].at {
			return inactive[i].at < inactive[j].at
		}
		if inactive[i].gen != inactive[j].gen {
			return inactive[i].gen < inactive[j].gen
		}
		return inactive[i].name < inactive[j].name
	})
	for _, item := range inactive[:excess] {
		if item.gen > c.State.GenFloor {
			c.State.GenFloor = item.gen
		}
		delete(c.State.LockGen, item.name)
		delete(c.lockGenUsedAt, item.name)
	}
	return true
}

// grantLocks gives each lock a granted lease holds a generation.
func (c *Coordinator) grantLocks(x *Lease) {
	for _, name := range x.Locks {
		if x.LockGens[name] != 0 {
			continue
		}
		if x.LockGens == nil {
			x.LockGens = map[string]int64{}
		}
		x.LockGens[name] = c.nextGen(name)
		if c.lockCount(name) == 1 {
			delete(c.State.Cooling, name)
		}
	}
}

// lockDelay is how long name cools after an unclean loss.
func (c *Coordinator) lockDelay(name string) float64 {
	if r := c.config.Resources[name]; r != nil && r.LockDelay != nil {
		return *r.LockDelay
	}
	return c.config.LockDelay
}

// cool holds name (one slot of a counted resource) back for its lock delay
// (why: what freed it).
func (c *Coordinator) cool(name, why string) {
	delay := c.lockDelay(name)
	if delay <= 0 {
		return
	}
	now := c.now()
	cool := &Cooling{Since: now, Until: now + delay, Why: why}
	if c.lockCount(name) > 1 {
		if c.State.SlotCooling == nil {
			c.State.SlotCooling = map[string][]*Cooling{}
		}
		c.State.SlotCooling[name] = append(c.State.SlotCooling[name], cool)
		return
	}
	if c.State.Cooling == nil {
		c.State.Cooling = map[string]*Cooling{}
	}
	c.State.Cooling[name] = cool
}

// coolSlots cools the slots lease x held of name.
func (c *Coordinator) coolSlots(x *Lease, name, why string) {
	for range min(c.unitsOf(x, name), MaxResourceCount) {
		c.cool(name, why)
	}
}

// cooling describes name's cooling (its slot that frees first), or "" if
// it isn't.
func (c *Coordinator) cooling(name string) string {
	cools := c.coolings(name)
	now := c.now()
	if len(cools) == 0 {
		return ""
	}
	cool := cools[0]
	return fmt.Sprintf("cooling (%s %.0f s ago; free in %.0f s)", cool.Why, now-cool.Since, math.Ceil(cool.Until-now))
}

// pruneCooling forgets cooling that has ended.
func (c *Coordinator) pruneCooling(now float64) bool {
	changed := false
	for name, cool := range c.State.Cooling {
		if cool.Until <= now {
			delete(c.State.Cooling, name)
			changed = true
		}
	}
	return changed
}

// lockBusy says why a slot of name can't be taken by lease leaseID ("" if
// it can).
func (c *Coordinator) lockBusy(name, leaseID string) string {
	return c.lockShort(name, leaseID, 1)
}

// genText is "gpu:42,vm:7" (AGENT_COORD_LOCK_GEN) for name -> generation.
func genText(gens map[string]any) string {
	parts := []string{}
	for _, name := range sortedKeys(gens) {
		if n, ok := num(gens[name]); ok && n > 0 {
			parts = append(parts, fmt.Sprintf("%s:%d", name, int64(n)))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// reqGen is the request's "gen" (0 when not given).
func reqGen(req map[string]any) (int64, bool) {
	v, ok := req["gen"]
	if !ok || v == nil {
		return 0, false
	}
	n, isNum := num(v)
	if _, isBool := v.(bool); isBool || !isNum || n < 1 || n != math.Trunc(n) {
		panic(badRequest{"gen must be a positive whole number"})
	}
	return int64(n), true
}

func staleGen(name string, gen int64, lock *Lock) reply {
	return errorReply("stale generation %d: %s is now generation %d, held by %s (%s)",
		gen, name, lock.Gen, lock.Agent, lock.Reason)
}

// extendLock pushes the TTL of the caller's lock, keeping its generation.
func (c *Coordinator) extendLock(req map[string]any, agent, name string) reply {
	gen, hasGen := reqGen(req)
	lock, held := c.State.Locks[name]
	if !held {
		return errorReply("%s isn't locked (its TTL lapsed, its holder died or it was unlocked); lock it again", name)
	}
	if len(c.State.LockSlots[name]) > 0 || c.lockCount(name) > 1 {
		var refused reply
		if lock, refused = c.pickSlot(name, agent, gen, hasGen, false); lock == nil {
			return refused
		}
	}
	if hasGen && gen != lock.Gen {
		return staleGen(name, gen, lock)
	}
	if lock.Agent != agent {
		return errorReply("%s is held by %s, not %s", name, c.lockOwner(name, ""), agent)
	}
	if !truthy(req["ttl"]) {
		return errorReply("lock --extend needs --ttl")
	}
	lock.Expires = ptr(c.now() + getFloat(req, "ttl", 0))
	return reply{"locked": name, "gen": lock.Gen, "extended": true, "expires": *lock.Expires}
}

// activeCooling is the cooling locks for status (a counted resource's
// slot that frees first).
func (c *Coordinator) activeCooling() map[string]*Cooling {
	out := map[string]*Cooling{}
	now := c.now()
	for name, cool := range c.State.Cooling {
		if cool.Until > now {
			out[name] = cool
		}
	}
	for name := range c.State.SlotCooling {
		if cools := c.coolings(name); len(cools) > 0 {
			out[name] = cools[0]
		}
	}
	return out
}

// Counted resources: [resources.NAME] count = N lets N hold NAME at once
// (build slots, an API account's concurrent sessions; Slurm's licenses).
// Every plain lock, every lease's --lock and every slot cooling after an
// unclean loss takes one slot; an --exclusive-lock or a phase lock takes
// them all. A name without a count has one slot: a plain lock, as always.
// State: Locks keeps a name's first plain holder (what older versions
// read), LockSlots the others, and SlotCooling the cooling slots of names
// with more than one.

// lockCount is how many may hold name at once.
func (c *Coordinator) lockCount(name string) int {
	if r := c.config.Resources[name]; r != nil && r.Count > 1 {
		return r.Count
	}
	return 1
}

// plainLocks is name's plain (lock NAME) holders, first holder first.
func (c *Coordinator) plainLocks(name string) []*Lock {
	var out []*Lock
	if l := c.State.Locks[name]; l != nil {
		out = append(out, l)
	}
	return append(out, c.State.LockSlots[name]...)
}

// plainLockNames is every name with a plain holder, sorted.
func (c *Coordinator) plainLockNames() []string {
	if len(c.State.Locks) == 0 && len(c.State.LockSlots) == 0 {
		return nil
	}
	names := make(map[string]bool, len(c.State.Locks)+len(c.State.LockSlots))
	for name := range c.State.Locks {
		names[name] = true
	}
	for name := range c.State.LockSlots {
		names[name] = true
	}
	return sortedKeys(names)
}

func (c *Coordinator) addPlainLock(name string, l *Lock) {
	if c.State.Locks[name] == nil {
		c.State.Locks[name] = l
		return
	}
	if c.State.LockSlots == nil {
		c.State.LockSlots = map[string][]*Lock{}
	}
	c.State.LockSlots[name] = append(c.State.LockSlots[name], l)
}

// dropPlainLock frees l's slot; the next holder, if any, moves into Locks.
func (c *Coordinator) dropPlainLock(name string, l *Lock) {
	slots := c.State.LockSlots[name]
	if c.State.Locks[name] == l {
		if len(slots) > 0 {
			c.State.Locks[name], slots = slots[0], slots[1:]
		} else {
			delete(c.State.Locks, name)
		}
	} else {
		for i, s := range slots {
			if s == l {
				slots = append(slots[:i:i], slots[i+1:]...)
				break
			}
		}
	}
	if len(slots) == 0 {
		delete(c.State.LockSlots, name)
	} else {
		c.State.LockSlots[name] = slots
	}
}

// unitsOf is how many of name's slots lease x takes: all of them for an
// --exclusive-lock or phase lock, else one.
func (c *Coordinator) unitsOf(x *Lease, name string) int {
	if contains(x.ExclusiveLocks, name) {
		return c.lockCount(name)
	}
	return 1
}

// lockHold is one holder of a name's slots.
type lockHold struct {
	who   string
	units int
	lock  *Lock  // a plain lock, or
	lease *Lease // a lease's --lock
}

// lockHolds is who holds name, leaving out lease leaseID: plain locks, then
// leases in order.
func (c *Coordinator) lockHolds(name, leaseID string) []lockHold {
	var out []lockHold
	for _, l := range c.plainLocks(name) {
		out = append(out, lockHold{who: fmt.Sprintf("%s (%s)", l.Agent, l.Reason), units: 1, lock: l})
	}
	for _, x := range c.State.Leases {
		if contains(x.Locks, name) && x.ID != leaseID {
			out = append(out, lockHold{who: fmt.Sprintf("%s's lease %s (%s)", x.Agent, x.ID, x.Label),
				units: c.unitsOf(x, name), lease: x})
		}
	}
	return out
}

// coolings is name's slots cooling now, soonest free first.
func (c *Coordinator) coolings(name string) []*Cooling {
	now := c.now()
	var out []*Cooling
	for _, cool := range append([]*Cooling{c.State.Cooling[name]}, c.State.SlotCooling[name]...) {
		if cool != nil && cool.Until > now {
			out = append(out, cool)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Until < out[j].Until })
	return out
}

// lockShort says why want slots of name can't be taken for lease leaseID
// now ("" if they can): held, or cooling after an unclean loss. A name
// with one slot keeps the plain lock's messages.
func (c *Coordinator) lockShort(name, leaseID string, want int) string {
	count := c.lockCount(name)
	holds := c.lockHolds(name, leaseID)
	cools := c.coolings(name)
	if count == 1 {
		if len(holds) > 0 {
			return fmt.Sprintf("%s is held by %s", name, holds[0].who)
		}
		if cool := c.cooling(name); cool != "" {
			return name + " is " + cool
		}
		return ""
	}
	used := len(cools)
	who := []string{}
	for _, h := range holds {
		used += h.units
		who = append(who, h.who)
	}
	if used+want <= count {
		return ""
	}
	parts := []string{}
	if len(who) > 0 {
		parts = append(parts, "held by "+strings.Join(who, ", "))
	}
	if len(cools) > 0 {
		now := c.now()
		parts = append(parts, fmt.Sprintf("%d cooling (%s %.0f s ago; next free in %.0f s)",
			len(cools), cools[0].Why, now-cools[0].Since, math.Ceil(cools[0].Until-now)))
	}
	what := fmt.Sprintf("all %d %s slots are taken", count, name)
	if want > 1 {
		what = fmt.Sprintf("%s needs all %d slots, %d taken", name, count, used)
	}
	return what + ": " + strings.Join(parts, "; ")
}

// slotsInUse is how many of name's slots are held or cooling.
func (c *Coordinator) slotsInUse(name string) (held, cooling int) {
	for _, h := range c.lockHolds(name, "") {
		held += h.units
	}
	return held, len(c.coolings(name))
}

// labelLocks is the counted resources whose labels a run label starts with.
func (c *Coordinator) labelLocks(label string) []string {
	out := []string{}
	for _, name := range sortedKeys(c.config.Resources) {
		for _, prefix := range c.config.Resources[name].Labels {
			if strings.HasPrefix(label, prefix) {
				out = append(out, name)
				break
			}
		}
	}
	return out
}

// pruneSlotCooling forgets slot cooling that has ended.
func (c *Coordinator) pruneSlotCooling(now float64) bool {
	changed := false
	for name, list := range c.State.SlotCooling {
		live := []*Cooling{}
		for _, cool := range list {
			if cool.Until > now {
				live = append(live, cool)
			}
		}
		if len(live) != len(list) {
			changed = true
		}
		if len(live) == 0 {
			delete(c.State.SlotCooling, name)
		} else {
			c.State.SlotCooling[name] = live
		}
	}
	return changed
}

// resourceStatus is status's view of counted resources: each with a count
// above one that is configured or in use.
func (c *Coordinator) resourceStatus() map[string]any {
	out := map[string]any{}
	names := map[string]bool{}
	for name := range c.config.Resources {
		names[name] = true
	}
	for _, name := range c.plainLockNames() {
		names[name] = true
	}
	for _, x := range c.State.Leases {
		for _, name := range x.Locks {
			names[name] = true
		}
	}
	for _, name := range sortedKeys(names) {
		count := c.lockCount(name)
		if count == 1 {
			continue
		}
		holders := []map[string]any{}
		for _, h := range c.lockHolds(name, "") {
			entry := map[string]any{"agent": "", "units": h.units}
			if h.lock != nil {
				entry["agent"], entry["reason"], entry["gen"] = h.lock.Agent, h.lock.Reason, h.lock.Gen
			} else {
				entry["agent"], entry["lease"], entry["label"], entry["gen"] = h.lease.Agent, h.lease.ID, h.lease.Label, h.lease.LockGens[name]
			}
			holders = append(holders, entry)
		}
		held, cooling := c.slotsInUse(name)
		out[name] = map[string]any{"count": count, "held": held, "cooling": cooling, "holders": holders}
	}
	return out
}

// lockSlot takes a slot of counted resource name. Locking again with the
// same --pid (or again without one) is a new grant of the caller's slot;
// another --pid takes another slot, so a launcher can hold one per agent
// session.
func (c *Coordinator) lockSlot(req map[string]any, agent, name string) reply {
	pid, hasPID := 0, truthy(req["pid"])
	if hasPID {
		pid = int(getFloat(req, "pid", 0))
	}
	var mine *Lock
	for _, l := range c.plainLocks(name) {
		if l.Agent == agent && (l.PID != nil && *l.PID != 0) == hasPID && (!hasPID || *l.PID == pid) {
			mine = l
			break
		}
	}
	if mine == nil {
		if busy := c.lockShort(name, "", 1); busy != "" {
			return errorReply("%s", busy)
		}
	}
	now := c.now()
	entry := &Lock{Agent: agent, Reason: getStr(req, "reason", ""), Since: now, Gen: c.nextGen(name)}
	if hasPID {
		entry.PID = ptr(pid)
		entry.PIDStart = c.pidStart(pid)
		if watched, ok := c.exitWatched[pid]; ok && watched == entry.PIDStart {
			c.holderAlive(pid, entry.PIDStart)
		}
	}
	if truthy(req["ttl"]) {
		entry.Expires = ptr(now + getFloat(req, "ttl", 0))
	}
	if mine != nil {
		*mine = *entry
	} else {
		c.addPlainLock(name, entry)
	}
	held, cooling := c.slotsInUse(name)
	return reply{"locked": name, "gen": entry.Gen, "count": c.lockCount(name), "held": held, "cooling": cooling}
}

// pickSlot is the plain lock of name a request means: with gen, that
// generation's; else the caller's only slot, or (forcing) the only one.
func (c *Coordinator) pickSlot(name, agent string, gen int64, hasGen, force bool) (*Lock, reply) {
	locks := c.plainLocks(name)
	if len(locks) == 0 {
		return nil, errorReply("%s isn't locked", name)
	}
	gens := func(list []*Lock) string {
		parts := []string{}
		for _, l := range list {
			parts = append(parts, fmt.Sprintf("%d (%s)", l.Gen, l.Agent))
		}
		return strings.Join(parts, ", ")
	}
	if hasGen {
		for _, l := range locks {
			if l.Gen == gen {
				return l, nil
			}
		}
		return nil, errorReply("stale generation %d: no %s slot has it (held: generation %s)", gen, name, gens(locks))
	}
	mine := []*Lock{}
	for _, l := range locks {
		if l.Agent == agent {
			mine = append(mine, l)
		}
	}
	switch {
	case len(mine) == 1:
		return mine[0], nil
	case len(mine) > 1:
		return nil, errorReply("%s holds %d %s slots (generation %s); pass --gen", agent, len(mine), name, gens(mine))
	case force && len(locks) == 1:
		return locks[0], nil
	case force:
		return nil, errorReply("%s has %d holders (generation %s); pass --gen to choose", name, len(locks), gens(locks))
	}
	return nil, errorReply("%s holds no %s slot (held: generation %s); --force --gen N to take one", agent, name, gens(locks))
}

// unlockSlot frees a slot of counted resource name (see opUnlock).
func (c *Coordinator) unlockSlot(req map[string]any, agent, name string, gen int64, hasGen bool) reply {
	force := truthy(req["force"])
	lock, refused := c.pickSlot(name, agent, gen, hasGen, force)
	if lock == nil {
		return refused
	}
	if lock.Agent != agent && !force {
		return errorReply("%s generation %d is held by %s; --force to take it", name, lock.Gen, lock.Agent)
	}
	c.dropPlainLock(name, lock)
	if lock.Agent != agent {
		c.post(agent, lock.Agent, fmt.Sprintf("I force-unlocked your %s slot (generation %d, %s).", name, lock.Gen, lock.Reason))
		c.cool(name, "force-unlocked")
	}
	return reply{"unlocked": name, "gen": lock.Gen}
}

// slotNames is x's locks, each name once per slot it takes (the plan's
// count of slots in use).
func (c *Coordinator) slotNames(x *Lease) []string {
	if len(x.Locks) == 0 {
		return nil
	}
	out := make([]string, 0, len(x.Locks))
	for _, name := range x.Locks {
		for range min(c.unitsOf(x, name), MaxResourceCount) {
			out = append(out, name)
		}
	}
	return out
}

// requestLocks is a request's --lock and --exclusive-lock names, and the
// counted resources whose labels its label starts with.
func (c *Coordinator) requestLocks(req map[string]any, scoped []string, label string) []string {
	return dedupe(append(append(strList(req["locks"]), scoped...), c.labelLocks(label)...))
}
