package main

// A port of the parts of Python's argparse that pr-coord uses, so usage
// lines, errors ("PROG: error: ...", exit 2), abbreviations and the way
// positionals interleave with options behave as before (Python 3.12+).

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	nargsNone      = ""
	nargsOptional  = "?"
	nargsZeroMore  = "*"
	nargsOneMore   = "+"
	nargsRemainder = "..."
)

// Arg is one add_argument call.
type Arg struct {
	Flags    []string // option strings; empty for a positional
	Dest     string
	Action   string // store (default), store_true, store_false, store_const, append, help
	Nargs    string // "", "?", "*", "+", "...", or a decimal count
	Type     string // "", "int", "float", "path"
	Choices  []string
	Default  any
	Const    any
	Required bool
	Help     string
	Metavar  string
	group    *ArgGroup
	mutex    *MutexGroup
}

// ArgGroup is add_argument_group (affects help only).
type ArgGroup struct {
	Title  string
	parser *ArgParser
	args   []*Arg
}

// MutexGroup is add_mutually_exclusive_group.
type MutexGroup struct {
	Required bool
	parser   *ArgParser
	args     []*Arg
}

// ArgParser is argparse.ArgumentParser.
type ArgParser struct {
	Prog        string
	Description string
	Epilog      string
	RawText     bool // RawDescriptionHelpFormatter
	args        []*Arg
	groups      []*ArgGroup
	mutexes     []*MutexGroup
	// Exit replaces os.Exit-by-panic for tests (nil: panic SystemExit).
}

// NewParser creates a parser; prog defaults to os.Args-derived progName.
func NewParser(description string) *ArgParser {
	p := &ArgParser{Prog: progName, Description: description}
	p.Add("-h", "--help").SetAction("help").SetHelp("show this help message and exit")
	return p
}

// progName is basename(sys.argv[0]); main sets it to "pr-coord COMMAND".
var progName = "pr-coord"

// Add is add_argument(*names). Configure with the chained setters.
func (p *ArgParser) Add(names ...string) *Arg {
	a := &Arg{Action: "store"}
	if len(names) > 0 && strings.HasPrefix(names[0], "-") {
		a.Flags = names
		long := ""
		for _, n := range names {
			if strings.HasPrefix(n, "--") && long == "" {
				long = n
			}
		}
		if long == "" {
			long = names[0]
		}
		a.Dest = strings.ReplaceAll(strings.TrimLeft(long, "-"), "-", "_")
	} else if len(names) > 0 {
		a.Dest = names[0]
		a.Required = true
	}
	p.args = append(p.args, a)
	return a
}

// AddGroup is add_argument_group(title).
func (p *ArgParser) AddGroup(title string) *ArgGroup {
	g := &ArgGroup{Title: title, parser: p}
	p.groups = append(p.groups, g)
	return g
}

// Add adds an argument in the group.
func (g *ArgGroup) Add(names ...string) *Arg {
	a := g.parser.Add(names...)
	a.group = g
	g.args = append(g.args, a)
	return a
}

// AddMutex is add_mutually_exclusive_group(required=...).
func (p *ArgParser) AddMutex(required bool) *MutexGroup {
	g := &MutexGroup{Required: required, parser: p}
	p.mutexes = append(p.mutexes, g)
	return g
}

// Add adds an argument to the mutually exclusive group.
func (g *MutexGroup) Add(names ...string) *Arg {
	a := g.parser.Add(names...)
	a.mutex = g
	g.args = append(g.args, a)
	return a
}

func (a *Arg) SetDest(d string) *Arg      { a.Dest = d; return a }
func (a *Arg) SetHelp(h string) *Arg      { a.Help = h; return a }
func (a *Arg) SetMetavar(m string) *Arg   { a.Metavar = m; return a }
func (a *Arg) SetDefault(v any) *Arg      { a.Default = v; return a }
func (a *Arg) SetConst(v any) *Arg        { a.Const = v; return a }
func (a *Arg) SetType(t string) *Arg      { a.Type = t; return a }
func (a *Arg) SetChoices(c []string) *Arg { a.Choices = c; return a }
func (a *Arg) SetRequired(r bool) *Arg    { a.Required = r; return a }

// SetNargs sets nargs; for positionals "?", "*" and "..." are not required.
func (a *Arg) SetNargs(n string) *Arg {
	a.Nargs = n
	if a.Flags == nil && (n == nargsOptional || n == nargsZeroMore || n == nargsRemainder) {
		a.Required = false
	}
	return a
}

// SetAction sets the action; store_true/false set the matching default.
func (a *Arg) SetAction(action string) *Arg {
	a.Action = action
	switch action {
	case "store_true":
		a.Default, a.Const, a.Nargs = false, true, "0"
	case "store_false":
		a.Default, a.Const, a.Nargs = true, false, "0"
	case "store_const", "help":
		a.Nargs = "0"
	}
	return a
}

// Namespace holds parsed values by dest.
type Namespace map[string]any

func (n Namespace) Str(k string) string    { s, _ := n[k].(string); return s }
func (n Namespace) Bool(k string) bool     { b, _ := n[k].(bool); return b }
func (n Namespace) IsNone(k string) bool   { return n[k] == nil }
func (n Namespace) Int(k string) int       { i, _ := n[k].(int); return i }
func (n Namespace) Float(k string) float64 { f, _ := AsFloat(n[k]); return f }

// List returns a list value as strings.
func (n Namespace) List(k string) []string {
	switch v := n[k].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, len(v))
		for i, x := range v {
			out[i] = PyStr(x)
		}
		return out
	}
	return nil
}

// Error prints usage and "PROG: error: MSG" to stderr and exits 2.
func (p *ArgParser) Error(msg string) {
	fmt.Fprint(app.Stderr, p.FormatUsage())
	fmt.Fprintf(app.Stderr, "%s: error: %s\n", p.Prog, msg)
	Exit(2)
}

// Errorf formats the message.
func (p *ArgParser) Errorf(format string, args ...any) { p.Error(fmt.Sprintf(format, args...)) }

// PrintHelp writes the help text to stdout.
func (p *ArgParser) PrintHelp() { fmt.Fprint(app.Stdout, p.FormatHelp()) }

var negNumberRe = regexp.MustCompile(`^-\d+$|^-\d*\.\d+$`)

func (p *ArgParser) optionMap() map[string]*Arg {
	m := map[string]*Arg{}
	for _, a := range p.args {
		for _, f := range a.Flags {
			m[f] = a
		}
	}
	return m
}

type optMatch struct {
	arg      *Arg
	flag     string
	explicit *string
}

// parseOptional classifies one argument string (argparse._parse_optional).
func (p *ArgParser) parseOptional(s string, opts map[string]*Arg) (*optMatch, bool) {
	if s == "" || s[0] != '-' {
		return nil, false
	}
	if a, ok := opts[s]; ok {
		return &optMatch{arg: a, flag: s}, true
	}
	if len(s) == 1 {
		return nil, false
	}
	if flag, val, ok := strings.Cut(s, "="); ok {
		if a, ok := opts[flag]; ok {
			return &optMatch{arg: a, flag: flag, explicit: &val}, true
		}
	}
	// Abbreviations of long options; single-dash short options with an
	// attached value (-n5).
	var matches []*optMatch
	if strings.HasPrefix(s, "--") {
		prefix, val, hasEq := strings.Cut(s, "=")
		for _, a := range p.args {
			for _, flag := range a.Flags {
				if strings.HasPrefix(flag, prefix) && strings.HasPrefix(flag, "--") {
					m := &optMatch{arg: a, flag: flag}
					if hasEq {
						v := val
						m.explicit = &v
					}
					matches = append(matches, m)
				}
			}
		}
	} else if !strings.HasPrefix(s, "--") {
		short := s[:2]
		if a, ok := opts[short]; ok {
			v := s[2:]
			matches = append(matches, &optMatch{arg: a, flag: short, explicit: &v})
		}
	}
	if len(matches) > 1 {
		names := make([]string, len(matches))
		for i, m := range matches {
			names[i] = m.flag
		}
		p.Errorf("ambiguous option: %s could match %s", strings.SplitN(s, "=", 2)[0], strings.Join(names, ", "))
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	if negNumberRe.MatchString(s) {
		hasNeg := false
		for f := range opts {
			if negNumberRe.MatchString(f) {
				hasNeg = true
			}
		}
		if !hasNeg {
			return nil, false
		}
	}
	if strings.Contains(s, " ") {
		return nil, false
	}
	return &optMatch{flag: s}, true // unknown option
}

func nargsPattern(a *Arg) string {
	var pat string
	switch a.Nargs {
	case nargsNone:
		pat = "(-*A-*)"
	case nargsOptional:
		pat = "(-*A?-*)"
	case nargsZeroMore:
		pat = "(-*[A-]*)"
	case nargsOneMore:
		pat = "(-*A[A-]*)"
	case nargsRemainder:
		pat = "([-AO]*)"
	default:
		n, _ := strconv.Atoi(a.Nargs)
		parts := make([]string, n)
		for i := range parts {
			parts[i] = "A"
		}
		pat = "(-*" + strings.Join(parts, "-*") + "-*)"
		if n == 0 {
			pat = "()"
		}
	}
	if a.Flags != nil {
		pat = strings.ReplaceAll(strings.ReplaceAll(pat, "-*", ""), "-", "")
	}
	return pat
}

// Parse is parse_args(args): it exits through Error on invalid input.
func (p *ArgParser) Parse(args []string) Namespace {
	ns, extras := p.ParseKnown(args)
	if len(extras) > 0 {
		p.Errorf("unrecognized arguments: %s", strings.Join(extras, " "))
	}
	return ns
}

// ParseKnown is parse_known_args(args).
func (p *ArgParser) ParseKnown(args []string) (Namespace, []string) {
	ns := Namespace{}
	for _, a := range p.args {
		if a.Action == "help" {
			continue
		}
		ns[a.Dest] = a.Default
	}
	opts := p.optionMap()
	// Classify argument strings.
	var pattern strings.Builder
	optAt := map[int]*optMatch{}
	for i, s := range args {
		if s == "--" {
			pattern.WriteByte('-')
			for range args[i+1:] {
				pattern.WriteByte('A')
			}
			break
		}
		if m, ok := p.parseOptional(s, opts); ok {
			optAt[i] = m
			pattern.WriteByte('O')
		} else {
			pattern.WriteByte('A')
		}
	}
	pat := pattern.String()
	var positionals []*Arg
	for _, a := range p.args {
		if a.Flags == nil {
			positionals = append(positionals, a)
		}
	}
	seen := map[*Arg]bool{}
	seenNonDefault := map[*Arg]bool{}
	var extras []string

	takeAction := func(a *Arg, values []string, flag string) {
		seen[a] = true
		if a.mutex != nil {
			for _, other := range a.mutex.args {
				if other != a && seenNonDefault[other] {
					p.Errorf("argument %s: not allowed with argument %s", argName(a), argName(other))
				}
			}
		}
		val := p.convert(a, values)
		if a.Action != "store" || len(values) > 0 || a.Nargs == nargsNone {
			seenNonDefault[a] = true
		}
		switch a.Action {
		case "help":
			p.PrintHelp()
			Exit(0)
		case "store_true", "store_false", "store_const":
			ns[a.Dest] = a.Const
		case "append":
			list, _ := ns[a.Dest].([]any)
			ns[a.Dest] = append(append([]any(nil), list...), val)
		default:
			ns[a.Dest] = val
		}
	}

	matchPartial := func(acts []*Arg, sel string) []int {
		for i := len(acts); i > 0; i-- {
			var b strings.Builder
			for _, a := range acts[:i] {
				b.WriteString(nargsPattern(a))
			}
			re := regexp.MustCompile("^" + b.String())
			m := re.FindStringSubmatchIndex(sel)
			if m == nil {
				continue
			}
			var counts []int
			for g := 1; g*2 < len(m); g++ {
				counts = append(counts, m[g*2+1]-m[g*2])
			}
			if m[1] < len(sel) && sel[m[1]] == 'O' {
				for len(counts) > 0 && counts[len(counts)-1] == 0 {
					counts = counts[:len(counts)-1]
				}
			}
			return counts
		}
		return nil
	}

	consumePositionals := func(start int) int {
		counts := matchPartial(positionals, pat[start:])
		for i, n := range counts {
			a := positionals[i]
			vals := append([]string(nil), args[start:start+n]...)
			if a.Nargs != nargsRemainder && strings.Contains(pat[start:start+n], "-") {
				for j, v := range vals {
					if v == "--" {
						vals = append(vals[:j], vals[j+1:]...)
						break
					}
				}
			}
			start += n
			takeAction(a, vals, "")
		}
		positionals = positionals[len(counts):]
		return start
	}

	consumeOptional := func(start int) int {
		m := optAt[start]
		if m.arg == nil {
			extras = append(extras, args[start])
			return start + 1
		}
		a := m.arg
		if m.explicit != nil {
			if a.Nargs == "0" {
				// "-xyz": combined single-dash flags are not used by pr-coord.
				if strings.HasPrefix(m.flag, "--") || *m.explicit == "" {
					p.Errorf("argument %s: ignored explicit argument %s", argName(a), pyStrRepr(*m.explicit))
				}
				p.Errorf("argument %s: ignored explicit argument %s", argName(a), pyStrRepr(*m.explicit))
			}
			takeAction(a, []string{*m.explicit}, m.flag)
			return start + 1
		}
		sel := pat[start+1:]
		re := regexp.MustCompile("^" + nargsPattern(a))
		loc := re.FindStringSubmatchIndex(sel)
		if loc == nil {
			switch a.Nargs {
			case nargsNone:
				p.Errorf("argument %s: expected one argument", argName(a))
			case nargsOptional:
				p.Errorf("argument %s: expected at most one argument", argName(a))
			case nargsOneMore:
				p.Errorf("argument %s: expected at least one argument", argName(a))
			default:
				n, _ := strconv.Atoi(a.Nargs)
				word := "arguments"
				if n == 1 {
					word = "argument"
				}
				p.Errorf("argument %s: expected %d %s", argName(a), n, word)
			}
		}
		n := loc[3] - loc[2]
		takeAction(a, args[start+1:start+1+n], m.flag)
		return start + 1 + n
	}

	maxOpt := -1
	for i := range optAt {
		if i > maxOpt {
			maxOpt = i
		}
	}
	start := 0
	for start <= maxOpt {
		next := start
		for next <= maxOpt {
			if _, ok := optAt[next]; ok {
				break
			}
			next++
		}
		if start != next {
			end := consumePositionals(start)
			if end > start {
				start = end
				continue
			}
			start = end
		}
		if _, ok := optAt[start]; !ok {
			extras = append(extras, args[start:next]...)
			start = next
		}
		start = consumeOptional(start)
	}
	stop := consumePositionals(start)
	extras = append(extras, args[stop:]...)

	var required []string
	for _, a := range p.args {
		if seen[a] {
			continue
		}
		if a.Required {
			required = append(required, argName(a))
		} else if s, ok := a.Default.(string); ok && a.Type != "" && a.Action == "store" {
			ns[a.Dest] = p.convertOne(a, s)
		}
	}
	if len(required) > 0 {
		p.Errorf("the following arguments are required: %s", strings.Join(required, ", "))
	}
	for _, g := range p.mutexes {
		if !g.Required {
			continue
		}
		found := false
		for _, a := range g.args {
			if seen[a] {
				found = true
			}
		}
		if !found {
			names := []string{}
			for _, a := range g.args {
				names = append(names, argName(a))
			}
			p.Errorf("one of the arguments %s is required", strings.Join(names, " "))
		}
	}
	return ns, extras
}

func argName(a *Arg) string {
	if a.Flags != nil {
		return strings.Join(a.Flags, "/")
	}
	if a.Metavar != "" {
		return a.Metavar
	}
	return a.Dest
}

func (p *ArgParser) convertOne(a *Arg, s string) any {
	var v any = s
	switch a.Type {
	case "int":
		n, err := strconv.Atoi(strings.TrimSpace(strings.ReplaceAll(s, "_", "")))
		if err != nil || strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
			p.Errorf("argument %s: invalid int value: %s", argName(a), pyStrRepr(s))
		}
		v = n
	case "float":
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			p.Errorf("argument %s: invalid float value: %s", argName(a), pyStrRepr(s))
		}
		v = f
	}
	if a.Choices != nil {
		str := PyStr(v)
		ok := false
		for _, c := range a.Choices {
			if c == str {
				ok = true
			}
		}
		if !ok {
			quoted := make([]string, len(a.Choices))
			for i, c := range a.Choices {
				quoted[i] = pyStrRepr(c)
			}
			p.Errorf("argument %s: invalid choice: %s (choose from %s)", argName(a), PyRepr(v), strings.Join(quoted, ", "))
		}
	}
	return v
}

func (p *ArgParser) convert(a *Arg, values []string) any {
	switch a.Nargs {
	case "0":
		return a.Const
	case nargsNone:
		return p.convertOne(a, values[0])
	case nargsOptional:
		if len(values) == 0 {
			if a.Flags != nil {
				return a.Const
			}
			if s, ok := a.Default.(string); ok {
				return p.convertOne(a, s)
			}
			return a.Default
		}
		return p.convertOne(a, values[0])
	case nargsRemainder:
		out := make([]any, len(values))
		for i, v := range values {
			out[i] = v
		}
		return out
	case nargsZeroMore:
		if len(values) == 0 && a.Flags == nil {
			if a.Default != nil {
				return a.Default
			}
			return []any{}
		}
	}
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = p.convertOne(a, v)
	}
	return out
}

// ---- usage and help ----

func (a *Arg) metavar() string {
	if a.Metavar != "" {
		return a.Metavar
	}
	if a.Choices != nil {
		return "{" + strings.Join(a.Choices, ",") + "}"
	}
	if a.Flags != nil {
		return strings.ToUpper(a.Dest)
	}
	return a.Dest
}

func (a *Arg) formatArgs() string {
	m := a.metavar()
	switch a.Nargs {
	case nargsNone:
		return m
	case nargsOptional:
		return "[" + m + "]"
	case nargsZeroMore:
		return "[" + m + " ...]"
	case nargsOneMore:
		return m + " [" + m + " ...]"
	case nargsRemainder:
		return "..."
	case "0":
		return ""
	}
	n, _ := strconv.Atoi(a.Nargs)
	parts := make([]string, n)
	for i := range parts {
		parts[i] = m
	}
	return strings.Join(parts, " ")
}

func (a *Arg) usagePart() string {
	if a.Flags == nil {
		return a.formatArgs()
	}
	s := a.Flags[0]
	if args := a.formatArgs(); args != "" {
		s += " " + args
	}
	return s
}

func helpWidth() int {
	if c, err := strconv.Atoi(app.Getenv("COLUMNS")); err == nil && c > 0 {
		return c - 2
	}
	return 80 - 2
}

// usageParts returns the optional and positional usage tokens, grouping
// mutually exclusive arguments like argparse.
func (p *ArgParser) usageParts() (opt, pos []string) {
	done := map[*MutexGroup]bool{}
	for _, a := range p.args {
		if a.mutex != nil {
			g := a.mutex
			if done[g] {
				continue
			}
			done[g] = true
			parts := []string{}
			for _, m := range g.args {
				parts = append(parts, m.usagePart())
			}
			text := strings.Join(parts, " | ")
			if g.Required {
				text = "(" + text + ")"
			} else {
				text = "[" + text + "]"
			}
			if g.args[0].Flags != nil {
				opt = append(opt, text)
			} else {
				pos = append(pos, text)
			}
			continue
		}
		if a.Flags == nil {
			if part := a.usagePart(); part != "" {
				pos = append(pos, part)
			}
			continue
		}
		part := a.usagePart()
		if !a.Required {
			part = "[" + part + "]"
		}
		opt = append(opt, part)
	}
	return opt, pos
}

// FormatUsage is format_usage().
func (p *ArgParser) FormatUsage() string {
	prefix := "usage: "
	opt, pos := p.usageParts()
	all := append([]string{p.Prog}, append(append([]string{}, opt...), pos...)...)
	usage := strings.Join(all, " ")
	width := helpWidth()
	if len(prefix)+len(usage) > width {
		getLines := func(parts []string, indent string, withPrefix bool) []string {
			var lines []string
			var line []string
			lineLen := len(indent) - 1
			if withPrefix {
				lineLen = len(prefix) - 1
			}
			for _, part := range parts {
				if lineLen+1+len(part) > width && len(line) > 0 {
					lines = append(lines, indent+strings.Join(line, " "))
					line = nil
					lineLen = len(indent) - 1
				}
				line = append(line, part)
				lineLen += len(part) + 1
			}
			if len(line) > 0 {
				lines = append(lines, indent+strings.Join(line, " "))
			}
			if withPrefix && len(lines) > 0 {
				lines[0] = lines[0][len(indent):]
			}
			return lines
		}
		var lines []string
		if float64(len(prefix)+len(p.Prog)) <= 0.75*float64(width) {
			indent := strings.Repeat(" ", len(prefix)+len(p.Prog)+1)
			if len(opt) > 0 {
				lines = getLines(append([]string{p.Prog}, opt...), indent, true)
				lines = append(lines, getLines(pos, indent, false)...)
			} else if len(pos) > 0 {
				lines = getLines(append([]string{p.Prog}, pos...), indent, true)
			} else {
				lines = []string{p.Prog}
			}
		} else {
			indent := strings.Repeat(" ", len(prefix))
			parts := append(append([]string{}, opt...), pos...)
			lines = getLines(parts, indent, false)
			if len(lines) > 1 {
				lines = append(getLines(opt, indent, false), getLines(pos, indent, false)...)
			}
			lines = append([]string{p.Prog}, lines...)
		}
		usage = strings.Join(lines, "\n")
	}
	return prefix + usage + "\n"
}

func wrapText(text string, width int) []string {
	words := strings.Fields(text)
	var lines []string
	line := ""
	for _, w := range words {
		if line == "" {
			line = w
		} else if len(line)+1+len(w) > width {
			lines = append(lines, line)
			line = w
		} else {
			line += " " + w
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

func (a *Arg) invocation() string {
	if a.Flags == nil {
		return a.metavar()
	}
	args := a.formatArgs()
	parts := make([]string, len(a.Flags))
	for i, f := range a.Flags {
		parts[i] = f
		if args != "" {
			parts[i] += " " + args
		}
	}
	return strings.Join(parts, ", ")
}

// FormatHelp is format_help().
func (p *ArgParser) FormatHelp() string {
	width := helpWidth()
	var b strings.Builder
	b.WriteString(p.FormatUsage())
	writeText := func(text string) {
		if text == "" {
			return
		}
		b.WriteString("\n")
		if p.RawText {
			b.WriteString(text + "\n")
			return
		}
		for _, l := range wrapText(text, width) {
			b.WriteString(l + "\n")
		}
	}
	writeText(p.Description)
	maxPos := 24
	if width-20 < maxPos {
		maxPos = width - 20
	}
	if maxPos < 4 {
		maxPos = 4
	}
	invLen := 0
	// help_position = min(max(len(invocation) + indent) + 2, max_help_position)
	for _, a := range p.args {
		if l := len(a.invocation()) + 2 + 2; l > invLen {
			invLen = l
		}
	}
	if invLen > maxPos {
		invLen = maxPos
	}
	section := func(title string, args []*Arg) {
		if len(args) == 0 {
			return
		}
		b.WriteString("\n" + title + ":\n")
		for _, a := range args {
			inv := "  " + a.invocation()
			helpText := strings.ReplaceAll(a.Help, "%(default)s", PyStr(a.Default))
			helpText = strings.ReplaceAll(helpText, "%%", "%")
			if helpText == "" {
				b.WriteString(inv + "\n")
				continue
			}
			helpLines := wrapText(helpText, width-invLen)
			if len(helpLines) == 0 {
				helpLines = []string{""}
			}
			if len(inv)+2 <= invLen {
				b.WriteString(inv + strings.Repeat(" ", invLen-len(inv)) + helpLines[0] + "\n")
			} else {
				b.WriteString(inv + "\n" + strings.Repeat(" ", invLen) + helpLines[0] + "\n")
			}
			for _, l := range helpLines[1:] {
				b.WriteString(strings.Repeat(" ", invLen) + l + "\n")
			}
		}
	}
	var pos, opt []*Arg
	for _, a := range p.args {
		if a.group != nil {
			continue
		}
		if a.Flags == nil {
			pos = append(pos, a)
		} else {
			opt = append(opt, a)
		}
	}
	section("positional arguments", pos)
	section("options", opt)
	for _, g := range p.groups {
		section(g.Title, g.args)
	}
	writeText(p.Epilog)
	return b.String()
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
