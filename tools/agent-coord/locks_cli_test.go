package main

import (
	"strings"
	"testing"
)

func TestRunExportsLockGenerationsAndReleasesAsItself(t *testing.T) {
	_, calls, env, _, _ := runCLIReply(t, map[string]any{"id": "L1", "state": "granted",
		"lock_gens": map[string]any{"vm": 7.0, "gpu": 42.0}}, "--lock", "gpu", "--lock", "vm")
	assertEq(t, getEnv(env, "AGENT_COORD_LOCK_GEN"), "gpu:42,vm:7")
	last := calls[len(calls)-1]
	if last["op"] != "release" || last["agent"] != "a" || last["pid"] != getpid() {
		t.Fatalf("release: %v", last)
	}
}

// runCLIReply is runCLI with the acquire reply given.
func runCLIReply(t *testing.T, granted map[string]any, flags ...string) (int, []map[string]any, []string, int, string) {
	t.Helper()
	setConst(t, &RuntimeDir, t.TempDir())
	calls := fakeCall(t, func(req map[string]any) map[string]any {
		if req["op"] == "acquire" {
			return granted
		}
		return map[string]any{}
	})
	var env []string
	oldSpawn, oldCores := spawnFn, noCoreDumpsFn
	spawnFn = func(cmd []string, cores float64, mem int64, e []string, _ SpawnOptions) (child, func(), error) {
		env = e
		return fakeChild{0}, nil, nil
	}
	noCoreDumpsFn = func() {}
	t.Cleanup(func() { spawnFn, noCoreDumpsFn = oldSpawn, oldCores })
	captureOutput(t)
	code := run(append(append([]string{"--as", "a", "run", "--cores=1", "--mem=1G", "--label=x"}, flags...), "--", "true"))
	return code, *calls, env, 0, ""
}

func TestLockCLI(t *testing.T) {
	calls := fakeCall(t, func(req map[string]any) map[string]any {
		if req["extend"] == true {
			return map[string]any{"locked": "gpu", "gen": 3.0, "extended": true}
		}
		return map[string]any{"locked": "gpu", "gen": 3.0, "unlocked": "gpu"}
	})
	o, _ := captureOutput(t)
	assertEq(t, run([]string{"--as", "a", "lock", "gpu", "--reason", "r"}), 0)
	assertEq(t, strings.TrimSpace(o.String()), "gpu generation 3")
	assertEq(t, run([]string{"--as", "a", "lock", "gpu", "--extend", "--ttl", "1h", "--gen", "3"}), 0)
	ext := (*calls)[1]
	if ext["extend"] != true || ext["gen"] != 3 || ext["ttl"] != 3600.0 {
		t.Fatalf("extend: %v", ext)
	}
	assertEq(t, run([]string{"--as", "a", "unlock", "gpu", "--gen", "3"}), 0)
	assertEq(t, (*calls)[2]["gen"], any(3))
	assertEq(t, run([]string{"--as", "a", "release", "L4", "--force"}), 0)
	if r := (*calls)[3]; r["agent"] != "a" || r["force"] != true {
		t.Fatalf("release: %v", r)
	}
	// Usage errors: extend needs --ttl (not --reason); --gen only with --extend.
	assertEq(t, run([]string{"lock", "gpu", "--extend"}), 2)
	assertEq(t, run([]string{"lock", "gpu", "--reason", "r", "--gen", "2"}), 2)
	assertEq(t, run([]string{"lock", "gpu"}), 2)
	assertEq(t, len(*calls), 4)
	// A service from before --extend answers a plain lock.
	fakeCall(t, func(map[string]any) map[string]any { return map[string]any{"locked": "gpu"} })
	assertEq(t, run([]string{"--as", "a", "lock", "gpu", "--extend", "--ttl", "1h"}), 1)
}

func TestSessionCLI(t *testing.T) {
	calls := fakeCall(t, func(req map[string]any) map[string]any {
		return map[string]any{"session": "abc", "id": "S1", "agent": "rev'1"}
	})
	o, _ := captureOutput(t)
	assertEq(t, run([]string{"--as", "rev'1", "session", "--pid", "42"}), 0)
	assertEq(t, o.String(), "export AGENT_COORD_AS='rev'\\''1'\nexport AGENT_COORD_SESSION='abc'\n")
	assertEq(t, (*calls)[0]["pid"], any(42))
	t.Setenv("AGENT_COORD_SESSION", "tok")
	assertEq(t, withSession(map[string]any{"op": "inbox"})["session"], any("tok"))
	assertEq(t, withSession(map[string]any{"op": "x", "session": "mine"})["session"], any("mine"))
}
