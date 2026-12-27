package prcoord

// Shared primitives: subprocesses, gh, JSON files, locks,
// question queues and time formatting.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// ---- subprocess ----

// Proc is a finished command: its arguments, exit status and output.
type Proc struct {
	Args           []string
	Code           int
	Stdout, Stderr string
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
	Stdin   io.Reader     // standard input when Input is empty (none when nil)
	Timeout time.Duration // none when zero
	// Group runs the program in its own process group, which a timeout or
	// cancellation ends as a whole: for long commands that start others.
	Group bool
}

// runCaptureIn is runCapture with a directory and standard input.
func runCaptureIn(ctx context.Context, argv []string, o CmdOpts) (*Proc, error) {
	var stdout, stderr bytes.Buffer
	code, err := runCmdOpts(ctx, argv, o, &stdout, &stderr)
	if err != nil {
		return nil, err
	}
	if code != 0 && argv[0] == "gh" && strings.Contains(strings.ToLower(stderr.String()), "rate limit") {
		githubLimited()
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
	if o.Input == "" && o.Stdin == nil {
		if code, handled, err := tryGhAPIHTTP(ctx, argv, stdout, stderr); handled {
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					return code, &TimeoutError{Argv: argv, Timeout: o.Timeout}
				}
				return code, fmt.Errorf("%s: %w", argv[0], err)
			}
			return code, nil
		}
	}
	c := &Cmd{Args: argv, Dir: o.Dir, Stdout: stdout, Stderr: stderr, NewSession: o.Group}
	if o.Input != "" {
		c.Stdin = strings.NewReader(o.Input)
	} else if o.Stdin != nil {
		c.Stdin = o.Stdin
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
	msg := fmt.Sprintf("%s: exit status %d", commandLine(e.Argv), e.Code)
	if e.Code < 0 {
		msg = fmt.Sprintf("%s: killed by signal %d", commandLine(e.Argv), -e.Code)
	}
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

// signalContext returns a context that an interrupt, SIGTERM or a hang-up
// (unless ignored, as under nohup) cancels, for long-running commands; they
// then stop and exit with status 130.
func signalContext() (context.Context, context.CancelFunc) {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	return signal.NotifyContext(context.Background(), signals...)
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

// cliExecutable returns the executable path for re-invoking pr-coord. If
// app.Executable is an explicit path that no longer exists on disk (e.g. a
// pruned versioned binary directory), it falls back to PATH / ~/.local/bin
// without mutating shared global state.
func cliExecutable() string {
	exe := app.Executable
	if strings.ContainsRune(exe, '/') || strings.ContainsRune(exe, os.PathSeparator) {
		if _, err := os.Stat(exe); errors.Is(err, os.ErrNotExist) {
			if found, lerr := lookPath("pr-coord", app.Environ); lerr == nil && found != "" {
				return found
			}
			if home := app.HomeDir(); home != "" {
				fallback := filepath.Join(home, ".local", "bin", prCoordBinaryName())
				if fi, serr := os.Stat(fallback); serr == nil && !fi.IsDir() && (runtime.GOOS == "windows" || fi.Mode()&0o111 != 0) {
					return fallback
				}
			}
		}
	}
	return exe
}

// CLI is the argv to re-invoke this program for the selected project. The
// free-text argument of log and headline follows "--", so text starting
// with "-" is not taken for a flag.
func CLI(args ...string) []string {
	argv := []string{cliExecutable(), "--project", P.Name, "--config", P.ConfigFile, "--data-dir", P.Data}
	if len(args) > 0 && (args[0] == "log" || args[0] == "headline") && !slices.Contains(args, "--") {
		return append(append(append(argv, args[0]), "--"), args[1:]...)
	}
	return append(argv, args...)
}

// ---- files ----

// readOptionalJSON decodes the JSON file at path into v; a missing file
// leaves v unchanged.
func readOptionalJSON(path string, v any) error {
	if err := state.ReadJSON(path, v); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Exists reports whether path exists (following symlinks).
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// IsSymlink reports whether path is a symbolic link.
func IsSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// IsFile reports whether path is a regular file (following symlinks).
func IsFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// IsDir reports whether path is a directory (following symlinks).
func IsDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// UUID4Hex is a random (version 4) UUID as 32 hex digits.
func UUID4Hex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return hex.EncodeToString(b[:])
}

// ---- locks ----

// lockFile takes an exclusive flock on path and returns its release
// function. Without wait it fails at once (errLockHeld) when the lock is
// held.
func lockFile(path string, wait bool) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666) // Windows LockFileEx needs read or write access, not append-only
	if err != nil {
		return nil, err
	}
	if err := flock(f, wait); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// errLockHeld reports a lock held by another process.
var errLockHeld = errors.New("lock is held by another process")

// questionsPath is the owner's question queue, or the coordinator's queue
// of agents' questions.
func questionsPath(agent bool) string { return questionsPathInDir(P.Data, agent) }

func questionsPathInDir(dataDir string, agent bool) string {
	if agent {
		return filepath.Join(dataDir, "agent_questions.json")
	}
	return filepath.Join(dataDir, "questions.json")
}

// updateQuestions updates a question queue under its lock; update returns
// the new rows and whether to save them.
func updateQuestions(agent bool, update func(rows []state.Question) ([]state.Question, bool)) error {
	return updateQuestionsInDir(P.Data, agent, update)
}

// updateQuestionsInDir updates a question queue in dataDir under its lock;
// update returns the new rows and whether to save them.
func updateQuestionsInDir(dataDir string, agent bool, update func(rows []state.Question) ([]state.Question, bool)) error {
	path := questionsPathInDir(dataDir, agent)
	release, err := lockFile(filepath.Join(dataDir, "locks", filepath.Base(path)+".lock"), true)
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

// ---- time ----

// Now is the local time as "YYYY-MM-DD HH:MM".
func Now() string { return Strftime("%Y-%m-%d %H:%M", app.Clock.Now()) }

// UnixNow is the current Unix time in seconds.
func UnixNow() float64 { return float64(app.Clock.Now().UnixNano()) / 1e9 }

// FromUnix converts Unix seconds to local time.
func FromUnix(ts float64) time.Time {
	sec := int64(ts)
	return time.Unix(sec, int64((ts-float64(sec))*1e9))
}

// Strftime formats t with C strftime directives.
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

// UTCNowISO is the current UTC time as "YYYY-MM-DDTHH:MM:SSZ".
func UTCNowISO() string { return Strftime("%Y-%m-%dT%H:%M:%SZ", app.Clock.Now().UTC()) }

// IsoFormat is t in ISO 8601 with its offset (microseconds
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

// ParseISO parses the ISO 8601 forms GitHub and the tool
// write ("Z" accepted as UTC). Naive values are returned as UTC with
// naive=true.
func ParseISO(s string) (t time.Time, naive bool, ok bool) {
	if v, isNaive, parsed := parseISOFast(s); parsed {
		return v, isNaive, true
	}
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

func parseISOFast(s string) (time.Time, bool, bool) {
	n := len(s)
	if n < 16 || s[4] != '-' || s[7] != '-' || (s[10] != 'T' && s[10] != ' ') || s[13] != ':' {
		return time.Time{}, false, false
	}
	y, ok1 := parse4Digits(s[0:4])
	mo, ok2 := parse2Digits(s[5:7])
	d, ok3 := parse2Digits(s[8:10])
	h, ok4 := parse2Digits(s[11:13])
	mi, ok5 := parse2Digits(s[14:16])
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 {
		return time.Time{}, false, false
	}
	if n == 16 {
		v := time.Date(y, time.Month(mo), d, h, mi, 0, 0, time.UTC)
		if int(v.Month()) != mo || v.Day() != d {
			return time.Time{}, false, false
		}
		return v, true, true
	}
	if n < 19 || s[16] != ':' {
		return time.Time{}, false, false
	}
	sec, ok6 := parse2Digits(s[17:19])
	if !ok6 || sec > 59 {
		return time.Time{}, false, false
	}
	pos := 19
	nsec := 0
	if pos < n && s[pos] == '.' {
		pos++
		fracStart := pos
		mul := 100_000_000
		for pos < n && s[pos] >= '0' && s[pos] <= '9' {
			if mul == 0 {
				return time.Time{}, false, false
			}
			nsec += int(s[pos]-'0') * mul
			mul /= 10
			pos++
		}
		if pos == fracStart {
			return time.Time{}, false, false
		}
	}
	naive := false
	loc := time.UTC
	switch {
	case pos == n:
		naive = true
	case pos == n-1 && s[pos] == 'Z':
	case n-pos == 6 && (s[pos] == '+' || s[pos] == '-') && s[pos+3] == ':':
		oh, okH := parse2Digits(s[pos+1 : pos+3])
		om, okM := parse2Digits(s[pos+4 : pos+6])
		if !okH || !okM || oh > 23 || om > 59 {
			return time.Time{}, false, false
		}
		off := (oh*60 + om) * 60
		if s[pos] == '-' {
			off = -off
		}
		if off != 0 {
			loc = time.FixedZone("", off)
		}
	default:
		return time.Time{}, false, false
	}
	v := time.Date(y, time.Month(mo), d, h, mi, sec, nsec, loc)
	if int(v.Month()) != mo || v.Day() != d {
		return time.Time{}, false, false
	}
	return v, naive, true
}

func parse2Digits(s string) (int, bool) {
	a, b := s[0]-'0', s[1]-'0'
	if a > 9 || b > 9 {
		return 0, false
	}
	return int(a)*10 + int(b), true
}

func parse4Digits(s string) (int, bool) {
	hi, ok1 := parse2Digits(s[0:2])
	lo, ok2 := parse2Digits(s[2:4])
	if !ok1 || !ok2 {
		return 0, false
	}
	return hi*100 + lo, true
}

// firstPoolErr returns the first non-nil error from errs, preferring root errors
// over synthetic context.Canceled from sibling cancellation when parentCtx is still active.
func firstPoolErr(parentCtx context.Context, errs ...error) error {
	var fallback error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if fallback == nil {
			fallback = err
		}
		if parentCtx.Err() != nil || !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return fallback
}
