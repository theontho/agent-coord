package prcoord

// Test doubles for the process environment: a Runner whose programs are Go
// functions, so unit tests run the CLI in-process without starting any
// external program.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// An Invocation is one call of a fake program.
type Invocation struct {
	Ctx            context.Context
	Args           []string
	Dir            string
	Env            []string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// runner is the runner that started this call, for fakes that run
	// further programs (ssh runs its remote command locally).
	runner *FakeRunner
}

// Getenv reads the call's environment.
func (inv *Invocation) Getenv(key string) string {
	v, _ := lookupEnv(inv.Env, key)
	return v
}

// Has reports whether the arguments contain arg.
func (inv *Invocation) Has(arg string) bool {
	for _, a := range inv.Args[1:] {
		if a == arg {
			return true
		}
	}
	return false
}

// After returns the argument following flag ("" if none).
func (inv *Invocation) After(flag string) string {
	for i, a := range inv.Args[:len(inv.Args)-1] {
		if a == flag {
			return inv.Args[i+1]
		}
	}
	return ""
}

// Prefix reports whether the arguments after the program start with want.
func (inv *Invocation) Prefix(want ...string) bool {
	args := inv.Args[1:]
	if len(args) < len(want) {
		return false
	}
	for i, w := range want {
		if args[i] != w {
			return false
		}
	}
	return true
}

// Printf writes to the call's stdout.
func (inv *Invocation) Printf(format string, a ...any) { fmt.Fprintf(inv.Stdout, format, a...) }

// Errorf writes to the call's stderr.
func (inv *Invocation) Errorf(format string, a ...any) { fmt.Fprintf(inv.Stderr, format, a...) }

// Input reads all of stdin.
func (inv *Invocation) Input() string {
	b, _ := io.ReadAll(inv.Stdin)
	return string(b)
}

// Run runs argv through the same fake runner (as a shell would).
func (inv *Invocation) Run(argv ...string) int {
	code, err := RunCmd(inv.Ctx, inv.runner, &Cmd{Args: argv, Dir: inv.Dir, Env: inv.Env,
		Stdin: inv.Stdin, Stdout: inv.Stdout, Stderr: inv.Stderr})
	if err != nil {
		fmt.Fprintln(inv.Stderr, err)
		return 127
	}
	return code
}

// A Handler implements a fake program and returns its exit status.
type Handler func(inv *Invocation) int

// ExitTimeout, returned by a Handler, simulates a program that runs until
// the caller's timeout kills it.
const ExitTimeout = -1 << 20

// Reply is a Handler that prints stdout and exits with code.
func Reply(stdout string, code int) Handler {
	return func(inv *Invocation) int {
		io.WriteString(inv.Stdout, stdout)
		return code
	}
}

// FakeRunner is a Runner whose programs are Handlers, looked up by the
// exact program argument and then by its base name. It records every call.
type FakeRunner struct {
	mu       sync.Mutex
	handlers map[string]Handler
	calls    [][]string
	// Env is the environment calls inherit when a command sets none.
	Env []string
	// Fallback, if set, runs programs without a handler (the integration
	// suite's real programs).
	Fallback Runner
}

// NewFakeRunner returns a runner with no programs.
func NewFakeRunner() *FakeRunner { return &FakeRunner{handlers: map[string]Handler{}} }

// Handle installs h as program name (replacing any previous one).
func (f *FakeRunner) Handle(name string, h Handler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[name] = h
}

// Remove uninstalls program name.
func (f *FakeRunner) Remove(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.handlers, name)
}

// Calls returns the argv of every call so far.
func (f *FakeRunner) Calls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.calls...)
}

// CallsTo returns the calls of program name (by base name).
func (f *FakeRunner) CallsTo(name string) [][]string {
	var out [][]string
	for _, c := range f.Calls() {
		if filepath.Base(c[0]) == name {
			out = append(out, c)
		}
	}
	return out
}

func (f *FakeRunner) lookup(prog string) (Handler, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h, ok := f.handlers[prog]; ok {
		return h, true
	}
	h, ok := f.handlers[filepath.Base(prog)]
	return h, ok
}

// Start implements Runner. The program runs to completion before Start
// returns, so in-process tests stay sequential and deterministic.
func (f *FakeRunner) Start(ctx context.Context, c *Cmd) (Process, error) {
	if len(c.Args) == 0 {
		return nil, fmt.Errorf("empty command")
	}
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), c.Args...))
	f.mu.Unlock()
	h, ok := f.lookup(c.Args[0])
	if !ok && f.Fallback != nil {
		if c.Env == nil {
			c2 := *c
			c2.Env = f.Env
			c = &c2
		}
		return f.Fallback.Start(ctx, c)
	}
	if !ok {
		if strings.ContainsRune(c.Args[0], '/') {
			return nil, &os.PathError{Op: "stat", Path: c.Args[0], Err: os.ErrNotExist}
		}
		return nil, &exec.Error{Name: c.Args[0], Err: exec.ErrNotFound}
	}
	inv := &Invocation{Ctx: ctx, Args: c.Args, Dir: c.Dir, Env: c.Env, Stdin: c.Stdin,
		Stdout: c.Stdout, Stderr: c.Stderr, runner: f}
	if inv.Env == nil {
		inv.Env = f.Env
	}
	if inv.Stdin == nil {
		inv.Stdin = strings.NewReader("")
	}
	if inv.Stdout == nil {
		inv.Stdout = io.Discard
	}
	if inv.Stderr == nil {
		inv.Stderr = io.Discard
	}
	p := &fakeProcess{pid: 4242}
	p.code = h(inv)
	if p.code == ExitTimeout {
		p.code, p.err = -9, fmt.Errorf("%s: %w", c.Args[0], context.DeadlineExceeded)
	} else if err := ctx.Err(); err != nil {
		p.err = fmt.Errorf("%s: %w", c.Args[0], err)
	}
	return p, nil
}

type fakeProcess struct {
	pid  int
	code int
	err  error
}

func (p *fakeProcess) Pid() int                   { return p.pid }
func (p *fakeProcess) Wait() (int, error)         { return p.code, p.err }
func (p *fakeProcess) Signal(sig os.Signal) error { return nil }

// FakeClock is a clock whose Sleep advances time instantly.
type FakeClock struct {
	mu    sync.Mutex
	now   time.Time
	slept time.Duration
	// Limit, if positive, bounds the total time slept: a program that
	// waits longer is stuck, and Sleep panics instead of spinning forever.
	Limit time.Duration
}

// NewFakeClock returns a clock starting at start.
func NewFakeClock(start time.Time) *FakeClock { return &FakeClock{now: start} }

// Now implements Clock.
func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Sleep implements Clock by advancing the time. Like a real clock it
// always moves forward a little, so a loop that sleeps the (rounded-down)
// time left before a deadline still reaches it.
func (c *FakeClock) Sleep(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d = max(d, time.Microsecond)
	c.now = c.now.Add(d)
	c.slept += d
	if c.Limit > 0 && c.slept > c.Limit {
		panic(fmt.Sprintf("fake clock: slept %s, more than the %s limit", c.slept, c.Limit))
	}
}

// After implements Clock: it advances the time like Sleep and returns a
// channel that is ready at once.
func (c *FakeClock) After(d time.Duration) <-chan time.Time {
	c.Sleep(d)
	ch := make(chan time.Time, 1)
	ch <- c.Now()
	return ch
}

// ---- shell-like helpers for fakes ----

// shellFake is a Handler for `sh -c SCRIPT` style commands that only need
// the script text: it calls fn with the script.
func shellArgs(inv *Invocation) string {
	if len(inv.Args) >= 3 && inv.Args[1] == "-c" {
		return inv.Args[2]
	}
	return ""
}

// TestFakeRunnerReportsMissingPrograms keeps FileNotFoundError mapping.
func TestFakeRunnerReportsMissingPrograms(t *testing.T) {
	t.Parallel()
	f := NewFakeRunner()
	_, err := f.Start(context.Background(), &Cmd{Args: []string{"nope"}})
	if err == nil || !strings.Contains(err.Error(), "executable file not found") {
		t.Fatalf("err %v", err)
	}
	f.Handle("echo", Reply("hi\n", 3))
	var out strings.Builder
	code, err := RunCmd(context.Background(), f, &Cmd{Args: []string{"/bin/echo"}, Stdout: &out})
	if code != 3 || err != nil || out.String() != "hi\n" {
		t.Fatalf("%d %v %q", code, err, out.String())
	}
}

// A Rule answers calls whose space-joined arguments contain Contains.
type Rule struct {
	Contains string
	Stdout   string
	Code     int
}

// Rules is a Handler answering with the first matching Rule (like a shell
// `case "$*" in *pattern*)`); unmatched calls exit 1.
func Rules(rules ...Rule) Handler {
	return func(inv *Invocation) int {
		joined := strings.Join(inv.Args[1:], " ")
		for _, r := range rules {
			if strings.Contains(joined, r.Contains) {
				io.WriteString(inv.Stdout, r.Stdout)
				return r.Code
			}
		}
		return 1
	}
}

// shellWords is an ssh invocation's remote command (its last argument)
// split into words; nil, with an error message, when it does not split.
func shellWords(inv *Invocation) []string {
	words, err := shlexSplit(inv.Args[len(inv.Args)-1])
	if err != nil {
		inv.Errorf("fake ssh: %v\n", err)
	}
	if len(words) > 6 && words[0] == "sh" && words[2] == remoteJobStart {
		words = words[6:] // after `sh -c SCRIPT pr-coord ID &&`
	}
	return words
}

// shlexSplit splits s into words like a POSIX shell (no comments).
func shlexSplit(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			inWord = true
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("no closing quotation")
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
		case c == '"':
			inWord = true
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\\\"$`\n", s[i+1]) >= 0 {
					i++
				}
				cur.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, errors.New("no closing quotation")
			}
		case c == '\\':
			inWord = true
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			} else {
				return nil, errors.New("no escaped character")
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			inWord = true
			cur.WriteByte(c)
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out, nil
}
