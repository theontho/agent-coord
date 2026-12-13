package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// Sessions: opt-in tokens that stop one session acting as another agent
// name by mistake (MCP Agent Mail's "no borrowed names"). The threat is
// two cooperating sessions of one user sharing a name (two agents in one
// worktree), not an attacker: any process of the user can read a token.
//
// `agent-coord session` registers a token for the name and prints it for
// the shell (AGENT_COORD_SESSION); every client request then carries it.
// While a name has a session, the ops that act on what the name owns
// (lock, unlock, release, phase, inbox) refuse another token for it, and
// a token registered for a different name. Requests without a token (older
// clients, shells without the variable) still work, with a warning.
// Registering again rotates the token; when the old one was still in use,
// the name's inbox is told that two sessions share it.

// Session is a name's registered token (its hash) and when it was used.
type Session struct {
	ID       string  `json:"id"`   // public: shown in messages
	Hash     string  `json:"hash"` // SHA-256 of the token
	Since    float64 `json:"since"`
	Used     float64 `json:"used"`
	PID      int     `json:"pid,omitempty"` // owner: the session ends when it exits
	PIDStart string  `json:"pid_start,omitempty"`
}

// SessionActive: a token used this recently belongs to a live session.
const SessionActive = 15 * 60.0

// sessionOps act on what a name owns, so they check its token.
var sessionOps = []string{"lock", "unlock", "release", "phase", "inbox"}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// checkSession says whether the request may act as agent: a refusal, or a
// warning to pass on (either may be "").
func (c *Coordinator) checkSession(agent string, req map[string]any) (refuse, warning string) {
	token := getStr(req, "session", "")
	s := c.State.Sessions[agent]
	if token == "" {
		if s != nil {
			warning = fmt.Sprintf("%s has a session (%s) and this request carries no token "+
				"(an older client, or a shell without AGENT_COORD_SESSION)", agent, s.ID)
		}
		return "", warning
	}
	hash := tokenHash(token)
	if s != nil && s.Hash == hash {
		s.Used = c.now()
		return "", ""
	}
	for _, name := range sortedKeys(c.State.Sessions) {
		if c.State.Sessions[name].Hash == hash {
			return fmt.Sprintf("this session is %s's, not %s's: drop --as (or AGENT_COORD_AS), "+
				"or start a session for %s with agent-coord --as %s session", name, agent, agent, agent), ""
		}
	}
	if s != nil {
		return fmt.Sprintf("%s is now used by another session (%s, since %s): its token replaced yours. "+
			"Give each session a name of its own (--as NAME, or AGENT_COORD_AS), "+
			"or take %s back with agent-coord session", agent, s.ID, localTime(s.Since, "15:04"), agent), ""
	}
	return "", "your session token is no longer registered (its session ended); run agent-coord session again"
}

// opSession registers (or rotates, or with end ends) the caller's session.
func (c *Coordinator) opSession(req map[string]any, agent string) reply {
	if !truthy(req["agent"]) {
		return errorReply("session needs an agent name")
	}
	if c.State.Sessions == nil {
		c.State.Sessions = map[string]*Session{}
	}
	old := c.State.Sessions[agent]
	mine := old != nil && old.Hash == tokenHash(getStr(req, "session", "\x00"))
	if truthy(req["end"]) {
		if !mine {
			return errorReply("no session of yours for %s to end", agent)
		}
		delete(c.State.Sessions, agent)
		return reply{"ended": old.ID}
	}
	now := c.now()
	token := randomHex(16)
	s := &Session{ID: "S" + randomHex(3), Hash: tokenHash(token), Since: now, Used: now}
	if pid, ok := num(req["pid"]); ok && pid > 1 {
		s.PID, s.PIDStart = int(pid), c.pidStart(int(pid))
	}
	out := reply{"session": token, "id": s.ID, "agent": agent}
	if old != nil && !mine && (now-old.Used < SessionActive || (old.PID > 0 && c.holderAlive(old.PID, old.PIDStart))) {
		text := fmt.Sprintf("Two sessions use the name %s: %s (last active %s) and the new %s. %s's token "+
			"no longer works. Give each session a name of its own: --as NAME, or AGENT_COORD_AS.",
			agent, old.ID, localTime(old.Used, "15:04"), s.ID, old.ID)
		c.post("agent-coord", agent, text)
		out["warning"] = text
	}
	c.State.Sessions[agent] = s
	return out
}

// pruneSessions ends sessions whose owner exited or that went unused for
// AgentForget.
func (c *Coordinator) pruneSessions(now float64) bool {
	changed := false
	for name, s := range c.State.Sessions {
		if (s.PID > 0 && !c.holderAlive(s.PID, s.PIDStart)) || now-s.Used > AgentForget {
			delete(c.State.Sessions, name)
			changed = true
		}
	}
	return changed
}

// ownRunRelease says whether a release comes from the lease's own run
// client (by PID): that always ends its lease cleanly, even if its name's
// session changed while it ran.
func (c *Coordinator) ownRunRelease(req map[string]any) bool {
	pid, ok := num(req["pid"])
	id := getStr(req, "id", "")
	for _, x := range append(append([]*Lease{}, c.State.Leases...), c.State.Queue...) {
		if x.ID == id {
			return ok && x.PID > 0 && int(pid) == x.PID
		}
	}
	return false
}
