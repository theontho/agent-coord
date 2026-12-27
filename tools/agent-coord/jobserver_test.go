package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestJobserverMakeflags(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "-j4 --jobserver-auth=fifo:/f"},
		{"ks", "ks -j4 --jobserver-auth=fifo:/f"},
		{"kj", "k -j4 --jobserver-auth=fifo:/f"},
		{"j", "-j4 --jobserver-auth=fifo:/f"},
		{" -j8 --jobserver-auth=3,4 --no-print-directory", "-j4 --jobserver-auth=fifo:/f --no-print-directory"},
		{"s -j --jobserver-fds=3,4 -- CC=gcc X=1", "s -j4 --jobserver-auth=fifo:/f -- CC=gcc X=1"},
		{"--jobs=2 --jobserver-style=pipe -k", "-j4 --jobserver-auth=fifo:/f -k"},
	} {
		if got := jobserverMakeflags(tc.in, 4, "/f"); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.in, got, tc.want)
		}
	}
	env := jobserverEnv([]string{"MAKEFLAGS=s"}, 2.5, "/f")
	if getEnv(env, "MAKEFLAGS") != "s -j2 --jobserver-auth=fifo:/f" ||
		getEnv(env, "CARGO_MAKEFLAGS") != "-j2 --jobserver-auth=fifo:/f" {
		t.Fatalf("env %v", env)
	}
	if jobserverTokens(0.5) != 0 || jobserverTokens(1) != 0 || jobserverTokens(4.9) != 3 {
		t.Fatal("tokens: N-1 of whole cores, at least 0")
	}
}

func TestJobserverAccount(t *testing.T) {
	var a jobserverAccount
	if a.resize(3) != 3 || a.circulating != 3 {
		t.Fatalf("start: %+v", a)
	}
	if a.resize(1) != 0 || a.owed != 2 {
		t.Fatalf("shrink: %+v", a)
	}
	a.withheld(1)
	if a.resize(4) != 2 || a.owed != 0 || a.circulating != 4 {
		// one still owed is cancelled, then two more written: 2 + 2 = 4
		t.Fatalf("grow: %+v", a)
	}
}

// fifoReader opens the jobserver FIFO as a client would, without blocking.
func fifoReader(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestJobserverTokensGrowShrinkAndCleanup(t *testing.T) {
	if !jobserverSupported {
		t.Skip("no jobserver on this platform")
	}
	setConst(t, &jobserverPoll, jobserverPoll/20)
	tmp := t.TempDir()
	js, err := startJobserver(tmp, 4)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(js.Path()) != filepath.Join(tmp, JobserverDirName) {
		t.Fatalf("fifo at %s", js.Path())
	}
	if info, err := os.Stat(js.Path()); err != nil || info.Mode()&os.ModeNamedPipe == 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("fifo %v %v", info, err)
	}
	client := fifoReader(t, js.Path())
	buf := make([]byte, 16)
	if n, _ := client.Read(buf); n != 3 {
		t.Fatalf("read %d tokens, want 3", n)
	}
	js.Resize(6) // +2
	if n, _ := client.Read(buf); n != 2 {
		t.Fatalf("growth: read %d tokens, want 2", n)
	}
	js.Resize(2) // keep 1 of the 5 the client holds
	if _, err := client.Write([]byte("+++++")); err != nil {
		t.Fatal(err)
	}
	deadline := 1000
	for js.state().owed > 0 && deadline > 0 {
		sleepFn(0.002)
		deadline--
	}
	if s := js.state(); s.owed != 0 || s.circulating != 1 {
		t.Fatalf("after shrink: %+v", s)
	}
	if n, _ := client.Read(buf); n != 1 {
		t.Fatalf("after shrink: %d tokens left, want 1", n)
	}
	js.Close()
	if _, err := os.Stat(filepath.Join(tmp, JobserverDirName)); !os.IsNotExist(err) {
		t.Fatalf("jobserver directory left: %v", err)
	}
}

func TestJobserverFollowsTheLeaseFile(t *testing.T) {
	if !jobserverSupported {
		t.Skip("no jobserver on this platform")
	}
	setConst(t, &jobserverPoll, jobserverPoll/20)
	js, err := startJobserver("", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	file := filepath.Join(t.TempDir(), "lease")
	if err := writeLeaseFile(file, leaseInfo{Lease: "L1", Min: 2, Max: 8, Granted: 5}); err != nil {
		t.Fatal(err)
	}
	js.Follow(file)
	for i := 0; i < 1000 && js.state().circulating != 4; i++ {
		sleepFn(0.002)
	}
	if s := js.state(); s.circulating != 4 {
		t.Fatalf("followed to %+v, want 4 tokens", s)
	}
}

func TestRunJobserverExportsMakeflagsAndRemovesTheFifo(t *testing.T) {
	if !jobserverSupported {
		t.Skip("no jobserver on this platform")
	}
	result, _, env, _, tmp := runCLI(t, 0, "--jobserver")
	if result != 0 {
		t.Fatalf("exit %d", result)
	}
	fifo := filepath.Join(tmp, JobserverDirName, "fifo")
	if getEnv(env, "MAKEFLAGS") != "-j1 --jobserver-auth=fifo:"+fifo || getEnv(env, "CARGO_MAKEFLAGS") == "" {
		t.Fatalf("MAKEFLAGS %q", getEnv(env, "MAKEFLAGS"))
	}
	if getEnv(env, "COMPUTE_LEASE_MEM") != "1024" {
		t.Fatalf("COMPUTE_LEASE_MEM %q", getEnv(env, "COMPUTE_LEASE_MEM"))
	}
	if _, err := os.Stat(filepath.Dir(fifo)); !os.IsNotExist(err) {
		t.Fatalf("jobserver left after the lease: %v", err)
	}
	_, _, env, _, _ = runCLI(t, 0)
	if getEnv(env, "MAKEFLAGS") != os.Getenv("MAKEFLAGS") {
		t.Fatal("MAKEFLAGS set without --jobserver")
	}
}

// gnuMake is a GNU make that serves FIFO jobservers (4.4+), or "".
func gnuMake() string {
	for _, name := range []string{"gmake", "make"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		out, _ := exec.Command(path, "--version").Output()
		m := regexp.MustCompile(`GNU Make (\d+)\.(\d+)`).FindStringSubmatch(string(out))
		if m == nil {
			continue
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		if major > 4 || (major == 4 && minor >= 4) {
			return path
		}
	}
	return ""
}

// A real make with nested sub-makes, each asking for -j via MAKEFLAGS only,
// never runs more recipes at once than the lease has cores.
func TestRealMakeSharesTheLeaseCores(t *testing.T) {
	makePath := gnuMake()
	if !jobserverSupported || makePath == "" {
		t.Skip("needs GNU make 4.4+ (Homebrew: brew install make)")
	}
	dir := t.TempDir()
	makefile := `JOBS := a b c d e f
all: top sub1 sub2
top: $(JOBS)
$(JOBS):
	@mkdir run/$@.$$$$ && ls run | wc -l >> max.log && sleep 0.05 && rmdir run/$@.$$$$
sub1 sub2:
	@$(MAKE) --no-print-directory top
.PHONY: all top sub1 sub2 $(JOBS)
`
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(makefile), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(dir, "run"), 0o700)
	for _, cores := range []float64{1, 2} {
		os.Remove(filepath.Join(dir, "max.log"))
		js, err := startJobserver(t.TempDir(), cores)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(makePath)
		cmd.Dir = dir
		cmd.Env = jobserverEnv(os.Environ(), cores, js.Path())
		out, err := cmd.CombinedOutput()
		js.Close()
		if err != nil {
			t.Fatalf("make: %v\n%s", err, out)
		}
		data, _ := os.ReadFile(filepath.Join(dir, "max.log"))
		most := 0
		for _, line := range strings.Fields(string(data)) {
			n, _ := strconv.Atoi(line)
			most = max(most, n)
		}
		if most > int(cores) || (cores > 1 && most < 2) {
			t.Fatalf("%g cores: up to %d recipes at once\n%s", cores, most, out)
		}
	}
}
