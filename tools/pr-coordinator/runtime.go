package main

// Shared primitives: subprocesses, gh, JSON files, locks,
// question queues and time formatting.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

var (
	errNotExist   = fs.ErrNotExist
	errExist      = fs.ErrExist
	errPermission = fs.ErrPermission
)

// ---- subprocess ----

// RunOpts mirrors the subprocess.run keyword arguments used by the tool.
type RunOpts struct {
	Cwd     string
	Env     []string // full environment; nil inherits
	Input   *string  // text for stdin (input=...)
	DevNull bool     // stdin=DEVNULL
	Stdin   io.Reader
	// Capture is capture_output=True. Discard sends stdout/stderr to DEVNULL.
	Capture, Discard bool
	// CaptureStdout captures only stdout (stdout=PIPE); stderr is inherited
	// unless StderrToStdout or DiscardStderr.
	CaptureStdout  bool
	DiscardStderr  bool
	StderrToStdout bool
	Stdout, Stderr io.Writer
	Timeout        float64 // seconds; 0 means none
	Check          bool
	NewSession     bool
}

// Proc is a CompletedProcess.
type Proc struct {
	Args           []string
	Code           int
	Stdout, Stderr string
}

// Run is subprocess.run. It raises FileNotFoundError/OSError when the
// program cannot start, TimeoutExpired on timeout, and CalledProcessError
// for a nonzero exit when Check is set.
func Run(argv []string, o RunOpts) *Proc { return runHook(argv, o) }

// runHook lets tests replace every subprocess call (mock.patch of
// subprocess.run); modules that tests patch individually use their own
// package-level function variables.
var runHook = runProcess

func runProcess(argv []string, o RunOpts) *Proc {
	if len(argv) == 0 {
		panic(&PyErr{Type: "IndexError", Msg: "list index out of range"})
	}
	ctx := context.Background()
	var cancel context.CancelFunc = func() {}
	if o.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(o.Timeout*float64(time.Second)))
	}
	defer cancel()
	c := &Cmd{Args: argv, Dir: o.Cwd, Env: o.Env, NewSession: o.NewSession}
	switch {
	case o.Input != nil:
		c.Stdin = strings.NewReader(*o.Input)
	case o.Stdin != nil:
		c.Stdin = o.Stdin
	case o.DevNull:
	default:
		c.Stdin = app.Stdin
	}
	var stdout, stderr bytes.Buffer
	switch {
	case o.Capture || o.CaptureStdout:
		c.Stdout = &stdout
	case o.Discard:
	case o.Stdout != nil:
		c.Stdout = o.Stdout
	default:
		c.Stdout = app.Stdout
	}
	switch {
	case o.StderrToStdout:
		c.Stderr = c.Stdout
	case o.Capture:
		c.Stderr = &stderr
	case o.Discard || o.DiscardStderr:
	case o.Stderr != nil:
		c.Stderr = o.Stderr
	default:
		c.Stderr = app.Stderr
	}
	proc, err := app.Runner.Start(ctx, c)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			panic(&PyErr{Type: "FileNotFoundError", Msg: err.Error(), Cause: err})
		}
		panic(FromOSError(err, argv[0]))
	}
	code, err := proc.Wait()
	p := &Proc{Args: argv, Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
	if o.StderrToStdout && (o.Capture || o.CaptureStdout) {
		p.Stderr = ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		panic(&PyErr{Type: "TimeoutExpired", Cmd: argv, Output: p.Stdout, Stderr: p.Stderr,
			Msg: fmt.Sprintf("%s: timed out after %s", commandLine(argv), time.Duration(o.Timeout*float64(time.Second)))})
	}
	if err != nil {
		panic(FromOSError(err, argv[0]))
	}
	if o.Check && p.Code != 0 {
		panic(CalledProcessError(p))
	}
	return p
}

// CalledProcessError builds the exception for a failed Proc.
func CalledProcessError(p *Proc) *PyErr {
	var msg string
	if p.Code < 0 {
		msg = fmt.Sprintf("%s: killed by signal %d", commandLine(p.Args), -p.Code)
	} else {
		msg = fmt.Sprintf("%s: exit status %d", commandLine(p.Args), p.Code)
	}
	return &PyErr{Type: "CalledProcessError", Msg: msg, Code: p.Code, Cmd: p.Args, Output: p.Stdout, Stderr: p.Stderr}
}

// commandLine is argv as a shell-quoted line for messages (long
// arguments, such as scripts, are elided).
func commandLine(argv []string) string {
	short := make([]string, len(argv))
	for i, a := range argv {
		if len(a) > 80 {
			a = a[:77] + "..."
		}
		short[i] = a
	}
	return ShlexJoin(short)
}

// exitCode is the exit status, or the negated signal number when killed.
func exitCode(ps *os.ProcessState) int {
	if ps == nil {
		return -1
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return ps.ExitCode()
}

// runCapture runs argv with no input and returns its exit status and
// output. It fails only when the program cannot start, times out (after
// timeout, if positive) or ctx ends; a nonzero exit is not an error.
func runCapture(ctx context.Context, argv []string, timeout time.Duration) (*Proc, error) {
	return runCaptureIn(ctx, argv, CmdOpts{Timeout: timeout})
}

// CmdOpts are the optional settings of runCaptureIn and runInherit.
type CmdOpts struct {
	Dir     string
	Input   string        // standard input (none when empty)
	Timeout time.Duration // none when zero
}

// runCaptureIn is runCapture with a directory and standard input.
func runCaptureIn(ctx context.Context, argv []string, o CmdOpts) (*Proc, error) {
	var stdout, stderr bytes.Buffer
	code, err := runCmdOpts(ctx, argv, o, &stdout, &stderr)
	if err != nil {
		return nil, err
	}
	return &Proc{Args: argv, Code: code, Stdout: stdout.String(), Stderr: stderr.String()}, nil
}

// runInherit runs argv with the invocation's standard output and error
// and returns its exit status; like runCapture, a nonzero exit is not an
// error.
func runInherit(ctx context.Context, argv []string, o CmdOpts) (int, error) {
	return runCmdOpts(ctx, argv, o, app.Stdout, app.Stderr)
}

// runChecked is runInherit failing with an *ExitError on a nonzero exit.
func runChecked(ctx context.Context, argv []string, o CmdOpts) error {
	code, err := runInherit(ctx, argv, o)
	if err == nil && code != 0 {
		err = &ExitError{Argv: argv, Code: code}
	}
	return err
}

func runCmdOpts(ctx context.Context, argv []string, o CmdOpts, stdout, stderr io.Writer) (int, error) {
	if o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Timeout)
		defer cancel()
	}
	c := &Cmd{Args: argv, Dir: o.Dir, Stdout: stdout, Stderr: stderr}
	if o.Input != "" {
		c.Stdin = strings.NewReader(o.Input)
	}
	code, err := RunCmd(ctx, app.Runner, c)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return code, &TimeoutError{Argv: argv, Timeout: o.Timeout}
		}
		return code, fmt.Errorf("%s: %w", argv[0], err)
	}
	return code, nil
}

// ExitError reports a command that exited with a failure status; the
// message ends with its standard error, if captured.
type ExitError struct {
	Argv   []string
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	msg := CalledProcessError(&Proc{Args: e.Argv, Code: e.Code}).Msg
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += ": " + s
	}
	return msg
}

// checkExit returns p's *ExitError when it failed.
func checkExit(p *Proc) error {
	if p.Code != 0 {
		return &ExitError{Argv: p.Args, Code: p.Code, Stderr: p.Stderr}
	}
	return nil
}

// TimeoutError reports a command that did not finish in time; it matches
// context.DeadlineExceeded.
type TimeoutError struct {
	Argv    []string
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("%s: timed out after %s", commandLine(e.Argv), e.Timeout)
}

func (e *TimeoutError) Is(target error) bool { return target == context.DeadlineExceeded }

// sleepContext waits d unless ctx ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-app.Clock.After(d):
		return nil
	}
}

// seconds converts a configured number of seconds.
func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// signalContext returns a context that an interrupt or SIGTERM cancels,
// for long-running commands; they then stop and exit with status 130.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// commandFailed reports a command's error and returns its exit status:
// 130 once ctx was cancelled, else 1.
func commandFailed(ctx context.Context, err error) int {
	if ctx.Err() != nil {
		return 130
	}
	fmt.Fprintf(app.Stderr, "pr-coord: %v\n", err)
	return 1
}

// ---- gh ----

// GhArgv adds --repo to repository-scoped gh commands.
func GhArgv(args ...string) []string {
	if len(args) > 0 && (args[0] == "pr" || args[0] == "run" || args[0] == "workflow") {
		return append(append([]string{"gh"}, args...), "--repo", P.Repo)
	}
	return append([]string{"gh"}, args...)
}

// Gh runs gh with the given options.
func Gh(o RunOpts, args ...string) *Proc { return Run(GhArgv(args...), o) }

// CLI is the argv to re-invoke this program for the selected project. The
// free-text argument of log and headline follows "--", so text starting
// with "-" is not taken for a flag.
func CLI(args ...string) []string {
	argv := []string{app.Executable, "--project", P.Name, "--config", P.ConfigFile, "--data-dir", P.Data}
	if len(args) > 0 && (args[0] == "log" || args[0] == "headline") && !slices.Contains(args, "--") {
		return append(append(append(argv, args[0]), "--"), args[1:]...)
	}
	return append(argv, args...)
}

// ---- files ----

// Load is runtime.load: parsed JSON, or def on any read or parse error.
func Load(path string, def any) any {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return def
	}
	v, perr := JSONLoads(data)
	if perr != nil {
		return def
	}
	return v
}

// LoadMap loads a JSON object (or an empty Map).
func LoadMap(path string) *Map {
	if m, ok := Load(path, nil).(*Map); ok {
		return m
	}
	return NewMap()
}

// LoadList loads a JSON array (or an empty list).
func LoadList(path string) []any {
	if l, ok := Load(path, nil).([]any); ok {
		return l
	}
	return []any{}
}

// AtomicText writes data through a private temporary file and rename.
func AtomicText(path, data string) {
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+UUID4Hex())
	defer os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		panic(FromOSError(err, tmp))
	}
	_, werr := f.WriteString(data)
	cerr := f.Close()
	Check(werr)
	Check(cerr)
	if err := os.Rename(tmp, path); err != nil {
		panic(FromOSError(err, tmp))
	}
}

// Save writes json.dumps(data, indent=1) atomically.
func Save(path string, data any) { AtomicText(path, JSONIndent(data, 1)) }

// saveJSON writes v to path as JSON indented by one space, through a
// temporary file and rename.
func saveJSON(path string, v any) error {
	raw, err := state.Marshal(v)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	var b bytes.Buffer
	if err := json.Indent(&b, raw, "", " "); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return writeFileAtomic(path, b.Bytes())
}

// readJSON decodes the JSON file at path into v; a missing file is
// reported with fs.ErrNotExist.
func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// Exists is Path.exists() (following symlinks).
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// IsSymlink is Path.is_symlink().
func IsSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// IsFile is Path.is_file().
func IsFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// IsDir is Path.is_dir().
func IsDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// ReadText is Path.read_text(); raises on error.
func ReadText(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		panic(FromOSError(err, path))
	}
	return string(data)
}

// WriteText is Path.write_text().
func WriteText(path, text string) {
	if err := os.WriteFile(path, []byte(text), 0o666); err != nil {
		panic(FromOSError(err, path))
	}
}

// MkdirMode is Path.mkdir(mode, parents, exist_ok).
func MkdirMode(path string, mode os.FileMode, parents, existOK bool) {
	var err error
	if parents {
		if existOK || !Exists(path) {
			err = os.MkdirAll(path, mode)
		} else {
			err = &fs.PathError{Op: "mkdir", Path: path, Err: fs.ErrExist}
		}
	} else {
		err = os.Mkdir(path, mode)
		if err != nil && existOK && os.IsExist(err) && IsDir(path) {
			err = nil
		}
	}
	if err != nil {
		panic(FromOSError(err, path))
	}
}

// Unlink is Path.unlink(missing_ok=True).
func Unlink(path string) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		panic(FromOSError(err, path))
	}
}

// UUID4Hex is uuid4().hex.
func UUID4Hex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return hex.EncodeToString(b[:])
}

// ---- locks ----

// Locked takes an exclusive flock on DATA/locks/NAME and returns the release
// function. Without wait it raises BlockingIOError when the lock is held.
func Locked(name string, wait bool, data string) func() {
	if data == "" {
		data = P.Data
	}
	return LockPath(filepath.Join(data, "locks", name), wait)
}

// LockPath takes an exclusive flock on an arbitrary lock file.
func LockPath(path string, wait bool) func() {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666) // Windows LockFileEx needs read or write access, not append-only
	if err != nil {
		panic(FromOSError(err, path))
	}
	if err := flock(f, wait); err != nil {
		f.Close()
		panic(err)
	}
	return func() { f.Close() }
}

// lockFile takes an exclusive flock on path and returns its release
// function. Without wait it fails at once (errLockHeld) when the lock is
// held.
func lockFile(path string, wait bool) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666) // Windows LockFileEx needs read or write access, not append-only
	if err != nil {
		return nil, err
	}
	if perr := flock(f, wait); perr != nil {
		f.Close()
		if perr.IsA("BlockingIOError") {
			return nil, fmt.Errorf("%w: %s", errLockHeld, path)
		}
		return nil, perr
	}
	return func() { f.Close() }, nil
}

// errLockHeld reports a lock held by another process.
var errLockHeld = errors.New("lock is held by another process")

// WithLock runs fn holding the lock.
func WithLock(name string, wait bool, data string, fn func()) {
	release := Locked(name, wait, data)
	defer release()
	fn()
}

// questionsPath is the owner's question queue, or the coordinator's queue
// of agents' questions.
func questionsPath(agent bool) string {
	if agent {
		return filepath.Join(P.Data, "agent_questions.json")
	}
	return filepath.Join(P.Data, "questions.json")
}

// updateQuestions updates a question queue under its lock; update returns
// the new rows and whether to save them.
func updateQuestions(agent bool, update func(rows []state.Question) ([]state.Question, bool)) error {
	path := questionsPath(agent)
	release, err := lockFile(filepath.Join(P.Data, "locks", filepath.Base(path)+".lock"), true)
	if err != nil {
		return err
	}
	defer release()
	rows, err := state.LoadQuestions(path)
	if err != nil {
		return err
	}
	if rows, save := update(rows); save {
		return state.SaveQuestions(path, rows)
	}
	return nil
}

// statePath is the dashboard state, state.json.
func statePath() string { return filepath.Join(P.Data, "state.json") }

// loadState reads state.json without its lock (for readers).
func loadState() (*state.State, error) { return state.Load(statePath()) }

// updateState runs update on state.json under its lock and saves the
// result unless update fails.
func updateState(update func(*state.State) error) error {
	release, err := lockFile(filepath.Join(P.Data, "state.lock"), true)
	if err != nil {
		return err
	}
	defer release()
	s, err := state.Load(statePath())
	if err != nil {
		return err
	}
	if err := update(s); err != nil {
		return err
	}
	return state.Save(statePath(), s)
}

// AgentCoordStatus reads live reservations (agent-coord status --json).
func AgentCoordStatus(runner func([]string, RunOpts) *Proc) *Map {
	if runner == nil {
		runner = Run
	}
	var status *Map
	Try(func() {
		r := runner([]string{"agent-coord", "status", "--json"}, RunOpts{DevNull: true, Capture: true, Timeout: 10})
		if r.Code == 0 {
			if v, err := JSONLoadsString(r.Stdout); err == nil {
				status, _ = v.(*Map)
			}
		}
	}, "OSError", "TimeoutExpired", "ValueError")
	if status == nil {
		return NewMap()
	}
	return status
}

// ---- time ----

// Now is coord.now(): local "%Y-%m-%d %H:%M".
func Now() string { return Strftime("%Y-%m-%d %H:%M", app.Clock.Now()) }

// UnixNow is time.time().
func UnixNow() float64 { return float64(app.Clock.Now().UnixNano()) / 1e9 }

// FromUnix converts a time.time() value to local time.
func FromUnix(ts float64) time.Time {
	sec := int64(ts)
	return time.Unix(sec, int64((ts-float64(sec))*1e9))
}

// Strftime formats t with C strftime directives (as Python's time.strftime
// and datetime.strftime do on POSIX).
func Strftime(format string, t time.Time) string {
	var b strings.Builder
	for i := 0; i < len(format); i++ {
		c := format[i]
		if c != '%' || i+1 == len(format) {
			b.WriteByte(c)
			continue
		}
		i++
		switch format[i] {
		case 'Y':
			fmt.Fprintf(&b, "%04d", t.Year())
		case 'y':
			fmt.Fprintf(&b, "%02d", t.Year()%100)
		case 'm':
			fmt.Fprintf(&b, "%02d", int(t.Month()))
		case 'd':
			fmt.Fprintf(&b, "%02d", t.Day())
		case 'e':
			fmt.Fprintf(&b, "%2d", t.Day())
		case 'H':
			fmt.Fprintf(&b, "%02d", t.Hour())
		case 'I':
			h := t.Hour() % 12
			if h == 0 {
				h = 12
			}
			fmt.Fprintf(&b, "%02d", h)
		case 'M':
			fmt.Fprintf(&b, "%02d", t.Minute())
		case 'S':
			fmt.Fprintf(&b, "%02d", t.Second())
		case 'f':
			fmt.Fprintf(&b, "%06d", t.Nanosecond()/1000)
		case 'p':
			if t.Hour() < 12 {
				b.WriteString("AM")
			} else {
				b.WriteString("PM")
			}
		case 'a':
			b.WriteString(t.Weekday().String()[:3])
		case 'A':
			b.WriteString(t.Weekday().String())
		case 'b', 'h':
			b.WriteString(t.Month().String()[:3])
		case 'B':
			b.WriteString(t.Month().String())
		case 'j':
			fmt.Fprintf(&b, "%03d", t.YearDay())
		case 'Z':
			name, _ := t.Zone()
			b.WriteString(name)
		case 'z':
			_, off := t.Zone()
			sign := '+'
			if off < 0 {
				sign, off = '-', -off
			}
			fmt.Fprintf(&b, "%c%02d%02d", sign, off/3600, off%3600/60)
		case 'G':
			y, _ := t.ISOWeek()
			fmt.Fprintf(&b, "%04d", y)
		case 'V':
			_, w := t.ISOWeek()
			fmt.Fprintf(&b, "%02d", w)
		case 'u':
			wd := int(t.Weekday())
			if wd == 0 {
				wd = 7
			}
			fmt.Fprintf(&b, "%d", wd)
		case 'w':
			fmt.Fprintf(&b, "%d", int(t.Weekday()))
		case 's':
			fmt.Fprintf(&b, "%d", t.Unix())
		case 'F':
			b.WriteString(Strftime("%Y-%m-%d", t))
		case 'T':
			b.WriteString(Strftime("%H:%M:%S", t))
		case 'R':
			b.WriteString(Strftime("%H:%M", t))
		case '%':
			b.WriteByte('%')
		default:
			b.WriteByte('%')
			b.WriteByte(format[i])
		}
	}
	return b.String()
}

// UTCNowISO is time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()).
func UTCNowISO() string { return Strftime("%Y-%m-%dT%H:%M:%SZ", app.Clock.Now().UTC()) }

// IsoFormat is datetime.isoformat() for an aware datetime (microseconds
// omitted when zero; offset as +HH:MM).
func IsoFormat(t time.Time) string {
	s := Strftime("%Y-%m-%dT%H:%M:%S", t)
	if us := t.Nanosecond() / 1000; us != 0 {
		s += fmt.Sprintf(".%06d", us)
	}
	_, off := t.Zone()
	sign := "+"
	if off < 0 {
		sign, off = "-", -off
	}
	return s + fmt.Sprintf("%s%02d:%02d", sign, off/3600, off%3600/60)
}

// ParseISO is datetime.fromisoformat for the forms GitHub and the tool
// write ("Z" accepted as UTC). Naive values are returned as UTC with
// naive=true.
func ParseISO(s string) (t time.Time, naive bool, ok bool) {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "Z") {
		s = s[:len(s)-1] + "+00:00"
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999-07:00", "2006-01-02T15:04:05-07:00", "2006-01-02T15:04-07:00",
		"2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05-07:00",
	} {
		if v, err := time.Parse(layout, s); err == nil {
			return v, false, true
		}
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05", "2006-01-02T15:04",
		"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02",
	} {
		if v, err := time.Parse(layout, s); err == nil {
			return v, true, true
		}
	}
	return time.Time{}, false, false
}
