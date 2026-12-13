package main

// Shared test harness (the ProjectCLI fixture of the Python suite).
//
// Fixture tests run the program as a subprocess against an isolated config,
// data directory, local Git repositories and a fake `gh` on PATH; nothing
// contacts GitHub. PR_COORD_IMPL selects the implementation under test:
// "go" (default; built once per test binary) or "python" (the reference
// tools/pr-coordinator/pr-coord, while it exists). Running the Fixture tests
// against both is the parity check. With PR_COORD_TRANSCRIPT=DIR, every
// command's argv, status and output are appended to DIR/TEST.txt with the
// temporary root, times and random IDs normalized, so scripts/parity.sh can
// diff the two implementations' transcripts.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	builtBinary string
	buildOnce   sync.Once
	buildErr    error
)

// toolDir is tools/pr-coordinator (the test's working directory).
func toolDir() string {
	wd, _ := os.Getwd()
	return wd
}

// implArgv returns the argv prefix for the implementation under test.
func implArgv(t testing.TB) []string {
	if os.Getenv("PR_COORD_IMPL") == "python" {
		return []string{"python3", filepath.Join(toolDir(), "pr-coord")}
	}
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "pr-coord-bin-")
		if err != nil {
			buildErr = err
			return
		}
		name := "pr-coord"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		builtBinary = filepath.Join(dir, name)
		out, err := exec.Command("go", "build", "-o", builtBinary, ".").CombinedOutput()
		if err != nil {
			buildErr = fmt.Errorf("go build: %v\n%s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return []string{builtBinary}
}

// Fixture is one isolated project (ProjectCLI.setUp).
type Fixture struct {
	T        *testing.T
	Root     string
	Data     string
	Checkout string
	Config   string
	Env      []string
	Project  string
}

// Result is a CompletedProcess.
type Result struct {
	Code           int
	Stdout, Stderr string
}

// DefaultConfig is the Python suite's project.toml (quick_gate exits 90).
func DefaultConfig(checkout, root string) string {
	return fmt.Sprintf(`
[github]
repo = "example/gadgets"
owner = "owner"
tracked_authors = ["example-bot"]
base_branch = "trunk"
[paths]
checkout = %s
worktree_root = %s
[lane]
generated = ['generated\.txt']
[landing]
quick_tests = ["tests/removed.py"]
quick_gate = ["/bin/sh", "-c", "exit 90"]
`, jsonQuote(checkout), jsonQuote(root))
}

func jsonQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

// NewCLI creates the fixture. The root resolves symlinks (macOS /var) so
// paths compare equal to what the program prints.
func NewFixture(t *testing.T) *Fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &Fixture{T: t, Root: root, Project: "gadgets",
		Data: filepath.Join(root, "state"), Checkout: filepath.Join(root, "checkout"),
		Config: filepath.Join(root, "project.toml")}
	c.WriteConfig(DefaultConfig(c.Checkout, root))
	env := []string{}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PR_COORD_") {
			continue
		}
		env = append(env, kv)
	}
	c.Env = append(env,
		"XDG_STATE_HOME="+filepath.Join(root, "xdg"),
		"XDG_CONFIG_HOME="+filepath.Join(root, "settings"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	return c
}

// WriteConfig replaces the project TOML.
func (c *Fixture) WriteConfig(text string) { c.WriteFile(c.Config, text) }

// AppendConfig appends TOML.
func (c *Fixture) AppendConfig(text string) {
	f, err := os.OpenFile(c.Config, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		c.T.Fatal(err)
	}
	defer f.Close()
	f.WriteString(text)
}

// SetEnv sets or replaces one environment variable for commands.
func (c *Fixture) SetEnv(key, value string) {
	for i, kv := range c.Env {
		if strings.HasPrefix(kv, key+"=") {
			c.Env[i] = key + "=" + value
			return
		}
	}
	c.Env = append(c.Env, key+"="+value)
}

// Getenv reads the command environment.
func (c *Fixture) Getenv(key string) string {
	for _, kv := range c.Env {
		if strings.HasPrefix(kv, key+"=") {
			return kv[len(key)+1:]
		}
	}
	return ""
}

// Argv is the full argv for a pr-coord invocation.
func (c *Fixture) Argv(args ...string) []string {
	argv := append([]string{}, implArgv(c.T)...)
	argv = append(argv, "--project", c.Project, "--config", c.Config, "--data-dir", c.Data)
	return append(argv, args...)
}

// Opts customize Command.
type Opts struct {
	Check   bool // fail the test on nonzero exit (default in Command)
	Timeout time.Duration
	Cwd     string
	Stdin   string
}

// Command runs pr-coord and fails the test on a nonzero exit.
func (c *Fixture) Command(args ...string) Result {
	c.T.Helper()
	return c.Run(Opts{Check: true}, args...)
}

// Try runs pr-coord without checking the exit status.
func (c *Fixture) Try(args ...string) Result {
	c.T.Helper()
	return c.Run(Opts{}, args...)
}

// Run runs pr-coord with options.
func (c *Fixture) Run(o Opts, args ...string) Result {
	c.T.Helper()
	return c.Exec(o, c.Argv(args...)...)
}

// Exec runs any argv in the fixture environment.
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
	c.transcript(argv, r)
	if o.Check && r.Code != 0 {
		c.T.Fatalf("%v exited %d\nstdout: %s\nstderr: %s", argv, r.Code, r.Stdout, r.Stderr)
	}
	return r
}

// Background starts pr-coord and stops it at cleanup.
func (c *Fixture) Background(args ...string) *Proc2 {
	argv := c.Argv(args...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = c.Root, c.Env
	p := &Proc2{Cmd: cmd, done: make(chan struct{})}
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

// Proc2 is a background process.
type Proc2 struct {
	Cmd            *exec.Cmd
	stdout, stderr syncBuffer
	done           chan struct{}
}

// Exited reports whether the process has ended (poll() is not None).
func (p *Proc2) Exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Wait waits up to d for exit and returns (code, stdout, stderr).
func (p *Proc2) Wait(d time.Duration) (int, string, string, bool) {
	select {
	case <-p.done:
		return p.Cmd.ProcessState.ExitCode(), p.stdout.String(), p.stderr.String(), true
	case <-time.After(d):
		return 0, p.stdout.String(), p.stderr.String(), false
	}
}

// Terminate sends SIGTERM.
func (p *Proc2) Terminate() { p.Cmd.Process.Signal(sigTERM) }

// Output returns stdout and stderr so far.
func (p *Proc2) Output() (string, string) { return p.stdout.String(), p.stderr.String() }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// FakeGh installs ROOT/gh running the given sh body and puts ROOT first on PATH.
func (c *Fixture) FakeGh(body string) {
	if body == "" {
		body = "exit 0\n"
	}
	c.WriteExecutable(filepath.Join(c.Root, "gh"), "#!/bin/sh\n"+body)
	if !strings.HasPrefix(c.Getenv("PATH"), c.Root+string(os.PathListSeparator)) {
		c.SetEnv("PATH", c.Root+string(os.PathListSeparator)+c.Getenv("PATH"))
	}
}

// WriteExecutable writes a 0755 script.
func (c *Fixture) WriteExecutable(path, text string) {
	c.WriteFile(path, text)
	if err := os.Chmod(path, 0o755); err != nil {
		c.T.Fatal(err)
	}
}

// WriteFile writes a file, creating parent directories.
func (c *Fixture) WriteFile(path, text string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		c.T.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		c.T.Fatal(err)
	}
}

// ReadFile reads a file or fails.
func (c *Fixture) ReadFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		c.T.Fatal(err)
	}
	return string(data)
}

// WriteJSON writes json.dumps(value) (Python separators).
func (c *Fixture) WriteJSON(path string, value any) { c.WriteFile(path, JSONCompact(value)) }

// ReadJSON parses a JSON file into dynamic values.
func (c *Fixture) ReadJSON(path string) any {
	v, err := JSONLoadsString(c.ReadFile(path))
	if err != nil {
		c.T.Fatalf("%s: %v", path, err)
	}
	return v
}

// DataPath joins under the data directory.
func (c *Fixture) DataPath(parts ...string) string {
	return filepath.Join(append([]string{c.Data}, parts...)...)
}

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

// Must decodes a JSON literal for expectations.
func Must(text string) any {
	v, err := JSONLoadsString(text)
	if err != nil {
		panic(err)
	}
	return v
}

// AssertEqualJSON compares dynamic values with Python ==.
func AssertEqualJSON(t testing.TB, got, want any) {
	t.Helper()
	if !PyEqual(got, want) {
		t.Fatalf("got  %s\nwant %s", JSONCompact(got), JSONCompact(want))
	}
}

// ---- transcripts for parity ----

var (
	transcriptMu sync.Mutex
	normalizers  = []struct {
		re   *regexp.Regexp
		repl string
	}{
		{regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})?`), "<TIME>"},
		{regexp.MustCompile(`\b[0-9a-f]{32}\b`), "<HEX32>"},
		{regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`), "<UUID>"},
		{regexp.MustCompile(`\b1[6-9]\d{8}(\.\d+)?\b`), "<UNIX>"},
		{regexp.MustCompile(`(?m)^Traceback[\s\S]*`), "<TRACEBACK>"},
		// Python 3.13+ dropped the quotes around the argv in subprocess
		// errors; CI's 3.12 (and the Go port) keep them.
		{regexp.MustCompile(`Command '(\[[^\n]*\])' (returned|timed out|died)`), "Command $1 $2"},
		{regexp.MustCompile(`\b(retry-[a-z-]+-|rt-)[0-9a-f]{12}\b`), "${1}<HEX12>"},
	}
)

func (c *Fixture) normalize(s string) string {
	s = strings.ReplaceAll(s, c.Root, "<ROOT>")
	for _, n := range normalizers {
		s = n.re.ReplaceAllString(s, n.repl)
	}
	return s
}

func (c *Fixture) transcript(argv []string, r Result) {
	dir := os.Getenv("PR_COORD_TRANSCRIPT")
	if dir == "" {
		return
	}
	impl := len(implArgv(c.T))
	args := argv
	if len(args) >= impl && strings.HasSuffix(args[impl-1], "pr-coord") {
		args = args[impl:]
	}
	transcriptMu.Lock()
	defer transcriptMu.Unlock()
	os.MkdirAll(dir, 0o755)
	f, err := os.OpenFile(filepath.Join(dir, strings.ReplaceAll(c.T.Name(), "/", "_")+".txt"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "$ %s\n[exit %d]\n--- stdout\n%s\n--- stderr\n%s\n\n",
		c.normalize(strings.Join(args, " ")), r.Code, c.normalize(r.Stdout), c.normalize(r.Stderr))
}

// ---- in-process helpers ----

// WithProject sets P to a project parsed from TOML text (with data dir) for
// the test, restoring the previous P afterwards.
func WithProject(t testing.TB, tomlText, data string) *Project {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "project.toml")
	if err := os.WriteFile(cfg, []byte(tomlText), 0o644); err != nil {
		t.Fatal(err)
	}
	if data == "" {
		data = filepath.Join(dir, "state")
	}
	p, err := NewProject("gadgets", ProjectOpts{ConfigFile: cfg, DataDir: data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	p.Prepare()
	old := P
	P = p
	t.Cleanup(func() { P = old })
	return p
}

// Patch replaces *target with value for the test (mock.patch.object).
func Patch[T any](t testing.TB, target *T, value T) {
	old := *target
	*target = value
	t.Cleanup(func() { *target = old })
}

// Raises runs fn and returns the raised *PyErr (nil if none).
func Raises(fn func()) *PyErr { return Try(fn, "BaseException") }
