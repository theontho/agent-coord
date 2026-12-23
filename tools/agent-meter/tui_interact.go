package meter

import (
	"fmt"
	"maps"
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
// names other holders, locks, projects and lease IDs.
func (r *tuiPrivacyRedactor) queueReason(s string) string {
	s = r.scrubText(r.knownNames(s))
	if r.level >= 2 {
		s = redactLeaseIDTokens(s, r)
	}
	return s
}

// knownNames replaces the agents, locks, projects and labels redacted so far
// wherever they stand as a whole word in s.
func (r *tuiPrivacyRedactor) knownNames(s string) string {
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
	return b.String()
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

// redactEach returns a copy of in with f applied to each element, or in itself
// when it is empty.
func redactEach[T any](in []T, f func(T) T) []T {
	if len(in) == 0 {
		return in
	}
	out := make([]T, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}

func (r *tuiPrivacyRedactor) path(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	return "~/" + r.alias("path", p)
}

// redactStatus redacts a status reply of this machine's coordinator.
func (r *tuiPrivacyRedactor) redactStatus(status map[string]any) map[string]any {
	st := maps.Clone(status)
	items := func(key string) {
		if list := tuiMapSlice(status, key); len(list) > 0 {
			cp := make([]any, len(list))
			for i, item := range list {
				cp[i] = r.redactStatusItem(item)
			}
			st[key] = cp
		}
	}
	items("leases")
	if locks, ok := status["locks"].(map[string]any); ok && len(locks) > 0 {
		cp := make(map[string]any, len(locks))
		for name, v := range locks {
			if lock, ok := v.(map[string]any); ok {
				v = r.redactLock(lock)
			}
			cp[r.alias("lock", name)] = v
		}
		st["locks"] = cp
	}
	items("queue") // last: reasons name the holders
	switch als := status["alerts"].(type) {
	case []*Alert:
		st["alerts"] = redactEach(als, func(a *Alert) *Alert {
			if a == nil {
				return nil
			}
			red := r.redactAlert(TuiAlertItem{Kind: a.Kind, Subject: a.Subject, Detail: a.Detail, Agent: a.Agent, Lease: a.Lease})
			ac := *a
			ac.Agent, ac.Subject, ac.Lease, ac.Detail = red.Agent, red.Subject, red.Lease, red.Detail
			return &ac
		})
	case []any:
		st["alerts"] = redactEach(als, func(entry any) any {
			am, ok := entry.(map[string]any)
			if !ok {
				return entry
			}
			red := r.redactAlert(TuiAlertItem{Host: str(am["host"]), Kind: str(am["kind"]), Subject: str(am["subject"]),
				Detail: str(am["detail"]), Agent: str(am["agent"]), Lease: str(am["lease"])})
			cp := maps.Clone(am)
			for key, v := range map[string]string{"host": red.Host, "agent": red.Agent, "subject": red.Subject,
				"lease": red.Lease, "detail": red.Detail} {
				if str(cp[key]) != "" {
					cp[key] = v
				}
			}
			return cp
		})
	}
	if bm, ok := st["bedside"].(map[string]any); ok && r.level >= 2 {
		bcp := maps.Clone(bm)
		delete(bcp, "price_per_kwh")
		st["bedside"] = bcp
	}
	return st
}

// redactStatusItem redacts a lease or queued request, from this machine's
// status or a fleet peer's.
func (r *tuiPrivacyRedactor) redactStatusItem(item map[string]any) map[string]any {
	m := maps.Clone(item)
	set := func(key string, f func(string) string) {
		if s := str(m[key]); s != "" {
			m[key] = f(s)
		}
	}
	set("host", r.host)
	set("agent", r.agentName)
	set("project", r.repo)
	set("label", func(s string) string { return r.alias("job", s) })
	if locks, ok := m["locks"].([]any); ok {
		m["locks"] = redactEach(locks, func(v any) any { return r.alias("lock", str(v)) })
	}
	set("reason", r.queueReason)
	if r.level >= 2 {
		set("id", func(s string) string { return strings.ToUpper(r.alias("j", s)) })
		delete(m, "cost_usd")
		delete(m, "power_cost_usd")
	}
	return m
}

// redactLock redacts a named lock. Its name is a "name" field in fleet data
// and the map key, which redactStatus handles, in a status reply.
func (r *tuiPrivacyRedactor) redactLock(lock map[string]any) map[string]any {
	m := maps.Clone(lock)
	for key, f := range map[string]func(string) string{
		"host":   r.host,
		"agent":  r.agentName,
		"name":   func(s string) string { return r.alias("lock", s) },
		"reason": func(s string) string { return r.alias("reason", s) },
	} {
		if s := str(m[key]); s != "" {
			m[key] = f(s)
		}
	}
	return m
}

func (r *tuiPrivacyRedactor) redactLiveSession(s LiveAgentSession) LiveAgentSession {
	s.Repo = r.repo(s.Repo)
	s.Branch = r.alias("branch", s.Branch)
	if s.Title != "" {
		s.Title = "(redacted)"
	}
	if s.Session != "" {
		s.Session = r.alias("sess", s.Session)
	}
	return s
}

func (r *tuiPrivacyRedactor) redactLinked(rep LinkedUsageReport) LinkedUsageReport {
	rep.Sessions = redactEach(rep.Sessions, func(s LinkedSession) LinkedSession { return RedactLinkedSession(s, r) })
	rep.PRs = redactEach(rep.PRs, func(p LinkedPR) LinkedPR {
		p.Key = r.prKey(p.Key)
		p.Project = r.repo(p.Project)
		if p.Title != "" {
			p.Title = "(redacted)"
		}
		p.Agents = redactEach(p.Agents, r.agentName)
		p.LinkedSessions = redactEach(p.LinkedSessions, func(s string) string { return r.alias("sess", s) })
		if r.level >= 2 {
			p.CoordPowerCost = 0
		}
		return p
	})
	return rep
}

func (r *tuiPrivacyRedactor) redactQuota(q AccountQuota) AccountQuota {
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
	return q
}

func (r *tuiPrivacyRedactor) redactOrgAccount(a OrgCreditAccount) OrgCreditAccount {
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
	return a
}

func (r *tuiPrivacyRedactor) redactOrgCredits(rep *OrgCreditReport) *OrgCreditReport {
	if rep == nil {
		return nil
	}
	cp := *rep
	cp.Warnings = redactEach(cp.Warnings, r.scrubText)
	cp.Accounts = redactEach(cp.Accounts, r.redactOrgAccount)
	return &cp
}

func (r *tuiPrivacyRedactor) redactPower(p *TuiPowerTotals) *TuiPowerTotals {
	if p == nil || r.level < 2 {
		return p
	}
	cp := cloneTuiPowerTotals(p)
	cp.ByCurrency = nil
	cp.LocalUnpricedWh = 0
	return cp
}

func (r *tuiPrivacyRedactor) redactMessage(msg TuiInboxMessage) TuiInboxMessage {
	return redactInboxMessage(msg, r, r.level)
}

func (r *tuiPrivacyRedactor) redactAlert(al TuiAlertItem) TuiAlertItem {
	return redactAlertItem(al, r, r.level)
}

func (r *tuiPrivacyRedactor) redactFleet(fs FleetSnapshot) *FleetSnapshot {
	fs.Hosts = redactEach(fs.Hosts, func(h FleetHostSummary) FleetHostSummary {
		h.Host = r.host(h.Host)
		if h.Profile != "" {
			h.Profile = r.host(h.Profile)
		}
		if h.Target != "" && !h.Local {
			h.Target = r.host(h.Target)
		}
		if h.Machine != "" {
			h.Machine = "multi-boot"
		}
		if h.StandbyFor != "" {
			h.StandbyFor = r.host(h.StandbyFor)
		}
		h.Error = r.scrubText(h.Error)
		h.InboxErr = r.scrubText(h.InboxErr)
		h.AlertsErr = r.scrubText(h.AlertsErr)
		// Merged below; tabs never read them per host.
		h.OrgCredits, h.LinkedSessions, h.RecentJobs, h.InboxMessages, h.Alerts = nil, nil, nil, nil, nil
		return h
	})
	fs.Live = redactEach(fs.Live, func(s FleetLiveSession) FleetLiveSession {
		s.Host = r.host(s.Host)
		s.LiveAgentSession = r.redactLiveSession(s.LiveAgentSession)
		return s
	})
	fs.Leases = redactEach(fs.Leases, r.redactStatusItem)
	fs.Locks = redactEach(fs.Locks, r.redactLock)
	fs.Queue = redactEach(fs.Queue, r.redactStatusItem) // after the holders its reasons name
	fs.RecentJobs = redactEach(fs.RecentJobs, r.redactJob)
	fs.JobsPower = r.redactPower(fs.JobsPower)
	fs.Quotas = redactEach(fs.Quotas, r.redactQuota)
	fs.OrgCredits = r.redactOrgCredits(fs.OrgCredits)
	fs.Linked = r.redactLinked(fs.Linked)
	fs.InboxMessages = redactEach(fs.InboxMessages, r.redactMessage)
	fs.Alerts = redactEach(fs.Alerts, r.redactAlert)
	fs.InboxErr = r.scrubText(fs.InboxErr)
	fs.AlertsErr = r.scrubText(fs.AlertsErr)
	// Raw per-host data behind the merged views; no tab draws it.
	fs.PerHostUsage, fs.Rollups, fs.ByRepo, fs.allLive, fs.allLinked = nil, nil, nil, nil, LinkedUsageReport{}
	return &fs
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
			if strings.TrimSpace(h.Profile) != "" {
				r.host(h.Profile)
			}
			if strings.TrimSpace(h.Target) != "" && !h.Local {
				r.host(h.Target)
			}
			if strings.TrimSpace(h.StandbyFor) != "" {
				r.host(h.StandbyFor)
			}
			if mk := strings.TrimSpace(h.Machine); mk != "" {
				// Register both original-case and lowercased machine group IDs
				// so scrubText masks preformatted grouped fleet errors (e.g.
				// "minipc (lin-minipc, win-minipc): offline") at privacy >= 1.
				alias := r.alias("machine", strings.ToLower(mk))
				r.hostAliases[mk] = alias
				r.hostAliases[strings.ToLower(mk)] = alias
				r.hostDirty = true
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

	// Coordinator status.
	if snap.status != nil {
		out.status = r.redactStatus(snap.status)
	}

	// Usage rows & live sessions.
	rowBy := firstNonEmpty(snap.usage.By, usageBy)
	out.usage.Rows = redactEach(snap.usage.Rows, func(row UsageRow) UsageRow {
		if rowBy == "repo" || usageBy == "repo" {
			row.Key = r.repo(row.Key)
		} else if rowBy == "host" || usageBy == "host" {
			row.Key = r.host(row.Key)
		}
		row.Hosts = redactEach(row.Hosts, r.host)
		return row
	})
	out.usage.Totals.Hosts = redactEach(snap.usage.Totals.Hosts, r.host)
	out.usage.Live = redactEach(snap.usage.Live, r.redactLiveSession)

	out.linked = r.redactLinked(snap.linked)
	out.quotas = redactEach(snap.quotas, r.redactQuota)
	out.orgCredits = r.redactOrgCredits(snap.orgCredits)

	// Provider analytics (top projects, both aggregate and per provider).
	out.allAnalytics = redactProviderAnalytics(snap.allAnalytics, r)
	if len(snap.provAnalytics) > 0 {
		pm := make(map[string]ProviderAnalyticsSummary, len(snap.provAnalytics))
		for k, pa := range snap.provAnalytics {
			pm[k] = redactProviderAnalytics(pa, r)
		}
		out.provAnalytics = pm
	}

	if snap.storage != nil {
		scp := *snap.storage
		scp.Entries = redactEach(scp.Entries, func(e AgentStorageEntry) AgentStorageEntry {
			e.Paths = redactEach(e.Paths, r.path)
			return e
		})
		out.storage = &scp
	}

	out.recentJobs = redactEach(snap.recentJobs, r.redactJob)
	out.jobsPower = r.redactPower(snap.jobsPower)
	out.inboxMessages = redactEach(snap.inboxMessages, r.redactMessage)
	out.alerts = redactEach(snap.alerts, r.redactAlert)
	if snap.fleet != nil {
		out.fleet = r.redactFleet(*snap.fleet)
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
