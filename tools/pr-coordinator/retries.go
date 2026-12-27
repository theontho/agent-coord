package prcoord

// Persistent, per-project limit on repeating a failed action unchanged.
// An action's key hashes the command and all its inputs; DATA/retries/KEY.json
// records the logs of its failures by class, and a third attempt is refused
// once any class has failed twice. Records expire some days after their
// latest failure (the file's modification time), and `retry-reset` clears a
// PR's. Failures to reach GitHub or a host are not recorded at all.

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// RetryRecord is a retries/KEY.json file: the logs of each failure class
// (at most two each).
type RetryRecord map[string][]string

// RetryLimitError refuses a third identical attempt.
type RetryLimitError struct {
	Command, Kind string
	Logs          []string // the two failures' logs
}

func (e *RetryLimitError) Error() string {
	return fmt.Sprintf("%s: third identical attempt refused (%s); change the inputs or approach. Previous logs: %s",
		e.Command, e.Kind, strings.Join(e.Logs, ", "))
}

// Retry limits unchanged repeats of one action.
type Retry struct {
	Data    string
	Command string
	Inputs  map[string]any // the inputs named in logs: pr, head, target and host
	Key     string
	Path    string
	err     error // inputs that could not be fingerprinted
}

// NewRetry identifies command with inputs; any change to an input is a new
// action.
func NewRetry(data, command string, inputs map[string]any) *Retry {
	kept := map[string]any{}
	for k, v := range inputs {
		if k == "pr" || k == "head" || k == "target" || k == "host" {
			kept[k] = v
		}
	}
	fingerprint, err := state.Marshal([]any{command, inputs})
	if err != nil {
		err = fmt.Errorf("%s: cannot fingerprint the inputs: %w", command, err)
	}
	sum := sha256.Sum256(fingerprint)
	key := hex.EncodeToString(sum[:])
	return &Retry{Data: data, Command: command, Inputs: kept, Key: key,
		Path: filepath.Join(data, "retries", key+".json"), err: err}
}

func (r *Retry) read() (RetryRecord, error) {
	if r.err != nil {
		return nil, r.err
	}
	var record RetryRecord
	if err := state.ReadJSON(r.Path, &record); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if fi, err := os.Stat(r.Path); err == nil && retryExpired(fi.ModTime()) {
		record = nil
	}
	if record == nil {
		record = RetryRecord{}
	}
	return record, nil
}

// Check refuses (with a *RetryLimitError) a third attempt once any failure
// class has failed twice.
func (r *Retry) Check() error {
	record, err := r.read()
	if err != nil {
		return err
	}
	for _, kind := range slices.Sorted(maps.Keys(record)) {
		if logs := record[kind]; len(logs) >= 2 {
			return &RetryLimitError{Command: r.Command, Kind: kind, Logs: logs[:2]}
		}
	}
	return nil
}

// Previous returns the logs recorded for a failure class.
func (r *Retry) Previous(kind string) ([]string, error) {
	record, err := r.read()
	if err != nil {
		return nil, err
	}
	return record[kind], nil
}

// Record records a failure (keeping at most two logs per class) and returns
// the class's latest log.
func (r *Retry) Record(kind, detail string) (string, error) {
	logDir := filepath.Join(r.Data, "logs")
	for _, dir := range []string{filepath.Dir(r.Path), logDir} {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	release, err := lockFile(filepath.Join(r.Data, "locks", "retry-"+r.Key+".lock"), true)
	if err != nil {
		return "", err
	}
	defer release()
	record, err := r.read()
	if err != nil {
		return "", err
	}
	logs := record[kind]
	if len(logs) < 2 {
		log := filepath.Join(logDir, fmt.Sprintf("retry-%s-%s.log", r.Command, UUID4Hex()[:12]))
		inputs, err := state.Marshal(r.Inputs)
		if err != nil {
			return "", err
		}
		text := fmt.Sprintf("%s %s %s\nInput fingerprint: %s\n%s: %s\n",
			IsoFormat(app.Clock.Now().UTC()), r.Command, inputs, r.Key, kind, detail)
		if err := state.WriteFileAtomic(log, []byte(text)); err != nil {
			return "", err
		}
		logs = append(logs, log)
		record[kind] = logs
		if err := state.WriteJSON(r.Path, record); err != nil {
			return "", err
		}
	}
	return logs[len(logs)-1], nil
}

// retryExpired reports a record whose latest failure is older than
// retries.expire_days (0: never).
func retryExpired(latest time.Time) bool {
	days := P.Cfg.Retries.ExpireDays
	return days > 0 && app.Clock.Now().Sub(latest) > time.Duration(days*24*float64(time.Hour))
}

// unavailableError reports that GitHub or a host could not be reached or
// did not answer. It says nothing about the action attempted, so it is
// retried and never counted as one of the action's failures.
type unavailableError struct {
	class string
	err   error
}

func (e *unavailableError) Error() string        { return e.err.Error() }
func (e *unavailableError) Unwrap() error        { return e.err }
func (e *unavailableError) FailureClass() string { return e.class }

// unavailable reports an error that is an *unavailableError.
func unavailable(err error) bool {
	var u *unavailableError
	return errors.As(err, &u)
}

// retryLogRe matches the first line of a failure's log: its time, the
// command and the inputs the record is named by.
var retryLogRe = regexp.MustCompile(`\A\S+ (\S+) (\{.*\})\n`)

const retryFirstLineMax = 1 << 20 // 1 MiB safety bound for unusually long first lines

// retryParseLogHeader reads only the first line (including '\n') of path and
// extracts its command and PR number without reading the rest of the log.
func retryParseLogHeader(path string) (command string, pr int, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, false
	}
	defer f.Close()
	var scratch [4096]byte
	n, err := f.Read(scratch[:])
	if n == 0 && err != nil {
		return "", 0, false
	}
	var line []byte
	if idx := bytes.IndexByte(scratch[:n], '\n'); idx >= 0 {
		line = scratch[:idx+1]
	} else if err != nil {
		line = scratch[:n]
	} else {
		out := make([]byte, n, n*2)
		copy(out, scratch[:n])
		r := bufio.NewReaderSize(io.LimitReader(f, int64(retryFirstLineMax-n)), 8192)
		rest, _ := r.ReadBytes('\n')
		line = append(out, rest...)
	}
	m := retryLogRe.FindSubmatch(line)
	var inputs struct {
		PR int `json:"pr"`
	}
	if m != nil && json.Unmarshal(m[2], &inputs) == nil {
		return string(m[1]), inputs.PR, true
	}
	return "", 0, false
}

// retryRecordOf reads the command and PR a record is about from its logs
// (0 when they do not say: rt records have no PR).
func retryRecordOf(record RetryRecord) (command string, pr int) {
	for _, logs := range record {
		for _, log := range logs {
			if cmd, n, ok := retryParseLogHeader(log); ok {
				return cmd, n
			}
		}
	}
	return "", 0
}

// retryReset deletes the PR's retry records, keeping their logs, and
// returns the commands they limited.
func retryReset(pr int) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(P.Data, "retries", "*.json"))
	if err != nil {
		return nil, err
	}
	var commands []string
	for _, path := range paths {
		key := strings.TrimSuffix(filepath.Base(path), ".json")
		err := func() error {
			release, err := lockFile(filepath.Join(P.Data, "locks", "retry-"+key+".lock"), true)
			if err != nil {
				return err
			}
			defer release()
			var record RetryRecord
			if err := readOptionalJSON(path, &record); err != nil {
				return err
			}
			command, of := retryRecordOf(record)
			if of != pr {
				return nil
			}
			commands = append(commands, command)
			return os.Remove(path)
		}()
		if err != nil {
			return commands, err
		}
	}
	slices.Sort(commands)
	return commands, nil
}

func init() { registerCommand("retry-reset", retryResetMain) }

// retryResetMain is the retry-reset command.
func retryResetMain(args []string) int {
	cl := newCommandLine("retry-reset", "PR", localDesc("retry-reset"))
	by := cl.String("by", cmp.Or(app.Getenv("USER"), app.Getenv("USERNAME"), "unknown"), "`who` resets the records, for the log")
	rest, err := cl.Parse(args)
	if err == nil {
		err = wantArgs(rest, 1, 1, "PR")
	}
	var pr int
	if err == nil {
		pr, err = positionalInt("PR", rest[0])
	}
	if err == nil && pr < 1 {
		err = usagef("provide a positive PR number")
	}
	if err != nil {
		return cl.Fail(err)
	}
	commands, err := retryReset(pr)
	if len(commands) > 0 {
		records := "records"
		if len(commands) == 1 {
			records = "record"
		}
		text := fmt.Sprintf("#%d: %s cleared %d retry %s (%s)", pr, *by, len(commands), records, strings.Join(slices.Compact(slices.Clone(commands)), ", "))
		recordState(func(s *state.State) { applyLog(s, text) })
		fmt.Fprintln(app.Stdout, text)
	} else if err == nil {
		fmt.Fprintf(app.Stdout, "#%d has no retry records\n", pr)
	}
	return fail(err)
}

// failureClass names an error's failure class for Record: the class an
// error states (FailureClass), the exit status of a failed command, else
// the class the Python-era tool recorded.
func failureClass(err error) string {
	var exit *ExitError
	var path *fs.PathError
	var classed interface{ FailureClass() string }
	switch {
	case errors.As(err, &classed):
		return classed.FailureClass()
	case errors.As(err, &exit):
		return fmt.Sprintf("exit-%d", exit.Code)
	case errors.Is(err, context.DeadlineExceeded):
		return "TimeoutExpired"
	case errors.Is(err, exec.ErrNotFound):
		return "FileNotFoundError"
	case errors.As(err, &path):
		return "OSError"
	}
	return "RuntimeError"
}

// classError is an error with a stated failure class, such as the
// "ValueError" of a refusal the Python-era tool raised as one, so retry
// records keep counting under the same class.
type classError struct {
	class string
	err   error
}

func (e *classError) Error() string        { return e.err.Error() }
func (e *classError) Unwrap() error        { return e.err }
func (e *classError) FailureClass() string { return e.class }

// valueErrorf is a refusal whose failure class is "ValueError".
func valueErrorf(format string, a ...any) error {
	return &classError{"ValueError", fmt.Errorf(format, a...)}
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("retries/*.json")
