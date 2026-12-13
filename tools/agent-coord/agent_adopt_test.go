package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	tmuxScope   = "/user.slice/user-1000.slice/user@1000.service/app.slice/tmux-spawn-1.scope"
	agentsSlice = "/user.slice/user-1000.slice/user@1000.service/agents.slice/"
	leaseScope  = "/user.slice/user-1000.slice/user@1000.service/leases.slice/leases-x.slice/agent-coord-L1-302.scope"
)

// fakeProc is a fake /proc: tmux -> bash (session leader) -> claude, whose
// tree holds a worker with a child, a lease scope and the hook's shell,
// which runs this command (pid 401).
type fakeProc struct {
	root, bin, log string
	register       *[]string
}

func (f *fakeProc) add(pid, ppid, sid int, comm, group string) {
	dir := filepath.Join(f.root, strconv.Itoa(pid))
	_ = os.MkdirAll(dir, 0o755)
	stat := strconv.Itoa(pid) + " (" + comm + ") S " + strconv.Itoa(ppid) + " " + strconv.Itoa(sid) + " " + strconv.Itoa(sid) + " 34816 0 0\n"
	_ = os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::"+group+"\n"), 0o644)
}

func (f *fakeProc) cgroup(pid int) string { return procCgroupPath(pid) }

// newFakeProc sets up the fake /proc, cgroup v2, a user bus and a fake
// busctl (or gdbus) that logs its arguments and, like systemd, moves the
// PIDs it is given into the scope. It fails when the arguments contain
// refuse.
func newFakeProc(t *testing.T, tool, refuse string) *fakeProc {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	useGOOS(t, "linux")
	dir := t.TempDir()
	f := &fakeProc{root: filepath.Join(dir, "proc"), bin: filepath.Join(dir, "bin"), log: filepath.Join(dir, "bus.log")}
	f.add(1, 0, 1, "systemd", "/init.scope")
	f.add(100, 1, 100, "tmux: server", tmuxScope)
	f.add(200, 100, 200, "bash", tmuxScope)
	f.add(300, 200, 200, "claude", tmuxScope)
	f.add(301, 300, 200, "node", tmuxScope)
	f.add(303, 301, 200, "rg", tmuxScope)
	f.add(302, 300, 200, "make", leaseScope)
	f.add(400, 300, 200, "sh", tmuxScope)
	f.add(401, 400, 200, "agent-coord", tmuxScope)
	cg := filepath.Join(dir, "cgroup")
	_ = os.MkdirAll(cg, 0o755)
	_ = os.WriteFile(filepath.Join(cg, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644)
	runDir := filepath.Join(dir, "run")
	_ = os.MkdirAll(runDir, 0o755)
	_ = os.WriteFile(filepath.Join(runDir, "bus"), nil, 0o600)
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	_ = os.MkdirAll(f.bin, 0o755)
	script := "#!/bin/sh\necho \"$*\" >>'" + f.log + "'\n"
	if refuse != "" {
		script += "case \"$*\" in *" + refuse + "*) echo 'Call failed: refused " + refuse + "' >&2; exit 1;; esac\n"
	}
	if tool == "busctl" {
		// busctl --user --quiet call DEST PATH IFACE METHOD SIG UNIT ...
		script += "shift 8; unit=$1\nwhile [ \"$1\" != PIDs ]; do shift; done\nshift 3\n" +
			"for p in \"$@\"; do [ \"$p\" = 0 ] && break; echo \"0::" + agentsSlice + "$unit\" >'" + f.root + "'/$p/cgroup; done\n"
	} else {
		// gdbus call ... --method M UNIT fail PROPS AUX
		script += "while [ \"$1\" != --method ]; do shift; done\nunit=$3\n" +
			"pids=$(echo \"$5\" | sed -n 's/.*<@au \\[\\([0-9, ]*\\)\\]>.*/\\1/p' | tr -d ,)\n" +
			"for p in $pids; do echo \"0::" + agentsSlice + "$unit\" >'" + f.root + "'/$p/cgroup; done\n"
	}
	_ = os.WriteFile(filepath.Join(f.bin, tool), []byte(script), 0o755)
	oldRoot, oldCg, oldRun, oldLook, oldSettle, oldReg, oldPid :=
		agentProcRoot, CgroupRoot, RuntimeDir, agentLookPath, agentSettle, agentRegister, getpid
	agentProcRoot, CgroupRoot, RuntimeDir = f.root, cg, filepath.Join(dir, "ac")
	agentSettle = 200 * time.Millisecond
	getpid = func() int { return 401 }
	agentLookPath = func(name string) (string, error) {
		path := filepath.Join(f.bin, name)
		if _, err := os.Stat(path); err != nil {
			return "", errors.New("not found")
		}
		return path, nil
	}
	f.register = &[]string{}
	agentRegister = func(as, cli string, pid int) {
		*f.register = append(*f.register, as+" "+cli+" "+strconv.Itoa(pid))
	}
	t.Setenv("AGENT_COORD_AS", "wt")
	t.Cleanup(func() {
		agentProcRoot, CgroupRoot, RuntimeDir, agentLookPath, agentSettle, agentRegister, getpid =
			oldRoot, oldCg, oldRun, oldLook, oldSettle, oldReg, oldPid
	})
	return f
}

func runAdopt(t *testing.T, argv ...string) (code int, o, e string) {
	t.Helper()
	var ob, eb bytes.Buffer
	oldOut, oldErr := stdout, stderr
	stdout, stderr = &ob, &eb
	defer func() { stdout, stderr = oldOut, oldErr }()
	return cmdAgent(argv), ob.String(), eb.String()
}

func (f *fakeProc) calls() []string {
	data, _ := os.ReadFile(f.log)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestAdoptArgs(t *testing.T) {
	for _, c := range []struct {
		argv []string
		want bool
	}{
		{[]string{"--adopt"}, true},
		{[]string{"--name", "x", "--status"}, true},
		{[]string{"--pid", "4", "--adopt", "--quiet"}, true},
		{[]string{"--", "--adopt"}, false},
		{[]string{"claude", "--status"}, false},
		{[]string{"--name", "--adopt", "--", "x"}, false},
	} {
		if got := isAdoptCall(c.argv); got != c.want {
			t.Errorf("isAdoptCall(%q) = %v", c.argv, got)
		}
	}
	a, err := parseAdoptArgs([]string{"--adopt", "--pid=7", "--name", "Pi", "-q", "--strict", "--as", "me"})
	if err != nil || !reflect.DeepEqual(a, adoptArgs{adopt: true, quiet: true, strict: true, pid: 7, name: "Pi", as: "me"}) {
		t.Errorf("parse: %+v %v", a, err)
	}
	for _, bad := range [][]string{{"--adopt", "--status"}, {"--adopt", "--pid", "x"}, {"--adopt", "--json"},
		{"--status", "--bogus"}, {"--adopt", "--pid"}} {
		if code, _, e := runAdopt(t, bad...); code != 2 || !strings.Contains(e, "error:") {
			t.Errorf("%q: exit %d, %q", bad, code, e)
		}
	}
	if code, o, _ := runAdopt(t, "--adopt", "--help"); code != 0 || !strings.Contains(o, "--strict") {
		t.Errorf("help: %d %q", code, o)
	}
}

func TestAdoptChoosesAgentAndMovesItsTree(t *testing.T) {
	f := newFakeProc(t, "busctl", "")
	code, o, e := runAdopt(t, "--status")
	if code != 1 || !strings.Contains(o, "claude (pid 300) runs outside agents.slice") {
		t.Fatalf("status before: %d %q %q", code, o, e)
	}
	code, o, e = runAdopt(t, "--adopt")
	if code != 0 || e != "" || !strings.Contains(o, "moved claude (pid 300) into "+agentsSlice+"agent-claude-300.scope") {
		t.Fatalf("adopt: %d %q %q", code, o, e)
	}
	want := "--user --quiet call org.freedesktop.systemd1 /org/freedesktop/systemd1 org.freedesktop.systemd1.Manager " +
		"StartTransientUnit ssa(sv)a(sa(sv)) agent-claude-300.scope fail 5 Description s claude (adopted by agent-coord) " +
		"Slice s agents.slice CollectMode s inactive-or-failed ManagedOOMPreference s avoid PIDs au 5 300 301 303 400 401 0"
	if calls := f.calls(); !reflect.DeepEqual(calls, []string{want}) {
		t.Errorf("busctl calls %q,\nwant %q", calls, want)
	}
	for _, pid := range []int{300, 301, 303, 400, 401} {
		if g := f.cgroup(pid); g != agentsSlice+"agent-claude-300.scope" {
			t.Errorf("pid %d in %s", pid, g)
		}
	}
	if g := f.cgroup(302); g != leaseScope {
		t.Errorf("lease child moved to %s", g)
	}
	if g := f.cgroup(100); g != tmuxScope {
		t.Errorf("tmux moved to %s", g)
	}
	// Idempotent: the second call moves nothing.
	code, o, _ = runAdopt(t, "--adopt")
	if code != 0 || !strings.Contains(o, "already runs in "+agentsSlice) || len(f.calls()) != 1 {
		t.Errorf("second adopt: %d %q, calls %q", code, o, f.calls())
	}
	code, o, _ = runAdopt(t, "--status", "--json")
	var st map[string]any
	if code != 0 || json.Unmarshal([]byte(o), &st) != nil || st["in_slice"] != true || st["pid"] != 300.0 || st["name"] != "claude" {
		t.Errorf("status after: %d %q", code, o)
	}
	if !reflect.DeepEqual(*f.register, []string{"wt claude 300", "wt claude 300"}) {
		t.Errorf("registered %q", *f.register)
	}
}

func TestAdoptQuietPidAndName(t *testing.T) {
	f := newFakeProc(t, "busctl", "")
	code, o, e := runAdopt(t, "--adopt", "--pid", "301", "--name", "Gemini CLI", "--quiet", "--as", "me")
	if code != 0 || o != "" || e != "" {
		t.Fatalf("adopt: %d %q %q", code, o, e)
	}
	if g := f.cgroup(303); g != agentsSlice+"agent-gemini-cli-301.scope" {
		t.Errorf("child in %s", g)
	}
	if g := f.cgroup(300); g != tmuxScope {
		t.Errorf("parent moved to %s", g)
	}
	if !reflect.DeepEqual(*f.register, []string{"me Gemini CLI 301"}) {
		t.Errorf("registered %q", *f.register)
	}
}

func TestAdoptOldSystemdAndGdbus(t *testing.T) {
	f := newFakeProc(t, "gdbus", "ManagedOOMPreference")
	code, o, e := runAdopt(t, "--adopt", "--name", "it's")
	if code != 0 || !strings.Contains(o, "moved it's (pid 300) into "+agentsSlice+"agent-it-s-300.scope") {
		t.Fatalf("adopt: %d %q %q", code, o, e)
	}
	calls := f.calls()
	if len(calls) != 2 || !strings.Contains(calls[0], "ManagedOOMPreference") || strings.Contains(calls[1], "ManagedOOMPreference") {
		t.Fatalf("calls %q", calls)
	}
	want := "call --session --dest org.freedesktop.systemd1 --object-path /org/freedesktop/systemd1 --method " +
		"org.freedesktop.systemd1.Manager.StartTransientUnit agent-it-s-300.scope fail [('Description', <'it\\'s (adopted by agent-coord)'>), " +
		"('Slice', <'agents.slice'>), ('CollectMode', <'inactive-or-failed'>), ('PIDs', <@au [300, 301, 303, 400, 401]>)] @a(sa(sv)) []"
	if calls[1] != want {
		t.Errorf("gdbus call %q,\nwant %q", calls[1], want)
	}
	if !strings.HasPrefix(os.Getenv("DBUS_SESSION_BUS_ADDRESS"), "unix:path=") {
		t.Errorf("DBUS_SESSION_BUS_ADDRESS %q", os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	}
}

func TestAdoptFailuresExitZero(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		newFakeProc(t, "busctl", "StartTransientUnit")
		code, o, e := runAdopt(t, "--adopt")
		if code != 0 || !strings.Contains(e, "Call failed: refused") || strings.Count(e, "\n") != 1 || strings.Contains(o, "moved") {
			t.Errorf("%d %q %q", code, o, e)
		}
		if code, _, _ = runAdopt(t, "--adopt", "--strict"); code != 1 {
			t.Errorf("--strict: exit %d", code)
		}
		// --quiet: each reason once.
		_, _, e1 := runAdopt(t, "--adopt", "--quiet")
		_, _, e2 := runAdopt(t, "--adopt", "--quiet")
		if !strings.Contains(e1, "refused") || e2 != "" {
			t.Errorf("quiet: %q then %q", e1, e2)
		}
	})
	t.Run("not moved", func(t *testing.T) {
		f := newFakeProc(t, "busctl", "")
		_ = os.WriteFile(filepath.Join(f.bin, "busctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
		code, _, e := runAdopt(t, "--adopt")
		if code != 0 || !strings.Contains(e, "is still in "+tmuxScope) {
			t.Errorf("%d %q", code, e)
		}
	})
	t.Run("no bus tool", func(t *testing.T) {
		f := newFakeProc(t, "busctl", "")
		_ = os.Remove(filepath.Join(f.bin, "busctl"))
		if code, _, e := runAdopt(t, "--adopt"); code != 0 || !strings.Contains(e, "neither busctl nor gdbus") {
			t.Errorf("%d %q", code, e)
		}
	})
	t.Run("no user manager", func(t *testing.T) {
		newFakeProc(t, "busctl", "")
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		if code, _, e := runAdopt(t, "--adopt"); code != 0 || !strings.Contains(e, "no systemd user manager") {
			t.Errorf("%d %q", code, e)
		}
	})
	t.Run("no agent among ancestors", func(t *testing.T) {
		f := newFakeProc(t, "busctl", "")
		f.add(500, 200, 200, "zsh", tmuxScope) // a shell in the pane, no agent
		f.add(501, 500, 200, "env", tmuxScope)
		f.add(401, 501, 200, "agent-coord", tmuxScope)
		code, _, e := runAdopt(t, "--adopt")
		if code != 0 || !strings.Contains(e, "reached bash, pid 200, which leads its session") {
			t.Errorf("%d %q", code, e)
		}
		if code, _, _ = runAdopt(t, "--status"); code != 1 {
			t.Errorf("status: exit %d", code)
		}
		f.add(200, 100, 100, "bash", tmuxScope) // not a session leader: up to tmux
		if _, _, e = runAdopt(t, "--adopt"); !strings.Contains(e, "reached tmux: server") {
			t.Errorf("%q", e)
		}
		if _, _, e = runAdopt(t, "--adopt", "--pid", "999"); !strings.Contains(e, "no process 999") {
			t.Errorf("%q", e)
		}
	})
	t.Run("init scope", func(t *testing.T) {
		f := newFakeProc(t, "busctl", "")
		if code, _, e := runAdopt(t, "--adopt", "--pid", "1"); code != 0 || !strings.Contains(e, "not moved") || len(f.calls()) != 1 || f.calls()[0] != "" {
			t.Errorf("%d %q %q", code, e, f.calls())
		}
	})
}

func TestAdoptLeaseScopeIsPlaced(t *testing.T) {
	f := newFakeProc(t, "busctl", "")
	if code, o, _ := runAdopt(t, "--adopt", "--pid", "302"); code != 0 || !strings.Contains(o, "already runs in "+leaseScope) {
		t.Errorf("%d %q", code, o)
	}
	if code, _, _ := runAdopt(t, "--status", "--pid", "302"); code != 0 {
		t.Errorf("status: exit %d", code)
	}
	if _, err := os.Stat(f.log); err == nil {
		t.Errorf("busctl was called")
	}
}

func TestAdoptElsewhere(t *testing.T) {
	for _, osName := range []string{"darwin", "windows"} {
		t.Run(osName, func(t *testing.T) {
			useGOOS(t, osName)
			oldRuntime := RuntimeDir
			RuntimeDir = t.TempDir()
			t.Cleanup(func() { RuntimeDir = oldRuntime })
			if code, _, e := runAdopt(t, "--adopt"); code != 0 || !strings.Contains(e, "no agents.slice on "+osName) {
				t.Errorf("adopt: %d %q", code, e)
			}
			code, o, _ := runAdopt(t, "--status", "--json")
			var st map[string]any
			if code != 2 || json.Unmarshal([]byte(o), &st) != nil || st["supported"] != false || st["in_slice"] != false {
				t.Errorf("status: %d %q", code, o)
			}
		})
	}
}

func TestPingRecordsAdoptedAgent(t *testing.T) {
	c := newFixture(t).c
	c.Handle(map[string]any{"op": "ping", "agent": "wt", "cwd": "/w", "pid": 300.0, "cli": "claude"})
	c.Handle(map[string]any{"op": "ping"}) // a plain health check records nothing
	got := c.Handle(map[string]any{"op": "agents"})["agents"].([]map[string]any)
	if len(got) != 1 || got[0]["name"] != "wt" || got[0]["pid"] != 300.0 || got[0]["cli"] != "claude" || got[0]["cwd"] != "/w" {
		t.Errorf("agents %v", got)
	}
}
