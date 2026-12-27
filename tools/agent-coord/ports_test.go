package main

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakePorts marks ports as in use by something else.
func fakePorts(t *testing.T, busy ...int) {
	t.Helper()
	old := portFreeFn
	portFreeFn = func(p int) bool { return !contains(busy, p) }
	t.Cleanup(func() { portFreeFn = old })
}

func (f *fixture) ports(agent string, extra ...map[string]any) reply {
	req := map[string]any{"op": "ports", "agent": agent}
	for _, e := range extra {
		for k, v := range e {
			req[k] = v
		}
	}
	return f.c.Handle(req)
}

func TestStickyPortBlocks(t *testing.T) {
	fakePorts(t, 20045)
	f := newFixture(t)
	a := f.ports("a", m("cwd", "/w/a"))
	assertEq(t, a["base"], any(20000))
	assertEq(t, a["count"], any(20))
	assertEq(t, f.ports("a")["base"], any(20000), "sticky: the same block again")
	assertEq(t, f.ports("b")["base"], any(20020))
	assertEq(t, f.ports("c")["base"], any(20060), "20040-20059 has a port in use")
	if r := f.ports("b", m("count", 5.0)); r["base"] != 20020 || r["count"] != 5 {
		t.Fatalf("a new size replaces the block: %v", r)
	}
	if r := f.ports("a", m("release", true)); len(r["released"].([]*PortBlock)) != 1 {
		t.Fatalf("release: %v", r)
	}
	assertEq(t, f.ports("d")["base"], any(20000), "a released block is free again")
	if r := f.ports("e", m("count", 2.5)); r["error"] == nil {
		t.Fatalf("fractional count: %v", r)
	}
	list := f.ports("x", m("list", true))["ports"].([]*PortBlock)
	assertEq(t, len(list), 3)

	// Blocks survive a restart (state.json).
	f.c.Flush()
	c2 := f.make(Options{})
	assertEq(t, len(c2.State.Ports), 3)
	assertEq(t, c2.stickyPorts("c").Base, 20060)
}

func TestStickyPortsGoWithForgottenAgents(t *testing.T) {
	fakePorts(t)
	f := newFixture(t)
	now := 10 * AgentForget
	f.clock.wall = &now
	f.ports("old")
	f.ports("new")
	f.c.State.Agents["old"].LastSeen = now - AgentForget - 1
	f.c.forgetStale(now)
	if f.c.stickyPorts("old") != nil || f.c.stickyPorts("new") == nil {
		t.Fatalf("ports %v", f.c.State.Ports)
	}
}

func TestLeasePortsAreFreedWhenTheLeaseEnds(t *testing.T) {
	fakePorts(t)
	f := newFixture(t)
	f.ports("a")
	r := f.ask(1, m("ports", 3.0))
	ticket := f.c.Handle(map[string]any{"op": "poll", "id": r["id"]})
	if ticket["state"] != "granted" || ticket["port_base"] != 20020 || ticket["ports"] != 3 {
		t.Fatalf("ticket %v", ticket)
	}
	// A queued request holds its block too, and gives it back when cancelled.
	big := f.ask(8, m("ports", 1.0))
	assertEq(t, f.poll(big), "waiting")
	assertEq(t, f.c.leasePorts(big["id"].(string)).Base, 20040)
	f.release(big)
	f.release(r)
	if len(f.c.State.Ports) != 1 || f.c.State.Ports[0].Lease != "" {
		t.Fatalf("left %v", f.c.State.Ports)
	}
	// A refused request leaves nothing behind.
	if r := f.ask(100, m("ports", 2.0)); r["error"] == nil {
		t.Fatalf("too big: %v", r)
	}
	status := f.c.Handle(map[string]any{"op": "status"})
	assertEq(t, len(status["ports"].([]*PortBlock)), 1)
	if r := f.ask(1, m("ports", "2")); r["error"] == nil {
		t.Fatalf("bad ports: %v", r)
	}
}

func TestPortPoolExhaustedAndConfig(t *testing.T) {
	fakePorts(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	os.WriteFile(path, []byte("[ports]\nrange = \"30000-30009\"\nblock = 5\n"), 0o600)
	cfg := loadConfig(path)
	if cfg.Ports != (PortConfig{30000, 30009, 5}) || len(cfg.Errors) != 0 {
		t.Fatalf("config %+v %v", cfg.Ports, cfg.Errors)
	}
	f := newFixture(t)
	f.c.config = cfg
	assertEq(t, f.ports("a")["base"], any(30000))
	assertEq(t, f.ports("b", m("count", 5.0))["base"], any(30005))
	if r := f.ports("c"); !strings.Contains(str(r["error"]), "no free block of 5 in 30000-30009") {
		t.Fatalf("exhausted: %v", r)
	}
	for _, bad := range []string{"range = \"80-90\"", "range = 5", "block = 0", "block = 2.5", "size = 1",
		"range = \"30000-30001\"\nblock = 5"} {
		os.WriteFile(path, []byte("[ports]\n"+bad+"\n"), 0o600)
		cfg := loadConfig(path)
		if cfg.Ports != (PortConfig{}) || len(cfg.Errors) != 1 || !strings.Contains(cfg.Errors[0], "ports:") {
			t.Errorf("%q: %+v %v", bad, cfg.Ports, cfg.Errors)
		}
	}
}

func TestPortFreeSeesAListener(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	if portFree(port) {
		t.Fatalf("port %d is listened on", port)
	}
}

func TestRunPortsExportsTheBlock(t *testing.T) {
	calls := 0
	fake := func(req map[string]any) map[string]any {
		calls++
		if req["op"] == "acquire" {
			if req["ports"] != 1 {
				t.Errorf("acquire %v", req)
			}
			return map[string]any{"id": "L1", "state": "granted", "port_base": 21000.0, "ports": 1.0}
		}
		return map[string]any{}
	}
	setConst(t, &RuntimeDir, t.TempDir())
	fakeCall(t, fake)
	var env []string
	old := spawnFn
	spawnFn = func(cmd []string, cores float64, mem int64, e []string, _ SpawnOptions) (child, func(), error) {
		env = e
		return fakeChild{0}, nil, nil
	}
	t.Cleanup(func() { spawnFn = old })
	captureOutput(t)
	if code := run([]string{"--as", "a", "run", "--cores=1", "--mem=1G", "--label=x", "--shared-tmp", "--ports", "1",
		"--", "true"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if getEnv(env, "AGENT_COORD_PORT_BASE") != "21000" || getEnv(env, "AGENT_COORD_PORTS") != "1" ||
		getEnv(env, "PORT") != "21000" {
		t.Fatalf("env %v", env)
	}
	if code := run([]string{"run", "--cores=1", "--mem=1G", "--label=x", "--ports", "0", "--", "true"}); code != 2 {
		t.Fatalf("--ports 0: exit %d", code)
	}
}

func TestPortsCLI(t *testing.T) {
	t.Parallel()
	dir := startTestService(t)
	o, errs, code := cliProcess(t, dir, "--as", "w1", "ports", "--count", "3")
	base, err := strconv.Atoi(strings.TrimSpace(o))
	if code != 0 || err != nil || base < DefaultPortLow {
		t.Fatalf("exit %d, stdout %q, stderr %s", code, o, errs)
	}
	if o2, _, _ := cliProcess(t, dir, "--as", "w1", "ports"); strings.TrimSpace(o2) != strings.TrimSpace(o) {
		t.Fatalf("not sticky: %q then %q", o, o2)
	}
	if o, _, _ := cliProcess(t, dir, "status"); !strings.Contains(o, "ports  "+strconv.Itoa(base)+"-"+
		strconv.Itoa(base+2)+" ") || !strings.Contains(o, "w1 (sticky)") {
		t.Fatalf("status: %s", o)
	}
	if o, _, _ := cliProcess(t, dir, "--as", "w1", "ports", "--release"); !strings.Contains(o, "released") {
		t.Fatalf("release: %s", o)
	}
	if _, _, code := cliProcess(t, dir, "ports", "--release", "--count", "2"); code != 2 {
		t.Fatalf("--release --count: exit %d", code)
	}
}

func TestServiceRunWithPortsAndJobserver(t *testing.T) {
	t.Parallel()
	dir := startTestService(t)
	if !spawnWorks() || !jobserverSupported {
		t.Skip("needs a real spawnLimited and a jobserver")
	}
	o, errs, code := cliProcess(t, dir, "--as", "t", "run", "--cores", "2", "--mem", "256M", "--label", "ports",
		"--ports", "2", "--jobserver", "--", "sh", "-c",
		`echo "$AGENT_COORD_PORT_BASE $AGENT_COORD_PORTS $COMPUTE_LEASE_MEM"; echo "$MAKEFLAGS"; `+
			`test -p "${MAKEFLAGS##*fifo:}" && echo fifo`)
	lines := strings.Split(strings.TrimSpace(o), "\n")
	if code != 0 || len(lines) != 3 || !strings.HasSuffix(lines[0], " 2 256") || lines[2] != "fifo" ||
		!strings.HasPrefix(lines[1], "-j2 --jobserver-auth=fifo:") {
		t.Fatalf("exit %d, stdout %q, stderr %s", code, o, errs)
	}
	if fifo := strings.TrimPrefix(lines[1], "-j2 --jobserver-auth=fifo:"); fileExists(fifo) {
		t.Fatalf("fifo %s left after the lease", fifo)
	}
	if o, _, _ := cliProcess(t, dir, "status", "--json"); !strings.Contains(o, `"ports": []`) {
		t.Fatalf("lease ports left: %s", o)
	}
}

func fileExists(path string) bool { _, err := os.Lstat(path); return err == nil }

func TestDetachedRunKeepsPortsAndJobserver(t *testing.T) {
	useGOOS(t, "linux")
	captureOutput(t)
	runs := fakeDetach(t, nil)
	if code := run([]string{"--as", "a", "run", "--cores=1", "--mem=1G", "--label=x", "--ports=4", "--jobserver",
		"--detach", "--unit=srv", "--", "true"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	argv := strings.Join((*runs)[0], " ")
	if !strings.Contains(argv, "--ports=4") || !strings.Contains(argv, "--jobserver") {
		t.Fatalf("argv %s", argv)
	}
}
