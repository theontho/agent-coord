package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Helper child processes: the test binary re-run with AGENT_COORD_TEST_CHILD.
func TestMain(m *testing.M) {
	cliTestMain()
	switch os.Getenv("AGENT_COORD_TEST_CHILD") {
	case "true":
		os.Exit(0)
	case "sleep":
		time.Sleep(60 * time.Second)
		os.Exit(0)
	case "alloc": // hold 64 MiB until stdin closes
		b := make([]byte, 64*MiB)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		fmt.Println("ready")
		_, _ = io.ReadAll(os.Stdin)
		b[0] = 2
		os.Exit(0)
	case "hog-parent": // the hog is a grandchild
		_ = selfCommand("hog").Run()
		os.Exit(0)
	case "hog":
		b := make([]byte, 400*MiB)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		time.Sleep(60 * time.Second)
		b[0] = 2
		os.Exit(0)
	case "spinners":
		for i := 0; i < 3; i++ {
			_ = selfCommand("spin-forever").Start()
		}
		time.Sleep(60 * time.Second)
		os.Exit(0)
	case "spin-forever":
		//lint:ignore SA5002 it is to use a whole core
		for {
		}
	case "spin": // 0.15 s of CPU, then wait for stdin
		// Count CPU time, not wall time: on a loaded host 150 ms of
		// spinning can get under 0.07 s of CPU (#74).
		for start := time.Now(); time.Since(start) < 30*time.Second; {
			if used, ok := cpuSeconds(os.Getpid(), false); ok && used >= 0.15 {
				break
			}
			for t := time.Now(); time.Since(t) < 5*time.Millisecond; {
			}
		}
		fmt.Println("ready")
		_, _ = io.ReadAll(os.Stdin)
		os.Exit(0)
	}
	// Lease files of in-process runs go to a private directory, never the
	// live service's.
	runtime, err := os.MkdirTemp("", "ac-run")
	if err != nil {
		panic(err)
	}
	RuntimeDir = runtime
	// Likewise every other path worked out from the home directory when the
	// process started: a test must never read this machine's config.toml
	// (its fleet hosts would be reached over SSH), talk to the live
	// service's socket, or touch its state and history. The defaults move
	// with them so "is this the default path?" checks keep their meaning.
	SocketPath = filepath.Join(runtime, filepath.Base(SocketPath))
	ServiceLog = filepath.Join(runtime, "service.log")
	StateFile = filepath.Join(runtime, "state", "state.json")
	HistoryFile = filepath.Join(runtime, "state", "history.jsonl")
	ConfigFile = filepath.Join(runtime, "config", "agent-coord", "config.toml")
	defaultSocket, defaultStateFile = SocketPath, StateFile
	// The same for everything read through the home directory or a tool's
	// own variable (other agents' logs and credentials, pr-coord datasets,
	// the bedside daemon): tests set what they need under t.TempDir().
	home := filepath.Join(runtime, "home")
	for name, value := range map[string]string{
		"HOME": home, "USERPROFILE": home,
		"APPDATA":             filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA":        filepath.Join(home, "AppData", "Local"),
		"XDG_CONFIG_HOME":     filepath.Join(runtime, "config"),
		"XDG_STATE_HOME":      filepath.Join(home, ".local", "state"),
		"XDG_DATA_HOME":       filepath.Join(home, ".local", "share"),
		"AGENT_COORD_BEDSIDE": "0",
	} {
		os.Setenv(name, value)
	}
	for _, name := range []string{
		"AGENT_COORD_CONFIG", "AGENT_COORD_FLEET_HOSTS",
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GROK_HOME", "GEMINI_CLI_HOME",
		"GEMINI_OAUTH_CLIENT_ID", "GEMINI_OAUTH_CLIENT_SECRET", "AMP_DATA_DIR",
		"HERMES_HOME", "GH_CONFIG_DIR", "PR_COORD_DATA", "BEDSIDE_SOCKET",
		"BEDSIDE_DATA_DIR", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_ADMIN_API_KEY",
		"OPENAI_ADMIN_KEY", "GEMINI_API_KEY",
	} {
		os.Unsetenv(name)
	}
	BedsideEnabled = false
	leaks := stopLeaks(runtime)
	code := m.Run()
	if text, err := os.ReadFile(leaks); err == nil {
		fmt.Fprintf(os.Stderr, "tests reached outside this machine (install a fake instead):\n%s", text)
		code = 1
	}
	os.RemoveAll(runtime)
	os.Exit(code)
}

func selfCommand(kind string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "AGENT_COORD_TEST_CHILD="+kind)
	return cmd
}

type helper struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
}

func startHelper(t *testing.T, kind string) *helper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "AGENT_COORD_TEST_CHILD="+kind)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if strings.TrimSpace(line) != "ready" {
		t.Fatalf("helper said %q", line)
	}
	return &helper{cmd, stdin}
}

func (h *helper) stop() {
	h.stdin.Close()
	_ = h.cmd.Wait()
}

func deadPID(t *testing.T) int {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestTreeFootprintCountsDescendants(t *testing.T) {
	own := footprint(os.Getpid())
	child := startHelper(t, "alloc")
	defer child.stop()
	if got := footprint(child.cmd.Process.Pid); got < 60*MiB {
		t.Fatalf("child footprint %d", got)
	}
	if got := treeFootprint(os.Getpid()); got < own+60*MiB {
		t.Fatalf("tree footprint %d, own %d", got, own)
	}
}

func TestTreeFootprintOfADeadPIDIsZero(t *testing.T) {
	if got := treeFootprint(deadPID(t)); got != 0 {
		t.Fatalf("got %d", got)
	}
}

func TestTreeCPUCountsLiveChildrenAndReapedChildrenWhereSupported(t *testing.T) {
	pid := os.Getpid()
	before, _ := treeCPUSeconds(pid)
	child := startHelper(t, "spin")
	active, _ := treeCPUSeconds(pid)
	child.stop()
	reaped, ok := treeCPUSeconds(pid)
	if !ok {
		t.Fatalf("could not read the test's own CPU time after reaping (active %v)", active)
	}
	if active-before <= 0.07 {
		t.Fatalf("active %v before %v", active, before)
	}
	if darwin || windows {
		if reaped >= active {
			t.Fatalf("reaped %v active %v", reaped, active)
		}
	} else if reaped+1e-6 < active {
		t.Fatalf("reaped %v active %v", reaped, active)
	}
}

func TestArchiveOutputsAndWorkdirOnTheArchiveAreFound(t *testing.T) {
	if windows {
		t.Skip("POSIX paths")
	}
	mounts := []string{"/mnt/nas"}
	cmd := []string{"wgsextract", "realign", "--input", "/mnt/nas/ref/x.cram",
		"--outdir", "/mnt/nas/out", "-T=/mnt/nas/tmp"}
	found := archiveWrites(cmd, "/mnt/nas/work", mounts)
	if len(found) != 3 || !strings.Contains(found[1], "--outdir /mnt/nas/out") {
		t.Fatalf("found %q", found)
	}
}

func TestArchiveReadingIsFine(t *testing.T) {
	if windows {
		t.Skip("POSIX paths")
	}
	mounts := []string{"/mnt/nas"}
	cmd := []string{"bwa", "mem", "/mnt/nas/ref/hs38.fa", "r.fq", "-o", "/home/x.sam"}
	if found := archiveWrites(cmd, "/home/mac", mounts); len(found) != 0 {
		t.Fatalf("found %q", found)
	}
	if found := archiveWrites([]string{"ls"}, "/mnt/nasty", mounts); len(found) != 0 {
		t.Fatalf("found %q", found)
	}
}

func TestPrivateTmpIsOwnedAndRemovable(t *testing.T) {
	root := t.TempDir() + "/tmp"
	path := privateTmp("L7", root)
	if path == "" || !ownedDir(path) {
		t.Fatalf("private tmp %q", path)
	}
	if privateTmp("../x", root) != "" {
		t.Fatal("accepted a bad lease id")
	}
	if err := os.WriteFile(path+"/f", make([]byte, 10000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+"/locked", 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(path+"/locked/g", []byte("x"), 0o600)
	_ = os.Chmod(path+"/locked", 0o500)
	if treeBytes(path) < 10000 {
		t.Fatalf("tree bytes %d", treeBytes(path))
	}
	removeTree(path)
	if _, err := os.Lstat(path); err == nil {
		t.Fatal("not removed")
	}
}

func TestReadPidfile(t *testing.T) {
	dir := t.TempDir()
	for text, want := range map[string]int{"42\n": 42, " 7 ": 7, "x1": 0, "": 0, "-3": 0, "99999999999": 0} {
		path := dir + "/pid"
		_ = os.WriteFile(path, []byte(text), 0o600)
		if got := readPidfile(path); got != want {
			t.Errorf("%q: got %d want %d", text, got, want)
		}
	}
	if readPidfile(dir) != 0 || readPidfile(dir+"/missing") != 0 {
		t.Error("non-file pidfile")
	}
}

func TestUnitName(t *testing.T) {
	name, err := unitName("bench")
	want := "bench"
	if linux {
		want = "bench.service"
	}
	if err != nil || name != want {
		t.Fatalf("%q %v", name, err)
	}
	if _, err := unitName("bad name"); err == nil {
		t.Fatal("accepted a space")
	}
}

func TestSystemdLimits(t *testing.T) {
	for _, c := range []struct {
		version int
		o       limitOptions
		want    string
	}{
		{262, limitOptions{scope: true}, "-p CPUQuota=1% -p MemoryMax=1073741824 -p MemorySwapMax=0 -p OOMPolicy=kill"},
		{252, limitOptions{scope: true, idle: true}, "-p CPUQuota=1% -p MemoryMax=1073741824 -p MemorySwapMax=0 -p CPUWeight=idle"},
		{249, limitOptions{scope: true, idle: true}, "-p CPUQuota=1% -p MemoryMax=1073741824 -p MemorySwapMax=0 -p CPUWeight=1"},
		{249, limitOptions{}, "-p CPUQuota=1% -p MemoryMax=1073741824 -p MemorySwapMax=0 -p OOMPolicy=kill"},
		{0, limitOptions{scope: true}, "-p CPUQuota=1% -p MemoryMax=1073741824 -p MemorySwapMax=0"},
		{262, limitOptions{scope: true, exclusiveMemory: true}, "-p CPUQuota=1% -p MemoryMax=1073741824 -p MemoryHigh=966367638 -p MemorySwapMax=0 -p OOMPolicy=kill"},
	} {
		setConst(t, &systemdVersionFn, func() int { return c.version })
		if got := strings.Join(systemdLimits(0.001, GiB, c.o), " "); got != c.want {
			t.Errorf("v%d %+v: %s", c.version, c.o, got)
		}
	}
	setConst(t, &ConfigFile, filepath.Join(t.TempDir(), "config.toml"))
	if err := os.WriteFile(ConfigFile, []byte("memory_high = 0.9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &systemdVersionFn, func() int { return 262 })
	if got := strings.Join(systemdLimits(0.001, GiB, limitOptions{scope: true}), " "); got != "-p CPUQuota=1% -p MemoryMax=1073741824 -p MemoryHigh=966367638 -p MemorySwapMax=0 -p OOMPolicy=kill" {
		t.Errorf("configured memory_high = 0.9: %s", got)
	}
	if parseSystemdVersion("systemd 255 (255.4-1ubuntu8)\n+PAM ...") != 255 || parseSystemdVersion("nope") != 0 {
		t.Error("parseSystemdVersion")
	}
}

func TestMeasureSamplesTheHost(t *testing.T) {
	s := measure(0.2)
	if s.Available <= 0 || s.Busy < 0 {
		t.Fatalf("%+v", s)
	}
	cores, mem := capacity()
	if cores < 1 || mem <= 0 {
		t.Fatalf("%v %v", cores, mem)
	}
	if got := mountOf(t.TempDir()); got == "" || diskFree(got) <= 0 {
		t.Fatalf("mount %q free %d", got, diskFree(got))
	}
}
