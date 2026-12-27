package prcoord

// The process environment of one pr-coord invocation: standard streams,
// environment variables, external programs and the clock. main uses the real
// operating system; tests run the CLI in-process with fakes.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// App is the environment one invocation runs in.
type App struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// Environ is the environment as KEY=VALUE pairs; external programs
	// inherit it unless a command sets its own.
	Environ []string
	Runner  Runner
	Clock   Clock
	// Executable is the program re-invoked for sub-commands (CLI).
	Executable string
}

// app is the environment of the invocation in progress. run installs it
// for the duration of a call; in-process callers must not overlap.
var app = newOSApp(os.Environ(), os.Stdin, os.Stdout, os.Stderr)

func newOSApp(environ []string, stdin io.Reader, stdout, stderr io.Writer) *App {
	return &App{
		Stdin: stdin, Stdout: stdout, Stderr: stderr,
		Environ:    environ,
		Runner:     ExecRunner{},
		Clock:      SystemClock{},
		Executable: stableExecutable(environ),
	}
}

func prCoordBinaryName() string {
	if runtime.GOOS == "windows" {
		return "pr-coord.exe"
	}
	return "pr-coord"
}

func homeDirFromEnv(environ []string) string {
	key := "HOME"
	if runtime.GOOS == "windows" {
		key = "USERPROFILE"
	}
	if home, ok := lookupEnv(environ, key); ok && home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return home
}

// stableExecutable is this program's path as child invocations should run it:
// the launcher on PATH (~/.local/bin/pr-coord) when it leads to this binary,
// not the versioned file /proc/self/exe resolves to, which an update prunes.
func stableExecutable(environ []string) string {
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	return resolveStableExecutable(exe, environ)
}

func resolveStableExecutable(exe string, environ []string) string {
	candidates := []string{}
	if found, err := lookPath("pr-coord", environ); err == nil {
		candidates = append(candidates, found)
	}
	if home := homeDirFromEnv(environ); home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", prCoordBinaryName()))
		if runtime.GOOS == "windows" {
			candidates = append(candidates, filepath.Join(home, ".local", "bin", "pr-coord"))
		}
	}
	return stablePath(exe, candidates)
}

// stablePath is the first absolute candidate that resolves to the same file as
// exe, or exe itself.
func stablePath(exe string, candidates []string) string {
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return exe
	}
	for _, c := range candidates {
		if !filepath.IsAbs(c) {
			continue
		}
		if target, err := filepath.EvalSymlinks(c); err == nil && target == real {
			return c
		}
	}
	return exe
}

// Getenv returns the value of key in the invocation's environment.
func (a *App) Getenv(key string) string {
	v, _ := lookupEnv(a.Environ, key)
	return v
}

// HomeDir is the user's home directory ($HOME, or %USERPROFILE% on Windows).
func (a *App) HomeDir() string {
	return homeDirFromEnv(a.Environ)
}

func lookupEnv(environ []string, key string) (string, bool) {
	for i := len(environ) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(environ[i], "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// ---- external programs ----

// Cmd describes one external program invocation.
type Cmd struct {
	Args []string // program and arguments
	Dir  string
	Env  []string // nil: the invocation's environment
	// Nil streams read from an empty input and discard output.
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// NewSession starts the program in its own session (process group), so
	// Signal reaches its children too, and cancelling the start context ends
	// the whole group: SIGTERM, then SIGKILL after groupGrace.
	NewSession bool
}

// A Runner starts external programs.
type Runner interface {
	// Start starts c. Cancelling ctx kills the program. An error means
	// the program could not be started; it wraps exec.ErrNotFound or
	// fs.ErrNotExist when the program does not exist.
	Start(ctx context.Context, c *Cmd) (Process, error)
}

// A Process is a started program.
type Process interface {
	Pid() int
	// Wait waits for the program to exit and returns its exit status
	// (the negated signal number when a signal killed it). The error
	// wraps ctx.Err() when the start context ended first.
	Wait() (int, error)
	// Signal sends sig to the program (its process group with NewSession).
	Signal(sig os.Signal) error
}

// RunCmd starts c with r and waits for it.
func RunCmd(ctx context.Context, r Runner, c *Cmd) (int, error) {
	p, err := r.Start(ctx, c)
	if err != nil {
		return -1, err
	}
	return p.Wait()
}

// ExecRunner runs real programs with os/exec.
type ExecRunner struct{}

// groupGrace is how long a cancelled process group may take to stop.
var groupGrace = 10 * time.Second

func execGroupGrace(environ []string) time.Duration {
	if raw, ok := lookupEnv(environ, "PR_COORD_STOP_GRACE"); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(raw)); err == nil && d >= 0 {
			return d
		}
	}
	return groupGrace
}

func execWaitDelay(grace time.Duration) time.Duration {
	if grace <= 0 {
		return 10 * time.Millisecond
	}
	return grace
}

// Start implements Runner.
func (ExecRunner) Start(ctx context.Context, c *Cmd) (Process, error) {
	if len(c.Args) == 0 {
		return nil, errors.New("empty command")
	}
	env := c.Env
	if env == nil {
		env = app.Environ
	}
	path, err := lookPath(c.Args[0], env)
	if err != nil {
		return nil, err
	}
	grace := execGroupGrace(env)
	cmd := exec.CommandContext(ctx, path, c.Args[1:]...)
	cmd.Args[0] = c.Args[0]
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir, cmd.Env = c.Dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	started := make(chan struct{}) // p.group is set
	p := &execProcess{ctx: ctx, cmd: cmd, grace: grace}
	if c.NewSession {
		setNewSession(cmd)
		cmd.WaitDelay = execWaitDelay(grace)
		cmd.Cancel = func() error {
			<-started
			p.cancelled = time.Now()
			if p.group.signal(sigTERM) {
				return nil
			}
			return cmd.Process.Kill()
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if c.NewSession {
		p.group = startProcessGroup(cmd)
	}
	close(started)
	return p, nil
}

type execProcess struct {
	ctx       context.Context
	cmd       *exec.Cmd
	group     *processGroup
	cancelled time.Time // when the group was told to stop
	grace     time.Duration
}

func (p *execProcess) Pid() int { return p.cmd.Process.Pid }

func (p *execProcess) Wait() (int, error) {
	defer p.group.close()
	err := p.cmd.Wait()
	if ctxErr := p.ctx.Err(); ctxErr != nil {
		p.group.finish(p.cancelled.Add(p.grace))
		return exitCode(p.cmd.ProcessState), fmt.Errorf("%s: %w", p.cmd.Args[0], ctxErr)
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return exitCode(p.cmd.ProcessState), err
	}
	return exitCode(p.cmd.ProcessState), nil
}

func (p *execProcess) Signal(sig os.Signal) error {
	if s, ok := sig.(syscall.Signal); ok && p.group != nil && p.group.signal(s) {
		return nil
	}
	return p.cmd.Process.Signal(sig)
}

// lookPath finds a program like exec.LookPath, but on the PATH of env.
func lookPath(name string, env []string) (string, error) {
	if strings.ContainsRune(name, '/') || strings.ContainsRune(name, os.PathSeparator) {
		if _, err := os.Stat(name); err != nil {
			return "", err
		}
		return name, nil
	}
	path, ok := lookupEnv(env, "PATH")
	if !ok || path == os.Getenv("PATH") || runtime.GOOS == "windows" {
		return exec.LookPath(name)
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, name)
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// ---- clock ----

// A Clock tells and waits for time.
type Clock interface {
	Now() time.Time
	Sleep(d time.Duration)
	// After returns a channel that receives the time once d has passed.
	After(d time.Duration) <-chan time.Time
}

// SystemClock is the real clock.
type SystemClock struct{}

// Now implements Clock.
func (SystemClock) Now() time.Time { return time.Now() }

// Sleep implements Clock.
func (SystemClock) Sleep(d time.Duration) { time.Sleep(d) }

// After implements Clock.
func (SystemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// ---- entry point ----

// run runs one pr-coord invocation with the operating system's programs
// and clock and returns its exit status.
func run(ctx context.Context, args, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runApp(ctx, newOSApp(environ, stdin, stdout, stderr), args)
}

// runApp runs one invocation in a. It restores the previous invocation's
// state on return, so a sub-command may run in-process.
func runApp(ctx context.Context, a *App, args []string) int {
	saved := saveGlobals()
	defer saved.restore()
	app = a
	resetInvocationState()
	return runMain(ctx, args)
}

type globals struct {
	app     *App
	project *Project
}

func saveGlobals() globals {
	return globals{app, P}
}

func (g globals) restore() {
	app, P = g.app, g.project
}

// resetInvocationState clears per-process caches for a new invocation.
func resetInvocationState() {}

// flushStdout flushes standard output when it is a file.
func flushStdout() {
	if f, ok := app.Stdout.(interface{ Sync() error }); ok {
		_ = f.Sync()
	}
}
