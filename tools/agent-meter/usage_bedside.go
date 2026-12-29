package meter

// Read-only loader and comparator for bedside's coding-agent usage dataset
// (~/.local/state/bedside/agents/{days,state,journal}, format "bedside-agents 3").
//
// This lets agent-coord:
//   - merge historical 15-minute UTC buckets from bedside (including older days
//     whose raw agent logs were already rotated/pruned) without double-counting;
//   - compare agent-coord's own parsed totals against bedside's dataset side by
//     side when validating a migration from bedside to agent-coord.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// BedsideDataset holds 15-minute UTC usage buckets read from bedside's agents/
// store (days + state + matching-generation journal).
type BedsideDataset struct {
	Dir           string                  `json:"dir"`
	FilesRead     []string                `json:"files_read"`
	Generation    int64                   `json:"generation"`
	Buckets       map[string]*UsageBucket `json:"-"`
	BucketCount   int                     `json:"bucket_count"`
	ApproxBuckets int                     `json:"approx_buckets"`
	OldestTS      int64                   `json:"oldest_ts,omitempty"`
	NewestTS      int64                   `json:"newest_ts,omitempty"`
}

// BedsideCompareRow compares agent-coord's own totals with bedside's dataset
// for one agent kind.
type BedsideCompareRow struct {
	Agent        string   `json:"agent"`
	CoordTotal   int64    `json:"coord_total"`
	BedsideTotal int64    `json:"bedside_total"`
	DeltaPct     *float64 `json:"delta_pct,omitempty"`
	CoordCost    *float64 `json:"coord_cost,omitempty"`
	BedsideCost  *float64 `json:"bedside_cost,omitempty"`
}

func defaultBedsideAgentsDir(override string) string {
	if strings.TrimSpace(override) != "" {
		p := expandUser(strings.TrimSpace(override))
		if _, err := os.Stat(filepath.Join(p, "agents")); err == nil {
			return filepath.Join(p, "agents")
		}
		return p
	}
	if env := strings.TrimSpace(os.Getenv("BEDSIDE_DATA_DIR")); env != "" {
		return filepath.Join(expandUser(env), "agents")
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = stateHome()
	}
	return filepath.Join(base, "bedside", "agents")
}

// readBedsideDataset reads bedside's days, state, and journal files (read-only)
// into 15-minute UTC UsageBuckets keyed identically to agent-coord's tracker.
func readBedsideDataset(dir string) (*BedsideDataset, error) {
	if dir == "" {
		return nil, fmt.Errorf("bedside dataset directory is empty")
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("bedside dataset not found at %s", dir)
	}
	ds := &BedsideDataset{
		Dir:     dir,
		Buckets: map[string]*UsageBucket{},
	}

	// Track per-raw-bedside-key buckets first so journal updates cleanly
	// overwrite state rows for the exact same (bucket, kind, model, repoPath),
	// before normalizing repoPath to repoLabel.
	rawBuckets := map[string]*UsageBucket{}
	approxKeys := map[string]bool{}

	parseFile := func(name string, requireGen *int64) (int64, bool) {
		p := filepath.Join(dir, name)
		f, err := os.Open(p)
		if err != nil {
			return 0, false
		}
		defer f.Close()

		var gen int64
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		first := true
		for sc.Scan() {
			line := sc.Text()
			if first {
				first = false
				if !strings.HasPrefix(line, "bedside-agents ") {
					return 0, false
				}
				continue
			}
			if strings.HasPrefix(line, "G\t") {
				parts := strings.Split(line, "\t")
				if len(parts) >= 2 {
					gen, _ = strconv.ParseInt(parts[1], 10, 64)
					if requireGen != nil && *requireGen > 0 && gen != *requireGen {
						return gen, false // stale journal from an older compaction
					}
				}
				continue
			}
			if !strings.HasPrefix(line, "B\t") {
				continue
			}
			rawKey, b, approx, ok := parseBedsideBucketLine(line)
			if !ok {
				continue
			}
			rawBuckets[rawKey] = b
			if approx {
				approxKeys[rawKey] = true
			} else {
				delete(approxKeys, rawKey)
			}
		}
		ds.FilesRead = append(ds.FilesRead, name)
		return gen, true
	}

	_, _ = parseFile("days", nil)
	gen, okState := parseFile("state", nil)
	if okState {
		ds.Generation = gen
	}
	if gen > 0 {
		_, _ = parseFile("journal", &gen)
	} else {
		_, _ = parseFile("journal", nil)
	}

	// Fold rawBuckets into normalized (ts, kind, model, repoLabel) buckets.
	for rk, b := range rawBuckets {
		k := bucketKey(b.TS, b.Kind, b.Model, b.Repo)
		dst := ds.Buckets[k]
		if dst == nil {
			cp := *b
			ds.Buckets[k] = &cp
		} else {
			dst.Usage.Add(b.Usage)
		}
		if approxKeys[rk] {
			ds.ApproxBuckets++
		}
		if ds.OldestTS == 0 || b.TS < ds.OldestTS {
			ds.OldestTS = b.TS
		}
		if b.TS > ds.NewestTS {
			ds.NewestTS = b.TS
		}
	}
	ds.BucketCount = len(ds.Buckets)
	return ds, nil
}

// parseBedsideBucketLine parses one bedside v3 "B\t..." row:
// B  bucket  kind  "model"  "repo"  in  out  cache_r  cache_w  reason  cost  reqs  sessions  active_min  approx
func parseBedsideBucketLine(line string) (rawKey string, b *UsageBucket, approx bool, ok bool) {
	f := strings.Split(line, "\t")
	if len(f) < 12 || f[0] != "B" {
		return "", nil, false, false
	}
	ts, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil || ts <= 0 || ts%usageBucketSec != 0 {
		return "", nil, false, false
	}
	kind := strings.TrimSpace(f[2])
	if kind == "" {
		return "", nil, false, false
	}
	unquote := func(s string) string {
		var out string
		if json.Unmarshal([]byte(s), &out) == nil {
			return out
		}
		return strings.Trim(s, `"`)
	}
	model := unquote(f[3])
	if model == "" {
		model = "unknown"
	}
	repoPath := unquote(f[4])
	parseI := func(s string) int64 {
		v, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		return max(0, v)
	}
	us := TokenUsage{
		Input:      parseI(f[5]),
		Output:     parseI(f[6]),
		CacheRead:  parseI(f[7]),
		CacheWrite: parseI(f[8]),
		Reasoning:  parseI(f[9]),
		Turns:      parseI(f[11]),
	}
	if f[10] != "-" && f[10] != "" {
		if c, err := strconv.ParseFloat(f[10], 64); err == nil && !math.IsNaN(c) && !math.IsInf(c, 0) && c >= 0 {
			us.Cost = &c
		}
	}
	if len(f) >= 15 && strings.TrimSpace(f[14]) == "1" {
		approx = true
	}
	rawKey = fmt.Sprintf("%d|%s|%s|%s", ts, kind, model, repoPath)
	return rawKey, &UsageBucket{
		TS:    ts,
		Kind:  kind,
		Model: model,
		Repo:  repoLabel(repoPath),
		Usage: us,
	}, approx, true
}

// mergeBedsideBuckets overlays historical bedside buckets onto own without
// double-counting: missing buckets are added, and overlapping buckets keep
// whichever side recorded higher token counts.
func mergeBedsideBuckets(own map[string]*UsageBucket, ds *BedsideDataset) int {
	if ds == nil || len(ds.Buckets) == 0 {
		return 0
	}
	baseKey := func(b *UsageBucket) string {
		return fmt.Sprintf("%d|%s|%s|%s", b.TS, b.Kind, b.Model, b.Repo)
	}
	ownByBase := make(map[string][]string, len(own))
	for _, k := range sortedKeys(own) {
		if b := own[k]; b != nil {
			bk := baseKey(b)
			ownByBase[bk] = append(ownByBase[bk], k)
		}
	}
	merged := 0
	for _, k := range sortedKeys(ds.Buckets) {
		bb := ds.Buckets[k]
		if bb == nil {
			continue
		}
		bk := baseKey(bb)
		ownKeys := ownByBase[bk]
		if len(ownKeys) == 0 {
			cp := *bb
			if bb.Usage.Cost != nil {
				c := *bb.Usage.Cost
				cp.Usage.Cost = &c
			}
			own[k] = &cp
			ownByBase[bk] = []string{k}
			merged++
			continue
		}
		var ownSum TokenUsage
		for _, okKey := range ownKeys {
			if cur := own[okKey]; cur != nil {
				ownSum.Add(cur.Usage)
			}
		}
		if bb.Usage.Total() <= ownSum.Total() {
			continue
		}
		if len(ownKeys) == 1 {
			cur := own[ownKeys[0]]
			// Historical bedside rows predate provider tracking; keep the
			// local bucket's provider while retaining the larger bedside count.
			us := bb.Usage
			if bb.Usage.Cost != nil {
				c := *bb.Usage.Cost
				us.Cost = &c
			}
			cur.Usage = us
			merged++
			continue
		}
		// Multiple provider buckets exist locally for this (TS, Kind, Model, Repo):
		// add only the non-negative delta so we do not double-count.
		delta := TokenUsage{
			Input:      max(0, bb.Usage.Input-ownSum.Input),
			Output:     max(0, bb.Usage.Output-ownSum.Output),
			CacheRead:  max(0, bb.Usage.CacheRead-ownSum.CacheRead),
			CacheWrite: max(0, bb.Usage.CacheWrite-ownSum.CacheWrite),
			Reasoning:  max(0, bb.Usage.Reasoning-ownSum.Reasoning),
			Turns:      max(0, bb.Usage.Turns-ownSum.Turns),
		}
		if bb.Usage.Cost != nil {
			ownCost := 0.0
			if ownSum.Cost != nil {
				ownCost = *ownSum.Cost
			}
			if diff := *bb.Usage.Cost - ownCost; diff > 0 {
				delta.Cost = optCost(diff, true)
			}
		}
		if delta.Total() > 0 || (delta.Cost != nil && *delta.Cost > 0) {
			if cur := own[k]; cur != nil {
				cur.Usage.Add(delta)
			} else {
				cp := *bb
				cp.Usage = delta
				own[k] = &cp
				ownByBase[bk] = append(ownByBase[bk], k)
			}
			merged++
		}
	}
	return merged
}

// queryBedsideBuckets runs the same UsageTracker.Query aggregation directly
// against a BedsideDataset.
func queryBedsideBuckets(ds *BedsideDataset, sinceSec float64, by, filterAgent string, now int64) UsageReport {
	tr := &UsageTracker{
		state:  emptyUsageState(),
		loaded: true,
	}
	if ds != nil {
		tr.state.Buckets = ds.Buckets
	}
	return tr.Query(sinceSec, by, filterAgent, false, now)
}

func compareBedsideReports(own, bed UsageReport) []BedsideCompareRow {
	ownMap := map[string]UsageRow{}
	bedMap := map[string]UsageRow{}
	agents := map[string]bool{}
	for _, r := range own.Rows {
		ownMap[r.Key] = r
		agents[r.Key] = true
	}
	for _, r := range bed.Rows {
		bedMap[r.Key] = r
		agents[r.Key] = true
	}
	keys := make([]string, 0, len(agents))
	for k := range agents {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rows := make([]BedsideCompareRow, 0, len(keys))
	for _, k := range keys {
		o := ownMap[k]
		b := bedMap[k]
		row := BedsideCompareRow{
			Agent:        k,
			CoordTotal:   o.Total,
			BedsideTotal: b.Total,
			CoordCost:    o.Cost,
			BedsideCost:  b.Cost,
		}
		if b.Total > 0 {
			d := round(100.0*float64(o.Total-b.Total)/float64(b.Total), 1)
			row.DeltaPct = &d
		}
		rows = append(rows, row)
	}
	return rows
}
