package meter

// Pre-aggregated per-day + rolling-24h usage rollups for instant (<1ms)
// in-memory TUI exploration and single-round-trip fleet usage syncing.

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	usageRollupVersion      = 1
	usageRollupDays         = 365
	fleetRollupCacheVersion = 1
)

// UsageRollupRow holds pre-aggregated token, turn, and cost counters for one
// (Day, Kind, Model, Repo) tuple. Day is local YYYY-MM-DD for both Daily and
// Last24h rows so 24h by="day" queries match UsageTracker.Query identically.
type UsageRollupRow struct {
	Day        string  `json:"day,omitempty"`
	Kind       string  `json:"kind"`
	Provider   string  `json:"provider,omitempty"`
	Model      string  `json:"model"`
	Repo       string  `json:"repo"`
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CacheRead  int64   `json:"cache_read"`
	CacheWrite int64   `json:"cache_write"`
	Reasoning  int64   `json:"reasoning,omitempty"`
	Turns      int64   `json:"turns"`
	Cost       float64 `json:"cost,omitempty"`
	HasCost    bool    `json:"has_cost,omitempty"`
	Unpriced   bool    `json:"unpriced,omitempty"`
}

// Total returns total tokens (excluding Reasoning, which is a subset of Output).
func (r UsageRollupRow) Total() int64 {
	return r.Input + r.Output + r.CacheRead + r.CacheWrite
}

// UsageRollup is a compact pre-aggregated summary of one host's 15-minute
// usage buckets over the last 365 days plus an exact rolling 24h slice.
type UsageRollup struct {
	Version     int              `json:"version"`
	GeneratedAt int64            `json:"generated_at"`
	Host        string           `json:"host,omitempty"`
	PricesID    string           `json:"prices_id,omitempty"`
	Daily       []UsageRollupRow `json:"daily"`
	Last24h     []UsageRollupRow `json:"last_24h,omitempty"`
}

// FleetRollupCacheFile persists per-host UsageRollups on disk so TUI startup
// renders immediately before background peer SSH sync completes.
type FleetRollupCacheFile struct {
	Version   int                    `json:"version"`
	UpdatedAt int64                  `json:"updated_at"`
	Hosts     map[string]UsageRollup `json:"hosts"`
}

type usageRollupKey struct {
	day      string
	kind     string
	provider string
	model    string
	repo     string
}

func sortRollupRows(out []UsageRollupRow) []UsageRollupRow {
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Day != out[j].Day {
			return out[i].Day < out[j].Day
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		return out[i].Repo < out[j].Repo
	})
	return out
}

func rollupProviderFor(kind, provider, model string) string {
	switch provider {
	case "anthropic", "openai", "google", "xai", "openrouter", "github-copilot",
		"deepseek", "alibaba", "moonshot", "zhipu", "minimax", "mistral",
		"opencode", "groq", "fireworks", "together", "deepinfra", "amazon",
		"cohere", "perplexity", "meta":
		return provider
	}
	return providerFor(kind, provider, model)
}

func addBucketToRollupSlice(rows *[]UsageRollupRow, idx map[usageRollupKey]int, k usageRollupKey, b *UsageBucket) {
	pos, exists := idx[k]
	if !exists {
		pos = len(*rows)
		*rows = append(*rows, UsageRollupRow{
			Day:      k.day,
			Kind:     k.kind,
			Provider: k.provider,
			Model:    k.model,
			Repo:     k.repo,
		})
		idx[k] = pos
	}
	row := &(*rows)[pos]
	row.Input += b.Usage.Input
	row.Output += b.Usage.Output
	row.CacheRead += b.Usage.CacheRead
	row.CacheWrite += b.Usage.CacheWrite
	row.Reasoning += b.Usage.Reasoning
	row.Turns += b.Usage.Turns
	if b.Usage.Cost != nil && !math.IsNaN(*b.Usage.Cost) && !math.IsInf(*b.Usage.Cost, 0) {
		row.Cost += *b.Usage.Cost
		row.HasCost = true
	} else if b.Usage.Cost == nil && b.Usage.Total() > 0 {
		row.Unpriced = true
	}
}

func mergeRowToRollupSlice(rows *[]UsageRollupRow, idx map[usageRollupKey]int, src UsageRollupRow) {
	k := usageRollupKey{
		day:      src.Day,
		kind:     src.Kind,
		provider: src.Provider,
		model:    src.Model,
		repo:     src.Repo,
	}
	pos, exists := idx[k]
	if !exists {
		pos = len(*rows)
		*rows = append(*rows, src)
		idx[k] = pos
		return
	}
	row := &(*rows)[pos]
	row.Input += src.Input
	row.Output += src.Output
	row.CacheRead += src.CacheRead
	row.CacheWrite += src.CacheWrite
	row.Reasoning += src.Reasoning
	row.Turns += src.Turns
	if src.HasCost && !math.IsNaN(src.Cost) && !math.IsInf(src.Cost, 0) {
		row.Cost += src.Cost
		row.HasCost = true
	}
	if src.Unpriced {
		row.Unpriced = true
	}
}

// BuildUsageRollup collapses 15-minute UTC UsageBuckets into a compact
// UsageRollup in a single pass, producing both the 365-day local-calendar
// Daily table and an exact rolling-24h Last24h table.
func BuildUsageRollup(buckets map[string]*UsageBucket, host string, now int64) UsageRollup {
	if now <= 0 {
		now = time.Now().Unix()
	}
	points, bounds := makeContiguousDayWindow(usageRollupDays, now)
	from24h := now - 86400

	capHint := min(len(buckets), 131072)
	if capHint > 4096 {
		capHint = len(buckets) * 2 / 3
		if capHint > 131072 {
			capHint = 131072
		}
	}
	dailyRows := make([]UsageRollupRow, 0, capHint)
	dailyIdx := make(map[usageRollupKey]int, capHint)
	last24hRows := make([]UsageRollupRow, 0, 64)
	last24hIdx := make(map[usageRollupKey]int, 64)

	for _, b := range buckets {
		if b == nil || b.TS <= 0 {
			continue
		}
		kind := b.Kind
		model := b.Model
		provider := rollupProviderFor(kind, b.Provider, model)
		repo := b.Repo
		if model == "" {
			model = "unknown"
		}
		if repo == "" {
			repo = "unknown"
		}

		idx := dayIndexForTS(b.TS, bounds)
		var dayStr string
		if idx >= 0 {
			dayStr = points[idx].Date
			addBucketToRollupSlice(&dailyRows, dailyIdx, usageRollupKey{day: dayStr, kind: kind, provider: provider, model: model, repo: repo}, b)
		}
		if b.TS+usageBucketSec > from24h {
			if dayStr == "" {
				dayStr = time.Unix(b.TS, 0).Local().Format("2006-01-02")
			}
			addBucketToRollupSlice(&last24hRows, last24hIdx, usageRollupKey{day: dayStr, kind: kind, provider: provider, model: model, repo: repo}, b)
		}
	}

	return UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now,
		Host:        strings.TrimSpace(host),
		Daily:       sortRollupRows(dailyRows),
		Last24h:     sortRollupRows(last24hRows),
	}
}

// BuildColdRollupDaily aggregates only immutable cold buckets (TS < coldCutoff)
// into per-day rows so repeated hot scans never re-aggregate cold history.
func BuildColdRollupDaily(buckets map[string]*UsageBucket, coldCutoff, now int64) []UsageRollupRow {
	if now <= 0 {
		now = time.Now().Unix()
	}
	points, bounds := makeContiguousDayWindow(usageRollupDays, now)
	capHint := min(len(buckets), 4096)
	dailyRows := make([]UsageRollupRow, 0, capHint)
	dailyIdx := make(map[usageRollupKey]int, capHint)
	for _, b := range buckets {
		if b == nil || b.TS <= 0 || (coldCutoff > 0 && b.TS >= coldCutoff) {
			continue
		}
		idx := dayIndexForTS(b.TS, bounds)
		if idx < 0 {
			continue
		}
		kind := b.Kind
		model := b.Model
		provider := rollupProviderFor(kind, b.Provider, model)
		repo := b.Repo
		if model == "" {
			model = "unknown"
		}
		if repo == "" {
			repo = "unknown"
		}
		addBucketToRollupSlice(&dailyRows, dailyIdx, usageRollupKey{day: points[idx].Date, kind: kind, provider: provider, model: model, repo: repo}, b)
	}
	return sortRollupRows(dailyRows)
}

// BuildUsageRollupFromColdAndHot merges pre-aggregated immutable cold daily
// rows with only the hot buckets (TS >= coldCutoff), producing output
// identical to BuildUsageRollup(allBuckets, host, now) in O(len(hot)) hashing
// plus a single contiguous copy of non-overlapping cold days.
func BuildUsageRollupFromColdAndHot(coldDaily []UsageRollupRow, hotBuckets map[string]*UsageBucket, host string, now int64) UsageRollup {
	if now <= 0 {
		now = time.Now().Unix()
	}
	points, bounds := makeContiguousDayWindow(usageRollupDays, now)
	startDate := points[0].Date
	endDate := points[len(points)-1].Date
	from24h := now - 86400

	// Aggregate only the hot buckets first (typically dozens to hundreds) so we
	// know the earliest calendar day touched by any hot bucket.
	hotDailyCap := min(len(hotBuckets), 256)
	hotDailyRows := make([]UsageRollupRow, 0, hotDailyCap)
	hotDailyIdx := make(map[usageRollupKey]int, hotDailyCap)
	last24hRows := make([]UsageRollupRow, 0, 64)
	last24hIdx := make(map[usageRollupKey]int, 64)
	hotMinDay := ""

	for _, b := range hotBuckets {
		if b == nil || b.TS <= 0 {
			continue
		}
		kind := b.Kind
		model := b.Model
		provider := rollupProviderFor(kind, b.Provider, model)
		repo := b.Repo
		if model == "" {
			model = "unknown"
		}
		if repo == "" {
			repo = "unknown"
		}
		idx := dayIndexForTS(b.TS, bounds)
		var dayStr string
		if idx >= 0 {
			dayStr = points[idx].Date
			if hotMinDay == "" || dayStr < hotMinDay {
				hotMinDay = dayStr
			}
			addBucketToRollupSlice(&hotDailyRows, hotDailyIdx, usageRollupKey{day: dayStr, kind: kind, provider: provider, model: model, repo: repo}, b)
		}
		if b.TS+usageBucketSec > from24h {
			if dayStr == "" {
				dayStr = time.Unix(b.TS, 0).Local().Format("2006-01-02")
			}
			addBucketToRollupSlice(&last24hRows, last24hIdx, usageRollupKey{day: dayStr, kind: kind, provider: provider, model: model, repo: repo}, b)
		}
	}

	// coldDaily is already sorted by (Day, Kind, Provider, Model, Repo).
	// Binary-search for [lo, hi) within [startDate, endDate], and split at
	// hotMinDay: every cold row with Day < hotMinDay is strictly disjoint from
	// all hot buckets and can be copied directly with zero hashing or sorting!
	lo := sort.Search(len(coldDaily), func(i int) bool { return coldDaily[i].Day >= startDate })
	hi := sort.Search(len(coldDaily), func(i int) bool { return coldDaily[i].Day > endDate })
	if hi < lo {
		hi = lo
	}
	split := hi
	if hotMinDay != "" {
		split = lo + sort.Search(hi-lo, func(i int) bool { return coldDaily[lo+i].Day >= hotMinDay })
	}

	// Merge only the small overlapping tail coldDaily[split:hi] with hotDailyRows.
	for i := split; i < hi; i++ {
		mergeRowToRollupSlice(&hotDailyRows, hotDailyIdx, coldDaily[i])
	}
	sortRollupRows(hotDailyRows)

	prefixLen := split - lo
	var daily []UsageRollupRow
	if prefixLen+len(hotDailyRows) > 0 {
		daily = make([]UsageRollupRow, prefixLen+len(hotDailyRows))
		copy(daily[:prefixLen], coldDaily[lo:split])
		copy(daily[prefixLen:], hotDailyRows)
	}

	return UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now,
		Host:        strings.TrimSpace(host),
		Daily:       daily,
		Last24h:     sortRollupRows(last24hRows),
	}
}

type coldRollupCache struct {
	valid       bool
	cutoff      int64
	coldSize    int64
	coldMtime   int64
	tzLocation  string
	tzName      string
	tzOffset    int
	coldMinOff  int
	coldMaxOff  int
	windowStart string
	pricesID    string
	rows        []UsageRollupRow
}

type coldRollupSidecar struct {
	Version     int              `json:"version"`
	Cutoff      int64            `json:"cutoff"`
	ColdSize    int64            `json:"cold_size"`
	ColdMtime   int64            `json:"cold_mtime"`
	TZLocation  string           `json:"tz_location"`
	TZName      string           `json:"tz_name"`
	TZOffset    int              `json:"tz_offset"`
	ColdMinOff  int              `json:"cold_min_off"`
	ColdMaxOff  int              `json:"cold_max_off"`
	WindowStart string           `json:"window_start"`
	PricesID    string           `json:"prices_id"`
	Daily       []UsageRollupRow `json:"daily"`
}

func usageColdRollupPathForState(statePath string) string {
	if strings.TrimSpace(statePath) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(statePath), "usage-cold-rollup.json")
}

func currentColdRollupTZKey(now, coldMinTS, coldCutoff int64) (tzLoc, tzName string, tzOff, minOff, maxOff int, winStart string) {
	loc := time.Unix(now, 0).Local().Location()
	tzLoc = loc.String()
	tzName, tzOff = time.Unix(now, 0).Local().Zone()
	if coldMinTS > 0 {
		_, minOff = time.Unix(coldMinTS, 0).Local().Zone()
	}
	if coldCutoff > 0 {
		_, maxOff = time.Unix(coldCutoff, 0).Local().Zone()
	}
	winStart = localDayStart(now, 1-usageRollupDays).Format("2006-01-02")
	return tzLoc, tzName, tzOff, minOff, maxOff, winStart
}

func (c *coldRollupCache) matches(cutoff int64, coldInfo os.FileInfo, pricesID, tzLoc, tzName string, tzOff, minOff, maxOff int, curWinStart string) bool {
	if !c.valid || cutoff <= 0 || c.cutoff != cutoff || c.pricesID != pricesID ||
		c.tzLocation != tzLoc || c.tzName != tzName || c.tzOffset != tzOff ||
		c.coldMinOff != minOff || c.coldMaxOff != maxOff ||
		c.windowStart == "" || c.windowStart > curWinStart {
		return false
	}
	if coldInfo == nil {
		return false
	}
	if c.coldSize != coldInfo.Size() || c.coldMtime != coldInfo.ModTime().UnixNano() {
		return false
	}
	return true
}

func loadColdRollupSidecar(statePath string, cutoff int64, coldInfo os.FileInfo, pricesID, tzLoc, tzName string, tzOff, minOff, maxOff int, curWinStart string) (coldRollupCache, bool) {
	if statePath == "" || coldInfo == nil || cutoff <= 0 {
		return coldRollupCache{}, false
	}
	raw, err := os.ReadFile(usageColdRollupPathForState(statePath))
	if err != nil {
		return coldRollupCache{}, false
	}
	var sc coldRollupSidecar
	if json.Unmarshal(raw, &sc) != nil || sc.Version != usageRollupVersion {
		return coldRollupCache{}, false
	}
	c := coldRollupCache{
		valid:       true,
		cutoff:      sc.Cutoff,
		coldSize:    sc.ColdSize,
		coldMtime:   sc.ColdMtime,
		tzLocation:  sc.TZLocation,
		tzName:      sc.TZName,
		tzOffset:    sc.TZOffset,
		coldMinOff:  sc.ColdMinOff,
		coldMaxOff:  sc.ColdMaxOff,
		windowStart: sc.WindowStart,
		pricesID:    sc.PricesID,
		rows:        sc.Daily,
	}
	if !c.matches(cutoff, coldInfo, pricesID, tzLoc, tzName, tzOff, minOff, maxOff, curWinStart) {
		return coldRollupCache{}, false
	}
	return c, true
}

func saveColdRollupSidecar(statePath string, c coldRollupCache) {
	if statePath == "" || !c.valid || c.cutoff <= 0 || c.coldSize <= 0 || c.coldMtime == 0 {
		return
	}
	sc := coldRollupSidecar{
		Version:     usageRollupVersion,
		Cutoff:      c.cutoff,
		ColdSize:    c.coldSize,
		ColdMtime:   c.coldMtime,
		TZLocation:  c.tzLocation,
		TZName:      c.tzName,
		TZOffset:    c.tzOffset,
		ColdMinOff:  c.coldMinOff,
		ColdMaxOff:  c.coldMaxOff,
		WindowStart: c.windowStart,
		PricesID:    c.pricesID,
		Daily:       c.rows,
	}
	if raw, err := json.Marshal(sc); err == nil {
		_ = atomicWriteFile(usageColdRollupPathForState(statePath), raw, 0o600)
	}
}

// rollupGroupKey maps one rollup row to its group key for a grouping.
func rollupGroupKey(hostLabel string, row UsageRollupRow, by, todayStr string) string {
	switch by {
	case "model":
		return row.Model
	case "provider":
		return providerGroupKey(row.Kind, row.Provider, row.Model)
	case "repo":
		return row.Repo
	case "day":
		if row.Day == "" {
			return todayStr
		}
		return row.Day
	case "host":
		if hostLabel == "" {
			return "local"
		}
		return hostLabel
	default:
		return row.Kind
	}
}

// queryRollupFiltered implements QueryRollup and QueryRollupDetail with an
// optional row filter and grouping function.
func queryRollupFiltered(rollups []UsageRollup, sinceSec float64, by, agentFilter string, now int64,
	include func(hostLabel string, row UsageRollupRow, today string) bool,
	keyOf func(hostLabel string, row UsageRollupRow, today string) string) UsageReport {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if sinceSec <= 0 {
		sinceSec = 7 * 86400
	}
	by = strings.ToLower(strings.TrimSpace(by))
	if by == "" {
		by = "agent"
	}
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

	type acc struct {
		input      int64
		output     int64
		cacheRead  int64
		cacheWrite int64
		reasoning  int64
		turns      int64
		cost       float64
		hasCost    bool
		unpriced   bool
		hosts      map[string]struct{}
	}
	groups := make(map[string]*acc, 16)
	var totals acc
	unpricedModels := map[string]bool{}
	var scannedAt int64

	addRow := func(hostLabel string, row UsageRollupRow) {
		if filterAgent != "" && !strings.EqualFold(row.Kind, filterAgent) {
			return
		}
		if include != nil && !include(hostLabel, row, todayStr) {
			return
		}
		key := keyOf(hostLabel, row, todayStr)
		g := groups[key]
		if g == nil {
			g = &acc{}
			groups[key] = g
		}
		if hostLabel != "" {
			if g.hosts == nil {
				g.hosts = map[string]struct{}{}
			}
			g.hosts[hostLabel] = struct{}{}
			if totals.hosts == nil {
				totals.hosts = map[string]struct{}{}
			}
			totals.hosts[hostLabel] = struct{}{}
		}
		g.input += row.Input
		g.output += row.Output
		g.cacheRead += row.CacheRead
		g.cacheWrite += row.CacheWrite
		g.reasoning += row.Reasoning
		g.turns += row.Turns

		totals.input += row.Input
		totals.output += row.Output
		totals.cacheRead += row.CacheRead
		totals.cacheWrite += row.CacheWrite
		totals.reasoning += row.Reasoning
		totals.turns += row.Turns

		if row.HasCost && !math.IsNaN(row.Cost) && !math.IsInf(row.Cost, 0) {
			g.cost += row.Cost
			g.hasCost = true
			totals.cost += row.Cost
			totals.hasCost = true
		}
		if row.Unpriced || (!row.HasCost && row.Total() > 0) {
			g.unpriced = true
			totals.unpriced = true
			if row.Model != "" && row.Model != "unknown" {
				unpricedModels[row.Model] = true
			}
		}
	}

	for i := range rollups {
		r := &rollups[i]
		if r.GeneratedAt > scannedAt {
			scannedAt = r.GeneratedAt
		}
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

	toRow := func(key string, a *acc) UsageRow {
		var costPtr, tokCostPtr *float64
		if a.hasCost {
			c := a.cost
			c2 := a.cost
			costPtr = &c
			tokCostPtr = &c2
		}
		var hosts []string
		if len(a.hosts) > 0 {
			hosts = make([]string, 0, len(a.hosts))
			for h := range a.hosts {
				hosts = append(hosts, h)
			}
			sort.Strings(hosts)
		}
		return UsageRow{
			Key:          key,
			Input:        a.input,
			Output:       a.output,
			CacheRead:    a.cacheRead,
			CacheWrite:   a.cacheWrite,
			Reasoning:    a.reasoning,
			Total:        a.input + a.output + a.cacheRead + a.cacheWrite,
			Turns:        a.turns,
			Cost:         costPtr,
			TokenCostUSD: tokCostPtr,
			Unpriced:     a.unpriced,
			Hosts:        hosts,
		}
	}

	rows := make([]UsageRow, 0, len(groups))
	for k, a := range groups {
		rows = append(rows, toRow(k, a))
	}
	if by == "day" {
		sort.Slice(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
	} else {
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Total != rows[j].Total {
				return rows[i].Total > rows[j].Total
			}
			return rows[i].Key < rows[j].Key
		})
	}

	unpriced := make([]string, 0, len(unpricedModels))
	for m := range unpricedModels {
		unpriced = append(unpriced, m)
	}
	sort.Strings(unpriced)

	return UsageReport{
		SinceSec:       sinceSec,
		By:             by,
		AgentFilter:    filterAgent,
		Rows:           rows,
		Totals:         toRow("total", &totals),
		UnpricedModels: unpriced,
		ScannedAt:      scannedAt,
	}
}

// QueryRollup computes a UsageReport across one or more host rollups for any
// grouping ("agent", "provider", "model", "repo", "day", "host") and optional
// agentFilter. For 24h windows (sinceSec == 86400), it uses the exact
// rolling-24h Last24h slice; for multi-day windows (> 86400s), it aggregates
// local calendar-day Daily rows covering ceil(sinceSec/86400) calendar days
// ending today (matching BuildDailySeries/BuildProviderAnalytics). Callers
// needing sub-24h windows (< 86400s) should query UsageTracker.Query directly.
func QueryRollup(rollups []UsageRollup, sinceSec float64, by, agentFilter string, now int64) UsageReport {
	return queryRollupFiltered(rollups, sinceSec, by, agentFilter, now, nil,
		func(host string, row UsageRollupRow, today string) string {
			return rollupGroupKey(host, row, strings.ToLower(strings.TrimSpace(by)), today)
		})
}

// QueryRollupDetail returns a breakdown of the selected row (by, key) along
// another grouping detailBy, over the same window/filter as the current view.
func QueryRollupDetail(rollups []UsageRollup, sinceSec float64, by, key, agentFilter, detailBy string, now int64) UsageReport {
	by = strings.ToLower(strings.TrimSpace(by))
	detailBy = strings.ToLower(strings.TrimSpace(detailBy))
	include := func(host string, row UsageRollupRow, today string) bool {
		return rollupGroupKey(host, row, by, today) == key
	}
	keyOf := func(host string, row UsageRollupRow, today string) string {
		return rollupGroupKey(host, row, detailBy, today)
	}
	return queryRollupFiltered(rollups, sinceSec, detailBy, agentFilter, now, include, keyOf)
}

// BuildDailySeriesFromRollups computes a full ProviderAnalyticsSummary
// (contiguous Daily points with exact fleet-wide per-day TopModel,
// TopModelTokens, TopModelCost, plus Window30dTokens/Cost/HasCost, overall
// TopModel, Today, and TopProjects) across one or more host rollups.
func BuildDailySeriesFromRollups(rollups []UsageRollup, agentFilter string, days int, now int64) ProviderAnalyticsSummary {
	if days <= 0 {
		days = defaultAnalyticsDays
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	normProv := strings.ToLower(strings.TrimSpace(agentFilter))
	points, dateIdx := makeContiguousDays(days, now)
	startDate := points[0].Date
	endDate := points[len(points)-1].Date

	dayModels := make([]modelCounter, len(points))
	var modelsAll modelCounter
	projects := map[string]projAccum{}
	var winTokens int64
	var winCost float64
	winHasCost := false

	for i := range rollups {
		daily := rollups[i].Daily
		for j := range daily {
			row := daily[j]
			if row.Day < startDate || row.Day > endDate {
				continue
			}
			if !matchProviderKind(normProv, row.Kind) {
				continue
			}
			idx, ok := dateIdx[row.Day]
			if !ok {
				continue
			}
			tok := row.Total()
			p := &points[idx]
			p.Tokens += tok
			p.Turns += row.Turns
			winTokens += tok

			var c float64
			hasC := false
			if row.HasCost && !math.IsNaN(row.Cost) && !math.IsInf(row.Cost, 0) {
				c = row.Cost
				hasC = true
				p.Cost += c
				p.HasCost = true
				winCost += c
				winHasCost = true
			}
			if row.Model != "" {
				dayModels[idx].add(row.Model, tok, c, hasC)
				modelsAll.add(row.Model, tok, c, hasC)
			}
			repo := strings.TrimSpace(row.Repo)
			if repo == "" {
				repo = "unknown"
			}
			pa := projects[repo]
			pa.tokens += tok
			pa.turns += row.Turns
			if hasC {
				pa.cost += c
				pa.hasCost = true
			}
			projects[repo] = pa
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
	topModel, _, _ := modelsAll.pickTop()

	topProjects := make([]ProjectUsageRow, 0, len(projects))
	for repo, pa := range projects {
		share := 0.0
		if winTokens > 0 {
			share = round(100.0*float64(pa.tokens)/float64(winTokens), 1)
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
		Provider:         normProv,
		Today:            points[len(points)-1],
		Window30dTokens:  winTokens,
		Window30dCost:    winCost,
		Window30dHasCost: winHasCost,
		TopModel:         topModel,
		Daily:            points,
		TopProjects:      topProjects,
	}
}

// ---------------------------------------------------------------- persistence

func defaultUsageRollupPath() string {
	return filepath.Join(meterStateDir(), "usage-rollup.json")
}

func defaultFleetRollupCachePath() string {
	return filepath.Join(meterStateDir(), "fleet-rollup-cache.json")
}

func usageRollupPathForState(statePath string) string {
	if strings.TrimSpace(statePath) == "" {
		return defaultUsageRollupPath()
	}
	return filepath.Join(filepath.Dir(statePath), "usage-rollup.json")
}

// SaveUsageRollup atomically persists rollup to path (defaulting to
// <stateDir>/usage-rollup.json).
func SaveUsageRollup(path string, rollup UsageRollup) error {
	if strings.TrimSpace(path) == "" {
		path = defaultUsageRollupPath()
	}
	if rollup.Version == 0 {
		rollup.Version = usageRollupVersion
	}
	data, err := json.Marshal(rollup)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0o600)
}

// LoadUsageRollup reads and validates a persisted UsageRollup from path
// (defaulting to <stateDir>/usage-rollup.json).
func LoadUsageRollup(path string) (UsageRollup, bool) {
	if strings.TrimSpace(path) == "" {
		path = defaultUsageRollupPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return UsageRollup{}, false
	}
	var r UsageRollup
	if err := json.Unmarshal(data, &r); err != nil || r.Version != usageRollupVersion {
		return UsageRollup{}, false
	}
	return r, true
}

// SaveFleetRollupCache atomically persists per-host rollups to path
// (defaulting to <stateDir>/fleet-rollup-cache.json).
func SaveFleetRollupCache(path string, cache FleetRollupCacheFile) error {
	if strings.TrimSpace(path) == "" {
		path = defaultFleetRollupCachePath()
	}
	if cache.Version == 0 {
		cache.Version = fleetRollupCacheVersion
	}
	if cache.Hosts == nil {
		cache.Hosts = map[string]UsageRollup{}
	}
	data, err := json.Marshal(cache)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0o600)
}

// LoadFleetRollupCache reads and validates persisted per-host rollups from
// path (defaulting to <stateDir>/fleet-rollup-cache.json).
func LoadFleetRollupCache(path string) (FleetRollupCacheFile, bool) {
	if strings.TrimSpace(path) == "" {
		path = defaultFleetRollupCachePath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return FleetRollupCacheFile{}, false
	}
	var c FleetRollupCacheFile
	if err := json.Unmarshal(data, &c); err != nil || c.Version != fleetRollupCacheVersion {
		return FleetRollupCacheFile{}, false
	}
	if c.Hosts == nil {
		c.Hosts = map[string]UsageRollup{}
	}
	return c, true
}

// RollupListForHosts selects the deduplicated list of UsageRollups matching
// hosts (when fleetEnabled is true) or just localRollup (when fleetEnabled is
// false). Local machine data is never double-counted and never leaks into
// remote-only host lists.
func RollupListForHosts(localRollup *UsageRollup, peerRollups map[string]UsageRollup, hosts []string, fleetEnabled bool) []UsageRollup {
	if !fleetEnabled {
		if localRollup == nil {
			return nil
		}
		return []UsageRollup{*localRollup}
	}
	if len(hosts) == 0 {
		hosts = []string{"local"}
	}
	var out []UsageRollup
	addedLocal := false
	seenRemote := map[string]bool{}
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if isLocalFleetTarget(h) {
			if !addedLocal && localRollup != nil {
				out = append(out, *localRollup)
				addedLocal = true
			}
			continue
		}
		lk := strings.ToLower(shortFleetHost(h))
		if lk == "" {
			lk = strings.ToLower(h)
		}
		if seenRemote[lk] {
			continue
		}
		seenRemote[lk] = true
		if r, ok := lookupPeerRollup(peerRollups, h); ok {
			out = append(out, r)
		}
	}
	return out
}

func lookupPeerRollup(peerRollups map[string]UsageRollup, host string) (UsageRollup, bool) {
	if len(peerRollups) == 0 {
		return UsageRollup{}, false
	}
	if r, ok := peerRollups[host]; ok && r.Version == usageRollupVersion {
		return r, true
	}
	for k, r := range peerRollups {
		if r.Version != usageRollupVersion {
			continue
		}
		if fleetHostsMatch(k, host) {
			return r, true
		}
	}
	return UsageRollup{}, false
}

// peekUsageRollupHeader checks version and generated_at from the first 512 bytes
// (plus verifying the closing '}' at EOF) without reading or unmarshaling a
// multi-megabyte usage-rollup.json file.
func peekUsageRollupHeader(path string) (UsageRollup, bool) {
	if strings.TrimSpace(path) == "" {
		path = defaultUsageRollupPath()
	}
	f, err := os.Open(path)
	if err != nil {
		return UsageRollup{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() < 2 {
		return UsageRollup{}, false
	}
	// Small files: full LoadUsageRollup is already <100us and validates all JSON.
	if info.Size() <= 4096 {
		return LoadUsageRollup(path)
	}
	var head [512]byte
	hn, _ := f.ReadAt(head[:], 0)
	if hn < 2 {
		return UsageRollup{}, false
	}
	var tail [32]byte
	tn := int(min(info.Size(), int64(len(tail))))
	if rn, _ := f.ReadAt(tail[:tn], info.Size()-int64(tn)); rn <= 0 {
		return UsageRollup{}, false
	} else {
		trimmedTail := strings.TrimSpace(string(tail[:rn]))
		if !strings.HasSuffix(trimmedTail, "}") {
			return UsageRollup{}, false
		}
	}
	s := strings.TrimSpace(string(head[:hn]))
	if !strings.HasPrefix(s, `{"version":`) {
		return LoadUsageRollup(path)
	}
	// Parse "version" and "generated_at" directly from the header prefix.
	rest := strings.TrimPrefix(s, `{"version":`)
	vi := 0
	for vi < len(rest) && rest[vi] >= '0' && rest[vi] <= '9' {
		vi++
	}
	if vi == 0 {
		return UsageRollup{}, false
	}
	var ver int
	for _, ch := range rest[:vi] {
		ver = ver*10 + int(ch-'0')
	}
	if ver != usageRollupVersion {
		return UsageRollup{}, false
	}
	const genKey = `"generated_at":`
	gIdx := strings.Index(rest[vi:], genKey)
	if gIdx < 0 {
		return LoadUsageRollup(path)
	}
	gRest := rest[vi+gIdx+len(genKey):]
	gi := 0
	for gi < len(gRest) && gRest[gi] >= '0' && gRest[gi] <= '9' {
		gi++
	}
	if gi == 0 {
		return UsageRollup{}, false
	}
	var genAt int64
	for _, ch := range gRest[:gi] {
		genAt = genAt*10 + int64(ch-'0')
	}
	return UsageRollup{Version: ver, GeneratedAt: genAt}, true
}

func isRollupFreshOnDisk(rollupPath, usagePath string, r UsageRollup, now int64) bool {
	if r.Version != usageRollupVersion || r.GeneratedAt <= 0 {
		return false
	}
	if now-r.GeneratedAt > 60 {
		return false
	}
	rInfo, rErr := os.Stat(rollupPath)
	if rErr != nil {
		return false
	}
	if usagePath != "" {
		if uInfo, uErr := os.Stat(usagePath); uErr == nil && uInfo.ModTime().After(rInfo.ModTime()) {
			return false
		}
		if coldPath := usageColdPathForState(usagePath); coldPath != "" {
			if cInfo, cErr := os.Stat(coldPath); cErr == nil && cInfo.ModTime().After(rInfo.ModTime()) {
				return false
			}
		}
		if catInfo, catErr := os.Stat(filepath.Join(filepath.Dir(usagePath), "prices_catalog.json")); catErr == nil && catInfo.ModTime().After(rInfo.ModTime()) {
			return false
		}
	}
	return true
}

func cmdUsageRollup(a *Args) error {
	now := int64(nowFn())
	rollupPath := defaultUsageRollupPath()
	usagePath := filepath.Join(meterStateDir(), "usage.json")

	var rollup UsageRollup
	haveRollup := false

	if !a.Local {
		catalogPath := filepath.Join(filepath.Dir(usagePath), "prices_catalog.json")
		if r, ok := LoadUsageRollup(rollupPath); ok && isRollupFreshOnDisk(rollupPath, usagePath, r, now) &&
			(r.PricesID == "" || r.PricesID == currentPriceTableID("", catalogPath)) {
			rollup = r
			haveRollup = true
		}
		if !haveRollup {
			if resp, err := callFn(map[string]any{"op": "usage", "rollup": true}, "", 0, false); err == nil && resp["error"] == nil {
				if raw, err := json.Marshal(resp); err == nil {
					var r UsageRollup
					if json.Unmarshal(raw, &r) == nil && r.Version == usageRollupVersion {
						rollup = r
						haveRollup = true
						_ = SaveUsageRollup(rollupPath, r)
					}
				}
			}
		}
	}

	if !haveRollup {
		tr := newUsageTracker(UsageOptions{})
		tr.Scan(now)
		rollup = tr.Rollup(LocalHostLabel(), now)
		rollup.PricesID = firstNonEmpty(tr.pricesID, tr.state.Prices)
		_ = SaveUsageRollup(usageRollupPathForState(tr.opts.StatePath), rollup)
	}

	if a.JSON {
		raw, err := json.Marshal(rollup)
		if err != nil {
			return err
		}
		out("%s", string(raw))
		return nil
	}

	since := 7 * 86400.0
	if a.Since != nil {
		since = *a.Since
	}
	by := a.UsageBy
	if by == "" {
		by = "agent"
	}
	rep := QueryRollup([]UsageRollup{rollup}, since, by, a.FilterAgent, now)
	printUsageReport(&rep, false, false)
	out("rollup: host=%s daily_rows=%d last_24h_rows=%d generated_at=%d",
		rollup.Host, len(rollup.Daily), len(rollup.Last24h), rollup.GeneratedAt)
	return nil
}
