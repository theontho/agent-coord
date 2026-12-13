package main

// Persistent, per-project limit on repeating a failed action unchanged
// (retries.py). Keys hash json.dumps([command, inputs], sort_keys=True,
// default=str), so records written by the Python version keep matching.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var retryActionErrors = []string{"OSError", "RuntimeError", "ValueError", "KeyError", "SubprocessError"}

// retryErrorClass is retries.error_class.
func retryErrorClass(e *PyErr) string {
	if e.Type == "CalledProcessError" {
		return fmt.Sprintf("exit-%d", e.Code)
	}
	return e.Type
}

// Retry limits unchanged repeats of one action.
type Retry struct {
	Data    string
	Command string
	Inputs  *Map
	Key     string
	Path    string
}

// NewRetry is Retry(data, command, **inputs); inputs keep call order.
func NewRetry(data, command string, inputs *Map) *Retry {
	fingerprint := JSONDumps([]any{command, inputs}, DumpOpts{Indent: -1, SortKeys: true, DefaultStr: true})
	sum := sha256.Sum256([]byte(fingerprint))
	kept := NewMap()
	for _, k := range []string{"pr", "head", "target", "host"} {
		if v, ok := inputs.Lookup(k); ok {
			kept.Set(k, v)
		}
	}
	key := hex.EncodeToString(sum[:])
	return &Retry{Data: data, Command: command, Inputs: kept, Key: key,
		Path: filepath.Join(data, "retries", key+".json")}
}

func (r *Retry) read() *Map {
	data, err := os.ReadFile(r.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return NewMap()
		}
		panic(FromOSError(err, r.Path))
	}
	v, perr := JSONLoads(data)
	if perr != nil {
		panic(perr)
	}
	m, _ := v.(*Map)
	if m == nil {
		m = NewMap()
	}
	return m
}

// Check refuses a third attempt once any failure class has failed twice.
func (r *Retry) Check() {
	failures := r.read()
	for _, kind := range failures.Keys() {
		logs := failures.List(kind)
		if len(logs) >= 2 {
			names := []string{PyStr(logs[0]), PyStr(logs[1])}
			panic(&PyErr{Type: "RetryLimit", Msg: fmt.Sprintf(
				"%s: third identical attempt refused (%s); change the inputs or approach. Previous logs: %s",
				r.Command, kind, strings.Join(names, ", "))})
		}
	}
}

// Previous returns the logs recorded for a failure class.
func (r *Retry) Previous(kind string) []any { return r.read().List(kind) }

// Failed records a failure (at most two logs per class) and returns the
// latest log path.
func (r *Retry) Failed(kind, detail string) string {
	MkdirMode(filepath.Dir(r.Path), 0o700, false, true)
	logDir := filepath.Join(r.Data, "logs")
	MkdirMode(logDir, 0o700, false, true)
	release := Locked("retry-"+r.Key+".lock", true, r.Data)
	defer release()
	failures := r.read()
	logs, _ := failures.Get(kind).([]any)
	if len(logs) < 2 {
		log := filepath.Join(logDir, fmt.Sprintf("retry-%s-%s.log", r.Command, UUID4Hex()[:12]))
		inputs := JSONDumps(r.Inputs, DumpOpts{Indent: -1, SortKeys: true, DefaultStr: true})
		AtomicText(log, fmt.Sprintf("%s %s %s\nInput fingerprint: %s\n%s: %s\n",
			IsoFormat(time.Now().UTC()), r.Command, inputs, r.Key, kind, detail))
		logs = append(logs, log)
		failures.Set(kind, logs)
		Save(r.Path, failures)
	}
	return PyStr(logs[len(logs)-1])
}

// Observe is the observe(step) context manager: check, run fn, and record
// action errors (re-raising them).
func (r *Retry) Observe(step string, fn func()) {
	r.Check()
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		e := asPyErr(rec)
		if e.Type != "RetryLimit" {
			for _, c := range retryActionErrors {
				if e.IsA(c) {
					kind := retryErrorClass(e)
					if step != "" {
						kind = step + "-" + kind
					}
					r.Failed(kind, e.Msg)
					break
				}
			}
		}
		panic(rec)
	}()
	fn()
}
