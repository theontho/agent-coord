package prcoord

// Shared test harness. A Fixture is one isolated project: config, data
// directory and environment under a temporary root. Run executes the CLI
// in-process with a FakeRunner (fake gh, ssh, git, ... as Go functions) and
// a FakeClock, so unit tests start no external programs and never wait.
// The real binary against real Git runs in the integration suite
// (integration_test.go, -tags integration).

import (
	"errors"
	"reflect"

	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// toolDir is tools/pr-coordinator (the test's working directory).
func toolDir() string {
	wd, _ := os.Getwd()
	return wd
}

// Fixture is one isolated test project.
type Fixture struct {
	T        *testing.T
	Root     string
	Data     string
	Checkout string
	Config   string
	Env      []string
	Project  string
	// Runner provides every external program; Clock never really sleeps.
	Runner *FakeRunner
	Clock  *FakeClock
	// execRun, set by the integration harness, runs the real binary.
	execRun func(o Opts, args []string) Result
	// installFake, set by the integration harness, puts a fake on PATH.
	installFake func(name string)
}

// Result is the output and exit status of a command invocation.
type Result struct {
	Code           int
	Stdout, Stderr string
}

// DefaultConfig returns the baseline test project.toml (quick_gate exits 90).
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

// NewFixture creates the fixture. The root resolves symlinks (macOS /var) so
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
	// The data directory starts in the current format, as on a host that
	// ran migrate-data (TestMigrateData* cover older layouts).
	c.WriteFile(filepath.Join(c.Data, formatFile), fmt.Sprintf(`{"version": %d}`, dataFormatVersion))
	c.Runner = NewFakeRunner()
	c.Clock = NewFakeClock(time.Now())
	c.Clock.Limit = 7 * 24 * time.Hour
	c.Runner.Handle("pr-coord", c.selfHandler)
	c.Env = append(baseEnv(),
		"HOME="+filepath.Join(root, "home"),
		"USERPROFILE="+filepath.Join(root, "home"),
		"XDG_STATE_HOME="+filepath.Join(root, "xdg"),
		"XDG_CONFIG_HOME="+filepath.Join(root, "settings"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	c.Runner.Env = c.Env
	return c
}

// baseEnv is the inherited environment without pr-coord settings.
func baseEnv() []string {
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PR_COORD_") && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(strings.ToUpper(kv), "USERPROFILE=") {
			env = append(env, kv)
		}
	}
	return env
}

// Handle installs a fake program for the fixture's commands.
func (c *Fixture) Handle(name string, h Handler) {
	c.Runner.Handle(name, h)
	if c.installFake != nil {
		c.installFake(name)
	}
}

// selfHandler runs a re-invoked pr-coord in-process.
func (c *Fixture) selfHandler(inv *Invocation) int {
	return runApp(inv.Ctx, &App{Stdin: inv.Stdin, Stdout: inv.Stdout, Stderr: inv.Stderr,
		Environ: inv.Env, Runner: c.Runner, Clock: c.Clock, Executable: "pr-coord"}, inv.Args[1:])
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
			c.Runner.Env = c.Env
			return
		}
	}
	c.Env = append(c.Env, key+"="+value)
	c.Runner.Env = c.Env
}

// Argv is the pr-coord arguments selecting the fixture's project.
func (c *Fixture) Argv(args ...string) []string {
	return append([]string{"--project", c.Project, "--config", c.Config, "--data-dir", c.Data}, args...)
}

// Opts customize Run.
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

// Invoke runs pr-coord without checking the exit status.
func (c *Fixture) Invoke(args ...string) Result {
	c.T.Helper()
	return c.Run(Opts{}, args...)
}

// Run runs pr-coord in-process with options.
func (c *Fixture) Run(o Opts, args ...string) Result {
	c.T.Helper()
	if c.execRun != nil {
		return c.execRun(o, args)
	}
	if o.Cwd != "" {
		c.T.Chdir(o.Cwd)
	}
	var stdout, stderr syncBuffer
	a := &App{Stdin: strings.NewReader(o.Stdin), Stdout: &stdout, Stderr: &stderr,
		Environ: c.Env, Runner: c.Runner, Clock: c.Clock, Executable: "pr-coord"}
	code := runApp(context.Background(), a, c.Argv(args...))
	r := Result{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
	if o.Check && r.Code != 0 {
		c.T.Fatalf("%v exited %d\nstdout: %s\nstderr: %s", args, r.Code, r.Stdout, r.Stderr)
	}
	return r
}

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

// WriteJSON writes value as JSON.
func (c *Fixture) WriteJSON(path string, value any) { c.WriteFile(path, mustJSON(c.T, value)) }

// mustJSON is value's JSON encoding.
func mustJSON(t testing.TB, value any) string {
	t.Helper()
	raw, err := state.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// decodeJSON decodes JSON text into a T.
func decodeJSON[T any](t testing.TB, text string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return v
}

// readJSONFile decodes the JSON file at path into a T.
func readJSONFile[T any](t testing.TB, path string) T {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return decodeJSON[T](t, string(data))
}

// assertJSONEqual fails unless got encodes to the same JSON value as the
// JSON text want (object key order aside).
func assertJSONEqual(t testing.TB, got any, want string) {
	t.Helper()
	text := mustJSON(t, got)
	if !reflect.DeepEqual(decodeJSON[any](t, text), decodeJSON[any](t, want)) {
		t.Fatalf("got  %s\nwant %s", text, want)
	}
}

// DataPath joins under the data directory.
func (c *Fixture) DataPath(parts ...string) string {
	return filepath.Join(append([]string{c.Data}, parts...)...)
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
	if err := p.Prepare(); err != nil {
		t.Fatal(err)
	}
	old := P
	P = p
	t.Cleanup(func() { P = old })
	return p
}

// holdLock takes the lock file at path for the test until the returned
// release is called.
func holdLock(t testing.TB, path string, wait bool) func() {
	t.Helper()
	release, err := lockFile(path, wait)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// lockHeld reports whether another holder has the lock file at path.
func lockHeld(t testing.TB, path string) bool {
	t.Helper()
	release, err := lockFile(path, false)
	if errors.Is(err, errLockHeld) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	release()
	return false
}

// Patch replaces *target with value for the test.
func Patch[T any](t testing.TB, target *T, value T) {
	old := *target
	*target = value
	t.Cleanup(func() { *target = old })
}

// patchStdin gives in-process code r as standard input for the test.
func patchStdin(t testing.TB, r io.Reader) {
	a := *app
	a.Stdin = r
	Patch(t, &app, &a)
}

// realTempDir is t.TempDir with symlinks and Windows short names resolved,
// so it compares equal to the paths the program computes.
func realTempDir(t testing.TB) string {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}
