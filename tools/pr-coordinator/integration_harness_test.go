//go:build integration

package prcoord

// Integration harness: runs the real pr-coord binary against real local Git
// repositories. Fake programs (gh, ssh, gates) are still Go Handlers: each
// is installed on PATH as a small wrapper that re-executes this test binary,
// which forwards the call to the test process over a local TCP connection
// and replays the handler's output and exit status.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	fakeNameEnv = "PR_COORD_FAKE_NAME"
	fakeAddrEnv = "PR_COORD_FAKE_ADDR"
)

func TestMain(m *testing.M) {
	if name := os.Getenv(fakeNameEnv); name != "" {
		os.Exit(fakeClient(name))
	}
	code := m.Run()
	if builtDir != "" {
		os.RemoveAll(builtDir)
	}
	os.Exit(code)
}

type fakeRequest struct {
	Name, Dir string
	Args, Env []string
	Stdin     string
}

type fakeResponse struct {
	Stdout, Stderr string
	Code           int
}

// fakeClient forwards one fake program call to the test process.
func fakeClient(name string) int {
	var stdin []byte
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice == 0 {
		stdin, _ = io.ReadAll(os.Stdin)
	}
	dir, _ := os.Getwd()
	conn, err := net.Dial("tcp", os.Getenv(fakeAddrEnv))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake %s: %v\n", name, err)
		return 127
	}
	defer conn.Close()
	args := append([]string{name}, os.Args[1:]...)
	req := fakeRequest{Name: name, Dir: dir, Args: args, Env: os.Environ(), Stdin: string(stdin)}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		fmt.Fprintf(os.Stderr, "fake %s: %v\n", name, err)
		return 127
	}
	var resp fakeResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		fmt.Fprintf(os.Stderr, "fake %s: %v\n", name, err)
		return 127
	}
	os.Stdout.WriteString(resp.Stdout)
	os.Stderr.WriteString(resp.Stderr)
	if resp.Code == ExitTimeout {
		time.Sleep(time.Hour) // until the caller's timeout kills us
	}
	return resp.Code
}

var (
	builtBinary string
	builtDir    string
	buildOnce   sync.Once
	buildErr    error
)

// prCoordBinary builds pr-coord once per test binary.
func prCoordBinary(t testing.TB) string {
	buildOnce.Do(func() {
		builtDir, buildErr = os.MkdirTemp("", "pr-coord-bin-")
		if buildErr != nil {
			return
		}
		name := "pr-coord"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		builtBinary = filepath.Join(builtDir, name)
		out, err := exec.Command("go", "build", "-o", builtBinary, "./cmd/pr-coord").CombinedOutput()
		if err != nil {
			buildErr = fmt.Errorf("go build: %v\n%s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return builtBinary
}

// NewIntegrationFixture is a Fixture whose Run executes the real binary and
// whose fake programs are reachable on PATH by child processes.
func NewIntegrationFixture(t *testing.T) *Fixture {
	t.Helper()
	c := NewFixture(t)
	exe := prCoordBinary(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(c.Root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go serveFakes(ln, c.Runner)
	c.Runner.Fallback = ExecRunner{}
	c.Runner.Remove("pr-coord")
	c.SetEnv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c.SetEnv(fakeAddrEnv, ln.Addr().String())
	c.installFake = func(name string) {
		script := fmt.Sprintf("#!/bin/sh\n%s=%s exec %s \"$@\"\n", fakeNameEnv, shellQuote(name), shellQuote(self))
		c.WriteExecutable(filepath.Join(bin, name), script)
	}
	c.execRun = func(o Opts, args []string) Result {
		t.Helper()
		return c.Exec(o, append([]string{exe}, c.Argv(args...)...)...)
	}
	return c
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func serveFakes(ln net.Listener, runner *FakeRunner) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			var req fakeRequest
			if err := json.NewDecoder(conn).Decode(&req); err != nil {
				return
			}
			var stdout, stderr bytes.Buffer
			resp := fakeResponse{Code: 127}
			if h, ok := runner.lookup(req.Name); ok {
				runner.mu.Lock()
				runner.calls = append(runner.calls, req.Args)
				runner.mu.Unlock()
				inv := &Invocation{Args: req.Args, Dir: req.Dir, Env: req.Env, Stdin: strings.NewReader(req.Stdin),
					Stdout: &stdout, Stderr: &stderr, runner: runner, Ctx: context.Background()}
				resp.Code = h(inv)
			} else {
				fmt.Fprintf(&stderr, "no fake for %s\n", req.Name)
			}
			resp.Stdout, resp.Stderr = stdout.String(), stderr.String()
			json.NewEncoder(conn).Encode(resp)
		}()
	}
}

// Exec runs any argv in the fixture environment with a timeout.
func (c *Fixture) Exec(o Opts, argv ...string) Result {
	c.T.Helper()
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = c.Root
	if o.Cwd != "" {
		cmd.Dir = o.Cwd
	}
	cmd.Env = c.Env
	cmd.Stdin = strings.NewReader(o.Stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		c.T.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(timeout):
		cmd.Process.Kill()
		<-done
		c.T.Fatalf("timed out after %s: %v\nstdout: %s\nstderr: %s", timeout, argv, stdout.String(), stderr.String())
	}
	r := Result{Code: cmd.ProcessState.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String()}
	if o.Check && r.Code != 0 {
		c.T.Fatalf("%v exited %d\nstdout: %s\nstderr: %s", argv, r.Code, r.Stdout, r.Stderr)
	}
	return r
}

// Background starts the real binary and stops it at cleanup.
func (c *Fixture) Background(args ...string) *BackgroundProc {
	argv := append([]string{prCoordBinary(c.T)}, c.Argv(args...)...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = c.Root, c.Env
	p := &BackgroundProc{Cmd: cmd, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = &p.stdout, &p.stderr
	if err := cmd.Start(); err != nil {
		c.T.Fatal(err)
	}
	go func() { cmd.Wait(); close(p.done) }()
	c.T.Cleanup(func() {
		if !p.Exited() {
			cmd.Process.Signal(sigTERM)
		}
		select {
		case <-p.done:
		case <-time.After(15 * time.Second):
			cmd.Process.Kill()
		}
	})
	return p
}

// BackgroundProc is a running pr-coord process.
type BackgroundProc struct {
	Cmd            *exec.Cmd
	stdout, stderr syncBuffer
	done           chan struct{}
}

// Exited reports whether the process has ended.
func (p *BackgroundProc) Exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Wait waits up to d for exit and returns (code, stdout, stderr, exited).
func (p *BackgroundProc) Wait(d time.Duration) (int, string, string, bool) {
	select {
	case <-p.done:
		return p.Cmd.ProcessState.ExitCode(), p.stdout.String(), p.stderr.String(), true
	case <-time.After(d):
		return 0, p.stdout.String(), p.stderr.String(), false
	}
}

// Terminate sends SIGTERM.
func (p *BackgroundProc) Terminate() { p.Cmd.Process.Signal(sigTERM) }

// Output returns stdout and stderr so far.
func (p *BackgroundProc) Output() (string, string) { return p.stdout.String(), p.stderr.String() }

// Git runs git in dir and returns trimmed stdout.
func (c *Fixture) Git(dir string, args ...string) string {
	c.T.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = c.Env
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		c.T.Fatalf("git %v: %v\n%s", args, err, stderr)
	}
	return strings.TrimSpace(string(out))
}

// CreateGit makes a bare remote, a checkout on trunk and a branch that
// changes name while trunk removes it. It returns the remote and the
// branch head.
func (c *Fixture) CreateGit(name, branch string) (string, string) {
	c.T.Helper()
	if name == "" {
		name = "generated.txt"
	}
	if branch == "" {
		branch = "feature"
	}
	c.SetEnv("GIT_AUTHOR_DATE", "2026-01-01T00:00:00Z")
	c.SetEnv("GIT_COMMITTER_DATE", "2026-01-01T00:00:00Z")
	remote := filepath.Join(c.Root, "remote.git")
	c.Git(c.Root, "init", "--bare", "--initial-branch=trunk", remote)
	c.Git(c.Root, "clone", remote, c.Checkout)
	git := func(args ...string) string { return c.Git(c.Checkout, args...) }
	git("config", "user.email", "test@example.invalid")
	git("config", "user.name", "Test")
	c.WriteFile(filepath.Join(c.Checkout, name), "initial")
	git("add", ".")
	git("commit", "-m", "base")
	git("push", "origin", "trunk")
	git("switch", "-c", branch)
	c.WriteFile(filepath.Join(c.Checkout, name), "changed on branch")
	git("commit", "-am", "changes in generated file")
	git("push", "origin", branch)
	head := git("rev-parse", "HEAD")
	git("switch", "trunk")
	git("rm", name)
	git("commit", "-m", "remove stale generated output")
	git("push", "origin", "trunk")
	git("switch", branch)
	return remote, head
}

// WriteExecutable writes a 0755 script.
func (c *Fixture) WriteExecutable(path, text string) {
	c.WriteFile(path, text)
	if err := os.Chmod(path, 0o755); err != nil {
		c.T.Fatal(err)
	}
}

// WaitUntil polls predicate for up to 10 seconds.
func (c *Fixture) WaitUntil(pred func() bool) {
	c.T.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.T.Fatal("background operation did not become ready")
}
