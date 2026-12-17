package prcoord

// A scanner for the imports of Python test files (the project's own
// sources, read to map tests to the modules they import). It follows
// ast.Import and level-0 ast.ImportFrom nodes without a Python interpreter.

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// pythonImports lists the names ast.walk would collect from Import
// nodes (alias names) and level-0 ImportFrom nodes (module and
// module.alias) anywhere in the file. ok is false when the source is
// detectably invalid (Python's ast.parse raises SyntaxError and the file is
// skipped): undecodable UTF-8 without a coding cookie, NUL bytes,
// unterminated strings, unbalanced brackets, a trailing line continuation
// or characters Python never accepts outside strings ($ ? `). Other syntax
// errors are not detected, so such files still contribute their imports.
func pythonImports(data []byte) (names []string, ok bool) {
	if strings.IndexByte(string(data), 0) >= 0 {
		return nil, false
	}
	src := string(data)
	src = strings.TrimPrefix(src, "\ufeff")
	if !utf8.ValidString(src) {
		if !pyLatin1Cookie(src) {
			return nil, false
		}
		runes := make([]rune, len(data))
		for i, b := range data {
			runes[i] = rune(b)
		}
		src = string(runes)
	}
	toks, ok := pyTokenize(src)
	if !ok {
		return nil, false
	}
	// Split into statements: logical lines, ';' and ':' at bracket depth 0.
	start := true
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind == tokNewline || (t.kind == tokOp && (t.text == ";" || t.text == ":") && t.depth == 0) {
			start = true
			continue
		}
		if !start {
			continue
		}
		start = false
		if t.kind != tokName {
			continue
		}
		// Python 3.15 lazy imports (PEP 810): `lazy import x`, `lazy from x import y`.
		if t.text == "lazy" && i+1 < len(toks) && toks[i+1].kind == tokName && (toks[i+1].text == "import" || toks[i+1].text == "from") {
			i++
			t = toks[i]
		}
		switch t.text {
		case "import":
			i = pyParseImport(toks, i+1, &names)
		case "from":
			i = pyParseFrom(toks, i+1, &names)
		}
	}
	return names, true
}

var pyCodingRe = regexp.MustCompile(`^[ \t\f]*#.*?coding[:=][ \t]*([-\w.]+)`)

// pyLatin1Cookie reports whether the first two lines declare a source
// encoding other than UTF-8 (which the scanner reads as Latin-1).
func pyLatin1Cookie(src string) bool {
	lines := strings.SplitN(src, "\n", 3)
	if len(lines) > 2 {
		lines = lines[:2]
	}
	for _, line := range lines {
		if m := pyCodingRe.FindStringSubmatch(line); m != nil {
			enc := strings.ToLower(strings.ReplaceAll(m[1], "_", "-"))
			return enc != "utf-8" && enc != "utf8"
		}
	}
	return false
}

const (
	tokName = iota
	tokOp
	tokOther
	tokNewline
)

type pyToken struct {
	kind  int
	text  string
	depth int
}

func pyIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_ID_Start, r)
}

func pyIdentPart(r rune) bool {
	return pyIdentStart(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) ||
		unicode.Is(unicode.Nd, r) || unicode.Is(unicode.Pc, r) || unicode.Is(unicode.Other_ID_Continue, r)
}

func pyStringPrefix(s string) bool {
	switch strings.ToLower(s) {
	case "r", "u", "b", "f", "t", "br", "rb", "fr", "rf", "tr", "rt":
		return true
	}
	return false
}

// pyTokenize produces names, operators and logical NEWLINE tokens,
// skipping comments and string literals (f-string replacement fields are
// scanned for nested strings but contribute no tokens). ok is false at the
// first detected syntax error.
func pyTokenize(src string) (toks []pyToken, ok bool) {
	var brackets []rune
	rs := []rune(src)
	n := len(rs)
	pairs := map[rune]rune{')': '(', ']': '[', '}': '{'}
	for i := 0; i < n; {
		c := rs[i]
		switch {
		case c == '#':
			for i < n && rs[i] != '\n' && rs[i] != '\r' {
				i++
			}
		case c == '\\':
			j := i + 1
			if j < n && rs[j] == '\r' {
				j++
			}
			if j < n && rs[j] == '\n' {
				i = j + 1
				if i >= n {
					return nil, false
				}
				continue
			}
			if j < n && rs[j-1] == '\r' {
				i = j
				continue
			}
			return nil, false
		case c == '\n' || c == '\r':
			if len(brackets) == 0 && len(toks) > 0 && toks[len(toks)-1].kind != tokNewline {
				toks = append(toks, pyToken{kind: tokNewline})
			}
			i++
		case c == ' ' || c == '\t' || c == '\f':
			i++
		case c == '"' || c == '\'':
			end, ok := pySkipString(rs, i, "")
			if !ok {
				return nil, false
			}
			toks = append(toks, pyToken{kind: tokOther, text: "str", depth: len(brackets)})
			i = end
		case pyIdentStart(c):
			j := i
			for j < n && pyIdentPart(rs[j]) {
				j++
			}
			word := string(rs[i:j])
			if j < n && (rs[j] == '"' || rs[j] == '\'') && pyStringPrefix(word) {
				end, ok := pySkipString(rs, j, strings.ToLower(word))
				if !ok {
					return nil, false
				}
				toks = append(toks, pyToken{kind: tokOther, text: "str", depth: len(brackets)})
				i = end
				continue
			}
			toks = append(toks, pyToken{kind: tokName, text: word, depth: len(brackets)})
			i = j
		case unicode.IsDigit(c) || (c == '.' && i+1 < n && unicode.IsDigit(rs[i+1])):
			j := i
			for j < n && (pyIdentPart(rs[j]) || rs[j] == '.' ||
				((rs[j] == '+' || rs[j] == '-') && (rs[j-1] == 'e' || rs[j-1] == 'E') && !strings.ContainsAny(string(rs[i:j]), "xX"))) {
				j++
			}
			toks = append(toks, pyToken{kind: tokOther, text: "num", depth: len(brackets)})
			i = j
		case c == '(' || c == '[' || c == '{':
			toks = append(toks, pyToken{kind: tokOp, text: string(c), depth: len(brackets)})
			brackets = append(brackets, c)
			i++
		case c == ')' || c == ']' || c == '}':
			if len(brackets) == 0 || brackets[len(brackets)-1] != pairs[c] {
				return nil, false
			}
			brackets = brackets[:len(brackets)-1]
			toks = append(toks, pyToken{kind: tokOp, text: string(c), depth: len(brackets)})
			i++
		case c == '$' || c == '?' || c == '`':
			return nil, false
		case c == '.' && i+2 < n && rs[i+1] == '.' && rs[i+2] == '.':
			toks = append(toks, pyToken{kind: tokOp, text: "...", depth: len(brackets)})
			i += 3
		case c == ':' && i+1 < n && rs[i+1] == '=':
			toks = append(toks, pyToken{kind: tokOp, text: ":=", depth: len(brackets)})
			i += 2
		default:
			toks = append(toks, pyToken{kind: tokOp, text: string(c), depth: len(brackets)})
			i++
		}
	}
	if len(brackets) != 0 {
		return nil, false
	}
	toks = append(toks, pyToken{kind: tokNewline})
	return toks, true
}

// pySkipString returns the index after the string literal starting
// at the quote rs[i]; prefix decides raw and f-string handling.
func pySkipString(rs []rune, i int, prefix string) (int, bool) {
	n := len(rs)
	q := rs[i]
	raw := strings.Contains(prefix, "r")
	fmtStr := strings.Contains(prefix, "f") || strings.Contains(prefix, "t")
	triple := i+2 < n && rs[i+1] == q && rs[i+2] == q
	j := i + 1
	if triple {
		j = i + 3
	}
	for j < n {
		c := rs[j]
		switch {
		case c == '\\':
			if fmtStr && !raw && j+2 < n && rs[j+1] == 'N' && rs[j+2] == '{' {
				for j < n && rs[j] != '}' && rs[j] != q {
					j++
				}
				continue
			}
			if fmtStr && raw && j+1 < n && (rs[j+1] == '{' || rs[j+1] == '}') {
				j++
				continue
			}
			if j+2 < n && rs[j+1] == '\r' && rs[j+2] == '\n' {
				j += 3
				continue
			}
			j += 2
			continue
		case !triple && (c == '\n' || c == '\r'):
			return 0, false
		case c == q:
			if !triple {
				return j + 1, true
			}
			if j+2 < n && rs[j+1] == q && rs[j+2] == q {
				return j + 3, true
			}
		case fmtStr && c == '{':
			if j+1 < n && rs[j+1] == '{' {
				j += 2
				continue
			}
			end, ok := pySkipField(rs, j+1, q, triple, raw)
			if !ok {
				return 0, false
			}
			j = end
			continue
		}
		j++
	}
	return 0, false
}

// pySkipField skips an f-string replacement field up to its closing
// brace, following nested brackets, strings and comments (PEP 701) and the
// format spec after a top-level ':' (which may hold nested fields).
func pySkipField(rs []rune, j int, q rune, triple, raw bool) (int, bool) {
	depth := 0
	n := len(rs)
	for j < n {
		c := rs[j]
		switch {
		case c == '"' || c == '\'':
			k := j - 1
			for k >= 0 && pyIdentPart(rs[k]) {
				k--
			}
			end, ok := pySkipString(rs, j, strings.ToLower(string(rs[k+1:j])))
			if !ok {
				return 0, false
			}
			j = end
			continue
		case c == '#':
			for j < n && rs[j] != '\n' {
				j++
			}
			continue
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']':
			depth--
		case c == '}':
			if depth == 0 {
				return j + 1, true
			}
			depth--
		case c == '!' && depth == 0 && j+1 < n && rs[j+1] != '=':
			j++
			continue
		case c == ':' && depth == 0:
			return pySkipSpec(rs, j+1, q, triple, raw)
		}
		j++
	}
	return 0, false
}

// pySkipSpec skips a format spec up to the field's closing brace.
func pySkipSpec(rs []rune, j int, q rune, triple, raw bool) (int, bool) {
	n := len(rs)
	for j < n {
		c := rs[j]
		switch {
		case c == '}':
			return j + 1, true
		case c == '{':
			end, ok := pySkipField(rs, j+1, q, triple, raw)
			if !ok {
				return 0, false
			}
			j = end
			continue
		case c == '\\' && !raw:
			j += 2
			continue
		case c == q && !triple:
			return 0, false
		case !triple && (c == '\n' || c == '\r'):
			return 0, false
		}
		j++
	}
	return 0, false
}

// pyDotted reads NAME ('.' NAME)* starting at toks[i].
func pyDotted(toks []pyToken, i int) (string, int) {
	if i >= len(toks) || toks[i].kind != tokName {
		return "", i
	}
	parts := []string{toks[i].text}
	i++
	for i+1 < len(toks) && toks[i].kind == tokOp && toks[i].text == "." && toks[i+1].kind == tokName {
		parts = append(parts, toks[i+1].text)
		i += 2
	}
	return strings.Join(parts, "."), i
}

// pyParseImport handles `import a.b as c, d`; returns the index of
// the last consumed token.
func pyParseImport(toks []pyToken, i int, names *[]string) int {
	for {
		name, j := pyDotted(toks, i)
		if name == "" {
			return i - 1
		}
		*names = append(*names, name)
		i = j
		if i+1 < len(toks) && toks[i].kind == tokName && toks[i].text == "as" {
			i += 2
		}
		if i < len(toks) && toks[i].kind == tokOp && toks[i].text == "," {
			i++
			continue
		}
		return i - 1
	}
}

// pyParseFrom handles `from [.]*module import names`.
func pyParseFrom(toks []pyToken, i int, names *[]string) int {
	level := 0
	for i < len(toks) && toks[i].kind == tokOp && (toks[i].text == "." || toks[i].text == "...") {
		level += len(toks[i].text)
		i++
	}
	module, j := pyDotted(toks, i)
	i = j
	if i >= len(toks) || toks[i].kind != tokName || toks[i].text != "import" {
		return i - 1
	}
	i++
	paren := i < len(toks) && toks[i].kind == tokOp && toks[i].text == "("
	if paren {
		i++
	}
	var aliases []string
	for i < len(toks) {
		t := toks[i]
		if t.kind == tokOp && t.text == "*" {
			aliases = append(aliases, "*")
			i++
		} else if t.kind == tokName {
			aliases = append(aliases, t.text)
			i++
			if i+1 < len(toks) && toks[i].kind == tokName && toks[i].text == "as" {
				i += 2
			}
		} else {
			break
		}
		if i < len(toks) && toks[i].kind == tokOp && toks[i].text == "," {
			i++
			continue
		}
		break
	}
	if paren && i < len(toks) && toks[i].kind == tokOp && toks[i].text == ")" {
		i++
	}
	if level == 0 && module != "" {
		*names = append(*names, module)
		for _, a := range aliases {
			*names = append(*names, module+"."+a)
		}
	}
	return i - 1
}
