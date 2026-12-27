package prcoord

// A scanner for the imports of Python test files (the project's own
// sources, read to map tests to the modules they import). It follows
// ast.Import and level-0 ast.ImportFrom nodes without a Python interpreter.

import (
	"bytes"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	pyASCIIIdentStart [256]bool
	pyASCIIIdentPart  [256]bool
	pyASCIIDigit      [256]bool
	pyBracketPair     [256]byte
)

func init() {
	pyASCIIIdentStart['_'] = true
	pyASCIIIdentPart['_'] = true
	for c := 'a'; c <= 'z'; c++ {
		pyASCIIIdentStart[c] = true
		pyASCIIIdentPart[c] = true
	}
	for c := 'A'; c <= 'Z'; c++ {
		pyASCIIIdentStart[c] = true
		pyASCIIIdentPart[c] = true
	}
	for c := '0'; c <= '9'; c++ {
		pyASCIIDigit[c] = true
		pyASCIIIdentPart[c] = true
	}
	pyBracketPair[')'] = '('
	pyBracketPair[']'] = '['
	pyBracketPair['}'] = '{'
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// pythonImports lists the names ast.walk would collect from Import
// nodes (alias names) and level-0 ImportFrom nodes (module and
// module.alias) anywhere in the file. ok is false when the source is
// detectably invalid (Python's ast.parse raises SyntaxError and the file is
// skipped): undecodable UTF-8 without a coding cookie, NUL bytes,
// unterminated strings, unbalanced brackets, a trailing line continuation
// or characters Python never accepts outside strings ($ ? `). Other syntax
// errors are not detected, so such files still contribute their imports.
func pythonImports(data []byte) (names []string, ok bool) {
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, false
	}
	b := bytes.TrimPrefix(data, utf8BOM)
	if !utf8.Valid(b) {
		if !pyLatin1CookieBytes(b) {
			return nil, false
		}
		buf := make([]byte, 0, len(data)*2)
		for _, c := range data {
			buf = utf8.AppendRune(buf, rune(c))
		}
		b = buf
	}
	var bracketBuf [64]byte
	s := pyScanner{
		b:        b,
		brackets: bracketBuf[:0],
	}
	// Split into statements: logical lines, ';' and ':' at bracket depth 0.
	start := true
	for {
		t := s.next()
		if s.err {
			return nil, false
		}
		if t.kind == tokEOF {
			break
		}
		if t.kind == tokNewline || (t.kind == tokOp && t.depth == 0 && t.end-t.start == 1 && (b[t.start] == ';' || b[t.start] == ':')) {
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
		word := b[t.start:t.end]
		// Python 3.15 lazy imports (PEP 810): `lazy import x`, `lazy from x import y`.
		if len(word) == 4 && string(word) == "lazy" {
			t2 := s.next()
			if s.err {
				return nil, false
			}
			if t2.kind == tokName && (string(b[t2.start:t2.end]) == "import" || string(b[t2.start:t2.end]) == "from") {
				t = t2
				word = b[t.start:t.end]
			} else {
				s.pushBack(t2)
				continue
			}
		}
		switch string(word) {
		case "import":
			pyParseImportStream(&s, &names)
		case "from":
			pyParseFromStream(&s, &names)
		}
		if s.err {
			return nil, false
		}
	}
	if s.err {
		return nil, false
	}
	return names, true
}

var pyCodingRe = regexp.MustCompile(`^[ \t\f]*#.*?coding[:=][ \t]*([-\w.]+)`)

// pyLatin1CookieBytes reports whether the first two lines declare a source
// encoding other than UTF-8 (which the scanner reads as Latin-1).
func pyLatin1CookieBytes(src []byte) bool {
	rem := src
	for lineIdx := 0; lineIdx < 2 && len(rem) > 0; lineIdx++ {
		var line []byte
		if nl := bytes.IndexByte(rem, '\n'); nl >= 0 {
			line = rem[:nl]
			rem = rem[nl+1:]
		} else {
			line = rem
			rem = nil
		}
		if m := pyCodingRe.FindSubmatch(line); m != nil {
			enc := strings.ToLower(strings.ReplaceAll(string(m[1]), "_", "-"))
			return enc != "utf-8" && enc != "utf8"
		}
	}
	return false
}

const (
	tokEOF uint8 = iota
	tokName
	tokOp
	tokOther
	tokNewline
)

const (
	pyStrRaw uint8 = 1 << iota
	pyStrFmt
)

type pyTok struct {
	kind  uint8
	start int
	end   int
	depth int
}

type pyScanner struct {
	b        []byte
	i        int
	brackets []byte
	hadTok   bool
	lastNL   bool
	eofNL    bool
	err      bool
	peekN    int
	peekBuf  [2]pyTok
}

func (s *pyScanner) pushBack(t pyTok) {
	s.peekBuf[s.peekN] = t
	s.peekN++
}

func pyIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_ID_Start, r)
}

func pyIdentPart(r rune) bool {
	return pyIdentStart(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) ||
		unicode.Is(unicode.Nd, r) || unicode.Is(unicode.Pc, r) || unicode.Is(unicode.Other_ID_Continue, r)
}

func pyIsDigitAt(b []byte, i int) bool {
	c := b[i]
	if c < 0x80 {
		return pyASCIIDigit[c]
	}
	r, _ := utf8.DecodeRune(b[i:])
	return unicode.IsDigit(r)
}

func pyStringPrefixBytes(w []byte) (flags uint8, ok bool) {
	switch len(w) {
	case 1:
		switch w[0] | 0x20 {
		case 'r':
			return pyStrRaw, true
		case 'f', 't':
			return pyStrFmt, true
		case 'u', 'b':
			return 0, true
		}
	case 2:
		a, b := w[0]|0x20, w[1]|0x20
		if (a == 'b' && b == 'r') || (a == 'r' && b == 'b') {
			return pyStrRaw, true
		}
		if ((a == 'f' || a == 't') && b == 'r') || (a == 'r' && (b == 'f' || b == 't')) {
			return pyStrRaw | pyStrFmt, true
		}
	}
	return 0, false
}

// next returns the next token without allocating. Comments and string literals
// are skipped (f-string replacement fields are scanned for nested strings and
// syntax errors). s.err is set true at the first detected syntax error.
func (s *pyScanner) next() pyTok {
	if s.peekN > 0 {
		s.peekN--
		return s.peekBuf[s.peekN]
	}
	if s.err {
		return pyTok{kind: tokEOF}
	}
	b := s.b
	n := len(b)
	i := s.i
	for i < n {
		c := b[i]
		if c == ' ' || c == '\t' || c == '\f' {
			i++
			continue
		}
		if c == '#' {
			i++
			for i < n && b[i] != '\n' && b[i] != '\r' {
				i++
			}
			continue
		}
		if c == '\n' || c == '\r' {
			i++
			if len(s.brackets) == 0 && s.hadTok && !s.lastNL {
				s.i = i
				s.lastNL = true
				return pyTok{kind: tokNewline}
			}
			continue
		}
		if c == '\\' {
			j := i + 1
			if j < n && b[j] == '\r' {
				j++
			}
			if j < n && b[j] == '\n' {
				i = j + 1
				if i >= n {
					s.i = i
					s.err = true
					return pyTok{kind: tokEOF}
				}
				continue
			}
			if j < n && b[j-1] == '\r' {
				i = j
				continue
			}
			s.i = i
			s.err = true
			return pyTok{kind: tokEOF}
		}
		if c == '"' || c == '\'' {
			end, ok := pySkipStringBytes(b, i, 0)
			if !ok {
				s.i = i
				s.err = true
				return pyTok{kind: tokEOF}
			}
			s.i = end
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokOther, depth: len(s.brackets)}
		}
		if c < 0x80 && pyASCIIIdentStart[c] {
			j := i + 1
			for j < n {
				ch := b[j]
				if ch < 0x80 {
					if !pyASCIIIdentPart[ch] {
						break
					}
					j++
					continue
				}
				r, sz := utf8.DecodeRune(b[j:])
				if !pyIdentPart(r) {
					break
				}
				j += sz
			}
			if j < n && (b[j] == '"' || b[j] == '\'') && j-i <= 2 {
				if flags, isPrefix := pyStringPrefixBytes(b[i:j]); isPrefix {
					end, ok := pySkipStringBytes(b, j, flags)
					if !ok {
						s.i = j
						s.err = true
						return pyTok{kind: tokEOF}
					}
					s.i = end
					s.hadTok = true
					s.lastNL = false
					return pyTok{kind: tokOther, depth: len(s.brackets)}
				}
			}
			s.i = j
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokName, start: i, end: j, depth: len(s.brackets)}
		}
		if (c < 0x80 && pyASCIIDigit[c]) || (c == '.' && i+1 < n && pyIsDigitAt(b, i+1)) {
			j := i
			hasX := false
			var prev byte
			for j < n {
				ch := b[j]
				if ch < 0x80 {
					if pyASCIIIdentPart[ch] || ch == '.' {
						if ch == 'x' || ch == 'X' {
							hasX = true
						}
						prev = ch
						j++
						continue
					}
					if (ch == '+' || ch == '-') && (prev == 'e' || prev == 'E') && !hasX {
						prev = ch
						j++
						continue
					}
					break
				}
				r, sz := utf8.DecodeRune(b[j:])
				if !pyIdentPart(r) {
					break
				}
				prev = 0
				j += sz
			}
			s.i = j
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokOther, depth: len(s.brackets)}
		}
		if c == '(' || c == '[' || c == '{' {
			depth := len(s.brackets)
			s.brackets = append(s.brackets, c)
			s.i = i + 1
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokOp, start: i, end: i + 1, depth: depth}
		}
		if c == ')' || c == ']' || c == '}' {
			if len(s.brackets) == 0 || s.brackets[len(s.brackets)-1] != pyBracketPair[c] {
				s.i = i
				s.err = true
				return pyTok{kind: tokEOF}
			}
			s.brackets = s.brackets[:len(s.brackets)-1]
			s.i = i + 1
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokOp, start: i, end: i + 1, depth: len(s.brackets)}
		}
		if c == '$' || c == '?' || c == '`' {
			s.i = i
			s.err = true
			return pyTok{kind: tokEOF}
		}
		if c == '.' && i+2 < n && b[i+1] == '.' && b[i+2] == '.' {
			s.i = i + 3
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokOp, start: i, end: i + 3, depth: len(s.brackets)}
		}
		if c == ':' && i+1 < n && b[i+1] == '=' {
			s.i = i + 2
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokOp, start: i, end: i + 2, depth: len(s.brackets)}
		}
		if c < 0x80 {
			s.i = i + 1
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokOp, start: i, end: i + 1, depth: len(s.brackets)}
		}
		// Non-ASCII rune
		r, sz := utf8.DecodeRune(b[i:])
		if pyIdentStart(r) {
			j := i + sz
			for j < n {
				ch := b[j]
				if ch < 0x80 {
					if !pyASCIIIdentPart[ch] {
						break
					}
					j++
					continue
				}
				r2, sz2 := utf8.DecodeRune(b[j:])
				if !pyIdentPart(r2) {
					break
				}
				j += sz2
			}
			s.i = j
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokName, start: i, end: j, depth: len(s.brackets)}
		}
		if unicode.IsDigit(r) {
			j := i + sz
			hasX := false
			var prev byte
			for j < n {
				ch := b[j]
				if ch < 0x80 {
					if pyASCIIIdentPart[ch] || ch == '.' {
						if ch == 'x' || ch == 'X' {
							hasX = true
						}
						prev = ch
						j++
						continue
					}
					if (ch == '+' || ch == '-') && (prev == 'e' || prev == 'E') && !hasX {
						prev = ch
						j++
						continue
					}
					break
				}
				r2, sz2 := utf8.DecodeRune(b[j:])
				if !pyIdentPart(r2) {
					break
				}
				prev = 0
				j += sz2
			}
			s.i = j
			s.hadTok = true
			s.lastNL = false
			return pyTok{kind: tokOther, depth: len(s.brackets)}
		}
		s.i = i + sz
		s.hadTok = true
		s.lastNL = false
		return pyTok{kind: tokOp, start: i, end: i + sz, depth: len(s.brackets)}
	}
	s.i = n
	if len(s.brackets) != 0 {
		s.err = true
		return pyTok{kind: tokEOF}
	}
	if !s.eofNL {
		s.eofNL = true
		return pyTok{kind: tokNewline}
	}
	return pyTok{kind: tokEOF}
}

// pySkipStringBytes returns the byte index after the string literal starting
// at the quote b[i]; flags decides raw and f-string handling.
func pySkipStringBytes(b []byte, i int, flags uint8) (int, bool) {
	n := len(b)
	q := b[i]
	raw := flags&pyStrRaw != 0
	fmtStr := flags&pyStrFmt != 0
	triple := i+2 < n && b[i+1] == q && b[i+2] == q
	j := i + 1
	if triple {
		j = i + 3
	}
	for j < n {
		c := b[j]
		switch {
		case c == '\\':
			if fmtStr && !raw && j+2 < n && b[j+1] == 'N' && b[j+2] == '{' {
				for j < n && b[j] != '}' && b[j] != q {
					j++
				}
				continue
			}
			if fmtStr && raw && j+1 < n && (b[j+1] == '{' || b[j+1] == '}') {
				j++
				continue
			}
			if j+2 < n && b[j+1] == '\r' && b[j+2] == '\n' {
				j += 3
				continue
			}
			if j+1 < n && b[j+1] >= 0x80 {
				_, sz := utf8.DecodeRune(b[j+1:])
				j += 1 + sz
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
			if j+2 < n && b[j+1] == q && b[j+2] == q {
				return j + 3, true
			}
		case fmtStr && c == '{':
			if j+1 < n && b[j+1] == '{' {
				j += 2
				continue
			}
			end, ok := pySkipFieldBytes(b, j+1, q, triple, raw)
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

// pySkipFieldBytes skips an f-string replacement field up to its closing
// brace, following nested brackets, strings and comments (PEP 701) and the
// format spec after a top-level ':' (which may hold nested fields).
func pySkipFieldBytes(b []byte, j int, q byte, triple, raw bool) (int, bool) {
	depth := 0
	n := len(b)
	for j < n {
		c := b[j]
		switch {
		case c == '"' || c == '\'':
			k := j - 1
			for k >= 0 {
				if b[k] < 0x80 {
					if !pyASCIIIdentPart[b[k]] {
						break
					}
					k--
					continue
				}
				r, sz := utf8.DecodeLastRune(b[:k+1])
				if !pyIdentPart(r) {
					break
				}
				k -= sz
			}
			subFlags, _ := pyStringPrefixBytes(b[k+1 : j])
			end, ok := pySkipStringBytes(b, j, subFlags)
			if !ok {
				return 0, false
			}
			j = end
			continue
		case c == '#':
			for j < n && b[j] != '\n' {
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
		case c == '!' && depth == 0 && j+1 < n && b[j+1] != '=':
			j++
			continue
		case c == ':' && depth == 0:
			return pySkipSpecBytes(b, j+1, q, triple, raw)
		}
		j++
	}
	return 0, false
}

// pySkipSpecBytes skips a format spec up to the field's closing brace.
func pySkipSpecBytes(b []byte, j int, q byte, triple, raw bool) (int, bool) {
	n := len(b)
	for j < n {
		c := b[j]
		switch {
		case c == '}':
			return j + 1, true
		case c == '{':
			end, ok := pySkipFieldBytes(b, j+1, q, triple, raw)
			if !ok {
				return 0, false
			}
			j = end
			continue
		case c == '\\' && !raw:
			if j+1 < n && b[j+1] >= 0x80 {
				_, sz := utf8.DecodeRune(b[j+1:])
				j += 1 + sz
				continue
			}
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

// pyDottedStream reads NAME ('.' NAME)* from s, pushing back the first
// unconsumed token.
func pyDottedStream(s *pyScanner) string {
	first := s.next()
	if s.err || first.kind != tokName {
		if !s.err {
			s.pushBack(first)
		}
		return ""
	}
	t := s.next()
	if s.err {
		return ""
	}
	if !(t.kind == tokOp && t.end-t.start == 1 && s.b[t.start] == '.') {
		s.pushBack(t)
		return string(s.b[first.start:first.end])
	}
	nextName := s.next()
	if s.err {
		return ""
	}
	if nextName.kind != tokName {
		s.pushBack(nextName)
		s.pushBack(t)
		return string(s.b[first.start:first.end])
	}
	var buf [128]byte
	out := append(buf[:0], s.b[first.start:first.end]...)
	out = append(out, '.')
	out = append(out, s.b[nextName.start:nextName.end]...)
	for {
		dot := s.next()
		if s.err {
			return ""
		}
		if !(dot.kind == tokOp && dot.end-dot.start == 1 && s.b[dot.start] == '.') {
			s.pushBack(dot)
			return string(out)
		}
		part := s.next()
		if s.err {
			return ""
		}
		if part.kind != tokName {
			s.pushBack(part)
			s.pushBack(dot)
			return string(out)
		}
		out = append(out, '.')
		out = append(out, s.b[part.start:part.end]...)
	}
}

// pyParseImportStream handles `import a.b as c, d`.
func pyParseImportStream(s *pyScanner, names *[]string) {
	for {
		name := pyDottedStream(s)
		if s.err || name == "" {
			return
		}
		*names = append(*names, name)
		t := s.next()
		if s.err {
			return
		}
		if t.kind == tokName && t.end-t.start == 2 && s.b[t.start] == 'a' && s.b[t.start+1] == 's' {
			alias := s.next()
			if s.err {
				return
			}
			if alias.kind == tokEOF {
				s.pushBack(alias)
				return
			}
			t = s.next()
			if s.err {
				return
			}
		}
		if t.kind == tokOp && t.end-t.start == 1 && s.b[t.start] == ',' {
			continue
		}
		s.pushBack(t)
		return
	}
}

// pyParseFromStream handles `from [.]*module import names`.
func pyParseFromStream(s *pyScanner, names *[]string) {
	level := 0
	for {
		t := s.next()
		if s.err {
			return
		}
		if t.kind == tokOp && ((t.end-t.start == 1 && s.b[t.start] == '.') || (t.end-t.start == 3 && s.b[t.start] == '.' && s.b[t.start+1] == '.' && s.b[t.start+2] == '.')) {
			level += t.end - t.start
			continue
		}
		s.pushBack(t)
		break
	}
	module := pyDottedStream(s)
	if s.err {
		return
	}
	t := s.next()
	if s.err {
		return
	}
	if t.kind != tokName || string(s.b[t.start:t.end]) != "import" {
		s.pushBack(t)
		return
	}
	t = s.next()
	if s.err {
		return
	}
	paren := t.kind == tokOp && t.end-t.start == 1 && s.b[t.start] == '('
	if !paren {
		s.pushBack(t)
	}
	emit := level == 0 && module != ""
	if emit {
		*names = append(*names, module)
	}
	for {
		t = s.next()
		if s.err {
			return
		}
		if t.kind == tokOp && t.end-t.start == 1 && s.b[t.start] == '*' {
			if emit {
				*names = append(*names, module+".*")
			}
		} else if t.kind == tokName {
			if emit {
				*names = append(*names, module+"."+string(s.b[t.start:t.end]))
			}
			t2 := s.next()
			if s.err {
				return
			}
			if t2.kind == tokName && t2.end-t2.start == 2 && s.b[t2.start] == 'a' && s.b[t2.start+1] == 's' {
				alias := s.next()
				if s.err {
					return
				}
				if alias.kind == tokEOF {
					s.pushBack(alias)
					return
				}
			} else {
				s.pushBack(t2)
			}
		} else {
			s.pushBack(t)
			break
		}
		sep := s.next()
		if s.err {
			return
		}
		if sep.kind == tokOp && sep.end-sep.start == 1 && s.b[sep.start] == ',' {
			continue
		}
		s.pushBack(sep)
		break
	}
	if paren {
		cl := s.next()
		if s.err {
			return
		}
		if !(cl.kind == tokOp && cl.end-cl.start == 1 && s.b[cl.start] == ')') {
			s.pushBack(cl)
		}
	}
}
