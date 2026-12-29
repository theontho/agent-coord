package main

// Throttle before kill (#19): time-integrated badness and decaying penalty
// tiers, after Arbiter2 (Utah CHPC) and CHPC's published policy, for the
// work agents run outside leases: the tool commands in their CLI scopes
// (agents.slice, Linux).
//
// Each agent (the owner of one or more CLI scopes) accrues badness while its
// tool commands use more than penalty_threshold of a limit: the command RAM
// ceiling (AGENT_COORD_COMMAND_MEM_FRACTION of RAM, summed over its
// commands) or penalty_cores cores (its scopes' CPU use). Badness grows by
// (use/limit - threshold)/threshold per second, so a brief spike adds
// little; at the limit itself (twice the default threshold) an agent
// reaches penalty_after (15 min) of badness in 15 minutes, at 1.5x the
// threshold in 30. Below the threshold it drains at half that rate.
//
// Reaching penalty_after puts the agent in the next tier (CHPC's values):
//
//	P1: its scopes are held to 80% of the limits for 30 min
//	P2: 50% for 60 min
//	P3: 30% for 120 min (repeating)
//
// Opt-in (penalty = true): the thresholds are CHPC's starting points, not
// yet tuned on agent hosts.
//
// "Held" means throttled, not killed: MemoryHigh on each CLI scope (the
// CLI's own memory plus the tier's share of the RAM ceiling: the kernel
// reclaims and slows allocations above it) and CPUQuota (the tier's share
// of penalty_cores). The tier is lifted when its time is up; one level of
// history decays per penalty_decay (3 h) without accruing badness. Each
// change is told to the agent (and to everyone at P3) and recorded as a
// "penalty" history event. The command RAM ceiling (one command over it is
// stopped at once) and leases' MemoryMax stay the last resort. Leases need
// no tiers: their scopes are capped at their grant.

import (
	"fmt"
	"math"
	"strings"
)

// PenaltyTier is one tier: limits held to Fraction for Duration seconds.
type PenaltyTier struct{ Fraction, Duration float64 }

// PenaltyTiers are CHPC's policy 2.1 tiers.
var PenaltyTiers = []PenaltyTier{{0.8, 1800}, {0.5, 3600}, {0.3, 7200}}

// Penalty is one principal's record (an agent; persisted in the state).
type Penalty struct {
	Badness   float64           `json:"badness,omitempty"`    // seconds-equivalent accrued toward the next tier
	Level     int               `json:"level,omitempty"`      // offences on record (decays)
	Tier      int               `json:"tier,omitempty"`       // active tier (1..len(PenaltyTiers)), 0: none
	Until     float64           `json:"until,omitempty"`      // the active tier ends
	At        float64           `json:"at"`                   // last step
	GoodSince float64           `json:"good_since,omitempty"` // accruing nothing since
	Resource  string            `json:"resource,omitempty"`   // what drove the last accrual: mem or cpu
	Applied   map[string]string `json:"applied,omitempty"`    // scope -> limits set on it
}

// PenaltyPolicy is the accrual and decay settings.
type PenaltyPolicy struct {
	Threshold float64 // share of a limit above which badness accrues
	After     float64 // badness that enters the next tier
	Decay     float64 // seconds without accrual per level of history forgiven
}

// PenaltyMaxStep caps one step's elapsed time (a gap, a restarted service).
var PenaltyMaxStep = 60.0

// Step advances p to now with the ratios (use / limit) per resource and
// says what changed: "entered" (a tier began), "lifted" (it ended),
// "decayed" (a level of history was forgiven) or "".
func (p *Penalty) Step(now float64, ratios map[string]float64, pol PenaltyPolicy) string {
	return p.StepTiers(now, ratios, pol, PenaltyTiers)
}

// StepTiers is Step with explicit penalty tiers (used by macOS LeaseCaps for
// per-lease throttle-before-kill tiers with shorter durations).
func (p *Penalty) StepTiers(now float64, ratios map[string]float64, pol PenaltyPolicy, tiers []PenaltyTier) string {
	if len(tiers) == 0 {
		tiers = PenaltyTiers
	}
	dt := 0.0
	if p.At > 0 {
		dt = math.Min(math.Max(0, now-p.At), PenaltyMaxStep)
	}
	p.At = now
	if p.Tier > 0 {
		if now < p.Until {
			return "" // held: nothing accrues meanwhile
		}
		p.Tier, p.Until, p.GoodSince = 0, 0, now
		return "lifted"
	}
	excess, resource := 0.0, ""
	for _, r := range sortedKeys(ratios) {
		if e := (ratios[r] - pol.Threshold) / pol.Threshold; e > excess {
			excess, resource = e, r
		}
	}
	if excess > 0 {
		p.Badness += excess * dt
		p.Resource, p.GoodSince = resource, 0
		if p.Badness >= pol.After {
			p.Level = min(p.Level+1, len(tiers))
			p.Tier, p.Badness = p.Level, 0
			p.Until = now + tiers[p.Tier-1].Duration
			return "entered"
		}
		return ""
	}
	p.Badness = math.Max(0, p.Badness-0.5*dt)
	if p.GoodSince == 0 {
		p.GoodSince = now
	}
	if p.Level > 0 && now-p.GoodSince >= pol.Decay {
		p.Level--
		p.GoodSince = now
		return "decayed"
	}
	return ""
}

// idle says whether p holds nothing worth keeping.
func (p *Penalty) idle() bool {
	return p.Badness == 0 && p.Level == 0 && p.Tier == 0 && len(p.Applied) == 0
}

// PenaltyConfig is the penalty_* settings.
type PenaltyConfig struct {
	On        float64 // penalty = true turns tiers on (opt-in); false lifts active ones
	Threshold float64
	Cores     float64 // an agent's tool commands' CPU limit (cores)
	After     float64
	Decay     float64
}

func DefaultPenaltyConfig() PenaltyConfig {
	return PenaltyConfig{On: 0, Threshold: 0.5, Cores: 4, After: 900, Decay: 3 * 3600}
}

func init() {
	booleanSettings["penalty"] = true
	for key, s := range map[string]configSetting{
		"penalty":           {0, 1, false, func(c *ElasticConfig) *float64 { return &c.Penalty.On }},
		"penalty_threshold": {0, 1, true, func(c *ElasticConfig) *float64 { return &c.Penalty.Threshold }},
		"penalty_cores":     {0, 4096, true, func(c *ElasticConfig) *float64 { return &c.Penalty.Cores }},
		"penalty_after":     {60, 86400, false, func(c *ElasticConfig) *float64 { return &c.Penalty.After }},
		"penalty_decay":     {600, 30 * 86400, false, func(c *ElasticConfig) *float64 { return &c.Penalty.Decay }},
	} {
		configSettings[key] = s
	}
}

// AgentScopeUse is one agent CLI scope's measurement (Linux).
type AgentScopeUse struct {
	Scope   string  // unit name, agent-FRONTEND-PID.scope
	Owner   string  // the agent it belongs to
	CLIMem  int64   // the CLI's own resident memory
	ToolMem int64   // its tool commands' resident memory
	CPU     float64 // the scope's CPU seconds so far
}

// PenaltySample is how often agent scopes are measured for penalties.
var PenaltySample = 10.0

// penaltyState is the sampler's memory between samples.
type penaltyState struct {
	at  float64            // mono time of the last sample
	cpu map[string]float64 // scope -> CPU seconds at the last sample
	cAt map[string]float64 // scope -> mono time of that reading
}

// samplePenalties measures the agent scopes (outside the lock) and steps
// every agent's penalty. Called each tick; acts every PenaltySample.
func (c *Coordinator) samplePenalties(mono float64) bool {
	if c.agentScopes == nil || mono-c.pen.at < PenaltySample {
		return false
	}
	c.pen.at = mono
	scopes := c.agentScopes()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stepPenalties(mono, scopes)
}

// stepPenalties folds one measurement of the agent scopes into the
// penalties and applies tier changes; lock held.
func (c *Coordinator) stepPenalties(mono float64, scopes []AgentScopeUse) bool {
	if c.pen.cpu == nil {
		c.pen.cpu, c.pen.cAt = map[string]float64{}, map[string]float64{}
	}
	on := c.config.Penalty.On != 0
	if c.State.Penalties == nil {
		c.State.Penalties = map[string]*Penalty{}
	}
	pol := PenaltyPolicy{c.config.Penalty.Threshold, c.config.Penalty.After, c.config.Penalty.Decay}
	memLimit := CommandMemFraction * float64(c.memTotal())
	type use struct {
		mem, cores float64
		scopes     []AgentScopeUse
	}
	owners := map[string]*use{}
	seen := map[string]bool{}
	for _, s := range scopes {
		seen[s.Scope] = true
		u := owners[s.Owner]
		if u == nil {
			u = &use{}
			owners[s.Owner] = u
		}
		u.mem += float64(s.ToolMem)
		u.scopes = append(u.scopes, s)
		if before, ok := c.pen.cpu[s.Scope]; ok && mono > c.pen.cAt[s.Scope] {
			u.cores += math.Max(0, s.CPU-before) / (mono - c.pen.cAt[s.Scope])
		}
		c.pen.cpu[s.Scope], c.pen.cAt[s.Scope] = s.CPU, mono
	}
	for scope := range c.pen.cpu {
		if !seen[scope] {
			delete(c.pen.cpu, scope)
			delete(c.pen.cAt, scope)
		}
	}
	now := c.now()
	changed := false
	for _, owner := range sortedKeys(owners) {
		if _, ok := c.State.Penalties[owner]; !ok && on {
			c.State.Penalties[owner] = &Penalty{}
		}
	}
	for _, owner := range sortedKeys(c.State.Penalties) {
		p := c.State.Penalties[owner]
		u := owners[owner]
		if u == nil {
			u = &use{}
		}
		if !on {
			changed = changed || p.Tier != 0 || p.Level != 0
			p.Tier, p.Until, p.Badness, p.Level = 0, 0, 0, 0
		} else {
			ratios := map[string]float64{"cpu": u.cores / c.config.Penalty.Cores}
			if memLimit > 0 {
				ratios["mem"] = u.mem / memLimit
			}
			tier, level := p.Tier, p.Level
			switch p.Step(now, ratios, pol) {
			case "entered":
				c.notePenalty(owner, p, "entered", u.mem, u.cores, memLimit)
			case "lifted":
				c.notePenalty(owner, p, "lifted", 0, 0, memLimit)
			case "decayed":
				c.notePenalty(owner, p, "decayed", 0, 0, memLimit)
			}
			changed = changed || tier != p.Tier || level != p.Level
		}
		c.applyPenalty(owner, p, u.scopes, memLimit)
		if p.idle() && (u.scopes == nil || !on) {
			delete(c.State.Penalties, owner)
		}
	}
	return changed
}

// penaltyLimits are the properties tier sets on a scope whose CLI uses cliMem.
func (c *Coordinator) penaltyLimits(tier int, cliMem int64, memLimit float64) string {
	f := PenaltyTiers[tier-1].Fraction
	parts := []string{fmt.Sprintf("CPUQuota=%d%%", max(1, int(math.Round(f*c.config.Penalty.Cores*100))))}
	if memLimit > 0 {
		parts = append(parts, fmt.Sprintf("MemoryHigh=%d", cliMem+int64(f*memLimit)))
	}
	return strings.Join(parts, " ")
}

// penaltyReset undoes penaltyLimits.
const penaltyReset = "CPUQuota= MemoryHigh=infinity"

// applyPenalty sets the tier's limits on the owner's scopes that lack them
// and resets scopes whose owner is no longer held.
func (c *Coordinator) applyPenalty(owner string, p *Penalty, scopes []AgentScopeUse, memLimit float64) {
	if c.setProperty == nil {
		return
	}
	live := map[string]bool{}
	for _, s := range scopes {
		live[s.Scope] = true
	}
	for scope := range p.Applied {
		if !live[scope] {
			delete(p.Applied, scope) // the CLI ended; its runtime properties went with it
		}
	}
	for _, s := range scopes {
		want := ""
		if p.Tier > 0 {
			if have := p.Applied[s.Scope]; strings.HasPrefix(have, fmt.Sprintf("P%d ", p.Tier)) {
				continue
			}
			want = fmt.Sprintf("P%d %s", p.Tier, c.penaltyLimits(p.Tier, s.CLIMem, memLimit))
		} else if _, held := p.Applied[s.Scope]; !held {
			continue
		}
		if p.Applied == nil {
			p.Applied = map[string]string{}
		}
		p.Applied[s.Scope] = want // counted as set at once; undone if it fails
		assignments := penaltyReset
		if want != "" {
			_, assignments, _ = strings.Cut(want, " ")
		}
		scope := s.Scope
		c.unitOp(scope, func() bool {
			ok := true
			for _, a := range strings.Fields(assignments) {
				ok = c.setProperty(scope, a) && ok
			}
			return ok
		}, func(ok bool) {
			c.save() // the applied limits are kept across restarts (a deferred write in the service)
			if ok {
				if want == "" {
					delete(p.Applied, scope)
				}
				return
			}
			c.stderr("agent-coord: could not set %s on %s", assignments, scope)
			if p.Applied[scope] == want {
				if want == "" {
					p.Applied[scope] = "reset failed" // retried next sample
				} else {
					delete(p.Applied, scope)
				}
			}
		})
	}
}

// notePenalty records a tier change and tells the agent (everyone at the
// last tier).
func (c *Coordinator) notePenalty(owner string, p *Penalty, action string, mem, cores, memLimit float64) {
	e := map[string]any{"time": round(c.now(), 1), "event": "penalty", "agent": owner, "action": action,
		"tier": p.Tier, "level": p.Level}
	if p.Resource != "" {
		e["resource"] = p.Resource
	}
	if p.Until > 0 {
		e["until"] = round(p.Until, 1)
	}
	c.record(e)
	switch action {
	case "entered":
		t := PenaltyTiers[p.Tier-1]
		used := fmt.Sprintf("%.1f cores (over %s%% of %s)", cores, g(100*c.config.Penalty.Threshold),
			g(c.config.Penalty.Cores))
		if p.Resource == "mem" {
			used = fmt.Sprintf("%s of RAM (over %s%% of the %s command ceiling)", human(mem),
				g(100*c.config.Penalty.Threshold), human(memLimit))
		}
		text := fmt.Sprintf("penalty P%d for %s: tool commands outside leases used %s for too long. "+
			"Until %s your agent scopes are held to %s%% of the limits (CPU and memory are throttled, nothing "+
			"is killed). Run heavy work with agent-coord run so it is leased.",
			p.Tier, owner, used, localTime(p.Until, "15:04"), g(100*t.Fraction))
		c.post("agent-coord", owner, text)
		if p.Tier == len(PenaltyTiers) {
			c.post("agent-coord", "all", text)
		}
	case "lifted":
		c.post("agent-coord", owner, fmt.Sprintf("penalty lifted for %s; another offence within %s goes to P%d.",
			owner, durationText(c.config.Penalty.Decay), min(p.Level+1, len(PenaltyTiers))))
	}
}

func durationText(seconds float64) string {
	if seconds >= 3600 {
		return fmt.Sprintf("%s h", g(round(seconds/3600, 1)))
	}
	if seconds >= 60 {
		return fmt.Sprintf("%.0f min", seconds/60)
	}
	return fmt.Sprintf("%.0f s", seconds)
}

// penaltyStatus is status's "penalties": agents with a record.
func (c *Coordinator) penaltyStatus() map[string]*Penalty {
	out := map[string]*Penalty{}
	for owner, p := range c.State.Penalties {
		if !p.idle() || p.Tier > 0 {
			out[owner] = p
		}
	}
	return out
}
