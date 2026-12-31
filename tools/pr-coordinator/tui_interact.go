package prcoord

import (
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// ---------------------------------------------------------------- mouse layout & hit-testing

type tuiColSpan struct {
	start int // 1-based inclusive terminal column
	end   int // 1-based inclusive terminal column
}

type tuiLayout struct {
	tabRow           int // 1-based screen row of the tab header bar
	tabZones         [tuiTabCount]tuiColSpan
	listTab          tuiTab
	listStartRow     int // 1-based screen row of the first visible selectable item
	listStartIdx     int // model index of the first visible item (scroll offset)
	listCount        int // number of visible selectable items
	listRowStride    int // rows per list item (default 1)
	overviewAsks     []tuiAskHitZone
	detailAnswerRow  int        // 1-based screen row of clickable [a:answer] in Events detail drawer
	detailAnswerSpan tuiColSpan // 1-based column span of clickable [a:answer]
	dashLinkRow      int        // 1-based screen row of Web Dash line in 1:Overview
	dashLinkCols     tuiColSpan
}

func (l *tuiLayout) setList(tab tuiTab, startRow, startIdx, count int) {
	l.listTab = tab
	l.listStartRow = startRow
	l.listStartIdx = startIdx
	l.listCount = count
	l.listRowStride = 1
}

func (l *tuiLayout) hitTab(col, row int) (tuiTab, bool) {
	if l.tabRow <= 0 || row != l.tabRow {
		return tuiTabOverview, false
	}
	for i := tuiTab(0); i < tuiTabCount; i++ {
		z := l.tabZones[i]
		if z.start > 0 && col >= z.start && col <= z.end {
			return i, true
		}
	}
	return tuiTabOverview, false
}

func (l *tuiLayout) hitListRow(tab tuiTab, row int) (int, bool) {
	if l.listTab != tab || l.listCount <= 0 || l.listStartRow <= 0 {
		return 0, false
	}
	stride := l.listRowStride
	if stride <= 0 {
		stride = 1
	}
	if row < l.listStartRow || row >= l.listStartRow+l.listCount*stride {
		return 0, false
	}
	return l.listStartIdx + (row-l.listStartRow)/stride, true
}

func (l *tuiLayout) hitOverviewAsk(col, row int) (tuiAskTarget, bool) {
	for _, z := range l.overviewAsks {
		if z.row == row && col >= z.col.start && col <= z.col.end {
			return z.target, true
		}
	}
	return tuiAskTarget{}, false
}

func (l *tuiLayout) hitDetailAnswer(col, row int) bool {
	return l.detailAnswerRow > 0 && row == l.detailAnswerRow && col >= l.detailAnswerSpan.start && col <= l.detailAnswerSpan.end
}

func (l *tuiLayout) hitDashLink(col, row int) bool {
	return l.dashLinkRow > 0 && row == l.dashLinkRow &&
		l.dashLinkCols.start > 0 && col >= l.dashLinkCols.start && col <= l.dashLinkCols.end
}

// parseSGRMouse decodes an SGR mouse report starting at s[i] == 0x1b:
//
//	\x1b[<btn;col;rowM  (press / wheel / hover)
//	\x1b[<btn;col;rowm  (release)
//
// Returns the event, bytes consumed, and ok.
func parseSGRMouse(s string, i int) (tuiKeyEvent, int, bool) {
	if i+5 >= len(s) || s[i] != 0x1b || s[i+1] != '[' || s[i+2] != '<' {
		return tuiKeyEvent{}, 0, false
	}
	j := i + 3
	for j < len(s) && s[j] != 'M' && s[j] != 'm' {
		c := s[j]
		if (c < '0' || c > '9') && c != ';' {
			return tuiKeyEvent{}, 0, false
		}
		j++
	}
	if j >= len(s) {
		return tuiKeyEvent{}, 0, false
	}
	parts := strings.Split(s[i+3:j], ";")
	if len(parts) != 3 {
		return tuiKeyEvent{}, 0, false
	}
	btn, err1 := strconv.Atoi(parts[0])
	col, err2 := strconv.Atoi(parts[1])
	row, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return tuiKeyEvent{}, 0, false
	}
	return tuiKeyEvent{
		kind:         keyMouse,
		mouseBtn:     btn,
		mouseCol:     col,
		mouseRow:     row,
		mouseRelease: s[j] == 'm',
	}, (j - i) + 1, true
}

// parseX10Mouse decodes a legacy X10/normal mouse report \x1b[M<cb><cx><cy>.
func parseX10Mouse(s string, i int) (tuiKeyEvent, int, bool) {
	if i+5 >= len(s) || s[i] != 0x1b || s[i+1] != '[' || s[i+2] != 'M' {
		return tuiKeyEvent{}, 0, false
	}
	cb := int(s[i+3]) - 32
	cx := int(s[i+4]) - 32
	cy := int(s[i+5]) - 32
	if cb < 0 || cx < 1 || cy < 1 {
		return tuiKeyEvent{}, 0, false
	}
	rel := (cb & 3) == 3
	return tuiKeyEvent{
		kind:         keyMouse,
		mouseBtn:     cb,
		mouseCol:     cx,
		mouseRow:     cy,
		mouseRelease: rel,
	}, 6, true
}

// ---------------------------------------------------------------- privacy redaction (--privacy 0|1|2, p key)

// tuiPrivacyLabel returns a short display label for privacy levels 0..2.
func tuiPrivacyLabel(level int) string {
	switch level {
	case 1:
		return "names"
	case 2:
		return "all"
	default:
		return "off"
	}
}

type tuiPrivacyRedactor struct {
	level           int
	maps            map[string]map[string]string
	replacements    map[string]string
	urlReplacements map[string]string
	repKeys         []string
	replacer        *strings.Replacer
	repDirty        bool
	urlKeys         []string
	urlReplacer     *strings.Replacer
	urlDirty        bool
}

func newTuiPrivacyRedactor(level int) *tuiPrivacyRedactor {
	return &tuiPrivacyRedactor{
		level:           level,
		maps:            make(map[string]map[string]string),
		replacements:    make(map[string]string),
		urlReplacements: make(map[string]string),
	}
}

func (r *tuiPrivacyRedactor) remember(raw, alias string) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 2 || raw == alias || raw == "default" || raw == "local" || raw == "main" || raw == "master" {
		return
	}
	if _, ok := r.replacements[raw]; !ok {
		r.replacements[raw] = alias
		r.repDirty = true
	}
}

// aliasNoRemember assigns a deterministic kind-N alias without registering raw
// in r.replacements (used for high-cardinality ephemeral IDs such as per-event
// IDs or values already matched directly by dedicated regexes).
func (r *tuiPrivacyRedactor) aliasNoRemember(kind, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "-" || raw == "unknown" || raw == "local" {
		return raw
	}
	m := r.maps[kind]
	if m == nil {
		m = make(map[string]string)
		r.maps[kind] = m
	}
	if v, ok := m[raw]; ok {
		return v
	}
	v := kind + "-" + strconv.Itoa(len(m)+1)
	m[raw] = v
	return v
}

func (r *tuiPrivacyRedactor) alias(kind, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "-" || raw == "unknown" || raw == "local" {
		return raw
	}
	m := r.maps[kind]
	if m == nil {
		m = make(map[string]string)
		r.maps[kind] = m
	}
	if v, ok := m[raw]; ok {
		return v
	}
	v := kind + "-" + strconv.Itoa(len(m)+1)
	m[raw] = v
	r.remember(raw, v)
	return v
}

func (r *tuiPrivacyRedactor) project(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "-" {
		return name
	}
	return r.alias("proj", name)
}

func (r *tuiPrivacyRedactor) repo(full string) string {
	full = strings.TrimSpace(full)
	if full == "" || full == "-" {
		return full
	}
	if org, name, ok := strings.Cut(full, "/"); ok {
		ao := r.alias("org", org)
		ar := r.alias("repo", name)
		joined := ao + "/" + ar
		r.remember(full, joined)
		return joined
	}
	return r.alias("repo", full)
}

func (r *tuiPrivacyRedactor) host(h string) string {
	h = strings.TrimSpace(h)
	if h == "" || h == "-" || h == "unknown" || h == "landing train" {
		return h
	}
	return r.alias("host", h)
}

// hostAlias binds multiple identifiers (key, display name, SSH alias) to the
// same deterministic host-N alias.
func (r *tuiPrivacyRedactor) registerHostAliases(canonical string, aliases ...string) string {
	a := r.host(canonical)
	if a == "" || a == canonical {
		return a
	}
	m := r.maps["host"]
	for _, al := range aliases {
		al = strings.TrimSpace(al)
		if al == "" || al == "-" {
			continue
		}
		if _, exists := m[al]; !exists {
			m[al] = a
		}
		r.remember(al, a)
	}
	return a
}

func (r *tuiPrivacyRedactor) branch(b string) string {
	b = strings.TrimSpace(b)
	if b == "" || b == "-" {
		return b
	}
	return r.alias("branch", b)
}

func (r *tuiPrivacyRedactor) user(u string) string {
	u = strings.TrimSpace(u)
	if u == "" || u == "-" {
		return u
	}
	if strings.Contains(u, "@") {
		return r.alias("user", u) + "@example"
	}
	return r.alias("user", u)
}

func (r *tuiPrivacyRedactor) agent(a string) string {
	a = strings.TrimSpace(a)
	if a == "" || a == "-" {
		return a
	}
	return r.alias("agent", a)
}

func (r *tuiPrivacyRedactor) sha(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || s == "-" {
		return s
	}
	if r.level < 2 {
		return s
	}
	return r.aliasNoRemember("sha", s)
}

func (r *tuiPrivacyRedactor) label(lab, machinePrefix string) string {
	lab = strings.TrimSpace(lab)
	if lab == "" {
		return ""
	}
	if machinePrefix != "" && strings.HasPrefix(strings.ToLower(lab), strings.ToLower(machinePrefix)) {
		hostPart := lab[len(machinePrefix):]
		return machinePrefix + r.host(hostPart)
	}
	return r.scrubText(lab)
}

var (
	reEmail     = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reHomePath  = regexp.MustCompile(`(/(?:Users|home)/[^\s,;:'"()]+|[A-Za-z]:\\Users\\[^\s,;:'"()]+)`)
	rePrivHost  = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9._\-]*\.(?:ts\.net|localdomain|local|lan|internal|corp|home\.arpa)\b`)
	reGitHubURL = regexp.MustCompile(`https?://github\.com/([A-Za-z0-9_.\-]+)/([A-Za-z0-9_.\-]+)`)
	reDollarAmt = regexp.MustCompile(`\$\s?[0-9][0-9,]*(?:\.[0-9]+)?`)
	reHexSHA    = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)
)

func hasHomePathTrigger(s string) bool {
	return strings.Contains(s, "/Users/") || strings.Contains(s, "/home/") || strings.Contains(s, `\Users\`)
}

func hasHexRun7(s string) bool {
	run := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			run++
			if run >= 7 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

func (r *tuiPrivacyRedactor) ensureReplacer() *strings.Replacer {
	if !r.repDirty && r.replacer != nil {
		return r.replacer
	}
	keys := make([]string, 0, len(r.replacements))
	for k := range r.replacements {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	pairs := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		pairs = append(pairs, k, r.replacements[k])
	}
	r.repKeys = keys
	r.replacer = strings.NewReplacer(pairs...)
	r.repDirty = false
	return r.replacer
}

func (r *tuiPrivacyRedactor) ensureURLReplacer() *strings.Replacer {
	if !r.urlDirty && r.urlReplacer != nil {
		return r.urlReplacer
	}
	keys := make([]string, 0, len(r.urlReplacements))
	for k := range r.urlReplacements {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	pairs := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		pairs = append(pairs, k, r.urlReplacements[k])
	}
	r.urlKeys = keys
	r.urlReplacer = strings.NewReplacer(pairs...)
	r.urlDirty = false
	return r.urlReplacer
}

func (r *tuiPrivacyRedactor) scrubText(s string) string {
	if s == "" || r == nil || r.level <= 0 {
		return s
	}
	out := s
	// Replace full remembered URLs before host/path regexes so scheme, host,
	// path, query, and fragment are redacted atomically without leaking query params.
	if len(r.urlReplacements) > 0 {
		out = r.ensureURLReplacer().Replace(out)
	}
	if strings.Contains(out, "github.com/") {
		out = reGitHubURL.ReplaceAllStringFunc(out, func(m string) string {
			if _, after, ok := strings.Cut(m, "github.com/"); ok {
				return "https://github.com/" + r.repo(after)
			}
			return m
		})
	}
	if strings.IndexByte(out, '@') >= 0 {
		out = reEmail.ReplaceAllStringFunc(out, func(m string) string {
			return r.aliasNoRemember("user", m) + "@example"
		})
	}
	if hasHomePathTrigger(out) {
		out = reHomePath.ReplaceAllStringFunc(out, func(m string) string {
			return "~/" + r.aliasNoRemember("path", m)
		})
	}
	if strings.IndexByte(out, '.') >= 0 {
		out = rePrivHost.ReplaceAllStringFunc(out, func(m string) string {
			return r.aliasNoRemember("host", m)
		})
	}
	// Replace any remembered project/repo/host/branch/user/agent identifiers
	// longest-first in a single pass via cached strings.Replacer.
	if len(r.replacements) > 0 {
		out = r.ensureReplacer().Replace(out)
	}
	if r.level >= 2 && hasHexRun7(out) {
		out = reHexSHA.ReplaceAllStringFunc(out, func(m string) string {
			return r.aliasNoRemember("sha", m)
		})
	}
	return out
}

// scrubTextWithCursor applies scrubText to s while mapping cursorRune (a rune
// offset in s) to the matching rune offset in the redacted string so interactive
// editing under --privacy 1 keeps the displayed cursor aligned with real edits.
func (r *tuiPrivacyRedactor) scrubTextWithCursor(s string, cursorRune int) (string, int) {
	if s == "" || r == nil || r.level <= 0 {
		return s, min(max(0, cursorRune), utf8.RuneCountInString(s))
	}
	byteCur := len(s)
	if cursorRune <= 0 {
		byteCur = 0
	} else {
		ri := 0
		for bi := range s {
			if ri == cursorRune {
				byteCur = bi
				break
			}
			ri++
		}
	}

	replaceSpans := func(cur string, curPos int, next func(from int) (start, end int, rep string, ok bool)) (string, int) {
		var b strings.Builder
		last := 0
		newPos := curPos
		posMapped := false
		matched := false
		for {
			start, end, rep, ok := next(last)
			if !ok {
				break
			}
			if !matched {
				b.Grow(len(cur))
				matched = true
			}
			b.WriteString(cur[last:start])
			repStart := b.Len()
			b.WriteString(rep)
			if !posMapped && curPos <= end {
				if curPos <= start {
					newPos = repStart - (start - curPos)
				} else {
					newPos = repStart + len(rep)
				}
				posMapped = true
			}
			last = end
		}
		if !matched {
			return cur, curPos
		}
		b.WriteString(cur[last:])
		if !posMapped {
			newPos = b.Len() - (len(cur) - curPos)
		}
		return b.String(), newPos
	}

	applyRegex := func(cur string, curPos int, re *regexp.Regexp, repl func(string) string) (string, int) {
		locs := re.FindAllStringIndex(cur, -1)
		if len(locs) == 0 {
			return cur, curPos
		}
		idx := 0
		return replaceSpans(cur, curPos, func(int) (int, int, string, bool) {
			if idx >= len(locs) {
				return 0, 0, "", false
			}
			loc := locs[idx]
			idx++
			return loc[0], loc[1], repl(cur[loc[0]:loc[1]]), true
		})
	}

	applySinglePassLiterals := func(cur string, curPos int, keys []string, m map[string]string) (string, int) {
		if len(keys) == 0 || cur == "" {
			return cur, curPos
		}
		var byFirst [256][]string
		for _, k := range keys {
			if k != "" {
				byFirst[k[0]] = append(byFirst[k[0]], k)
			}
		}
		return replaceSpans(cur, curPos, func(from int) (int, int, string, bool) {
			for i := from; i < len(cur); i++ {
				for _, k := range byFirst[cur[i]] {
					if strings.HasPrefix(cur[i:], k) {
						return i, i + len(k), m[k], true
					}
				}
			}
			return 0, 0, "", false
		})
	}

	out := s
	// Replace full remembered URLs before host/path regexes so scheme, host,
	// path, query, and fragment are redacted atomically without leaking query params.
	if len(r.urlReplacements) > 0 {
		_ = r.ensureURLReplacer()
		out, byteCur = applySinglePassLiterals(out, byteCur, r.urlKeys, r.urlReplacements)
	}
	if strings.Contains(out, "github.com/") {
		out, byteCur = applyRegex(out, byteCur, reGitHubURL, func(m string) string {
			if _, after, ok := strings.Cut(m, "github.com/"); ok {
				return "https://github.com/" + r.repo(after)
			}
			return m
		})
	}
	if strings.IndexByte(out, '@') >= 0 {
		out, byteCur = applyRegex(out, byteCur, reEmail, func(m string) string {
			return r.aliasNoRemember("user", m) + "@example"
		})
	}
	if hasHomePathTrigger(out) {
		out, byteCur = applyRegex(out, byteCur, reHomePath, func(m string) string {
			return "~/" + r.aliasNoRemember("path", m)
		})
	}
	if strings.IndexByte(out, '.') >= 0 {
		out, byteCur = applyRegex(out, byteCur, rePrivHost, func(m string) string {
			return r.aliasNoRemember("host", m)
		})
	}
	// Replace any remembered project/repo/host/branch/user/agent identifiers
	// longest-first in a single non-recursive pass matching scrubText.
	if len(r.replacements) > 0 {
		_ = r.ensureReplacer()
		out, byteCur = applySinglePassLiterals(out, byteCur, r.repKeys, r.replacements)
	}
	if r.level >= 2 && hasHexRun7(out) {
		out, byteCur = applyRegex(out, byteCur, reHexSHA, func(m string) string {
			return r.aliasNoRemember("sha", m)
		})
	}
	if byteCur < 0 {
		byteCur = 0
	} else if byteCur > len(out) {
		byteCur = len(out)
	}
	return out, utf8.RuneCountInString(out[:byteCur])
}

func (r *tuiPrivacyRedactor) redactFreeText(s string) string {
	if s == "" || r.level <= 0 {
		return s
	}
	if r.level >= 2 {
		return "(redacted)"
	}
	return r.scrubText(s)
}

func (r *tuiPrivacyRedactor) redactDashURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || r.level <= 0 {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return r.scrubText(raw)
	}
	host := u.Hostname()
	port := u.Port()
	lowerHost := strings.ToLower(host)
	isLoopback := lowerHost == "localhost" || lowerHost == "127.0.0.1" || lowerHost == "::1"
	redactedHost := host
	if !isLoopback && host != "" {
		redactedHost = r.host(host)
	}
	if port != "" {
		u.Host = net.JoinHostPort(redactedHost, port)
	} else if strings.Contains(redactedHost, ":") {
		u.Host = "[" + redactedHost + "]"
	} else {
		u.Host = redactedHost
	}
	u.User = nil
	if u.Path != "" && u.Path != "/" {
		if r.level >= 2 {
			u.Path = "/redacted"
		} else {
			u.Path = r.scrubText(u.Path)
		}
	}
	u.RawQuery = ""
	u.Fragment = ""
	redacted := u.String()
	if raw != redacted {
		r.urlReplacements[raw] = redacted
		r.urlDirty = true
	}
	return redacted
}

// tuiRedactSnapshot produces a redacted display copy of snap for the given
// privacy level (1 or 2) without mutating snap or any slice/map it owns.
func tuiRedactSnapshot(snap tuiSnapshot, level int) (tuiSnapshot, *tuiPrivacyRedactor) {
	if level <= 0 {
		return snap, nil
	}
	r := newTuiPrivacyRedactor(level)
	out := snap

	// Register core project/repo/baseBranch/host identifiers first so scrubText
	// can catch them anywhere in notes, URLs, logs, or banners.
	out.projectName = r.project(snap.projectName)
	out.repo = r.repo(snap.repo)
	out.baseBranch = r.branch(snap.baseBranch)
	if snap.webURL != "" {
		out.webURL = r.scrubText(snap.webURL)
	}
	if snap.dataDir != "" {
		out.dataDir = "~/" + r.alias("path", snap.dataDir)
	}
	if snap.configFile != "" {
		out.configFile = "~/" + r.alias("path", snap.configFile)
	}
	if snap.issuesViewer != "" {
		out.issuesViewer = r.user(snap.issuesViewer)
	}

	// Pre-register hosts, authors, branches, and agents so scrubText catches
	// them anywhere in headlines, notes, questions, events, errors, or logs
	// regardless of field iteration order.
	for _, h := range snap.hosts {
		r.registerHostAliases(h.Key, h.Display, h.SSH)
		if h.Probe != nil {
			for _, l := range h.Probe.Leases {
				if l.Unit != "" {
					r.alias("unit", l.Unit)
				}
				if level >= 2 && l.ID != "" {
					r.alias("lease", l.ID)
				}
			}
			for _, lk := range h.Probe.Locks {
				r.alias("lock", lk)
			}
		}
	}
	for _, p := range snap.prs {
		r.user(p.Author)
		r.branch(p.Branch)
		r.host(p.Machine)
		if p.Train != nil && p.Train.Worktree != "" {
			r.alias("path", p.Train.Worktree)
		}
		if level >= 2 {
			for _, c := range p.Conflicts {
				for _, f := range c.Files {
					r.alias("file", f)
				}
			}
		}
	}
	for _, is := range snap.issues {
		r.user(is.Author)
		for _, u := range is.Assignees {
			r.user(u)
		}
		r.host(is.AssignedHost)
		r.agent(is.ActiveAgent)
	}
	if snap.state != nil {
		for _, a := range snap.state.Agents {
			r.agent(a.Name)
			r.host(a.Machine)
		}
	}
	for _, q := range snap.agentQuestions {
		r.agent(q.Agent)
	}
	if snap.dashURL != "" {
		out.dashURL = r.redactDashURL(snap.dashURL)
	}
	if snap.dashDialAddr != "" {
		out.dashDialAddr = r.scrubText(snap.dashDialAddr)
	}

	if snap.formatBanner != "" {
		out.formatBanner = r.scrubText(snap.formatBanner)
	}
	if snap.loadErr != "" {
		out.loadErr = r.scrubText(snap.loadErr)
	}
	if snap.stateErr != "" {
		out.stateErr = r.scrubText(snap.stateErr)
	}
	if snap.triageErr != "" {
		out.triageErr = r.scrubText(snap.triageErr)
	}
	if snap.questionsErr != "" {
		out.questionsErr = r.scrubText(snap.questionsErr)
	}
	if snap.trainErr != "" {
		out.trainErr = r.scrubText(snap.trainErr)
	}
	if snap.journalErr != "" {
		out.journalErr = r.scrubText(snap.journalErr)
	}
	if snap.lifecycleErr != "" {
		out.lifecycleErr = r.scrubText(snap.lifecycleErr)
	}
	if snap.graphErr != "" {
		out.graphErr = r.scrubText(snap.graphErr)
	}
	if snap.locksErr != "" {
		out.locksErr = r.scrubText(snap.locksErr)
	}
	if snap.issuesErr != "" {
		out.issuesErr = r.scrubText(snap.issuesErr)
	}
	if snap.efficiencyErr != "" {
		out.efficiencyErr = r.scrubText(snap.efficiencyErr)
	}
	if len(snap.efficiencyReports) > 0 {
		reps := make([]tuiEfficiencyReportItem, len(snap.efficiencyReports))
		for i, item := range snap.efficiencyReports {
			rep := item.Report
			rep.Project = r.project(rep.Project)
			rep.Repository = r.repo(rep.Repository)
			if len(rep.CoverageNotes) > 0 {
				notes := make([]string, len(rep.CoverageNotes))
				for j, n := range rep.CoverageNotes {
					notes[j] = r.redactFreeText(n)
				}
				rep.CoverageNotes = notes
			}
			if len(rep.PreviousCoverageNotes) > 0 {
				notes := make([]string, len(rep.PreviousCoverageNotes))
				for j, n := range rep.PreviousCoverageNotes {
					notes[j] = r.redactFreeText(n)
				}
				rep.PreviousCoverageNotes = notes
			}
			item.Report = rep
			reps[i] = item
		}
		out.efficiencyReports = reps
	}
	if snap.lifecycleFlow != nil {
		fl := *snap.lifecycleFlow
		if len(fl.Rows) > 0 {
			rows := make([]lcFlowRow, len(fl.Rows))
			for i, row := range fl.Rows {
				row.Title = r.redactFreeText(row.Title)
				row.URL = r.scrubText(row.URL)
				rows[i] = row
			}
			fl.Rows = rows
		}
		out.lifecycleFlow = &fl
	}
	if snap.graph != nil {
		g := *snap.graph
		if len(g.Nodes) > 0 {
			nodes := make([]GraphNode, len(g.Nodes))
			for i, nd := range g.Nodes {
				nd.Title = r.redactFreeText(nd.Title)
				if nd.Queue != nil {
					q := r.scrubText(*nd.Queue)
					nd.Queue = &q
				}
				if nd.Merge != nil {
					mg := r.scrubText(*nd.Merge)
					nd.Merge = &mg
				}
				if len(nd.Labels) > 0 {
					labs := make([]string, len(nd.Labels))
					for j, lb := range nd.Labels {
						labs[j] = r.label(lb, snap.machinePrefix)
					}
					nd.Labels = labs
				}
				nodes[i] = nd
			}
			g.Nodes = nodes
		}
		if len(g.Conflicts) > 0 {
			confs := make([]GraphConflict, len(g.Conflicts))
			for i, cf := range g.Conflicts {
				if len(cf.Files) > 0 {
					files := make([]string, len(cf.Files))
					for j, f := range cf.Files {
						if level >= 2 {
							files[j] = r.alias("file", f)
						} else {
							files[j] = r.scrubText(f)
						}
					}
					cf.Files = files
				}
				confs[i] = cf
			}
			g.Conflicts = confs
		}
		out.graph = &g
	}
	if len(snap.train) > 0 {
		trList := make([]state.TrainEntry, len(snap.train))
		for i, tr := range snap.train {
			tr.Head = r.sha(tr.Head)
			if tr.Worktree != "" {
				tr.Worktree = "~/" + r.alias("path", tr.Worktree)
			}
			tr.Note = r.redactFreeText(tr.Note)
			trList[i] = tr
		}
		out.train = trList
	}
	if len(snap.remoteProbes) > 0 {
		rp := make(map[string]tuiRemoteAgentProbe, len(snap.remoteProbes))
		for k, v := range snap.remoteProbes {
			nk := r.host(k)
			if v.Output != "" {
				v.Output = r.redactFreeText(v.Output)
			}
			if v.Err != "" {
				v.Err = r.scrubText(v.Err)
			}
			if len(v.Agents) > 0 {
				ag := make(map[string]bool, len(v.Agents))
				for ak, av := range v.Agents {
					ag[r.agent(ak)] = av
				}
				v.Agents = ag
			}
			rp[nk] = v
		}
		out.remoteProbes = rp
	}

	// Clone and redact state.State.
	if snap.state != nil {
		st := *snap.state
		st.Headline = r.redactFreeText(st.Headline)
		if len(st.ControllerLocks) > 0 {
			locks := make([]string, len(st.ControllerLocks))
			for i, lk := range st.ControllerLocks {
				locks[i] = r.host(lk)
			}
			st.ControllerLocks = locks
		}
		if len(st.Agents) > 0 {
			agents := make([]state.Agent, len(st.Agents))
			for i, a := range st.Agents {
				a.Name = r.agent(a.Name)
				a.Machine = r.host(a.Machine)
				a.Task = r.redactFreeText(a.Task)
				agents[i] = a
			}
			st.Agents = agents
		}
		if len(st.Certs) > 0 {
			certs := make([]state.Cert, len(st.Certs))
			for i, c := range st.Certs {
				c.Host = r.host(c.Host)
				c.SHA = r.sha(c.SHA)
				certs[i] = c
			}
			st.Certs = certs
		}
		if len(st.Runs) > 0 {
			runs := make([]state.Run, len(st.Runs))
			for i, rn := range st.Runs {
				rn.Host = r.host(rn.Host)
				rn.Label = r.redactFreeText(rn.Label)
				rn.Cmd = r.redactFreeText(rn.Cmd)
				runs[i] = rn
			}
			st.Runs = runs
		}
		if len(st.Log) > 0 {
			lg := make([]state.LogEntry, len(st.Log))
			for i, e := range st.Log {
				e.Text = r.redactFreeText(e.Text)
				lg[i] = e
			}
			st.Log = lg
		}
		out.state = &st
	}

	// Redact hosts.
	if len(snap.hosts) > 0 {
		hosts := make([]tuiHostRow, len(snap.hosts))
		for i, h := range snap.hosts {
			alias := r.host(h.Key)
			h.Key = alias
			h.Display = alias
			if h.SSH != "" {
				h.SSH = alias
			}
			h.Description = r.scrubText(h.Description)
			h.Task = r.redactFreeText(h.Task)
			if h.Probe != nil {
				p := *h.Probe
				p.Summary = r.redactFreeText(p.Summary)
				if len(p.Leases) > 0 {
					ls := make([]state.Lease, len(p.Leases))
					for j, l := range p.Leases {
						l.Label = r.redactFreeText(l.Label)
						if l.Unit != "" {
							l.Unit = r.alias("unit", l.Unit)
						}
						if level >= 2 && l.ID != "" {
							l.ID = r.alias("lease", l.ID)
						}
						if len(l.Warnings) > 0 {
							ws := make([]string, len(l.Warnings))
							for k, w := range l.Warnings {
								ws[k] = r.redactFreeText(w)
							}
							l.Warnings = ws
						}
						ls[j] = l
					}
					p.Leases = ls
				}
				if len(p.Locks) > 0 {
					lks := make([]string, len(p.Locks))
					for j, lk := range p.Locks {
						lks[j] = r.alias("lock", lk)
					}
					p.Locks = lks
				}
				h.Probe = &p
			}
			if len(h.Certs) > 0 {
				cs := make([]state.Cert, len(h.Certs))
				for j, c := range h.Certs {
					c.Host = r.host(c.Host)
					c.SHA = r.sha(c.SHA)
					cs[j] = c
				}
				h.Certs = cs
			}
			if len(h.Runs) > 0 {
				rs := make([]state.Run, len(h.Runs))
				for j, rn := range h.Runs {
					rn.Host = r.host(rn.Host)
					rn.Label = r.redactFreeText(rn.Label)
					rn.Cmd = r.redactFreeText(rn.Cmd)
					rs[j] = rn
				}
				h.Runs = rs
			}
			if len(h.Agents) > 0 {
				as := make([]state.Agent, len(h.Agents))
				for j, a := range h.Agents {
					a.Name = r.agent(a.Name)
					a.Machine = r.host(a.Machine)
					a.Task = r.redactFreeText(a.Task)
					as[j] = a
				}
				h.Agents = as
			}
			hosts[i] = h
		}
		out.hosts = hosts
	}

	// Redact PR rows.
	if len(snap.prs) > 0 {
		prs := make([]tuiPRRow, len(snap.prs))
		for i, p := range snap.prs {
			p.Author = r.user(p.Author)
			p.Branch = r.branch(p.Branch)
			p.Head = r.sha(p.Head)
			p.Machine = r.host(p.Machine)
			p.Title = r.redactFreeText(p.Title)
			p.Note = r.redactFreeText(p.Note)
			if len(p.Labels) > 0 {
				labs := make([]string, len(p.Labels))
				for j, lab := range p.Labels {
					labs[j] = r.label(lab, snap.machinePrefix)
				}
				p.Labels = labs
			}
			if len(p.Failing) > 0 {
				fs := make([]string, len(p.Failing))
				for j, f := range p.Failing {
					fs[j] = r.scrubText(f)
				}
				p.Failing = fs
			}
			if p.Train != nil {
				tr := *p.Train
				tr.Head = r.sha(tr.Head)
				if tr.Worktree != "" {
					tr.Worktree = "~/" + r.alias("path", tr.Worktree)
				}
				tr.Note = r.redactFreeText(tr.Note)
				p.Train = &tr
			}
			if len(p.Certs) > 0 {
				cs := make([]state.Cert, len(p.Certs))
				for j, c := range p.Certs {
					c.Host = r.host(c.Host)
					c.SHA = r.sha(c.SHA)
					cs[j] = c
				}
				p.Certs = cs
			}
			if len(p.CertRows) > 0 {
				crs := make([]tuiPRCertRow, len(p.CertRows))
				for j, cr := range p.CertRows {
					cr.Cert.Host = r.host(cr.Cert.Host)
					cr.Cert.SHA = r.sha(cr.Cert.SHA)
					crs[j] = cr
				}
				p.CertRows = crs
			}
			if len(p.Conflicts) > 0 {
				cf := make([]tuiPRConflict, len(p.Conflicts))
				for j, c := range p.Conflicts {
					c.OtherTitle = r.redactFreeText(c.OtherTitle)
					if len(c.Files) > 0 {
						fl := make([]string, len(c.Files))
						for k, f := range c.Files {
							if level >= 2 {
								fl[k] = r.alias("file", f)
							} else {
								fl[k] = r.scrubText(f)
							}
						}
						c.Files = fl
					}
					cf[j] = c
				}
				p.Conflicts = cf
			}
			prs[i] = p
		}
		out.prs = prs
	}

	// Redact issues.
	if len(snap.issues) > 0 {
		issues := make([]tuiIssueRow, len(snap.issues))
		for i, is := range snap.issues {
			is.Author = r.user(is.Author)
			is.AssignedHost = r.host(is.AssignedHost)
			is.ActiveAgent = r.agent(is.ActiveAgent)
			is.Title = r.redactFreeText(is.Title)
			is.URL = r.scrubText(is.URL)
			if is.EligDetail != "" {
				is.EligDetail = r.scrubText(is.EligDetail)
			}
			if len(is.Assignees) > 0 {
				as := make([]string, len(is.Assignees))
				for j, u := range is.Assignees {
					as[j] = r.user(u)
				}
				is.Assignees = as
			}
			if len(is.Labels) > 0 {
				labs := make([]string, len(is.Labels))
				for j, lab := range is.Labels {
					labs[j] = r.label(lab, snap.machinePrefix)
				}
				is.Labels = labs
			}
			issues[i] = is
		}
		out.issues = issues
	}

	// Redact questions & agent questions.
	redactQuestions := func(src []state.Question) []state.Question {
		if len(src) == 0 {
			return nil
		}
		dst := make([]state.Question, len(src))
		for i, q := range src {
			q.Agent = r.agent(q.Agent)
			q.PR = r.scrubText(q.PR)
			q.Question = r.redactFreeText(q.Question)
			q.Default = r.redactFreeText(q.Default)
			q.Blocks = r.redactFreeText(q.Blocks)
			q.Answer = r.redactFreeText(q.Answer)
			dst[i] = q
		}
		return dst
	}
	out.questions = redactQuestions(snap.questions)
	out.agentQuestions = redactQuestions(snap.agentQuestions)

	// Redact unified events list.
	if len(snap.events) > 0 {
		if level >= 2 && r.maps["ev"] == nil {
			r.maps["ev"] = make(map[string]string, len(snap.events))
		}
		evs := make([]tuiEventRow, len(snap.events))
		for i, ev := range snap.events {
			ev.Agent = r.agent(ev.Agent)
			ev.PR = r.scrubText(ev.PR)
			ev.Title = r.redactFreeText(ev.Title)
			ev.Default = r.redactFreeText(ev.Default)
			ev.Blocks = r.redactFreeText(ev.Blocks)
			ev.Answer = r.redactFreeText(ev.Answer)
			ev.URL = r.scrubText(ev.URL)
			if level >= 2 && ev.ID != "" && (ev.Kind == "event") {
				ev.ID = r.aliasNoRemember("ev", ev.ID)
			} else if ev.ID != "" {
				ev.ID = r.scrubText(ev.ID)
			}
			evs[i] = ev
		}
		out.events = evs
	}

	return out, r
}

// tuiRedactLogTail returns a privacy-redacted copy of a log tail without
// mutating the underlying cached log tail.
func (r *tuiPrivacyRedactor) redactLogTail(t tuiLogTail) tuiLogTail {
	if r == nil || r.level <= 0 {
		return t
	}
	out := t
	if out.Path != "" {
		out.Path = "~/" + r.alias("path", out.Path)
	}
	if r.level >= 2 && out.Name != "" {
		out.Name = r.alias("log", out.Name) + ".log"
	} else if out.Name != "" {
		out.Name = r.scrubText(out.Name)
	}
	if out.Err != "" {
		out.Err = r.scrubText(out.Err)
	}
	if len(t.Lines) > 0 {
		lines := make([]string, len(t.Lines))
		for i, l := range t.Lines {
			if r.level >= 2 {
				lines[i] = "(redacted log line)"
			} else {
				lines[i] = r.scrubText(l)
			}
		}
		out.Lines = lines
	}
	return out
}

// tuiMaskMoneyLine masks dollar amounts ($123.45 -> $***) in rendered text at
// privacy level 2 while preserving exact visible width so box borders and
// table columns never shift.
func tuiMaskMoneyLine(line string) string {
	if strings.IndexByte(line, '$') < 0 {
		return line
	}
	return reDollarAmt.ReplaceAllStringFunc(line, func(m string) string {
		n := len(m)
		switch {
		case n <= 2:
			return "$*"[:n]
		case n == 3:
			return "$**"
		case n == 4:
			return "$***"
		default:
			return strings.Repeat(" ", n-4) + "$***"
		}
	})
}
