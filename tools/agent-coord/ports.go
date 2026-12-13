package main

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Port blocks (#10): contiguous TCP port ranges from a configured pool, so
// agents in different worktrees stop fighting over localhost:3000.
//
//   - agent-coord ports [--count N] gives the calling agent (its worktree) a
//     sticky block: the same one back while it holds it, until ports
//     --release or the agent is forgotten (AgentForget unseen).
//   - run --ports N gives the lease a block of its own, freed when the lease
//     ends; the command sees AGENT_COORD_PORT_BASE, AGENT_COORD_PORTS (and
//     PORT when N is 1).
//
// Blocks live in state.json (State.Ports), so they survive restarts. A block
// starts at a multiple of the block size from the pool's start, never
// overlaps another, and skips ports something already listens on (a bind
// test on 127.0.0.1 and 0.0.0.0, and ::1 and :: where IPv6 works).

// Pool defaults ([ports] range = "20000-29999", block = 20).
const (
	DefaultPortLow   = 20000
	DefaultPortHigh  = 29999
	DefaultPortBlock = 20
)

// PortBlock is a held block of ports.
type PortBlock struct {
	Base  int     `json:"base"`
	Count int     `json:"count"`
	Agent string  `json:"agent"`
	Lease string  `json:"lease,omitempty"` // a run --ports lease's; "" for a sticky block
	Cwd   string  `json:"cwd,omitempty"`
	Since float64 `json:"since"`
}

// PortConfig is the pool: ports Low..High, handed out Block at a time.
type PortConfig struct {
	Low, High, Block int
}

func (p PortConfig) orDefault() PortConfig {
	if p.Low == 0 {
		return PortConfig{DefaultPortLow, DefaultPortHigh, DefaultPortBlock}
	}
	return p
}

// loadPortsConfig reads the [ports] table into config.Ports, keeping the
// defaults (and listing an error) for anything wrong.
func loadPortsConfig(config *ElasticConfig, path string, raw any) {
	bad := func(format string, args ...any) {
		config.Errors = append(config.Errors, fmt.Sprintf("%s: ports: "+format+"; using the default pool %d-%d, block %d",
			append(append([]any{path}, args...), DefaultPortLow, DefaultPortHigh, DefaultPortBlock)...))
	}
	table, ok := raw.(map[string]any)
	if !ok {
		bad("must be a table ([ports])")
		return
	}
	p := PortConfig{DefaultPortLow, DefaultPortHigh, DefaultPortBlock}
	for _, key := range sortedKeys(table) {
		switch key {
		case "range":
			text, _ := table[key].(string)
			low, high, ok := parsePortRange(text)
			if !ok {
				bad("range = %s is not \"LOW-HIGH\" within 1024-65535", configRepr(table[key]))
				return
			}
			p.Low, p.High = low, high
		case "block":
			n, ok := configNumber(table[key], configSetting{low: 1, high: 1000})
			if !ok || n != float64(int(n)) {
				bad("block = %s is not a whole number from 1 to 1000", configRepr(table[key]))
				return
			}
			p.Block = int(n)
		default:
			bad("unknown setting %s", key)
			return
		}
	}
	if p.Block > p.High-p.Low+1 {
		bad("block %d is larger than the range", p.Block)
		return
	}
	config.Ports = p
}

func parsePortRange(text string) (int, int, bool) {
	lowText, highText, found := strings.Cut(strings.TrimSpace(text), "-")
	low, err1 := strconv.Atoi(strings.TrimSpace(lowText))
	high, err2 := strconv.Atoi(strings.TrimSpace(highText))
	if !found || err1 != nil || err2 != nil || low < 1024 || high > 65535 || high < low {
		return 0, 0, false
	}
	return low, high, true
}

// portFreeFn is portFree, replaceable in tests.
var portFreeFn = portFree

var ipv6Works = sync.OnceValue(func() bool {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return false
	}
	l.Close()
	return true
})

// portFree reports whether nothing listens on TCP port (a bind test).
func portFree(port int) bool {
	try := func(network, host string) bool {
		l, err := net.Listen(network, net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return false
		}
		l.Close()
		return true
	}
	if !try("tcp4", "127.0.0.1") || !try("tcp4", "0.0.0.0") {
		return false
	}
	return !ipv6Works() || (try("tcp6", "::1") && try("tcp6", "::"))
}

// sweepPorts drops lease blocks whose lease is gone (a request refused
// after its block was set aside, or state from before a crash).
func (c *Coordinator) sweepPorts() bool {
	if len(c.State.Ports) == 0 {
		return false
	}
	live := map[string]bool{}
	for _, x := range append(append([]*Lease{}, c.State.Leases...), c.State.Queue...) {
		live[x.ID] = true
	}
	kept := c.State.Ports[:0:0]
	for _, b := range c.State.Ports {
		if b != nil && b.Count > 0 && (b.Lease == "" || live[b.Lease]) {
			kept = append(kept, b)
		}
	}
	changed := len(kept) != len(c.State.Ports)
	c.State.Ports = kept
	return changed
}

// findPorts is the first free block of count ports, or an error.
func (c *Coordinator) findPorts(count int) (int, string) {
	c.sweepPorts()
	pool := c.config.Ports.orDefault()
	if count < 1 || count > pool.High-pool.Low+1 {
		return 0, fmt.Sprintf("ports: ask for 1 to %d ports", pool.High-pool.Low+1)
	}
	held := append([]*PortBlock{}, c.State.Ports...)
	sort.Slice(held, func(i, j int) bool { return held[i].Base < held[j].Base })
	inUse := 0
	for base := pool.Low; base+count-1 <= pool.High; base += pool.Block {
		overlaps := false
		for _, b := range held {
			if base < b.Base+b.Count && b.Base < base+count {
				overlaps = true
				break
			}
		}
		if overlaps {
			continue
		}
		free := true
		for p := base; p < base+count; p++ {
			if !portFreeFn(p) {
				free, inUse = false, inUse+1
				break
			}
		}
		if free {
			return base, ""
		}
	}
	return 0, fmt.Sprintf("ports: no free block of %d in %d-%d (%d held, %d skipped as in use); "+
		"release some (agent-coord ports --release) or widen [ports] range", count, pool.Low, pool.High,
		len(held), inUse)
}

// leasePorts is a lease's block, if it has one.
func (c *Coordinator) leasePorts(id string) *PortBlock {
	for _, b := range c.State.Ports {
		if b.Lease == id {
			return b
		}
	}
	return nil
}

// stickyPorts is an agent's sticky block, if it has one.
func (c *Coordinator) stickyPorts(agent string) *PortBlock {
	for _, b := range c.State.Ports {
		if b.Lease == "" && b.Agent == agent {
			return b
		}
	}
	return nil
}

func (c *Coordinator) dropPorts(drop func(*PortBlock) bool) []*PortBlock {
	var gone []*PortBlock
	kept := c.State.Ports[:0:0]
	for _, b := range c.State.Ports {
		if drop(b) {
			gone = append(gone, b)
		} else {
			kept = append(kept, b)
		}
	}
	c.State.Ports = kept
	return gone
}

// releaseLeasePorts frees a lease's block when the lease ends.
func (c *Coordinator) releaseLeasePorts(id string) {
	c.dropPorts(func(b *PortBlock) bool { return b.Lease == id })
}

// forgetPorts frees the sticky blocks of forgotten agents.
func (c *Coordinator) forgetPorts() bool {
	gone := c.dropPorts(func(b *PortBlock) bool {
		_, known := c.State.Agents[b.Agent]
		return b.Lease == "" && !known
	})
	return len(gone) > 0
}

// portsWanted is a request's "ports" count (0: none).
func portsWanted(req map[string]any) (int, string) {
	v, ok := req["ports"]
	if !ok || v == nil {
		return 0, ""
	}
	n, isNum := num(v)
	if !isInt(v) || !isNum || n < 0 || n > 65535 {
		return 0, "ports must be a whole number of ports"
	}
	return int(n), ""
}

func portsReply(b *PortBlock) reply {
	return reply{"base": b.Base, "count": b.Count, "agent": b.Agent, "since": b.Since, "sticky": b.Lease == ""}
}

// opPorts gives the agent its sticky block (count: its size, 0 for the
// configured block; a different size replaces it), frees it (release), or
// lists every block (list).
func (c *Coordinator) opPorts(req map[string]any, agent string) reply {
	if truthy(req["list"]) {
		c.sweepPorts()
		return reply{"ports": append([]*PortBlock{}, c.State.Ports...)}
	}
	if truthy(req["release"]) {
		gone := c.dropPorts(func(b *PortBlock) bool { return b.Lease == "" && b.Agent == agent })
		return reply{"released": gone}
	}
	count, bad := portsWanted(map[string]any{"ports": req["count"]})
	if bad != "" {
		return errorReply("%s", strings.Replace(bad, "ports must", "count must", 1))
	}
	if count == 0 {
		count = c.config.Ports.orDefault().Block
	}
	cwd := getStr(req, "cwd", "")
	if b := c.stickyPorts(agent); b != nil {
		if !truthy(req["count"]) || b.Count == count {
			if cwd != "" {
				b.Cwd = cwd
			}
			return portsReply(b)
		}
		c.dropPorts(func(x *PortBlock) bool { return x == b })
	}
	base, err := c.findPorts(count)
	if err != "" {
		return errorReply("%s", err)
	}
	b := &PortBlock{Base: base, Count: count, Agent: agent, Cwd: cwd, Since: round(c.now(), 1)}
	c.State.Ports = append(c.State.Ports, b)
	return portsReply(b)
}

// ---------------------------------------------------------------- client

// cmdPorts is agent-coord ports.
func cmdPorts(a *Args) error {
	req := map[string]any{"op": "ports", "agent": a.Agent, "cwd": cwd()}
	switch {
	case a.ListPorts:
		req["list"] = true
	case a.ReleasePorts:
		req["release"] = true
	case a.Count > 0:
		req["count"] = a.Count
	}
	r, err := request(req)
	if err != nil {
		if strings.Contains(err.Error(), "unknown op") {
			return fail("agent-coord: the service is too old for ports; update it (skill-dump update) and restart it")
		}
		return err
	}
	if a.JSON {
		out("%s", marshalIndent(r))
		return nil
	}
	switch {
	case a.ListPorts:
		blocks, _ := r["ports"].([]any)
		for _, item := range blocks {
			out("%s", portsLine(item))
		}
	case a.ReleasePorts:
		blocks, _ := r["released"].([]any)
		for _, item := range blocks {
			b, _ := item.(map[string]any)
			out("released %s-%s", gv(b["base"]), gv(fv(b["base"])+fv(b["count"])-1))
		}
	default:
		out("%s", gv(r["base"]))
	}
	return nil
}

// portsLine is one block for status and ports --list.
func portsLine(item any) string {
	b, _ := item.(map[string]any)
	holder := "sticky"
	if lease := str(b["lease"]); lease != "" {
		holder = "lease " + lease
	}
	return fmt.Sprintf("  ports  %-22s %s (%s)", gv(b["base"])+"-"+gv(fv(b["base"])+fv(b["count"])-1), str(b["agent"]), holder)
}

// leasePortsEnv exports the lease's block (run --ports N).
func leasePortsEnv(env []string, a *Args, leaseID string, granted map[string]any) []string {
	if a.Ports <= 0 {
		return env
	}
	base, ok := num(granted["port_base"])
	count, _ := num(granted["ports"])
	if !ok || base <= 0 || count <= 0 {
		errln("agent-coord: %s: the service assigned no ports (too old for --ports? update it)", leaseID)
		return env
	}
	env = setEnv(env, "AGENT_COORD_PORT_BASE", g(base))
	env = setEnv(env, "AGENT_COORD_PORTS", g(count))
	if count == 1 {
		env = setEnv(env, "PORT", g(base))
	}
	errln("agent-coord: %s ports %s-%s", leaseID, g(base), g(base+count-1))
	return env
}

func parsePortCount(v string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 || n > 10000 {
		return 0, fmt.Errorf("invalid port count: '%s' (1 to 10000)", v)
	}
	return n, nil
}
