package main

import (
	"os"
	"strings"
	"testing"
)

func TestSessionTokensGuardANamesOps(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1000)
	first := f.c.Handle(m("op", "session", "agent", "a"))
	tokenA := first["session"].(string)
	if len(tokenA) != 32 || first["warning"] != nil {
		t.Fatalf("session reply %v", first)
	}
	// The right token works; no token works with a warning (older clients).
	assertEq(t, f.c.Handle(lockReq("a", "gpu", "session", tokenA))["locked"], any("gpu"))
	noToken := f.c.Handle(m("op", "inbox", "agent", "a"))
	if !strings.Contains(str(noToken["warning"]), "carries no token") {
		t.Fatalf("no-token inbox: %v", noToken)
	}
	// A second session takes the name over while the first is active: the
	// name's inbox is told, and the first token stops working.
	f.clock.advance(60)
	second := f.c.Handle(m("op", "session", "agent", "a"))
	tokenB := second["session"].(string)
	if !strings.Contains(str(second["warning"]), "Two sessions use the name a") {
		t.Fatalf("rotation reply %v", second)
	}
	refused := f.c.Handle(m("op", "unlock", "agent", "a", "name", "gpu", "session", tokenA))
	if !strings.Contains(errText(refused), "a is now used by another session") {
		t.Fatalf("old token: %v", refused)
	}
	assertError(t, f.c.Handle(m("op", "inbox", "agent", "a", "session", tokenA)))
	inbox := f.c.Handle(m("op", "inbox", "agent", "a", "session", tokenB))["messages"].([]*Message)
	if len(inbox) != 1 || !strings.Contains(inbox[0].Text, "--as NAME") {
		t.Fatalf("inbox %v", inbox)
	}
	assertEq(t, f.c.Handle(m("op", "unlock", "agent", "a", "name", "gpu", "session", tokenB))["unlocked"], any("gpu"))
	// A token cannot act as another name...
	f.c.Handle(m("op", "session", "agent", "b"))
	asB := f.c.Handle(lockReq("b", "vm", "session", tokenB))
	if !strings.Contains(errText(asB), "this session is a's, not b's") {
		t.Fatalf("borrowed name: %v", asB)
	}
	// ...but ops that act on nothing the name owns are not checked.
	assertEq(t, f.c.Handle(m("op", "send", "agent", "b", "to", "a", "text", "hi", "session", tokenB))["error"], any(nil))
	// Rotating your own token tells nobody; ending it frees the name.
	own := f.c.Handle(m("op", "session", "agent", "a", "session", tokenB))
	assertEq(t, own["warning"], any(nil))
	tokenC := own["session"].(string)
	assertError(t, f.c.Handle(m("op", "session", "agent", "a", "end", true, "session", tokenB)))
	assertEq(t, f.c.Handle(m("op", "session", "agent", "a", "end", true, "session", tokenC))["error"], any(nil))
	gone := f.c.Handle(m("op", "inbox", "agent", "a", "session", tokenC))
	if !strings.Contains(str(gone["warning"]), "no longer registered") {
		t.Fatalf("ended token: %v", gone)
	}
}

// A run client always releases its own lease, even after its name's
// session was taken over; anyone else with the stale token is refused.
func TestRunReleasesItsLeaseAfterRotation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	old := f.c.Handle(m("op", "session", "agent", "a"))["session"].(string)
	r := f.ask(1, m("session", old))
	f.c.Handle(m("op", "session", "agent", "a"))
	assertError(t, f.release(r, m("agent", "a", "session", old)))
	assertEq(t, f.release(r, m("agent", "a", "session", old, "pid", float64(os.Getpid())))["released"], any(true))
}

func TestSessionEndsWithItsOwnerAndOldIdleTokenRotatesQuietly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.freeze(1000)
	f.c.Handle(m("op", "session", "agent", "a", "pid", float64(deadPID(t))))
	f.status()
	if _, ok := f.c.State.Sessions["a"]; ok {
		t.Fatal("session of an exited owner kept")
	}
	f.c.Handle(m("op", "session", "agent", "a"))
	f.clock.advance(SessionActive + 1)
	assertEq(t, f.c.Handle(m("op", "session", "agent", "a"))["warning"], any(nil))
}

func TestPhaseChecksSessionAndOwner(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := f.ask(1)
	token := f.c.Handle(m("op", "session", "agent", "a"))["session"].(string)
	assertError(t, f.c.Handle(m("op", "phase", "agent", "b", "id", r["id"], "name", "gpu")))
	assertError(t, f.c.Handle(m("op", "phase", "agent", "a", "id", r["id"], "name", "gpu", "session", "wrong")))
	assertEq(t, f.c.Handle(m("op", "phase", "agent", "a", "id", r["id"], "name", "gpu", "session", token))["locked"], any("gpu"))
}
