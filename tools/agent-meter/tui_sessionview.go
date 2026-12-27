package meter

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	sessionTreeKindSubagent = "subagent"
	sessionTreeKindJob      = "job"
)

var (
	// Bedside-inspired amber -> orange -> coral gradient for Spend $/h Braille graphs.
	tuiGradSpend = tuiGrad{
		Start: tuiRGB{0xf6, 0xc4, 0x53}, // warm amber
		Mid:   tuiRGB{0xf5, 0x9e, 0x0b}, // deep amber
		End:   tuiRGB{0xff, 0x5c, 0x5c}, // coral red
	}
)

// TuiSessionJobSpan projects one LinkedCoordJob onto the session timeline's
// X-axis column range [StartCol, EndCol] (0-based inclusive).
type TuiSessionJobSpan struct {
	Job      LinkedCoordJob
	StartTS  int64
	EndTS    int64
	StartCol int
	EndCol   int
	State    string // "DONE", "OOM", or "FAIL"
}

// TuiSessionSeries holds bucketed token/spend telemetry, overlaid coord job
// spans, and optional correlated bedside host telemetry for one LinkedSession.
type TuiSessionSeries struct {
	SessionID        string
	Host             string
	SSHTarget        string
	Loaded           bool
	StartTS          int64
	EndTS            int64
	BucketSec        int64
	BucketTS         []int64
	TokensPerMin     []float64
	PeakTokensPerMin float64
	TotalTokens      int64
	SpendPerHour     []float64
	PeakSpendPerHour float64
	SpendPerBucket   []float64
	TotalSpend       float64
	HasCost          bool
	Source           string // "usage-buckets" or "session-tree"
	JobSpans         []TuiSessionJobSpan

	// Optional correlated host telemetry fetched from bedside Protocol 4.
	HasHostTelemetry bool
	HostErr          string
	HostTier         string
	HostStartTS      int64
	HostEndTS        int64
	HostStepSec      uint32
	HostCPUCores     []float64
	HostCPUMax       float64
	HostCPUIsPct     bool
	HostMemBytes     []float64
	HostMemMaxBytes  float64
	HostPowerW       []float64
	HostPowerMaxW    float64
	HostPowerMetric  string
	HostEnergyWh     float64
	HostPricePerKWh  float64
	HostHasPrice     bool
	HostCurrency     string
	HostPowerCost    float64
}

// TuiSessionTreeItem is one selectable row in the Full-Screen Session View's
// unlimited scrollable hierarchical Subagents & Linked Coord Jobs tree.
type TuiSessionTreeItem struct {
	Kind          string // sessionTreeKindSubagent or sessionTreeKindJob
	ID            string
	Label         string
	Model         string
	StartTS       int64
	EndTS         int64
	DurSec        float64
	Tokens        int64
	Cost          *float64
	CacheHit      float64
	Turns         int64
	Cores         float64
	MemBytes      int64
	CoreSec       float64
	EnergyWh      float64
	PowerCostUSD  float64
	Currency      string
	State         string // "DONE"/"OOM"/"FAIL" for jobs; "" for subagents
	Depth         int    // 0 = root child (subagent or direct root job), 1 = job nested under subagent
	ParentSubID   string // non-empty for Depth == 1 child jobs (or parent attribution in jobs filter)
	ChildJobCount int    // number of CoordJobs attributed to this subagent
	Collapsed     bool   // true when this subagent has ChildJobCount > 0 and its branch is collapsed
	IsLastSibling bool   // true when this node is the last child at its level (└─ vs ├─)
	ParentIsLast  bool   // true when parent subagent is the last root node ("   " vs "│  ")
	Subagent      *LinkedSubagent
	CoordJob      *LinkedCoordJob
}

// TuiSessionViewState holds interactive UI state for RenderFullScreenSessionView.
type TuiSessionViewState struct {
	Metric        string          // "tokens" (default) or "spend"
	HostExpanded  bool            // g key: compact single host graph vs expanded CPU/Mem/Power stack
	FilterMode    string          // "all", "subagents", or "jobs"
	SortMode      string          // "cost", "tokens", or "recent"
	Cursor        int             // selected index in BuildSessionTreeItemsWithCollapse
	Scroll        int             // vertical scroll offset in the tree list
	ExpandedSubID string          // subagent Session ID whose inline inspector card is open
	CollapsedSubs map[string]bool // nil = auto-default (expanded when <=20 nested jobs); non-nil = explicit per-subagent state
	ScrubCol      int             // -1 = inactive; 0..plotWidth-1 = active timeline crosshair
	ScrubPinned   bool            // true when pinned via [/] or left-click
	Privacy       int             // 0 = off, 1 = names/ids/hosts/repos/branches/titles, 2 = also costs/jobIDs
	redactor      *tuiPrivacyRedactor
	collapseGen   uint64
	cache         *tuiSessionViewCache
}

func cloneSessionViewState(st TuiSessionViewState) TuiSessionViewState {
	if st.CollapsedSubs != nil {
		cp := make(map[string]bool, len(st.CollapsedSubs))
		for k, v := range st.CollapsedSubs {
			cp[k] = v
		}
		st.CollapsedSubs = cp
	}
	st.cache = nil
	return st
}

// DefaultSessionViewState returns a fresh interactive state for opening a session.
func DefaultSessionViewState() TuiSessionViewState {
	return TuiSessionViewState{
		Metric:     "tokens",
		FilterMode: "all",
		SortMode:   "cost",
		ScrubCol:   -1,
	}
}

// TuiSessionViewLayout records rendered hit zones (0-based row offsets within
// the slice returned by RenderFullScreenSessionView) for mouse hover/click.
type TuiSessionViewLayout struct {
	GraphTopRow  int
	GraphBotRow  int
	GraphWidth   int
	TreeStartRow int
	TreeStartIdx int
	TreeVisCount int
	TreeRowMap   []int // maps visible row offset -> item index (-1 for expanded detail card lines)
}

// TuiSessionInspectPoint describes the telemetry values at a scrubbed timeline column.
type TuiSessionInspectPoint struct {
	Col                  int
	Timestamp            int64
	TokensPerMin         float64
	SpendPerHour         float64
	SpendBucket          float64
	HasCost              bool
	HostCPU              float64
	HostCPUIsPct         bool
	HasHostCPU           bool
	HostMemBytes         float64
	HasHostMem           bool
	HostPowerW           float64
	HasHostPower         bool
	HostPowerCostPerHour float64
	HasHostPowerCost     bool
	HostCurrency         string
	ActiveJob            *TuiSessionJobSpan
}

// NextSessionFilterMode cycles the tree filter: all -> subagents -> jobs -> all.
func NextSessionFilterMode(cur string) string {
	switch strings.ToLower(strings.TrimSpace(cur)) {
	case "all", "":
		return "subagents"
	case "subagents", "subs":
		return "jobs"
	default:
		return "all"
	}
}

// NextSessionSortMode cycles the tree sort: cost -> tokens -> recent -> cost.
func NextSessionSortMode(cur string) string {
	switch strings.ToLower(strings.TrimSpace(cur)) {
	case "cost", "":
		return "tokens"
	case "tokens":
		return "recent"
	default:
		return "cost"
	}
}

func normalizeSessionFilterMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "subagents", "subs":
		return "subagents"
	case "jobs":
		return "jobs"
	case "oom":
		return "oom"
	default:
		return "all"
	}
}

func normalizeSessionSortMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "tokens":
		return "tokens"
	case "recent", "time":
		return "recent"
	default:
		return "cost"
	}
}

func sessionFiniteNonNeg(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func sessionJobState(j LinkedCoordJob) string {
	why := strings.ToLower(strings.TrimSpace(j.Why))
	if why == "oom" || why == "memory-cap" {
		return "OOM"
	}
	if (j.ExitCode != nil && *j.ExitCode != 0) || (why != "" && why != "ok" && why != "done") {
		return "FAIL"
	}
	return "DONE"
}

func sessionJobBounds(j LinkedCoordJob, fallbackEnd int64) (startTS, endTS int64) {
	endTS = j.EndedAt
	if endTS <= 0 {
		endTS = fallbackEnd
	}
	runSec := int64(math.Round(sessionFiniteNonNeg(j.RunSec)))
	startTS = endTS - runSec
	if startTS > endTS {
		startTS = endTS
	}
	return startTS, endTS
}

func sessionTimeBounds(sess LinkedSession) (startTS, endTS int64) {
	startTS = sess.FirstTS
	endTS = sess.LastTS
	consider := func(lo, hi int64) {
		if lo > 0 && (startTS == 0 || lo < startTS) {
			startTS = lo
		}
		if hi > 0 && (endTS == 0 || hi > endTS) {
			endTS = hi
		}
	}
	for i := range sess.Subagents {
		sub := &sess.Subagents[i]
		lo, hi := sub.FirstTS, sub.LastTS
		if lo == 0 {
			lo = hi
		}
		if hi == 0 {
			hi = lo
		}
		consider(lo, hi)
	}
	for i := range sess.CoordJobs {
		jb := sess.CoordJobs[i]
		if jb.EndedAt > 0 {
			jLo, jHi := sessionJobBounds(jb, jb.EndedAt)
			consider(jLo, jHi)
		}
	}
	if startTS <= 0 && endTS <= 0 {
		now := int64(nowFn())
		return now - 60, now
	}
	if startTS <= 0 {
		startTS = endTS
	}
	if endTS < startTS {
		endTS = startTS
	}
	return startTS, endTS
}

func mapSessionJobSpans(jobs []LinkedCoordJob, startTS, endTS int64, plotWidth int) []TuiSessionJobSpan {
	if len(jobs) == 0 || plotWidth <= 0 {
		return nil
	}
	spanSec := float64(endTS - startTS)
	if spanSec < 1 {
		spanSec = 1
	}
	const overlapSlack = int64(300)
	out := make([]TuiSessionJobSpan, 0, len(jobs))
	for _, jb := range jobs {
		jStart, jEnd := sessionJobBounds(jb, endTS)
		if jEnd < startTS-overlapSlack || jStart > endTS+overlapSlack {
			continue
		}
		cStart := max(startTS, jStart)
		cEnd := min(endTS, jEnd)
		if cEnd < cStart {
			cEnd = cStart
		}
		f1 := clamp(float64(cStart-startTS)/spanSec, 0, 1)
		f2 := clamp(float64(cEnd-startTS)/spanSec, 0, 1)
		c1 := int(math.Floor(f1 * float64(max(0, plotWidth-1))))
		c2 := int(math.Ceil(f2 * float64(max(0, plotWidth-1))))
		c1 = jobViewClampInt(c1, 0, plotWidth-1)
		c2 = jobViewClampInt(c2, c1, plotWidth-1)
		out = append(out, TuiSessionJobSpan{
			Job:      jb,
			StartTS:  jStart,
			EndTS:    jEnd,
			StartCol: c1,
			EndCol:   c2,
			State:    sessionJobState(jb),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].StartTS != out[j].StartTS {
			return out[i].StartTS < out[j].StartTS
		}
		return out[i].Job.ID < out[j].Job.ID
	})
	return out
}

// JobSummaryFromLinkedCoordJob converts a session's LinkedCoordJob into a
// TuiJobSummary for RenderFullScreenJobView, preferring a richer bedside/coord
// summary from recentJobs when the same job ID is already loaded.
func JobSummaryFromLinkedCoordJob(j LinkedCoordJob, recentJobs []TuiJobSummary) TuiJobSummary {
	if j.ID != "" {
		for _, rj := range recentJobs {
			if rj.ID == j.ID && (j.Host == "" || rj.Host == "" || fleetHostsMatch(j.Host, rj.Host)) {
				if rj.Host == "" && j.Host != "" {
					rj.Host = shortFleetHost(j.Host)
				}
				return rj
			}
		}
	}
	startTS, endTS := sessionJobBounds(j, int64(nowFn()))
	wall := sessionFiniteNonNeg(j.RunSec)
	if wall <= 0 && endTS > startTS {
		wall = float64(endTS - startTS)
	}
	cur := j.Currency
	if j.PowerCostUSD > 0 && cur == "" {
		cur = "$"
	}
	return TuiJobSummary{
		ID:            j.ID,
		Host:          shortFleetHost(j.Host),
		Label:         j.Label,
		Agent:         j.Agent,
		Repo:          j.Repo,
		State:         sessionJobState(j),
		Active:        false,
		StartTS:       startTS,
		EndTS:         endTS,
		WallSec:       wall,
		ResCores:      sessionFiniteNonNeg(j.Cores),
		ResMemBytes:   max(int64(0), j.Mem),
		EnergyTotalWh: sessionFiniteNonNeg(j.EnergyWh),
		CostUSD:       sessionFiniteNonNeg(j.PowerCostUSD),
		PowerCostUSD:  sessionFiniteNonNeg(j.PowerCostUSD),
		Currency:      cur,
	}
}

// ---------------------------------------------------------------- lazy UsageTracker time-window index

const (
	sessionTrackerIndexMinEntries = 64
	sessionTrackerIndexMaxCached  = 8
	sessionTrackerIndexMaxSamples = 8
	sessionTrackerLongSpanSec     = 7 * 86400
)

type sessionTrackerBucketAgg struct {
	tokens  int64
	cost    float64
	hasCost bool
}

type sessionIndexedRootFile struct {
	firstTS int64
	lastTS  int64
	path    string
	tf      *TrackedFile
}

type sessionIndexedBucket struct {
	ts int64
	b  *UsageBucket
}

type sessionFileProbe struct {
	path    string
	tf      *TrackedFile
	firstTS int64
	lastTS  int64
	mtimeNS int64
}

type sessionBucketProbe struct {
	key string
	b   *UsageBucket
	ts  int64
}

type sessionTrackerFingerprint struct {
	statePtr    *UsageState
	stateRev    uint64
	lastScan    int64
	dirty       bool
	fileCount   int
	bucketCount int
	fileModNS   int64
	fileSize    int64
	coldModNS   int64
	coldSize    int64
}

type sessionTrackerIndex struct {
	fp              sessionTrackerFingerprint
	fileProbes      []sessionFileProbe
	bucketProbes    []sessionBucketProbe
	normalFiles     []sessionIndexedRootFile
	normalMaxLastTS []int64
	longSpanFiles   []sessionIndexedRootFile
	buckets         []sessionIndexedBucket
	lastUsedSeq     uint64
}

var (
	sessionTrackerIndexMu  sync.Mutex
	sessionTrackerIndexes  = map[*UsageTracker]*sessionTrackerIndex{}
	sessionTrackerIndexSeq uint64
)

func sessionTrackedFileBounds(tf *TrackedFile) (firstTS, lastTS int64) {
	lastTS = tf.Ctx.LastTS
	if lastTS == 0 {
		lastTS = tf.MtimeNS / 1e9
	}
	firstTS = tf.Ctx.FirstTS
	if firstTS == 0 {
		firstTS = lastTS
	}
	return firstTS, lastTS
}

func makeSessionTrackerFingerprint(tr *UsageTracker) sessionTrackerFingerprint {
	fp := sessionTrackerFingerprint{
		statePtr: tr.state,
		stateRev: tr.stateRev,
		lastScan: tr.lastScan,
		dirty:    tr.dirty,
	}
	if tr.state != nil {
		fp.fileCount = len(tr.state.Files)
		fp.bucketCount = len(tr.state.Buckets)
	}
	if tr.fileInfo != nil {
		fp.fileModNS = tr.fileInfo.ModTime().UnixNano()
		fp.fileSize = tr.fileInfo.Size()
	}
	if tr.coldFileInfo != nil {
		fp.coldModNS = tr.coldFileInfo.ModTime().UnixNano()
		fp.coldSize = tr.coldFileInfo.Size()
	}
	return fp
}

func (idx *sessionTrackerIndex) validFor(tr *UsageTracker, fp sessionTrackerFingerprint) bool {
	if idx == nil || idx.fp != fp || tr.state == nil {
		return false
	}
	for _, p := range idx.fileProbes {
		cur, ok := tr.state.Files[p.path]
		if !ok || cur != p.tf {
			return false
		}
		if cur != nil && (cur.Ctx.FirstTS != p.firstTS || cur.Ctx.LastTS != p.lastTS || cur.MtimeNS != p.mtimeNS) {
			return false
		}
	}
	for _, p := range idx.bucketProbes {
		cur, ok := tr.state.Buckets[p.key]
		if !ok || cur != p.b {
			return false
		}
		if cur != nil && cur.TS != p.ts {
			return false
		}
	}
	return true
}

func buildSessionTrackerIndex(tr *UsageTracker, fp sessionTrackerFingerprint) *sessionTrackerIndex {
	idx := &sessionTrackerIndex{fp: fp}
	if tr.state == nil {
		return idx
	}

	// Index root tracked files (skipping nil/subagent files) and capture sample probes.
	if n := len(tr.state.Files); n > 0 {
		idx.normalFiles = make([]sessionIndexedRootFile, 0, n)
		probeStep := max(1, n/sessionTrackerIndexMaxSamples)
		seen := 0
		for path, tf := range tr.state.Files {
			if len(idx.fileProbes) < sessionTrackerIndexMaxSamples && seen%probeStep == 0 {
				var fFirst, fLast, mtime int64
				if tf != nil {
					fFirst = tf.Ctx.FirstTS
					fLast = tf.Ctx.LastTS
					mtime = tf.MtimeNS
				}
				idx.fileProbes = append(idx.fileProbes, sessionFileProbe{
					path: path, tf: tf, firstTS: fFirst, lastTS: fLast, mtimeNS: mtime,
				})
			}
			seen++
			if tf == nil || tf.Ctx.Sub || tf.Ctx.ParentSession != "" {
				continue
			}
			fFirst, fLast := sessionTrackedFileBounds(tf)
			ent := sessionIndexedRootFile{firstTS: fFirst, lastTS: fLast, path: path, tf: tf}
			if fLast-fFirst > sessionTrackerLongSpanSec {
				idx.longSpanFiles = append(idx.longSpanFiles, ent)
			} else {
				idx.normalFiles = append(idx.normalFiles, ent)
			}
		}
		slices.SortFunc(idx.normalFiles, func(a, b sessionIndexedRootFile) int {
			return cmp.Compare(a.firstTS, b.firstTS)
		})
		if len(idx.normalFiles) > 0 {
			idx.normalMaxLastTS = make([]int64, len(idx.normalFiles))
			maxLast := idx.normalFiles[0].lastTS
			for i, f := range idx.normalFiles {
				if f.lastTS > maxLast {
					maxLast = f.lastTS
				}
				idx.normalMaxLastTS[i] = maxLast
			}
		}
	}

	// Index non-nil usage buckets sorted by TS ascending and capture sample probes.
	if n := len(tr.state.Buckets); n > 0 {
		idx.buckets = make([]sessionIndexedBucket, 0, n)
		probeStep := max(1, n/sessionTrackerIndexMaxSamples)
		seen := 0
		for k, b := range tr.state.Buckets {
			if len(idx.bucketProbes) < sessionTrackerIndexMaxSamples && seen%probeStep == 0 {
				var ts int64
				if b != nil {
					ts = b.TS
				}
				idx.bucketProbes = append(idx.bucketProbes, sessionBucketProbe{key: k, b: b, ts: ts})
			}
			seen++
			if b == nil {
				continue
			}
			idx.buckets = append(idx.buckets, sessionIndexedBucket{ts: b.TS, b: b})
		}
		slices.SortFunc(idx.buckets, func(a, b sessionIndexedBucket) int {
			return cmp.Compare(a.ts, b.ts)
		})
	}
	return idx
}

func getOrBuildSessionTrackerIndex(tr *UsageTracker) *sessionTrackerIndex {
	if tr == nil || tr.state == nil {
		return nil
	}
	if len(tr.state.Files) < sessionTrackerIndexMinEntries && len(tr.state.Buckets) < sessionTrackerIndexMinEntries {
		return nil
	}
	fp := makeSessionTrackerFingerprint(tr)

	sessionTrackerIndexMu.Lock()
	cached := sessionTrackerIndexes[tr]
	if cached != nil && cached.validFor(tr, fp) {
		sessionTrackerIndexSeq++
		cached.lastUsedSeq = sessionTrackerIndexSeq
		sessionTrackerIndexMu.Unlock()
		return cached
	}
	sessionTrackerIndexMu.Unlock()

	built := buildSessionTrackerIndex(tr, fp)

	sessionTrackerIndexMu.Lock()
	if len(sessionTrackerIndexes) >= sessionTrackerIndexMaxCached {
		var oldestKey *UsageTracker
		var oldestSeq uint64
		hasOldest := false
		for k, v := range sessionTrackerIndexes {
			if !hasOldest || v.lastUsedSeq < oldestSeq {
				oldestKey = k
				oldestSeq = v.lastUsedSeq
				hasOldest = true
			}
		}
		if hasOldest && oldestKey != tr {
			delete(sessionTrackerIndexes, oldestKey)
		}
	}
	sessionTrackerIndexSeq++
	built.lastUsedSeq = sessionTrackerIndexSeq
	sessionTrackerIndexes[tr] = built
	sessionTrackerIndexMu.Unlock()
	return built
}

func invalidateSessionTrackerIndex(tr *UsageTracker) {
	sessionTrackerIndexMu.Lock()
	delete(sessionTrackerIndexes, tr)
	sessionTrackerIndexMu.Unlock()
}

func sessionRootFileMatchesSibling(path string, tf *TrackedFile, kindNorm, repoNorm, sessID string) bool {
	if kindNorm != "" && !strings.EqualFold(tf.Kind, kindNorm) {
		return false
	}
	if repoNorm != "" && repoNorm != "unknown" && repoLabel(tf.Ctx.Cwd) != repoNorm {
		return false
	}
	sid := tf.Ctx.Session
	if sid == "" {
		sid = strings.TrimSuffix(path, ".jsonl")
	}
	return sid != sessID
}

func querySessionTrackerDirect(tr *UsageTracker, sessID, kindNorm, repoNorm string, startTS, endTS int64) (hasOverlappingSibling bool, matchedBuckets map[int64]*sessionTrackerBucketAgg) {
	if sessID != "" {
		for path, tf := range tr.state.Files {
			if tf == nil || tf.Ctx.Sub || tf.Ctx.ParentSession != "" {
				continue
			}
			// Check cheap integer timestamp bounds BEFORE strings.EqualFold / repoLabel.
			fFirst, fLast := sessionTrackedFileBounds(tf)
			if fLast < startTS || fFirst > endTS {
				continue
			}
			if sessionRootFileMatchesSibling(path, tf, kindNorm, repoNorm, sessID) {
				hasOverlappingSibling = true
				break
			}
		}
	}

	if !hasOverlappingSibling {
		for _, b := range tr.state.Buckets {
			if b == nil {
				continue
			}
			// Check cheap integer timestamp window BEFORE string matching.
			if b.TS+usageBucketSec <= startTS || (b.TS >= endTS && !(startTS == endTS && b.TS <= endTS)) {
				continue
			}
			if kindNorm != "" && !strings.EqualFold(b.Kind, kindNorm) {
				continue
			}
			if repoNorm != "" && repoNorm != "unknown" && b.Repo != repoNorm {
				continue
			}
			if matchedBuckets == nil {
				matchedBuckets = make(map[int64]*sessionTrackerBucketAgg)
			}
			ag := matchedBuckets[b.TS]
			if ag == nil {
				ag = &sessionTrackerBucketAgg{}
				matchedBuckets[b.TS] = ag
			}
			ag.tokens += b.Usage.Total()
			if b.Usage.Cost != nil {
				ag.cost += sessionFiniteNonNeg(*b.Usage.Cost)
				ag.hasCost = true
			}
		}
	}
	return hasOverlappingSibling, matchedBuckets
}

func querySessionTrackerIndexed(tr *UsageTracker, idx *sessionTrackerIndex, sessID, kindNorm, repoNorm string, startTS, endTS int64) (hasOverlappingSibling bool, matchedBuckets map[int64]*sessionTrackerBucketAgg, drifted bool) {
	if sessID != "" {
		for _, f := range idx.longSpanFiles {
			if f.tf == nil || f.tf.Ctx.Sub || f.tf.Ctx.ParentSession != "" {
				return false, nil, true
			}
			liveFirst, liveLast := sessionTrackedFileBounds(f.tf)
			if liveFirst != f.firstTS || liveLast != f.lastTS {
				return false, nil, true
			}
			if f.lastTS < startTS || f.firstTS > endTS {
				continue
			}
			if sessionRootFileMatchesSibling(f.path, f.tf, kindNorm, repoNorm, sessID) {
				hasOverlappingSibling = true
				break
			}
		}
		if !hasOverlappingSibling && len(idx.normalFiles) > 0 {
			hi := sort.Search(len(idx.normalFiles), func(i int) bool {
				return idx.normalFiles[i].firstTS > endTS
			})
			for i := hi - 1; i >= 0; i-- {
				if idx.normalMaxLastTS[i] < startTS {
					break
				}
				f := idx.normalFiles[i]
				if f.lastTS < startTS {
					continue
				}
				if f.tf == nil || f.tf.Ctx.Sub || f.tf.Ctx.ParentSession != "" {
					return false, nil, true
				}
				liveFirst, liveLast := sessionTrackedFileBounds(f.tf)
				if liveFirst != f.firstTS || liveLast != f.lastTS {
					return false, nil, true
				}
				if sessionRootFileMatchesSibling(f.path, f.tf, kindNorm, repoNorm, sessID) {
					hasOverlappingSibling = true
					break
				}
			}
		}
	}

	if !hasOverlappingSibling && len(idx.buckets) > 0 {
		lo := sort.Search(len(idx.buckets), func(i int) bool {
			return idx.buckets[i].ts+usageBucketSec > startTS
		})
		for i := lo; i < len(idx.buckets); i++ {
			ent := idx.buckets[i]
			if startTS == endTS {
				if ent.ts > endTS {
					break
				}
			} else if ent.ts >= endTS {
				break
			}
			b := ent.b
			if b == nil || b.TS != ent.ts {
				return false, nil, true
			}
			if kindNorm != "" && !strings.EqualFold(b.Kind, kindNorm) {
				continue
			}
			if repoNorm != "" && repoNorm != "unknown" && b.Repo != repoNorm {
				continue
			}
			if matchedBuckets == nil {
				matchedBuckets = make(map[int64]*sessionTrackerBucketAgg)
			}
			ag := matchedBuckets[b.TS]
			if ag == nil {
				ag = &sessionTrackerBucketAgg{}
				matchedBuckets[b.TS] = ag
			}
			ag.tokens += b.Usage.Total()
			if b.Usage.Cost != nil {
				ag.cost += sessionFiniteNonNeg(*b.Usage.Cost)
				ag.hasCost = true
			}
		}
	}
	return hasOverlappingSibling, matchedBuckets, false
}

// BuildSessionTimeSeries computes bucketed Tokens/min and Spend ($/h & $/bucket)
// across [sess.FirstTS, sess.LastTS], overlays linked CoordJobs onto timeline
// columns, and optionally queries correlated bedside host CPU/Mem/Power.
func BuildSessionTimeSeries(ctx context.Context, tr *UsageTracker, sess LinkedSession, width int, hostCores float64, hostMem int64) TuiSessionSeries {
	return BuildSessionTimeSeriesWithPeers(ctx, tr, sess, width, hostCores, hostMem, nil)
}

// BuildSessionTimeSeriesWithPeers is BuildSessionTimeSeries with known fleet
// SSH peers for resolving remote host names to encrypted `bedside connect --stdio`
// targets over OpenSSH.
func BuildSessionTimeSeriesWithPeers(ctx context.Context, tr *UsageTracker, sess LinkedSession, width int, hostCores float64, hostMem int64, knownPeers []string) TuiSessionSeries {
	s, _ := buildSessionTimeSeriesInternal(ctx, tr, sess, width, hostCores, hostMem, knownPeers, false)
	return s
}

// tryCachedRemoteSessionTimeSeries serves a remote session's telemetry strictly
// from the in-memory cache with a single lookup and is guaranteed never to dial SSH.
func tryCachedRemoteSessionTimeSeries(sess LinkedSession, width int, hostCores float64, hostMem int64) (TuiSessionSeries, bool) {
	if sess.Host == "" || isLocalFleetTarget(sess.Host) {
		return TuiSessionSeries{}, false
	}
	return buildSessionTimeSeriesInternal(context.Background(), nil, sess, width, hostCores, hostMem, nil, true)
}

func buildSessionTimeSeriesInternal(ctx context.Context, tr *UsageTracker, sess LinkedSession, width int, hostCores float64, hostMem int64, knownPeers []string, cacheOnly bool) (TuiSessionSeries, bool) {
	_ = hostMem // reserved for future memory-ceiling scaling
	if width <= 0 {
		width = 80
	}
	startTS, endTS := sessionTimeBounds(sess)
	isRemote := sess.Host != "" && !isLocalFleetTarget(sess.Host)

	var preCachedHist *BedsideHistory
	var preCachedInfo BedsideInfo
	var preCachedTarget string
	var preCachedOK bool
	if cacheOnly {
		if !isRemote {
			return TuiSessionSeries{}, false
		}
		isActive := endTS > 0 && int64(nowFn())-endTS <= 300
		preCachedHist, preCachedInfo, preCachedTarget, preCachedOK = remoteBedsideCacheGet(sess.Host, "session", sess.Session, startTS, endTS, isActive)
		if !preCachedOK {
			return TuiSessionSeries{}, false
		}
	}

	out := TuiSessionSeries{
		SessionID:   sess.Session,
		Host:        shortFleetHost(sess.Host),
		Loaded:      true,
		StartTS:     startTS,
		EndTS:       endTS,
		TotalTokens: sess.TotalUsage.Total(),
	}
	if sess.TotalUsage.Cost != nil {
		out.TotalSpend = sessionFiniteNonNeg(*sess.TotalUsage.Cost)
		out.HasCost = true
	}

	// 1. Collect matching 15-minute buckets from UsageTracker if available,
	// unless this session is from a remote host or another root session in the
	// same (kind, repo) overlaps [startTS, endTS]
	// (since UsageBuckets aggregate by kind+model+repo without session IDs).
	var matchedBuckets map[int64]*sessionTrackerBucketAgg
	hasOverlappingSibling := false
	if tr != nil && !isRemote {
		tr.mu.Lock()
		tr.ensureLoaded()
		kindNorm := strings.ToLower(strings.TrimSpace(sess.Kind))
		repoNorm := strings.TrimSpace(sess.Repo)

		if idx := getOrBuildSessionTrackerIndex(tr); idx != nil {
			var drifted bool
			hasOverlappingSibling, matchedBuckets, drifted = querySessionTrackerIndexed(tr, idx, sess.Session, kindNorm, repoNorm, startTS, endTS)
			if drifted {
				invalidateSessionTrackerIndex(tr)
				hasOverlappingSibling, matchedBuckets = querySessionTrackerDirect(tr, sess.Session, kindNorm, repoNorm, startTS, endTS)
			}
		} else {
			hasOverlappingSibling, matchedBuckets = querySessionTrackerDirect(tr, sess.Session, kindNorm, repoNorm, startTS, endTS)
		}
		tr.mu.Unlock()
	}

	// Build a uniform timestamp grid across [startTS, endTS] so Braille graph
	// columns, crosshair scrubbing, job spans, and bedside host telemetry share
	// the exact same linear time axis. Cap bins to whole minutes (>=1) so short
	// sessions never understate per-minute rates.
	spanSec := endTS - startTS
	maxBins := min(96, max(24, width))
	numBins := 1
	if spanSec >= 120 {
		numBins = jobViewClampInt(int(spanSec/60), 1, maxBins)
	}
	binWidthSec := float64(spanSec) / float64(numBins)
	if binWidthSec < 60 {
		binWidthSec = math.Max(60, float64(spanSec))
	}

	// Decide whether to project tracker 15m buckets onto the uniform [startTS, endTS]
	// grid or synthesize from session + subagent intervals (finer resolution for
	// short sessions, overlapping sibling sessions, or when no buckets match).
	useTrackerBuckets := !hasOverlappingSibling && (len(matchedBuckets) >= 2 || (len(matchedBuckets) == 1 && len(sess.Subagents) == 0))
	if useTrackerBuckets {
		out.Source = "usage-buckets"
		tokBins := make([]float64, numBins)
		costBins := make([]float64, numBins)
		anyCost := out.HasCost
		var sumTok float64
		var sumCost float64

		// Project each 15-minute bucket onto overlapping uniform bins inside
		// [startTS, endTS] using exact overlap fractions so boundary buckets
		// exclude activity outside the session window.
		for bTS, ag := range matchedBuckets {
			bLo := float64(bTS)
			bHi := float64(bTS + usageBucketSec)
			if numBins == 1 || spanSec <= 0 {
				// Single-bin session: attribute bucket rate across session duration.
				ov := float64(usageBucketSec)
				if spanSec > 0 {
					ov = math.Min(bHi, float64(endTS)) - math.Max(bLo, float64(startTS))
				}
				if ov <= 0 {
					continue
				}
				frac := ov / float64(usageBucketSec)
				if spanSec <= 0 {
					frac = 1.0
				}
				tokBins[0] += float64(ag.tokens) * frac
				sumTok += float64(ag.tokens) * frac
				if ag.hasCost {
					costBins[0] += ag.cost * frac
					sumCost += ag.cost * frac
					anyCost = true
				}
				continue
			}
			invBinWidth := 1.0 / binWidthSec
			iLo := int(math.Floor((bLo-float64(startTS))*invBinWidth)) - 1
			if iLo < 0 {
				iLo = 0
			}
			iHi := int(math.Ceil((bHi-float64(startTS))*invBinWidth)) + 1
			if iHi >= numBins {
				iHi = numBins - 1
			}
			for i := iLo; i <= iHi; i++ {
				lo := float64(startTS) + float64(i)*binWidthSec
				hi := lo + binWidthSec
				ov := math.Min(bHi, hi) - math.Max(bLo, lo)
				if ov <= 0 {
					continue
				}
				frac := ov / float64(usageBucketSec)
				tokBins[i] += float64(ag.tokens) * frac
				sumTok += float64(ag.tokens) * frac
				if ag.hasCost {
					costBins[i] += ag.cost * frac
					sumCost += ag.cost * frac
					anyCost = true
				}
			}
		}

		// If the session's own known total is smaller than clipped repo buckets
		// (e.g., concurrent short session whose file wasn't in Files), cap scale
		// so we never overstate this session's spend/tokens.
		if sess.TotalUsage.Total() > 0 && sumTok > float64(sess.TotalUsage.Total())*1.05 {
			scale := float64(sess.TotalUsage.Total()) / sumTok
			for i := range tokBins {
				tokBins[i] *= scale
			}
			sumTok = float64(sess.TotalUsage.Total())
		}
		if sess.TotalUsage.Cost != nil && sumCost > *sess.TotalUsage.Cost*1.05 && sumCost > 0 {
			scale := *sess.TotalUsage.Cost / sumCost
			for i := range costBins {
				costBins[i] *= scale
			}
			sumCost = *sess.TotalUsage.Cost
		}

		out.BucketSec = int64(math.Round(binWidthSec))
		out.BucketTS = make([]int64, numBins)
		out.TokensPerMin = make([]float64, numBins)
		out.SpendPerHour = make([]float64, numBins)
		out.SpendPerBucket = make([]float64, numBins)
		out.HasCost = anyCost
		if out.TotalTokens == 0 && sumTok > 0 {
			out.TotalTokens = int64(math.Round(sumTok))
		}
		if out.TotalSpend == 0 && sumCost > 0 {
			out.TotalSpend = sumCost
		}

		effMin := binWidthSec / 60.0
		effHr := binWidthSec / 3600.0
		for i := 0; i < numBins; i++ {
			if numBins == 1 {
				out.BucketTS[i] = startTS
			} else {
				out.BucketTS[i] = startTS + int64(math.Round((float64(i)+0.5)*binWidthSec))
			}
			tpm := sessionFiniteNonNeg(tokBins[i] / effMin)
			sph := sessionFiniteNonNeg(costBins[i] / effHr)
			spb := sessionFiniteNonNeg(costBins[i])
			out.TokensPerMin[i] = tpm
			out.SpendPerHour[i] = sph
			out.SpendPerBucket[i] = spb
			if tpm > out.PeakTokensPerMin {
				out.PeakTokensPerMin = tpm
			}
			if sph > out.PeakSpendPerHour {
				out.PeakSpendPerHour = sph
			}
		}
	} else {
		// Synthesize time-series from sess.OwnUsage + sess.Subagents intervals.
		out.Source = "session-tree"
		tokBins := make([]float64, numBins)
		costBins := make([]float64, numBins)
		anyCost := out.HasCost

		invBinWidth := 1.0 / binWidthSec
		fStartTS := float64(startTS)
		distribute := func(lo, hi int64, tokens int64, cost *float64) {
			if tokens <= 0 && (cost == nil || *cost <= 0) {
				return
			}
			cVal := 0.0
			if cost != nil {
				cVal = sessionFiniteNonNeg(*cost)
				anyCost = true
			}
			if lo <= 0 {
				lo = startTS
			}
			if hi <= 0 || hi < lo {
				hi = lo
			}
			lo = max(startTS, min(endTS, lo))
			hi = max(lo, min(endTS, hi))
			if numBins == 1 || spanSec <= 0 {
				tokBins[0] += float64(tokens)
				costBins[0] += cVal
				return
			}
			if hi == lo {
				idx := int(float64(lo-startTS) / float64(spanSec) * float64(numBins))
				idx = jobViewClampInt(idx, 0, numBins-1)
				tokBins[idx] += float64(tokens)
				costBins[idx] += cVal
				return
			}
			// Distribute proportionally across overlapping uniform bins (clamped to [iLo, iHi]).
			invDur := 1.0 / float64(hi-lo)
			fLo := float64(lo)
			fHi := float64(hi)
			iLo := int(float64(lo-startTS) * invBinWidth)
			if iLo < 0 {
				iLo = 0
			} else if iLo >= numBins {
				iLo = numBins - 1
			}
			if iLo > 0 && fStartTS+float64(iLo)*binWidthSec > fLo {
				iLo--
			}
			iHi := int(float64(hi-startTS) * invBinWidth)
			if iHi >= numBins {
				iHi = numBins - 1
			} else if iHi < iLo {
				iHi = iLo
			}
			if iHi+1 < numBins && fStartTS+float64(iHi+1)*binWidthSec < fHi {
				iHi++
			}
			tokF := float64(tokens)
			hasCVal := cVal > 0
			for i := iLo; i <= iHi; i++ {
				bLo := fStartTS + float64(i)*binWidthSec
				bHi := bLo + binWidthSec
				loM := fLo
				if bLo > loM {
					loM = bLo
				}
				hiM := fHi
				if bHi < hiM {
					hiM = bHi
				}
				ov := hiM - loM
				if ov <= 0 {
					continue
				}
				w := ov * invDur
				tokBins[i] += tokF * w
				if hasCVal {
					costBins[i] += cVal * w
				}
			}
		}

		ownTok := sess.OwnUsage.Total()
		ownCost := sess.OwnUsage.Cost
		if ownTok == 0 && len(sess.Subagents) == 0 && sess.TotalUsage.Total() > 0 {
			ownTok = sess.TotalUsage.Total()
			ownCost = sess.TotalUsage.Cost
		}
		distribute(sess.FirstTS, sess.LastTS, ownTok, ownCost)
		for i := range sess.Subagents {
			sub := &sess.Subagents[i]
			distribute(sub.FirstTS, sub.LastTS, sub.Usage.Total(), sub.Usage.Cost)
		}

		// If total session spend is known but individual own/subagent records
		// lacked per-node cost, allocate TotalSpend proportionally by token bin.
		sumTokBins, sumCostBins := 0.0, 0.0
		for i := 0; i < numBins; i++ {
			sumTokBins += tokBins[i]
			sumCostBins += costBins[i]
		}
		if sumCostBins == 0 && out.TotalSpend > 0 && sumTokBins > 0 {
			for i := 0; i < numBins; i++ {
				costBins[i] = out.TotalSpend * (tokBins[i] / sumTokBins)
			}
			anyCost = true
		}

		out.BucketSec = int64(math.Round(binWidthSec))
		out.BucketTS = make([]int64, numBins)
		out.TokensPerMin = make([]float64, numBins)
		out.SpendPerHour = make([]float64, numBins)
		out.SpendPerBucket = make([]float64, numBins)
		out.HasCost = anyCost

		effMin := binWidthSec / 60.0
		effHr := binWidthSec / 3600.0
		for i := 0; i < numBins; i++ {
			if numBins == 1 {
				out.BucketTS[i] = startTS
			} else {
				out.BucketTS[i] = startTS + int64(math.Round((float64(i)+0.5)*binWidthSec))
			}
			tpm := sessionFiniteNonNeg(tokBins[i] / effMin)
			sph := sessionFiniteNonNeg(costBins[i] / effHr)
			spb := sessionFiniteNonNeg(costBins[i])
			out.TokensPerMin[i] = tpm
			out.SpendPerHour[i] = sph
			out.SpendPerBucket[i] = spb
			if tpm > out.PeakTokensPerMin {
				out.PeakTokensPerMin = tpm
			}
			if sph > out.PeakSpendPerHour {
				out.PeakSpendPerHour = sph
			}
		}
	}

	// 2. Map linked CoordJobs onto timeline columns for width.
	out.JobSpans = mapSessionJobSpans(sess.CoordJobs, startTS, endTS, width)

	// 3. Optionally query correlated bedside host CPU / Mem / Power over [startTS, endTS+1].
	runSec := max(int64(1), endTS-startTS)
	targetBuckets := max(16, width*2)
	step := uint32(max(int64(1), runSec/int64(targetBuckets)))
	out.HostStartTS = startTS
	out.HostEndTS = endTS + 1
	out.HostStepSec = step

	metrics := []string{"cpu", "mem.used", "p.wall", "p.pkg", "p.cpu", "g0.pw"}
	var hist *BedsideHistory
	var remoteInfo BedsideInfo
	var err error
	if isRemote {
		if preCachedOK {
			hist = preCachedHist
			remoteInfo = preCachedInfo
			out.SSHTarget = preCachedTarget
		} else {
			isActive := endTS > 0 && int64(nowFn())-endTS <= 300
			if cachedHist, cachedInfo, cachedTarget, ok := remoteBedsideCacheGet(sess.Host, "session", sess.Session, startTS, endTS, isActive); ok {
				hist = cachedHist
				remoteInfo = cachedInfo
				out.SSHTarget = cachedTarget
			} else {
				if cachedTarget, cachedErr, ok := remoteBedsideErrCacheGet(sess.Host, "session"); ok {
					out.SSHTarget = cachedTarget
					out.HostErr = cachedErr.Error()
					return out, false
				}
				sshTarget, rerr := resolveRemoteBedsideSSHTarget(sess.Host, knownPeers)
				if rerr != nil {
					out.HostErr = rerr.Error()
					return out, false
				}
				out.SSHTarget = sshTarget
				callerCtx := ctx
				if ctx == nil {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(context.Background(), remoteBedsideFetchTimeout)
					defer cancel()
				} else if _, hasDeadline := ctx.Deadline(); !hasDeadline {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, remoteBedsideFetchTimeout)
					defer cancel()
				}
				hist, remoteInfo, err = remoteBedsideHistoryQueryFn(ctx, sshTarget, startTS, endTS+1, step, metrics)
				if err != nil {
					if callerCtx == nil || callerCtx.Err() == nil {
						remoteBedsideErrCachePut(sess.Host, "session", sshTarget, err)
					}
					out.HostErr = err.Error()
					return out, false
				}
				if hist != nil {
					remoteBedsideCachePut(sess.Host, "session", sess.Session, startTS, endTS, isActive, hist, remoteInfo, sshTarget)
				}
			}
		}
		if remoteInfo.Cores > 0 {
			hostCores = float64(remoteInfo.Cores)
		}
	} else {
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
		} else if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
		}
		hist, err = jobViewHistoryQueryFn(ctx, "", startTS, endTS+1, step, metrics)
		if err != nil {
			out.HostErr = err.Error()
			return out, false
		}
	}
	if hist == nil {
		out.HostErr = "empty history response"
		return out, false
	}

	out.HostTier = hist.Tier
	if hist.Step > 0 {
		out.HostStepSec = hist.Step
	}
	byName := make(map[string]BedsideHistorySeries, len(hist.Series))
	for _, s := range hist.Series {
		byName[s.Name] = s
	}

	extract := func(name string, transform func(float64) float64) (vals []float64, maxVal float64, sumVal float64, validCount int, ok bool) {
		s, found := byName[name]
		if !found || len(s.Buckets) == 0 {
			return nil, 0, 0, 0, false
		}
		vals = make([]float64, len(s.Buckets))
		for i, b := range s.Buckets {
			if !b.Valid {
				continue
			}
			v := sessionFiniteNonNeg(transform(b.Avg))
			vals[i] = v
			sumVal += v
			validCount++
			if v > maxVal {
				maxVal = v
			}
		}
		if validCount == 0 {
			return nil, 0, 0, 0, false
		}
		return vals, maxVal, sumVal, validCount, true
	}

	if hostCores > 0 {
		if vals, mx, _, _, ok := extract("cpu", func(pct float64) float64 { return pct * hostCores / 100.0 }); ok {
			out.HostCPUCores = vals
			out.HostCPUMax = mx
		}
	} else {
		out.HostCPUIsPct = true
		if vals, mx, _, _, ok := extract("cpu", func(pct float64) float64 { return pct }); ok {
			out.HostCPUCores = vals
			out.HostCPUMax = mx
		}
	}
	if vals, mx, _, _, ok := extract("mem.used", func(mib float64) float64 { return mib * float64(MiB) }); ok {
		out.HostMemBytes = vals
		out.HostMemMaxBytes = mx
	}

	powerCandidates := []string{"p.wall", "p.pkg", "p.cpu", "g0.pw"}
	for _, pw := range remoteInfo.GPUPowerSeries {
		if pw != "" && !contains(powerCandidates, pw) {
			powerCandidates = append(powerCandidates, pw)
		}
	}
	var fallbackPower []float64
	var fallbackPowerMetric string
	for _, metric := range powerCandidates {
		vals, mx, sumW, _, ok := extract(metric, func(w float64) float64 { return w })
		if !ok {
			continue
		}
		if mx > 0 {
			out.HostPowerW = vals
			out.HostPowerMaxW = mx
			out.HostPowerMetric = metric
			if out.HostStepSec > 0 {
				out.HostEnergyWh = sessionFiniteNonNeg(sumW * float64(out.HostStepSec) / 3600.0)
			}
			break
		}
		if fallbackPower == nil {
			fallbackPower = vals
			fallbackPowerMetric = metric
		}
	}
	if len(out.HostPowerW) == 0 && len(fallbackPower) > 0 {
		out.HostPowerW = fallbackPower
		out.HostPowerMetric = fallbackPowerMetric
	}

	out.HasHostTelemetry = len(out.HostCPUCores) > 0 || len(out.HostMemBytes) > 0 || len(out.HostPowerW) > 0
	if isRemote && remoteInfo.HasPrice && remoteInfo.PricePerKWh > 0 {
		ApplyBedsidePricingToSessionSeries(&out, remoteInfo.PricePerKWh, remoteInfo.Currency)
	}
	return out, true
}

func sessionViewMakeSubagentItem(sub LinkedSubagent, childJobCount int, collapsed bool) TuiSessionTreeItem {
	subCopy := sub
	subCopy.Usage = cloneTokenUsage(sub.Usage)
	dur := 0.0
	if sub.LastTS > sub.FirstTS && sub.FirstTS > 0 {
		dur = float64(sub.LastTS - sub.FirstTS)
	}
	cacheDenom := sub.Usage.Input + sub.Usage.CacheRead + sub.Usage.CacheWrite
	cacheHit := 0.0
	if cacheDenom > 0 {
		cacheHit = 100.0 * float64(sub.Usage.CacheRead) / float64(cacheDenom)
	}
	return TuiSessionTreeItem{
		Kind:          sessionTreeKindSubagent,
		ID:            sub.Session,
		Label:         firstNonEmpty(sub.Model, "subagent"),
		Model:         sub.Model,
		StartTS:       sub.FirstTS,
		EndTS:         sub.LastTS,
		DurSec:        dur,
		Tokens:        sub.Usage.Total(),
		Cost:          subCopy.Usage.Cost,
		CacheHit:      cacheHit,
		Turns:         sub.Usage.Turns,
		ChildJobCount: childJobCount,
		Collapsed:     childJobCount > 0 && collapsed,
		Subagent:      &subCopy,
	}
}

func sessionViewMakeJobItem(jb LinkedCoordJob, fallbackEnd int64, depth int, parentSubID string) TuiSessionTreeItem {
	jbCopy := jb
	if jb.ExitCode != nil {
		c := *jb.ExitCode
		jbCopy.ExitCode = &c
	}
	startTS, endTS := sessionJobBounds(jb, fallbackEnd)
	dur := sessionFiniteNonNeg(jb.RunSec)
	if dur <= 0 && endTS > startTS {
		dur = float64(endTS - startTS)
	}
	cur := jb.Currency
	if jb.PowerCostUSD > 0 && cur == "" {
		cur = "$"
	}
	return TuiSessionTreeItem{
		Kind:         sessionTreeKindJob,
		ID:           jb.ID,
		Label:        firstNonEmpty(jb.Label, jb.ID),
		StartTS:      startTS,
		EndTS:        endTS,
		DurSec:       dur,
		Cores:        sessionFiniteNonNeg(jb.Cores),
		MemBytes:     max(int64(0), jb.Mem),
		CoreSec:      sessionFiniteNonNeg(jb.Cores) * dur,
		EnergyWh:     sessionFiniteNonNeg(jb.EnergyWh),
		PowerCostUSD: sessionFiniteNonNeg(jb.PowerCostUSD),
		Currency:     cur,
		State:        sessionJobState(jb),
		Depth:        depth,
		ParentSubID:  parentSubID,
		CoordJob:     &jbCopy,
	}
}

func sortSessionTreeItems(items []TuiSessionTreeItem, sortBy string) {
	costVal := func(it TuiSessionTreeItem) float64 {
		if it.Cost == nil {
			return -1
		}
		return *it.Cost
	}
	recentTS := func(it TuiSessionTreeItem) int64 {
		if it.EndTS > 0 {
			return it.EndTS
		}
		return it.StartTS
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		switch sortBy {
		case "tokens":
			if a.Tokens != b.Tokens {
				return a.Tokens > b.Tokens
			}
			if a.CoreSec != b.CoreSec {
				return a.CoreSec > b.CoreSec
			}
		case "recent":
			ta, tb := recentTS(a), recentTS(b)
			if ta != tb {
				return ta > tb
			}
			if a.StartTS != b.StartTS {
				return a.StartTS > b.StartTS
			}
		default: // "cost"
			ca, cb := costVal(a), costVal(b)
			if ca != cb {
				return ca > cb
			}
			if a.Tokens != b.Tokens {
				return a.Tokens > b.Tokens
			}
			if a.CoreSec != b.CoreSec {
				return a.CoreSec > b.CoreSec
			}
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.ID < b.ID
	})
}

const sessionTreeAutoCollapseThreshold = 20

// sessionViewEffectiveCollapsed returns the effective subagent collapse map:
// explicit user overrides if present, else expanded by default when total
// nested jobs <= 20 and collapsed by default when > 20.
func sessionViewEffectiveCollapsed(sess LinkedSession, st *TuiSessionViewState) map[string]bool {
	if st != nil && st.CollapsedSubs != nil {
		return st.CollapsedSubs
	}
	assoc := AssociateSessionJobsToSubagents(sess)
	nestedJobs := len(sess.CoordJobs) - len(assoc.RootJobs)
	if nestedJobs <= sessionTreeAutoCollapseThreshold {
		return nil
	}
	m := make(map[string]bool, len(assoc.BySubagent))
	for subID, jobs := range assoc.BySubagent {
		if len(jobs) > 0 {
			m[subID] = true
		}
	}
	return m
}

// BuildSessionTreeItems builds the complete, unlimited hierarchical explorer
// list of EVERY subagent and EVERY linked coord job in sess (all branches
// expanded), filtered by filterMode ("all" / "subagents" / "jobs") and sorted
// by sortMode ("cost" / "tokens" / "recent").
func BuildSessionTreeItems(sess LinkedSession, filterMode string, sortMode string) []TuiSessionTreeItem {
	return BuildSessionTreeItemsWithCollapse(sess, filterMode, sortMode, nil)
}

// BuildSessionTreeItemsWithCollapse builds the collapsible hierarchical tree
// of root-session CoordJobs, Subagents, and nested Subagent CoordJobs.
func BuildSessionTreeItemsWithCollapse(sess LinkedSession, filterMode string, sortMode string, collapsed map[string]bool) []TuiSessionTreeItem {
	assoc := AssociateSessionJobsToSubagents(sess)
	return buildSessionTreeItemsWithAssoc(sess, assoc, filterMode, sortMode, collapsed)
}

func buildSessionTreeItemsWithAssoc(sess LinkedSession, assoc TuiSubagentJobMap, filterMode string, sortMode string, collapsed map[string]bool) []TuiSessionTreeItem {
	filter := normalizeSessionFilterMode(filterMode)
	sortBy := normalizeSessionSortMode(sortMode)

	// Subagents-only flat list (preserving child job count badges).
	if filter == "subagents" {
		items := make([]TuiSessionTreeItem, 0, len(sess.Subagents))
		for _, sub := range sess.Subagents {
			cJobs := assoc.BySubagent[sub.Session]
			isCol := collapsed != nil && collapsed[sub.Session]
			items = append(items, sessionViewMakeSubagentItem(sub, len(cJobs), isCol))
		}
		sortSessionTreeItems(items, sortBy)
		if len(items) > 0 {
			items[len(items)-1].IsLastSibling = true
		}
		return items
	}

	// Jobs-only or OOM-only flat list (never hides jobs behind collapsed subagents).
	if filter == "jobs" || filter == "oom" {
		items := make([]TuiSessionTreeItem, 0, len(sess.CoordJobs))
		for i, jb := range sess.CoordJobs {
			state := sessionJobState(jb)
			if filter == "oom" && state == "DONE" {
				continue
			}
			owner := assoc.JobOwner[linkedCoordJobKey(jb, i)]
			items = append(items, sessionViewMakeJobItem(jb, sess.LastTS, 0, owner))
		}
		sortSessionTreeItems(items, sortBy)
		if len(items) > 0 {
			items[len(items)-1].IsLastSibling = true
		}
		return items
	}

	// Full hierarchical tree ("all"):
	// Top-level nodes = all Subagents + direct root CoordJobs (unmatched to any subagent).
	topNodes := make([]TuiSessionTreeItem, 0, len(sess.Subagents)+len(assoc.RootJobs))
	for _, sub := range sess.Subagents {
		cJobs := assoc.BySubagent[sub.Session]
		isCol := collapsed != nil && collapsed[sub.Session]
		topNodes = append(topNodes, sessionViewMakeSubagentItem(sub, len(cJobs), isCol))
	}
	for _, jb := range assoc.RootJobs {
		topNodes = append(topNodes, sessionViewMakeJobItem(jb, sess.LastTS, 0, ""))
	}
	sortSessionTreeItems(topNodes, sortBy)

	items := make([]TuiSessionTreeItem, 0, len(sess.Subagents)+len(sess.CoordJobs))
	for i := range topNodes {
		isLastTop := i == len(topNodes)-1
		node := topNodes[i]
		node.Depth = 0
		node.IsLastSibling = isLastTop
		items = append(items, node)

		if node.Kind == sessionTreeKindSubagent && node.ChildJobCount > 0 && !node.Collapsed {
			rawChildren := assoc.BySubagent[node.ID]
			children := make([]TuiSessionTreeItem, 0, len(rawChildren))
			for _, jb := range rawChildren {
				children = append(children, sessionViewMakeJobItem(jb, sess.LastTS, 1, node.ID))
			}
			sortSessionTreeItems(children, sortBy)
			for j := range children {
				children[j].IsLastSibling = j == len(children)-1
				children[j].ParentIsLast = isLastTop
				items = append(items, children[j])
			}
		}
	}
	return items
}

// SessionViewStepScrub moves the timeline crosshair left/right by delta steps.
func SessionViewStepScrub(state *TuiSessionViewState, plotWidth, delta int) {
	if state == nil || plotWidth <= 0 {
		return
	}
	step := max(1, plotWidth/40)
	if state.ScrubCol < 0 || state.ScrubCol >= plotWidth {
		if delta < 0 {
			state.ScrubCol = plotWidth - 1
		} else {
			state.ScrubCol = 0
		}
	} else {
		state.ScrubCol += delta * step
		if state.ScrubCol < 0 {
			state.ScrubCol = 0
		} else if state.ScrubCol >= plotWidth {
			state.ScrubCol = plotWidth - 1
		}
	}
	state.ScrubPinned = true
}

func sampleSeriesAtCol(vals []float64, col, plotWidth int) (float64, bool) {
	if len(vals) == 0 || plotWidth <= 0 || col < 0 || col >= plotWidth {
		return 0, false
	}
	if len(vals) == 1 {
		return sessionFiniteNonNeg(vals[0]), true
	}
	pos := 0.0
	if plotWidth > 1 {
		pos = float64(col) * float64(len(vals)-1) / float64(plotWidth-1)
	}
	idx := jobViewClampInt(int(math.Round(pos)), 0, len(vals)-1)
	return sessionFiniteNonNeg(vals[idx]), true
}

func sampleSeriesAtTS(vals []float64, bucketTS []int64, ts int64, col, plotWidth int) (float64, bool) {
	if len(vals) == 0 || plotWidth <= 0 || col < 0 || col >= plotWidth {
		return 0, false
	}
	if len(vals) == 1 {
		return sessionFiniteNonNeg(vals[0]), true
	}
	if len(bucketTS) == len(vals) {
		// Binary search monotonically ordered bucketTS in O(log N).
		idx := sort.Search(len(bucketTS), func(i int) bool { return bucketTS[i] >= ts })
		bestIdx := idx
		if bestIdx >= len(bucketTS) {
			bestIdx = len(bucketTS) - 1
		}
		if idx > 0 {
			dCur := bucketTS[bestIdx] - ts
			if dCur < 0 {
				dCur = -dCur
			}
			dPrev := ts - bucketTS[idx-1]
			if dPrev < 0 {
				dPrev = -dPrev
			}
			if dPrev <= dCur {
				bestIdx = idx - 1
			}
		}
		return sessionFiniteNonNeg(vals[bestIdx]), true
	}
	return sampleSeriesAtCol(vals, col, plotWidth)
}

func sampleHostAtTS(vals []float64, hostStartTS int64, stepSec uint32, ts int64, col, plotWidth int) (float64, bool) {
	if len(vals) == 0 || plotWidth <= 0 || col < 0 || col >= plotWidth {
		return 0, false
	}
	if len(vals) == 1 {
		return sessionFiniteNonNeg(vals[0]), true
	}
	if hostStartTS > 0 && stepSec > 0 {
		idx := int((ts - hostStartTS) / int64(stepSec))
		idx = jobViewClampInt(idx, 0, len(vals)-1)
		return sessionFiniteNonNeg(vals[idx]), true
	}
	return sampleSeriesAtCol(vals, col, plotWidth)
}

// SessionInspectAtCol samples the synchronized session + host telemetry and
// active coord job at 0-based timeline column col in [0, plotWidth-1].
func SessionInspectAtCol(series *TuiSessionSeries, col, plotWidth int) TuiSessionInspectPoint {
	pt := sessionInspectAtColBase(series, col, plotWidth)
	if series == nil || plotWidth <= 0 || col < 0 || col >= plotWidth {
		return pt
	}
	spans := series.JobSpans
	if len(spans) > 0 {
		// Re-project to current plotWidth if spans were computed at another width.
		rawJobs := make([]LinkedCoordJob, len(spans))
		for i, sp := range spans {
			rawJobs[i] = sp.Job
		}
		spans = mapSessionJobSpans(rawJobs, series.StartTS, series.EndTS, plotWidth)
		var best *TuiSessionJobSpan
		for i := range spans {
			sp := &spans[i]
			if col >= sp.StartCol && col <= sp.EndCol {
				if best == nil || (best.State == "DONE" && sp.State != "DONE") {
					cp := *sp
					best = &cp
				}
			}
		}
		pt.ActiveJob = best
	}
	return pt
}

func sessionInspectAtColBase(series *TuiSessionSeries, col, plotWidth int) TuiSessionInspectPoint {
	pt := TuiSessionInspectPoint{Col: col}
	if series == nil || plotWidth <= 0 || col < 0 || col >= plotWidth {
		return pt
	}
	frac := 0.0
	if plotWidth > 1 {
		frac = float64(col) / float64(plotWidth-1)
	}
	pt.Timestamp = series.StartTS + int64(math.Round(frac*float64(max(int64(0), series.EndTS-series.StartTS))))
	pt.HasCost = series.HasCost
	if v, ok := sampleSeriesAtTS(series.TokensPerMin, series.BucketTS, pt.Timestamp, col, plotWidth); ok {
		pt.TokensPerMin = v
	}
	if v, ok := sampleSeriesAtTS(series.SpendPerHour, series.BucketTS, pt.Timestamp, col, plotWidth); ok {
		pt.SpendPerHour = v
	}
	if v, ok := sampleSeriesAtTS(series.SpendPerBucket, series.BucketTS, pt.Timestamp, col, plotWidth); ok {
		pt.SpendBucket = v
	}
	if v, ok := sampleHostAtTS(series.HostCPUCores, series.HostStartTS, series.HostStepSec, pt.Timestamp, col, plotWidth); ok {
		pt.HostCPU = v
		pt.HostCPUIsPct = series.HostCPUIsPct
		pt.HasHostCPU = true
	}
	if v, ok := sampleHostAtTS(series.HostMemBytes, series.HostStartTS, series.HostStepSec, pt.Timestamp, col, plotWidth); ok {
		pt.HostMemBytes = v
		pt.HasHostMem = true
	}
	if v, ok := sampleHostAtTS(series.HostPowerW, series.HostStartTS, series.HostStepSec, pt.Timestamp, col, plotWidth); ok {
		pt.HostPowerW = v
		pt.HasHostPower = true
		if series.HostHasPrice && series.HostPricePerKWh > 0 && v > 0 {
			pt.HostPowerCostPerHour = sessionFiniteNonNeg((v / 1000.0) * series.HostPricePerKWh)
			pt.HasHostPowerCost = pt.HostPowerCostPerHour > 0
			pt.HostCurrency = firstNonEmpty(series.HostCurrency, "$")
		}
	}
	return pt
}

// RedactLinkedSession returns a privacy-redacted copy of sess using r without
// mutating the original struct or slices.
func RedactLinkedSession(sess LinkedSession, r *tuiPrivacyRedactor) LinkedSession {
	if r == nil || r.level <= 0 {
		return sess
	}
	out := sess
	if out.Host != "" {
		out.Host = r.host(out.Host)
	}
	out.OwnUsage = cloneTokenUsage(sess.OwnUsage)
	out.SubagentUsage = cloneTokenUsage(sess.SubagentUsage)
	out.TotalUsage = cloneTokenUsage(sess.TotalUsage)
	if out.Session != "" {
		out.Session = r.alias("sess", out.Session)
	}
	out.Repo = r.repo(out.Repo)
	if out.Cwd != "" {
		out.Cwd = "~/" + r.alias("path", out.Cwd)
	}
	if out.Branch != "" {
		out.Branch = r.alias("branch", out.Branch)
	}
	if out.Title != "" {
		out.Title = "(redacted)"
	}
	if len(sess.LinkedPRs) > 0 {
		prs := make([]string, len(sess.LinkedPRs))
		for i, pr := range sess.LinkedPRs {
			prs[i] = r.prKey(pr)
		}
		out.LinkedPRs = prs
	}
	if len(sess.Subagents) > 0 {
		subs := make([]LinkedSubagent, len(sess.Subagents))
		for i, sub := range sess.Subagents {
			sub.Usage = cloneTokenUsage(sub.Usage)
			if sub.Session != "" {
				sub.Session = r.alias("sub", sub.Session)
			}
			if sub.Cwd != "" {
				sub.Cwd = "~/" + r.alias("path", sub.Cwd)
			}
			if sub.Repo != "" {
				sub.Repo = r.repo(sub.Repo)
			}
			subs[i] = sub
		}
		out.Subagents = subs
	}
	if len(sess.CoordJobs) > 0 {
		jobs := make([]LinkedCoordJob, len(sess.CoordJobs))
		for i, jb := range sess.CoordJobs {
			if jb.ExitCode != nil {
				c := *jb.ExitCode
				jb.ExitCode = &c
			}
			if jb.Host != "" {
				jb.Host = r.host(jb.Host)
			}
			jb.Agent = r.agentName(jb.Agent)
			jb.Repo = r.repo(jb.Repo)
			if jb.Label != "" {
				jb.Label = r.alias("job", jb.Label)
			}
			if r.level >= 2 {
				if jb.ID != "" {
					jb.ID = strings.ToUpper(r.alias("j", jb.ID))
				}
				jb.PowerCostUSD = 0
			}
			jobs[i] = jb
		}
		out.CoordJobs = jobs
	}
	if r.level >= 2 {
		out.CoordPowerCost = 0
	}
	return out
}

func redactSessionSeries(series *TuiSessionSeries, r *tuiPrivacyRedactor) *TuiSessionSeries {
	if series == nil || r == nil || r.level <= 0 {
		return series
	}
	cp := *series
	rawHost := cp.Host
	rawTarget := cp.SSHTarget
	if cp.Host != "" {
		cp.Host = r.host(cp.Host)
	}
	if cp.SSHTarget != "" {
		cp.SSHTarget = r.host(cp.SSHTarget)
	}
	if cp.SessionID != "" {
		cp.SessionID = r.alias("sess", cp.SessionID)
	}
	if cp.HostErr != "" {
		cp.HostErr = scrubRemoteHostInError(cp.HostErr, rawHost, rawTarget, cp.Host, r)
	}
	if len(series.JobSpans) > 0 {
		spans := make([]TuiSessionJobSpan, len(series.JobSpans))
		for i, sp := range series.JobSpans {
			if sp.Job.Host != "" {
				sp.Job.Host = r.host(sp.Job.Host)
			}
			sp.Job.Agent = r.agentName(sp.Job.Agent)
			sp.Job.Repo = r.repo(sp.Job.Repo)
			if sp.Job.Label != "" {
				sp.Job.Label = r.alias("job", sp.Job.Label)
			}
			if r.level >= 2 && sp.Job.ID != "" {
				sp.Job.ID = strings.ToUpper(r.alias("j", sp.Job.ID))
			}
			spans[i] = sp
		}
		cp.JobSpans = spans
	}
	return &cp
}

type sessionDataKey struct {
	session        string
	kind           string
	host           string
	repo           string
	branch         string
	model          string
	title          string
	firstTS        int64
	lastTS         int64
	ownTotal       int64
	subTotal       int64
	totTotal       int64
	ownCost        float64
	hasOwnCost     bool
	subCost        float64
	hasSubCost     bool
	totCost        float64
	hasTotCost     bool
	coordCoreSec   float64
	coordEnergyWh  float64
	coordPowerCost float64
	coordCurrency  string
	subCount       int
	jobCount       int
	ooms           int
	prCount        int
	firstSubID     string
	lastSubID      string
	firstJobID     string
	lastJobID      string
}

func makeSessionDataKey(sess LinkedSession) sessionDataKey {
	k := sessionDataKey{
		session:        sess.Session,
		kind:           sess.Kind,
		host:           sess.Host,
		repo:           sess.Repo,
		branch:         sess.Branch,
		model:          sess.Model,
		title:          sess.Title,
		firstTS:        sess.FirstTS,
		lastTS:         sess.LastTS,
		ownTotal:       sess.OwnUsage.Total(),
		subTotal:       sess.SubagentUsage.Total(),
		totTotal:       sess.TotalUsage.Total(),
		coordCoreSec:   sess.CoordCoreSec,
		coordEnergyWh:  sess.CoordEnergyWh,
		coordPowerCost: sess.CoordPowerCost,
		coordCurrency:  sess.CoordCurrency,
		subCount:       len(sess.Subagents),
		jobCount:       len(sess.CoordJobs),
		ooms:           sess.CoordOOMs,
		prCount:        len(sess.LinkedPRs),
	}
	if sess.OwnUsage.Cost != nil {
		k.hasOwnCost = true
		k.ownCost = *sess.OwnUsage.Cost
	}
	if sess.SubagentUsage.Cost != nil {
		k.hasSubCost = true
		k.subCost = *sess.SubagentUsage.Cost
	}
	if sess.TotalUsage.Cost != nil {
		k.hasTotCost = true
		k.totCost = *sess.TotalUsage.Cost
	}
	if n := len(sess.Subagents); n > 0 {
		k.firstSubID = sess.Subagents[0].Session
		k.lastSubID = sess.Subagents[n-1].Session
	}
	if n := len(sess.CoordJobs); n > 0 {
		k.firstJobID = sess.CoordJobs[0].ID
		k.lastJobID = sess.CoordJobs[n-1].ID
	}
	return k
}

type sessionSeriesKey struct {
	ptr             *TuiSessionSeries
	loaded          bool
	hasHost         bool
	hasCost         bool
	hostErr         string
	startTS         int64
	endTS           int64
	tokLen          int
	spendLen        int
	cpuLen          int
	memLen          int
	pwrLen          int
	spanLen         int
	hostEnergy      float64
	hostHasPrice    bool
	hostPricePerKWh float64
	hostCurrency    string
	hostPowerCost   float64
}

func makeSessionSeriesKey(series *TuiSessionSeries) sessionSeriesKey {
	if series == nil {
		return sessionSeriesKey{}
	}
	return sessionSeriesKey{
		ptr:             series,
		loaded:          series.Loaded,
		hasHost:         series.HasHostTelemetry,
		hasCost:         series.HasCost,
		hostErr:         series.HostErr,
		startTS:         series.StartTS,
		endTS:           series.EndTS,
		tokLen:          len(series.TokensPerMin),
		spendLen:        len(series.SpendPerHour),
		cpuLen:          len(series.HostCPUCores),
		memLen:          len(series.HostMemBytes),
		pwrLen:          len(series.HostPowerW),
		spanLen:         len(series.JobSpans),
		hostEnergy:      series.HostEnergyWh,
		hostHasPrice:    series.HostHasPrice,
		hostPricePerKWh: series.HostPricePerKWh,
		hostCurrency:    series.HostCurrency,
		hostPowerCost:   series.HostPowerCost,
	}
}

type sessionJobTrackCell struct {
	ch    rune
	state string // "", "DONE", "OOM", "FAIL"
}

type sessionCachedPanel struct {
	ruleLine string
	grid     *tuiBrailleGrid
}

type sessionBaseTreeCacheKey struct {
	data       sessionDataKey
	filterMode string
	sortMode   string
}

type sessionTreeCacheKey struct {
	baseTreeVer    uint64
	collapsedIsNil bool
	collapsedGen   uint64
	collapsedLen   int
}

type sessionBaseRedactedCacheKey struct {
	data     sessionDataKey
	series   sessionSeriesKey
	host     string
	privacy  int
	redactor *tuiPrivacyRedactor
}

type sessionRedactedTreeCacheKey struct {
	baseRedactedVer uint64
	baseTreeVer     uint64
	collapsedIsNil  bool
	collapsedGen    uint64
	collapsedLen    int
}

type sessionRedactedExpandedCacheKey struct {
	baseRedactedVer uint64
	expandedSubID   string
}

type sessionHeaderCacheKey struct {
	baseRedactedVer uint64
	width           int
	palColor        bool
	privacy         int
}

type sessionTelCacheKey struct {
	baseRedactedVer uint64
	displayHost     string
	isRemote        bool
	width           int
	maxH            int
	palColor        bool
	metric          string
	hostExpanded    bool
	showInspect     bool
	privacy         int
}

type sessionTreePanelCacheKey struct {
	redactedTreeVer uint64
	baseRedactedVer uint64
	width           int
	treeH           int
	palColor        bool
	privacy         int
	cursor          int
	scroll          int
	expandedID      string
}

type tuiSessionViewCache struct {
	// Sub-cache A1: O(N*M) job-to-subagent attribution.
	assocOK       bool
	assocKey      sessionDataKey
	assoc         TuiSubagentJobMap
	autoCollapsed map[string]bool

	// Sub-cache A2a: sorted base tree nodes & per-node sorted children (independent of CollapsedSubs).
	baseTreeOK        bool
	baseTreeKey       sessionBaseTreeCacheKey
	baseFlat          []TuiSessionTreeItem // used for jobs/oom filters
	baseTopNodes      []TuiSessionTreeItem // used for all/subagents filters
	baseChildrenByIdx [][]TuiSessionTreeItem
	baseMaxSubTok     int64
	baseTreeVer       uint64

	// Sub-cache A2b: materialized unredacted tree items (fast linear pass on Space).
	treeOK        bool
	treeKey       sessionTreeCacheKey
	collapsedSnap map[string]bool
	treeItems     []TuiSessionTreeItem
	maxSubTok     int64
	treeVer       uint64

	// Sub-cache A3a: privacy-redacted session, series, and host (independent of tree fold & ExpandedSubID).
	baseRedactedOK    bool
	baseRedactedKey   sessionBaseRedactedCacheKey
	baseRedactor      *tuiPrivacyRedactor
	origSubToRedacted map[string]string
	hasUnlabeledJob   bool
	rHost             string
	rSess             LinkedSession
	rSeries           *TuiSessionSeries
	baseRedactedVer   uint64

	// Sub-cache A3b: privacy-redacted base tree & materialized tree items (independent of ExpandedSubID).
	rBaseTreeOK              bool
	rBaseTreeBaseRedactedVer uint64
	rBaseTreeBaseVer         uint64
	rBaseFlat                []TuiSessionTreeItem
	rBaseTopNodes            []TuiSessionTreeItem
	rBaseChildrenByIdx       [][]TuiSessionTreeItem

	rTreeOK            bool
	rTreeKey           sessionRedactedTreeCacheKey
	rTreeCollapsedSnap map[string]bool
	rTreeItems         []TuiSessionTreeItem
	redactedTreeVer    uint64

	// Sub-cache A3c: privacy-redacted expanded inline card target & child jobs (only rebuilt on Enter).
	rExpandedOK       bool
	rExpandedKey      sessionRedactedExpandedCacheKey
	rExpandedID       string
	rExpandedChildren []LinkedCoordJob

	// Sub-cache B0: pre-fitted header lines (keyed on baseRedactedVer; unaffected by Enter/Space).
	headerOK    bool
	headerKey   sessionHeaderCacheKey
	headerLines []string

	// Sub-cache B1: pre-computed telemetry Braille grids, job span track, and O(1) span lookup
	// (keyed on baseRedactedVer; unaffected by Enter/Space unless maxH changes).
	telOK            bool
	telKey           sessionTelCacheKey
	telVer           uint64
	telLoading       bool
	telStaticLines   []string // used when loading
	telCompact       bool
	telShowJobTrk    bool
	telShowInspect   bool
	telGraphTopRel   int
	telGraphBotRel   int
	telPrimary       sessionCachedPanel
	telPrimaryStatic []string // used when spend metric has no cost data
	telHostPanels    []sessionCachedPanel
	telHostErrLines  []string // used when host telemetry unavailable/errored
	telTrackCells    []sessionJobTrackCell
	telTrackIdle     string
	telJobLegend     string
	telSpanAtCol     []*TuiSessionJobSpan

	// Sub-cache B2: last stamped telemetry band (reused in 0 us on Up/Down cursor movement!).
	lastTelOK     bool
	lastTelVer    uint64
	lastTelCol    int
	lastTelPinned bool
	lastTelLines  []string

	// Sub-cache C: pre-fitted visible tree box (reused in 0 us on mouse scrub!).
	treePanelOK     bool
	treePanelKey    sessionTreePanelCacheKey
	treePanelLines  []string
	treePanelStart  int
	treePanelVis    int
	treePanelRowMap []int
	treePanelFirst  int
	treePanelCursor int
	treePanelScroll int
}

func mapsEqualBool(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func cloneBoolMap(m map[string]bool) map[string]bool {
	cp := make(map[string]bool, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

func (c *tuiSessionViewCache) getAssoc(sess LinkedSession) (TuiSubagentJobMap, map[string]bool) {
	dk := makeSessionDataKey(sess)
	if c.assocOK && c.assocKey == dk {
		return c.assoc, c.autoCollapsed
	}
	assoc := AssociateSessionJobsToSubagents(sess)
	var autoCol map[string]bool
	nestedJobs := len(sess.CoordJobs) - len(assoc.RootJobs)
	if nestedJobs > sessionTreeAutoCollapseThreshold {
		autoCol = make(map[string]bool, len(assoc.BySubagent))
		for subID, jobs := range assoc.BySubagent {
			if len(jobs) > 0 {
				autoCol[subID] = true
			}
		}
	}
	c.assocOK = true
	c.assocKey = dk
	c.assoc = assoc
	c.autoCollapsed = autoCol
	return assoc, autoCol
}

func (c *tuiSessionViewCache) resolveCollapseParams(st *TuiSessionViewState, autoCol map[string]bool) (filterMode, sortMode string, effCollapsed map[string]bool, collapsedIsNil bool, collapsedGen uint64) {
	filterMode = "all"
	sortMode = "cost"
	collapsedIsNil = true
	if st != nil {
		filterMode = normalizeSessionFilterMode(st.FilterMode)
		sortMode = normalizeSessionSortMode(st.SortMode)
		if st.CollapsedSubs != nil {
			effCollapsed = st.CollapsedSubs
			collapsedIsNil = false
			collapsedGen = st.collapseGen
		} else {
			effCollapsed = autoCol
		}
	} else {
		effCollapsed = autoCol
	}
	return filterMode, sortMode, effCollapsed, collapsedIsNil, collapsedGen
}

func (c *tuiSessionViewCache) getBaseTree(sess LinkedSession, assoc TuiSubagentJobMap, filterMode, sortMode string) uint64 {
	bKey := sessionBaseTreeCacheKey{
		data:       c.assocKey,
		filterMode: filterMode,
		sortMode:   sortMode,
	}
	if c.baseTreeOK && c.baseTreeKey == bKey {
		return c.baseTreeVer
	}

	c.baseFlat = nil
	c.baseTopNodes = nil
	c.baseChildrenByIdx = nil
	maxSubTok := int64(1)

	switch filterMode {
	case "jobs", "oom":
		items := make([]TuiSessionTreeItem, 0, len(sess.CoordJobs))
		for i, jb := range sess.CoordJobs {
			state := sessionJobState(jb)
			if filterMode == "oom" && state == "DONE" {
				continue
			}
			owner := assoc.JobOwner[linkedCoordJobKey(jb, i)]
			items = append(items, sessionViewMakeJobItem(jb, sess.LastTS, 0, owner))
		}
		sortSessionTreeItems(items, sortMode)
		if len(items) > 0 {
			items[len(items)-1].IsLastSibling = true
		}
		c.baseFlat = items
	case "subagents":
		topNodes := make([]TuiSessionTreeItem, 0, len(sess.Subagents))
		for _, sub := range sess.Subagents {
			cJobs := assoc.BySubagent[sub.Session]
			it := sessionViewMakeSubagentItem(sub, len(cJobs), false)
			if it.Tokens > maxSubTok {
				maxSubTok = it.Tokens
			}
			topNodes = append(topNodes, it)
		}
		sortSessionTreeItems(topNodes, sortMode)
		if len(topNodes) > 0 {
			topNodes[len(topNodes)-1].IsLastSibling = true
		}
		c.baseTopNodes = topNodes
	default: // "all"
		topNodes := make([]TuiSessionTreeItem, 0, len(sess.Subagents)+len(assoc.RootJobs))
		for _, sub := range sess.Subagents {
			cJobs := assoc.BySubagent[sub.Session]
			it := sessionViewMakeSubagentItem(sub, len(cJobs), false)
			if it.Tokens > maxSubTok {
				maxSubTok = it.Tokens
			}
			topNodes = append(topNodes, it)
		}
		for _, jb := range assoc.RootJobs {
			topNodes = append(topNodes, sessionViewMakeJobItem(jb, sess.LastTS, 0, ""))
		}
		sortSessionTreeItems(topNodes, sortMode)
		childrenByIdx := make([][]TuiSessionTreeItem, len(topNodes))
		for i := range topNodes {
			isLastTop := i == len(topNodes)-1
			topNodes[i].Depth = 0
			topNodes[i].IsLastSibling = isLastTop
			if topNodes[i].Kind == sessionTreeKindSubagent && topNodes[i].ChildJobCount > 0 {
				rawChildren := assoc.BySubagent[topNodes[i].ID]
				children := make([]TuiSessionTreeItem, 0, len(rawChildren))
				for _, jb := range rawChildren {
					children = append(children, sessionViewMakeJobItem(jb, sess.LastTS, 1, topNodes[i].ID))
				}
				sortSessionTreeItems(children, sortMode)
				for j := range children {
					children[j].IsLastSibling = j == len(children)-1
					children[j].ParentIsLast = isLastTop
				}
				childrenByIdx[i] = children
			}
		}
		c.baseTopNodes = topNodes
		c.baseChildrenByIdx = childrenByIdx
	}

	c.baseTreeOK = true
	c.baseTreeKey = bKey
	c.baseMaxSubTok = maxSubTok
	c.baseTreeVer++
	return c.baseTreeVer
}

func (c *tuiSessionViewCache) materializeTree(filterMode string, effCollapsed map[string]bool) []TuiSessionTreeItem {
	switch filterMode {
	case "jobs", "oom":
		return c.baseFlat
	case "subagents":
		items := make([]TuiSessionTreeItem, len(c.baseTopNodes))
		for i := range c.baseTopNodes {
			it := c.baseTopNodes[i]
			if it.ChildJobCount > 0 {
				it.Collapsed = effCollapsed != nil && effCollapsed[it.ID]
			}
			items[i] = it
		}
		return items
	default: // "all"
		totalLen := len(c.baseTopNodes)
		for i := range c.baseTopNodes {
			if c.baseTopNodes[i].Kind == sessionTreeKindSubagent && c.baseTopNodes[i].ChildJobCount > 0 {
				if effCollapsed == nil || !effCollapsed[c.baseTopNodes[i].ID] {
					if i < len(c.baseChildrenByIdx) {
						totalLen += len(c.baseChildrenByIdx[i])
					}
				}
			}
		}
		items := make([]TuiSessionTreeItem, 0, totalLen)
		for i := range c.baseTopNodes {
			node := c.baseTopNodes[i]
			if node.Kind == sessionTreeKindSubagent && node.ChildJobCount > 0 {
				isCol := effCollapsed != nil && effCollapsed[node.ID]
				node.Collapsed = isCol
				items = append(items, node)
				if !isCol && i < len(c.baseChildrenByIdx) && len(c.baseChildrenByIdx[i]) > 0 {
					items = append(items, c.baseChildrenByIdx[i]...)
				}
			} else {
				items = append(items, node)
			}
		}
		return items
	}
}

func (c *tuiSessionViewCache) getTree(sess LinkedSession, st *TuiSessionViewState) ([]TuiSessionTreeItem, int64, TuiSubagentJobMap, uint64) {
	assoc, autoCol := c.getAssoc(sess)
	filterMode, sortMode, effCollapsed, collapsedIsNil, collapsedGen := c.resolveCollapseParams(st, autoCol)
	baseTreeVer := c.getBaseTree(sess, assoc, filterMode, sortMode)

	key := sessionTreeCacheKey{
		baseTreeVer:    baseTreeVer,
		collapsedIsNil: collapsedIsNil,
		collapsedGen:   collapsedGen,
		collapsedLen:   len(effCollapsed),
	}
	if c.treeOK && c.treeKey == key {
		if collapsedIsNil || (collapsedGen > 0) || mapsEqualBool(c.collapsedSnap, effCollapsed) {
			return c.treeItems, c.maxSubTok, assoc, c.treeVer
		}
	}

	items := c.materializeTree(filterMode, effCollapsed)
	var snap map[string]bool
	if !collapsedIsNil && collapsedGen == 0 {
		snap = cloneBoolMap(effCollapsed)
	}
	c.treeOK = true
	c.treeKey = key
	c.collapsedSnap = snap
	c.treeItems = items
	c.maxSubTok = c.baseMaxSubTok
	c.treeVer++
	return items, c.maxSubTok, assoc, c.treeVer
}

func (c *tuiSessionViewCache) getBaseRedacted(sess LinkedSession, series *TuiSessionSeries, host string, st *TuiSessionViewState) (rHost string, rSess LinkedSession, rSeries *TuiSessionSeries, baseRedactedVer uint64) {
	_, _ = c.getAssoc(sess)
	privacy := 0
	var redactor *tuiPrivacyRedactor
	if st != nil {
		privacy = st.Privacy
		redactor = st.redactor
	}
	bKey := sessionBaseRedactedCacheKey{
		data:     c.assocKey,
		series:   makeSessionSeriesKey(series),
		host:     host,
		privacy:  privacy,
		redactor: redactor,
	}
	if c.baseRedactedOK && c.baseRedactedKey == bKey {
		return c.rHost, c.rSess, c.rSeries, c.baseRedactedVer
	}

	outHost := host
	outSess := sess
	outSeries := series
	var usedRedactor *tuiPrivacyRedactor
	var origSubMap map[string]string
	hasUnlabeled := false

	if privacy > 0 {
		r := redactor
		if r == nil {
			r = newTuiPrivacyRedactor(privacy)
		}
		usedRedactor = r
		if outHost != "" {
			outHost = r.host(outHost)
		}
		origSess := outSess
		outSess = RedactLinkedSession(outSess, r)
		outSeries = redactSessionSeries(outSeries, r)
		if len(origSess.Subagents) > 0 {
			origSubMap = make(map[string]string, len(origSess.Subagents))
			for i, origSub := range origSess.Subagents {
				if i < len(outSess.Subagents) {
					if _, exists := origSubMap[origSub.Session]; !exists {
						origSubMap[origSub.Session] = outSess.Subagents[i].Session
					}
				}
			}
		}
		for i := range origSess.CoordJobs {
			if origSess.CoordJobs[i].Label == "" && origSess.CoordJobs[i].ID != "" {
				hasUnlabeled = true
				break
			}
		}
	}

	c.baseRedactedOK = true
	c.baseRedactedKey = bKey
	c.baseRedactor = usedRedactor
	c.origSubToRedacted = origSubMap
	c.hasUnlabeledJob = hasUnlabeled
	c.rHost = outHost
	c.rSess = outSess
	c.rSeries = outSeries
	c.baseRedactedVer++
	return outHost, outSess, outSeries, c.baseRedactedVer
}

func (c *tuiSessionViewCache) getRedactedTree(sess LinkedSession, st *TuiSessionViewState, baseRedactedVer uint64) ([]TuiSessionTreeItem, int64, uint64) {
	assoc, autoCol := c.getAssoc(sess)
	filterMode, sortMode, effCollapsed, collapsedIsNil, collapsedGen := c.resolveCollapseParams(st, autoCol)
	baseTreeVer := c.getBaseTree(sess, assoc, filterMode, sortMode)

	rKey := sessionRedactedTreeCacheKey{
		baseRedactedVer: baseRedactedVer,
		baseTreeVer:     baseTreeVer,
		collapsedIsNil:  collapsedIsNil,
		collapsedGen:    collapsedGen,
		collapsedLen:    len(effCollapsed),
	}
	if c.rTreeOK && c.rTreeKey == rKey {
		if collapsedIsNil || (collapsedGen > 0) || mapsEqualBool(c.rTreeCollapsedSnap, effCollapsed) {
			return c.rTreeItems, c.baseMaxSubTok, c.redactedTreeVer
		}
	}

	privacy := 0
	if st != nil {
		privacy = st.Privacy
	}

	var outItems []TuiSessionTreeItem
	if privacy <= 0 {
		outItems, _, _, _ = c.getTree(sess, st)
	} else if c.hasUnlabeledJob {
		// Preserve exact alias assignment order when jobs have empty labels.
		items, _, _, _ := c.getTree(sess, st)
		outItems = redactSessionTreeItems(items, c.baseRedactor)
	} else {
		// All job labels are already registered in c.baseRedactor via RedactLinkedSession,
		// so top nodes & per-subagent children can be redacted once and reused across Space toggles.
		if !c.rBaseTreeOK || c.rBaseTreeBaseRedactedVer != baseRedactedVer || c.rBaseTreeBaseVer != baseTreeVer {
			c.rBaseTreeOK = true
			c.rBaseTreeBaseRedactedVer = baseRedactedVer
			c.rBaseTreeBaseVer = baseTreeVer
			c.rBaseFlat = nil
			c.rBaseTopNodes = nil
			c.rBaseChildrenByIdx = nil
			switch filterMode {
			case "jobs", "oom":
				c.rBaseFlat = redactSessionTreeItems(c.baseFlat, c.baseRedactor)
			case "subagents":
				c.rBaseTopNodes = redactSessionTreeItems(c.baseTopNodes, c.baseRedactor)
			default: // "all"
				c.rBaseTopNodes = redactSessionTreeItems(c.baseTopNodes, c.baseRedactor)
				c.rBaseChildrenByIdx = make([][]TuiSessionTreeItem, len(c.baseTopNodes))
			}
		}
		switch filterMode {
		case "jobs", "oom":
			outItems = c.rBaseFlat
		case "subagents":
			outItems = make([]TuiSessionTreeItem, len(c.rBaseTopNodes))
			for i := range c.rBaseTopNodes {
				it := c.rBaseTopNodes[i]
				if it.ChildJobCount > 0 {
					it.Collapsed = effCollapsed != nil && effCollapsed[c.baseTopNodes[i].ID]
				}
				outItems[i] = it
			}
		default: // "all"
			totalLen := len(c.rBaseTopNodes)
			for i := range c.rBaseTopNodes {
				if c.rBaseTopNodes[i].Kind == sessionTreeKindSubagent && c.rBaseTopNodes[i].ChildJobCount > 0 {
					if effCollapsed == nil || !effCollapsed[c.baseTopNodes[i].ID] {
						if i < len(c.baseChildrenByIdx) {
							totalLen += len(c.baseChildrenByIdx[i])
						}
					}
				}
			}
			outItems = make([]TuiSessionTreeItem, 0, totalLen)
			for i := range c.rBaseTopNodes {
				node := c.rBaseTopNodes[i]
				if node.Kind == sessionTreeKindSubagent && node.ChildJobCount > 0 {
					isCol := effCollapsed != nil && effCollapsed[c.baseTopNodes[i].ID]
					node.Collapsed = isCol
					outItems = append(outItems, node)
					if !isCol && i < len(c.baseChildrenByIdx) && len(c.baseChildrenByIdx[i]) > 0 {
						rChildren := c.rBaseChildrenByIdx[i]
						if rChildren == nil {
							rChildren = redactSessionTreeItems(c.baseChildrenByIdx[i], c.baseRedactor)
							c.rBaseChildrenByIdx[i] = rChildren
						}
						outItems = append(outItems, rChildren...)
					}
				} else {
					outItems = append(outItems, node)
				}
			}
		}
	}

	var snap map[string]bool
	if !collapsedIsNil && collapsedGen == 0 {
		snap = cloneBoolMap(effCollapsed)
	}
	c.rTreeOK = true
	c.rTreeKey = rKey
	c.rTreeCollapsedSnap = snap
	c.rTreeItems = outItems
	c.redactedTreeVer++
	return outItems, c.baseMaxSubTok, c.redactedTreeVer
}

func (c *tuiSessionViewCache) getRedactedExpanded(sess LinkedSession, st *TuiSessionViewState, baseRedactedVer uint64) (string, []LinkedCoordJob) {
	expandedID := ""
	privacy := 0
	if st != nil {
		expandedID = st.ExpandedSubID
		privacy = st.Privacy
	}
	eKey := sessionRedactedExpandedCacheKey{
		baseRedactedVer: baseRedactedVer,
		expandedSubID:   expandedID,
	}
	if c.rExpandedOK && c.rExpandedKey == eKey {
		return c.rExpandedID, c.rExpandedChildren
	}

	outExpandedID := expandedID
	var outChildren []LinkedCoordJob
	if expandedID != "" {
		assoc, _ := c.getAssoc(sess)
		rawChildren := assoc.BySubagent[expandedID]
		if privacy > 0 && c.baseRedactor != nil {
			if mapped, ok := c.origSubToRedacted[expandedID]; ok {
				outExpandedID = mapped
			}
			if len(rawChildren) > 0 {
				outChildren = redactLinkedCoordJobs(rawChildren, c.baseRedactor)
			}
		} else {
			outChildren = rawChildren
		}
	}

	c.rExpandedOK = true
	c.rExpandedKey = eKey
	c.rExpandedID = outExpandedID
	c.rExpandedChildren = outChildren
	return outExpandedID, outChildren
}

func sessionFitFinalizeLine(line string, width, privacy int) string {
	if privacy >= 2 {
		line = tuiMaskMoneyLine(line)
	}
	return tuiFit(line, width)
}

func (c *tuiSessionViewCache) getHeader(sess LinkedSession, series *TuiSessionSeries, host string, width, privacy int, pal tuiPalette, baseRedactedVer uint64) []string {
	hk := sessionHeaderCacheKey{
		baseRedactedVer: baseRedactedVer,
		width:           width,
		palColor:        pal.color,
		privacy:         privacy,
	}
	if c.headerOK && c.headerKey == hk {
		return c.headerLines
	}
	raw := sessionViewRenderHeader(sess, series, host, width, privacy, pal)
	fitted := make([]string, len(raw))
	for i, l := range raw {
		fitted[i] = sessionFitFinalizeLine(l, width, privacy)
	}
	c.headerOK = true
	c.headerKey = hk
	c.headerLines = fitted
	return fitted
}

func (c *tuiSessionViewCache) renderTelemetry(sess LinkedSession, series *TuiSessionSeries, displayHost string, isRemote bool, width, maxH int, st *TuiSessionViewState, pal tuiPalette, baseRedactedVer uint64) ([]string, int, int) {
	if maxH < 2 {
		return nil, -1, -1
	}
	compact := width < 76
	cursorCol := -1
	if st.ScrubCol >= 0 && st.ScrubCol < width {
		cursorCol = st.ScrubCol
	}
	hasJobs := len(sess.CoordJobs) > 0
	showInspect := (cursorCol >= 0 && maxH >= 4) || (!compact && hasJobs && maxH >= 10)

	tk := sessionTelCacheKey{
		baseRedactedVer: baseRedactedVer,
		displayHost:     displayHost,
		isRemote:        isRemote,
		width:           width,
		maxH:            maxH,
		palColor:        pal.color,
		metric:          st.Metric,
		hostExpanded:    st.HostExpanded,
		showInspect:     showInspect,
		privacy:         st.Privacy,
	}
	if !c.telOK || c.telKey != tk {
		c.rebuildTelemetryCache(sess, series, displayHost, isRemote, width, maxH, st, pal, tk)
	}
	if c.telLoading {
		return c.telStaticLines, -1, -1
	}

	if c.lastTelOK && c.lastTelVer == c.telVer && c.lastTelCol == cursorCol && c.lastTelPinned == st.ScrubPinned {
		return c.lastTelLines, c.telGraphTopRel, c.telGraphBotRel
	}

	out := make([]string, 0, maxH)
	out = append(out, c.telPrimary.ruleLine)
	if len(c.telPrimaryStatic) > 0 {
		out = append(out, c.telPrimaryStatic...)
	} else if c.telPrimary.grid != nil {
		out = append(out, c.telPrimary.grid.RenderWithCursor(cursorCol)...)
	}
	if c.telShowJobTrk {
		if cursorCol < 0 {
			out = append(out, c.telTrackIdle)
		} else {
			out = append(out, renderSessionJobTrackCells(c.telTrackCells, cursorCol, pal))
		}
	}
	if c.telShowInspect {
		if cursorCol >= 0 {
			pt := sessionInspectAtColBase(series, cursorCol, width)
			if cursorCol < len(c.telSpanAtCol) && c.telSpanAtCol[cursorCol] != nil {
				cp := *c.telSpanAtCol[cursorCol]
				pt.ActiveJob = &cp
			}
			line := sessionViewFormatInspectLine(pt, st.ScrubPinned, st.Privacy, c.telCompact, pal)
			out = append(out, sessionFitFinalizeLine(line, width, st.Privacy))
		} else {
			out = append(out, c.telJobLegend)
		}
	}
	for _, hp := range c.telHostPanels {
		out = append(out, hp.ruleLine)
		if hp.grid != nil {
			out = append(out, hp.grid.RenderWithCursor(cursorCol)...)
		}
	}
	if len(c.telHostErrLines) > 0 {
		out = append(out, c.telHostErrLines...)
	}
	if len(out) > maxH {
		out = out[:maxH]
	}

	c.lastTelOK = true
	c.lastTelVer = c.telVer
	c.lastTelCol = cursorCol
	c.lastTelPinned = st.ScrubPinned
	c.lastTelLines = out
	return out, c.telGraphTopRel, c.telGraphBotRel
}

func (c *tuiSessionViewCache) rebuildTelemetryCache(sess LinkedSession, series *TuiSessionSeries, displayHost string, isRemote bool, width, maxH int, st *TuiSessionViewState, pal tuiPalette, tk sessionTelCacheKey) {
	c.telOK = true
	c.telKey = tk
	c.telVer++
	c.lastTelOK = false
	c.telPrimaryStatic = nil
	c.telHostPanels = nil
	c.telHostErrLines = nil
	c.telTrackCells = nil
	c.telTrackIdle = ""
	c.telJobLegend = ""
	c.telSpanAtCol = nil
	c.telGraphTopRel = -1
	c.telGraphBotRel = -1

	if series == nil || !series.Loaded {
		c.telLoading = true
		out := make([]string, 0, min(3, maxH))
		ruleRight := "loading..."
		loadingText := "Loading session telemetry..."
		if isRemote {
			h := strings.TrimSpace(displayHost)
			if h == "" {
				h = "remote host"
			}
			ruleRight = "fetching remote bedside..."
			loadingText = fmt.Sprintf("Loading remote bedside telemetry from %s...", h)
		}
		out = append(out, sessionFitFinalizeLine(tuiSectionRule("session telemetry", ruleRight, width, pal.color), width, st.Privacy))
		msg := pal.dim + loadingText + pal.reset
		pad := max(0, (width-tuiVisibleWidth(msg))/2)
		out = append(out, sessionFitFinalizeLine(strings.Repeat(" ", pad)+msg, width, st.Privacy))
		c.telStaticLines = out
		return
	}
	c.telLoading = false
	c.telStaticLines = nil

	compact := width < 76
	c.telCompact = compact

	spans := mapSessionJobSpans(sess.CoordJobs, series.StartTS, series.EndTS, width)
	hasJobs := len(spans) > 0
	hasHost := series.HasHostTelemetry
	showRemoteHostErr := isRemote && !hasHost && strings.TrimSpace(series.HostErr) != ""

	// Precompute O(1) active-job lookup by column (prefers series.JobSpans when present, else spans).
	spanAtCol := make([]*TuiSessionJobSpan, width)
	fillSpanLookup := func(src []TuiSessionJobSpan) {
		for i := range src {
			sp := src[i]
			c1 := jobViewClampInt(sp.StartCol, 0, width-1)
			c2 := jobViewClampInt(sp.EndCol, c1, width-1)
			for x := c1; x <= c2; x++ {
				if spanAtCol[x] == nil || (spanAtCol[x].State == "DONE" && sp.State != "DONE") {
					cp := sp
					spanAtCol[x] = &cp
				}
			}
		}
	}
	if len(series.JobSpans) > 0 {
		rawJobs := make([]LinkedCoordJob, len(series.JobSpans))
		for i, sp := range series.JobSpans {
			rawJobs[i] = sp.Job
		}
		fillSpanLookup(mapSessionJobSpans(rawJobs, series.StartTS, series.EndTS, width))
	}
	if len(spans) > 0 {
		fillSpanLookup(spans)
	}
	c.telSpanAtCol = spanAtCol

	showJobTrack := hasJobs && maxH >= 5
	showInspect := tk.showInspect
	c.telShowJobTrk = showJobTrack
	c.telShowInspect = showInspect

	extraRows := 0
	if showJobTrack {
		extraRows++
	}
	if showInspect {
		extraRows++
	}
	showHostErr := !hasHost && strings.TrimSpace(series.HostErr) != "" && maxH-extraRows >= 4
	remoteHostErrRows := 0
	if showHostErr {
		if showRemoteHostErr && maxH-extraRows >= 6 {
			remoteHostErrRows = 2
			extraRows += 2
		} else {
			if showRemoteHostErr {
				remoteHostErrRows = 1
			}
			extraRows++
		}
	}

	hostMode := 0
	if hasHost {
		hostPanels := 0
		if len(series.HostCPUCores) > 0 {
			hostPanels++
		}
		if len(series.HostMemBytes) > 0 {
			hostPanels++
		}
		if len(series.HostPowerW) > 0 {
			hostPanels++
		}
		if st.HostExpanded && !compact && hostPanels >= 2 && maxH-extraRows >= 4+hostPanels*3 {
			hostMode = 2
		} else if maxH-extraRows >= 6 {
			hostMode = 1
		}
	}

	availGraphs := maxH - extraRows
	var g1H, hostSingleH int
	switch hostMode {
	case 2:
		g1H = jobViewClampInt(availGraphs/3-1, 2, 5)
	case 1:
		hostSingleH = jobViewClampInt((availGraphs-2)/3, 2, 4)
		g1H = jobViewClampInt(availGraphs-hostSingleH-2, 2, 6)
	default:
		g1H = jobViewClampInt(availGraphs-1, 1, 6)
	}

	var primaryVals []float64
	var primaryTop float64
	var primaryTitle, primaryRight string
	var primaryGrad tuiGrad

	if st.Metric == "spend" {
		primaryGrad = tuiGradSpend
		primaryVals = series.SpendPerHour
		primaryTop = tuiNiceTop(math.Max(series.PeakSpendPerHour, 0.01))
		if !series.HasCost {
			primaryTitle = "token spend (unpriced)"
			primaryRight = "c:tokens"
		} else {
			primaryTitle = "token spend ($/h)"
			pkStr := sessionViewFmtRateCost(series.PeakSpendPerHour, st.Privacy)
			topStr := sessionViewFmtAxisCost(primaryTop, st.Privacy)
			if compact {
				primaryRight = fmt.Sprintf("pk %s · c:tok", pkStr)
			} else {
				primaryRight = fmt.Sprintf("peak %s · c:tokens · [/] scrub · top %s", pkStr, topStr)
			}
		}
	} else {
		primaryGrad = tuiGradTrend
		primaryVals = series.TokensPerMin
		primaryTop = tuiNiceTop(math.Max(series.PeakTokensPerMin, 1))
		primaryTitle = "tokens / min"
		pkStr := sessionViewFmtTokenRate(series.PeakTokensPerMin)
		topStr := sessionViewFmtTokenAxis(primaryTop)
		if compact {
			primaryRight = fmt.Sprintf("pk %s · c:tok$", pkStr)
		} else {
			primaryRight = fmt.Sprintf("peak %s · c:tok$ · [/] scrub · top %s", pkStr, topStr)
		}
	}

	rowCount := 0
	c.telPrimary = sessionCachedPanel{
		ruleLine: sessionFitFinalizeLine(tuiSectionRule(primaryTitle, primaryRight, width, pal.color), width, st.Privacy),
	}
	rowCount++ // rule
	if st.Metric == "spend" && !series.HasCost {
		msg := pal.dim + "No token cost data for this session (unpriced model) — press c for tokens/min" + pal.reset
		if compact {
			msg = pal.dim + "Unpriced session (c:tokens)" + pal.reset
		}
		blank := strings.Repeat(" ", width)
		c.telPrimaryStatic = make([]string, g1H)
		for i := 0; i < g1H; i++ {
			if i == g1H/2 {
				c.telPrimaryStatic[i] = sessionFitFinalizeLine(" "+msg, width, st.Privacy)
			} else {
				c.telPrimaryStatic[i] = blank
			}
		}
		rowCount += g1H
		c.telGraphTopRel, c.telGraphBotRel = -1, -1
	} else {
		c.telPrimary.grid = buildBrailleGrid(primaryVals, primaryTop, width, g1H, primaryGrad, pal.color)
		c.telGraphTopRel = rowCount
		rowCount += g1H
		c.telGraphBotRel = rowCount - 1
	}

	if showJobTrack {
		c.telTrackCells = buildSessionJobTrackCells(spans, width)
		c.telTrackIdle = renderSessionJobTrackCells(c.telTrackCells, -1, pal)
		rowCount++
		c.telGraphBotRel = rowCount - 1
	}
	if showInspect {
		c.telJobLegend = sessionFitFinalizeLine(sessionViewRenderJobLegend(spans, width, pal), width, st.Privacy)
		rowCount++
	}

	if hostMode == 1 {
		hostVals, hostTop, hostGrad, hostTitle, hostRight := sessionViewPrimaryHostSpec(series, compact)
		if len(hostVals) > 0 && rowCount+2 <= maxH {
			rem := maxH - rowCount
			hH := min(hostSingleH, max(1, rem-1))
			c.telHostPanels = append(c.telHostPanels, sessionCachedPanel{
				ruleLine: sessionFitFinalizeLine(tuiSectionRule(hostTitle, hostRight, width, pal.color), width, st.Privacy),
				grid:     buildBrailleGrid(hostVals, hostTop, width, hH, hostGrad, pal.color),
			})
			rowCount += 1 + hH
			c.telGraphBotRel = rowCount - 1
		}
	} else if hostMode == 2 {
		type hSpec struct {
			title string
			right string
			vals  []float64
			top   float64
			grad  tuiGrad
		}
		var specs []hSpec
		if len(series.HostCPUCores) > 0 {
			if series.HostCPUIsPct {
				top := tuiNiceTop(math.Max(series.HostCPUMax, 1))
				if series.HostCPUMax <= 100 && top > 100 {
					top = 100
				}
				specs = append(specs, hSpec{
					title: "host cpu % (bedside)",
					right: fmt.Sprintf("max %.1f%% · top %s%% · g:compact", series.HostCPUMax, jobViewFmtAxisNum(top)),
					vals:  series.HostCPUCores,
					top:   top,
					grad:  tuiGradCPU,
				})
			} else {
				top := tuiNiceTop(math.Max(series.HostCPUMax, 0.5))
				specs = append(specs, hSpec{
					title: "host cpu cores (bedside)",
					right: fmt.Sprintf("max %.2fc · top %sc · g:compact", series.HostCPUMax, jobViewFmtAxisNum(top)),
					vals:  series.HostCPUCores,
					top:   top,
					grad:  tuiGradCPU,
				})
			}
		}
		if len(series.HostMemBytes) > 0 {
			topB := jobViewNiceTopBytes(series.HostMemMaxBytes)
			specs = append(specs, hSpec{
				title: "host memory (bedside)",
				right: fmt.Sprintf("peak %s · top %s", jobViewFmtBytesFloat(series.HostMemMaxBytes), jobViewFmtBytesFloat(topB)),
				vals:  series.HostMemBytes,
				top:   topB,
				grad:  tuiGradMem,
			})
		}
		if len(series.HostPowerW) > 0 {
			topW := tuiNiceTop(math.Max(series.HostPowerMaxW, 1))
			rNote := fmt.Sprintf("max %.1fW · top %sW", series.HostPowerMaxW, jobViewFmtAxisNum(topW))
			if series.HostEnergyWh > 0 {
				if pwrCost, pwrCur, ok := sessionSeriesHostPowerCost(series); ok {
					rNote = fmt.Sprintf("max %.1fW · %.1fWh · pwr %s · top %sW", series.HostPowerMaxW, series.HostEnergyWh, sessionViewFmtPowerCost(pwrCost, pwrCur, st.Privacy), jobViewFmtAxisNum(topW))
				} else {
					rNote = fmt.Sprintf("max %.1fW · %.1fWh · top %sW", series.HostPowerMaxW, series.HostEnergyWh, jobViewFmtAxisNum(topW))
				}
			}
			specs = append(specs, hSpec{
				title: "host power W (bedside)",
				right: rNote,
				vals:  series.HostPowerW,
				top:   topW,
				grad:  tuiGradPower,
			})
		}
		rem := maxH - rowCount
		if len(specs) > 0 && rem >= len(specs)*2 {
			eachH := max(1, (rem-len(specs))/len(specs))
			for _, sp := range specs {
				if rowCount+2 > maxH {
					break
				}
				hH := min(eachH, maxH-rowCount-1)
				c.telHostPanels = append(c.telHostPanels, sessionCachedPanel{
					ruleLine: sessionFitFinalizeLine(tuiSectionRule(sp.title, sp.right, width, pal.color), width, st.Privacy),
					grid:     buildBrailleGrid(sp.vals, sp.top, width, hH, sp.grad, pal.color),
				})
				rowCount += 1 + hH
				c.telGraphBotRel = rowCount - 1
			}
		}
	} else if showRemoteHostErr && rowCount < maxH {
		h := strings.TrimSpace(displayHost)
		if h == "" {
			h = "remote host"
		}
		errMsg := strings.TrimSpace(series.HostErr)
		if remoteHostErrRows >= 2 && rowCount+2 <= maxH {
			c.telHostErrLines = []string{
				sessionFitFinalizeLine(tuiSectionRule("host telemetry ("+h+")", "unavailable", width, pal.color), width, st.Privacy),
				sessionFitFinalizeLine(" "+pal.red+errMsg+pal.reset, width, st.Privacy),
			}
		} else {
			c.telHostErrLines = []string{
				sessionFitFinalizeLine(tuiSectionRule("host telemetry ("+h+")", "unavailable: "+errMsg, width, pal.color), width, st.Privacy),
			}
		}
	} else if showHostErr && rowCount < maxH {
		errTxt := strings.TrimSpace(series.HostErr)
		c.telHostErrLines = []string{
			sessionFitFinalizeLine(" "+pal.red+"host telemetry error: "+truncateRunes(errTxt, max(12, width-24))+pal.reset, width, st.Privacy),
		}
	}
	if c.telGraphBotRel >= maxH {
		c.telGraphBotRel = maxH - 1
	}
}

func (c *tuiSessionViewCache) renderTreePanel(sess LinkedSession, items []TuiSessionTreeItem, expandedChildJobs []LinkedCoordJob, maxSubTok int64, width, treeH int, st *TuiSessionViewState, expandedID string, pal tuiPalette, redactedTreeVer, baseRedactedVer uint64) ([]string, int, int, []int, int) {
	pk := sessionTreePanelCacheKey{
		redactedTreeVer: redactedTreeVer,
		baseRedactedVer: baseRedactedVer,
		width:           width,
		treeH:           treeH,
		palColor:        pal.color,
		privacy:         st.Privacy,
		cursor:          st.Cursor,
		scroll:          st.Scroll,
		expandedID:      expandedID,
	}
	if c.treePanelOK && c.treePanelKey == pk {
		st.Cursor = c.treePanelCursor
		st.Scroll = c.treePanelScroll
		return c.treePanelLines, c.treePanelStart, c.treePanelVis, c.treePanelRowMap, c.treePanelFirst
	}
	rawLines, startIdx, visCount, rowMap, firstItemRel := sessionViewRenderTreeWithMaxTok(sess, items, expandedChildJobs, maxSubTok, width, treeH, st, expandedID, pal)
	fitted := make([]string, len(rawLines))
	for i, l := range rawLines {
		fitted[i] = sessionFitFinalizeLine(l, width, st.Privacy)
	}
	c.treePanelOK = true
	c.treePanelKey = pk
	c.treePanelLines = fitted
	c.treePanelStart = startIdx
	c.treePanelVis = visCount
	c.treePanelRowMap = rowMap
	c.treePanelFirst = firstItemRel
	c.treePanelCursor = st.Cursor
	c.treePanelScroll = st.Scroll
	return fitted, startIdx, visCount, rowMap, firstItemRel
}

// RenderFullScreenSessionView renders the bedside-style full-screen Agent
// Session Telemetry Deep Dive & Interactive Subagent/Job Explorer, returning
// exact height lines each fitted to exact width visible cells.
func RenderFullScreenSessionView(sess LinkedSession, series *TuiSessionSeries, host string, width, height int, state *TuiSessionViewState, pal tuiPalette, layout *TuiSessionViewLayout) []string {
	if height <= 0 {
		return nil
	}
	if width <= 0 {
		width = 40
	}
	st := DefaultSessionViewState()
	if state != nil {
		st = *state
	}
	if st.Metric != "spend" {
		st.Metric = "tokens"
	}
	st.FilterMode = normalizeSessionFilterMode(st.FilterMode)
	st.SortMode = normalizeSessionSortMode(st.SortMode)

	cache := st.cache
	if cache == nil {
		cache = &tuiSessionViewCache{}
	}

	// Determine remote status BEFORE privacy redaction so host-1 aliases
	// never confuse local vs remote loading/error messaging.
	// Only sess.Host marks a remote fleet session; the host arg is the local display label.
	isRemote := sess.Host != "" && !isLocalFleetTarget(sess.Host)

	rHost, rSess, rSeries, baseRedactedVer := cache.getBaseRedacted(sess, series, host, &st)
	treeItems, maxSubTok, redactedTreeVer := cache.getRedactedTree(sess, &st, baseRedactedVer)
	expandedID, expandedChildJobs := cache.getRedactedExpanded(sess, &st, baseRedactedVer)
	displayHost := firstNonEmpty(rSess.Host, rHost)

	if layout != nil {
		*layout = TuiSessionViewLayout{
			GraphTopRow:  -1,
			GraphBotRow:  -1,
			GraphWidth:   width,
			TreeStartRow: -1,
		}
	}

	padHeight := func(lines []string) []string {
		if len(lines) > height {
			return lines[:height]
		}
		if len(lines) < height {
			blank := strings.Repeat(" ", width)
			for len(lines) < height {
				lines = append(lines, blank)
			}
		}
		return lines
	}

	header := cache.getHeader(rSess, rSeries, rHost, width, st.Privacy, pal, baseRedactedVer)
	if height <= len(header) {
		out := make([]string, height)
		copy(out, header[:height])
		return out
	}

	lines := make([]string, 0, height)
	lines = append(lines, header...)
	remH := height - len(lines)

	// Reserve budget for the lower interactive Subagents & Linked Coord Jobs tree.
	// When an inline subagent inspector card is expanded, guarantee enough rows
	// for the box borders, optional header, selected row, and complete 3-line card
	// so small terminals (e.g. 36x16) never clip card details.
	treeMinH := 5
	if remH < 9 {
		treeMinH = max(3, remH/2)
	} else if height >= 36 {
		treeMinH = max(12, remH/2)
	} else if height >= 26 {
		treeMinH = max(8, remH*45/100)
	}
	if expandedID != "" {
		cardLinesNeed := 3
		if len(expandedChildJobs) > 0 {
			cardLinesNeed = 4
		}
		cardNeed := 3 + cardLinesNeed // 2 borders + 1 selected row + card lines
		if width >= 76 {
			cardNeed++ // + 1 column header row
		}
		treeMinH = max(treeMinH, min(cardNeed, max(3, remH-2)))
	}

	// Render the Braille Telemetry band into telemetryMaxH rows.
	telemetryMaxH := max(0, remH-treeMinH)
	if telemetryMaxH >= 2 {
		tLines, gTopRel, gBotRel := cache.renderTelemetry(rSess, rSeries, displayHost, isRemote, width, telemetryMaxH, &st, pal, baseRedactedVer)
		baseRow := len(lines)
		lines = append(lines, tLines...)
		if layout != nil && gTopRel >= 0 && gBotRel >= gTopRel {
			layout.GraphTopRow = baseRow + gTopRel
			layout.GraphBotRow = baseRow + gBotRel
			layout.GraphWidth = width
		}
	}

	// Render the unlimited scrollable Subagents & Linked Coord Jobs explorer
	// in all remaining vertical space.
	treeH := height - len(lines)
	if treeH >= 3 {
		treeBaseRow := len(lines)
		treeLines, startIdx, visCount, rowMap, firstItemRel := cache.renderTreePanel(rSess, treeItems, expandedChildJobs, maxSubTok, width, treeH, &st, expandedID, pal, redactedTreeVer, baseRedactedVer)
		lines = append(lines, treeLines...)
		if layout != nil {
			layout.TreeStartRow = treeBaseRow + firstItemRel
			layout.TreeStartIdx = startIdx
			layout.TreeVisCount = visCount
			layout.TreeRowMap = rowMap
		}
		if state != nil {
			state.Cursor = st.Cursor
			state.Scroll = st.Scroll
		}
	}
	if state != nil && st.ScrubCol >= width {
		state.ScrubCol = width - 1
	}

	return padHeight(lines)
}

// ApplyBedsidePricingToSessionSeries populates host electricity pricing on a
// TuiSessionSeries from bedside price_per_kwh + currency metadata. When price
// is <= 0 or unconfigured, HostHasPrice remains false (never fabricating $0.00).
func ApplyBedsidePricingToSessionSeries(series *TuiSessionSeries, pricePerKWh float64, currency string) {
	if series == nil || math.IsNaN(pricePerKWh) || math.IsInf(pricePerKWh, 0) || pricePerKWh <= 0 {
		return
	}
	series.HostPricePerKWh = pricePerKWh
	series.HostHasPrice = true
	series.HostCurrency = firstNonEmpty(strings.TrimSpace(currency), "$")
	if series.HostEnergyWh > 0 {
		series.HostPowerCost = sessionFiniteNonNeg((series.HostEnergyWh / 1000.0) * pricePerKWh)
	}
}

func sessionSeriesHostPowerCost(series *TuiSessionSeries) (cost float64, currency string, ok bool) {
	if series == nil || !series.HasHostTelemetry || series.HostEnergyWh <= 0 {
		return 0, "", false
	}
	cur := firstNonEmpty(strings.TrimSpace(series.HostCurrency), "$")
	if series.HostPowerCost > 0 {
		return series.HostPowerCost, cur, true
	}
	if series.HostHasPrice && series.HostPricePerKWh > 0 {
		c := sessionFiniteNonNeg((series.HostEnergyWh / 1000.0) * series.HostPricePerKWh)
		if c > 0 {
			return c, cur, true
		}
	}
	return 0, "", false
}

func sessionViewFmtPowerCost(cost float64, currency string, privacy int) string {
	cur := firstNonEmpty(strings.TrimSpace(currency), "$")
	if privacy >= 2 {
		return cur + "***"
	}
	return formatEnergyCost(cost, cur)
}

func sessionViewRenderHeader(sess LinkedSession, series *TuiSessionSeries, host string, width int, privacy int, pal tuiPalette) []string {
	compact := width < 76
	hostName := strings.TrimSpace(firstNonEmpty(sess.Host, host))
	if hostName == "" {
		hostName = "local"
	}
	kind := firstNonEmpty(strings.TrimSpace(sess.Kind), "agent")
	repo := firstNonEmpty(strings.TrimSpace(sess.Repo), "unknown")
	startTS, endTS := sessionTimeBounds(sess)
	durStr := jobViewFmtDuration(float64(max(int64(0), endTS-startTS)))

	costStr := sessionViewFmtCost(sess.TotalUsage.Cost, privacy)
	totTokStr := humanTokens(sess.TotalUsage.Total())

	hostPowerSeg := ""
	if series != nil && series.HasHostTelemetry && series.HostEnergyWh > 0 {
		if pwrCost, pwrCur, ok := sessionSeriesHostPowerCost(series); ok {
			hostPowerSeg = fmt.Sprintf("pwr %s (%.1fWh)", sessionViewFmtPowerCost(pwrCost, pwrCur, privacy), series.HostEnergyWh)
		} else {
			hostPowerSeg = fmt.Sprintf("host %.1fWh", series.HostEnergyWh)
		}
	}

	if compact {
		// Compact 2-line mobile header.
		rightPlain := totTokStr
		if costStr != "-" {
			rightPlain = "tok " + costStr
		}
		rightStyled := pal.accent + rightPlain + pal.reset
		rightW := utf8.RuneCountInString(rightPlain)
		leftAvail := max(6, width-rightW-1)
		leftRaw := fmt.Sprintf("sessions · %s/%s", kind, repo)
		leftClip := truncateRunes(leftRaw, leftAvail)
		gap := max(1, width-utf8.RuneCountInString(leftClip)-rightW)
		line1 := pal.bold + leftClip + pal.reset + strings.Repeat(" ", gap) + rightStyled

		shortID := firstNonEmpty(sess.Session, "-")
		if len(shortID) > 10 {
			shortID = shortID[:10]
		}
		var meta []string
		if sess.Host != "" {
			meta = append(meta, hostName)
		}
		meta = append(meta, shortID)
		meta = append(meta, totTokStr)
		if hostPowerSeg != "" {
			meta = append(meta, hostPowerSeg)
		}
		if sess.SubagentCount > 0 {
			meta = append(meta, fmt.Sprintf("%ds", sess.SubagentCount))
		}
		if sess.CoordJobCount > 0 {
			meta = append(meta, fmt.Sprintf("%dj", sess.CoordJobCount))
		}
		meta = append(meta, durStr)
		line2 := pal.dim + strings.Join(meta, " · ") + pal.reset
		return []string{line1, line2}
	}

	// Wide 3-line bedside header matching RenderFullScreenJobView.
	var rParts []string
	rParts = append(rParts, totTokStr+" tok")
	if costStr != "-" {
		rParts = append(rParts, "tok "+costStr)
	}
	hostPowerOnLine1 := false
	prefixPlain := hostName + " · sessions · " + kind + " · "
	prefixW := utf8.RuneCountInString(prefixPlain)
	if hostPowerSeg != "" {
		candParts := append(append([]string{}, rParts...), hostPowerSeg,
			fmt.Sprintf("%d subs", sess.SubagentCount), fmt.Sprintf("%d jobs", sess.CoordJobCount))
		candW := utf8.RuneCountInString(strings.Join(candParts, " · "))
		if candW+prefixW+10 < width {
			rParts = append(rParts, hostPowerSeg)
			hostPowerOnLine1 = true
		}
	}
	rParts = append(rParts, fmt.Sprintf("%d subs", sess.SubagentCount))
	rParts = append(rParts, fmt.Sprintf("%d jobs", sess.CoordJobCount))
	rightPlain := strings.Join(rParts, " · ")
	rightW := utf8.RuneCountInString(rightPlain)
	rightStyled := pal.accent + rightPlain + pal.reset

	repoWithBranch := repo
	if strings.TrimSpace(sess.Branch) != "" {
		repoWithBranch = fmt.Sprintf("%s (%s)", repo, sess.Branch)
	}

	var line1 string
	if rightW+8 < width && width-rightW-2-prefixW >= 8 {
		availRepo := width - rightW - 2 - prefixW
		clipRepo := truncateRunes(repoWithBranch, availRepo)
		leftStyled := pal.bold + hostName + pal.reset + pal.dim + " · sessions · " + pal.reset +
			pal.cyan + kind + pal.reset + pal.dim + " · " + pal.reset + pal.bold + clipRepo + pal.reset
		gap := max(1, width-tuiVisibleWidth(leftStyled)-rightW)
		line1 = leftStyled + strings.Repeat(" ", gap) + rightStyled
	} else if rightW+8 < width {
		shortPrefix := "sessions · " + kind + " · "
		availRepo := max(6, width-rightW-2-utf8.RuneCountInString(shortPrefix))
		clipRepo := truncateRunes(repoWithBranch, availRepo)
		leftStyled := pal.dim + "sessions · " + pal.reset + pal.cyan + kind + pal.reset + pal.dim + " · " + pal.reset + pal.bold + clipRepo + pal.reset
		gap := max(1, width-tuiVisibleWidth(leftStyled)-rightW)
		line1 = leftStyled + strings.Repeat(" ", gap) + rightStyled
	} else {
		line1 = pal.bold + hostName + pal.reset + pal.dim + " · sessions · " + pal.reset + pal.bold + repoWithBranch + pal.reset
	}

	// Line 2: session ID, model, linked PRs, span.
	var meta2 []string
	if sess.Session != "" {
		meta2 = append(meta2, sess.Session)
	}
	if sess.Model != "" {
		meta2 = append(meta2, sess.Model)
	}
	if len(sess.LinkedPRs) > 0 {
		meta2 = append(meta2, "PRs: "+strings.Join(sess.LinkedPRs, ", "))
	}
	spanStr := fmt.Sprintf("span %s -> %s (%s)",
		time.Unix(startTS, 0).Format("01-02 15:04"),
		time.Unix(endTS, 0).Format("15:04"),
		durStr)
	meta2 = append(meta2, spanStr)
	if sess.Title != "" && len(sess.LinkedPRs) == 0 && width >= 110 {
		meta2 = append(meta2, truncateRunes(sess.Title, 32))
	}
	line2 := pal.dim + strings.Join(meta2, " · ") + pal.reset

	// Line 3: own vs subagents (token cost), cache-hit %, coord core-h, OOMs, host/jobs power.
	var meta3 []string
	ownCostStr := sessionViewFmtCost(sess.OwnUsage.Cost, privacy)
	if ownCostStr != "-" {
		meta3 = append(meta3, fmt.Sprintf("own %s (tok %s)", humanTokens(sess.OwnUsage.Total()), ownCostStr))
	} else {
		meta3 = append(meta3, fmt.Sprintf("own %s (-)", humanTokens(sess.OwnUsage.Total())))
	}
	if sess.SubagentCount > 0 || sess.SubagentUsage.Total() > 0 {
		subCostStr := sessionViewFmtCost(sess.SubagentUsage.Cost, privacy)
		if subCostStr != "-" {
			meta3 = append(meta3, fmt.Sprintf("subagents %s (tok %s)", humanTokens(sess.SubagentUsage.Total()), subCostStr))
		} else {
			meta3 = append(meta3, fmt.Sprintf("subagents %s (-)", humanTokens(sess.SubagentUsage.Total())))
		}
	}
	cacheDenom := sess.TotalUsage.Input + sess.TotalUsage.CacheRead + sess.TotalUsage.CacheWrite
	if cacheDenom > 0 {
		hitPct := 100.0 * float64(sess.TotalUsage.CacheRead) / float64(cacheDenom)
		meta3 = append(meta3, fmt.Sprintf("cache-hit %.1f%%", hitPct))
	}
	if sess.CoordJobCount > 0 || sess.CoordCoreSec > 0 {
		meta3 = append(meta3, fmt.Sprintf("coord %.2f core-h", sess.CoordCoreSec/3600.0))
	}
	if sess.CoordOOMs > 0 {
		meta3 = append(meta3, fmt.Sprintf("%d OOM", sess.CoordOOMs))
	}
	if hostPowerSeg != "" && !hostPowerOnLine1 {
		meta3 = append(meta3, hostPowerSeg)
	} else if hostPowerSeg == "" && (sess.CoordPowerCost > 0 || sess.CoordEnergyWh > 0) {
		if sess.CoordPowerCost > 0 && sess.CoordEnergyWh > 0 {
			meta3 = append(meta3, fmt.Sprintf("jobs pwr %s (%.2fWh)", sessionViewFmtPowerCost(sess.CoordPowerCost, sess.CoordCurrency, privacy), sess.CoordEnergyWh))
		} else if sess.CoordPowerCost > 0 {
			meta3 = append(meta3, fmt.Sprintf("jobs pwr %s", sessionViewFmtPowerCost(sess.CoordPowerCost, sess.CoordCurrency, privacy)))
		} else {
			meta3 = append(meta3, fmt.Sprintf("jobs %.2fWh", sess.CoordEnergyWh))
		}
	}
	line3 := pal.dim + strings.Join(meta3, " · ") + pal.reset

	return []string{line1, line2, line3}
}

func sessionViewPrimaryHostSpec(series *TuiSessionSeries, compact bool) (vals []float64, top float64, grad tuiGrad, title, right string) {
	var summary []string
	if len(series.HostCPUCores) > 0 {
		if series.HostCPUIsPct {
			summary = append(summary, fmt.Sprintf("%.0f%%", series.HostCPUMax))
		} else if compact {
			summary = append(summary, fmt.Sprintf("%.1fc", series.HostCPUMax))
		} else {
			summary = append(summary, fmt.Sprintf("cpu %.1fc", series.HostCPUMax))
		}
	}
	if len(series.HostMemBytes) > 0 {
		if compact {
			summary = append(summary, jobViewFmtBytesFloat(series.HostMemMaxBytes))
		} else {
			summary = append(summary, "mem "+jobViewFmtBytesFloat(series.HostMemMaxBytes))
		}
	}
	if len(series.HostPowerW) > 0 {
		if compact {
			summary = append(summary, fmt.Sprintf("%.0fW", series.HostPowerMaxW))
		} else {
			summary = append(summary, fmt.Sprintf("%.1fW", series.HostPowerMaxW))
		}
	}
	if !compact {
		summary = append(summary, "g:expand")
	}
	sep := " · "
	if compact {
		sep = " "
	}
	right = strings.Join(summary, sep)

	if len(series.HostCPUCores) > 0 {
		vals = series.HostCPUCores
		grad = tuiGradCPU
		if series.HostCPUIsPct {
			top = tuiNiceTop(math.Max(series.HostCPUMax, 1))
			if series.HostCPUMax <= 100 && top > 100 {
				top = 100
			}
		} else {
			top = tuiNiceTop(math.Max(series.HostCPUMax, 0.5))
		}
		if compact {
			title = "host cpu+mem"
		} else {
			title = "correlated host cpu · mem · power (bedside)"
		}
		return vals, top, grad, title, right
	}
	if len(series.HostMemBytes) > 0 {
		vals = series.HostMemBytes
		top = jobViewNiceTopBytes(series.HostMemMaxBytes)
		grad = tuiGradMem
		title = "correlated host memory (bedside)"
		return vals, top, grad, title, right
	}
	if len(series.HostPowerW) > 0 {
		vals = series.HostPowerW
		top = tuiNiceTop(math.Max(series.HostPowerMaxW, 1))
		grad = tuiGradPower
		title = "correlated host power (bedside)"
		return vals, top, grad, title, right
	}
	return nil, 1, tuiGradCPU, "", ""
}

func buildSessionJobTrackCells(spans []TuiSessionJobSpan, width int) []sessionJobTrackCell {
	cells := make([]sessionJobTrackCell, width)
	for i := range cells {
		cells[i] = sessionJobTrackCell{ch: '·'}
	}
	paint := func(sp TuiSessionJobSpan) {
		c1 := jobViewClampInt(sp.StartCol, 0, width-1)
		c2 := jobViewClampInt(sp.EndCol, c1, width-1)
		if c1 == c2 {
			cells[c1] = sessionJobTrackCell{ch: '┃', state: sp.State}
			return
		}
		cells[c1] = sessionJobTrackCell{ch: '┣', state: sp.State}
		cells[c2] = sessionJobTrackCell{ch: '┫', state: sp.State}
		for x := c1 + 1; x < c2; x++ {
			cells[x] = sessionJobTrackCell{ch: '━', state: sp.State}
		}
		lbl := sp.Job.ID
		if sp.State != "DONE" && lbl != "" {
			lbl += " " + sp.State
		}
		lblRunes := []rune(" " + lbl + " ")
		innerLen := c2 - c1 - 1
		if lbl != "" && innerLen >= len(lblRunes) {
			off := c1 + 1 + (innerLen-len(lblRunes))/2
			for k, r := range lblRunes {
				cells[off+k] = sessionJobTrackCell{ch: r, state: sp.State}
			}
		}
	}
	for _, sp := range spans {
		if sp.State == "DONE" {
			paint(sp)
		}
	}
	for _, sp := range spans {
		if sp.State != "DONE" {
			paint(sp)
		}
	}
	return cells
}

func renderSessionJobTrackCells(cells []sessionJobTrackCell, cursorCol int, pal tuiPalette) string {
	var b strings.Builder
	b.Grow(len(cells)*3 + 48)
	if !pal.color {
		for x, c := range cells {
			ch := c.ch
			if x == cursorCol && ch == '·' {
				ch = '┆'
			}
			b.WriteRune(ch)
		}
		return b.String()
	}
	// Run-length-encode adjacent cells with identical color state to minimize ANSI output.
	curColor := ""
	for x, c := range cells {
		ch := c.ch
		var wantColor string
		if x == cursorCol {
			if ch == '·' {
				ch = '┆'
			}
			wantColor = tuiSGRAmberBold
		} else {
			switch c.state {
			case "":
				wantColor = tuiSGRTrack
			case "DONE":
				wantColor = pal.green
			default:
				wantColor = pal.red + pal.bold
			}
		}
		if wantColor != curColor {
			if curColor != "" {
				b.WriteString(pal.reset)
			}
			b.WriteString(wantColor)
			curColor = wantColor
		}
		b.WriteRune(ch)
	}
	if curColor != "" {
		b.WriteString(pal.reset)
	}
	return b.String()
}

func sessionViewRenderJobLegend(spans []TuiSessionJobSpan, width int, pal tuiPalette) string {
	var parts []string
	maxShow := 5
	for i, sp := range spans {
		if i >= maxShow {
			parts = append(parts, fmt.Sprintf("+%d more", len(spans)-maxShow))
			break
		}
		tag := fmt.Sprintf("━━ %s (%.0fc %s)", firstNonEmpty(sp.Job.ID, "job"), sp.Job.Cores, sp.State)
		if pal.color {
			if sp.State != "DONE" {
				tag = pal.red + tag + pal.reset
			} else {
				tag = pal.green + tag + pal.reset
			}
		}
		parts = append(parts, tag)
	}
	return pal.dim + " jobs: " + pal.reset + strings.Join(parts, pal.dim+"  "+pal.reset)
}

func sessionViewFormatInspectLine(pt TuiSessionInspectPoint, pinned bool, privacy int, compact bool, pal tuiPalette) string {
	clock := time.Unix(pt.Timestamp, 0).Format("15:04")
	var segs []string
	tokStr := sessionViewFmtTokenRate(pt.TokensPerMin)
	if pal.color {
		segs = append(segs, pal.cyan+tokStr+pal.reset)
	} else {
		segs = append(segs, tokStr)
	}
	if pt.HasCost {
		var costVal string
		if pt.SpendBucket > 0 {
			costVal = "tok " + sessionViewFmtBucketCost(pt.SpendBucket, privacy)
		} else {
			costVal = "tok " + sessionViewFmtRateCost(pt.SpendPerHour, privacy)
		}
		if pal.color {
			segs = append(segs, pal.yellow+costVal+pal.reset)
		} else {
			segs = append(segs, costVal)
		}
	}
	if pt.HasHostCPU {
		var cStr string
		if pt.HostCPUIsPct {
			cStr = fmt.Sprintf("cpu %.0f%%", pt.HostCPU)
		} else if compact {
			cStr = fmt.Sprintf("%.1fc", pt.HostCPU)
		} else {
			cStr = fmt.Sprintf("cpu %.1fc", pt.HostCPU)
		}
		if pal.color {
			segs = append(segs, pal.green+cStr+pal.reset)
		} else {
			segs = append(segs, cStr)
		}
	}
	if !compact && pt.HasHostMem {
		mStr := "mem " + jobViewFmtBytesFloat(pt.HostMemBytes)
		if pal.color {
			segs = append(segs, pal.magenta+mStr+pal.reset)
		} else {
			segs = append(segs, mStr)
		}
	}
	if !compact && pt.HasHostPower && pt.HostPowerW > 0 {
		pStr := fmt.Sprintf("pwr %.1fW", pt.HostPowerW)
		if pt.HasHostPowerCost && pt.HostPowerCostPerHour > 0 {
			pStr = fmt.Sprintf("pwr %.1fW (%s/h)", pt.HostPowerW, sessionViewFmtPowerCost(pt.HostPowerCostPerHour, pt.HostCurrency, privacy))
		}
		segs = append(segs, pStr)
	}
	if pt.ActiveJob != nil {
		jStr := firstNonEmpty(pt.ActiveJob.Job.ID, "job")
		if !compact {
			jStr = "job " + jStr
		}
		if pt.ActiveJob.State != "DONE" {
			jStr += " " + pt.ActiveJob.State
		}
		if pal.color {
			clr := pal.green
			if pt.ActiveJob.State != "DONE" {
				clr = pal.red + pal.bold
			}
			segs = append(segs, clr+jStr+pal.reset)
		} else {
			segs = append(segs, jStr)
		}
	}
	pinHint := ""
	if pinned && !compact {
		pinHint = pal.dim + "  (Esc:clear)" + pal.reset
	}
	sep := pal.dim + " · " + pal.reset
	if compact {
		sep = pal.dim + " " + pal.reset
	}
	return pal.accent + "◆ " + clock + pal.reset + sep + strings.Join(segs, sep) + pinHint
}

func sessionViewRenderTreeWithMaxTok(sess LinkedSession, items []TuiSessionTreeItem, expandedChildJobs []LinkedCoordJob, maxSubTok int64, width, boxH int, st *TuiSessionViewState, expandedSubID string, pal tuiPalette) (lines []string, startIdx, visCount int, rowMap []int, firstItemRel int) {
	compact := width < 76
	innerW := max(10, width-2)
	bodyCap := max(1, boxH-2) // inside top/bottom box borders

	n := len(items)
	if n == 0 {
		st.Cursor = 0
		st.Scroll = 0
	} else {
		st.Cursor = jobViewClampInt(st.Cursor, 0, n-1)
	}

	// Build expanded inline inspector lines for the expanded subagent (if any).
	var cardLines []string
	expandedIdx := -1
	if expandedSubID != "" && n > 0 {
		for i, it := range items {
			if it.Kind == sessionTreeKindSubagent && it.ID == expandedSubID && it.Subagent != nil {
				expandedIdx = i
				cardLines = sessionViewFormatSubagentCard(sess, *it.Subagent, expandedChildJobs, innerW, st.Privacy, pal)
				break
			}
		}
	}

	var body []string
	firstItemRel = 1 // row 0 is box top border
	if !compact && n > 0 && bodyCap >= 2 {
		body = append(body, sessionViewTreeHeader(innerW, pal))
		firstItemRel = 2
	}
	itemCap := max(1, bodyCap-len(body))

	if n == 0 {
		var emptyMsg string
		switch st.FilterMode {
		case "subagents":
			emptyMsg = "No subagents in this session (f:filter)."
		case "jobs":
			emptyMsg = "No linked coord jobs in this session (f:filter)."
		default:
			emptyMsg = "No subagents or linked coord jobs in this session."
		}
		body = append(body, " "+pal.dim+emptyMsg+pal.reset)
	} else {
		// Clamp scroll so st.Cursor is always visible (accounting for any
		// expanded subagent inspector card rows).
		maxScroll := max(0, n-1)
		if st.Scroll < 0 {
			st.Scroll = 0
		}
		if st.Scroll > maxScroll {
			st.Scroll = maxScroll
		}
		if st.Cursor < st.Scroll {
			st.Scroll = st.Cursor
		}
		// Ensure st.Cursor fits inside itemCap when counting card lines.
		rowsBetween := func(lo, hi int) int {
			r := hi - lo + 1
			if expandedIdx >= lo && expandedIdx < hi {
				r += len(cardLines)
			}
			return r
		}
		for st.Scroll < st.Cursor && rowsBetween(st.Scroll, st.Cursor) > itemCap {
			st.Scroll++
		}
		// If selected row itself is expanded and has card lines, pull scroll down
		// slightly so the card stays visible when possible.
		if expandedIdx == st.Cursor && len(cardLines) > 0 {
			need := rowsBetween(st.Scroll, st.Cursor) + min(len(cardLines), max(0, itemCap-1))
			for st.Scroll < st.Cursor && need > itemCap {
				st.Scroll++
				need = rowsBetween(st.Scroll, st.Cursor) + min(len(cardLines), max(0, itemCap-1))
			}
		}

		if maxSubTok < 1 {
			maxSubTok = 1
		}

		startIdx = st.Scroll
		used := 0
		lastShown := startIdx - 1
		for i := startIdx; i < n && used < itemCap; i++ {
			it := items[i]
			isSel := i == st.Cursor
			isExp := i == expandedIdx
			rowStr := sessionViewFormatTreeRow(it, isSel, isExp, maxSubTok, innerW, st.Privacy, pal)
			body = append(body, rowStr)
			rowMap = append(rowMap, i)
			used++
			lastShown = i

			if isExp && len(cardLines) > 0 {
				for _, cl := range cardLines {
					if used >= itemCap {
						break
					}
					body = append(body, cl)
					rowMap = append(rowMap, -1)
					used++
				}
			}
		}
		visCount = max(0, lastShown-startIdx+1)
	}

	// Pad body to exact bodyCap so the box fills the full lower viewport cleanly.
	for len(body) < bodyCap {
		body = append(body, "")
	}
	if len(body) > bodyCap {
		body = body[:bodyCap]
	}

	// Box title & right range indicator ("1-10/110").
	var title string
	if compact {
		fShort := st.FilterMode
		if fShort == "subagents" {
			fShort = "subs"
		}
		title = fmt.Sprintf("Tree [%s·%s]", fShort, st.SortMode)
	} else {
		title = fmt.Sprintf("Subagents & Linked Coord Jobs [%s · sort:%s]", strings.ToUpper(st.FilterMode), st.SortMode)
	}

	var rightNote string
	if n == 0 {
		rightNote = "0 items"
	} else {
		endShown := min(n, startIdx+max(1, visCount))
		rangeStr := fmt.Sprintf("%d-%d/%d", startIdx+1, endShown, n)
		if width >= 122 {
			rightNote = rangeStr + " · Space:fold · e:all · f:filter · s:sort · Enter:inspect"
		} else if width >= 104 {
			rightNote = rangeStr + " · f:filter · s:sort · Enter:inspect"
		} else {
			rightNote = rangeStr
		}
	}

	lines = tuiBox(title, rightNote, body, width, pal)
	return lines, startIdx, visCount, rowMap, firstItemRel
}

func sessionViewTreeHeader(innerW int, pal tuiPalette) string {
	// Columns scale cleanly for 76..160+ cols without clipping!
	// Fixed widths: lead(1)+node(15)+1+tokens(8)+1+cost(8)+1+dur(7) = 42
	// Remaining split across LABEL/MODEL and optional STATUS/BAR.
	showStatus := innerW >= 96
	statusW := 0
	if showStatus {
		statusW = 16
		if innerW >= 124 {
			statusW = 24
		}
	}
	rem := max(16, innerW-43-statusW)
	labelW := rem
	specW := 0
	if rem >= 34 {
		specW = min(28, rem*2/5)
		labelW = rem - specW - 1
	}
	var hdr string
	if specW > 0 {
		hdr = fmt.Sprintf(" %-15s %-*s %-*s %8s %8s %7s", "NODE", labelW, "LABEL / MODEL", specW, "SPEC / INFO", "TOKENS", "TOK_COST", "DUR")
	} else {
		hdr = fmt.Sprintf(" %-15s %-*s %8s %8s %7s", "NODE", labelW, "LABEL / MODEL", "TOKENS", "TOK_COST", "DUR")
	}
	if showStatus {
		hdr += "  STATUS"
	}
	return pal.bold + hdr + pal.reset
}

func sessionViewTreePrefix(it TuiSessionTreeItem, expanded bool) (connector, icon string) {
	if it.Depth > 0 {
		guide := "│ "
		if it.ParentIsLast {
			guide = "  "
		}
		branch := "├─"
		if it.IsLastSibling {
			branch = "└─"
		}
		return guide + branch, "•"
	}
	branch := "├─"
	if it.IsLastSibling {
		branch = "└─"
	}
	if it.Kind == sessionTreeKindSubagent {
		if it.ChildJobCount > 0 {
			if it.Collapsed {
				return branch, "▸"
			}
			return branch, "▾"
		}
		if expanded {
			return branch, "▼"
		}
		return branch, " "
	}
	return branch, "•"
}

func sessionViewChildJobsTag(n int, compact bool) string {
	if n <= 0 {
		return ""
	}
	if compact {
		return fmt.Sprintf("%dj", n)
	}
	if n == 1 {
		return "1 job"
	}
	return fmt.Sprintf("%d jobs", n)
}

func sessionViewFormatTreeRow(it TuiSessionTreeItem, sel bool, expanded bool, maxSubTok int64, innerW int, privacy int, pal tuiPalette) string {
	compact := innerW < 74
	durStr := "-"
	if it.DurSec > 0 {
		durStr = sessionViewFmtShortDur(it.DurSec)
	}

	conn, icon := sessionViewTreePrefix(it, expanded)

	if compact {
		var line string
		if it.Kind == sessionTreeKindSubagent {
			prefix := conn + icon
			if icon == " " {
				prefix = conn
			}
			jobTag := ""
			if it.ChildJobCount > 0 {
				jobTag = " " + sessionViewChildJobsTag(it.ChildJobCount, true)
			}
			extraW := utf8.RuneCountInString(prefix) + utf8.RuneCountInString(jobTag)
			idW := max(6, min(14, innerW-19-extraW))
			tokStr := humanTokens(it.Tokens)
			costStr := sessionViewFmtCost(it.Cost, privacy)
			if pal.color {
				glyphPart := ""
				if icon != " " {
					glyphPart = pal.accent + icon + pal.reset
				}
				line = fmt.Sprintf(" %s%s%s%s%s%-*s%s%s%s%s %6s %s%6s%s",
					pal.dim, conn, pal.reset, glyphPart,
					pal.cyan, idW, truncateRunes(it.ID, idW), pal.reset,
					pal.green, jobTag, pal.reset,
					tokStr, pal.yellow, costStr, pal.reset)
			} else {
				line = fmt.Sprintf(" %s%-*s%s %6s %6s",
					prefix, idW, truncateRunes(it.ID, idW), jobTag, tokStr, costStr)
			}
		} else {
			stClr := pal.green
			if it.State != "DONE" {
				stClr = pal.red + pal.bold
			}
			prefixW := utf8.RuneCountInString(conn) + 1
			lblW := max(4, innerW-21-prefixW)
			if pal.color {
				line = fmt.Sprintf(" %s%s%s%s%s%-6s %-4s%s %2.0fc %4s %s",
					pal.dim, conn, pal.reset,
					stClr, icon, truncateRunes(it.ID, 6), it.State, pal.reset,
					it.Cores, jobViewFmtBytes(it.MemBytes), truncateRunes(it.Label, lblW))
			} else {
				line = fmt.Sprintf(" %s%s%-6s %-4s %2.0fc %4s %s",
					conn, icon, truncateRunes(it.ID, 6), it.State,
					it.Cores, jobViewFmtBytes(it.MemBytes), truncateRunes(it.Label, lblW))
			}
		}
		return tuiSelectRow(line, sel, pal)
	}

	// Wide desktop/medium row matching sessionViewTreeHeader exact column widths.
	showStatus := innerW >= 96
	statusW := 0
	if showStatus {
		statusW = 16
		if innerW >= 124 {
			statusW = 24
		}
	}
	rem := max(16, innerW-43-statusW)
	labelW := rem
	specW := 0
	if rem >= 34 {
		specW = min(28, rem*2/5)
		labelW = rem - specW - 1
	}

	const nodeColW = 15
	var line string
	if it.Kind == sessionTreeKindSubagent {
		prefixPlain := conn + icon + " "
		if icon == " " {
			prefixPlain = conn + " "
		}
		idCap := max(4, nodeColW-utf8.RuneCountInString(prefixPlain))
		idClip := truncateRunes(it.ID, idCap)
		padW := max(0, nodeColW-utf8.RuneCountInString(prefixPlain)-utf8.RuneCountInString(idClip))
		var nodeStyled string
		if pal.color {
			glyphPart := ""
			if icon != " " {
				glyphPart = pal.accent + icon + pal.reset
			}
			nodeStyled = pal.dim + conn + pal.reset + glyphPart + " " + pal.cyan + idClip + pal.reset + strings.Repeat(" ", padW)
		} else {
			nodeStyled = prefixPlain + idClip + strings.Repeat(" ", padW)
		}

		lbl := firstNonEmpty(it.Model, "subagent")
		if it.ChildJobCount > 0 && specW == 0 {
			lbl = fmt.Sprintf("%s (%s)", lbl, sessionViewChildJobsTag(it.ChildJobCount, false))
		}
		var specParts []string
		if it.ChildJobCount > 0 {
			specParts = append(specParts, sessionViewChildJobsTag(it.ChildJobCount, false))
		}
		if it.CacheHit > 0 {
			specParts = append(specParts, fmt.Sprintf("%dt · %.0f%%", it.Turns, it.CacheHit))
		} else {
			specParts = append(specParts, fmt.Sprintf("%d turns", it.Turns))
		}
		spec := strings.Join(specParts, " · ")

		costStr := sessionViewFmtCost(it.Cost, privacy)
		costStyled := fmt.Sprintf("%8s", costStr)
		if pal.color && costStr != "-" {
			costStyled = pal.yellow + costStyled + pal.reset
		}
		if specW > 0 {
			line = fmt.Sprintf(" %s %-*s %s%-*s%s %8s %s %7s",
				nodeStyled,
				labelW, truncateRunes(lbl, labelW),
				pal.dim, specW, truncateRunes(spec, specW), pal.reset,
				humanTokens(it.Tokens), costStyled, durStr)
		} else {
			line = fmt.Sprintf(" %s %-*s %8s %s %7s",
				nodeStyled,
				labelW, truncateRunes(lbl, labelW),
				humanTokens(it.Tokens), costStyled, durStr)
		}
		if showStatus {
			if statusW >= 24 {
				bar := tuiGradMeter(float64(it.Tokens)/float64(max(int64(1), maxSubTok)), 10, tuiGradTrend, pal.color)
				line += fmt.Sprintf("  %s %s%4.0f%%%s", bar, pal.dim, it.CacheHit, pal.reset)
			} else {
				line += fmt.Sprintf("  %s%.1f%% hit%s", pal.dim, it.CacheHit, pal.reset)
			}
		}
	} else {
		stClr := pal.green
		if it.State != "DONE" {
			stClr = pal.red + pal.bold
		}
		prefixPlain := conn + icon + " "
		idCap := max(4, nodeColW-utf8.RuneCountInString(prefixPlain))
		idClip := truncateRunes(it.ID, idCap)
		padW := max(0, nodeColW-utf8.RuneCountInString(prefixPlain)-utf8.RuneCountInString(idClip))
		var nodeStyled string
		if pal.color {
			nodeStyled = pal.dim + conn + pal.reset + stClr + icon + " " + idClip + pal.reset + strings.Repeat(" ", padW)
		} else {
			nodeStyled = prefixPlain + idClip + strings.Repeat(" ", padW)
		}

		spec := fmt.Sprintf("%.1fc %s", it.Cores, jobViewFmtBytes(it.MemBytes))
		pwrTag := ""
		if it.PowerCostUSD > 0 && it.EnergyWh > 0 {
			pwrTag = fmt.Sprintf("pwr %s (%.2fWh)", sessionViewFmtPowerCost(it.PowerCostUSD, it.Currency, privacy), it.EnergyWh)
			if specW > 0 && utf8.RuneCountInString(spec)+3+utf8.RuneCountInString(pwrTag) > specW {
				pwrTag = fmt.Sprintf("pwr %s", sessionViewFmtPowerCost(it.PowerCostUSD, it.Currency, privacy))
			}
		} else if it.PowerCostUSD > 0 {
			pwrTag = fmt.Sprintf("pwr %s", sessionViewFmtPowerCost(it.PowerCostUSD, it.Currency, privacy))
		} else if it.EnergyWh > 0 {
			pwrTag = fmt.Sprintf("%.2fWh", it.EnergyWh)
		}
		if pwrTag != "" {
			spec = spec + " · " + pwrTag
		} else if it.Depth == 0 && it.ParentSubID != "" {
			spec = spec + " · " + truncateRunes(it.ParentSubID, 8)
		}
		if specW > 0 {
			line = fmt.Sprintf(" %s %-*s %s%-*s%s %8s %8s %7s",
				nodeStyled,
				labelW, truncateRunes(it.Label, labelW),
				pal.dim, specW, truncateRunes(spec, specW), pal.reset,
				"-", "-", durStr)
		} else {
			line = fmt.Sprintf(" %s %-*s %8s %8s %7s",
				nodeStyled,
				labelW, truncateRunes(it.Label, labelW),
				"-", "-", durStr)
		}
		if showStatus {
			badge := "[" + it.State + "]"
			if pal.color {
				badge = stClr + badge + pal.reset
			}
			if specW == 0 && pwrTag != "" {
				line += "  " + badge + " " + pal.dim + pwrTag + pal.reset
			} else if statusW >= 24 {
				line += "  " + badge + " " + pal.dim + "Enter→Job" + pal.reset
			} else {
				line += "  " + badge
			}
		}
	}
	return tuiSelectRow(line, sel, pal)
}

func sessionViewFormatSubagentCard(sess LinkedSession, sub LinkedSubagent, childJobs []LinkedCoordJob, innerW int, privacy int, pal tuiPalette) []string {
	bar := pal.accent + " ┃ " + pal.reset
	if !pal.color {
		bar = " | "
	}
	tot := sub.Usage.Total()
	sharePct := 0.0
	if sess.TotalUsage.Total() > 0 {
		sharePct = 100.0 * float64(tot) / float64(sess.TotalUsage.Total())
	}
	cacheDenom := sub.Usage.Input + sub.Usage.CacheRead + sub.Usage.CacheWrite
	cacheHit := 0.0
	if cacheDenom > 0 {
		cacheHit = 100.0 * float64(sub.Usage.CacheRead) / float64(cacheDenom)
	}
	dur := "-"
	if sub.LastTS > sub.FirstTS && sub.FirstTS > 0 {
		dur = jobViewFmtDuration(float64(sub.LastTS - sub.FirstTS))
	}
	span := "-"
	if sub.FirstTS > 0 {
		endT := sub.LastTS
		if endT <= 0 {
			endT = sub.FirstTS
		}
		span = fmt.Sprintf("%s -> %s (%s)",
			time.Unix(sub.FirstTS, 0).Format("15:04:05"),
			time.Unix(endT, 0).Format("15:04:05"), dur)
	}
	costStr := sessionViewFmtCost(sub.Usage.Cost, privacy)
	perM := "-"
	if privacy < 2 && sub.Usage.Cost != nil && tot > 0 {
		perM = fmt.Sprintf("$%.2f/MTok", *sub.Usage.Cost/(float64(tot)/1e6))
	} else if privacy >= 2 && sub.Usage.Cost != nil {
		perM = "$***/MTok"
	}

	if innerW < 74 {
		// Compact 3-4 line mobile inspector card (zero clipping!).
		l1 := fmt.Sprintf("%s%s%s %s", bar, pal.bold, truncateRunes(sub.Session, max(8, innerW-18)), pal.reset+truncateRunes(sub.Model, 12))
		l2 := fmt.Sprintf("%sIn:%s Out:%s CR:%s CW:%s",
			bar, humanTokens(sub.Usage.Input), humanTokens(sub.Usage.Output),
			humanTokens(sub.Usage.CacheRead), humanTokens(sub.Usage.CacheWrite))
		l3 := fmt.Sprintf("%s%dt · %.1f%% hit · tok %s (%.1f%%)",
			bar, sub.Usage.Turns, cacheHit, costStr, sharePct)
		out := []string{l1, l2, l3}
		if len(childJobs) > 0 {
			var ids []string
			for i, cj := range childJobs {
				if i >= 3 {
					ids = append(ids, fmt.Sprintf("+%d", len(childJobs)-3))
					break
				}
				ids = append(ids, firstNonEmpty(cj.ID, "job"))
			}
			out = append(out, fmt.Sprintf("%sJobs(%d): %s", bar, len(childJobs), strings.Join(ids, ",")))
		}
		return out
	}

	l1 := fmt.Sprintf("%s%sSubagent:%s %s  %sModel:%s %s  %sSpan:%s %s",
		bar, pal.bold, pal.reset, sub.Session,
		pal.bold, pal.reset, firstNonEmpty(sub.Model, "-"),
		pal.bold, pal.reset, span)
	reasPart := ""
	if sub.Usage.Reasoning > 0 {
		reasPart = "  Reas:" + humanTokens(sub.Usage.Reasoning)
	}
	l2 := fmt.Sprintf("%s%sTokens:%s %s (%.1f%% of session) · In:%s  Out:%s  CacheR:%s  CacheW:%s%s",
		bar, pal.bold, pal.reset, humanTokens(tot), sharePct,
		humanTokens(sub.Usage.Input), humanTokens(sub.Usage.Output),
		humanTokens(sub.Usage.CacheRead), humanTokens(sub.Usage.CacheWrite), reasPart)
	l3 := fmt.Sprintf("%s%sTurns:%s %d  %sCacheHit:%s %.1f%%  %sToken cost:%s %s (%s)  %s[Enter:collapse]%s",
		bar, pal.bold, pal.reset, sub.Usage.Turns,
		pal.bold, pal.reset, cacheHit,
		pal.bold, pal.reset, costStr, perM,
		pal.dim, pal.reset)
	out := []string{l1, l2, l3}
	if len(childJobs) > 0 {
		var jParts []string
		for i, cj := range childJobs {
			if i >= 4 {
				jParts = append(jParts, fmt.Sprintf("+%d more", len(childJobs)-4))
				break
			}
			st := sessionJobState(cj)
			seg := fmt.Sprintf("%s [%s]", firstNonEmpty(cj.ID, "job"), st)
			if cj.Label != "" {
				seg += " " + truncateRunes(cj.Label, 18)
			}
			jParts = append(jParts, seg)
		}
		l4 := fmt.Sprintf("%s%sLinked Jobs (%d):%s %s  %s[Space:fold · Enter on job→Telemetry]%s",
			bar, pal.bold, len(childJobs), pal.reset,
			strings.Join(jParts, " · "), pal.dim, pal.reset)
		out = append(out, l4)
	}
	return out
}

// ---------------------------------------------------------------- formatting helpers

func sessionViewFmtCost(c *float64, privacy int) string {
	if c == nil {
		return "-"
	}
	if privacy >= 2 {
		return "$***"
	}
	return humanCost(c, false)
}

func sessionViewFmtRateCost(perHour float64, privacy int) string {
	if privacy >= 2 {
		return "$***/h"
	}
	v := sessionFiniteNonNeg(perHour)
	switch {
	case v >= 100:
		return fmt.Sprintf("$%.0f/h", v)
	case v >= 10:
		return fmt.Sprintf("$%.1f/h", v)
	default:
		return fmt.Sprintf("$%.2f/h", v)
	}
}

func sessionViewFmtBucketCost(cost float64, privacy int) string {
	if privacy >= 2 {
		return "$***"
	}
	v := sessionFiniteNonNeg(cost)
	if v >= 100 {
		return fmt.Sprintf("$%.1f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

func sessionViewFmtAxisCost(top float64, privacy int) string {
	if privacy >= 2 {
		return "$***"
	}
	return "$" + jobViewFmtAxisNum(sessionFiniteNonNeg(top))
}

func sessionViewFmtTokenRate(tpm float64) string {
	v := sessionFiniteNonNeg(tpm)
	switch {
	case v >= 1e9:
		return fmt.Sprintf("%.2fB/m", v/1e9)
	case v >= 1e6:
		return fmt.Sprintf("%.1fM/m", v/1e6)
	case v >= 1e3:
		return fmt.Sprintf("%.1fK/m", v/1e3)
	default:
		return fmt.Sprintf("%.0f/m", v)
	}
}

func sessionViewFmtShortDur(sec float64) string {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return "0s"
	}
	total := int64(math.Round(sec))
	if total < 60 {
		return fmt.Sprintf("%ds", total)
	}
	if total < 3600 {
		return fmt.Sprintf("%dm%02ds", total/60, total%60)
	}
	if total < 100*3600 {
		return fmt.Sprintf("%dh%02dm", total/3600, (total%3600)/60)
	}
	return fmt.Sprintf("%dd%02dh", total/86400, (total%86400)/3600)
}

func sessionViewFmtTokenAxis(top float64) string {
	v := sessionFiniteNonNeg(top)
	switch {
	case v >= 1e9:
		return jobViewFmtAxisNum(v/1e9) + "B"
	case v >= 1e6:
		return jobViewFmtAxisNum(v/1e6) + "M"
	case v >= 1e3:
		return jobViewFmtAxisNum(v/1e3) + "K"
	default:
		return jobViewFmtAxisNum(v)
	}
}

// ---------------------------------------------------------------- tuiModel Session View wiring

func (m *tuiModel) ensureSessionViewCache() *tuiSessionViewCache {
	if m.sessionViewCache == nil {
		m.sessionViewCache = &tuiSessionViewCache{}
	}
	return m.sessionViewCache
}

func (m *tuiModel) sessionViewTreeItems() []TuiSessionTreeItem {
	items, _, _, _ := m.ensureSessionViewCache().getTree(m.sessionViewSession, &m.sessionViewState)
	return items
}

func (m *tuiModel) ensureSessionCollapsedMap() map[string]bool {
	if m.sessionViewState.CollapsedSubs == nil {
		_, eff := m.ensureSessionViewCache().getAssoc(m.sessionViewSession)
		cp := make(map[string]bool, len(eff))
		for k, v := range eff {
			cp[k] = v
		}
		m.sessionViewState.CollapsedSubs = cp
		m.sessionViewState.collapseGen++
	}
	return m.sessionViewState.CollapsedSubs
}

func (m *tuiModel) focusSessionTreeItemByKey(kind, id string) {
	items := m.sessionViewTreeItems()
	for i, it := range items {
		if it.Kind == kind && it.ID == id {
			m.sessionViewState.Cursor = i
			return
		}
	}
	if len(items) == 0 {
		m.sessionViewState.Cursor = 0
		m.sessionViewState.Scroll = 0
	} else if m.sessionViewState.Cursor >= len(items) {
		m.sessionViewState.Cursor = len(items) - 1
	}
}

func (m *tuiModel) toggleSessionSubagentFold(subID string, forceCollapse *bool) {
	if subID == "" {
		return
	}
	cm := m.ensureSessionCollapsedMap()
	if forceCollapse != nil {
		cm[subID] = *forceCollapse
	} else {
		cm[subID] = !cm[subID]
	}
	m.sessionViewState.collapseGen++
	m.focusSessionTreeItemByKey(sessionTreeKindSubagent, subID)
}

func (m *tuiModel) toggleSessionTreeExpandAll() {
	assoc, _ := m.ensureSessionViewCache().getAssoc(m.sessionViewSession)
	var withChildren []string
	for _, sub := range m.sessionViewSession.Subagents {
		if len(assoc.BySubagent[sub.Session]) > 0 {
			withChildren = append(withChildren, sub.Session)
		}
	}
	if len(withChildren) == 0 {
		m.notice = "no subagent job branches to toggle"
		return
	}
	items := m.sessionViewTreeItems()
	var anchorKind, anchorID, anchorParent string
	if len(items) > 0 {
		cur := items[jobViewClampInt(m.sessionViewState.Cursor, 0, len(items)-1)]
		anchorKind, anchorID, anchorParent = cur.Kind, cur.ID, cur.ParentSubID
	}

	cm := m.ensureSessionCollapsedMap()
	anyCollapsed := false
	for _, id := range withChildren {
		if cm[id] {
			anyCollapsed = true
			break
		}
	}
	collapseAll := !anyCollapsed
	for _, id := range withChildren {
		cm[id] = collapseAll
	}
	m.sessionViewState.collapseGen++
	if collapseAll {
		m.notice = "tree: collapsed all"
		if anchorKind == sessionTreeKindJob && anchorParent != "" {
			m.focusSessionTreeItemByKey(sessionTreeKindSubagent, anchorParent)
			return
		}
	} else {
		m.notice = "tree: expanded all"
	}
	if anchorID != "" {
		m.focusSessionTreeItemByKey(anchorKind, anchorID)
	}
}

func (m *tuiModel) moveSessionTreeCursor(delta int) {
	items := m.sessionViewTreeItems()
	if len(items) == 0 {
		m.sessionViewState.Cursor = 0
		m.sessionViewState.Scroll = 0
		return
	}
	c := m.sessionViewState.Cursor + delta
	if c < 0 {
		c = 0
	}
	if c >= len(items) {
		c = len(items) - 1
	}
	m.sessionViewState.Cursor = c
}

func (m *tuiModel) activateSessionTreeItem() {
	items := m.sessionViewTreeItems()
	if len(items) == 0 {
		return
	}
	idx := jobViewClampInt(m.sessionViewState.Cursor, 0, len(items)-1)
	it := items[idx]
	switch it.Kind {
	case sessionTreeKindSubagent:
		if m.sessionViewState.ExpandedSubID == it.ID {
			m.sessionViewState.ExpandedSubID = ""
		} else {
			m.sessionViewState.ExpandedSubID = it.ID
		}
		m.notice = ""
	case sessionTreeKindJob:
		if it.CoordJob != nil {
			jb := *it.CoordJob
			if jb.Host == "" {
				jb.Host = m.sessionViewSession.Host
			}
			job := JobSummaryFromLinkedCoordJob(jb, m.activeRecentJobs())
			m.jumpSessionToJob(job)
		}
	}
}

func (m *tuiModel) handleSessionViewKey(ev tuiKeyEvent) (requery bool, refresh bool, forceQuota bool) {
	plotW := m.sessionViewLayout.GraphWidth
	if plotW <= 0 {
		plotW = max(40, m.layout.lastWidth)
	}
	switch ev.kind {
	case keyEsc:
		m.sessionGraphMouse.reset()
		if m.sessionViewState.ScrubPinned || m.sessionViewState.ScrubCol >= 0 {
			m.sessionViewState.ScrubPinned = false
			m.sessionViewState.ScrubCol = -1
			m.notice = ""
			return false, false, false
		}
		m.popNavFrame()
		return false, false, false
	case keyBackspace:
		m.sessionGraphMouse.reset()
		m.popNavFrame()
		return false, false, false
	case keyLeft:
		items := m.sessionViewTreeItems()
		if len(items) == 0 {
			return false, false, false
		}
		idx := jobViewClampInt(m.sessionViewState.Cursor, 0, len(items)-1)
		it := items[idx]
		if it.Kind == sessionTreeKindSubagent && it.ChildJobCount > 0 && !it.Collapsed {
			col := true
			m.toggleSessionSubagentFold(it.ID, &col)
			m.notice = ""
		} else if it.Kind == sessionTreeKindJob && it.Depth > 0 && it.ParentSubID != "" {
			m.focusSessionTreeItemByKey(sessionTreeKindSubagent, it.ParentSubID)
			m.notice = ""
		} else if it.Kind == sessionTreeKindSubagent && m.sessionViewState.ExpandedSubID == it.ID {
			m.sessionViewState.ExpandedSubID = ""
			m.notice = ""
		}
		return false, false, false
	case keyRight:
		items := m.sessionViewTreeItems()
		if len(items) == 0 {
			return false, false, false
		}
		idx := jobViewClampInt(m.sessionViewState.Cursor, 0, len(items)-1)
		it := items[idx]
		if it.Kind == sessionTreeKindSubagent && it.ChildJobCount > 0 {
			if it.Collapsed {
				col := false
				m.toggleSessionSubagentFold(it.ID, &col)
				m.notice = ""
			} else if idx+1 < len(items) && items[idx+1].Depth > 0 && items[idx+1].ParentSubID == it.ID {
				m.sessionViewState.Cursor = idx + 1
				m.notice = ""
			}
		} else if it.Kind == sessionTreeKindSubagent && m.sessionViewState.ExpandedSubID != it.ID {
			m.sessionViewState.ExpandedSubID = it.ID
			m.notice = ""
		}
		return false, false, false
	case keyMouse:
		if dir, isWheel := tuiMouseWheelDir(ev.mouseBtn); isWheel {
			if dir != 0 {
				m.moveSessionTreeCursor(dir)
			}
			return false, false, false
		}
		var gBounds tuiGraphBounds
		if m.sessionViewSeries != nil && m.sessionViewSeries.Loaded && m.sessionViewLayout.GraphTopRow >= 0 && m.sessionViewLayout.GraphWidth > 0 {
			gBounds = tuiGraphBounds{
				topRow:       m.sessionViewTopRow + m.sessionViewLayout.GraphTopRow,
				botRow:       m.sessionViewTopRow + m.sessionViewLayout.GraphBotRow,
				plotStartCol: 1,
				plotWidth:    m.sessionViewLayout.GraphWidth,
			}
		}
		if m.sessionGraphMouse.handleMouse(ev, gBounds, &m.sessionViewState.ScrubCol, &m.sessionViewState.ScrubPinned) {
			return false, false, false
		}
		if ev.mouseRelease || tuiIsPureMouseMotion(ev) {
			return false, false, false
		}
		switch ev.mouseBtn & 3 {
		case 2: // right click
			return m.handleSessionViewKey(tuiKeyEvent{kind: keyEsc})
		case 0: // left click outside graph
			if m.layout.lastHeight > 0 && ev.mouseRow == m.layout.lastHeight {
				m.popNavFrame()
				return false, false, false
			}
			if m.sessionViewLayout.TreeStartRow >= 0 {
				relRow := ev.mouseRow - (m.sessionViewTopRow + m.sessionViewLayout.TreeStartRow)
				if relRow >= 0 && relRow < len(m.sessionViewLayout.TreeRowMap) {
					if itemIdx := m.sessionViewLayout.TreeRowMap[relRow]; itemIdx >= 0 {
						if itemIdx == m.sessionViewState.Cursor {
							m.activateSessionTreeItem()
						} else {
							m.sessionViewState.Cursor = itemIdx
						}
					}
				}
			}
		}
		return false, false, false
	case keyUp:
		m.moveSessionTreeCursor(-1)
	case keyDown:
		m.moveSessionTreeCursor(1)
	case keyPgUp, keyCtrlU:
		m.moveSessionTreeCursor(-10)
	case keyPgDn, keyCtrlD:
		m.moveSessionTreeCursor(10)
	case keyHome:
		m.sessionViewState.Cursor = 0
		m.sessionViewState.Scroll = 0
	case keyEnd:
		m.moveSessionTreeCursor(100000)
	case keyEnter:
		m.activateSessionTreeItem()
	case keyChar:
		switch ev.ch {
		case 'q', 'Q':
			m.quit = true
		case 'j':
			m.moveSessionTreeCursor(1)
		case 'k':
			m.moveSessionTreeCursor(-1)
		case 'J':
			m.moveSessionTreeCursor(5)
		case 'K':
			m.moveSessionTreeCursor(-5)
		case 'G':
			m.moveSessionTreeCursor(100000)
		case ' ':
			items := m.sessionViewTreeItems()
			if len(items) > 0 {
				idx := jobViewClampInt(m.sessionViewState.Cursor, 0, len(items)-1)
				it := items[idx]
				if it.Kind == sessionTreeKindSubagent && it.ChildJobCount > 0 {
					m.toggleSessionSubagentFold(it.ID, nil)
					m.notice = ""
				} else {
					m.activateSessionTreeItem()
				}
			}
		case 'e':
			m.toggleSessionTreeExpandAll()
		case 'c':
			if m.sessionViewState.Metric == "spend" {
				m.sessionViewState.Metric = "tokens"
				m.notice = "session graph: tokens/min"
			} else {
				m.sessionViewState.Metric = "spend"
				m.notice = "session graph: token spend ($/h)"
			}
		case 'g':
			if m.sessionViewSeries != nil && m.sessionViewSeries.Loaded && !m.sessionViewSeries.HasHostTelemetry {
				reason := firstNonEmpty(strings.TrimSpace(m.sessionViewSeries.HostErr), "bedside offline")
				m.notice = "host telemetry unavailable (" + reason + ")"
			} else {
				m.sessionViewState.HostExpanded = !m.sessionViewState.HostExpanded
				loadingSuffix := ""
				if m.sessionViewSeries == nil || !m.sessionViewSeries.Loaded {
					loadingSuffix = " (loading...)"
				}
				if m.sessionViewState.HostExpanded {
					m.notice = "host telemetry: expanded" + loadingSuffix
				} else {
					m.notice = "host telemetry: compact" + loadingSuffix
				}
			}
		case 'f':
			m.sessionViewState.FilterMode = NextSessionFilterMode(m.sessionViewState.FilterMode)
			m.sessionViewState.Cursor = 0
			m.sessionViewState.Scroll = 0
			m.notice = "filter: " + m.sessionViewState.FilterMode
		case 's':
			m.sessionViewState.SortMode = NextSessionSortMode(m.sessionViewState.SortMode)
			m.sessionViewState.Cursor = 0
			m.sessionViewState.Scroll = 0
			m.notice = "sort: " + m.sessionViewState.SortMode
		case '[', ',':
			if m.sessionViewSeries != nil && m.sessionViewSeries.Loaded {
				m.sessionGraphMouse.reset()
				SessionViewStepScrub(&m.sessionViewState, plotW, -1)
			}
		case ']', '.':
			if m.sessionViewSeries != nil && m.sessionViewSeries.Loaded {
				m.sessionGraphMouse.reset()
				SessionViewStepScrub(&m.sessionViewState, plotW, 1)
			}
		case 'p':
			m.privacy = (m.privacy + 1) % 3
			m.notice = "privacy: " + tuiPrivacyLabel(m.privacy)
		case 'r':
			m.sessionGraphMouse.reset()
			m.refreshActiveSessionFromSnap()
			invalidateRemoteBedsideCache(m.sessionViewSession.Host, "session", m.sessionViewSession.Session)
			m.sessionViewSeries = nil
			m.sessionViewNeedsFetch = true
			m.notice = "reloading session telemetry..."
		}
	}
	return false, false, false
}

func (m *tuiModel) refreshActiveSessionFromSnap() {
	if !m.sessionViewOpen || m.sessionViewSession.Session == "" {
		return
	}
	for _, s := range m.snap.linked.Sessions {
		if s.Session == m.sessionViewSession.Session && strings.EqualFold(s.Kind, m.sessionViewSession.Kind) &&
			(m.sessionViewSession.Host == "" || s.Host == "" || fleetHostsMatch(m.sessionViewSession.Host, s.Host)) {
			m.sessionViewSession = s
			m.sessionViewCache = nil
			return
		}
	}
}

func redactLinkedCoordJobs(jobs []LinkedCoordJob, r *tuiPrivacyRedactor) []LinkedCoordJob {
	if r == nil || r.level <= 0 || len(jobs) == 0 {
		return jobs
	}
	out := make([]LinkedCoordJob, len(jobs))
	for i, jb := range jobs {
		if jb.ExitCode != nil {
			c := *jb.ExitCode
			jb.ExitCode = &c
		}
		if jb.Host != "" {
			jb.Host = r.host(jb.Host)
		}
		jb.Agent = r.agentName(jb.Agent)
		jb.Repo = r.repo(jb.Repo)
		if jb.Label != "" {
			jb.Label = r.alias("job", jb.Label)
		}
		if r.level >= 2 && jb.ID != "" {
			jb.ID = strings.ToUpper(r.alias("j", jb.ID))
		}
		out[i] = jb
	}
	return out
}

func redactSessionTreeItems(items []TuiSessionTreeItem, r *tuiPrivacyRedactor) []TuiSessionTreeItem {
	if r == nil || r.level <= 0 || len(items) == 0 {
		return items
	}
	out := make([]TuiSessionTreeItem, len(items))
	for i, it := range items {
		if it.ParentSubID != "" {
			it.ParentSubID = r.alias("sub", it.ParentSubID)
		}
		switch it.Kind {
		case sessionTreeKindSubagent:
			if it.ID != "" {
				it.ID = r.alias("sub", it.ID)
			}
			if it.Subagent != nil {
				sub := *it.Subagent
				sub.Usage = cloneTokenUsage(sub.Usage)
				if sub.Session != "" {
					sub.Session = r.alias("sub", sub.Session)
				}
				if sub.Cwd != "" {
					sub.Cwd = "~/" + r.alias("path", sub.Cwd)
				}
				if sub.Repo != "" {
					sub.Repo = r.repo(sub.Repo)
				}
				it.Subagent = &sub
			}
		case sessionTreeKindJob:
			if it.Label != "" {
				it.Label = r.alias("job", it.Label)
			}
			if r.level >= 2 && it.ID != "" {
				it.ID = strings.ToUpper(r.alias("j", it.ID))
			}
			if it.CoordJob != nil {
				jb := *it.CoordJob
				jb.Agent = r.agentName(jb.Agent)
				jb.Repo = r.repo(jb.Repo)
				if jb.Label != "" {
					jb.Label = r.alias("job", jb.Label)
				}
				if r.level >= 2 && jb.ID != "" {
					jb.ID = strings.ToUpper(r.alias("j", jb.ID))
				}
				it.CoordJob = &jb
			}
		}
		out[i] = it
	}
	return out
}
