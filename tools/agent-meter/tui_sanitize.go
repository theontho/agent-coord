package meter

import (
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

// Text the TUI shows comes from lease labels, agent names, messages, model-written
// titles and fleet peers, and any of it can carry terminal control sequences. Two
// layers keep them off the terminal: renderFrame cleans the strings held by the
// model when they change, so untrusted styling and newlines never reach layout, and
// tuiGuardFrame then drops everything but SGR styling from the finished frame, which
// also covers text that a new tab draws from somewhere else.

// stripAllEscapes removes ANSI/VT CSI, OSC, and 2-byte ESC sequences as well
// as stray ESC bytes from untrusted display strings.
func stripAllEscapes(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			break
		}
		switch s[i+1] {
		case '[': // CSI: ESC [ ... final byte 0x40..0x7e
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			if j < len(s) {
				i = j + 1
			} else {
				i = len(s)
			}
		case ']': // OSC: ESC ] ... BEL or ST (ESC \)
			j := i + 2
			for j < len(s) {
				if s[j] == 0x07 {
					j++
					break
				}
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
		case 'P', 'X', '^', '_': // DCS / SOS / PM / APC terminated by ST
			j := i + 2
			for j < len(s) {
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
		default: // 2-byte ESC sequence
			i += 2
		}
	}
	return b.String()
}

func stripANSI(s string) string {
	return stripAllEscapes(s)
}

// tuiSanitizeText strips terminal escape sequences and normalizes control
// characters (turning newlines, carriage returns, and tabs into spaces and
// dropping C0/C1 controls) so untrusted text cannot disrupt frame geometry or
// emit terminal control actions.
func tuiSanitizeText(s string) string {
	if s == "" {
		return ""
	}
	asciiClean := true
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b >= 0x7f {
			asciiClean = false
			break
		}
	}
	if asciiClean {
		return s
	}
	if !strings.ContainsRune(s, 0x1b) {
		utf8Clean := true
		for i := 0; i < len(s); {
			b := s[i]
			if b < 0x80 {
				if b < 0x20 || b == 0x7f {
					utf8Clean = false
					break
				}
				i++
				continue
			}
			r, sz := utf8.DecodeRuneInString(s[i:])
			if (r == utf8.RuneError && sz == 1) || (r >= 0x80 && r <= 0x9f) {
				utf8Clean = false
				break
			}
			i += sz
		}
		if utf8Clean {
			return s
		}
	}
	s = stripAllEscapes(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			// drop C0/C1 control characters
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// tuiScanSGR checks whether s[i:] starts with a valid ANSI SGR sequence
// (\x1b[0-9;]*m) and returns the index immediately after 'm'.
func tuiScanSGR(s string, i int) (int, bool) {
	if i+2 >= len(s) || s[i] != 0x1b || s[i+1] != '[' {
		return i, false
	}
	j := i + 2
	for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';') {
		j++
	}
	if j < len(s) && s[j] == 'm' {
		return j + 1, true
	}
	return i, false
}

// tuiSkipEscape skips any CSI/OSC/ESC sequence starting at s[i] == 0x1b and
// returns the next byte index.
func tuiSkipEscape(s string, i int) int {
	if i+1 >= len(s) {
		return len(s)
	}
	switch s[i+1] {
	case '[':
		j := i + 2
		for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
			j++
		}
		if j < len(s) {
			return j + 1
		}
		return len(s)
	case ']':
		j := i + 2
		for j < len(s) {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return len(s)
	default:
		return i + 2
	}
}

// tuiRuneWidth returns the terminal cell width (0, 1, or 2) of r without
// external dependencies. Combining marks and format characters occupy 0 cells,
// East Asian Wide / Fullwidth and common wide emoji occupy 2 cells, and other
// printable runes occupy 1 cell.
func tuiRuneWidth(r rune) int {
	if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
		return 0
	}
	if r < 0x7f {
		return 1
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	// Hangul Jamo medial vowels and final consonants are zero-width when combined.
	if (r >= 0x1160 && r <= 0x11ff) || (r >= 0xd7b0 && r <= 0xd7ff) {
		return 0
	}
	if tuiIsWideRune(r) {
		return 2
	}
	return 1
}

func tuiIsWideRune(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115f: // Hangul Jamo init. consonants
		return true
	case r == 0x2329 || r == 0x232a:
		return true
	case r >= 0x231a && r <= 0x231b: // Watch, Hourglass
		return true
	case r >= 0x23e9 && r <= 0x23f3:
		return true
	case r >= 0x23f8 && r <= 0x23fa:
		return true
	case r >= 0x25fd && r <= 0x25fe:
		return true
	case r >= 0x2614 && r <= 0x2615:
		return true
	case r >= 0x2648 && r <= 0x2653:
		return true
	case r == 0x267f || r == 0x2693 || r == 0x26a1 || r == 0x26aa || r == 0x26ab:
		return true
	case r >= 0x26bd && r <= 0x26be:
		return true
	case r >= 0x26c4 && r <= 0x26c5:
		return true
	case r == 0x26ce || r == 0x26d4 || r == 0x26ea || r == 0x26f2 || r == 0x26f3 || r == 0x26f5 || r == 0x26fa || r == 0x26fd:
		return true
	case r == 0x2705 || r == 0x270a || r == 0x270b || r == 0x2728 || r == 0x274c || r == 0x274e:
		return true
	case r >= 0x2753 && r <= 0x2755:
		return true
	case r == 0x2757 || r == 0x2795 || r == 0x2796 || r == 0x2797 || r == 0x27b0 || r == 0x27bf:
		return true
	case r >= 0x2b1b && r <= 0x2b1c:
		return true
	case r == 0x2b50 || r == 0x2b55:
		return true
	case r >= 0x2e80 && r <= 0x303e: // CJK Radicals .. CJK Symbols
		return true
	case r >= 0x3041 && r <= 0x33ff: // Hiragana, Katakana, Bopomofo, CJK Compat
		return true
	case r >= 0x3400 && r <= 0x4dbf: // CJK Unified Ext A
		return true
	case r >= 0x4e00 && r <= 0xa4cf: // CJK Unified Ideographs .. Yi
		return true
	case r >= 0xa960 && r <= 0xa97f: // Hangul Jamo Extended-A
		return true
	case r >= 0xac00 && r <= 0xd7a3: // Hangul Syllables
		return true
	case r >= 0xf900 && r <= 0xfaff: // CJK Compatibility Ideographs
		return true
	case r >= 0xfe10 && r <= 0xfe19: // Vertical forms
		return true
	case r >= 0xfe30 && r <= 0xfe6f: // CJK Compatibility Forms
		return true
	case r >= 0xff01 && r <= 0xff60: // Fullwidth Forms
		return true
	case r >= 0xffe0 && r <= 0xffe6: // Fullwidth Signs
		return true
	case r >= 0x1f000 && r <= 0x1fbff: // Emoji & Symbols blocks
		return true
	case r >= 0x20000 && r <= 0x3fffd: // CJK Unified Ext B..I
		return true
	}
	return false
}

// tuiCellWidth is tuiRuneWidth with a short cut for what most of a frame is
// made of: ASCII, box drawing, blocks and Braille.
func tuiCellWidth(r rune) int {
	if (r >= 0x20 && r < 0x7f) || (r >= 0x2500 && r <= 0x25fc) || (r >= 0x2800 && r <= 0x28ff) {
		return 1
	}
	return tuiRuneWidth(r)
}

// tuiTruncateCells cuts plain text to at most n terminal cells.
func tuiTruncateCells(s string, n int) string {
	used := 0
	for i, r := range s {
		used += tuiCellWidth(r)
		if used > n {
			return s[:i]
		}
	}
	return s
}

// tuiTextIsClean reports whether s holds no control characters, escape
// sequences or invalid UTF-8. Newlines are allowed when keepNewlines is set.
func tuiTextIsClean(s string, keepNewlines bool) bool {
	ascii := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			ascii = false
		} else if (c < 0x20 && !(c == '\n' && keepNewlines)) || c == 0x7f {
			return false
		}
	}
	if ascii {
		return true
	}
	for i := 0; i < len(s); {
		r, sz := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && sz <= 1) || (r >= 0x80 && r <= 0x9f) {
			return false
		}
		i += sz
	}
	return true
}

func tuiCleanText(s string, keepNewlines bool) string {
	if tuiTextIsClean(s, keepNewlines) {
		return s
	}
	if !keepNewlines {
		return tuiSanitizeText(s)
	}
	// Strip escapes before splitting: a sequence may span lines.
	lines := strings.Split(strings.ReplaceAll(stripAllEscapes(s), "\r\n", "\n"), "\n")
	for i, ln := range lines {
		lines[i] = tuiSanitizeText(ln)
	}
	return strings.Join(lines, "\n")
}

// tuiCleanDepth bounds the walk through linked values; deeper strings are left
// to tuiGuardFrame.
const tuiCleanDepth = 24

var (
	tuiTimeType         = reflect.TypeOf(time.Time{})
	tuiInboxMessageType = reflect.TypeOf(TuiInboxMessage{})
	tuiTypeText         sync.Map // reflect.Type -> bool
)

// tuiTypeHasText reports whether values of t can hold strings, so sample
// arrays and other numeric data are skipped without being walked.
func tuiTypeHasText(t reflect.Type) bool {
	if v, ok := tuiTypeText.Load(t); ok {
		return v.(bool)
	}
	has := tuiScanTypeText(t, map[reflect.Type]bool{})
	tuiTypeText.Store(t, has)
	return has
}

func tuiScanTypeText(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t == tuiTimeType || seen[t] {
		return false
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.String, reflect.Interface:
		return true
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return tuiScanTypeText(t.Elem(), seen)
	case reflect.Map:
		return tuiScanTypeText(t.Key(), seen) || tuiScanTypeText(t.Elem(), seen)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if tuiScanTypeText(t.Field(i).Type, seen) {
				return true
			}
		}
	}
	return false
}

// tuiFieldIsMultiline reports whether field i of struct t is a message body,
// the one text the TUI lays out by its line breaks.
func tuiFieldIsMultiline(t reflect.Type, i int) bool {
	return t == tuiInboxMessageType && t.Field(i).Name == "Text"
}

// tuiValueIsClean reports whether every string reachable from v is clean.
func tuiValueIsClean(v reflect.Value, keepNewlines bool, depth int) bool {
	if depth > tuiCleanDepth || !tuiTypeHasText(v.Type()) {
		return true
	}
	switch v.Kind() {
	case reflect.String:
		return tuiTextIsClean(v.String(), keepNewlines)
	case reflect.Pointer, reflect.Interface:
		return v.IsNil() || tuiValueIsClean(v.Elem(), keepNewlines, depth+1)
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if !tuiValueIsClean(v.Index(i), keepNewlines, depth+1) {
				return false
			}
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if !tuiValueIsClean(v.Field(i), tuiFieldIsMultiline(v.Type(), i), depth+1) {
				return false
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			if !tuiValueIsClean(it.Key(), false, depth+1) || !tuiValueIsClean(it.Value(), keepNewlines, depth+1) {
				return false
			}
		}
	}
	return true
}

// tuiCleanValue cleans every string reachable from *p. Values behind pointers,
// slices and maps are replaced by cleaned copies rather than changed, since
// refresh goroutines and caches share them.
func tuiCleanValue[T any](p *T) {
	tuiCleanInto(reflect.ValueOf(p).Elem(), false, 0)
}

func tuiCleanInto(v reflect.Value, keepNewlines bool, depth int) {
	if tuiValueIsClean(v, keepNewlines, depth) {
		return
	}
	fresh := func(src reflect.Value) reflect.Value {
		n := reflect.New(src.Type()).Elem()
		n.Set(src)
		tuiCleanInto(n, keepNewlines, depth+1)
		return n
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(tuiCleanText(v.String(), keepNewlines))
	case reflect.Pointer:
		v.Set(fresh(v.Elem()).Addr())
	case reflect.Interface:
		v.Set(fresh(v.Elem()))
	case reflect.Slice:
		n := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(n, v)
		for i := 0; i < n.Len(); i++ {
			tuiCleanInto(n.Index(i), keepNewlines, depth+1)
		}
		v.Set(n)
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			tuiCleanInto(v.Index(i), keepNewlines, depth+1)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Field(i)
			if !f.CanSet() { // unexported
				f = reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
			}
			tuiCleanInto(f, tuiFieldIsMultiline(v.Type(), i), depth+1)
		}
	case reflect.Map:
		n := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			n.SetMapIndex(fresh(it.Key()), fresh(it.Value()))
		}
		v.Set(n)
	}
}

// tuiCleanKey identifies the display data last cleaned. Data that changes
// without changing the key is still covered by tuiGuardFrame.
type tuiCleanKey struct {
	snap          tuiRedactCacheKey
	sessionSeries *TuiSessionSeries
	jobSeries     *TuiJobSeries
	sessionID     string
	jobID         string
	numNav        int
	quotaHistKey  string
	numQuotaHist  int
	ok            bool
}

func (m *tuiModel) displayCleanKey() tuiCleanKey {
	return tuiCleanKey{
		snap:          m.redactCacheKey(),
		sessionSeries: m.sessionViewSeries,
		jobSeries:     m.jobViewSeries,
		sessionID:     m.sessionViewSession.Session,
		jobID:         m.jobViewJob.ID,
		numNav:        len(m.navStack),
		quotaHistKey:  m.quotaHistKey,
		numQuotaHist:  len(m.quotaHistPoints),
		ok:            true,
	}
}

// cleanDisplayData strips terminal control sequences from all text the model
// is about to draw, once per change of the data.
func (m *tuiModel) cleanDisplayData() {
	tuiCleanValue(&m.notice)
	tuiCleanValue(&m.quotaHistErr)
	if m.displayCleanKey() == m.cleanedKey {
		return
	}
	tuiCleanValue(&m.snap)
	tuiCleanValue(&m.sessionViewSession)
	tuiCleanValue(&m.sessionViewSeries)
	tuiCleanValue(&m.jobViewJob)
	tuiCleanValue(&m.jobViewSeries)
	tuiCleanValue(&m.navStack)
	tuiCleanValue(&m.quotaHistPoints)
	tuiCleanValue(&m.quotaHistEvents)
	m.cleanedKey = m.displayCleanKey()
}

// tuiGuardFrame is the last step before a frame is written: it drops every
// control character and escape sequence except newlines between rows and, when
// color is on, SGR styling. The TUI writes nothing else inside a frame.
func tuiGuardFrame(frame string, color bool) string {
	if tuiFrameIsSafe(frame, color) {
		return frame
	}
	var b strings.Builder
	b.Grow(len(frame))
	for n, line := range strings.Split(frame, "\n") {
		if n > 0 {
			b.WriteByte('\n')
		}
		for i := 0; i < len(line); {
			if line[i] == 0x1b {
				next, ok := tuiScanSGR(line, i)
				if !ok {
					next = min(tuiSkipEscape(line, i), len(line))
				} else if color {
					b.WriteString(line[i:next])
				}
				i = next
				continue
			}
			r, sz := utf8.DecodeRuneInString(line[i:])
			if r >= 0x20 && (r < 0x7f || r > 0x9f) {
				b.WriteRune(r)
			}
			i += sz
		}
	}
	return b.String()
}

func tuiFrameIsSafe(frame string, color bool) bool {
	for i := 0; i < len(frame); i++ {
		switch c := frame[i]; {
		case c == 0x1b:
			next, ok := tuiScanSGR(frame, i)
			if !ok || !color {
				return false
			}
			i = next - 1
		case (c < 0x20 && c != '\n') || c == 0x7f:
			return false
		case c == 0xc2 && i+1 < len(frame) && frame[i+1] <= 0x9f: // U+0080..U+009F
			return false
		}
	}
	return utf8.ValidString(frame)
}
