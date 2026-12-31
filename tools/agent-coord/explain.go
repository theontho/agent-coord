package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// agent-coord why ID and check --explain: every rule that decides whether a
// request starts, each evaluated on its own (why() stops at the first that
// blocks), with its numbers, the holders responsible, the line, fair share,
// the expected start, and what would let it start now (#23).
//
// The capacity rules mirror why(), in its order; a test keeps the first
// failing rule here the same as why()'s kind.

// Rule is one rule's verdict for a request.
type Rule struct {
	Rule    string       `json:"rule"`
	OK      bool         `json:"ok"`
	Detail  string       `json:"detail"`
	Holders []RuleHolder `json:"holders,omitempty"`
}

// RuleHolder is a lease a rule waits on, and when it is predicted to end.
type RuleHolder struct {
	ID    string  `json:"id"`
	Agent string  `json:"agent"`
	Label string  `json:"label"`
	Cores float64 `json:"cores,omitempty"`
	Mem   int64   `json:"mem,omitempty"`
	Until float64 `json:"until,omitempty"` // predicted end (epoch seconds)
}

func (c *Coordinator) ruleHolder(x *Lease) RuleHolder {
	return RuleHolder{ID: x.ID, Agent: x.Agent, Label: x.Label, Cores: c.cpuClaim(x), Mem: c.memClaim(x),
		Until: round(c.holderEnd(x, c.now()), 1)}
}

// borrowable is the idle --exclusive-lock leases a small request may run beside.
func (c *Coordinator) borrowable(req *Lease) map[string]bool {
	borrow := map[string]bool{}
	if !c.isSmall(req) {
		return borrow
	}
	now := c.now()
	for _, x := range c.State.Leases {
		if x.IO || x.Headroom != 0 || x.Reserve || len(x.ExclusiveLocks) == 0 {
			continue
		}
		idle := true
		for _, name := range x.ExclusiveLocks {
			idle = idle && c.exclusiveIdle(x, name, now)
		}
		if idle {
			borrow[x.ID] = true
		}
	}
	return borrow
}

// explainRules evaluates every admission rule for req, ignoring the line.
func (c *Coordinator) explainRules(req *Lease) []Rule {
	rules := []Rule{c.exclusiveRule(req)}
	for _, name := range req.Locks {
		rule := Rule{Rule: "lock:" + name, OK: true, Detail: name + " is free"}
		count := c.lockCount(name)
		if count > 1 {
			held, cooling := c.slotsInUse(name)
			rule.Detail = fmt.Sprintf("%s has %d of %d slots free", name, max(count-held-cooling, 0), count)
		}
		if busy := c.lockShort(name, req.ID, c.unitsOf(req, name)); busy != "" { // held, or cooling after an unclean loss
			rule.OK, rule.Detail = false, busy
			for _, x := range c.State.Leases {
				if contains(x.Locks, name) && x.ID != req.ID {
					rule.Holders = append(rule.Holders, c.ruleHolder(x))
				}
			}
			if locks := c.plainLocks(name); len(locks) > 0 {
				lock := locks[0]
				for _, l := range locks[1:] { // a counted resource: the plain lock that ends first
					if l.Expires != nil && (lock.Expires == nil || *l.Expires < *lock.Expires) {
						lock = l
					}
				}
				if lock.Expires != nil {
					rule.Detail += fmt.Sprintf(", until %s", localTime(*lock.Expires, "15:04"))
				} else {
					rule.Detail += " until unlocked"
				}
			}
		}
		rules = append(rules, rule)
	}
	for _, mount := range sortedKeys(req.Disk) {
		read := c.diskFree(mount)
		var rule Rule
		if read <= 0 && req.Disk[mount] > 0 {
			detail := fmt.Sprintf("free space on %s cannot be read (is the mount responding?)", mount)
			if c.diskProbeTimedOut != nil && c.diskProbeTimedOut(mount) {
				detail = fmt.Sprintf("free space on %s cannot be read (probe timed out after %s; slow I/O or a hung mount?)", mount, MountTimeout)
			}
			rule = Rule{Rule: "disk:" + mount, OK: false, Detail: detail}
		} else {
			free := read - c.reservedDisk(mount) - DiskMargin
			rule = Rule{Rule: "disk:" + mount, OK: req.Disk[mount] <= free,
				Detail: fmt.Sprintf("need %s, %s free on %s after reservations and a %s margin",
					human(float64(req.Disk[mount])), human(float64(max(free, 0))), mount, human(float64(DiskMargin)))}
		}
		if !rule.OK {
			for _, x := range c.State.Leases {
				if x.Disk[mount] > 0 {
					rule.Holders = append(rule.Holders, c.ruleHolder(x))
				}
			}
		}
		rules = append(rules, rule)
	}
	if req.DiskSlotSize > 0 || req.DiskSlotReq != "" {
		slot, reason := c.pickDiskSlot(req)
		rule := Rule{Rule: "disk-slot", OK: slot != nil}
		if slot != nil {
			rule.Detail = fmt.Sprintf("slot %s (%s) is available", slot.Name, human(float64(slot.Size)))
		} else {
			rule.Detail = reason
			if c.State.DiskPool != nil {
				for _, s := range c.State.DiskPool.Slots {
					if s.State == "held" && (req.DiskSlotReq == s.Name || (req.DiskSlotReq == "" && s.Size >= req.DiskSlotSize)) {
						if holder := c.heldLease(s.Lease); holder != nil {
							rule.Holders = append(rule.Holders, c.ruleHolder(holder))
						}
					}
				}
			}
		}
		rules = append(rules, rule)
	}
	cores, mem := c.capacity()
	size := Rule{Rule: "size", OK: true, Detail: fmt.Sprintf("fits this computer (%s cores, %s)", g(cores), human(float64(mem)))}
	if tooBig := c.tooBig(req); tooBig != "" {
		size.OK, size.Detail = false, "asks for "+tooBig
	}
	return append(rules, size, c.pressureRule(req), c.coresRule(req), c.memoryRule(req), c.headroomRule(req))
}

func (c *Coordinator) exclusiveRule(req *Lease) Rule {
	now := c.now()
	for _, holder := range c.State.Leases {
		if holder.Exclusive {
			if !holder.ExclusiveMemory && c.isSmall(req) && c.exclusiveIdle(holder, "machine", now) {
				return Rule{Rule: "exclusive", OK: true,
					Detail: fmt.Sprintf("%s's exclusive lease %s is idle: small requests may run beside it", holder.Agent, holder.ID)}
			}
			return Rule{Rule: "exclusive", Detail: fmt.Sprintf("%s holds an exclusive lease (%s)", holder.Agent, holder.Label),
				Holders: []RuleHolder{c.ruleHolder(holder)}}
		}
	}
	if req.Exclusive && len(c.State.Leases) > 0 {
		rule := Rule{Rule: "exclusive", Detail: fmt.Sprintf("--exclusive: %d other lease(s) must end first", len(c.State.Leases))}
		for _, x := range c.State.Leases {
			rule.Holders = append(rule.Holders, c.ruleHolder(x))
		}
		return rule
	}
	if req.ExclusiveMemory {
		if reason := c.measurementBusy(); reason != "" {
			return Rule{Rule: "exclusive", Detail: reason}
		}
	}
	return Rule{Rule: "exclusive", OK: true, Detail: "no exclusive lease in the way"}
}

// topHolders is the leases with the most of what weight measures, largest
// first (five at most).
func (c *Coordinator) topHolders(weight func(*Lease) float64) []RuleHolder {
	leases := []*Lease{}
	for _, x := range c.State.Leases {
		if weight(x) > 0 {
			leases = append(leases, x)
		}
	}
	sort.SliceStable(leases, func(i, j int) bool { return weight(leases[i]) > weight(leases[j]) })
	out := []RuleHolder{}
	for _, x := range leases {
		if len(out) == 5 {
			break
		}
		out = append(out, c.ruleHolder(x))
	}
	return out
}

func (c *Coordinator) coresRule(req *Lease) Rule {
	cores, _ := c.capacity()
	if req.IO {
		return Rule{Rule: "cores", OK: true, Detail: "--io: does not wait for free cores"}
	}
	used, _ := c.usage(c.borrowable(req))
	if req.Shared && !c.guaranteed() {
		if reason := c.shareHold(req, used); reason != "" {
			return Rule{Rule: "cores", OK: false, Detail: reason,
				Holders: c.topHolders(func(x *Lease) float64 { return c.cpuClaim(x) })}
		}
		return Rule{Rule: "cores", OK: true,
			Detail: fmt.Sprintf("shared: %.1f of %s cores busy", used, g(cores))}
	}
	need, limit := c.cpuNeed(req), c.cpuLimit(req)
	detail := fmt.Sprintf("need %s", g(round(need, 2)))
	if need < c.cpuClaim(req) {
		detail += fmt.Sprintf(" (learned from the label; --cores %s)", g(req.Cores))
	}
	detail += fmt.Sprintf(", %.1f of %s cores free", math.Max(cores-used, 0), g(cores))
	if limit > cores {
		detail += fmt.Sprintf(" (up to %s while CPU pressure is low)", g(round(limit, 2)))
	}
	if outside := c.unleased() + c.vmCores(); outside >= 0.05 {
		detail += fmt.Sprintf("; %.1f busy outside leases", outside)
	}
	rule := Rule{Rule: "cores", OK: used+need <= limit+c.eps(), Detail: detail}
	if !rule.OK {
		rule.Holders = c.topHolders(func(x *Lease) float64 { return c.cpuClaim(x) })
	}
	return rule
}

func (c *Coordinator) memoryRule(req *Lease) Rule {
	_, mem := c.capacity()
	_, usedMem := c.usage(c.borrowable(req))
	claim := c.memClaim(req)
	need := c.memNeed(req)
	var claimCredit, needCredit int64
	if req.WSL {
		unleasedWSL := c.unleasedWSLMem()
		claimCredit = min(claim, unleasedWSL)
		needCredit = min(need, unleasedWSL)
	}
	effUsedMem := usedMem - claimCredit
	effClaim := claim - claimCredit
	effNeed := need - needCredit
	reserved := effUsedMem+claim <= mem
	detail := fmt.Sprintf("need %s", human(float64(claim)))
	if need < claim {
		detail = fmt.Sprintf("need %s (learned from the label; --mem %s)", human(float64(need)), human(float64(req.Mem)))
	}
	if claimCredit > 0 {
		detail += fmt.Sprintf(" (%s already held by vmmemWSL)", human(float64(claimCredit)))
	}
	detail += fmt.Sprintf(": %s free by reservation", human(float64(max(mem-effUsedMem, 0))))
	if c.available != nil {
		live := c.liveMemory(req)
		detail += ", " + live.detail(effClaim)
		reserved = reserved && effClaim <= live.room()
	}
	if !req.ExclusiveMemory {
		if room, over, ok := c.memRoomFor(max(0, effClaim-effNeed), nil); ok {
			detail += fmt.Sprintf(", %s by measured use", human(float64(max(min(room, over), 0))))
			reserved = reserved || effNeed <= min(room, over)
		}
	}
	rule := Rule{Rule: "memory", OK: reserved, Detail: detail}
	if !rule.OK {
		rule.Holders = c.topHolders(func(x *Lease) float64 { return float64(c.memClaim(x)) })
	}
	return rule
}

func (c *Coordinator) headroomRule(req *Lease) Rule {
	cores, _ := c.capacity()
	keeper := req
	for _, x := range c.State.Leases {
		if x.Headroom > keeper.Headroom {
			keeper = x
		}
	}
	if keeper.Headroom == 0 {
		return Rule{Rule: "headroom", OK: true, Detail: "no headroom kept"}
	}
	claimed := c.claimed()
	whose := "this request"
	if keeper != req {
		whose = fmt.Sprintf("%s's lease %s (%s)", keeper.Agent, keeper.ID, keeper.Label)
	}
	rule := Rule{Rule: "headroom", OK: claimed+c.cpuClaim(req)+keeper.Headroom <= cores+c.eps(),
		Detail: fmt.Sprintf("%.1f cores unclaimed; %s are kept free for %s", math.Max(cores-claimed, 0), g(keeper.Headroom), whose)}
	if !rule.OK && keeper != req {
		rule.Holders = []RuleHolder{c.ruleHolder(keeper)}
	}
	return rule
}

// lineRule is where req stands in the line and whether it may pass.
func (c *Coordinator) lineRule(req *Lease, queued bool) Rule {
	queue := c.State.Queue
	position := indexOf(queue, req)
	if !queued {
		position = len(queue)
		if req.Priority != "" {
			position = c.priorityIndex()
		}
	}
	if position == 0 {
		detail := "head of the line"
		if queued && req.ProjectedStart != nil {
			detail += ", projected start " + localTime(*req.ProjectedStart, "15:04")
		}
		return Rule{Rule: "line", OK: true, Detail: detail}
	}
	head := queue[0]
	detail := fmt.Sprintf("%d request(s) ahead; head %s (%s, %s)", position, head.ID, head.Agent, head.Label)
	if head.ProjectedStart != nil {
		detail += ", projected start " + localTime(*head.ProjectedStart, "15:04")
	} else {
		detail += ", no projected start"
	}
	ok := false
	verdict := req.BackfillReason
	if !queued {
		ok = c.mayPass(req)
		verdict = req.BackfillReason
	}
	switch {
	case verdict != "":
		detail += "; " + verdict
	case !ok:
		detail += "; waits its turn (it may pass only once it fits now)"
	}
	return Rule{Rule: "line", OK: ok, Detail: detail}
}

func (c *Coordinator) fairShareRule(req *Lease) Rule {
	projects := c.projects()
	mine := c.project(req)
	shares := c.shares(projects)
	held := 0.0
	if p := projects[mine]; p != nil {
		held = p.held
	}
	share := shares[mine]
	if share == 0 {
		share = c.entitled(req, projects)
	}
	detail := fmt.Sprintf("project %s holds %s cores; fair share %s", mine, g(round(held, 2)), g(round(share, 2)))
	if !c.elasticInvolved(req) {
		return Rule{Rule: "fair-share", OK: true, Detail: detail + " (applies only with elastic MIN:MAX leases)"}
	}
	hint := strings.TrimPrefix(c.fixedHint(req), "; ")
	if hint == "" {
		return Rule{Rule: "fair-share", OK: true, Detail: detail}
	}
	return Rule{Rule: "fair-share", Detail: detail + "; " + hint}
}

// explain is the full answer for req (queued: waiting in the line; else a
// check's probe).
func (c *Coordinator) explain(req *Lease, queued bool) reply {
	rules := c.explainRules(req)
	capacityOK := true
	for _, r := range rules {
		capacityOK = capacityOK && r.OK
	}
	rules = append(rules, c.lineRule(req, queued), c.fairShareRule(req))
	blocking := []string{}
	for _, r := range rules {
		if !r.OK {
			blocking = append(blocking, r.Rule)
		}
	}
	out := reply{"rules": rules, "blocking": blocking, "starts_now": len(blocking) == 0}
	var planned Planned
	if queued {
		at := indexOf(c.State.Queue, req)
		planned = c.planLine(c.State.Queue[:at+1])[req]
	} else if len(blocking) == 0 {
		planned = Planned{Start: c.now(), Known: true, Source: "now"}
	} else {
		at := len(c.State.Queue)
		if req.Priority != "" {
			at = c.priorityIndex()
		}
		line := append(append(append([]*Lease{}, c.State.Queue[:at]...), req), c.State.Queue[at:]...)
		planned = c.planLine(line[:at+1])[req]
	}
	for k, v := range expectedFields(planned, c.now()) {
		out[k] = v
	}
	out["suggestions"] = orEmpty(c.suggestions(req, rules, capacityOK))
	return out
}

// suggestions are changes that would let req start now (or sooner).
func (c *Coordinator) suggestions(req *Lease, rules []Rule, capacityOK bool) []string {
	failed := map[string]bool{}
	for _, r := range rules {
		failed[r.Rule] = !r.OK
	}
	out := []string{}
	if failed["memory"] && !req.IO {
		if est, ok := c.memEstimate(req); ok && est.Value > 0 {
			size := int64(est.Value)
			probe := *req
			probe.Mem, probe.Peak = size, 0
			if size < req.Mem && c.memoryRule(&probe).OK {
				out = append(out, fmt.Sprintf("--mem %s (its label's learned estimate: peak %s over %d run(s)) would pass the memory rule now",
					human(est.Value), human(est.Peak), est.Runs))
			}
		}
	}
	if failed["cores"] && req.MaxCores == 0 && !timing(req) && !req.Reserve {
		if n := c.suggestElasticCores(req); n >= 1 {
			out = append(out, fmt.Sprintf("--cores %s:%s would start with %s cores now and may grow (elastic; Linux with systemd)",
				g(n), g(req.Cores), g(n)))
		}
	}
	if !capacityOK || failed["line"] {
		out = append(out, "agent-coord check --hosts H1,H2,local with the same size finds a machine that could start it sooner")
	}
	return out
}

// suggestElasticCores returns the largest integer core count n in
// [1, ceil(req.Cores)-1] that passes coresRule, or 0 if none fits.
// Evaluates the non-small (n > SmallCores) and small (n <= SmallCores, which
// may borrow idle --exclusive-lock leases) regimes in O(1).
func (c *Coordinator) suggestElasticCores(req *Lease) float64 {
	hi := math.Ceil(req.Cores) - 1
	if !(hi >= 1) {
		return 0
	}
	if req.IO {
		return hi
	}
	limit := c.cpuLimit(req)
	eps := c.eps()
	learned, hasLearned := c.learnedCores(req)
	bestFit := func(lo, top, used float64) float64 {
		if top < lo {
			return 0
		}
		fits := func(n float64) bool {
			need := n
			if hasLearned && learned < need {
				need = learned
			}
			return used+need <= limit+eps
		}
		if fits(top) {
			return top
		}
		cand := math.Floor(limit + eps - used)
		if cand > top {
			cand = top
		}
		// Check cand+1, cand, cand-1 to absorb any 1-ULP difference between
		// (limit+eps)-used and used+n <= limit+eps.
		for _, n := range [3]float64{cand + 1, cand, cand - 1} {
			if n >= lo && n <= top && fits(n) {
				return n
			}
		}
		return 0
	}

	smallCap := math.Floor(SmallCores)
	largeLo := math.Max(1, smallCap+1)
	if hi >= largeLo {
		usedLarge, _ := c.usage(nil)
		if n := bestFit(largeLo, hi, usedLarge); n >= 1 {
			return n
		}
	}
	smallHi := math.Min(hi, smallCap)
	if smallHi >= 1 {
		probe := *req
		probe.Cores = smallHi
		usedSmall, _ := c.usage(c.borrowable(&probe))
		if n := bestFit(1, smallHi, usedSmall); n >= 1 {
			return n
		}
	}
	return 0
}

// opWhy explains why a waiting request has not started.
func (c *Coordinator) opWhy(req map[string]any, _ string) reply {
	id := getStr(req, "id", "")
	if x := c.heldLease(id); x != nil {
		return reply{"id": id, "state": "granted", "rules": []Rule{}, "blocking": []string{}, "starts_now": true,
			"suggestions": []string{}}
	}
	for _, x := range c.State.Queue {
		if x.ID == id {
			if x.DiskSlotSize > 0 || x.DiskSlotReq != "" {
				c.reloadDiskPool()
			}
			out := c.explain(x, true)
			out["id"], out["state"], out["agent"], out["label"] = id, "waiting", x.Agent, x.Label
			out["position"] = indexOf(c.State.Queue, x)
			return out
		}
	}
	return errorReply("no lease %s", id)
}

// cmdWhy is agent-coord why ID.
func cmdWhy(a *Args) (int, error) {
	reply, err := request(map[string]any{"op": "why", "id": a.ID})
	if err != nil {
		if strings.Contains(err.Error(), "unknown op") {
			return 0, fail("agent-coord: the service is older than this client and has no why; restart it")
		}
		return 0, err
	}
	if a.JSON {
		data, _ := marshal(reply)
		out("%s", data)
		return 0, nil
	}
	if reply["state"] == "granted" {
		out("%s is running: nothing holds it back", a.ID)
		return 0, nil
	}
	who := fmt.Sprintf("%s (%s: %s)", a.ID, str(reply["agent"]), str(reply["label"]))
	printExplain(who, reply)
	return 0, nil
}

// printExplain prints an explanation (why, check --explain) as text.
func printExplain(who string, reply map[string]any) {
	verdict := "would start now"
	if !truthy(reply["starts_now"]) {
		verdict = "held back by " + strings.Join(strList(reply["blocking"]), ", ")
	}
	out("%s: %s", who, verdict)
	rules, _ := reply["rules"].([]any)
	for _, item := range rules {
		r, _ := item.(map[string]any)
		mark := "ok  "
		if !truthy(r["ok"]) {
			mark = "FAIL"
		}
		out("  %s  %-12s %s", mark, str(r["rule"]), str(r["detail"]))
		holders, _ := r["holders"].([]any)
		for _, h := range holders {
			x, _ := h.(map[string]any)
			line := fmt.Sprintf("          %s (%s: %s) %s cores, %s", str(x["id"]), str(x["agent"]), str(x["label"]),
				gv(x["cores"]), humanV(x["mem"]))
			if until := fv(x["until"]); until > 0 {
				line += ", predicted to end " + localTime(until, "15:04")
			}
			out("%s", line)
		}
	}
	if text := expectedText(reply); text != "" {
		if source := str(reply["expected_source"]); source != "" {
			text += ", from " + source
		}
		out("%s", text)
	}
	if suggestions := strList(reply["suggestions"]); len(suggestions) > 0 {
		out("to start sooner:")
		for _, s := range suggestions {
			out("  %s", s)
		}
	}
}
