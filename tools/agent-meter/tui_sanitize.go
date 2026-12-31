package meter

import (
	"maps"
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

// tuiCleanKey identifies the display data last cleaned per source partition.
// Data that changes without changing the key is still covered by tuiGuardFrame.
type tuiCleanStatusKey struct {
	statusGen uint64
	host      string
	statusErr string
	statusLen int
	ok        bool
}

type tuiCleanInboxKey struct {
	inboxGen  uint64
	otherGen  uint64
	inboxErr  string
	alertsErr string
	numInbox  int
	numAlerts int
	numUnread int
	ok        bool
}

type tuiCleanQuotaKey struct {
	quotaGen      uint64
	otherGen      uint64
	quotaAt       int64
	quotaErr      string
	orgCreditsErr string
	orgCredits    *OrgCreditReport
	numQuotas     int
	numProvStatus int
	ok            bool
}

type tuiCleanQuotaHistKey struct {
	quotaHistKey string
	numQuotaHist int
	numEvents    int
	ok           bool
}

type tuiCleanRestKey struct {
	otherGen      uint64
	usageErr      string
	linkedErr     string
	jobsErr       string
	bedsideErr    string
	storageErr    string
	fleetErr      string
	agentsErr     string
	peaksErr      string
	reportErr     string
	fleet         *FleetSnapshot
	storage       *AgentStorageReport
	numSessions   int
	numJobs       int
	numUsageRows  int
	numAgents     int
	numPeaks      int
	numReport     int
	sessionSeries *TuiSessionSeries
	jobSeries     *TuiJobSeries
	sessionID     string
	jobID         string
	numNav        int
	ok            bool
}

type tuiCleanKey struct {
	status    tuiCleanStatusKey
	inbox     tuiCleanInboxKey
	quota     tuiCleanQuotaKey
	quotaHist tuiCleanQuotaHistKey
	rest      tuiCleanRestKey
}

func strIsClean(s string, keepNewlines bool) bool {
	return s == "" || tuiTextIsClean(s, keepNewlines)
}

func strSliceIsClean(in []string) bool {
	for i := range in {
		if in[i] != "" && !tuiTextIsClean(in[i], false) {
			return false
		}
	}
	return true
}

func cleanStrField(s *string, keepNewlines bool) bool {
	if *s == "" || tuiTextIsClean(*s, keepNewlines) {
		return false
	}
	*s = tuiCleanText(*s, keepNewlines)
	return true
}

func cleanStrSlice(in []string) ([]string, bool) {
	for i := range in {
		if in[i] != "" && !tuiTextIsClean(in[i], false) {
			out := make([]string, len(in))
			copy(out, in[:i])
			for j := i; j < len(in); j++ {
				out[j] = tuiCleanText(in[j], false)
			}
			return out, true
		}
	}
	return in, false
}

func cleanSlice[T any](in []T, isClean func(*T) bool, cleanItem func(*T) bool) ([]T, bool) {
	for i := range in {
		if !isClean(&in[i]) {
			out := make([]T, len(in))
			copy(out, in[:i])
			for j := i; j < len(in); j++ {
				out[j] = in[j]
				cleanItem(&out[j])
			}
			return out, true
		}
	}
	return in, false
}

func sliceIsClean[T any](in []T, isClean func(*T) bool) bool {
	for i := range in {
		if !isClean(&in[i]) {
			return false
		}
	}
	return true
}

func cleanAnyValue(v any, depth int) (any, bool) {
	if v == nil || depth > tuiCleanDepth {
		return v, false
	}
	switch x := v.(type) {
	case string:
		if x == "" || tuiTextIsClean(x, false) {
			return v, false
		}
		return tuiCleanText(x, false), true
	case int, int64, float64, bool, uint64, int32, uint32, float32, time.Time:
		return v, false
	case map[string]any:
		m, changed := cleanAnyMap(x, depth+1)
		if !changed {
			return v, false
		}
		return m, true
	case []any:
		s, changed := cleanAnySlice(x, depth+1)
		if !changed {
			return v, false
		}
		return s, true
	case []*Alert:
		s, changed := cleanAlertPtrSlice(x)
		if !changed {
			return v, false
		}
		return s, true
	case []string:
		s, changed := cleanStrSlice(x)
		if !changed {
			return v, false
		}
		return s, true
	default:
		// Rare custom value inside dynamic status map: fall back safely to copy-on-write reflection.
		cp := v
		if tuiValueIsClean(reflect.ValueOf(cp), false, depth) {
			return v, false
		}
		tuiCleanValue(&cp)
		return cp, true
	}
}

func cleanAnyMap(m map[string]any, depth int) (map[string]any, bool) {
	if len(m) == 0 || depth > tuiCleanDepth {
		return m, false
	}
	var out map[string]any
	for k, v := range m {
		kClean := tuiTextIsClean(k, false)
		cv, vChanged := cleanAnyValue(v, depth+1)
		if kClean && !vChanged {
			continue
		}
		if out == nil {
			out = maps.Clone(m)
		}
		if !kClean {
			delete(out, k)
			out[tuiCleanText(k, false)] = cv
		} else {
			out[k] = cv
		}
	}
	if out == nil {
		return m, false
	}
	return out, true
}

func cleanAnySlice(in []any, depth int) ([]any, bool) {
	if len(in) == 0 || depth > tuiCleanDepth {
		return in, false
	}
	for i := range in {
		if cv, ch := cleanAnyValue(in[i], depth+1); ch {
			out := make([]any, len(in))
			copy(out, in[:i])
			out[i] = cv
			for j := i + 1; j < len(in); j++ {
				nv, _ := cleanAnyValue(in[j], depth+1)
				out[j] = nv
			}
			return out, true
		}
	}
	return in, false
}

func cleanMapSlice(in []map[string]any, depth int) ([]map[string]any, bool) {
	if len(in) == 0 || depth > tuiCleanDepth {
		return in, false
	}
	for i := range in {
		if cm, ch := cleanAnyMap(in[i], depth+1); ch {
			out := make([]map[string]any, len(in))
			copy(out, in[:i])
			out[i] = cm
			for j := i + 1; j < len(in); j++ {
				nm, _ := cleanAnyMap(in[j], depth+1)
				out[j] = nm
			}
			return out, true
		}
	}
	return in, false
}

func alertPtrIsClean(pp **Alert) bool {
	a := *pp
	if a == nil {
		return true
	}
	return strIsClean(a.Kind, false) && strIsClean(a.Subject, false) &&
		strIsClean(a.Detail, false) && strIsClean(a.Agent, false) && strIsClean(a.Lease, false)
}

func cleanAlertPtrSlice(in []*Alert) ([]*Alert, bool) {
	return cleanSlice(in, alertPtrIsClean, func(pp **Alert) bool {
		a := *pp
		if a == nil {
			return false
		}
		cp := *a
		ch := cleanStrField(&cp.Kind, false)
		ch = cleanStrField(&cp.Subject, false) || ch
		ch = cleanStrField(&cp.Detail, false) || ch
		ch = cleanStrField(&cp.Agent, false) || ch
		ch = cleanStrField(&cp.Lease, false) || ch
		if ch {
			*pp = &cp
		}
		return ch
	})
}

func inboxMessageIsClean(msg *TuiInboxMessage) bool {
	return strIsClean(msg.From, false) && strIsClean(msg.To, false) &&
		strIsClean(msg.Text, true) && strIsClean(msg.Host, false)
}

func cleanInboxMessageItem(msg *TuiInboxMessage) bool {
	ch := cleanStrField(&msg.From, false)
	ch = cleanStrField(&msg.To, false) || ch
	ch = cleanStrField(&msg.Text, true) || ch
	ch = cleanStrField(&msg.Host, false) || ch
	return ch
}

func alertItemIsClean(al *TuiAlertItem) bool {
	return strIsClean(al.Event, false) && strIsClean(al.Kind, false) &&
		strIsClean(al.Subject, false) && strIsClean(al.Detail, false) &&
		strIsClean(al.Agent, false) && strIsClean(al.Lease, false) &&
		strIsClean(al.Host, false)
}

func cleanAlertItem(al *TuiAlertItem) bool {
	ch := cleanStrField(&al.Event, false)
	ch = cleanStrField(&al.Kind, false) || ch
	ch = cleanStrField(&al.Subject, false) || ch
	ch = cleanStrField(&al.Detail, false) || ch
	ch = cleanStrField(&al.Agent, false) || ch
	ch = cleanStrField(&al.Lease, false) || ch
	ch = cleanStrField(&al.Host, false) || ch
	return ch
}

func usageRowIsClean(r *UsageRow) bool {
	return strIsClean(r.Key, false) && strSliceIsClean(r.Hosts)
}

func cleanUsageRow(r *UsageRow) bool {
	ch := cleanStrField(&r.Key, false)
	if h, hc := cleanStrSlice(r.Hosts); hc {
		r.Hosts = h
		ch = true
	}
	return ch
}

func liveSessionIsClean(s *LiveAgentSession) bool {
	return strIsClean(s.Kind, false) && strIsClean(s.Session, false) &&
		strIsClean(s.Repo, false) && strIsClean(s.Branch, false) &&
		strIsClean(s.Model, false) && strIsClean(s.Title, false) &&
		strIsClean(s.State, false)
}

func cleanLiveSession(s *LiveAgentSession) bool {
	ch := cleanStrField(&s.Kind, false)
	ch = cleanStrField(&s.Session, false) || ch
	ch = cleanStrField(&s.Repo, false) || ch
	ch = cleanStrField(&s.Branch, false) || ch
	ch = cleanStrField(&s.Model, false) || ch
	ch = cleanStrField(&s.Title, false) || ch
	ch = cleanStrField(&s.State, false) || ch
	return ch
}

func cleanUsageReport(rep *UsageReport) bool {
	ch := cleanStrField(&rep.By, false)
	ch = cleanStrField(&rep.AgentFilter, false) || ch
	if rows, rc := cleanSlice(rep.Rows, usageRowIsClean, cleanUsageRow); rc {
		rep.Rows = rows
		ch = true
	}
	ch = cleanUsageRow(&rep.Totals) || ch
	if um, uc := cleanStrSlice(rep.UnpricedModels); uc {
		rep.UnpricedModels = um
		ch = true
	}
	if lv, lc := cleanSlice(rep.Live, liveSessionIsClean, cleanLiveSession); lc {
		rep.Live = lv
		ch = true
	}
	return ch
}

func linkedSubagentIsClean(s *LinkedSubagent) bool {
	return strIsClean(s.Session, false) && strIsClean(s.Model, false) &&
		strIsClean(s.Cwd, false) && strIsClean(s.Repo, false)
}

func cleanLinkedSubagent(s *LinkedSubagent) bool {
	ch := cleanStrField(&s.Session, false)
	ch = cleanStrField(&s.Model, false) || ch
	ch = cleanStrField(&s.Cwd, false) || ch
	ch = cleanStrField(&s.Repo, false) || ch
	return ch
}

func linkedCoordJobIsClean(j *LinkedCoordJob) bool {
	return strIsClean(j.ID, false) && strIsClean(j.Host, false) &&
		strIsClean(j.Agent, false) && strIsClean(j.Label, false) &&
		strIsClean(j.Repo, false) && strIsClean(j.Why, false) &&
		strIsClean(j.Currency, false)
}

func cleanLinkedCoordJob(j *LinkedCoordJob) bool {
	ch := cleanStrField(&j.ID, false)
	ch = cleanStrField(&j.Host, false) || ch
	ch = cleanStrField(&j.Agent, false) || ch
	ch = cleanStrField(&j.Label, false) || ch
	ch = cleanStrField(&j.Repo, false) || ch
	ch = cleanStrField(&j.Why, false) || ch
	ch = cleanStrField(&j.Currency, false) || ch
	return ch
}

func linkedSessionIsClean(s *LinkedSession) bool {
	return strIsClean(s.Host, false) && strIsClean(s.Kind, false) &&
		strIsClean(s.Session, false) && strIsClean(s.Repo, false) &&
		strIsClean(s.Cwd, false) && strIsClean(s.Branch, false) &&
		strIsClean(s.Model, false) && strIsClean(s.Title, false) &&
		strIsClean(s.CoordCurrency, false) &&
		sliceIsClean(s.Subagents, linkedSubagentIsClean) &&
		sliceIsClean(s.CoordJobs, linkedCoordJobIsClean) &&
		strSliceIsClean(s.LinkedPRs)
}

func cleanLinkedSession(s *LinkedSession) bool {
	ch := cleanStrField(&s.Host, false)
	ch = cleanStrField(&s.Kind, false) || ch
	ch = cleanStrField(&s.Session, false) || ch
	ch = cleanStrField(&s.Repo, false) || ch
	ch = cleanStrField(&s.Cwd, false) || ch
	ch = cleanStrField(&s.Branch, false) || ch
	ch = cleanStrField(&s.Model, false) || ch
	ch = cleanStrField(&s.Title, false) || ch
	ch = cleanStrField(&s.CoordCurrency, false) || ch
	if subs, sc := cleanSlice(s.Subagents, linkedSubagentIsClean, cleanLinkedSubagent); sc {
		s.Subagents = subs
		ch = true
	}
	if jobs, jc := cleanSlice(s.CoordJobs, linkedCoordJobIsClean, cleanLinkedCoordJob); jc {
		s.CoordJobs = jobs
		ch = true
	}
	if prs, pc := cleanStrSlice(s.LinkedPRs); pc {
		s.LinkedPRs = prs
		ch = true
	}
	return ch
}

func linkedPRIsClean(p *LinkedPR) bool {
	return strIsClean(p.Key, false) && strIsClean(p.Project, false) &&
		strIsClean(p.Title, false) && strIsClean(p.Stage, false) &&
		strIsClean(p.CoordCurrency, false) &&
		strSliceIsClean(p.Agents) && strSliceIsClean(p.LinkedSessions)
}

func cleanLinkedPR(p *LinkedPR) bool {
	ch := cleanStrField(&p.Key, false)
	ch = cleanStrField(&p.Project, false) || ch
	ch = cleanStrField(&p.Title, false) || ch
	ch = cleanStrField(&p.Stage, false) || ch
	ch = cleanStrField(&p.CoordCurrency, false) || ch
	if ag, ac := cleanStrSlice(p.Agents); ac {
		p.Agents = ag
		ch = true
	}
	if ls, lc := cleanStrSlice(p.LinkedSessions); lc {
		p.LinkedSessions = ls
		ch = true
	}
	return ch
}

func cleanLinkedReport(rep *LinkedUsageReport) bool {
	var ch bool
	if ss, sc := cleanSlice(rep.Sessions, linkedSessionIsClean, cleanLinkedSession); sc {
		rep.Sessions = ss
		ch = true
	}
	if prs, pc := cleanSlice(rep.PRs, linkedPRIsClean, cleanLinkedPR); pc {
		rep.PRs = prs
		ch = true
	}
	return ch
}

func quotaWindowIsClean(w *QuotaWindow) bool {
	return strIsClean(w.Name, false) && strIsClean(w.Group, false) &&
		strIsClean(w.ResetText, false) && strIsClean(w.PaceText, false) &&
		strIsClean(w.Models, false) && strIsClean(w.Detail, false)
}

func cleanQuotaWindow(w *QuotaWindow) bool {
	ch := cleanStrField(&w.Name, false)
	ch = cleanStrField(&w.Group, false) || ch
	ch = cleanStrField(&w.ResetText, false) || ch
	ch = cleanStrField(&w.PaceText, false) || ch
	ch = cleanStrField(&w.Models, false) || ch
	ch = cleanStrField(&w.Detail, false) || ch
	return ch
}

func quotaBreakdownIsClean(b *QuotaBreakdown) bool {
	return strIsClean(b.Name, false)
}

func cleanQuotaBreakdown(b *QuotaBreakdown) bool {
	return cleanStrField(&b.Name, false)
}

func accountQuotaIsClean(q *AccountQuota) bool {
	if !strIsClean(q.Name, false) || !strIsClean(q.Provider, false) ||
		!strIsClean(q.Account, false) || !strIsClean(q.Plan, false) ||
		!strIsClean(q.SubscriptionStatus, false) || !strIsClean(q.Host, false) ||
		!strIsClean(q.Status, false) || !strIsClean(q.Source, false) ||
		!strIsClean(q.Note, false) || !strIsClean(q.Error, false) {
		return false
	}
	if !sliceIsClean(q.Windows, quotaWindowIsClean) || !sliceIsClean(q.Breakdown, quotaBreakdownIsClean) {
		return false
	}
	if q.Payable != nil {
		if !strIsClean(q.Payable.Mode, false) || !strIsClean(q.Payable.Currency, false) || !strIsClean(q.Payable.Summary, false) {
			return false
		}
	}
	if q.ResetCredits != nil && !strIsClean(q.ResetCredits.Summary, false) {
		return false
	}
	return true
}

func cleanAccountQuota(q *AccountQuota) bool {
	ch := cleanStrField(&q.Name, false)
	ch = cleanStrField(&q.Provider, false) || ch
	ch = cleanStrField(&q.Account, false) || ch
	ch = cleanStrField(&q.Plan, false) || ch
	ch = cleanStrField(&q.SubscriptionStatus, false) || ch
	ch = cleanStrField(&q.Host, false) || ch
	ch = cleanStrField(&q.Status, false) || ch
	ch = cleanStrField(&q.Source, false) || ch
	ch = cleanStrField(&q.Note, false) || ch
	ch = cleanStrField(&q.Error, false) || ch
	if wins, wc := cleanSlice(q.Windows, quotaWindowIsClean, cleanQuotaWindow); wc {
		q.Windows = wins
		ch = true
	}
	if q.Payable != nil {
		cp := *q.Payable
		pch := cleanStrField(&cp.Mode, false)
		pch = cleanStrField(&cp.Currency, false) || pch
		pch = cleanStrField(&cp.Summary, false) || pch
		if pch {
			q.Payable = &cp
			ch = true
		}
	}
	if q.ResetCredits != nil {
		cp := *q.ResetCredits
		if cleanStrField(&cp.Summary, false) {
			q.ResetCredits = &cp
			ch = true
		}
	}
	if bd, bc := cleanSlice(q.Breakdown, quotaBreakdownIsClean, cleanQuotaBreakdown); bc {
		q.Breakdown = bd
		ch = true
	}
	return ch
}

func floatMapKeysClean(m map[string]float64) bool {
	for k := range m {
		if !tuiTextIsClean(k, false) {
			return false
		}
	}
	return true
}

func cleanFloatMapKeys(m map[string]float64) (map[string]float64, bool) {
	if len(m) == 0 || floatMapKeysClean(m) {
		return m, false
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[tuiCleanText(k, false)] = v
	}
	return out, true
}

func orgCreditAccountIsClean(a *OrgCreditAccount) bool {
	return strIsClean(a.Name, false) && strIsClean(a.Provider, false) &&
		strIsClean(a.Org, false) && strIsClean(a.Account, false) &&
		strIsClean(a.Plan, false) && strIsClean(a.Host, false) &&
		strIsClean(a.Status, false) && strIsClean(a.Source, false) &&
		strIsClean(a.CreditsUnit, false) && strIsClean(a.PeriodLabel, false) &&
		strIsClean(a.Note, false) && strIsClean(a.Error, false) &&
		floatMapKeysClean(a.ByModel)
}

func cleanOrgCreditAccount(a *OrgCreditAccount) bool {
	ch := cleanStrField(&a.Name, false)
	ch = cleanStrField(&a.Provider, false) || ch
	ch = cleanStrField(&a.Org, false) || ch
	ch = cleanStrField(&a.Account, false) || ch
	ch = cleanStrField(&a.Plan, false) || ch
	ch = cleanStrField(&a.Host, false) || ch
	ch = cleanStrField(&a.Status, false) || ch
	ch = cleanStrField(&a.Source, false) || ch
	ch = cleanStrField(&a.CreditsUnit, false) || ch
	ch = cleanStrField(&a.PeriodLabel, false) || ch
	ch = cleanStrField(&a.Note, false) || ch
	ch = cleanStrField(&a.Error, false) || ch
	if bm, bc := cleanFloatMapKeys(a.ByModel); bc {
		a.ByModel = bm
		ch = true
	}
	return ch
}

func cleanOrgCreditReport(rep *OrgCreditReport) (*OrgCreditReport, bool) {
	if rep == nil {
		return nil, false
	}
	if sliceIsClean(rep.Accounts, orgCreditAccountIsClean) && strSliceIsClean(rep.Warnings) {
		return rep, false
	}
	cp := *rep
	if accts, ac := cleanSlice(cp.Accounts, orgCreditAccountIsClean, cleanOrgCreditAccount); ac {
		cp.Accounts = accts
	}
	if warns, wc := cleanStrSlice(cp.Warnings); wc {
		cp.Warnings = warns
	}
	return &cp, true
}

func providerStatusIsClean(ps *ProviderStatus) bool {
	return strIsClean(ps.Provider, false) && strIsClean(ps.Indicator, false) &&
		strIsClean(ps.Description, false) && strIsClean(ps.IncidentTitle, false) &&
		strIsClean(ps.URL, false) && strIsClean(ps.Error, false)
}

func cleanProviderStatus(ps *ProviderStatus) bool {
	ch := cleanStrField(&ps.Provider, false)
	ch = cleanStrField(&ps.Indicator, false) || ch
	ch = cleanStrField(&ps.Description, false) || ch
	ch = cleanStrField(&ps.IncidentTitle, false) || ch
	ch = cleanStrField(&ps.URL, false) || ch
	ch = cleanStrField(&ps.Error, false) || ch
	return ch
}

func cleanProviderStatusReport(rep *ProviderStatusReport) bool {
	if len(rep.Statuses) == 0 {
		return false
	}
	dirty := false
	for k, ps := range rep.Statuses {
		if !tuiTextIsClean(k, false) || !providerStatusIsClean(&ps) {
			dirty = true
			break
		}
	}
	if !dirty {
		return false
	}
	out := make(map[string]ProviderStatus, len(rep.Statuses))
	for k, ps := range rep.Statuses {
		cp := ps
		cleanProviderStatus(&cp)
		out[tuiCleanText(k, false)] = cp
	}
	rep.Statuses = out
	return true
}

func jobSummaryIsClean(j *TuiJobSummary) bool {
	return strIsClean(j.ID, false) && strIsClean(j.Host, false) &&
		strIsClean(j.Unit, false) && strIsClean(j.Label, false) &&
		strIsClean(j.Agent, false) && strIsClean(j.Repo, false) &&
		strIsClean(j.State, false) && strIsClean(j.Currency, false)
}

func cleanJobSummary(j *TuiJobSummary) bool {
	ch := cleanStrField(&j.ID, false)
	ch = cleanStrField(&j.Host, false) || ch
	ch = cleanStrField(&j.Unit, false) || ch
	ch = cleanStrField(&j.Label, false) || ch
	ch = cleanStrField(&j.Agent, false) || ch
	ch = cleanStrField(&j.Repo, false) || ch
	ch = cleanStrField(&j.State, false) || ch
	ch = cleanStrField(&j.Currency, false) || ch
	return ch
}

func cleanPowerTotals(p *TuiPowerTotals) (*TuiPowerTotals, bool) {
	if p == nil || len(p.ByCurrency) == 0 {
		return p, false
	}
	bc, ch := cleanFloatMapKeys(p.ByCurrency)
	if !ch {
		return p, false
	}
	cp := *p
	cp.ByCurrency = bc
	return &cp, true
}

func bedsideCompareRowIsClean(r *BedsideCompareRow) bool {
	return strIsClean(r.Agent, false)
}

func cleanBedsideCompareRow(r *BedsideCompareRow) bool {
	return cleanStrField(&r.Agent, false)
}

func dailyPointIsClean(d *DailyPoint) bool {
	return strIsClean(d.Date, false) && strIsClean(d.TopModel, false)
}

func cleanDailyPoint(d *DailyPoint) bool {
	ch := cleanStrField(&d.Date, false)
	ch = cleanStrField(&d.TopModel, false) || ch
	return ch
}

func rollingWindowStatIsClean(w *RollingWindowStat) bool {
	return strIsClean(w.Label, false) && strIsClean(w.TopModel, false)
}

func cleanRollingWindowStat(w *RollingWindowStat) bool {
	ch := cleanStrField(&w.Label, false)
	ch = cleanStrField(&w.TopModel, false) || ch
	return ch
}

func projectUsageRowIsClean(p *ProjectUsageRow) bool {
	return strIsClean(p.Repo, false)
}

func cleanProjectUsageRow(p *ProjectUsageRow) bool {
	return cleanStrField(&p.Repo, false)
}

func providerAnalyticsIsClean(pa *ProviderAnalyticsSummary) bool {
	return strIsClean(pa.Provider, false) && dailyPointIsClean(&pa.Today) &&
		strIsClean(pa.TopModel, false) &&
		sliceIsClean(pa.RecentWindows, rollingWindowStatIsClean) &&
		sliceIsClean(pa.Daily, dailyPointIsClean) &&
		sliceIsClean(pa.TopProjects, projectUsageRowIsClean)
}

func cleanProviderAnalytics(pa *ProviderAnalyticsSummary) bool {
	ch := cleanStrField(&pa.Provider, false)
	ch = cleanDailyPoint(&pa.Today) || ch
	ch = cleanStrField(&pa.TopModel, false) || ch
	if rw, rc := cleanSlice(pa.RecentWindows, rollingWindowStatIsClean, cleanRollingWindowStat); rc {
		pa.RecentWindows = rw
		ch = true
	}
	if dd, dc := cleanSlice(pa.Daily, dailyPointIsClean, cleanDailyPoint); dc {
		pa.Daily = dd
		ch = true
	}
	if tp, tc := cleanSlice(pa.TopProjects, projectUsageRowIsClean, cleanProjectUsageRow); tc {
		pa.TopProjects = tp
		ch = true
	}
	return ch
}

func agentStorageEntryIsClean(e *AgentStorageEntry) bool {
	return strIsClean(e.Agent, false) && strIsClean(e.HumanBytes, false) && strSliceIsClean(e.Paths)
}

func cleanAgentStorageEntry(e *AgentStorageEntry) bool {
	ch := cleanStrField(&e.Agent, false)
	ch = cleanStrField(&e.HumanBytes, false) || ch
	if ps, pc := cleanStrSlice(e.Paths); pc {
		e.Paths = ps
		ch = true
	}
	return ch
}

func cleanAgentStorageReport(rep *AgentStorageReport) (*AgentStorageReport, bool) {
	if rep == nil {
		return nil, false
	}
	if strIsClean(rep.HumanBytes, false) && sliceIsClean(rep.Entries, agentStorageEntryIsClean) {
		return rep, false
	}
	cp := *rep
	cleanStrField(&cp.HumanBytes, false)
	if entries, ec := cleanSlice(cp.Entries, agentStorageEntryIsClean, cleanAgentStorageEntry); ec {
		cp.Entries = entries
	}
	return &cp, true
}

func fleetHostSummaryIsClean(h *FleetHostSummary) bool {
	return strIsClean(h.Host, false) && strIsClean(h.Profile, false) &&
		strIsClean(h.Target, false) && strIsClean(h.Machine, false) &&
		strIsClean(h.StandbyFor, false) && strIsClean(h.Error, false) &&
		strIsClean(h.InboxErr, false) && strIsClean(h.AlertsErr, false)
}

func cleanFleetHostSummary(h *FleetHostSummary) bool {
	ch := cleanStrField(&h.Host, false)
	ch = cleanStrField(&h.Profile, false) || ch
	ch = cleanStrField(&h.Target, false) || ch
	ch = cleanStrField(&h.Machine, false) || ch
	ch = cleanStrField(&h.StandbyFor, false) || ch
	ch = cleanStrField(&h.Error, false) || ch
	ch = cleanStrField(&h.InboxErr, false) || ch
	ch = cleanStrField(&h.AlertsErr, false) || ch
	return ch
}

func fleetLiveSessionIsClean(s *FleetLiveSession) bool {
	return strIsClean(s.Host, false) && liveSessionIsClean(&s.LiveAgentSession)
}

func cleanFleetLiveSession(s *FleetLiveSession) bool {
	ch := cleanStrField(&s.Host, false)
	ch = cleanLiveSession(&s.LiveAgentSession) || ch
	return ch
}

// cleanFleetSnapshot cleans only the FleetSnapshot fields rendered by the TUI,
// skipping non-rendered backend caches (Rollups, PerHostUsage, ByRepo, allLive,
// allLinked) and avoiding double-cleaning slices already projected onto snap.
func cleanFleetSnapshot(fs *FleetSnapshot, snap *tuiSnapshot, syncJobs, syncInbox, syncAlerts bool) (*FleetSnapshot, bool) {
	if fs == nil {
		return nil, false
	}
	cp := *fs
	ch := cleanStrField(&cp.By, false)
	ch = cleanStrField(&cp.AgentFilter, false) || ch
	ch = cleanStrField(&cp.InboxErr, false) || ch
	ch = cleanStrField(&cp.AlertsErr, false) || ch
	if hosts, hc := cleanSlice(cp.Hosts, fleetHostSummaryIsClean, cleanFleetHostSummary); hc {
		cp.Hosts = hosts
		ch = true
	}
	if live, lc := cleanSlice(cp.Live, fleetLiveSessionIsClean, cleanFleetLiveSession); lc {
		cp.Live = live
		ch = true
	}
	if leases, lc := cleanMapSlice(cp.Leases, 0); lc {
		cp.Leases = leases
		ch = true
	}
	if queue, qc := cleanMapSlice(cp.Queue, 0); qc {
		cp.Queue = queue
		ch = true
	}
	if locks, lc := cleanMapSlice(cp.Locks, 0); lc {
		cp.Locks = locks
		ch = true
	}
	if syncJobs {
		cp.RecentJobs = snap.recentJobs
		ch = true
	} else if !sameSliceHeader(cp.RecentJobs, snap.recentJobs) {
		if rj, rc := cleanSlice(cp.RecentJobs, jobSummaryIsClean, cleanJobSummary); rc {
			cp.RecentJobs = rj
			ch = true
		}
	}
	if jp, jpc := cleanPowerTotals(cp.JobsPower); jpc {
		cp.JobsPower = jp
		ch = true
	}
	if syncInbox {
		cp.InboxMessages = snap.inboxMessages
		ch = true
	} else if !sameSliceHeader(cp.InboxMessages, snap.inboxMessages) && !snap.inboxFleet && len(snap.inboxMessages) == 0 {
		if im, imc := cleanSlice(cp.InboxMessages, inboxMessageIsClean, cleanInboxMessageItem); imc {
			cp.InboxMessages = im
			ch = true
		}
	}
	if syncAlerts {
		cp.Alerts = snap.alerts
		ch = true
	} else if !sameSliceHeader(cp.Alerts, snap.alerts) && !snap.alertsFleet && len(snap.alerts) == 0 {
		if al, alc := cleanSlice(cp.Alerts, alertItemIsClean, cleanAlertItem); alc {
			cp.Alerts = al
			ch = true
		}
	}
	if len(cp.Ports) > 0 {
		if pts, pc := cleanSlice(cp.Ports, func(p *TuiPortBlock) bool {
			return strIsClean(p.Host, false) && strIsClean(p.Agent, false) && strIsClean(p.Lease, false) && strIsClean(p.Cwd, false)
		}, func(p *TuiPortBlock) bool {
			c := cleanStrField(&p.Host, false)
			c = cleanStrField(&p.Agent, false) || c
			c = cleanStrField(&p.Lease, false) || c
			return cleanStrField(&p.Cwd, false) || c
		}); pc {
			cp.Ports = pts
			ch = true
		}
	}
	if len(cp.Agents) > 0 {
		if ags, ac := cleanSlice(cp.Agents, func(a *TuiRegisteredAgent) bool {
			return strIsClean(a.Host, false) && strIsClean(a.Name, false) && strIsClean(a.CLI, false) && strIsClean(a.Cwd, false) && strIsClean(a.Cgroup, false)
		}, func(a *TuiRegisteredAgent) bool {
			c := cleanStrField(&a.Host, false)
			c = cleanStrField(&a.Name, false) || c
			c = cleanStrField(&a.CLI, false) || c
			c = cleanStrField(&a.Cwd, false) || c
			return cleanStrField(&a.Cgroup, false) || c
		}); ac {
			cp.Agents = ags
			ch = true
		}
	}
	if !ch {
		return fs, false
	}
	return &cp, true
}

func sessionJobSpanIsClean(s *TuiSessionJobSpan) bool {
	return linkedCoordJobIsClean(&s.Job) && strIsClean(s.State, false)
}

func cleanSessionJobSpan(s *TuiSessionJobSpan) bool {
	ch := cleanLinkedCoordJob(&s.Job)
	ch = cleanStrField(&s.State, false) || ch
	return ch
}

func sessionSeriesIsClean(s *TuiSessionSeries) bool {
	if s == nil {
		return true
	}
	return strIsClean(s.SessionID, false) && strIsClean(s.Host, false) &&
		strIsClean(s.SSHTarget, false) && strIsClean(s.Source, false) &&
		strIsClean(s.HostErr, false) && strIsClean(s.HostTier, false) &&
		strIsClean(s.HostPowerMetric, false) && strIsClean(s.HostCurrency, false) &&
		sliceIsClean(s.JobSpans, sessionJobSpanIsClean)
}

func cleanSessionSeries(s *TuiSessionSeries) (*TuiSessionSeries, bool) {
	if s == nil || sessionSeriesIsClean(s) {
		return s, false
	}
	cp := *s
	cleanStrField(&cp.SessionID, false)
	cleanStrField(&cp.Host, false)
	cleanStrField(&cp.SSHTarget, false)
	cleanStrField(&cp.Source, false)
	cleanStrField(&cp.HostErr, false)
	cleanStrField(&cp.HostTier, false)
	cleanStrField(&cp.HostPowerMetric, false)
	cleanStrField(&cp.HostCurrency, false)
	if spans, sc := cleanSlice(cp.JobSpans, sessionJobSpanIsClean, cleanSessionJobSpan); sc {
		cp.JobSpans = spans
	}
	return &cp, true
}

func jobSeriesIsClean(s *TuiJobSeries) bool {
	if s == nil {
		return true
	}
	return strIsClean(s.JobID, false) && strIsClean(s.Host, false) &&
		strIsClean(s.SSHTarget, false) && strIsClean(s.PowerMetric, false) &&
		strIsClean(s.Err, false) && strIsClean(s.Tier, false)
}

func cleanJobSeries(s *TuiJobSeries) (*TuiJobSeries, bool) {
	if s == nil || jobSeriesIsClean(s) {
		return s, false
	}
	cp := *s
	cleanStrField(&cp.JobID, false)
	cleanStrField(&cp.Host, false)
	cleanStrField(&cp.SSHTarget, false)
	cleanStrField(&cp.PowerMetric, false)
	cleanStrField(&cp.Err, false)
	cleanStrField(&cp.Tier, false)
	return &cp, true
}

func navFrameIsClean(f *tuiNavFrame) bool {
	return linkedSessionIsClean(&f.session) && sessionSeriesIsClean(f.sessionSeries) &&
		jobSummaryIsClean(&f.job) && jobSeriesIsClean(f.jobSeries)
}

func cleanNavFrame(f *tuiNavFrame) bool {
	ch := cleanLinkedSession(&f.session)
	if ss, sc := cleanSessionSeries(f.sessionSeries); sc {
		f.sessionSeries = ss
		ch = true
	}
	ch = cleanJobSummary(&f.job) || ch
	if js, jc := cleanJobSeries(f.jobSeries); jc {
		f.jobSeries = js
		ch = true
	}
	return ch
}

func quotaHistoryPointIsClean(p *QuotaHistoryPoint) bool {
	return strIsClean(p.Host, false) && strIsClean(p.Provider, false) &&
		strIsClean(p.Account, false) && strIsClean(p.Name, false) &&
		strIsClean(p.Plan, false) && strIsClean(p.Window, false) &&
		strIsClean(p.Source, false) && strIsClean(p.Status, false)
}

func cleanQuotaHistoryPoint(p *QuotaHistoryPoint) bool {
	ch := cleanStrField(&p.Host, false)
	ch = cleanStrField(&p.Provider, false) || ch
	ch = cleanStrField(&p.Account, false) || ch
	ch = cleanStrField(&p.Name, false) || ch
	ch = cleanStrField(&p.Plan, false) || ch
	ch = cleanStrField(&p.Window, false) || ch
	ch = cleanStrField(&p.Source, false) || ch
	ch = cleanStrField(&p.Status, false) || ch
	return ch
}

func quotaHistoryEventIsClean(e *QuotaHistoryEvent) bool {
	return strIsClean(e.Kind, false) && strIsClean(e.Host, false) &&
		strIsClean(e.Provider, false) && strIsClean(e.Account, false) &&
		strIsClean(e.Name, false) && strIsClean(e.Window, false) &&
		strIsClean(e.Summary, false)
}

func cleanQuotaHistoryEvent(e *QuotaHistoryEvent) bool {
	ch := cleanStrField(&e.Kind, false)
	ch = cleanStrField(&e.Host, false) || ch
	ch = cleanStrField(&e.Provider, false) || ch
	ch = cleanStrField(&e.Account, false) || ch
	ch = cleanStrField(&e.Name, false) || ch
	ch = cleanStrField(&e.Window, false) || ch
	ch = cleanStrField(&e.Summary, false) || ch
	return ch
}

func (m *tuiModel) displayCleanStatusKey() tuiCleanStatusKey {
	return tuiCleanStatusKey{
		statusGen: m.statusGen,
		host:      m.snap.host,
		statusErr: m.snap.statusErr,
		statusLen: len(m.snap.status),
		ok:        true,
	}
}

func (m *tuiModel) displayCleanInboxKey() tuiCleanInboxKey {
	unread := 0
	for i := range m.snap.inboxMessages {
		if !m.snap.inboxMessages[i].Read {
			unread++
		}
	}
	return tuiCleanInboxKey{
		inboxGen:  m.inboxGen,
		otherGen:  m.otherGen,
		inboxErr:  m.snap.inboxErr,
		alertsErr: m.snap.alertsErr,
		numInbox:  len(m.snap.inboxMessages),
		numAlerts: len(m.snap.alerts),
		numUnread: unread,
		ok:        true,
	}
}

func (m *tuiModel) displayCleanQuotaKey() tuiCleanQuotaKey {
	return tuiCleanQuotaKey{
		quotaGen:      m.quotaGen,
		otherGen:      m.otherGen,
		quotaAt:       m.snap.quotaAt,
		quotaErr:      m.snap.quotaErr,
		orgCreditsErr: m.snap.orgCreditsErr,
		orgCredits:    m.snap.orgCredits,
		numQuotas:     len(m.snap.quotas),
		numProvStatus: len(m.snap.providerStatus.Statuses),
		ok:            true,
	}
}

func (m *tuiModel) displayCleanQuotaHistKey() tuiCleanQuotaHistKey {
	return tuiCleanQuotaHistKey{
		quotaHistKey: m.quotaHistKey,
		numQuotaHist: len(m.quotaHistPoints),
		numEvents:    len(m.quotaHistEvents),
		ok:           true,
	}
}

func (m *tuiModel) displayCleanRestKey() tuiCleanRestKey {
	return tuiCleanRestKey{
		otherGen:      m.otherGen,
		usageErr:      m.snap.usageErr,
		linkedErr:     m.snap.linkedErr,
		jobsErr:       m.snap.jobsErr,
		bedsideErr:    m.snap.bedsideErr,
		storageErr:    m.snap.storageErr,
		fleetErr:      m.snap.fleetErr,
		agentsErr:     m.snap.agentsErr,
		peaksErr:      m.snap.peaksErr,
		reportErr:     m.snap.reportErr,
		fleet:         m.snap.fleet,
		storage:       m.snap.storage,
		numSessions:   len(m.snap.linked.Sessions),
		numJobs:       len(m.snap.recentJobs),
		numUsageRows:  len(m.snap.usage.Rows),
		numAgents:     len(m.snap.agents),
		numPeaks:      len(m.snap.peaks),
		numReport:     len(m.snap.reportGroups),
		sessionSeries: m.sessionViewSeries,
		jobSeries:     m.jobViewSeries,
		sessionID:     m.sessionViewSession.Session,
		jobID:         m.jobViewJob.ID,
		numNav:        len(m.navStack),
		ok:            true,
	}
}

// cleanDisplayData strips terminal control sequences from all text the model
// is about to draw, once per change of each source partition.
func (m *tuiModel) cleanDisplayData() {
	cleanStrField(&m.notice, false)
	cleanStrField(&m.quotaHistErr, false)

	if sk := m.displayCleanStatusKey(); sk != m.cleanedKey.status {
		cleanStrField(&m.snap.host, false)
		cleanStrField(&m.snap.statusErr, false)
		if st, ch := cleanAnyMap(m.snap.status, 0); ch {
			m.snap.status = st
		}
		m.cleanedKey.status = m.displayCleanStatusKey()
	}

	var syncInbox, syncAlerts bool
	if ik := m.displayCleanInboxKey(); ik != m.cleanedKey.inbox {
		cleanStrField(&m.snap.inboxErr, false)
		cleanStrField(&m.snap.alertsErr, false)
		sharedInbox := m.snap.fleet != nil && sameSliceHeader(m.snap.fleet.InboxMessages, m.snap.inboxMessages)
		sharedAlerts := m.snap.fleet != nil && sameSliceHeader(m.snap.fleet.Alerts, m.snap.alerts)
		if msgs, ch := cleanSlice(m.snap.inboxMessages, inboxMessageIsClean, cleanInboxMessageItem); ch {
			m.snap.inboxMessages = msgs
			syncInbox = sharedInbox
		}
		if als, ch := cleanSlice(m.snap.alerts, alertItemIsClean, cleanAlertItem); ch {
			m.snap.alerts = als
			syncAlerts = sharedAlerts
		}
		m.cleanedKey.inbox = m.displayCleanInboxKey()
	}

	if qk := m.displayCleanQuotaKey(); qk != m.cleanedKey.quota {
		cleanStrField(&m.snap.quotaErr, false)
		cleanStrField(&m.snap.orgCreditsErr, false)
		if qs, ch := cleanSlice(m.snap.quotas, accountQuotaIsClean, cleanAccountQuota); ch {
			m.snap.quotas = qs
		}
		if oc, ch := cleanOrgCreditReport(m.snap.orgCredits); ch {
			m.snap.orgCredits = oc
		}
		cleanProviderStatusReport(&m.snap.providerStatus)
		m.cleanedKey.quota = m.displayCleanQuotaKey()
	}

	if qhk := m.displayCleanQuotaHistKey(); qhk != m.cleanedKey.quotaHist {
		if qhp, ch := cleanSlice(m.quotaHistPoints, quotaHistoryPointIsClean, cleanQuotaHistoryPoint); ch {
			m.quotaHistPoints = qhp
		}
		if qhe, ch := cleanSlice(m.quotaHistEvents, quotaHistoryEventIsClean, cleanQuotaHistoryEvent); ch {
			m.quotaHistEvents = qhe
		}
		m.cleanedKey.quotaHist = m.displayCleanQuotaHistKey()
	}

	if rk := m.displayCleanRestKey(); rk != m.cleanedKey.rest {
		cleanStrField(&m.snap.usageErr, false)
		cleanStrField(&m.snap.linkedErr, false)
		cleanStrField(&m.snap.jobsErr, false)
		cleanStrField(&m.snap.bedsideErr, false)
		cleanStrField(&m.snap.storageErr, false)
		cleanStrField(&m.snap.fleetErr, false)
		cleanStrField(&m.snap.agentsErr, false)
		cleanStrField(&m.snap.peaksErr, false)
		cleanStrField(&m.snap.reportErr, false)
		if ags, ch := cleanSlice(m.snap.agents, func(a *TuiRegisteredAgent) bool {
			return strIsClean(a.Host, false) && strIsClean(a.Name, false) && strIsClean(a.CLI, false) && strIsClean(a.Cwd, false) && strIsClean(a.Cgroup, false)
		}, func(a *TuiRegisteredAgent) bool {
			c := cleanStrField(&a.Host, false)
			c = cleanStrField(&a.Name, false) || c
			c = cleanStrField(&a.CLI, false) || c
			c = cleanStrField(&a.Cwd, false) || c
			return cleanStrField(&a.Cgroup, false) || c
		}); ch {
			m.snap.agents = ags
		}
		if pks, ch := cleanSlice(m.snap.peaks, func(p *TuiSizingPeak) bool {
			return strIsClean(p.Label, false)
		}, func(p *TuiSizingPeak) bool {
			return cleanStrField(&p.Label, false)
		}); ch {
			m.snap.peaks = pks
		}
		if rgs, ch := cleanSlice(m.snap.reportGroups, func(g *TuiReportGroup) bool {
			return strIsClean(g.Group, false) && strIsClean(g.Currency, false)
		}, func(g *TuiReportGroup) bool {
			c := cleanStrField(&g.Group, false)
			return cleanStrField(&g.Currency, false) || c
		}); ch {
			m.snap.reportGroups = rgs
		}
		cleanStrField(&m.snap.usageBy, false)
		cleanStrField(&m.snap.usageAgent, false)
		cleanStrField(&m.snap.usageSince, false)
		cleanStrField(&m.snap.linkedSince, false)
		cleanStrField(&m.snap.linkedAgent, false)
		cleanStrField(&m.snap.jobsSince, false)
		cleanStrField(&m.snap.bedsideSince, false)
		cleanStrField(&m.snap.bedsideAgent, false)

		cleanUsageReport(&m.snap.usage)
		cleanLinkedReport(&m.snap.linked)
		sharedJobs := m.snap.fleet != nil && sameSliceHeader(m.snap.fleet.RecentJobs, m.snap.recentJobs)
		var syncJobs bool
		if rj, ch := cleanSlice(m.snap.recentJobs, jobSummaryIsClean, cleanJobSummary); ch {
			m.snap.recentJobs = rj
			syncJobs = sharedJobs
		}
		if jp, ch := cleanPowerTotals(m.snap.jobsPower); ch {
			m.snap.jobsPower = jp
		}
		if br, ch := cleanSlice(m.snap.bedsideRows, bedsideCompareRowIsClean, cleanBedsideCompareRow); ch {
			m.snap.bedsideRows = br
		}
		cleanProviderAnalytics(&m.snap.allAnalytics)
		if len(m.snap.provAnalytics) > 0 {
			dirtyPA := false
			for k, pa := range m.snap.provAnalytics {
				if !tuiTextIsClean(k, false) || !providerAnalyticsIsClean(&pa) {
					dirtyPA = true
					break
				}
			}
			if dirtyPA {
				outPA := make(map[string]ProviderAnalyticsSummary, len(m.snap.provAnalytics))
				for k, pa := range m.snap.provAnalytics {
					cp := pa
					cleanProviderAnalytics(&cp)
					outPA[tuiCleanText(k, false)] = cp
				}
				m.snap.provAnalytics = outPA
			}
		}
		if st, ch := cleanAgentStorageReport(m.snap.storage); ch {
			m.snap.storage = st
		}
		if fs, ch := cleanFleetSnapshot(m.snap.fleet, &m.snap, syncJobs, syncInbox, syncAlerts); ch {
			m.snap.fleet = fs
		}

		cleanLinkedSession(&m.sessionViewSession)
		if ss, ch := cleanSessionSeries(m.sessionViewSeries); ch {
			m.sessionViewSeries = ss
		}
		cleanJobSummary(&m.jobViewJob)
		if js, ch := cleanJobSeries(m.jobViewSeries); ch {
			m.jobViewSeries = js
		}
		if ns, ch := cleanSlice(m.navStack, navFrameIsClean, cleanNavFrame); ch {
			m.navStack = ns
		}
		m.cleanedKey.rest = m.displayCleanRestKey()
	} else if (syncInbox || syncAlerts) && m.snap.fleet != nil {
		cp := *m.snap.fleet
		if syncInbox {
			cp.InboxMessages = m.snap.inboxMessages
		}
		if syncAlerts {
			cp.Alerts = m.snap.alerts
		}
		m.snap.fleet = &cp
		m.cleanedKey.rest = m.displayCleanRestKey()
	}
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
