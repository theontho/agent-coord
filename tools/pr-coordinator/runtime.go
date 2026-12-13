package main

// Shared primitives (runtime.py): subprocesses, gh, JSON files, locks,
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
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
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

// Out returns stdout (CompletedProcess.stdout).
func (p *Proc) Out() string { return p.Stdout }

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
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = o.Cwd
	cmd.Env = o.Env
	switch {
	case o.Input != nil:
		cmd.Stdin = strings.NewReader(*o.Input)
	case o.Stdin != nil:
		cmd.Stdin = o.Stdin
	case o.DevNull:
		cmd.Stdin = nil
	default:
		cmd.Stdin = os.Stdin
	}
	var stdout, stderr bytes.Buffer
	switch {
	case o.Capture || o.CaptureStdout:
		cmd.Stdout = &stdout
	case o.Discard:
		cmd.Stdout = nil
	case o.Stdout != nil:
		cmd.Stdout = o.Stdout
	default:
		cmd.Stdout = os.Stdout
	}
	switch {
	case o.StderrToStdout:
		cmd.Stderr = cmd.Stdout
	case o.Capture:
		cmd.Stderr = &stderr
	case o.Discard || o.DiscardStderr:
		cmd.Stderr = nil
	case o.Stderr != nil:
		cmd.Stderr = o.Stderr
	default:
		cmd.Stderr = os.Stderr
	}
	if o.NewSession {
		setNewSession(cmd)
	}
	if strings.ContainsRune(argv[0], os.PathSeparator) || strings.ContainsRune(argv[0], '/') {
		if _, err := os.Stat(argv[0]); err != nil {
			panic(FromOSError(err, argv[0]))
		}
	} else if _, err := exec.LookPath(argv[0]); err != nil {
		panic(&PyErr{Type: "FileNotFoundError", Msg: fmt.Sprintf("[Errno 2] No such file or directory: %s", pyStrRepr(argv[0])), Cause: err})
	}
	err := cmd.Run()
	p := &Proc{Args: argv, Stdout: stdout.String(), Stderr: stderr.String()}
	if o.StderrToStdout && (o.Capture || o.CaptureStdout) {
		p.Stderr = ""
	}
	if ctx.Err() == context.DeadlineExceeded {
		panic(&PyErr{Type: "TimeoutExpired", Cmd: argv, Output: p.Stdout, Stderr: p.Stderr,
			Msg: fmt.Sprintf("Command '%s' timed out after %s seconds", PyRepr(argv), pyNum(o.Timeout))})
	}
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			panic(FromOSError(err, argv[0]))
		}
	}
	p.Code = exitCode(cmd.ProcessState)
	if o.Check && p.Code != 0 {
		panic(CalledProcessError(p))
	}
	return p
}

// CalledProcessError builds the exception for a failed Proc.
func CalledProcessError(p *Proc) *PyErr {
	var msg string
	if p.Code < 0 {
		msg = fmt.Sprintf("Command '%s' died with %s.", PyRepr(p.Args), signalName(-p.Code))
	} else {
		msg = fmt.Sprintf("Command '%s' returned non-zero exit status %d.", PyRepr(p.Args), p.Code)
	}
	return &PyErr{Type: "CalledProcessError", Msg: msg, Code: p.Code, Cmd: p.Args, Output: p.Stdout, Stderr: p.Stderr}
}

func signalName(n int) string {
	names := map[int]string{1: "SIGHUP", 2: "SIGINT", 9: "SIGKILL", 15: "SIGTERM", 6: "SIGABRT", 11: "SIGSEGV", 13: "SIGPIPE"}
	if s, ok := names[n]; ok {
		return "<Signals." + s + ": " + strconv.Itoa(n) + ">"
	}
	return "unknown signal " + strconv.Itoa(n)
}

// exitCode is Popen.returncode: negative signal number when killed.
func exitCode(ps *os.ProcessState) int {
	if ps == nil {
		return -1
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return ps.ExitCode()
}

// pyNum formats a float like Python prints the number a caller passed
// (integral values without ".0", as callers pass ints).
func pyNum(f float64) string {
	if f == float64(int64(f)) {
		return strconv.FormatInt(int64(f), 10)
	}
	return PyFloatRepr(f)
}

// Output runs argv, checks the exit status and returns stdout.
func Output(argv []string, o RunOpts) string {
	o.Capture, o.Check = true, true
	return Run(argv, o).Stdout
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

// CLI is the argv to re-invoke this program for the selected project.
func CLI(args ...string) []string {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	return append([]string{exe, "--project", P.Name, "--config", P.ConfigFile, "--data-dir", P.Data}, args...)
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

// UUID4 is str(uuid4()).
func UUID4() string {
	h := UUID4Hex()
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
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
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o666)
	if err != nil {
		panic(FromOSError(err, path))
	}
	if err := flock(f, wait); err != nil {
		f.Close()
		panic(err)
	}
	return func() { f.Close() }
}

// WithLock runs fn holding the lock.
func WithLock(name string, wait bool, data string, fn func()) {
	release := Locked(name, wait, data)
	defer release()
	fn()
}

// Questions updates a question queue under its lock. Returning nil from
// update leaves the file unchanged (Python returns None).
func Questions(agent bool, update func(rows []any) []any) []any {
	name := "questions.json"
	if agent {
		name = "agent_questions.json"
	}
	release := Locked(name+".lock", true, "")
	defer release()
	path := filepath.Join(P.Data, name)
	rows, _ := Load(path, []any{}).([]any)
	if rows == nil {
		rows = []any{}
	}
	out := update(rows)
	if out != nil {
		Save(path, out)
	}
	return out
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
func Now() string { return Strftime("%Y-%m-%d %H:%M", time.Now()) }

// UnixNow is time.time().
func UnixNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }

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
func UTCNowISO() string { return Strftime("%Y-%m-%dT%H:%M:%SZ", time.Now().UTC()) }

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
