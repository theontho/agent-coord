package main

// Python exception semantics.
//
// The coordinator's control flow was written around exceptions: helpers deep
// in a call raise, and a caller several frames up decides which classes it can
// handle (the CLI prints "pr-coord: MESSAGE" for OSError, ValueError,
// RuntimeError, KeyError and SubprocessError). Keeping that shape makes the
// port reviewable against the Python line by line. Raise panics with a
// *PyErr; Try recovers the listed classes (including subclasses) and lets
// everything else continue unwinding. Retry records persist the class name,
// so it must match what Python wrote.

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

// Raise panics with a Python-style exception.
func Raise(typ, msg string) { panic(&PyErr{Type: typ, Msg: msg}) }

// Raisef formats the message.
func Raisef(typ, format string, args ...any) {
	panic(&PyErr{Type: typ, Msg: fmt.Sprintf(format, args...)})
}

func RuntimeError(msg string) *PyErr { return &PyErr{Type: "RuntimeError", Msg: msg} }
func ValueError(msg string) *PyErr   { return &PyErr{Type: "ValueError", Msg: msg} }
func TypeError(msg string) *PyErr    { return &PyErr{Type: "TypeError", Msg: msg} }
func OSError(msg string) *PyErr      { return &PyErr{Type: "OSError", Msg: msg} }

// KeyError mirrors str(KeyError(key)), which is the key's repr.
func KeyError(key any) *PyErr { return &PyErr{Type: "KeyError", Msg: PyRepr(key)} }

// SystemExit ends the command with a status (sys.exit / parser.error).
func SystemExit(code int) *PyErr { return &PyErr{Type: "SystemExit", Code: code} }

// Exit raises SystemExit(code).
func Exit(code int) { panic(SystemExit(code)) }

// FromOSError converts a Go filesystem error to the matching Python class with
// Python's message ("[Errno 2] No such file or directory: 'path'").
func FromOSError(err error, path string) *PyErr {
	var pe *PyErr
	if errors.As(err, &pe) {
		return pe
	}
	typ, errno, text := "OSError", 0, err.Error()
	switch {
	case errors.Is(err, errNotExist):
		typ, errno, text = "FileNotFoundError", 2, "No such file or directory"
	case errors.Is(err, errExist):
		typ, errno, text = "FileExistsError", 17, "File exists"
	case errors.Is(err, errPermission):
		typ, errno, text = "PermissionError", 13, "Permission denied"
	}
	msg := text
	if errno != 0 {
		msg = fmt.Sprintf("[Errno %d] %s", errno, text)
		if path != "" {
			msg += ": " + pyStrRepr(path)
		}
	}
	return &PyErr{Type: typ, Msg: msg, Cause: err}
}

// Check raises err (converted to OSError) when it is not nil.
func Check(err error) {
	if err != nil {
		panic(asPyErr(err))
	}
}

// asPyErr converts any recovered value to a *PyErr, mapping Go runtime
// errors to the Python class that the same mistake raises in Python.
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
			return &PyErr{Type: "ZeroDivisionError", Msg: "division by zero", Cause: x}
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

// Finally runs cleanup after fn whether or not it raised (try/finally).
func Finally(fn, cleanup func()) {
	defer cleanup()
	fn()
}
