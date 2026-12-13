package main

// Command-line parsing on the flag package: flags come first, then the
// positional arguments (`cert-pr --head SHA 7`); "--" ends the flags.

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// A usageError is a command-line mistake: the command prints it with its
// usage and exits with status 2.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

// usagef returns a usageError.
func usagef(format string, a ...any) error { return &usageError{fmt.Sprintf(format, a...)} }

// errExit2 carries an exit status 2 that has already been reported.
var errExit2 = errors.New("exit status 2")

// A CommandLine parses one command's flags and positional arguments.
type CommandLine struct {
	*flag.FlagSet
	name     string // "pr-coord CMD"
	synopsis string // positional arguments, e.g. "PR [TARGET...]"
	summary  string
}

// newCommandLine returns the parser of command name (without "pr-coord").
func newCommandLine(name, synopsis, summary string) *CommandLine {
	full := "pr-coord"
	if name != "" {
		full += " " + name
	}
	c := &CommandLine{FlagSet: flag.NewFlagSet(full, flag.ContinueOnError), name: full, synopsis: synopsis, summary: summary}
	c.SetOutput(app.Stderr)
	c.Usage = c.printUsage
	return c
}

func (c *CommandLine) printUsage() {
	out := c.Output()
	line := "usage: " + c.name
	hasFlags := false
	c.VisitAll(func(*flag.Flag) { hasFlags = true })
	if hasFlags {
		line += " [flags]"
	}
	if c.synopsis != "" {
		line += " " + c.synopsis
	}
	fmt.Fprintln(out, line)
	if c.summary != "" {
		fmt.Fprintf(out, "\n%s\n", c.summary)
	}
	if hasFlags {
		fmt.Fprintln(out, "\nflags:")
		c.PrintDefaults()
	}
}

// Parse parses the flags, which precede the positional arguments, and
// returns the positional arguments. It returns flag.ErrHelp for -h/--help
// (after printing the usage) and a usageError for mistakes.
func (c *CommandLine) Parse(args []string) ([]string, error) {
	c.SetOutput(io.Discard)
	if err := c.FlagSet.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			c.SetOutput(app.Stdout)
			c.printUsage()
			return nil, flag.ErrHelp
		}
		return nil, &usageError{err.Error()}
	}
	return c.Args(), nil
}

// Fail reports err for this command and returns the exit status: 0 for
// help, 2 for a usage error.
func (c *CommandLine) Fail(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	fmt.Fprintf(app.Stderr, "%s: %v\n", c.name, err)
	c.SetOutput(app.Stderr)
	c.printUsage()
	return 2
}

// Usagef panics with a usage error, for checks deep inside a command;
// runMain reports it like Fail.
func (c *CommandLine) Usagef(format string, a ...any) {
	panic(&commandUsagePanic{c, usagef(format, a...)})
}

type commandUsagePanic struct {
	cl  *CommandLine
	err error
}

// ---- positional helpers ----

// positionalInt parses a required integer positional argument.
func positionalInt(name, s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, usagef("invalid %s %q: not an integer", name, s)
	}
	return n, nil
}

// checkChoice reports whether s is one of choices.
func checkChoice(name, s string, choices []string) error {
	if slices.Contains(choices, s) {
		return nil
	}
	return usagef("invalid %s %q (choose from %s)", name, s, strings.Join(choices, ", "))
}

// wantArgs checks the number of positional arguments.
func wantArgs(args []string, min, max int, synopsis string) error {
	if len(args) < min || (max >= 0 && len(args) > max) {
		return usagef("expected %s, got %d argument(s)", synopsis, len(args))
	}
	return nil
}

// stringList is a repeatable string flag.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// optionalInt is an int flag that records whether it was set.
type optionalInt struct {
	set bool
	n   int
}

func (o *optionalInt) String() string {
	if !o.set {
		return ""
	}
	return strconv.Itoa(o.n)
}

func (o *optionalInt) Set(v string) error {
	n, err := strconv.Atoi(v)
	if err != nil {
		return errors.New("not an integer")
	}
	o.set, o.n = true, n
	return nil
}
