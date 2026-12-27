package main

import (
	"math"
	"reflect"
	"runtime"
	"sync"
	"weak"
)

type fairshareDecayState struct {
	mapRef   map[string]float64 // keeps current c.used alive until replaced so mapPtr cannot collide
	mapPtr   uintptr
	baseAt   float64            // timestamp of entries not yet overridden in at (e.g. from learned.json)
	halfLife float64            // half-life used for lazy entries; flushed if config changes
	at       map[string]float64 // per-project timestamp of c.used[p]
}

func (s *fairshareDecayState) projAt(project string) float64 {
	if t, ok := s.at[project]; ok {
		return t
	}
	return s.baseAt
}

var (
	fairshareMu     sync.RWMutex
	fairshareStates = map[weak.Pointer[Coordinator]]*fairshareDecayState{}
)

func cleanupFairshareState(wp weak.Pointer[Coordinator]) {
	fairshareMu.Lock()
	delete(fairshareStates, wp)
	fairshareMu.Unlock()
}

// fairshareState returns c's lazy per-project decay metadata, resetting it if
// c.used was replaced (e.g. by resetLearned). Caller holds c.mu.
func (c *Coordinator) fairshareState() *fairshareDecayState {
	if c.used == nil {
		return nil
	}
	wp := weak.Make(c)
	fairshareMu.RLock()
	st := fairshareStates[wp]
	fairshareMu.RUnlock()
	if st == nil {
		fairshareMu.Lock()
		st = fairshareStates[wp]
		if st == nil {
			st = &fairshareDecayState{at: map[string]float64{}}
			fairshareStates[wp] = st
			runtime.AddCleanup(c, cleanupFairshareState, wp)
		}
		fairshareMu.Unlock()
	}
	ptr := reflect.ValueOf(c.used).Pointer()
	if st.mapPtr != ptr || c.usedAt < st.baseAt {
		st.mapRef = c.used
		st.mapPtr = ptr
		st.baseAt = c.usedAt
		st.halfLife = 0
		clear(st.at)
	}
	return st
}

// flushFairshareDecay decays every entry in c.used cleanly to c.usedAt.
func (c *Coordinator) flushFairshareDecay(st *fairshareDecayState, h float64) {
	for p, u := range c.used {
		if pAt := st.projAt(p); c.usedAt > pAt {
			c.used[p] = u * decayed(c.usedAt-pAt, h)
		}
	}
	clear(st.at)
	st.baseAt = c.usedAt
}

// Fair share from decayed recent use (#7), after Slurm's classic factor.
//
// Each project's use U(p) is the core-seconds of its leases (their CPU
// claims: grants, fixed sizes; --io leases are left out), decayed with
// usage_half_life so use an hour ago counts less than use now. Finished
// leases are folded in from their "ended" history events (the whole run, in
// closed form), so the figure is rebuilt with the rest of the learned
// summary when learned.json has to be replayed from the history; running
// leases add their use so far. The factor
//
//	F(p) = 2^(-(U(p)/ΣU) / (w(p)/Σw))
//
// over the active projects is 1 for a project that has used nothing, 0.5 for
// one that used exactly its weight's portion, and less the more it used. It
// breaks ties where shares act (which elastic lease gives cores up first,
// who gets them first when evening out); it does not reorder the line.

// decayed is how much of a core-second used age seconds ago still counts.
func decayed(age, halfLife float64) float64 { return math.Exp2(-math.Max(0, age) / halfLife) }

// usedSince is the decayed core-seconds of cores held from age seconds ago
// until now: the integral of cores x 2^(-t/h) over t in [0, age].
func usedSince(cores, age, halfLife float64) float64 {
	if age <= 0 || cores <= 0 {
		return 0
	}
	return cores * halfLife / math.Ln2 * (1 - decayed(age, halfLife))
}

func (c *Coordinator) halfLife() float64 {
	if h := c.config.UsageHalfLife; h > 0 {
		return h
	}
	return DefaultElasticConfig().UsageHalfLife
}

// foldUsage adds a finished lease's use (an "ended" event) to its project in O(1),
// lazily decaying only the touched project instead of scanning all projects.
func (c *Coordinator) foldUsage(e map[string]any) {
	if e["event"] != "ended" || truthy(e["io"]) || c.used == nil {
		return
	}
	project, _ := e["project"].(string)
	run, okRun := num(e["run"])
	cores, okCores := num(e["cores"])
	at, okAt := num(e["time"])
	if project == "" || !okRun || !okCores || !okAt || math.IsNaN(run+cores+at) || math.IsInf(run+cores+at, 0) {
		return
	}
	h := c.halfLife()
	value := usedSince(cores, run, h) // as of its end
	if value <= 0 {
		return
	}
	st := c.fairshareState()
	if st.halfLife != 0 && st.halfLife != h {
		c.flushFairshareDecay(st, st.halfLife)
	}
	st.halfLife = h
	u, exists := c.used[project]
	if at >= c.usedAt {
		if exists {
			if pAt := st.projAt(project); at > pAt {
				u *= decayed(at-pAt, h)
			}
		}
		c.usedAt = at
		c.used[project] = u + value
		st.at[project] = at
	} else {
		if exists {
			if pAt := st.projAt(project); c.usedAt > pAt {
				u *= decayed(c.usedAt-pAt, h)
			}
		}
		c.used[project] = u + value*decayed(c.usedAt-at, h)
		st.at[project] = c.usedAt
	}
	c.learnedDirty = true
}

// usageSaved is the decayed use worth keeping (a tenth of a core-second or more).
func (c *Coordinator) usageSaved() map[string]float64 {
	h := c.halfLife()
	if st := c.fairshareState(); st != nil {
		flushH := h
		if st.halfLife != 0 {
			flushH = st.halfLife
		}
		c.flushFairshareDecay(st, flushH)
		st.halfLife = h
	}
	out := map[string]float64{}
	for p, u := range c.used {
		if u >= 0.1 {
			out[p] = u
		}
	}
	return out
}

// projectUsage is each project's decayed core-seconds now, finished leases
// and running ones.
func (c *Coordinator) projectUsage() map[string]float64 {
	c.loadSamples()
	now, h := c.now(), c.halfLife()
	st := c.fairshareState()
	if st != nil && st.halfLife != 0 && st.halfLife != h {
		c.flushFairshareDecay(st, st.halfLife)
		st.halfLife = h
	}
	out := map[string]float64{}
	for p, u := range c.used {
		pAt := c.usedAt
		if st != nil {
			pAt = st.projAt(p)
		}
		if now >= c.usedAt {
			out[p] = u * decayed(now-pAt, h)
		} else {
			out[p] = u * decayed(c.usedAt-pAt, h)
		}
	}
	for _, x := range c.State.Leases {
		if x.IO || x.Granted == nil {
			continue
		}
		out[c.project(x)] += usedSince(c.cpuClaim(x), now-*x.Granted, h)
	}
	return out
}

// fairFactors is F(p) for each active project (1 when nothing was used).
func (c *Coordinator) fairFactors(projects map[string]*projectUse) map[string]float64 {
	usage := c.projectUsage()
	totalUse, totalWeight := 0.0, 0.0
	for p := range projects {
		totalUse += usage[p]
		totalWeight += c.weight(p)
	}
	out := map[string]float64{}
	for p := range projects {
		if totalUse <= 0 || totalWeight <= 0 {
			out[p] = 1
			continue
		}
		out[p] = math.Exp2(-(usage[p] / totalUse) / (c.weight(p) / totalWeight))
	}
	return out
}
