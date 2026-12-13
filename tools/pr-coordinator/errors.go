package main

// Failures raised as panics and recovered by kind.
//
// Much of the coordinator still reports failures by panicking with a *PyErr
// whose Type names a kind (with a small hierarchy, e.g. a
// CalledProcessError is a SubprocessError); Try recovers the listed kinds
// and lets everything else continue unwinding, and runMain prints
// "pr-coord: MESSAGE". Messages are plain Go error text. Code being
// rewritten area by area returns errors instead (issue #47).

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
)

// PyErr is a raised Python-style exception.
type PyErr struct {
	Type  string // Python class name, e.g. "RuntimeError", "CalledProcessError"
	Msg   string // str(exc)
	Code  int    // returncode for CalledProcessError; exit status for SystemExit
	Cmd   []string
	Cause error
	// Output and Stderr carry CalledProcessError/TimeoutExpired captures.
	Output, Stderr string
}

func (e *PyErr) Error() string { return e.Msg }
func (e *PyErr) Unwrap() error { return e.Cause }

// pyBases maps a class to its base class; unlisted classes derive from
// Exception.
var pyBases = map[string]string{
	"FileNotFoundError":   "OSError",
	"FileExistsError":     "OSError",
	"PermissionError":     "OSError",
	"IsADirectoryError":   "OSError",
	"NotADirectoryError":  "OSError",
	"TimeoutError":        "OSError",
	"ConnectionError":     "OSError",
	"BrokenPipeError":     "ConnectionError",
	"BlockingIOError":     "OSError",
	"ProcessLookupError":  "OSError",
	"ChildProcessError":   "OSError",
	"InterruptedError":    "OSError",
	"URLError":            "OSError",
	"HTTPError":           "URLError",
	"JSONDecodeError":     "ValueError",
	"UnicodeDecodeError":  "ValueError",
	"UnicodeError":        "ValueError",
	"CalledProcessError":  "SubprocessError",
	"TimeoutExpired":      "SubprocessError",
	"KeyError":            "LookupError",
	"IndexError":          "LookupError",
	"ZeroDivisionError":   "ArithmeticError",
	"OverflowError":       "ArithmeticError",
	"NotImplementedError": "RuntimeError",
	"RecursionError":      "RuntimeError",
	"StackError":          "RuntimeError",
	"RetryLimit":          "RuntimeError",
	"ArgumentTypeError":   "Exception",
	"ParseError":          "SyntaxError",
	"BadZipFile":          "Exception",
	"sqlite3.Error":       "Exception",
	"SystemExit":          "BaseException",
	"KeyboardInterrupt":   "BaseException",
	"GeneratorExit":       "BaseException",
	"Exception":           "BaseException",
	"BaseException":       "",
	"SubprocessError":     "Exception",
	"OSError":             "Exception",
	"ValueError":          "Exception",
	"RuntimeError":        "Exception",
	"LookupError":         "Exception",
	"TypeError":           "Exception",
	"AttributeError":      "Exception",
	"ArithmeticError":     "Exception",
	"SyntaxError":         "Exception",
	"AssertionError":      "Exception",
}

// IsA reports whether the exception is an instance of class (or a subclass).
func (e *PyErr) IsA(class string) bool {
	for c := e.Type; c != ""; {
		if c == class {
			return true
		}
		base, ok := pyBases[c]
		if !ok {
			base = "Exception"
		}
		c = base
	}
	return false
}

func RuntimeError(msg string) *PyErr { return &PyErr{Type: "RuntimeError", Msg: msg} }
func ValueError(msg string) *PyErr   { return &PyErr{Type: "ValueError", Msg: msg} }
func TypeError(msg string) *PyErr    { return &PyErr{Type: "TypeError", Msg: msg} }
func OSError(msg string) *PyErr      { return &PyErr{Type: "OSError", Msg: msg} }

// KeyError reports a missing key.
func KeyError(key any) *PyErr { return &PyErr{Type: "KeyError", Msg: "missing key " + Repr(key)} }

// SystemExit ends the command with a status (sys.exit / parser.error).
func SystemExit(code int) *PyErr { return &PyErr{Type: "SystemExit", Code: code} }

// Exit raises SystemExit(code).
func Exit(code int) { panic(SystemExit(code)) }

// FromOSError wraps a Go error as an OSError of the matching kind; its
// message is the Go error's (which names the path).
func FromOSError(err error, path string) *PyErr {
	var pe *PyErr
	if errors.As(err, &pe) {
		return pe
	}
	typ := "OSError"
	switch {
	case errors.Is(err, errNotExist):
		typ = "FileNotFoundError"
	case errors.Is(err, errExist):
		typ = "FileExistsError"
	case errors.Is(err, errPermission):
		typ = "PermissionError"
	}
	msg := err.Error()
	if path != "" && !strings.Contains(msg, path) {
		msg = path + ": " + msg
	}
	return &PyErr{Type: typ, Msg: msg, Cause: err}
}

// Check raises err (converted to OSError) when it is not nil.
func Check(err error) {
	if err != nil {
		panic(asPyErr(err))
	}
}

// asPyErr converts any recovered value to a *PyErr, classifying Go runtime
// errors by kind.
func asPyErr(r any) *PyErr {
	switch x := r.(type) {
	case *PyErr:
		return x
	case runtime.Error:
		msg := x.Error()
		switch {
		case strings.Contains(msg, "index out of range"), strings.Contains(msg, "slice bounds"):
			return &PyErr{Type: "IndexError", Msg: msg, Cause: x}
		case strings.Contains(msg, "interface conversion"):
			return &PyErr{Type: "TypeError", Msg: msg, Cause: x}
		case strings.Contains(msg, "nil pointer"), strings.Contains(msg, "nil map"):
			return &PyErr{Type: "AttributeError", Msg: msg, Cause: x}
		case strings.Contains(msg, "divide by zero"):
			return &PyErr{Type: "ZeroDivisionError", Msg: msg, Cause: x}
		}
		return &PyErr{Type: "RuntimeError", Msg: msg, Cause: x}
	case error:
		var pe *PyErr
		if errors.As(x, &pe) {
			return pe
		}
		return FromOSError(x, "")
	}
	return &PyErr{Type: "Exception", Msg: fmt.Sprint(r)}
}

// Try runs fn and returns the exception it raised if it is an instance of
// one of classes; other panics propagate. With no classes it catches
// Exception (not SystemExit or KeyboardInterrupt).
func Try(fn func(), classes ...string) (caught *PyErr) {
	if len(classes) == 0 {
		classes = []string{"Exception"}
	}
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		e := asPyErr(r)
		for _, c := range classes {
			if e.IsA(c) {
				caught = e
				return
			}
		}
		panic(r)
	}()
	fn()
	return nil
}

// TryValue is Try for a function returning a value.
func TryValue[T any](fn func() T, classes ...string) (v T, caught *PyErr) {
	caught = Try(func() { v = fn() }, classes...)
	return v, caught
}
