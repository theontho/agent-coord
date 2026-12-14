package main

import (
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

type tuiTab int

const (
	tuiTabOverview tuiTab = iota
	tuiTabUsage
	tuiTabSessions
	tuiTabQuotas
	tuiTabLeases
	tuiTabCount
)

var tuiTabNames = [tuiTabCount]string{
	"Overview",
	"Usage",
	"Sessions",
	"Quotas",
	"Leases",
}

var tuiWindows = []struct {
	label string
	secs  float64
}{
	{"24h", 86400},
	{"7d", 7 * 86400},
	{"30d", 30 * 86400},
	{"365d", 365 * 86400},
}

var tuiUsageGroups = []string{"agent", "model", "repo", "day", "pr"}

// tuiKey represents a decoded user keypress.
type tuiKey int

const (
	keyNone tuiKey = iota
	keyChar
	keyUp
	keyDown
	keyLeft
	keyRight
	keyPgUp
	keyPgDn
	keyHome
	keyEnd
	keyTab
	keyBacktab
	keyEnter
	keyEsc
	keyCtrlC
)

type tuiKeyEvent struct {
	kind tuiKey
	ch   rune
}

type tuiPalette struct {
	color   bool
	reset   string
	bold    string
	dim     string
	cyan    string
	green   string
	yellow  string
	red     string
	magenta string
	accent  string
	sel     string
}

func makeTuiPalette(color bool) tuiPalette {
	if !color {
		return tuiPalette{}
	}
	return tuiPalette{
		color:   true,
		reset:   "\x1b[0m",
		bold:    "\x1b[1m",
		dim:     "\x1b[2m",
		cyan:    "\x1b[36m",
		green:   "\x1b[32m",
		yellow:  "\x1b[33m",
		red:     "\x1b[31m",
		magenta: "\x1b[35m",
		accent:  "\x1b[1;36m",
		sel:     "\x1b[7m",
	}
}

// tuiSnapshot holds all data rendered by a TUI frame (immutable once sent over
// channels from background refresh goroutines).
type tuiSnapshot struct {
	now         int64
	host        string
	status      map[string]any
	statusErr   string
	usage       UsageReport
	usageBy     string
	linked      LinkedUsageReport
	bedsideDS   *BedsideDataset
	bedsideRows []BedsideCompareRow
	bedsideErr  string
	quotas      []AccountQuota
	quotaAt     int64
	quotaErr    string
}

type tuiModel struct {
	tab             tuiTab
	winIdx          int // index into tuiWindows (default 1 = 7d)
	groupIdx        int // index into tuiUsageGroups (default 0 = agent)
	agentIdx        int // 0 = all, 1..len(AgentKinds)
	showBedside     bool
	showHelp        bool
	sessionDetail   bool
	cursor          [tuiTabCount]int
	scroll          [tuiTabCount]int
	localOnly       bool
	bedsideDir      string
	prCoordDirs     []string
	jobsDir         string
	snap            tuiSnapshot
	refreshingUsage bool
	refreshingQuota bool
	notice          string
	quit            bool
}

func newTuiModel(a *Args, cfg *ElasticConfig) *tuiModel {
	m := &tuiModel{
		tab:         parseTuiTab(a.Tab),
		winIdx:      1, // 7d
		localOnly:   a.Local,
		bedsideDir:  firstNonEmpty(a.BedsideDir, cfg.BedsideDir),
		prCoordDirs: cfg.PRCoordDirs,
		jobsDir:     filepath.Join(filepath.Dir(StateFile), "jobs"),
	}
	if a.Since != nil {
		m.winIdx = nearestTuiWindow(*a.Since)
	}
	if a.UsageBy != "" {
		for i, g := range tuiUsageGroups {
			if g == a.UsageBy {
				m.groupIdx = i
				break
			}
		}
	}
	if a.FilterAgent != "" {
		for i, k := range AgentKinds {
			if k == strings.ToLower(a.FilterAgent) {
				m.agentIdx = i + 1
				break
			}
		}
	}
	m.showBedside = a.BedsideCompare
	if h, err := os.Hostname(); err == nil {
		m.snap.host = h
	}
	return m
}

func parseTuiTab(s string) tuiTab {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "usage", "tokens", "2":
		return tuiTabUsage
	case "sessions", "session", "links", "3":
		return tuiTabSessions
	case "quotas", "quota", "4":
		return tuiTabQuotas
	case "leases", "lease", "coord", "5":
		return tuiTabLeases
	default:
		return tuiTabOverview
	}
}

func nearestTuiWindow(secs float64) int {
	best := 1
	bestDiff := math.Inf(1)
	for i, w := range tuiWindows {
		d := math.Abs(w.secs - secs)
		if d < bestDiff {
			bestDiff = d
			best = i
		}
	}
	return best
}

func (m *tuiModel) sinceSecs() float64 {
	return tuiWindows[m.winIdx].secs
}

func (m *tuiModel) sinceLabel() string {
	return tuiWindows[m.winIdx].label
}

func (m *tuiModel) usageBy() string {
	return tuiUsageGroups[m.groupIdx]
}

func (m *tuiModel) filterAgent() string {
	if m.agentIdx <= 0 || m.agentIdx > len(AgentKinds) {
		return ""
	}
	return AgentKinds[m.agentIdx-1]
}

// ---------------------------------------------------------------- data loaders

func tuiFetchStatus() (map[string]any, string) {
	r, err := callFn(map[string]any{"op": "status"}, "", 0, false)
	if err != nil {
		return nil, err.Error()
	}
	return r, ""
}

func tuiFetchUsageData(tr *UsageTracker, since float64, by, filterAgent, jobsDir, bedsideDir string, prDirs []string, wantBedside bool, now int64) (UsageReport, LinkedUsageReport, *BedsideDataset, []BedsideCompareRow, string) {
	tr.Scan(now)
	qBy := by
	if qBy == "pr" {
		qBy = "agent"
	}
	rep := tr.Query(since, qBy, filterAgent, true, now)
	linked := tr.BuildLinkedReport(since, filterAgent, jobsDir, prDirs, now)
	var bds *BedsideDataset
	var brows []BedsideCompareRow
	var berr string
	if wantBedside {
		bdir := defaultBedsideAgentsDir(bedsideDir)
		if ds, err := readBedsideDataset(bdir); err == nil {
			bds = ds
			ownByAgent := rep
			if qBy != "agent" {
				ownByAgent = tr.Query(since, "agent", filterAgent, false, now)
			}
			bedRep := queryBedsideBuckets(ds, since, "agent", filterAgent, now)
			brows = compareBedsideReports(ownByAgent, bedRep)
		} else {
			berr = err.Error()
		}
	}
	return rep, linked, bds, brows, berr
}

func tuiFetchCachedQuotas(cfg *ElasticConfig, now int64) ([]AccountQuota, int64) {
	rep := collectQuotas(cfg, "", false, true, nil, now)
	var out []AccountQuota
	var newest int64
	for _, q := range rep.Accounts {
		if q.FetchedAt == 0 && q.Status == "unavailable" {
			continue
		}
		out = append(out, q)
		if q.FetchedAt > newest {
			newest = q.FetchedAt
		}
	}
	return out, newest
}

func tuiFetchLiveQuotas(cfg *ElasticConfig, tr *UsageTracker, force bool, now int64) ([]AccountQuota, int64) {
	var limits map[string]LocalLimit
	if tr != nil {
		limits = tr.LocalLimits()
	}
	rep := collectQuotas(cfg, "", force, false, limits, now)
	var newest int64
	for _, q := range rep.Accounts {
		if q.FetchedAt > newest {
			newest = q.FetchedAt
		}
	}
	if newest == 0 {
		newest = now
	}
	return rep.Accounts, newest
}

// ---------------------------------------------------------------- key handling

// handleKey updates model state for one keypress. Returns needUsageRequery,
// needRefreshAll, needForceQuota.
func (m *tuiModel) handleKey(ev tuiKeyEvent) (requery bool, refresh bool, forceQuota bool) {
	if ev.kind == keyCtrlC {
		m.quit = true
		return false, false, false
	}
	if m.showHelp {
		if ev.kind == keyEsc || (ev.kind == keyChar && (ev.ch == '?' || ev.ch == 'q')) {
			m.showHelp = false
		}
		return false, false, false
	}
	switch ev.kind {
	case keyTab, keyRight:
		m.tab = (m.tab + 1) % tuiTabCount
		m.notice = ""
	case keyBacktab, keyLeft:
		m.tab = (m.tab + tuiTabCount - 1) % tuiTabCount
		m.notice = ""
	case keyUp:
		m.moveCursor(-1)
	case keyDown:
		m.moveCursor(1)
	case keyPgUp:
		m.moveCursor(-10)
	case keyPgDn:
		m.moveCursor(10)
	case keyHome:
		m.cursor[m.tab] = 0
		m.scroll[m.tab] = 0
	case keyEnd:
		m.moveCursor(100000)
	case keyEnter:
		if m.tab == tuiTabSessions {
			m.sessionDetail = !m.sessionDetail
		}
	case keyEsc:
		if m.sessionDetail {
			m.sessionDetail = false
		}
	case keyChar:
		switch ev.ch {
		case 'q', 'Q':
			m.quit = true
		case '?':
			m.showHelp = true
		case '1':
			m.tab = tuiTabOverview
		case '2':
			m.tab = tuiTabUsage
		case '3':
			m.tab = tuiTabSessions
		case '4':
			m.tab = tuiTabQuotas
		case '5':
			m.tab = tuiTabLeases
		case 'h':
			m.tab = (m.tab + tuiTabCount - 1) % tuiTabCount
		case 'l':
			m.tab = (m.tab + 1) % tuiTabCount
		case 'j':
			m.moveCursor(1)
		case 'k':
			m.moveCursor(-1)
		case 'g':
			m.cursor[m.tab] = 0
			m.scroll[m.tab] = 0
		case 'G':
			m.moveCursor(100000)
		case ' ':
			if m.tab == tuiTabSessions {
				m.sessionDetail = !m.sessionDetail
			}
		case 'w':
			m.winIdx = (m.winIdx + 1) % len(tuiWindows)
			m.cursor[tuiTabUsage] = 0
			m.cursor[tuiTabSessions] = 0
			m.notice = "window: " + m.sinceLabel()
			return true, false, false
		case 'v':
			m.groupIdx = (m.groupIdx + 1) % len(tuiUsageGroups)
			m.cursor[tuiTabUsage] = 0
			m.notice = "group by: " + m.usageBy()
			return true, false, false
		case 'a':
			m.agentIdx = (m.agentIdx + 1) % (len(AgentKinds) + 1)
			m.cursor[tuiTabUsage] = 0
			m.cursor[tuiTabSessions] = 0
			lbl := m.filterAgent()
			if lbl == "" {
				lbl = "all"
			}
			m.notice = "agent filter: " + lbl
			return true, false, false
		case 'b':
			m.showBedside = !m.showBedside
			if m.showBedside {
				m.notice = "bedside comparison: on"
				return true, false, false
			}
			m.notice = "bedside comparison: off"
		case 'r':
			m.notice = "refreshing..."
			return false, true, false
		case 'R':
			m.notice = "refreshing live quotas..."
			return false, false, true
		}
	}
	return false, false, false
}

func (m *tuiModel) rowCount(tab tuiTab) int {
	switch tab {
	case tuiTabUsage:
		if m.usageBy() == "pr" {
			return len(m.snap.linked.PRs)
		}
		return len(m.snap.usage.Rows)
	case tuiTabSessions:
		return len(m.snap.linked.Sessions)
	case tuiTabQuotas:
		return tuiCountQuotaRows(m.snap.quotas)
	case tuiTabLeases:
		return len(tuiMapSlice(m.snap.status, "leases")) + len(tuiMapSlice(m.snap.status, "queue"))
	default:
		return 0
	}
}

func (m *tuiModel) moveCursor(delta int) {
	n := m.rowCount(m.tab)
	if n <= 0 {
		m.cursor[m.tab] = 0
		m.scroll[m.tab] = 0
		return
	}
	c := m.cursor[m.tab] + delta
	if c < 0 {
		c = 0
	}
	if c >= n {
		c = n - 1
	}
	m.cursor[m.tab] = c
}

func tuiDecodeKeys(s string) []tuiKeyEvent {
	var out []tuiKeyEvent
	for i := 0; i < len(s); {
		switch s[i] {
		case '\r', '\n':
			out = append(out, tuiKeyEvent{kind: keyEnter})
			i++
		case '\t':
			out = append(out, tuiKeyEvent{kind: keyTab})
			i++
		case 0x03:
			out = append(out, tuiKeyEvent{kind: keyCtrlC})
			i++
		case 0x1b:
			if i+2 < len(s) && s[i+1] == '[' {
				switch s[i+2] {
				case 'A':
					out = append(out, tuiKeyEvent{kind: keyUp})
					i += 3
					continue
				case 'B':
					out = append(out, tuiKeyEvent{kind: keyDown})
					i += 3
					continue
				case 'C':
					out = append(out, tuiKeyEvent{kind: keyRight})
					i += 3
					continue
				case 'D':
					out = append(out, tuiKeyEvent{kind: keyLeft})
					i += 3
					continue
				case 'Z':
					out = append(out, tuiKeyEvent{kind: keyBacktab})
					i += 3
					continue
				case 'H':
					out = append(out, tuiKeyEvent{kind: keyHome})
					i += 3
					continue
				case 'F':
					out = append(out, tuiKeyEvent{kind: keyEnd})
					i += 3
					continue
				case '5':
					if i+3 < len(s) && s[i+3] == '~' {
						out = append(out, tuiKeyEvent{kind: keyPgUp})
						i += 4
						continue
					}
				case '6':
					if i+3 < len(s) && s[i+3] == '~' {
						out = append(out, tuiKeyEvent{kind: keyPgDn})
						i += 4
						continue
					}
				}
			}
			out = append(out, tuiKeyEvent{kind: keyEsc})
			i++
		default:
			r, sz := utf8.DecodeRuneInString(s[i:])
			out = append(out, tuiKeyEvent{kind: keyChar, ch: r})
			i += sz
		}
	}
	return out
}

// ---------------------------------------------------------------- rendering primitives

func tuiVisibleWidth(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && !((s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= 'a' && s[j] <= 'z')) {
				j++
			}
			if j < len(s) {
				i = j + 1
				continue
			}
		}
		_, sz := utf8.DecodeRuneInString(s[i:])
		n++
		i += sz
	}
	return n
}

// tuiFit clips or pads s (which may contain ANSI SGR codes) to exact width
// visible cells so lines never wrap or tear.
func tuiFit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	vis := 0
	hadANSI := false
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && !((s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= 'a' && s[j] <= 'z')) {
				j++
			}
			if j < len(s) {
				b.WriteString(s[i : j+1])
				hadANSI = true
				i = j + 1
				continue
			}
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if vis >= width {
			break
		}
		b.WriteRune(r)
		vis++
		i += sz
	}
	if hadANSI {
		b.WriteString("\x1b[0m")
	}
	if vis < width {
		b.WriteString(strings.Repeat(" ", width-vis))
	}
	return b.String()
}

func tuiMeter(frac float64, width int, pal tuiPalette, goodHigh bool) string {
	if width < 3 {
		return ""
	}
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	filled := int(math.Round(frac * float64(width)))
	if filled > width {
		filled = width
	}
	clr := pal.green
	if goodHigh {
		switch {
		case frac < 0.20:
			clr = pal.red
		case frac < 0.50:
			clr = pal.yellow
		}
	} else {
		switch {
		case frac >= 0.85:
			clr = pal.red
		case frac >= 0.60:
			clr = pal.yellow
		}
	}
	return clr + strings.Repeat("█", filled) + pal.dim + strings.Repeat("░", width-filled) + pal.reset
}

func tuiBox(title, rightNote string, body []string, width int, pal tuiPalette) []string {
	if width < 10 {
		width = 10
	}
	inner := width - 2
	var top strings.Builder
	top.WriteString(pal.dim + "╭─" + pal.reset)
	if title != "" {
		top.WriteString(" " + pal.bold + pal.cyan + title + pal.reset + " ")
	}
	leftUsed := 2
	if title != "" {
		leftUsed += tuiVisibleWidth(title) + 2
	}
	rightStr := ""
	rightUsed := 0
	if rightNote != "" {
		maxRight := max(0, inner-leftUsed-3)
		rn := truncateRunes(rightNote, maxRight)
		if rn != "" {
			rightStr = " " + pal.dim + rn + pal.reset + " "
			rightUsed = utf8.RuneCountInString(rn) + 2
		}
	}
	dashes := max(0, inner-leftUsed-rightUsed)
	top.WriteString(pal.dim + strings.Repeat("─", dashes) + pal.reset)
	top.WriteString(rightStr)
	top.WriteString(pal.dim + "─╮" + pal.reset)
	// Ensure exact width on top border.
	lines := make([]string, 0, len(body)+2)
	lines = append(lines, tuiFit(top.String(), width))
	for _, row := range body {
		lines = append(lines, pal.dim+"│"+pal.reset+tuiFit(row, inner)+pal.dim+"│"+pal.reset)
	}
	lines = append(lines, pal.dim+"╰"+strings.Repeat("─", inner)+"╯"+pal.reset)
	return lines
}

func tuiSideBySide(left, right []string, leftW, rightW int) []string {
	n := max(len(left), len(right))
	out := make([]string, n)
	for i := 0; i < n; i++ {
		l := ""
		if i < len(left) {
			l = left[i]
		}
		r := ""
		if i < len(right) {
			r = right[i]
		}
		out[i] = tuiFit(l, leftW) + " " + tuiFit(r, rightW)
	}
	return out
}

// ---------------------------------------------------------------- frame rendering

func (m *tuiModel) renderFrame(width, height int, useColor bool) string {
	if width < 60 {
		width = 60
	}
	if height < 14 {
		height = 14
	}
	pal := makeTuiPalette(useColor)
	var lines []string

	// Header bar (2 lines: title/tabs + divider).
	lines = append(lines, m.renderHeader(width, pal))
	lines = append(lines, pal.dim+strings.Repeat("─", width)+pal.reset)

	bodyH := height - 3 // header (2) + footer (1)
	var body []string
	if m.showHelp {
		body = m.renderHelp(width, bodyH, pal)
	} else {
		switch m.tab {
		case tuiTabOverview:
			body = m.renderOverview(width, bodyH, pal)
		case tuiTabUsage:
			body = m.renderUsage(width, bodyH, pal)
		case tuiTabSessions:
			body = m.renderSessions(width, bodyH, pal)
		case tuiTabQuotas:
			body = m.renderQuotas(width, bodyH, pal)
		case tuiTabLeases:
			body = m.renderLeases(width, bodyH, pal)
		}
	}
	if len(body) > bodyH {
		body = body[:bodyH]
	}
	for len(body) < bodyH {
		body = append(body, "")
	}
	lines = append(lines, body...)
	lines = append(lines, m.renderFooter(width, pal))

	var sb strings.Builder
	sb.Grow(width * height)
	for i, l := range lines {
		sb.WriteString(tuiFit(l, width))
		if i < len(lines)-1 {
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

func (m *tuiModel) renderHeader(width int, pal tuiPalette) string {
	var left strings.Builder
	left.WriteString(pal.bold + pal.cyan + "agent-coord" + pal.reset)
	if m.snap.host != "" {
		left.WriteString(pal.dim + "@" + m.snap.host + pal.reset)
	}
	left.WriteString("  ")
	for i := tuiTab(0); i < tuiTabCount; i++ {
		lbl := fmt.Sprintf("%d:%s", i+1, tuiTabNames[i])
		if i == m.tab {
			left.WriteString(pal.sel + " " + lbl + " " + pal.reset + " ")
		} else {
			left.WriteString(pal.dim + " " + lbl + " " + pal.reset + " ")
		}
	}
	var rightParts []string
	rightParts = append(rightParts, "win:"+m.sinceLabel())
	if fa := m.filterAgent(); fa != "" {
		rightParts = append(rightParts, "agent:"+fa)
	}
	if m.refreshingUsage || m.refreshingQuota {
		rightParts = append(rightParts, "syncing...")
	} else if m.snap.now > 0 {
		rightParts = append(rightParts, time.Unix(m.snap.now, 0).Format("15:04:05"))
	}
	right := pal.dim + strings.Join(rightParts, " │ ") + pal.reset
	lStr := left.String()
	gap := width - tuiVisibleWidth(lStr) - tuiVisibleWidth(right)
	if gap < 1 {
		return tuiFit(lStr, width)
	}
	return lStr + strings.Repeat(" ", gap) + right
}

func (m *tuiModel) renderFooter(width int, pal tuiPalette) string {
	keys := "1-5/Tab views  j/k scroll  w window  r refresh  R live-quota  ? help  q quit"
	switch m.tab {
	case tuiTabUsage:
		keys = "v group:" + m.usageBy() + "  a agent  w window:" + m.sinceLabel() + "  b bedside  j/k scroll  r refresh  ? help  q quit"
	case tuiTabSessions:
		keys = "Enter details  j/k select  a agent  w window:" + m.sinceLabel() + "  r refresh  ? help  q quit"
	case tuiTabQuotas:
		keys = "R live-refresh  r reload-cache  j/k scroll  1-5 views  ? help  q quit"
	}
	left := pal.dim + keys + pal.reset
	if m.notice != "" {
		note := pal.yellow + m.notice + pal.reset
		gap := width - tuiVisibleWidth(left) - tuiVisibleWidth(note)
		if gap >= 2 {
			return left + strings.Repeat(" ", gap) + note
		}
		return note
	}
	return left
}

func (m *tuiModel) renderHelp(width, height int, pal tuiPalette) []string {
	rows := []string{
		"",
		"  " + pal.bold + "Navigation" + pal.reset,
		"    1..5              Jump directly to Overview / Usage / Sessions / Quotas / Leases",
		"    Tab / Shift-Tab   Next / previous tab (also h/l or Left/Right)",
		"    j/k, Up/Down      Move selection or scroll one row",
		"    PgUp / PgDn       Scroll 10 rows",
		"    g / G             Jump to top / bottom",
		"",
		"  " + pal.bold + "Filtering & Actions" + pal.reset,
		"    w                 Cycle time window (24h -> 7d -> 30d -> 365d)",
		"    v                 Cycle Usage grouping (agent -> model -> repo -> day -> pr)",
		"    a                 Cycle agent filter (all -> claude -> codex -> agy -> ...)",
		"    b                 Toggle bedside dataset parity comparison on Usage tab",
		"    Enter / Space     Expand or collapse selected session details (Sessions tab)",
		"    r                 Refresh leases, usage logs, and cached quotas",
		"    R                 Force live parallel quota probe across all providers",
		"    ?                 Toggle this help screen",
		"    q / Ctrl-C        Quit",
		"",
	}
	return tuiBox("Keybindings", "press ? or Esc to close", rows, width, pal)
}

// ---------------------------------------------------------------- Overview tab

func (m *tuiModel) renderOverview(width, height int, pal tuiPalette) []string {
	var out []string

	// 1. Host & Leases summary strip.
	hostLines := m.buildHostSummaryLines(width-4, pal)
	hostBox := tuiBox("Host & Coordinator", m.hostRightNote(), hostLines, width, pal)
	out = append(out, hostBox...)

	rem := height - len(out)
	if rem < 6 {
		return out
	}

	// 2. Middle section: Quotas + Usage side-by-side (when wide) or stacked.
	if width >= 110 {
		leftW := (width - 1) / 2
		rightW := width - 1 - leftW
		maxRows := max(4, (rem-4)/2)
		qLines := m.buildCompactQuotaLines(leftW-4, maxRows, pal)
		uLines := m.buildCompactUsageLines(rightW-4, maxRows, pal)
		boxRows := max(len(qLines), len(uLines))
		for len(qLines) < boxRows {
			qLines = append(qLines, "")
		}
		for len(uLines) < boxRows {
			uLines = append(uLines, "")
		}
		qBox := tuiBox("AI Account Quotas", m.quotaRightNote(), qLines, leftW, pal)
		uBox := tuiBox("Token Usage ("+m.sinceLabel()+")", humanCost(m.snap.usage.Totals.Cost, m.snap.usage.Totals.Unpriced), uLines, rightW, pal)
		out = append(out, tuiSideBySide(qBox, uBox, leftW, rightW)...)
	} else {
		qLines := m.buildCompactQuotaLines(width-4, 5, pal)
		out = append(out, tuiBox("AI Account Quotas", m.quotaRightNote(), qLines, width, pal)...)
		if height-len(out) >= 5 {
			uLines := m.buildCompactUsageLines(width-4, 5, pal)
			out = append(out, tuiBox("Token Usage ("+m.sinceLabel()+")", humanCost(m.snap.usage.Totals.Cost, m.snap.usage.Totals.Unpriced), uLines, width, pal)...)
		}
	}

	// 3. Bottom panel: Active leases & live coding sessions.
	rem = height - len(out)
	if rem >= 4 {
		actLines := m.buildActiveActivityLines(width-4, rem-2, pal)
		out = append(out, tuiBox("Active Leases & Live Sessions", "press 3:Sessions or 5:Leases", actLines, width, pal)...)
	}
	return out
}

func (m *tuiModel) hostRightNote() string {
	if m.snap.status == nil {
		if m.snap.statusErr != "" {
			return "daemon offline"
		}
		return ""
	}
	leases := len(tuiMapSlice(m.snap.status, "leases"))
	waiting := len(tuiMapSlice(m.snap.status, "queue"))
	locks := len(tuiLocks(m.snap.status))
	return fmt.Sprintf("%d leases │ %d queued │ %d locks", leases, waiting, locks)
}

func (m *tuiModel) quotaRightNote() string {
	if m.refreshingQuota {
		return "probing..."
	}
	if m.snap.quotaAt > 0 && m.snap.now > 0 {
		age := max(int64(0), m.snap.now-m.snap.quotaAt)
		if age < 60 {
			return fmt.Sprintf("cached %ds ago", age)
		}
		return fmt.Sprintf("cached %dm ago", age/60)
	}
	return "press R to probe"
}

func (m *tuiModel) buildHostSummaryLines(innerW int, pal tuiPalette) []string {
	st := m.snap.status
	if st == nil {
		msg := "service not reachable (showing local usage & cached quotas)"
		if m.snap.statusErr != "" {
			msg = "service offline: " + truncateRunes(m.snap.statusErr, max(20, innerW-18))
		}
		return []string{" " + pal.dim + msg + pal.reset}
	}
	totalCores := fv(mapAt(st, "capacity", "cores"))
	freeCores := fv(mapAt(st, "free", "cores"))
	usedCores := max(0.0, totalCores-freeCores)
	cpuFrac := 0.0
	if totalCores > 0 {
		cpuFrac = usedCores / totalCores
	}
	totalMem := fv(mapAt(st, "capacity", "mem"))
	freeMem := fv(mapAt(st, "free", "mem"))
	usedMem := max(0.0, totalMem-freeMem)
	memFrac := 0.0
	if totalMem > 0 {
		memFrac = usedMem / totalMem
	}
	barW := min(22, max(10, (innerW-64)/2))
	extra := ""
	if avail := fv(st["available"]); avail > 0 {
		extra += fmt.Sprintf("  avail %s", human(avail))
	}
	if load, ok := st["load"].([]any); ok && len(load) >= 3 {
		extra += fmt.Sprintf("  load %.1f %.1f %.1f", fv(load[0]), fv(load[1]), fv(load[2]))
	}
	line1 := fmt.Sprintf(" CPU %s %4.1f/%.0fc   MEM %s %5s/%5s%s",
		tuiMeter(cpuFrac, barW, pal, false), usedCores, totalCores,
		tuiMeter(memFrac, barW, pal, false), human(usedMem), human(totalMem),
		pal.dim+extra+pal.reset)
	lines := []string{line1}
	if pr, ok := st["pressure"].(map[string]any); ok {
		hostPR := pr
		if h, ok := pr["host"].(map[string]any); ok {
			hostPR = h
		}
		memSome := fv(mapAt(hostPR, "memory", "some"))
		ioSome := fv(mapAt(hostPR, "io", "some"))
		cpuSome := fv(mapAt(hostPR, "cpu", "some"))
		lines = append(lines, fmt.Sprintf(" %sPSI avg10: cpu %4.1f%%  mem %4.1f%%  io %4.1f%%%s",
			pal.dim, cpuSome, memSome, ioSome, pal.reset))
	}
	return lines
}

func (m *tuiModel) buildCompactQuotaLines(innerW, maxRows int, pal tuiPalette) []string {
	if len(m.snap.quotas) == 0 {
		return []string{" " + pal.dim + "No cached quotas yet. Press R to probe live accounts." + pal.reset}
	}
	barW := min(18, max(8, innerW-38))
	var rows []string
	for _, q := range m.snap.quotas {
		if len(rows) >= maxRows {
			break
		}
		label := q.Provider
		if q.Account != "" && q.Account != "default" {
			label += "/" + q.Account
		}
		if q.Error != "" && len(q.Windows) == 0 {
			rows = append(rows, fmt.Sprintf(" %-12s %s%s%s", truncateRunes(label, 12), pal.red, truncateRunes(q.Error, max(10, innerW-15)), pal.reset))
			continue
		}
		if len(q.Windows) == 0 {
			plan := q.Plan
			if plan == "" {
				plan = q.Source
			}
			rows = append(rows, fmt.Sprintf(" %-12s %s%s%s", truncateRunes(label, 12), pal.dim, truncateRunes(plan, max(10, innerW-15)), pal.reset))
			continue
		}
		// Pick the most constrained (lowest remaining) window for compact view.
		best := q.Windows[0]
		for _, w := range q.Windows[1:] {
			if !w.Unlimited && (best.Unlimited || w.Remaining < best.Remaining) {
				best = w
			}
		}
		if best.Unlimited {
			rows = append(rows, fmt.Sprintf(" %-12s %s%-*s%s  unlim  %s",
				truncateRunes(label, 12), pal.green, barW, strings.Repeat("█", barW), pal.reset,
				pal.dim+truncateRunes(best.Name, 14)+pal.reset))
		} else {
			reset := ""
			if best.ResetsAt > 0 {
				reset = " " + pal.dim + tuiCountdown(best.ResetsAt, m.snap.now) + pal.reset
			}
			rows = append(rows, fmt.Sprintf(" %-12s %s %5.1f%% %s%s",
				truncateRunes(label, 12), tuiMeter(best.Remaining/100.0, barW, pal, true),
				best.Remaining, pal.dim+truncateRunes(best.Name, 10)+pal.reset, reset))
		}
	}
	return rows
}

func (m *tuiModel) buildCompactUsageLines(innerW, maxRows int, pal tuiPalette) []string {
	rep := m.snap.usage
	if len(rep.Rows) == 0 {
		return []string{" " + pal.dim + "No agent token usage in " + m.sinceLabel() + "." + pal.reset}
	}
	totTok := max(int64(1), rep.Totals.Total)
	barW := min(16, max(6, innerW-42))
	var rows []string
	limit := min(len(rep.Rows), max(1, maxRows-1))
	for _, r := range rep.Rows[:limit] {
		frac := float64(r.Total) / float64(totTok)
		rows = append(rows, fmt.Sprintf(" %-10s %s %8s %6dt %9s",
			truncateRunes(r.Key, 10), tuiMeter(frac, barW, pal, false),
			humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced)))
	}
	t := rep.Totals
	rows = append(rows, fmt.Sprintf(" %s%-10s %*s %8s %6dt %9s%s",
		pal.bold, "TOTAL", barW, "", humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced), pal.reset))
	return rows
}

func (m *tuiModel) buildActiveActivityLines(innerW, maxRows int, pal tuiPalette) []string {
	var rows []string
	for _, l := range tuiMapSlice(m.snap.status, "leases") {
		if len(rows) >= maxRows {
			break
		}
		rows = append(rows, fmt.Sprintf(" %sLEASE%s %-7s %-14s %4.1fc %5s  %s",
			pal.green, pal.reset, str(l["id"]), truncateRunes(str(l["agent"]), 14),
			fv(l["cores"]), human(fv(l["mem"])), truncateRunes(str(l["label"]), max(10, innerW-42))))
	}
	for _, s := range m.snap.usage.Live {
		if len(rows) >= maxRows {
			break
		}
		stColor := pal.dim
		if s.State == "working" {
			stColor = pal.green
		} else if s.State == "active" {
			stColor = pal.yellow
		}
		rows = append(rows, fmt.Sprintf(" %s%-7s%s %-8s %-16s %-20s %8s %8s",
			stColor, strings.ToUpper(s.State), pal.reset, s.Kind,
			truncateRunes(s.Repo, 16), truncateRunes(s.Model, 20),
			humanTokens(s.Usage.Total()), humanCost(s.Usage.Cost, false)))
	}
	if len(rows) == 0 {
		rows = append(rows, " "+pal.dim+"No active leases or coding-agent sessions in the last hour."+pal.reset)
	}
	return rows
}

// ---------------------------------------------------------------- Usage tab

func (m *tuiModel) renderUsage(width, height int, pal tuiPalette) []string {
	innerW := width - 4
	by := m.usageBy()

	if by == "pr" {
		return m.renderUsageByPR(width, height, pal)
	}

	rep := m.snap.usage
	title := fmt.Sprintf("Token Usage by %s (%s)", strings.ToUpper(by), m.sinceLabel())
	right := fmt.Sprintf("%s tok │ %d turns │ %s", humanTokens(rep.Totals.Total), rep.Totals.Turns, humanCost(rep.Totals.Cost, rep.Totals.Unpriced))

	bodyH := height - 2
	if m.showBedside {
		bodyH = max(5, height-10)
	}
	var body []string
	if len(rep.Rows) == 0 {
		body = append(body, " "+pal.dim+"No token usage found in this window."+pal.reset)
	} else {
		barW := 0
		if innerW >= 100 {
			barW = min(18, innerW-88)
		}
		hdr := fmt.Sprintf(" %-26s %8s %8s %9s %9s %9s %7s %9s",
			strings.ToUpper(by), "INPUT", "OUTPUT", "CACHE_R", "CACHE_W", "TOTAL", "TURNS", "EST_COST")
		if barW > 0 {
			hdr += "  SHARE"
		}
		body = append(body, pal.bold+hdr+pal.reset)

		visRows := max(1, bodyH-2) // header + totals line
		m.clampScroll(tuiTabUsage, len(rep.Rows), visRows)
		start := m.scroll[tuiTabUsage]
		end := min(len(rep.Rows), start+visRows)
		totTok := max(int64(1), rep.Totals.Total)
		for i := start; i < end; i++ {
			r := rep.Rows[i]
			line := fmt.Sprintf(" %-26s %8s %8s %9s %9s %9s %7d %9s",
				truncateRunes(r.Key, 26),
				humanTokens(r.Input), humanTokens(r.Output),
				humanTokens(r.CacheRead), humanTokens(r.CacheWrite),
				humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced))
			if barW > 0 {
				line += "  " + tuiMeter(float64(r.Total)/float64(totTok), barW, pal, false)
			}
			if i == m.cursor[tuiTabUsage] {
				line = pal.sel + tuiFit(stripANSI(line), innerW) + pal.reset
			}
			body = append(body, line)
		}
		t := rep.Totals
		body = append(body, fmt.Sprintf(" %s%-26s %8s %8s %9s %9s %9s %7d %9s%s",
			pal.bold, "TOTAL",
			humanTokens(t.Input), humanTokens(t.Output),
			humanTokens(t.CacheRead), humanTokens(t.CacheWrite),
			humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced), pal.reset))
	}

	out := tuiBox(title, right, body, width, pal)
	if m.showBedside && height-len(out) >= 4 {
		var bLines []string
		bRight := ""
		if m.snap.bedsideErr != "" {
			bLines = append(bLines, " "+pal.red+m.snap.bedsideErr+pal.reset)
		} else if len(m.snap.bedsideRows) == 0 {
			bLines = append(bLines, " "+pal.dim+"No bedside data loaded."+pal.reset)
		} else {
			if m.snap.bedsideDS != nil {
				bRight = fmt.Sprintf("%d buckets (%s)", m.snap.bedsideDS.BucketCount, strings.Join(m.snap.bedsideDS.FilesRead, ","))
			}
			bLines = append(bLines, fmt.Sprintf(" %s%-12s %11s %11s %8s %10s %10s%s",
				pal.bold, "AGENT", "AGENT_COORD", "BEDSIDE", "DELTA%", "AC_COST", "BS_COST", pal.reset))
			for _, r := range m.snap.bedsideRows {
				delta := "-"
				if r.DeltaPct != nil {
					delta = fmt.Sprintf("%+.1f%%", *r.DeltaPct)
				}
				bLines = append(bLines, fmt.Sprintf(" %-12s %11s %11s %8s %10s %10s",
					r.Agent, humanTokens(r.CoordTotal), humanTokens(r.BedsideTotal), delta,
					humanCost(r.CoordCost, false), humanCost(r.BedsideCost, false)))
			}
		}
		out = append(out, tuiBox("Bedside Parity Comparison ("+m.sinceLabel()+")", bRight, bLines, width, pal)...)
	}
	return out
}

func (m *tuiModel) renderUsageByPR(width, height int, pal tuiPalette) []string {
	prs := m.snap.linked.PRs
	innerW := width - 4
	var body []string
	if len(prs) == 0 {
		body = append(body, " "+pal.dim+"No linked PRs found in "+m.sinceLabel()+" (checks session branches, agent-coord jobs, and pr-coord state)."+pal.reset)
	} else {
		body = append(body, fmt.Sprintf(" %s%-22s %-10s %4s %4s %9s %9s %5s %6s %5s  %s%s",
			pal.bold, "PR", "STAGE", "SES", "SUB", "TOKENS", "EST_COST", "JOBS", "CORE_H", "CERTS", "TITLE", pal.reset))
		visRows := max(1, height-4)
		m.clampScroll(tuiTabUsage, len(prs), visRows)
		start := m.scroll[tuiTabUsage]
		end := min(len(prs), start+visRows)
		for i := start; i < end; i++ {
			p := prs[i]
			stage := p.Stage
			if stage == "" {
				stage = "-"
			}
			line := fmt.Sprintf(" %-22s %-10s %4d %4d %9s %9s %5d %6.2f %5d  %s",
				truncateRunes(p.Key, 22), truncateRunes(stage, 10),
				p.SessionCount, p.SubagentCount,
				humanTokens(p.Usage.Total()), humanCost(p.Usage.Cost, false),
				p.CoordJobCount, p.CoordCoreSec/3600, p.PRCoordCerts,
				truncateRunes(p.Title, max(12, innerW-84)))
			if i == m.cursor[tuiTabUsage] {
				line = pal.sel + tuiFit(line, innerW) + pal.reset
			}
			body = append(body, line)
		}
	}
	return tuiBox("Usage & Compute Attributed by PR ("+m.sinceLabel()+")", fmt.Sprintf("%d PRs", len(prs)), body, width, pal)
}

// ---------------------------------------------------------------- Sessions tab

func (m *tuiModel) renderSessions(width, height int, pal tuiPalette) []string {
	sessions := m.snap.linked.Sessions
	innerW := width - 4
	detailH := 0
	if m.sessionDetail && len(sessions) > 0 && height >= 16 {
		detailH = min(11, height/2)
	}
	listBoxH := height - detailH

	var body []string
	if len(sessions) == 0 {
		body = append(body, " "+pal.dim+"No linked sessions in "+m.sinceLabel()+"."+pal.reset)
	} else {
		body = append(body, fmt.Sprintf(" %s%-8s %-18s %-20s %4s %9s %9s %5s %7s  %s%s",
			pal.bold, "AGENT", "REPO", "MODEL", "SUBS", "TOTAL", "EST_COST", "JOBS", "CORE_H", "PRS / SESSION", pal.reset))
		visRows := max(1, listBoxH-3)
		m.clampScroll(tuiTabSessions, len(sessions), visRows)
		start := m.scroll[tuiTabSessions]
		end := min(len(sessions), start+visRows)
		for i := start; i < end; i++ {
			s := sessions[i]
			extra := s.Session
			if len(extra) > 12 {
				extra = extra[:12]
			}
			if len(s.LinkedPRs) > 0 {
				extra = strings.Join(s.LinkedPRs, ",") + " (" + extra + ")"
			}
			jobsStr := "-"
			coreStr := "-"
			if s.CoordJobCount > 0 {
				jobsStr = strconv.Itoa(s.CoordJobCount)
				coreStr = fmt.Sprintf("%.2f", s.CoordCoreSec/3600)
				if s.CoordOOMs > 0 {
					jobsStr += fmt.Sprintf("(%do)", s.CoordOOMs)
				}
			}
			line := fmt.Sprintf(" %-8s %-18s %-20s %4d %9s %9s %5s %7s  %s",
				s.Kind, truncateRunes(s.Repo, 18), truncateRunes(s.Model, 20),
				s.SubagentCount, humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false),
				jobsStr, coreStr, truncateRunes(extra, max(12, innerW-88)))
			if i == m.cursor[tuiTabSessions] {
				line = pal.sel + tuiFit(line, innerW) + pal.reset
			}
			body = append(body, line)
		}
	}
	out := tuiBox("Linked Sessions, Subagents, Jobs & PRs ("+m.sinceLabel()+")",
		fmt.Sprintf("%d sessions │ Enter: details", len(sessions)), body, width, pal)

	if detailH > 0 && len(sessions) > 0 {
		idx := min(m.cursor[tuiTabSessions], len(sessions)-1)
		s := sessions[idx]
		var dLines []string
		span := ""
		if s.FirstTS > 0 {
			span = fmt.Sprintf("%s -> %s", time.Unix(s.FirstTS, 0).Format("01-02 15:04"), time.Unix(s.LastTS, 0).Format("15:04"))
		}
		dLines = append(dLines, fmt.Sprintf(" %sSession:%s %s  %sBranch:%s %s  %sSpan:%s %s",
			pal.bold, pal.reset, s.Session, pal.bold, pal.reset, firstNonEmpty(s.Branch, "-"), pal.bold, pal.reset, firstNonEmpty(span, "-")))
		dLines = append(dLines, fmt.Sprintf(" %sOwn:%s %s (%s)   %sSubagents (%d):%s %s (%s)   %sTotal:%s %s (%s)",
			pal.bold, pal.reset, humanTokens(s.OwnUsage.Total()), humanCost(s.OwnUsage.Cost, false),
			pal.bold, s.SubagentCount, pal.reset, humanTokens(s.SubagentUsage.Total()), humanCost(s.SubagentUsage.Cost, false),
			pal.bold, pal.reset, humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false)))
		if len(s.LinkedPRs) > 0 {
			dLines = append(dLines, " "+pal.bold+"Linked PRs:"+pal.reset+" "+strings.Join(s.LinkedPRs, ", "))
		}
		if len(s.Subagents) > 0 {
			dLines = append(dLines, " "+pal.bold+"Subagents:"+pal.reset)
			for i, sub := range s.Subagents {
				if i >= 3 {
					dLines = append(dLines, fmt.Sprintf("   %s... +%d more%s", pal.dim, len(s.Subagents)-3, pal.reset))
					break
				}
				dLines = append(dLines, fmt.Sprintf("   └─ %-14s %-22s %8s %8s",
					truncateRunes(sub.Session, 14), truncateRunes(sub.Model, 22),
					humanTokens(sub.Usage.Total()), humanCost(sub.Usage.Cost, false)))
			}
		}
		if len(s.CoordJobs) > 0 {
			dLines = append(dLines, " "+pal.bold+"Coord Jobs:"+pal.reset)
			for i, j := range s.CoordJobs {
				if i >= 3 {
					dLines = append(dLines, fmt.Sprintf("   %s... +%d more%s", pal.dim, len(s.CoordJobs)-3, pal.reset))
					break
				}
				dLines = append(dLines, fmt.Sprintf("   • %-7s %4.1fc %5s %5.0fs  %s",
					j.ID, j.Cores, human(float64(j.Mem)), j.RunSec, truncateRunes(j.Label, max(12, innerW-36))))
			}
		}
		maxD := max(1, detailH-2)
		if len(dLines) > maxD {
			dLines = dLines[:maxD]
		}
		out = append(out, tuiBox("Session Details", s.Kind+" │ "+s.Repo, dLines, width, pal)...)
	}
	return out
}

// ---------------------------------------------------------------- Quotas tab

func tuiCountQuotaRows(quotas []AccountQuota) int {
	n := 0
	for _, q := range quotas {
		if len(q.Windows) == 0 {
			n++
		} else {
			n += len(q.Windows)
		}
	}
	return n
}

func (m *tuiModel) renderQuotas(width, height int, pal tuiPalette) []string {
	innerW := width - 4
	barW := min(24, max(10, innerW-76))

	type qRow struct {
		provider string
		account  string
		plan     string
		window   string
		remPct   float64
		unlim    bool
		hasWin   bool
		resetsAt int64
		source   string
		errText  string
	}
	var flat []qRow
	for _, q := range m.snap.quotas {
		if len(q.Windows) == 0 {
			flat = append(flat, qRow{
				provider: q.Provider, account: q.Account, plan: q.Plan,
				source: q.Source, errText: q.Error,
			})
			continue
		}
		for _, w := range q.Windows {
			winName := w.Name
			if w.Group != "" {
				winName = w.Group + "/" + w.Name
			}
			flat = append(flat, qRow{
				provider: q.Provider, account: firstNonEmpty(q.Name, q.Account), plan: q.Plan,
				window: winName, remPct: w.Remaining, unlim: w.Unlimited, hasWin: true,
				resetsAt: w.ResetsAt, source: q.Source, errText: q.Error,
			})
		}
	}

	var body []string
	if len(flat) == 0 {
		body = append(body, " "+pal.dim+"No quota data cached yet. Press R to run a live parallel probe."+pal.reset)
	} else {
		body = append(body, fmt.Sprintf(" %s%-9s %-10s %-11s %-26s %-*s %7s  %-12s %s%s",
			pal.bold, "PROVIDER", "ACCOUNT", "PLAN", "WINDOW", barW, "REMAINING", "PCT", "RESETS", "SOURCE", pal.reset))
		visRows := max(1, height-4)
		m.clampScroll(tuiTabQuotas, len(flat), visRows)
		start := m.scroll[tuiTabQuotas]
		end := min(len(flat), start+visRows)
		for i := start; i < end; i++ {
			r := flat[i]
			plan := firstNonEmpty(r.plan, "-")
			var line string
			if !r.hasWin {
				status := r.source
				if r.errText != "" {
					status = pal.red + r.errText + pal.reset
				}
				line = fmt.Sprintf(" %-9s %-10s %-11s %s",
					r.provider, truncateRunes(r.account, 10), truncateRunes(plan, 11),
					truncateRunes(status, max(20, innerW-36)))
			} else if r.unlim {
				line = fmt.Sprintf(" %-9s %-10s %-11s %-26s %s %7s  %-12s %s",
					r.provider, truncateRunes(r.account, 10), truncateRunes(plan, 11),
					truncateRunes(r.window, 26),
					pal.green+strings.Repeat("█", barW)+pal.reset, "unlim",
					tuiCountdown(r.resetsAt, m.snap.now), pal.dim+r.source+pal.reset)
			} else {
				line = fmt.Sprintf(" %-9s %-10s %-11s %-26s %s %6.1f%%  %-12s %s",
					r.provider, truncateRunes(r.account, 10), truncateRunes(plan, 11),
					truncateRunes(r.window, 26),
					tuiMeter(r.remPct/100.0, barW, pal, true), r.remPct,
					tuiCountdown(r.resetsAt, m.snap.now), pal.dim+r.source+pal.reset)
			}
			if i == m.cursor[tuiTabQuotas] {
				line = pal.sel + tuiFit(stripANSI(line), innerW) + pal.reset
			}
			body = append(body, line)
		}
	}
	return tuiBox("AI Account Quotas", m.quotaRightNote()+" │ R: live refresh", body, width, pal)
}

// ---------------------------------------------------------------- Leases tab

func (m *tuiModel) renderLeases(width, height int, pal tuiPalette) []string {
	innerW := width - 4
	var out []string
	out = append(out, tuiBox("Host Capacity", m.hostRightNote(), m.buildHostSummaryLines(innerW, pal), width, pal)...)

	leases := tuiMapSlice(m.snap.status, "leases")
	waiting := tuiMapSlice(m.snap.status, "queue")
	locks := tuiLocks(m.snap.status)

	var rows []string
	rows = append(rows, fmt.Sprintf(" %s%-6s %-8s %-14s %6s %7s %7s %-14s %s%s",
		pal.bold, "STATE", "ID", "AGENT", "CORES", "MEM_REQ", "MEM_USE", "PROJECT", "LABEL", pal.reset))
	type lRow struct {
		state string
		m     map[string]any
	}
	var all []lRow
	for _, l := range leases {
		all = append(all, lRow{"HELD", l})
	}
	for _, w := range waiting {
		all = append(all, lRow{"WAIT", w})
	}
	rem := max(4, height-len(out)-2)
	if len(locks) > 0 && rem > 6 {
		rem -= min(4, len(locks)+2)
	}
	if len(all) == 0 {
		rows = append(rows, " "+pal.dim+"No active leases or waiting requests."+pal.reset)
	} else {
		visRows := max(1, rem-2)
		m.clampScroll(tuiTabLeases, len(all), visRows)
		start := m.scroll[tuiTabLeases]
		end := min(len(all), start+visRows)
		for i := start; i < end; i++ {
			item := all[i]
			l := item.m
			stClr := pal.green
			if item.state == "WAIT" {
				stClr = pal.yellow
			}
			memUse := "-"
			if u := fv(l["mem_used"]); u > 0 {
				memUse = human(u)
			}
			line := fmt.Sprintf(" %s%-6s%s %-8s %-14s %5.1fc %7s %7s %-14s %s",
				stClr, item.state, pal.reset, str(l["id"]),
				truncateRunes(str(l["agent"]), 14), fv(l["cores"]),
				human(fv(l["mem"])), memUse,
				truncateRunes(str(l["project"]), 14),
				truncateRunes(str(l["label"]), max(10, innerW-74)))
			if i == m.cursor[tuiTabLeases] {
				line = pal.sel + tuiFit(stripANSI(line), innerW) + pal.reset
			}
			rows = append(rows, line)
		}
	}
	out = append(out, tuiBox("Leases & Queue", fmt.Sprintf("%d held │ %d waiting", len(leases), len(waiting)), rows, width, pal)...)

	if len(locks) > 0 && height-len(out) >= 3 {
		var lkLines []string
		for _, lk := range locks {
			lkLines = append(lkLines, fmt.Sprintf(" %-16s holder=%-14s %s",
				truncateRunes(str(lk["name"]), 16), truncateRunes(str(lk["agent"]), 14),
				truncateRunes(str(lk["reason"]), max(10, innerW-40))))
		}
		out = append(out, tuiBox("Named Locks", fmt.Sprintf("%d held", len(locks)), lkLines, width, pal)...)
	}
	return out
}

// ---------------------------------------------------------------- helpers

func (m *tuiModel) clampScroll(tab tuiTab, total, visRows int) {
	if total <= 0 {
		m.cursor[tab] = 0
		m.scroll[tab] = 0
		return
	}
	if m.cursor[tab] >= total {
		m.cursor[tab] = total - 1
	}
	if m.cursor[tab] < 0 {
		m.cursor[tab] = 0
	}
	if m.cursor[tab] < m.scroll[tab] {
		m.scroll[tab] = m.cursor[tab]
	}
	if m.cursor[tab] >= m.scroll[tab]+visRows {
		m.scroll[tab] = m.cursor[tab] - visRows + 1
	}
	if m.scroll[tab] < 0 {
		m.scroll[tab] = 0
	}
}

func tuiMapSlice(m map[string]any, key string) []map[string]any {
	if m == nil {
		return nil
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if mp, ok := item.(map[string]any); ok {
			out = append(out, mp)
		}
	}
	return out
}

func tuiLocks(m map[string]any) []map[string]any {
	if m == nil {
		return nil
	}
	if lm, ok := m["locks"].(map[string]any); ok {
		out := make([]map[string]any, 0, len(lm))
		for _, k := range sortedKeys(lm) {
			entry, _ := lm[k].(map[string]any)
			cp := map[string]any{"name": k}
			for ek, ev := range entry {
				cp[ek] = ev
			}
			out = append(out, cp)
		}
		return out
	}
	return tuiMapSlice(m, "locks")
}

func tuiCountdown(resetsAt, now int64) string {
	if resetsAt <= 0 {
		return "-"
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	d := resetsAt - now
	if d <= 0 {
		return "now"
	}
	if d < 3600 {
		return fmt.Sprintf("in %dm", (d+59)/60)
	}
	if d < 86400 {
		return fmt.Sprintf("in %dh%02dm", d/3600, (d%3600)/60)
	}
	return fmt.Sprintf("in %dd%dh", d/86400, (d%86400)/3600)
}

func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && !((s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= 'a' && s[j] <= 'z')) {
				j++
			}
			if j < len(s) {
				i = j + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func parseDumpSize(spec string) (int, int, error) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(spec)), "x")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("expected WxH (e.g. 120x35), got %q", spec)
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || w < 40 || h < 12 || w > 500 || h > 200 {
		return 0, 0, fmt.Errorf("invalid dump size %q (min 40x12, max 500x200)", spec)
	}
	return w, h, nil
}

// ---------------------------------------------------------------- CLI entry point

func cmdTUI(a *Args) error {
	cfg := loadConfig(ConfigFile)
	m := newTuiModel(a, cfg)
	tr := newUsageTracker(UsageOptions{})
	now := int64(nowFn())
	m.snap.now = now

	// Headless snapshot mode (--dump WxH or --dump-ansi WxH).
	dumpSpec := a.Dump
	dumpANSI := false
	if a.DumpANSI != "" {
		dumpSpec = a.DumpANSI
		dumpANSI = true
	}
	if dumpSpec != "" {
		w, h, err := parseDumpSize(dumpSpec)
		if err != nil {
			return fail("agent-coord tui: %v", err)
		}
		m.snap.status, m.snap.statusErr = tuiFetchStatus()
		m.snap.quotas, m.snap.quotaAt = tuiFetchCachedQuotas(cfg, now)
		if len(m.snap.quotas) == 0 && a.Refresh {
			m.snap.quotas, m.snap.quotaAt = tuiFetchLiveQuotas(cfg, tr, true, now)
		}
		for _, ev := range tuiDecodeKeys(a.Keys) {
			m.handleKey(ev)
		}
		rep, linked, bds, brows, berr := tuiFetchUsageData(tr, m.sinceSecs(), m.usageBy(), m.filterAgent(), m.jobsDir, m.bedsideDir, m.prCoordDirs, m.showBedside, now)
		m.snap.usage, m.snap.linked, m.snap.bedsideDS, m.snap.bedsideRows, m.snap.bedsideErr = rep, linked, bds, brows, berr
		m.snap.usageBy = m.usageBy()
		useColor := dumpANSI && !a.NoColor
		fmt.Fprintln(stdout, m.renderFrame(w, h, useColor))
		return nil
	}

	if !tuiIsTTY(os.Stdin) || !tuiIsTTY(os.Stdout) {
		return fail("agent-coord tui: requires an interactive terminal (use --dump WxH for non-interactive snapshots)")
	}

	restore, err := tuiEnterRaw(os.Stdin)
	if err != nil {
		return fail("agent-coord tui: raw terminal mode failed: %v", err)
	}
	defer restore()

	// Enter alternate screen buffer and hide cursor; guarantee restore.
	_, _ = io.WriteString(os.Stdout, "\x1b[?1049h\x1b[?25l")
	defer func() {
		_, _ = io.WriteString(os.Stdout, "\x1b[?25h\x1b[?1049l")
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(sigCh)

	resizeCh, stopResize := tuiWatchResize()
	defer stopResize()

	// Background key reader goroutine.
	keyCh := make(chan tuiKeyEvent, 32)
	go func() {
		buf := make([]byte, 64)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				for _, ev := range tuiDecodeKeys(string(buf[:n])) {
					keyCh <- ev
				}
			}
			if err != nil {
				close(keyCh)
				return
			}
		}
	}()

	type usageMsg struct {
		rep    UsageReport
		by     string
		linked LinkedUsageReport
		bds    *BedsideDataset
		brows  []BedsideCompareRow
		berr   string
		now    int64
	}
	type quotaMsg struct {
		quotas []AccountQuota
		at     int64
	}
	type statusMsg struct {
		st  map[string]any
		err string
		now int64
	}

	usageCh := make(chan usageMsg, 2)
	quotaCh := make(chan quotaMsg, 2)
	statusCh := make(chan statusMsg, 2)

	// Load cached quotas immediately (zero network/subprocess latency).
	m.snap.quotas, m.snap.quotaAt = tuiFetchCachedQuotas(cfg, now)
	m.snap.status, m.snap.statusErr = tuiFetchStatus()

	startUsageRefresh := func() {
		if m.refreshingUsage {
			return
		}
		m.refreshingUsage = true
		since, by, fa, wantBed := m.sinceSecs(), m.usageBy(), m.filterAgent(), m.showBedside
		go func() {
			t := time.Now().Unix()
			rep, linked, bds, brows, berr := tuiFetchUsageData(tr, since, by, fa, m.jobsDir, m.bedsideDir, m.prCoordDirs, wantBed, t)
			usageCh <- usageMsg{rep: rep, by: by, linked: linked, bds: bds, brows: brows, berr: berr, now: t}
		}()
	}
	startQuotaRefresh := func(force bool) {
		if m.refreshingQuota {
			return
		}
		m.refreshingQuota = true
		go func() {
			t := time.Now().Unix()
			q, at := tuiFetchLiveQuotas(cfg, tr, force, t)
			quotaCh <- quotaMsg{quotas: q, at: at}
		}()
	}
	startStatusRefresh := func() {
		go func() {
			st, serr := tuiFetchStatus()
			statusCh <- statusMsg{st: st, err: serr, now: time.Now().Unix()}
		}()
	}

	startUsageRefresh()
	if len(m.snap.quotas) == 0 || a.Refresh {
		startQuotaRefresh(a.Refresh)
	}

	interval := 2 * time.Second
	if a.Interval != nil && *a.Interval >= 0.25 {
		interval = time.Duration(*a.Interval * float64(time.Second))
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	useColor := !a.NoColor && os.Getenv("NO_COLOR") == ""
	draw := func() {
		w, h := tuiTermSize(os.Stdout)
		frame := m.renderFrame(w, h, useColor)
		// Cursor home + write frame in a single write (no full-screen clear flash).
		_, _ = io.WriteString(os.Stdout, "\x1b[H"+strings.ReplaceAll(frame, "\n", "\r\n"))
	}
	draw()

	tickCount := 0
	for !m.quit {
		select {
		case <-sigCh:
			m.quit = true
		case <-resizeCh:
			draw()
		case ev, ok := <-keyCh:
			if !ok {
				m.quit = true
				break
			}
			requery, refresh, forceQ := m.handleKey(ev)
			if m.quit {
				break
			}
			if requery {
				// Fast in-memory re-query if tracker is already loaded.
				startUsageRefresh()
			}
			if refresh {
				startStatusRefresh()
				startUsageRefresh()
				m.snap.quotas, m.snap.quotaAt = tuiFetchCachedQuotas(cfg, time.Now().Unix())
			}
			if forceQ {
				startQuotaRefresh(true)
			}
			draw()
		case msg := <-usageCh:
			m.refreshingUsage = false
			m.snap.usage = msg.rep
			m.snap.usageBy = msg.by
			m.snap.linked = msg.linked
			m.snap.bedsideDS = msg.bds
			m.snap.bedsideRows = msg.brows
			m.snap.bedsideErr = msg.berr
			m.snap.now = msg.now
			if m.notice == "refreshing..." {
				m.notice = ""
			}
			draw()
		case msg := <-quotaCh:
			m.refreshingQuota = false
			m.snap.quotas = msg.quotas
			m.snap.quotaAt = msg.at
			if m.notice == "refreshing live quotas..." {
				m.notice = ""
			}
			draw()
		case msg := <-statusCh:
			m.snap.status = msg.st
			m.snap.statusErr = msg.err
			m.snap.now = msg.now
			draw()
		case <-ticker.C:
			tickCount++
			startStatusRefresh()
			if tickCount%15 == 0 { // refresh usage logs every ~30s automatically
				startUsageRefresh()
			}
		}
	}
	return nil
}
