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
	DefaultLockDelay = 15.0 // seconds; Consul's default
	MaxLockDelay     = 60.0 // Chubby's bound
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
	c.State.LockGen[name]++
	return c.State.LockGen[name]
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
		delete(c.State.Cooling, name)
	}
}

// lockDelay is how long name cools after an unclean loss.
func (c *Coordinator) lockDelay(name string) float64 {
	if r := c.config.Resources[name]; r != nil && r.LockDelay != nil {
		return *r.LockDelay
	}
	return c.config.LockDelay
}

// cool holds name back for its lock delay (why: what freed it).
func (c *Coordinator) cool(name, why string) {
	delay := c.lockDelay(name)
	if delay <= 0 {
		return
	}
	if c.State.Cooling == nil {
		c.State.Cooling = map[string]*Cooling{}
	}
	now := c.now()
	c.State.Cooling[name] = &Cooling{Since: now, Until: now + delay, Why: why}
}

// cooling describes name's cooling, or "" if it isn't.
func (c *Coordinator) cooling(name string) string {
	cool := c.State.Cooling[name]
	now := c.now()
	if cool == nil || cool.Until <= now {
		return ""
	}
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

// lockBusy says why name can't be taken by lease leaseID ("" if it can).
func (c *Coordinator) lockBusy(name, leaseID string) string {
	if holder := c.lockOwner(name, leaseID); holder != "" {
		return fmt.Sprintf("%s is held by %s", name, holder)
	}
	if cool := c.cooling(name); cool != "" {
		return name + " is " + cool
	}
	return ""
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

// activeCooling is the cooling locks for status.
func (c *Coordinator) activeCooling() map[string]*Cooling {
	out := map[string]*Cooling{}
	now := c.now()
	for name, cool := range c.State.Cooling {
		if cool.Until > now {
			out[name] = cool
		}
	}
	return out
}
