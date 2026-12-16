package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ---------------------------------------------------------------- mouse layout & hit-testing

type tuiColSpan struct {
	start int // 1-based inclusive terminal column
	end   int // 1-based inclusive terminal column
}

type tuiRegion struct {
	Kind              string // "list", "detail", "credits", "trend", "bedside", "locks", "host", "help", "overview_host", "overview_quotas", "overview_usage", "overview_active"
	Tab               tuiTab // owning tab (or target tab for overview shortcuts)
	TopRow            int    // 1-based inclusive screen row
	BotRow            int    // 1-based inclusive screen row
	HeaderRow         int    // 1-based screen row of actual top border (0 if scrolled off top)
	StartCol          int    // 1-based inclusive screen col
	EndCol            int    // 1-based inclusive screen col
	ListStartRow      int    // 1-based screen row of first visible item
	ListStartIdx      int    // model index of first visible item
	ListCount         int    // visible selectable item count inside viewport
	ListTotal         int    // total items in the list
	ChartTopRow       int    // 1-based inclusive top row of chart plot
	ChartBotRow       int    // 1-based inclusive bottom row of chart plot
	ChartPlotStartCol int    // 1-based first plot column
	ChartPlotWidth    int    // plot width in columns
	ChartDayCount     int    // number of days in chart series
}

type tuiLayout struct {
	lastWidth         int
	lastHeight        int
	tabRow            int // 1-based screen row of the tab header bar
	tabZones          [tuiTabCount]tuiColSpan
	bodyTopRow        int         // 1-based inclusive top row of body viewport
	bodyBotRow        int         // 1-based inclusive bottom row of body viewport
	viewScroll        int         // current vertical viewport scroll offset (lines)
	viewTotalLines    int         // total virtual lines in current tab/help
	viewBodyH         int         // visible height of body viewport (lines)
	belowTitle        string      // title of first stacked box below viewport bottom
	regions           []tuiRegion // stacked/split interactive regions in screen coords
	listTab           tuiTab
	listStartRow      int // 1-based screen row of the first visible selectable item
	listStartIdx      int // model index of the first visible item (scroll offset)
	listCount         int // number of visible selectable items
	chartTopRow       int // 1-based inclusive top row of 30-day trend plot
	chartBotRow       int // 1-based inclusive bottom row of 30-day trend plot (including date axis)
	chartPlotStartCol int // 1-based first plot column inside chart box
	chartPlotWidth    int // plot width in columns
	chartDayCount     int // number of days in chart series
}

func (l *tuiLayout) addRegion(r tuiRegion) {
	if r.TopRow <= 0 || r.BotRow < r.TopRow {
		return
	}
	if r.StartCol <= 0 {
		r.StartCol = 1
	}
	if r.EndCol <= 0 {
		r.EndCol = max(1, l.lastWidth)
	}
	l.regions = append(l.regions, r)
	if r.ListCount > 0 && r.ListStartRow > 0 && l.listCount == 0 {
		l.listTab = r.Tab
		l.listStartRow = r.ListStartRow
		l.listStartIdx = r.ListStartIdx
		l.listCount = r.ListCount
	}
	if r.ChartDayCount > 0 && r.ChartPlotWidth > 0 && l.chartDayCount == 0 {
		l.chartTopRow = r.ChartTopRow
		l.chartBotRow = r.ChartBotRow
		l.chartPlotStartCol = r.ChartPlotStartCol
		l.chartPlotWidth = r.ChartPlotWidth
		l.chartDayCount = r.ChartDayCount
	}
}

func (l *tuiLayout) hitRegion(col, row int) (tuiRegion, bool) {
	for i := len(l.regions) - 1; i >= 0; i-- {
		r := l.regions[i]
		if row >= r.TopRow && row <= r.BotRow && col >= r.StartCol && col <= r.EndCol {
			return r, true
		}
	}
	return tuiRegion{}, false
}

func (l *tuiLayout) setList(tab tuiTab, startRow, startIdx, count int) {
	l.listTab = tab
	l.listStartRow = startRow
	l.listStartIdx = startIdx
	l.listCount = count
}

func (l *tuiLayout) setChart(topRow, botRow, plotStartCol, plotWidth, dayCount int) {
	l.chartTopRow = topRow
	l.chartBotRow = botRow
	l.chartPlotStartCol = plotStartCol
	l.chartPlotWidth = plotWidth
	l.chartDayCount = dayCount
}

func (l *tuiLayout) chartBounds() (tuiGraphBounds, int, bool) {
	for _, r := range l.regions {
		if r.ChartDayCount <= 0 || r.ChartPlotWidth <= 0 || r.ChartTopRow <= 0 {
			continue
		}
		return tuiGraphBounds{
			topRow:       r.ChartTopRow,
			botRow:       r.ChartBotRow,
			plotStartCol: r.ChartPlotStartCol,
			plotWidth:    r.ChartPlotWidth,
		}, r.ChartDayCount, true
	}
	if l.chartDayCount <= 0 || l.chartPlotWidth <= 0 || l.chartTopRow <= 0 {
		return tuiGraphBounds{}, 0, false
	}
	return tuiGraphBounds{
		topRow:       l.chartTopRow,
		botRow:       l.chartBotRow,
		plotStartCol: l.chartPlotStartCol,
		plotWidth:    l.chartPlotWidth,
	}, l.chartDayCount, true
}

func (l *tuiLayout) hitChartCol(col, row int) (int, int, bool) {
	b, dayCount, ok := l.chartBounds()
	if !ok || !b.contains(col, row) {
		return -1, -1, false
	}
	colOff := col - b.plotStartCol
	return plotColToDayIdx(colOff, b.plotWidth, dayCount), colOff, true
}

func (l *tuiLayout) hitChartDay(col, row int) (int, bool) {
	idx, _, ok := l.hitChartCol(col, row)
	return idx, ok
}

// tuiGraphBounds describes the 1-based inclusive screen-row and plot-column
// hit rectangle for an interactive TUI graph.
type tuiGraphBounds struct {
	topRow       int
	botRow       int
	plotStartCol int
	plotWidth    int
}

func (b tuiGraphBounds) valid() bool {
	return b.topRow > 0 && b.botRow >= b.topRow && b.plotStartCol > 0 && b.plotWidth > 0
}

func (b tuiGraphBounds) contains(col, row int) bool {
	return b.valid() && row >= b.topRow && row <= b.botRow && col >= b.plotStartCol && col < b.plotStartCol+b.plotWidth
}

func (b tuiGraphBounds) clampPlotCol(col int) int {
	if b.plotWidth <= 0 {
		return 0
	}
	c := col - b.plotStartCol
	if c < 0 {
		return 0
	}
	if c >= b.plotWidth {
		return b.plotWidth - 1
	}
	return c
}

// tuiIsPureMouseMotion reports whether ev is an SGR/X10 pointer motion event
// (hover or drag, bit 5 = 32) and not a release or scroll wheel event.
func tuiIsPureMouseMotion(ev tuiKeyEvent) bool {
	return ev.kind == keyMouse && !ev.mouseRelease && (ev.mouseBtn&32) != 0 && (ev.mouseBtn&64) == 0
}

// tuiMouseWheelDir decodes an SGR mouse wheel button code (bit 6 = 64, with or
// without shift/alt/ctrl modifiers). Returns (-1, true) for wheel up, (+1, true)
// for wheel down, (0, true) for horizontal wheel (66/67, no-op), or (0, false)
// when btn is not a wheel event.
func tuiMouseWheelDir(btn int) (int, bool) {
	if btn&64 == 0 {
		return 0, false
	}
	switch btn & 3 {
	case 0:
		return -1, true
	case 1:
		return 1, true
	default:
		// Horizontal wheel (66/67) must never trigger tab switching.
		return 0, true
	}
}

// tuiGraphMouseState manages consistent hover, left-drag, edge-slam clamping,
// lost-release recovery, and click-to-toggle-pin behavior across all three
// interactive TUI graphs (SessionView, JobView, and 2:Usage 30-day trend).
type tuiGraphMouseState struct {
	dragging      bool
	dragStartCol  int
	dragStartRow  int
	dragMoved     bool
	preDragPinned bool
	preDragCol    int
	preDragDayIdx int
}

func (s *tuiGraphMouseState) reset() {
	s.dragging = false
	s.dragMoved = false
}

func (s *tuiGraphMouseState) handleMouse(ev tuiKeyEvent, b tuiGraphBounds, scrubCol *int, pinned *bool) bool {
	return s.handle(ev, b, 0, scrubCol, nil, pinned)
}

func (s *tuiGraphMouseState) handleTrendMouse(ev tuiKeyEvent, b tuiGraphBounds, dayCount int, dayIdx, hoverCol *int, pinned *bool) bool {
	return s.handle(ev, b, dayCount, hoverCol, dayIdx, pinned)
}

func (s *tuiGraphMouseState) handle(ev tuiKeyEvent, b tuiGraphBounds, dayCount int, scrubCol, dayIdx *int, pinned *bool) bool {
	if ev.kind != keyMouse {
		return false
	}
	if _, isWheel := tuiMouseWheelDir(ev.mouseBtn); isWheel {
		return false
	}
	setCol := func(c int) {
		*scrubCol = c
		if dayIdx != nil && dayCount > 0 {
			*dayIdx = plotColToDayIdx(c, b.plotWidth, dayCount)
		}
	}
	clearCol := func() {
		*scrubCol = -1
		if dayIdx != nil {
			*dayIdx = -1
		}
	}
	if !b.valid() {
		if ev.mouseRelease || tuiIsPureMouseMotion(ev) {
			s.reset()
			return false
		}
		if (ev.mouseBtn&3) == 0 && (ev.mouseBtn&32) == 0 {
			s.reset()
			if *pinned {
				*pinned = false
				clearCol()
			}
		}
		return false
	}

	if ev.mouseRelease {
		if !s.dragging {
			return false
		}
		wasMoved := s.dragMoved || ev.mouseCol != s.dragStartCol || ev.mouseRow != s.dragStartRow
		s.dragging = false
		s.dragMoved = false
		if wasMoved {
			// Finished a drag: never trap the crosshair in pinned state.
			*pinned = false
			if b.contains(ev.mouseCol, ev.mouseRow) {
				setCol(b.clampPlotCol(ev.mouseCol))
			} else {
				clearCol()
			}
			return true
		}
		// Clean single click without drag: toggle pin at clicked column.
		col := b.clampPlotCol(ev.mouseCol)
		samePinned := s.preDragPinned && (s.preDragCol == col ||
			(s.preDragCol < 0 && dayIdx != nil && dayCount > 0 && s.preDragDayIdx == plotColToDayIdx(col, b.plotWidth, dayCount)))
		if samePinned {
			*pinned = false
			clearCol()
		} else {
			*pinned = true
			setCol(col)
		}
		return true
	}

	if tuiIsPureMouseMotion(ev) {
		switch ev.mouseBtn & 3 {
		case 0: // Left-button drag motion (e.g. btn=32)
			if s.dragging {
				// Any active left-drag motion marks this gesture as a drag (even if
				// motion coalescing collapsed an out-and-back sweep to the start cell).
				s.dragMoved = true
				*pinned = false
				setCol(b.clampPlotCol(ev.mouseCol))
				return true
			}
			// Not an active drag from this graph (e.g. drag entered from outside or synthetic btn=32 hover).
			if !*pinned {
				if b.contains(ev.mouseCol, ev.mouseRow) {
					setCol(ev.mouseCol - b.plotStartCol)
				} else if *scrubCol >= 0 || (dayIdx != nil && *dayIdx >= 0) {
					clearCol()
				}
			}
			return true
		case 3: // Normal hover motion with no button held (e.g. btn=35)
			if s.dragging {
				// Terminal lost the button-release event (e.g. slammed past window edge):
				// recover immediately so the crosshair never stays stuck!
				s.dragging = false
				s.dragMoved = false
				*pinned = false
			}
			if !*pinned {
				if b.contains(ev.mouseCol, ev.mouseRow) {
					setCol(ev.mouseCol - b.plotStartCol)
				} else if *scrubCol >= 0 || (dayIdx != nil && *dayIdx >= 0) {
					clearCol()
				}
			}
			return true
		default: // Middle/right drag motion
			if s.dragging {
				s.dragging = false
				s.dragMoved = false
			}
			return true
		}
	}

	// Left button press (btn=0, with or without modifier bits).
	if (ev.mouseBtn&3) == 0 && (ev.mouseBtn&32) == 0 {
		if b.contains(ev.mouseCol, ev.mouseRow) {
			s.dragging = true
			s.dragStartCol = ev.mouseCol
			s.dragStartRow = ev.mouseRow
			s.dragMoved = false
			s.preDragPinned = *pinned
			s.preDragCol = *scrubCol
			if dayIdx != nil {
				s.preDragDayIdx = *dayIdx
			} else {
				s.preDragDayIdx = -1
			}
			setCol(ev.mouseCol - b.plotStartCol)
			return true
		}
		// Left click outside the graph unpins cleanly without requiring Esc/right-click.
		s.reset()
		if *pinned {
			*pinned = false
			clearCol()
		}
		return false
	}

	return false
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
	for _, r := range l.regions {
		if r.Tab == tab && r.ListCount > 0 && r.ListStartRow > 0 {
			if row >= r.ListStartRow && row < r.ListStartRow+r.ListCount {
				return r.ListStartIdx + (row - r.ListStartRow), true
			}
		}
	}
	if l.listTab != tab || l.listCount <= 0 || l.listStartRow <= 0 {
		return 0, false
	}
	if row < l.listStartRow || row >= l.listStartRow+l.listCount {
		return 0, false
	}
	return l.listStartIdx + (row - l.listStartRow), true
}

// parseSGRMouse decodes an SGR mouse report starting at s[i] == 0x1b:
//
//	\x1b[<btn;col;rowM  (press / wheel)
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

// ---------------------------------------------------------------- privacy redaction (--privacy 1|2, p key)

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
	level       int
	maps        map[string]map[string]string
	hostAliases map[string]string
	hostKeys    []string
	hostDirty   bool
}

func newTuiPrivacyRedactor(level int) *tuiPrivacyRedactor {
	return &tuiPrivacyRedactor{
		level:       level,
		maps:        make(map[string]map[string]string),
		hostAliases: make(map[string]string),
	}
}

func (r *tuiPrivacyRedactor) rememberHost(raw, alias string) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 2 || raw == alias || raw == "-" || raw == "unknown" || raw == "local" {
		return
	}
	if _, ok := r.hostAliases[raw]; !ok {
		r.hostAliases[raw] = alias
		r.hostDirty = true
	}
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
	v := fmt.Sprintf("%s-%d", kind, len(m)+1)
	m[raw] = v
	return v
}

var (
	reEmail     = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reHomePath  = regexp.MustCompile(`(/(?:Users|home)/[^\s,;:'"()]+|[A-Za-z]:\\Users\\[^\s,;:'"()]+)`)
	rePrivHost  = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9._\-]*\.(?:ts\.net|localdomain|local|lan|internal|corp|home\.arpa)\b`)
	reDollarAmt = regexp.MustCompile(`[$€£¥₹]\s?[0-9][0-9,]*(?:\.[0-9]+)?[kKmMbB]?`)
	reAICAmt    = regexp.MustCompile(`\b[0-9][0-9,]*(?:\.[0-9]+)?\s+AIC\b`)
)

func (r *tuiPrivacyRedactor) scrubText(s string) string {
	if s == "" || r.level <= 0 {
		return s
	}
	out := reEmail.ReplaceAllStringFunc(s, func(m string) string {
		return r.alias("user", m) + "@example"
	})
	out = reHomePath.ReplaceAllStringFunc(out, func(m string) string {
		return "~/" + r.alias("path", m)
	})
	out = rePrivHost.ReplaceAllStringFunc(out, func(m string) string {
		return r.host(m)
	})
	if len(r.hostAliases) > 0 {
		if r.hostDirty {
			r.hostKeys = make([]string, 0, len(r.hostAliases))
			for k := range r.hostAliases {
				r.hostKeys = append(r.hostKeys, k)
			}
			sort.Slice(r.hostKeys, func(i, j int) bool {
				if len(r.hostKeys[i]) != len(r.hostKeys[j]) {
					return len(r.hostKeys[i]) > len(r.hostKeys[j])
				}
				return r.hostKeys[i] < r.hostKeys[j]
			})
			r.hostDirty = false
		}
		for _, k := range r.hostKeys {
			if strings.Contains(out, k) {
				out = strings.ReplaceAll(out, k, r.hostAliases[k])
			}
		}
	}
	return out
}

// queueReason redacts the coordinator's free-text reason for a wait, which
// names other holders, locks, projects and lease IDs. Holders must have been
// redacted before, so that their aliases are known.
func (r *tuiPrivacyRedactor) queueReason(s string) string {
	type known struct{ raw, alias string }
	var names []known
	for _, kind := range []string{"agent", "lock", "repo", "job"} {
		for raw, alias := range r.maps[kind] {
			names = append(names, known{raw, alias})
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if len(names[i].raw) != len(names[j].raw) {
			return len(names[i].raw) > len(names[j].raw)
		}
		return names[i].raw < names[j].raw
	})
	partOfName := func(c byte) bool {
		return c == '_' || c == '-' || c >= utf8.RuneSelf || (c|0x20 >= 'a' && c|0x20 <= 'z') || (c >= '0' && c <= '9')
	}
	var b strings.Builder
next:
	for i := 0; i < len(s); {
		if i == 0 || !partOfName(s[i-1]) {
			for _, n := range names {
				if end := i + len(n.raw); strings.HasPrefix(s[i:], n.raw) && (end == len(s) || !partOfName(s[end])) {
					b.WriteString(n.alias)
					i = end
					continue next
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	out := r.scrubText(b.String())
	if r.level >= 2 {
		out = redactLeaseIDTokens(out, r)
	}
	return out
}

func (r *tuiPrivacyRedactor) host(h string) string {
	h = strings.TrimSpace(h)
	if h == "" {
		return ""
	}
	hostPart := stripSSHUser(h)
	key := h
	var short string
	if isIPLiteral(hostPart) {
		key = hostPart
	} else {
		short = shortFleetHost(hostPart)
		if short != "" {
			key = short
		}
	}
	a := r.alias("host", key)
	r.rememberHost(h, a)
	if short != "" && short != h {
		r.rememberHost(short, a)
	}
	if hostPart != "" && hostPart != h {
		r.rememberHost(hostPart, a)
	}
	return a
}

func (r *tuiPrivacyRedactor) repo(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "-" || name == "unknown" {
		return name
	}
	return r.alias("repo", name)
}

func (r *tuiPrivacyRedactor) prKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if idx := strings.LastIndex(key, "#"); idx > 0 {
		return r.repo(key[:idx]) + "#" + r.alias("pr", key)[3:]
	}
	return r.alias("pr", key)
}

func (r *tuiPrivacyRedactor) account(name, provider string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "-" || name == "default" || strings.EqualFold(name, provider) {
		return name
	}
	if strings.Contains(name, "@") {
		return r.alias("user", name) + "@example"
	}
	return r.alias("acct", name)
}

func (r *tuiPrivacyRedactor) source(src string) string {
	src = strings.TrimSpace(src)
	if idx := strings.Index(src, "@"); idx >= 0 {
		return src[:idx+1] + r.host(src[idx+1:])
	}
	return r.scrubText(src)
}

func (r *tuiPrivacyRedactor) org(o string) string {
	o = strings.TrimSpace(o)
	if o == "" || o == "-" {
		return o
	}
	return r.alias("org", o)
}

func (r *tuiPrivacyRedactor) agentName(a string) string {
	a = strings.TrimSpace(a)
	if a == "" || a == "-" {
		return a
	}
	// Preserve known coding-agent tool kinds (claude, codex, agy, ...).
	low := strings.ToLower(a)
	for _, k := range AgentKinds {
		if low == k {
			return a
		}
	}
	return r.alias("agent", a)
}

func (r *tuiPrivacyRedactor) redactJob(j TuiJobSummary) TuiJobSummary {
	if r.level <= 0 {
		return j
	}
	if j.Host != "" {
		j.Host = r.host(j.Host)
	}
	j.Repo = r.repo(j.Repo)
	j.Agent = r.agentName(j.Agent)
	if j.Label != "" {
		j.Label = r.alias("job", j.Label)
	}
	if j.Unit != "" {
		j.Unit = r.alias("unit", j.Unit)
	}
	if r.level >= 2 {
		if j.ID != "" {
			j.ID = strings.ToUpper(r.alias("j", j.ID))
		}
		j.CostUSD = 0
		j.PowerCostUSD = 0
	}
	return j
}

// tuiRedactSnapshot returns a redacted shallow/display copy of snap at the
// requested privacy level (1 = names/hosts/repos/emails, 2 = also costs/IDs).
// The live snapshot stored on tuiModel is never mutated.
func tuiRedactSnapshot(snap tuiSnapshot, level int, usageBy string) (tuiSnapshot, *tuiPrivacyRedactor) {
	return tuiRedactSnapshotWithPeers(snap, level, usageBy, nil)
}

func tuiRedactSnapshotWithPeers(snap tuiSnapshot, level int, usageBy string, extraPeers []string) (tuiSnapshot, *tuiPrivacyRedactor) {
	if level <= 0 {
		return snap, nil
	}
	r := newTuiPrivacyRedactor(level)
	out := snap
	// Pre-register local host and fleet peer hostnames so scrubText catches
	// short and full hostnames inside all error messages.
	out.host = r.host(snap.host)
	for _, peer := range extraPeers {
		if p := strings.TrimSpace(peer); p != "" && !isLocalFleetTarget(p) {
			r.host(p)
		}
	}
	if snap.fleet != nil {
		for _, h := range snap.fleet.Hosts {
			if strings.TrimSpace(h.Host) != "" {
				r.host(h.Host)
			}
		}
	}
	out.statusErr = r.scrubText(snap.statusErr)
	out.usageErr = r.scrubText(snap.usageErr)
	out.linkedErr = r.scrubText(snap.linkedErr)
	out.jobsErr = r.scrubText(snap.jobsErr)
	out.bedsideErr = r.scrubText(snap.bedsideErr)
	out.quotaErr = r.scrubText(snap.quotaErr)
	out.orgCreditsErr = r.scrubText(snap.orgCreditsErr)
	out.storageErr = r.scrubText(snap.storageErr)
	out.fleetErr = r.scrubText(snap.fleetErr)
	out.inboxErr = r.scrubText(snap.inboxErr)
	out.alertsErr = r.scrubText(snap.alertsErr)

	// 1. Coordinator status (leases, queue, locks).
	if snap.status != nil {
		st := make(map[string]any, len(snap.status))
		for k, v := range snap.status {
			st[k] = v
		}
		if leases := tuiMapSlice(snap.status, "leases"); len(leases) > 0 {
			cp := make([]any, len(leases))
			for i, l := range leases {
				m := make(map[string]any, len(l))
				for k, v := range l {
					m[k] = v
				}
				if s := str(m["host"]); s != "" {
					m["host"] = r.host(s)
				}
				if s := str(m["agent"]); s != "" {
					m["agent"] = r.agentName(s)
				}
				if s := str(m["project"]); s != "" {
					m["project"] = r.repo(s)
				}
				if s := str(m["label"]); s != "" {
					m["label"] = r.alias("job", s)
				}
				if level >= 2 {
					if s := str(m["id"]); s != "" {
						m["id"] = strings.ToUpper(r.alias("j", s))
					}
					delete(m, "cost_usd")
					delete(m, "power_cost_usd")
				}
				cp[i] = m
			}
			st["leases"] = cp
		}
		if rawLocks, ok := snap.status["locks"].(map[string]any); ok && len(rawLocks) > 0 {
			lcp := make(map[string]any, len(rawLocks))
			for name, v := range rawLocks {
				if lm, ok := v.(map[string]any); ok {
					m := make(map[string]any, len(lm))
					for k, lv := range lm {
						m[k] = lv
					}
					if s := str(m["host"]); s != "" {
						m["host"] = r.host(s)
					}
					if s := str(m["agent"]); s != "" {
						m["agent"] = r.agentName(s)
					}
					if s := str(m["reason"]); s != "" {
						m["reason"] = r.alias("reason", s)
					}
					lcp[name] = m
				} else {
					lcp[name] = v
				}
			}
			st["locks"] = lcp
		}
		if queue := tuiMapSlice(snap.status, "queue"); len(queue) > 0 {
			cp := make([]any, len(queue))
			for i, q := range queue {
				m := make(map[string]any, len(q))
				for k, v := range q {
					m[k] = v
				}
				if s := str(m["host"]); s != "" {
					m["host"] = r.host(s)
				}
				if s := str(m["agent"]); s != "" {
					m["agent"] = r.agentName(s)
				}
				if s := str(m["project"]); s != "" {
					m["project"] = r.repo(s)
				}
				if s := str(m["label"]); s != "" {
					m["label"] = r.alias("job", s)
				}
				if s := str(m["reason"]); s != "" {
					m["reason"] = r.queueReason(s)
				}
				if level >= 2 {
					if s := str(m["id"]); s != "" {
						m["id"] = strings.ToUpper(r.alias("j", s))
					}
					delete(m, "cost_usd")
					delete(m, "power_cost_usd")
				}
				cp[i] = m
			}
			st["queue"] = cp
		}
		if rawAlerts, hasAlerts := snap.status["alerts"]; hasAlerts && rawAlerts != nil {
			switch als := rawAlerts.(type) {
			case []*Alert:
				if len(als) > 0 {
					cp := make([]*Alert, len(als))
					for i, a := range als {
						if a == nil {
							continue
						}
						red := redactAlertItem(TuiAlertItem{
							Kind:    a.Kind,
							Subject: a.Subject,
							Detail:  a.Detail,
							Agent:   a.Agent,
							Lease:   a.Lease,
						}, r, level)
						ac := *a
						ac.Agent = red.Agent
						ac.Subject = red.Subject
						ac.Lease = red.Lease
						ac.Detail = red.Detail
						cp[i] = &ac
					}
					st["alerts"] = cp
				}
			case []any:
				if len(als) > 0 {
					cp := make([]any, len(als))
					for i, entry := range als {
						if am, ok := entry.(map[string]any); ok {
							m := make(map[string]any, len(am))
							for k, v := range am {
								m[k] = v
							}
							red := redactAlertItem(TuiAlertItem{
								Host:    str(m["host"]),
								Kind:    str(m["kind"]),
								Subject: str(m["subject"]),
								Detail:  str(m["detail"]),
								Agent:   str(m["agent"]),
								Lease:   str(m["lease"]),
							}, r, level)
							if str(m["host"]) != "" {
								m["host"] = red.Host
							}
							if str(m["agent"]) != "" {
								m["agent"] = red.Agent
							}
							if str(m["subject"]) != "" {
								m["subject"] = red.Subject
							}
							if str(m["lease"]) != "" {
								m["lease"] = red.Lease
							}
							if str(m["detail"]) != "" {
								m["detail"] = red.Detail
							}
							cp[i] = m
						} else {
							cp[i] = entry
						}
					}
					st["alerts"] = cp
				}
			}
		}
		if level >= 2 {
			if bm, ok := st["bedside"].(map[string]any); ok {
				bcp := make(map[string]any, len(bm))
				for k, v := range bm {
					if k == "price_per_kwh" {
						continue
					}
					bcp[k] = v
				}
				st["bedside"] = bcp
			}
		}
		out.status = st
	}

	// 2. Usage rows & live sessions.
	if len(snap.usage.Rows) > 0 {
		rows := make([]UsageRow, len(snap.usage.Rows))
		copy(rows, snap.usage.Rows)
		rowBy := firstNonEmpty(snap.usage.By, usageBy)
		for i := range rows {
			if rowBy == "repo" || usageBy == "repo" {
				rows[i].Key = r.repo(rows[i].Key)
			} else if rowBy == "host" || usageBy == "host" {
				rows[i].Key = r.host(rows[i].Key)
			}
			if len(rows[i].Hosts) > 0 {
				hs := make([]string, len(rows[i].Hosts))
				for j, h := range rows[i].Hosts {
					hs[j] = r.host(h)
				}
				rows[i].Hosts = hs
			}
		}
		out.usage.Rows = rows
	}
	if len(out.usage.Totals.Hosts) > 0 {
		hs := make([]string, len(out.usage.Totals.Hosts))
		for j, h := range out.usage.Totals.Hosts {
			hs[j] = r.host(h)
		}
		out.usage.Totals.Hosts = hs
	}
	if len(snap.usage.Live) > 0 {
		live := make([]LiveAgentSession, len(snap.usage.Live))
		for i, s := range snap.usage.Live {
			s.Repo = r.repo(s.Repo)
			s.Branch = r.alias("branch", s.Branch)
			if s.Title != "" {
				s.Title = "(redacted)"
			}
			if s.Session != "" {
				s.Session = r.alias("sess", s.Session)
			}
			live[i] = s
		}
		out.usage.Live = live
	}

	// 3. Linked sessions & PRs.
	if len(snap.linked.Sessions) > 0 {
		sess := make([]LinkedSession, len(snap.linked.Sessions))
		for i, s := range snap.linked.Sessions {
			if s.Host != "" {
				s.Host = r.host(s.Host)
			}
			s.Session = r.alias("sess", s.Session)
			s.Repo = r.repo(s.Repo)
			if s.Cwd != "" {
				s.Cwd = "~/" + r.alias("path", s.Cwd)
			}
			if s.Branch != "" {
				s.Branch = r.alias("branch", s.Branch)
			}
			if s.Title != "" {
				s.Title = "(redacted)"
			}
			if len(s.LinkedPRs) > 0 {
				prs := make([]string, len(s.LinkedPRs))
				for j, pr := range s.LinkedPRs {
					prs[j] = r.prKey(pr)
				}
				s.LinkedPRs = prs
			}
			if len(s.Subagents) > 0 {
				subs := make([]LinkedSubagent, len(s.Subagents))
				for j, sub := range s.Subagents {
					sub.Session = r.alias("sub", sub.Session)
					if sub.Cwd != "" {
						sub.Cwd = "~/" + r.alias("path", sub.Cwd)
					}
					if sub.Repo != "" {
						sub.Repo = r.repo(sub.Repo)
					}
					subs[j] = sub
				}
				s.Subagents = subs
			}
			if len(s.CoordJobs) > 0 {
				jobs := make([]LinkedCoordJob, len(s.CoordJobs))
				for j, jb := range s.CoordJobs {
					if jb.Host != "" {
						jb.Host = r.host(jb.Host)
					}
					jb.Agent = r.agentName(jb.Agent)
					jb.Repo = r.repo(jb.Repo)
					jb.Label = r.alias("job", jb.Label)
					if level >= 2 {
						if jb.ID != "" {
							jb.ID = strings.ToUpper(r.alias("j", jb.ID))
						}
						jb.PowerCostUSD = 0
					}
					jobs[j] = jb
				}
				s.CoordJobs = jobs
			}
			if level >= 2 {
				s.CoordPowerCost = 0
			}
			sess[i] = s
		}
		out.linked.Sessions = sess
	}
	if len(snap.linked.PRs) > 0 {
		prs := make([]LinkedPR, len(snap.linked.PRs))
		for i, p := range snap.linked.PRs {
			p.Key = r.prKey(p.Key)
			p.Project = r.repo(p.Project)
			if p.Title != "" {
				p.Title = "(redacted)"
			}
			if len(p.Agents) > 0 {
				agents := make([]string, len(p.Agents))
				for j, a := range p.Agents {
					agents[j] = r.agentName(a)
				}
				p.Agents = agents
			}
			if level >= 2 {
				p.CoordPowerCost = 0
			}
			prs[i] = p
		}
		out.linked.PRs = prs
	}

	// 4. Quotas.
	if len(snap.quotas) > 0 {
		qs := make([]AccountQuota, len(snap.quotas))
		for i, q := range snap.quotas {
			if q.Host != "" {
				q.Host = r.host(q.Host)
			}
			q.Name = r.account(q.Name, q.Provider)
			q.Account = r.account(q.Account, q.Provider)
			q.Source = r.source(q.Source)
			q.Note = r.scrubText(q.Note)
			q.Error = r.scrubText(q.Error)
			if q.Payable != nil {
				cp := *q.Payable
				cp.Summary = r.scrubText(cp.Summary)
				q.Payable = &cp
			}
			qs[i] = q
		}
		out.quotas = qs
	}

	// 5. Org credits.
	if snap.orgCredits != nil {
		cp := *snap.orgCredits
		if len(cp.Warnings) > 0 {
			ws := make([]string, len(cp.Warnings))
			for i, w := range cp.Warnings {
				ws[i] = r.scrubText(w)
			}
			cp.Warnings = ws
		}
		if len(cp.Accounts) > 0 {
			accts := make([]OrgCreditAccount, len(cp.Accounts))
			for i, a := range cp.Accounts {
				if a.Host != "" {
					a.Host = r.host(a.Host)
				}
				a.Name = r.account(a.Name, a.Provider)
				a.Account = r.account(a.Account, a.Provider)
				a.Org = r.org(a.Org)
				a.Plan = r.scrubText(a.Plan)
				a.Source = r.source(a.Source)
				a.Note = r.scrubText(a.Note)
				a.Error = r.scrubText(a.Error)
				accts[i] = a
			}
			cp.Accounts = accts
		}
		out.orgCredits = &cp
	}

	// 6. Provider analytics (top projects — both aggregate allAnalytics and per-provider).
	out.allAnalytics = redactProviderAnalytics(snap.allAnalytics, r)
	if len(snap.provAnalytics) > 0 {
		pm := make(map[string]ProviderAnalyticsSummary, len(snap.provAnalytics))
		for k, pa := range snap.provAnalytics {
			pm[k] = redactProviderAnalytics(pa, r)
		}
		out.provAnalytics = pm
	}

	// 6b. Storage paths.
	if snap.storage != nil {
		scp := *snap.storage
		if len(scp.Entries) > 0 {
			entries := make([]AgentStorageEntry, len(scp.Entries))
			for i, e := range scp.Entries {
				if len(e.Paths) > 0 {
					paths := make([]string, len(e.Paths))
					for j, p := range e.Paths {
						if strings.TrimSpace(p) != "" {
							paths[j] = "~/" + r.alias("path", p)
						}
					}
					e.Paths = paths
				}
				entries[i] = e
			}
			scp.Entries = entries
		}
		out.storage = &scp
	}

	// 7. Fleet snapshot (hosts, live sessions, leases, queue, locks, jobs, quotas, credits, linked).
	if snap.fleet != nil {
		fcp := *snap.fleet
		if len(fcp.Hosts) > 0 {
			hosts := make([]FleetHostSummary, len(fcp.Hosts))
			for i, h := range fcp.Hosts {
				h.Host = r.host(h.Host)
				h.Error = r.scrubText(h.Error)
				h.InboxErr = r.scrubText(h.InboxErr)
				h.AlertsErr = r.scrubText(h.AlertsErr)
				hosts[i] = h
			}
			fcp.Hosts = hosts
		}
		if len(fcp.Live) > 0 {
			flive := make([]FleetLiveSession, len(fcp.Live))
			for i, s := range fcp.Live {
				s.Host = r.host(s.Host)
				s.Repo = r.repo(s.Repo)
				s.Branch = r.alias("branch", s.Branch)
				if s.Title != "" {
					s.Title = "(redacted)"
				}
				if s.Session != "" {
					s.Session = r.alias("sess", s.Session)
				}
				flive[i] = s
			}
			fcp.Live = flive
		}
		redactMapList := func(src []map[string]any, isLock bool) []map[string]any {
			if len(src) == 0 {
				return nil
			}
			dst := make([]map[string]any, len(src))
			for i, item := range src {
				m := make(map[string]any, len(item))
				for k, v := range item {
					m[k] = v
				}
				if s := str(m["host"]); s != "" {
					m["host"] = r.host(s)
				}
				if s := str(m["agent"]); s != "" {
					m["agent"] = r.agentName(s)
				}
				if isLock {
					if s := str(m["reason"]); s != "" {
						m["reason"] = r.alias("reason", s)
					}
				} else {
					if s := str(m["project"]); s != "" {
						m["project"] = r.repo(s)
					}
					if s := str(m["label"]); s != "" {
						m["label"] = r.alias("job", s)
					}
					if s := str(m["reason"]); s != "" {
						m["reason"] = r.queueReason(s)
					}
					if level >= 2 {
						if s := str(m["id"]); s != "" {
							m["id"] = strings.ToUpper(r.alias("j", s))
						}
						delete(m, "cost_usd")
						delete(m, "power_cost_usd")
					}
				}
				dst[i] = m
			}
			return dst
		}
		fcp.Leases = redactMapList(fcp.Leases, false)
		fcp.Locks = redactMapList(fcp.Locks, true)
		fcp.Queue = redactMapList(fcp.Queue, false) // last: reasons name the holders
		if len(fcp.RecentJobs) > 0 {
			fjobs := make([]TuiJobSummary, len(fcp.RecentJobs))
			for i, j := range fcp.RecentJobs {
				fjobs[i] = r.redactJob(j)
			}
			fcp.RecentJobs = fjobs
		}
		if len(fcp.Quotas) > 0 {
			fqs := make([]AccountQuota, len(fcp.Quotas))
			for i, q := range fcp.Quotas {
				if q.Host != "" {
					q.Host = r.host(q.Host)
				}
				q.Name = r.account(q.Name, q.Provider)
				q.Account = r.account(q.Account, q.Provider)
				q.Source = r.source(q.Source)
				q.Note = r.scrubText(q.Note)
				q.Error = r.scrubText(q.Error)
				fqs[i] = q
			}
			fcp.Quotas = fqs
		}
		if fcp.OrgCredits != nil {
			ocp := *fcp.OrgCredits
			if len(ocp.Warnings) > 0 {
				ws := make([]string, len(ocp.Warnings))
				for i, w := range ocp.Warnings {
					ws[i] = r.scrubText(w)
				}
				ocp.Warnings = ws
			}
			if len(ocp.Accounts) > 0 {
				accts := make([]OrgCreditAccount, len(ocp.Accounts))
				for i, a := range ocp.Accounts {
					if a.Host != "" {
						a.Host = r.host(a.Host)
					}
					a.Name = r.account(a.Name, a.Provider)
					a.Account = r.account(a.Account, a.Provider)
					a.Org = r.org(a.Org)
					a.Plan = r.scrubText(a.Plan)
					a.Source = r.source(a.Source)
					a.Note = r.scrubText(a.Note)
					a.Error = r.scrubText(a.Error)
					accts[i] = a
				}
				ocp.Accounts = accts
			}
			fcp.OrgCredits = &ocp
		}
		if len(fcp.Linked.Sessions) > 0 {
			fsess := make([]LinkedSession, len(fcp.Linked.Sessions))
			for i, s := range fcp.Linked.Sessions {
				fsess[i] = RedactLinkedSession(s, r)
			}
			fcp.Linked.Sessions = fsess
		}
		if len(fcp.Linked.PRs) > 0 {
			fprs := make([]LinkedPR, len(fcp.Linked.PRs))
			for i, p := range fcp.Linked.PRs {
				p.Key = r.prKey(p.Key)
				p.Project = r.repo(p.Project)
				if p.Title != "" {
					p.Title = "(redacted)"
				}
				if level >= 2 {
					p.CoordPowerCost = 0
				}
				fprs[i] = p
			}
			fcp.Linked.PRs = fprs
		}
		if fcp.JobsPower != nil && level >= 2 {
			jp := cloneTuiPowerTotals(fcp.JobsPower)
			jp.ByCurrency = nil
			jp.LocalUnpricedWh = 0
			fcp.JobsPower = jp
		}
		if len(fcp.InboxMessages) > 0 {
			fmsgs := make([]TuiInboxMessage, len(fcp.InboxMessages))
			for i, msg := range fcp.InboxMessages {
				fmsgs[i] = redactInboxMessage(msg, r, level)
			}
			fcp.InboxMessages = fmsgs
		}
		if len(fcp.Alerts) > 0 {
			fals := make([]TuiAlertItem, len(fcp.Alerts))
			for i, al := range fcp.Alerts {
				fals[i] = redactAlertItem(al, r, level)
			}
			fcp.Alerts = fals
		}
		fcp.InboxErr = r.scrubText(fcp.InboxErr)
		fcp.AlertsErr = r.scrubText(fcp.AlertsErr)
		out.fleet = &fcp
	}

	// 8. Recent jobs & window power totals.
	if len(snap.recentJobs) > 0 {
		jobs := make([]TuiJobSummary, len(snap.recentJobs))
		for i, j := range snap.recentJobs {
			jobs[i] = r.redactJob(j)
		}
		out.recentJobs = jobs
	}
	if snap.jobsPower != nil && level >= 2 {
		jp := cloneTuiPowerTotals(snap.jobsPower)
		jp.ByCurrency = nil
		jp.LocalUnpricedWh = 0
		out.jobsPower = jp
	}

	// 9. Inbox messages & alerts.
	if len(snap.inboxMessages) > 0 {
		msgs := make([]TuiInboxMessage, len(snap.inboxMessages))
		for i, msg := range snap.inboxMessages {
			msgs[i] = redactInboxMessage(msg, r, level)
		}
		out.inboxMessages = msgs
	}
	if len(snap.alerts) > 0 {
		als := make([]TuiAlertItem, len(snap.alerts))
		for i, al := range snap.alerts {
			als[i] = redactAlertItem(al, r, level)
		}
		out.alerts = als
	}

	return out, r
}

func redactProviderAnalytics(pa ProviderAnalyticsSummary, r *tuiPrivacyRedactor) ProviderAnalyticsSummary {
	if len(pa.TopProjects) > 0 {
		projs := make([]ProjectUsageRow, len(pa.TopProjects))
		for i, p := range pa.TopProjects {
			p.Repo = r.repo(p.Repo)
			projs[i] = p
		}
		pa.TopProjects = projs
	}
	return pa
}

// tuiMaskMoneyCompact masks currency amounts ($123.45 -> $***, $0.0018 -> $***,
// €0.0018 -> €***) and AI credits (848,520 AIC -> *** AIC) without table-column
// space padding, for use on free-form detail lines before line wrapping so
// wrapped amounts never split a number from its unit.
func tuiMaskMoneyCompact(line string) string {
	if strings.ContainsAny(line, "$€£¥₹") {
		line = reDollarAmt.ReplaceAllStringFunc(line, func(m string) string {
			sym, _ := utf8.DecodeRuneInString(m)
			return string(sym) + "***"
		})
	}
	if strings.Contains(line, "AIC") {
		line = reAICAmt.ReplaceAllString(line, "*** AIC")
	}
	return line
}

// tuiMaskMoneyLine masks currency amounts ($123.45 -> $***, $0.0018 ->    $***,
// €0.0018 ->    €***) and AI credits (848,520 AIC -> *** AIC) in rendered text
// at privacy level 2 while preserving exact visible width so box borders and
// table columns never shift.
func tuiMaskMoneyLine(line string) string {
	if strings.ContainsAny(line, "$€£¥₹") {
		line = reDollarAmt.ReplaceAllStringFunc(line, func(m string) string {
			sym, _ := utf8.DecodeRuneInString(m)
			symStr := string(sym)
			n := utf8.RuneCountInString(m)
			switch {
			case n <= 1:
				return symStr
			case n == 2:
				return symStr + "*"
			case n == 3:
				return symStr + "**"
			case n == 4:
				return symStr + "***"
			default:
				return strings.Repeat(" ", n-4) + symStr + "***"
			}
		})
	}
	if strings.Contains(line, "AIC") {
		line = reAICAmt.ReplaceAllStringFunc(line, func(m string) string {
			n := len(m)
			if n <= 7 {
				stars := max(1, n-4)
				return strings.Repeat("*", stars) + " AIC"
			}
			return strings.Repeat(" ", n-7) + "*** AIC"
		})
	}
	return line
}
