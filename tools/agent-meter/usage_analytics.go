package meter

// CodexBar-style usage analytics, reset-aligned rolling quota windows, daily
// sparkline & multi-row terminal bar charts, per-provider project breakdowns,
// inline reserve/expiry/reset-credit formatters, and fast bounded agent
// storage footprint scanning.

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

const (
	defaultAnalyticsDays    = 30
	defaultRollingWindowSec = 7 * 86400
	defaultMaxWalkFiles     = 50000
)

var sparklineBlocks = []rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}

// DailyPoint holds one local calendar day's aggregated token & cost totals.
type DailyPoint struct {
	Date           string  `json:"date"` // YYYY-MM-DD (local time)
	Tokens         int64   `json:"tokens"`
	Cost           float64 `json:"cost"`
	HasCost        bool    `json:"has_cost"`
	Turns          int64   `json:"turns"`
	TopModel       string  `json:"top_model,omitempty"`
	TopModelTokens int64   `json:"top_model_tokens,omitempty"`
	TopModelCost   float64 `json:"top_model_cost,omitempty"`
}

// RollingWindowStat summarizes token & cost spend for one reset-aligned window
// (e.g. "Current window", "Previous window", "2 windows ago", "3 windows ago").
type RollingWindowStat struct {
	Label    string  `json:"label"`
	StartTS  int64   `json:"start_ts"`
	EndTS    int64   `json:"end_ts"`
	Tokens   int64   `json:"tokens"`
	Cost     float64 `json:"cost"`
	HasCost  bool    `json:"has_cost"`
	Turns    int64   `json:"turns"`
	TopModel string  `json:"top_model,omitempty"`
}

// ProjectUsageRow summarizes one repository's share of 30-day provider usage.
type ProjectUsageRow struct {
	Repo     string  `json:"repo"`
	Tokens   int64   `json:"tokens"`
	Cost     float64 `json:"cost"`
	HasCost  bool    `json:"has_cost"`
	SharePct float64 `json:"share_pct"`
	Turns    int64   `json:"turns"`
}

// ProviderAnalyticsSummary aggregates CodexBar-style 30-day usage, today's
// spend, reset-aligned rolling quota windows, daily series, and top projects
// for a single quota provider (or all agents when Provider == "").
type ProviderAnalyticsSummary struct {
	Provider         string              `json:"provider"`
	Today            DailyPoint          `json:"today"`
	Window30dTokens  int64               `json:"window_30d_tokens"`
	Window30dCost    float64             `json:"window_30d_cost"`
	Window30dHasCost bool                `json:"window_30d_has_cost,omitempty"`
	TopModel         string              `json:"top_model,omitempty"`
	RecentWindows    []RollingWindowStat `json:"recent_windows"`
	Daily            []DailyPoint        `json:"daily"`
	TopProjects      []ProjectUsageRow   `json:"top_projects,omitempty"`
}

// AgentStorageEntry reports the local disk footprint of one coding agent.
type AgentStorageEntry struct {
	Agent      string   `json:"agent"`
	Bytes      int64    `json:"bytes"`
	HumanBytes string   `json:"human_bytes"`
	Files      int64    `json:"files"`
	Paths      []string `json:"paths"`
	Truncated  bool     `json:"truncated,omitempty"`
}

// AgentStorageReport summarizes disk usage across all tracked coding agents.
type AgentStorageReport struct {
	Entries    []AgentStorageEntry `json:"entries"`
	TotalBytes int64               `json:"total_bytes"`
	HumanBytes string              `json:"human_bytes"`
	TotalFiles int64               `json:"total_files"`
	Truncated  bool                `json:"truncated,omitempty"`
	DurationMS int64               `json:"duration_ms"`
}

// ---------------------------------------------------------------- provider mapping

// ProviderAgentKinds maps a quota provider name (e.g. "copilot", "cursor",
// "claude") to the UsageBucket.Kind values that belong to it. Returns nil for
// "" or "all" (meaning match all agent kinds).
func ProviderAgentKinds(provider string) []string {
	p := strings.ToLower(strings.TrimSpace(provider))
	switch p {
	case "", "all":
		return nil
	case "claude":
		return []string{"claude"}
	case "codex":
		return []string{"codex"}
	case "agy":
		return []string{"agy"}
	case "grok":
		return []string{"grok"}
	case "copilot":
		return []string{"copilot", "vscode-copilot"}
	case "gemini":
		return []string{"gemini"}
	case "cursor":
		return []string{"cursor", "cursor-agent"}
	case "opencode-go":
		return []string{"opencode"}
	default:
		return []string{p}
	}
}

// matchProviderKind reports whether bucket kind k belongs to normalized
// provider p ("" or "all" matches every kind), with zero allocations.
func matchProviderKind(normProv, kind string) bool {
	switch normProv {
	case "", "all":
		return true
	case "copilot":
		return strings.EqualFold(kind, "copilot") || strings.EqualFold(kind, "vscode-copilot")
	case "cursor":
		return strings.EqualFold(kind, "cursor") || strings.EqualFold(kind, "cursor-agent")
	case "opencode-go":
		return strings.EqualFold(kind, "opencode")
	default:
		return strings.EqualFold(kind, normProv)
	}
}

// providerUsesAgentKinds reports whether a quota provider name maps to
// coding-agent UsageBucket kinds rather than a provider ID stored on buckets.
func providerUsesAgentKinds(normProv string) bool {
	if normProv == "" || normProv == "all" || normProv == "opencode-go" {
		return true
	}
	return contains(AgentKinds, normProv)
}

// matchProviderBucket matches a normalized provider filter against a bucket,
// supporting both agent-kind quota providers (e.g. copilot) and upstream
// provider IDs recorded for multi-provider harnesses (e.g. openrouter).
func matchProviderBucket(normProv, kind, provider, model string) bool {
	if normProv == "" || normProv == "all" {
		return true
	}
	if providerUsesAgentKinds(normProv) {
		return matchProviderKind(normProv, kind)
	}
	return providerGroupKey(kind, provider, model) == normProv
}

// ---------------------------------------------------------------- daily series

type modelEntry struct {
	name    string
	tokens  int64
	cost    float64
	hasCost bool
}

type modelSlice []modelEntry

func (ms *modelSlice) add(name string, tok int64, cost float64, hasCost bool) {
	s := *ms
	for i := range s {
		if s[i].name == name {
			s[i].tokens += tok
			if hasCost {
				s[i].cost += cost
				s[i].hasCost = true
			}
			return
		}
	}
	*ms = append(s, modelEntry{name: name, tokens: tok, cost: cost, hasCost: hasCost})
}

const modelCounterMapThreshold = 16

// modelCounter accumulates per-model token and cost totals with zero map
// allocations for small model counts (<= 16), lazily promoting to an O(1)
// index map for high-cardinality accounts (e.g. OpenRouter / multi-provider).
type modelCounter struct {
	entries []modelEntry
	idx     map[string]int
}

func (mc *modelCounter) len() int {
	return len(mc.entries)
}

func (mc *modelCounter) add(name string, tok int64, cost float64, hasCost bool) {
	if mc.idx != nil {
		if i, ok := mc.idx[name]; ok {
			e := &mc.entries[i]
			e.tokens += tok
			if hasCost {
				e.cost += cost
				e.hasCost = true
			}
			return
		}
		mc.idx[name] = len(mc.entries)
		mc.entries = append(mc.entries, modelEntry{name: name, tokens: tok, cost: cost, hasCost: hasCost})
		return
	}
	for i := range mc.entries {
		if mc.entries[i].name == name {
			mc.entries[i].tokens += tok
			if hasCost {
				mc.entries[i].cost += cost
				mc.entries[i].hasCost = true
			}
			return
		}
	}
	mc.entries = append(mc.entries, modelEntry{name: name, tokens: tok, cost: cost, hasCost: hasCost})
	if len(mc.entries) > modelCounterMapThreshold {
		idx := make(map[string]int, len(mc.entries)*2)
		for i := range mc.entries {
			idx[mc.entries[i].name] = i
		}
		mc.idx = idx
	}
}

func (mc *modelCounter) pickTop() (name string, tokens int64, cost float64) {
	return modelSlice(mc.entries).pickTop()
}

func (ms modelSlice) pickTop() (name string, tokens int64, cost float64) {
	if len(ms) == 0 {
		return "", 0, 0
	}
	hasKnown := false
	for i := range ms {
		if ms[i].name != "" && ms[i].name != "unknown" && ms[i].tokens > 0 {
			hasKnown = true
			break
		}
	}
	bestIdx := -1
	for i := range ms {
		e := &ms[i]
		if e.name == "" || (hasKnown && e.name == "unknown") {
			continue
		}
		if bestIdx < 0 {
			bestIdx = i
			continue
		}
		b := &ms[bestIdx]
		if e.tokens > b.tokens ||
			(e.tokens == b.tokens && e.cost > b.cost) ||
			(e.tokens == b.tokens && e.cost == b.cost && e.name < b.name) {
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return "", 0, 0
	}
	return ms[bestIdx].name, ms[bestIdx].tokens, ms[bestIdx].cost
}

// makeContiguousDayWindow returns days contiguous local-calendar DailyPoints
// ending on the local calendar day of now, plus exact local-midnight Unix
// timestamps bounds[0..days] such that day i is [bounds[i], bounds[i+1]).
func makeContiguousDayWindow(days int, now int64) ([]DailyPoint, []int64) {
	if days <= 0 {
		days = defaultAnalyticsDays
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	nowLocal := time.Unix(now, 0).Local()
	today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, nowLocal.Location())
	start := today.AddDate(0, 0, -(days - 1))

	points := make([]DailyPoint, days)
	bounds := make([]int64, days+1)
	for i := 0; i < days; i++ {
		t := start.AddDate(0, 0, i)
		points[i] = DailyPoint{Date: t.Format("2006-01-02")}
		bounds[i] = t.Unix()
	}
	bounds[days] = start.AddDate(0, 0, days).Unix()
	return points, bounds
}

// dayIndexForTS maps a Unix timestamp to its local-calendar day index in
// bounds[0..days] using O(1) integer arithmetic with DST adjustment (zero
// time.Format calls or string allocations). Returns -1 if outside the window.
func dayIndexForTS(ts int64, bounds []int64) int {
	n := len(bounds) - 1
	if n <= 0 || ts < bounds[0] || ts >= bounds[n] {
		return -1
	}
	idx := int((ts - bounds[0]) / 86400)
	if idx >= n {
		idx = n - 1
	}
	for idx > 0 && ts < bounds[idx] {
		idx--
	}
	for idx+1 < n && ts >= bounds[idx+1] {
		idx++
	}
	return idx
}

func makeContiguousDays(days int, now int64) ([]DailyPoint, map[string]int) {
	points, _ := makeContiguousDayWindow(days, now)
	dateIdx := make(map[string]int, len(points))
	for i := range points {
		dateIdx[points[i].Date] = i
	}
	return points, dateIdx
}

func buildDailySeriesForKinds(buckets map[string]*UsageBucket, kinds map[string]bool, days int, now int64) []DailyPoint {
	points, bounds := makeContiguousDayWindow(days, now)
	dayModels := make([]modelCounter, len(points))

	for _, b := range buckets {
		if b == nil || b.TS <= 0 {
			continue
		}
		idx := dayIndexForTS(b.TS, bounds)
		if idx < 0 {
			continue
		}
		if kinds != nil && !kinds[b.Kind] && !kinds[strings.ToLower(b.Kind)] {
			continue
		}
		tok := b.Usage.Total()
		p := &points[idx]
		p.Tokens += tok
		p.Turns += b.Usage.Turns
		var c float64
		hasC := false
		if b.Usage.Cost != nil && !math.IsNaN(*b.Usage.Cost) && !math.IsInf(*b.Usage.Cost, 0) {
			c = *b.Usage.Cost
			p.Cost += c
			p.HasCost = true
			hasC = true
		}
		if b.Model != "" {
			dayModels[idx].add(b.Model, tok, c, hasC)
		}
	}

	for i := range points {
		if dayModels[i].len() > 0 {
			m, mt, mc := dayModels[i].pickTop()
			points[i].TopModel = m
			points[i].TopModelTokens = mt
			points[i].TopModelCost = mc
		}
	}
	return points
}

// BuildDailySeries builds a contiguous days-long local-time daily series
// (default 30) ending today with zero-filled gaps for alignment.
func BuildDailySeries(buckets map[string]*UsageBucket, agentFilter string, days int, now int64) []DailyPoint {
	var kinds map[string]bool
	fa := strings.ToLower(strings.TrimSpace(agentFilter))
	if fa != "" && fa != "all" {
		kinds = map[string]bool{fa: true}
	}
	return buildDailySeriesForKinds(buckets, kinds, days, now)
}

// BuildDailySeriesFromRows builds a contiguous days-long daily series ending
// today from UsageRow entries keyed by YYYY-MM-DD (such as UsageTracker.Query
// with by="day" or merged fleet daily rows).
func BuildDailySeriesFromRows(rows []UsageRow, days int, now int64) []DailyPoint {
	points, dateIdx := makeContiguousDays(days, now)
	for _, r := range rows {
		idx, ok := dateIdx[strings.TrimSpace(r.Key)]
		if !ok {
			continue
		}
		tok := r.Total
		if tok == 0 {
			tok = r.Input + r.Output + r.CacheRead + r.CacheWrite
		}
		p := &points[idx]
		p.Tokens += tok
		p.Turns += r.Turns
		if r.Cost != nil && !math.IsNaN(*r.Cost) && !math.IsInf(*r.Cost, 0) {
			p.Cost += *r.Cost
			p.HasCost = true
		}
	}
	return points
}

// BuildDailySeries returns a contiguous daily series from the tracker's loaded
// buckets (safe for concurrent callers).
func (u *UsageTracker) BuildDailySeries(agentFilter string, days int, now int64) []DailyPoint {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ensureLoaded()
	return BuildDailySeries(u.state.Buckets, agentFilter, days, now)
}

// ---------------------------------------------------------------- sparkline & bar chart

func dailyMetricValue(p DailyPoint, byCost bool) float64 {
	if byCost {
		if !p.HasCost || p.Cost <= 0 || math.IsNaN(p.Cost) || math.IsInf(p.Cost, 0) {
			return 0
		}
		return p.Cost
	}
	if p.Tokens <= 0 {
		return 0
	}
	return float64(p.Tokens)
}

// resampleDailyValues maps n daily points cleanly to cols columns. When
// downsampling (n > cols), each column takes the maximum value in its slice so
// single-day peaks remain visually faithful to the Y-axis peak label. When
// upsampling (n < cols), each column samples proportionally across [0, n).
func resampleDailyValues(points []DailyPoint, byCost bool, cols int) (vals []float64, maxVal float64) {
	if cols <= 0 || len(points) == 0 {
		return nil, 0
	}
	n := len(points)
	vals = make([]float64, cols)
	if n == cols {
		for i, p := range points {
			v := dailyMetricValue(p, byCost)
			vals[i] = v
			if v > maxVal {
				maxVal = v
			}
		}
		return vals, maxVal
	}
	if n > cols {
		for c := 0; c < cols; c++ {
			lo := c * n / cols
			hi := (c + 1) * n / cols
			if hi <= lo {
				hi = lo + 1
			}
			if hi > n {
				hi = n
			}
			best := 0.0
			for i := lo; i < hi; i++ {
				if v := dailyMetricValue(points[i], byCost); v > best {
					best = v
				}
			}
			vals[c] = best
			if best > maxVal {
				maxVal = best
			}
		}
		return vals, maxVal
	}
	// n < cols: stretch proportionally across cols.
	for c := 0; c < cols; c++ {
		idx := c * n / cols
		if idx >= n {
			idx = n - 1
		}
		v := dailyMetricValue(points[idx], byCost)
		vals[c] = v
		if v > maxVal {
			maxVal = v
		}
	}
	return vals, maxVal
}

// RenderSparkline renders a 1-row Unicode block sparkline ('▁'..'█', ' ' for
// zero) aligned cleanly to width columns.
func RenderSparkline(points []DailyPoint, byCost bool, width int) string {
	if width <= 0 || len(points) == 0 {
		return ""
	}
	vals, maxVal := resampleDailyValues(points, byCost, width)
	out := make([]rune, len(vals))
	if maxVal <= 0 {
		for i := range out {
			out[i] = ' '
		}
		return string(out)
	}
	for i, v := range vals {
		if v <= 0 {
			out[i] = ' '
			continue
		}
		level := int(math.Round((v / maxVal) * float64(len(sparklineBlocks)-1)))
		if level < 0 {
			level = 0
		}
		if level >= len(sparklineBlocks) {
			level = len(sparklineBlocks) - 1
		}
		out[i] = sparklineBlocks[level]
	}
	return string(out)
}

func formatIntWithCommas(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + len(s)/3 + 1)
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func formatAxisValue(v float64, byCost bool) string {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		if byCost {
			return "$0"
		}
		return "0"
	}
	if byCost {
		if v < 10 {
			return fmt.Sprintf("$%.2f", v)
		}
		return "$" + formatIntWithCommas(int64(math.Floor(v)))
	}
	return humanTokens(int64(math.Round(v)))
}

func formatShortDate(iso string) string {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(iso))
	if err != nil {
		return iso
	}
	return t.Format("Jan 2")
}

func dayIdxToPlotCol(idx, dayCount, plotW int) int {
	if dayCount <= 1 || plotW <= 1 || idx <= 0 {
		return 0
	}
	if idx >= dayCount-1 {
		return plotW - 1
	}
	c := int(math.Round(float64(idx) * float64(plotW-1) / float64(dayCount-1)))
	if c < 0 {
		return 0
	}
	if c >= plotW {
		return plotW - 1
	}
	return c
}

func plotColToDayIdx(colOffset, plotW, dayCount int) int {
	if dayCount <= 1 || plotW <= 1 || colOffset <= 0 {
		return 0
	}
	if colOffset >= plotW-1 {
		return dayCount - 1
	}
	idx := int(math.Round(float64(colOffset) * float64(dayCount-1) / float64(plotW-1)))
	if idx < 0 {
		return 0
	}
	if idx >= dayCount {
		return dayCount - 1
	}
	return idx
}

func buildDateAxisLineWithCursor(points []DailyPoint, prefixW, plotW, selCol int, pal tuiPalette) string {
	if len(points) == 0 || plotW <= 0 {
		return ""
	}
	startLbl := formatShortDate(points[0].Date)
	endLbl := formatShortDate(points[len(points)-1].Date)
	buf := make([]rune, plotW)
	for i := range buf {
		buf[i] = ' '
	}
	place := func(pos int, s string) {
		for _, r := range s {
			if pos >= 0 && pos < plotW {
				buf[pos] = r
			}
			pos++
		}
	}
	switch {
	case len(points) == 1 || startLbl == endLbl:
		place(0, truncateRunes(startLbl, plotW))
	case plotW >= utf8.RuneCountInString(startLbl)+utf8.RuneCountInString(endLbl)+1:
		place(0, startLbl)
		place(plotW-utf8.RuneCountInString(endLbl), endLbl)
	default:
		place(0, truncateRunes(startLbl+".."+endLbl, plotW))
	}
	if selCol >= 0 && selCol < plotW {
		leftStr := string(buf[:selCol])
		rightStr := string(buf[selCol+1:])
		curClr := pal.yellow
		if pal.color {
			curClr = tuiColorAmber.BoldFG()
		}
		return strings.Repeat(" ", prefixW) + pal.dim + leftStr + pal.reset + curClr + "▲" + pal.reset + pal.dim + rightStr + pal.reset
	}
	return strings.Repeat(" ", prefixW) + pal.dim + string(buf) + pal.reset
}

// FormatDailyInspectLine builds a compact CodexBar-style single-day readout
// (e.g. "▸ Dec 13 (Sat): tok $371.67 · 877.4M tok · 4,120 turns · top: claude-opus-4-6 (tok $298.40)").
func FormatDailyInspectLine(p DailyPoint, pinned bool, width int, pal tuiPalette) string {
	dateStr := formatShortDate(p.Date)
	if t, err := time.Parse("2006-01-02", strings.TrimSpace(p.Date)); err == nil {
		dateStr = t.Format("Jan 2 (Mon)")
	}
	marker := "▸"
	if pinned {
		marker = "◆"
	}
	clr := pal.yellow
	if pal.color {
		clr = tuiColorAmber.BoldFG()
	}
	if p.Tokens <= 0 && !p.HasCost {
		txt := fmt.Sprintf(" %s%s %s:%s %sno usage recorded%s", clr, marker, dateStr, pal.reset, pal.dim, pal.reset)
		return tuiFit(txt, width)
	}
	var stats []string
	if p.HasCost {
		stats = append(stats, fmt.Sprintf("tok $%.2f", p.Cost))
	}
	stats = append(stats, humanTokens(p.Tokens)+" tok")
	if p.Turns > 0 {
		stats = append(stats, formatIntWithCommas(p.Turns)+" turns")
	}
	detail := strings.Join(stats, " · ")
	if p.TopModel != "" {
		topPart := "top: " + p.TopModel
		if p.TopModelCost > 0 {
			topPart += fmt.Sprintf(" (tok $%.2f)", p.TopModelCost)
		} else if p.TopModelTokens > 0 {
			topPart += " (" + humanTokens(p.TopModelTokens) + ")"
		}
		detail += " · " + topPart
	}
	hint := ""
	if pinned {
		hint = "  [/] step · Esc clear"
	}
	line := fmt.Sprintf(" %s%s %s:%s %s%s%s%s", clr, marker, dateStr, pal.reset, detail, pal.dim, hint, pal.reset)
	return tuiFit(line, width)
}

// RenderDailyBarChart renders a multi-row terminal bar chart with Y-axis
// peak/mid/zero labels and start/end date labels, degrading gracefully to a
// 1-row sparkline on narrow (<24 cols) or short (height<=1) screens.
func RenderDailyBarChart(points []DailyPoint, byCost bool, width, height int, pal tuiPalette) []string {
	lines, _, _ := RenderDailyBarChartWithCursor(points, byCost, width, height, -1, pal)
	return lines
}

// RenderDailyBarChartWithCursor renders RenderDailyBarChart with an optional
// highlighted day cursor (selectedIdx in [0, len(points))), returning the
// rendered lines along with the Y-axis prefix width and plot width in columns
// for exact mouse hover/click hit-testing.
func RenderDailyBarChartWithCursor(points []DailyPoint, byCost bool, width, height, selectedIdx int, pal tuiPalette) ([]string, int, int) {
	return RenderDailyBarChartWithCursorCol(points, byCost, width, height, selectedIdx, -1, pal)
}

type dailyTrendCacheKey struct {
	width      int
	height     int
	byCost     bool
	palColor   bool
	n          int
	seriesHash uint64
}

// tuiDailyTrendCache caches the precomputed Braille grid and Y-axis prefixes
// for the 2:Usage 30-day trend chart so hovering/dragging across columns only
// stamps the crosshair and date-axis caret in O(height).
type tuiDailyTrendCache struct {
	ok        bool
	key       dailyTrendCacheKey
	datesSnap []string
	valsSnap  []float64
	prefixW   int
	plotW     int
	yPrefixes []string
	grid      *tuiBrailleGrid
	lastOK    bool
	lastSel   int
	lastLines []string
}

func makeDailyTrendCacheKey(points []DailyPoint, byCost bool, width, height int, palColor bool) (dailyTrendCacheKey, []float64, float64) {
	rawVals := make([]float64, len(points))
	var mx float64
	// Ordered 64-bit FNV-1a hash over (index, date, value) so distinct curves
	// with identical sum/max never collide.
	const (
		fnvOffset64 uint64 = 14695981039346656037
		fnvPrime64  uint64 = 1099511628211
	)
	h := fnvOffset64
	for i, p := range points {
		v := dailyMetricValue(p, byCost)
		rawVals[i] = v
		if v > mx {
			mx = v
		}
		for j := 0; j < len(p.Date); j++ {
			h ^= uint64(p.Date[j])
			h *= fnvPrime64
		}
		h ^= 0xff
		h *= fnvPrime64
		bits := math.Float64bits(v)
		for shift := uint(0); shift < 64; shift += 8 {
			h ^= (bits >> shift) & 0xff
			h *= fnvPrime64
		}
	}
	k := dailyTrendCacheKey{
		width:      width,
		height:     height,
		byCost:     byCost,
		palColor:   palColor,
		n:          len(points),
		seriesHash: h,
	}
	return k, rawVals, mx
}

func (c *tuiDailyTrendCache) matchesSeries(points []DailyPoint, rawVals []float64) bool {
	if len(c.valsSnap) != len(rawVals) || len(c.datesSnap) != len(points) {
		return false
	}
	for i := range points {
		if c.datesSnap[i] != points[i].Date || math.Float64bits(c.valsSnap[i]) != math.Float64bits(rawVals[i]) {
			return false
		}
	}
	return true
}

func (c *tuiDailyTrendCache) Render(points []DailyPoint, byCost bool, width, height, selectedIdx, hoverCol int, pal tuiPalette) ([]string, int, int) {
	if c == nil || !pal.color || height < 3 || width < 24 || len(points) == 0 {
		return RenderDailyBarChartWithCursorCol(points, byCost, width, height, selectedIdx, hoverCol, pal)
	}
	k, rawVals, rawMax := makeDailyTrendCacheKey(points, byCost, width, height, pal.color)
	if !c.ok || c.key != k || !c.matchesSeries(points, rawVals) {
		plotH := height - 1
		peakLbl := formatAxisValue(rawMax, byCost)
		midLbl := ""
		if plotH >= 3 && rawMax > 0 {
			midLbl = formatAxisValue(rawMax/2.0, byCost)
			if midLbl == peakLbl {
				midLbl = ""
			}
		}
		zeroLbl := formatAxisValue(0, byCost)
		yLabelW := max(3, max(utf8.RuneCountInString(peakLbl), max(utf8.RuneCountInString(midLbl), utf8.RuneCountInString(zeroLbl))))
		prefixW := yLabelW + 3
		plotW := width - prefixW
		if plotW < 8 {
			c.ok = false
			return RenderDailyBarChartWithCursorCol(points, byCost, width, height, selectedIdx, hoverCol, pal)
		}
		bdr := pal.border
		if bdr == "" {
			bdr = pal.dim
		}
		midRow := plotH / 2
		yPrefixes := make([]string, plotH)
		for i := 0; i < plotH; i++ {
			r := plotH - 1 - i
			lbl := ""
			switch {
			case r == plotH-1 && rawMax > 0:
				lbl = peakLbl
			case r == 0:
				lbl = zeroLbl
			case plotH >= 3 && r == midRow && midLbl != "":
				lbl = midLbl
			}
			yPrefixes[i] = fmt.Sprintf("%s%*s │%s ", bdr, yLabelW, lbl, pal.reset)
		}
		datesSnap := make([]string, len(points))
		for i, p := range points {
			datesSnap[i] = p.Date
		}
		c.ok = true
		c.key = k
		c.datesSnap = datesSnap
		c.valsSnap = rawVals
		c.prefixW = prefixW
		c.plotW = plotW
		c.yPrefixes = yPrefixes
		c.grid = buildBrailleGrid(rawVals, rawMax, plotW, plotH, tuiGradTrend, true)
		c.lastOK = false
	}

	selCol := -1
	if hoverCol >= 0 {
		selCol = min(hoverCol, c.plotW-1)
	} else if selectedIdx >= 0 && selectedIdx < len(points) {
		selCol = dayIdxToPlotCol(selectedIdx, len(points), c.plotW)
	}
	if c.lastOK && c.lastSel == selCol {
		return c.lastLines, c.prefixW, c.plotW
	}
	brailleRows := c.grid.RenderWithCursor(selCol)
	lines := make([]string, 0, height)
	for i := range c.yPrefixes {
		lines = append(lines, c.yPrefixes[i]+brailleRows[i])
	}
	lines = append(lines, tuiFit(buildDateAxisLineWithCursor(points, c.prefixW, c.plotW, selCol, pal), width))
	c.lastOK = true
	c.lastSel = selCol
	c.lastLines = lines
	return lines, c.prefixW, c.plotW
}

// RenderDailyBarChartWithCursorCol renders RenderDailyBarChart with an optional
// vertical crosshair cursor. When hoverCol >= 0, the crosshair is placed at
// exact plot column hoverCol (clamped to 0..plotW-1) so mouse hover glides 1
// column at a time; otherwise when selectedIdx >= 0 it centers on
// dayIdxToPlotCol(selectedIdx).
func RenderDailyBarChartWithCursorCol(points []DailyPoint, byCost bool, width, height, selectedIdx, hoverCol int, pal tuiPalette) ([]string, int, int) {
	if width <= 0 || height <= 0 {
		return nil, 0, 0
	}
	if len(points) == 0 {
		return []string{tuiFit(pal.dim+"no daily usage data"+pal.reset, width)}, 0, 0
	}

	// Narrow or single-row screens degrade gracefully to a 1-row sparkline.
	if height == 1 || width < 24 {
		spark := RenderSparkline(points, byCost, width)
		if pal.color {
			spark = pal.cyan + spark + pal.reset
		}
		return []string{tuiFit(spark, width)}, 0, width
	}

	// Short 2-row screen: sparkline on row 0, start/end dates on row 1.
	if height == 2 {
		spark := RenderSparkline(points, byCost, width)
		if pal.color {
			spark = pal.cyan + spark + pal.reset
		}
		selCol := -1
		if hoverCol >= 0 {
			selCol = min(hoverCol, width-1)
		} else if selectedIdx >= 0 && selectedIdx < len(points) {
			selCol = dayIdxToPlotCol(selectedIdx, len(points), width)
		}
		dateRow := buildDateAxisLineWithCursor(points, 0, width, selCol, pal)
		return []string{tuiFit(spark, width), tuiFit(dateRow, width)}, 0, width
	}

	// Full multi-row bar chart: (height-1) plot rows + 1 bottom X-axis date row.
	plotH := height - 1
	rawVals := make([]float64, len(points))
	rawMax := 0.0
	for i, p := range points {
		v := dailyMetricValue(p, byCost)
		rawVals[i] = v
		if v > rawMax {
			rawMax = v
		}
	}

	peakLbl := formatAxisValue(rawMax, byCost)
	midLbl := ""
	if plotH >= 3 && rawMax > 0 {
		midLbl = formatAxisValue(rawMax/2.0, byCost)
		if midLbl == peakLbl {
			midLbl = ""
		}
	}
	zeroLbl := formatAxisValue(0, byCost)

	yLabelW := max(3, max(utf8.RuneCountInString(peakLbl), max(utf8.RuneCountInString(midLbl), utf8.RuneCountInString(zeroLbl))))
	prefixW := yLabelW + 3 // "<label> │ "
	plotW := width - prefixW
	if plotW < 8 {
		spark := RenderSparkline(points, byCost, width)
		if pal.color {
			spark = pal.cyan + spark + pal.reset
		}
		return []string{tuiFit(spark, width)}, 0, width
	}

	selCol := -1
	if hoverCol >= 0 {
		selCol = min(hoverCol, plotW-1)
	} else if selectedIdx >= 0 && selectedIdx < len(points) {
		selCol = dayIdxToPlotCol(selectedIdx, len(points), plotW)
	}

	midRow := plotH / 2
	lines := make([]string, 0, height)

	if pal.color {
		// Bedside-style truecolor 2x4 Braille vertical-gradient trend chart!
		brailleRows := RenderBrailleGraphWithCursor(rawVals, rawMax, plotW, plotH, tuiGradTrend, true, selCol)
		bdr := pal.border
		if bdr == "" {
			bdr = pal.dim
		}
		for i := 0; i < plotH; i++ {
			r := plotH - 1 - i
			lbl := ""
			switch {
			case r == plotH-1 && rawMax > 0:
				lbl = peakLbl
			case r == 0:
				lbl = zeroLbl
			case plotH >= 3 && r == midRow && midLbl != "":
				lbl = midLbl
			}
			line := fmt.Sprintf("%s%*s │%s %s", bdr, yLabelW, lbl, pal.reset, brailleRows[i])
			lines = append(lines, tuiFit(line, width))
		}
		lines = append(lines, tuiFit(buildDateAxisLineWithCursor(points, prefixW, plotW, selCol, pal), width))
		return lines, prefixW, plotW
	}

	vals, maxVal := resampleDailyValues(points, byCost, plotW)

	for r := plotH - 1; r >= 0; r-- {
		lbl := ""
		switch {
		case r == plotH-1 && rawMax > 0:
			lbl = peakLbl
		case r == 0:
			lbl = zeroLbl
		case plotH >= 3 && r == midRow && midLbl != "":
			lbl = midLbl
		}
		rowRunes := make([]rune, plotW)
		if maxVal <= 0 {
			for c := range rowRunes {
				rowRunes[c] = ' '
			}
		} else {
			for c, v := range vals {
				if v <= 0 {
					rowRunes[c] = ' '
					continue
				}
				barH := (v / maxVal) * float64(plotH)
				fill := barH - float64(r)
				switch {
				case fill >= 1.0:
					rowRunes[c] = '█'
				case fill > 0:
					level := int(math.Ceil(fill * float64(len(sparklineBlocks))))
					if level < 1 {
						level = 1
					}
					if level > len(sparklineBlocks) {
						level = len(sparklineBlocks)
					}
					rowRunes[c] = sparklineBlocks[level-1]
				default:
					if r == 0 {
						rowRunes[c] = sparklineBlocks[0]
					} else {
						rowRunes[c] = ' '
					}
				}
			}
		}
		if selCol >= 0 && selCol < plotW && rowRunes[selCol] == ' ' {
			rowRunes[selCol] = '┆'
		}
		yPrefix := fmt.Sprintf("%*s │ ", yLabelW, lbl)
		barStr := string(rowRunes)
		if pal.color {
			yPrefix = pal.dim + yPrefix + pal.reset
			barStr = pal.cyan + barStr + pal.reset
		}
		lines = append(lines, tuiFit(yPrefix+barStr, width))
	}

	lines = append(lines, tuiFit(buildDateAxisLineWithCursor(points, prefixW, plotW, selCol, pal), width))
	return lines, prefixW, plotW
}

// ---------------------------------------------------------------- provider analytics & rolling windows

var rollingWindowLabels = [4]string{
	"Current window",
	"Previous window",
	"2 windows ago",
	"3 windows ago",
}

// alignRollingWindowEnd returns the end timestamp of the current rolling
// window aligned to resetsAt in steps of windowSec. When resetsAt <= 0, the
// current window ends at now.
func alignRollingWindowEnd(resetsAt, windowSec, now int64) (curEnd int64, inclusiveEnd bool) {
	if resetsAt <= 0 {
		return now, true
	}
	curEnd = resetsAt
	if curEnd <= now {
		steps := (now-curEnd)/windowSec + 1
		curEnd += steps * windowSec
	} else {
		for curEnd-windowSec > now {
			curEnd -= windowSec
		}
	}
	return curEnd, false
}

type projAccum struct {
	tokens  int64
	cost    float64
	hasCost bool
	turns   int64
}

type providerAnalyticsAcc struct {
	provider      string
	daily         []DailyPoint
	dayModels     [defaultAnalyticsDays]modelCounter
	recent        []RollingWindowStat
	winModels     [4]modelCounter
	curEnd        int64
	windowSec     int64
	winMinTS      int64
	inclusiveEnd  bool
	projects      map[string]projAccum
	models30d     modelCounter
	win30dTokens  int64
	win30dCost    float64
	win30dHasCost bool
}

func newProviderAnalyticsAcc(normProv string, baseDaily []DailyPoint, resetsAt, windowSec, now int64) *providerAnalyticsAcc {
	if windowSec <= 0 {
		windowSec = defaultRollingWindowSec
	}
	daily := make([]DailyPoint, len(baseDaily))
	copy(daily, baseDaily)

	curEnd, inclusiveEnd := alignRollingWindowEnd(resetsAt, windowSec, now)
	recent := make([]RollingWindowStat, len(rollingWindowLabels))
	for i, lbl := range rollingWindowLabels {
		endTS := curEnd - int64(i)*windowSec
		startTS := endTS - windowSec
		recent[i] = RollingWindowStat{
			Label:   lbl,
			StartTS: startTS,
			EndTS:   endTS,
		}
	}
	return &providerAnalyticsAcc{
		provider:     normProv,
		daily:        daily,
		recent:       recent,
		curEnd:       curEnd,
		windowSec:    windowSec,
		winMinTS:     curEnd - int64(len(rollingWindowLabels))*windowSec,
		inclusiveEnd: inclusiveEnd,
		projects:     map[string]projAccum{},
	}
}

func (a *providerAnalyticsAcc) addBucket(b *UsageBucket, dayIdx int, tok int64, cost float64, hasC bool) {
	// 1. Daily series, 30-day totals, top model, and top projects.
	if dayIdx >= 0 {
		p := &a.daily[dayIdx]
		p.Tokens += tok
		p.Turns += b.Usage.Turns
		if hasC {
			p.Cost += cost
			p.HasCost = true
		}
		a.win30dTokens += tok
		if hasC {
			a.win30dCost += cost
			a.win30dHasCost = true
		}
		if b.Model != "" {
			a.dayModels[dayIdx].add(b.Model, tok, cost, hasC)
			a.models30d.add(b.Model, tok, cost, hasC)
		}
		repo := strings.TrimSpace(b.Repo)
		if repo == "" {
			repo = "unknown"
		}
		pa := a.projects[repo]
		pa.tokens += tok
		pa.turns += b.Usage.Turns
		if hasC {
			pa.cost += cost
			pa.hasCost = true
		}
		a.projects[repo] = pa
	}

	// 2. Reset-aligned rolling windows (strictly non-overlapping, O(1) index).
	ts := b.TS
	if ts >= a.winMinTS && (ts < a.curEnd || (a.inclusiveEnd && ts == a.curEnd)) {
		var wIdx int
		if ts == a.curEnd {
			wIdx = 0
		} else {
			wIdx = int((a.curEnd - 1 - ts) / a.windowSec)
		}
		if wIdx >= 0 && wIdx < len(a.recent) {
			rw := &a.recent[wIdx]
			rw.Tokens += tok
			rw.Turns += b.Usage.Turns
			if hasC {
				rw.Cost += cost
				rw.HasCost = true
			}
			if b.Model != "" {
				a.winModels[wIdx].add(b.Model, tok, cost, hasC)
			}
		}
	}
}

func (a *providerAnalyticsAcc) finish() ProviderAnalyticsSummary {
	for i := range a.daily {
		if a.dayModels[i].len() > 0 {
			m, mt, mc := a.dayModels[i].pickTop()
			a.daily[i].TopModel = m
			a.daily[i].TopModelTokens = mt
			a.daily[i].TopModelCost = mc
		}
	}
	for i := range a.recent {
		if a.winModels[i].len() > 0 {
			if m, _, _ := a.winModels[i].pickTop(); m != "" {
				a.recent[i].TopModel = m
			}
		}
	}
	topModel30d, _, _ := a.models30d.pickTop()
	topProjects := make([]ProjectUsageRow, 0, len(a.projects))
	for repo, pa := range a.projects {
		share := 0.0
		if a.win30dTokens > 0 {
			share = round(100.0*float64(pa.tokens)/float64(a.win30dTokens), 1)
		}
		topProjects = append(topProjects, ProjectUsageRow{
			Repo:     repo,
			Tokens:   pa.tokens,
			Cost:     pa.cost,
			HasCost:  pa.hasCost,
			SharePct: share,
			Turns:    pa.turns,
		})
	}
	sort.Slice(topProjects, func(i, j int) bool {
		if topProjects[i].Tokens != topProjects[j].Tokens {
			return topProjects[i].Tokens > topProjects[j].Tokens
		}
		if topProjects[i].Cost != topProjects[j].Cost {
			return topProjects[i].Cost > topProjects[j].Cost
		}
		return topProjects[i].Repo < topProjects[j].Repo
	})

	return ProviderAnalyticsSummary{
		Provider:         a.provider,
		Today:            a.daily[len(a.daily)-1],
		Window30dTokens:  a.win30dTokens,
		Window30dCost:    a.win30dCost,
		Window30dHasCost: a.win30dHasCost,
		TopModel:         topModel30d,
		RecentWindows:    a.recent,
		Daily:            a.daily,
		TopProjects:      topProjects,
	}
}

// BuildProviderAnalytics computes a CodexBar-style 30-day summary, today's
// point, 4 reset-aligned rolling quota windows, daily series, and top project
// breakdown for provider (or all agents when provider == "").
func BuildProviderAnalytics(buckets map[string]*UsageBucket, provider string, resetsAt, windowSec int64, now int64) ProviderAnalyticsSummary {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if windowSec <= 0 {
		windowSec = defaultRollingWindowSec
	}
	normProv := strings.ToLower(strings.TrimSpace(provider))
	baseDaily, bounds := makeContiguousDayWindow(defaultAnalyticsDays, now)
	acc := newProviderAnalyticsAcc(normProv, baseDaily, resetsAt, windowSec, now)

	minRelevant := min(bounds[0], acc.winMinTS)
	maxRelevant := max(bounds[len(bounds)-1], acc.curEnd+1)

	for _, b := range buckets {
		if b == nil || b.TS <= 0 {
			continue
		}
		if b.TS < minRelevant || b.TS >= maxRelevant {
			continue
		}
		if !matchProviderBucket(normProv, b.Kind, b.Provider, b.Model) {
			continue
		}
		dayIdx := dayIndexForTS(b.TS, bounds)
		inRoll := b.TS >= acc.winMinTS && (b.TS < acc.curEnd || (acc.inclusiveEnd && b.TS == acc.curEnd))
		if dayIdx < 0 && !inRoll {
			continue
		}
		tok := b.Usage.Total()
		var c float64
		hasC := false
		if b.Usage.Cost != nil && !math.IsNaN(*b.Usage.Cost) && !math.IsInf(*b.Usage.Cost, 0) {
			c = *b.Usage.Cost
			hasC = true
		}
		acc.addBucket(b, dayIdx, tok, c, hasC)
	}
	return acc.finish()
}

// ProviderAnalyticsSpec configures one provider summary entry for
// BuildAllProviderAnalytics.
type ProviderAnalyticsSpec struct {
	Provider  string
	ResetsAt  int64
	WindowSec int64
}

// BuildAllProviderAnalytics computes ProviderAnalyticsSummary for every spec in
// a single pass over buckets, sharing day-bound calculations and eliminating
// repeated scans across providers. Keys in the returned map are normalized
// provider names (with "" mapped to "all").
func BuildAllProviderAnalytics(buckets map[string]*UsageBucket, specs []ProviderAnalyticsSpec, now int64) map[string]ProviderAnalyticsSummary {
	out := make(map[string]ProviderAnalyticsSummary, len(specs))
	if len(specs) == 0 {
		return out
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	baseDaily, bounds := makeContiguousDayWindow(defaultAnalyticsDays, now)

	var allAccs []*providerAnalyticsAcc
	byKind := make(map[string][]*providerAnalyticsAcc, len(specs)*2)
	byProvider := make(map[string][]*providerAnalyticsAcc, len(specs))
	orderedKeys := make([]string, 0, len(specs))
	accsByKey := make(map[string]*providerAnalyticsAcc, len(specs))

	minRelevant := bounds[0]
	maxRelevant := bounds[len(bounds)-1]

	for _, sp := range specs {
		normProv := strings.ToLower(strings.TrimSpace(sp.Provider))
		mapKey := normProv
		if mapKey == "" {
			mapKey = "all"
		}
		if _, dup := accsByKey[mapKey]; dup {
			continue
		}
		acc := newProviderAnalyticsAcc(normProv, baseDaily, sp.ResetsAt, sp.WindowSec, now)
		accsByKey[mapKey] = acc
		orderedKeys = append(orderedKeys, mapKey)
		if acc.winMinTS < minRelevant {
			minRelevant = acc.winMinTS
		}
		if acc.curEnd+1 > maxRelevant {
			maxRelevant = acc.curEnd + 1
		}
		if providerUsesAgentKinds(normProv) {
			kinds := ProviderAgentKinds(normProv)
			if len(kinds) == 0 {
				allAccs = append(allAccs, acc)
			} else {
				for _, k := range kinds {
					byKind[k] = append(byKind[k], acc)
				}
			}
		} else {
			byProvider[normProv] = append(byProvider[normProv], acc)
		}
	}

	for _, b := range buckets {
		if b == nil || b.TS <= 0 {
			continue
		}
		if b.TS < minRelevant || b.TS >= maxRelevant {
			continue
		}
		var matched []*providerAnalyticsAcc
		if len(byKind) > 0 {
			matched = byKind[b.Kind]
			if matched == nil && b.Kind != "" {
				if lower := strings.ToLower(b.Kind); lower != b.Kind {
					matched = byKind[lower]
				}
			}
		}
		var provMatched []*providerAnalyticsAcc
		if len(byProvider) > 0 {
			provMatched = byProvider[providerGroupKey(b.Kind, b.Provider, b.Model)]
		}
		if len(allAccs) == 0 && len(matched) == 0 && len(provMatched) == 0 {
			continue
		}
		dayIdx := dayIndexForTS(b.TS, bounds)
		tok := b.Usage.Total()
		var c float64
		hasC := false
		if b.Usage.Cost != nil && !math.IsNaN(*b.Usage.Cost) && !math.IsInf(*b.Usage.Cost, 0) {
			c = *b.Usage.Cost
			hasC = true
		}
		for _, acc := range allAccs {
			acc.addBucket(b, dayIdx, tok, c, hasC)
		}
		for _, acc := range matched {
			acc.addBucket(b, dayIdx, tok, c, hasC)
		}
		for _, acc := range provMatched {
			acc.addBucket(b, dayIdx, tok, c, hasC)
		}
	}

	for _, k := range orderedKeys {
		out[k] = accsByKey[k].finish()
	}
	return out
}

// BuildAllProviderAnalytics computes summaries for all requested specs from the
// tracker's loaded buckets under a single lock acquisition.
func (u *UsageTracker) BuildAllProviderAnalytics(specs []ProviderAnalyticsSpec, now int64) map[string]ProviderAnalyticsSummary {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ensureLoaded()
	return BuildAllProviderAnalytics(u.state.Buckets, specs, now)
}

// BuildProviderAnalytics returns a 30-day provider analytics summary from the
// tracker's loaded buckets (safe for concurrent callers).
func (u *UsageTracker) BuildProviderAnalytics(provider string, resetsAt, windowSec int64, now int64) ProviderAnalyticsSummary {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ensureLoaded()
	return BuildProviderAnalytics(u.state.Buckets, provider, resetsAt, windowSec, now)
}

// ---------------------------------------------------------------- reserve / expiry / credits helpers

func formatSpacedDuration(sec int64) string {
	if sec <= 0 {
		return "0m"
	}
	days := sec / 86400
	hours := (sec % 86400) / 3600
	mins := (sec % 3600) / 60
	switch {
	case days > 0 && hours > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case days > 0:
		return fmt.Sprintf("%dd", days)
	case hours > 0 && mins > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	default:
		return fmt.Sprintf("%dm", max(int64(1), mins))
	}
}

// FormatReserveSummary formats a CodexBar-style inline reserve or exhaustion
// callout for a quota window, e.g. "70% in reserve · Lasts until reset" or
// "Exhausts ~2d 12h before reset".
func FormatReserveSummary(w QuotaWindow, now int64) string {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if w.Unlimited {
		return "Unlimited"
	}
	used := clamp(w.Used, 0, 100)
	rem := clamp(w.Remaining, 0, 100)
	if used == 0 && rem > 0 && rem < 100 {
		used = round(100-rem, 1)
	} else if rem == 0 && used > 0 && used < 100 {
		rem = round(100-used, 1)
	}
	if rem <= 0 && used >= 100 {
		if w.ResetsAt > now {
			return "Exhausted · Resets " + formatResetIn(w.ResetsAt, now)
		}
		return "Exhausted"
	}

	winSec := w.WindowSec
	if winSec <= 0 {
		winSec = inferQuotaWindowSec(w.Name)
	}
	if w.ResetsAt <= now || winSec <= 0 {
		if w.ProjectedSpare > 0 {
			return fmt.Sprintf("%.0f%% in reserve · Lasts until reset", math.Round(clamp(w.ProjectedSpare, 0, 100)))
		}
		if w.RunwaySec > 0 {
			return fmt.Sprintf("Exhausts in ~%s", formatSpacedDuration(w.RunwaySec))
		}
		return ""
	}

	remSec := w.ResetsAt - now
	if remSec > winSec {
		winSec = remSec
	}
	elapsedSec := winSec - remSec
	elapsedPct := clamp(100.0*float64(elapsedSec)/float64(winSec), 0, 100)

	if used <= 0 {
		return "100% in reserve · Lasts until reset"
	}
	if elapsedPct < 2.0 && w.PaceRatio <= 0 && w.ProjectedSpare <= 0 && w.RunwaySec <= 0 {
		return fmt.Sprintf("%.0f%% remaining · Early in window", math.Round(rem))
	}

	pace := w.PaceRatio
	if pace <= 0 && elapsedPct > 0 {
		pace = used / elapsedPct
	}
	if pace <= 1.0 {
		spare := w.ProjectedSpare
		if spare <= 0 {
			spare = clamp(100.0-pace*100.0, 0, 100)
		}
		pct := math.Round(clamp(spare, 0, 100))
		if pct <= 0 {
			return "On pace · Lasts until reset"
		}
		return fmt.Sprintf("%.0f%% in reserve · Lasts until reset", pct)
	}

	// Burning faster than linear pace: compute how long before reset it exhausts.
	runwaySec := w.RunwaySec
	if runwaySec <= 0 && elapsedSec > 0 {
		burnPerSec := used / float64(elapsedSec)
		if burnPerSec > 0 {
			runwaySec = int64(rem / burnPerSec)
		}
	}
	earlySec := remSec - runwaySec
	if earlySec < 60 {
		return "On pace · Lasts until reset"
	}
	return fmt.Sprintf("Exhausts ~%s before reset", formatSpacedDuration(earlySec))
}

// FormatResetCreditsBadge formats an inline badge for unused limit-reset
// credits, e.g. "1 avail · 85d 4h". Returns "" when no credits are active.
func FormatResetCreditsBadge(rc *QuotaResetCredits, now int64) string {
	if rc == nil || rc.Available <= 0 {
		return ""
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	if rc.NextExpiresAt > 0 {
		diff := rc.NextExpiresAt - now
		if diff <= 0 {
			return ""
		}
		return fmt.Sprintf("%d avail · %s", rc.Available, formatSpacedDuration(diff))
	}
	return fmt.Sprintf("%d avail", rc.Available)
}

// FormatPlanExpiry formats a plan expiration Unix timestamp in UTC, e.g.
// "Plan expires: Dec 16, 2026". Returns "" when ts <= 0.
func FormatPlanExpiry(ts int64) string {
	if ts <= 0 {
		return ""
	}
	return "Plan expires: " + time.Unix(ts, 0).UTC().Format("Jan 2, 2006")
}

// ---------------------------------------------------------------- agent storage footprint scanner

// FormatStorageBytes formats a byte count into human-readable units (e.g.
// "10.2 GB", "420.5 MB", "12.0 KB", "512 B").
func FormatStorageBytes(b int64) string {
	if b < 0 {
		b = 0
	}
	const (
		kb = int64(1024)
		mb = 1024 * kb
		gb = 1024 * mb
		tb = 1024 * gb
	)
	switch {
	case b >= tb:
		return fmt.Sprintf("%.2f TB", float64(b)/float64(tb))
	case b >= gb:
		return fmt.Sprintf("%.1f GB", float64(b)/float64(gb))
	case b >= mb:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

type storageAgentSpec struct {
	agent string
	paths []string
}

func isDescendantPath(ancestorDir, candidate string) bool {
	a, err1 := filepath.Abs(ancestorDir)
	c, err2 := filepath.Abs(candidate)
	if err1 != nil || err2 != nil {
		a, c = filepath.Clean(ancestorDir), filepath.Clean(candidate)
	}
	rel, err := filepath.Rel(a, c)
	if err != nil {
		return false
	}
	if rel == "" || rel == "." || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func existingUniquePaths(candidates []string) []string {
	type pathEntry struct {
		path  string
		isDir bool
	}
	seen := make(map[string]bool, len(candidates))
	var existing []pathEntry
	for _, p := range candidates {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		info, err := os.Lstat(clean)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		existing = append(existing, pathEntry{path: clean, isDir: info.IsDir()})
	}
	// Sort shortest paths first so any ancestor directory precedes its descendants.
	sort.Slice(existing, func(i, j int) bool {
		if len(existing[i].path) != len(existing[j].path) {
			return len(existing[i].path) < len(existing[j].path)
		}
		return existing[i].path < existing[j].path
	})
	var keptDirs []string
	var out []string
	for _, e := range existing {
		covered := false
		for _, anc := range keptDirs {
			if isDescendantPath(anc, e.path) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		out = append(out, e.path)
		if e.isDir {
			keptDirs = append(keptDirs, e.path)
		}
	}
	sort.Strings(out)
	return out
}

func vscodeChatStorageDirs(home string, useHostEnv bool) []string {
	var xdgConfig, appData string
	if useHostEnv {
		xdgConfig = os.Getenv("XDG_CONFIG_HOME")
		appData = os.Getenv("APPDATA")
	}
	seenUser := map[string]bool{}
	var userDirs []string
	// Deduplicate User dirs before globbing so each platform directory is scanned once.
	for _, goos := range []string{runtime.GOOS, "darwin", "linux", "windows"} {
		for _, udir := range vscodeUserDirs(goos, home, xdgConfig, appData) {
			clean := filepath.Clean(udir)
			if seenUser[clean] {
				continue
			}
			seenUser[clean] = true
			if info, err := os.Lstat(clean); err == nil && info.IsDir() {
				userDirs = append(userDirs, clean)
			}
		}
	}
	var cands []string
	for _, udir := range userDirs {
		cands = append(cands, filepath.Join(udir, "globalStorage", "emptyWindowChatSessions"))
		wsRoot := filepath.Join(udir, "workspaceStorage")
		if wsEntries, err := os.ReadDir(wsRoot); err == nil {
			for _, e := range wsEntries {
				if e.IsDir() && e.Type()&os.ModeSymlink == 0 {
					cands = append(cands, filepath.Join(wsRoot, e.Name(), "chatSessions"))
				}
			}
		}
	}
	return existingUniquePaths(cands)
}

func cursorStoragePaths(home string, useHostEnv bool) []string {
	cands := []string{
		filepath.Join(home, ".cursor"),
	}
	for _, db := range cursorStateDBPaths(home) {
		cands = append(cands, db, db+"-wal", db+"-shm")
	}
	if useHostEnv {
		if dir := cursorTokscaleCacheDir(home); dir != "" {
			cands = append(cands, dir)
		}
	}
	return existingUniquePaths(cands)
}

func agentStorageSpecs(home string) []storageAgentSpec {
	useHostEnv := filepath.Clean(home) == filepath.Clean(homeDir())

	claudeCands := []string{
		filepath.Join(home, ".claude"),
		filepath.Join(home, ".config", "claude"),
	}
	if useHostEnv {
		if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
			claudeCands = append(claudeCands, expandUser(v))
		}
	}

	codexCands := []string{filepath.Join(home, ".codex")}
	if useHostEnv {
		if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
			codexCands = append(codexCands, expandUser(v))
		}
	}

	agyCands := []string{
		filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-ide"),
	}

	geminiCands := []string{filepath.Join(home, ".gemini", "tmp")}
	if useHostEnv {
		if v := strings.TrimSpace(os.Getenv("GEMINI_CLI_HOME")); v != "" {
			geminiCands = append(geminiCands, filepath.Join(normalizeGeminiDir(expandUser(v)), "tmp"))
		}
	}

	grokCands := []string{filepath.Join(home, ".grok")}
	if useHostEnv {
		if v := strings.TrimSpace(os.Getenv("GROK_HOME")); v != "" {
			grokCands = append(grokCands, expandUser(v))
		}
	}

	openCodeCands := []string{filepath.Join(home, ".local", "share", "opencode")}
	if useHostEnv {
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			openCodeCands = append(openCodeCands, filepath.Join(expandUser(xdg), "opencode"))
		}
	}

	ampCands := []string{filepath.Join(home, ".local", "share", "amp")}
	if useHostEnv {
		if v := strings.TrimSpace(os.Getenv("AMP_DATA_DIR")); v != "" {
			ampCands = append(ampCands, expandUser(v))
		} else if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			ampCands = append(ampCands, filepath.Join(expandUser(xdg), "amp"))
		}
	}

	hermesCands := []string{filepath.Join(home, ".hermes")}
	if useHostEnv {
		if v := strings.TrimSpace(os.Getenv("HERMES_HOME")); v != "" {
			hermesCands = append(hermesCands, expandUser(v))
		}
	}

	dshCands := []string{filepath.Join(home, ".dsh")}
	if useHostEnv {
		if v := strings.TrimSpace(os.Getenv("DSH_HOME")); v != "" {
			dshCands = append(dshCands, expandUser(v))
		}
	}

	raw := []storageAgentSpec{
		{agent: "claude", paths: existingUniquePaths(claudeCands)},
		{agent: "claude-desktop", paths: existingUniquePaths(desktopClaudeDataDirs(home))},
		{agent: "codex", paths: existingUniquePaths(codexCands)},
		{agent: "agy", paths: existingUniquePaths(agyCands)},
		{agent: "gemini", paths: existingUniquePaths(geminiCands)},
		{agent: "grok", paths: existingUniquePaths(grokCands)},
		{agent: "copilot", paths: existingUniquePaths([]string{filepath.Join(home, ".copilot")})},
		{agent: "vscode-copilot", paths: vscodeChatStorageDirs(home, useHostEnv)},
		{agent: "pi", paths: existingUniquePaths([]string{filepath.Join(home, ".pi"), filepath.Join(home, ".omp")})},
		{agent: "opencode", paths: existingUniquePaths(openCodeCands)},
		{agent: "cursor", paths: cursorStoragePaths(home, useHostEnv)},
		{agent: "amp", paths: existingUniquePaths(ampCands)},
		{agent: "hermes", paths: existingUniquePaths(hermesCands)},
		{agent: "dsh", paths: existingUniquePaths(dshCands)},
	}

	var active []storageAgentSpec
	for _, s := range raw {
		if len(s.paths) > 0 {
			active = append(active, s)
		}
	}
	return active
}

const (
	storageCacheVersion        = 4
	defaultStorageCacheTTL     = 60 * time.Second
	defaultStorageDirMemoTTL   = 24 * time.Hour
	storageDirCacheMagic       = "AMSD"
	storageDirCacheVersion     = 1
	storageDirCacheMaxBytes    = 64 * 1024 * 1024 // 64 MiB decompressed cap
	storageDirCacheMaxKeyBytes = storageDirCacheMaxBytes
)

var (
	storageCacheTTL     = defaultStorageCacheTTL
	storageDirMemoTTL   = defaultStorageDirMemoTTL
	storageCacheMaxDirs = 250000
	storageNowFn        = time.Now

	storageCacheMu      sync.Mutex
	storageCacheMemPath string
	storageCacheMemInfo os.FileInfo
	storageCacheMemData *storageCacheFile
	storageDirsMemPath  string
	storageDirsMemInfo  os.FileInfo
	storageDirsMemData  *storageDirCache

	storageZstdEncOnce sync.Once
	storageZstdEnc     *zstd.Encoder
	storageZstdEncErr  error

	storageZstdDecOnce sync.Once
	storageZstdDec     *zstd.Decoder
	storageZstdDecErr  error
)

func resetStorageCacheMemForTest() {
	storageCacheMu.Lock()
	storageCacheMemPath = ""
	storageCacheMemInfo = nil
	storageCacheMemData = nil
	storageDirsMemPath = ""
	storageDirsMemInfo = nil
	storageDirsMemData = nil
	storageCacheMu.Unlock()
}

func getStorageZstdEncoder() (*zstd.Encoder, error) {
	storageZstdEncOnce.Do(func() {
		storageZstdEnc, storageZstdEncErr = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.SpeedFastest),
			zstd.WithEncoderConcurrency(1),
		)
	})
	return storageZstdEnc, storageZstdEncErr
}

func getStorageZstdDecoder() (*zstd.Decoder, error) {
	storageZstdDecOnce.Do(func() {
		storageZstdDec, storageZstdDecErr = zstd.NewReader(nil,
			zstd.WithDecoderMaxMemory(storageDirCacheMaxBytes),
			zstd.WithDecoderConcurrency(1),
		)
	})
	return storageZstdDec, storageZstdDecErr
}

type storageDirMemo struct {
	path        string   // in-memory interned key (not persisted)
	MtimeNS     int64    `json:"m"`
	DirectFiles int64    `json:"f,omitempty"`
	DirectBytes int64    `json:"b,omitempty"`
	Subdirs     []string `json:"s,omitempty"`
	CachedAt    int64    `json:"t"`
}

type storageFileStatMemo struct {
	Size    int64 `json:"z"`
	MtimeNS int64 `json:"m"`
}

type storageAgentReportMemo struct {
	Paths     []string                       `json:"p,omitempty"`
	Entry     AgentStorageEntry              `json:"e"`
	HasEntry  bool                           `json:"he,omitempty"`
	FileRoots map[string]storageFileStatMemo `json:"fr,omitempty"`
	DirCount  int                            `json:"dc,omitempty"`
	DirHash   uint64                         `json:"dh,omitempty"`
	Complete  bool                           `json:"ok,omitempty"`
}

type storageReportMemo struct {
	Report   AgentStorageReport                `json:"report"`
	Agents   map[string]storageAgentReportMemo `json:"agents,omitempty"`
	CachedAt int64                             `json:"t"`
}

type storageCacheFile struct {
	Version int                          `json:"version"`
	Reports map[string]storageReportMemo `json:"reports,omitempty"`
}

type storageDirCheck struct {
	path    string
	mtimeNS int64
}

type agentDirPlanKey struct {
	agent    string
	dirCount int
	dirHash  uint64
}

type agentDirPlan struct {
	checks             []storageDirCheck
	minCachedAt        int64
	maxCachedAt        int64
	hasFileDirs        bool
	minFileDirCachedAt int64
}

// storageDirCache is an immutable snapshot of memoized directory entries loaded
// from <stateDir>/storage-dirs.bin.zst (or produced by a fresh scan).
type storageDirCache struct {
	Dirs        map[string]storageDirMemo
	sortedKeys  []string
	minCachedAt int64
	maxCachedAt int64

	plansMu sync.Mutex
	plans   map[agentDirPlanKey]agentDirPlan
}

func storageCachePath() string {
	return filepath.Join(meterStateDir(), "storage-cache.json")
}

func storageDirsPath() string {
	return filepath.Join(meterStateDir(), "storage-dirs.bin.zst")
}

func joinCleanDirChild(parent, child string) string {
	if parent == "" {
		return child
	}
	last := parent[len(parent)-1]
	if last == '/' || last == filepath.Separator {
		return parent + child
	}
	return parent + string(filepath.Separator) + child
}

func slicesEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func storageDirEntryHash(path string, mtimeNS int64) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(path); i++ {
		h ^= uint64(path[i])
		h *= prime64
	}
	h ^= 0xff
	h *= prime64
	u := uint64(mtimeNS)
	for i := 0; i < 8; i++ {
		h ^= u & 0xff
		h *= prime64
		u >>= 8
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return h
}

func sharedPrefixLen(a, b string) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func encodeStorageDirs(dirs map[string]storageDirMemo, sortedKeys []string) ([]byte, error) {
	if sortedKeys == nil {
		sortedKeys = make([]string, 0, len(dirs))
		for k := range dirs {
			sortedKeys = append(sortedKeys, k)
		}
		sort.Strings(sortedKeys)
	}
	var totalSubdirs int
	var baseCachedAt int64
	if len(sortedKeys) > 0 {
		baseCachedAt = dirs[sortedKeys[0]].CachedAt
	}
	for _, k := range sortedKeys {
		totalSubdirs += len(dirs[k].Subdirs)
	}

	buf := make([]byte, 0, 32+len(sortedKeys)*40+totalSubdirs*16)
	buf = append(buf, storageDirCacheMagic...)
	buf = append(buf, storageDirCacheVersion)
	buf = binary.AppendUvarint(buf, uint64(len(sortedKeys)))
	buf = binary.AppendUvarint(buf, uint64(totalSubdirs))
	buf = binary.AppendVarint(buf, baseCachedAt)

	prevKey := ""
	var prevMtime int64
	for _, k := range sortedKeys {
		m := dirs[k]
		pref := sharedPrefixLen(prevKey, k)
		suf := k[pref:]
		buf = binary.AppendUvarint(buf, uint64(pref))
		buf = binary.AppendUvarint(buf, uint64(len(suf)))
		buf = append(buf, suf...)
		buf = binary.AppendVarint(buf, m.MtimeNS-prevMtime)
		buf = binary.AppendUvarint(buf, uint64(max(int64(0), m.DirectFiles)))
		buf = binary.AppendUvarint(buf, uint64(max(int64(0), m.DirectBytes)))
		buf = binary.AppendVarint(buf, m.CachedAt-baseCachedAt)
		buf = binary.AppendUvarint(buf, uint64(len(m.Subdirs)))
		for _, sub := range m.Subdirs {
			buf = binary.AppendUvarint(buf, uint64(len(sub)))
			buf = append(buf, sub...)
		}
		prevKey = k
		prevMtime = m.MtimeNS
	}

	enc, err := getStorageZstdEncoder()
	if err != nil {
		return nil, err
	}
	return enc.EncodeAll(buf, nil), nil
}

func decodeStorageDirs(compressed []byte) (*storageDirCache, error) {
	if len(compressed) == 0 || len(compressed) > storageDirCacheMaxBytes {
		return nil, errors.New("storage dirs cache: invalid compressed size")
	}
	dec, err := getStorageZstdDecoder()
	if err != nil {
		return nil, err
	}
	raw, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, err
	}
	if len(raw) < len(storageDirCacheMagic)+1 || len(raw) > storageDirCacheMaxBytes {
		return nil, errors.New("storage dirs cache: invalid decompressed size")
	}
	if string(raw[:len(storageDirCacheMagic)]) != storageDirCacheMagic || raw[len(storageDirCacheMagic)] != storageDirCacheVersion {
		return nil, errors.New("storage dirs cache: bad magic or version")
	}
	pos := len(storageDirCacheMagic) + 1

	readUvarint := func() (uint64, bool) {
		v, n := binary.Uvarint(raw[pos:])
		if n <= 0 {
			return 0, false
		}
		pos += n
		return v, true
	}
	readVarint := func() (int64, bool) {
		v, n := binary.Varint(raw[pos:])
		if n <= 0 {
			return 0, false
		}
		pos += n
		return v, true
	}

	count, ok := readUvarint()
	if !ok || count > uint64(max(storageCacheMaxDirs*2, 1_000_000)) || count > uint64(len(raw)-pos)/6 {
		return nil, errors.New("storage dirs cache: corrupt entry count")
	}
	totalSubdirs, ok := readUvarint()
	if !ok || totalSubdirs > uint64(max(storageCacheMaxDirs*4, 2_000_000)) || totalSubdirs > uint64(len(raw)-pos)/2 {
		return nil, errors.New("storage dirs cache: corrupt subdir count")
	}
	baseCachedAt, ok := readVarint()
	if !ok {
		return nil, errors.New("storage dirs cache: corrupt base timestamp")
	}

	type decodedEntry struct {
		keyStart    int
		keyEnd      int
		mtimeNS     int64
		directFiles int64
		directBytes int64
		cachedAt    int64
		subStart    int
		subEnd      int
	}
	type subSpan struct {
		start int
		end   int
	}

	entries := make([]decodedEntry, 0, int(count))
	var keyArena strings.Builder
	keyGrow := int(count) * 48
	if keyGrow > storageDirCacheMaxKeyBytes || keyGrow < 0 {
		keyGrow = storageDirCacheMaxKeyBytes
	}
	keyArena.Grow(keyGrow)
	var subArena strings.Builder
	var subSpans []subSpan
	if totalSubdirs > 0 {
		subGrow := int(totalSubdirs) * 16
		if rem := len(raw) - pos; subGrow > rem || subGrow < 0 {
			subGrow = rem
		}
		subArena.Grow(subGrow)
		subSpans = make([]subSpan, 0, int(totalSubdirs))
	}
	keyBuf := make([]byte, 0, 256)
	var prevMtime int64
	var minCachedAt, maxCachedAt int64

	for i := 0; i < int(count); i++ {
		pref, ok := readUvarint()
		if !ok || pref > uint64(len(keyBuf)) {
			return nil, errors.New("storage dirs cache: corrupt prefix length")
		}
		sufLen, ok := readUvarint()
		if !ok || sufLen > uint64(len(raw)-pos) || sufLen > uint64(storageDirCacheMaxKeyBytes) || int(pref) > storageDirCacheMaxKeyBytes-int(sufLen) {
			return nil, errors.New("storage dirs cache: corrupt suffix length")
		}
		newKeyLen := int(pref) + int(sufLen)
		if newKeyLen == 0 {
			return nil, errors.New("storage dirs cache: empty key")
		}
		if keyArena.Len() > storageDirCacheMaxKeyBytes-newKeyLen {
			return nil, errors.New("storage dirs cache: key arena exceeded limit")
		}
		sufBytes := raw[pos : pos+int(sufLen)]
		for _, b := range sufBytes {
			if b == 0 {
				return nil, errors.New("storage dirs cache: invalid key byte")
			}
		}
		keyBuf = append(keyBuf[:int(pref)], sufBytes...)
		pos += int(sufLen)
		keyStart := keyArena.Len()
		_, _ = keyArena.Write(keyBuf)
		keyEnd := keyArena.Len()

		mtimeDelta, ok := readVarint()
		if !ok {
			return nil, errors.New("storage dirs cache: corrupt mtime")
		}
		prevMtime += mtimeDelta

		directFiles, ok := readUvarint()
		if !ok || directFiles > math.MaxInt64 {
			return nil, errors.New("storage dirs cache: corrupt direct files")
		}
		directBytes, ok := readUvarint()
		if !ok || directBytes > math.MaxInt64 {
			return nil, errors.New("storage dirs cache: corrupt direct bytes")
		}
		cachedDelta, ok := readVarint()
		if !ok {
			return nil, errors.New("storage dirs cache: corrupt cached_at")
		}
		cachedAt := baseCachedAt + cachedDelta
		if i == 0 || cachedAt < minCachedAt {
			minCachedAt = cachedAt
		}
		if i == 0 || cachedAt > maxCachedAt {
			maxCachedAt = cachedAt
		}

		nSub, ok := readUvarint()
		if !ok || nSub > uint64(len(raw)-pos)/2 || nSub > totalSubdirs-uint64(len(subSpans)) {
			return nil, errors.New("storage dirs cache: corrupt subdirs len")
		}
		subStart := len(subSpans)
		for j := uint64(0); j < nSub; j++ {
			nameLen, ok := readUvarint()
			if !ok || nameLen == 0 || nameLen > uint64(len(raw)-pos) {
				return nil, errors.New("storage dirs cache: corrupt subdir name len")
			}
			nameBytes := raw[pos : pos+int(nameLen)]
			pos += int(nameLen)
			if (len(nameBytes) == 1 && nameBytes[0] == '.') ||
				(len(nameBytes) == 2 && nameBytes[0] == '.' && nameBytes[1] == '.') {
				return nil, errors.New("storage dirs cache: invalid subdir name")
			}
			for _, b := range nameBytes {
				if b == '/' || b == '\\' || b == 0 {
					return nil, errors.New("storage dirs cache: invalid subdir name")
				}
			}
			sStart := subArena.Len()
			_, _ = subArena.Write(nameBytes)
			subSpans = append(subSpans, subSpan{start: sStart, end: subArena.Len()})
		}

		entries = append(entries, decodedEntry{
			keyStart:    keyStart,
			keyEnd:      keyEnd,
			mtimeNS:     prevMtime,
			directFiles: int64(directFiles),
			directBytes: int64(directBytes),
			cachedAt:    cachedAt,
			subStart:    subStart,
			subEnd:      len(subSpans),
		})
	}
	if pos != len(raw) {
		return nil, errors.New("storage dirs cache: trailing bytes")
	}
	if uint64(len(subSpans)) != totalSubdirs {
		return nil, errors.New("storage dirs cache: subdir count mismatch")
	}

	keyStr := keyArena.String()
	subStr := subArena.String()
	var allSubdirs []string
	if len(subSpans) > 0 {
		allSubdirs = make([]string, len(subSpans))
		for i, sp := range subSpans {
			allSubdirs[i] = subStr[sp.start:sp.end]
		}
	}

	dirs := make(map[string]storageDirMemo, len(entries))
	sortedKeys := make([]string, len(entries))
	for i, e := range entries {
		key := keyStr[e.keyStart:e.keyEnd]
		if _, dup := dirs[key]; dup {
			return nil, errors.New("storage dirs cache: duplicate key")
		}
		var subs []string
		if e.subEnd > e.subStart {
			subs = allSubdirs[e.subStart:e.subEnd:e.subEnd]
		}
		dirs[key] = storageDirMemo{
			path:        key,
			MtimeNS:     e.mtimeNS,
			DirectFiles: e.directFiles,
			DirectBytes: e.directBytes,
			Subdirs:     subs,
			CachedAt:    e.cachedAt,
		}
		sortedKeys[i] = key
	}
	return &storageDirCache{
		Dirs:        dirs,
		sortedKeys:  sortedKeys,
		minCachedAt: minCachedAt,
		maxCachedAt: maxCachedAt,
	}, nil
}

// loadStorageCache returns an immutable snapshot of cached reports from
// <stateDir>/storage-cache.json (backed by an in-process mirror).
func loadStorageCache(path string) *storageCacheFile {
	if path == "" {
		return nil
	}
	info, statErr := os.Stat(path)

	storageCacheMu.Lock()
	if storageCacheMemData != nil && storageCacheMemPath == path && statErr == nil && sameUsageFile(info, storageCacheMemInfo) {
		cf := storageCacheMemData
		storageCacheMu.Unlock()
		return cf
	}
	storageCacheMu.Unlock()

	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			storageCacheMu.Lock()
			if storageCacheMemPath == path {
				storageCacheMemInfo = nil
				storageCacheMemData = nil
			}
			storageCacheMu.Unlock()
		}
		return nil
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var parsed storageCacheFile
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Version != storageCacheVersion {
		return nil
	}
	if parsed.Reports == nil {
		parsed.Reports = map[string]storageReportMemo{}
	}

	storageCacheMu.Lock()
	storageCacheMemPath = path
	storageCacheMemInfo = info
	storageCacheMemData = &parsed
	storageCacheMu.Unlock()
	return &parsed
}

// loadStorageDirs lazily loads the compact prefix-delta zstd directory memo
// cache from <stateDir>/storage-dirs.bin.zst (backed by an in-process mirror).
func loadStorageDirs(path string) *storageDirCache {
	if path == "" {
		return nil
	}
	info, statErr := os.Stat(path)

	storageCacheMu.Lock()
	if storageDirsMemData != nil && storageDirsMemPath == path && statErr == nil && sameUsageFile(info, storageDirsMemInfo) {
		dc := storageDirsMemData
		storageCacheMu.Unlock()
		return dc
	}
	storageCacheMu.Unlock()

	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			storageCacheMu.Lock()
			if storageDirsMemPath == path {
				storageDirsMemInfo = nil
				storageDirsMemData = nil
			}
			storageCacheMu.Unlock()
		}
		return nil
	}
	if info.Size() <= 0 || info.Size() > storageDirCacheMaxBytes {
		return nil
	}

	compressed, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	parsed, err := decodeStorageDirs(compressed)
	if err != nil {
		return nil
	}

	storageCacheMu.Lock()
	storageDirsMemPath = path
	storageDirsMemInfo = info
	storageDirsMemData = parsed
	storageCacheMu.Unlock()
	return parsed
}

func (dc *storageDirCache) getAgentDirChecks(agent string, dirRoots []string, wantCount int, wantHash uint64, nowUnix, fileTTLSec, dirTTLSec int64) (checks []storageDirCheck, fileFresh bool, ok bool) {
	if dc == nil || len(dc.Dirs) == 0 || dirTTLSec <= 0 || wantCount <= 0 || wantCount > len(dc.Dirs) {
		return nil, false, false
	}
	effFileTTL := fileTTLSec
	if effFileTTL <= 0 || effFileTTL > dirTTLSec {
		effFileTTL = dirTTLSec
	}
	key := agentDirPlanKey{agent: agent, dirCount: wantCount, dirHash: wantHash}

	dc.plansMu.Lock()
	if dc.plans != nil {
		if plan, found := dc.plans[key]; found {
			dc.plansMu.Unlock()
			if len(plan.checks) == wantCount && nowUnix-plan.minCachedAt < dirTTLSec && plan.maxCachedAt <= nowUnix+60 {
				fresh := !plan.hasFileDirs || (nowUnix-plan.minFileDirCachedAt < effFileTTL && plan.maxCachedAt <= nowUnix+60)
				return plan.checks, fresh, true
			}
			return nil, false, false
		}
	}
	dc.plansMu.Unlock()

	type stackItem struct {
		path string
		memo storageDirMemo
	}
	stack := make([]stackItem, 0, min(wantCount, 128))
	for _, r := range dirRoots {
		clean := filepath.Clean(r)
		memo, found := dc.Dirs[clean]
		if !found || nowUnix-memo.CachedAt >= dirTTLSec || memo.CachedAt > nowUnix+60 {
			return nil, false, false
		}
		p := memo.path
		if p == "" {
			p = clean
		}
		stack = append(stack, stackItem{path: p, memo: memo})
	}
	checks = make([]storageDirCheck, 0, wantCount)
	childBuf := make([]byte, 0, 256)
	var hash uint64
	var minCachedAt, maxCachedAt int64
	var hasFileDirs bool
	var minFileDirCachedAt int64

	for len(stack) > 0 {
		n := len(stack) - 1
		item := stack[n]
		stack = stack[:n]
		d := item.path
		memo := item.memo

		if len(checks) >= wantCount {
			return nil, false, false
		}
		if len(checks) == 0 || memo.CachedAt < minCachedAt {
			minCachedAt = memo.CachedAt
		}
		if len(checks) == 0 || memo.CachedAt > maxCachedAt {
			maxCachedAt = memo.CachedAt
		}
		if memo.DirectFiles > 0 {
			if !hasFileDirs || memo.CachedAt < minFileDirCachedAt {
				minFileDirCachedAt = memo.CachedAt
				hasFileDirs = true
			}
		}
		checks = append(checks, storageDirCheck{path: d, mtimeNS: memo.MtimeNS})
		hash += storageDirEntryHash(d, memo.MtimeNS)

		for _, sub := range memo.Subdirs {
			childBuf = append(childBuf[:0], d...)
			if len(childBuf) > 0 {
				last := childBuf[len(childBuf)-1]
				if last != '/' && last != filepath.Separator {
					childBuf = append(childBuf, filepath.Separator)
				}
			}
			childBuf = append(childBuf, sub...)
			childMemo, found := dc.Dirs[string(childBuf)]
			if !found || nowUnix-childMemo.CachedAt >= dirTTLSec || childMemo.CachedAt > nowUnix+60 {
				return nil, false, false
			}
			cp := childMemo.path
			if cp == "" {
				cp = string(childBuf)
			}
			stack = append(stack, stackItem{path: cp, memo: childMemo})
		}
	}
	if len(checks) != wantCount || hash != wantHash {
		return nil, false, false
	}

	dc.plansMu.Lock()
	if dc.plans == nil {
		dc.plans = make(map[agentDirPlanKey]agentDirPlan, 16)
	}
	dc.plans[key] = agentDirPlan{
		checks:             checks,
		minCachedAt:        minCachedAt,
		maxCachedAt:        maxCachedAt,
		hasFileDirs:        hasFileDirs,
		minFileDirCachedAt: minFileDirCachedAt,
	}
	dc.plansMu.Unlock()
	fresh := !hasFileDirs || (nowUnix-minFileDirCachedAt < effFileTTL && maxCachedAt <= nowUnix+60)
	return checks, fresh, true
}

func (dc *storageDirCache) verifyAgentDirsRetained(am storageAgentReportMemo, nowUnix, dirTTLSec int64) bool {
	if !am.Complete || am.Entry.Truncated {
		return false
	}
	var dirRoots []string
	for _, p := range am.Paths {
		if _, isFile := am.FileRoots[p]; !isFile {
			dirRoots = append(dirRoots, p)
		}
	}
	if len(dirRoots) == 0 {
		return am.DirCount == 0
	}
	_, _, ok := dc.getAgentDirChecks(am.Entry.Agent, dirRoots, am.DirCount, am.DirHash, nowUnix, dirTTLSec, dirTTLSec)
	return ok
}

func buildStorageSpecsSignature(home string, maxWalkFiles int, specs []storageAgentSpec) string {
	var b strings.Builder
	b.WriteString(filepath.Clean(home))
	b.WriteByte('|')
	b.WriteString(strconv.Itoa(maxWalkFiles))
	for _, s := range specs {
		b.WriteByte('\n')
		b.WriteString(s.agent)
		b.WriteByte('=')
		for i, p := range s.paths {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(p)
		}
	}
	return b.String()
}

func cloneAgentStorageReport(rep AgentStorageReport, durMS int64) AgentStorageReport {
	cp := rep
	cp.DurationMS = durMS
	if len(rep.Entries) > 0 {
		cp.Entries = make([]AgentStorageEntry, len(rep.Entries))
		for i, e := range rep.Entries {
			ec := e
			if len(e.Paths) > 0 {
				ec.Paths = append([]string(nil), e.Paths...)
			}
			cp.Entries[i] = ec
		}
	}
	return cp
}

type storageAgentValidation struct {
	reused        bool
	memo          storageAgentReportMemo
	verifiedClean map[string]struct{}
	deletedDirs   []string
}

type agentCheckSpan struct {
	agentIdx  int
	base      int
	checks    []storageDirCheck
	fileFresh bool
	memo      storageAgentReportMemo
}

// validateCachedStorageAgents validates each agent in specs independently
// against a fresh cached report memo and lazily-loaded dir cache. Unchanged
// agents are marked reused so only modified agents need re-walking; already
// validated clean dirs inside a dirty or file-stale agent are passed forward
// to avoid redundant Lstat syscalls.
func validateCachedStorageAgents(
	repMemo storageReportMemo,
	specs []storageAgentSpec,
	ensureDirCache func() *storageDirCache,
	maxWorkers int,
	nowUnix, ttlSec, dirTTLSec int64,
) (validations []storageAgentValidation, allHit bool) {
	validations = make([]storageAgentValidation, len(specs))
	if repMemo.Report.Truncated || len(repMemo.Agents) == 0 {
		return validations, false
	}

	var spans []agentCheckSpan
	totalChecks := 0
	qualifiedCount := 0

	for i, spec := range specs {
		am, ok := repMemo.Agents[spec.agent]
		if !ok || !am.Complete || am.Entry.Truncated || !slicesEqualStrings(am.Paths, spec.paths) {
			continue
		}
		// Verify regular-file roots (e.g. Cursor state.vscdb).
		fileRootsOK := true
		for p, want := range am.FileRoots {
			info, err := os.Lstat(p)
			if err != nil || !info.Mode().IsRegular() || info.Size() != want.Size || info.ModTime().UnixNano() != want.MtimeNS {
				fileRootsOK = false
				break
			}
		}
		if !fileRootsOK {
			continue
		}

		var dirRoots []string
		for _, p := range spec.paths {
			if _, isFile := am.FileRoots[p]; !isFile {
				dirRoots = append(dirRoots, p)
			}
		}
		if len(dirRoots) == 0 {
			if am.DirCount == 0 {
				validations[i] = storageAgentValidation{reused: true, memo: am}
				qualifiedCount++
			}
			continue
		}
		if am.DirCount <= 0 {
			continue
		}
		dc := ensureDirCache()
		checks, fileFresh, ok := dc.getAgentDirChecks(spec.agent, dirRoots, am.DirCount, am.DirHash, nowUnix, ttlSec, dirTTLSec)
		if !ok {
			continue
		}
		spans = append(spans, agentCheckSpan{
			agentIdx:  i,
			base:      totalChecks,
			checks:    checks,
			fileFresh: fileFresh,
			memo:      am,
		})
		totalChecks += len(checks)
		qualifiedCount++
	}

	if len(spans) == 0 {
		return validations, qualifiedCount == len(specs)
	}

	const (
		checkDirty   uint8 = 0
		checkClean   uint8 = 1
		checkDeleted uint8 = 2
	)
	states := make([]uint8, totalChecks)
	agentDirty := make([]atomic.Bool, len(specs))

	checkRange := func(start, end int) {
		spIdx := 0
		for spIdx+1 < len(spans) && spans[spIdx+1].base <= start {
			spIdx++
		}
		for idx := start; idx < end; idx++ {
			for spIdx+1 < len(spans) && spans[spIdx+1].base <= idx {
				spIdx++
			}
			sp := &spans[spIdx]
			c := sp.checks[idx-sp.base]
			info, err := os.Lstat(c.path)
			if err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() && info.ModTime().UnixNano() == c.mtimeNS {
				states[idx] = checkClean
			} else {
				agentDirty[sp.agentIdx].Store(true)
				if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
					states[idx] = checkDeleted
				}
			}
		}
	}

	if totalChecks <= 8 || maxWorkers <= 1 {
		checkRange(0, totalChecks)
	} else {
		const batchSize = 32
		var next atomic.Int64
		nWorkers := min(maxWorkers, (totalChecks+batchSize-1)/batchSize)
		var wg sync.WaitGroup
		wg.Add(nWorkers)
		for w := 0; w < nWorkers; w++ {
			go func() {
				defer restoreTerminalOnPanic()
				defer wg.Done()
				for {
					start := int(next.Add(batchSize) - batchSize)
					if start >= totalChecks {
						return
					}
					end := min(start+batchSize, totalChecks)
					checkRange(start, end)
				}
			}()
		}
		wg.Wait()
	}

	reusedCount := qualifiedCount - len(spans)
	for _, sp := range spans {
		if !agentDirty[sp.agentIdx].Load() && sp.fileFresh {
			validations[sp.agentIdx] = storageAgentValidation{reused: true, memo: sp.memo}
			reusedCount++
			continue
		}
		// Build verified-clean set and deleted list for dirty or file-stale agents.
		cleanMap := make(map[string]struct{}, len(sp.checks))
		var deleted []string
		for j, c := range sp.checks {
			switch states[sp.base+j] {
			case checkClean:
				cleanMap[c.path] = struct{}{}
			case checkDeleted:
				deleted = append(deleted, c.path)
			}
		}
		validations[sp.agentIdx] = storageAgentValidation{
			verifiedClean: cleanMap,
			deletedDirs:   deleted,
		}
	}

	return validations, reusedCount == len(specs)
}

// tryCachedStorageReport checks whether the cached report for sig is fresh and
// validates every directory and file root contributing to it via parallel Lstat.
func tryCachedStorageReport(cf *storageCacheFile, dirCache *storageDirCache, sig string, specs []storageAgentSpec, maxWorkers int, nowUnix, ttlSec, dirTTLSec int64) (AgentStorageReport, bool) {
	if cf == nil || ttlSec <= 0 || dirTTLSec <= 0 {
		return AgentStorageReport{}, false
	}
	repMemo, ok := cf.Reports[sig]
	if !ok || nowUnix-repMemo.CachedAt >= ttlSec || repMemo.CachedAt > nowUnix+60 {
		return AgentStorageReport{}, false
	}
	_, allHit := validateCachedStorageAgents(repMemo, specs, func() *storageDirCache { return dirCache }, maxWorkers, nowUnix, ttlSec, dirTTLSec)
	if !allHit {
		return AgentStorageReport{}, false
	}
	return repMemo.Report, true
}

type storageAgentSaveInput struct {
	spec     storageAgentSpec
	reused   bool
	memo     storageAgentReportMemo
	state    *dirWalkState
	entry    AgentStorageEntry
	hasEntry bool
}

func saveStorageCache(
	reportPath, dirsPath string,
	baseReport *storageCacheFile,
	baseDirs *storageDirCache,
	agents []storageAgentSaveInput,
	sig string,
	rep AgentStorageReport,
	nowUnix, ttlSec, dirTTLSec int64,
) {
	if reportPath == "" || ttlSec <= 0 || dirTTLSec <= 0 {
		return
	}

	var updateCount, deleteCount int
	for _, a := range agents {
		if a.state != nil {
			updateCount += len(a.state.updates)
			deleteCount += len(a.state.deletes)
		}
	}

	// Determine whether storage-dirs.bin.zst actually needs rewriting.
	maxDirs := max(0, storageCacheMaxDirs)
	dirsDirty := baseDirs == nil || updateCount > 0 || deleteCount > 0 || len(baseDirs.Dirs) > maxDirs
	if !dirsDirty && len(baseDirs.Dirs) > 0 {
		if nowUnix-baseDirs.minCachedAt >= dirTTLSec || baseDirs.maxCachedAt > nowUnix+60 {
			dirsDirty = true
		}
	}

	nextDirCache := baseDirs
	dirsTrimmed := false
	dirsPersisted := true

	if dirsDirty {
		var oldDirs map[string]storageDirMemo
		if baseDirs != nil {
			oldDirs = baseDirs.Dirs
		}
		nextDirs := make(map[string]storageDirMemo, len(oldDirs)+updateCount)
		keysChanged := baseDirs == nil || len(baseDirs.sortedKeys) != len(oldDirs)

		for k, v := range oldDirs {
			if nowUnix-v.CachedAt >= dirTTLSec || v.CachedAt > nowUnix+60 {
				keysChanged = true
				continue
			}
			nextDirs[k] = v
		}
		for _, a := range agents {
			if a.state == nil {
				continue
			}
			for k := range a.state.deletes {
				if _, existed := nextDirs[k]; existed {
					delete(nextDirs, k)
					keysChanged = true
				}
			}
			for k, v := range a.state.updates {
				if _, existed := nextDirs[k]; !existed {
					keysChanged = true
				}
				v.path = k
				nextDirs[k] = v
			}
		}

		if len(nextDirs) > maxDirs {
			dirsTrimmed = true
			keysChanged = true
			type kv struct {
				k string
				t int64
			}
			all := make([]kv, 0, len(nextDirs))
			for k, v := range nextDirs {
				all = append(all, kv{k: k, t: v.CachedAt})
			}
			sort.Slice(all, func(i, j int) bool {
				if all[i].t != all[j].t {
					return all[i].t > all[j].t
				}
				return all[i].k < all[j].k
			})
			trimmed := make(map[string]storageDirMemo, maxDirs)
			for _, item := range all[:maxDirs] {
				trimmed[item.k] = nextDirs[item.k]
			}
			nextDirs = trimmed
		}

		var sortedKeys []string
		if !keysChanged && baseDirs != nil {
			sortedKeys = baseDirs.sortedKeys
		} else {
			sortedKeys = make([]string, 0, len(nextDirs))
			for k := range nextDirs {
				sortedKeys = append(sortedKeys, k)
			}
			sort.Strings(sortedKeys)
		}

		var minCachedAt, maxCachedAt int64
		for i, k := range sortedKeys {
			t := nextDirs[k].CachedAt
			if i == 0 || t < minCachedAt {
				minCachedAt = t
			}
			if i == 0 || t > maxCachedAt {
				maxCachedAt = t
			}
		}

		nextDirCache = &storageDirCache{
			Dirs:        nextDirs,
			sortedKeys:  sortedKeys,
			minCachedAt: minCachedAt,
			maxCachedAt: maxCachedAt,
		}

		if dirsPath != "" {
			encoded, encErr := encodeStorageDirs(nextDirs, sortedKeys)
			if encErr != nil {
				dirsPersisted = false
			} else if wErr := writeUsageStateAtomic(dirsPath, encoded); wErr != nil {
				dirsPersisted = false
			} else {
				info, _ := os.Stat(dirsPath)
				storageCacheMu.Lock()
				storageDirsMemPath = dirsPath
				storageDirsMemInfo = info
				storageDirsMemData = nextDirCache
				storageCacheMu.Unlock()
			}
		}
	}

	var nextDirs map[string]storageDirMemo
	if nextDirCache != nil {
		nextDirs = nextDirCache.Dirs
	}

	canCacheReport := !rep.Truncated && dirsPersisted
	agentMemos := make(map[string]storageAgentReportMemo, len(agents))
	for _, a := range agents {
		if a.reused {
			if dirsTrimmed && !nextDirCache.verifyAgentDirsRetained(a.memo, nowUnix, dirTTLSec) {
				canCacheReport = false
			}
			agentMemos[a.spec.agent] = a.memo
			continue
		}
		st := a.state
		if st == nil || st.uncacheable || !st.done {
			canCacheReport = false
			continue
		}
		agentComplete := true
		var dirCount int
		var dirHash uint64
		for k, v := range st.updates {
			if _, retained := nextDirs[k]; !retained {
				agentComplete = false
			}
			dirCount++
			dirHash += storageDirEntryHash(k, v.MtimeNS)
		}
		for k, mt := range st.memoDirs {
			if _, dup := st.updates[k]; dup {
				continue
			}
			if _, retained := nextDirs[k]; !retained {
				agentComplete = false
			}
			dirCount++
			dirHash += storageDirEntryHash(k, mt)
		}
		if !agentComplete {
			canCacheReport = false
		}
		entryCopy := a.entry
		if len(entryCopy.Paths) > 0 {
			entryCopy.Paths = append([]string(nil), entryCopy.Paths...)
		}
		agentMemos[a.spec.agent] = storageAgentReportMemo{
			Paths:     append([]string(nil), a.spec.paths...),
			Entry:     entryCopy,
			HasEntry:  a.hasEntry,
			FileRoots: st.fileRoots,
			DirCount:  dirCount,
			DirHash:   dirHash,
			Complete:  agentComplete,
		}
	}

	var baseReports map[string]storageReportMemo
	if baseReport != nil {
		baseReports = baseReport.Reports
	}
	nextReports := make(map[string]storageReportMemo, len(baseReports)+1)
	for k, r := range baseReports {
		if k == sig {
			continue
		}
		if r.Report.Truncated || nowUnix-r.CachedAt >= ttlSec || r.CachedAt > nowUnix+60 {
			continue
		}
		if dirsTrimmed {
			allRetained := len(r.Agents) > 0
			for _, am := range r.Agents {
				if !nextDirCache.verifyAgentDirsRetained(am, nowUnix, dirTTLSec) {
					allRetained = false
					break
				}
			}
			if !allRetained {
				continue
			}
		}
		nextReports[k] = r
	}
	if canCacheReport {
		nextReports[sig] = storageReportMemo{
			Report:   cloneAgentStorageReport(rep, rep.DurationMS),
			Agents:   agentMemos,
			CachedAt: nowUnix,
		}
	}

	next := &storageCacheFile{
		Version: storageCacheVersion,
		Reports: nextReports,
	}
	data, err := json.Marshal(next)
	if err != nil {
		return
	}
	if err := writeUsageStateAtomic(reportPath, data); err != nil {
		return
	}
	info, _ := os.Stat(reportPath)
	storageCacheMu.Lock()
	storageCacheMemPath = reportPath
	storageCacheMemInfo = info
	storageCacheMemData = next
	storageCacheMu.Unlock()
}

type pausedDirMemo struct {
	dir         string
	mtimeNS     int64
	files       int64
	bytes       int64
	remaining   int
	subdirNames []string
	abandoned   bool
}

type pendingWalkFile struct {
	path  string
	owner *pausedDirMemo
}

type dirWalkState struct {
	agent         string
	paths         []string
	cachedDirs    map[string]storageDirMemo
	verifiedClean map[string]struct{}
	nowUnix       int64
	ttlSec        int64
	dirTTLSec     int64

	mu           sync.Mutex
	pendingDirs  []string
	pendingFiles []pendingWalkFile

	updatesMu   sync.Mutex
	updates     map[string]storageDirMemo
	memoDirs    map[string]int64
	deletes     map[string]bool
	fileRoots   map[string]storageFileStatMemo
	uncacheable bool

	budget atomic.Int64
	bytes  atomic.Int64
	files  atomic.Int64
	done   bool
}

func newDirWalkState(spec storageAgentSpec, cachedDirs map[string]storageDirMemo, verifiedClean map[string]struct{}, deletedDirs []string, nowUnix, ttlSec, dirTTLSec int64) *dirWalkState {
	st := &dirWalkState{
		agent:         spec.agent,
		paths:         spec.paths,
		cachedDirs:    cachedDirs,
		verifiedClean: verifiedClean,
		nowUnix:       nowUnix,
		ttlSec:        ttlSec,
		dirTTLSec:     dirTTLSec,
	}
	for _, d := range deletedDirs {
		st.recordDelete(d)
	}
	for _, p := range spec.paths {
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			st.pendingDirs = append(st.pendingDirs, p)
		} else if info.Mode().IsRegular() {
			st.pendingFiles = append(st.pendingFiles, pendingWalkFile{path: p})
			if st.fileRoots == nil {
				st.fileRoots = make(map[string]storageFileStatMemo, 2)
			}
			st.fileRoots[p] = storageFileStatMemo{Size: info.Size(), MtimeNS: info.ModTime().UnixNano()}
		}
	}
	if len(st.pendingDirs) == 0 && len(st.pendingFiles) == 0 {
		st.done = true
	}
	return st
}

func (st *dirWalkState) recordUpdate(dir string, memo storageDirMemo) {
	st.updatesMu.Lock()
	if st.updates == nil {
		st.updates = make(map[string]storageDirMemo, 16)
	}
	st.updates[dir] = memo
	if st.deletes != nil {
		delete(st.deletes, dir)
	}
	st.updatesMu.Unlock()
}

func (st *dirWalkState) recordDelete(dir string) {
	st.updatesMu.Lock()
	if st.deletes == nil {
		st.deletes = make(map[string]bool, 4)
	}
	st.deletes[dir] = true
	if st.updates != nil {
		delete(st.updates, dir)
	}
	st.updatesMu.Unlock()
}

func (st *dirWalkState) recordMemoDir(dir string, mtimeNS int64) {
	st.updatesMu.Lock()
	if st.memoDirs == nil {
		st.memoDirs = make(map[string]int64, 16)
	}
	st.memoDirs[dir] = mtimeNS
	st.updatesMu.Unlock()
}

func (st *dirWalkState) markUncacheable() {
	st.updatesMu.Lock()
	st.uncacheable = true
	st.updatesMu.Unlock()
}

// claimWalkBudget atomically claims up to want slots from rem and returns the
// number claimed (0..want).
func claimWalkBudget(rem *atomic.Int64, want int64) int64 {
	if want <= 0 {
		return 0
	}
	for {
		cur := rem.Load()
		if cur <= 0 {
			return 0
		}
		take := min(cur, want)
		if rem.CompareAndSwap(cur, cur-take) {
			return take
		}
	}
}

func statWalkEntrySize(dirFD int, e os.DirEntry) (int64, bool) {
	sz, isReg, ok := statWalkEntry(dirFD, e)
	if !ok {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			return 0, false
		}
		return info.Size(), true
	}
	if !isReg {
		return 0, false
	}
	return sz, true
}

// runRound walks up to budget additional regular files for st using parallel
// non-following os.ReadDir workers bounded by sem.
func (st *dirWalkState) runRound(budget int64, sem chan struct{}) int64 {
	if st.done || budget <= 0 {
		return 0
	}
	before := st.files.Load()
	st.budget.Store(budget)

	// 1. Drain any pending standalone or paused files first.
	st.mu.Lock()
	filesToStat := st.pendingFiles
	st.pendingFiles = nil
	dirsToWalk := st.pendingDirs
	st.pendingDirs = nil
	st.mu.Unlock()

	if len(filesToStat) > 0 {
		claimed := int(claimWalkBudget(&st.budget, int64(len(filesToStat))))
		var locBytes, locFiles, refund int64
		for _, pf := range filesToStat[:claimed] {
			info, err := os.Lstat(pf.path)
			if err != nil || !info.Mode().IsRegular() {
				refund++
				if pf.owner != nil {
					pf.owner.abandoned = true
					pf.owner.remaining--
					st.markUncacheable()
				}
				continue
			}
			sz := info.Size()
			locFiles++
			locBytes += sz
			if pf.owner != nil {
				pf.owner.files++
				pf.owner.bytes += sz
				pf.owner.remaining--
				if pf.owner.remaining == 0 && !pf.owner.abandoned {
					st.recordUpdate(pf.owner.dir, storageDirMemo{
						MtimeNS:     pf.owner.mtimeNS,
						DirectFiles: pf.owner.files,
						DirectBytes: pf.owner.bytes,
						Subdirs:     pf.owner.subdirNames,
						CachedAt:    st.nowUnix,
					})
				}
			}
		}
		if refund > 0 {
			st.budget.Add(refund)
		}
		if locFiles > 0 {
			st.files.Add(locFiles)
			st.bytes.Add(locBytes)
		}
		if claimed < len(filesToStat) {
			st.mu.Lock()
			st.pendingFiles = append(st.pendingFiles, filesToStat[claimed:]...)
			st.pendingDirs = append(st.pendingDirs, dirsToWalk...)
			st.mu.Unlock()
			return st.files.Load() - before
		}
	}

	if len(dirsToWalk) == 0 {
		st.done = true
		return st.files.Load() - before
	}

	effFileTTL := st.ttlSec
	if st.dirTTLSec > 0 && (effFileTTL <= 0 || effFileTTL > st.dirTTLSec) {
		effFileTTL = st.dirTTLSec
	}

	var wg sync.WaitGroup
	var walkDir func(startDir string)
	walkDir = func(startDir string) {
		stack := []string{startDir}
		var subdirs []string
		var subdirNames []string
		for len(stack) > 0 {
			n := len(stack) - 1
			dir := stack[n]
			stack = stack[:n]

			if st.budget.Load() <= 0 {
				st.mu.Lock()
				st.pendingDirs = append(st.pendingDirs, dir)
				st.pendingDirs = append(st.pendingDirs, stack...)
				st.mu.Unlock()
				return
			}

			subdirs = subdirs[:0]
			subdirNames = subdirNames[:0]

			// Fast memoized path: directory topology (Subdirs) for dirs with no
			// direct regular files is valid for dirTTLSec (24h) on unchanged
			// mtime, whereas dirs with DirectFiles > 0 only reuse DirectBytes
			// within effFileTTL (60s) so in-place session-log appends are
			// picked up on report refresh.
			var dirMtimeNS int64
			haveMtime := false
			usedMemo := false
			if st.dirTTLSec > 0 && st.cachedDirs != nil {
				if memo, ok := st.cachedDirs[dir]; ok && st.nowUnix-memo.CachedAt < st.dirTTLSec && memo.CachedAt <= st.nowUnix+60 {
					canReuseBytes := memo.DirectFiles == 0 || (effFileTTL > 0 && st.nowUnix-memo.CachedAt < effFileTTL)
					if canReuseBytes {
						if _, preVerified := st.verifiedClean[dir]; preVerified {
							dirMtimeNS = memo.MtimeNS
							haveMtime = true
						} else {
							info, lerr := os.Lstat(dir)
							if lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
								st.recordDelete(dir)
								continue
							}
							dirMtimeNS = info.ModTime().UnixNano()
							haveMtime = true
						}
						if memo.MtimeNS == dirMtimeNS {
							if memo.DirectFiles == 0 {
								usedMemo = true
							} else {
								claimed := claimWalkBudget(&st.budget, memo.DirectFiles)
								if claimed == memo.DirectFiles {
									st.files.Add(memo.DirectFiles)
									st.bytes.Add(memo.DirectBytes)
									usedMemo = true
								} else if claimed > 0 {
									st.budget.Add(claimed)
								}
							}
							if usedMemo {
								st.recordMemoDir(dir, dirMtimeNS)
								for _, name := range memo.Subdirs {
									subdirs = append(subdirs, joinCleanDirChild(dir, name))
								}
							}
						}
					}
				}
			}

			if !usedMemo {
				f, err := os.Open(dir)
				if err != nil {
					if st.dirTTLSec > 0 && !errors.Is(err, fs.ErrNotExist) {
						st.markUncacheable()
					}
					if st.cachedDirs != nil {
						if _, ok := st.cachedDirs[dir]; ok {
							st.recordDelete(dir)
						}
					}
					continue
				}
				if !haveMtime && st.dirTTLSec > 0 {
					if info, serr := f.Stat(); serr == nil {
						dirMtimeNS = info.ModTime().UnixNano()
						haveMtime = true
					}
				}
				entries, err := f.ReadDir(-1)
				if err != nil {
					if st.dirTTLSec > 0 {
						st.markUncacheable()
						haveMtime = false
					}
					if len(entries) == 0 {
						_ = f.Close()
						continue
					}
				}
				dirFD := int(f.Fd())
				var earlyPending []string
				var locBytes, locFiles int64
				// Fast path: when budget covers all entries in this directory, stat
				// regular files inline without allocating an intermediate regEntries slice.
				preClaim := int(claimWalkBudget(&st.budget, int64(len(entries))))
				if preClaim == len(entries) {
					var refund int64
					for _, e := range entries {
						typ := e.Type()
						if typ&os.ModeSymlink != 0 {
							refund++
							continue
						}
						if e.IsDir() {
							subdirs = append(subdirs, filepath.Join(dir, e.Name()))
							subdirNames = append(subdirNames, e.Name())
							refund++
							continue
						}
						if typ.IsRegular() || typ == 0 {
							sz, ok := statWalkEntrySize(dirFD, e)
							if !ok {
								refund++
								continue
							}
							locFiles++
							locBytes += sz
						} else {
							refund++
						}
					}
					if refund > 0 {
						st.budget.Add(refund)
					}
					if locFiles > 0 {
						st.files.Add(locFiles)
						st.bytes.Add(locBytes)
					}
				} else {
					// Near budget limit: refund pre-claim and count exact regular entries
					// so directories/symlinks never truncate regular files prematurely.
					if preClaim > 0 {
						st.budget.Add(int64(preClaim))
					}
					regEntries := make([]os.DirEntry, 0, len(entries))
					for _, e := range entries {
						typ := e.Type()
						if typ&os.ModeSymlink != 0 {
							continue
						}
						if e.IsDir() {
							subdirs = append(subdirs, filepath.Join(dir, e.Name()))
							subdirNames = append(subdirNames, e.Name())
							continue
						}
						if typ.IsRegular() || typ == 0 {
							regEntries = append(regEntries, e)
						}
					}
					if len(regEntries) > 0 {
						claimed := int(claimWalkBudget(&st.budget, int64(len(regEntries))))
						var refund int64
						for _, e := range regEntries[:claimed] {
							sz, ok := statWalkEntrySize(dirFD, e)
							if !ok {
								refund++
								continue
							}
							locFiles++
							locBytes += sz
						}
						if refund > 0 {
							st.budget.Add(refund)
						}
						if locFiles > 0 {
							st.files.Add(locFiles)
							st.bytes.Add(locBytes)
						}
						if claimed < len(regEntries) {
							earlyPending = make([]string, 0, len(regEntries)-claimed)
							for _, e := range regEntries[claimed:] {
								earlyPending = append(earlyPending, filepath.Join(dir, e.Name()))
							}
						}
					}
				}
				_ = f.Close()
				var savedSubs []string
				if haveMtime && st.dirTTLSec > 0 && len(subdirNames) > 0 {
					savedSubs = append([]string(nil), subdirNames...)
					if len(savedSubs) > 1 {
						sort.Strings(savedSubs)
					}
				}
				if len(earlyPending) > 0 {
					var pm *pausedDirMemo
					if st.dirTTLSec > 0 {
						if !haveMtime {
							st.markUncacheable()
						} else {
							pm = &pausedDirMemo{
								dir:         dir,
								mtimeNS:     dirMtimeNS,
								files:       locFiles,
								bytes:       locBytes,
								remaining:   len(earlyPending),
								subdirNames: savedSubs,
							}
						}
					}
					st.mu.Lock()
					for _, p := range earlyPending {
						st.pendingFiles = append(st.pendingFiles, pendingWalkFile{path: p, owner: pm})
					}
					st.pendingDirs = append(st.pendingDirs, subdirs...)
					st.pendingDirs = append(st.pendingDirs, stack...)
					st.mu.Unlock()
					return
				}
				if haveMtime && st.dirTTLSec > 0 {
					st.recordUpdate(dir, storageDirMemo{
						MtimeNS:     dirMtimeNS,
						DirectFiles: locFiles,
						DirectBytes: locBytes,
						Subdirs:     savedSubs,
						CachedAt:    st.nowUnix,
					})
				} else if st.dirTTLSec > 0 {
					st.markUncacheable()
				}
			}

			if len(subdirs) == 0 {
				continue
			}
			if st.budget.Load() <= 0 {
				st.mu.Lock()
				st.pendingDirs = append(st.pendingDirs, subdirs...)
				st.pendingDirs = append(st.pendingDirs, stack...)
				st.mu.Unlock()
				return
			}
			// Keep the first subdir on our local stack and fan out additional
			// subdirs to idle workers without ever blocking on sem.
			stack = append(stack, subdirs[0])
			for _, sd := range subdirs[1:] {
				select {
				case sem <- struct{}{}:
					wg.Add(1)
					go func(sub string) {
						defer restoreTerminalOnPanic()
						defer func() {
							<-sem
							wg.Done()
						}()
						walkDir(sub)
					}(sd)
				default:
					stack = append(stack, sd)
				}
			}
		}
	}

	// Kick off initial root dirs (fanning out when multiple exist).
	for i, d := range dirsToWalk {
		if i == 0 {
			continue
		}
		select {
		case sem <- struct{}{}:
			wg.Add(1)
			go func(sub string) {
				defer restoreTerminalOnPanic()
				defer func() {
					<-sem
					wg.Done()
				}()
				walkDir(sub)
			}(d)
		default:
			walkDir(d)
		}
	}
	walkDir(dirsToWalk[0])
	wg.Wait()

	if len(st.pendingDirs) == 0 && len(st.pendingFiles) == 0 {
		st.done = true
	}
	return st.files.Load() - before
}

func runStorageWalkRounds(states []*dirWalkState, remBudget int64, maxWorkers int) {
	sem := make(chan struct{}, maxWorkers)
	// Fair multi-round parallel budget allocation: every agent gets an equal
	// slice of the remaining budget each round so one giant directory can never
	// starve smaller agents, while total walked files stay bounded by remBudget.
	for remBudget > 0 {
		var active []*dirWalkState
		for _, st := range states {
			if st != nil && !st.done {
				active = append(active, st)
			}
		}
		if len(active) == 0 {
			break
		}
		perAgent := remBudget / int64(len(active))
		extra := remBudget % int64(len(active))

		counts := make([]int64, len(active))
		var wg sync.WaitGroup
		wg.Add(len(active))
		for i, st := range active {
			share := perAgent
			if int64(i) < extra {
				share++
			}
			go func(idx int, s *dirWalkState, b int64) {
				defer restoreTerminalOnPanic()
				defer wg.Done()
				counts[idx] = s.runRound(b, sem)
			}(i, st, share)
		}
		wg.Wait()

		var roundWalked int64
		for _, n := range counts {
			roundWalked += n
		}
		remBudget -= roundWalked
		if roundWalked == 0 {
			break
		}
	}
}

// ScanAgentStorage walks each tracked coding agent's local storage directories
// with a bounded file limit and fast parallel non-following os.ReadDir walks.
// Returns per-agent storage sorted largest first plus total footprint.
func ScanAgentStorage(home string, maxWalkFiles int) AgentStorageReport {
	started := time.Now()
	if strings.TrimSpace(home) == "" {
		home = homeDir()
	}
	if maxWalkFiles <= 0 {
		maxWalkFiles = defaultMaxWalkFiles
	}

	specs := agentStorageSpecs(home)
	if len(specs) == 0 {
		return AgentStorageReport{
			HumanBytes: FormatStorageBytes(0),
			DurationMS: time.Since(started).Milliseconds(),
		}
	}

	nowUnix := storageNowFn().Unix()
	ttlSec := int64(storageCacheTTL.Seconds())
	dirTTLSec := int64(storageDirMemoTTL.Seconds())
	if ttlSec <= 0 {
		dirTTLSec = 0
	}

	reportPath := storageCachePath()
	dirsPath := storageDirsPath()
	maxWorkers := min(16, max(4, runtime.NumCPU()*2))
	sig := buildStorageSpecsSignature(home, maxWalkFiles, specs)

	var reportCache *storageCacheFile
	var dirCache *storageDirCache
	dirCacheLoaded := false
	ensureDirCache := func() *storageDirCache {
		if !dirCacheLoaded && dirTTLSec > 0 {
			dirCache = loadStorageDirs(dirsPath)
			dirCacheLoaded = true
		}
		return dirCache
	}

	var validations []storageAgentValidation
	if ttlSec > 0 {
		reportCache = loadStorageCache(reportPath)
		if reportCache != nil {
			if repMemo, ok := reportCache.Reports[sig]; ok && nowUnix-repMemo.CachedAt < ttlSec && repMemo.CachedAt <= nowUnix+60 && !repMemo.Report.Truncated {
				var allHit bool
				validations, allHit = validateCachedStorageAgents(repMemo, specs, ensureDirCache, maxWorkers, nowUnix, ttlSec, dirTTLSec)
				if allHit {
					return cloneAgentStorageReport(repMemo.Report, time.Since(started).Milliseconds())
				}
			}
		}
	}

	var cachedDirs map[string]storageDirMemo
	if dirTTLSec > 0 {
		if dc := ensureDirCache(); dc != nil {
			cachedDirs = dc.Dirs
		}
	}

	// Count reused clean agents and check if we can run an incremental walk on
	// only the dirty agent(s) without violating maxWalkFiles fairness.
	var reusedFiles int64
	hasReused := false
	for _, v := range validations {
		if v.reused {
			hasReused = true
			if v.memo.HasEntry {
				reusedFiles += v.memo.Entry.Files
			}
		}
	}

	states := make([]*dirWalkState, len(specs))
	usedPartial := false
	if hasReused && reusedFiles < int64(maxWalkFiles) {
		var dirtyStates []*dirWalkState
		for i, spec := range specs {
			if validations[i].reused {
				continue
			}
			st := newDirWalkState(spec, cachedDirs, validations[i].verifiedClean, validations[i].deletedDirs, nowUnix, ttlSec, dirTTLSec)
			states[i] = st
			dirtyStates = append(dirtyStates, st)
		}
		runStorageWalkRounds(dirtyStates, int64(maxWalkFiles)-reusedFiles, maxWorkers)

		anyDirtyTruncated := false
		for _, st := range dirtyStates {
			if !st.done {
				anyDirtyTruncated = true
				break
			}
		}
		if !anyDirtyTruncated {
			usedPartial = true
		}
	}

	if !usedPartial {
		// Full fair walk across all agents (cold walk, >60s report expiry, or
		// sudden growth exceeding maxWalkFiles). Reuse any already-verified clean
		// dirs from validation to avoid redundant Lstat syscalls.
		for i, spec := range specs {
			var vc map[string]struct{}
			var del []string
			if i < len(validations) {
				vc = validations[i].verifiedClean
				del = validations[i].deletedDirs
			}
			states[i] = newDirWalkState(spec, cachedDirs, vc, del, nowUnix, ttlSec, dirTTLSec)
		}
		runStorageWalkRounds(states, int64(maxWalkFiles), maxWorkers)
	}

	entries := make([]AgentStorageEntry, 0, len(specs))
	saveInputs := make([]storageAgentSaveInput, len(specs))
	var totalBytes, totalFiles int64
	anyTruncated := false

	for i, spec := range specs {
		if usedPartial && validations[i].reused {
			am := validations[i].memo
			saveInputs[i] = storageAgentSaveInput{
				spec:     spec,
				reused:   true,
				memo:     am,
				entry:    am.Entry,
				hasEntry: am.HasEntry,
			}
			if am.HasEntry {
				ec := am.Entry
				if len(ec.Paths) > 0 {
					ec.Paths = append([]string(nil), ec.Paths...)
				}
				entries = append(entries, ec)
				totalBytes += ec.Bytes
				totalFiles += ec.Files
				if ec.Truncated {
					anyTruncated = true
				}
			}
			continue
		}

		st := states[i]
		trunc := !st.done
		if trunc {
			anyTruncated = true
		}
		b := st.bytes.Load()
		f := st.files.Load()
		hasEntry := !(b == 0 && f == 0 && !trunc)
		entry := AgentStorageEntry{
			Agent:      st.agent,
			Bytes:      b,
			HumanBytes: FormatStorageBytes(b),
			Files:      f,
			Paths:      st.paths,
			Truncated:  trunc,
		}
		saveInputs[i] = storageAgentSaveInput{
			spec:     spec,
			state:    st,
			entry:    entry,
			hasEntry: hasEntry,
		}
		if hasEntry {
			entries = append(entries, entry)
			totalBytes += b
			totalFiles += f
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Bytes != entries[j].Bytes {
			return entries[i].Bytes > entries[j].Bytes
		}
		if entries[i].Files != entries[j].Files {
			return entries[i].Files > entries[j].Files
		}
		return entries[i].Agent < entries[j].Agent
	})

	rep := AgentStorageReport{
		Entries:    entries,
		TotalBytes: totalBytes,
		HumanBytes: FormatStorageBytes(totalBytes),
		TotalFiles: totalFiles,
		Truncated:  anyTruncated,
		DurationMS: time.Since(started).Milliseconds(),
	}
	saveStorageCache(reportPath, dirsPath, reportCache, dirCache, saveInputs, sig, rep, nowUnix, ttlSec, dirTTLSec)
	return rep
}
