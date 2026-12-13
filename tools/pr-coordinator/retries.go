package main

// Persistent, per-project limit on repeating a failed action unchanged.
// An action's key hashes the command and all its inputs; DATA/retries/KEY.json
// records the logs of its failures by class, and a third attempt is refused
// once any class has failed twice.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
}

// NewRetry identifies command with inputs; any change to an input is a new
// action.
func NewRetry(data, command string, inputs map[string]any) *Retry {
	sorted := make(map[string]any, len(inputs))
	kept := map[string]any{}
	for k, v := range inputs {
		sorted[k] = sortedValue(v) // values still on the dynamic model hash with sorted keys
		if k == "pr" || k == "head" || k == "target" || k == "host" {
			kept[k] = v
		}
	}
	fingerprint, err := marshal([]any{command, sorted})
	if err != nil {
		panic(TypeError("cannot encode retry inputs: " + err.Error()))
	}
	sum := sha256.Sum256(fingerprint)
	key := hex.EncodeToString(sum[:])
	return &Retry{Data: data, Command: command, Inputs: kept, Key: key,
		Path: filepath.Join(data, "retries", key+".json")}
}

func (r *Retry) read() (RetryRecord, error) {
	var record RetryRecord
	if err := readJSON(r.Path, &record); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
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
		inputs, err := marshal(r.Inputs)
		if err != nil {
			return "", err
		}
		text := fmt.Sprintf("%s %s %s\nInput fingerprint: %s\n%s: %s\n",
			IsoFormat(app.Clock.Now().UTC()), r.Command, inputs, r.Key, kind, detail)
		if err := writeFileAtomic(log, []byte(text)); err != nil {
			return "", err
		}
		logs = append(logs, log)
		record[kind] = logs
		if err := saveJSON(r.Path, record); err != nil {
			return "", err
		}
	}
	return logs[len(logs)-1], nil
}

// failureClass names an error's failure class for Record: the exit status
// of a failed command, else the class the Python-era tool recorded.
func failureClass(err error) string {
	var exit *ExitError
	var path *fs.PathError
	switch {
	case errors.As(err, &exit):
		return fmt.Sprintf("exit-%d", exit.Code)
	case errors.Is(err, context.DeadlineExceeded):
		return "TimeoutExpired"
	case errors.As(err, &path):
		return "OSError"
	}
	return "RuntimeError"
}

// ---- adapters for callers still on the panicking error model ----

var retryActionErrors = []string{"OSError", "RuntimeError", "ValueError", "KeyError", "SubprocessError"}

// retryErrorClass names a raised error's failure class.
func retryErrorClass(e *PyErr) string {
	if e.Type == "CalledProcessError" {
		return fmt.Sprintf("exit-%d", e.Code)
	}
	return e.Type
}

// retryRaise converts err for callers that catch "RetryLimit" and OSError.
func retryRaise(err error) *PyErr {
	if lim := (*RetryLimitError)(nil); errors.As(err, &lim) {
		return &PyErr{Type: "RetryLimit", Msg: err.Error(), Cause: err}
	}
	return FromOSError(err, "")
}

// MustCheck is Check raising a RetryLimit.
func (r *Retry) MustCheck() {
	if err := r.Check(); err != nil {
		panic(retryRaise(err))
	}
}

// MustRecord is Record raising its error.
func (r *Retry) MustRecord(kind, detail string) string {
	log, err := r.Record(kind, detail)
	if err != nil {
		panic(retryRaise(err))
	}
	return log
}

// Observe checks, runs fn and records the action errors fn raises (raising
// them again).
func (r *Retry) Observe(step string, fn func()) {
	r.MustCheck()
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		if e := asPyErr(rec); e.Type != "RetryLimit" {
			for _, c := range retryActionErrors {
				if e.IsA(c) {
					kind := retryErrorClass(e)
					if step != "" {
						kind = step + "-" + kind
					}
					r.MustRecord(kind, e.Msg)
					break
				}
			}
		}
		panic(rec)
	}()
	fn()
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("retries/*.json")
