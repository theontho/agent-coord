package main

import (
	"context"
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
	"Jobs",
}

var tuiTabShort = [tuiTabCount]string{
	"Ov",
	"Us",
	"Se",
	"Qu",
	"Jb",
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
	keyMouse
)

type tuiKeyEvent struct {
	kind         tuiKey
	ch           rune
	mouseBtn     int
	mouseCol     int
	mouseRow     int
	mouseRelease bool
}

type tuiPalette struct {
	color      bool
	reset      string
	bold       string
	dim        string
	border     string
	title      string
	cyan       string
	green      string
	yellow     string
	red        string
	magenta    string
	accent     string
	sel        string
	devBar     string
	devBarBold string
}

// tuiColorPalette is precomputed once to avoid per-frame SGR string formatting.
var tuiColorPalette = tuiPalette{
	color:      true,
	reset:      "\x1b[0m",
	bold:       "\x1b[1m",
	dim:        tuiSGRMuted,
	border:     tuiSGRBorder,
	title:      tuiSGRTitleBold,
	cyan:       tuiRGB{0x5c, 0xc8, 0xf0}.FG(),
	green:      tuiRGB{0x5f, 0xd3, 0xa0}.FG(),
	yellow:     tuiSGRAmber,
	red:        tuiRGB{0xff, 0x5c, 0x5c}.FG(),
	magenta:    tuiRGB{0xc4, 0xb5, 0xfd}.FG(),
	accent:     tuiSGRAmberBold,
	sel:        "\x1b[1;38;2;240;244;248;48;2;42;52;68m",
	devBar:     "\x1b[38;2;64;43;8;48;2;246;196;83m",
	devBarBold: "\x1b[1;38;2;64;43;8;48;2;246;196;83m",
}

func makeTuiPalette(color bool) tuiPalette {
	if !color {
		return tuiPalette{}
	}
	return tuiColorPalette
}

// tuiSnapshot holds all data rendered by a TUI frame (immutable once sent over
// channels from background refresh goroutines).
type tuiSnapshot struct {
	now            int64
	host           string
	loadedStatus   bool
	loadedUsage    bool
	loadedQuotas   bool
	loadedStorage  bool
	status         map[string]any
	statusErr      string
	usage          UsageReport
	usageBy        string
	usageAgent     string
	usageSince     string
	usageFleet     bool
	linked         LinkedUsageReport
	bedsideDS      *BedsideDataset
	bedsideRows    []BedsideCompareRow
	bedsideErr     string
	quotas         []AccountQuota
	quotaAt        int64
	quotaErr       string
	providerStatus ProviderStatusReport
	orgCredits     *OrgCreditReport
	allAnalytics   ProviderAnalyticsSummary
	provAnalytics  map[string]ProviderAnalyticsSummary
	storage        *AgentStorageReport
	fleet          *FleetSnapshot
	recentJobs     []TuiJobSummary
}

type tuiRedactCacheKey struct {
	snapGen      uint64
	privacy      int
	usageBy      string
	now          int64
	host         string
	quotaAt      int64
	statusErr    string
	bedsideErr   string
	quotaErr     string
	orgCredits   *OrgCreditReport
	fleet        *FleetSnapshot
	storage      *AgentStorageReport
	numQuotas    int
	numSessions  int
	numJobs      int
	numUsageRows int
}

type tuiModel struct {
	tab                     tuiTab
	winIdx                  int // index into tuiWindows (default 1 = 7d)
	groupIdx                int // index into tuiUsageGroups (default 0 = agent)
	agentIdx                int // 0 = all, 1..len(AgentKinds)
	drillFromAgent          bool
	showBedside             bool
	chartByCost             bool
	fleetEnabled            bool
	hostsSpec               string
	fleetPeers              []string
	cachedFleetPeers        []string
	cachedHasRemoteFleet    bool
	fleetCache              *FleetCache
	showHelp                bool
	detailOpen              [tuiTabCount]bool
	jobViewOpen             bool
	jobViewJob              TuiJobSummary
	jobViewSeries           *TuiJobSeries
	jobViewNeedsFetch       bool
	cursor                  [tuiTabCount]int
	scroll                  [tuiTabCount]int
	localOnly               bool
	bedsideDir              string
	prCoordDirs             []string
	jobsDir                 string
	snap                    tuiSnapshot
	snapGen                 uint64
	redactedCacheOK         bool
	redactedKey             tuiRedactCacheKey
	redactedSnap            tuiSnapshot
	redactedRedactor        *tuiPrivacyRedactor
	refreshingUsage         bool
	usagePending            bool
	refreshingStatus        bool
	refreshingStorage       bool
	refreshingQuota         bool
	refreshingProvStatus    bool
	refreshingOrgCredits    bool
	lastQuotaRefreshAt      int64
	lastProvStatusRefreshAt int64
	lastOrgCreditsRefreshAt int64
	trendDayIdx             int
	trendPinned             bool
	notice                  string
	devBar                  string
	privacy                 int
	mouseEnabled            bool
	layout                  tuiLayout
	quit                    bool
}

func (m *tuiModel) bumpSnapGen() {
	m.snapGen++
	m.redactedCacheOK = false
}

func (m *tuiModel) redactCacheKey() tuiRedactCacheKey {
	return tuiRedactCacheKey{
		snapGen:      m.snapGen,
		privacy:      m.privacy,
		usageBy:      m.usageBy(),
		now:          m.snap.now,
		host:         m.snap.host,
		quotaAt:      m.snap.quotaAt,
		statusErr:    m.snap.statusErr,
		bedsideErr:   m.snap.bedsideErr,
		quotaErr:     m.snap.quotaErr,
		orgCredits:   m.snap.orgCredits,
		fleet:        m.snap.fleet,
		storage:      m.snap.storage,
		numQuotas:    len(m.snap.quotas),
		numSessions:  len(m.snap.linked.Sessions),
		numJobs:      len(m.snap.recentJobs),
		numUsageRows: len(m.snap.usage.Rows),
	}
}

// hasRemoteFleet returns whether m.fleetPeers includes any non-local host,
// caching the result so renderFooter never invokes os.Hostname() per frame.
func (m *tuiModel) hasRemoteFleet() bool {
	if len(m.fleetPeers) == 0 {
		return false
	}
	if len(m.fleetPeers) == len(m.cachedFleetPeers) {
		same := true
		for i := range m.fleetPeers {
			if m.fleetPeers[i] != m.cachedFleetPeers[i] {
				same = false
				break
			}
		}
		if same {
			return m.cachedHasRemoteFleet
		}
	}
	m.cachedHasRemoteFleet = HasRemoteFleetHosts(m.fleetPeers)
	m.cachedFleetPeers = append(m.cachedFleetPeers[:0], m.fleetPeers...)
	return m.cachedHasRemoteFleet
}

func tuiSendOrCancel[T any](ctx context.Context, ch chan<- T, v T) bool {
	select {
	case ch <- v:
		return true
	case <-ctx.Done():
		return false
	}
}

type tuiUsageMsg struct {
	seq        uint64
	canceled   bool
	rep        UsageReport
	by         string
	agent      string
	sinceLbl   string
	fleet      bool
	linked     LinkedUsageReport
	bds        *BedsideDataset
	brows      []BedsideCompareRow
	berr       string
	allAnal    ProviderAnalyticsSummary
	provAnal   map[string]ProviderAnalyticsSummary
	fleetSnap  *FleetSnapshot
	recentJobs []TuiJobSummary
	scanned    bool
	now        int64
}

func (m *tuiModel) applyUsageMsg(msg tuiUsageMsg, curSeq uint64, lastScanAt *int64) bool {
	if msg.seq != curSeq {
		return false
	}
	m.refreshingUsage = false
	m.usagePending = false
	if msg.canceled {
		if m.notice == "refreshing..." {
			m.notice = ""
		}
		return true
	}
	m.snap.loadedUsage = true
	if msg.scanned && lastScanAt != nil {
		*lastScanAt = msg.now
	}
	m.snap.usage = msg.rep
	m.snap.usageBy = msg.by
	m.snap.usageAgent = msg.agent
	m.snap.usageSince = msg.sinceLbl
	m.snap.usageFleet = msg.fleet
	m.snap.linked = msg.linked
	m.snap.bedsideDS = msg.bds
	m.snap.bedsideRows = msg.brows
	m.snap.bedsideErr = msg.berr
	m.snap.allAnalytics = msg.allAnal
	m.snap.provAnalytics = msg.provAnal
	m.snap.fleet = msg.fleetSnap
	m.snap.recentJobs = msg.recentJobs
	if msg.fleetSnap != nil && len(msg.fleetSnap.Quotas) > 0 {
		m.snap.quotas = msg.fleetSnap.Quotas
		m.snap.loadedQuotas = true
		var newest int64
		for _, q := range msg.fleetSnap.Quotas {
			if q.FetchedAt > newest {
				newest = q.FetchedAt
			}
		}
		if newest > 0 {
			m.snap.quotaAt = newest
		}
	}
	m.snap.now = msg.now
	m.bumpSnapGen()
	if m.notice == "refreshing..." {
		m.notice = ""
	}
	return true
}

func newTuiModel(a *Args, cfg *ElasticConfig) *tuiModel {
	peers := DiscoverFleetHosts(cfg, a.Hosts)
	hasRemote := HasRemoteFleetHosts(peers)
	priv := a.Privacy
	if priv < 0 {
		priv = 0
	} else if priv > 2 {
		priv = 2
	}
	m := &tuiModel{
		tab:                  parseTuiTab(a.Tab),
		winIdx:               1, // 7d
		chartByCost:          true,
		trendDayIdx:          -1,
		hostsSpec:            a.Hosts,
		fleetPeers:           peers,
		cachedFleetPeers:     append([]string(nil), peers...),
		cachedHasRemoteFleet: hasRemote,
		fleetEnabled:         hasRemote,
		fleetCache:           NewFleetCache(DefaultFleetCacheTTL),
		localOnly:            a.Local,
		bedsideDir:           firstNonEmpty(a.BedsideDir, cfg.BedsideDir),
		devBar:               devBuildBarText(),
		privacy:              priv,
		mouseEnabled:         !a.NoMouse,
		prCoordDirs:          cfg.PRCoordDirs,
		jobsDir:              filepath.Join(filepath.Dir(StateFile), "jobs"),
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
	if h, err := defaultFleetHostname(); err == nil {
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
	case "leases", "lease", "jobs", "job", "coord", "5":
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

func (m *tuiModel) setFilterAgent(name string) {
	m.agentIdx = 0
	for i, k := range AgentKinds {
		if k == strings.ToLower(name) {
			m.agentIdx = i + 1
			return
		}
	}
}

// ---------------------------------------------------------------- data loaders

func tuiFetchStatus() (map[string]any, string) {
	r, err := callFn(map[string]any{"op": "status"}, "", 0, false)
	if err != nil {
		return nil, err.Error()
	}
	return r, ""
}

func tuiFetchUsageData(tr *UsageTracker, since float64, by, filterAgent, jobsDir, bedsideDir string, prDirs []string, wantBedside, forceScan bool, now int64) (UsageReport, LinkedUsageReport, *BedsideDataset, []BedsideCompareRow, string) {
	if forceScan {
		tr.Scan(now)
	}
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
		if ev.kind == keyEsc || (ev.kind == keyChar && (ev.ch == '?' || ev.ch == 'q')) || (ev.kind == keyMouse && !ev.mouseRelease && (ev.mouseBtn == 0 || ev.mouseBtn == 2)) {
			m.showHelp = false
		}
		return false, false, false
	}
	if m.jobViewOpen {
		if ev.kind == keyEsc {
			m.jobViewOpen = false
			m.jobViewSeries = nil
			m.jobViewNeedsFetch = false
			m.notice = ""
			return false, false, false
		}
		if ev.kind == keyMouse {
			if !ev.mouseRelease && (ev.mouseBtn == 2 || (ev.mouseBtn == 0 && m.layout.lastHeight > 0 && ev.mouseRow == m.layout.lastHeight)) {
				m.jobViewOpen = false
				m.jobViewSeries = nil
				m.jobViewNeedsFetch = false
				m.notice = ""
			}
			return false, false, false
		}
		if ev.kind == keyChar {
			switch ev.ch {
			case 'q', 'Q':
				m.quit = true
			case 'p':
				m.privacy = (m.privacy + 1) % 3
				m.notice = "privacy: " + tuiPrivacyLabel(m.privacy)
			case 'r':
				m.jobViewSeries = nil
				m.jobViewNeedsFetch = true
				m.notice = "reloading job telemetry..."
			}
		}
		return false, false, false
	}
	switch ev.kind {
	case keyMouse:
		if ev.mouseRelease {
			return false, false, false
		}
		// SGR motion / hover events (bit 5 = 32): live-hover the 30-day trend chart.
		if ev.mouseBtn&32 != 0 {
			if m.tab == tuiTabUsage && !m.trendPinned && !m.usagePending {
				if idx, ok := m.layout.hitChartDay(ev.mouseCol, ev.mouseRow); ok {
					m.trendDayIdx = idx
				} else if m.trendDayIdx >= 0 {
					m.trendDayIdx = -1
				}
			}
			return false, false, false
		}
		switch ev.mouseBtn {
		case 64: // scroll wheel up
			if m.tab == tuiTabOverview {
				m.moveCursor(-3)
			} else {
				m.moveCursor(-1)
			}
		case 65: // scroll wheel down
			if m.tab == tuiTabOverview {
				m.moveCursor(3)
			} else {
				m.moveCursor(1)
			}
		case 2: // right click = back / close drawer
			return m.handleKey(tuiKeyEvent{kind: keyEsc})
		case 0: // left click
			if tab, ok := m.layout.hitTab(ev.mouseCol, ev.mouseRow); ok {
				m.tab = tab
				m.notice = ""
				return false, false, false
			}
			if m.tab == tuiTabUsage && !m.usagePending {
				if idx, ok := m.layout.hitChartDay(ev.mouseCol, ev.mouseRow); ok {
					if m.trendPinned && m.trendDayIdx == idx {
						m.trendPinned = false
						m.trendDayIdx = -1
					} else {
						m.trendPinned = true
						m.trendDayIdx = idx
					}
					return false, false, false
				}
			}
			if idx, ok := m.layout.hitListRow(m.tab, ev.mouseRow); ok {
				if idx == m.cursor[m.tab] {
					return m.activateSelected()
				}
				m.cursor[m.tab] = idx
				return false, false, false
			}
		}
		return false, false, false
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
		return m.activateSelected()
	case keyEsc:
		if m.tab == tuiTabUsage && m.trendPinned {
			m.trendPinned = false
			m.trendDayIdx = -1
			m.notice = ""
			return false, false, false
		}
		if m.detailOpen[m.tab] {
			m.detailOpen[m.tab] = false
			m.notice = ""
			return false, false, false
		}
		if m.tab == tuiTabUsage && m.drillFromAgent {
			m.drillFromAgent = false
			m.groupIdx = 0 // back to agent
			m.agentIdx = 0 // all agents
			m.cursor[tuiTabUsage] = 0
			m.scroll[tuiTabUsage] = 0
			m.notice = "back to all agents"
			return true, false, false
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
			return m.activateSelected()
		case 'w':
			m.winIdx = (m.winIdx + 1) % len(tuiWindows)
			m.cursor[tuiTabUsage] = 0
			m.cursor[tuiTabSessions] = 0
			m.notice = "window: " + m.sinceLabel()
			return true, false, false
		case 'v':
			m.drillFromAgent = false
			m.detailOpen[tuiTabUsage] = false
			m.groupIdx = (m.groupIdx + 1) % len(tuiUsageGroups)
			m.cursor[tuiTabUsage] = 0
			m.scroll[tuiTabUsage] = 0
			m.notice = "group by: " + m.usageBy()
			return true, false, false
		case 'a':
			m.drillFromAgent = false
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
		case '[', ',':
			if m.tab == tuiTabUsage {
				m.stepTrendDay(-1)
			}
		case ']', '.':
			if m.tab == tuiTabUsage {
				m.stepTrendDay(1)
			}
		case 'd':
			if m.tab == tuiTabUsage {
				m.toggleTrendInspect()
			}
		case 'c':
			m.chartByCost = !m.chartByCost
			if m.chartByCost {
				m.notice = "trend chart: cost (USD)"
			} else {
				m.notice = "trend chart: tokens"
			}
		case 'f':
			if !m.hasRemoteFleet() {
				m.notice = "no fleet peers configured (use --hosts H1,H2 or [fleet] in config.toml)"
			} else {
				m.fleetEnabled = !m.fleetEnabled
				if m.fleetEnabled {
					m.notice = "fleet mode: on"
				} else {
					m.notice = "fleet mode: local only"
				}
				return true, false, false
			}
		case 'p':
			m.privacy = (m.privacy + 1) % 3
			m.notice = "privacy: " + tuiPrivacyLabel(m.privacy)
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

// activateSelected handles Enter/Space on the currently selected item in any
// selectable tab: drills down on Usage by agent, or toggles the detail drawer
// on Usage (model/repo/day/pr), Sessions, Quotas, and Leases.
func (m *tuiModel) activateSelected() (requery bool, refresh bool, forceQuota bool) {
	switch m.tab {
	case tuiTabUsage:
		if m.usageBy() == "agent" && len(m.snap.usage.Rows) > 0 {
			idx := min(m.cursor[tuiTabUsage], len(m.snap.usage.Rows)-1)
			agent := m.snap.usage.Rows[idx].Key
			m.setFilterAgent(agent)
			m.groupIdx = 1 // model
			m.drillFromAgent = true
			m.detailOpen[tuiTabUsage] = false
			m.cursor[tuiTabUsage] = 0
			m.scroll[tuiTabUsage] = 0
			m.notice = agent + " models (Esc: back)"
			return true, false, false
		}
		if m.rowCount(tuiTabUsage) > 0 {
			m.detailOpen[tuiTabUsage] = !m.detailOpen[tuiTabUsage]
		}
	case tuiTabSessions:
		if len(m.snap.linked.Sessions) > 0 {
			m.detailOpen[tuiTabSessions] = !m.detailOpen[tuiTabSessions]
		}
	case tuiTabQuotas:
		if tuiCountQuotaRows(m.snap.quotas) > 0 {
			m.detailOpen[tuiTabQuotas] = !m.detailOpen[tuiTabQuotas]
		}
	case tuiTabLeases:
		if job, ok := m.selectedJobSummary(); ok {
			m.jobViewOpen = true
			m.jobViewJob = job
			m.jobViewSeries = nil
			m.jobViewNeedsFetch = true
			m.notice = ""
		} else if m.rowCount(tuiTabLeases) > 0 {
			m.detailOpen[tuiTabLeases] = !m.detailOpen[tuiTabLeases]
		}
	}
	return false, false, false
}

func (m *tuiModel) selectedJobSummary() (TuiJobSummary, bool) {
	leases := tuiMapSlice(m.snap.status, "leases")
	waiting := tuiMapSlice(m.snap.status, "queue")
	idx := m.cursor[tuiTabLeases]
	if idx < 0 {
		return TuiJobSummary{}, false
	}
	if idx < len(leases) {
		return JobSummaryFromActiveLease(leases[idx], m.snap.now), true
	}
	idx -= len(leases)
	if idx < len(waiting) {
		// Queued request hasn't started yet; fall back to inline detail drawer.
		return TuiJobSummary{}, false
	}
	idx -= len(waiting)
	if idx < len(m.snap.recentJobs) {
		return m.snap.recentJobs[idx], true
	}
	return TuiJobSummary{}, false
}

func (m *tuiModel) rowCount(tab tuiTab) int {
	switch tab {
	case tuiTabOverview:
		return 0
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
		return len(tuiMapSlice(m.snap.status, "leases")) + len(tuiMapSlice(m.snap.status, "queue")) + len(m.snap.recentJobs)
	default:
		return 0
	}
}

func (m *tuiModel) moveCursor(delta int) {
	if m.tab == tuiTabOverview {
		// Overview has no selectable rows; j/k scrolls the overview vertically
		// on short/mobile screens.
		s := m.scroll[tuiTabOverview] + delta
		if s < 0 {
			s = 0
		}
		m.scroll[tuiTabOverview] = s
		return
	}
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

func (m *tuiModel) peakTrendDayIndex() int {
	daily := m.snap.allAnalytics.Daily
	if len(daily) == 0 {
		return -1
	}
	byCost := m.chartByCost && m.snap.allAnalytics.Window30dHasCost
	bestIdx := len(daily) - 1
	bestVal := -1.0
	for i, p := range daily {
		v := dailyMetricValue(p, byCost)
		if v > bestVal {
			bestVal = v
			bestIdx = i
		}
	}
	return bestIdx
}

func (m *tuiModel) stepTrendDay(delta int) {
	n := len(m.snap.allAnalytics.Daily)
	if n == 0 {
		return
	}
	if m.trendDayIdx < 0 || m.trendDayIdx >= n {
		m.trendDayIdx = n - 1
	} else {
		m.trendDayIdx += delta
		if m.trendDayIdx < 0 {
			m.trendDayIdx = 0
		} else if m.trendDayIdx >= n {
			m.trendDayIdx = n - 1
		}
	}
	m.trendPinned = true
}

func (m *tuiModel) toggleTrendInspect() {
	if m.trendPinned && m.trendDayIdx >= 0 {
		m.trendPinned = false
		m.trendDayIdx = -1
		return
	}
	if idx := m.peakTrendDayIndex(); idx >= 0 {
		m.trendDayIdx = idx
		m.trendPinned = true
	}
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
			if ev, n, ok := parseSGRMouse(s, i); ok {
				out = append(out, ev)
				i += n
				continue
			}
			if ev, n, ok := parseX10Mouse(s, i); ok {
				out = append(out, ev)
				i += n
				continue
			}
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
	grad := tuiGradCPU
	if goodHigh {
		grad = tuiGradQuotaRem
	}
	return tuiGradMeter(frac, width, grad, pal.color)
}

// tuiStaleMeter renders a muted monochrome bar so cached-but-stale quotas can
// never be mistaken for fresh live readings.
func tuiStaleMeter(frac float64, width int, pal tuiPalette) string {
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
	return pal.dim + strings.Repeat("▓", filled) + strings.Repeat("░", width-filled) + pal.reset
}

func tuiFormatAge(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%dm", sec/60)
	}
	if sec < 86400 {
		h := sec / 3600
		mins := (sec % 3600) / 60
		if mins == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, mins)
	}
	d := sec / 86400
	h := (sec % 86400) / 3600
	if h == 0 {
		return fmt.Sprintf("%dd", d)
	}
	return fmt.Sprintf("%dd%dh", d, h)
}

func tuiBox(title, rightNote string, body []string, width int, pal tuiPalette) []string {
	if width < 10 {
		width = 10
	}
	inner := width - 2
	maxTitle := max(4, inner-4)
	tStr := truncateRunes(title, maxTitle)
	bdr := pal.border
	if bdr == "" {
		bdr = pal.dim
	}
	tStyle := pal.title
	if tStyle == "" {
		tStyle = pal.bold + pal.cyan
	}
	var top strings.Builder
	top.WriteString(bdr + "╭─" + pal.reset)
	leftUsed := 2
	if tStr != "" {
		top.WriteString(" " + tStyle + tStr + pal.reset + " ")
		leftUsed += tuiVisibleWidth(tStr) + 2
	}
	rightStr := ""
	rightUsed := 0
	if rightNote != "" {
		maxRight := inner - leftUsed - 4
		if maxRight >= 4 {
			rn := truncateRunes(rightNote, maxRight)
			if rn != "" {
				rightStr = " " + pal.dim + rn + pal.reset + " "
				rightUsed = utf8.RuneCountInString(rn) + 2
			}
		}
	}
	dashes := max(0, inner-leftUsed-rightUsed)
	top.WriteString(bdr + strings.Repeat("─", dashes) + pal.reset)
	top.WriteString(rightStr)
	top.WriteString(bdr + "─╮" + pal.reset)

	lines := make([]string, 0, len(body)+2)
	lines = append(lines, tuiFit(top.String(), width))
	for _, row := range body {
		lines = append(lines, bdr+"│"+pal.reset+tuiFit(row, inner)+bdr+"│"+pal.reset)
	}
	lines = append(lines, bdr+"╰"+strings.Repeat("─", inner)+"╯"+pal.reset)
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
	if width < 32 {
		width = 32
	}
	if height < 10 {
		height = 10
	}
	m.layout = tuiLayout{lastWidth: width, lastHeight: height, listTab: -1}

	var redactor *tuiPrivacyRedactor
	if m.privacy > 0 {
		origSnap := m.snap
		key := m.redactCacheKey()
		if !m.redactedCacheOK || m.redactedKey != key {
			m.redactedSnap, m.redactedRedactor = tuiRedactSnapshot(m.snap, m.privacy, key.usageBy)
			m.redactedKey = key
			m.redactedCacheOK = true
		}
		m.snap = m.redactedSnap
		redactor = m.redactedRedactor
		defer func() { m.snap = origSnap }()
	}

	pal := makeTuiPalette(useColor)
	var lines []string

	// Full-screen bedside-style job telemetry graph view (Esc returns to tabs).
	if m.jobViewOpen {
		jobH := height - 1 // footer (1)
		if m.devBar != "" && height >= 6 {
			lines = append(lines, m.renderDevBar(width, pal))
			jobH--
		}
		job := m.jobViewJob
		if redactor != nil {
			job = redactor.redactJob(job)
		}
		jLines := RenderFullScreenJobView(job, m.jobViewSeries, m.snap.host, width, max(8, jobH), pal)
		if len(jLines) > jobH {
			jLines = jLines[:jobH]
		}
		for len(jLines) < jobH {
			jLines = append(jLines, "")
		}
		lines = append(lines, jLines...)
		lines = append(lines, m.renderFooter(width, pal))
		var sb strings.Builder
		sb.Grow(width * height)
		for i, l := range lines {
			if m.privacy >= 2 {
				l = tuiMaskMoneyLine(l)
			}
			sb.WriteString(tuiFit(l, width))
			if i < len(lines)-1 {
				sb.WriteByte('\n')
			}
		}
		return sb.String()
	}

	// Optional amber development-build banner on row 0 (matches bedside).
	bodyH := height - 3 // header (2) + footer (1)
	if m.devBar != "" && height >= 6 {
		lines = append(lines, m.renderDevBar(width, pal))
		bodyH--
	}

	// Header bar (2 lines: title/tabs + divider).
	m.layout.tabRow = len(lines) + 1
	lines = append(lines, m.renderHeader(width, pal))
	divClr := pal.border
	if divClr == "" {
		divClr = pal.dim
	}
	lines = append(lines, divClr+strings.Repeat("─", width)+pal.reset)

	// Optional degraded provider status banner (silent when all operational).
	if warn := FormatDegradedStatusSummary(m.snap.providerStatus); warn != "" && bodyH >= 8 {
		lines = append(lines, " "+pal.yellow+"! Status: "+truncateRunes(warn, max(12, width-12))+pal.reset)
		bodyH--
	}

	bodyStartRow := len(lines) + 1
	var body []string
	if m.showHelp {
		body = m.renderHelp(width, bodyH, pal)
	} else {
		switch m.tab {
		case tuiTabOverview:
			body = m.renderOverview(width, bodyH, pal)
		case tuiTabUsage:
			body = m.renderUsage(width, bodyH, bodyStartRow, pal)
		case tuiTabSessions:
			body = m.renderSessions(width, bodyH, bodyStartRow, pal)
		case tuiTabQuotas:
			body = m.renderQuotas(width, bodyH, bodyStartRow, pal)
		case tuiTabLeases:
			body = m.renderLeases(width, bodyH, bodyStartRow, pal)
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
		if m.privacy >= 2 {
			l = tuiMaskMoneyLine(l)
		}
		sb.WriteString(tuiFit(l, width))
		if i < len(lines)-1 {
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

func (m *tuiModel) renderDevBar(width int, pal tuiPalette) string {
	// Matches bedside's amber dev strip (#f6c453 bg, #402b08 fg):
	// " DEV  <branch - commit - time>" padded edge-to-edge.
	// At privacy >= 1 hide branch/commit info just like bedside.
	const badge = "DEV"
	if width <= 6 {
		text := truncateRunes(" "+badge, width)
		pad := max(0, width-utf8.RuneCountInString(text))
		return pal.devBarBold + text + strings.Repeat(" ", pad) + pal.reset
	}
	avail := width - (1 + len(badge) + 2) // leading space + "DEV" + two spaces
	rawInfo := m.devBar
	if m.privacy > 0 {
		rawInfo = "development build"
	}
	info := truncateRunes(rawInfo, avail)
	used := 1 + len(badge) + 2 + utf8.RuneCountInString(info)
	pad := max(0, width-used)
	return pal.devBar + " " + pal.devBarBold + badge + pal.reset + pal.devBar + "  " + info + strings.Repeat(" ", pad) + pal.reset
}

func (m *tuiModel) renderHeader(width int, pal tuiPalette) string {
	var left strings.Builder
	col := 1 // 1-based visible terminal column
	writeSeg := func(vis, styled string) {
		left.WriteString(styled)
		col += utf8.RuneCountInString(vis)
	}
	switch {
	case width < 52:
		// Mobile ultra-compact header: `1 2 3 4 5` with active tab name.
		for i := tuiTab(0); i < tuiTabCount; i++ {
			startCol := col
			if i == m.tab {
				vis := fmt.Sprintf(" %d:%s ", i+1, tuiTabShort[i])
				writeSeg(vis, pal.sel+vis+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			} else {
				vis := fmt.Sprintf("%d", i+1)
				writeSeg(vis, pal.dim+vis+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			}
		}
	case width < 96:
		// Compact header: `ac  1:Ov 2:Us 3:Se 4:Qu 5:Jb`
		writeSeg("ac ", pal.bold+pal.cyan+"ac"+pal.reset+" ")
		for i := tuiTab(0); i < tuiTabCount; i++ {
			lbl := fmt.Sprintf("%d:%s", i+1, tuiTabShort[i])
			startCol := col
			if i == m.tab {
				vis := " " + lbl + " "
				writeSeg(vis, pal.sel+vis+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			} else {
				writeSeg(lbl, pal.dim+lbl+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			}
		}
	default:
		writeSeg("agent-coord", pal.bold+pal.cyan+"agent-coord"+pal.reset)
		if m.snap.host != "" && width >= 112 {
			// Reserve space for app name, tabs (~58 cols), and right status (~24 cols),
			// giving the hostname whatever room remains instead of a fixed 20-char cap.
			hostBudget := max(14, width-96)
			hvis := "@" + truncateRunes(m.snap.host, hostBudget)
			writeSeg(hvis, pal.dim+hvis+pal.reset)
		}
		writeSeg("  ", "  ")
		for i := tuiTab(0); i < tuiTabCount; i++ {
			vis := fmt.Sprintf(" %d:%s ", i+1, tuiTabNames[i])
			startCol := col
			if i == m.tab {
				writeSeg(vis, pal.sel+vis+pal.reset)
			} else {
				writeSeg(vis, pal.dim+vis+pal.reset)
			}
			m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
			writeSeg(" ", " ")
		}
	}

	var rightParts []string
	if m.privacy > 0 {
		rightParts = append(rightParts, "PRIV:"+tuiPrivacyLabel(m.privacy))
	}
	rightParts = append(rightParts, m.sinceLabel())
	if fa := m.filterAgent(); fa != "" {
		rightParts = append(rightParts, fa)
	}
	if m.refreshingUsage || m.refreshingQuota {
		rightParts = append(rightParts, "sync")
	} else if m.snap.now > 0 && width >= 68 {
		rightParts = append(rightParts, time.Unix(m.snap.now, 0).Format("15:04:05"))
	}
	rightColor := pal.dim
	if m.privacy > 0 {
		rightColor = pal.yellow
	}
	right := rightColor + strings.Join(rightParts, "│") + pal.reset
	lStr := left.String()
	gap := width - tuiVisibleWidth(lStr) - tuiVisibleWidth(right)
	if gap < 1 {
		return tuiFit(lStr, width)
	}
	return lStr + strings.Repeat(" ", gap) + right
}

func (m *tuiModel) renderFooter(width int, pal tuiPalette) string {
	privHint := "  p:priv"
	if m.privacy > 0 {
		privHint = "  p:priv[" + tuiPrivacyLabel(m.privacy) + "]"
	}
	if m.jobViewOpen {
		left := pal.dim + "Esc back · r reload · p privacy · q quits" + pal.reset
		if m.notice != "" {
			note := pal.yellow + m.notice + pal.reset
			if gap := width - tuiVisibleWidth(left) - tuiVisibleWidth(note); gap >= 2 {
				return left + strings.Repeat(" ", gap) + note
			}
		}
		return left
	}
	compact := width < 76
	hasRemote := m.hasRemoteFleet()
	fleetHint := ""
	if hasRemote {
		if m.fleetEnabled {
			fleetHint = "  f:fleet[on]"
		} else {
			fleetHint = "  f:fleet[off]"
		}
	}
	var keys string
	if compact {
		fShort := ""
		if hasRemote {
			fShort = " f"
		}
		pShort := " p"
		if m.privacy > 0 {
			pShort = fmt.Sprintf(" p%d", m.privacy)
		}
		switch m.tab {
		case tuiTabOverview:
			keys = "1-5 j/k w" + fShort + pShort + " r R ? q"
		case tuiTabUsage:
			if m.usageBy() == "agent" {
				keys = "↵:drill v w a c" + fShort + pShort + " ? q"
			} else {
				keys = "↵:info Esc v w a c" + pShort + " ? q"
			}
		case tuiTabSessions:
			keys = "↵:info j/k a w" + pShort + " ? q"
		case tuiTabQuotas:
			keys = "↵:info R:live" + fShort + pShort + " r ? q"
		case tuiTabLeases:
			keys = "↵:graphs j/k w" + pShort + " r ? q"
		}
	} else {
		switch m.tab {
		case tuiTabOverview:
			keys = "1-5/Tab views  j/k scroll  w window" + fleetHint + privHint + "  r refresh  R live-quota  ? help  q quit"
		case tuiTabUsage:
			act := "Enter:details"
			if m.usageBy() == "agent" {
				act = "Enter:drill-models"
			}
			keys = act + "  v group:" + m.usageBy() + "  a agent  w:" + m.sinceLabel() + "  c:chart  [/]:day" + fleetHint + privHint + "  r refresh  ? help  q quit"
		case tuiTabSessions:
			keys = "Enter:details  j/k select  a agent  w:" + m.sinceLabel() + privHint + "  r refresh  ? help  q quit"
		case tuiTabQuotas:
			keys = "Enter:details  R:live-refresh" + fleetHint + privHint + "  r:reload  j/k select  ? help  q quit"
		case tuiTabLeases:
			keys = "Enter:job-graphs  j/k select  w:" + m.sinceLabel() + privHint + "  r:refresh  1-5 views  ? help  q quit"
		}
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
	var rows []string
	if width < 72 {
		rows = []string{
			" 1-5 / Tab  Switch views (or click)",
			" j/k, ↑/↓   Scroll / select (wheel)",
			" Enter/Spc  Drill / job graphs",
			" Esc/RClick Close details / back",
			" w          Window (24h/7d/30d/365d)",
			" v / a      Usage group / agent",
			" c / f      Chart cost/tok / Fleet",
			" p          Privacy (off/names/all)",
			" r / R      Refresh / live quotas",
			" ? / q      Help / Quit",
		}
	} else {
		rows = []string{
			"",
			"  " + pal.bold + "Navigation & Mouse" + pal.reset,
			"    1..5              Jump to Overview / Usage / Sessions / Quotas / Jobs",
			"    Tab / Shift-Tab   Next / previous tab (also h/l or Left/Right)",
			"    j/k, Up/Down      Move selection (or scroll Overview on short screens)",
			"    PgUp / PgDn       Scroll 10 rows   |   g / G   Top / bottom",
			"    Mouse             Click tabs/rows, click selected to open, wheel scroll, right-click back",
			"",
			"  " + pal.bold + "Selection & Actions" + pal.reset,
			"    Enter / Space     Usage (agent): drill into that agent's models",
			"                      Jobs/Leases: open full-screen Braille CPU/Mem/Power graphs",
			"                      Usage (other), Sessions, Quotas: toggle detail drawer",
			"    Esc               Close full-screen job view / drawer / back",
			"    w                 Cycle time window (24h -> 7d -> 30d -> 365d)",
			"    v                 Cycle Usage grouping (agent -> model -> repo -> day -> pr)",
			"    a                 Cycle agent filter (all -> claude -> codex -> ...)",
			"    c                 Toggle 30-day trend chart between Cost (USD) and Tokens",
			"    [ / ] or d        Inspect individual days on 30-day chart (or hover/click chart)",
			"    f                 Toggle Fleet multi-machine aggregation (when peers configured)",
			"    p                 Cycle screenshot privacy (off -> names -> all; CLI: --privacy 1|2)",
			"    r / R             Refresh data / force live parallel quota + credits + status probe",
			"    ? / q / Ctrl-C    Toggle help / Quit",
			"",
		}
	}
	return tuiBox("Keybindings", "?/Esc close", rows, width, pal)
}

// ---------------------------------------------------------------- Overview tab

func (m *tuiModel) renderOverview(width, height int, pal tuiPalette) []string {
	var out []string
	compact := width < 76

	// 1. Host & Leases summary strip.
	hostLines := m.buildHostSummaryLines(width-4, pal)
	hostTitle := "Host & Coordinator"
	if compact {
		hostTitle = "Host"
	}
	out = append(out, tuiBox(hostTitle, m.hostRightNote(compact), hostLines, width, pal)...)

	// 2. Quotas + Usage: side-by-side when wide (>=110), stacked on narrower/mobile.
	if width >= 110 {
		rem := max(6, height-len(out))
		leftW := (width - 1) / 2
		rightW := width - 1 - leftW
		maxRows := max(5, (rem-4)/2)
		qLines := m.buildCompactQuotaLines(leftW-4, maxRows, pal)
		uLines := m.buildCompactUsageLines(rightW-4, maxRows, pal)
		boxRows := max(len(qLines), len(uLines))
		for len(qLines) < boxRows {
			qLines = append(qLines, "")
		}
		for len(uLines) < boxRows {
			uLines = append(uLines, "")
		}
		qBox := tuiBox("AI Account Quotas", m.quotaRightNote(false), qLines, leftW, pal)
		uBox := tuiBox("Token Usage ("+m.sinceLabel()+")", humanCost(m.snap.usage.Totals.Cost, m.snap.usage.Totals.Unpriced), uLines, rightW, pal)
		out = append(out, tuiSideBySide(qBox, uBox, leftW, rightW)...)
	} else {
		qLines := m.buildCompactQuotaLines(width-4, 5, pal)
		out = append(out, tuiBox("Quotas", m.quotaRightNote(compact), qLines, width, pal)...)
		uLines := m.buildCompactUsageLines(width-4, 5, pal)
		out = append(out, tuiBox("Usage ("+m.sinceLabel()+")", humanCost(m.snap.usage.Totals.Cost, m.snap.usage.Totals.Unpriced), uLines, width, pal)...)
	}

	// 3. Active leases & live coding sessions.
	actMax := 5
	if width >= 110 && height-len(out) >= 4 {
		actMax = max(2, height-len(out)-2)
	}
	actTitle := "Active Leases & Live Sessions"
	actNote := "3:Sessions │ 5:Jobs"
	if compact {
		actTitle = "Active"
		actNote = ""
	}
	actLines := m.buildActiveActivityLines(width-4, actMax, pal)
	out = append(out, tuiBox(actTitle, actNote, actLines, width, pal)...)

	// Allow vertical scrolling of Overview when terminal is short (e.g. mobile).
	if len(out) > height {
		maxScroll := len(out) - height
		if m.scroll[tuiTabOverview] > maxScroll {
			m.scroll[tuiTabOverview] = maxScroll
		}
		out = out[m.scroll[tuiTabOverview]:]
	} else {
		m.scroll[tuiTabOverview] = 0
	}
	return out
}

func (m *tuiModel) hostRightNote(compact bool) string {
	if !m.snap.loadedStatus {
		if compact {
			return "..."
		}
		return "loading..."
	}
	if m.snap.status == nil {
		if m.snap.statusErr != "" {
			return "offline"
		}
		return ""
	}
	leases := len(tuiMapSlice(m.snap.status, "leases"))
	waiting := len(tuiMapSlice(m.snap.status, "queue"))
	locks := len(tuiLocks(m.snap.status))
	if compact {
		return fmt.Sprintf("%dL %dQ", leases, waiting)
	}
	note := fmt.Sprintf("%d leases │ %d queued │ %d locks", leases, waiting, locks)
	if m.snap.storage != nil && m.snap.storage.HumanBytes != "" {
		note += " │ storage " + m.snap.storage.HumanBytes
	}
	return note
}

func (m *tuiModel) quotaAgeSec() int64 {
	if m.snap.now <= 0 {
		return -1
	}
	at := m.snap.quotaAt
	if at <= 0 {
		for _, q := range m.snap.quotas {
			if q.FetchedAt > at {
				at = q.FetchedAt
			}
		}
	}
	if at <= 0 {
		return -1
	}
	return max(int64(0), m.snap.now-at)
}

func (m *tuiModel) quotaIsStale() bool {
	age := m.quotaAgeSec()
	return age > DefaultQuotaCacheTTL
}

func (m *tuiModel) shouldRefreshQuota(now int64) bool {
	if m.refreshingQuota {
		return false
	}
	if m.lastQuotaRefreshAt > 0 && (now-m.lastQuotaRefreshAt) < DefaultQuotaCacheTTL {
		return false
	}
	return len(m.snap.quotas) == 0 || m.snap.quotaAt <= 0 || (now-m.snap.quotaAt) >= DefaultQuotaCacheTTL
}

func (m *tuiModel) shouldRefreshProviderStatus(now int64) bool {
	if m.refreshingProvStatus {
		return false
	}
	if m.lastProvStatusRefreshAt > 0 && (now-m.lastProvStatusRefreshAt) < DefaultProviderStatusCacheTTL {
		return false
	}
	return len(m.snap.providerStatus.Statuses) == 0 || m.snap.providerStatus.FetchedAt <= 0 || (now-m.snap.providerStatus.FetchedAt) >= DefaultProviderStatusCacheTTL
}

func (m *tuiModel) shouldRefreshOrgCredits(now, ttl int64) bool {
	if m.refreshingOrgCredits {
		return false
	}
	if ttl <= 0 {
		ttl = DefaultOrgCreditsCacheTTL
	}
	if m.lastOrgCreditsRefreshAt > 0 && (now-m.lastOrgCreditsRefreshAt) < ttl {
		return false
	}
	return m.snap.orgCredits == nil || len(m.snap.orgCredits.Accounts) == 0 || m.snap.orgCredits.FetchedAt <= 0 || (now-m.snap.orgCredits.FetchedAt) >= ttl
}

func orgCreditsCacheTTL() int64 {
	cfg := loadOrgCreditConfig(orgCreditConfigPath())
	if cfg != nil && cfg.CacheTTL > 0 {
		return int64(cfg.CacheTTL)
	}
	return DefaultOrgCreditsCacheTTL
}

// tuiApplyFleetSnapshot replaces local usage and 30-day trend analytics with
// the selected fleet snapshot unconditionally (even when empty, e.g. offline
// remote-only peers), so local machine totals never leak into remote-only views.
func tuiApplyFleetSnapshot(rep UsageReport, allAnal ProviderAnalyticsSummary, fs FleetSnapshot, now int64) (UsageReport, ProviderAnalyticsSummary) {
	rep = fs.Usage
	includesLocal := false
	for _, h := range fs.Hosts {
		if h.Local {
			includesLocal = true
			break
		}
	}
	var localByDate map[string]DailyPoint
	if includesLocal && len(allAnal.Daily) > 0 {
		localByDate = make(map[string]DailyPoint, len(allAnal.Daily))
		for _, lp := range allAnal.Daily {
			localByDate[lp.Date] = lp
		}
	}
	fleetDaily := BuildDailySeriesFromRows(fs.Daily, 30, now)
	var totTok int64
	var totCost float64
	hasCost := false
	for i := range fleetDaily {
		if includesLocal {
			if lp, ok := localByDate[fleetDaily[i].Date]; ok && fleetDaily[i].TopModel == "" && lp.TopModel != "" {
				fleetDaily[i].TopModel = lp.TopModel
				fleetDaily[i].TopModelTokens = lp.TopModelTokens
				fleetDaily[i].TopModelCost = lp.TopModelCost
			}
		}
		totTok += fleetDaily[i].Tokens
		if fleetDaily[i].HasCost {
			totCost += fleetDaily[i].Cost
			hasCost = true
		}
	}
	allAnal.Daily = fleetDaily
	allAnal.Window30dTokens = totTok
	allAnal.Window30dCost = totCost
	allAnal.Window30dHasCost = hasCost
	return rep, allAnal
}

func (m *tuiModel) quotaRightNote(compact bool) string {
	age := m.quotaAgeSec()
	if m.refreshingQuota {
		if age >= 0 && len(m.snap.quotas) > 0 {
			ageStr := tuiFormatAge(age)
			if m.quotaIsStale() {
				if compact {
					return "loading… " + ageStr
				}
				return "loading… (cache " + ageStr + ")"
			}
			if compact {
				return "refreshing…"
			}
			return "refreshing… (" + ageStr + ")"
		}
		if compact {
			return "loading…"
		}
		return "loading..."
	}
	if !m.snap.loadedQuotas {
		if compact {
			return "..."
		}
		return "loading..."
	}
	if age >= 0 {
		ageStr := tuiFormatAge(age)
		if m.quotaIsStale() {
			if compact {
				return "stale " + ageStr
			}
			return "stale " + ageStr + " · R:refresh"
		}
		if compact {
			return ageStr
		}
		return "cached " + ageStr + " ago"
	}
	if compact {
		return "R:probe"
	}
	return "press R to probe"
}

func (m *tuiModel) buildHostSummaryLines(innerW int, pal tuiPalette) []string {
	if !m.snap.loadedStatus {
		return []string{" " + pal.dim + "Loading coordinator status..." + pal.reset}
	}
	st := m.snap.status
	if st == nil {
		msg := "service offline (local usage & cached quotas)"
		if innerW < 42 {
			msg = "daemon offline"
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

	if innerW < 72 {
		barW := min(16, max(6, innerW-22))
		l1 := fmt.Sprintf(" CPU %s %4.1f/%.0fc", tuiMeter(cpuFrac, barW, pal, false), usedCores, totalCores)
		if load, ok := st["load"].([]any); ok && len(load) >= 1 && innerW >= 42 {
			l1 += fmt.Sprintf(" %sld %.1f%s", pal.dim, fv(load[0]), pal.reset)
		}
		l2 := fmt.Sprintf(" MEM %s %4s/%4s", tuiMeter(memFrac, barW, pal, false), human(usedMem), human(totalMem))
		if avail := fv(st["available"]); avail > 0 && innerW >= 40 {
			l2 += fmt.Sprintf(" %sav %s%s", pal.dim, human(avail), pal.reset)
		}
		return []string{l1, l2}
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
	if m.snap.fleet != nil && len(m.snap.fleet.Hosts) > 1 {
		if strip := FormatFleetHostStrip(*m.snap.fleet, max(20, innerW-9)); strip != "" {
			lines = append(lines, " "+pal.cyan+"Fleet:"+pal.reset+" "+strip)
		}
	}
	return lines
}

func (m *tuiModel) buildStaleQuotaSummary() string {
	var parts []string
	for _, q := range m.snap.quotas {
		label := q.Provider
		if label == "" {
			label = q.Name
		}
		if label == "" {
			continue
		}
		if len(q.Windows) == 0 {
			if q.Error != "" {
				parts = append(parts, label+" err")
			} else if q.Plan != "" {
				parts = append(parts, label+" "+q.Plan)
			}
			continue
		}
		best := q.Windows[0]
		for _, w := range q.Windows[1:] {
			if !w.Unlimited && (best.Unlimited || w.Remaining < best.Remaining) {
				best = w
			}
		}
		if best.Unlimited {
			parts = append(parts, label+" unlim")
		} else {
			parts = append(parts, fmt.Sprintf("%s %.0f%%", label, best.Remaining))
		}
	}
	return strings.Join(parts, " · ")
}

func (m *tuiModel) buildCompactQuotaLines(innerW, maxRows int, pal tuiPalette) []string {
	if len(m.snap.quotas) == 0 {
		if !m.snap.loadedQuotas || m.refreshingQuota {
			return []string{" " + pal.yellow + "Loading live quotas..." + pal.reset}
		}
		msg := "No cached quotas yet. Press R to probe."
		if innerW < 38 {
			msg = "No quotas (press R)"
		}
		return []string{" " + pal.dim + msg + pal.reset}
	}
	compact := innerW < 48
	stale := m.quotaIsStale()
	ageStr := tuiFormatAge(m.quotaAgeSec())

	// While live quotas are loading over a stale cache, do not render bright
	// full-color bars that look live; show a clear loading state plus a dimmed,
	// bar-less stale cache indicator with its exact age.
	if m.refreshingQuota && stale {
		var rows []string
		if compact {
			rows = append(rows, " "+pal.yellow+"Loading live quotas..."+pal.reset+" "+pal.dim+"(cache "+ageStr+" old)"+pal.reset)
		} else {
			rows = append(rows, " "+pal.yellow+"Loading live quotas..."+pal.reset+" "+pal.dim+"(last cache "+ageStr+" ago)"+pal.reset)
		}
		if maxRows >= 2 {
			if sum := m.buildStaleQuotaSummary(); sum != "" {
				prefix := "stale cache: "
				if compact {
					prefix = "old: "
				}
				rows = append(rows, " "+pal.dim+truncateRunes(prefix+sum, max(12, innerW-2))+pal.reset)
			}
		}
		return rows
	}

	barW := min(18, max(6, innerW-38))
	if compact {
		barW = min(10, max(5, innerW-22))
	}
	var rows []string
	if stale {
		if compact {
			rows = append(rows, " "+pal.yellow+"Stale ("+ageStr+" old)"+pal.reset+pal.dim+" · R"+pal.reset)
		} else {
			rows = append(rows, " "+pal.yellow+"Stale cache ("+ageStr+" old)"+pal.reset+pal.dim+" — press R to refresh"+pal.reset)
		}
	}
	for _, q := range m.snap.quotas {
		if len(rows) >= maxRows {
			break
		}
		label := q.Provider
		if !compact && q.Name != "" && q.Name != q.Provider {
			label = q.Name
		}
		nameW := 12
		if compact {
			nameW = 7
		}
		if q.Error != "" && len(q.Windows) == 0 {
			errCol := pal.red
			if stale {
				errCol = pal.dim
			}
			rows = append(rows, fmt.Sprintf(" %-*s %s%s%s", nameW, truncateRunes(label, nameW), errCol, truncateRunes(q.Error, max(8, innerW-nameW-3)), pal.reset))
			continue
		}
		if len(q.Windows) == 0 {
			info := q.Plan
			if q.Note != "" && !compact {
				if info != "" {
					info += " — " + q.Note
				} else {
					info = q.Note
				}
			}
			if info == "" {
				info = q.Source
			}
			rows = append(rows, fmt.Sprintf(" %-*s %s%s%s", nameW, truncateRunes(label, nameW), pal.dim, truncateRunes(info, max(8, innerW-nameW-3)), pal.reset))
			continue
		}
		best := q.Windows[0]
		for _, w := range q.Windows[1:] {
			if !w.Unlimited && (best.Unlimited || w.Remaining < best.Remaining) {
				best = w
			}
		}
		if best.Unlimited {
			bar := pal.green + strings.Repeat("█", barW) + pal.reset
			if stale {
				bar = tuiStaleMeter(1.0, barW, pal)
			}
			if compact {
				row := fmt.Sprintf(" %-*s %s unlim", nameW, truncateRunes(label, nameW), bar)
				if stale {
					row = pal.dim + stripANSI(row) + pal.reset
				}
				rows = append(rows, row)
			} else {
				winBudget := max(14, innerW-nameW-barW-11)
				if stale {
					rows = append(rows, fmt.Sprintf(" %s%-*s %s  unlim  %s%s", pal.dim, nameW, truncateRunes(label, nameW),
						bar, pal.dim+truncateRunes(best.Name, winBudget), pal.reset))
				} else {
					rows = append(rows, fmt.Sprintf(" %-*s %s  unlim  %s", nameW, truncateRunes(label, nameW),
						bar, pal.dim+truncateRunes(best.Name, winBudget)+pal.reset))
				}
			}
		} else {
			meter := tuiMeter(best.Remaining/100.0, barW, pal, true)
			if stale {
				meter = tuiStaleMeter(best.Remaining/100.0, barW, pal)
			}
			if compact {
				reset := ""
				if best.ResetsAt > 0 && innerW >= 34 {
					reset = " " + pal.dim + tuiShortCountdown(best.ResetsAt, m.snap.now) + pal.reset
				}
				if stale {
					rows = append(rows, fmt.Sprintf(" %s%-*s %s %s%3.0f%%%s", pal.dim, nameW, truncateRunes(label, nameW),
						meter, pal.dim, best.Remaining, reset))
				} else {
					rows = append(rows, fmt.Sprintf(" %-*s %s %3.0f%%%s", nameW, truncateRunes(label, nameW),
						meter, best.Remaining, reset))
				}
			} else {
				resetText := ""
				if best.ResetsAt > 0 {
					resetText = tuiCountdown(best.ResetsAt, m.snap.now)
				}
				reset := ""
				if resetText != "" {
					reset = " " + pal.dim + resetText + pal.reset
				}
				winBudget := max(10, innerW-nameW-barW-len(resetText)-12)
				if stale {
					rows = append(rows, fmt.Sprintf(" %s%-*s %s %s%5.1f%% %s%s",
						pal.dim, nameW, truncateRunes(label, nameW), meter, pal.dim,
						best.Remaining, truncateRunes(best.Name, winBudget)+pal.reset, reset))
				} else {
					rows = append(rows, fmt.Sprintf(" %-*s %s %5.1f%% %s%s",
						nameW, truncateRunes(label, nameW), meter,
						best.Remaining, pal.dim+truncateRunes(best.Name, winBudget)+pal.reset, reset))
				}
			}
		}
	}
	return rows
}

func (m *tuiModel) buildCompactUsageLines(innerW, maxRows int, pal tuiPalette) []string {
	rep := m.snap.usage
	if len(rep.Rows) == 0 {
		if !m.snap.loadedUsage || m.refreshingUsage {
			return []string{" " + pal.dim + "Loading token usage..." + pal.reset}
		}
		return []string{" " + pal.dim + "No token usage in " + m.sinceLabel() + "." + pal.reset}
	}
	totTok := max(int64(1), rep.Totals.Total)
	compact := innerW < 48
	limit := min(len(rep.Rows), max(1, maxRows-1))
	keyW := 10
	if !compact {
		for _, r := range rep.Rows[:limit] {
			if l := utf8.RuneCountInString(r.Key); l > keyW {
				keyW = l
			}
		}
		keyW = min(keyW, max(10, innerW-38))
	}
	barW := min(16, max(6, innerW-keyW-32))
	var rows []string
	for _, r := range rep.Rows[:limit] {
		if compact {
			rows = append(rows, fmt.Sprintf(" %-8s %8s %9s",
				truncateRunes(r.Key, 8), humanTokens(r.Total), humanCost(r.Cost, r.Unpriced)))
		} else {
			frac := float64(r.Total) / float64(totTok)
			rows = append(rows, fmt.Sprintf(" %-*s %s %8s %6dt %9s",
				keyW, truncateRunes(r.Key, keyW), tuiMeter(frac, barW, pal, false),
				humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced)))
		}
	}
	t := rep.Totals
	if compact {
		rows = append(rows, fmt.Sprintf(" %s%-8s %8s %9s%s",
			pal.bold, "TOTAL", humanTokens(t.Total), humanCost(t.Cost, t.Unpriced), pal.reset))
	} else {
		rows = append(rows, fmt.Sprintf(" %s%-*s %*s %8s %6dt %9s%s",
			pal.bold, keyW, "TOTAL", barW, "", humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced), pal.reset))
	}
	return rows
}

func (m *tuiModel) buildActiveActivityLines(innerW, maxRows int, pal tuiPalette) []string {
	compact := innerW < 58
	var rows []string
	for _, l := range tuiMapSlice(m.snap.status, "leases") {
		if len(rows) >= maxRows {
			break
		}
		if compact {
			rows = append(rows, fmt.Sprintf(" %sL%s %-5s %.0fc %4s %s",
				pal.green, pal.reset, str(l["id"]), fv(l["cores"]), human(fv(l["mem"])),
				truncateRunes(str(l["label"]), max(6, innerW-20))))
		} else {
			rows = append(rows, fmt.Sprintf(" %sLEASE%s %-7s %-14s %4.1fc %5s  %s",
				pal.green, pal.reset, str(l["id"]), truncateRunes(str(l["agent"]), 14),
				fv(l["cores"]), human(fv(l["mem"])), truncateRunes(str(l["label"]), max(10, innerW-42))))
		}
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
		if compact {
			st := "REC"
			if s.State == "working" {
				st = "WRK"
			} else if s.State == "active" {
				st = "ACT"
			}
			rows = append(rows, fmt.Sprintf(" %s%-3s%s %-7s %7s %8s",
				stColor, st, pal.reset, truncateRunes(s.Kind, 7),
				humanTokens(s.Usage.Total()), humanCost(s.Usage.Cost, false)))
		} else {
			extra := max(0, innerW-76)
			repoW := min(28, 16+extra/2)
			modelW := min(32, 20+(extra-extra/2))
			kindW := 8
			if len(s.Kind) > kindW && innerW >= 96 {
				kindW = min(14, len(s.Kind))
			}
			line := fmt.Sprintf(" %s%-7s%s %-*s %-*s %-*s %8s %8s",
				stColor, strings.ToUpper(s.State), pal.reset, kindW, truncateRunes(s.Kind, kindW),
				repoW, truncateRunes(s.Repo, repoW), modelW, truncateRunes(s.Model, modelW),
				humanTokens(s.Usage.Total()), humanCost(s.Usage.Cost, false))
			if s.Title != "" && innerW >= 100 {
				titleW := innerW - (1 + 7 + 1 + kindW + 1 + repoW + 1 + modelW + 1 + 8 + 1 + 8 + 2)
				if titleW >= 12 {
					line += "  " + pal.dim + truncateRunes(s.Title, titleW) + pal.reset
				}
			}
			rows = append(rows, line)
		}
	}
	if len(rows) == 0 {
		if !m.snap.loadedStatus || !m.snap.loadedUsage {
			rows = append(rows, " "+pal.dim+"Loading leases & live sessions..."+pal.reset)
		} else {
			rows = append(rows, " "+pal.dim+"No active leases or recent sessions."+pal.reset)
		}
	}
	return rows
}

// ---------------------------------------------------------------- Usage tab

func (m *tuiModel) renderUsage(width, height, bodyStartRow int, pal tuiPalette) []string {
	innerW := width - 4
	compact := width < 76
	by := m.usageBy()

	if by == "pr" {
		return m.renderUsageByPR(width, height, bodyStartRow, pal)
	}

	rep := m.snap.usage
	title := fmt.Sprintf("Usage by %s (%s)", strings.ToUpper(by), m.sinceLabel())
	if fa := m.filterAgent(); fa != "" {
		title += " [" + fa + "]"
	}
	pending := !m.snap.loadedUsage || m.usagePending
	right := "loading..."
	if !pending {
		right = fmt.Sprintf("%s │ %s", humanTokens(rep.Totals.Total), humanCost(rep.Totals.Cost, rep.Totals.Unpriced))
		if !compact {
			right = fmt.Sprintf("%s tok │ %d turns │ %s", humanTokens(rep.Totals.Total), rep.Totals.Turns, humanCost(rep.Totals.Cost, rep.Totals.Unpriced))
		}
	}

	daily := m.snap.allAnalytics.Daily
	selDayIdx := -1
	if !pending && m.trendDayIdx >= 0 && len(daily) > 0 {
		selDayIdx = min(m.trendDayIdx, len(daily)-1)
	}

	extraH := 0
	if m.showBedside && height >= 14 {
		extraH += min(8, height/3)
	}
	if !pending && m.detailOpen[tuiTabUsage] && len(rep.Rows) > 0 && height-extraH >= 12 {
		extraH += 6
	}
	showTrend := (len(daily) > 0 || pending) && height-extraH >= 15 && !compact
	if showTrend {
		if selDayIdx >= 0 {
			extraH += 8
		} else {
			extraH += 7
		}
	}
	bodyH := max(4, height-extraH-2)

	var body []string
	if pending {
		scope := fmt.Sprintf("usage by %s (%s)", strings.ToUpper(by), m.sinceLabel())
		if fa := m.filterAgent(); fa != "" {
			if by == "model" {
				scope = fmt.Sprintf("%s models (%s)", fa, m.sinceLabel())
			} else {
				scope = fmt.Sprintf("%s %s (%s)", fa, by, m.sinceLabel())
			}
		}
		if m.fleetEnabled {
			scope += " · fleet"
		}
		body = append(body, " "+pal.yellow+"Loading "+scope+"..."+pal.reset)
	} else if len(rep.Rows) == 0 {
		if m.refreshingUsage {
			body = append(body, " "+pal.yellow+"Loading token usage..."+pal.reset)
		} else {
			body = append(body, " "+pal.dim+"No token usage found in this window."+pal.reset)
		}
	} else {
		visRows := max(1, bodyH-2) // header + totals line
		m.clampScroll(tuiTabUsage, len(rep.Rows), visRows)
		start := m.scroll[tuiTabUsage]
		end := min(len(rep.Rows), start+visRows)
		m.layout.setList(tuiTabUsage, bodyStartRow+2, start, end-start)
		totTok := max(int64(1), rep.Totals.Total)

		if compact {
			keyW := max(8, innerW-20)
			if innerW >= 50 {
				keyW = max(10, innerW-27)
				body = append(body, pal.bold+fmt.Sprintf(" %-*s %8s %6s %9s", keyW, strings.ToUpper(by), "TOTAL", "TURNS", "COST")+pal.reset)
			} else {
				body = append(body, pal.bold+fmt.Sprintf(" %-*s %8s %9s", keyW, strings.ToUpper(by), "TOTAL", "COST")+pal.reset)
			}
			for i := start; i < end; i++ {
				r := rep.Rows[i]
				var line string
				if innerW >= 50 {
					line = fmt.Sprintf(" %-*s %8s %6d %9s", keyW, truncateRunes(r.Key, keyW), humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced))
				} else {
					line = fmt.Sprintf(" %-*s %8s %9s", keyW, truncateRunes(r.Key, keyW), humanTokens(r.Total), humanCost(r.Cost, r.Unpriced))
				}
				line = tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal)
				body = append(body, line)
			}
			t := rep.Totals
			if innerW >= 50 {
				body = append(body, fmt.Sprintf(" %s%-*s %8s %6d %9s%s", pal.bold, keyW, "TOTAL", humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced), pal.reset))
			} else {
				body = append(body, fmt.Sprintf(" %s%-*s %8s %9s%s", pal.bold, keyW, "TOTAL", humanTokens(t.Total), humanCost(t.Cost, t.Unpriced), pal.reset))
			}
		} else {
			keyNeed := 18
			for i := start; i < end; i++ {
				if l := utf8.RuneCountInString(rep.Rows[i].Key); l > keyNeed {
					keyNeed = l
				}
			}
			// Fixed numeric cols: 1 + 8 + 1 + 8 + 1 + 9 + 1 + 9 + 1 + 9 + 1 + 7 + 1 + 9 = 66
			keyW := min(max(26, keyNeed), max(22, innerW-70))
			barW := 0
			if rem := innerW - keyW - 69; rem >= 8 {
				barW = min(24, rem)
			}
			hdr := fmt.Sprintf(" %-*s %8s %8s %9s %9s %9s %7s %9s",
				keyW, strings.ToUpper(by), "INPUT", "OUTPUT", "CACHE_R", "CACHE_W", "TOTAL", "TURNS", "EST_COST")
			if barW > 0 {
				hdr += "  SHARE"
			}
			body = append(body, pal.bold+hdr+pal.reset)
			for i := start; i < end; i++ {
				r := rep.Rows[i]
				line := fmt.Sprintf(" %-*s %8s %8s %9s %9s %9s %7d %9s",
					keyW, truncateRunes(r.Key, keyW),
					humanTokens(r.Input), humanTokens(r.Output),
					humanTokens(r.CacheRead), humanTokens(r.CacheWrite),
					humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced))
				if barW > 0 {
					line += "  " + tuiMeter(float64(r.Total)/float64(totTok), barW, pal, false)
				}
				line = tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal)
				body = append(body, line)
			}
			t := rep.Totals
			body = append(body, fmt.Sprintf(" %s%-*s %8s %8s %9s %9s %9s %7d %9s%s",
				pal.bold, keyW, "TOTAL",
				humanTokens(t.Input), humanTokens(t.Output),
				humanTokens(t.CacheRead), humanTokens(t.CacheWrite),
				humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced), pal.reset))
		}
	}

	out := tuiBox(title, right, body, width, pal)

	if showTrend && height-len(out) >= 7 {
		trendPending := pending && (len(daily) == 0 || m.snap.usageAgent != m.filterAgent() || m.snap.usageFleet != m.fleetEnabled)
		if trendPending {
			tLines := []string{" " + pal.yellow + "Loading 30-day daily trend..." + pal.reset}
			out = append(out, tuiBox("30-Day Daily Trend", "loading...", tLines, width, pal)...)
		} else if len(daily) > 0 {
			inspectExtra := 0
			if selDayIdx >= 0 {
				inspectExtra = 1
			}
			chartH := min(5, max(3, height-len(out)-2-inspectExtra))
			byCost := m.chartByCost && m.snap.allAnalytics.Window30dHasCost
			mode := "cost"
			if !byCost {
				mode = "tokens"
			}
			chartRight := fmt.Sprintf("%s (c:toggle) │ 30d: %s %s",
				mode, humanTokens(m.snap.allAnalytics.Window30dTokens),
				humanCost(func() *float64 {
					if !m.snap.allAnalytics.Window30dHasCost {
						return nil
					}
					c := m.snap.allAnalytics.Window30dCost
					return &c
				}(), false))
			if m.snap.storage != nil && m.snap.storage.HumanBytes != "" {
				chartRight += " │ disk " + m.snap.storage.HumanBytes
			}
			if selDayIdx < 0 && innerW >= 90 {
				chartRight = "hover/click or [/] day │ " + chartRight
			}
			chartTopRow := bodyStartRow + len(out) + 1
			chartLines, prefixW, plotW := RenderDailyBarChartWithCursor(daily, byCost, max(24, innerW), chartH, selDayIdx, pal)
			if plotW > 0 {
				m.layout.setChart(chartTopRow, chartTopRow+len(chartLines)-1, 2+prefixW, plotW, len(daily))
			}
			if selDayIdx >= 0 {
				chartLines = append(chartLines, FormatDailyInspectLine(daily[selDayIdx], m.trendPinned, max(24, innerW), pal))
			}
			out = append(out, tuiBox("30-Day Daily Trend", chartRight, chartLines, width, pal)...)
		}
	}

	if !pending && m.detailOpen[tuiTabUsage] && len(rep.Rows) > 0 && height-len(out) >= 4 {
		idx := min(m.cursor[tuiTabUsage], len(rep.Rows)-1)
		r := rep.Rows[idx]
		share := 100.0 * float64(r.Total) / float64(max(int64(1), rep.Totals.Total))
		cacheDenom := r.Input + r.CacheRead + r.CacheWrite
		cacheHit := 0.0
		if cacheDenom > 0 {
			cacheHit = 100.0 * float64(r.CacheRead) / float64(cacheDenom)
		}
		perM := "-"
		if r.Cost != nil && r.Total > 0 {
			perM = fmt.Sprintf("$%.2f/MTok", *r.Cost/(float64(r.Total)/1e6))
		}
		dLines := []string{
			fmt.Sprintf(" %sKey:%s %s  (%s%.1f%% of window%s)", pal.bold, pal.reset, r.Key, pal.dim, share, pal.reset),
			fmt.Sprintf(" In: %s  Out: %s  CacheR: %s  CacheW: %s",
				humanTokens(r.Input), humanTokens(r.Output), humanTokens(r.CacheRead), humanTokens(r.CacheWrite)),
			fmt.Sprintf(" Turns: %d  CacheHit: %.1f%%  Cost: %s (%s)",
				r.Turns, cacheHit, humanCost(r.Cost, r.Unpriced), perM),
		}
		if r.Unpriced {
			dLines = append(dLines, " "+pal.yellow+"Unpriced model: add rates in ~/.config/agent-coord/prices.toml"+pal.reset)
		}
		out = append(out, tuiBox("Usage Details", "Esc: close", dLines, width, pal)...)
	}

	if m.showBedside && height-len(out) >= 4 {
		var bLines []string
		bRight := ""
		if m.snap.bedsideErr != "" {
			bLines = append(bLines, " "+pal.red+m.snap.bedsideErr+pal.reset)
		} else if len(m.snap.bedsideRows) == 0 {
			bLines = append(bLines, " "+pal.dim+"No bedside data loaded."+pal.reset)
		} else {
			if m.snap.bedsideDS != nil {
				bRight = fmt.Sprintf("%d buckets", m.snap.bedsideDS.BucketCount)
			}
			if compact {
				bLines = append(bLines, fmt.Sprintf(" %s%-8s %8s %8s %7s%s", pal.bold, "AGENT", "AC", "BEDSIDE", "DELTA", pal.reset))
				for _, r := range m.snap.bedsideRows {
					delta := "-"
					if r.DeltaPct != nil {
						delta = fmt.Sprintf("%+.1f%%", *r.DeltaPct)
					}
					bLines = append(bLines, fmt.Sprintf(" %-8s %8s %8s %7s",
						truncateRunes(r.Agent, 8), humanTokens(r.CoordTotal), humanTokens(r.BedsideTotal), delta))
				}
			} else {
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
		}
		out = append(out, tuiBox("Bedside Parity ("+m.sinceLabel()+")", bRight, bLines, width, pal)...)
	}
	return out
}

func (m *tuiModel) renderUsageByPR(width, height, bodyStartRow int, pal tuiPalette) []string {
	prs := m.snap.linked.PRs
	innerW := width - 4
	compact := width < 80
	detailH := 0
	if m.detailOpen[tuiTabUsage] && len(prs) > 0 && height >= 14 {
		detailH = 6
	}
	listH := height - detailH

	var body []string
	pending := !m.snap.loadedUsage || m.usagePending
	if pending {
		body = append(body, " "+pal.yellow+"Loading linked PRs ("+m.sinceLabel()+")..."+pal.reset)
	} else if len(prs) == 0 {
		if m.refreshingUsage {
			body = append(body, " "+pal.yellow+"Loading linked PRs..."+pal.reset)
		} else {
			body = append(body, " "+pal.dim+"No linked PRs in "+m.sinceLabel()+"."+pal.reset)
		}
	} else {
		visRows := max(1, listH-3)
		m.clampScroll(tuiTabUsage, len(prs), visRows)
		start := m.scroll[tuiTabUsage]
		end := min(len(prs), start+visRows)
		m.layout.setList(tuiTabUsage, bodyStartRow+2, start, end-start)
		if compact {
			prW := max(10, innerW-20)
			body = append(body, fmt.Sprintf(" %s%-*s %8s %9s%s", pal.bold, prW, "PR", "TOKENS", "COST", pal.reset))
			for i := start; i < end; i++ {
				p := prs[i]
				line := fmt.Sprintf(" %-*s %8s %9s", prW, truncateRunes(p.Key, prW),
					humanTokens(p.Usage.Total()), humanCost(p.Usage.Cost, false))
				line = tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal)
				body = append(body, line)
			}
		} else {
			body = append(body, fmt.Sprintf(" %s%-22s %-10s %4s %4s %9s %9s %5s %6s %5s  %s%s",
				pal.bold, "PR", "STAGE", "SES", "SUB", "TOKENS", "EST_COST", "JOBS", "CORE_H", "CERTS", "TITLE", pal.reset))
			for i := start; i < end; i++ {
				p := prs[i]
				stage := firstNonEmpty(p.Stage, "-")
				line := fmt.Sprintf(" %-22s %-10s %4d %4d %9s %9s %5d %6.2f %5d  %s",
					truncateRunes(p.Key, 22), truncateRunes(stage, 10),
					p.SessionCount, p.SubagentCount,
					humanTokens(p.Usage.Total()), humanCost(p.Usage.Cost, false),
					p.CoordJobCount, p.CoordCoreSec/3600, p.PRCoordCerts,
					truncateRunes(p.Title, max(10, innerW-84)))
				line = tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal)
				body = append(body, line)
			}
		}
	}
	out := tuiBox("Usage by PR ("+m.sinceLabel()+")", fmt.Sprintf("%d PRs", len(prs)), body, width, pal)
	if detailH > 0 && len(prs) > 0 {
		p := prs[min(m.cursor[tuiTabUsage], len(prs)-1)]
		dLines := []string{
			fmt.Sprintf(" %sPR:%s %s  %sStage:%s %s", pal.bold, pal.reset, p.Key, pal.bold, pal.reset, firstNonEmpty(p.Stage, "-")),
			fmt.Sprintf(" %sTitle:%s %s", pal.bold, pal.reset, firstNonEmpty(p.Title, "-")),
			fmt.Sprintf(" Sessions: %d (+%d sub)  Tokens: %s (%s)  Jobs: %d (%.2f core-h)  Certs: %d",
				p.SessionCount, p.SubagentCount, humanTokens(p.Usage.Total()), humanCost(p.Usage.Cost, false),
				p.CoordJobCount, p.CoordCoreSec/3600, p.PRCoordCerts),
		}
		out = append(out, tuiBox("PR Details", "Esc: close", dLines, width, pal)...)
	}
	return out
}

// ---------------------------------------------------------------- Sessions tab

func (m *tuiModel) renderSessions(width, height, bodyStartRow int, pal tuiPalette) []string {
	sessions := m.snap.linked.Sessions
	innerW := width - 4
	compact := width < 84
	detailH := 0
	if m.detailOpen[tuiTabSessions] && len(sessions) > 0 && height >= 14 {
		detailH = min(10, height/2)
	}
	listBoxH := height - detailH

	var body []string
	if len(sessions) == 0 {
		if !m.snap.loadedUsage || m.refreshingUsage {
			body = append(body, " "+pal.dim+"Loading linked sessions..."+pal.reset)
		} else {
			body = append(body, " "+pal.dim+"No linked sessions in "+m.sinceLabel()+"."+pal.reset)
		}
	} else {
		visRows := max(1, listBoxH-3)
		m.clampScroll(tuiTabSessions, len(sessions), visRows)
		start := m.scroll[tuiTabSessions]
		end := min(len(sessions), start+visRows)
		m.layout.setList(tuiTabSessions, bodyStartRow+2, start, end-start)

		if compact {
			repoW := max(8, innerW-26)
			body = append(body, fmt.Sprintf(" %s%-6s %-*s %8s %8s%s", pal.bold, "AGT", repoW, "REPO", "TOTAL", "COST", pal.reset))
			for i := start; i < end; i++ {
				s := sessions[i]
				repo := s.Repo
				if s.SubagentCount > 0 {
					repo += fmt.Sprintf("+%d", s.SubagentCount)
				}
				line := fmt.Sprintf(" %-6s %-*s %8s %8s",
					truncateRunes(s.Kind, 6), repoW, truncateRunes(repo, repoW),
					humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false))
				line = tuiSelectRow(line, i == m.cursor[tuiTabSessions], pal)
				body = append(body, line)
			}
		} else {
			kindW, repoNeed, modelNeed := 8, 18, 20
			for i := start; i < end; i++ {
				s := sessions[i]
				if l := utf8.RuneCountInString(s.Kind); l > kindW {
					kindW = l
				}
				if l := utf8.RuneCountInString(s.Repo); l > repoNeed {
					repoNeed = l
				}
				if l := utf8.RuneCountInString(s.Model); l > modelNeed {
					modelNeed = l
				}
			}
			kindW = min(kindW, 14)
			// Fixed numeric cols: lead(1)+kind+1+repo+1+model+1+subs(4)+1+tot(9)+1+cost(9)+1+jobs(6)+1+core(7)+2+extra
			fixed := 1 + kindW + 1 + 1 + 1 + 4 + 1 + 9 + 1 + 9 + 1 + 6 + 1 + 7 + 2
			avail := max(44, innerW-fixed)
			repoW := min(max(18, repoNeed), min(34, max(18, avail/3)))
			modelW := min(max(20, modelNeed), min(28, max(18, (avail-repoW)/2)))
			extraW := max(12, avail-repoW-modelW)

			body = append(body, fmt.Sprintf(" %s%-*s %-*s %-*s %4s %9s %9s %6s %7s  %s%s",
				pal.bold, kindW, "AGENT", repoW, "REPO", modelW, "MODEL", "SUBS", "TOTAL", "EST_COST", "JOBS", "CORE_H", "PRS / SESSION", pal.reset))
			for i := start; i < end; i++ {
				s := sessions[i]
				extra := s.Session
				if extraW < 36 && len(extra) > 12 {
					extra = extra[:12]
				}
				if len(s.LinkedPRs) > 0 {
					shortID := s.Session
					if len(shortID) > 12 {
						shortID = shortID[:12]
					}
					extra = strings.Join(s.LinkedPRs, ",") + " (" + shortID + ")"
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
				line := fmt.Sprintf(" %-*s %-*s %-*s %4d %9s %9s %6s %7s  %s",
					kindW, truncateRunes(s.Kind, kindW), repoW, truncateRunes(s.Repo, repoW),
					modelW, truncateRunes(s.Model, modelW),
					s.SubagentCount, humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false),
					jobsStr, coreStr, truncateRunes(extra, extraW))
				line = tuiSelectRow(line, i == m.cursor[tuiTabSessions], pal)
				body = append(body, line)
			}
		}
	}
	title := "Linked Sessions (" + m.sinceLabel() + ")"
	if !compact {
		title = "Linked Sessions, Subagents, Jobs & PRs (" + m.sinceLabel() + ")"
	}
	out := tuiBox(title, fmt.Sprintf("%d sessions", len(sessions)), body, width, pal)

	if detailH > 0 && len(sessions) > 0 {
		idx := min(m.cursor[tuiTabSessions], len(sessions)-1)
		s := sessions[idx]
		var dLines []string
		span := ""
		if s.FirstTS > 0 {
			span = fmt.Sprintf("%s -> %s", time.Unix(s.FirstTS, 0).Format("01-02 15:04"), time.Unix(s.LastTS, 0).Format("15:04"))
		}
		if compact {
			dLines = append(dLines, fmt.Sprintf(" %s %s  br:%s", s.Kind, truncateRunes(s.Model, max(10, innerW-18)), firstNonEmpty(s.Branch, "-")))
			dLines = append(dLines, fmt.Sprintf(" Own:%s  Sub(%d):%s  Tot:%s",
				humanTokens(s.OwnUsage.Total()), s.SubagentCount, humanTokens(s.SubagentUsage.Total()), humanTokens(s.TotalUsage.Total())))
			dLines = append(dLines, fmt.Sprintf(" Cost:%s  Jobs:%d (%.1fh)  %s",
				humanCost(s.TotalUsage.Cost, false), s.CoordJobCount, s.CoordCoreSec/3600, span))
		} else {
			dLines = append(dLines, fmt.Sprintf(" %sSession:%s %s  %sBranch:%s %s  %sSpan:%s %s",
				pal.bold, pal.reset, s.Session, pal.bold, pal.reset, firstNonEmpty(s.Branch, "-"), pal.bold, pal.reset, firstNonEmpty(span, "-")))
			dLines = append(dLines, fmt.Sprintf(" %sOwn:%s %s (%s)   %sSubagents (%d):%s %s (%s)   %sTotal:%s %s (%s)",
				pal.bold, pal.reset, humanTokens(s.OwnUsage.Total()), humanCost(s.OwnUsage.Cost, false),
				pal.bold, s.SubagentCount, pal.reset, humanTokens(s.SubagentUsage.Total()), humanCost(s.SubagentUsage.Cost, false),
				pal.bold, pal.reset, humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false)))
		}
		if len(s.LinkedPRs) > 0 {
			dLines = append(dLines, " "+pal.bold+"PRs:"+pal.reset+" "+strings.Join(s.LinkedPRs, ", "))
		}
		if len(s.Subagents) > 0 {
			dLines = append(dLines, " "+pal.bold+"Subagents:"+pal.reset)
			for i, sub := range s.Subagents {
				if i >= 2 {
					dLines = append(dLines, fmt.Sprintf("   %s... +%d more%s", pal.dim, len(s.Subagents)-2, pal.reset))
					break
				}
				dLines = append(dLines, fmt.Sprintf("   └─ %-12s %-18s %8s %8s",
					truncateRunes(sub.Session, 12), truncateRunes(sub.Model, 18),
					humanTokens(sub.Usage.Total()), humanCost(sub.Usage.Cost, false)))
			}
		}
		if len(s.CoordJobs) > 0 {
			dLines = append(dLines, " "+pal.bold+"Coord Jobs:"+pal.reset)
			for i, j := range s.CoordJobs {
				if i >= 2 {
					dLines = append(dLines, fmt.Sprintf("   %s... +%d more%s", pal.dim, len(s.CoordJobs)-2, pal.reset))
					break
				}
				dLines = append(dLines, fmt.Sprintf("   • %-7s %4.1fc %5s %5.0fs  %s",
					j.ID, j.Cores, human(float64(j.Mem)), j.RunSec, truncateRunes(j.Label, max(10, innerW-36))))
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

func (m *tuiModel) renderQuotas(width, height, bodyStartRow int, pal tuiPalette) []string {
	innerW := width - 4
	compact := width < 86

	type qRow struct {
		acct   AccountQuota
		win    QuotaWindow
		hasWin bool
		winLbl string
	}
	var flat []qRow
	for _, q := range m.snap.quotas {
		if len(q.Windows) == 0 {
			flat = append(flat, qRow{acct: q})
			continue
		}
		for _, w := range q.Windows {
			winName := w.Name
			if w.Group != "" {
				winName = w.Group + "/" + w.Name
			}
			flat = append(flat, qRow{acct: q, win: w, hasWin: true, winLbl: winName})
		}
	}

	detailH := 0
	if m.detailOpen[tuiTabQuotas] && len(flat) > 0 && height >= 14 {
		detailH = min(13, height/2)
	}
	creditsH := 0
	if !m.detailOpen[tuiTabQuotas] && m.snap.orgCredits != nil && len(m.snap.orgCredits.Accounts) > 0 {
		need := len(m.snap.orgCredits.Accounts) + 3 // border(2) + header(1) + rows
		if compact {
			need = len(m.snap.orgCredits.Accounts) + 2
		}
		if height-need >= 8 {
			creditsH = min(need, max(5, height/3))
		}
	}
	listH := height - detailH - creditsH

	var body []string
	stale := m.quotaIsStale()
	ageStr := tuiFormatAge(m.quotaAgeSec())
	if len(flat) == 0 {
		if !m.snap.loadedQuotas || m.refreshingQuota {
			body = append(body, " "+pal.yellow+"Loading live quotas..."+pal.reset)
		} else {
			body = append(body, " "+pal.dim+"No quota data cached yet. Press R to probe live accounts."+pal.reset)
		}
	} else {
		bannerLines := 0
		if stale {
			bannerLines = 1
			if m.refreshingQuota {
				if compact {
					body = append(body, " "+pal.yellow+"Loading live quotas..."+pal.reset+" "+pal.dim+"(stale "+ageStr+")"+pal.reset)
				} else {
					body = append(body, " "+pal.yellow+"Loading live quotas..."+pal.reset+" "+pal.dim+"(showing dimmed stale cache from "+ageStr+" ago)"+pal.reset)
				}
			} else {
				if compact {
					body = append(body, " "+pal.yellow+"Stale cache ("+ageStr+" old)"+pal.reset+pal.dim+" · R"+pal.reset)
				} else {
					body = append(body, " "+pal.yellow+"Stale quota cache ("+ageStr+" old)"+pal.reset+pal.dim+" — press R to probe live accounts"+pal.reset)
				}
			}
		}
		visRows := max(1, listH-3-bannerLines)
		m.clampScroll(tuiTabQuotas, len(flat), visRows)
		start := m.scroll[tuiTabQuotas]
		end := min(len(flat), start+visRows)
		m.layout.setList(tuiTabQuotas, bodyStartRow+2+bannerLines, start, end-start)

		if compact {
			barW := min(10, max(5, innerW-28))
			winW := max(8, innerW-barW-16)
			body = append(body, fmt.Sprintf(" %s%-7s %-*s %-*s %5s%s", pal.bold, "PROV", winW, "WINDOW", barW, "REM", "PCT", pal.reset))
			for i := start; i < end; i++ {
				r := flat[i]
				var line string
				if !r.hasWin {
					status := firstNonEmpty(r.acct.Plan, r.acct.Source)
					if r.acct.Error != "" {
						if stale {
							status = r.acct.Error
						} else {
							status = pal.red + r.acct.Error + pal.reset
						}
					}
					line = fmt.Sprintf(" %-7s %s", truncateRunes(r.acct.Provider, 7), truncateRunes(status, max(8, innerW-10)))
				} else if r.win.Unlimited {
					bar := pal.green + strings.Repeat("█", barW) + pal.reset
					if stale {
						bar = tuiStaleMeter(1.0, barW, pal)
					}
					line = fmt.Sprintf(" %-7s %-*s %s unlim", truncateRunes(r.acct.Provider, 7),
						winW, tuiCompactWindow(r.winLbl, winW), bar)
				} else {
					meter := tuiMeter(r.win.Remaining/100.0, barW, pal, true)
					if stale {
						meter = tuiStaleMeter(r.win.Remaining/100.0, barW, pal)
					}
					line = fmt.Sprintf(" %-7s %-*s %s %4.0f%%", truncateRunes(r.acct.Provider, 7),
						winW, tuiCompactWindow(r.winLbl, winW), meter, r.win.Remaining)
				}
				if stale {
					line = pal.dim + stripANSI(line) + pal.reset
				}
				line = tuiSelectRow(line, i == m.cursor[tuiTabQuotas], pal)
				body = append(body, line)
			}
		} else {
			// Measure actual visible column needs so wide terminals don't truncate
			// window names like "Claude and GPT models/weekly" when space is free.
			provW, acctW, planW, winNeed, srcW := 8, 7, 4, 18, 6
			for _, r := range flat {
				if l := utf8.RuneCountInString(r.acct.Provider); l > provW {
					provW = l
				}
				acctName := firstNonEmpty(r.acct.Name, r.acct.Account)
				if l := utf8.RuneCountInString(acctName); l > acctW {
					acctW = l
				}
				plan := firstNonEmpty(r.acct.Plan, "-")
				if l := utf8.RuneCountInString(plan); l > planW {
					planW = l
				}
				if l := utf8.RuneCountInString(r.winLbl); l > winNeed {
					winNeed = l
				}
				if l := utf8.RuneCountInString(r.acct.Source); l > srcW {
					srcW = l
				}
			}
			provW = min(provW, 12)
			acctW = min(acctW, 16)
			planW = min(planW, 14)
			srcW = min(srcW, 16)

			showPace := innerW >= 104
			paceW := 0
			resetW := 12
			if showPace {
				paceW = 22
				resetW = 10
			}
			// Fixed overhead: leading space + spaces between columns + pct(7) + resetW + srcW + paceW.
			fixed := 1 + provW + 1 + acctW + 1 + planW + 1 + 1 + 7 + 2 + resetW + 1 + srcW
			if showPace {
				fixed += paceW + 1
			}
			avail := max(26, innerW-fixed)
			barW := min(20, max(10, avail/3))
			winW := min(max(24, winNeed), max(16, avail-barW))
			if barW = min(22, max(10, avail-winW)); barW < 10 {
				barW = 10
				winW = max(16, avail-barW)
			}
			if showPace {
				if spare := avail - winW - barW; spare > 0 {
					paceW = min(30, paceW+spare)
				}
				body = append(body, fmt.Sprintf(" %s%-*s %-*s %-*s %-*s %-*s %7s  %-*s %-*s %s%s",
					pal.bold, provW, "PROVIDER", acctW, "ACCOUNT", planW, "PLAN", winW, "WINDOW",
					barW, "REMAINING", "PCT", resetW, "RESETS", paceW, "PACE", "SOURCE", pal.reset))
			} else {
				body = append(body, fmt.Sprintf(" %s%-*s %-*s %-*s %-*s %-*s %7s  %-*s %s%s",
					pal.bold, provW, "PROVIDER", acctW, "ACCOUNT", planW, "PLAN", winW, "WINDOW",
					barW, "REMAINING", "PCT", resetW, "RESETS", "SOURCE", pal.reset))
			}
			for i := start; i < end; i++ {
				r := flat[i]
				plan := firstNonEmpty(r.acct.Plan, "-")
				acctName := firstNonEmpty(r.acct.Name, r.acct.Account)
				srcLbl := r.acct.Source
				if stale && srcLbl != "" && !strings.HasPrefix(srcLbl, "stale") {
					srcLbl = "stale"
				}
				var line string
				if !r.hasWin {
					status := srcLbl
					if r.acct.Error != "" {
						if stale {
							status = r.acct.Error
						} else {
							status = pal.red + r.acct.Error + pal.reset
						}
					} else if r.acct.Note != "" {
						status = pal.dim + r.acct.Note + pal.reset
					}
					line = fmt.Sprintf(" %-*s %-*s %-*s %s",
						provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
						planW, truncateRunes(plan, planW),
						truncateRunes(status, max(20, innerW-provW-acctW-planW-5)))
				} else if showPace {
					paceCol := tuiFit(tuiPaceBadge(r.win, paceW, pal), paceW)
					if stale {
						paceTxt := firstNonEmpty(r.win.PaceText, "-")
						paceCol = tuiFit(pal.dim+truncateRunes(paceTxt, paceW)+pal.reset, paceW)
					}
					if r.win.Unlimited {
						bar := pal.green + strings.Repeat("█", barW) + pal.reset
						if stale {
							bar = tuiStaleMeter(1.0, barW, pal)
						}
						line = fmt.Sprintf(" %-*s %-*s %-*s %-*s %s %7s  %-*s %s %s",
							provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
							planW, truncateRunes(plan, planW), winW, truncateRunes(r.winLbl, winW),
							bar, "unlim",
							resetW, tuiCountdown(r.win.ResetsAt, m.snap.now), paceCol, pal.dim+srcLbl+pal.reset)
					} else {
						meter := tuiMeter(r.win.Remaining/100.0, barW, pal, true)
						if stale {
							meter = tuiStaleMeter(r.win.Remaining/100.0, barW, pal)
						}
						line = fmt.Sprintf(" %-*s %-*s %-*s %-*s %s %6.1f%%  %-*s %s %s",
							provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
							planW, truncateRunes(plan, planW), winW, truncateRunes(r.winLbl, winW),
							meter, r.win.Remaining,
							resetW, tuiCountdown(r.win.ResetsAt, m.snap.now), paceCol, pal.dim+srcLbl+pal.reset)
					}
				} else if r.win.Unlimited {
					bar := pal.green + strings.Repeat("█", barW) + pal.reset
					if stale {
						bar = tuiStaleMeter(1.0, barW, pal)
					}
					line = fmt.Sprintf(" %-*s %-*s %-*s %-*s %s %7s  %-*s %s",
						provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
						planW, truncateRunes(plan, planW), winW, truncateRunes(r.winLbl, winW),
						bar, "unlim",
						resetW, tuiCountdown(r.win.ResetsAt, m.snap.now), pal.dim+srcLbl+pal.reset)
				} else {
					meter := tuiMeter(r.win.Remaining/100.0, barW, pal, true)
					if stale {
						meter = tuiStaleMeter(r.win.Remaining/100.0, barW, pal)
					}
					line = fmt.Sprintf(" %-*s %-*s %-*s %-*s %s %6.1f%%  %-*s %s",
						provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
						planW, truncateRunes(plan, planW), winW, truncateRunes(r.winLbl, winW),
						meter, r.win.Remaining,
						resetW, tuiCountdown(r.win.ResetsAt, m.snap.now), pal.dim+srcLbl+pal.reset)
				}
				if stale {
					line = pal.dim + stripANSI(line) + pal.reset
				}
				line = tuiSelectRow(line, i == m.cursor[tuiTabQuotas], pal)
				body = append(body, line)
			}
		}
	}
	out := tuiBox("AI Account Quotas", m.quotaRightNote(compact), body, width, pal)

	if detailH > 0 && len(flat) > 0 {
		r := flat[min(m.cursor[tuiTabQuotas], len(flat)-1)]
		q := r.acct
		var dLines []string
		acctLbl := firstNonEmpty(firstNonEmpty(q.Name, q.Account), "default")
		if compact {
			dLines = append(dLines, fmt.Sprintf(" %s (%s)  plan:%s  %s", acctLbl, q.Provider, firstNonEmpty(q.Plan, "-"), firstNonEmpty(q.Status, "-")))
			if r.hasWin {
				dLines = append(dLines, " "+truncateRunes(r.winLbl, innerW-2))
				resetStr := tuiCountdown(r.win.ResetsAt, m.snap.now)
				dLines = append(dLines, fmt.Sprintf(" Rem:%.1f%% Used:%.1f%% (%s)", r.win.Remaining, r.win.Used, resetStr))
				if r.win.PaceText != "" && r.win.PaceText != "unlimited" {
					dLines = append(dLines, " Pace: "+r.win.PaceText)
				}
			}
			if q.Payable != nil && q.Payable.Summary != "" {
				dLines = append(dLines, " Pay: "+q.Payable.Summary)
			}
			if q.Error != "" {
				dLines = append(dLines, " "+pal.red+q.Error+pal.reset)
			} else if q.Note != "" {
				dLines = append(dLines, " "+pal.dim+q.Note+pal.reset)
			} else {
				dLines = append(dLines, fmt.Sprintf(" %sSource:%s %s  %s", pal.dim, pal.reset, firstNonEmpty(q.Source, "-"), tuiFormatUnix(q.FetchedAt)))
			}
		} else {
			dLines = append(dLines, fmt.Sprintf(" %sAccount:%s %s (%s)  %sPlan:%s %s  %sStatus:%s %s  %sSource:%s %s (%s)",
				pal.bold, pal.reset, acctLbl, q.Provider,
				pal.bold, pal.reset, firstNonEmpty(q.Plan, "-"),
				pal.bold, pal.reset, firstNonEmpty(q.Status, "-"),
				pal.bold, pal.reset, firstNonEmpty(q.Source, "-"), tuiFormatUnix(q.FetchedAt)))
			if r.hasWin {
				resetStr := "-"
				if r.win.ResetsAt > 0 {
					resetStr = fmt.Sprintf("%s (%s)", tuiCountdown(r.win.ResetsAt, m.snap.now), time.Unix(r.win.ResetsAt, 0).Format("Mon Jan 02 15:04"))
				}
				dLines = append(dLines, fmt.Sprintf(" %sWindow:%s %s  Used: %.1f%%  Rem: %.1f%%  Elapsed: %.0f%%  Resets: %s",
					pal.bold, pal.reset, r.winLbl, r.win.Used, r.win.Remaining, r.win.ElapsedPct, resetStr))
				if r.win.PaceText != "" {
					res := FormatReserveSummary(r.win, m.snap.now)
					if res != "" && res != r.win.PaceText {
						dLines = append(dLines, fmt.Sprintf(" %sPace / Reserve:%s %s  %s(%s)%s", pal.bold, pal.reset, tuiPaceBadge(r.win, 0, pal), pal.dim, res, pal.reset))
					} else {
						dLines = append(dLines, fmt.Sprintf(" %sPace / Runway:%s %s", pal.bold, pal.reset, tuiPaceBadge(r.win, 0, pal)))
					}
				}
				if r.win.Models != "" {
					dLines = append(dLines, fmt.Sprintf(" %sPool Models:%s %s", pal.bold, pal.reset, r.win.Models))
				}
			}
			if q.Payable != nil && q.Payable.Summary != "" {
				dLines = append(dLines, fmt.Sprintf(" %sPayable / Reserve:%s %s", pal.bold, pal.reset, q.Payable.Summary))
			}
			if q.ResetCredits != nil && q.ResetCredits.Summary != "" {
				badge := FormatResetCreditsBadge(q.ResetCredits, m.snap.now)
				summary := q.ResetCredits.Summary
				if badge != "" && !strings.Contains(summary, badge) {
					summary += " (" + badge + ")"
				}
				dLines = append(dLines, fmt.Sprintf(" %sReset Credits:%s %s", pal.bold, pal.reset, summary))
			}
			if m.snap.orgCredits != nil {
				for _, oc := range m.snap.orgCredits.Accounts {
					if oc.Provider == q.Provider && oc.PlanExpiresAt > 0 {
						dLines = append(dLines, " "+pal.dim+FormatPlanExpiry(oc.PlanExpiresAt)+pal.reset)
						break
					}
				}
			}
			if pa, ok := m.snap.provAnalytics[q.Provider]; ok && pa.Window30dTokens > 0 {
				spark := RenderSparkline(pa.Daily, m.chartByCost && pa.Window30dHasCost, min(30, max(12, innerW-48)))
				dLines = append(dLines, fmt.Sprintf(" %s30d:%s %s (%s)  Today: %s  %s",
					pal.bold, pal.reset, humanTokens(pa.Window30dTokens),
					humanCost(func() *float64 {
						if !pa.Window30dHasCost {
							return nil
						}
						c := pa.Window30dCost
						return &c
					}(), false),
					humanTokens(pa.Today.Tokens), pal.cyan+spark+pal.reset))
				if len(pa.RecentWindows) > 0 {
					var wparts []string
					for i, rw := range pa.RecentWindows {
						if i >= 3 {
							break
						}
						lbl := rw.Label
						if lbl == "Current window" {
							lbl = "Cur"
						} else if lbl == "Previous window" {
							lbl = "Prev"
						} else if lbl == "2 windows ago" {
							lbl = "-2w"
						}
						if rw.HasCost {
							wparts = append(wparts, fmt.Sprintf("%s:$%.0f(%s)", lbl, rw.Cost, humanTokens(rw.Tokens)))
						} else {
							wparts = append(wparts, fmt.Sprintf("%s:%s", lbl, humanTokens(rw.Tokens)))
						}
					}
					dLines = append(dLines, fmt.Sprintf(" %sWindows:%s %s", pal.bold, pal.reset, strings.Join(wparts, "  ")))
				}
				if len(pa.TopProjects) > 0 {
					var pparts []string
					for i, proj := range pa.TopProjects {
						if i >= 3 {
							break
						}
						pparts = append(pparts, fmt.Sprintf("%s %.0f%%", proj.Repo, proj.SharePct))
					}
					dLines = append(dLines, fmt.Sprintf(" %sTop Projects:%s %s", pal.bold, pal.reset, strings.Join(pparts, " │ ")))
				}
			}
			if len(q.Breakdown) > 0 {
				var parts []string
				for _, b := range q.Breakdown {
					parts = append(parts, fmt.Sprintf("%s %.0f%%", b.Name, b.Percent))
				}
				dLines = append(dLines, fmt.Sprintf(" %sBreakdown:%s %s", pal.bold, pal.reset, strings.Join(parts, " │ ")))
			}
			if q.Note != "" {
				dLines = append(dLines, " "+pal.dim+"Note: "+q.Note+pal.reset)
			}
			if q.Error != "" {
				dLines = append(dLines, " "+pal.red+"Error: "+q.Error+pal.reset)
			}
		}
		maxD := max(1, detailH-2)
		if len(dLines) > maxD {
			dLines = dLines[:maxD]
		}
		note := "Esc: close │ R: refresh"
		if compact {
			note = "Esc:close"
		}
		out = append(out, tuiBox("Quota Details", note, dLines, width, pal)...)
	}
	if creditsH > 0 && m.snap.orgCredits != nil && height-len(out) >= 4 {
		cLines := BuildOrgCreditsTUILines(*m.snap.orgCredits, innerW, pal, m.snap.now)
		maxC := max(1, height-len(out)-2)
		if len(cLines) > maxC {
			cLines = cLines[:maxC]
		}
		cRight := ""
		if m.snap.orgCredits.TotalUsedUSD > 0 || m.snap.orgCredits.TotalRemUSD > 0 {
			cRight = fmt.Sprintf("used $%.2f │ rem $%.2f", m.snap.orgCredits.TotalUsedUSD, m.snap.orgCredits.TotalRemUSD)
		}
		out = append(out, tuiBox("Org & Extra Credits", cRight, cLines, width, pal)...)
	}
	return out
}

// ---------------------------------------------------------------- Leases tab

func (m *tuiModel) renderLeases(width, height, bodyStartRow int, pal tuiPalette) []string {
	innerW := width - 4
	compact := width < 80
	var out []string
	out = append(out, tuiBox("Host Capacity", m.hostRightNote(compact), m.buildHostSummaryLines(innerW, pal), width, pal)...)

	leases := tuiMapSlice(m.snap.status, "leases")
	waiting := tuiMapSlice(m.snap.status, "queue")
	locks := tuiLocks(m.snap.status)
	recent := m.snap.recentJobs

	type lRow struct {
		state string
		m     map[string]any
		job   *TuiJobSummary
	}
	var all []lRow
	for _, l := range leases {
		all = append(all, lRow{state: "HELD", m: l})
	}
	for _, w := range waiting {
		all = append(all, lRow{state: "WAIT", m: w})
	}
	for i := range recent {
		j := recent[i]
		all = append(all, lRow{state: j.State, job: &j})
	}

	detailH := 0
	if m.detailOpen[tuiTabLeases] && len(all) > 0 && height-len(out) >= 12 {
		detailH = 6
	}
	lockH := 0
	if len(locks) > 0 && height-len(out)-detailH >= 9 {
		lockH = min(4, len(locks)+2)
	}
	rem := max(4, height-len(out)-detailH-lockH)

	var rows []string
	if len(all) == 0 {
		if !m.snap.loadedStatus || !m.snap.loadedUsage {
			rows = append(rows, " "+pal.dim+"Loading leases, queue & recent jobs..."+pal.reset)
		} else {
			rows = append(rows, " "+pal.dim+"No active leases or recent completed jobs."+pal.reset)
		}
	} else {
		visRows := max(1, rem-3)
		m.clampScroll(tuiTabLeases, len(all), visRows)
		start := m.scroll[tuiTabLeases]
		end := min(len(all), start+visRows)
		m.layout.setList(tuiTabLeases, bodyStartRow+len(out)+2, start, end-start)
		if compact {
			lblW := max(8, innerW-23)
			rows = append(rows, fmt.Sprintf(" %s%-4s %-6s %4s %5s %s%s", pal.bold, "ST", "ID", "CPU", "MEM", "LABEL", pal.reset))
			for i := start; i < end; i++ {
				item := all[i]
				var id, label, memStr string
				var cores float64
				stClr := pal.green
				if item.job != nil {
					id, label, cores = item.job.ID, item.job.Label, item.job.ResCores
					if item.job.MemPeakBytes > 0 {
						memStr = human(float64(item.job.MemPeakBytes))
					} else {
						memStr = human(float64(item.job.ResMemBytes))
					}
					switch item.state {
					case "OOM", "FAIL":
						stClr = pal.red
					default:
						stClr = pal.dim
					}
				} else {
					l := item.m
					id, label, cores, memStr = str(l["id"]), str(l["label"]), fv(l["cores"]), human(fv(l["mem"]))
					if item.state == "WAIT" {
						stClr = pal.yellow
					}
				}
				line := fmt.Sprintf(" %s%-4s%s %-6s %3.0fc %5s %s",
					stClr, truncateRunes(item.state, 4), pal.reset, truncateRunes(id, 6),
					cores, memStr, truncateRunes(label, lblW))
				line = tuiSelectRow(line, i == m.cursor[tuiTabLeases], pal)
				rows = append(rows, line)
			}
		} else {
			rows = append(rows, fmt.Sprintf(" %s%-5s %-8s %-14s %6s %7s %7s %7s %-16s %s%s",
				pal.bold, "STATE", "ID", "AGENT", "CORES", "MEM_PK", "WALL", "ENERGY", "REPO / PROJECT", "LABEL", pal.reset))
			for i := start; i < end; i++ {
				item := all[i]
				var id, agent, proj, label, memStr, wallStr, energyStr string
				var cores float64
				stClr := pal.green
				if item.job != nil {
					j := item.job
					id, agent, proj, label = j.ID, j.Agent, j.Repo, j.Label
					cores = j.CoresMax
					if cores <= 0 {
						cores = j.ResCores
					}
					if j.MemPeakBytes > 0 {
						memStr = human(float64(j.MemPeakBytes))
					} else if j.ResMemBytes > 0 {
						memStr = human(float64(j.ResMemBytes))
					} else {
						memStr = "-"
					}
					wallStr = formatCompactDuration(int64(j.WallSec))
					if j.EnergyTotalWh > 0 {
						energyStr = fmt.Sprintf("%.2fWh", j.EnergyTotalWh)
					} else {
						energyStr = "-"
					}
					switch item.state {
					case "OOM", "FAIL":
						stClr = pal.red
					default:
						stClr = pal.dim
					}
				} else {
					l := item.m
					id, agent, proj, label = str(l["id"]), str(l["agent"]), str(l["project"]), str(l["label"])
					cores = fv(l["cores"])
					if u := fv(l["mem_used"]); u > 0 {
						memStr = human(u)
					} else {
						memStr = human(fv(l["mem"]))
					}
					if item.state == "WAIT" {
						stClr = pal.yellow
						wallStr = "queued"
					} else if gts := int64(fv(l["granted"])); gts > 0 && m.snap.now > gts {
						wallStr = formatCompactDuration(m.snap.now - gts)
					} else {
						wallStr = "live"
					}
					energyStr = "-"
				}
				line := fmt.Sprintf(" %s%-5s%s %-8s %-14s %5.1fc %7s %7s %7s %-16s %s",
					stClr, truncateRunes(item.state, 5), pal.reset, truncateRunes(id, 8),
					truncateRunes(agent, 14), cores, memStr, wallStr, energyStr,
					truncateRunes(firstNonEmpty(proj, "-"), 16),
					truncateRunes(label, max(10, innerW-84)))
				line = tuiSelectRow(line, i == m.cursor[tuiTabLeases], pal)
				rows = append(rows, line)
			}
		}
	}
	out = append(out, tuiBox("Active Leases & Recent Jobs", fmt.Sprintf("%d held · %d queued · %d recent (%s)", len(leases), len(waiting), len(recent), m.sinceLabel()), rows, width, pal)...)

	if detailH > 0 && len(all) > 0 {
		item := all[min(m.cursor[tuiTabLeases], len(all)-1)]
		if item.m != nil {
			l := item.m
			dLines := []string{
				fmt.Sprintf(" %sID:%s %s (%s)  %sAgent:%s %s  %sProject:%s %s  %sPID:%s %.0f",
					pal.bold, pal.reset, str(l["id"]), item.state,
					pal.bold, pal.reset, str(l["agent"]),
					pal.bold, pal.reset, firstNonEmpty(str(l["project"]), "-"),
					pal.bold, pal.reset, fv(l["pid"])),
				fmt.Sprintf(" %sLabel:%s %s", pal.bold, pal.reset, firstNonEmpty(str(l["label"]), "-")),
				fmt.Sprintf(" Cores: %.1f  MemReq: %s  MemUse: %s  MemPeak: %s",
					fv(l["cores"]), human(fv(l["mem"])), human(fv(l["mem_used"])), human(fv(l["mem_peak"]))),
			}
			if reason := str(l["why"]); reason != "" {
				dLines = append(dLines, " "+pal.yellow+"Waiting: "+reason+pal.reset)
			}
			out = append(out, tuiBox("Lease Details", "Esc: close", dLines, width, pal)...)
		}
	}

	if lockH > 0 && len(locks) > 0 {
		var lkLines []string
		for _, lk := range locks {
			lkLines = append(lkLines, fmt.Sprintf(" %-14s holder=%-12s %s",
				truncateRunes(str(lk["name"]), 14), truncateRunes(str(lk["agent"]), 12),
				truncateRunes(str(lk["reason"]), max(8, innerW-36))))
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

func tuiShortCountdown(resetsAt, now int64) string {
	if resetsAt <= 0 {
		return ""
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	d := resetsAt - now
	if d <= 0 {
		return "now"
	}
	if d < 3600 {
		return fmt.Sprintf("%dm", (d+59)/60)
	}
	if d < 86400 {
		return fmt.Sprintf("%dh", d/3600)
	}
	return fmt.Sprintf("%dd", d/86400)
}

// tuiSelectRow marks a selected table row with a leading bold-accent triangle
// (▸) and highlights its leading label while preserving all inner ANSI colors
// (quota/share bars, status badges, dim metadata).
func tuiSelectRow(line string, selected bool, pal tuiPalette) string {
	if !selected || len(line) == 0 {
		return line
	}
	rest := line
	if rest[0] == ' ' {
		rest = rest[1:]
	}
	if !pal.color {
		return "▸" + rest
	}
	cut := len(rest)
	if idx := strings.IndexByte(rest, 0x1b); idx >= 0 && idx < cut {
		cut = idx
	}
	if idx := strings.Index(rest[:cut], "  "); idx > 0 {
		cut = idx
	}
	if cut == 0 {
		return pal.accent + "▸" + pal.reset + pal.bold + rest
	}
	return pal.accent + "▸" + rest[:cut] + pal.reset + rest[cut:]
}

func tuiPaceBadge(w QuotaWindow, maxW int, pal tuiPalette) string {
	txt := w.PaceText
	if txt == "" {
		return pal.dim + "-" + pal.reset
	}
	if maxW > 0 && utf8.RuneCountInString(txt) > maxW {
		// Compact form for table cells while preserving key pace/runway numbers.
		switch {
		case w.Remaining <= 0:
			txt = "exhausted"
		case w.PaceRatio > 1.05 && w.RunwaySec > 0:
			txt = fmt.Sprintf("%.1fx (~%s left)", w.PaceRatio, formatCompactDuration(w.RunwaySec))
		case w.PaceRatio > 0:
			txt = fmt.Sprintf("%.1fx (~%.0f%% spare)", w.PaceRatio, w.ProjectedSpare)
		}
		txt = truncateRunes(txt, maxW)
	}
	clr := pal.dim
	switch {
	case w.Unlimited:
		clr = pal.green
	case w.Remaining <= 0:
		clr = pal.red
	case w.PaceRatio > 1.25:
		clr = pal.red
	case w.PaceRatio > 1.05:
		clr = pal.yellow
	case w.PaceRatio > 0:
		clr = pal.green
	}
	return clr + txt + pal.reset
}

func tuiCompactWindow(label string, maxW int) string {
	if utf8.RuneCountInString(label) <= maxW {
		return label
	}
	if grp, win, ok := strings.Cut(label, "/"); ok {
		winShort := strings.ReplaceAll(win, "weekly", "wk")
		winShort = strings.ReplaceAll(winShort, "monthly", "mo")
		keepGrp := max(2, maxW-utf8.RuneCountInString(winShort)-1)
		return truncateRunes(grp, keepGrp) + "/" + winShort
	}
	return truncateRunes(label, maxW)
}

func tuiFormatUnix(ts int64) string {
	if ts <= 0 {
		return "-"
	}
	return time.Unix(ts, 0).Format("2006-01-02 15:04:05")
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
		return 0, 0, fmt.Errorf("expected WxH (e.g. 120x35 or 42x28), got %q", spec)
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || w < 32 || h < 10 || w > 500 || h > 200 {
		return 0, 0, fmt.Errorf("invalid dump size %q (min 32x10, max 500x200)", spec)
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
		m.snap.loadedStatus = true
		m.snap.quotas, m.snap.quotaAt = tuiFetchCachedQuotas(cfg, now)
		m.snap.providerStatus = LoadProviderStatusCache("")
		m.snap.orgCredits = CachedOrgCreditsSummary("")
		m.snap.loadedQuotas = true
		if a.Refresh {
			if len(m.snap.quotas) == 0 {
				m.snap.quotas, m.snap.quotaAt = tuiFetchLiveQuotas(cfg, tr, true, now)
			}
			if len(m.snap.providerStatus.Statuses) == 0 {
				m.snap.providerStatus = CollectProviderStatus("", nil, true, now)
			}
			if m.snap.orgCredits == nil || len(m.snap.orgCredits.Accounts) == 0 {
				cr := CollectOrgCredits(OrgCreditOptions{
					ConfigPath: orgCreditConfigPath(),
					Refresh:    true,
				}, now)
				m.snap.orgCredits = &cr
			}
		}
		// Load initial usage before replaying keys so Enter drill-downs see rows.
		rep, linked, bds, brows, berr := tuiFetchUsageData(tr, m.sinceSecs(), m.usageBy(), m.filterAgent(), m.jobsDir, m.bedsideDir, m.prCoordDirs, m.showBedside, true, now)
		m.snap.usage, m.snap.linked, m.snap.bedsideDS, m.snap.bedsideRows, m.snap.bedsideErr = rep, linked, bds, brows, berr
		m.snap.usageBy = m.usageBy()
		m.snap.usageAgent = m.filterAgent()
		m.snap.usageSince = m.sinceLabel()
		m.snap.usageFleet = m.fleetEnabled
		m.snap.allAnalytics = tr.BuildProviderAnalytics(m.filterAgent(), 0, 0, now)
		m.snap.provAnalytics = tuiBuildProviderAnalyticsMap(tr, m.snap.quotas, now)
		m.snap.recentJobs = LoadRecentJobsForTUI(m.sinceSecs(), 50, m.bedsideDir, now)
		m.snap.loadedUsage = true
		needRequery := false
		for _, ev := range tuiDecodeKeys(a.Keys) {
			req, _, _ := m.handleKey(ev)
			if req {
				needRequery = true
			}
		}
		if needRequery {
			rep, linked, bds, brows, berr = tuiFetchUsageData(tr, m.sinceSecs(), m.usageBy(), m.filterAgent(), m.jobsDir, m.bedsideDir, m.prCoordDirs, m.showBedside, false, now)
			m.snap.usage, m.snap.linked, m.snap.bedsideDS, m.snap.bedsideRows, m.snap.bedsideErr = rep, linked, bds, brows, berr
			m.snap.usageBy = m.usageBy()
			m.snap.usageAgent = m.filterAgent()
			m.snap.usageSince = m.sinceLabel()
			m.snap.usageFleet = m.fleetEnabled
			m.snap.allAnalytics = tr.BuildProviderAnalytics(m.filterAgent(), 0, 0, now)
			m.snap.recentJobs = LoadRecentJobsForTUI(m.sinceSecs(), 50, m.bedsideDir, now)
		}
		if m.jobViewOpen && m.jobViewNeedsFetch {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			s := FetchJobTimeSeries(ctx, m.jobViewJob, w, fv(mapAt(m.snap.status, "capacity", "cores")), int64(fv(mapAt(m.snap.status, "capacity", "mem"))))
			cancel()
			m.jobViewSeries = &s
			m.jobViewNeedsFetch = false
		}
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

	enterSeq := "\x1b[?1049h\x1b[?25l"
	leaveSeq := "\x1b[?25h\x1b[?1049l"
	if m.mouseEnabled {
		// 1000: click/wheel, 1003: any-event hover motion (for 30-day trend chart), 1006: SGR encoding.
		enterSeq += "\x1b[?1000h\x1b[?1003h\x1b[?1006h"
		leaveSeq = "\x1b[?1006l\x1b[?1003l\x1b[?1000l" + leaveSeq
	}
	_, _ = io.WriteString(os.Stdout, enterSeq)
	defer func() {
		_, _ = io.WriteString(os.Stdout, leaveSeq)
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(sigCh)

	resizeCh, stopResize := tuiWatchResize()
	defer stopResize()

	tuiCtx, tuiCancel := context.WithCancel(context.Background())
	defer tuiCancel()

	keyCh := make(chan tuiKeyEvent, 32)
	go func() {
		buf := make([]byte, 64)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				for _, ev := range tuiDecodeKeys(string(buf[:n])) {
					if !tuiSendOrCancel(tuiCtx, keyCh, ev) {
						return
					}
				}
			}
			if err != nil {
				close(keyCh)
				return
			}
		}
	}()

	type jobSeriesMsg struct {
		jobID  string
		series TuiJobSeries
	}
	type quotaMsg struct {
		quotas []AccountQuota
		at     int64
	}
	type provStatusMsg struct {
		pStatus ProviderStatusReport
	}
	type orgCreditsMsg struct {
		credits *OrgCreditReport
	}
	type statusMsg struct {
		st  map[string]any
		err string
		now int64
	}
	type storageMsg struct {
		rep AgentStorageReport
	}

	usageCh := make(chan tuiUsageMsg, 2)
	quotaCh := make(chan quotaMsg, 2)
	provStatusCh := make(chan provStatusMsg, 2)
	orgCreditsCh := make(chan orgCreditsMsg, 2)
	statusCh := make(chan statusMsg, 2)
	storageCh := make(chan storageMsg, 1)
	jobSeriesCh := make(chan jobSeriesMsg, 2)

	// Load fast local caches synchronously (0ms network) while marking status &
	// usage as loading until their async workers complete — never showing fake
	// empty states during startup.
	m.snap.quotas, m.snap.quotaAt = tuiFetchCachedQuotas(cfg, now)
	m.snap.providerStatus = LoadProviderStatusCache("")
	m.snap.orgCredits = CachedOrgCreditsSummary("")
	if len(m.snap.quotas) > 0 {
		m.snap.loadedQuotas = true
	}

	var usageReqSeq uint64
	var usageCancel context.CancelFunc
	var lastScanAt int64
	defer func() {
		if usageCancel != nil {
			usageCancel()
		}
	}()

	startUsageRefresh := func(forceScan, showLoading bool) {
		if usageCancel != nil {
			usageCancel()
		}
		ctx, cancel := context.WithTimeout(tuiCtx, 8*time.Second)
		usageCancel = cancel
		usageReqSeq++
		seq := usageReqSeq
		m.refreshingUsage = true
		if showLoading {
			m.usagePending = true
		}
		since, sinceLbl, by, fa, wantBed, useFleet, hostsSpec := m.sinceSecs(), m.sinceLabel(), m.usageBy(), m.filterAgent(), m.showBedside, m.fleetEnabled, m.hostsSpec
		curQuotas := append([]AccountQuota(nil), m.snap.quotas...)
		needScan := forceScan || lastScanAt == 0 || (time.Now().Unix()-lastScanAt) >= 15
		go func() {
			defer cancel()
			t := time.Now().Unix()
			rep, linked, bds, brows, berr := tuiFetchUsageData(tr, since, by, fa, m.jobsDir, m.bedsideDir, m.prCoordDirs, wantBed, needScan, t)
			if ctx.Err() != nil {
				tuiSendOrCancel(tuiCtx, usageCh, tuiUsageMsg{seq: seq, canceled: true})
				return
			}
			allAnal := tr.BuildProviderAnalytics(fa, 0, 0, t)
			provAnal := tuiBuildProviderAnalyticsMap(tr, curQuotas, t)
			recJobs := LoadRecentJobsForTUI(since, 50, m.bedsideDir, t)
			var fSnap *FleetSnapshot
			if useFleet && m.fleetCache != nil {
				fs := m.fleetCache.Get(ctx, cfg, FleetOptions{
					ExplicitHosts: hostsSpec,
					SinceSec:      since,
					By:            by,
					AgentFilter:   fa,
					LocalTracker:  tr,
				})
				if ctx.Err() != nil {
					tuiSendOrCancel(tuiCtx, usageCh, tuiUsageMsg{seq: seq, canceled: true})
					return
				}
				fSnap = &fs
				rep, allAnal = tuiApplyFleetSnapshot(rep, allAnal, fs, t)
			}
			tuiSendOrCancel(tuiCtx, usageCh, tuiUsageMsg{
				seq: seq, rep: rep, by: by, agent: fa, sinceLbl: sinceLbl, fleet: useFleet,
				linked: linked, bds: bds, brows: brows, berr: berr,
				allAnal: allAnal, provAnal: provAnal, fleetSnap: fSnap, recentJobs: recJobs,
				scanned: needScan, now: t,
			})
		}()
	}
	startQuotaRefresh := func(force bool) {
		if m.refreshingQuota {
			return
		}
		m.refreshingQuota = true
		m.lastQuotaRefreshAt = time.Now().Unix()
		go func() {
			t := time.Now().Unix()
			q, at := tuiFetchLiveQuotas(cfg, tr, force, t)
			tuiSendOrCancel(tuiCtx, quotaCh, quotaMsg{quotas: q, at: at})
		}()
	}
	startProviderStatusRefresh := func(force bool) {
		if m.refreshingProvStatus {
			return
		}
		m.refreshingProvStatus = true
		m.lastProvStatusRefreshAt = time.Now().Unix()
		go func() {
			t := time.Now().Unix()
			pSt := CollectProviderStatus("", nil, force, t)
			tuiSendOrCancel(tuiCtx, provStatusCh, provStatusMsg{pStatus: pSt})
		}()
	}
	startOrgCreditsRefresh := func(force bool) {
		if m.refreshingOrgCredits {
			return
		}
		m.refreshingOrgCredits = true
		m.lastOrgCreditsRefreshAt = time.Now().Unix()
		go func() {
			t := time.Now().Unix()
			credRep := CollectOrgCredits(OrgCreditOptions{
				ConfigPath: orgCreditConfigPath(),
				Refresh:    force,
			}, t)
			tuiSendOrCancel(tuiCtx, orgCreditsCh, orgCreditsMsg{credits: &credRep})
		}()
	}
	startStatusRefresh := func() {
		if m.refreshingStatus {
			return
		}
		m.refreshingStatus = true
		go func() {
			st, serr := tuiFetchStatus()
			tuiSendOrCancel(tuiCtx, statusCh, statusMsg{st: st, err: serr, now: time.Now().Unix()})
		}()
	}
	startStorageScan := func() {
		if m.refreshingStorage {
			return
		}
		m.refreshingStorage = true
		go func() {
			rep := ScanAgentStorage("", 50000)
			tuiSendOrCancel(tuiCtx, storageCh, storageMsg{rep: rep})
		}()
	}
	startJobSeriesFetch := func() {
		if !m.jobViewOpen || !m.jobViewNeedsFetch {
			return
		}
		m.jobViewNeedsFetch = false
		job := m.jobViewJob
		w, _ := tuiTermSize(os.Stdout)
		hostCores := fv(mapAt(m.snap.status, "capacity", "cores"))
		hostMem := int64(fv(mapAt(m.snap.status, "capacity", "mem")))
		go func() {
			ctx, cancel := context.WithTimeout(tuiCtx, 5*time.Second)
			s := FetchJobTimeSeries(ctx, job, w, hostCores, hostMem)
			cancel()
			tuiSendOrCancel(tuiCtx, jobSeriesCh, jobSeriesMsg{jobID: job.ID, series: s})
		}()
	}

	startStatusRefresh()
	startUsageRefresh(true, true)
	startStorageScan()
	// Auto-refresh live quotas, provider status, and org credits independently
	// according to their own TTLs (never stalling frame 0).
	orgCreditsTTL := orgCreditsCacheTTL()
	if a.Refresh || m.shouldRefreshQuota(now) {
		startQuotaRefresh(a.Refresh)
	}
	if a.Refresh || m.shouldRefreshProviderStatus(now) {
		startProviderStatusRefresh(a.Refresh)
	}
	if a.Refresh || m.shouldRefreshOrgCredits(now, orgCreditsTTL) {
		startOrgCreditsRefresh(a.Refresh)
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
			isMotion := ev.kind == keyMouse && ev.mouseBtn&32 != 0
			prevTrendDay := m.trendDayIdx
			requery, refresh, forceQ := m.handleKey(ev)
			if m.quit {
				break
			}
			if isMotion && m.trendDayIdx == prevTrendDay {
				continue
			}
			if requery {
				startUsageRefresh(false, true)
			}
			if refresh {
				if m.fleetCache != nil {
					m.fleetCache.Invalidate()
				}
				startStatusRefresh()
				startUsageRefresh(true, false)
				startStorageScan()
				nowRef := time.Now().Unix()
				orgCreditsTTL = orgCreditsCacheTTL()
				m.snap.quotas, m.snap.quotaAt = tuiFetchCachedQuotas(cfg, nowRef)
				m.snap.providerStatus = LoadProviderStatusCache("")
				m.snap.orgCredits = CachedOrgCreditsSummary("")
				m.snap.now = nowRef
				m.bumpSnapGen()
				if m.shouldRefreshQuota(nowRef) {
					startQuotaRefresh(false)
				}
				if m.shouldRefreshProviderStatus(nowRef) {
					startProviderStatusRefresh(false)
				}
				if m.shouldRefreshOrgCredits(nowRef, orgCreditsTTL) {
					startOrgCreditsRefresh(false)
				}
			}
			if forceQ {
				orgCreditsTTL = orgCreditsCacheTTL()
				startQuotaRefresh(true)
				startProviderStatusRefresh(true)
				startOrgCreditsRefresh(true)
			}
			if m.jobViewOpen && m.jobViewNeedsFetch {
				startJobSeriesFetch()
			}
			draw()
		case msg := <-jobSeriesCh:
			if m.jobViewOpen && m.jobViewJob.ID == msg.jobID {
				cp := msg.series
				m.jobViewSeries = &cp
				if m.notice == "reloading job telemetry..." {
					m.notice = ""
				}
				draw()
			}
		case msg := <-usageCh:
			if m.applyUsageMsg(msg, usageReqSeq, &lastScanAt) {
				draw()
			}
		case msg := <-quotaCh:
			m.refreshingQuota = false
			m.snap.loadedQuotas = true
			m.snap.quotas = msg.quotas
			m.snap.quotaAt = msg.at
			m.bumpSnapGen()
			if m.notice == "refreshing live quotas..." {
				m.notice = ""
			}
			draw()
		case msg := <-provStatusCh:
			m.refreshingProvStatus = false
			m.snap.providerStatus = msg.pStatus
			m.bumpSnapGen()
			draw()
		case msg := <-orgCreditsCh:
			m.refreshingOrgCredits = false
			if msg.credits != nil {
				m.snap.orgCredits = msg.credits
			}
			m.bumpSnapGen()
			draw()
		case msg := <-statusCh:
			m.refreshingStatus = false
			m.snap.loadedStatus = true
			m.snap.status = msg.st
			m.snap.statusErr = msg.err
			m.snap.now = msg.now
			m.bumpSnapGen()
			draw()
		case msg := <-storageCh:
			m.refreshingStorage = false
			m.snap.loadedStorage = true
			cp := msg.rep
			m.snap.storage = &cp
			m.bumpSnapGen()
			draw()
		case <-ticker.C:
			tickCount++
			startStatusRefresh()
			if tickCount%15 == 0 && !m.refreshingUsage {
				startUsageRefresh(true, false)
			}
			nowTick := time.Now().Unix()
			if tickCount%30 == 0 {
				orgCreditsTTL = orgCreditsCacheTTL()
			}
			if m.shouldRefreshQuota(nowTick) {
				startQuotaRefresh(false)
			}
			if m.shouldRefreshProviderStatus(nowTick) {
				startProviderStatusRefresh(false)
			}
			if m.shouldRefreshOrgCredits(nowTick, orgCreditsTTL) {
				startOrgCreditsRefresh(false)
			}
		}
	}
	return nil
}

func tuiBuildProviderAnalyticsMap(tr *UsageTracker, quotas []AccountQuota, now int64) map[string]ProviderAnalyticsSummary {
	out := map[string]ProviderAnalyticsSummary{}
	if tr == nil {
		return out
	}
	for _, q := range quotas {
		if q.Provider == "" {
			continue
		}
		if _, seen := out[q.Provider]; seen {
			continue
		}
		var resetsAt, winSec int64
		for _, w := range q.Windows {
			if w.WindowSec >= 86400*5 || strings.Contains(strings.ToLower(w.Name), "week") {
				resetsAt = w.ResetsAt
				winSec = w.WindowSec
				break
			}
		}
		if resetsAt == 0 && len(q.Windows) > 0 {
			resetsAt = q.Windows[0].ResetsAt
			winSec = q.Windows[0].WindowSec
		}
		out[q.Provider] = tr.BuildProviderAnalytics(q.Provider, resetsAt, winSec, now)
	}
	return out
}
