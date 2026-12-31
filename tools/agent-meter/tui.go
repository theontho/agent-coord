package meter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

type tuiTab int

const (
	tuiTabOverview tuiTab = iota
	tuiTabUsage
	tuiTabQuotas
	tuiTabSessions
	tuiTabLeases
	tuiTabInbox
	tuiTabCount
)

var tuiTabNames = [tuiTabCount]string{
	"Overview",
	"Usage",
	"Quotas",
	"Sessions",
	"Jobs",
	"Inbox",
}

var tuiTabShort = [tuiTabCount]string{
	"Ov",
	"Us",
	"Qu",
	"Se",
	"Jb",
	"In",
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

var tuiUsageGroups = []string{"agent", "provider", "model", "repo", "day", "host", "pr"}

func tuiUsageGroupIndex(name string) int {
	for i, g := range tuiUsageGroups {
		if g == name {
			return i
		}
	}
	return 0
}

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
	keyBackspace
	keyCtrlC
	keyCtrlD
	keyCtrlU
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
	fleetBadge string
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
	fleetBadge: "\x1b[1;38;2;12;20;32;48;2;92;200;240m",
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
	now                 int64
	host                string
	loadedStatus        bool
	loadedUsage         bool
	usageFromCache      bool
	usageCacheAt        int64
	usagePartialFleet   bool
	usageErr            string
	loadedLive          bool
	loadedLinked        bool
	linkedFleet         bool
	linkedErr           string
	loadedJobs          bool
	jobsFleet           bool
	jobsErr             string
	loadedQuotas        bool
	quotasFromCache     bool
	loadedOrgCredits    bool
	orgCreditsFromCache bool
	orgCreditsErr       string
	loadedProvAnalytics bool
	loadedBedside       bool
	bedsideSince        string
	bedsideAgent        string
	loadedStorage       bool
	storageErr          string
	loadedFleet         bool
	fleetErr            string
	status              map[string]any
	statusErr           string
	usage               UsageReport
	usageBy             string
	usageAgent          string
	usageSince          string
	usageFleet          bool
	linked              LinkedUsageReport
	linkedSince         string
	linkedAgent         string
	jobsSince           string
	bedsideDS           *BedsideDataset
	bedsideRows         []BedsideCompareRow
	bedsideErr          string
	quotas              []AccountQuota
	quotaAt             int64
	quotaErr            string
	providerStatus      ProviderStatusReport
	orgCredits          *OrgCreditReport
	allAnalytics        ProviderAnalyticsSummary
	provAnalytics       map[string]ProviderAnalyticsSummary
	storage             *AgentStorageReport
	fleet               *FleetSnapshot
	recentJobs          []TuiJobSummary
	jobsPower           *TuiPowerTotals
	loadedInbox         bool
	inboxFleet          bool
	inboxErr            string
	inboxMessages       []TuiInboxMessage
	loadedAlerts        bool
	alertsFleet         bool
	alertsErr           string
	alerts              []TuiAlertItem
	loadedAgents        bool
	agentsErr           string
	agents              []TuiRegisteredAgent
	loadedPeaks         bool
	peaksErr            string
	peaks               []TuiSizingPeak
	loadedReport        bool
	reportErr           string
	reportBy            string
	reportGroups        []TuiReportGroup
}

type tuiRedactBaseKey struct {
	otherGen      uint64
	inboxGen      uint64
	quotaGen      uint64
	loadedAgents  bool
	loadedPeaks   bool
	loadedReport  bool
	privacy       int
	usageBy       string
	fleetEnabled  bool
	hostFilter    string
	host          string
	quotaAt       int64
	usageErr      string
	linkedErr     string
	jobsErr       string
	bedsideErr    string
	quotaErr      string
	orgCreditsErr string
	storageErr    string
	fleetErr      string
	inboxErr      string
	alertsErr     string
	agentsErr     string
	peaksErr      string
	reportErr     string
	reportBy      string
	orgCredits    *OrgCreditReport
	fleet         *FleetSnapshot
	storage       *AgentStorageReport
	numQuotas     int
	numSessions   int
	numJobs       int
	numUsageRows  int
	numInbox      int
	numAlerts     int
	numUnread     int
	numAgents     int
	numPeaks      int
	numReport     int
}

type tuiRedactCacheKey struct {
	snapGen       uint64
	statusGen     uint64
	otherGen      uint64
	inboxGen      uint64
	quotaGen      uint64
	loadedStatus  bool
	loadedAgents  bool
	loadedPeaks   bool
	loadedReport  bool
	privacy       int
	usageBy       string
	fleetEnabled  bool
	hostFilter    string
	host          string
	quotaAt       int64
	statusErr     string
	usageErr      string
	linkedErr     string
	jobsErr       string
	bedsideErr    string
	quotaErr      string
	orgCreditsErr string
	storageErr    string
	fleetErr      string
	inboxErr      string
	alertsErr     string
	agentsErr     string
	peaksErr      string
	reportErr     string
	reportBy      string
	orgCredits    *OrgCreditReport
	fleet         *FleetSnapshot
	storage       *AgentStorageReport
	numQuotas     int
	numSessions   int
	numJobs       int
	numUsageRows  int
	numInbox      int
	numAlerts     int
	numUnread     int
	numAgents     int
	numPeaks      int
	numReport     int
}

func (k tuiRedactCacheKey) base() tuiRedactBaseKey {
	return tuiRedactBaseKey{
		otherGen:      k.otherGen,
		inboxGen:      k.inboxGen,
		quotaGen:      k.quotaGen,
		loadedAgents:  k.loadedAgents,
		loadedPeaks:   k.loadedPeaks,
		loadedReport:  k.loadedReport,
		privacy:       k.privacy,
		usageBy:       k.usageBy,
		fleetEnabled:  k.fleetEnabled,
		hostFilter:    k.hostFilter,
		host:          k.host,
		quotaAt:       k.quotaAt,
		usageErr:      k.usageErr,
		linkedErr:     k.linkedErr,
		jobsErr:       k.jobsErr,
		bedsideErr:    k.bedsideErr,
		quotaErr:      k.quotaErr,
		orgCreditsErr: k.orgCreditsErr,
		storageErr:    k.storageErr,
		fleetErr:      k.fleetErr,
		inboxErr:      k.inboxErr,
		alertsErr:     k.alertsErr,
		agentsErr:     k.agentsErr,
		peaksErr:      k.peaksErr,
		reportErr:     k.reportErr,
		reportBy:      k.reportBy,
		orgCredits:    k.orgCredits,
		fleet:         k.fleet,
		storage:       k.storage,
		numQuotas:     k.numQuotas,
		numSessions:   k.numSessions,
		numJobs:       k.numJobs,
		numUsageRows:  k.numUsageRows,
		numInbox:      k.numInbox,
		numAlerts:     k.numAlerts,
		numUnread:     k.numUnread,
		numAgents:     k.numAgents,
		numPeaks:      k.numPeaks,
		numReport:     k.numReport,
	}
}

const tuiNavStackMax = 16

type tuiNavKind int

const (
	tuiNavNone tuiNavKind = iota
	tuiNavSession
	tuiNavJob
)

type tuiNavFrame struct {
	kind          tuiNavKind
	session       LinkedSession
	sessionSeries *TuiSessionSeries
	sessionState  TuiSessionViewState
	job           TuiJobSummary
	jobSeries     *TuiJobSeries
	jobState      TuiJobViewState
}

type tuiModel struct {
	tab                     tuiTab
	winIdx                  int // index into tuiWindows (default 1 = 7d)
	groupIdx                int // index into tuiUsageGroups (default 0 = agent)
	agentIdx                int // 0 = all, 1..len(AgentKinds)
	drillFromAgent          bool
	hostFilter              string
	drillFromHost           bool
	showBedside             bool
	showHiddenQuotas        bool
	chartByCost             bool
	fleetEnabled            bool
	hostsSpec               string
	fleetPeers              []string
	cachedFleetPeers        []string
	cachedHasRemoteFleet    bool
	fleetCache              *FleetCache
	showHelp                bool
	showHosts               bool
	hostsCursor             int
	hostsScroll             int
	showOfflineHosts        bool
	detailOpen              [tuiTabCount]bool
	jobViewOpen             bool
	jobViewJob              TuiJobSummary
	jobViewSeries           *TuiJobSeries
	jobViewNeedsFetch       bool
	jobViewState            TuiJobViewState
	jobViewLayout           TuiJobViewLayout
	jobViewTopRow           int
	jobViewCache            *tuiJobViewCache
	jobGraphMouse           tuiGraphMouseState
	navStack                []tuiNavFrame
	navOriginTab            tuiTab
	sessionViewOpen         bool
	sessionViewSession      LinkedSession
	sessionViewSeries       *TuiSessionSeries
	sessionViewNeedsFetch   bool
	sessionViewState        TuiSessionViewState
	sessionViewLayout       TuiSessionViewLayout
	sessionViewTopRow       int
	sessionViewCache        *tuiSessionViewCache
	sessionGraphMouse       tuiGraphMouseState
	cursor                  [tuiTabCount]int
	scroll                  [tuiTabCount]int
	viewScroll              [tuiTabCount]int
	helpScroll              int
	autoReveal              bool
	localOnly               bool
	bedsideDir              string
	prCoordDirs             []string
	jobsDir                 string
	snap                    tuiSnapshot
	snapGen                 uint64
	statusGen               uint64
	inboxGen                uint64
	quotaGen                uint64
	otherGen                uint64
	nonLinkedSnapGen        uint64
	linkedGen               uint64
	redactedCacheOK         bool
	redactedKey             tuiRedactCacheKey
	redactedBaseKey         tuiRedactBaseKey
	redactedSnap            tuiSnapshot
	redactedRedactor        *tuiPrivacyRedactor
	snapRedacted            bool
	mergedStatusCache       [2]tuiMergedStatusCache
	powerSummaryCache       [2]tuiPowerSummaryCache
	cleanedKey              tuiCleanKey
	interactive             bool
	hostSpecsCache          tuiFleetHostSpecsCache
	usageDetailCache        tuiUsageDetailCache
	refreshingUsage         bool
	usagePending            bool
	refreshingFleet         bool
	refreshingStatus        bool
	refreshingInbox         bool
	refreshingStorage       bool
	refreshingQuota         bool
	refreshingProvStatus    bool
	refreshingOrgCredits    bool
	lastQuotaRefreshAt      int64
	lastProvStatusRefreshAt int64
	lastOrgCreditsRefreshAt int64
	trendDayIdx             int
	trendHoverCol           int
	trendPinned             bool
	trendMouse              tuiGraphMouseState
	trendChartCache         *tuiDailyTrendCache
	usageBoxCache           *tuiUsageBoxCache
	quotaHistoryDir         string
	quotaHistKey            string
	quotaHistPoints         []QuotaHistoryPoint
	quotaHistEvents         []QuotaHistoryEvent
	quotaHistLoading        bool
	quotaHistLoaded         bool
	quotaHistErr            string
	quotaHistNeedsFetch     bool
	quotaHistScrubCol       int
	quotaHistPinned         bool
	quotaHistMouse          tuiGraphMouseState
	quotaHistCache          *tuiQuotaHistoryChartCache
	quotaHistChartByKey     map[string]*tuiQuotaHistoryChartCache
	senderAgent             string
	inboxFilterMode         string // "", "unread", or "to:<agent>"
	inboxComposeOpen        bool
	inboxComposeField       int // 0 = To, 1 = Message
	inboxComposeTo          string
	inboxComposeBody        string
	inboxComposeErr         string
	inboxComposeHost        string
	lastSentTo              string
	lastSentHost            string
	inboxNeedsRefresh       bool
	inboxNeedsFleetRefresh  bool
	localRollup             *UsageRollup
	localLive               []LiveAgentSession
	localLinked             LinkedUsageReport
	localLinkedSince        string
	localLinkedAgent        string
	localRecentJobs         []TuiJobSummary
	localJobsPower          *TuiPowerTotals
	localJobsSince          string
	localQuotas             []AccountQuota
	localQuotaAt            int64
	localOrgCredits         *OrgCreditReport
	localInbox              []TuiInboxMessage
	localInboxErr           string
	localAlerts             []TuiAlertItem
	localAlertsErr          string
	localLoadedLive         bool
	localLoadedLinked       bool
	localLoadedJobs         bool
	localLoadedQuotas       bool
	localLoadedOrgCredits   bool
	localLoadedInbox        bool
	localLoadedAlerts       bool
	localOrgCreditsErr      string
	peerRollups             map[string]UsageRollup
	usageNeedsResync        bool
	refreshingAgents        bool
	refreshingPeaks         bool
	refreshingReport        bool
	statusNeedsRefresh      bool
	coordConfirm            tuiCoordConfirmModal
	coordWhy                tuiCoordWhyModal
	coordCheck              tuiCoordCheckModal
	coordPeaks              tuiCoordPeaksModal
	coordWhyNeedsFetch      bool
	coordCheckNeedsFetch    bool
	coordPeaksNeedsFetch    bool
	coordReportNeedsFetch   bool
	notice                  string
	devBar                  string
	devBarLoc               *time.Location
	privacy                 int
	quotaFilter             QuotaConfig
	mouseEnabled            bool
	layout                  tuiLayout
	quit                    bool
}

func (m *tuiModel) bumpSnapGen() {
	m.snapGen++
	m.statusGen++
	m.inboxGen++
	m.quotaGen++
	m.otherGen++
	m.redactedCacheOK = false
	m.mergedStatusCache[0].ok = false
	m.mergedStatusCache[1].ok = false
	m.powerSummaryCache[0].ok = false
	m.powerSummaryCache[1].ok = false
	m.usageDetailCache.ok = false
}

func (m *tuiModel) bumpStatusGen() {
	m.snapGen++
	m.statusGen++
	m.nonLinkedSnapGen++
	m.mergedStatusCache[0].ok = false
	m.mergedStatusCache[1].ok = false
	m.powerSummaryCache[0].ok = false
	m.powerSummaryCache[1].ok = false
}

func (m *tuiModel) bumpInboxGen() {
	m.snapGen++
	m.inboxGen++
	m.nonLinkedSnapGen++
	m.redactedCacheOK = false
}

func (m *tuiModel) bumpQuotaGen() {
	m.snapGen++
	m.quotaGen++
	m.nonLinkedSnapGen++
	m.redactedCacheOK = false
}

// bumpNonLinkedSnapGen bumps snapGen for snapshot updates that never modify
// m.snap.linked (e.g. provider/storage polls, rollup recomputations),
// keeping JobView's associated-sessions cache warm while still invalidating
// redacted snapshot caches.
func (m *tuiModel) bumpNonLinkedSnapGen() {
	m.snapGen++
	m.otherGen++
	m.nonLinkedSnapGen++
	m.redactedCacheOK = false
	m.usageDetailCache.ok = false
}

func (m *tuiModel) bumpLinkedGen() {
	m.linkedGen++
}

// effectiveLinkedGen tracks changes to m.snap.linked without invalidating on
// non-linked snapshot bumps (such as 2s status ticks), while still noticing
// explicit bumpSnapGen() / direct snapGen increments made by callers and tests.
func (m *tuiModel) effectiveLinkedGen() uint64 {
	return m.linkedGen + (m.snapGen - m.nonLinkedSnapGen)
}

func (m *tuiModel) redactCacheKey() tuiRedactCacheKey {
	unread := 0
	for i := range m.snap.inboxMessages {
		if !m.snap.inboxMessages[i].Read {
			unread++
		}
	}
	return tuiRedactCacheKey{
		snapGen:       m.snapGen,
		statusGen:     m.statusGen,
		otherGen:      m.otherGen,
		inboxGen:      m.inboxGen,
		quotaGen:      m.quotaGen,
		loadedStatus:  m.snap.loadedStatus,
		loadedAgents:  m.snap.loadedAgents,
		loadedPeaks:   m.snap.loadedPeaks,
		loadedReport:  m.snap.loadedReport,
		privacy:       m.privacy,
		usageBy:       m.usageBy(),
		fleetEnabled:  m.fleetEnabled,
		hostFilter:    m.hostFilter,
		host:          m.snap.host,
		quotaAt:       m.snap.quotaAt,
		statusErr:     m.snap.statusErr,
		usageErr:      m.snap.usageErr,
		linkedErr:     m.snap.linkedErr,
		jobsErr:       m.snap.jobsErr,
		bedsideErr:    m.snap.bedsideErr,
		quotaErr:      m.snap.quotaErr,
		orgCreditsErr: m.snap.orgCreditsErr,
		storageErr:    m.snap.storageErr,
		fleetErr:      m.snap.fleetErr,
		inboxErr:      m.snap.inboxErr,
		alertsErr:     m.snap.alertsErr,
		agentsErr:     m.snap.agentsErr,
		peaksErr:      m.snap.peaksErr,
		reportErr:     m.snap.reportErr,
		reportBy:      m.snap.reportBy,
		orgCredits:    m.snap.orgCredits,
		fleet:         m.snap.fleet,
		storage:       m.snap.storage,
		numQuotas:     len(m.snap.quotas),
		numSessions:   len(m.snap.linked.Sessions),
		numJobs:       len(m.snap.recentJobs),
		numUsageRows:  len(m.snap.usage.Rows),
		numInbox:      len(m.snap.inboxMessages),
		numAlerts:     len(m.snap.alerts),
		numUnread:     unread,
		numAgents:     len(m.snap.agents),
		numPeaks:      len(m.snap.peaks),
		numReport:     len(m.snap.reportGroups),
	}
}

// summarizeFleetErrors inspects a FleetSnapshot's host results and returns
// (allOffline, summary). Manually disconnected hosts, multi-boot standby
// siblings, and long-offline hosts (QuietOffline, folded quietly while at least
// one other host is online) never trigger noisy red error banners. When all
// non-disconnected/standby hosts failed, allOffline is true.
func summarizeFleetErrors(fs *FleetSnapshot) (bool, string) {
	if fs == nil || len(fs.Hosts) == 0 {
		return false, ""
	}
	online := 0
	expected := 0
	quietOff := 0
	var errs, quietErrs, partial []string
	seen := map[string]bool{}
	seenQuiet := map[string]bool{}
	// Group offline siblings of the same multi-boot machine so a powered-off
	// dual-boot box reports once ("minipc (lin-minipc, win-minipc): offline")
	// instead of counting as two separate broken hosts.
	offlineMachines := map[string][]string{}
	var offlineMachineOrder []string
	offlineMachineErr := map[string]string{}

	for _, h := range fs.Hosts {
		if h.Disconnected || h.Standby {
			continue
		}
		hl := fleetHostDisplayName(h)
		if h.Online {
			expected++
			online++
			if h.Error != "" {
				partial = append(partial, hl+": "+h.Error)
			}
			continue
		}
		detail := strings.TrimSpace(h.Error)
		if detail == "" {
			detail = "offline"
		}
		if h.QuietOffline {
			quietOff++
			entry := hl + ": " + detail
			if !seenQuiet[entry] {
				seenQuiet[entry] = true
				quietErrs = append(quietErrs, entry)
			}
			continue
		}
		expected++
		if mk := fleetHostGroupKey(h.Machine); mk != "" {
			if _, ok := offlineMachines[mk]; !ok {
				offlineMachineOrder = append(offlineMachineOrder, mk)
				offlineMachineErr[mk] = detail
			}
			offlineMachines[mk] = append(offlineMachines[mk], hl)
			continue
		}
		entry := hl + ": " + detail
		if !seen[entry] {
			seen[entry] = true
			errs = append(errs, entry)
		}
	}
	for _, mk := range offlineMachineOrder {
		names := offlineMachines[mk]
		detail := offlineMachineErr[mk]
		var entry string
		if len(names) >= 2 {
			entry = fmt.Sprintf("%s (%s): %s", mk, strings.Join(names, ", "), detail)
		} else {
			entry = names[0] + ": " + detail
		}
		if !seen[entry] {
			seen[entry] = true
			errs = append(errs, entry)
		}
	}
	if expected == 0 {
		if quietOff > 0 {
			if len(quietErrs) > 0 {
				return true, "fleet unreachable (" + strings.Join(quietErrs, "; ") + ")"
			}
			return true, fmt.Sprintf("all %d fleet hosts offline", quietOff)
		}
		return false, ""
	}
	offline := expected - online
	if offline == 0 {
		return false, strings.Join(partial, "; ")
	}
	if online == 0 {
		allErrs := append(errs, quietErrs...)
		if len(allErrs) > 0 {
			return true, "fleet unreachable (" + strings.Join(allErrs, "; ") + ")"
		}
		return true, fmt.Sprintf("all %d fleet hosts offline", expected+quietOff)
	}
	if len(errs) > 0 {
		return false, fmt.Sprintf("%d/%d peers offline (%s)", offline, expected, strings.Join(append(errs, partial...), "; "))
	}
	return false, fmt.Sprintf("%d/%d peers offline", offline, expected)
}

func (m *tuiModel) fleetOnlineCount() int {
	if m.snap.fleet == nil {
		return 0
	}
	online := 0
	for _, h := range m.snap.fleet.Hosts {
		if h.Online {
			online++
		}
	}
	return online
}

func (m *tuiModel) fleetAllOffline() bool {
	if !m.fleetEnabled {
		return false
	}
	if m.snap.fleet != nil && len(m.snap.fleet.Hosts) > 0 {
		return m.fleetOnlineCount() == 0
	}
	return m.snap.fleetErr != ""
}

func (m *tuiModel) effectiveUsageErr() string {
	if m.snap.usageErr != "" {
		return m.snap.usageErr
	}
	if m.fleetEnabled && m.snap.fleetErr != "" {
		return m.snap.fleetErr
	}
	return ""
}

func (m *tuiModel) effectiveLinkedErr() string {
	if m.snap.linkedErr != "" {
		return m.snap.linkedErr
	}
	if m.fleetEnabled && m.snap.fleetErr != "" {
		return m.snap.fleetErr
	}
	return ""
}

func (m *tuiModel) effectiveJobsErr() string {
	if m.snap.jobsErr != "" {
		return m.snap.jobsErr
	}
	if m.fleetEnabled && m.snap.fleetErr != "" {
		return m.snap.fleetErr
	}
	if !m.fleetEnabled || m.fleetIncludesLocal() {
		if m.snap.status == nil && m.snap.statusErr != "" {
			return m.snap.statusErr
		}
	}
	return ""
}

func (m *tuiModel) effectiveQuotaErr() string {
	if m.snap.quotaErr != "" {
		return m.snap.quotaErr
	}
	if m.fleetEnabled && m.snap.fleetErr != "" {
		return m.snap.fleetErr
	}
	return ""
}

func (m *tuiModel) effectiveOrgCreditsErr() string {
	if m.snap.orgCreditsErr != "" {
		return m.snap.orgCreditsErr
	}
	if m.snap.orgCredits != nil && len(m.snap.orgCredits.Warnings) > 0 {
		return strings.Join(m.snap.orgCredits.Warnings, "; ")
	}
	if m.fleetEnabled && m.snap.fleetErr != "" {
		return m.snap.fleetErr
	}
	return ""
}

func (m *tuiModel) usageIsLoading() bool {
	if m.effectiveUsageErr() != "" && len(m.snap.usage.Rows) == 0 && !m.refreshingUsage && !m.usagePending {
		return false
	}
	if !m.snap.loadedUsage || m.usagePending {
		return true
	}
	if m.fleetEnabled && !m.fleetIncludesLocal() && !m.snap.loadedFleet && !m.snap.usageFromCache && len(m.snap.usage.Rows) == 0 {
		return true
	}
	return false
}

// usageCacheStatusTag returns an explicit cached/partial/refreshing status label
// when showing cached disk data or partial local data while live refresh or
// fleet peer collection is still in flight.
func (m *tuiModel) usageCacheStatusTag(compact bool) string {
	if m.fleetEnabled && !m.snap.loadedFleet && m.effectiveUsageErr() == "" {
		if m.snap.usagePartialFleet || !m.snap.usageFromCache {
			if compact {
				return "loading fleet…"
			}
			return "local · loading fleet..."
		}
		if m.snap.usageCacheAt > 0 && m.snap.now > m.snap.usageCacheAt {
			age := tuiFormatAge(m.snap.now - m.snap.usageCacheAt)
			if compact {
				return "cached " + age + "…"
			}
			return "cached " + age + " · loading fleet..."
		}
		if compact {
			return "cached·fleet…"
		}
		return "cached · loading fleet..."
	}
	if m.snap.usageFromCache && (m.refreshingUsage || m.refreshingFleet) {
		if m.snap.usageCacheAt > 0 && m.snap.now > m.snap.usageCacheAt {
			age := tuiFormatAge(m.snap.now - m.snap.usageCacheAt)
			if compact {
				return "cached " + age + "…"
			}
			return "cached " + age + " ago · refreshing..."
		}
		if compact {
			return "cached…"
		}
		return "cached · refreshing..."
	}
	if m.snap.usageFromCache && m.snap.usagePartialFleet {
		if compact {
			return "partial cache"
		}
		return "partial fleet cache"
	}
	if m.snap.usageFromCache {
		if m.snap.usageCacheAt > 0 && m.snap.now > m.snap.usageCacheAt {
			age := tuiFormatAge(m.snap.now - m.snap.usageCacheAt)
			if compact {
				return "cached " + age
			}
			return "cached " + age + " ago"
		}
		return "cached"
	}
	return ""
}

func (m *tuiModel) linkedScopeMatches() bool {
	if m.snap.linkedSince != "" && m.snap.linkedSince != m.sinceLabel() {
		return false
	}
	if m.snap.linkedAgent != m.filterAgent() {
		return false
	}
	if m.fleetEnabled && !m.snap.linkedFleet {
		return false
	}
	return true
}

func (m *tuiModel) linkedIsLoading() bool {
	if m.effectiveLinkedErr() != "" && !m.refreshingUsage && !m.usagePending {
		return false
	}
	if !m.snap.loadedLinked || m.usagePending || !m.linkedScopeMatches() {
		return true
	}
	if m.fleetEnabled && !m.snap.loadedFleet {
		return true
	}
	return false
}

func (m *tuiModel) jobsScopeMatches() bool {
	if m.snap.jobsSince != "" && m.snap.jobsSince != m.sinceLabel() {
		return false
	}
	if m.fleetEnabled && !m.snap.jobsFleet {
		return false
	}
	return true
}

func (m *tuiModel) bedsideScopeMatches() bool {
	if m.snap.bedsideSince != "" && m.snap.bedsideSince != m.sinceLabel() {
		return false
	}
	if m.snap.bedsideAgent != m.filterAgent() {
		return false
	}
	return true
}

func (m *tuiModel) bedsideIsLoading() bool {
	if m.snap.bedsideErr != "" && !m.refreshingUsage && !m.usagePending {
		return false
	}
	if !m.snap.loadedBedside || m.usagePending {
		return true
	}
	if m.refreshingUsage && !m.bedsideScopeMatches() {
		return true
	}
	return false
}

func (m *tuiModel) quotasIsLoading() bool {
	if len(m.snap.quotas) > 0 {
		return false
	}
	if m.effectiveQuotaErr() != "" && !m.refreshingQuota && !m.refreshingFleet {
		return false
	}
	return !m.snap.loadedQuotas || m.refreshingQuota || (m.fleetEnabled && !m.snap.loadedFleet)
}

func (m *tuiModel) orgCreditsIsLoading() bool {
	if tuiCountOrgCreditRows(m.snap.orgCredits) > 0 {
		return false
	}
	if m.effectiveOrgCreditsErr() != "" && !m.refreshingOrgCredits && !m.refreshingFleet {
		return false
	}
	return !m.snap.loadedOrgCredits || m.refreshingOrgCredits || (m.fleetEnabled && !m.snap.loadedFleet)
}

// displayLocalHost returns a concise host label for rendering using only the
// currently active snapshot (already redacted when privacy > 0) so rendering
// never reads os.Hostname() or leaks an unredacted hostname.
func (m *tuiModel) displayLocalHost() string {
	if h := shortFleetHost(m.snap.host); h != "" {
		return h
	}
	return "local"
}

// fleetHostCount returns (online, expected) hosts in the current fleet view,
// excluding manually disconnected hosts, standby multi-boot siblings, and
// long-offline quiet hosts (unless the entire fleet is offline).
func (m *tuiModel) fleetHostCount() (online, total int) {
	if m.snap.fleet != nil && len(m.snap.fleet.Hosts) > 0 {
		quietOff := 0
		for _, h := range m.snap.fleet.Hosts {
			if h.Disconnected || h.Standby {
				continue
			}
			if !h.Online && h.QuietOffline {
				quietOff++
				continue
			}
			total++
			if h.Online {
				online++
			}
		}
		if online == 0 && quietOff > 0 {
			return 0, total + quietOff
		}
		if total == 0 {
			return 0, len(m.snap.fleet.Hosts)
		}
		return online, total
	}
	if len(m.fleetPeers) > 0 {
		return len(m.fleetPeers), len(m.fleetPeers)
	}
	return 1, 1
}

// fleetIncludesLocal reports whether the active fleet scope includes this machine.
func (m *tuiModel) fleetIncludesLocal() bool {
	if m.snap.fleet != nil && len(m.snap.fleet.Hosts) > 0 {
		localHost := m.displayLocalHost()
		for _, h := range m.snap.fleet.Hosts {
			if h.Local || (localHost != "" && localHost != "local" && fleetHostsMatch(h.Host, localHost)) {
				return true
			}
		}
		return false
	}
	if len(m.fleetPeers) == 0 {
		return true
	}
	for _, h := range m.fleetPeers {
		if isLocalFleetTarget(h) {
			return true
		}
	}
	return false
}

func (m *tuiModel) fleetMergeStatusItems(localItems, fleetItems []map[string]any) []map[string]any {
	if !m.fleetEnabled {
		return localItems
	}
	localHost := m.displayLocalHost()
	incLocal := m.fleetIncludesLocal()
	if m.snap.fleet == nil {
		if !incLocal {
			return nil
		}
		out := make([]map[string]any, len(localItems))
		for i, item := range localItems {
			out[i] = cloneStatusItemWithHost(item, localHost)
		}
		return out
	}
	var out []map[string]any
	if incLocal && m.snap.status != nil {
		for _, item := range localItems {
			out = append(out, cloneStatusItemWithHost(item, localHost))
		}
		// Append remote peers' items from FleetSnapshot, skipping stale local copies.
		for _, item := range fleetItems {
			h := shortFleetHost(str(item["host"]))
			if h != "" && strings.EqualFold(h, localHost) {
				continue
			}
			out = append(out, item)
		}
		return out
	}
	for _, item := range fleetItems {
		out = append(out, cloneStatusItemWithHost(item, localHost))
	}
	return out
}

type tuiMergedStatusKey struct {
	snapGen         uint64
	fleetEnabled    bool
	snapRedacted    bool
	privacy         int
	incLocal        bool
	host            string
	fleet           *FleetSnapshot
	hasStatus       bool
	numLocalLeases  int
	firstLocalLease *any
	numLocalQueue   int
	firstLocalQueue *any
	numLocalLocks   int
	numFleetLeases  int
	firstFleetLease *map[string]any
	numFleetQueue   int
	numFleetLocks   int
}

type tuiMergedStatusCache struct {
	ok     bool
	key    tuiMergedStatusKey
	leases []map[string]any
	queue  []map[string]any
	locks  []map[string]any
}

func tuiStatusSliceMeta(m map[string]any, key string) (int, *any) {
	if m == nil {
		return 0, nil
	}
	if raw, ok := m[key].([]any); ok && len(raw) > 0 {
		return len(raw), &raw[0]
	}
	return 0, nil
}

func tuiStatusLocksLen(m map[string]any) int {
	if m == nil {
		return 0
	}
	if lm, ok := m["locks"].(map[string]any); ok {
		return len(lm)
	}
	n, _ := tuiStatusSliceMeta(m, "locks")
	return n
}

func (m *tuiModel) ensureMergedStatus() *tuiMergedStatusCache {
	nLL, pLL := tuiStatusSliceMeta(m.snap.status, "leases")
	nLQ, pLQ := tuiStatusSliceMeta(m.snap.status, "queue")
	key := tuiMergedStatusKey{
		snapGen:         m.snapGen,
		fleetEnabled:    m.fleetEnabled,
		snapRedacted:    m.snapRedacted,
		privacy:         m.privacy,
		incLocal:        !m.fleetEnabled || m.fleetIncludesLocal(),
		host:            m.snap.host,
		fleet:           m.snap.fleet,
		hasStatus:       m.snap.status != nil,
		numLocalLeases:  nLL,
		firstLocalLease: pLL,
		numLocalQueue:   nLQ,
		firstLocalQueue: pLQ,
		numLocalLocks:   tuiStatusLocksLen(m.snap.status),
	}
	if m.snap.fleet != nil {
		key.numFleetLeases = len(m.snap.fleet.Leases)
		if len(m.snap.fleet.Leases) > 0 {
			key.firstFleetLease = &m.snap.fleet.Leases[0]
		}
		key.numFleetQueue = len(m.snap.fleet.Queue)
		key.numFleetLocks = len(m.snap.fleet.Locks)
	}
	slot := 0
	if m.snapRedacted {
		slot = 1
	}
	c := &m.mergedStatusCache[slot]
	if c.ok && c.key == key {
		return c
	}
	var fl, fq, fk []map[string]any
	if m.snap.fleet != nil {
		fl = m.snap.fleet.Leases
		fq = m.snap.fleet.Queue
		fk = m.snap.fleet.Locks
	}
	c.leases = m.fleetMergeStatusItems(tuiMapSlice(m.snap.status, "leases"), fl)
	c.queue = m.fleetMergeStatusItems(tuiMapSlice(m.snap.status, "queue"), fq)
	c.locks = m.fleetMergeStatusItems(tuiLocks(m.snap.status), fk)
	c.key = key
	c.ok = true
	return c
}

func (m *tuiModel) activeLeases() []map[string]any {
	return m.ensureMergedStatus().leases
}

func (m *tuiModel) activeQueue() []map[string]any {
	return m.ensureMergedStatus().queue
}

func (m *tuiModel) activeLocks() []map[string]any {
	return m.ensureMergedStatus().locks
}

func (m *tuiModel) activeRecentJobs() []TuiJobSummary {
	if m.fleetEnabled {
		if m.snap.fleet != nil {
			if len(m.snap.fleet.RecentJobs) > 0 || !m.fleetIncludesLocal() {
				return m.snap.fleet.RecentJobs
			}
		} else if !m.fleetIncludesLocal() {
			return nil
		}
	}
	return m.snap.recentJobs
}

func (m *tuiModel) activeFleetLive() []FleetLiveSession {
	if m.fleetEnabled {
		if m.snap.fleet != nil {
			if len(m.snap.fleet.Live) > 0 || !m.fleetIncludesLocal() {
				return m.snap.fleet.Live
			}
		} else if !m.fleetIncludesLocal() {
			return nil
		}
	}
	if len(m.snap.usage.Live) == 0 {
		return nil
	}
	lh := m.displayLocalHost()
	out := make([]FleetLiveSession, len(m.snap.usage.Live))
	for i, s := range m.snap.usage.Live {
		out[i] = FleetLiveSession{LiveAgentSession: s, Host: lh}
	}
	return out
}

func quotaHostLabel(q AccountQuota, localHost string) string {
	if h := shortFleetHost(q.Host); h != "" {
		return h
	}
	if idx := strings.LastIndex(q.Source, "@"); idx >= 0 && idx+1 < len(q.Source) {
		if h := shortFleetHost(q.Source[idx+1:]); h != "" {
			return h
		}
	}
	if h := shortFleetHost(localHost); h != "" {
		return h
	}
	return "local"
}

func stripQuotaSourceHost(src string) string {
	src = strings.TrimSpace(src)
	if idx := strings.LastIndex(src, "@"); idx >= 0 {
		base := strings.TrimSpace(src[:idx])
		if base == "" {
			return "cached"
		}
		return base
	}
	return src
}

func formatUsageHostsCell(hosts []string, totalFleetHosts int, maxW int) string {
	if len(hosts) == 0 {
		return "-"
	}
	if maxW <= 0 {
		maxW = 10
	}
	clean := make([]string, 0, len(hosts))
	seen := map[string]bool{}
	for _, h := range hosts {
		h = shortFleetHost(h)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		clean = append(clean, h)
	}
	if len(clean) == 0 {
		return "-"
	}
	if len(clean) == 1 {
		return truncateRunes(clean[0], maxW)
	}
	if totalFleetHosts >= 3 && len(clean) >= totalFleetHosts {
		lbl := fmt.Sprintf("all (%d)", len(clean))
		if utf8.RuneCountInString(lbl) <= maxW {
			return lbl
		}
		return truncateRunes(fmt.Sprintf("all(%d)", len(clean)), maxW)
	}
	joined := strings.Join(clean, ",")
	if utf8.RuneCountInString(joined) <= maxW {
		return joined
	}
	if totalFleetHosts > 1 && len(clean) >= totalFleetHosts {
		lbl := fmt.Sprintf("all (%d)", len(clean))
		if utf8.RuneCountInString(lbl) <= maxW {
			return lbl
		}
		return truncateRunes(fmt.Sprintf("all(%d)", len(clean)), maxW)
	}
	suffix := fmt.Sprintf(",+%d", len(clean)-1)
	sw := utf8.RuneCountInString(suffix)
	if maxW > sw+2 {
		return truncateRunes(clean[0], maxW-sw) + suffix
	}
	return truncateRunes(joined, maxW)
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

type tuiStatusMsg struct {
	st  map[string]any
	err string
	now int64
}

func tuiAvailDisplay(st map[string]any) string {
	avail := fv(st["available"])
	if avail <= 0 {
		return ""
	}
	return human(avail)
}

func tuiLoadDisplay(st map[string]any) string {
	load, ok := st["load"].([]any)
	if !ok || len(load) == 0 {
		return ""
	}
	if len(load) >= 3 {
		return fmt.Sprintf("%.1f %.1f %.1f", fv(load[0]), fv(load[1]), fv(load[2]))
	}
	return fmt.Sprintf("%.1f", fv(load[0]))
}

func tuiPressureDisplay(st map[string]any) string {
	pr, ok := st["pressure"].(map[string]any)
	if !ok {
		return ""
	}
	hostPR := pr
	if h, ok := pr["host"].(map[string]any); ok {
		hostPR = h
	}
	return fmt.Sprintf("%.1f %.1f %.1f",
		fv(mapAt(hostPR, "cpu", "some")),
		fv(mapAt(hostPR, "memory", "some")),
		fv(mapAt(hostPR, "io", "some")))
}

// tuiStatusEqual compares the TUI-visible fields of two coordinator status
// payloads, ignoring noisy internal daemon stats (like service heap bytes or
// quota cache age_sec) that change on every poll while idle.
func tuiStatusEqual(a, b map[string]any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if fv(mapAt(a, "capacity", "cores")) != fv(mapAt(b, "capacity", "cores")) ||
		fv(mapAt(a, "capacity", "mem")) != fv(mapAt(b, "capacity", "mem")) ||
		fv(mapAt(a, "free", "cores")) != fv(mapAt(b, "free", "cores")) ||
		fv(mapAt(a, "free", "mem")) != fv(mapAt(b, "free", "mem")) {
		return false
	}
	if tuiAvailDisplay(a) != tuiAvailDisplay(b) ||
		tuiLoadDisplay(a) != tuiLoadDisplay(b) ||
		tuiPressureDisplay(a) != tuiPressureDisplay(b) {
		return false
	}
	aLeases, bLeases := tuiMapSlice(a, "leases"), tuiMapSlice(b, "leases")
	if (len(aLeases) != 0 || len(bLeases) != 0) && !reflect.DeepEqual(a["leases"], b["leases"]) {
		return false
	}
	aQueue, bQueue := tuiMapSlice(a, "queue"), tuiMapSlice(b, "queue")
	if (len(aQueue) != 0 || len(bQueue) != 0) && !reflect.DeepEqual(a["queue"], b["queue"]) {
		return false
	}
	aLocks, bLocks := tuiLocks(a), tuiLocks(b)
	if (len(aLocks) != 0 || len(bLocks) != 0) && !reflect.DeepEqual(a["locks"], b["locks"]) {
		return false
	}
	return true
}

// applyStatusMsg applies an async coordinator status poll and reports whether
// the screen needs redrawing. It bumps snapGen only when the status payload or
// error actually changed, preserving the redacted snapshot cache across idle
// clock ticks.
func (m *tuiModel) applyStatusMsg(msg tuiStatusMsg) bool {
	m.refreshingStatus = false
	changed := !m.snap.loadedStatus || msg.err != m.snap.statusErr || !tuiStatusEqual(m.snap.status, msg.st)
	prevNow := m.snap.now
	m.snap.loadedStatus = true
	if changed {
		m.snap.status = msg.st
		m.snap.statusErr = msg.err
		m.snap.now = msg.now
		m.bumpStatusGen()
		return true
	}
	hasActiveLeases := len(tuiMapSlice(m.snap.status, "leases")) > 0 ||
		(m.fleetEnabled && m.snap.fleet != nil && len(m.snap.fleet.Leases) > 0)
	if hasActiveLeases || msg.now/60 != prevNow/60 || m.devBarAgeChanged(prevNow, msg.now) || m.quotaResetCrossed(prevNow, msg.now) {
		m.snap.now = msg.now
		return true
	}
	return false
}

func (m *tuiModel) quotaResetCrossed(prevNow, now int64) bool {
	if prevNow <= 0 || now <= prevNow {
		return false
	}
	for i := range m.snap.quotas {
		for j := range m.snap.quotas[i].Windows {
			ra := m.snap.quotas[i].Windows[j].ResetsAt
			if ra > prevNow && ra <= now {
				return true
			}
		}
	}
	return false
}

func (m *tuiModel) devBarAgeChanged(prevNow, now int64) bool {
	if m.devBar == "" || m.privacy > 0 || prevNow == now || now <= 0 {
		return false
	}
	info, ok := parseDevBarSpec(m.devBar)
	if !ok || !info.hasTime {
		return false
	}
	var prevAge string
	if prevNow > 0 {
		prevAge = formatBuildAge(info.builtAt, time.Unix(prevNow, 0))
	}
	return prevAge != formatBuildAge(info.builtAt, time.Unix(now, 0))
}

type tuiUsageMsg struct {
	seq         uint64
	canceled    bool
	timedOut    bool
	errMsg      string
	wantBedside bool
	rep         UsageReport
	by          string
	agent       string
	hostFilter  string
	sinceLbl    string
	fleet       bool
	linked      LinkedUsageReport
	bds         *BedsideDataset
	brows       []BedsideCompareRow
	berr        string
	allAnal     ProviderAnalyticsSummary
	provAnal    map[string]ProviderAnalyticsSummary
	fleetSnap   *FleetSnapshot
	recentJobs  []TuiJobSummary
	jobsPower   *TuiPowerTotals
	localRollup *UsageRollup
	localLive   []LiveAgentSession
	peerRollups map[string]UsageRollup
	scanned     bool
	now         int64
}

func (m *tuiModel) applyUsageMsg(msg tuiUsageMsg, curSeq uint64, lastScanAt *int64) bool {
	if msg.seq != curSeq {
		return false
	}
	m.refreshingUsage = false
	m.usagePending = false
	m.refreshingFleet = false
	if msg.timedOut || msg.errMsg != "" {
		errTxt := firstNonEmpty(strings.TrimSpace(msg.errMsg), "refresh timed out")
		m.snap.usageErr = errTxt
		m.snap.linkedErr = errTxt
		m.snap.jobsErr = errTxt
		if msg.fleet {
			m.snap.fleetErr = errTxt
		}
		if msg.wantBedside {
			m.snap.bedsideErr = errTxt
		}
		if msg.now > 0 {
			m.snap.now = msg.now
		}
		m.bumpSnapGen()
		if m.notice == "refreshing..." {
			m.notice = ""
		}
		return true
	}
	if msg.canceled {
		if m.notice == "refreshing..." {
			m.notice = ""
		}
		return true
	}
	if msg.localRollup != nil {
		cp := *msg.localRollup
		m.localRollup = &cp
	}
	m.localLive = append([]LiveAgentSession(nil), msg.localLive...)
	m.localLoadedLive = true
	if len(msg.peerRollups) > 0 {
		if m.peerRollups == nil {
			m.peerRollups = make(map[string]UsageRollup, len(msg.peerRollups))
		}
		for k, r := range msg.peerRollups {
			m.peerRollups[k] = r
		}
	}
	m.snap.loadedUsage = true
	m.snap.usageFromCache = false
	m.snap.usagePartialFleet = false
	m.snap.usageErr = ""
	m.snap.loadedLive = true
	m.snap.loadedProvAnalytics = true
	if msg.scanned && lastScanAt != nil {
		*lastScanAt = msg.now
	}
	m.localLinked = msg.linked
	m.localLoadedLinked = true
	m.localLinkedSince = msg.sinceLbl
	m.localLinkedAgent = msg.agent
	m.localRecentJobs = msg.recentJobs
	m.localJobsPower = msg.jobsPower
	m.localLoadedJobs = true
	m.localJobsSince = msg.sinceLbl
	if msg.fleetSnap != nil {
		m.snap.fleet = msg.fleetSnap
		m.snap.loadedFleet = true
	}
	// Show what the CURRENT mode calls for: a fleet refresh may finish after
	// the user switched fleet mode off.
	m.projectSources()
	m.bumpLinkedGen()
	if !m.fleetEnabled || msg.fleetSnap != nil {
		m.projectErrors()
	}
	m.refreshActiveSessionFromSnap()
	if msg.wantBedside {
		m.snap.bedsideDS = msg.bds
		m.snap.bedsideRows = msg.brows
		m.snap.bedsideErr = msg.berr
		m.snap.loadedBedside = true
		m.snap.bedsideSince = msg.sinceLbl
		m.snap.bedsideAgent = msg.agent
	}
	m.snap.provAnalytics = msg.provAnal
	// If the user navigated (Enter/Esc/v/w/a/f) while this background sync was
	// in flight, re-project the fresh rollups onto the CURRENT view when every
	// active peer supports rollups; otherwise schedule a resync for the current
	// selection so legacy peers or PR/bedside views are never dropped.
	navChanged := (msg.by != "" && msg.by != m.usageBy()) ||
		(msg.sinceLbl != "" && msg.sinceLbl != m.sinceLabel()) ||
		((msg.by != "" || msg.sinceLbl != "") && (msg.agent != m.filterAgent() || msg.fleet != m.fleetEnabled || msg.hostFilter != m.hostFilter))
	if navChanged {
		if m.usageBy() != "pr" && !m.showBedside && !m.hasLegacyOnlinePeer() && m.recomputeUsageFromRollups(msg.now) {
			if (m.fleetEnabled && !m.snap.loadedFleet) ||
				(m.tab == tuiTabSessions && !m.linkedScopeMatches()) ||
				(m.tab == tuiTabLeases && !m.jobsScopeMatches()) {
				m.usageNeedsResync = true
			}
			if m.notice == "refreshing..." {
				m.notice = ""
			}
			return true
		}
		m.usageNeedsResync = true
		m.snap.now = msg.now
		m.bumpSnapGen()
		if m.notice == "refreshing..." {
			m.notice = ""
		}
		return true
	}
	m.snap.usage = msg.rep
	m.snap.usageBy = msg.by
	m.snap.usageAgent = msg.agent
	m.snap.usageSince = msg.sinceLbl
	m.snap.usageFleet = msg.fleet
	m.snap.allAnalytics = msg.allAnal
	m.snap.now = msg.now
	m.bumpSnapGen()
	if m.notice == "refreshing..." {
		m.notice = ""
	}
	return true
}

// tuiMergeFleetAndLocalQuotas merges remote peer quotas from fleetQuotas with
// localQuotas using MergeFleetQuotas so local refreshes never drop remote-only
// accounts or overwrite a healthy/fresher peer quota with a local 429/error.
// Both slices preserve any "@<peer>" provenance tags so fresher peer-adopted
// local entries also keep their freshness over older FleetSnapshots.
func tuiMergeFleetAndLocalQuotas(fleetQuotas, localQuotas []AccountQuota, localHost string, includeFleetLocal bool) ([]AccountQuota, int64) {
	if localHost == "" {
		localHost = LocalHostLabel()
	}
	var localSet []AccountQuota
	type remoteBucket struct {
		host   string
		quotas []AccountQuota
	}
	remoteByHost := map[string]*remoteBucket{}
	var remoteKeys []string
	addRemote := func(q AccountQuota, h string) {
		short := shortFleetHost(h)
		if short == "" {
			short = strings.TrimSpace(h)
		}
		key := strings.ToLower(short)
		b, seen := remoteByHost[key]
		if !seen {
			b = &remoteBucket{host: short}
			remoteByHost[key] = b
			remoteKeys = append(remoteKeys, key)
		}
		b.quotas = append(b.quotas, q)
	}
	stripSelfTag := func(q AccountQuota) AccountQuota {
		if idx := strings.LastIndex(q.Source, "@"); idx >= 0 {
			base := strings.TrimSpace(q.Source[:idx])
			if base == "" {
				base = "cached"
			}
			q.Source = base
		}
		return q
	}
	addQuota := func(q AccountQuota, allowLocal bool) {
		if h := quotaSourceHost(q.Source); h != "" {
			if fleetHostsMatch(h, localHost) || isLocalFleetTarget(h) {
				if allowLocal {
					localSet = append(localSet, stripSelfTag(q))
				}
				return
			}
			addRemote(q, h)
			return
		}
		if allowLocal {
			localSet = append(localSet, q)
		}
	}
	for _, q := range localQuotas {
		addQuota(q, true)
	}
	for _, q := range fleetQuotas {
		addQuota(q, includeFleetLocal)
	}
	var sets []fleetHostQuotas
	if len(localSet) > 0 {
		sets = append(sets, fleetHostQuotas{
			host:   localHost,
			local:  true,
			quotas: localSet,
		})
	}
	for _, k := range remoteKeys {
		b := remoteByHost[k]
		sets = append(sets, fleetHostQuotas{
			host:   b.host,
			local:  false,
			quotas: b.quotas,
		})
	}
	if len(sets) == 0 {
		return nil, 0
	}
	merged := MergeFleetQuotas(sets)
	var newest int64
	for _, q := range merged {
		if q.FetchedAt > newest {
			newest = q.FetchedAt
		}
	}
	return merged, newest
}

func tuiMergeFleetAndLocalOrgCredits(fleetCredits, localCredits *OrgCreditReport, localHost string, includeLocal bool) *OrgCreditReport {
	if localHost == "" {
		localHost = LocalHostLabel()
	}
	shortLocal := shortFleetHost(localHost)
	var sets []fleetHostOrgCredits
	if includeLocal && localCredits != nil && len(localCredits.Accounts) > 0 {
		sets = append(sets, fleetHostOrgCredits{
			host:    shortLocal,
			local:   true,
			credits: localCredits.Accounts,
		})
	}
	if fleetCredits != nil && len(fleetCredits.Accounts) > 0 {
		byHost := map[string][]OrgCreditAccount{}
		var hosts []string
		for _, a := range fleetCredits.Accounts {
			h := shortFleetHost(a.Host)
			if h == "" {
				h = shortLocal
			}
			if _, ok := byHost[h]; !ok {
				hosts = append(hosts, h)
			}
			byHost[h] = append(byHost[h], a)
		}
		for _, h := range hosts {
			sets = append(sets, fleetHostOrgCredits{
				host:    h,
				local:   strings.EqualFold(h, shortLocal),
				credits: byHost[h],
			})
		}
	}
	if len(sets) == 0 {
		if includeLocal {
			return localCredits
		}
		return nil
	}
	return MergeFleetOrgCredits(sets)
}

func (m *tuiModel) applyQuotaMsg(quotas []AccountQuota, at int64) {
	m.refreshingQuota = false
	m.localLoadedQuotas = true
	m.localQuotas = append([]AccountQuota(nil), quotas...)
	m.localQuotaAt = at
	if m.showsLocal() {
		m.snap.quotasFromCache = false
		m.snap.quotaErr = ""
	}
	m.projectQuotas()
	m.bumpQuotaGen()
	if m.quotaHistoryDir != "" && len(quotas) > 0 {
		_, _ = RecordQuotaHistory(m.quotaHistoryDir, quotas, firstNonEmpty(m.snap.host, LocalHostLabel()), at)
	}
	if m.detailOpen[tuiTabQuotas] {
		m.quotaHistNeedsFetch = true
	}
	if m.notice == "refreshing live quotas..." {
		m.notice = ""
	}
}

func (m *tuiModel) applyOrgCreditsMsg(credits *OrgCreditReport, errStr string) {
	m.refreshingOrgCredits = false
	m.localLoadedOrgCredits = true
	m.localOrgCreditsErr = strings.TrimSpace(errStr)
	if credits != nil {
		m.localOrgCredits = credits
		if m.localOrgCreditsErr == "" && len(credits.Accounts) == 0 && len(credits.Warnings) > 0 {
			m.localOrgCreditsErr = strings.Join(credits.Warnings, "; ")
		}
	}
	if m.showsLocal() {
		m.snap.orgCreditsFromCache = false
		m.snap.orgCreditsErr = m.localOrgCreditsErr
	}
	m.projectOrgCredits()
	m.bumpQuotaGen()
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
		trendHoverCol:        -1,
		quotaHistoryDir:      filepath.Dir(quotaCachePath()),
		quotaHistScrubCol:    -1,
		jobViewState:         DefaultJobViewState(),
		sessionViewState:     DefaultSessionViewState(),
		hostsSpec:            a.Hosts,
		fleetPeers:           peers,
		cachedFleetPeers:     append([]string(nil), peers...),
		cachedHasRemoteFleet: hasRemote,
		fleetEnabled:         hasRemote,
		fleetCache:           NewFleetCache(DefaultFleetCacheTTL),
		localOnly:            a.Local,
		bedsideDir:           firstNonEmpty(a.BedsideDir, cfg.BedsideDir),
		devBar:               devBuildBarSpec(),
		privacy:              priv,
		mouseEnabled:         !a.NoMouse,
		prCoordDirs:          cfg.PRCoordDirs,
		jobsDir:              filepath.Join(filepath.Dir(StateFile), "jobs"),
		senderAgent:          a.Agent,
	}
	if cfg != nil {
		m.quotaFilter = cfg.Quota
	}
	m.fleetCache.EnableRollupDiskCache("")
	if a.Since != nil {
		m.winIdx = nearestTuiWindow(*a.Since)
	}
	if a.UsageBy != "" {
		if a.UsageBy == "host" && !hasRemote {
			m.groupIdx = 0
		} else {
			for i, g := range tuiUsageGroups {
				if g == a.UsageBy {
					m.groupIdx = i
					break
				}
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
	case "quotas", "quota", "3":
		return tuiTabQuotas
	case "sessions", "session", "links", "4":
		return tuiTabSessions
	case "leases", "lease", "jobs", "job", "coord", "5":
		return tuiTabLeases
	case "inbox", "messages", "msg", "alerts", "6":
		return tuiTabInbox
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

// sinceDayNote names the first day of a window of whole days (" since Jun 9").
func (m *tuiModel) sinceDayNote() string {
	days := usageWindowDays(m.sinceSecs())
	if days == 0 {
		return ""
	}
	layout := " since Jan 2"
	if days > 180 {
		layout += " 2006"
	}
	return localDayStart(m.frameNow().Unix(), 1-days).Format(layout)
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
	r, err := callFn(map[string]any{"op": "status"}, "", 0)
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
	if qBy == "pr" || qBy == "host" {
		qBy = "agent"
	}
	rep := tr.Query(since, qBy, filterAgent, true, now)
	linked := tagLinkedUsageHost(tr.BuildLinkedReport(since, filterAgent, jobsDir, prDirs, now), LocalHostLabel())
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

type tuiGraphVisualState struct {
	trendDayIdx        int
	trendHoverCol      int
	trendPinned        bool
	quotaHistScrubCol  int
	quotaHistPinned    bool
	sessionScrubCol    int
	sessionScrubPinned bool
	jobScrubCol        int
	jobScrubPinned     bool
	quit               bool
	notice             string
}

func (m *tuiModel) graphMouseVisualState() tuiGraphVisualState {
	return tuiGraphVisualState{
		trendDayIdx:        m.trendDayIdx,
		trendHoverCol:      m.trendHoverCol,
		trendPinned:        m.trendPinned,
		quotaHistScrubCol:  m.quotaHistScrubCol,
		quotaHistPinned:    m.quotaHistPinned,
		sessionScrubCol:    m.sessionViewState.ScrubCol,
		sessionScrubPinned: m.sessionViewState.ScrubPinned,
		jobScrubCol:        m.jobViewState.ScrubCol,
		jobScrubPinned:     m.jobViewState.ScrubPinned,
		quit:               m.quit,
		notice:             m.notice,
	}
}

// handleKeyDirty runs handleKey and reports whether a frame redraw is actually
// needed. Pure mouse motion events and mouse release events that do not change
// any visible graph/hover/pin state return dirty=false to avoid redundant redraws.
func (m *tuiModel) handleKeyDirty(ev tuiKeyEvent) (dirty, requery, refresh, forceQuota bool) {
	if ev.kind == keyMouse {
		if dir, isWheel := tuiMouseWheelDir(ev.mouseBtn); isWheel && dir == 0 {
			return false, false, false, false
		}
		if tuiIsPureMouseMotion(ev) || ev.mouseRelease {
			before := m.graphMouseVisualState()
			requery, refresh, forceQuota = m.handleKey(ev)
			after := m.graphMouseVisualState()
			dirty = before != after || requery || refresh || forceQuota || m.quit
			return dirty, requery, refresh, forceQuota
		}
	}
	requery, refresh, forceQuota = m.handleKey(ev)
	return true, requery, refresh, forceQuota
}

// handleKey updates model state for one keypress. Returns needUsageRequery,
// needRefreshAll, needForceQuota.
func (m *tuiModel) handleKey(ev tuiKeyEvent) (requery bool, refresh bool, forceQuota bool) {
	if ev.kind == keyCtrlC {
		m.quit = true
		return false, false, false
	}
	if m.inboxComposeOpen {
		return m.handleInboxComposeKey(ev)
	}
	if m.hasActiveCoordModal() {
		return m.handleCoordModalKey(ev)
	}
	if m.showHosts {
		return m.handleHostsKey(ev)
	}
	if m.showHelp {
		switch ev.kind {
		case keyEsc:
			m.showHelp = false
			m.helpScroll = 0
			m.invalidateViewportBounds()
		case keyUp:
			m.scrollHelp(-1)
		case keyDown:
			m.scrollHelp(1)
		case keyPgUp, keyCtrlU:
			m.scrollHelp(-max(4, m.layout.viewBodyH/2))
		case keyPgDn, keyCtrlD:
			m.scrollHelp(max(4, m.layout.viewBodyH/2))
		case keyHome:
			m.helpScroll = 0
		case keyEnd:
			m.helpScroll = 100000
		case keyMouse:
			if ev.mouseRelease {
				return false, false, false
			}
			if dir, isWheel := tuiMouseWheelDir(ev.mouseBtn); isWheel {
				if dir != 0 {
					m.scrollHelp(dir * 3)
				}
				return false, false, false
			}
			if tuiIsPureMouseMotion(ev) {
				return false, false, false
			}
			switch ev.mouseBtn & 3 {
			case 0, 2:
				m.showHelp = false
				m.helpScroll = 0
				m.invalidateViewportBounds()
			}
		case keyChar:
			switch ev.ch {
			case '?', 'q', 'Q':
				m.showHelp = false
				m.helpScroll = 0
				m.invalidateViewportBounds()
			case 'H', 'S':
				m.showHelp = false
				m.helpScroll = 0
				m.openHostsOverlay()
			case 'j':
				m.scrollHelp(1)
			case 'k':
				m.scrollHelp(-1)
			case 'J':
				m.scrollHelp(3)
			case 'K':
				m.scrollHelp(-3)
			case 'g':
				m.helpScroll = 0
			case 'G':
				m.helpScroll = 100000
			}
		}
		return false, false, false
	}
	if m.jobViewOpen {
		return m.handleJobViewKey(ev)
	}
	if m.sessionViewOpen {
		return m.handleSessionViewKey(ev)
	}
	switch ev.kind {
	case keyMouse:
		if dir, isWheel := tuiMouseWheelDir(ev.mouseBtn); isWheel {
			if dir != 0 {
				m.handleMouseWheel(dir, ev.mouseCol, ev.mouseRow)
			}
			return false, false, false
		}
		if m.tab == tuiTabUsage && !m.usagePending {
			b, dayCount, _ := m.layout.chartBounds()
			if m.trendMouse.handleTrendMouse(ev, b, dayCount, &m.trendDayIdx, &m.trendHoverCol, &m.trendPinned) {
				return false, false, false
			}
		} else {
			m.trendMouse.reset()
		}
		if m.tab == tuiTabQuotas && m.detailOpen[tuiTabQuotas] {
			b, _, _ := m.layout.chartBounds()
			if m.quotaHistMouse.handleMouse(ev, b, &m.quotaHistScrubCol, &m.quotaHistPinned) {
				return false, false, false
			}
		} else {
			m.quotaHistMouse.reset()
		}
		if ev.mouseRelease || tuiIsPureMouseMotion(ev) {
			return false, false, false
		}
		switch ev.mouseBtn & 3 {
		case 2: // right click = back / close drawer
			return m.handleKey(tuiKeyEvent{kind: keyEsc})
		case 0: // left click
			if tab, ok := m.layout.hitTab(ev.mouseCol, ev.mouseRow); ok {
				m.switchTab(tab)
				return false, false, false
			}
			if idx, ok := m.layout.hitListRow(m.tab, ev.mouseRow); ok {
				if idx == m.cursor[m.tab] {
					return m.activateSelected()
				}
				m.cursor[m.tab] = idx
				m.autoReveal = true
				if m.tab == tuiTabQuotas && m.detailOpen[tuiTabQuotas] {
					m.resetQuotaHistScrub()
					m.quotaHistNeedsFetch = true
				}
				return false, false, false
			}
			if reg, ok := m.layout.hitRegion(ev.mouseCol, ev.mouseRow); ok {
				switch reg.Kind {
				case "overview_quotas":
					m.switchTab(tuiTabQuotas)
				case "overview_usage":
					m.switchTab(tuiTabUsage)
				case "overview_active":
					m.switchTab(tuiTabSessions)
				case "overview_host":
					m.switchTab(tuiTabLeases)
				case "overview_standby":
					if m.fleetEnabled {
						m.showOfflineHosts = !m.showOfflineHosts
						m.invalidateViewportBounds()
						if m.showOfflineHosts {
							m.notice = "showing standby & disconnected hosts"
						} else {
							m.notice = "standby & disconnected hosts collapsed"
						}
					}
				case "overview_hosts_settings":
					m.openHostsOverlay()
				case "overview_inbox":
					m.switchTab(tuiTabInbox)
				case "detail":
					if reg.HeaderRow > 0 && ev.mouseRow == reg.HeaderRow && m.detailOpen[m.tab] {
						m.detailOpen[m.tab] = false
						if m.tab == tuiTabQuotas {
							m.resetQuotaHistScrub()
						}
						m.notice = ""
						m.invalidateViewportBounds()
					}
				}
			}
		}
		return false, false, false
	case keyTab, keyRight:
		m.switchTab((m.tab + 1) % tuiTabCount)
	case keyBacktab, keyLeft:
		m.switchTab((m.tab + tuiTabCount - 1) % tuiTabCount)
	case keyUp:
		m.moveCursor(-1)
	case keyDown:
		m.moveCursor(1)
	case keyPgUp:
		if m.tab == tuiTabOverview || (m.layout.viewBodyH > 0 && m.layout.viewTotalLines > m.layout.viewBodyH) {
			step := max(6, m.layout.viewBodyH-2)
			m.scrollViewport(-step)
		} else {
			m.moveCursor(-10)
		}
	case keyPgDn:
		if m.tab == tuiTabOverview || (m.layout.viewBodyH > 0 && m.layout.viewTotalLines > m.layout.viewBodyH) {
			step := max(6, m.layout.viewBodyH-2)
			m.scrollViewport(step)
		} else {
			m.moveCursor(10)
		}
	case keyCtrlU:
		m.scrollViewport(-max(6, m.layout.viewBodyH/2))
	case keyCtrlD:
		m.scrollViewport(max(6, m.layout.viewBodyH/2))
	case keyHome:
		prev := m.cursor[m.tab]
		m.cursor[m.tab] = 0
		m.scroll[m.tab] = 0
		m.viewScroll[m.tab] = 0
		m.autoReveal = false
		if m.tab == tuiTabQuotas && m.detailOpen[tuiTabQuotas] && prev != 0 {
			m.resetQuotaHistScrub()
			m.quotaHistNeedsFetch = true
		}
	case keyEnd:
		if m.tab != tuiTabOverview {
			m.moveCursor(100000)
		}
		m.scrollViewport(100000)
	case keyEnter:
		return m.activateSelected()
	case keyEsc:
		m.trendMouse.reset()
		m.quotaHistMouse.reset()
		if m.tab == tuiTabUsage && m.trendPinned {
			m.trendPinned = false
			m.trendDayIdx = -1
			m.trendHoverCol = -1
			m.notice = ""
			return false, false, false
		}
		if m.tab == tuiTabQuotas && m.detailOpen[tuiTabQuotas] && (m.quotaHistPinned || m.quotaHistScrubCol >= 0) {
			m.quotaHistPinned = false
			m.quotaHistScrubCol = -1
			m.notice = ""
			return false, false, false
		}
		if m.detailOpen[m.tab] {
			m.detailOpen[m.tab] = false
			m.notice = ""
			m.invalidateViewportBounds()
			return false, false, false
		}
		if m.tab == tuiTabUsage && m.drillFromAgent {
			m.drillFromAgent = false
			m.groupIdx = 0 // back to agent
			m.agentIdx = 0 // all agents
			m.cursor[tuiTabUsage] = 0
			m.scroll[tuiTabUsage] = 0
			m.viewScroll[tuiTabUsage] = 0
			m.invalidateViewportBounds()
			m.notice = "back to all agents"
			return true, false, false
		}
		if m.tab == tuiTabUsage && m.drillFromHost {
			m.drillFromHost = false
			m.hostFilter = ""
			if m.fleetEnabled {
				m.groupIdx = tuiUsageGroupIndex("host")
			} else {
				m.groupIdx = 0
			}
			m.cursor[tuiTabUsage] = 0
			m.scroll[tuiTabUsage] = 0
			m.viewScroll[tuiTabUsage] = 0
			m.invalidateViewportBounds()
			m.notice = "back to all hosts"
			return true, false, false
		}
	case keyChar:
		switch ev.ch {
		case 'q', 'Q':
			m.quit = true
		case '?':
			m.showHelp = true
			m.helpScroll = 0
			m.invalidateViewportBounds()
		case '1':
			m.switchTab(tuiTabOverview)
		case '2':
			m.switchTab(tuiTabUsage)
		case '3':
			m.switchTab(tuiTabQuotas)
		case '4':
			m.switchTab(tuiTabSessions)
		case '5':
			m.switchTab(tuiTabLeases)
		case '6':
			m.switchTab(tuiTabInbox)
		case 'H':
			if m.tab == tuiTabQuotas {
				m.showHiddenQuotas = !m.showHiddenQuotas
				m.detailOpen[tuiTabQuotas] = false
				m.cursor[tuiTabQuotas] = 0
				m.scroll[tuiTabQuotas] = 0
				m.viewScroll[tuiTabQuotas] = 0
				m.resetQuotaHistScrub()
				m.invalidateViewportBounds()
				if m.showHiddenQuotas {
					m.notice = "showing hidden quota accounts"
				} else {
					m.notice = "hidden quota accounts hidden"
				}
			} else {
				m.openHostsOverlay()
			}
		case 'S':
			m.openHostsOverlay()
		case 'o':
			if m.fleetEnabled {
				m.showOfflineHosts = !m.showOfflineHosts
				m.invalidateViewportBounds()
				if m.showOfflineHosts {
					m.notice = "showing standby & disconnected hosts"
				} else {
					m.notice = "standby & disconnected hosts collapsed"
				}
			}
		case 'h':
			m.switchTab((m.tab + tuiTabCount - 1) % tuiTabCount)
		case 'l':
			m.switchTab((m.tab + 1) % tuiTabCount)
		case 'j':
			m.moveCursor(1)
		case 'k':
			m.moveCursor(-1)
		case 'J':
			m.scrollViewport(3)
		case 'K':
			m.scrollViewport(-3)
		case 'g':
			prev := m.cursor[m.tab]
			m.cursor[m.tab] = 0
			m.scroll[m.tab] = 0
			m.viewScroll[m.tab] = 0
			m.autoReveal = false
			if m.tab == tuiTabQuotas && m.detailOpen[tuiTabQuotas] && prev != 0 {
				m.resetQuotaHistScrub()
				m.quotaHistNeedsFetch = true
			}
		case 'G':
			if m.tab != tuiTabOverview {
				m.moveCursor(100000)
			}
			m.scrollViewport(100000)
		case 'i':
			if m.rowCount(m.tab) > 0 {
				m.detailOpen[m.tab] = !m.detailOpen[m.tab]
				m.invalidateViewportBounds()
				if m.detailOpen[m.tab] {
					m.autoReveal = true
					if m.tab == tuiTabQuotas {
						m.resetQuotaHistScrub()
						m.quotaHistNeedsFetch = true
					}
				} else if m.tab == tuiTabQuotas {
					m.resetQuotaHistScrub()
				}
			}
		case ' ':
			return m.activateSelected()
		case 'w':
			m.winIdx = (m.winIdx + 1) % len(tuiWindows)
			m.cursor[tuiTabUsage] = 0
			m.cursor[tuiTabSessions] = 0
			m.resetQuotaHistScrub()
			m.quotaHistCache = nil
			if m.detailOpen[tuiTabQuotas] {
				m.quotaHistNeedsFetch = true
			}
			m.invalidateViewportBounds()
			m.notice = "window: " + m.sinceLabel() + m.sinceDayNote()
			return true, false, false
		case 'v':
			m.drillFromAgent = false
			m.drillFromHost = false
			m.hostFilter = ""
			m.detailOpen[tuiTabUsage] = false
			m.groupIdx = (m.groupIdx + 1) % len(tuiUsageGroups)
			if !m.fleetEnabled && tuiUsageGroups[m.groupIdx] == "host" {
				m.groupIdx = (m.groupIdx + 1) % len(tuiUsageGroups)
			}
			m.cursor[tuiTabUsage] = 0
			m.scroll[tuiTabUsage] = 0
			m.viewScroll[tuiTabUsage] = 0
			m.invalidateViewportBounds()
			m.notice = "group by: " + m.usageBy()
			return true, false, false
		case 'a':
			if m.tab == tuiTabInbox {
				m.cycleInboxFilter()
				return false, false, false
			}
			m.drillFromAgent = false
			m.agentIdx = (m.agentIdx + 1) % (len(AgentKinds) + 1)
			m.cursor[tuiTabUsage] = 0
			m.cursor[tuiTabSessions] = 0
			m.invalidateViewportBounds()
			lbl := m.filterAgent()
			if lbl == "" {
				lbl = "all"
			}
			m.notice = "agent filter: " + lbl
			return true, false, false
		case 'u':
			if m.tab == tuiTabInbox {
				m.toggleInboxUnreadFilter()
				return false, false, false
			} else if m.tab == tuiTabLeases {
				m.openCoordUnlock()
				return false, false, false
			}
		case 'y':
			if m.tab == tuiTabLeases {
				m.openCoordWhy()
				return false, false, false
			}
		case 'C':
			if m.tab == tuiTabLeases {
				m.openCoordCheck()
				return false, false, false
			}
		case 'P':
			if m.tab == tuiTabLeases {
				m.openCoordPeaks()
				return false, false, false
			}
		case 'x':
			if m.tab == tuiTabLeases {
				m.openCoordRelease()
				return false, false, false
			}
		case 'm', 'n':
			if m.tab == tuiTabInbox {
				m.openInboxComposer()
				return false, false, false
			}
		case 'b':
			m.showBedside = !m.showBedside
			m.invalidateViewportBounds()
			if m.showBedside {
				m.notice = "bedside comparison: on"
				return true, false, false
			}
			m.notice = "bedside comparison: off"
		case '[', ',':
			if m.tab == tuiTabUsage {
				m.stepTrendDay(-1)
			} else if m.tab == tuiTabQuotas && m.detailOpen[tuiTabQuotas] {
				m.stepQuotaHistScrub(-1)
			}
		case ']', '.':
			if m.tab == tuiTabUsage {
				m.stepTrendDay(1)
			} else if m.tab == tuiTabQuotas && m.detailOpen[tuiTabQuotas] {
				m.stepQuotaHistScrub(1)
			}
		case 'd':
			if m.tab == tuiTabUsage {
				m.toggleTrendInspect()
			} else if m.tab == tuiTabLeases {
				m.openCoordDemote()
				return false, false, false
			}
		case 'c':
			m.chartByCost = !m.chartByCost
			if m.chartByCost {
				m.notice = "trend chart: token spend (USD)"
			} else {
				m.notice = "trend chart: tokens"
			}
		case 'f':
			if !m.hasRemoteFleet() {
				m.notice = "no fleet peers configured (use --hosts H1,H2 or [fleet] in config.toml)"
			} else {
				m.fleetEnabled = !m.fleetEnabled
				m.hostFilter = ""
				m.drillFromHost = false
				m.resetQuotaHistScrub()
				m.quotaHistCache = nil
				if m.detailOpen[tuiTabQuotas] {
					m.quotaHistNeedsFetch = true
				}
				if m.fleetEnabled {
					m.notice = "fleet mode: on"
				} else {
					m.notice = "fleet mode: local only"
					if m.usageBy() == "host" {
						m.groupIdx = 0
					}
				}
				m.projectSources()
				m.bumpLinkedGen()
				if !m.fleetEnabled || m.snap.fleet != nil {
					m.projectErrors()
				}
				m.bumpSnapGen()
				return true, false, false
			}
		case 'p':
			m.privacy = (m.privacy + 1) % 3
			m.notice = "privacy: " + tuiPrivacyLabel(m.privacy)
		case 'r':
			resetFleetMachineState()
			resetFleetOfflineBackoff()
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
// Never activates Loading or Error placeholder rows.
func (m *tuiModel) activateSelected() (requery bool, refresh bool, forceQuota bool) {
	if m.rowCount(m.tab) <= 0 {
		return false, false, false
	}
	switch m.tab {
	case tuiTabUsage:
		if m.usageBy() == "host" && !m.usageIsLoading() && len(m.snap.usage.Rows) > 0 {
			idx := min(m.cursor[tuiTabUsage], len(m.snap.usage.Rows)-1)
			hostKey := m.snap.usage.Rows[idx].Key
			m.hostFilter = hostKey
			m.drillFromHost = true
			m.groupIdx = 0 // agent
			m.detailOpen[tuiTabUsage] = false
			m.cursor[tuiTabUsage] = 0
			m.scroll[tuiTabUsage] = 0
			m.notice = hostKey + " usage (Esc: back)"
			return true, false, false
		}
		if m.usageBy() == "agent" && !m.usageIsLoading() && len(m.snap.usage.Rows) > 0 {
			idx := min(m.cursor[tuiTabUsage], len(m.snap.usage.Rows)-1)
			agent := m.snap.usage.Rows[idx].Key
			m.setFilterAgent(agent)
			m.groupIdx = tuiUsageGroupIndex("model")
			m.drillFromAgent = true
			m.detailOpen[tuiTabUsage] = false
			m.cursor[tuiTabUsage] = 0
			m.scroll[tuiTabUsage] = 0
			m.notice = agent + " models (Esc: back)"
			return true, false, false
		}
		m.detailOpen[tuiTabUsage] = !m.detailOpen[tuiTabUsage]
		m.invalidateViewportBounds()
		if m.detailOpen[tuiTabUsage] {
			m.autoReveal = true
		}
	case tuiTabSessions:
		if !m.linkedIsLoading() && len(m.snap.linked.Sessions) > 0 {
			idx := min(m.cursor[tuiTabSessions], len(m.snap.linked.Sessions)-1)
			m.openSessionViewFromTab(m.snap.linked.Sessions[idx])
		}
	case tuiTabQuotas:
		m.detailOpen[tuiTabQuotas] = !m.detailOpen[tuiTabQuotas]
		m.invalidateViewportBounds()
		m.resetQuotaHistScrub()
		if m.detailOpen[tuiTabQuotas] {
			m.autoReveal = true
			m.quotaHistNeedsFetch = true
		}
	case tuiTabLeases:
		if job, ok := m.selectedJobSummary(); ok {
			m.openJobViewFromTab(job)
		} else {
			m.detailOpen[tuiTabLeases] = !m.detailOpen[tuiTabLeases]
			m.invalidateViewportBounds()
			if m.detailOpen[tuiTabLeases] {
				m.autoReveal = true
			}
		}
	case tuiTabInbox:
		m.detailOpen[tuiTabInbox] = !m.detailOpen[tuiTabInbox]
		m.invalidateViewportBounds()
		if m.detailOpen[tuiTabInbox] {
			m.autoReveal = true
		}
	}
	return false, false, false
}

func (m *tuiModel) visibleRecentJobs() []TuiJobSummary {
	if !m.snap.loadedJobs || !m.jobsScopeMatches() || (m.fleetEnabled && !m.snap.loadedFleet) {
		return nil
	}
	return m.activeRecentJobs()
}

func (m *tuiModel) selectedJobSummary() (TuiJobSummary, bool) {
	leases := m.activeLeases()
	waiting := m.activeQueue()
	recent := m.visibleRecentJobs()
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
	if idx < len(recent) {
		return recent[idx], true
	}
	return TuiJobSummary{}, false
}

// ---------------------------------------------------------------- Bidirectional Navigation Stack & Breadcrumbs

func (m *tuiModel) navStackTopKind() tuiNavKind {
	if len(m.navStack) == 0 {
		return tuiNavNone
	}
	return m.navStack[len(m.navStack)-1].kind
}

func (m *tuiModel) pushNavFrame(frame tuiNavFrame) {
	if len(m.navStack) >= tuiNavStackMax {
		// Drop oldest frame so cyclic Session <-> Job <-> Session hops stay bounded.
		copy(m.navStack, m.navStack[1:])
		m.navStack[len(m.navStack)-1] = frame
		return
	}
	m.navStack = append(m.navStack, frame)
}

func (m *tuiModel) openSessionViewFromTab(sess LinkedSession) {
	m.navOriginTab = m.tab
	m.navStack = nil
	m.trendMouse.reset()
	m.jobGraphMouse.reset()
	m.sessionGraphMouse.reset()
	m.jobViewCache = nil
	m.sessionViewCache = nil
	m.jobViewOpen = false
	m.jobViewSeries = nil
	m.jobViewNeedsFetch = false
	m.sessionViewOpen = true
	m.sessionViewSession = sess
	m.sessionViewSeries = nil
	m.sessionViewNeedsFetch = true
	m.sessionViewState = DefaultSessionViewState()
	m.notice = ""
}

func (m *tuiModel) openJobViewFromTab(job TuiJobSummary) {
	m.navOriginTab = m.tab
	m.navStack = nil
	m.trendMouse.reset()
	m.jobGraphMouse.reset()
	m.sessionGraphMouse.reset()
	m.jobViewCache = nil
	m.sessionViewCache = nil
	m.sessionViewOpen = false
	m.sessionViewSeries = nil
	m.sessionViewNeedsFetch = false
	m.jobViewOpen = true
	m.jobViewJob = job
	m.jobViewSeries = nil
	m.jobViewNeedsFetch = true
	m.jobViewState = DefaultJobViewState()
	m.notice = ""
}

func (m *tuiModel) jumpSessionToJob(job TuiJobSummary) {
	m.sessionGraphMouse.reset()
	m.jobGraphMouse.reset()
	m.jobViewCache = nil
	if m.sessionViewOpen {
		m.pushNavFrame(tuiNavFrame{
			kind:          tuiNavSession,
			session:       m.sessionViewSession,
			sessionSeries: m.sessionViewSeries,
			sessionState:  cloneSessionViewState(m.sessionViewState),
		})
	}
	m.sessionViewOpen = false
	m.sessionViewSeries = nil
	m.sessionViewNeedsFetch = false
	m.jobViewOpen = true
	m.jobViewJob = job
	m.jobViewSeries = nil
	m.jobViewNeedsFetch = true
	m.jobViewState = DefaultJobViewState()
	m.notice = ""
}

func (m *tuiModel) jumpJobToSession(sess LinkedSession, focusSubID string) {
	m.sessionGraphMouse.reset()
	m.jobGraphMouse.reset()
	m.sessionViewCache = nil
	if m.jobViewOpen {
		m.pushNavFrame(tuiNavFrame{
			kind:      tuiNavJob,
			job:       m.jobViewJob,
			jobSeries: m.jobViewSeries,
			jobState:  m.jobViewState,
		})
	}
	m.jobViewOpen = false
	m.jobViewSeries = nil
	m.jobViewNeedsFetch = false
	m.sessionViewOpen = true
	m.sessionViewSession = sess
	m.sessionViewSeries = nil
	m.sessionViewNeedsFetch = true
	m.sessionViewState = DefaultSessionViewState()
	if focusSubID != "" {
		m.sessionViewState.ExpandedSubID = focusSubID
		m.focusSessionTreeItemByKey(sessionTreeKindSubagent, focusSubID)
	}
	m.notice = ""
}

func (m *tuiModel) popNavFrame() {
	m.sessionGraphMouse.reset()
	m.jobGraphMouse.reset()
	m.trendMouse.reset()
	m.sessionViewCache = nil
	m.jobViewCache = nil
	if len(m.navStack) > 0 {
		top := m.navStack[len(m.navStack)-1]
		m.navStack = m.navStack[:len(m.navStack)-1]
		switch top.kind {
		case tuiNavSession:
			m.jobViewOpen = false
			m.jobViewSeries = nil
			m.jobViewNeedsFetch = false
			m.sessionViewOpen = true
			m.sessionViewSession = top.session
			m.sessionViewSeries = top.sessionSeries
			m.sessionViewNeedsFetch = top.sessionSeries == nil
			m.sessionViewState = cloneSessionViewState(top.sessionState)
		case tuiNavJob:
			m.sessionViewOpen = false
			m.sessionViewSeries = nil
			m.sessionViewNeedsFetch = false
			m.jobViewOpen = true
			m.jobViewJob = top.job
			m.jobViewSeries = top.jobSeries
			m.jobViewNeedsFetch = top.jobSeries == nil
			m.jobViewState = top.jobState
		}
		m.notice = ""
		return
	}
	// Stack empty: exit full-screen view back to originating tab.
	m.jobViewOpen = false
	m.jobViewSeries = nil
	m.jobViewNeedsFetch = false
	m.sessionViewOpen = false
	m.sessionViewSeries = nil
	m.sessionViewNeedsFetch = false
	if m.navOriginTab >= 0 && m.navOriginTab < tuiTabCount {
		m.tab = m.navOriginTab
	}
	m.notice = ""
}

func navBreadcrumbWithHost(base, host string, r *tuiPrivacyRedactor, showHost bool) string {
	if showHost && strings.TrimSpace(host) != "" {
		h := shortFleetHost(host)
		if r != nil && r.level > 0 {
			h = r.host(h)
		}
		if h != "" {
			return base + "@" + h
		}
	}
	return base
}

func navBreadcrumbSessionLabelWithHost(sess LinkedSession, r *tuiPrivacyRedactor, showHost bool) string {
	id := strings.TrimSpace(sess.Session)
	var base string
	if r != nil && r.level > 0 {
		if id != "" {
			base = r.alias("sess", id)
		} else {
			base = r.repo(firstNonEmpty(sess.Repo, "session"))
		}
	} else if id == "" {
		base = firstNonEmpty(sess.Repo, "session")
	} else {
		base = truncateRunes(id, 14)
	}
	return navBreadcrumbWithHost(base, sess.Host, r, showHost)
}

func navBreadcrumbJobLabelWithHost(job TuiJobSummary, r *tuiPrivacyRedactor, showHost bool) string {
	id := strings.TrimSpace(job.ID)
	lbl := strings.TrimSpace(job.Label)
	var base string
	if r != nil && r.level > 0 {
		if r.level >= 2 {
			if id != "" {
				base = strings.ToUpper(r.alias("j", id))
			} else {
				base = r.alias("job", firstNonEmpty(lbl, "job"))
			}
		} else if id != "" {
			base = truncateRunes(id, 14)
		} else {
			base = r.alias("job", firstNonEmpty(lbl, "job"))
		}
	} else {
		base = truncateRunes(firstNonEmpty(id, firstNonEmpty(lbl, "job")), 14)
	}
	return navBreadcrumbWithHost(base, job.Host, r, showHost)
}

func (m *tuiModel) navBreadcrumbSegments(r *tuiPrivacyRedactor) []string {
	if !m.sessionViewOpen && !m.jobViewOpen {
		return nil
	}
	origin := m.navOriginTab
	if origin < 0 || origin >= tuiTabCount {
		origin = m.tab
	}
	segs := make([]string, 0, len(m.navStack)+2)
	segs = append(segs, fmt.Sprintf("%d:%s", int(origin)+1, tuiTabNames[origin]))
	for _, fr := range m.navStack {
		switch fr.kind {
		case tuiNavSession:
			segs = append(segs, navBreadcrumbSessionLabelWithHost(fr.session, r, m.fleetEnabled))
		case tuiNavJob:
			segs = append(segs, navBreadcrumbJobLabelWithHost(fr.job, r, m.fleetEnabled))
		}
	}
	if m.jobViewOpen {
		segs = append(segs, navBreadcrumbJobLabelWithHost(m.jobViewJob, r, m.fleetEnabled))
	} else if m.sessionViewOpen {
		segs = append(segs, navBreadcrumbSessionLabelWithHost(m.sessionViewSession, r, m.fleetEnabled))
	}
	return segs
}

func (m *tuiModel) renderBreadcrumbBar(width int, pal tuiPalette, r *tuiPrivacyRedactor) string {
	segs := m.navBreadcrumbSegments(r)
	if len(segs) == 0 || width < 16 {
		return ""
	}
	sep := " › "
	sepW := utf8.RuneCountInString(sep)

	// Elide oldest segments first, then drop origin if needed so the current
	// view segment is always preserved in full whenever it fits in width-1.
	display := append([]string(nil), segs...)
	calcW := func(parts []string) int {
		tot := 1 // leading space
		for i, p := range parts {
			if i > 0 {
				tot += sepW
			}
			tot += utf8.RuneCountInString(p)
		}
		return tot
	}
	if calcW(display) > width-1 && len(display) >= 2 {
		cur := display[len(display)-1]
		// 1. Try [origin, "…", trailing...] dropping older middle segments first.
		best := []string(nil)
		if len(display) > 2 {
			for tailStart := 2; tailStart < len(display); tailStart++ {
				cand := make([]string, 0, 2+len(display)-tailStart)
				cand = append(cand, display[0], "…")
				cand = append(cand, display[tailStart:]...)
				if calcW(cand) <= width-1 {
					best = cand
					break
				}
			}
		}
		// 2. If [origin, "…", cur] still overflows, drop origin to keep "… › cur".
		if best == nil {
			cand := []string{"…", cur}
			if calcW(cand) <= width-1 {
				best = cand
			} else {
				// 3. Ultra-narrow fallback: show current view label directly.
				best = []string{truncateRunes(cur, max(4, width-2))}
			}
		}
		display = best
	}

	var b strings.Builder
	b.WriteByte(' ')
	for i, seg := range display {
		if i > 0 {
			b.WriteString(pal.dim)
			b.WriteString(sep)
			b.WriteString(pal.reset)
		}
		if i == len(display)-1 {
			b.WriteString(pal.accent)
			b.WriteString(seg)
			b.WriteString(pal.reset)
		} else {
			b.WriteString(pal.dim)
			b.WriteString(seg)
			b.WriteString(pal.reset)
		}
	}
	if len(m.navStack) > 0 && width >= 60 {
		depthNote := fmt.Sprintf("  (%d deep · Esc/Bksp:back)", len(m.navStack))
		if tuiVisibleWidth(b.String())+utf8.RuneCountInString(depthNote) <= width {
			b.WriteString(pal.dim)
			b.WriteString(depthNote)
			b.WriteString(pal.reset)
		}
	}
	return tuiFit(b.String(), width)
}

func (m *tuiModel) rowCount(tab tuiTab) int {
	switch tab {
	case tuiTabOverview:
		return 0
	case tuiTabUsage:
		if m.usageBy() == "pr" {
			if m.linkedIsLoading() {
				return 0
			}
			return len(m.snap.linked.PRs)
		}
		if m.usageIsLoading() {
			return 0
		}
		return len(m.snap.usage.Rows)
	case tuiTabSessions:
		if m.linkedIsLoading() {
			return 0
		}
		return len(m.snap.linked.Sessions)
	case tuiTabQuotas:
		return tuiCountQuotaRows(m.visibleQuotas()) + tuiCountOrgCreditRows(m.snap.orgCredits)
	case tuiTabLeases:
		leases := m.activeLeases()
		waiting := m.activeQueue()
		recent := m.visibleRecentJobs()
		return len(leases) + len(waiting) + len(recent)
	case tuiTabInbox:
		if m.inboxIsLoading() {
			return 0
		}
		return len(m.filteredInboxMessages())
	default:
		return 0
	}
}

func (m *tuiModel) moveCursor(delta int) {
	if m.tab == tuiTabOverview {
		// Overview has no selectable rows; j/k scrolls the overview vertically
		// on short/mobile screens.
		m.scrollViewport(delta)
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
	m.autoReveal = true
	if m.tab == tuiTabQuotas && m.detailOpen[tuiTabQuotas] {
		m.resetQuotaHistScrub()
		m.quotaHistNeedsFetch = true
	}
}

func (m *tuiModel) invalidateViewportBounds() {
	m.layout.viewBodyH = 0
	m.layout.viewTotalLines = 0
}

func (m *tuiModel) switchTab(tab tuiTab) {
	if m.tab != tab {
		m.tab = tab
		m.trendMouse.reset()
		m.quotaHistMouse.reset()
		m.invalidateViewportBounds()
	}
	m.notice = ""
}

func (m *tuiModel) scrollViewport(delta int) {
	s := m.viewScroll[m.tab] + delta
	if s < 0 {
		s = 0
	}
	if m.layout.viewBodyH > 0 {
		maxS := max(0, m.layout.viewTotalLines-m.layout.viewBodyH)
		if s > maxS {
			s = maxS
		}
	}
	m.viewScroll[m.tab] = s
	if m.tab == tuiTabOverview {
		m.scroll[tuiTabOverview] = s
	}
	m.autoReveal = false
}

func (m *tuiModel) scrollHelp(delta int) {
	s := m.helpScroll + delta
	if s < 0 {
		s = 0
	}
	if m.layout.viewBodyH > 0 {
		maxS := max(0, m.layout.viewTotalLines-m.layout.viewBodyH)
		if s > maxS {
			s = maxS
		}
	}
	m.helpScroll = s
}

func (m *tuiModel) handleMouseWheel(dir, col, row int) {
	if m.tab == tuiTabOverview {
		m.scrollViewport(dir * 3)
		return
	}
	hasOverflow := m.layout.viewTotalLines > m.layout.viewBodyH && m.layout.viewBodyH > 0
	reg, hit := m.layout.hitRegion(col, row)
	if hit && (reg.Kind == "list" || reg.ListCount > 0) && reg.Tab == m.tab {
		n := m.rowCount(m.tab)
		cur := m.cursor[m.tab]
		if (dir < 0 && cur > 0) || (dir > 0 && cur < n-1) {
			m.moveCursor(dir)
			return
		}
		if hasOverflow {
			m.scrollViewport(dir * 3)
		}
		return
	}
	if hasOverflow {
		m.scrollViewport(dir * 3)
		return
	}
	m.moveCursor(dir)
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
	m.trendMouse.reset()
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
	m.trendHoverCol = -1
	m.trendPinned = true
}

func (m *tuiModel) toggleTrendInspect() {
	m.trendMouse.reset()
	if m.trendPinned && m.trendDayIdx >= 0 {
		m.trendPinned = false
		m.trendDayIdx = -1
		m.trendHoverCol = -1
		return
	}
	if idx := m.peakTrendDayIndex(); idx >= 0 {
		m.trendDayIdx = idx
		m.trendHoverCol = -1
		m.trendPinned = true
	}
}

func (m *tuiModel) resetQuotaHistScrub() {
	m.quotaHistMouse.reset()
	m.quotaHistScrubCol = -1
	m.quotaHistPinned = false
}

func (m *tuiModel) stepQuotaHistScrub(delta int) {
	m.quotaHistMouse.reset()
	b, _, ok := m.layout.chartBounds()
	plotW := b.plotWidth
	if !ok || plotW <= 0 {
		if m.quotaHistCache != nil && m.quotaHistCache.plotW > 0 {
			plotW = m.quotaHistCache.plotW
		} else {
			return
		}
	}
	if m.quotaHistScrubCol < 0 || m.quotaHistScrubCol >= plotW {
		if delta < 0 {
			m.quotaHistScrubCol = plotW - 1
		} else {
			m.quotaHistScrubCol = 0
		}
	} else {
		m.quotaHistScrubCol += delta
		if m.quotaHistScrubCol < 0 {
			m.quotaHistScrubCol = 0
		} else if m.quotaHistScrubCol >= plotW {
			m.quotaHistScrubCol = plotW - 1
		}
	}
	m.quotaHistPinned = true
}

const tuiEscFlushDelay = 30 * time.Millisecond

// tuiShouldArmEscFlushTimer reports whether pending holds a lone Escape byte
// that needs the 30ms disambiguation timeout. Multi-byte incomplete CSI/SGR/SS3/
// X10/UTF-8 sequences stay buffered until their continuation bytes arrive so
// slow SSH packets never tear an SGR mouse report into Esc + digit tab switches.
func tuiShouldArmEscFlushTimer(pending []byte) bool {
	return len(pending) == 1 && pending[0] == 0x1b
}

func tuiDecodeKeys(s string) []tuiKeyEvent {
	evs, _ := tuiDecodeKeysStream([]byte(s), true)
	return evs
}

// tuiAppendKeyEvent appends ev to out while coalescing consecutive pure mouse
// motion events that share the same button mask (e.g. rapid hover btn=35 or
// left-drag btn=32 bursts) so only the latest pointer coordinates are kept.
// Clicks, releases, wheel events, button-mask transitions, and keys are never dropped.
func tuiAppendKeyEvent(out []tuiKeyEvent, ev tuiKeyEvent) []tuiKeyEvent {
	if len(out) > 0 && tuiIsPureMouseMotion(ev) && tuiIsPureMouseMotion(out[len(out)-1]) && out[len(out)-1].mouseBtn == ev.mouseBtn {
		out[len(out)-1] = ev
		return out
	}
	return append(out, ev)
}

// tuiIncompleteEscape reports whether tail (starting with 0x1b) is a valid
// prefix of an incomplete CSI, SGR mouse, or X10 mouse terminal sequence.
func tuiIncompleteEscape(tail string) bool {
	if len(tail) == 1 {
		return true // lone ESC; wait briefly for '[' or 'O'
	}
	if tail[1] == 'O' {
		return len(tail) < 3 // SS3 sequence: ESC O <final>
	}
	if tail[1] != '[' {
		return false
	}
	if len(tail) == 2 {
		return true // ESC [
	}
	// X10 mouse: ESC [ M <cb> <cx> <cy> (6 bytes total)
	if tail[2] == 'M' {
		return len(tail) < 6
	}
	// SGR mouse: ESC [ < digits/semicolons M/m
	if tail[2] == '<' {
		if len(tail) >= 48 {
			return false
		}
		for j := 3; j < len(tail); j++ {
			c := tail[j]
			if c == 'M' || c == 'm' {
				return false
			}
			if (c < '0' || c > '9') && c != ';' {
				return false
			}
		}
		return true
	}
	// Parameterized CSI sequence (e.g. ESC [ 5 ~, ESC [ 1 ; 5 C, ESC [ 200 ~):
	// wait until final byte in 0x40..0x7e.
	if len(tail) >= 48 {
		return false
	}
	for j := 2; j < len(tail); j++ {
		c := tail[j]
		if c >= 0x40 && c <= 0x7e {
			return false
		}
		if c < 0x20 || c > 0x3f {
			return false
		}
	}
	return true
}

// tuiConsumeUnknownCSI consumes a complete unrecognized CSI sequence starting
// at s[i] == 0x1b, s[i+1] == '[' (parameter bytes 0x30..0x3f, intermediate
// bytes 0x20..0x2f, final byte 0x40..0x7e) so parameter digits like '1'..'5'
// never leak out as spurious tab-switching keyChar events.
func tuiConsumeUnknownCSI(s string, i int) (int, bool) {
	if i+2 >= len(s) || s[i] != 0x1b || s[i+1] != '[' {
		return 0, false
	}
	j := i + 2
	for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
		j++
	}
	for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
		j++
	}
	if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
		return (j - i) + 1, true
	}
	return 0, false
}

// tuiDecodeKeysStream decodes complete key and mouse events from buf. When
// flush is false, an incomplete trailing escape sequence (split SGR/X10 mouse
// report, CSI arrow/PgUp/PgDn, or incomplete UTF-8 rune) is returned as rest so
// the next terminal read completes it without tearing into Esc + digit runes.
func tuiDecodeKeysStream(buf []byte, flush bool) ([]tuiKeyEvent, []byte) {
	s := string(buf)
	var out []tuiKeyEvent
	for i := 0; i < len(s); {
		switch s[i] {
		case '\r', '\n':
			out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyEnter})
			i++
		case '\t':
			out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyTab})
			i++
		case 0x7f, 0x08:
			out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyBackspace})
			i++
		case 0x03:
			out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyCtrlC})
			i++
		case 0x04:
			out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyCtrlD})
			i++
		case 0x15:
			out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyCtrlU})
			i++
		case 0x1b:
			if !flush && tuiIncompleteEscape(s[i:]) {
				return out, append([]byte(nil), buf[i:]...)
			}
			if ev, n, ok := parseSGRMouse(s, i); ok {
				out = tuiAppendKeyEvent(out, ev)
				i += n
				continue
			}
			if ev, n, ok := parseX10Mouse(s, i); ok {
				out = tuiAppendKeyEvent(out, ev)
				i += n
				continue
			}
			if i+2 < len(s) && s[i+1] == '[' {
				switch s[i+2] {
				case 'A':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyUp})
					i += 3
					continue
				case 'B':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyDown})
					i += 3
					continue
				case 'C':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyRight})
					i += 3
					continue
				case 'D':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyLeft})
					i += 3
					continue
				case 'Z':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyBacktab})
					i += 3
					continue
				case 'H':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyHome})
					i += 3
					continue
				case 'F':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyEnd})
					i += 3
					continue
				case '5':
					if i+3 < len(s) && s[i+3] == '~' {
						out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyPgUp})
						i += 4
						continue
					}
				case '6':
					if i+3 < len(s) && s[i+3] == '~' {
						out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyPgDn})
						i += 4
						continue
					}
				}
				if n, ok := tuiConsumeUnknownCSI(s, i); ok {
					i += n
					continue
				}
			}
			if i+2 < len(s) && s[i+1] == 'O' {
				switch s[i+2] {
				case 'A':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyUp})
					i += 3
					continue
				case 'B':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyDown})
					i += 3
					continue
				case 'C':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyRight})
					i += 3
					continue
				case 'D':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyLeft})
					i += 3
					continue
				case 'H':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyHome})
					i += 3
					continue
				case 'F':
					out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyEnd})
					i += 3
					continue
				default:
					if s[i+2] >= 0x40 && s[i+2] <= 0x7e {
						// Unrecognized complete SS3 sequence (e.g. F1-F4 ESC O P/Q/R/S): consume cleanly.
						i += 3
						continue
					}
				}
			}
			out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyEsc})
			i++
		default:
			if !flush && !utf8.FullRuneInString(s[i:]) {
				return out, append([]byte(nil), buf[i:]...)
			}
			r, sz := utf8.DecodeRuneInString(s[i:])
			out = tuiAppendKeyEvent(out, tuiKeyEvent{kind: keyChar, ch: r})
			i += sz
		}
	}
	return out, nil
}

func tuiIsTabSwitchKey(ev tuiKeyEvent) bool {
	switch ev.kind {
	case keyLeft, keyRight, keyTab, keyBacktab:
		return true
	case keyChar:
		return ev.ch == 'h' || ev.ch == 'l'
	}
	return false
}

func tuiIsBatchableNav(ev tuiKeyEvent) bool {
	switch ev.kind {
	case keyUp, keyDown, keyLeft, keyRight, keyPgUp, keyPgDn, keyCtrlU, keyCtrlD, keyTab, keyBacktab:
		return true
	case keyChar:
		switch ev.ch {
		case 'j', 'k', 'J', 'K', 'h', 'l', '[', ']', ',', '.':
			return true
		}
	case keyMouse:
		_, isWheel := tuiMouseWheelDir(ev.mouseBtn)
		return isWheel
	}
	return false
}

// tuiIsPaceableBurstEvent reports whether ev is a high-frequency continuous
// hover/drag motion or mouse-wheel scroll event eligible for 60 FPS (16ms)
// frame pacing during back-to-back bursts.
func tuiIsPaceableBurstEvent(ev tuiKeyEvent) bool {
	if tuiIsPureMouseMotion(ev) {
		return true
	}
	if ev.kind == keyMouse {
		_, isWheel := tuiMouseWheelDir(ev.mouseBtn)
		return isWheel
	}
	return false
}

const tuiFramePaceInterval = 16 * time.Millisecond

// tuiFramePacer coalesces continuous hover/scroll/resize bursts to ~60 FPS
// (16ms) while preserving 0ms latency for idle single inputs.
type tuiFramePacer struct {
	interval     time.Duration
	lastDrawAt   time.Time
	pendingDraw  bool
	pendingReset bool
	timer        *time.Timer
	timerC       <-chan time.Time
}

func newTuiFramePacer(interval time.Duration) *tuiFramePacer {
	if interval <= 0 {
		interval = tuiFramePaceInterval
	}
	return &tuiFramePacer{interval: interval}
}

func (p *tuiFramePacer) stopTimer() {
	if p.timer != nil {
		if !p.timer.Stop() {
			select {
			case <-p.timer.C:
			default:
			}
		}
	}
	p.timerC = nil
}

func (p *tuiFramePacer) Stop() {
	p.stopTimer()
	p.pendingDraw = false
	p.pendingReset = false
}

func (p *tuiFramePacer) Channel() <-chan time.Time {
	return p.timerC
}

func (p *tuiFramePacer) MarkDrawn(now time.Time) {
	p.lastDrawAt = now
	p.stopTimer()
	p.pendingDraw = false
	p.pendingReset = false
}

func (p *tuiFramePacer) RequestDraw(now time.Time, resetFlusher bool) (drawNow bool, needReset bool) {
	if resetFlusher {
		p.pendingReset = true
	}
	if p.lastDrawAt.IsZero() || now.Sub(p.lastDrawAt) >= p.interval {
		needReset = p.pendingReset
		p.MarkDrawn(now)
		return true, needReset
	}
	p.pendingDraw = true
	if p.timerC == nil {
		rem := p.interval - now.Sub(p.lastDrawAt)
		if rem < time.Millisecond {
			rem = time.Millisecond
		} else if rem > p.interval {
			rem = p.interval
		}
		if p.timer == nil {
			p.timer = time.NewTimer(rem)
		} else {
			p.timer.Reset(rem)
		}
		p.timerC = p.timer.C
	}
	return false, false
}

func (p *tuiFramePacer) OnTimer(now time.Time) (shouldDraw bool, needReset bool) {
	p.timerC = nil
	if !p.pendingDraw {
		return false, false
	}
	needReset = p.pendingReset
	p.MarkDrawn(now)
	return true, needReset
}

// tuiCoalesceKeyBatch drains any immediately queued redundant mouse motion or
// repeatable cursor/scrub/tab/wheel navigation events from keyCh before
// rendering the next frame. Non-batchable events (clicks, releases, Enter, Esc,
// quit, actions) are never dropped: they are either appended when pairing a
// release to a drag or returned in pending to be processed immediately next.
func tuiCoalesceKeyBatch(first tuiKeyEvent, keyCh <-chan tuiKeyEvent) ([]tuiKeyEvent, *tuiKeyEvent) {
	batch := []tuiKeyEvent{first}
	const maxDrain = 4096
	for drained := 0; drained < maxDrain; drained++ {
		select {
		case next, ok := <-keyCh:
			if !ok {
				return batch, nil
			}
			last := batch[len(batch)-1]
			if tuiIsPureMouseMotion(next) && tuiIsPureMouseMotion(last) && next.mouseBtn == last.mouseBtn {
				batch[len(batch)-1] = next
				continue
			}
			if tuiIsPureMouseMotion(last) && next.kind == keyMouse && next.mouseRelease {
				batch = append(batch, next)
				continue
			}
			// Keep tab switches separate from viewport/cursor navigation so the
			// destination layout (viewBodyH/viewTotalLines) is rebuilt before
			// subsequent paging/scroll keys run.
			if tuiIsBatchableNav(next) && tuiIsBatchableNav(last) && tuiIsTabSwitchKey(next) == tuiIsTabSwitchKey(last) {
				batch = append(batch, next)
				continue
			}
			cp := next
			return batch, &cp
		default:
			return batch, nil
		}
	}
	return batch, nil
}

// tuiDispatchKeyBatchPaced coalesces and applies a batch of queued key/mouse
// events, additionally reporting whether the batch consists solely of paceable
// continuous hover/scroll events.
func tuiDispatchKeyBatchPaced(m *tuiModel, first tuiKeyEvent, keyCh <-chan tuiKeyEvent, deferredDirty *bool) (shouldDraw, paceable, requery, refresh, forceQ bool, nextPending *tuiKeyEvent) {
	batch, nextPending := tuiCoalesceKeyBatch(first, keyCh)
	anyDirty := false
	if deferredDirty != nil && *deferredDirty {
		anyDirty = true
		*deferredDirty = false
	}
	allPaceable := len(batch) > 0
	for _, ev := range batch {
		if !tuiIsPaceableBurstEvent(ev) {
			allPaceable = false
		}
		d, req, ref, fq := m.handleKeyDirty(ev)
		anyDirty = anyDirty || d
		requery = requery || req
		refresh = refresh || ref
		forceQ = forceQ || fq
		if m.quit {
			return false, false, requery, refresh, forceQ, nextPending
		}
	}
	if !anyDirty && !requery && !refresh && !forceQ {
		return false, false, false, false, false, nextPending
	}
	if nextPending != nil && len(batch) == 1 && tuiIsPureMouseMotion(batch[0]) && !requery && !refresh && !forceQ {
		if deferredDirty != nil {
			*deferredDirty = true
		}
		return false, false, false, false, false, nextPending
	}
	return true, allPaceable && !requery && !refresh && !forceQ, requery, refresh, forceQ, nextPending
}

// tuiDispatchKeyBatch coalesces and applies a batch of queued key/mouse events,
// carrying deferredDirty forward whenever a dirty pure-motion batch defers its
// paint for an already-queued non-batchable event (so a subsequent no-op pending
// event never drops the prior hover redraw).
func tuiDispatchKeyBatch(m *tuiModel, first tuiKeyEvent, keyCh <-chan tuiKeyEvent, deferredDirty *bool) (shouldDraw, requery, refresh, forceQ bool, nextPending *tuiKeyEvent) {
	shouldDraw, _, requery, refresh, forceQ, nextPending = tuiDispatchKeyBatchPaced(m, first, keyCh, deferredDirty)
	return shouldDraw, requery, refresh, forceQ, nextPending
}

// tuiFrameFlusher emits minimal line-diff terminal updates wrapped in DEC Mode
// 2026 Synchronized Output (\x1b[?2026h ... \x1b[?2026l) so rapid mouse scrubs
// and arrow-key navigation write only changed rows instead of the whole screen.
type tuiFrameFlusher struct {
	prevLines  []string
	prevWidth  int
	prevHeight int
}

func (f *tuiFrameFlusher) Reset() {
	f.prevLines = nil
	f.prevWidth = 0
	f.prevHeight = 0
}

func (f *tuiFrameFlusher) FormatFlush(frame string, width, height int) string {
	newLines := strings.Split(frame, "\n")
	full := len(f.prevLines) != len(newLines) || f.prevWidth != width || f.prevHeight != height
	if full {
		var b strings.Builder
		b.Grow(len(frame) + len(newLines)*2 + 32)
		b.WriteString("\x1b[?2026h\x1b[H")
		for i, ln := range newLines {
			b.WriteString(ln)
			if i < len(newLines)-1 {
				b.WriteString("\r\n")
			}
		}
		b.WriteString("\x1b[?2026l")
		f.prevLines = newLines
		f.prevWidth = width
		f.prevHeight = height
		return b.String()
	}

	var b strings.Builder
	changed := false
	for i, ln := range newLines {
		if ln == f.prevLines[i] {
			continue
		}
		if !changed {
			b.Grow(len(ln)*4 + 64)
			b.WriteString("\x1b[?2026h")
			changed = true
		}
		b.WriteString("\x1b[")
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteString(";1H\x1b[2K")
		b.WriteString(ln)
		f.prevLines[i] = ln
	}
	if !changed {
		return ""
	}
	b.WriteString("\x1b[?2026l")
	return b.String()
}

// ---------------------------------------------------------------- rendering primitives

// tuiVisibleWidth returns the terminal cells s occupies once drawn by tuiFit.
func tuiVisibleWidth(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i = min(tuiSkipEscape(s, i), len(s))
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if r == '\n' || r == '\r' || r == '\t' {
			r = ' '
		}
		n += tuiCellWidth(r)
		i += sz
	}
	return n
}

// tuiFit clips or pads s (which may contain renderer-generated ANSI SGR codes)
// to exact terminal cell width so lines never wrap or tear. Any other escape
// sequence or control character is dropped, and line breaks become spaces.
func tuiFit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	vis := 0
	hadANSI := false
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			next, ok := tuiScanSGR(s, i)
			if ok {
				b.WriteString(s[i:next])
				hadANSI = true
			} else {
				next = min(tuiSkipEscape(s, i), len(s))
			}
			i = next
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		i += sz
		if r == '\n' || r == '\r' || r == '\t' {
			r = ' '
		} else if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			continue
		}
		rw := tuiCellWidth(r)
		if rw == 0 {
			// Combining marks attach to a cell already drawn.
			if vis > 0 {
				b.WriteRune(r)
			}
			continue
		}
		if vis+rw > width {
			break
		}
		b.WriteRune(r)
		vis += rw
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

func humanCostCompact(v float64) string {
	av := math.Abs(v)
	sign := ""
	if v < 0 {
		sign = "-"
	}
	switch {
	case av >= 1_000_000:
		return fmt.Sprintf("%s$%.1fM", sign, av/1e6)
	case av >= 1_000:
		return fmt.Sprintf("%s$%.1fk", sign, av/1e3)
	case av >= 100:
		return fmt.Sprintf("%s$%.0f", sign, av)
	default:
		return fmt.Sprintf("%s$%.2f", sign, av)
	}
}

func humanCostPtrCompact(c *float64, unpriced bool) string {
	if c == nil {
		if unpriced {
			return "-?"
		}
		return "-"
	}
	s := humanCostCompact(*c)
	if unpriced {
		s += "?"
	}
	return s
}

func tuiIsNumericRune(r rune) bool {
	return (r >= '0' && r <= '9') || r == '.' || r == ',' || r == '%' || r == '$' || r == '€' || r == '£' || r == '¥'
}

// tuiSafeRightNote fits rightNote into maxRight cells without ever slicing
// mid-number (which would falsify e.g. "$8534.68" into "$8").
func tuiSafeRightNote(note string, maxRight int) string {
	if note == "" || maxRight < 4 {
		return ""
	}
	runes := []rune(note)
	if len(runes) <= maxRight {
		return note
	}
	for _, sep := range []string{" │ ", " · "} {
		if idx := strings.Index(note, sep); idx > 0 {
			head := strings.TrimSpace(note[:idx])
			if head != "" && utf8.RuneCountInString(head) <= maxRight {
				return head
			}
		}
	}
	cut := runes[:maxRight]
	next := runes[maxRight]
	last := cut[len(cut)-1]
	if tuiIsNumericRune(next) || last == '$' || last == '€' || last == '£' || last == '¥' ||
		(tuiIsNumericRune(last) && (next == 'k' || next == 'K' || next == 'M' || next == 'B' || next == 'G' || next == '%')) {
		return ""
	}
	return strings.TrimRight(string(cut), " ·│-")
}

func tuiTrimKeyHints(keys string, maxW int) string {
	if utf8.RuneCountInString(keys) <= maxW {
		return keys
	}
	if maxW <= 0 {
		return ""
	}
	// Prefer breaking cleanly between "  "-separated hint items so we never
	// cut mid-token like "f:fleet[on".
	parts := strings.Split(keys, "  ")
	if len(parts) > 1 {
		var out strings.Builder
		for _, p := range parts {
			if p == "" {
				continue
			}
			need := utf8.RuneCountInString(p)
			if out.Len() > 0 {
				need += 2
			}
			if utf8.RuneCountInString(out.String())+need > maxW {
				break
			}
			if out.Len() > 0 {
				out.WriteString("  ")
			}
			out.WriteString(p)
		}
		if out.Len() > 0 {
			return out.String()
		}
	}
	return truncateRunes(keys, maxW)
}

func tuiPageRange(start, end, total int) string {
	if total <= 0 || end <= start {
		return ""
	}
	arrows := ""
	switch {
	case start > 0 && end < total:
		arrows = " ▴▾"
	case start > 0:
		arrows = " ▴"
	case end < total:
		arrows = " ▾"
	}
	return fmt.Sprintf("%d-%d/%d%s", start+1, end, total, arrows)
}

// tuiFormatRepoWithSubs truncates repo FIRST so the +N subagent count suffix
// is never corrupted on narrow viewports (e.g. "+108" never becomes "+1").
func tuiFormatRepoWithSubs(repo string, subs, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	if subs <= 0 {
		return truncateRunes(repo, maxW)
	}
	suffix := fmt.Sprintf("+%d", subs)
	sufW := utf8.RuneCountInString(suffix)
	if sufW >= maxW {
		return suffix
	}
	return truncateRunes(repo, maxW-sufW) + suffix
}

// tuiWrapLine wraps a possibly ANSI-styled line to at most maxW visible cells,
// breaking on whitespace boundaries and preserving active SGR styles across
// wrapped continuation lines.
func tuiWrapLine(line string, maxW int, contIndent string) []string {
	if maxW <= 4 || tuiVisibleWidth(line) <= maxW {
		return []string{line}
	}
	type styledWord struct {
		raw      string
		vis      int
		endSGR   string
		startSGR string
		isSpace  bool
	}
	var tokens []styledWord
	activeSGR := ""
	i := 0
	for i < len(line) {
		// Consume leading ANSI sequences before deciding token kind.
		var seqBuf strings.Builder
		for i < len(line) && line[i] == 0x1b && i+1 < len(line) && line[i+1] == '[' {
			j := i + 2
			for j < len(line) && !((line[j] >= 'A' && line[j] <= 'Z') || (line[j] >= 'a' && line[j] <= 'z')) {
				j++
			}
			if j >= len(line) {
				break
			}
			esc := line[i : j+1]
			seqBuf.WriteString(esc)
			if esc == "\x1b[0m" || esc == "\x1b[m" {
				activeSGR = ""
			} else {
				activeSGR += esc
			}
			i = j + 1
		}
		if i >= len(line) {
			if seqBuf.Len() > 0 && len(tokens) > 0 {
				tokens[len(tokens)-1].raw += seqBuf.String()
				tokens[len(tokens)-1].endSGR = activeSGR
			}
			break
		}
		r, _ := utf8.DecodeRuneInString(line[i:])
		isSp := r == ' '
		startSGR := activeSGR
		var raw strings.Builder
		raw.WriteString(seqBuf.String())
		vis := 0
		for i < len(line) {
			if line[i] == 0x1b && i+1 < len(line) && line[i+1] == '[' {
				j := i + 2
				for j < len(line) && !((line[j] >= 'A' && line[j] <= 'Z') || (line[j] >= 'a' && line[j] <= 'z')) {
					j++
				}
				if j < len(line) {
					esc := line[i : j+1]
					raw.WriteString(esc)
					if esc == "\x1b[0m" || esc == "\x1b[m" {
						activeSGR = ""
					} else {
						activeSGR += esc
					}
					i = j + 1
					continue
				}
			}
			cr, sz := utf8.DecodeRuneInString(line[i:])
			if (cr == ' ') != isSp {
				break
			}
			raw.WriteRune(cr)
			vis += tuiCellWidth(cr)
			i += sz
		}
		tokens = append(tokens, styledWord{
			raw:      raw.String(),
			vis:      vis,
			startSGR: startSGR,
			endSGR:   activeSGR,
			isSpace:  isSp,
		})
	}

	var out []string
	var cur strings.Builder
	curVis := 0
	curSGR := ""
	indentW := utf8.RuneCountInString(contIndent)
	flush := func() {
		s := cur.String()
		if curSGR != "" {
			s += "\x1b[0m"
		}
		out = append(out, s)
		cur.Reset()
		curVis = 0
	}
	startCont := func(sgr string) {
		cur.WriteString(contIndent)
		if sgr != "" {
			cur.WriteString(sgr)
		}
		curVis = indentW
		curSGR = sgr
	}

	for ti, tok := range tokens {
		if tok.isSpace {
			if curVis == 0 && ti == 0 {
				// Preserve initial line indentation.
				take := min(tok.vis, max(1, maxW-4))
				cur.WriteString(strings.Repeat(" ", take))
				curVis += take
				curSGR = tok.endSGR
				continue
			}
			if curVis == 0 || curVis == indentW && len(out) > 0 {
				curSGR = tok.endSGR
				continue
			}
			// Look ahead to next word; only emit space if next word fits.
			nextVis := 0
			if ti+1 < len(tokens) && !tokens[ti+1].isSpace {
				nextVis = tokens[ti+1].vis
			}
			if curVis+tok.vis+nextVis <= maxW {
				cur.WriteString(tok.raw)
				curVis += tok.vis
				curSGR = tok.endSGR
			} else {
				flush()
				startCont(tok.endSGR)
			}
			continue
		}
		if curVis+tok.vis <= maxW {
			cur.WriteString(tok.raw)
			curVis += tok.vis
			curSGR = tok.endSGR
			continue
		}
		if curVis > indentW || (len(out) == 0 && curVis > 1) {
			flush()
			startCont(tok.startSGR)
		}
		if curVis+tok.vis <= maxW {
			cur.WriteString(tok.raw)
			curVis += tok.vis
			curSGR = tok.endSGR
			continue
		}
		// Single word wider than available width: hard-wrap preserving ANSI.
		sgr := tok.startSGR
		for j := 0; j < len(tok.raw); {
			if tok.raw[j] == 0x1b && j+1 < len(tok.raw) && tok.raw[j+1] == '[' {
				k := j + 2
				for k < len(tok.raw) && !((tok.raw[k] >= 'A' && tok.raw[k] <= 'Z') || (tok.raw[k] >= 'a' && tok.raw[k] <= 'z')) {
					k++
				}
				if k < len(tok.raw) {
					esc := tok.raw[j : k+1]
					cur.WriteString(esc)
					if esc == "\x1b[0m" || esc == "\x1b[m" {
						sgr = ""
					} else {
						sgr += esc
					}
					curSGR = sgr
					j = k + 1
					continue
				}
			}
			r, sz := utf8.DecodeRuneInString(tok.raw[j:])
			rw := tuiCellWidth(r)
			if curVis+rw > maxW {
				flush()
				startCont(sgr)
			}
			cur.WriteRune(r)
			curVis += rw
			j += sz
		}
	}
	if cur.Len() > 0 || len(out) == 0 {
		flush()
	}
	return out
}

func tuiWrapLines(lines []string, maxW int, contIndent string) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		out = append(out, tuiWrapLine(l, maxW, contIndent)...)
	}
	return out
}

// wrapDetailLines masks money/AIC figures before wrapping at privacy level 2 so
// narrow wrapping can never separate a numeric value from its unit (e.g.
// "1,000,000" / "AIC").
func (m *tuiModel) wrapDetailLines(lines []string, maxW int, contIndent string) []string {
	if m.privacy >= 2 {
		masked := make([]string, len(lines))
		for i, l := range lines {
			masked[i] = tuiMaskMoneyCompact(l)
		}
		lines = masked
	}
	return tuiWrapLines(lines, maxW, contIndent)
}

func countDegradedProviders(rep ProviderStatusReport) int {
	n := 0
	for _, st := range rep.Statuses {
		if IsDegraded(st) {
			n++
		}
	}
	return n
}

type tuiVSubRegion struct {
	kind     string
	tab      tuiTab
	startCol int // 1-based inclusive
	endCol   int // 1-based inclusive
	rowOff   int // 0-based line offset inside block (used when rowCount > 0)
	rowCount int // 0 = whole block; >0 = specific line range
}

type tuiVBlock struct {
	kind          string
	title         string
	tab           tuiTab
	lines         []string
	subRegions    []tuiVSubRegion
	hasList       bool
	listRowOff    int // 0-based line offset in lines of first visible item
	listStartIdx  int // model index of first visible item
	listCount     int // count of visible item rows
	listTotal     int // total items in model
	hasChart      bool
	chartTopOff   int // 0-based inclusive top row of chart plot inside lines
	chartBotOff   int // 0-based inclusive bottom row of chart plot inside lines
	chartPlotCol  int // 1-based terminal col
	chartPlotW    int
	chartDayCount int
}

// tuiRenderViewport lays out stacked tuiVBlocks into a unified scrollable body
// viewport of height bodyH, optionally auto-scrolling to keep the selected row
// and open detail drawer in view, and populates layout regions in exact 1-based
// screen coordinates.
func tuiRenderViewport(blocks []tuiVBlock, scrollY *int, autoReveal bool, selIdx int, bodyStartRow, bodyH, width int, layout *tuiLayout) []string {
	type placed struct {
		blk    tuiVBlock
		vStart int
		vEnd   int
	}
	var allLines []string
	var placedBlocks []placed
	selVirtualLine := -1
	detailStart, detailEnd := -1, -1

	for _, b := range blocks {
		if len(b.lines) == 0 {
			continue
		}
		vStart := len(allLines)
		allLines = append(allLines, b.lines...)
		vEnd := len(allLines)
		placedBlocks = append(placedBlocks, placed{blk: b, vStart: vStart, vEnd: vEnd})
		if b.hasList && b.listCount > 0 && selIdx >= b.listStartIdx && selIdx < b.listStartIdx+b.listCount {
			selVirtualLine = vStart + b.listRowOff + (selIdx - b.listStartIdx)
		}
		if b.kind == "detail" && detailStart < 0 {
			detailStart = vStart
			detailEnd = vEnd
		}
	}

	totalLines := len(allLines)
	maxScroll := max(0, totalLines-bodyH)
	if scrollY == nil {
		zero := 0
		scrollY = &zero
	}
	if autoReveal && maxScroll > 0 {
		if selVirtualLine >= 0 {
			if selVirtualLine < *scrollY {
				*scrollY = max(0, selVirtualLine-1)
			} else if selVirtualLine >= *scrollY+bodyH {
				*scrollY = selVirtualLine - bodyH + 1
			}
		}
		if detailStart >= 0 && detailEnd > *scrollY+bodyH {
			want := detailEnd - bodyH
			if selVirtualLine >= 0 && want > selVirtualLine {
				// Keep selected row visible when both fit; if the detail header
				// would still be completely offscreen, reveal its top lines.
				if detailStart < selVirtualLine+bodyH {
					want = selVirtualLine
				} else {
					want = detailStart - bodyH + min(4, detailEnd-detailStart)
				}
			}
			if want > *scrollY {
				*scrollY = want
			}
		}
	}
	if *scrollY < 0 {
		*scrollY = 0
	}
	if *scrollY > maxScroll {
		*scrollY = maxScroll
	}
	off := *scrollY
	visEnd := min(totalLines, off+bodyH)
	vis := make([]string, 0, bodyH)
	if off < visEnd {
		vis = append(vis, allLines[off:visEnd]...)
	}
	for len(vis) < bodyH {
		vis = append(vis, "")
	}

	if layout != nil {
		layout.bodyTopRow = bodyStartRow
		layout.bodyBotRow = bodyStartRow + bodyH - 1
		layout.viewScroll = off
		layout.viewTotalLines = totalLines
		layout.viewBodyH = bodyH
		belowTitle := ""
		for _, p := range placedBlocks {
			if p.blk.title != "" && p.vStart >= off+bodyH {
				belowTitle = p.blk.title
				break
			}
		}
		if belowTitle == "" && off+bodyH < totalLines {
			for _, p := range placedBlocks {
				if p.blk.title != "" && p.vEnd > off+bodyH && p.vStart > off {
					belowTitle = p.blk.title
					break
				}
			}
		}
		layout.belowTitle = belowTitle

		for _, p := range placedBlocks {
			b := p.blk
			if p.vEnd <= off || p.vStart >= off+bodyH {
				continue
			}
			visTop := max(p.vStart, off)
			visBot := min(p.vEnd-1, off+bodyH-1)
			screenTop := bodyStartRow + (visTop - off)
			screenBot := bodyStartRow + (visBot - off)
			headerRow := 0
			if p.vStart >= off {
				headerRow = bodyStartRow + (p.vStart - off)
			}
			if len(b.subRegions) > 0 {
				for _, sr := range b.subRegions {
					srTop, srBot := screenTop, screenBot
					if sr.rowCount > 0 {
						subVStart := p.vStart + sr.rowOff
						subVEnd := subVStart + sr.rowCount
						if subVEnd <= off || subVStart >= off+bodyH {
							continue
						}
						srTop = bodyStartRow + (max(subVStart, off) - off)
						srBot = bodyStartRow + (min(subVEnd-1, off+bodyH-1) - off)
					}
					layout.addRegion(tuiRegion{
						Kind:      sr.kind,
						Tab:       sr.tab,
						TopRow:    srTop,
						BotRow:    srBot,
						HeaderRow: headerRow,
						StartCol:  sr.startCol,
						EndCol:    sr.endCol,
					})
				}
				continue
			}
			reg := tuiRegion{
				Kind:      b.kind,
				Tab:       b.tab,
				TopRow:    screenTop,
				BotRow:    screenBot,
				HeaderRow: headerRow,
				StartCol:  1,
				EndCol:    width,
			}
			if b.hasList && b.listCount > 0 {
				itemVStart := p.vStart + b.listRowOff
				itemVEnd := itemVStart + b.listCount
				clipStart := max(itemVStart, off)
				clipEnd := min(itemVEnd, off+bodyH)
				if clipEnd > clipStart {
					reg.ListStartRow = bodyStartRow + (clipStart - off)
					reg.ListStartIdx = b.listStartIdx + (clipStart - itemVStart)
					reg.ListCount = clipEnd - clipStart
					reg.ListTotal = b.listTotal
				}
			}
			if b.hasChart && b.chartDayCount > 0 && b.chartPlotW > 0 {
				cTop := max(p.vStart+b.chartTopOff, off)
				cBot := min(p.vStart+b.chartBotOff, off+bodyH-1)
				if cBot >= cTop {
					reg.ChartTopRow = bodyStartRow + (cTop - off)
					reg.ChartBotRow = bodyStartRow + (cBot - off)
					reg.ChartPlotStartCol = b.chartPlotCol
					reg.ChartPlotWidth = b.chartPlotW
					reg.ChartDayCount = b.chartDayCount
				}
			}
			layout.addRegion(reg)
		}
	}
	return vis
}

func tuiBox(title, rightNote string, body []string, width int, pal tuiPalette) []string {
	if width < 10 {
		width = 10
	}
	inner := width - 2
	maxTitle := max(4, inner-4)
	tStr := tuiTruncateCells(title, maxTitle)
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
			rn := tuiSafeRightNote(rightNote, maxRight)
			if rn != "" {
				rightStr = " " + pal.dim + rn + pal.reset + " "
				rightUsed = tuiVisibleWidth(rn) + 2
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

// renderFrame draws one frame. Nothing but printable text, newlines between
// rows and SGR styling leaves it, whatever the data sources supplied.
func (m *tuiModel) renderFrame(width, height int, useColor bool) string {
	m.cleanDisplayData()
	return tuiGuardFrame(m.renderFrameContent(width, height, useColor), useColor)
}

func (m *tuiModel) renderFrameContent(width, height int, useColor bool) string {
	if width < 32 {
		width = 32
	}
	if height < 10 {
		height = 10
	}
	m.layout = tuiLayout{lastWidth: width, lastHeight: height, listTab: -1}

	var redactor *tuiPrivacyRedactor
	origHost := m.snap.host
	origLinkedSessions := m.snap.linked.Sessions
	origQuotas := m.snap.quotas
	origFleet := m.snap.fleet
	if m.privacy > 0 {
		origSnap := m.snap
		key := m.redactCacheKey()
		baseKey := key.base()
		if !m.redactedCacheOK || m.redactedKey != key {
			if m.redactedCacheOK && m.redactedRedactor != nil && m.redactedBaseKey == baseKey {
				// Status-only tick: re-redact only coordinator status/statusErr in place
				// on the cached redacted snapshot when no new entities or hosts were learned.
				r := m.redactedRedactor
				prevKnown := r.knownTotal
				prevHosts := len(r.hostAliases)
				statusErr := r.scrubText(m.snap.statusErr)
				var status map[string]any
				if m.snap.status != nil {
					status = r.redactStatus(m.snap.status)
				}
				if r.knownTotal == prevKnown && len(r.hostAliases) == prevHosts {
					m.redactedSnap.loadedStatus = m.snap.loadedStatus
					m.redactedSnap.statusErr = statusErr
					m.redactedSnap.status = status
					m.redactedKey = key
				} else {
					// Newly learned host, agent, lock, repo, or job may appear in cached
					// inbox messages, fleet queue reasons, alerts, or error strings.
					m.redactedSnap, m.redactedRedactor = tuiRedactSnapshotWithPeers(m.snap, m.privacy, key.usageBy, m.fleetPeers)
					m.redactedKey = key
					m.redactedBaseKey = baseKey
					m.redactedCacheOK = true
				}
			} else {
				m.redactedSnap, m.redactedRedactor = tuiRedactSnapshotWithPeers(m.snap, m.privacy, key.usageBy, m.fleetPeers)
				m.redactedKey = key
				m.redactedBaseKey = baseKey
				m.redactedCacheOK = true
			}
		}
		redacted := m.redactedSnap
		redacted.now = origSnap.now
		m.snap = redacted
		m.snapRedacted = true
		redactor = m.redactedRedactor
		defer func() {
			m.snap = origSnap
			m.snapRedacted = false
		}()
	}

	pal := makeTuiPalette(useColor)
	var lines []string

	renderFullScreen := func(setTopRow func(int), renderBody func(bodyH int) []string) string {
		bodyH := height - 1 // footer (1)
		if m.devBar != "" && height >= 6 {
			lines = append(lines, sessionFitFinalizeLine(m.renderDevBar(width, pal), width, m.privacy))
			bodyH--
		}
		if bc := m.renderBreadcrumbBar(width, pal, redactor); bc != "" && height >= 10 {
			lines = append(lines, sessionFitFinalizeLine(bc, width, m.privacy))
			bodyH--
		}
		setTopRow(len(lines) + 1)
		bodyLines := renderBody(bodyH)
		if len(bodyLines) > bodyH {
			bodyLines = bodyLines[:bodyH]
		}
		if len(bodyLines) < bodyH {
			blank := strings.Repeat(" ", width)
			for len(bodyLines) < bodyH {
				bodyLines = append(bodyLines, blank)
			}
		}
		lines = append(lines, bodyLines...)
		lines = append(lines, sessionFitFinalizeLine(m.renderFooter(width, pal), width, m.privacy))
		var sb strings.Builder
		sb.Grow(width * height * 2)
		for i, l := range lines {
			sb.WriteString(l)
			if i < len(lines)-1 {
				sb.WriteByte('\n')
			}
		}
		return sb.String()
	}

	// Full-screen bedside-style job telemetry graph view (Esc pops nav stack back to session or tab).
	if m.jobViewOpen {
		return renderFullScreen(func(r int) { m.jobViewTopRow = r }, func(jobH int) []string {
			jc := m.ensureJobViewCache()
			assocSessions, _ := jc.getAssocForModel(m.jobViewJob, origLinkedSessions, m.effectiveLinkedGen())
			st := m.jobViewState
			st.Privacy = m.privacy
			st.LinkedLoading = m.linkedIsLoading()
			st.LinkedErr = m.effectiveLinkedErr()
			st.redactor = redactor
			st.cache = jc
			var lay TuiJobViewLayout
			jobHost := firstNonEmpty(m.jobViewJob.Host, origHost)
			jLines := RenderFullScreenJobViewWithState(m.jobViewJob, m.jobViewSeries, assocSessions, jobHost, width, max(8, jobH), &st, pal, &lay)
			m.jobViewState.Cursor = st.Cursor
			m.jobViewState.Scroll = st.Scroll
			if m.jobViewState.ScrubCol >= width {
				m.jobViewState.ScrubCol = width - 1
			}
			m.jobViewLayout = lay
			return jLines
		})
	}

	// Full-screen bedside-style agent session telemetry deep dive (Esc pops nav stack back to job or tab).
	if m.sessionViewOpen {
		return renderFullScreen(func(r int) { m.sessionViewTopRow = r }, func(sessH int) []string {
			sc := m.ensureSessionViewCache()
			st := m.sessionViewState
			st.Privacy = m.privacy
			st.redactor = redactor
			st.cache = sc
			var lay TuiSessionViewLayout
			sessHost := firstNonEmpty(m.sessionViewSession.Host, origHost)
			sLines := RenderFullScreenSessionView(m.sessionViewSession, m.sessionViewSeries, sessHost, width, max(8, sessH), &st, pal, &lay)
			m.sessionViewState.Cursor = st.Cursor
			m.sessionViewState.Scroll = st.Scroll
			if m.sessionViewState.ScrubCol >= width {
				m.sessionViewState.ScrubCol = width - 1
			}
			m.sessionViewLayout = lay
			return sLines
		})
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
	// On narrow (<60 cols) terminals, collapse into an amber !N header badge
	// to reclaim 1 vertical row and avoid mid-word clipping (P2-6).
	if warn := FormatDegradedStatusSummary(m.snap.providerStatus); warn != "" && width >= 60 && bodyH >= 8 {
		lines = append(lines, " "+pal.yellow+"! Status: "+truncateRunes(warn, max(12, width-12))+pal.reset)
		bodyH--
	}

	bodyStartRow := len(lines) + 1
	var body []string
	if m.showHosts {
		blocks := m.renderHostsBlocks(width, bodyH, pal, origFleet)
		body = tuiRenderViewport(blocks, &m.hostsScroll, m.autoReveal, m.hostsCursor, bodyStartRow, bodyH, width, &m.layout)
		m.autoReveal = false
	} else if m.hasActiveCoordModal() {
		blocks := m.renderCoordModalBlocks(width, bodyH, pal, redactor)
		body = tuiRenderViewport(blocks, new(int), false, -1, bodyStartRow, bodyH, width, &m.layout)
	} else if m.showHelp {
		blocks := m.renderHelpBlocks(width, bodyH, pal)
		body = tuiRenderViewport(blocks, &m.helpScroll, false, -1, bodyStartRow, bodyH, width, &m.layout)
	} else {
		var blocks []tuiVBlock
		switch m.tab {
		case tuiTabOverview:
			blocks = m.renderOverviewBlocks(width, bodyH, pal)
		case tuiTabUsage:
			blocks = m.renderUsageBlocks(width, bodyH, pal)
		case tuiTabSessions:
			blocks = m.renderSessionsBlocks(width, bodyH, pal)
		case tuiTabQuotas:
			blocks = m.renderQuotasBlocks(width, bodyH, pal, origQuotas, redactor)
		case tuiTabLeases:
			blocks = m.renderLeasesBlocks(width, bodyH, pal)
		case tuiTabInbox:
			blocks = m.renderInboxBlocks(width, bodyH, pal)
		}
		selIdx := -1
		if m.tab != tuiTabOverview {
			selIdx = m.cursor[m.tab]
		}
		body = tuiRenderViewport(blocks, &m.viewScroll[m.tab], m.autoReveal, selIdx, bodyStartRow, bodyH, width, &m.layout)
		if m.tab == tuiTabOverview {
			m.scroll[tuiTabOverview] = m.viewScroll[tuiTabOverview]
		}
		m.autoReveal = false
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

func (m *tuiModel) frameNow() time.Time {
	if m.snap.now > 0 {
		return time.Unix(m.snap.now, 0)
	}
	return time.Now()
}

func (m *tuiModel) renderDevBar(width int, pal tuiPalette) string {
	// Matches bedside's amber dev strip (#f6c453 bg, #402b08 fg):
	// " DEV  <branch - commit - local time (age)>" padded edge-to-edge.
	// At privacy >= 1 hide branch/commit info just like bedside.
	const badge = "DEV"
	if width <= 6 {
		text := truncateRunes(" "+badge, width)
		pad := max(0, width-utf8.RuneCountInString(text))
		return pal.devBarBold + text + strings.Repeat(" ", pad) + pal.reset
	}
	avail := width - (1 + len(badge) + 2) // leading space + "DEV" + two spaces
	var info string
	if m.privacy > 0 {
		info = truncateRunes("development build", avail)
	} else {
		info = formatDevBarSpec(m.devBar, m.frameNow(), m.devBarLoc, avail)
	}
	used := 1 + len(badge) + 2 + utf8.RuneCountInString(info)
	pad := max(0, width-used)
	return pal.devBar + " " + pal.devBarBold + badge + pal.reset + pal.devBar + "  " + info + strings.Repeat(" ", pad) + pal.reset
}

func (m *tuiModel) fleetBadgeText(compact bool) string {
	online, total := m.fleetHostCount()
	hostWord := "hosts"
	if total == 1 {
		hostWord = "host"
	}
	if !m.snap.loadedFleet && m.snap.fleet == nil && m.snap.fleetErr == "" {
		if compact {
			return fmt.Sprintf("FLEET(…/%d)", total)
		}
		return fmt.Sprintf("[FLEET · …/%d %s]", total, hostWord)
	}
	if compact {
		if m.snap.fleet != nil && len(m.snap.fleet.Hosts) > 0 && online < total {
			return fmt.Sprintf("FLEET(%d/%d)", online, total)
		}
		return fmt.Sprintf("FLEET(%d)", total)
	}
	if m.snap.fleet != nil && len(m.snap.fleet.Hosts) > 0 && online < total {
		return fmt.Sprintf("[FLEET · %d/%d %s]", online, total, hostWord)
	}
	return fmt.Sprintf("[FLEET · %d %s]", total, hostWord)
}

func (m *tuiModel) renderHeader(width int, pal tuiPalette) string {
	var left strings.Builder
	col := 1 // 1-based visible terminal column
	writeSeg := func(vis, styled string) {
		left.WriteString(styled)
		col += utf8.RuneCountInString(vis)
	}
	badgeStyle := pal.fleetBadge
	if badgeStyle == "" {
		badgeStyle = pal.bold + pal.cyan
	}
	unreadInbox := m.unreadInboxCount()
	switch {
	case width < 52:
		// Mobile ultra-compact header: optional `FLEET(N)` badge + `1:Ov 2 3 4 5 6`.
		if m.fleetEnabled {
			b := m.fleetBadgeText(true)
			if width < 40 {
				_, tot := m.fleetHostCount()
				b = fmt.Sprintf("F:%d", tot)
			}
			writeSeg(b, badgeStyle+b+pal.reset)
			writeSeg(" ", " ")
		}
		for i := tuiTab(0); i < tuiTabCount; i++ {
			startCol := col
			if i == m.tab {
				lbl := fmt.Sprintf("%d:%s", i+1, tuiTabShort[i])
				if i == tuiTabInbox && unreadInbox > 0 && width >= 40 {
					lbl += fmt.Sprintf("(%d)", unreadInbox)
				}
				vis := " " + lbl + " "
				writeSeg(vis, pal.sel+vis+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			} else {
				vis := fmt.Sprintf("%d", i+1)
				if i == tuiTabInbox && unreadInbox > 0 {
					vis += "*"
					writeSeg(vis, pal.accent+vis+pal.reset)
				} else {
					writeSeg(vis, pal.dim+vis+pal.reset)
				}
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			}
		}
	case width < 96:
		// Compact header: `ac [FLEET(N)] 1:Ov 2:Us 3:Qu 4:Se 5:Jb 6:In(N)`
		writeSeg("ac ", pal.bold+pal.cyan+"ac"+pal.reset+" ")
		if m.fleetEnabled {
			b := m.fleetBadgeText(true)
			writeSeg(b, badgeStyle+b+pal.reset)
			writeSeg(" ", " ")
		}
		for i := tuiTab(0); i < tuiTabCount; i++ {
			lbl := fmt.Sprintf("%d:%s", i+1, tuiTabShort[i])
			if i == tuiTabInbox && unreadInbox > 0 {
				lbl += fmt.Sprintf("(%d)", unreadInbox)
			}
			startCol := col
			if i == m.tab {
				vis := " " + lbl + " "
				writeSeg(vis, pal.sel+vis+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			} else {
				style := pal.dim
				if i == tuiTabInbox && unreadInbox > 0 {
					style = pal.accent
				}
				writeSeg(lbl, style+lbl+pal.reset)
				m.layout.tabZones[i] = tuiColSpan{start: startCol, end: col - 1}
				writeSeg(" ", " ")
			}
		}
	default:
		writeSeg("agent-top", pal.bold+pal.cyan+"agent-top"+pal.reset)
		if m.fleetEnabled {
			b := m.fleetBadgeText(false)
			writeSeg(" ", " ")
			writeSeg(b, badgeStyle+b+pal.reset)
		} else if m.snap.host != "" && width >= 100 {
			// Reserve space for app name, 6 tabs (~68 cols), and right status (~20 cols),
			// giving the hostname whatever room remains while keeping @host visible at w>=100.
			hostBudget := max(10, width-98)
			hvis := "@" + truncateRunes(m.snap.host, hostBudget)
			writeSeg(hvis, pal.dim+hvis+pal.reset)
		}
		writeSeg("  ", "  ")
		for i := tuiTab(0); i < tuiTabCount; i++ {
			lbl := fmt.Sprintf("%d:%s", i+1, tuiTabNames[i])
			if i == tuiTabInbox && unreadInbox > 0 {
				lbl += fmt.Sprintf("(%d)", unreadInbox)
			}
			vis := " " + lbl + " "
			startCol := col
			if i == m.tab {
				writeSeg(vis, pal.sel+vis+pal.reset)
			} else if i == tuiTabInbox && unreadInbox > 0 {
				writeSeg(vis, pal.accent+vis+pal.reset)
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
	if m.refreshingUsage || m.refreshingQuota || m.refreshingStatus || m.refreshingInbox || m.refreshingOrgCredits || m.refreshingStorage || m.refreshingProvStatus || m.refreshingFleet {
		rightParts = append(rightParts, "sync")
	} else if m.snap.now > 0 && width >= 68 {
		rightParts = append(rightParts, time.Unix(m.snap.now, 0).Format("15:04:05"))
	}
	rightColor := pal.dim
	if m.privacy > 0 {
		rightColor = pal.yellow
	}
	right := rightColor + strings.Join(rightParts, "│") + pal.reset
	if width < 60 {
		if deg := countDegradedProviders(m.snap.providerStatus); deg > 0 {
			badge := pal.accent + fmt.Sprintf("!%d", deg) + pal.reset
			right = badge + " " + right
		}
	}
	lStr := left.String()
	gap := width - tuiVisibleWidth(lStr) - tuiVisibleWidth(right)
	if gap < 1 {
		return tuiFit(lStr, width)
	}
	return lStr + strings.Repeat(" ", gap) + right
}

func (m *tuiModel) footerScrollCue(width int, pal tuiPalette) string {
	if m.layout.viewBodyH <= 0 || m.layout.viewTotalLines <= m.layout.viewBodyH {
		return ""
	}
	top := m.layout.viewScroll + 1
	bot := min(m.layout.viewTotalLines, m.layout.viewScroll+m.layout.viewBodyH)
	tot := m.layout.viewTotalLines
	arrow := "↕"
	if m.layout.viewScroll == 0 {
		arrow = "↓"
	} else if bot >= tot {
		arrow = "↑"
	}
	var text string
	if width >= 76 && m.layout.belowTitle != "" && bot < tot {
		text = fmt.Sprintf("↓ %s (%d-%d/%d)", m.layout.belowTitle, top, bot, tot)
	} else if width < 40 {
		text = fmt.Sprintf("%s%d-%d/%d", arrow, top, bot, tot)
	} else {
		text = fmt.Sprintf("%s %d-%d/%d", arrow, top, bot, tot)
	}
	return pal.accent + text + pal.reset
}

func (m *tuiModel) displayFooterNotice() string {
	notice := m.notice
	if notice == "" || m.privacy <= 0 {
		return notice
	}
	r := m.redactedRedactor
	if r == nil {
		r = newTuiPrivacyRedactor(m.privacy)
	}
	var reps []hostReplacement
	if m.hostFilter != "" {
		reps = appendHostReplacements(reps, m.hostFilter, r.host(m.hostFilter), r)
	}
	for _, peer := range m.fleetPeers {
		if peer = strings.TrimSpace(peer); peer != "" && !isLocalFleetTarget(peer) {
			reps = appendHostReplacements(reps, peer, r.host(peer), r)
		}
	}
	if m.jobViewOpen {
		var target string
		if m.jobViewSeries != nil {
			target = m.jobViewSeries.SSHTarget
		}
		alias := r.host(firstNonEmpty(m.jobViewJob.Host, target))
		reps = appendHostReplacements(reps, target, alias, r)
		reps = appendHostReplacements(reps, m.jobViewJob.Host, alias, r)
	}
	if m.sessionViewOpen {
		var target string
		if m.sessionViewSeries != nil {
			target = m.sessionViewSeries.SSHTarget
		}
		alias := r.host(firstNonEmpty(m.sessionViewSession.Host, target))
		reps = appendHostReplacements(reps, target, alias, r)
		reps = appendHostReplacements(reps, m.sessionViewSession.Host, alias, r)
	}
	if m.lastSentHost != "" {
		reps = appendHostReplacements(reps, m.lastSentHost, r.host(m.lastSentHost), r)
	}
	if m.lastSentTo != "" && m.lastSentTo != "all" {
		reps = append(reps, hostReplacement{raw: m.lastSentTo, alias: r.agentName(m.lastSentTo)})
	}
	if strings.HasPrefix(m.inboxFilterMode, "to:") {
		if target := strings.TrimPrefix(m.inboxFilterMode, "to:"); target != "" && target != "all" {
			reps = append(reps, hostReplacement{raw: target, alias: r.agentName(target)})
		}
	}
	return r.scrubText(applyHostReplacementsLongestFirst(notice, reps))
}

func (m *tuiModel) hostCapacityFor(host string) (float64, int64) {
	if host != "" && !isLocalFleetTarget(host) {
		if m.snap.fleet != nil {
			for _, h := range m.snap.fleet.Hosts {
				if fleetHostsMatch(h.Host, host) {
					return h.CapacityCores, h.CapacityMem
				}
			}
		}
		// Never apply local host core count to a remote host; remote bedside
		// Info.Cores (or % fallback) will supply the authoritative count.
		return 0, 0
	}
	return fv(mapAt(m.snap.status, "capacity", "cores")), int64(fv(mapAt(m.snap.status, "capacity", "mem")))
}

func (m *tuiModel) renderFooter(width int, pal tuiPalette) string {
	privHint := "  p:priv"
	if m.privacy > 0 {
		privHint = "  p:priv[" + tuiPrivacyLabel(m.privacy) + "]"
	}
	noticeText := m.displayFooterNotice()
	renderWithNotice := func(keys string) string {
		if noticeText != "" {
			note := pal.yellow + noticeText + pal.reset
			nw := tuiVisibleWidth(note)
			if maxLeft := width - nw - 2; maxLeft >= 8 {
				lClip := pal.dim + tuiTrimKeyHints(keys, maxLeft) + pal.reset
				if gap := width - tuiVisibleWidth(lClip) - nw; gap >= 1 {
					return lClip + strings.Repeat(" ", gap) + note
				}
			}
			return pal.yellow + truncateRunes(noticeText, width) + pal.reset
		}
		return pal.dim + tuiTrimKeyHints(keys, width) + pal.reset
	}
	if m.jobViewOpen {
		backHint := "Esc back"
		switch m.navStackTopKind() {
		case tuiNavSession:
			backHint = "Esc back to session"
		case tuiNavJob:
			backHint = "Esc back to job"
		}
		keys := backHint + " · Enter:session · j/k:assoc · [/]:scrub · r:reload" + privHint + " · q:quit"
		if width < 76 {
			keys = "Esc:back ↵:sess j/k [/] p q"
		}
		return renderWithNotice(keys)
	}
	if m.sessionViewOpen {
		backHint := "Esc:back"
		switch m.navStackTopKind() {
		case tuiNavJob:
			backHint = "Esc back to job"
		case tuiNavSession:
			backHint = "Esc back to session"
		}
		keys := backHint + "  Enter:inspect/job  Space/←/→:fold  e:all  j/k:tree  c:tok$  g:host  f:filter  s:sort  [/]:scrub" + privHint + "  r:reload  q:quit"
		if width < 76 {
			keys = "Esc:back ↵:open Spc:fold c f s p q"
		}
		return renderWithNotice(keys)
	}
	if m.inboxComposeOpen {
		keys := "Tab:switch field  Enter:send  Backspace/Ctrl+U:edit  Esc:cancel  Ctrl+C:quit"
		if width < 76 {
			keys = "Tab:field Enter:send ^U:clr Esc:cancel"
		}
		return pal.dim + tuiTrimKeyHints(keys, width) + pal.reset
	}
	if m.hasActiveCoordModal() {
		var keys string
		switch {
		case m.coordConfirm.open && m.coordConfirm.pickLock:
			keys = "j/k:select lock  Enter:choose  Esc/q:cancel"
			if width < 76 {
				keys = "j/k Enter:pick Esc:cancel"
			}
		case m.coordConfirm.open:
			keys = "y/Enter:confirm  n/Esc:cancel"
		case m.coordWhy.open:
			keys = "j/k:scroll  r:re-run  Esc/q:close"
		case m.coordCheck.open:
			keys = "Tab:field  Space:exclusive  Enter:run check  Esc:close"
			if width < 76 {
				keys = "Tab Spc Enter:run Esc:close"
			}
		case m.coordPeaks.open:
			keys = "Tab:Peaks/Report  b:group  j/k:scroll  r:reload  Esc/q:close"
			if width < 76 {
				keys = "Tab:mode b:by j/k r Esc"
			}
		}
		return renderWithNotice(keys)
	}
	scrollCue := m.footerScrollCue(width, pal)
	if m.showHosts {
		keys := "j/k select  Enter/d/c disconnect/reconnect  r retry  Esc/H close"
		if width < 68 {
			keys = "j/k  Enter toggle  r retry  Esc close"
		}
		return renderWithNotice(keys)
	}
	if m.showHelp {
		keys := "j/k scroll  PgUp/PgDn page  g/G top/end  ?/Esc close  q quit"
		if width < 64 {
			keys = "j/k scroll  ?/Esc close  q quit"
		}
		if scrollCue != "" {
			cueW := tuiVisibleWidth(scrollCue)
			if maxLeft := width - cueW - 2; maxLeft >= 8 {
				lClip := pal.dim + tuiTrimKeyHints(keys, maxLeft) + pal.reset
				gap := width - tuiVisibleWidth(lClip) - cueW
				if gap >= 1 {
					return lClip + strings.Repeat(" ", gap) + scrollCue
				}
			}
		}
		return pal.dim + tuiTrimKeyHints(keys, width) + pal.reset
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
			if m.fleetEnabled {
				fShort = " f[on]"
			} else {
				fShort = " f"
			}
		}
		pShort := " p"
		if m.privacy > 0 {
			pShort = fmt.Sprintf(" p%d", m.privacy)
		}
		switch m.tab {
		case tuiTabOverview:
			keys = "1-6 j/k w" + fShort + pShort + " r R ? q"
		case tuiTabUsage:
			if m.usageBy() == "agent" || m.usageBy() == "host" {
				keys = "↵:drill i:info v w a b c" + fShort + pShort + " ? q"
			} else {
				keys = "↵:info Esc v w a b c" + fShort + pShort + " ? q"
			}
		case tuiTabSessions:
			keys = "↵:deep-dive i:drawer j/k a w" + fShort + pShort + " ? q"
		case tuiTabQuotas:
			keys = "↵:info R:live H:hid" + fShort + pShort + " r ? q"
		case tuiTabLeases:
			keys = "↵:graphs y:why C:chk P:pks x:rel u:unlk d:dem" + fShort + pShort + " ? q"
		case tuiTabInbox:
			keys = "↵:msg m:send u:unrd a:flt" + fShort + pShort + " r ? q"
		}
	} else {
		switch m.tab {
		case tuiTabOverview:
			keys = "1-6/Tab views  j/k scroll  w window" + fleetHint + privHint + "  r refresh  R live-quota  ? help  q quit"
		case tuiTabUsage:
			act := "Enter:details"
			if m.usageBy() == "agent" {
				act = "Enter:drill-models  i:info"
			} else if m.usageBy() == "host" {
				act = "Enter:drill-host  i:info"
			}
			keys = act + "  v group:" + m.usageBy() + "  a agent  w:" + m.sinceLabel() + "  c:chart  [/]:day  b:bedside" + fleetHint + privHint + "  r refresh  ? help  q quit"
		case tuiTabSessions:
			keys = "Enter:deep-dive  i:drawer  j/k select  a agent  w:" + m.sinceLabel() + fleetHint + privHint + "  r refresh  ? help  q quit"
		case tuiTabQuotas:
			hiddenHint := "H:hidden"
			if m.showHiddenQuotas {
				hiddenHint = "H:all"
			}
			keys = "Enter:details  R:live-refresh  " + hiddenHint + fleetHint + privHint + "  r:reload  j/k select  ? help  q quit"
		case tuiTabLeases:
			keys = "Enter:graphs  i:info  y:why  C:check  P:peaks/rpt  x:release  u:unlock  d:demote  w:" + m.sinceLabel() + fleetHint + privHint + "  r:refresh  ? help  q quit"
		case tuiTabInbox:
			keys = "Enter:details  m:send/reply  u:unread  a:filter(" + m.displayInboxFilterLabel() + ")  j/k select" + fleetHint + privHint + "  r:refresh  ? help  q quit"
		}
	}
	styleKeys := func(k string) string {
		s := pal.dim + k + pal.reset
		if pal.color && m.fleetEnabled {
			if strings.Contains(k, "f:fleet[on]") {
				s = strings.Replace(s, "f:fleet[on]", pal.reset+pal.bold+pal.cyan+"f:fleet[on]"+pal.reset+pal.dim, 1)
			} else if strings.Contains(k, "f[on]") {
				s = strings.Replace(s, "f[on]", pal.reset+pal.bold+pal.cyan+"f[on]"+pal.reset+pal.dim, 1)
			}
		}
		return s
	}
	left := styleKeys(keys)
	rightBadge := ""
	if noticeText != "" && scrollCue != "" {
		rightBadge = pal.yellow + noticeText + pal.reset + " " + scrollCue
	} else if noticeText != "" {
		rightBadge = pal.yellow + noticeText + pal.reset
	} else if scrollCue != "" {
		rightBadge = scrollCue
	}
	if rightBadge != "" {
		rw := tuiVisibleWidth(rightBadge)
		gap := width - tuiVisibleWidth(left) - rw
		if gap >= 2 {
			return left + strings.Repeat(" ", gap) + rightBadge
		}
		// Keep scroll cue visible alongside truncated notice when both are present.
		if noticeText != "" && scrollCue != "" {
			cueW := tuiVisibleWidth(scrollCue)
			if maxNote := width - cueW - 2; maxNote >= 6 {
				noteClip := pal.yellow + truncateRunes(noticeText, maxNote) + pal.reset
				gap = width - tuiVisibleWidth(noteClip) - cueW
				if gap >= 1 {
					return noteClip + strings.Repeat(" ", gap) + scrollCue
				}
			}
		}
		// Keep scroll cue visible by trimming left hints cleanly on token boundaries.
		if noticeText == "" && width-rw-2 >= 8 {
			lClip := styleKeys(tuiTrimKeyHints(keys, width-rw-2))
			gap = width - tuiVisibleWidth(lClip) - rw
			if gap >= 1 {
				return lClip + strings.Repeat(" ", gap) + rightBadge
			}
		}
		if noticeText != "" {
			return pal.yellow + truncateRunes(noticeText, width) + pal.reset
		}
		return rightBadge
	}
	return styleKeys(tuiTrimKeyHints(keys, width))
}

func (m *tuiModel) renderHelpBlocks(width, height int, pal tuiPalette) []tuiVBlock {
	innerW := width - 2
	var rows []string
	if width >= 100 {
		// Concise 2-column layout so all keybindings & borders fit cleanly on 132x24.
		leftEntries := [][2]string{
			{"1..6", "Overview/Usage/Quotas/Sessions/Jobs/Inbox"},
			{"Tab / h / l", "Next / previous tab (Shift-Tab, Left/Right)"},
			{"j/k, ↑/↓", "Select row (or scroll Overview / Help)"},
			{"J/K, ^d/^u", "Scroll stacked viewport down / up"},
			{"PgUp / PgDn", "Page scroll viewport (or 10 rows)"},
			{"g / G", "Jump to top / bottom"},
			{"Mouse", "Click tabs/boxes/rows, wheel scroll, RClick back"},
			{"H / S / o", "Hosts settings (disconnect) · standby/disc strip"},
			{"? / q / ^C", "Toggle help / Quit"},
		}
		rightEntries := [][2]string{
			{"Enter / Spc", "Sessions: deep-dive · Jobs: graphs · Inbox: msg"},
			{"", "Session View: Enter subagent card / job graphs"},
			{"y / C / P", "Jobs: why waits · check dry-run · peaks & report"},
			{"x / u / d", "Jobs: release lease · unlock lock · demote excl"},
			{"i / H", "Toggle inline details / Quotas hidden accounts"},
			{"m / u", "Inbox: compose/reply message · toggle unread"},
			{"Esc", "Close composer / view / drawer / back out"},
			{"w / v / a", "Window (24h..365d) / group / agent or inbox filter"},
			{"b / c / [/]", "Bedside · chart tok$↔tok · scrub timeline"},
			{"f / p", "Fleet multi-host toggle · privacy (off/names/all)"},
			{"r / R", "Refresh data · force live quota/credits/status"},
		}
		colW := (innerW - 3) / 2
		rightW := innerW - 3 - colW
		hdrLeft := " " + pal.bold + "Navigation & Viewport" + pal.reset
		hdrRight := pal.bold + "Selection, Actions & Filters" + pal.reset
		rows = append(rows, tuiFit(hdrLeft, colW)+" "+pal.dim+"│"+pal.reset+" "+tuiFit(hdrRight, rightW))
		n := max(len(leftEntries), len(rightEntries))
		for i := 0; i < n; i++ {
			var lStr, rStr string
			if i < len(leftEntries) {
				k, d := leftEntries[i][0], leftEntries[i][1]
				lStr = fmt.Sprintf(" %s%-11s%s %s", pal.accent, k, pal.reset, truncateRunes(d, max(8, colW-14)))
			}
			if i < len(rightEntries) {
				k, d := rightEntries[i][0], rightEntries[i][1]
				if k != "" {
					rStr = fmt.Sprintf("%s%-11s%s %s", pal.accent, k, pal.reset, truncateRunes(d, max(8, rightW-12)))
				} else {
					rStr = fmt.Sprintf("%-11s %s", "", pal.dim+truncateRunes(d, max(8, rightW-12))+pal.reset)
				}
			}
			rows = append(rows, tuiFit(lStr, colW)+" "+pal.dim+"│"+pal.reset+" "+tuiFit(rStr, rightW))
		}
	} else {
		entries := [][2]string{
			{"1-6 / Tab", "Switch views (or click tabs)"},
			{"j/k, ↑/↓", "Move cursor / scroll Overview & Help"},
			{"J/K, ^d/^u", "Scroll viewport down / up"},
			{"PgUp/PgDn", "Page scroll   |   g / G  Top / bottom"},
			{"Enter/Spc", "Deep-dive / Jobs graphs / Inbox message details"},
			{"y / C / P", "Jobs: why waits · check dry-run · peaks & report"},
			{"x / u / d", "Jobs: release lease · unlock lock · demote excl"},
			{"m / u", "Inbox: send/reply message · toggle unread filter"},
			{"i", "Toggle inline details drawer"},
			{"Esc/RClick", "Close composer / view / drawer / back"},
			{"w / v / a", "Window (24h..365d) / group / agent or inbox filter"},
			{"b", "Bedside parity comparison (Usage)"},
			{"c / [/] / d", "Chart tok$↔tok / scrub timeline / 30d peak"},
			{"f / H / o", "Fleet toggle · Hosts settings (S any tab) · standby/disc"},
			{"s / p", "Session filter/sort · Privacy"},
			{"r / R", "Refresh / force live quotas + credits"},
			{"? / q", "Toggle help / Quit"},
		}
		keyW := 10
		if width < 44 {
			keyW = 9
		}
		for _, e := range entries {
			line := fmt.Sprintf(" %s%-*s%s %s", pal.accent, keyW, e[0], pal.reset, e[1])
			rows = append(rows, tuiWrapLine(line, innerW, strings.Repeat(" ", min(keyW+2, max(2, innerW/4))))...)
		}
	}
	note := "?/Esc close"
	if len(rows)+2 > height {
		note = "j/k scroll │ ?/Esc close"
		if width < 48 {
			note = "j/k · Esc"
		}
	}
	box := tuiBox("Keybindings", note, rows, width, pal)
	return []tuiVBlock{{
		kind:  "help",
		title: "Keybindings",
		lines: box,
	}}
}

// ---------------------------------------------------------------- Overview tab

func (m *tuiModel) renderOverviewBlocks(width, height int, pal tuiPalette) []tuiVBlock {
	var blocks []tuiVBlock
	compact := width < 76

	// 1. Host & Leases summary strip.
	hostLines := m.buildHostSummaryLines(width-4, pal)
	hostTitle := "Host & Coordinator"
	if m.fleetEnabled {
		hostTitle = "Fleet Hosts & Coordinator"
		if compact {
			hostTitle = "Fleet Hosts"
		}
	} else if compact {
		hostTitle = "Host"
	}
	hostBox := tuiBox(hostTitle, m.hostRightNote(compact), hostLines, width, pal)
	hostBlk := tuiVBlock{
		kind:  "overview_host",
		title: hostTitle,
		tab:   tuiTabLeases,
		lines: hostBox,
	}
	// Make the Standby/Off strip directly clickable: clicking the `[H hosts]`
	// button opens Fleet Hosts Settings, and clicking the rest of the strip
	// toggles inline expand (`o`).
	standbyStart, standbyCount := -1, 0
	for i, hl := range hostLines {
		plain := stripANSI(hl)
		if strings.HasPrefix(plain, " Standby/Off:") || strings.HasPrefix(plain, " Standby / Disconnected hosts") {
			standbyStart = i + 1 // +1 for tuiBox top border
			standbyCount = len(hostLines) - i
			break
		}
	}
	if standbyStart >= 0 && standbyCount > 0 {
		subRegs := []tuiVSubRegion{
			{kind: "overview_host", tab: tuiTabLeases, startCol: 1, endCol: width},
			{kind: "overview_standby", tab: tuiTabOverview, startCol: 1, endCol: width, rowOff: standbyStart, rowCount: standbyCount},
		}
		plainHdr := stripANSI(hostBox[standbyStart])
		hostsBtnStart, hostsBtnWidth := -1, 0
		if idx := strings.Index(plainHdr, "H hosts"); idx >= 0 {
			hostsBtnStart = idx
			hostsBtnWidth = tuiVisibleWidth("H hosts]")
		} else if idx := strings.Index(plainHdr, "· H]"); idx >= 0 {
			hostsBtnStart = idx + len("· ")
			hostsBtnWidth = tuiVisibleWidth("H]")
		}
		if hostsBtnStart >= 0 && hostsBtnWidth > 0 {
			startCol := tuiVisibleWidth(plainHdr[:hostsBtnStart]) + 1
			endCol := min(width, startCol+hostsBtnWidth-1)
			subRegs = append(subRegs, tuiVSubRegion{
				kind: "overview_hosts_settings", tab: tuiTabOverview,
				startCol: startCol, endCol: endCol, rowOff: standbyStart, rowCount: 1,
			})
		}
		hostBlk.subRegions = subRegs
	}
	blocks = append(blocks, hostBlk)
	usedH := len(hostBox)

	// 2. Quotas + Usage: side-by-side when wide (>=110), stacked on narrower/mobile.
	var usageCostNote string
	switch {
	case m.usageIsLoading():
		usageCostNote = "loading..."
		if width < 48 {
			usageCostNote = "..."
		}
	case len(m.snap.usage.Rows) == 0 && m.effectiveUsageErr() != "":
		usageCostNote = "error"
	default:
		rawUsageCost := humanCost(m.snap.usage.Totals.Cost, m.snap.usage.Totals.Unpriced)
		if width < 48 {
			rawUsageCost = humanCostPtrCompact(m.snap.usage.Totals.Cost, m.snap.usage.Totals.Unpriced)
		}
		usageCostNote = rawUsageCost
		if rawUsageCost != "" && rawUsageCost != "-" {
			usageCostNote = "tok " + rawUsageCost
		}
		if tag := m.usageCacheStatusTag(width < 60); tag != "" {
			if usageCostNote != "" && usageCostNote != "-" {
				usageCostNote = tag + " │ " + usageCostNote
			} else {
				usageCostNote = tag
			}
		} else if m.effectiveUsageErr() != "" {
			usageCostNote = "stale · error │ " + usageCostNote
		}
	}
	fleetScope := ""
	fleetTag := ""
	if m.fleetEnabled {
		fleetScope = " · fleet"
		fleetTag = " (fleet)"
	}
	if width >= 110 {
		rem := max(6, height-usedH)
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
		qBox := tuiBox("AI Account Quotas"+fleetTag, m.quotaRightNote(false), qLines, leftW, pal)
		uBox := tuiBox("Token Usage ("+m.sinceLabel()+fleetScope+")", usageCostNote, uLines, rightW, pal)
		split := tuiSideBySide(qBox, uBox, leftW, rightW)
		blocks = append(blocks, tuiVBlock{
			kind:  "overview_split",
			title: "Quotas & Usage",
			tab:   tuiTabOverview,
			lines: split,
			subRegions: []tuiVSubRegion{
				{kind: "overview_quotas", tab: tuiTabQuotas, startCol: 1, endCol: leftW},
				{kind: "overview_usage", tab: tuiTabUsage, startCol: leftW + 2, endCol: width},
			},
		})
		usedH += len(split)
	} else {
		qLines := m.buildCompactQuotaLines(width-4, 5, pal)
		qBox := tuiBox("Quotas"+fleetTag, m.quotaRightNote(compact), qLines, width, pal)
		blocks = append(blocks, tuiVBlock{
			kind:  "overview_quotas",
			title: "Quotas",
			tab:   tuiTabQuotas,
			lines: qBox,
		})
		uLines := m.buildCompactUsageLines(width-4, 5, pal)
		uTitle := "Token Usage (" + m.sinceLabel() + fleetScope + ")"
		if width < 48 {
			uTitle = "Tok Usage (" + m.sinceLabel() + fleetScope + ")"
		}
		uBox := tuiBox(uTitle, usageCostNote, uLines, width, pal)
		blocks = append(blocks, tuiVBlock{
			kind:  "overview_usage",
			title: "Usage",
			tab:   tuiTabUsage,
			lines: uBox,
		})
		usedH += len(qBox) + len(uBox)
	}

	// 3. Active leases & live coding sessions.
	actMax := 5
	if width >= 110 && height-usedH >= 4 {
		actMax = max(2, height-usedH-2)
	}
	actTitle := "Active Leases & Live Sessions" + fleetTag
	actNote := "4:Sessions │ 5:Jobs"
	if compact {
		actTitle = "Active" + fleetTag
		actNote = ""
	}
	incLocal := !m.fleetEnabled || m.fleetIncludesLocal()
	actStatusLoading := incLocal && !m.snap.loadedStatus
	actLiveLoading := incLocal && !m.snap.loadedLive
	actFleetLoading := m.fleetEnabled && !m.snap.loadedFleet
	actJobsLoading := m.fleetEnabled && !m.snap.loadedJobs
	actFleetErr := m.fleetEnabled && m.snap.fleetErr != ""
	actLocalStatusFailed := incLocal && m.snap.loadedStatus && m.snap.status == nil && m.snap.statusErr != ""
	actHasRows := len(m.activeLeases()) > 0 || len(m.activeFleetLive()) > 0 || (m.fleetEnabled && len(m.visibleRecentJobs()) > 0)
	if !actHasRows {
		if actFleetErr || m.snap.jobsErr != "" {
			actNote = "error"
		} else if actStatusLoading || actLiveLoading || actFleetLoading || actJobsLoading {
			if compact {
				actNote = "..."
			} else {
				actNote = "loading..."
			}
		} else if actLocalStatusFailed {
			actNote = "error"
		}
	} else if actFleetLoading && m.snap.fleetErr == "" {
		if compact {
			actNote = "fleet…"
		} else {
			actNote = "local · loading fleet..."
		}
	} else if (actStatusLoading || actLiveLoading || actJobsLoading) && !compact && !actFleetErr && m.snap.jobsErr == "" {
		actNote = "loading... │ " + actNote
	} else if actFleetErr && !compact {
		actNote = "partial · err │ " + actNote
	}
	actLines := m.buildActiveActivityLines(width-4, actMax, pal)
	blocks = append(blocks, tuiVBlock{
		kind:  "overview_active",
		title: "Active",
		tab:   tuiTabSessions,
		lines: tuiBox(actTitle, actNote, actLines, width, pal),
	})

	// 4. Subtle clickable Inbox & Alerts indicator when unread messages or active alerts exist.
	if unread, actAlerts := m.unreadInboxCount(), m.activeAlertsCount(); unread > 0 || actAlerts > 0 {
		var parts []string
		if unread > 0 {
			parts = append(parts, fmt.Sprintf("%sInbox: %d unread%s", pal.accent, unread, pal.reset))
		}
		if actAlerts > 0 {
			parts = append(parts, fmt.Sprintf("%sAlerts: %d active%s", pal.red, actAlerts, pal.reset))
		}
		hint := ""
		if !compact {
			hint = pal.dim + "   (press 6 or click to open)" + pal.reset
		}
		inTitle := "Inbox & Alerts" + fleetTag
		if compact {
			inTitle = "Inbox" + fleetTag
		}
		inBox := tuiBox(inTitle, "6:Inbox", []string{" " + strings.Join(parts, pal.dim+"  │  "+pal.reset) + hint}, width, pal)
		blocks = append(blocks, tuiVBlock{
			kind:  "overview_inbox",
			title: inTitle,
			tab:   tuiTabInbox,
			lines: inBox,
		})
	}
	return blocks
}

func (m *tuiModel) hostRightNote(compact bool) string {
	incLocal := !m.fleetEnabled || m.fleetIncludesLocal()
	if m.fleetEnabled && !incLocal {
		if !m.snap.loadedFleet && m.snap.fleet == nil && m.snap.fleetErr == "" {
			if compact {
				return "fleet…"
			}
			return "loading fleet..."
		}
		if m.fleetAllOffline() && m.snap.fleetErr != "" {
			return "fleet error"
		}
	}
	if incLocal && !m.snap.loadedStatus && (!m.fleetEnabled || m.snap.fleet == nil) {
		if compact {
			return "..."
		}
		return "loading..."
	}
	if incLocal && m.snap.status == nil && (!m.fleetEnabled || m.snap.fleet == nil) {
		if m.snap.statusErr != "" {
			if compact {
				return "error"
			}
			return "offline · error"
		}
		return ""
	}
	leases := len(m.activeLeases())
	waiting := len(m.activeQueue())
	locks := len(m.activeLocks())
	if m.fleetEnabled && !m.snap.loadedFleet && m.snap.fleet == nil {
		if compact {
			return fmt.Sprintf("%dL %dQ · fleet…", leases, waiting)
		}
		return fmt.Sprintf("%d leases │ %d queued │ local · loading fleet...", leases, waiting)
	}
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

func (m *tuiModel) filterQuotaAccounts(accounts []AccountQuota) []AccountQuota {
	if m.showHiddenQuotas {
		return accounts
	}
	return m.quotaFilter.Filter(accounts)
}

func (m *tuiModel) visibleQuotas() []AccountQuota {
	return m.filterQuotaAccounts(m.snap.quotas)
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
// loadInitialRollupCaches synchronously loads cached local and peer
// UsageRollups from disk (< 5 ms) on TUI startup so Overview and 2:Usage
// render immediately on frame 0 while background scanning & SSH sync run.
// It marks ONLY usage rollups as loaded-from-cache — NEVER live sessions,
// linked sessions, recent jobs, provider analytics, or fleet snapshots.
func (m *tuiModel) loadInitialRollupCaches(now int64) bool {
	if r, ok := LoadUsageRollup(""); ok {
		cp := r
		m.localRollup = &cp
	}
	if m.fleetCache != nil {
		if peers := m.fleetCache.LoadRollupsFromDisk(); len(peers) > 0 {
			m.peerRollups = peers
		}
	}
	return m.recomputeUsageFromRollupsWithSource(now, true)
}

func (m *tuiModel) hasLegacyOnlinePeer() bool {
	if !m.fleetEnabled || m.snap.fleet == nil {
		return false
	}
	for _, h := range m.snap.fleet.Hosts {
		if h.Online && !h.Local {
			if _, ok := lookupPeerRollup(m.peerRollups, h.Host); !ok {
				return true
			}
		}
	}
	return false
}

// recomputeUsageFromRollups synchronously recomputes m.snap.usage and
// m.snap.allAnalytics in memory (< 0.5 ms) from loaded local + peer rollups.
func (m *tuiModel) recomputeUsageFromRollups(now int64) bool {
	return m.recomputeUsageFromRollupsWithSource(now, m.snap.usageFromCache)
}

func (m *tuiModel) recomputeUsageFromRollupsWithSource(now int64, fromDiskCache bool) bool {
	if m.usageBy() == "pr" || m.sinceSecs() < 86400 {
		return false
	}
	rollups := RollupListForHosts(m.localRollup, m.peerRollups, m.fleetPeers, m.fleetEnabled)
	if m.fleetEnabled && strings.TrimSpace(m.hostFilter) != "" {
		var filtered []UsageRollup
		for _, r := range rollups {
			if fleetHostsMatch(r.Host, m.hostFilter) {
				filtered = append(filtered, r)
			}
		}
		rollups = filtered
	}
	if len(rollups) == 0 {
		return false
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	by := m.usageBy()
	fa := m.filterAgent()
	rep := QueryRollup(rollups, m.sinceSecs(), by, fa, now)
	if m.fleetEnabled && m.snap.fleet != nil {
		baseLive := m.snap.fleet.allLive
		if len(baseLive) == 0 && strings.TrimSpace(m.snap.fleet.AgentFilter) == "" {
			baseLive = m.snap.fleet.Live
		}
		if filtered := filterFleetLiveSessionsByAgent(baseLive, fa); len(filtered) > 0 {
			plain := make([]LiveAgentSession, len(filtered))
			for i, ls := range filtered {
				plain[i] = ls.LiveAgentSession
			}
			rep.Live = plain
		}
	} else if !m.fleetEnabled && len(m.localLive) > 0 {
		rep.Live = filterLiveSessionsByAgent(m.localLive, fa)
	}
	allAnal := BuildDailySeriesFromRollups(rollups, fa, defaultAnalyticsDays, now)
	var newestGen int64
	for _, r := range rollups {
		if r.GeneratedAt > newestGen {
			newestGen = r.GeneratedAt
		}
	}
	partialFleet := false
	if m.fleetEnabled && strings.TrimSpace(m.hostFilter) == "" {
		expected := len(m.fleetPeers)
		if expected > 0 && len(rollups) < expected {
			partialFleet = true
		}
	}
	m.snap.usage = rep
	m.snap.usageBy = by
	m.snap.usageAgent = fa
	m.snap.usageSince = m.sinceLabel()
	m.snap.usageFleet = m.fleetEnabled
	m.snap.allAnalytics = allAnal
	m.snap.loadedUsage = true
	m.snap.usageFromCache = fromDiskCache || (m.fleetEnabled && !m.snap.loadedFleet)
	m.snap.usageCacheAt = newestGen
	m.snap.usagePartialFleet = partialFleet
	m.usagePending = false
	m.snap.now = now
	m.bumpNonLinkedSnapGen()
	return true
}

// tryInstantUsageRequery handles interactive navigation (Enter/Esc/v/w/a/f)
// synchronously in memory in < 0.5 ms whenever pre-aggregated rollups can
// answer the view. Returns (handled, needBgRefresh): when handled is true and
// needBgRefresh is false, zero SSH calls and zero disk rescans occur.
func (m *tuiModel) tryInstantUsageRequery(now int64) (handled bool, needBgRefresh bool) {
	if m.usageBy() == "pr" || m.showBedside || m.hasLegacyOnlinePeer() {
		return false, true
	}
	if !m.recomputeUsageFromRollups(now) {
		return false, true
	}
	if m.tab == tuiTabSessions || m.tab == tuiTabLeases {
		return true, true
	}
	if m.fleetEnabled && m.hasRemoteFleet() && (m.fleetCache == nil || !m.fleetCache.RollupsFresh(m.fleetPeers, m.localOnly)) {
		return true, true
	}
	return true, false
}

// tuiApplyFleetSnapshot merges a FleetSnapshot into the TUI's active usage
// report and 30-day analytics. When every online host supplied a UsageRollup,
// it computes exact multi-host daily TopModel and 30-day totals directly via
// BuildDailySeriesFromRollups; otherwise it falls back to fs.Daily rows so
// legacy peers without --rollup support are never dropped.
func tuiApplyFleetSnapshot(_ UsageReport, allAnal ProviderAnalyticsSummary, fs FleetSnapshot, now int64) (UsageReport, ProviderAnalyticsSummary) {
	rep := fs.Usage
	if len(fs.Rollups) > 0 {
		onlineCount := 0
		onlineRollups := make([]UsageRollup, 0, len(fs.Rollups))
		for _, h := range fs.Hosts {
			if !h.Online {
				continue
			}
			onlineCount++
			if r, ok := fs.Rollups[h.Host]; ok {
				onlineRollups = append(onlineRollups, r)
			}
		}
		if onlineCount > 0 && len(onlineRollups) == onlineCount {
			rollupAnal := BuildDailySeriesFromRollups(onlineRollups, fs.AgentFilter, defaultAnalyticsDays, now)
			allAnal.Daily = rollupAnal.Daily
			allAnal.Today = rollupAnal.Today
			allAnal.Window30dTokens = rollupAnal.Window30dTokens
			allAnal.Window30dCost = rollupAnal.Window30dCost
			allAnal.Window30dHasCost = rollupAnal.Window30dHasCost
			allAnal.TopModel = rollupAnal.TopModel
			allAnal.TopProjects = rollupAnal.TopProjects
			return rep, allAnal
		}
	}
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
	if m.quotasIsLoading() {
		if compact {
			return "loading…"
		}
		if m.fleetEnabled && !m.snap.loadedFleet {
			return "loading fleet..."
		}
		return "loading..."
	}
	if len(m.snap.quotas) == 0 && m.effectiveQuotaErr() != "" {
		return "error"
	}
	age := m.quotaAgeSec()
	fleetLoading := m.fleetEnabled && !m.snap.loadedFleet
	if m.refreshingQuota {
		if age >= 0 && len(m.snap.quotas) > 0 {
			ageStr := tuiFormatAge(age)
			if m.quotaIsStale() {
				if compact {
					return "loading… " + ageStr
				}
				return "loading… (cache " + ageStr + ")"
			}
			if fleetLoading {
				if compact {
					return "fleet…"
				}
				return "local · loading fleet..."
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
	if fleetLoading && len(m.snap.quotas) > 0 {
		if compact {
			return "local·fleet…"
		}
		if age >= 0 {
			return "local " + tuiFormatAge(age) + " · loading fleet..."
		}
		return "local · loading fleet..."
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

func bedsidePricingFromStatus(status map[string]any) (pricePerKWh float64, currency string, ok bool) {
	if status == nil {
		return 0, "", false
	}
	p := fv(mapAt(status, "bedside", "price_per_kwh"))
	if p <= 0 || math.IsNaN(p) || math.IsInf(p, 0) {
		return 0, "", false
	}
	cur := strings.TrimSpace(str(mapAt(status, "bedside", "currency")))
	if cur == "" {
		cur = "$"
	}
	return p, cur, true
}

func bedsideLiveWattsFromStatus(status map[string]any) (float64, bool) {
	if status == nil {
		return 0, false
	}
	if w := fv(mapAt(status, "bedside", "wall_w")); w > 0 {
		return w, true
	}
	pkg := fv(mapAt(status, "bedside", "pkg_w"))
	gpu := fv(mapAt(status, "bedside", "gpu_w"))
	if pkg+gpu > 0 {
		return pkg + gpu, true
	}
	return 0, false
}

// recentJobsPowerSummary aggregates host electricity energy (Wh) and power cost
// across the full selected window (using untruncated jobsPower totals when
// available) plus active leases without ever blending in LLM token cost,
// without leaking local electricity pricing onto remote peers, without
// colliding host-local lease IDs across fleet hosts, and without summing mixed
// currencies into a single ambiguous figure.
type tuiPowerSummaryKey struct {
	statusKey     tuiMergedStatusKey
	hostFilter    string
	sinceLabel    string
	loadedJobs    bool
	jobsSince     string
	jobsFleet     bool
	jobsPower     *TuiPowerTotals
	numRecentJobs int
	firstJob      *TuiJobSummary
	bedsidePrice  float64
	bedsideCur    string
	hasBedside    bool
}

type tuiPowerSummaryCache struct {
	ok           bool
	key          tuiPowerSummaryKey
	totalWh      float64
	costText     string
	hasPowerCost bool
}

func (m *tuiModel) recentJobsPowerSummary() (totalWh float64, costText string, hasPowerCost bool) {
	ms := m.ensureMergedStatus()
	recentJobs := m.visibleRecentJobs()
	var firstJob *TuiJobSummary
	if len(recentJobs) > 0 {
		firstJob = &recentJobs[0]
	}
	bPrice, bCur, hasB := bedsidePricingFromStatus(m.snap.status)
	key := tuiPowerSummaryKey{
		statusKey:     ms.key,
		hostFilter:    m.hostFilter,
		sinceLabel:    m.sinceLabel(),
		loadedJobs:    m.snap.loadedJobs,
		jobsSince:     m.snap.jobsSince,
		jobsFleet:     m.snap.jobsFleet,
		jobsPower:     m.snap.jobsPower,
		numRecentJobs: len(recentJobs),
		firstJob:      firstJob,
		bedsidePrice:  bPrice,
		bedsideCur:    bCur,
		hasBedside:    hasB,
	}
	slot := 0
	if m.snapRedacted {
		slot = 1
	}
	pcache := &m.powerSummaryCache[slot]
	if pcache.ok && pcache.key == key {
		return pcache.totalWh, pcache.costText, pcache.hasPowerCost
	}

	var localUnpricedWh float64
	var byCurrency map[string]float64
	var seenJobKeys map[string]bool
	byCurrencyOwned := false

	usePreAgg := m.snap.jobsPower != nil && m.snap.loadedJobs && m.hostFilter == "" &&
		(!m.fleetEnabled || m.snap.jobsFleet)
	if usePreAgg {
		src := m.snap.jobsPower
		totalWh = src.TotalWh
		localUnpricedWh = src.LocalUnpricedWh
		byCurrency = src.ByCurrency
		seenJobKeys = src.SeenJobKeys
	} else {
		tot := summarizeJobsPowerTotals(recentJobs, m.snap.host)
		totalWh = tot.TotalWh
		localUnpricedWh = tot.LocalUnpricedWh
		byCurrency = tot.ByCurrency
		seenJobKeys = tot.SeenJobKeys
		byCurrencyOwned = true
	}

	addCurrency := func(cur string, amt float64) {
		if !byCurrencyOwned {
			cp := make(map[string]float64, len(byCurrency)+1)
			for k, v := range byCurrency {
				cp[k] = v
			}
			byCurrency = cp
			byCurrencyOwned = true
		} else if byCurrency == nil {
			byCurrency = make(map[string]float64, 1)
		}
		byCurrency[cur] += amt
	}

	for _, l := range ms.leases {
		id := str(l["id"])
		lHost := str(l["host"])
		if k := normalizeJobSeenKey(lHost, id, m.snap.host); k != "" && seenJobKeys[k] {
			continue
		}
		wh := fv(l["energy_wh"])
		if wh > 0 {
			totalWh += wh
		}
		pc := fv(l["power_cost_usd"])
		if pc <= 0 {
			pc = fv(l["cost_usd"])
		}
		if pc > 0 {
			cur := firstNonEmpty(strings.TrimSpace(str(l["currency"])), "$")
			addCurrency(cur, pc)
		} else if wh > 0 && normalizeJobHostKey(lHost, m.snap.host) == "__local__" {
			localUnpricedWh += wh
		}
	}
	if localUnpricedWh > 0 && (!m.fleetEnabled || m.fleetIncludesLocal()) {
		if price, cur, ok := bedsidePricingFromStatus(m.snap.status); ok {
			if c := (localUnpricedWh / 1000.0) * price; c > 0 {
				addCurrency(firstNonEmpty(strings.TrimSpace(cur), "$"), c)
			}
		}
	}
	if len(byCurrency) == 0 {
		pcache.key = key
		pcache.totalWh = totalWh
		pcache.costText = ""
		pcache.hasPowerCost = false
		pcache.ok = true
		return totalWh, "", false
	}
	if len(byCurrency) == 1 {
		for cur, amt := range byCurrency {
			costText = formatEnergyCost(amt, cur)
			pcache.key = key
			pcache.totalWh = totalWh
			pcache.costText = costText
			pcache.hasPowerCost = true
			pcache.ok = true
			return totalWh, costText, true
		}
	}
	curs := make([]string, 0, len(byCurrency))
	for cur := range byCurrency {
		curs = append(curs, cur)
	}
	sort.Strings(curs)
	parts := make([]string, 0, len(curs))
	for _, cur := range curs {
		parts = append(parts, formatEnergyCost(byCurrency[cur], cur))
	}
	costText = strings.Join(parts, " + ")
	pcache.key = key
	pcache.totalWh = totalWh
	pcache.costText = costText
	pcache.hasPowerCost = true
	pcache.ok = true
	return totalWh, costText, true
}

func (m *tuiModel) formatOverviewPowerLine(compact bool, pal tuiPalette) string {
	liveW, hasLiveW := bedsideLiveWattsFromStatus(m.snap.status)
	totalWh, pwrCostText, hasPwrCost := m.recentJobsPowerSummary()
	if !hasLiveW && totalWh <= 0 && !hasPwrCost {
		return ""
	}
	amber := jobViewAmberColor(pal)
	if compact {
		var parts []string
		if hasLiveW {
			parts = append(parts, fmt.Sprintf("%.1fW", liveW))
		}
		if hasPwrCost {
			if totalWh > 0 {
				parts = append(parts, fmt.Sprintf("pwr %s (%s)", pwrCostText, formatEnergyPowerLabel(totalWh)))
			} else {
				parts = append(parts, "pwr "+pwrCostText)
			}
		} else if totalWh > 0 {
			parts = append(parts, formatEnergyPowerLabel(totalWh))
		}
		return fmt.Sprintf(" %sPower:%s %s%s%s", pal.bold, pal.reset, amber, strings.Join(parts, " · "), pal.reset)
	}
	var parts []string
	if hasLiveW {
		parts = append(parts, fmt.Sprintf("%.1fW live", liveW))
	}
	if hasPwrCost {
		if totalWh > 0 {
			parts = append(parts, fmt.Sprintf("Power cost (%s): pwr %s (%s)", m.sinceLabel(), pwrCostText, formatEnergyPowerLabel(totalWh)))
		} else {
			parts = append(parts, fmt.Sprintf("Power cost (%s): pwr %s", m.sinceLabel(), pwrCostText))
		}
	} else if totalWh > 0 {
		parts = append(parts, fmt.Sprintf("Power (%s): %s", m.sinceLabel(), formatEnergyPowerLabel(totalWh)))
	}
	return fmt.Sprintf(" %sPower:%s %s%s%s", pal.bold, pal.reset, amber, strings.Join(parts, "  "), pal.reset)
}

func (m *tuiModel) buildHostSummaryLines(innerW int, pal tuiPalette) []string {
	incLocal := !m.fleetEnabled || m.fleetIncludesLocal()
	if m.fleetEnabled && !incLocal {
		if !m.snap.loadedFleet && m.snap.fleet == nil && m.snap.fleetErr == "" {
			return []string{" " + pal.yellow + fmt.Sprintf("Loading fleet hosts (%d peers)...", len(m.fleetPeers)) + pal.reset}
		}
		if m.fleetAllOffline() && m.snap.fleetErr != "" {
			return []string{" " + pal.red + "Error: " + truncateRunes(m.snap.fleetErr, max(12, innerW-9)) + pal.reset}
		}
		var lines []string
		if m.snap.fleet != nil && len(m.snap.fleet.Hosts) > 0 {
			if strip := FormatFleetHostStripActiveOnly(*m.snap.fleet, max(16, innerW-9)); strip != "" {
				lines = append(lines, " "+pal.cyan+"Fleet:"+pal.reset+" "+strip)
			}
			lines = append(lines, m.buildFleetStandbyStripLines(innerW, pal)...)
		}
		if m.snap.fleetErr != "" {
			lines = append(lines, " "+pal.red+"Fleet error: "+truncateRunes(m.snap.fleetErr, max(12, innerW-15))+pal.reset)
		}
		if len(lines) == 0 {
			return []string{" " + pal.dim + "No fleet hosts configured." + pal.reset}
		}
		return lines
	}
	if !m.snap.loadedStatus {
		return []string{" " + pal.yellow + "Loading coordinator status..." + pal.reset}
	}
	st := m.snap.status
	appendFleetStatus := func(lines []string, maxStripW int) []string {
		if !m.fleetEnabled {
			return lines
		}
		if !m.snap.loadedFleet && m.snap.fleet == nil && m.snap.fleetErr == "" {
			return append(lines, " "+pal.yellow+fmt.Sprintf("Fleet: loading %d peers...", len(m.fleetPeers))+pal.reset)
		}
		if m.snap.fleet != nil && len(m.snap.fleet.Hosts) > 0 {
			if strip := FormatFleetHostStripActiveOnly(*m.snap.fleet, maxStripW); strip != "" {
				lines = append(lines, " "+pal.cyan+"Fleet:"+pal.reset+" "+strip)
			}
			lines = append(lines, m.buildFleetStandbyStripLines(innerW, pal)...)
		}
		if m.snap.fleetErr != "" {
			lines = append(lines, " "+pal.red+"Fleet error: "+truncateRunes(m.snap.fleetErr, max(12, innerW-15))+pal.reset)
		}
		return lines
	}
	if st == nil {
		var lines []string
		if m.snap.statusErr != "" {
			prefix := "Coordinator error: "
			if innerW < 42 {
				prefix = "Error: "
			}
			lines = append(lines, " "+pal.red+prefix+truncateRunes(m.snap.statusErr, max(10, innerW-len(prefix)-2))+pal.reset)
		} else {
			msg := "service offline (local usage & cached quotas)"
			if innerW < 42 {
				msg = "daemon offline"
			}
			lines = append(lines, " "+pal.dim+msg+pal.reset)
		}
		if pwrLine := m.formatOverviewPowerLine(innerW < 72, pal); pwrLine != "" {
			lines = append(lines, pwrLine)
		}
		return appendFleetStatus(lines, max(16, innerW-9))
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
		lines := []string{l1, l2}
		if pwrLine := m.formatOverviewPowerLine(true, pal); pwrLine != "" {
			lines = append(lines, pwrLine)
		}
		return appendFleetStatus(lines, max(16, innerW-8))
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
	if pwrLine := m.formatOverviewPowerLine(false, pal); pwrLine != "" {
		lines = append(lines, pwrLine)
	}
	return appendFleetStatus(lines, max(20, innerW-9))
}

func shortQuotaGroupLabel(group string) string {
	g := strings.TrimSpace(group)
	if g == "" {
		return ""
	}
	low := strings.ToLower(g)
	if strings.Contains(low, "gemini") {
		return "Gemini"
	}
	if strings.Contains(low, "claude") && strings.Contains(low, "gpt") {
		return "Claude/GPT"
	}
	for _, suf := range []string{" models", " model"} {
		if strings.HasSuffix(low, suf) {
			g = strings.TrimSpace(g[:len(g)-len(suf)])
			break
		}
	}
	return g
}

func isSecondaryOverviewWindow(provider string, w QuotaWindow, hasUnscoped, hasGeminiGroup, hasCopilotPremium bool) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	name := strings.ToLower(strings.TrimSpace(w.Name))
	group := strings.ToLower(strings.TrimSpace(w.Group))
	switch p {
	case "agy":
		if hasGeminiGroup {
			return !strings.Contains(group, "gemini")
		}
		return false
	case "claude":
		if group != "" {
			return true
		}
		switch name {
		case "weekly", "7d", "5h", "session":
			return false
		default:
			return true
		}
	case "codex":
		if !hasUnscoped {
			return false
		}
		if group != "" {
			return true
		}
		switch name {
		case "weekly", "7d", "5h", "session", "daily":
			return false
		default:
			return true
		}
	case "copilot":
		if hasCopilotPremium {
			return !strings.Contains(name, "premium")
		}
		return false
	case "cursor":
		return strings.Contains(name, "on-demand") || strings.Contains(name, "extra") || strings.Contains(name, "overage")
	default:
		return hasUnscoped && group != ""
	}
}

func overviewWindowCadenceRank(provider string, w QuotaWindow) int {
	p := strings.ToLower(strings.TrimSpace(provider))
	name := strings.ToLower(strings.TrimSpace(w.Name))
	switch p {
	case "openrouter":
		if name == "credits" {
			return 0
		}
		if strings.Contains(name, "key") {
			return 1
		}
		return 2
	case "copilot":
		if strings.Contains(name, "premium") {
			return 0
		}
		return 2
	case "cursor":
		switch name {
		case "monthly", "included", "plan":
			return 0
		case "weekly":
			return 1
		case "5h":
			return 3
		default:
			return 4
		}
	case "gemini":
		switch name {
		case "daily":
			return 0
		case "weekly":
			return 1
		default:
			return 3
		}
	}
	switch {
	case name == "weekly" || name == "7d" || (w.WindowSec >= 5*86400 && w.WindowSec <= 10*86400):
		return 0
	case name == "monthly" || name == "30d" || (w.WindowSec >= 25*86400 && w.WindowSec <= 35*86400):
		return 1
	case name == "daily" || name == "24h" || (w.WindowSec >= 20*3600 && w.WindowSec <= 28*3600):
		return 2
	case name == "5h" || name == "session" || name == "rolling" || (w.WindowSec > 0 && w.WindowSec <= 12*3600):
		return 3
	default:
		return 4
	}
}

func selectOverviewQuotaWindow(q AccountQuota) (QuotaWindow, bool) {
	if len(q.Windows) == 0 {
		return QuotaWindow{}, false
	}
	if strings.EqualFold(strings.TrimSpace(q.Provider), "openrouter") {
		bestIdx := -1
		for i, w := range q.Windows {
			if w.Unlimited || w.RemainingUSD == nil {
				continue
			}
			if bestIdx < 0 {
				bestIdx = i
				continue
			}
			cur := q.Windows[bestIdx]
			if *w.RemainingUSD < *cur.RemainingUSD ||
				(*w.RemainingUSD == *cur.RemainingUSD && strings.EqualFold(w.Name, "credits") && !strings.EqualFold(cur.Name, "credits")) {
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			return q.Windows[bestIdx], true
		}
	}

	hasUnscoped := false
	hasGeminiGroup := false
	hasCopilotPremium := false
	for _, w := range q.Windows {
		if strings.TrimSpace(w.Group) == "" {
			hasUnscoped = true
		}
		if strings.Contains(strings.ToLower(w.Group), "gemini") {
			hasGeminiGroup = true
		}
		if strings.Contains(strings.ToLower(w.Name), "premium") {
			hasCopilotPremium = true
		}
	}

	bestIdx := 0
	bestSec := isSecondaryOverviewWindow(q.Provider, q.Windows[0], hasUnscoped, hasGeminiGroup, hasCopilotPremium)
	bestCad := overviewWindowCadenceRank(q.Provider, q.Windows[0])
	bestUnlim := q.Windows[0].Unlimited

	for i := 1; i < len(q.Windows); i++ {
		w := q.Windows[i]
		sec := isSecondaryOverviewWindow(q.Provider, w, hasUnscoped, hasGeminiGroup, hasCopilotPremium)
		cad := overviewWindowCadenceRank(q.Provider, w)
		unlim := w.Unlimited
		better := false
		switch {
		case sec != bestSec:
			better = !sec
		case cad != bestCad:
			better = cad < bestCad
		case unlim != bestUnlim:
			better = !unlim
		}
		if better {
			bestIdx, bestSec, bestCad, bestUnlim = i, sec, cad, unlim
		}
	}
	return q.Windows[bestIdx], true
}

func overviewWindowDisplayLabel(w QuotaWindow) string {
	if strings.TrimSpace(w.Group) != "" {
		g := shortQuotaGroupLabel(w.Group)
		n := strings.TrimSpace(w.Name)
		if strings.EqualFold(n, "weekly") {
			n = "wk"
		}
		if g != "" && n != "" {
			return g + " " + n
		}
		if g != "" {
			return g
		}
	}
	return w.Name
}

func overviewQuotaCompanionParts(q AccountQuota, primary QuotaWindow) []string {
	var parts []string
	if !primary.Unlimited && primary.Remaining <= 0 && q.Payable != nil && q.Payable.Enabled {
		parts = append(parts, "PAYG")
	}

	primaryGroup := strings.ToLower(strings.TrimSpace(primary.Group))
	primaryCad := overviewWindowCadenceRank(q.Provider, primary)

	// Same-group shorter/longer cadence hint (e.g. 5h when <100%, or monthly on weekly).
	for _, w := range q.Windows {
		if len(parts) >= 2 {
			break
		}
		if strings.ToLower(strings.TrimSpace(w.Group)) != primaryGroup {
			continue
		}
		if strings.EqualFold(w.Name, primary.Name) && w.ResetsAt == primary.ResetsAt {
			continue
		}
		if w.Unlimited {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(w.Name))
		if primaryCad == 0 && (name == "monthly" || name == "30d") {
			parts = append(parts, fmt.Sprintf("mo %.0f%%", w.Remaining))
		} else if primaryCad <= 2 && (name == "5h" || name == "session") && w.Remaining < 99.95 {
			parts = append(parts, fmt.Sprintf("5h %.0f%%", w.Remaining))
		}
	}

	// Distinct secondary group weekly/primary hint (e.g. Claude/GPT 0% on agy).
	if len(parts) < 2 && primaryGroup != "" {
		bestByGroup := map[string]QuotaWindow{}
		var groupOrder []string
		for _, w := range q.Windows {
			gl := strings.ToLower(strings.TrimSpace(w.Group))
			if gl == "" || gl == primaryGroup {
				continue
			}
			cur, exists := bestByGroup[gl]
			if !exists {
				bestByGroup[gl] = w
				groupOrder = append(groupOrder, gl)
				continue
			}
			if overviewWindowCadenceRank(q.Provider, w) < overviewWindowCadenceRank(q.Provider, cur) {
				bestByGroup[gl] = w
			}
		}
		for _, gl := range groupOrder {
			if len(parts) >= 2 {
				break
			}
			w := bestByGroup[gl]
			if w.Unlimited {
				continue
			}
			if lbl := shortQuotaGroupLabel(w.Group); lbl != "" {
				parts = append(parts, fmt.Sprintf("%s %.0f%%", lbl, w.Remaining))
			}
		}
	}
	return parts
}

func fitOverviewCompanionSegments(parts []string, budget int) string {
	var fit []string
	used := 0
	for _, p := range parts {
		if p == "" {
			continue
		}
		add := utf8.RuneCountInString(p)
		if len(fit) > 0 {
			add += 3 // " · "
		}
		if used+add > budget {
			break
		}
		fit = append(fit, p)
		used += add
	}
	return strings.Join(fit, " · ")
}

func (m *tuiModel) buildStaleQuotaSummary() string {
	var parts []string
	for _, q := range m.visibleQuotas() {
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
		best, _ := selectOverviewQuotaWindow(q)
		if best.Unlimited {
			parts = append(parts, label+" unlim")
		} else {
			parts = append(parts, fmt.Sprintf("%s %.0f%%", label, best.Remaining))
		}
	}
	return strings.Join(parts, " · ")
}

func (m *tuiModel) buildCompactQuotaLines(innerW, maxRows int, pal tuiPalette) []string {
	quotas := m.visibleQuotas()
	if len(quotas) == 0 && len(m.snap.quotas) > 0 {
		return []string{" " + pal.dim + fmt.Sprintf("%d quota accounts hidden (H to show)", len(m.snap.quotas)) + pal.reset}
	}
	if len(quotas) == 0 {
		if m.quotasIsLoading() {
			if m.fleetEnabled && !m.snap.loadedFleet {
				return []string{" " + pal.yellow + "Loading fleet quotas..." + pal.reset}
			}
			return []string{" " + pal.yellow + "Loading live quotas..." + pal.reset}
		}
		if errTxt := m.effectiveQuotaErr(); errTxt != "" {
			return []string{" " + pal.red + "Error: " + truncateRunes(errTxt, max(12, innerW-9)) + pal.reset}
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
	// Budget the stale cache banner separately from maxRows so the 5th provider
	// (e.g. copilot) is never silently evicted when cache is stale (P1-4).
	provShown := 0
	for _, q := range quotas {
		if provShown >= maxRows {
			break
		}
		provShown++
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
		best, _ := selectOverviewQuotaWindow(q)
		winLabel := overviewWindowDisplayLabel(best)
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
				winBudget := max(10, innerW-nameW-barW-11)
				winText := truncateRunes(winLabel, winBudget)
				if parts := overviewQuotaCompanionParts(q, best); len(parts) > 0 {
					if rem := winBudget - utf8.RuneCountInString(winText); rem > 3 {
						if fitted := fitOverviewCompanionSegments(parts, rem-3); fitted != "" {
							winText += " · " + fitted
						}
					}
				}
				if stale {
					rows = append(rows, fmt.Sprintf(" %s%-*s %s  unlim  %s%s", pal.dim, nameW, truncateRunes(label, nameW),
						bar, pal.dim+winText, pal.reset))
				} else {
					rows = append(rows, fmt.Sprintf(" %-*s %s  unlim  %s", nameW, truncateRunes(label, nameW),
						bar, pal.dim+winText+pal.reset))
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
				resetExtra := 0
				if resetText != "" {
					resetExtra = 1 + len([]rune(resetText))
				}
				avail := max(10, innerW-nameW-barW-10-resetExtra)
				winText := truncateRunes(winLabel, avail)
				if best.RemainingUSD != nil {
					usd := fmt.Sprintf(" $%.2f", *best.RemainingUSD)
					winText = truncateRunes(winLabel, max(4, avail-len(usd))) + usd
				}
				compStr := ""
				if parts := overviewQuotaCompanionParts(q, best); len(parts) > 0 {
					if rem := avail - utf8.RuneCountInString(winText); rem > 3 {
						if fitted := fitOverviewCompanionSegments(parts, rem-3); fitted != "" {
							compStr = " " + pal.dim + "· " + fitted + pal.reset
						}
					}
				}
				if stale {
					rows = append(rows, fmt.Sprintf(" %s%-*s %s %s%5.1f%% %s%s%s",
						pal.dim, nameW, truncateRunes(label, nameW), meter, pal.dim,
						best.Remaining, winText+pal.reset, reset, compStr))
				} else {
					rows = append(rows, fmt.Sprintf(" %-*s %s %5.1f%% %s%s%s",
						nameW, truncateRunes(label, nameW), meter,
						best.Remaining, pal.dim+winText+pal.reset, reset, compStr))
				}
			}
		}
	}
	if hidden := len(quotas) - provShown; hidden > 0 {
		if compact {
			rows = append(rows, fmt.Sprintf(" %s+%d more (3:Qu)%s", pal.dim, hidden, pal.reset))
		} else {
			rows = append(rows, fmt.Sprintf(" %s+%d more (press 3 for all quotas)%s", pal.dim, hidden, pal.reset))
		}
	}
	return rows
}

func (m *tuiModel) buildCompactUsageLines(innerW, maxRows int, pal tuiPalette) []string {
	rep := m.snap.usage
	if m.usageIsLoading() {
		if m.fleetEnabled {
			return []string{" " + pal.yellow + "Loading fleet token usage..." + pal.reset}
		}
		return []string{" " + pal.yellow + "Loading token usage..." + pal.reset}
	}
	if len(rep.Rows) == 0 {
		if errTxt := m.effectiveUsageErr(); errTxt != "" {
			return []string{" " + pal.red + "Error: " + truncateRunes(errTxt, max(12, innerW-9)) + pal.reset}
		}
		if m.refreshingUsage || (m.fleetEnabled && !m.snap.loadedFleet) {
			return []string{" " + pal.yellow + "Loading token usage..." + pal.reset}
		}
		return []string{" " + pal.dim + "No token usage in " + m.sinceLabel() + "." + pal.reset}
	}
	totTok := max(int64(1), rep.Totals.Total)
	compact := innerW < 48
	var rows []string
	if errTxt := m.effectiveUsageErr(); errTxt != "" {
		rows = append(rows, " "+pal.red+"Stale · "+truncateRunes(errTxt, max(10, innerW-10))+pal.reset)
	}
	remRows := max(2, maxRows-len(rows))
	limit := min(len(rep.Rows), max(1, remRows-1))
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
	leases := m.activeLeases()
	fleetLive := m.activeFleetLive()
	var recentJobs []TuiJobSummary
	if m.fleetEnabled {
		recentJobs = m.visibleRecentJobs()
	}
	defHost := m.displayLocalHost()

	hostW := 0
	if m.fleetEnabled {
		hasHeader := (len(leases) > 0 || len(fleetLive) > 0 || len(recentJobs) > 0) && maxRows >= 2
		if compact {
			hostW = 6
		} else {
			hostW = 10
			rem := maxRows
			if hasHeader {
				rem--
			}
			for i := 0; i < len(leases) && rem > 0 && hostW < 14; i++ {
				if ln := utf8.RuneCountInString(shortFleetHost(firstNonEmpty(str(leases[i]["host"]), defHost))); ln > hostW {
					hostW = ln
				}
				rem--
			}
			for i := 0; i < len(fleetLive) && rem > 0 && hostW < 14; i++ {
				if ln := utf8.RuneCountInString(shortFleetHost(firstNonEmpty(fleetLive[i].Host, defHost))); ln > hostW {
					hostW = ln
				}
				rem--
			}
			for i := 0; i < len(recentJobs) && rem > 0 && hostW < 14; i++ {
				if ln := utf8.RuneCountInString(shortFleetHost(firstNonEmpty(recentJobs[i].Host, defHost))); ln > hostW {
					hostW = ln
				}
				rem--
			}
			hostW = min(hostW, 14)
		}
		if hasHeader {
			if compact {
				rows = append(rows, fmt.Sprintf(" %s%-*s %-3s %s%s", pal.bold, hostW, "HOST", "ST", "ACTIVITY", pal.reset))
			} else {
				rows = append(rows, fmt.Sprintf(" %s%-*s %-7s %s%s", pal.bold, hostW, "HOST", "STATE", "ACTIVITY", pal.reset))
			}
		}
	}

	for _, l := range leases {
		if len(rows) >= maxRows {
			break
		}
		hostLbl := shortFleetHost(firstNonEmpty(str(l["host"]), defHost))
		if m.fleetEnabled {
			if compact {
				rows = append(rows, fmt.Sprintf(" %s%-*s%s %sL%s   %-5s %.0fc %s",
					pal.cyan, hostW, truncateRunes(hostLbl, hostW), pal.reset,
					pal.green, pal.reset, str(l["id"]), fv(l["cores"]),
					truncateRunes(str(l["label"]), max(6, innerW-hostW-18))))
			} else {
				rows = append(rows, fmt.Sprintf(" %s%-*s%s %s%-7s%s %-7s %-12s %4.1fc %5s  %s",
					pal.cyan, hostW, truncateRunes(hostLbl, hostW), pal.reset,
					pal.green, "LEASE", pal.reset, str(l["id"]), truncateRunes(str(l["agent"]), 12),
					fv(l["cores"]), human(fv(l["mem"])), truncateRunes(str(l["label"]), max(10, innerW-hostW-44))))
			}
		} else if compact {
			rows = append(rows, fmt.Sprintf(" %sL%s %-5s %.0fc %4s %s",
				pal.green, pal.reset, str(l["id"]), fv(l["cores"]), human(fv(l["mem"])),
				truncateRunes(str(l["label"]), max(6, innerW-20))))
		} else {
			rows = append(rows, fmt.Sprintf(" %sLEASE%s %-7s %-14s %4.1fc %5s  %s",
				pal.green, pal.reset, str(l["id"]), truncateRunes(str(l["agent"]), 14),
				fv(l["cores"]), human(fv(l["mem"])), truncateRunes(str(l["label"]), max(10, innerW-42))))
		}
	}
	for _, fl := range fleetLive {
		if len(rows) >= maxRows {
			break
		}
		s := fl.LiveAgentSession
		hostLbl := shortFleetHost(firstNonEmpty(fl.Host, defHost))
		stColor := pal.dim
		if s.State == "working" {
			stColor = pal.green
		} else if s.State == "active" {
			stColor = pal.yellow
		}
		if m.fleetEnabled {
			if compact {
				st := "REC"
				if s.State == "working" {
					st = "WRK"
				} else if s.State == "active" {
					st = "ACT"
				}
				rows = append(rows, fmt.Sprintf(" %s%-*s%s %s%-3s%s %-6s %7s %8s",
					pal.cyan, hostW, truncateRunes(hostLbl, hostW), pal.reset,
					stColor, st, pal.reset, truncateRunes(s.Kind, 6),
					humanTokens(s.Usage.Total()), humanCost(s.Usage.Cost, false)))
			} else {
				avail := max(30, innerW-hostW-38)
				repoW := min(24, max(12, avail/2))
				modelW := min(26, max(14, avail-repoW))
				kindW := 8
				line := fmt.Sprintf(" %s%-*s%s %s%-7s%s %-*s %-*s %-*s %8s %8s",
					pal.cyan, hostW, truncateRunes(hostLbl, hostW), pal.reset,
					stColor, strings.ToUpper(s.State), pal.reset, kindW, truncateRunes(s.Kind, kindW),
					repoW, truncateRunes(s.Repo, repoW), modelW, truncateRunes(s.Model, modelW),
					humanTokens(s.Usage.Total()), humanCost(s.Usage.Cost, false))
				rows = append(rows, line)
			}
		} else if compact {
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
	if m.fleetEnabled {
		for _, j := range recentJobs {
			if len(rows) >= maxRows {
				break
			}
			hostLbl := shortFleetHost(firstNonEmpty(j.Host, defHost))
			stColor := pal.dim
			if j.State == "OOM" || j.State == "FAIL" {
				stColor = pal.red
			}
			if compact {
				rows = append(rows, fmt.Sprintf(" %s%-*s%s %s%-3s%s %-5s %s",
					pal.cyan, hostW, truncateRunes(hostLbl, hostW), pal.reset,
					stColor, truncateRunes(j.State, 3), pal.reset, truncateRunes(j.ID, 5),
					truncateRunes(j.Label, max(6, innerW-hostW-18))))
			} else {
				rows = append(rows, fmt.Sprintf(" %s%-*s%s %s%-7s%s %-7s %-12s %4.1fc %5s  %s",
					pal.cyan, hostW, truncateRunes(hostLbl, hostW), pal.reset,
					stColor, truncateRunes(j.State, 7), pal.reset, truncateRunes(j.ID, 7),
					truncateRunes(j.Agent, 12), j.ResCores, humanBytesShort(float64(max(j.MemPeakBytes, j.ResMemBytes))),
					truncateRunes(j.Label, max(10, innerW-hostW-44))))
			}
		}
	}
	if len(rows) == 0 {
		incLocal := !m.fleetEnabled || m.fleetIncludesLocal()
		statusLoading := incLocal && !m.snap.loadedStatus
		liveLoading := incLocal && !m.snap.loadedLive
		fleetLoading := m.fleetEnabled && !m.snap.loadedFleet
		jobsLoading := m.fleetEnabled && !m.snap.loadedJobs
		fleetErr := m.fleetEnabled && m.snap.fleetErr != ""
		localStatusFailed := incLocal && m.snap.loadedStatus && m.snap.status == nil && m.snap.statusErr != ""
		if fleetErr {
			rows = append(rows, " "+pal.red+"Error: "+truncateRunes(m.snap.fleetErr, max(12, innerW-9))+pal.reset)
		} else if m.snap.jobsErr != "" {
			rows = append(rows, " "+pal.red+"Error: "+truncateRunes(m.snap.jobsErr, max(12, innerW-9))+pal.reset)
		} else if statusLoading || liveLoading || fleetLoading || jobsLoading {
			if fleetLoading {
				rows = append(rows, " "+pal.yellow+"Loading fleet leases & live sessions..."+pal.reset)
			} else {
				rows = append(rows, " "+pal.yellow+"Loading leases & live sessions..."+pal.reset)
			}
		} else if localStatusFailed {
			rows = append(rows, " "+pal.red+"Coordinator error: "+truncateRunes(m.snap.statusErr, max(12, innerW-21))+pal.reset)
		} else {
			rows = append(rows, " "+pal.dim+"No active leases or recent sessions."+pal.reset)
		}
	} else if len(rows) < maxRows {
		if m.fleetEnabled && !m.snap.loadedFleet && m.snap.fleetErr == "" {
			rows = append(rows, " "+pal.yellow+"Loading fleet peers..."+pal.reset)
		} else if (!m.fleetEnabled || m.fleetIncludesLocal()) && !m.snap.loadedLive && m.snap.usageErr == "" {
			rows = append(rows, " "+pal.yellow+"Loading live sessions..."+pal.reset)
		}
	}
	return rows
}

type tuiUsageBoxCacheKey struct {
	snapGen         uint64
	title           string
	right           string
	by              string
	fleetEnabled    bool
	loadedFleet     bool
	totalFleetHosts int
	privacy         int
	cursor          int
	scroll          int
	maxVisRows      int
	width           int
	palColor        bool
	pending         bool
	refreshingUsage bool
	usageErr        string
	numRows         int
	totalTokens     int64
	firstRowKey     string
	powerWh         float64
	powerCostText   string
	hasPowerCost    bool
}

type tuiUsageBoxCache struct {
	ok              bool
	key             tuiUsageBoxCacheKey
	lines           []string
	listStartIdx    int
	listCount       int
	usageBannerRows int
	clampedCur      int
	clampedScr      int
}

func (m *tuiModel) ensureTrendChartCache() *tuiDailyTrendCache {
	if m.trendChartCache == nil {
		m.trendChartCache = &tuiDailyTrendCache{}
	}
	return m.trendChartCache
}

// ---------------------------------------------------------------- Usage tab

type tuiUsageDetailSection struct {
	Title string
	By    string
}

func tuiUsageDetailSections(by string) []tuiUsageDetailSection {
	switch by {
	case "provider":
		return []tuiUsageDetailSection{{"By harness", "agent"}, {"By model", "model"}, {"By repo", "repo"}}
	case "agent":
		return []tuiUsageDetailSection{{"By provider", "provider"}, {"By model", "model"}, {"By repo", "repo"}}
	case "model":
		return []tuiUsageDetailSection{{"By provider", "provider"}, {"By harness", "agent"}, {"By repo", "repo"}}
	case "repo":
		return []tuiUsageDetailSection{{"By provider", "provider"}, {"By harness", "agent"}, {"By model", "model"}}
	case "day":
		return []tuiUsageDetailSection{{"By provider", "provider"}, {"By harness", "agent"}, {"By model", "model"}}
	case "host":
		return []tuiUsageDetailSection{{"By provider", "provider"}, {"By harness", "agent"}, {"By model", "model"}}
	default:
		return nil
	}
}

func (m *tuiModel) usageDetailRollups() []UsageRollup {
	if m.localRollup == nil && len(m.peerRollups) == 0 {
		return nil
	}
	rollups := RollupListForHosts(m.localRollup, m.peerRollups, m.fleetPeers, m.fleetEnabled)
	if m.fleetEnabled && strings.TrimSpace(m.hostFilter) != "" {
		var filtered []UsageRollup
		for _, r := range rollups {
			if fleetHostsMatch(r.Host, m.hostFilter) {
				filtered = append(filtered, r)
			}
		}
		rollups = filtered
	}
	return rollups
}

type tuiUsageDetailCacheKey struct {
	otherGen        uint64
	by              string
	key             string
	sinceSecs       float64
	filterAgent     string
	hostFilter      string
	fleetEnabled    bool
	privacy         int
	width           int
	compact         bool
	medium          bool
	palColor        bool
	dayBucket       int64
	localRollup     *UsageRollup
	localRollupAt   int64
	localDailyLen   int
	localLast24Len  int
	peerRollupsLen  int
	fleetPtr        *FleetSnapshot
	fleetRollupsLen int
}

type tuiUsageDetailCache struct {
	ok    bool
	key   tuiUsageDetailCacheKey
	lines []string
}

type tuiUsageDetailAcc struct {
	total    int64
	turns    int64
	cost     float64
	hasCost  bool
	unpriced bool
}

type tuiUsageDetailRow struct {
	key      string
	total    int64
	turns    int64
	cost     *float64
	unpriced bool
}

type tuiUsageDetailSectionResult struct {
	rows  []tuiUsageDetailRow
	total int64
}

// queryRollupDetailSections computes all detail breakdown sections for the
// selected (by, key) in a single pass over rollups instead of scanning all
// rollup rows once per section.
func queryRollupDetailSections(rollups []UsageRollup, sinceSec float64, by, key, agentFilter string, sections []tuiUsageDetailSection, now int64) []tuiUsageDetailSectionResult {
	normBy := strings.ToLower(strings.TrimSpace(by))
	filterAgent := strings.ToLower(strings.TrimSpace(agentFilter))
	if filterAgent == "all" {
		filterAgent = ""
	}
	days := usageWindowDays(sinceSec)
	use24h := days == 0
	todayStr := localDayStart(now, 0).Format("2006-01-02")
	var startDate string
	if !use24h {
		startDate = localDayStart(now, 1-days).Format("2006-01-02")
	}

	secBy := make([]string, len(sections))
	groups := make([]map[string]*tuiUsageDetailAcc, len(sections))
	for s, sec := range sections {
		secBy[s] = strings.ToLower(strings.TrimSpace(sec.By))
		groups[s] = make(map[string]*tuiUsageDetailAcc, 16)
	}
	var totalTokens int64

	addRow := func(hostLabel string, row UsageRollupRow) {
		if filterAgent != "" && !strings.EqualFold(row.Kind, filterAgent) {
			return
		}
		if rollupGroupKey(hostLabel, row, normBy, todayStr) != key {
			return
		}
		tok := row.Total()
		totalTokens += tok
		validCost := row.HasCost && !math.IsNaN(row.Cost) && !math.IsInf(row.Cost, 0)
		unpriced := row.Unpriced || (!row.HasCost && tok > 0)
		for s := range sections {
			dk := rollupGroupKey(hostLabel, row, secBy[s], todayStr)
			g := groups[s][dk]
			if g == nil {
				g = &tuiUsageDetailAcc{}
				groups[s][dk] = g
			}
			g.total += tok
			g.turns += row.Turns
			if validCost {
				g.cost += row.Cost
				g.hasCost = true
			}
			if unpriced {
				g.unpriced = true
			}
		}
	}

	for i := range rollups {
		r := &rollups[i]
		hostLabel := shortFleetHost(r.Host)
		if use24h {
			for j := range r.Last24h {
				addRow(hostLabel, r.Last24h[j])
			}
		} else {
			for j := range r.Daily {
				row := r.Daily[j]
				if row.Day < startDate {
					continue
				}
				addRow(hostLabel, row)
			}
		}
	}

	results := make([]tuiUsageDetailSectionResult, len(sections))
	for s := range sections {
		gm := groups[s]
		rows := make([]tuiUsageDetailRow, 0, len(gm))
		for k, a := range gm {
			var costPtr *float64
			if a.hasCost {
				c := a.cost
				costPtr = &c
			}
			rows = append(rows, tuiUsageDetailRow{
				key:      k,
				total:    a.total,
				turns:    a.turns,
				cost:     costPtr,
				unpriced: a.unpriced,
			})
		}
		if secBy[s] == "day" {
			sort.Slice(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
		} else {
			sort.Slice(rows, func(i, j int) bool {
				if rows[i].total != rows[j].total {
					return rows[i].total > rows[j].total
				}
				return rows[i].key < rows[j].key
			})
		}
		results[s] = tuiUsageDetailSectionResult{
			rows:  rows,
			total: totalTokens,
		}
	}
	return results
}

// usageDetailBreakdownLines explains the selected Usage row by showing how it
// splits across the other grouping dimensions (e.g. selecting a provider shows
// which harnesses and models contributed, and vice versa).
func (m *tuiModel) usageDetailBreakdownLines(by, key string, width int, compact, medium bool, pal tuiPalette) []string {
	if m.privacy > 0 || key == "" {
		return nil
	}
	sections := tuiUsageDetailSections(by)
	if len(sections) == 0 {
		return nil
	}
	if compact && len(sections) > 1 {
		sections = sections[:1]
	} else if medium && len(sections) > 2 {
		sections = sections[:2]
	}
	now := m.snap.now
	if now <= 0 {
		now = time.Now().Unix()
	}
	sinceSecs := m.sinceSecs()
	dayBucket := localDayStart(now, 0).Unix()
	if usageWindowDays(sinceSecs) == 0 {
		dayBucket = now
	}
	ck := tuiUsageDetailCacheKey{
		otherGen:       m.otherGen,
		by:             by,
		key:            key,
		sinceSecs:      sinceSecs,
		filterAgent:    m.filterAgent(),
		hostFilter:     m.hostFilter,
		fleetEnabled:   m.fleetEnabled,
		privacy:        m.privacy,
		width:          width,
		compact:        compact,
		medium:         medium,
		palColor:       pal.color,
		dayBucket:      dayBucket,
		localRollup:    m.localRollup,
		peerRollupsLen: len(m.peerRollups),
		fleetPtr:       m.snap.fleet,
	}
	if m.localRollup != nil {
		ck.localRollupAt = m.localRollup.GeneratedAt
		ck.localDailyLen = len(m.localRollup.Daily)
		ck.localLast24Len = len(m.localRollup.Last24h)
	}
	if m.snap.fleet != nil {
		ck.fleetRollupsLen = len(m.snap.fleet.Rollups)
	}
	if m.usageDetailCache.ok && m.usageDetailCache.key == ck {
		return m.usageDetailCache.lines
	}

	rollups := m.usageDetailRollups()
	if len(rollups) == 0 {
		m.usageDetailCache = tuiUsageDetailCache{ok: true, key: ck, lines: nil}
		return nil
	}
	maxRows := 4
	keyW := 22
	if medium {
		maxRows = 3
		keyW = 16
	}
	if compact {
		maxRows = 2
		keyW = 12
	}
	results := queryRollupDetailSections(rollups, sinceSecs, by, key, ck.filterAgent, sections, now)
	var lines []string
	for s, sec := range sections {
		res := results[s]
		if len(res.rows) == 0 {
			continue
		}
		total := res.total
		if total <= 0 {
			total = 1
		}
		lines = append(lines, fmt.Sprintf(" %s%s%s %s(%d)%s", pal.bold, sec.Title, pal.reset, pal.dim, len(res.rows), pal.reset))
		limit := min(maxRows, len(res.rows))
		for i := 0; i < limit; i++ {
			row := res.rows[i]
			share := 100 * float64(row.total) / float64(total)
			label := row.key
			if label == "" {
				label = "unknown"
			}
			if compact {
				lines = append(lines, fmt.Sprintf("  %s%-*s%s %8s %5.1f%%",
					pal.cyan, keyW, truncateRunes(label, keyW), pal.reset, humanTokens(row.total), share))
				continue
			}
			if medium {
				lines = append(lines, fmt.Sprintf("  %s%-*s%s %8s %5.1f%% %9s %6d turns",
					pal.cyan, keyW, truncateRunes(label, keyW), pal.reset,
					humanTokens(row.total), share, humanCost(row.cost, row.unpriced), row.turns))
				continue
			}
			bar := tuiMeter(share/100, 8, pal, false)
			lines = append(lines, fmt.Sprintf("  %s%-*s%s %8s %5.1f%% %s %9s %6d turns",
				pal.cyan, keyW, truncateRunes(label, keyW), pal.reset,
				humanTokens(row.total), share, bar, humanCost(row.cost, row.unpriced), row.turns))
		}
	}
	if len(lines) > 0 {
		lines = append([]string{""}, lines...)
	}
	m.usageDetailCache = tuiUsageDetailCache{ok: true, key: ck, lines: lines}
	return lines
}

func (m *tuiModel) renderUsageBlocks(width, height int, pal tuiPalette) []tuiVBlock {
	boxInner := width - 2
	innerW := width - 4
	compact := width < 76
	medium := width >= 76 && width < 100
	by := m.usageBy()

	if by == "pr" {
		return m.renderUsageByPRBlocks(width, height, pal)
	}

	rep := m.snap.usage
	fleetScope := ""
	fleetTag := ""
	if m.fleetEnabled {
		fleetScope = " · fleet"
		fleetTag = " (fleet)"
	}
	dayNote := ""
	if width >= 100 {
		dayNote = m.sinceDayNote()
	}
	title := fmt.Sprintf("Usage by %s (%s%s)%s", strings.ToUpper(by), m.sinceLabel(), fleetScope, dayNote)
	if m.fleetEnabled && m.hostFilter != "" {
		hf := m.hostFilter
		if m.privacy > 0 && m.redactedRedactor != nil {
			hf = m.redactedRedactor.host(hf)
		}
		title += " @" + hf
	}
	if fa := m.filterAgent(); fa != "" {
		title += " [" + fa + "]"
	}
	showHosts := m.fleetEnabled && by != "host"
	_, totalFleetHosts := m.fleetHostCount()
	pending := m.usageIsLoading()
	usageErr := m.effectiveUsageErr()
	cacheTag := m.usageCacheStatusTag(compact)
	right := "loading..."
	if !pending {
		if len(rep.Rows) == 0 && usageErr != "" {
			right = "error"
		} else {
			costCompact := humanCostPtrCompact(rep.Totals.Cost, rep.Totals.Unpriced)
			costFull := humanCost(rep.Totals.Cost, rep.Totals.Unpriced)
			if width < 52 {
				if costCompact != "-" {
					right = fmt.Sprintf("%s · tok %s", humanTokens(rep.Totals.Total), costCompact)
				} else {
					right = fmt.Sprintf("%s · -", humanTokens(rep.Totals.Total))
				}
			} else if compact {
				if costFull != "-" {
					right = fmt.Sprintf("%s │ tok %s", humanTokens(rep.Totals.Total), costFull)
				} else {
					right = fmt.Sprintf("%s │ -", humanTokens(rep.Totals.Total))
				}
			} else {
				if costFull != "-" {
					right = fmt.Sprintf("%s tok │ %d turns │ tok %s", humanTokens(rep.Totals.Total), rep.Totals.Turns, costFull)
				} else {
					right = fmt.Sprintf("%s tok │ %d turns │ -", humanTokens(rep.Totals.Total), rep.Totals.Turns)
				}
			}
			if usageErr != "" {
				right = "stale · err │ " + right
			} else if cacheTag != "" {
				right = cacheTag + " │ " + right
			}
		}
	}

	daily := m.snap.allAnalytics.Daily
	selDayIdx := -1
	if !pending && m.trendDayIdx >= 0 && len(daily) > 0 {
		selDayIdx = min(m.trendDayIdx, len(daily)-1)
	}
	showTrend := len(daily) > 0 || pending || usageErr != ""
	showDetail := !pending && m.detailOpen[tuiTabUsage] && len(rep.Rows) > 0
	showBedside := m.showBedside

	// Non-replacing stacked boxes (P0-1): never hide Trend, Details, or Bedside.
	// Size the table's visible page cleanly so short tables shrink to fit their rows
	// and tall tables paginate smoothly without drowning stacked sibling boxes.
	sibH := 0
	if showTrend {
		if compact {
			sibH += 5
		} else {
			sibH += 7
		}
		if selDayIdx >= 0 {
			sibH++
		}
	}
	if showDetail {
		if compact {
			sibH += 7
		} else {
			sibH += 5
		}
	}
	if showBedside {
		sibH += 5
	}
	maxVisRows := max(4, height-sibH-4)
	if !showDetail && !showBedside && len(rep.Rows) > 0 && len(rep.Rows) <= max(10, maxVisRows) {
		maxVisRows = len(rep.Rows)
	}

	var blocks []tuiVBlock
	totalWh, pwrCostText, hasPwrCost := m.recentJobsPowerSummary()
	uCacheKey := tuiUsageBoxCacheKey{
		snapGen:         m.snapGen,
		title:           title,
		right:           right,
		by:              by,
		fleetEnabled:    m.fleetEnabled,
		loadedFleet:     m.snap.loadedFleet,
		totalFleetHosts: totalFleetHosts,
		privacy:         m.privacy,
		cursor:          m.cursor[tuiTabUsage],
		scroll:          m.scroll[tuiTabUsage],
		maxVisRows:      maxVisRows,
		width:           width,
		palColor:        pal.color,
		pending:         pending,
		refreshingUsage: m.refreshingUsage,
		usageErr:        usageErr,
		numRows:         len(rep.Rows),
		totalTokens:     rep.Totals.Total,
		powerWh:         totalWh,
		powerCostText:   pwrCostText,
		hasPowerCost:    hasPwrCost,
	}
	if len(rep.Rows) > 0 {
		uCacheKey.firstRowKey = rep.Rows[0].Key
	}
	if m.usageBoxCache != nil && m.usageBoxCache.ok && m.usageBoxCache.key == uCacheKey {
		m.cursor[tuiTabUsage] = m.usageBoxCache.clampedCur
		m.scroll[tuiTabUsage] = m.usageBoxCache.clampedScr
		blocks = append(blocks, tuiVBlock{
			kind:         "list",
			title:        title,
			tab:          tuiTabUsage,
			lines:        m.usageBoxCache.lines,
			hasList:      m.usageBoxCache.listCount > 0,
			listRowOff:   2 + m.usageBoxCache.usageBannerRows, // border(1) + optional banner + table header(1)
			listStartIdx: m.usageBoxCache.listStartIdx,
			listCount:    m.usageBoxCache.listCount,
			listTotal:    len(rep.Rows),
		})
	} else {
		var body []string
		var listStartIdx, listCount int
		usageBannerRows := 0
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
			if usageErr != "" {
				body = append(body, tuiWrapLine(" "+pal.red+"Error: "+usageErr+pal.reset, boxInner, " ")...)
			} else if m.refreshingUsage || (m.fleetEnabled && !m.snap.loadedFleet) {
				body = append(body, " "+pal.yellow+"Loading token usage..."+pal.reset)
			} else {
				body = append(body, " "+pal.dim+"No token usage found in this window."+pal.reset)
			}
		} else {
			if usageErr != "" {
				body = append(body, " "+pal.red+"Stale data · refresh error: "+truncateRunes(usageErr, max(12, boxInner-30))+pal.reset)
				usageBannerRows = 1
			}
			visRows := max(1, maxVisRows)
			m.clampScroll(tuiTabUsage, len(rep.Rows), visRows)
			start := m.scroll[tuiTabUsage]
			end := min(len(rep.Rows), start+visRows)
			listStartIdx = start
			listCount = end - start
			if end-start < len(rep.Rows) {
				if pr := tuiPageRange(start, end, len(rep.Rows)); pr != "" {
					right = pr + " · " + right
				}
			}
			totTok := max(int64(1), rep.Totals.Total)

			hostHdr := func(w int, label string) string {
				if !showHosts {
					return ""
				}
				return fmt.Sprintf("%-*s ", w, label)
			}
			hostCell := func(hosts []string, w int, colored bool) string {
				if !showHosts {
					return ""
				}
				hStr := formatUsageHostsCell(hosts, totalFleetHosts, w)
				if colored {
					return fmt.Sprintf("%s%-*s%s ", pal.cyan, w, hStr, pal.reset)
				}
				return fmt.Sprintf("%-*s ", w, hStr)
			}
			switch {
			case compact:
				if boxInner >= 48 {
					hostsW, fixed := 0, 27
					if showHosts {
						hostsW = 9
						fixed += hostsW + 1
					}
					keyW := max(8, boxInner-fixed)
					body = append(body, pal.bold+fmt.Sprintf(" %-*s %s%8s %6s %9s", keyW, strings.ToUpper(by), hostHdr(hostsW, "HOSTS"), "TOTAL", "TURNS", "TOK_COST")+pal.reset)
					for i := start; i < end; i++ {
						r := rep.Rows[i]
						line := fmt.Sprintf(" %-*s %s%8s %6d %9s", keyW, truncateRunes(r.Key, keyW), hostCell(r.Hosts, hostsW, true), humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced))
						body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal))
					}
					t := rep.Totals
					body = append(body, fmt.Sprintf(" %s%-*s %s%8s %6d %9s%s", pal.bold, keyW, "TOTAL", hostCell(t.Hosts, hostsW, false), humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced), pal.reset))
				} else {
					hostsW, fixed := 0, 20
					if showHosts {
						hostsW = 7
						fixed += hostsW + 1
					}
					keyW := max(8, boxInner-fixed)
					body = append(body, pal.bold+fmt.Sprintf(" %-*s %s%8s %9s", keyW, strings.ToUpper(by), hostHdr(hostsW, "HOST"), "TOTAL", "TOK_COST")+pal.reset)
					for i := start; i < end; i++ {
						r := rep.Rows[i]
						line := fmt.Sprintf(" %-*s %s%8s %9s", keyW, truncateRunes(r.Key, keyW), hostCell(r.Hosts, hostsW, true), humanTokens(r.Total), humanCost(r.Cost, r.Unpriced))
						body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal))
					}
					t := rep.Totals
					body = append(body, fmt.Sprintf(" %s%-*s %s%8s %9s%s", pal.bold, keyW, "TOTAL", hostCell(t.Hosts, hostsW, false), humanTokens(t.Total), humanCost(t.Cost, t.Unpriced), pal.reset))
				}
			case medium:
				// Medium 6-column layout (76..99 cols) so TOK_COST NEVER clips at 90x26 (P1-1).
				// Fixed numeric cols: lead(1)+1+8(IN+OUT)+1+9(CACHE_R)+1+9(TOTAL)+1+7(TURNS)+1+10(TOK_COST) = 49
				hostsW := 0
				fixed := 49
				if showHosts {
					hostsW = 10
					fixed += hostsW + 1
				}
				keyNeed := 12
				for i := start; i < end; i++ {
					if l := utf8.RuneCountInString(rep.Rows[i].Key); l > keyNeed {
						keyNeed = l
					}
				}
				maxKey := max(10, boxInner-fixed-1)
				keyW := min(max(12, keyNeed), maxKey)
				barW := 0
				if rem := boxInner - (keyW + fixed) - 2; rem >= 8 {
					barW = min(16, rem)
				}
				hdr := fmt.Sprintf(" %-*s %s%8s %9s %9s %7s %10s",
					keyW, strings.ToUpper(by), hostHdr(hostsW, "HOSTS"), "IN+OUT", "CACHE_R", "TOTAL", "TURNS", "TOK_COST")
				if barW > 0 {
					hdr += "  SHARE"
				}
				body = append(body, pal.bold+hdr+pal.reset)
				for i := start; i < end; i++ {
					r := rep.Rows[i]
					line := fmt.Sprintf(" %-*s %s%8s %9s %9s %7d %10s",
						keyW, truncateRunes(r.Key, keyW), hostCell(r.Hosts, hostsW, true),
						humanTokens(r.Input+r.Output), humanTokens(r.CacheRead),
						humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced))
					if barW > 0 {
						line += "  " + tuiMeter(float64(r.Total)/float64(totTok), barW, pal, false)
					}
					body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal))
				}
				t := rep.Totals
				body = append(body, fmt.Sprintf(" %s%-*s %s%8s %9s %9s %7d %10s%s",
					pal.bold, keyW, "TOTAL", hostCell(t.Hosts, hostsW, false),
					humanTokens(t.Input+t.Output), humanTokens(t.CacheRead),
					humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced), pal.reset))
			default:
				// Wide layout (>=100 cols): exact fixed width = keyW + fixed <= boxInner-1.
				hostsW := 0
				fixed := 68
				if showHosts {
					hostsW = 10
					for i := start; i < end; i++ {
						if l := utf8.RuneCountInString(formatUsageHostsCell(rep.Rows[i].Hosts, totalFleetHosts, 14)); l > hostsW {
							hostsW = l
						}
					}
					hostsW = min(hostsW, 14)
					if boxInner < 110 {
						hostsW = min(hostsW, 10)
					}
					fixed += hostsW + 1
				}
				keyNeed := 18
				for i := start; i < end; i++ {
					if l := utf8.RuneCountInString(rep.Rows[i].Key); l > keyNeed {
						keyNeed = l
					}
				}
				maxKey := max(12, boxInner-fixed-1)
				keyW := min(max(20, keyNeed), maxKey)
				barW := 0
				if rem := boxInner - (keyW + fixed) - 2; rem >= 8 {
					barW = min(24, rem)
				}
				hdr := fmt.Sprintf(" %-*s %s%8s %8s %9s %9s %9s %7s %10s",
					keyW, strings.ToUpper(by), hostHdr(hostsW, "HOSTS"), "INPUT", "OUTPUT", "CACHE_R", "CACHE_W", "TOTAL", "TURNS", "TOK_COST")
				if barW > 0 {
					hdr += "  SHARE"
				}
				body = append(body, pal.bold+hdr+pal.reset)
				for i := start; i < end; i++ {
					r := rep.Rows[i]
					line := fmt.Sprintf(" %-*s %s%8s %8s %9s %9s %9s %7d %10s",
						keyW, truncateRunes(r.Key, keyW), hostCell(r.Hosts, hostsW, true),
						humanTokens(r.Input), humanTokens(r.Output),
						humanTokens(r.CacheRead), humanTokens(r.CacheWrite),
						humanTokens(r.Total), r.Turns, humanCost(r.Cost, r.Unpriced))
					if barW > 0 {
						line += "  " + tuiMeter(float64(r.Total)/float64(totTok), barW, pal, false)
					}
					body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal))
				}
				t := rep.Totals
				body = append(body, fmt.Sprintf(" %s%-*s %s%8s %8s %9s %9s %9s %7d %10s%s",
					pal.bold, keyW, "TOTAL", hostCell(t.Hosts, hostsW, false),
					humanTokens(t.Input), humanTokens(t.Output),
					humanTokens(t.CacheRead), humanTokens(t.CacheWrite),
					humanTokens(t.Total), t.Turns, humanCost(t.Cost, t.Unpriced), pal.reset))
			}
			// Keep host electricity/power summary strictly separate from Token TOTAL.
			if totalWh > 0 || hasPwrCost {
				amber := jobViewAmberColor(pal)
				if hasPwrCost && totalWh > 0 {
					body = append(body, fmt.Sprintf(" %sPower: %s (%s)%s", amber, formatEnergyPowerLabel(totalWh), pwrCostText, pal.reset))
				} else if hasPwrCost {
					body = append(body, fmt.Sprintf(" %sPower: %s%s", amber, pwrCostText, pal.reset))
				} else {
					body = append(body, fmt.Sprintf(" %sPower: %s%s", amber, formatEnergyPowerLabel(totalWh), pal.reset))
				}
			}
		}

		usageBox := tuiBox(title, right, body, width, pal)
		if m.usageBoxCache == nil {
			m.usageBoxCache = &tuiUsageBoxCache{}
		}
		m.usageBoxCache.ok = true
		m.usageBoxCache.key = uCacheKey
		m.usageBoxCache.lines = usageBox
		m.usageBoxCache.listStartIdx = listStartIdx
		m.usageBoxCache.listCount = listCount
		m.usageBoxCache.usageBannerRows = usageBannerRows
		m.usageBoxCache.clampedCur = m.cursor[tuiTabUsage]
		m.usageBoxCache.clampedScr = m.scroll[tuiTabUsage]
		blocks = append(blocks, tuiVBlock{
			kind:         "list",
			title:        title,
			tab:          tuiTabUsage,
			lines:        usageBox,
			hasList:      listCount > 0,
			listRowOff:   2 + usageBannerRows, // border(1) + optional banner + table header(1)
			listStartIdx: listStartIdx,
			listCount:    listCount,
			listTotal:    len(rep.Rows),
		})
	}

	if showTrend {
		trendPending := pending && (len(daily) == 0 || m.snap.usageAgent != m.filterAgent() || m.snap.usageFleet != m.fleetEnabled)
		byCost := m.chartByCost && m.snap.allAnalytics.Window30dHasCost
		trendTitle := "30-Day Daily Trend — Token Spend" + fleetTag
		if !byCost {
			trendTitle = "30-Day Daily Trend — Tokens" + fleetTag
		}
		if compact {
			if byCost {
				trendTitle = "30-Day Trend (tok$)" + fleetTag
			} else {
				trendTitle = "30-Day Trend (tok)" + fleetTag
			}
		}
		if trendPending {
			tLines := []string{" " + pal.yellow + "Loading 30-day daily trend..." + pal.reset}
			blocks = append(blocks, tuiVBlock{
				kind:  "trend",
				title: trendTitle,
				tab:   tuiTabUsage,
				lines: tuiBox(trendTitle, "loading...", tLines, width, pal),
			})
		} else if len(daily) == 0 && usageErr != "" {
			tLines := tuiWrapLine(" "+pal.red+"Error: "+usageErr+pal.reset, boxInner, " ")
			blocks = append(blocks, tuiVBlock{
				kind:  "trend",
				title: trendTitle,
				tab:   tuiTabUsage,
				lines: tuiBox(trendTitle, "error", tLines, width, pal),
			})
		} else if len(daily) > 0 {
			chartH := 5
			if compact {
				if height < 18 {
					chartH = 2
				} else {
					chartH = 3
				}
			} else if height < 28 {
				chartH = 4
			}
			mode := "tok spend"
			if !byCost {
				mode = "tokens"
			}
			var chartRight string
			if compact {
				if byCost {
					chartRight = fmt.Sprintf("tok %s (c)", humanCostCompact(m.snap.allAnalytics.Window30dCost))
				} else {
					chartRight = fmt.Sprintf("%s (c)", humanTokens(m.snap.allAnalytics.Window30dTokens))
				}
			} else {
				winCostStr := humanCost(func() *float64 {
					if !m.snap.allAnalytics.Window30dHasCost {
						return nil
					}
					c := m.snap.allAnalytics.Window30dCost
					return &c
				}(), false)
				costPart := winCostStr
				if winCostStr != "-" {
					costPart = "tok " + winCostStr
				}
				chartRight = fmt.Sprintf("%s (c:toggle) │ 30d: %s %s",
					mode, humanTokens(m.snap.allAnalytics.Window30dTokens), costPart)
				if m.snap.storage != nil && m.snap.storage.HumanBytes != "" {
					chartRight += " │ disk " + m.snap.storage.HumanBytes
				} else if m.snap.storageErr != "" {
					chartRight += " │ disk err"
				}
				if cacheTag != "" {
					chartRight = cacheTag + " │ " + chartRight
				} else if usageErr != "" {
					chartRight = "stale · err │ " + chartRight
				}
				if selDayIdx < 0 && innerW >= 90 {
					chartRight = "hover/click or [/] day │ " + chartRight
				}
			}
			chartW := max(24, boxInner)
			if compact {
				chartW = max(20, boxInner)
			}
			hoverCol := -1
			if selDayIdx >= 0 && m.trendHoverCol >= 0 {
				hoverCol = m.trendHoverCol
			}
			chartLines, prefixW, plotW := m.ensureTrendChartCache().Render(daily, byCost, chartW, chartH, selDayIdx, hoverCol, pal)
			plotLineCount := len(chartLines)
			if selDayIdx >= 0 {
				withInspect := make([]string, len(chartLines)+1)
				copy(withInspect, chartLines)
				withInspect[len(chartLines)] = FormatDailyInspectLine(daily[selDayIdx], m.trendPinned, chartW, pal)
				chartLines = withInspect
			}
			trendBox := tuiBox(trendTitle, chartRight, chartLines, width, pal)
			blk := tuiVBlock{
				kind:  "trend",
				title: trendTitle,
				tab:   tuiTabUsage,
				lines: trendBox,
			}
			if plotW > 0 && plotLineCount > 0 {
				blk.hasChart = true
				blk.chartTopOff = 1
				blk.chartBotOff = plotLineCount // 1 + plotLineCount - 1
				blk.chartPlotCol = 2 + prefixW
				blk.chartPlotW = plotW
				blk.chartDayCount = len(daily)
			}
			blocks = append(blocks, blk)
		}
	}

	if showDetail {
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
		rawLines := []string{
			fmt.Sprintf(" %sKey:%s %s  (%s%.1f%% of window%s)", pal.bold, pal.reset, r.Key, pal.dim, share, pal.reset),
			fmt.Sprintf(" In: %s  Out: %s  CacheR: %s  CacheW: %s",
				humanTokens(r.Input), humanTokens(r.Output), humanTokens(r.CacheRead), humanTokens(r.CacheWrite)),
			fmt.Sprintf(" Turns: %d  CacheHit: %.1f%%  Token cost: %s (%s)",
				r.Turns, cacheHit, humanCost(r.Cost, r.Unpriced), perM),
		}
		if m.fleetEnabled && len(r.Hosts) > 0 {
			rawLines = append(rawLines, fmt.Sprintf(" %sHosts:%s %s", pal.bold, pal.reset, strings.Join(r.Hosts, ", ")))
		}
		if r.Unpriced {
			rawLines = append(rawLines, " "+pal.yellow+"Unpriced model: add rates in ~/.config/agent-coord/prices.toml"+pal.reset)
		}
		rawLines = append(rawLines, m.usageDetailBreakdownLines(by, r.Key, width, compact, medium, pal)...)
		dLines := m.wrapDetailLines(rawLines, boxInner, " ")
		blocks = append(blocks, tuiVBlock{
			kind:  "detail",
			title: "Usage Details",
			tab:   tuiTabUsage,
			lines: tuiBox("Usage Details", "Esc: close", dLines, width, pal),
		})
	}

	if showBedside {
		var bLines []string
		bRight := ""
		if m.bedsideIsLoading() {
			bRight = "loading..."
			bLines = append(bLines, " "+pal.yellow+"Loading bedside comparison ("+m.sinceLabel()+")..."+pal.reset)
		} else if m.snap.bedsideErr != "" {
			bRight = "error"
			bLines = append(bLines, tuiWrapLine(" "+pal.red+"Error: "+m.snap.bedsideErr+pal.reset, boxInner, " ")...)
		} else if len(m.snap.bedsideRows) == 0 {
			bLines = append(bLines, " "+pal.dim+"No bedside data found in "+m.sinceLabel()+"."+pal.reset)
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
					pal.bold, "AGENT", "AGENT_COORD", "BEDSIDE", "DELTA%", "AC_TOK$", "BS_TOK$", pal.reset))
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
		blocks = append(blocks, tuiVBlock{
			kind:  "bedside",
			title: "Bedside Parity",
			tab:   tuiTabUsage,
			lines: tuiBox("Bedside Parity ("+m.sinceLabel()+")", bRight, bLines, width, pal),
		})
	}
	return blocks
}

func (m *tuiModel) renderUsageByPRBlocks(width, height int, pal tuiPalette) []tuiVBlock {
	prs := m.snap.linked.PRs
	boxInner := width - 2
	compact := width < 96
	pending := m.linkedIsLoading()
	prErr := m.effectiveLinkedErr()
	showDetail := !pending && m.detailOpen[tuiTabUsage] && len(prs) > 0
	maxVisRows := max(4, height-5)
	if showDetail {
		maxVisRows = max(4, height-10)
	}
	if !showDetail && len(prs) > 0 && len(prs) <= max(10, maxVisRows) {
		maxVisRows = len(prs)
	}

	var body []string
	var listStartIdx, listCount, prBannerRows int
	var rightNote string
	fleetScope := ""
	if m.fleetEnabled {
		fleetScope = " · fleet"
	}
	if pending {
		rightNote = "loading..."
		body = append(body, " "+pal.yellow+"Loading linked PRs ("+m.sinceLabel()+fleetScope+")..."+pal.reset)
	} else if len(prs) == 0 {
		if prErr != "" {
			rightNote = "error"
			body = append(body, tuiWrapLine(" "+pal.red+"Error: "+prErr+pal.reset, boxInner, " ")...)
		} else if m.refreshingUsage || (m.fleetEnabled && !m.snap.loadedFleet) {
			rightNote = "loading..."
			body = append(body, " "+pal.yellow+"Loading linked PRs ("+m.sinceLabel()+fleetScope+")..."+pal.reset)
		} else {
			rightNote = "0 PRs"
			body = append(body, " "+pal.dim+"No linked PRs in "+m.sinceLabel()+"."+pal.reset)
		}
	} else {
		if prErr != "" {
			body = append(body, " "+pal.red+"Stale · error: "+truncateRunes(prErr, max(12, boxInner-17))+pal.reset)
			prBannerRows = 1
		}
		rightNote = fmt.Sprintf("%d PRs", len(prs))
		visRows := max(1, maxVisRows-prBannerRows)
		m.clampScroll(tuiTabUsage, len(prs), visRows)
		start := m.scroll[tuiTabUsage]
		end := min(len(prs), start+visRows)
		listStartIdx = start
		listCount = end - start
		if end-start < len(prs) {
			rightNote = tuiPageRange(start, end, len(prs))
		}
		if m.refreshingUsage {
			rightNote = "refreshing… · " + rightNote
		} else if prErr != "" {
			if m.fleetEnabled && !m.fleetAllOffline() && m.snap.linkedErr == "" && m.snap.fleetErr != "" {
				rightNote = "partial · err · " + rightNote
			} else {
				rightNote = "stale · err · " + rightNote
			}
		}
		if compact {
			prW := max(10, boxInner-20)
			body = append(body, fmt.Sprintf(" %s%-*s %8s %9s%s", pal.bold, prW, "PR", "TOKENS", "TOK_COST", pal.reset))
			for i := start; i < end; i++ {
				p := prs[i]
				line := fmt.Sprintf(" %-*s %8s %9s", prW, truncateRunes(p.Key, prW),
					humanTokens(p.Usage.Total()), humanCost(p.Usage.Cost, false))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal))
			}
		} else {
			titleW := max(10, boxInner-84)
			body = append(body, fmt.Sprintf(" %s%-22s %-10s %4s %4s %9s %9s %5s %6s %5s  %s%s",
				pal.bold, "PR", "STAGE", "SES", "SUB", "TOKENS", "TOK_COST", "JOBS", "CORE_H", "CERTS", "TITLE", pal.reset))
			for i := start; i < end; i++ {
				p := prs[i]
				stage := firstNonEmpty(p.Stage, "-")
				line := fmt.Sprintf(" %-22s %-10s %4d %4d %9s %9s %5d %6.2f %5d  %s",
					truncateRunes(p.Key, 22), truncateRunes(stage, 10),
					p.SessionCount, p.SubagentCount,
					humanTokens(p.Usage.Total()), humanCost(p.Usage.Cost, false),
					p.CoordJobCount, p.CoordCoreSec/3600, p.PRCoordCerts,
					truncateRunes(p.Title, titleW))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabUsage], pal))
			}
		}
	}
	prTitle := "Usage by PR (" + m.sinceLabel() + ")"
	if m.fleetEnabled {
		prTitle = "Usage by PR (" + m.sinceLabel() + " · fleet)"
	}
	var blocks []tuiVBlock
	blocks = append(blocks, tuiVBlock{
		kind:         "list",
		title:        "Usage by PR",
		tab:          tuiTabUsage,
		lines:        tuiBox(prTitle, rightNote, body, width, pal),
		hasList:      listCount > 0,
		listRowOff:   2 + prBannerRows,
		listStartIdx: listStartIdx,
		listCount:    listCount,
		listTotal:    len(prs),
	})
	if showDetail {
		p := prs[min(m.cursor[tuiTabUsage], len(prs)-1)]
		rawLines := []string{
			fmt.Sprintf(" %sPR:%s %s  %sStage:%s %s", pal.bold, pal.reset, p.Key, pal.bold, pal.reset, firstNonEmpty(p.Stage, "-")),
			fmt.Sprintf(" %sTitle:%s %s", pal.bold, pal.reset, firstNonEmpty(p.Title, "-")),
			fmt.Sprintf(" Sessions: %d (+%d sub)  Tokens: %s (tok %s)  Jobs: %d (%.2f core-h)  Certs: %d",
				p.SessionCount, p.SubagentCount, humanTokens(p.Usage.Total()), humanCost(p.Usage.Cost, false),
				p.CoordJobCount, p.CoordCoreSec/3600, p.PRCoordCerts),
		}
		if p.CoordEnergyWh > 0 || p.CoordPowerCost > 0 {
			rawLines = append(rawLines, " Power (linked jobs): "+formatLinkedPowerValue(p.CoordPowerCost, p.CoordCurrency, p.CoordEnergyWh))
		}
		dLines := m.wrapDetailLines(rawLines, boxInner, " ")
		blocks = append(blocks, tuiVBlock{
			kind:  "detail",
			title: "PR Details",
			tab:   tuiTabUsage,
			lines: tuiBox("PR Details", "Esc: close", dLines, width, pal),
		})
	}
	return blocks
}

func formatLinkedPowerValue(cost float64, cur string, wh float64) string {
	if cost > 0 && wh > 0 {
		return fmt.Sprintf("pwr %s (%.2fWh)", formatEnergyCost(cost, cur), wh)
	}
	if cost > 0 {
		return "pwr " + formatEnergyCost(cost, cur)
	}
	return fmt.Sprintf("%.2fWh", wh)
}

func appendProvider30dSummaryLine(dLines []string, pa ProviderAnalyticsSummary, chartByCost, compact bool, boxInner, innerW int, pal tuiPalette, bdr string) []string {
	var costPtr *float64
	if pa.Window30dHasCost {
		c := pa.Window30dCost
		costPtr = &c
	}
	if compact {
		spark := RenderSparkline(pa.Daily, chartByCost && pa.Window30dHasCost, min(14, max(8, boxInner-22)))
		return append(dLines, fmt.Sprintf(" 30d tok: %s (tok %s) %s▕%s%s%s%s▏%s",
			humanTokens(pa.Window30dTokens), humanCostPtrCompact(costPtr, false),
			bdr, pal.reset, pal.cyan, spark, bdr, pal.reset))
	}
	spark := RenderSparkline(pa.Daily, chartByCost && pa.Window30dHasCost, min(30, max(12, innerW-50)))
	framedSpark := bdr + "▕" + pal.reset + pal.cyan + spark + pal.reset + bdr + "▏" + pal.reset
	return append(dLines, fmt.Sprintf(" %s30d Token Spend:%s %s (tok %s)  Today: %s  %s",
		pal.bold, pal.reset, humanTokens(pa.Window30dTokens), humanCost(costPtr, false),
		humanTokens(pa.Today.Tokens), framedSpark))
}

func appendProviderTopProjectsLine(dLines []string, top []ProjectUsageRow, compact bool, pal tuiPalette) []string {
	if len(top) == 0 {
		return dLines
	}
	var pparts []string
	for i, proj := range top {
		if i >= 3 {
			break
		}
		pparts = append(pparts, fmt.Sprintf("%s %.0f%%", proj.Repo, proj.SharePct))
	}
	if compact {
		return append(dLines, " Projects: "+strings.Join(pparts, " │ "))
	}
	return append(dLines, fmt.Sprintf(" %sTop Projects:%s %s", pal.bold, pal.reset, strings.Join(pparts, " │ ")))
}

// ---------------------------------------------------------------- Sessions tab

func (m *tuiModel) renderSessionsBlocks(width, height int, pal tuiPalette) []tuiVBlock {
	sessions := m.snap.linked.Sessions
	boxInner := width - 2
	innerW := width - 4
	compact := width < 84
	medium := width >= 84 && width < 104
	pending := m.linkedIsLoading()
	sessErr := m.effectiveLinkedErr()
	showDetail := !pending && m.detailOpen[tuiTabSessions] && len(sessions) > 0

	maxVisRows := max(4, height-4)
	if showDetail {
		maxVisRows = max(4, height-12)
	}
	if !showDetail && len(sessions) > 0 && len(sessions) <= max(10, maxVisRows) {
		maxVisRows = len(sessions)
	}

	fleetScope := ""
	if m.fleetEnabled {
		fleetScope = " · fleet"
	}
	var body []string
	var listStartIdx, listCount, sessBannerRows int
	var rightNote string
	if pending {
		rightNote = "loading..."
		body = append(body, " "+pal.yellow+"Loading linked sessions ("+m.sinceLabel()+fleetScope+")..."+pal.reset)
	} else if len(sessions) == 0 {
		if sessErr != "" {
			rightNote = "error"
			body = append(body, tuiWrapLine(" "+pal.red+"Error: "+sessErr+pal.reset, boxInner, " ")...)
		} else if m.refreshingUsage || (m.fleetEnabled && !m.snap.loadedFleet) {
			rightNote = "loading..."
			body = append(body, " "+pal.yellow+"Loading linked sessions ("+m.sinceLabel()+fleetScope+")..."+pal.reset)
		} else {
			rightNote = "0 sessions"
			body = append(body, " "+pal.dim+"No linked sessions in "+m.sinceLabel()+"."+pal.reset)
		}
	} else {
		if sessErr != "" {
			body = append(body, " "+pal.red+"Stale · error: "+truncateRunes(sessErr, max(12, boxInner-17))+pal.reset)
			sessBannerRows = 1
		}
		rightNote = fmt.Sprintf("%d sessions", len(sessions))
		visRows := max(1, maxVisRows-sessBannerRows)
		m.clampScroll(tuiTabSessions, len(sessions), visRows)
		start := m.scroll[tuiTabSessions]
		end := min(len(sessions), start+visRows)
		listStartIdx = start
		listCount = end - start
		if end-start < len(sessions) {
			rightNote = tuiPageRange(start, end, len(sessions))
		}
		if m.refreshingUsage {
			rightNote = "refreshing… · " + rightNote
		} else if sessErr != "" {
			if m.fleetEnabled && !m.fleetAllOffline() && m.snap.linkedErr == "" && m.snap.fleetErr != "" {
				rightNote = "partial · err · " + rightNote
			} else {
				rightNote = "stale · err · " + rightNote
			}
		}

		defHost := m.displayLocalHost()
		sessHost := func(s LinkedSession) string {
			if h := shortFleetHost(s.Host); h != "" {
				return h
			}
			return defHost
		}
		sessHostCell := func(s LinkedSession, w int) string {
			if !m.fleetEnabled {
				return ""
			}
			return fmt.Sprintf("%s%-*s%s ", pal.cyan, w, truncateRunes(sessHost(s), w), pal.reset)
		}
		sessHostHdr := func(w int) string {
			if !m.fleetEnabled {
				return ""
			}
			return fmt.Sprintf("%-*s ", w, "HOST")
		}
		switch {
		case compact:
			hostW, fixed := 0, 25
			if m.fleetEnabled {
				hostW = 7
				fixed = 33
			}
			repoW := max(8, boxInner-fixed)
			body = append(body, fmt.Sprintf(" %s%s%-6s %-*s %7s %8s%s", pal.bold, sessHostHdr(hostW), "AGT", repoW, "REPO", "TOTAL", "TOK_COST", pal.reset))
			for i := start; i < end; i++ {
				s := sessions[i]
				// Truncate repo FIRST, then append +N intact so +108 never becomes +1 (P1-2).
				repoStr := tuiFormatRepoWithSubs(s.Repo, s.SubagentCount, repoW)
				line := fmt.Sprintf(" %s%-6s %-*s %7s %8s",
					sessHostCell(s, hostW), truncateRunes(s.Kind, 6), repoW, repoStr,
					humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabSessions], pal))
			}
		case medium:
			// Medium layout (84..103 cols): keeps SUBS, TOTAL, EST_COST, JOBS, CORE_H unclipped.
			// Fixed: 1+kind(7)+1+repoW+1+modelW+1+subs(4)+1+tot(8)+1+cost(9)+1+jobs(6)+1+core(6) = 48+repoW+modelW
			hostW := 0
			fixed := 49
			if m.fleetEnabled {
				hostW = 7
				for i := start; i < end; i++ {
					if l := utf8.RuneCountInString(sessHost(sessions[i])); l > hostW {
						hostW = l
					}
				}
				hostW = min(hostW, 11)
				fixed += hostW + 1
			}
			avail := max(20, boxInner-fixed)
			repoW := max(10, avail/2)
			modelW := max(10, avail-repoW)
			body = append(body, fmt.Sprintf(" %s%s%-7s %-*s %-*s %4s %8s %9s %6s %6s%s",
				pal.bold, sessHostHdr(hostW), "AGENT", repoW, "REPO", modelW, "MODEL", "SUBS", "TOTAL", "TOK_COST", "JOBS", "CORE_H", pal.reset))
			for i := start; i < end; i++ {
				s := sessions[i]
				jobsStr := "-"
				coreStr := "-"
				if s.CoordJobCount > 0 {
					jobsStr = strconv.Itoa(s.CoordJobCount)
					coreStr = fmt.Sprintf("%.2f", s.CoordCoreSec/3600)
					if s.CoordOOMs > 0 {
						jobsStr += fmt.Sprintf("(%do)", s.CoordOOMs)
					}
				}
				line := fmt.Sprintf(" %s%-7s %-*s %-*s %4d %8s %9s %6s %6s",
					sessHostCell(s, hostW), truncateRunes(s.Kind, 7), repoW, truncateRunes(s.Repo, repoW),
					modelW, truncateRunes(s.Model, modelW),
					s.SubagentCount, humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false),
					jobsStr, coreStr)
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabSessions], pal))
			}
		default:
			hostW := 0
			kindW, repoNeed, modelNeed := 8, 18, 20
			for i := start; i < end; i++ {
				s := sessions[i]
				if m.fleetEnabled {
					if l := utf8.RuneCountInString(sessHost(s)); l > hostW {
						hostW = l
					}
				}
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
			showPwrCol := false
			if innerW >= 112 {
				for i := start; i < end; i++ {
					if sessions[i].CoordPowerCost > 0 || sessions[i].CoordEnergyWh > 0 {
						showPwrCol = true
						break
					}
				}
			}
			kindW = min(kindW, 14)
			fixed := 1 + kindW + 1 + 1 + 1 + 4 + 1 + 9 + 1 + 9 + 1 + 6 + 1 + 7 + 2
			if showPwrCol {
				fixed += 9
			}
			if m.fleetEnabled {
				hostW = min(max(8, hostW), 14)
				fixed += hostW + 1
			}
			avail := max(36, innerW-fixed)
			repoW := min(max(14, repoNeed), min(34, max(14, avail/3)))
			modelW := min(max(16, modelNeed), min(28, max(14, (avail-repoW)/2)))
			extraW := max(10, avail-repoW-modelW)

			pwrHdr := ""
			if showPwrCol {
				pwrHdr = fmt.Sprintf(" %8s", "PWR_COST")
			}
			body = append(body, fmt.Sprintf(" %s%s%-*s %-*s %-*s %4s %9s %9s %6s %7s%s  %s%s",
				pal.bold, sessHostHdr(hostW), kindW, "AGENT", repoW, "REPO", modelW, "MODEL", "SUBS", "TOTAL", "TOK_COST", "JOBS", "CORE_H", pwrHdr, "PRS / SESSION", pal.reset))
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
				pwrCol := ""
				if showPwrCol {
					pVal := "-"
					if s.CoordPowerCost > 0 {
						pVal = formatEnergyCost(s.CoordPowerCost, s.CoordCurrency)
					} else if s.CoordEnergyWh > 0 {
						pVal = formatEnergyWhShort(s.CoordEnergyWh)
					}
					pwrCol = " " + padLeftRunes(pVal, 8)
				}
				line := fmt.Sprintf(" %s%-*s %-*s %-*s %4d %9s %9s %6s %7s%s  %s",
					sessHostCell(s, hostW), kindW, truncateRunes(s.Kind, kindW), repoW, truncateRunes(s.Repo, repoW),
					modelW, truncateRunes(s.Model, modelW),
					s.SubagentCount, humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false),
					jobsStr, coreStr, pwrCol, truncateRunes(extra, extraW))
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabSessions], pal))
			}
		}
	}
	title := "Linked Sessions (" + m.sinceLabel() + fleetScope + ")"
	if width < 44 {
		if m.fleetEnabled {
			title = "Sessions (" + m.sinceLabel() + "·fleet)"
		} else {
			title = "Sessions (" + m.sinceLabel() + ")"
		}
	} else if !compact {
		title = "Linked Sessions, Subagents, Jobs & PRs (" + m.sinceLabel() + fleetScope + ")"
	}
	var blocks []tuiVBlock
	blocks = append(blocks, tuiVBlock{
		kind:         "list",
		title:        "Linked Sessions",
		tab:          tuiTabSessions,
		lines:        tuiBox(title, rightNote, body, width, pal),
		hasList:      listCount > 0,
		listRowOff:   2 + sessBannerRows,
		listStartIdx: listStartIdx,
		listCount:    listCount,
		listTotal:    len(sessions),
	})

	if showDetail {
		idx := min(m.cursor[tuiTabSessions], len(sessions)-1)
		s := sessions[idx]
		var dLines []string
		span := ""
		if s.FirstTS > 0 {
			span = fmt.Sprintf("%s -> %s", time.Unix(s.FirstTS, 0).Format("01-02 15:04"), time.Unix(s.LastTS, 0).Format("15:04"))
		}
		sHost := shortFleetHost(firstNonEmpty(s.Host, m.displayLocalHost()))
		if compact {
			hostTag := ""
			if m.fleetEnabled || s.Host != "" {
				hostTag = "@" + sHost + " "
			}
			dLines = append(dLines, fmt.Sprintf(" %s%s %s  br:%s", hostTag, s.Kind, s.Model, firstNonEmpty(s.Branch, "-")))
			dLines = append(dLines, fmt.Sprintf(" Own:%s  Sub(%d):%s  Tot:%s",
				humanTokens(s.OwnUsage.Total()), s.SubagentCount, humanTokens(s.SubagentUsage.Total()), humanTokens(s.TotalUsage.Total())))
			dLines = append(dLines, fmt.Sprintf(" TokCost:%s  Jobs:%d (%.1fh)  %s",
				humanCost(s.TotalUsage.Cost, false), s.CoordJobCount, s.CoordCoreSec/3600, span))
			if s.CoordEnergyWh > 0 || s.CoordPowerCost > 0 {
				dLines = append(dLines, " Power: "+formatLinkedPowerValue(s.CoordPowerCost, s.CoordCurrency, s.CoordEnergyWh))
			}
		} else {
			hostPart := ""
			if m.fleetEnabled || s.Host != "" {
				hostPart = fmt.Sprintf("%sHost:%s %s  ", pal.bold, pal.reset, sHost)
			}
			dLines = append(dLines, fmt.Sprintf(" %s%sSession:%s %s  %sBranch:%s %s  %sSpan:%s %s",
				hostPart, pal.bold, pal.reset, s.Session, pal.bold, pal.reset, firstNonEmpty(s.Branch, "-"), pal.bold, pal.reset, firstNonEmpty(span, "-")))
			dLines = append(dLines, fmt.Sprintf(" %sOwn:%s %s (tok %s)   %sSubagents (%d):%s %s (tok %s)   %sTotal:%s %s (tok %s)",
				pal.bold, pal.reset, humanTokens(s.OwnUsage.Total()), humanCost(s.OwnUsage.Cost, false),
				pal.bold, s.SubagentCount, pal.reset, humanTokens(s.SubagentUsage.Total()), humanCost(s.SubagentUsage.Cost, false),
				pal.bold, pal.reset, humanTokens(s.TotalUsage.Total()), humanCost(s.TotalUsage.Cost, false)))
			if s.CoordEnergyWh > 0 || s.CoordPowerCost > 0 {
				dLines = append(dLines, fmt.Sprintf(" %sPower (linked jobs):%s %s", pal.bold, pal.reset, formatLinkedPowerValue(s.CoordPowerCost, s.CoordCurrency, s.CoordEnergyWh)))
			}
		}
		if len(s.LinkedPRs) > 0 {
			dLines = append(dLines, " "+pal.bold+"PRs:"+pal.reset+" "+strings.Join(s.LinkedPRs, ", "))
		}
		if len(s.Subagents) > 0 {
			dLines = append(dLines, " "+pal.bold+"Subagents:"+pal.reset)
			for i, sub := range s.Subagents {
				if i >= 4 {
					dLines = append(dLines, fmt.Sprintf("   %s... +%d more%s", pal.dim, len(s.Subagents)-4, pal.reset))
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
				if i >= 4 {
					dLines = append(dLines, fmt.Sprintf("   %s... +%d more%s", pal.dim, len(s.CoordJobs)-4, pal.reset))
					break
				}
				pwrSeg := ""
				if j.PowerCostUSD > 0 && j.EnergyWh > 0 {
					pwrSeg = fmt.Sprintf("  pwr %s (%.2fWh)", formatEnergyCost(j.PowerCostUSD, j.Currency), j.EnergyWh)
				} else if j.PowerCostUSD > 0 {
					pwrSeg = "  pwr " + formatEnergyCost(j.PowerCostUSD, j.Currency)
				} else if j.EnergyWh > 0 {
					pwrSeg = fmt.Sprintf("  %.2fWh", j.EnergyWh)
				}
				dLines = append(dLines, fmt.Sprintf("   • %-7s %4.1fc %5s %5.0fs%s  %s",
					j.ID, j.Cores, humanBytesShort(float64(j.Mem)), j.RunSec, pwrSeg, truncateRunes(j.Label, max(10, innerW-36-utf8.RuneCountInString(pwrSeg)))))
			}
		}
		dLines = m.wrapDetailLines(dLines, boxInner, " ")
		drawerRight := s.Kind + " │ " + s.Repo
		if width >= 76 {
			drawerRight += " │ Enter:deep-dive"
		}
		blocks = append(blocks, tuiVBlock{
			kind:  "detail",
			title: "Session Details",
			tab:   tuiTabSessions,
			lines: tuiBox("Session Details", drawerRight, dLines, width, pal),
		})
	}
	return blocks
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

func tuiCountOrgCreditRows(rep *OrgCreditReport) int {
	if rep == nil {
		return 0
	}
	return len(rep.Accounts)
}

func lookupOrgProviderAnalytics(paMap map[string]ProviderAnalyticsSummary, provider string) (ProviderAnalyticsSummary, bool) {
	if len(paMap) == 0 {
		return ProviderAnalyticsSummary{}, false
	}
	if pa, ok := paMap[provider]; ok && pa.Window30dTokens > 0 {
		return pa, true
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openai":
		if pa, ok := paMap["codex"]; ok && pa.Window30dTokens > 0 {
			return pa, true
		}
	case "google":
		if pa, ok := paMap["gemini"]; ok && pa.Window30dTokens > 0 {
			return pa, true
		}
	}
	return ProviderAnalyticsSummary{}, false
}

type tuiQuotaHistTarget struct {
	provider string
	name     string
	account  string
	window   string
	key      string
}

func (m *tuiModel) selectedQuotaHistoryTarget(quotas []AccountQuota) (tuiQuotaHistTarget, bool) {
	idx := m.cursor[tuiTabQuotas]
	if idx < 0 {
		return tuiQuotaHistTarget{}, false
	}
	pos := 0
	for _, q := range quotas {
		if len(q.Windows) == 0 {
			if pos == idx {
				return tuiQuotaHistTarget{}, false
			}
			pos++
			continue
		}
		for _, w := range q.Windows {
			if pos == idx {
				winLbl := quotaHistoryWindowName(w)
				key := fmt.Sprintf("%s|%s|%s|%s|%s|%v",
					strings.ToLower(strings.TrimSpace(q.Provider)),
					strings.ToLower(strings.TrimSpace(q.Name)),
					strings.ToLower(strings.TrimSpace(q.Account)),
					strings.ToLower(strings.TrimSpace(winLbl)),
					m.sinceLabel(),
					m.fleetEnabled)
				return tuiQuotaHistTarget{
					provider: q.Provider,
					name:     q.Name,
					account:  q.Account,
					window:   winLbl,
					key:      key,
				}, true
			}
			pos++
		}
	}
	return tuiQuotaHistTarget{}, false
}

type quotaHistProvWinKey struct {
	provider string
	window   string
}

type quotaHistRowCacheKey struct {
	provider string
	name     string
	account  string
	window   string
	firstIdx int
}

type quotaHistRowCacheVal struct {
	points []QuotaHistoryPoint
	events []QuotaHistoryEvent
}

var tuiQuotaHistoryCache struct {
	mu        sync.Mutex
	loaded    bool
	path      string
	size      int64
	mtimeNano int64
	byProvWin map[quotaHistProvWinKey][]QuotaHistoryPoint
	rowCache  map[quotaHistRowCacheKey]quotaHistRowCacheVal
}

func quotaHistoryLookupLocked(provider, name, account, window string, sinceTS int64) ([]QuotaHistoryPoint, []QuotaHistoryEvent) {
	prov := strings.ToLower(strings.TrimSpace(provider))
	win := strings.ToLower(strings.TrimSpace(window))
	bucket := tuiQuotaHistoryCache.byProvWin[quotaHistProvWinKey{provider: prov, window: win}]
	if len(bucket) == 0 {
		return nil, nil
	}
	firstIdx := 0
	if sinceTS > 0 {
		firstIdx = sort.Search(len(bucket), func(i int) bool { return bucket[i].TS >= sinceTS })
		if firstIdx >= len(bucket) {
			return nil, nil
		}
	}
	rk := quotaHistRowCacheKey{
		provider: prov,
		name:     strings.ToLower(strings.TrimSpace(name)),
		account:  strings.ToLower(strings.TrimSpace(account)),
		window:   win,
		firstIdx: firstIdx,
	}
	if val, ok := tuiQuotaHistoryCache.rowCache[rk]; ok {
		return val.points, val.events
	}
	pts := filterQuotaHistoryForRow(bucket[firstIdx:], provider, name, account, window)
	var evs []QuotaHistoryEvent
	if len(pts) >= 2 {
		evs = DetectQuotaEvents(pts)
	}
	if tuiQuotaHistoryCache.rowCache == nil {
		tuiQuotaHistoryCache.rowCache = make(map[quotaHistRowCacheKey]quotaHistRowCacheVal, 16)
	} else if len(tuiQuotaHistoryCache.rowCache) >= 64 {
		clear(tuiQuotaHistoryCache.rowCache)
	}
	tuiQuotaHistoryCache.rowCache[rk] = quotaHistRowCacheVal{points: pts, events: evs}
	return pts, evs
}

// peekQuotaHistoryForRowCached returns cached points/events for a quota row
// without reading quota-history.jsonl from disk when the file stamp matches.
func peekQuotaHistoryForRowCached(stateDir, provider, name, account, window string, sinceTS int64) ([]QuotaHistoryPoint, []QuotaHistoryEvent, bool) {
	if strings.TrimSpace(provider) == "" || strings.TrimSpace(window) == "" {
		return nil, nil, false
	}
	path := quotaHistoryPath(stateDir)
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, true
		}
		return nil, nil, false
	}
	size, mtime := fi.Size(), fi.ModTime().UnixNano()
	tuiQuotaHistoryCache.mu.Lock()
	defer tuiQuotaHistoryCache.mu.Unlock()
	if !tuiQuotaHistoryCache.loaded ||
		tuiQuotaHistoryCache.path != path ||
		tuiQuotaHistoryCache.size != size ||
		tuiQuotaHistoryCache.mtimeNano != mtime {
		return nil, nil, false
	}
	pts, evs := quotaHistoryLookupLocked(provider, name, account, window, sinceTS)
	return pts, evs, true
}

// loadQuotaHistoryForRowCached loads quota history for a specific row using an
// in-memory index of quota-history.jsonl keyed by (path, size, mtime).
func loadQuotaHistoryForRowCached(stateDir, provider, name, account, window string, sinceTS int64) ([]QuotaHistoryPoint, []QuotaHistoryEvent, error) {
	if strings.TrimSpace(provider) == "" || strings.TrimSpace(window) == "" {
		pts, err := loadQuotaHistoryForRow(stateDir, provider, name, account, window, sinceTS)
		if err != nil {
			return nil, nil, err
		}
		var evs []QuotaHistoryEvent
		if len(pts) >= 2 {
			evs = DetectQuotaEvents(pts)
		}
		return pts, evs, nil
	}
	path := quotaHistoryPath(stateDir)
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	size, mtime := fi.Size(), fi.ModTime().UnixNano()

	tuiQuotaHistoryCache.mu.Lock()
	if tuiQuotaHistoryCache.loaded &&
		tuiQuotaHistoryCache.path == path &&
		tuiQuotaHistoryCache.size == size &&
		tuiQuotaHistoryCache.mtimeNano == mtime {
		pts, evs := quotaHistoryLookupLocked(provider, name, account, window, sinceTS)
		tuiQuotaHistoryCache.mu.Unlock()
		return pts, evs, nil
	}
	tuiQuotaHistoryCache.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	defer f.Close()

	byProvWin := make(map[quotaHistProvWinKey][]QuotaHistoryPoint, 16)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var pt QuotaHistoryPoint
		if json.Unmarshal(raw, &pt) != nil || pt.TS <= 0 || pt.Provider == "" || pt.Window == "" {
			continue
		}
		k := quotaHistProvWinKey{
			provider: strings.ToLower(strings.TrimSpace(pt.Provider)),
			window:   strings.ToLower(strings.TrimSpace(pt.Window)),
		}
		byProvWin[k] = append(byProvWin[k], pt)
	}
	scanErr := sc.Err()
	for _, pts := range byProvWin {
		sort.SliceStable(pts, func(i, j int) bool {
			return pts[i].TS < pts[j].TS
		})
	}
	if scanErr != nil {
		// Return partial points without poisoning the cache on I/O error.
		prov := strings.ToLower(strings.TrimSpace(provider))
		win := strings.ToLower(strings.TrimSpace(window))
		bucket := byProvWin[quotaHistProvWinKey{provider: prov, window: win}]
		firstIdx := 0
		if sinceTS > 0 {
			firstIdx = sort.Search(len(bucket), func(i int) bool { return bucket[i].TS >= sinceTS })
		}
		var pts []QuotaHistoryPoint
		if firstIdx < len(bucket) {
			pts = filterQuotaHistoryForRow(bucket[firstIdx:], provider, name, account, window)
		}
		var evs []QuotaHistoryEvent
		if len(pts) >= 2 {
			evs = DetectQuotaEvents(pts)
		}
		return pts, evs, scanErr
	}

	tuiQuotaHistoryCache.mu.Lock()
	tuiQuotaHistoryCache.loaded = true
	tuiQuotaHistoryCache.path = path
	tuiQuotaHistoryCache.size = size
	tuiQuotaHistoryCache.mtimeNano = mtime
	tuiQuotaHistoryCache.byProvWin = byProvWin
	tuiQuotaHistoryCache.rowCache = make(map[quotaHistRowCacheKey]quotaHistRowCacheVal, 16)
	pts, evs := quotaHistoryLookupLocked(provider, name, account, window, sinceTS)
	tuiQuotaHistoryCache.mu.Unlock()
	return pts, evs, nil
}

func quotaUSDText(w QuotaWindow) string {
	if w.RemainingUSD == nil {
		return ""
	}
	return fmt.Sprintf("$%.2f", *w.RemainingUSD)
}

func quotaUSDColumn(w QuotaWindow, width int, show bool) string {
	if !show {
		return ""
	}
	return fmt.Sprintf(" %-*s", width, quotaUSDText(w))
}

func (m *tuiModel) renderQuotasBlocks(width, height int, pal tuiPalette, origQuotas []AccountQuota, redactor *tuiPrivacyRedactor) []tuiVBlock {
	boxInner := width - 2
	innerW := width - 4
	compact := width < 86

	type qRow struct {
		acct   AccountQuota
		win    QuotaWindow
		hasWin bool
		winLbl string
	}
	var flat []qRow
	showUSD := false
	visibleQuotas := m.visibleQuotas()
	for _, q := range visibleQuotas {
		if len(q.Windows) == 0 {
			flat = append(flat, qRow{acct: q})
			continue
		}
		for _, w := range q.Windows {
			winName := w.Name
			if w.Group != "" {
				winName = w.Group + "/" + w.Name
			}
			if w.RemainingUSD != nil {
				showUSD = true
			}
			flat = append(flat, qRow{acct: q, win: w, hasWin: true, winLbl: winName})
		}
	}

	orgCount := tuiCountOrgCreditRows(m.snap.orgCredits)
	orgLoading := m.orgCreditsIsLoading()
	orgErr := m.effectiveOrgCreditsErr()
	showCredits := orgCount > 0 || orgLoading || orgErr != ""
	totalRows := len(flat) + orgCount
	if totalRows <= 0 {
		m.cursor[tuiTabQuotas] = 0
		m.scroll[tuiTabQuotas] = 0
	} else {
		if m.cursor[tuiTabQuotas] >= totalRows {
			m.cursor[tuiTabQuotas] = totalRows - 1
		}
		if m.cursor[tuiTabQuotas] < 0 {
			m.cursor[tuiTabQuotas] = 0
		}
	}
	inOrgCredits := orgCount > 0 && m.cursor[tuiTabQuotas] >= len(flat) && m.cursor[tuiTabQuotas] < totalRows
	selOrgIdx := -1
	if inOrgCredits {
		selOrgIdx = m.cursor[tuiTabQuotas] - len(flat)
	}
	showQuotaDetail := m.detailOpen[tuiTabQuotas] && len(flat) > 0 && !inOrgCredits
	showOrgDetail := m.detailOpen[tuiTabQuotas] && inOrgCredits

	var body []string
	var listStartIdx, listCount int
	stale := m.quotaIsStale()
	ageStr := tuiFormatAge(m.quotaAgeSec())
	bannerLines := 0
	rightNote := m.quotaRightNote(compact)
	quotaErr := m.effectiveQuotaErr()
	if len(flat) == 0 {
		if m.quotasIsLoading() {
			if m.fleetEnabled && !m.snap.loadedFleet {
				body = append(body, " "+pal.yellow+"Loading fleet quotas..."+pal.reset)
			} else {
				body = append(body, " "+pal.yellow+"Loading live quotas..."+pal.reset)
			}
		} else if quotaErr != "" {
			body = append(body, tuiWrapLine(" "+pal.red+"Error: "+quotaErr+pal.reset, boxInner, " ")...)
		} else if len(m.snap.quotas) > 0 {
			body = append(body, " "+pal.dim+fmt.Sprintf("%d quota accounts hidden (press H to show).", len(m.snap.quotas))+pal.reset)
		} else {
			body = append(body, " "+pal.dim+"No quota data cached yet. Press R to probe live accounts."+pal.reset)
		}
	} else {
		if quotaErr != "" {
			bannerLines++
			body = append(body, " "+pal.red+"Refresh error: "+truncateRunes(quotaErr, max(12, boxInner-18))+pal.reset)
		} else if m.fleetEnabled && !m.snap.loadedFleet {
			bannerLines++
			if compact {
				body = append(body, " "+pal.yellow+"Local cache · loading fleet..."+pal.reset)
			} else {
				body = append(body, " "+pal.yellow+"Showing local quotas · loading fleet peers..."+pal.reset)
			}
		}
		if stale {
			bannerLines++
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
		// Non-replacing stacked layout (P0-1): show all rows for typical quota counts
		// (<= 16) when detail drawer is closed, and size cleanly when detail is open
		// so both the selected row and Quota Details are immediately visible even at 36x20.
		maxVisRows := max(10, height-4-bannerLines)
		if showQuotaDetail {
			maxVisRows = max(4, height-10-bannerLines)
		} else if len(flat) <= 16 {
			maxVisRows = len(flat)
		}
		visRows := max(1, maxVisRows)
		if !inOrgCredits {
			if m.cursor[tuiTabQuotas] < m.scroll[tuiTabQuotas] {
				m.scroll[tuiTabQuotas] = m.cursor[tuiTabQuotas]
			}
			if m.cursor[tuiTabQuotas] >= m.scroll[tuiTabQuotas]+visRows {
				m.scroll[tuiTabQuotas] = m.cursor[tuiTabQuotas] - visRows + 1
			}
		}
		maxQuotaScroll := max(0, len(flat)-visRows)
		if m.scroll[tuiTabQuotas] > maxQuotaScroll {
			m.scroll[tuiTabQuotas] = maxQuotaScroll
		}
		if m.scroll[tuiTabQuotas] < 0 {
			m.scroll[tuiTabQuotas] = 0
		}
		start := m.scroll[tuiTabQuotas]
		end := min(len(flat), start+visRows)
		listStartIdx = start
		listCount = end - start
		if end-start < len(flat) {
			if pr := tuiPageRange(start, end, len(flat)); pr != "" {
				rightNote = pr + " · " + rightNote
			}
		}

		defHost := m.displayLocalHost()
		if compact {
			if m.fleetEnabled {
				hostW := 6
				barW := min(8, max(5, innerW-33))
				winW := max(7, innerW-barW-22)
				body = append(body, fmt.Sprintf(" %s%-*s %-6s %-*s %-*s %5s%s", pal.bold, hostW, "HOST", "PROV", winW, "WINDOW", barW, "REM", "PCT", pal.reset))
				for i := start; i < end; i++ {
					r := flat[i]
					hLbl := quotaHostLabel(r.acct, defHost)
					var line string
					if !r.hasWin {
						budget := max(8, innerW-hostW-10)
						status := truncateRunes(firstNonEmpty(r.acct.Plan, stripQuotaSourceHost(r.acct.Source)), budget)
						if r.acct.Error != "" {
							errTxt := truncateRunes(r.acct.Error, budget)
							if stale {
								status = errTxt
							} else {
								status = pal.red + errTxt + pal.reset
							}
						}
						line = fmt.Sprintf(" %s%-*s%s %-6s %s", pal.cyan, hostW, truncateRunes(hLbl, hostW), pal.reset, truncateRunes(r.acct.Provider, 6), status)
					} else if r.win.Unlimited {
						bar := pal.green + strings.Repeat("█", barW) + pal.reset
						if stale {
							bar = tuiStaleMeter(1.0, barW, pal)
						}
						line = fmt.Sprintf(" %s%-*s%s %-6s %-*s %s unlim", pal.cyan, hostW, truncateRunes(hLbl, hostW), pal.reset,
							truncateRunes(r.acct.Provider, 6), winW, tuiCompactWindow(r.winLbl, winW), bar)
					} else {
						meter := tuiMeter(r.win.Remaining/100.0, barW, pal, true)
						if stale {
							meter = tuiStaleMeter(r.win.Remaining/100.0, barW, pal)
						}
						line = fmt.Sprintf(" %s%-*s%s %-6s %-*s %s %4.0f%%", pal.cyan, hostW, truncateRunes(hLbl, hostW), pal.reset,
							truncateRunes(r.acct.Provider, 6), winW, tuiCompactWindow(r.winLbl, winW), meter, r.win.Remaining)
					}
					if stale {
						line = pal.dim + stripANSI(line) + pal.reset
					}
					body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabQuotas], pal))
				}
			} else {
				barW := min(10, max(5, innerW-28))
				winW := max(8, innerW-barW-16)
				body = append(body, fmt.Sprintf(" %s%-7s %-*s %-*s %5s%s", pal.bold, "PROV", winW, "WINDOW", barW, "REM", "PCT", pal.reset))
				for i := start; i < end; i++ {
					r := flat[i]
					var line string
					if !r.hasWin {
						budget := max(8, innerW-10)
						status := truncateRunes(firstNonEmpty(r.acct.Plan, r.acct.Source), budget)
						if r.acct.Error != "" {
							errTxt := truncateRunes(r.acct.Error, budget)
							if stale {
								status = errTxt
							} else {
								status = pal.red + errTxt + pal.reset
							}
						}
						line = fmt.Sprintf(" %-7s %s", truncateRunes(r.acct.Provider, 7), status)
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
					body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabQuotas], pal))
				}
			}
		} else {
			formatQuotaSrc := func(src string) string {
				if m.fleetEnabled {
					src = stripQuotaSourceHost(src)
				}
				if src == "" {
					if stale {
						return "cached·" + ageStr
					}
					return "-"
				}
				if stale && ageStr != "" {
					return src + "·" + ageStr
				}
				return src
			}
			hostW := 0
			if m.fleetEnabled {
				hostW = 6
			}
			provW, acctW, planW, winNeed, srcW := 8, 7, 4, 18, 6
			for _, r := range flat {
				if m.fleetEnabled {
					if l := utf8.RuneCountInString(quotaHostLabel(r.acct, defHost)); l > hostW {
						hostW = l
					}
				}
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
				if l := utf8.RuneCountInString(formatQuotaSrc(r.acct.Source)); l > srcW {
					srcW = l
				}
			}
			if m.fleetEnabled {
				hostW = min(hostW, 14)
			}
			provW = min(provW, 12)
			acctW = min(acctW, 16)
			planW = min(planW, 14)
			srcW = min(srcW, 20)
			if m.fleetEnabled {
				srcW = min(srcW, 14)
			}

			showPace := innerW >= 104
			if m.fleetEnabled {
				showPace = innerW >= 114
			}
			paceW := 0
			resetW := 12
			usdW := 0
			if showUSD {
				usdW = 9
			}
			if showPace {
				paceW = 22
				resetW = 10
			}
			fixed := 1 + provW + 1 + acctW + 1 + planW + 1 + 1 + 7 + 2 + resetW + 1 + srcW
			if showUSD {
				fixed += usdW + 1
			}
			if m.fleetEnabled {
				fixed += hostW + 1
			}
			if showPace {
				fixed += paceW + 1
			}
			avail := max(22, innerW-fixed)
			barW := min(20, max(10, avail/3))
			winW := min(max(22, winNeed), max(12, avail-barW))
			if barW = min(22, max(10, avail-winW)); barW < 10 {
				barW = 10
				winW = max(12, avail-barW)
			}
			hostHdr := ""
			if m.fleetEnabled {
				hostHdr = fmt.Sprintf("%-*s ", hostW, "HOST")
			}
			usdHdr := ""
			if showUSD {
				usdHdr = fmt.Sprintf(" %-*s", usdW, "LEFT")
			}
			if showPace {
				if spare := avail - winW - barW; spare > 0 {
					paceW = min(30, paceW+spare)
				}
				body = append(body, fmt.Sprintf(" %s%s%-*s %-*s %-*s %-*s %-*s %7s%s  %-*s %-*s %s%s",
					pal.bold, hostHdr, provW, "PROVIDER", acctW, "ACCOUNT", planW, "PLAN", winW, "WINDOW",
					barW, "REMAINING", "PCT", usdHdr, resetW, "RESETS", paceW, "PACE", "SOURCE", pal.reset))
			} else {
				body = append(body, fmt.Sprintf(" %s%s%-*s %-*s %-*s %-*s %-*s %7s%s  %-*s %s%s",
					pal.bold, hostHdr, provW, "PROVIDER", acctW, "ACCOUNT", planW, "PLAN", winW, "WINDOW",
					barW, "REMAINING", "PCT", usdHdr, resetW, "RESETS", "SOURCE", pal.reset))
			}
			for i := start; i < end; i++ {
				r := flat[i]
				plan := firstNonEmpty(r.acct.Plan, "-")
				acctName := firstNonEmpty(r.acct.Name, r.acct.Account)
				// Preserve dimmed real SOURCE (e.g. oauth·6m) instead of overwriting with "stale" (P2-1).
				srcLbl := truncateRunes(formatQuotaSrc(r.acct.Source), srcW)
				hostCol := ""
				if m.fleetEnabled {
					hLbl := quotaHostLabel(r.acct, defHost)
					hostCol = fmt.Sprintf("%s%-*s%s ", pal.cyan, hostW, truncateRunes(hLbl, hostW), pal.reset)
				}
				usdCol := ""
				if showUSD {
					if r.hasWin {
						usdCol = quotaUSDColumn(r.win, usdW, true)
					} else {
						usdCol = fmt.Sprintf(" %-*s", usdW, "")
					}
				}
				var line string
				if !r.hasWin {
					statusBudget := max(16, innerW-provW-acctW-planW-5)
					if m.fleetEnabled {
						statusBudget = max(12, statusBudget-hostW-1)
					}
					status := truncateRunes(srcLbl, statusBudget)
					if r.acct.Error != "" {
						errTxt := truncateRunes(r.acct.Error, statusBudget)
						if stale {
							status = errTxt
						} else {
							status = pal.red + errTxt + pal.reset
						}
					} else if r.acct.Note != "" {
						status = pal.dim + truncateRunes(r.acct.Note, statusBudget) + pal.reset
					}
					line = fmt.Sprintf(" %s%-*s %-*s %-*s %s",
						hostCol,
						provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
						planW, truncateRunes(plan, planW),
						status)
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
						line = fmt.Sprintf(" %s%-*s %-*s %-*s %-*s %s %7s%s  %-*s %s %s",
							hostCol,
							provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
							planW, truncateRunes(plan, planW), winW, truncateRunes(r.winLbl, winW),
							bar, "unlim", usdCol,
							resetW, tuiCountdown(r.win.ResetsAt, m.snap.now), paceCol, pal.dim+srcLbl+pal.reset)
					} else {
						meter := tuiMeter(r.win.Remaining/100.0, barW, pal, true)
						if stale {
							meter = tuiStaleMeter(r.win.Remaining/100.0, barW, pal)
						}
						line = fmt.Sprintf(" %s%-*s %-*s %-*s %-*s %s %6.1f%%%s  %-*s %s %s",
							hostCol,
							provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
							planW, truncateRunes(plan, planW), winW, truncateRunes(r.winLbl, winW),
							meter, r.win.Remaining, usdCol,
							resetW, tuiCountdown(r.win.ResetsAt, m.snap.now), paceCol, pal.dim+srcLbl+pal.reset)
					}
				} else if r.win.Unlimited {
					bar := pal.green + strings.Repeat("█", barW) + pal.reset
					if stale {
						bar = tuiStaleMeter(1.0, barW, pal)
					}
					line = fmt.Sprintf(" %s%-*s %-*s %-*s %-*s %s %7s%s  %-*s %s",
						hostCol,
						provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
						planW, truncateRunes(plan, planW), winW, truncateRunes(r.winLbl, winW),
						bar, "unlim", usdCol,
						resetW, tuiCountdown(r.win.ResetsAt, m.snap.now), pal.dim+srcLbl+pal.reset)
				} else {
					meter := tuiMeter(r.win.Remaining/100.0, barW, pal, true)
					if stale {
						meter = tuiStaleMeter(r.win.Remaining/100.0, barW, pal)
					}
					line = fmt.Sprintf(" %s%-*s %-*s %-*s %-*s %s %6.1f%%%s  %-*s %s",
						hostCol,
						provW, truncateRunes(r.acct.Provider, provW), acctW, truncateRunes(acctName, acctW),
						planW, truncateRunes(plan, planW), winW, truncateRunes(r.winLbl, winW),
						meter, r.win.Remaining, usdCol,
						resetW, tuiCountdown(r.win.ResetsAt, m.snap.now), pal.dim+srcLbl+pal.reset)
				}
				if stale {
					line = pal.dim + stripANSI(line) + pal.reset
				}
				body = append(body, tuiSelectRow(line, i == m.cursor[tuiTabQuotas], pal))
			}
		}
	}

	fleetTag := ""
	if m.fleetEnabled {
		fleetTag = " (fleet)"
	}
	var blocks []tuiVBlock
	blocks = append(blocks, tuiVBlock{
		kind:         "list",
		title:        "AI Account Quotas",
		tab:          tuiTabQuotas,
		lines:        tuiBox("AI Account Quotas"+fleetTag, rightNote, body, width, pal),
		hasList:      listCount > 0,
		listRowOff:   2 + bannerLines, // top border(1) + optional stale banner + table header(1)
		listStartIdx: listStartIdx,
		listCount:    listCount,
		listTotal:    len(flat),
	})

	bdr := pal.border
	if bdr == "" {
		bdr = pal.dim
	}
	if showQuotaDetail {
		r := flat[min(m.cursor[tuiTabQuotas], len(flat)-1)]
		q := r.acct
		var dLines []string
		acctLbl := firstNonEmpty(firstNonEmpty(q.Name, q.Account), "default")
		qHost := quotaHostLabel(q, m.displayLocalHost())
		if compact {
			hostTag := ""
			if m.fleetEnabled || q.Host != "" {
				hostTag = " @" + qHost
			}
			dLines = append(dLines, fmt.Sprintf(" %s (%s)%s  plan:%s  %s", acctLbl, q.Provider, hostTag, firstNonEmpty(q.Plan, "-"), firstNonEmpty(q.Status, "-")))
			if r.hasWin {
				dLines = append(dLines, " "+r.winLbl)
				resetStr := tuiCountdown(r.win.ResetsAt, m.snap.now)
				dLines = append(dLines, fmt.Sprintf(" Rem:%.1f%% Used:%.1f%% (%s)", r.win.Remaining, r.win.Used, resetStr))
				if r.win.Detail != "" {
					dLines = append(dLines, " "+r.win.Detail)
				}
				if r.win.PaceText != "" && r.win.PaceText != "unlimited" {
					dLines = append(dLines, " Pace: "+r.win.PaceText)
				}
			}
			if pa, ok := m.snap.provAnalytics[q.Provider]; ok && pa.Window30dTokens > 0 {
				dLines = appendProvider30dSummaryLine(dLines, pa, m.chartByCost, true, boxInner, innerW, pal, bdr)
			} else if !m.snap.loadedProvAnalytics && m.refreshingUsage {
				dLines = append(dLines, " "+pal.dim+"30d analytics: loading..."+pal.reset)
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
			hostPart := ""
			if m.fleetEnabled || q.Host != "" {
				hostPart = fmt.Sprintf("  %sHost:%s %s", pal.bold, pal.reset, qHost)
			}
			dLines = append(dLines, fmt.Sprintf(" %sAccount:%s %s (%s)%s  %sPlan:%s %s  %sStatus:%s %s  %sSource:%s %s (%s)",
				pal.bold, pal.reset, acctLbl, q.Provider, hostPart,
				pal.bold, pal.reset, firstNonEmpty(q.Plan, "-"),
				pal.bold, pal.reset, firstNonEmpty(q.Status, "-"),
				pal.bold, pal.reset, firstNonEmpty(stripQuotaSourceHost(q.Source), "-"), tuiFormatUnix(q.FetchedAt)))
			if r.hasWin {
				resetStr := "-"
				if r.win.ResetsAt > 0 {
					resetStr = fmt.Sprintf("%s (%s)", tuiCountdown(r.win.ResetsAt, m.snap.now), time.Unix(r.win.ResetsAt, 0).Format("Mon Jan 02 15:04"))
				}
				dLines = append(dLines, fmt.Sprintf(" %sWindow:%s %s  Used: %.1f%%  Rem: %.1f%%  Elapsed: %.0f%%  Resets: %s",
					pal.bold, pal.reset, r.winLbl, r.win.Used, r.win.Remaining, r.win.ElapsedPct, resetStr))
				if r.win.Detail != "" {
					dLines = append(dLines, " "+r.win.Detail)
				}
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
				dLines = appendProvider30dSummaryLine(dLines, pa, m.chartByCost, false, boxInner, innerW, pal, bdr)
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
				dLines = appendProviderTopProjectsLine(dLines, pa.TopProjects, false, pal)
			} else if !m.snap.loadedProvAnalytics && m.refreshingUsage {
				dLines = append(dLines, " "+pal.dim+"30d analytics: loading..."+pal.reset)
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
		dLines = m.wrapDetailLines(dLines, boxInner, " ")

		var chartPrefixW, chartPlotW, chartTopOff, chartBotOff int
		chartTopOff, chartBotOff = -1, -1
		if r.hasWin {
			rawQuotas := m.filterQuotaAccounts(origQuotas)
			if len(origQuotas) == 0 {
				rawQuotas = m.visibleQuotas()
			}
			target, hasTarget := m.selectedQuotaHistoryTarget(rawQuotas)
			if hasTarget {
				manualData := m.quotaHistKey == "" && (m.quotaHistLoading || m.quotaHistErr != "" || m.quotaHistLoaded || len(m.quotaHistPoints) > 0)
				if !manualData && m.quotaHistKey != target.key {
					m.resetQuotaHistScrub()
					m.quotaHistCache = m.quotaHistChartByKey[target.key]
					m.quotaHistKey = target.key
					m.quotaHistPoints = nil
					m.quotaHistEvents = nil
					m.quotaHistErr = ""
					m.quotaHistLoaded = false
					m.quotaHistLoading = false
					if m.quotaHistoryDir != "" {
						nowTS := m.snap.now
						if nowTS <= 0 {
							nowTS = int64(nowFn())
						}
						sinceTS := nowTS - int64(m.sinceSecs())
						if m.interactive {
							if pts, evs, hit := peekQuotaHistoryForRowCached(m.quotaHistoryDir, target.provider, target.name, target.account, target.window, sinceTS); hit {
								m.quotaHistPoints = pts
								m.quotaHistEvents = evs
								m.quotaHistLoaded = true
								if m.fleetEnabled {
									m.quotaHistNeedsFetch = true
								}
							} else {
								m.quotaHistLoading = true
								m.quotaHistNeedsFetch = true
							}
						} else {
							pts, evs, err := loadQuotaHistoryForRowCached(m.quotaHistoryDir, target.provider, target.name, target.account, target.window, sinceTS)
							if err != nil {
								m.quotaHistErr = err.Error()
							} else {
								m.quotaHistPoints = pts
								m.quotaHistEvents = evs
							}
							m.quotaHistLoaded = true
							if m.fleetEnabled {
								m.quotaHistNeedsFetch = true
							}
						}
					}
				}
				histPts := m.quotaHistPoints
				histEvs := m.quotaHistEvents
				if histEvs == nil && len(histPts) >= 2 {
					histEvs = DetectQuotaEvents(histPts)
				}
				plotH := 5
				if compact || height < 34 {
					plotH = 3
				}
				baseLineCount := len(dLines)
				hLines, pfxW, pltW, gTop, gBot := RenderQuotaHistorySection(
					histPts, histEvs, m.sinceLabel(), boxInner, plotH,
					m.quotaHistScrubCol, m.quotaHistPinned, compact,
					m.quotaHistLoading, m.quotaHistErr, pal, redactor, &m.quotaHistCache,
				)
				if m.quotaHistCache != nil && m.quotaHistKey != "" {
					if m.quotaHistChartByKey == nil {
						m.quotaHistChartByKey = make(map[string]*tuiQuotaHistoryChartCache, 8)
					} else if len(m.quotaHistChartByKey) >= 16 {
						clear(m.quotaHistChartByKey)
					}
					m.quotaHistChartByKey[m.quotaHistKey] = m.quotaHistCache
				}
				if len(hLines) > 0 {
					dLines = append(dLines, hLines...)
					if pltW > 0 && gTop >= 0 && gBot >= gTop {
						chartPrefixW = pfxW
						chartPlotW = pltW
						chartTopOff = 1 + baseLineCount + gTop
						chartBotOff = 1 + baseLineCount + gBot
					}
				}
			}
		}

		note := "w: window │ Esc: close │ R: refresh"
		if chartPlotW > 0 {
			note = "w: window │ [/] scrub │ Esc: close │ R: refresh"
		}
		if compact {
			note = "w:win │ Esc:close"
		}
		dBlk := tuiVBlock{
			kind:  "detail",
			title: "Quota Details",
			tab:   tuiTabQuotas,
			lines: tuiBox("Quota Details", note, dLines, width, pal),
		}
		if chartPlotW > 0 && chartTopOff > 0 && chartBotOff >= chartTopOff {
			dBlk.hasChart = true
			dBlk.chartTopOff = chartTopOff
			dBlk.chartBotOff = chartBotOff
			dBlk.chartPlotCol = 2 + chartPrefixW
			dBlk.chartPlotW = chartPlotW
			dBlk.chartDayCount = chartPlotW
		}
		blocks = append(blocks, dBlk)
	}

	// Non-replacing stacked box (P0-1): ALWAYS render Org & Extra Credits when
	// accounts exist, while loading, or when an error/warning occurred — never
	// hide an active loading state or error behind an invisible box!
	if showCredits {
		cTitle := "Org & Extra Credits" + fleetTag
		if width < 52 {
			if m.fleetEnabled {
				if width < 44 {
					cTitle = "Org Credits·F"
				} else {
					cTitle = "Org Credits (flt)"
				}
			} else {
				cTitle = "Org Credits"
			}
		}
		var cLines []string
		cRight := ""
		cHasList := false
		cBannerRows := 0
		if orgCount == 0 {
			if orgLoading {
				cRight = "loading..."
				if m.fleetEnabled && !m.snap.loadedFleet {
					cLines = []string{" " + pal.yellow + "Loading fleet org & extra credits..." + pal.reset}
				} else {
					cLines = []string{" " + pal.yellow + "Loading org & extra credits..." + pal.reset}
				}
			} else if orgErr != "" {
				cRight = "error"
				cLines = tuiWrapLine(" "+pal.red+"Error: "+orgErr+pal.reset, boxInner, " ")
			}
		} else {
			cHasList = true
			if orgErr != "" {
				cLines = append(cLines, " "+pal.red+"Warning: "+truncateRunes(orgErr, max(12, boxInner-12))+pal.reset)
				cBannerRows++
			}
			cLines = append(cLines, BuildOrgCreditsTUILinesWithHost(*m.snap.orgCredits, innerW, pal, m.snap.now, selOrgIdx, m.fleetEnabled, m.displayLocalHost())...)
			if m.snap.orgCredits.TotalUsedUSD > 0 || m.snap.orgCredits.TotalRemUSD > 0 {
				if width < 52 {
					if m.snap.orgCredits.TotalRemUSD > 0 {
						cRight = fmt.Sprintf("%s/%s", humanCostCompact(m.snap.orgCredits.TotalUsedUSD), humanCostCompact(m.snap.orgCredits.TotalRemUSD))
					} else {
						cRight = fmt.Sprintf("%s used", humanCostCompact(m.snap.orgCredits.TotalUsedUSD))
					}
				} else if compact {
					cRight = fmt.Sprintf("credits used %s │ rem %s", humanCostCompact(m.snap.orgCredits.TotalUsedUSD), humanCostCompact(m.snap.orgCredits.TotalRemUSD))
				} else {
					cRight = fmt.Sprintf("credits used $%.2f │ rem $%.2f", m.snap.orgCredits.TotalUsedUSD, m.snap.orgCredits.TotalRemUSD)
				}
			}
			statusPrefix := ""
			if m.fleetEnabled && !m.snap.loadedFleet {
				if compact {
					statusPrefix = "local·fleet…"
				} else {
					statusPrefix = "local · loading fleet..."
				}
			} else if m.refreshingOrgCredits {
				if m.snap.orgCreditsFromCache {
					if compact {
						statusPrefix = "cached…"
					} else {
						statusPrefix = "cached · refreshing..."
					}
				} else {
					statusPrefix = "refreshing..."
				}
			}
			if statusPrefix != "" {
				if cRight != "" {
					cRight = statusPrefix + " │ " + cRight
				} else {
					cRight = statusPrefix
				}
			}
		}
		blocks = append(blocks, tuiVBlock{
			kind:         "credits",
			title:        "Org Credits",
			tab:          tuiTabQuotas,
			lines:        tuiBox(cTitle, cRight, cLines, width, pal),
			hasList:      cHasList,
			listRowOff:   1 + cBannerRows + orgCreditsHeaderRows(innerW),
			listStartIdx: len(flat),
			listCount:    orgCount,
			listTotal:    orgCount,
		})
	}

	if showOrgDetail {
		oc := m.snap.orgCredits.Accounts[selOrgIdx]
		dLines := m.buildOrgCreditDetailLines(oc, innerW, boxInner, compact, pal)
		dLines = m.wrapDetailLines(dLines, boxInner, " ")
		note := "Esc: close │ R: refresh"
		if compact {
			note = "Esc:close"
		}
		blocks = append(blocks, tuiVBlock{
			kind:  "detail",
			title: "Org Credit Details",
			tab:   tuiTabQuotas,
			lines: tuiBox("Org Credit Details", note, dLines, width, pal),
		})
	}
	return blocks
}

func (m *tuiModel) buildOrgCreditDetailLines(oc OrgCreditAccount, innerW, boxInner int, compact bool, pal tuiPalette) []string {
	bdr := pal.border
	if bdr == "" {
		bdr = pal.dim
	}
	stColor := pal.dim
	switch oc.Status {
	case "ok":
		stColor = pal.green
	case "info":
		stColor = pal.cyan
	case "error":
		stColor = pal.red
	}
	acctLbl := firstNonEmpty(oc.Name, oc.Provider)
	srcStr := firstNonEmpty(oc.Source, "-")
	if oc.FetchedAt > 0 {
		age := tuiFormatAge(m.snap.now - oc.FetchedAt)
		if compact {
			srcStr = fmt.Sprintf("%s (%s ago)", srcStr, age)
		} else {
			srcStr = fmt.Sprintf("%s (%s ago · %s)", srcStr, age, tuiFormatUnix(oc.FetchedAt))
		}
	}

	var dLines []string
	ocHost := shortFleetHost(firstNonEmpty(oc.Host, m.displayLocalHost()))
	if compact {
		hostTag := ""
		if m.fleetEnabled || oc.Host != "" {
			hostTag = " @" + ocHost
		}
		dLines = append(dLines, fmt.Sprintf(" %s (%s)%s  %s%s%s  %s",
			acctLbl, oc.Provider, hostTag, stColor, firstNonEmpty(oc.Status, "-"), pal.reset, srcStr))
		var metaParts []string
		if oc.Org != "" && oc.Org != "-" {
			metaParts = append(metaParts, "Org: "+oc.Org)
		}
		if oc.Plan != "" && oc.Plan != "-" {
			metaParts = append(metaParts, "Plan: "+oc.Plan)
		}
		if oc.Account != "" && oc.Account != acctLbl && oc.Account != "-" {
			metaParts = append(metaParts, "ID: "+oc.Account)
		}
		if len(metaParts) > 0 {
			dLines = append(dLines, " "+strings.Join(metaParts, "  "))
		}
	} else {
		hostPart := ""
		if m.fleetEnabled || oc.Host != "" {
			hostPart = fmt.Sprintf("  %sHost:%s %s", pal.bold, pal.reset, ocHost)
		}
		dLines = append(dLines, fmt.Sprintf(" %sAccount:%s %s (%s)%s  %sStatus:%s %s%s%s  %sSource:%s %s",
			pal.bold, pal.reset, acctLbl, oc.Provider, hostPart,
			pal.bold, pal.reset, stColor, firstNonEmpty(oc.Status, "-"), pal.reset,
			pal.bold, pal.reset, srcStr))
		var metaParts []string
		if oc.Org != "" && oc.Org != "-" {
			metaParts = append(metaParts, fmt.Sprintf("%sOrg:%s %s", pal.bold, pal.reset, oc.Org))
		}
		if oc.Plan != "" && oc.Plan != "-" {
			metaParts = append(metaParts, fmt.Sprintf("%sPlan:%s %s", pal.bold, pal.reset, oc.Plan))
		}
		if oc.Account != "" && oc.Account != acctLbl && oc.Account != "-" {
			metaParts = append(metaParts, fmt.Sprintf("%sIdentity:%s %s", pal.bold, pal.reset, oc.Account))
		}
		if len(metaParts) > 0 {
			dLines = append(dLines, " "+strings.Join(metaParts, "  "))
		}
	}

	usedStr := formatOrgUsedCell(oc)
	remStr := formatOrgRemCell(oc)
	limStr := formatOrgLimitCell(oc)
	periodStr := oc.PeriodLabel
	if periodStr == "" && oc.PeriodDays > 0 {
		periodStr = fmt.Sprintf("%dd", oc.PeriodDays)
	}
	if usedStr != "-" || remStr != "-" || limStr != "-" {
		if compact {
			var cParts []string
			if usedStr != "-" {
				cParts = append(cParts, "Used: "+usedStr)
			}
			if remStr != "-" {
				cParts = append(cParts, "Rem: "+remStr)
			}
			if limStr != "-" {
				cParts = append(cParts, "Limit: "+limStr)
			}
			if periodStr != "" {
				cParts = append(cParts, "Period: "+periodStr)
			}
			dLines = append(dLines, " "+strings.Join(cParts, "  "))
		} else {
			line := fmt.Sprintf(" %sCredits Used:%s %s  %sRemaining:%s %s  %sLimit:%s %s",
				pal.bold, pal.reset, usedStr,
				pal.bold, pal.reset, remStr,
				pal.bold, pal.reset, limStr)
			if periodStr != "" {
				line += fmt.Sprintf("  %sPeriod:%s %s", pal.bold, pal.reset, periodStr)
			}
			dLines = append(dLines, line)
		}
	} else if periodStr != "" && !compact {
		dLines = append(dLines, fmt.Sprintf(" %sPeriod:%s %s", pal.bold, pal.reset, periodStr))
	}

	if oc.OverageEnabled || oc.OverageUsedUSD > 0 || oc.OverageLimitUSD > 0 {
		ovState, ovColor := "off", pal.dim
		if oc.OverageEnabled {
			ovState, ovColor = "enabled", pal.green
		}
		ovExtra := ""
		if oc.OverageLimitUSD > 0 {
			ovExtra = fmt.Sprintf(" (%s / %s)", formatOrgUSD(oc.OverageUsedUSD), formatOrgUSD(oc.OverageLimitUSD))
		} else if oc.OverageUsedUSD > 0 {
			ovExtra = fmt.Sprintf(" (%s used)", formatOrgUSD(oc.OverageUsedUSD))
		}
		if compact {
			dLines = append(dLines, fmt.Sprintf(" Extra: %s%s%s%s", ovColor, ovState, pal.reset, ovExtra))
		} else {
			dLines = append(dLines, fmt.Sprintf(" %sOverage / Extra:%s %s%s%s%s", pal.bold, pal.reset, ovColor, ovState, pal.reset, ovExtra))
		}
	}

	if oc.PlanExpiresAt > 0 || oc.CreditExpiresAt > 0 {
		var expParts []string
		if oc.PlanExpiresAt > 0 {
			pe := FormatPlanExpiry(oc.PlanExpiresAt)
			if m.snap.now > 0 {
				if oc.PlanExpiresAt <= m.snap.now {
					pe += " (expired)"
				} else {
					pe += fmt.Sprintf(" (%s)", formatResetIn(oc.PlanExpiresAt, m.snap.now))
				}
			}
			expParts = append(expParts, pe)
		}
		if oc.CreditExpiresAt > 0 && oc.CreditExpiresAt != oc.PlanExpiresAt {
			expParts = append(expParts, "Credits expire: "+formatOrgExpiryWithCountdown(oc.CreditExpiresAt, m.snap.now))
		}
		dLines = append(dLines, " "+strings.Join(expParts, "  "))
	}

	if oc.ResetCreditsAvail > 0 {
		rc := fmt.Sprintf("%d available", oc.ResetCreditsAvail)
		if oc.ResetCreditsExpiry > 0 {
			rc += " (expires " + formatOrgExpiryWithCountdown(oc.ResetCreditsExpiry, m.snap.now) + ")"
		}
		if compact {
			dLines = append(dLines, " Reset credits: "+rc)
		} else {
			dLines = append(dLines, fmt.Sprintf(" %sReset Credits:%s %s", pal.bold, pal.reset, rc))
		}
	}

	if top := formatOrgTopModels(oc.ByModel, 6); top != "" {
		if compact {
			dLines = append(dLines, " Models: "+top)
		} else {
			dLines = append(dLines, fmt.Sprintf(" %sBy Model:%s %s", pal.bold, pal.reset, top))
		}
	}

	if pa, ok := lookupOrgProviderAnalytics(m.snap.provAnalytics, oc.Provider); ok && pa.Window30dTokens > 0 {
		dLines = appendProvider30dSummaryLine(dLines, pa, m.chartByCost, compact, boxInner, innerW, pal, bdr)
		dLines = appendProviderTopProjectsLine(dLines, pa.TopProjects, compact, pal)
	} else if !m.snap.loadedProvAnalytics && m.refreshingUsage {
		dLines = append(dLines, " "+pal.dim+"30d analytics: loading..."+pal.reset)
	}

	if oc.Error != "" {
		dLines = append(dLines, " "+pal.red+"Error: "+oc.Error+pal.reset)
	}
	if oc.Note != "" {
		dLines = append(dLines, " "+pal.dim+"Note: "+oc.Note+pal.reset)
	}
	return dLines
}

// ---------------------------------------------------------------- Leases tab

func (m *tuiModel) renderLeasesBlocks(width, height int, pal tuiPalette) []tuiVBlock {
	boxInner := width - 2
	innerW := width - 4
	compact := width < 80
	medium := width >= 80 && width < 104
	fleetTag := ""
	if m.fleetEnabled {
		fleetTag = " (fleet)"
	}

	var blocks []tuiVBlock
	capTitle := "Host Capacity"
	if m.fleetEnabled {
		capTitle = "Fleet Capacity"
	}
	hostBox := tuiBox(capTitle, m.hostRightNote(compact), m.buildHostSummaryLines(innerW, pal), width, pal)
	blocks = append(blocks, tuiVBlock{
		kind:  "host",
		title: capTitle,
		tab:   tuiTabLeases,
		lines: hostBox,
	})

	leases := m.activeLeases()
	waiting := m.activeQueue()
	locks := m.activeLocks()
	jobsPending := !m.snap.loadedJobs || !m.jobsScopeMatches() || (m.fleetEnabled && !m.snap.loadedFleet)
	statusPending := !m.snap.loadedStatus && (!m.fleetEnabled || m.fleetIncludesLocal())
	recent := m.visibleRecentJobs()
	defHost := m.displayLocalHost()

	type lRow struct {
		state string
		host  string
		m     map[string]any
		job   *TuiJobSummary
	}
	nLeases := len(leases)
	nWaiting := len(waiting)
	totalRows := nLeases + nWaiting + len(recent)
	rowAt := func(i int) lRow {
		if i < nLeases {
			l := leases[i]
			return lRow{state: "HELD", host: shortFleetHost(firstNonEmpty(str(l["host"]), defHost)), m: l}
		}
		i -= nLeases
		if i < nWaiting {
			w := waiting[i]
			return lRow{state: "WAIT", host: shortFleetHost(firstNonEmpty(str(w["host"]), defHost)), m: w}
		}
		j := &recent[i-nWaiting]
		return lRow{state: j.State, host: shortFleetHost(firstNonEmpty(j.Host, defHost)), job: j}
	}

	showDetail := m.detailOpen[tuiTabLeases] && totalRows > 0
	showLocks := len(locks) > 0

	// Size the jobs table generously while leaving clean room for stacked Details & Locks.
	sibH := len(hostBox)
	if showDetail {
		sibH += 6
	}
	if showLocks {
		sibH += min(6, len(locks)+2)
	}
	maxVisRows := max(4, height-sibH-3)
	if !showDetail && !showLocks && totalRows > 0 && totalRows <= max(10, maxVisRows) {
		maxVisRows = totalRows
	}

	var rows []string
	var listStartIdx, listCount int
	jobsBannerRows := 0
	jobsErr := m.effectiveJobsErr()
	var rightNote string
	if totalRows == 0 {
		if (statusPending || jobsPending) && jobsErr == "" {
			rightNote = "loading..."
			if m.fleetEnabled && !m.snap.loadedFleet {
				rows = append(rows, " "+pal.yellow+"Loading fleet leases, queue & recent jobs ("+m.sinceLabel()+")..."+pal.reset)
			} else {
				rows = append(rows, " "+pal.yellow+"Loading leases, queue & recent jobs ("+m.sinceLabel()+")..."+pal.reset)
			}
		} else if jobsErr != "" {
			rightNote = "error"
			rows = append(rows, tuiWrapLine(" "+pal.red+"Error: "+jobsErr+pal.reset, boxInner, " ")...)
		} else {
			rightNote = fmt.Sprintf("0 held · 0 queued · 0 recent (%s)", m.sinceLabel())
			if compact {
				rightNote = "0H 0Q 0R"
			}
			rows = append(rows, " "+pal.dim+"No active leases or recent completed jobs."+pal.reset)
		}
	} else {
		switch {
		case m.fleetEnabled && !m.snap.loadedFleet && jobsErr == "":
			if compact {
				rightNote = fmt.Sprintf("%dH %dQ · fleet…", len(leases), len(waiting))
			} else {
				rightNote = fmt.Sprintf("%d held · %d queued · loading fleet (%s)...", len(leases), len(waiting), m.sinceLabel())
			}
		case jobsPending && jobsErr == "":
			if compact {
				rightNote = fmt.Sprintf("%dH %dQ · loading…", len(leases), len(waiting))
			} else {
				rightNote = fmt.Sprintf("%d held · %d queued · loading recent (%s)...", len(leases), len(waiting), m.sinceLabel())
			}
		case statusPending && jobsErr == "":
			if compact {
				rightNote = fmt.Sprintf("loading… %dR", len(recent))
			} else {
				rightNote = fmt.Sprintf("loading leases... · %d recent (%s)", len(recent), m.sinceLabel())
			}
		default:
			rightNote = fmt.Sprintf("%d held · %d queued · %d recent (%s)", len(leases), len(waiting), len(recent), m.sinceLabel())
			if compact {
				rightNote = fmt.Sprintf("%dH %dQ %dR", len(leases), len(waiting), len(recent))
			}
		}
		if jobsErr != "" {
			rows = append(rows, " "+pal.red+"Partial error: "+truncateRunes(jobsErr, max(12, boxInner-18))+pal.reset)
			jobsBannerRows = 1
		}
		visRows := max(1, maxVisRows)
		m.clampScroll(tuiTabLeases, totalRows, visRows)
		start := m.scroll[tuiTabLeases]
		end := min(totalRows, start+visRows)
		listStartIdx = start
		listCount = end - start
		if end-start < totalRows {
			if pr := tuiPageRange(start, end, totalRows); pr != "" {
				rightNote = pr + " · " + rightNote
			}
		}
		if compact {
			hostW := 0
			if m.fleetEnabled {
				hostW = 6
			}
			lblW := max(8, boxInner-23)
			if m.fleetEnabled {
				lblW = max(6, boxInner-23-hostW-1)
				rows = append(rows, fmt.Sprintf(" %s%-*s %-4s %-6s %4s %5s %s%s", pal.bold, hostW, "HOST", "ST", "ID", "CPU", "MEM", "LABEL", pal.reset))
			} else {
				rows = append(rows, fmt.Sprintf(" %s%-4s %-6s %4s %5s %s%s", pal.bold, "ST", "ID", "CPU", "MEM", "LABEL", pal.reset))
			}
			for i := start; i < end; i++ {
				item := rowAt(i)
				var id, label, memStr string
				var cores float64
				stClr := pal.green
				if item.job != nil {
					id, label, cores = item.job.ID, item.job.Label, item.job.ResCores
					if item.job.MemPeakBytes > 0 {
						memStr = humanBytesShort(float64(item.job.MemPeakBytes))
					} else if item.job.ResMemBytes > 0 {
						memStr = humanBytesShort(float64(item.job.ResMemBytes))
					} else {
						memStr = "-"
					}
					switch item.state {
					case "OOM", "FAIL":
						stClr = pal.red
					default:
						stClr = pal.dim
					}
				} else {
					l := item.m
					id, label, cores = str(l["id"]), str(l["label"]), fv(l["cores"])
					if u := fv(l["mem_used"]); u > 0 {
						memStr = humanBytesShort(u)
					} else {
						memStr = humanBytesShort(fv(l["mem"]))
					}
					if item.state == "WAIT" {
						stClr = pal.yellow
					}
				}
				var line string
				if m.fleetEnabled {
					line = fmt.Sprintf(" %s%-*s%s %s%-4s%s %-6s %3.0fc %5s %s",
						pal.cyan, hostW, truncateRunes(item.host, hostW), pal.reset,
						stClr, truncateRunes(item.state, 4), pal.reset, truncateRunes(id, 6),
						cores, memStr, truncateRunes(label, lblW))
				} else {
					line = fmt.Sprintf(" %s%-4s%s %-6s %3.0fc %5s %s",
						stClr, truncateRunes(item.state, 4), pal.reset, truncateRunes(id, 6),
						cores, memStr, truncateRunes(label, lblW))
				}
				rows = append(rows, tuiSelectRow(line, i == m.cursor[tuiTabLeases], pal))
			}
		} else {
			hostW := 0
			if m.fleetEnabled {
				hostW = 8
				maxHostW := 14
				if medium {
					maxHostW = 10
				}
				for i := start; i < end && hostW < maxHostW; i++ {
					if l := utf8.RuneCountInString(rowAt(i).host); l > hostW {
						hostW = l
					}
				}
				hostW = min(hostW, maxHostW)
			}
			showEnergy := !medium || !m.fleetEnabled
			showPwrCost := showEnergy && !medium
			agentW := 14
			projW := 16
			if m.fleetEnabled && medium {
				agentW = 10
				projW = 12
			}
			hostHdr := ""
			if m.fleetEnabled {
				hostHdr = fmt.Sprintf("%-*s ", hostW, "HOST")
			}
			if showPwrCost {
				rows = append(rows, fmt.Sprintf(" %s%s%-5s %-8s %-*s %6s %7s %7s %7s %8s %-*s %s%s",
					pal.bold, hostHdr, "STATE", "ID", agentW, "AGENT", "CORES", "MEM_PK", "WALL", "ENERGY", "PWR_COST", projW, "REPO / PROJECT", "LABEL", pal.reset))
			} else if showEnergy {
				rows = append(rows, fmt.Sprintf(" %s%s%-5s %-8s %-*s %6s %7s %7s %7s %-*s %s%s",
					pal.bold, hostHdr, "STATE", "ID", agentW, "AGENT", "CORES", "MEM_PK", "WALL", "ENERGY", projW, "REPO / PROJECT", "LABEL", pal.reset))
			} else {
				rows = append(rows, fmt.Sprintf(" %s%s%-5s %-8s %-*s %6s %7s %7s %-*s %s%s",
					pal.bold, hostHdr, "STATE", "ID", agentW, "AGENT", "CORES", "MEM_PK", "WALL", projW, "REPO", "LABEL", pal.reset))
			}
			fixedCols := 1 + 5 + 1 + 8 + 1 + agentW + 1 + 6 + 1 + 7 + 1 + 7 + 1 + projW + 1
			if showEnergy {
				fixedCols += 8
			}
			if showPwrCost {
				fixedCols += 9
			}
			if m.fleetEnabled {
				fixedCols += hostW + 1
			}
			lblW := max(8, innerW-fixedCols)
			for i := start; i < end; i++ {
				item := rowAt(i)
				var id, agent, proj, label, memStr, wallStr, energyStr, pwrCostStr string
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
						memStr = humanBytesShort(float64(j.MemPeakBytes))
					} else if j.ResMemBytes > 0 {
						memStr = humanBytesShort(float64(j.ResMemBytes))
					} else {
						memStr = "-"
					}
					wallStr = formatCompactDuration(int64(j.WallSec))
					if j.EnergyTotalWh > 0 {
						energyStr = fmt.Sprintf("%.2fWh", j.EnergyTotalWh)
					} else {
						energyStr = "-"
					}
					if pc := jobViewPowerCost(*j); pc > 0 {
						pwrCostStr = formatEnergyCost(pc, j.Currency)
					} else {
						pwrCostStr = "-"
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
						memStr = humanBytesShort(u)
					} else {
						memStr = humanBytesShort(fv(l["mem"]))
					}
					if item.state == "WAIT" {
						stClr = pal.yellow
						wallStr = "queued"
					} else if gts := int64(fv(l["granted"])); gts > 0 && m.snap.now > gts {
						wallStr = formatCompactDuration(m.snap.now - gts)
					} else {
						wallStr = "live"
					}
					if wh := fv(l["energy_wh"]); wh > 0 {
						energyStr = fmt.Sprintf("%.2fWh", wh)
					} else {
						energyStr = "-"
					}
					pc := fv(l["power_cost_usd"])
					if pc <= 0 {
						pc = fv(l["cost_usd"])
					}
					if pc > 0 {
						pwrCostStr = formatEnergyCost(pc, str(l["currency"]))
					} else {
						pwrCostStr = "-"
					}
				}
				hostCol := ""
				if m.fleetEnabled {
					hostCol = fmt.Sprintf("%s%-*s%s ", pal.cyan, hostW, truncateRunes(item.host, hostW), pal.reset)
				}
				var line string
				if showPwrCost {
					line = fmt.Sprintf(" %s%s%-5s%s %-8s %-*s %5.1fc %7s %7s %7s %s %-*s %s",
						hostCol,
						stClr, truncateRunes(item.state, 5), pal.reset, truncateRunes(id, 8),
						agentW, truncateRunes(agent, agentW), cores, memStr, wallStr, energyStr, padLeftRunes(pwrCostStr, 8),
						projW, truncateRunes(firstNonEmpty(proj, "-"), projW),
						truncateRunes(label, lblW))
				} else if showEnergy {
					line = fmt.Sprintf(" %s%s%-5s%s %-8s %-*s %5.1fc %7s %7s %7s %-*s %s",
						hostCol,
						stClr, truncateRunes(item.state, 5), pal.reset, truncateRunes(id, 8),
						agentW, truncateRunes(agent, agentW), cores, memStr, wallStr, energyStr,
						projW, truncateRunes(firstNonEmpty(proj, "-"), projW),
						truncateRunes(label, lblW))
				} else {
					line = fmt.Sprintf(" %s%s%-5s%s %-8s %-*s %5.1fc %7s %7s %-*s %s",
						hostCol,
						stClr, truncateRunes(item.state, 5), pal.reset, truncateRunes(id, 8),
						agentW, truncateRunes(agent, agentW), cores, memStr, wallStr,
						projW, truncateRunes(firstNonEmpty(proj, "-"), projW),
						truncateRunes(label, lblW))
				}
				rows = append(rows, tuiSelectRow(line, i == m.cursor[tuiTabLeases], pal))
			}
		}
	}
	jobsTitle := "Active Leases & Recent Jobs" + fleetTag
	if width < 44 {
		jobsTitle = "Jobs" + fleetTag
	} else if compact {
		jobsTitle = "Jobs & Leases" + fleetTag
	}
	blocks = append(blocks, tuiVBlock{
		kind:         "list",
		title:        "Jobs",
		tab:          tuiTabLeases,
		lines:        tuiBox(jobsTitle, rightNote, rows, width, pal),
		hasList:      listCount > 0,
		listRowOff:   2 + jobsBannerRows,
		listStartIdx: listStartIdx,
		listCount:    listCount,
		listTotal:    totalRows,
	})

	if showDetail {
		item := rowAt(min(m.cursor[tuiTabLeases], totalRows-1))
		var dLines []string
		dTitle := "Lease Details"
		hostPart := ""
		if m.fleetEnabled || item.host != "" {
			hostPart = fmt.Sprintf("%sHost:%s %s  ", pal.bold, pal.reset, item.host)
		}
		if item.m != nil {
			l := item.m
			dLines = []string{
				fmt.Sprintf(" %s%sID:%s %s (%s)  %sAgent:%s %s  %sProject:%s %s  %sPID:%s %.0f",
					hostPart,
					pal.bold, pal.reset, str(l["id"]), item.state,
					pal.bold, pal.reset, str(l["agent"]),
					pal.bold, pal.reset, firstNonEmpty(str(l["project"]), "-"),
					pal.bold, pal.reset, fv(l["pid"])),
				fmt.Sprintf(" %sLabel:%s %s", pal.bold, pal.reset, firstNonEmpty(str(l["label"]), "-")),
				fmt.Sprintf(" Cores: %.1f  MemReq: %s  MemUse: %s  MemPeak: %s",
					fv(l["cores"]), humanBytesShort(fv(l["mem"])), humanBytesShort(fv(l["mem_used"])), humanBytesShort(fv(l["mem_peak"]))),
			}
			if reason := str(l["reason"]); reason != "" && item.state == "WAIT" {
				dLines = append(dLines, " "+pal.yellow+"Waiting: "+reason+pal.reset)
			}
			lWh, lW := fv(l["energy_wh"]), fv(l["watts"])
			lPC := fv(l["power_cost_usd"])
			if lPC <= 0 {
				lPC = fv(l["cost_usd"])
			}
			if lWh > 0 || lW > 0 || lPC > 0 {
				var pParts []string
				if lWh > 0 {
					pParts = append(pParts, fmt.Sprintf("Energy: %.2fWh", lWh))
				}
				if lW > 0 {
					pParts = append(pParts, fmt.Sprintf("Power: %.1fW", lW))
				}
				if lPC > 0 {
					pParts = append(pParts, "Power cost: "+formatEnergyCost(lPC, str(l["currency"])))
				}
				dLines = append(dLines, " "+strings.Join(pParts, "  "))
			}
		} else if item.job != nil {
			j := item.job
			dTitle = "Job Details"
			dLines = []string{
				fmt.Sprintf(" %s%sID:%s %s (%s)  %sAgent:%s %s  %sRepo:%s %s",
					hostPart,
					pal.bold, pal.reset, j.ID, j.State,
					pal.bold, pal.reset, firstNonEmpty(j.Agent, "-"),
					pal.bold, pal.reset, firstNonEmpty(j.Repo, "-")),
				fmt.Sprintf(" %sLabel:%s %s", pal.bold, pal.reset, firstNonEmpty(j.Label, "-")),
				fmt.Sprintf(" Wall: %s  Cores: avg %.2f max %.2f (res %.1f)  MemPeak: %s (res %s)",
					formatCompactDuration(int64(j.WallSec)), j.CoresAvg, j.CoresMax, j.ResCores,
					humanBytesShort(float64(j.MemPeakBytes)), humanBytesShort(float64(j.ResMemBytes))),
			}
			jPC := jobViewPowerCost(*j)
			if j.EnergyTotalWh > 0 || j.WattsAvg > 0 || jPC > 0 {
				var pParts []string
				if j.EnergyTotalWh > 0 {
					pParts = append(pParts, fmt.Sprintf("Energy: %.2fWh", j.EnergyTotalWh))
				}
				if j.WattsAvg > 0 {
					pParts = append(pParts, fmt.Sprintf("AvgPower: %.1fW", j.WattsAvg))
				}
				if jPC > 0 {
					pParts = append(pParts, "Power cost: "+formatEnergyCost(jPC, j.Currency))
				}
				dLines = append(dLines, " "+strings.Join(pParts, "  "))
			}
		}
		if len(dLines) > 0 {
			dLines = m.wrapDetailLines(dLines, boxInner, " ")
			blocks = append(blocks, tuiVBlock{
				kind:  "detail",
				title: dTitle,
				tab:   tuiTabLeases,
				lines: tuiBox(dTitle, "Esc: close", dLines, width, pal),
			})
		}
	}

	// Non-replacing stacked box (P0-1): ALWAYS stack Named Locks when held!
	if showLocks {
		var lkLines []string
		lkHostW := 0
		if m.fleetEnabled {
			lkHostW = 8
			for _, lk := range locks {
				if l := utf8.RuneCountInString(shortFleetHost(firstNonEmpty(str(lk["host"]), defHost))); l > lkHostW {
					lkHostW = l
				}
			}
			lkHostW = min(lkHostW, 14)
			if !compact {
				lkLines = append(lkLines, fmt.Sprintf(" %s%-*s %-14s %-19s %s%s",
					pal.bold, lkHostW, "HOST", "LOCK", "HOLDER", "REASON", pal.reset))
			}
		}
		for _, lk := range locks {
			hLbl := shortFleetHost(firstNonEmpty(str(lk["host"]), defHost))
			if compact {
				if m.fleetEnabled {
					lkLines = append(lkLines, fmt.Sprintf(" %s%-6s%s %s%s%s holder=%s %s",
						pal.cyan, truncateRunes(hLbl, 6), pal.reset,
						pal.yellow, str(lk["name"]), pal.reset, str(lk["agent"]), str(lk["reason"])))
				} else {
					lkLines = append(lkLines, fmt.Sprintf(" %s%s%s holder=%s %s",
						pal.yellow, str(lk["name"]), pal.reset, str(lk["agent"]), str(lk["reason"])))
				}
			} else if m.fleetEnabled {
				lkLines = append(lkLines, fmt.Sprintf(" %s%-*s%s %-14s holder=%-12s %s",
					pal.cyan, lkHostW, truncateRunes(hLbl, lkHostW), pal.reset,
					truncateRunes(str(lk["name"]), 14), truncateRunes(str(lk["agent"]), 12),
					truncateRunes(str(lk["reason"]), max(8, innerW-lkHostW-37))))
			} else {
				lkLines = append(lkLines, fmt.Sprintf(" %-14s holder=%-12s %s",
					truncateRunes(str(lk["name"]), 14), truncateRunes(str(lk["agent"]), 12),
					truncateRunes(str(lk["reason"]), max(8, innerW-36))))
			}
		}
		lkLines = m.wrapDetailLines(lkLines, boxInner, " ")
		blocks = append(blocks, tuiVBlock{
			kind:  "locks",
			title: "Named Locks",
			tab:   tuiTabLeases,
			lines: tuiBox("Named Locks"+fleetTag, fmt.Sprintf("%d held", len(locks)), lkLines, width, pal),
		})
	}
	blocks = append(blocks, m.renderCoordExtrasBlocks(width, pal)...)
	return blocks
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
	tr := newUsageTracker(UsageOptions{AllowNetPriceRefresh: true})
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
			return fail("agent-top: %v", err)
		}
		m.snap.status, m.snap.statusErr = tuiFetchStatus()
		m.snap.loadedStatus = true
		m.snap.agents, m.snap.agentsErr = tuiFetchAgentsFn()
		m.snap.loadedAgents = true
		localMsgs, localInboxErr, localAlerts, localAlertsErr := tuiFetchInboxFn(m.sinceSecs(), m.snap.status, now)
		m.localInbox = localMsgs
		m.localLoadedInbox = true
		m.localInboxErr = localInboxErr
		m.localAlerts = localAlerts
		m.localLoadedAlerts = true
		m.localAlertsErr = localAlertsErr
		m.localQuotas, m.localQuotaAt = tuiFetchCachedQuotas(cfg, now)
		m.localLoadedQuotas = true
		m.snap.providerStatus = LoadProviderStatusCache("")
		m.localOrgCredits = CachedOrgCreditsSummary("")
		m.localLoadedOrgCredits = true
		if a.Refresh {
			if len(m.localQuotas) == 0 {
				m.localQuotas, m.localQuotaAt = tuiFetchLiveQuotas(cfg, tr, true, now)
			}
			if len(m.snap.providerStatus.Statuses) == 0 {
				m.snap.providerStatus = CollectProviderStatus("", nil, true, now)
			}
			if m.localOrgCredits == nil || len(m.localOrgCredits.Accounts) == 0 {
				cr := CollectOrgCredits(OrgCreditOptions{
					ConfigPath: orgCreditConfigPath(),
					Refresh:    true,
				}, now)
				m.localOrgCredits = &cr
			}
		}
		// Load initial usage before replaying keys so Enter drill-downs see rows.
		loadUsage := func(scan bool) {
			rep, linked, bds, brows, berr := tuiFetchUsageData(tr, m.sinceSecs(), m.usageBy(), m.filterAgent(), m.jobsDir, m.bedsideDir, m.prCoordDirs, m.showBedside, scan, now)
			m.snap.usage, m.snap.bedsideDS, m.snap.bedsideRows, m.snap.bedsideErr = rep, bds, brows, berr
			if m.showBedside {
				m.snap.loadedBedside = true
				m.snap.bedsideSince = m.sinceLabel()
				m.snap.bedsideAgent = m.filterAgent()
			}
			m.snap.usageBy = m.usageBy()
			m.snap.usageAgent = m.filterAgent()
			m.snap.usageSince = m.sinceLabel()
			m.snap.usageFleet = m.fleetEnabled
			m.localLinked = linked
			m.localLoadedLinked = true
			m.localLinkedSince = m.sinceLabel()
			m.localLinkedAgent = m.filterAgent()
			recJobs, recPower := LoadRecentJobsForTUIWithTotals(m.sinceSecs(), 50, m.bedsideDir, now)
			m.localRecentJobs = recJobs
			m.localJobsPower = &recPower
			m.localLoadedJobs = true
			m.localJobsSince = m.sinceLabel()
			m.projectSources()
			m.bumpLinkedGen()
		}
		loadUsage(true)
		localRL := tr.Rollup(LocalHostLabel(), now)
		m.localRollup = &localRL
		m.localLive = tr.LiveSessions(now, "")
		m.localLoadedLive = true
		m.snap.loadedLive = true
		m.snap.loadedProvAnalytics = true
		m.projectErrors()
		m.snap.allAnalytics, m.snap.provAnalytics = tuiBuildAllAndProviderAnalytics(tr, m.filterAgent(), m.snap.quotas, now)
		applyDumpFleet := func(reqSync bool) {
			if !m.fleetEnabled || !m.hasRemoteFleet() || m.fleetCache == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), fleetWaitTimeout)
			fs := m.fleetCache.Get(ctx, cfg, FleetOptions{
				ExplicitHosts:     m.hostsSpec,
				SinceSec:          m.sinceSecs(),
				By:                m.usageBy(),
				AgentFilter:       m.filterAgent(),
				LocalTracker:      tr,
				RequireWindowSync: reqSync,
				Now:               now,
			})
			cancel()
			m.snap.fleet = &fs
			m.snap.loadedFleet = true
			m.peerRollups = m.fleetCache.Rollups()
			m.snap.usage, m.snap.allAnalytics = tuiApplyFleetSnapshot(m.snap.usage, m.snap.allAnalytics, fs, now)
			m.projectSources()
			m.bumpLinkedGen()
			m.projectErrors()
		}
		applyDumpFleet(true)
		m.snap.loadedUsage = true
		m.snap.usageFromCache = false
		m.layout.lastWidth = w
		m.layout.lastHeight = h
		needRequery := false
		for _, ev := range tuiDecodeKeys(a.Keys) {
			req, _, _ := m.handleKey(ev)
			if req {
				if handled, _ := m.tryInstantUsageRequery(now); !handled {
					needRequery = true
				}
			}
		}
		if needRequery {
			loadUsage(false)
			m.snap.allAnalytics = tr.BuildProviderAnalytics(m.filterAgent(), 0, 0, now)
			applyDumpFleet(true)
		}
		if m.inboxNeedsRefresh {
			m.inboxNeedsRefresh = false
			msgs, ierr, als, aerr := tuiFetchInboxFn(m.sinceSecs(), m.snap.status, now)
			m.applyInboxMsg(tuiInboxMsg{messages: msgs, inboxErr: ierr, alerts: als, alertsErr: aerr, now: now})
		}
		if m.statusNeedsRefresh {
			m.statusNeedsRefresh = false
			m.snap.status, m.snap.statusErr = tuiFetchStatus()
			m.snap.loadedStatus = true
			m.snap.agents, m.snap.agentsErr = tuiFetchAgentsFn()
			m.snap.loadedAgents = true
			m.bumpStatusGen()
		}
		if m.coordPeaksNeedsFetch {
			m.coordPeaksNeedsFetch = false
			m.snap.peaks, m.snap.peaksErr = tuiFetchPeaksFn()
			m.snap.loadedPeaks = true
		}
		if m.coordReportNeedsFetch {
			m.coordReportNeedsFetch = false
			days := max(1, int(m.sinceSecs()+86399)/86400)
			by := tuiReportByChoices[m.coordPeaks.byIdx]
			m.snap.reportGroups, m.snap.reportErr = tuiFetchReportFn(days, by)
			m.snap.reportBy = by
			m.snap.loadedReport = true
		}
		if m.coordWhy.open && m.coordWhyNeedsFetch {
			m.coordWhyNeedsFetch = false
			res, werr := tuiCoordWhyFn(m.coordWhy.host, m.coordWhy.leaseID)
			m.coordWhy.loading = false
			m.coordWhy.result = res
			if werr != nil {
				m.coordWhy.errMsg = werr.Error()
			}
		}
		if m.coordCheck.open && m.coordCheckNeedsFetch {
			m.coordCheckNeedsFetch = false
			cores, cerr := strconv.ParseFloat(strings.TrimSpace(m.coordCheck.cores), 64)
			mem, merr := parseCoordMemInput(m.coordCheck.mem)
			if cerr != nil || cores <= 0 {
				m.coordCheck.loading = false
				m.coordCheck.errMsg = "invalid --cores (e.g. 2 or 1.5)"
			} else if merr != nil || mem <= 0 {
				m.coordCheck.loading = false
				m.coordCheck.errMsg = "invalid --mem (e.g. 4G or 512M)"
			} else {
				var locks []string
				for _, tok := range strings.Split(m.coordCheck.locks, ",") {
					if t := strings.TrimSpace(tok); t != "" {
						locks = append(locks, t)
					}
				}
				res, kerr := tuiCoordCheckFn(m.coordCheck.host, cores, mem, strings.TrimSpace(m.coordCheck.label), locks, m.coordCheck.exclusive)
				m.coordCheck.loading = false
				m.coordCheck.result = res
				if kerr != nil {
					m.coordCheck.errMsg = kerr.Error()
				}
			}
		}
		if m.sessionViewOpen && m.sessionViewNeedsFetch {
			timeout := 4 * time.Second
			isRemote := m.sessionViewSession.Host != "" && !isLocalFleetTarget(m.sessionViewSession.Host)
			if isRemote {
				timeout = remoteBedsideFetchTimeout
			}
			hostCores, hostMem := m.hostCapacityFor(m.sessionViewSession.Host)
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			s := BuildSessionTimeSeriesWithPeers(ctx, tr, m.sessionViewSession, w, hostCores, hostMem, m.fleetPeers)
			cancel()
			if !isRemote {
				if price, cur, ok := bedsidePricingFromStatus(m.snap.status); ok {
					ApplyBedsidePricingToSessionSeries(&s, price, cur)
				}
			}
			m.sessionViewSeries = &s
			m.sessionViewNeedsFetch = false
		}
		if m.jobViewOpen && m.jobViewNeedsFetch {
			timeout := 4 * time.Second
			if m.jobViewJob.Host != "" && !isLocalFleetTarget(m.jobViewJob.Host) {
				timeout = remoteBedsideFetchTimeout
			}
			hostCores, _ := m.hostCapacityFor(m.jobViewJob.Host)
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			s := FetchJobTimeSeriesWithPeers(ctx, m.jobViewJob, w, hostCores, m.fleetPeers)
			cancel()
			m.jobViewSeries = &s
			m.jobViewNeedsFetch = false
		}
		useColor := dumpANSI && !a.NoColor
		fmt.Fprintln(stdout, m.renderFrame(w, h, useColor))
		return nil
	}

	if !tuiIsTTY(os.Stdin) || !tuiIsTTY(os.Stdout) {
		return fail("agent-top: requires an interactive terminal (use --dump WxH for non-interactive snapshots)")
	}

	restore, err := tuiEnterRaw(os.Stdin)
	if err != nil {
		return fail("agent-top: raw terminal mode failed: %v", err)
	}

	enterSeq := "\x1b[?1049h\x1b[?25l"
	leaveSeq := "\x1b[?25h\x1b[?1049l"
	if m.mouseEnabled {
		// 1000: click/wheel, 1003: any-event hover motion (for 30-day trend chart), 1006: SGR encoding.
		enterSeq += "\x1b[?1000h\x1b[?1003h\x1b[?1006h"
		leaveSeq = "\x1b[?1006l\x1b[?1003l\x1b[?1000l" + leaveSeq
	}
	term := openTuiTerminal(os.Stdout, enterSeq, leaveSeq, restore)
	defer term.close()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, os.Interrupt)
	defer signal.Stop(sigCh)

	resizeCh, stopResize := tuiWatchResize()
	defer stopResize()

	tuiCtx, tuiCancel := context.WithCancel(context.Background())
	defer tuiCancel()

	rawCh := make(chan []byte, 64)
	go func() {
		defer restoreTerminalOnPanic()
		defer close(rawCh)
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				select {
				case rawCh <- chunk:
				case <-tuiCtx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	keyCh := make(chan tuiKeyEvent, 1024)
	go func() {
		defer restoreTerminalOnPanic()
		defer close(keyCh)
		var pending []byte
		var flushTimer *time.Timer
		var flushC <-chan time.Time
		stopTimer := func() {
			if flushTimer != nil {
				if !flushTimer.Stop() {
					select {
					case <-flushTimer.C:
					default:
					}
				}
				flushTimer = nil
				flushC = nil
			}
		}
		armTimer := func() {
			stopTimer()
			flushTimer = time.NewTimer(tuiEscFlushDelay)
			flushC = flushTimer.C
		}
		defer stopTimer()
		for {
			select {
			case <-tuiCtx.Done():
				return
			case chunk, ok := <-rawCh:
				if !ok {
					stopTimer()
					if len(pending) > 0 {
						evs, _ := tuiDecodeKeysStream(pending, true)
						for _, ev := range evs {
							if !tuiSendOrCancel(tuiCtx, keyCh, ev) {
								return
							}
						}
					}
					return
				}
				pending = append(pending, chunk...)
				evs, rest := tuiDecodeKeysStream(pending, false)
				pending = rest
				for _, ev := range evs {
					if !tuiSendOrCancel(tuiCtx, keyCh, ev) {
						return
					}
				}
				if tuiShouldArmEscFlushTimer(pending) {
					armTimer()
				} else {
					stopTimer()
				}
			case <-flushC:
				flushTimer = nil
				flushC = nil
				if len(pending) > 0 {
					evs, _ := tuiDecodeKeysStream(pending, true)
					pending = nil
					for _, ev := range evs {
						if !tuiSendOrCancel(tuiCtx, keyCh, ev) {
							return
						}
					}
				}
			}
		}
	}()

	type jobSeriesMsg struct {
		jobID  string
		host   string
		series TuiJobSeries
	}
	type sessionSeriesMsg struct {
		sessionID string
		host      string
		series    TuiSessionSeries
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
	type storageMsg struct {
		rep AgentStorageReport
	}
	type quotaHistoryMsg struct {
		key    string
		points []QuotaHistoryPoint
		events []QuotaHistoryEvent
		err    string
	}
	type agentsMsg struct {
		agents []TuiRegisteredAgent
		err    string
	}
	type peaksMsg struct {
		peaks []TuiSizingPeak
		err   string
	}
	type reportMsg struct {
		groups []TuiReportGroup
		by     string
		err    string
	}
	type whyMsg struct {
		host    string
		leaseID string
		res     *TuiWhyResult
		err     string
	}
	type checkMsg struct {
		res *TuiCheckResult
		err string
	}

	usageCh := make(chan tuiUsageMsg, 2)
	quotaCh := make(chan quotaMsg, 2)
	quotaHistoryCh := make(chan quotaHistoryMsg, 2)
	provStatusCh := make(chan provStatusMsg, 2)
	orgCreditsCh := make(chan orgCreditsMsg, 2)
	statusCh := make(chan tuiStatusMsg, 2)
	inboxCh := make(chan tuiInboxMsg, 2)
	agentsCh := make(chan agentsMsg, 2)
	peaksCh := make(chan peaksMsg, 2)
	reportCh := make(chan reportMsg, 2)
	whyCh := make(chan whyMsg, 2)
	checkCh := make(chan checkMsg, 2)
	storageCh := make(chan storageMsg, 1)
	jobSeriesCh := make(chan jobSeriesMsg, 2)
	sessionSeriesCh := make(chan sessionSeriesMsg, 2)

	// Load fast local caches synchronously (<5ms, 0ms network) so Overview and
	// 2:Usage render immediately on frame 0 when cached rollups exist, while
	// still showing honest loading placeholders for every unloaded source
	// (and never leaking local quotas/credits into remote-only fleet views).
	m.localQuotas, m.localQuotaAt = tuiFetchCachedQuotas(cfg, now)
	m.localLoadedQuotas = len(m.localQuotas) > 0
	m.snap.providerStatus = LoadProviderStatusCache("")
	m.localOrgCredits = CachedOrgCreditsSummary("")
	m.localLoadedOrgCredits = m.localOrgCredits != nil && len(m.localOrgCredits.Accounts) > 0
	m.projectQuotas()
	m.projectOrgCredits()
	m.snap.quotasFromCache = m.snap.loadedQuotas
	m.snap.orgCreditsFromCache = m.snap.loadedOrgCredits
	hasCachedUsage := m.loadInitialRollupCaches(now)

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
		ctx, cancel := context.WithCancel(tuiCtx)
		usageCancel = cancel
		usageReqSeq++
		seq := usageReqSeq
		m.refreshingUsage = true
		if showLoading {
			m.usagePending = true
		}
		since, sinceLbl, by, fa, wantBed, useFleet, hostsSpec, hostFilter := m.sinceSecs(), m.sinceLabel(), m.usageBy(), m.filterAgent(), m.showBedside, m.fleetEnabled, m.hostsSpec, m.hostFilter
		m.refreshingFleet = useFleet
		wantWindowSync := m.tab == tuiTabSessions || m.tab == tuiTabLeases || by == "pr"
		curQuotas := append([]AccountQuota(nil), m.snap.quotas...)
		needScan := forceScan || lastScanAt == 0 || (time.Now().Unix()-lastScanAt) >= 15
		go func() {
			defer restoreTerminalOnPanic()
			defer cancel()
			t := time.Now().Unix()
			rep, linked, bds, brows, berr := tuiFetchUsageData(tr, since, by, fa, m.jobsDir, m.bedsideDir, m.prCoordDirs, wantBed, needScan, t)
			if ctx.Err() != nil {
				tuiSendOrCancel(tuiCtx, usageCh, tuiUsageMsg{seq: seq, canceled: true})
				return
			}
			localRL := tr.Rollup(LocalHostLabel(), t)
			localLive := tr.LiveSessions(t, "")
			allAnal, provAnal := tuiBuildAllAndProviderAnalytics(tr, fa, curQuotas, t)
			recJobs, recPower := LoadRecentJobsForTUIWithTotals(since, 50, m.bedsideDir, t)
			recPowerCopy := recPower
			var fSnap *FleetSnapshot
			var peerRLs map[string]UsageRollup
			if useFleet && m.fleetCache != nil {
				// The peers' time starts here: reading this machine's logs, which
				// takes long the first time, must not use it up.
				fleetCtx, fleetCancel := context.WithTimeout(ctx, fleetWaitTimeout)
				fs := m.fleetCache.Get(fleetCtx, cfg, FleetOptions{
					ExplicitHosts:     hostsSpec,
					SinceSec:          since,
					By:                by,
					AgentFilter:       fa,
					LocalTracker:      tr,
					RequireWindowSync: wantWindowSync,
				})
				fleetErr := fleetCtx.Err()
				fleetCancel()
				if ctx.Err() != nil {
					tuiSendOrCancel(tuiCtx, usageCh, tuiUsageMsg{seq: seq, canceled: true})
					return
				}
				if fleetErr != nil {
					tuiSendOrCancel(tuiCtx, usageCh, tuiUsageMsg{
						seq: seq, timedOut: true, errMsg: "fleet refresh timed out",
						by: by, agent: fa, hostFilter: hostFilter, sinceLbl: sinceLbl, fleet: useFleet, wantBedside: wantBed, now: time.Now().Unix(),
					})
					return
				}
				fSnap = &fs
				peerRLs = m.fleetCache.Rollups()
				if hostFilter != "" {
					// Project single-host drill-down from the fleet snapshot.
					var matchedRollups []UsageRollup
					for h, r := range fs.Rollups {
						if fleetHostsMatch(h, hostFilter) {
							matchedRollups = append(matchedRollups, r)
						}
					}
					if len(matchedRollups) > 0 && since >= 86400 {
						rep = QueryRollup(matchedRollups, since, by, fa, t)
						allAnal = BuildDailySeriesFromRollups(matchedRollups, fa, defaultAnalyticsDays, t)
					} else {
						for h, perRep := range fs.PerHostUsage {
							if fleetHostsMatch(h, hostFilter) {
								rep = perRep
								break
							}
						}
					}
				} else {
					rep, allAnal = tuiApplyFleetSnapshot(rep, allAnal, fs, t)
				}
			}
			tuiSendOrCancel(tuiCtx, usageCh, tuiUsageMsg{
				seq: seq, rep: rep, by: by, agent: fa, hostFilter: hostFilter, sinceLbl: sinceLbl, fleet: useFleet, wantBedside: wantBed,
				linked: linked, bds: bds, brows: brows, berr: berr,
				allAnal: allAnal, provAnal: provAnal, fleetSnap: fSnap, recentJobs: recJobs, jobsPower: &recPowerCopy,
				localRollup: &localRL, localLive: localLive, peerRollups: peerRLs,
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
			defer restoreTerminalOnPanic()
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
			defer restoreTerminalOnPanic()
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
			defer restoreTerminalOnPanic()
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
			defer restoreTerminalOnPanic()
			st, serr := tuiFetchStatus()
			tuiSendOrCancel(tuiCtx, statusCh, tuiStatusMsg{st: st, err: serr, now: time.Now().Unix()})
		}()
	}
	startAgentsRefresh := func() {
		if m.refreshingAgents {
			return
		}
		m.refreshingAgents = true
		go func() {
			defer restoreTerminalOnPanic()
			ag, aerr := tuiFetchAgentsFn()
			tuiSendOrCancel(tuiCtx, agentsCh, agentsMsg{agents: ag, err: aerr})
		}()
	}
	startPeaksRefresh := func() {
		if m.refreshingPeaks {
			return
		}
		m.coordPeaksNeedsFetch = false
		m.refreshingPeaks = true
		go func() {
			defer restoreTerminalOnPanic()
			pk, perr := tuiFetchPeaksFn()
			tuiSendOrCancel(tuiCtx, peaksCh, peaksMsg{peaks: pk, err: perr})
		}()
	}
	startReportRefresh := func() {
		if m.refreshingReport {
			return
		}
		m.coordReportNeedsFetch = false
		m.refreshingReport = true
		days := max(1, int(m.sinceSecs()+86399)/86400)
		by := tuiReportByChoices[m.coordPeaks.byIdx]
		go func() {
			defer restoreTerminalOnPanic()
			gr, rerr := tuiFetchReportFn(days, by)
			tuiSendOrCancel(tuiCtx, reportCh, reportMsg{groups: gr, by: by, err: rerr})
		}()
	}
	startWhyFetch := func() {
		if !m.coordWhy.open || !m.coordWhyNeedsFetch {
			return
		}
		m.coordWhyNeedsFetch = false
		m.coordWhy.loading = true
		host := m.coordWhy.host
		leaseID := m.coordWhy.leaseID
		go func() {
			defer restoreTerminalOnPanic()
			res, err := tuiCoordWhyFn(host, leaseID)
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			tuiSendOrCancel(tuiCtx, whyCh, whyMsg{host: host, leaseID: leaseID, res: res, err: errStr})
		}()
	}
	startCheckFetch := func() {
		if !m.coordCheck.open || !m.coordCheckNeedsFetch {
			return
		}
		m.coordCheckNeedsFetch = false
		cores, cerr := strconv.ParseFloat(strings.TrimSpace(m.coordCheck.cores), 64)
		if cerr != nil || cores <= 0 {
			m.coordCheck.loading = false
			m.coordCheck.errMsg = "invalid --cores (e.g. 2 or 1.5)"
			return
		}
		mem, merr := parseCoordMemInput(m.coordCheck.mem)
		if merr != nil || mem <= 0 {
			m.coordCheck.loading = false
			m.coordCheck.errMsg = "invalid --mem (e.g. 4G or 512M)"
			return
		}
		var locks []string
		for _, tok := range strings.Split(m.coordCheck.locks, ",") {
			if t := strings.TrimSpace(tok); t != "" {
				locks = append(locks, t)
			}
		}
		host := m.coordCheck.host
		label := strings.TrimSpace(m.coordCheck.label)
		excl := m.coordCheck.exclusive
		m.coordCheck.loading = true
		go func() {
			defer restoreTerminalOnPanic()
			res, err := tuiCoordCheckFn(host, cores, mem, label, locks, excl)
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			tuiSendOrCancel(tuiCtx, checkCh, checkMsg{res: res, err: errStr})
		}()
	}
	startInboxRefresh := func() {
		if m.refreshingInbox {
			return
		}
		m.refreshingInbox = true
		since := m.sinceSecs()
		stSnap := m.snap.status
		go func() {
			defer restoreTerminalOnPanic()
			t := time.Now().Unix()
			msgs, ierr, als, aerr := tuiFetchInboxFn(since, stSnap, t)
			tuiSendOrCancel(tuiCtx, inboxCh, tuiInboxMsg{
				messages:  msgs,
				inboxErr:  ierr,
				alerts:    als,
				alertsErr: aerr,
				now:       t,
			})
		}()
	}
	startStorageScan := func() {
		if m.refreshingStorage {
			return
		}
		m.refreshingStorage = true
		go func() {
			defer restoreTerminalOnPanic()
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
		hostCores, _ := m.hostCapacityFor(job.Host)
		peers := append([]string(nil), m.fleetPeers...)
		isRemote := job.Host != "" && !isLocalFleetTarget(job.Host)
		if isRemote {
			if s, hit := tryCachedRemoteJobTimeSeries(job, w, hostCores); hit {
				m.jobViewSeries = &s
				if m.notice == "reloading job telemetry..." {
					m.notice = ""
				}
				return
			}
		}
		timeout := 5 * time.Second
		if isRemote {
			timeout = remoteBedsideFetchTimeout
		}
		go func() {
			defer restoreTerminalOnPanic()
			ctx, cancel := context.WithTimeout(tuiCtx, timeout)
			s := FetchJobTimeSeriesWithPeers(ctx, job, w, hostCores, peers)
			cancel()
			tuiSendOrCancel(tuiCtx, jobSeriesCh, jobSeriesMsg{jobID: job.ID, host: job.Host, series: s})
		}()
	}
	startSessionSeriesFetch := func() {
		if !m.sessionViewOpen || !m.sessionViewNeedsFetch {
			return
		}
		m.sessionViewNeedsFetch = false
		sess := m.sessionViewSession
		w, _ := tuiTermSize(os.Stdout)
		hostCores, hostMem := m.hostCapacityFor(sess.Host)
		peers := append([]string(nil), m.fleetPeers...)
		isRemote := sess.Host != "" && !isLocalFleetTarget(sess.Host)
		if isRemote {
			if s, hit := tryCachedRemoteSessionTimeSeries(sess, w, hostCores); hit {
				m.sessionViewSeries = &s
				if m.notice == "reloading session telemetry..." {
					m.notice = ""
				}
				return
			}
		}
		timeout := 5 * time.Second
		if isRemote {
			timeout = remoteBedsideFetchTimeout
		}
		bedsidePrice, bedsideCur, hasBedsidePrice := 0.0, "", false
		if !isRemote {
			bedsidePrice, bedsideCur, hasBedsidePrice = bedsidePricingFromStatus(m.snap.status)
		}
		go func() {
			defer restoreTerminalOnPanic()
			ctx, cancel := context.WithTimeout(tuiCtx, timeout)
			s := BuildSessionTimeSeriesWithPeers(ctx, tr, sess, w, hostCores, hostMem, peers)
			cancel()
			if !isRemote && hasBedsidePrice {
				ApplyBedsidePricingToSessionSeries(&s, bedsidePrice, bedsideCur)
			}
			tuiSendOrCancel(tuiCtx, sessionSeriesCh, sessionSeriesMsg{sessionID: sess.Session, host: sess.Host, series: s})
		}()
	}

	startQuotaHistoryFetch := func() {
		if !m.detailOpen[tuiTabQuotas] || !m.quotaHistNeedsFetch {
			return
		}
		m.quotaHistNeedsFetch = false
		target, ok := m.selectedQuotaHistoryTarget(m.visibleQuotas())
		if !ok {
			return
		}
		stateDir := m.quotaHistoryDir
		sinceSec := m.sinceSecs()
		sinceLbl := m.sinceLabel()
		useFleet := m.fleetEnabled
		incLocal := !useFleet || m.fleetIncludesLocal()
		hostsSpec := m.hostsSpec
		if m.quotaHistKey != target.key {
			m.resetQuotaHistScrub()
			m.quotaHistCache = nil
			m.quotaHistKey = target.key
			m.quotaHistPoints = nil
			m.quotaHistEvents = nil
			m.quotaHistErr = ""
			m.quotaHistLoaded = false
			m.quotaHistLoading = true
		}
		go func() {
			defer restoreTerminalOnPanic()
			nowTS := time.Now().Unix()
			sinceTS := nowTS - int64(sinceSec)
			var pts []QuotaHistoryPoint
			var evs []QuotaHistoryEvent
			var err error
			if useFleet {
				ctx, cancel := context.WithTimeout(tuiCtx, quotaHistoryFetchTimeout)
				pts, err = FetchFleetQuotaHistory(ctx, cfg, hostsSpec, stateDir, QuotaHistoryQuery{
					Provider: target.provider,
					Window:   target.window,
					SinceTS:  sinceTS,
				}, sinceLbl, incLocal)
				cancel()
				if err == nil {
					pts = filterQuotaHistoryForRow(pts, target.provider, target.name, target.account, target.window)
				}
				if len(pts) >= 2 {
					evs = DetectQuotaEvents(pts)
				}
			} else {
				pts, evs, err = loadQuotaHistoryForRowCached(stateDir, target.provider, target.name, target.account, target.window, sinceTS)
			}
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			tuiSendOrCancel(tuiCtx, quotaHistoryCh, quotaHistoryMsg{
				key:    target.key,
				points: pts,
				events: evs,
				err:    errStr,
			})
		}()
	}

	startStatusRefresh()
	startAgentsRefresh()
	startInboxRefresh()
	startUsageRefresh(true, !hasCachedUsage)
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

	m.interactive = true
	useColor := !a.NoColor && os.Getenv("NO_COLOR") == ""
	flusher := &tuiFrameFlusher{}
	pacer := newTuiFramePacer(tuiFramePaceInterval)
	defer pacer.Stop()
	draw := func() {
		if pacer.pendingReset {
			flusher.Reset()
		}
		w, h := tuiTermSize(os.Stdout)
		frame := m.renderFrame(w, h, useColor)
		if payload := flusher.FormatFlush(frame, w, h); payload != "" {
			term.write(payload)
		}
		pacer.MarkDrawn(time.Now())
		if m.detailOpen[tuiTabQuotas] && m.quotaHistNeedsFetch {
			startQuotaHistoryFetch()
		}
	}
	paceDraw := func(resetFlusher bool) {
		if ok, needReset := pacer.RequestDraw(time.Now(), resetFlusher); ok {
			if needReset {
				flusher.Reset()
			}
			draw()
		}
	}
	draw()

	var pendingEv *tuiKeyEvent
	var deferredDirty bool
	processKeyEvent := func(first tuiKeyEvent) {
		shouldDraw, paceable, requery, refresh, forceQ, nextPending := tuiDispatchKeyBatchPaced(m, first, keyCh, &deferredDirty)
		pendingEv = nextPending
		if m.quit {
			return
		}
		if !shouldDraw && !requery && !refresh && !forceQ {
			return
		}
		if requery {
			handled, needBg := m.tryInstantUsageRequery(time.Now().Unix())
			if !handled {
				startUsageRefresh(false, true)
			} else if needBg && !m.refreshingUsage {
				startUsageRefresh(false, false)
			}
		} else if ((m.tab == tuiTabSessions && !m.linkedScopeMatches()) ||
			(m.tab == tuiTabLeases && !m.jobsScopeMatches())) &&
			m.snap.loadedUsage && !m.refreshingUsage {
			// Window, agent, or fleet scope changed via instant rollup while on another
			// tab; refresh linked sessions/jobs immediately upon entering 4:Sessions or 5:Jobs.
			startUsageRefresh(false, false)
		}
		if refresh {
			flusher.Reset()
			if m.fleetCache != nil {
				m.fleetCache.Invalidate()
			}
			clearRemoteBedsideCache()
			startStatusRefresh()
			startAgentsRefresh()
			if m.detailOpen[tuiTabQuotas] {
				m.quotaHistNeedsFetch = true
			}
			startInboxRefresh()
			startUsageRefresh(true, false)
			startStorageScan()
			nowRef := time.Now().Unix()
			orgCreditsTTL = orgCreditsCacheTTL()
			m.localQuotas, m.localQuotaAt = tuiFetchCachedQuotas(cfg, nowRef)
			m.localLoadedQuotas = m.localLoadedQuotas || len(m.localQuotas) > 0
			m.snap.providerStatus = LoadProviderStatusCache("")
			m.localOrgCredits = CachedOrgCreditsSummary("")
			m.projectQuotas()
			m.projectOrgCredits()
			m.snap.now = nowRef
			m.bumpNonLinkedSnapGen()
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
			go func() {
				defer restoreTerminalOnPanic()
				t := time.Now().Unix()
				if _, err := refreshPriceCatalog(tr.opts.CatalogPath, tr.dshHome(), t); err == nil {
					tr.Scan(t)
				}
			}()
		}
		if m.inboxNeedsRefresh {
			m.inboxNeedsRefresh = false
			startInboxRefresh()
		}
		if m.statusNeedsRefresh {
			m.statusNeedsRefresh = false
			startStatusRefresh()
			startAgentsRefresh()
		}
		if m.coordWhyNeedsFetch {
			startWhyFetch()
		}
		if m.coordCheckNeedsFetch {
			startCheckFetch()
		}
		if m.coordPeaksNeedsFetch {
			startPeaksRefresh()
		}
		if m.coordReportNeedsFetch {
			startReportRefresh()
		}
		if m.inboxNeedsFleetRefresh {
			m.inboxNeedsFleetRefresh = false
			if m.fleetCache != nil {
				m.fleetCache.Invalidate()
			}
			if m.fleetEnabled && !m.refreshingUsage {
				startUsageRefresh(false, false)
			}
		}
		if m.sessionViewOpen && m.sessionViewNeedsFetch {
			startSessionSeriesFetch()
		}
		if m.jobViewOpen && m.jobViewNeedsFetch {
			startJobSeriesFetch()
		}
		if m.detailOpen[tuiTabQuotas] && m.quotaHistNeedsFetch {
			startQuotaHistoryFetch()
		}
		if shouldDraw {
			if paceable {
				paceDraw(false)
			} else {
				draw()
			}
		}
	}

	tickCount := 0
	for !m.quit {
		if pendingEv != nil {
			ev := *pendingEv
			pendingEv = nil
			processKeyEvent(ev)
			continue
		}
		select {
		case <-sigCh:
			m.quit = true
		case <-resizeCh:
			for {
				select {
				case <-resizeCh:
				default:
					goto drainedResize
				}
			}
		drainedResize:
			paceDraw(true)
		case <-pacer.Channel():
			if ok, needReset := pacer.OnTimer(time.Now()); ok {
				if needReset {
					flusher.Reset()
				}
				draw()
			}
		case ev, ok := <-keyCh:
			if !ok {
				m.quit = true
				break
			}
			processKeyEvent(ev)
		case msg := <-sessionSeriesCh:
			if m.sessionViewOpen && m.sessionViewSession.Session == msg.sessionID &&
				(msg.host == "" || m.sessionViewSession.Host == "" || fleetHostsMatch(m.sessionViewSession.Host, msg.host)) {
				cp := msg.series
				m.sessionViewSeries = &cp
				if m.notice == "reloading session telemetry..." {
					m.notice = ""
				}
				draw()
			}
		case msg := <-jobSeriesCh:
			if m.jobViewOpen && m.jobViewJob.ID == msg.jobID &&
				(msg.host == "" || m.jobViewJob.Host == "" || fleetHostsMatch(m.jobViewJob.Host, msg.host)) {
				cp := msg.series
				m.jobViewSeries = &cp
				if m.notice == "reloading job telemetry..." {
					m.notice = ""
				}
				draw()
			}
		case msg := <-usageCh:
			if m.applyUsageMsg(msg, usageReqSeq, &lastScanAt) {
				if m.usageNeedsResync {
					m.usageNeedsResync = false
					startUsageRefresh(false, true)
				}
				draw()
			}
		case msg := <-quotaCh:
			m.applyQuotaMsg(msg.quotas, msg.at)
			if m.detailOpen[tuiTabQuotas] && m.quotaHistNeedsFetch {
				startQuotaHistoryFetch()
			}
			draw()
		case msg := <-quotaHistoryCh:
			if m.quotaHistKey == msg.key {
				m.quotaHistLoading = false
				m.quotaHistLoaded = true
				m.quotaHistPoints = msg.points
				m.quotaHistEvents = msg.events
				m.quotaHistErr = msg.err
				m.quotaHistCache = nil
				draw()
			}
		case msg := <-provStatusCh:
			m.refreshingProvStatus = false
			m.snap.providerStatus = msg.pStatus
			m.bumpNonLinkedSnapGen()
			draw()
		case msg := <-orgCreditsCh:
			m.applyOrgCreditsMsg(msg.credits, "")
			draw()
		case msg := <-statusCh:
			if m.applyStatusMsg(msg) {
				draw()
			}
		case msg := <-inboxCh:
			if m.applyInboxMsg(msg) {
				draw()
			}
		case msg := <-agentsCh:
			m.refreshingAgents = false
			m.snap.loadedAgents = true
			m.snap.agents = msg.agents
			m.snap.agentsErr = msg.err
			m.bumpNonLinkedSnapGen()
			draw()
		case msg := <-peaksCh:
			m.refreshingPeaks = false
			m.snap.loadedPeaks = true
			m.snap.peaks = msg.peaks
			m.snap.peaksErr = msg.err
			m.bumpNonLinkedSnapGen()
			draw()
		case msg := <-reportCh:
			m.refreshingReport = false
			m.snap.loadedReport = true
			m.snap.reportGroups = msg.groups
			m.snap.reportBy = msg.by
			m.snap.reportErr = msg.err
			m.bumpNonLinkedSnapGen()
			draw()
		case msg := <-whyCh:
			if m.coordWhy.open && m.coordWhy.leaseID == msg.leaseID && m.coordWhy.host == msg.host {
				m.coordWhy.loading = false
				m.coordWhy.result = msg.res
				m.coordWhy.errMsg = msg.err
				draw()
			}
		case msg := <-checkCh:
			if m.coordCheck.open {
				m.coordCheck.loading = false
				m.coordCheck.result = msg.res
				m.coordCheck.errMsg = msg.err
				draw()
			}
		case msg := <-storageCh:
			m.refreshingStorage = false
			m.snap.loadedStorage = true
			cp := msg.rep
			m.snap.storage = &cp
			m.bumpNonLinkedSnapGen()
			draw()
		case <-ticker.C:
			tickCount++
			startStatusRefresh()
			startAgentsRefresh()
			startInboxRefresh()
			if tickCount%30 == 0 && !m.refreshingUsage {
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

type tuiProvAnalyticsEntry struct {
	raw     string
	normKey string
}

func tuiCollectProviderAnalyticsSpecs(quotas []AccountQuota) ([]ProviderAnalyticsSpec, []tuiProvAnalyticsEntry) {
	seenRaw := make(map[string]struct{}, len(quotas))
	specs := make([]ProviderAnalyticsSpec, 0, len(quotas))
	entries := make([]tuiProvAnalyticsEntry, 0, len(quotas))
	for _, q := range quotas {
		if q.Provider == "" {
			continue
		}
		if _, seen := seenRaw[q.Provider]; seen {
			continue
		}
		seenRaw[q.Provider] = struct{}{}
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
		norm := strings.ToLower(strings.TrimSpace(q.Provider))
		if norm == "" {
			norm = "all"
		}
		specs = append(specs, ProviderAnalyticsSpec{
			Provider:  q.Provider,
			ResetsAt:  resetsAt,
			WindowSec: winSec,
		})
		entries = append(entries, tuiProvAnalyticsEntry{raw: q.Provider, normKey: norm})
	}
	return specs, entries
}

func tuiBuildProviderAnalyticsMap(tr *UsageTracker, quotas []AccountQuota, now int64) map[string]ProviderAnalyticsSummary {
	out := map[string]ProviderAnalyticsSummary{}
	if tr == nil || len(quotas) == 0 {
		return out
	}
	specs, entries := tuiCollectProviderAnalyticsSpecs(quotas)
	if len(specs) == 0 {
		return out
	}
	batch := tr.BuildAllProviderAnalytics(specs, now)
	for _, e := range entries {
		if pa, ok := batch[e.normKey]; ok {
			out[e.raw] = pa
		}
	}
	return out
}

func tuiBuildAllAndProviderAnalytics(tr *UsageTracker, filterAgent string, quotas []AccountQuota, now int64) (ProviderAnalyticsSummary, map[string]ProviderAnalyticsSummary) {
	if tr == nil {
		return ProviderAnalyticsSummary{}, map[string]ProviderAnalyticsSummary{}
	}
	specs, entries := tuiCollectProviderAnalyticsSpecs(quotas)
	normFA := strings.ToLower(strings.TrimSpace(filterAgent))
	if normFA == "" {
		normFA = "all"
	}
	collides := false
	for _, e := range entries {
		if e.normKey == normFA {
			collides = true
			break
		}
	}
	if !collides {
		combined := make([]ProviderAnalyticsSpec, 0, len(specs)+1)
		combined = append(combined, ProviderAnalyticsSpec{Provider: filterAgent})
		combined = append(combined, specs...)
		batch := tr.BuildAllProviderAnalytics(combined, now)
		out := make(map[string]ProviderAnalyticsSummary, len(entries))
		for _, e := range entries {
			if pa, ok := batch[e.normKey]; ok {
				out[e.raw] = pa
			}
		}
		return batch[normFA], out
	}
	allAnal := tr.BuildProviderAnalytics(filterAgent, 0, 0, now)
	provAnal := tuiBuildProviderAnalyticsMap(tr, quotas, now)
	return allAnal, provAnal
}
