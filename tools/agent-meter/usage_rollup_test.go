package meter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func rollupApproxEqual(a, b, eps float64) bool {
	return math.Abs(a-b) <= eps
}

func assertUsageRowsEqual(t *testing.T, label string, got, want []UsageRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: row count got %d, want %d\ngot:  %+v\nwant: %+v", label, len(got), len(want), got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Key != w.Key ||
			g.Input != w.Input ||
			g.Output != w.Output ||
			g.CacheRead != w.CacheRead ||
			g.CacheWrite != w.CacheWrite ||
			g.Reasoning != w.Reasoning ||
			g.Total != w.Total ||
			g.Turns != w.Turns ||
			g.Unpriced != w.Unpriced {
			t.Fatalf("%s row[%d] mismatch:\ngot:  %+v\nwant: %+v", label, i, g, w)
		}
		if (g.Cost == nil) != (w.Cost == nil) {
			t.Fatalf("%s row[%d] cost nil mismatch: got %v, want %v", label, i, g.Cost, w.Cost)
		}
		if g.Cost != nil && !rollupApproxEqual(*g.Cost, *w.Cost, 1e-9) {
			t.Fatalf("%s row[%d] cost mismatch: got %.9f, want %.9f", label, i, *g.Cost, *w.Cost)
		}
	}
}

func assertUsageReportEqual(t *testing.T, label string, got, want UsageReport) {
	t.Helper()
	if got.By != want.By || got.AgentFilter != want.AgentFilter || got.SinceSec != want.SinceSec {
		t.Fatalf("%s metadata mismatch: got (by=%q agent=%q since=%.0f), want (by=%q agent=%q since=%.0f)",
			label, got.By, got.AgentFilter, got.SinceSec, want.By, want.AgentFilter, want.SinceSec)
	}
	assertUsageRowsEqual(t, label+" rows", got.Rows, want.Rows)
	assertUsageRowsEqual(t, label+" totals", []UsageRow{got.Totals}, []UsageRow{want.Totals})
	if !reflect.DeepEqual(got.UnpricedModels, want.UnpricedModels) {
		t.Fatalf("%s unpriced models: got %v, want %v", label, got.UnpricedModels, want.UnpricedModels)
	}
}

func makeTestUsageBuckets(now int64) map[string]*UsageBucket {
	nowLocal := time.Unix(now, 0).Local()
	todayMidnight := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, nowLocal.Location())

	buckets := map[string]*UsageBucket{}
	add := func(ts int64, kind, model, repo string, us TokenUsage) {
		bts := ts - (ts % usageBucketSec)
		key := bucketKey(bts, kind, model, repo)
		b := buckets[key]
		if b == nil {
			b = &UsageBucket{TS: bts, Kind: kind, Model: model, Repo: repo}
			buckets[key] = b
		}
		b.Usage.Add(us)
	}

	// Today: 2h ago and 1h ago
	add(now-7200, "claude", "claude-opus-4-6", "agent-coord", TokenUsage{
		Input: 10000, Output: 4000, CacheRead: 50000, CacheWrite: 2000, Turns: 5, Cost: f64ptr(1.25),
	})
	add(now-3600, "claude", "claude-sonnet-4-5", "agent-coord", TokenUsage{
		Input: 8000, Output: 2000, CacheRead: 10000, Turns: 3, Cost: f64ptr(0.45),
	})
	add(now-1800, "codex", "gpt-5.3-codex", "skill-dump", TokenUsage{
		Input: 20000, Output: 6000, Reasoning: 1500, Turns: 4, Cost: f64ptr(0.80),
	})
	// Free ($0.00) priced model — Cost is non-nil 0.0, Unpriced must stay false.
	add(now-2400, "gemini", "gemini-2.5-flash-free", "notes", TokenUsage{
		Input: 3000, Output: 1000, Turns: 2, Cost: f64ptr(0.0),
	})
	// Unpriced model (nil Cost, Total > 0)
	add(now-1200, "agy", "custom-unpriced-v1", "agent-coord", TokenUsage{
		Input: 5000, Output: 1500, Turns: 2,
	})
	// Mixed priced + unpriced in the same (day, kind, model, repo)
	add(now-5400, "copilot", "gpt-4.1", "web-app", TokenUsage{
		Input: 4000, Output: 1000, Turns: 1, Cost: f64ptr(0.12),
	})
	add(now-4500, "copilot", "gpt-4.1", "web-app", TokenUsage{
		Input: 2000, Output: 500, Turns: 1,
	})
	// vscode-copilot and cursor-agent for provider grouping tests
	add(now-6000, "vscode-copilot", "claude-sonnet-4-5", "web-app", TokenUsage{
		Input: 7000, Output: 2000, Turns: 2, Cost: f64ptr(0.30),
	})
	add(now-6600, "cursor", "claude-sonnet-4-5", "mobile", TokenUsage{
		Input: 9000, Output: 3000, Turns: 3, Cost: f64ptr(0.55),
	})
	add(now-6900, "cursor-agent", "gpt-5", "mobile", TokenUsage{
		Input: 11000, Output: 4000, Turns: 4, Cost: f64ptr(0.95),
	})

	// Earlier within 7d (3 days ago, noon local — cleanly inside both rolling 7d and calendar 7d)
	d3 := todayMidnight.AddDate(0, 0, -3).Add(12 * time.Hour).Unix()
	add(d3, "claude", "claude-opus-4-6", "agent-coord", TokenUsage{
		Input: 30000, Output: 12000, CacheRead: 100000, Turns: 10, Cost: f64ptr(4.50),
	})
	add(d3+1800, "codex", "gpt-5.3-codex", "pr-coord", TokenUsage{
		Input: 15000, Output: 5000, Reasoning: 2000, Turns: 6, Cost: f64ptr(0.90),
	})

	// Within 30d but outside 7d (15 days ago, noon local)
	d15 := todayMidnight.AddDate(0, 0, -15).Add(12 * time.Hour).Unix()
	add(d15, "claude", "claude-sonnet-4-5", "pr-coord", TokenUsage{
		Input: 40000, Output: 15000, Turns: 12, Cost: f64ptr(2.20),
	})
	add(d15+900, "agy", "gemini-2.5-pro", "agent-coord", TokenUsage{
		Input: 25000, Output: 8000, Turns: 7, Cost: f64ptr(1.10),
	})

	// Within 365d but outside 30d (120 days ago, noon local)
	d120 := todayMidnight.AddDate(0, 0, -120).Add(12 * time.Hour).Unix()
	add(d120, "codex", "o3-mini", "legacy", TokenUsage{
		Input: 50000, Output: 20000, Turns: 18, Cost: f64ptr(3.75),
	})
	add(d120+900, "agy", "experimental-old", "legacy", TokenUsage{
		Input: 6000, Output: 2000, Turns: 2,
	})

	// Outside 365d (400 days ago) — must be excluded from all windows
	d400 := todayMidnight.AddDate(0, 0, -400).Add(12 * time.Hour).Unix()
	add(d400, "claude", "claude-3-opus", "ancient", TokenUsage{
		Input: 99999, Output: 99999, Turns: 50, Cost: f64ptr(99.0),
	})

	return buckets
}

func TestQueryRollupMatchesTrackerQuery(t *testing.T) {
	t.Parallel()
	// Anchor at local noon so today's buckets stay inside today and multi-day
	// noon buckets sit strictly inside each window boundary.
	nowLocal := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local)
	now := nowLocal.Unix()

	buckets := makeTestUsageBuckets(now)
	tr := newUsageTracker(UsageOptions{
		HomeDir:   t.TempDir(),
		StatePath: filepath.Join(t.TempDir(), "usage.json"),
	})
	tr.loaded = true
	tr.state = emptyUsageState()
	tr.state.Buckets = buckets
	tr.lastScan = now

	rollup := BuildUsageRollup(buckets, "macbook", now)

	windows := []struct {
		name string
		sec  float64
	}{
		{"24h", 86400},
		{"7d", 7 * 86400},
		{"30d", 30 * 86400},
		{"365d", 365 * 86400},
	}
	groupings := []string{"agent", "model", "repo", "day"}
	filters := []string{"", "claude", "codex", "agy", "copilot", "gemini", "nonexistent"}

	for _, w := range windows {
		for _, by := range groupings {
			for _, fa := range filters {
				label := fmt.Sprintf("win=%s by=%s agent=%q", w.name, by, fa)
				want := tr.Query(w.sec, by, fa, false, now)
				got := QueryRollup([]UsageRollup{rollup}, w.sec, by, fa, now)
				assertUsageReportEqual(t, label, got, want)
			}
		}
	}
}

// "7d" is today and the six days before it, whichever code path answers: the
// TUI shows the rollup's number first and a background refresh's after it.
func TestUsageWindowsMeanTheSameDaysInQueryAndRollup(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 15, 0, 0, 0, time.Local).Unix()
	buckets := map[string]*UsageBucket{}
	add := func(day, hour int, tokens int64) {
		ts := time.Date(2026, 6, day, hour, 0, 0, 0, time.Local).Unix()
		buckets[bucketKey(ts, "claude", "claude-opus-4-6", "repo")] = &UsageBucket{
			TS: ts, Kind: "claude", Model: "claude-opus-4-6", Repo: "repo",
			Usage: TokenUsage{Input: tokens, Turns: 1, Cost: f64ptr(0.1)},
		}
	}
	add(15, 9, 1)      // today
	add(9, 2, 10)      // the first of the seven days, over 6 x 24 h ago
	add(8, 20, 100)    // 6 d 19 h ago, but on the day before them
	add(8, 2, 1000)    // over 7 x 24 h ago
	add(14, 10, 10000) // yesterday, over 24 h ago
	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.loaded, tr.state = true, emptyUsageState()
	tr.state.Buckets = buckets
	rollups := []UsageRollup{BuildUsageRollup(buckets, "", now)}
	for _, c := range []struct {
		since float64
		want  int64
	}{
		{86400, 1},
		{36 * 3600, 10001}, // part of a day counts as a day
		{7 * 86400, 10011},
		{8 * 86400, 11111},
	} {
		for _, by := range []string{"agent", "day"} {
			q, r := tr.Query(c.since, by, "", false, now), QueryRollup(rollups, c.since, by, "", now)
			if q.Totals.Total != c.want || r.Totals.Total != c.want || len(q.Rows) != len(r.Rows) {
				t.Errorf("since %.0f by %s: Query %d (%d rows), QueryRollup %d (%d rows), want %d",
					c.since, by, q.Totals.Total, len(q.Rows), r.Totals.Total, len(r.Rows), c.want)
			}
		}
	}
}

func TestQueryRollupRolling24hExact(t *testing.T) {
	t.Parallel()
	// Local time 15:00 on 2026-06-15.
	// Yesterday 14:00 is 25h ago (OUTSIDE rolling 24h).
	// Yesterday 16:00 is 23h ago (INSIDE rolling 24h, yesterday's calendar day).
	// Today 10:00 is 5h ago (INSIDE rolling 24h, today's calendar day).
	nowLocal := time.Date(2026, 6, 15, 15, 0, 0, 0, time.Local)
	now := nowLocal.Unix()

	buckets := map[string]*UsageBucket{}
	add := func(ts int64, kind, model, repo string, in, out int64, cost float64) {
		bts := ts - (ts % usageBucketSec)
		buckets[bucketKey(bts, kind, model, repo)] = &UsageBucket{
			TS:    bts,
			Kind:  kind,
			Model: model,
			Repo:  repo,
			Usage: TokenUsage{Input: in, Output: out, Turns: 1, Cost: f64ptr(cost)},
		}
	}
	add(now-25*3600, "claude", "claude-opus-4-6", "repo-old", 100000, 50000, 10.0)
	add(now-23*3600, "claude", "claude-opus-4-6", "repo-yest", 2000, 1000, 0.20)
	add(now-5*3600, "claude", "claude-opus-4-6", "repo-today", 4000, 2000, 0.40)

	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.loaded = true
	tr.state = emptyUsageState()
	tr.state.Buckets = buckets

	rollup := BuildUsageRollup(buckets, "local", now)

	for _, by := range []string{"agent", "model", "repo", "day"} {
		want := tr.Query(86400, by, "", false, now)
		got := QueryRollup([]UsageRollup{rollup}, 86400, by, "", now)
		assertUsageReportEqual(t, "exact24h/"+by, got, want)
	}
	// Verify the 25h-ago bucket (150k tokens) is excluded and only 9k tokens remain.
	got24 := QueryRollup([]UsageRollup{rollup}, 86400, "agent", "", now)
	if got24.Totals.Total != 9000 {
		t.Fatalf("24h total = %d, want 9000 (25h-ago bucket must be excluded)", got24.Totals.Total)
	}
	// Verify by="day" splits across yesterday (3000) and today (6000).
	gotDay := QueryRollup([]UsageRollup{rollup}, 86400, "day", "", now)
	if len(gotDay.Rows) != 2 {
		t.Fatalf("24h by=day rows = %d, want 2: %+v", len(gotDay.Rows), gotDay.Rows)
	}
	if gotDay.Rows[0].Total != 3000 || gotDay.Rows[1].Total != 6000 {
		t.Fatalf("24h by=day totals = [%d, %d], want [3000, 6000]", gotDay.Rows[0].Total, gotDay.Rows[1].Total)
	}
}

func TestQueryRollupMultiHostMerge(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")
	yest := time.Unix(now, 0).Local().AddDate(0, 0, -1).Format("2006-01-02")

	rA := UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now - 30,
		Host:        "macbook",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 1000, Output: 500, Turns: 2, Cost: 0.50, HasCost: true},
			{Day: yest, Kind: "codex", Model: "gpt-5.3-codex", Repo: "agent-coord", Input: 2000, Output: 1000, Turns: 3, Cost: 0.40, HasCost: true},
		},
		Last24h: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 1000, Output: 500, Turns: 2, Cost: 0.50, HasCost: true},
		},
	}
	rB := UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now - 5,
		Host:        "lin-omarchy",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 3000, Output: 1500, Turns: 4, Cost: 1.50, HasCost: true},
			{Day: today, Kind: "agy", Model: "unpriced-x", Repo: "ml-lab", Input: 5000, Output: 2000, Turns: 5, Unpriced: true},
		},
		Last24h: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 3000, Output: 1500, Turns: 4, Cost: 1.50, HasCost: true},
			{Day: today, Kind: "agy", Model: "unpriced-x", Repo: "ml-lab", Input: 5000, Output: 2000, Turns: 5, Unpriced: true},
		},
	}

	rep := QueryRollup([]UsageRollup{rA, rB}, 7*86400, "agent", "", now)
	if rep.ScannedAt != now-5 {
		t.Fatalf("ScannedAt = %d, want %d", rep.ScannedAt, now-5)
	}
	if len(rep.Rows) != 3 {
		t.Fatalf("rows = %d, want 3: %+v", len(rep.Rows), rep.Rows)
	}
	// Sorted by Total desc: agy (7000), claude (6000), codex (3000)
	if rep.Rows[0].Key != "agy" || rep.Rows[0].Total != 7000 || !rep.Rows[0].Unpriced || rep.Rows[0].Cost != nil {
		t.Fatalf("row[0] unexpected: %+v", rep.Rows[0])
	}
	if rep.Rows[1].Key != "claude" || rep.Rows[1].Total != 6000 || rep.Rows[1].Cost == nil || !rollupApproxEqual(*rep.Rows[1].Cost, 2.00, 1e-9) {
		t.Fatalf("row[1] unexpected: %+v", rep.Rows[1])
	}
	if rep.Rows[2].Key != "codex" || rep.Rows[2].Total != 3000 {
		t.Fatalf("row[2] unexpected: %+v", rep.Rows[2])
	}
	if rep.Totals.Total != 16000 || rep.Totals.Turns != 14 || !rep.Totals.Unpriced || rep.Totals.Cost == nil || !rollupApproxEqual(*rep.Totals.Cost, 2.40, 1e-9) {
		t.Fatalf("totals unexpected: %+v", rep.Totals)
	}
	if !reflect.DeepEqual(rep.UnpricedModels, []string{"unpriced-x"}) {
		t.Fatalf("UnpricedModels = %v, want [unpriced-x]", rep.UnpricedModels)
	}
}

func TestBuildDailySeriesFromRollupsMatchesBuildProviderAnalytics(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	buckets := makeTestUsageBuckets(now)
	rollup := BuildUsageRollup(buckets, "macbook", now)

	for _, prov := range []string{"", "claude", "codex", "copilot", "cursor", "agy"} {
		want := BuildProviderAnalytics(buckets, prov, 0, 0, now)
		got := BuildDailySeriesFromRollups([]UsageRollup{rollup}, prov, 30, now)

		if got.Provider != want.Provider {
			t.Fatalf("prov=%q: Provider got %q, want %q", prov, got.Provider, want.Provider)
		}
		if got.Window30dTokens != want.Window30dTokens ||
			got.Window30dHasCost != want.Window30dHasCost ||
			!rollupApproxEqual(got.Window30dCost, want.Window30dCost, 1e-9) ||
			got.TopModel != want.TopModel {
			t.Fatalf("prov=%q summary mismatch:\ngot:  tok=%d cost=%.6f hasCost=%v top=%q\nwant: tok=%d cost=%.6f hasCost=%v top=%q",
				prov, got.Window30dTokens, got.Window30dCost, got.Window30dHasCost, got.TopModel,
				want.Window30dTokens, want.Window30dCost, want.Window30dHasCost, want.TopModel)
		}
		if len(got.Daily) != len(want.Daily) {
			t.Fatalf("prov=%q daily len: got %d, want %d", prov, len(got.Daily), len(want.Daily))
		}
		for i := range want.Daily {
			g, w := got.Daily[i], want.Daily[i]
			if g.Date != w.Date || g.Tokens != w.Tokens || g.Turns != w.Turns ||
				g.HasCost != w.HasCost || !rollupApproxEqual(g.Cost, w.Cost, 1e-9) ||
				g.TopModel != w.TopModel || g.TopModelTokens != w.TopModelTokens ||
				!rollupApproxEqual(g.TopModelCost, w.TopModelCost, 1e-9) {
				t.Fatalf("prov=%q day[%d] mismatch:\ngot:  %+v\nwant: %+v", prov, i, g, w)
			}
		}
		if got.Today.Date != want.Today.Date || got.Today.Tokens != want.Today.Tokens || got.Today.TopModel != want.Today.TopModel {
			t.Fatalf("prov=%q Today mismatch: got %+v, want %+v", prov, got.Today, want.Today)
		}
		if len(got.TopProjects) != len(want.TopProjects) {
			t.Fatalf("prov=%q TopProjects len: got %d, want %d", prov, len(got.TopProjects), len(want.TopProjects))
		}
		for i := range want.TopProjects {
			gp, wp := got.TopProjects[i], want.TopProjects[i]
			if gp.Repo != wp.Repo || gp.Tokens != wp.Tokens || gp.Turns != wp.Turns ||
				gp.HasCost != wp.HasCost || !rollupApproxEqual(gp.Cost, wp.Cost, 1e-9) ||
				!rollupApproxEqual(gp.SharePct, wp.SharePct, 1e-9) {
				t.Fatalf("prov=%q TopProjects[%d] mismatch: got %+v, want %+v", prov, i, gp, wp)
			}
		}
	}
}

func TestBuildDailySeriesFromRollupsMultiHostTopModel(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")

	// Host A: model-a has 600k tokens ($6).
	// Host B: model-b has 500k tokens ($5).
	// Host C: model-b has 400k tokens ($4).
	// Fleet-wide TopModel MUST be model-b with 900k tokens and $9!
	rA := UsageRollup{
		Version: usageRollupVersion, GeneratedAt: now, Host: "macbook",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "model-a", Repo: "r1", Input: 600000, Turns: 10, Cost: 6.0, HasCost: true},
		},
	}
	rB := UsageRollup{
		Version: usageRollupVersion, GeneratedAt: now, Host: "lin-omarchy",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "model-b", Repo: "r2", Input: 500000, Turns: 8, Cost: 5.0, HasCost: true},
		},
	}
	rC := UsageRollup{
		Version: usageRollupVersion, GeneratedAt: now, Host: "lin-big-omarchy",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "model-b", Repo: "r2", Input: 400000, Turns: 6, Cost: 4.0, HasCost: true},
		},
	}

	anal := BuildDailySeriesFromRollups([]UsageRollup{rA, rB, rC}, "", 30, now)
	if anal.TopModel != "model-b" {
		t.Fatalf("fleet TopModel = %q, want %q", anal.TopModel, "model-b")
	}
	if anal.Window30dTokens != 1500000 || !anal.Window30dHasCost || !rollupApproxEqual(anal.Window30dCost, 15.0, 1e-9) {
		t.Fatalf("fleet 30d totals = (%d, %.2f, %v), want (1500000, 15.00, true)",
			anal.Window30dTokens, anal.Window30dCost, anal.Window30dHasCost)
	}
	td := anal.Today
	if td.TopModel != "model-b" || td.TopModelTokens != 900000 || !rollupApproxEqual(td.TopModelCost, 9.0, 1e-9) {
		t.Fatalf("Today top model = (%q, %d, %.2f), want (model-b, 900000, 9.00)",
			td.TopModel, td.TopModelTokens, td.TopModelCost)
	}
	if len(anal.TopProjects) != 2 || anal.TopProjects[0].Repo != "r2" || anal.TopProjects[0].Tokens != 900000 {
		t.Fatalf("TopProjects unexpected: %+v", anal.TopProjects)
	}
}

func TestUsageRollupAndFleetCachePersistence(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	setConst(t, &StateFile, filepath.Join(tmp, "state", "state.json"))

	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	buckets := makeTestUsageBuckets(now)
	orig := BuildUsageRollup(buckets, "macbook", now)

	// Missing file returns false cleanly.
	if _, ok := LoadUsageRollup(""); ok {
		t.Fatalf("LoadUsageRollup on missing file returned ok=true")
	}

	// Default path round-trip.
	if err := SaveUsageRollup("", orig); err != nil {
		t.Fatalf("SaveUsageRollup: %v", err)
	}
	loaded, ok := LoadUsageRollup("")
	if !ok {
		t.Fatalf("LoadUsageRollup returned ok=false after save")
	}
	if !reflect.DeepEqual(loaded, orig) {
		t.Fatalf("loaded rollup mismatch:\ngot:  %+v\nwant: %+v", loaded, orig)
	}

	// Corrupt JSON and wrong version return ok=false.
	badPath := filepath.Join(tmp, "bad-rollup.json")
	if err := os.WriteFile(badPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := LoadUsageRollup(badPath); ok {
		t.Fatalf("LoadUsageRollup accepted corrupt JSON")
	}
	if err := os.WriteFile(badPath, []byte(`{"version":999,"daily":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := LoadUsageRollup(badPath); ok {
		t.Fatalf("LoadUsageRollup accepted unsupported version")
	}

	// FleetRollupCacheFile round-trip.
	if _, ok := LoadFleetRollupCache(""); ok {
		t.Fatalf("LoadFleetRollupCache on missing file returned ok=true")
	}
	fc := FleetRollupCacheFile{
		Version:   fleetRollupCacheVersion,
		UpdatedAt: now,
		Hosts: map[string]UsageRollup{
			"lin-omarchy":     orig,
			"lin-big-omarchy": {Version: usageRollupVersion, GeneratedAt: now, Host: "lin-big-omarchy"},
		},
	}
	if err := SaveFleetRollupCache("", fc); err != nil {
		t.Fatalf("SaveFleetRollupCache: %v", err)
	}
	loadedFC, ok := LoadFleetRollupCache("")
	if !ok {
		t.Fatalf("LoadFleetRollupCache returned ok=false after save")
	}
	if !reflect.DeepEqual(loadedFC, fc) {
		t.Fatalf("loaded fleet cache mismatch:\ngot:  %+v\nwant: %+v", loadedFC, fc)
	}
}

func TestUsageRollupCLIFlagAndScanPersistence(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	setConst(t, &StateFile, filepath.Join(tmp, "state", "state.json"))

	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	setConst(t, &nowFn, func() float64 { return float64(now) })

	// 1. Seed a claude log so tr.Scan(now) writes both usage.json and usage-rollup.json.
	projDir := filepath.Join(tmp, ".claude", "projects", "demo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logLine := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":"/work/agent-coord","sessionId":"s1","message":{"id":"m1","model":"claude-opus-4-6","usage":{"input_tokens":1200,"output_tokens":400,"cache_read_input_tokens":3000}}}`,
		time.Unix(now-600, 0).UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(projDir, "s1.jsonl"), []byte(logLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tr := newUsageTracker(UsageOptions{
		HomeDir:   tmp,
		StatePath: filepath.Join(tmp, "state", "usage.json"),
	})
	tr.Scan(now)

	rollupPath := filepath.Join(tmp, "state", "usage-rollup.json")
	loaded, ok := LoadUsageRollup(rollupPath)
	if !ok {
		t.Fatalf("expected Scan() to persist %s", rollupPath)
	}
	if len(loaded.Daily) == 0 || len(loaded.Last24h) == 0 {
		t.Fatalf("expected non-empty rollup from Scan(), got %+v", loaded)
	}

	// 2. CLI: agent-coord usage --rollup --json should serve cached rollup cleanly.
	var outBuf bytes.Buffer
	oldStdout := stdout
	stdout = &outBuf
	t.Cleanup(func() { stdout = oldStdout })
	savedCall := callFn
	t.Cleanup(func() { callFn = savedCall })
	callFn = func(map[string]any, string, float64, bool) (map[string]any, error) {
		t.Fatal("daemon IPC should not be called when fresh usage-rollup.json is on disk")
		return nil, nil
	}
	a, err := parseArgs([]string{"usage", "--rollup", "--json"})
	if err != nil {
		t.Fatalf("parseArgs(--rollup --json): %v", err)
	}
	if err := cmdUsage(a); err != nil {
		t.Fatalf("cmdUsage(--rollup --json): %v", err)
	}
	var got UsageRollup
	if err := json.Unmarshal(bytes.TrimSpace(outBuf.Bytes()), &got); err != nil {
		t.Fatalf("unmarshal CLI rollup JSON: %v\nraw: %s", err, outBuf.String())
	}
	if got.Version != usageRollupVersion || len(got.Daily) == 0 {
		t.Fatalf("unexpected CLI rollup: %+v", got)
	}

	// 3. CLI: --rollup with --hosts must fail clearly.
	aHosts, err := parseArgs([]string{"usage", "--rollup", "--hosts", "peer-a"})
	if err != nil {
		t.Fatalf("parseArgs(--rollup --hosts): %v", err)
	}
	if err := cmdUsage(aHosts); err == nil || !strings.Contains(err.Error(), "--rollup") {
		t.Fatalf("expected --rollup --hosts error, got: %v", err)
	}
}

func TestFleetRollupFetchZeroSSHCachingAndLegacyFallback(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	setConst(t, &StateFile, filepath.Join(tmp, "state", "state.json"))

	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })

	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")
	d10 := time.Unix(now, 0).Local().AddDate(0, 0, -10).Format("2006-01-02")

	peerRollup := UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now,
		Host:        "peer-modern",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 5000, Output: 2000, Turns: 4, Cost: 0.90, HasCost: true},
			{Day: today, Kind: "codex", Model: "gpt-5.3-codex", Repo: "skill-dump", Input: 3000, Output: 1000, Turns: 2, Cost: 0.30, HasCost: true},
			{Day: d10, Kind: "claude", Model: "claude-sonnet-4-5", Repo: "agent-coord", Input: 10000, Output: 4000, Turns: 6, Cost: 1.20, HasCost: true},
		},
		Last24h: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 5000, Output: 2000, Turns: 4, Cost: 0.90, HasCost: true},
			{Day: today, Kind: "codex", Model: "gpt-5.3-codex", Repo: "skill-dump", Input: 3000, Output: 1000, Turns: 2, Cost: 0.30, HasCost: true},
		},
	}

	var sshCalls atomic.Int32
	fleetSSHRunFn = func(_ context.Context, host string, _ ...string) ([]byte, error) {
		sshCalls.Add(1)
		if host == "peer-legacy" {
			return json.Marshal(map[string]any{
				"status": nil,
				"rollup": nil,
				"usage": UsageReport{
					SinceSec: 7 * 86400,
					By:       "agent",
					Rows:     []UsageRow{{Key: "agy", Input: 2000, Output: 500, Total: 2500, Turns: 1}},
					Totals:   UsageRow{Key: "total", Input: 2000, Output: 500, Total: 2500, Turns: 1},
				},
				"daily":  []UsageRow{{Key: today, Input: 2000, Output: 500, Total: 2500, Turns: 1}},
				"repos":  []UsageRow{{Key: "legacy-repo", Input: 2000, Output: 500, Total: 2500, Turns: 1}},
				"quotas": nil,
			})
		}
		return json.Marshal(map[string]any{
			"status": nil,
			"rollup": peerRollup,
			"usage": UsageReport{
				Live: []LiveAgentSession{{Kind: "claude", Session: "live-1", Repo: "agent-coord", State: "working", LastTS: now}},
			},
			"daily":  nil,
			"repos":  nil,
			"quotas": nil,
		})
	}

	// 1. Modern peer: 1 SSH call, then EVERY view/window/agent change uses 0 SSH calls!
	fc := NewFleetCache(30 * time.Second)
	fc.EnableRollupDiskCache("")
	curTime := time.Unix(now, 0)
	fc.now = func() time.Time { return curTime }

	s1 := fc.Get(context.Background(), nil, FleetOptions{
		ExplicitHosts: "peer-modern", SinceSec: 7 * 86400, By: "agent", Now: now,
	})
	if sshCalls.Load() != 1 {
		t.Fatalf("initial sshCalls = %d, want 1", sshCalls.Load())
	}
	if s1.Usage.Totals.Total != 11000 || len(s1.Live) != 1 || len(s1.Rollups) != 1 {
		t.Fatalf("unexpected initial snapshot: totals=%+v live=%d rollups=%d", s1.Usage.Totals, len(s1.Live), len(s1.Rollups))
	}

	// Drill down into claude models -> ZERO SSH calls!
	sModel := fc.Get(context.Background(), nil, FleetOptions{
		ExplicitHosts: "peer-modern", SinceSec: 7 * 86400, By: "model", AgentFilter: "claude", Now: now,
	})
	if sshCalls.Load() != 1 {
		t.Fatalf("model drill-down triggered SSH! sshCalls = %d, want 1", sshCalls.Load())
	}
	if len(sModel.Usage.Rows) != 1 || sModel.Usage.Rows[0].Key != "claude-opus-4-6" || sModel.Usage.Totals.Total != 7000 {
		t.Fatalf("unexpected model drill-down: %+v", sModel.Usage)
	}

	// Switch to 30d by repo -> ZERO SSH calls and includes d10 (14,000 tokens)!
	s30d := fc.Get(context.Background(), nil, FleetOptions{
		ExplicitHosts: "peer-modern", SinceSec: 30 * 86400, By: "repo", Now: now,
	})
	if sshCalls.Load() != 1 {
		t.Fatalf("30d repo view triggered SSH! sshCalls = %d, want 1", sshCalls.Load())
	}
	if s30d.Usage.Totals.Total != 25000 {
		t.Fatalf("30d total = %d, want 25000", s30d.Usage.Totals.Total)
	}

	// Verify disk persistence in fleet-rollup-cache.json.
	if disk, ok := LoadFleetRollupCache(""); !ok || len(disk.Hosts) != 1 {
		t.Fatalf("expected fleet-rollup-cache.json with 1 host, got ok=%v hosts=%d", ok, len(disk.Hosts))
	}

	// Invalidate marks rollups stale (still readable for stale-while-revalidate) and forces SSH on next Get.
	fc.Invalidate()
	if len(fc.Rollups()) != 1 {
		t.Fatalf("expected stale rollup to remain readable after Invalidate()")
	}
	if fc.RollupsFresh([]string{"peer-modern"}, false) {
		t.Fatalf("expected RollupsFresh=false after Invalidate()")
	}
	_ = fc.Get(context.Background(), nil, FleetOptions{
		ExplicitHosts: "peer-modern", SinceSec: 7 * 86400, By: "agent", Now: now,
	})
	if sshCalls.Load() != 2 {
		t.Fatalf("expected fresh SSH call after Invalidate(), got %d", sshCalls.Load())
	}

	// 2. Legacy peer fallback (no rollup field in payload) continues to work seamlessly.
	sLegacy := CollectFleet(context.Background(), nil, FleetOptions{
		ExplicitHosts: "peer-legacy", SinceSec: 7 * 86400, By: "agent", Now: now,
	})
	if len(sLegacy.Hosts) != 1 || !sLegacy.Hosts[0].Online || sLegacy.Usage.Totals.Total != 2500 {
		t.Fatalf("legacy peer fallback failed: %+v", sLegacy)
	}
}

func TestFleetRollupSub24hBypassAndAgentFilterLive(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	setConst(t, &StateFile, filepath.Join(tmp, "state", "state.json"))

	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })

	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")

	// 1. Sub-24h script must run exact --since '2h' even when rollup is available.
	s2h := buildFleetRemoteScript(2*3600, "agent", "claude", false)
	if !strings.Contains(s2h, `if [ "$rl" != "null" ]; then us=$(_ac_j agent-coord usage --agent 'claude' --live --since '2h' --by 'agent' --json);`) {
		t.Fatalf("sub-24h remote script did not query exact --since '2h': %s", s2h)
	}

	peerRollup := UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now,
		Host:        "peer-a",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "r1", Input: 10000, Output: 2000, Turns: 5, Cost: 1.0, HasCost: true},
			{Day: today, Kind: "codex", Model: "gpt-5.3-codex", Repo: "r2", Input: 4000, Output: 1000, Turns: 2, Cost: 0.4, HasCost: true},
		},
		Last24h: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "r1", Input: 10000, Output: 2000, Turns: 5, Cost: 1.0, HasCost: true},
			{Day: today, Kind: "codex", Model: "gpt-5.3-codex", Repo: "r2", Input: 4000, Output: 1000, Turns: 2, Cost: 0.4, HasCost: true},
		},
	}

	var sshCalls atomic.Int32
	fleetSSHRunFn = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		sshCalls.Add(1)
		script := strings.Join(args, " ")
		if strings.Contains(script, "--since '2h'") {
			return json.Marshal(map[string]any{
				"status": nil,
				"rollup": peerRollup,
				"usage": UsageReport{
					SinceSec: 2 * 3600,
					By:       "agent",
					Rows:     []UsageRow{{Key: "claude", Input: 500, Total: 500, Turns: 1}},
					Totals:   UsageRow{Key: "total", Input: 500, Total: 500, Turns: 1},
					Live: []LiveAgentSession{
						{Kind: "claude", Session: "s-claude", Repo: "r1", State: "working", LastTS: now},
					},
				},
				"daily":  nil,
				"repos":  []UsageRow{{Key: "r1", Input: 500, Total: 500, Turns: 1}},
				"quotas": nil,
			})
		}
		return json.Marshal(map[string]any{
			"status": nil,
			"rollup": peerRollup,
			"usage": UsageReport{
				Live: []LiveAgentSession{
					{Kind: "claude", Session: "s-claude", Repo: "r1", State: "working", LastTS: now},
					{Kind: "codex", Session: "s-codex", Repo: "r2", State: "idle", LastTS: now - 60},
				},
			},
			"daily":  nil,
			"repos":  nil,
			"quotas": nil,
		})
	}

	fc := NewFleetCache(30 * time.Second)
	fc.now = func() time.Time { return time.Unix(now, 0) }

	// 2. Initial 7d query with AgentFilter="claude" must filter Live sessions to claude only,
	//    while preserving unfiltered allLive for subsequent reslicing.
	sClaude := fc.Get(context.Background(), nil, FleetOptions{
		ExplicitHosts: "peer-a", SinceSec: 7 * 86400, By: "agent", AgentFilter: "claude", Now: now,
	})
	if sshCalls.Load() != 1 {
		t.Fatalf("sshCalls = %d, want 1", sshCalls.Load())
	}
	if len(sClaude.Live) != 1 || sClaude.Live[0].Kind != "claude" || len(sClaude.Usage.Live) != 1 ||
		sClaude.Hosts[0].ActiveSessions != 1 || sClaude.Hosts[0].WorkingSessions != 1 {
		t.Fatalf("claude filter live mismatch: live=%+v host=%+v", sClaude.Live, sClaude.Hosts[0])
	}

	// Reslice to codex -> 0 SSH calls, Live filtered to codex only (1 idle, 0 working)!
	sCodex := fc.Get(context.Background(), nil, FleetOptions{
		ExplicitHosts: "peer-a", SinceSec: 7 * 86400, By: "model", AgentFilter: "codex", Now: now,
	})
	if sshCalls.Load() != 1 {
		t.Fatalf("codex reslice triggered SSH: sshCalls=%d, want 1", sshCalls.Load())
	}
	if len(sCodex.Live) != 1 || sCodex.Live[0].Kind != "codex" || len(sCodex.Usage.Live) != 1 ||
		sCodex.Hosts[0].ActiveSessions != 1 || sCodex.Hosts[0].WorkingSessions != 0 {
		t.Fatalf("codex reslice live mismatch: live=%+v host=%+v", sCodex.Live, sCodex.Hosts[0])
	}

	// Reslice to all agents ("") -> 0 SSH calls, both live sessions restored!
	sAll := fc.Get(context.Background(), nil, FleetOptions{
		ExplicitHosts: "peer-a", SinceSec: 24 * 3600, By: "agent", AgentFilter: "", Now: now,
	})
	if sshCalls.Load() != 1 {
		t.Fatalf("all-agent reslice triggered SSH: sshCalls=%d, want 1", sshCalls.Load())
	}
	if len(sAll.Live) != 2 || len(sAll.Usage.Live) != 2 ||
		sAll.Hosts[0].ActiveSessions != 2 || sAll.Hosts[0].WorkingSessions != 1 {
		t.Fatalf("all-agent reslice live mismatch: live=%+v host=%+v", sAll.Live, sAll.Hosts[0])
	}

	// 3. Sub-24h query (2h) MUST bypass rollup reslicing and return exact 500 tokens (not 17,000)!
	sSub := fc.Get(context.Background(), nil, FleetOptions{
		ExplicitHosts: "peer-a", SinceSec: 2 * 3600, By: "agent", AgentFilter: "", Now: now,
	})
	if sshCalls.Load() != 2 {
		t.Fatalf("sub-24h query did not bypass rollup cache: sshCalls=%d, want 2", sshCalls.Load())
	}
	if sSub.Usage.Totals.Total != 500 {
		t.Fatalf("sub-24h total = %d, want 500 (must not return 24h rollup total)", sSub.Usage.Totals.Total)
	}
}

func TestTUIInstantStartupAndZeroLatencyNavigation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	setConst(t, &StateFile, filepath.Join(tmp, "state", "state.json"))

	savedHost := fleetHostnameFn
	t.Cleanup(func() { fleetHostnameFn = savedHost })
	fleetHostnameFn = func() (string, error) { return "macbook.local", nil }

	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")
	d10 := time.Unix(now, 0).Local().AddDate(0, 0, -10).Format("2006-01-02")

	// 1. With NO disk caches, loadInitialRollupCaches returns false (honest loading state).
	mEmpty := newTuiModel(&Args{Tab: "usage", Hosts: "local,lin-omarchy"}, &ElasticConfig{})
	if mEmpty.loadInitialRollupCaches(now) {
		t.Fatal("expected loadInitialRollupCaches=false when no cache exists")
	}
	if mEmpty.snap.loadedUsage {
		t.Fatal("expected loadedUsage=false when no cache exists")
	}

	// 2. Persist local usage-rollup.json + fleet-rollup-cache.json on disk.
	localRL := UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now - 10,
		Host:        "macbook",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 10000, Output: 4000, Turns: 5, Cost: 1.50, HasCost: true},
			{Day: today, Kind: "codex", Model: "gpt-5.3-codex", Repo: "skill-dump", Input: 6000, Output: 2000, Turns: 3, Cost: 0.60, HasCost: true},
			{Day: d10, Kind: "claude", Model: "claude-sonnet-4-5", Repo: "agent-coord", Input: 20000, Output: 5000, Turns: 8, Cost: 2.00, HasCost: true},
		},
		Last24h: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "agent-coord", Input: 10000, Output: 4000, Turns: 5, Cost: 1.50, HasCost: true},
			{Day: today, Kind: "codex", Model: "gpt-5.3-codex", Repo: "skill-dump", Input: 6000, Output: 2000, Turns: 3, Cost: 0.60, HasCost: true},
		},
	}
	peerRL := UsageRollup{
		Version:     usageRollupVersion,
		GeneratedAt: now - 15,
		Host:        "lin-omarchy",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-sonnet-4-5", Repo: "ml-lab", Input: 30000, Output: 10000, Turns: 10, Cost: 3.00, HasCost: true},
		},
		Last24h: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-sonnet-4-5", Repo: "ml-lab", Input: 30000, Output: 10000, Turns: 10, Cost: 3.00, HasCost: true},
		},
	}
	if err := SaveUsageRollup("", localRL); err != nil {
		t.Fatal(err)
	}
	if err := SaveFleetRollupCache("", FleetRollupCacheFile{
		Version:   fleetRollupCacheVersion,
		UpdatedAt: now - 15,
		Hosts:     map[string]UsageRollup{"lin-omarchy": peerRL},
	}); err != nil {
		t.Fatal(err)
	}

	// Frame 0 loads both caches synchronously and displays combined fleet totals immediately!
	m := newTuiModel(&Args{Tab: "usage", Hosts: "local,lin-omarchy"}, &ElasticConfig{})
	if !m.loadInitialRollupCaches(now) {
		t.Fatal("expected loadInitialRollupCaches=true when disk caches exist")
	}
	if !m.snap.loadedUsage || m.usagePending {
		t.Fatalf("expected loadedUsage=true, usagePending=false; got loaded=%v pending=%v", m.snap.loadedUsage, m.usagePending)
	}
	// Combined 7d: claude = 14k (local) + 40k (peer) = 54k; codex = 8k; total = 62k.
	if m.snap.usage.Totals.Total != 62000 || m.snap.allAnalytics.TopModel != "claude-sonnet-4-5" {
		t.Fatalf("unexpected frame-0 totals=%d topModel=%q", m.snap.usage.Totals.Total, m.snap.allAnalytics.TopModel)
	}

	// Mark peer rollup fresh in fleetCache (as after initial background sync).
	m.fleetCache.mu.Lock()
	m.fleetCache.rollups["lin-omarchy"] = fleetRollupEntry{rollup: peerRL, fetchedAt: time.Now(), stale: false}
	m.fleetCache.mu.Unlock()

	// 3. Interactive navigation: Enter -> drill into claude models (0 SSH, 0 loading).
	req, _, _ := m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !req {
		t.Fatal("expected Enter on agent row to request requery")
	}
	handled, needBg := m.tryInstantUsageRequery(now)
	if !handled || needBg {
		t.Fatalf("Enter drill-down: handled=%v needBg=%v, want (true, false)", handled, needBg)
	}
	if m.usageBy() != "model" || m.filterAgent() != "claude" || len(m.snap.usage.Rows) != 2 || m.snap.usage.Totals.Total != 54000 {
		t.Fatalf("unexpected drill-down state: by=%q agent=%q rows=%+v", m.usageBy(), m.filterAgent(), m.snap.usage.Rows)
	}

	// 4. Esc back to agents -> instant, 0 SSH!
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyEsc})
	if !req {
		t.Fatal("expected Esc from drill-down to request requery")
	}
	handled, needBg = m.tryInstantUsageRequery(now)
	if !handled || needBg {
		t.Fatalf("Esc back: handled=%v needBg=%v, want (true, false)", handled, needBg)
	}
	if m.usageBy() != "agent" || m.filterAgent() != "" || m.snap.usage.Totals.Total != 62000 {
		t.Fatalf("unexpected Esc back state: by=%q agent=%q total=%d", m.usageBy(), m.filterAgent(), m.snap.usage.Totals.Total)
	}

	// 5. Toggle fleet off ('f') -> instant switch to local-only (22k tokens, top model claude-opus-4-6 on today)!
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
	if !req {
		t.Fatal("expected 'f' to request requery")
	}
	handled, needBg = m.tryInstantUsageRequery(now)
	if !handled || needBg {
		t.Fatalf("'f' toggle off: handled=%v needBg=%v, want (true, false)", handled, needBg)
	}
	if m.fleetEnabled || m.snap.usage.Totals.Total != 22000 {
		t.Fatalf("local-only after 'f': fleet=%v total=%d, want (false, 22000)", m.fleetEnabled, m.snap.usage.Totals.Total)
	}

	// 6. Switch window ('w' -> 30d) -> includes local d10 (25k + 22k = 47k), 0 SSH!
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'w'})
	if !req {
		t.Fatal("expected 'w' to request requery")
	}
	handled, needBg = m.tryInstantUsageRequery(now)
	if !handled || needBg {
		t.Fatalf("'w' window cycle: handled=%v needBg=%v, want (true, false)", handled, needBg)
	}
	if m.sinceLabel() != "30d" || m.snap.usage.Totals.Total != 47000 {
		t.Fatalf("30d local: since=%q total=%d, want (30d, 47000)", m.sinceLabel(), m.snap.usage.Totals.Total)
	}

	// 7. In-flight background refresh completing AFTER user navigated must re-project
	// onto the user's current view (30d local-only), NOT clobber it with stale msg.rep!
	staleRep := UsageReport{By: "agent", Rows: []UsageRow{{Key: "stale", Total: 1}}, Totals: UsageRow{Key: "total", Total: 1}}
	var lastScan int64
	m.applyUsageMsg(tuiUsageMsg{
		seq: 1, rep: staleRep, by: "agent", agent: "", sinceLbl: "7d", fleet: true,
		localRollup: &localRL, peerRollups: map[string]UsageRollup{"lin-omarchy": peerRL},
		scanned: true, now: now,
	}, 1, &lastScan)
	if m.snap.usageSince != "30d" || m.snap.usageFleet != false || m.snap.usage.Totals.Total != 47000 {
		t.Fatalf("applyUsageMsg clobbered user navigation: since=%q fleet=%v total=%d",
			m.snap.usageSince, m.snap.usageFleet, m.snap.usage.Totals.Total)
	}
}

func TestTUITrendSmoothPerColumnMouseHover(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	pts, _ := makeContiguousDays(30, now)
	for i := range pts {
		pts[i].Tokens = int64((i + 1) * 100000)
		pts[i].Cost = float64(i+1) * 1.25
		pts[i].HasCost = true
		pts[i].TopModel = "claude-opus-4-6"
	}

	m := newTuiModel(&Args{Tab: "usage"}, &ElasticConfig{})
	m.snap.loadedUsage = true
	m.snap.now = now
	m.snap.usage = UsageReport{
		SinceSec: 7 * 86400, By: "agent",
		Rows:   []UsageRow{{Key: "claude", Input: 1000, Total: 1000, Turns: 1}},
		Totals: UsageRow{Key: "total", Input: 1000, Total: 1000, Turns: 1},
	}
	m.snap.allAnalytics = ProviderAnalyticsSummary{
		Daily: pts, Today: pts[len(pts)-1],
		Window30dTokens: 46500000, Window30dCost: 581.25, Window30dHasCost: true,
	}

	// Render at 132x36 so plotW is ~115 cols (~4 cols per day).
	_ = m.renderFrame(132, 36, true)
	if m.layout.chartPlotWidth < 60 {
		t.Fatalf("expected wide trend plot, got plotW=%d", m.layout.chartPlotWidth)
	}

	// Find 3 consecutive plot columns that all map to the SAME day index.
	baseCol := -1
	baseDay := -1
	for off := 2; off+2 < m.layout.chartPlotWidth; off++ {
		d0 := plotColToDayIdx(off, m.layout.chartPlotWidth, m.layout.chartDayCount)
		d1 := plotColToDayIdx(off+1, m.layout.chartPlotWidth, m.layout.chartDayCount)
		d2 := plotColToDayIdx(off+2, m.layout.chartPlotWidth, m.layout.chartDayCount)
		if d0 == d1 && d1 == d2 {
			baseCol = off
			baseDay = d0
			break
		}
	}
	if baseCol < 0 {
		t.Fatalf("could not find 3 consecutive columns mapping to the same day in plotW=%d", m.layout.chartPlotWidth)
	}

	// Hover each of the 3 consecutive columns and confirm ▲ moves 1 column at a time!
	var caretCols []int
	for delta := 0; delta < 3; delta++ {
		screenCol := m.layout.chartPlotStartCol + baseCol + delta
		m.handleKey(tuiKeyEvent{
			kind:     keyMouse,
			mouseBtn: 32, // SGR hover motion
			mouseCol: screenCol,
			mouseRow: m.layout.chartTopRow,
		})
		if m.trendDayIdx != baseDay {
			t.Fatalf("delta=%d: trendDayIdx=%d, want %d", delta, m.trendDayIdx, baseDay)
		}
		if m.trendHoverCol != baseCol+delta {
			t.Fatalf("delta=%d: trendHoverCol=%d, want %d", delta, m.trendHoverCol, baseCol+delta)
		}
		frame := stripANSI(m.renderFrame(132, 36, true))
		caretPos := -1
		for _, line := range strings.Split(frame, "\n") {
			if idx := strings.IndexRune(line, '▲'); idx >= 0 {
				caretPos = len([]rune(line[:idx]))
				break
			}
		}
		if caretPos < 0 {
			t.Fatalf("delta=%d: missing ▲ marker in rendered frame", delta)
		}
		caretCols = append(caretCols, caretPos)
	}
	if caretCols[1] != caretCols[0]+1 || caretCols[2] != caretCols[1]+1 {
		t.Fatalf("expected ▲ to move smoothly 1 column at a time, got positions %v", caretCols)
	}

	// Keyboard '[' steps by day and clears trendHoverCol back to -1.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '['})
	if m.trendHoverCol != -1 || !m.trendPinned || m.trendDayIdx != baseDay-1 {
		t.Fatalf("after '[': hoverCol=%d pinned=%v dayIdx=%d, want (-1, true, %d)",
			m.trendHoverCol, m.trendPinned, m.trendDayIdx, baseDay-1)
	}

	// Esc clears pinned crosshair cleanly.
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.trendPinned || m.trendDayIdx != -1 || m.trendHoverCol != -1 {
		t.Fatalf("after Esc: pinned=%v dayIdx=%d hoverCol=%d, want (false, -1, -1)",
			m.trendPinned, m.trendDayIdx, m.trendHoverCol)
	}
}

func TestRollupFleetAndTUICopilotEdgeCases(t *testing.T) {
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")

	// 1. tuiApplyFleetSnapshot with mixed modern local + online legacy peer
	//    must NOT drop legacy peer from 30d daily analytics.
	localRL := UsageRollup{
		Version: usageRollupVersion, GeneratedAt: now, Host: "macbook",
		Daily: []UsageRollupRow{{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "r1", Input: 1000, Turns: 1, Cost: 0.1, HasCost: true}},
	}
	fsMixed := FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "macbook", Local: true, Online: true},
			{Host: "legacy-box", Local: false, Online: true},
		},
		Usage: UsageReport{
			Rows:   []UsageRow{{Key: "claude", Input: 5000, Total: 5000, Turns: 5}},
			Totals: UsageRow{Key: "total", Input: 5000, Total: 5000, Turns: 5},
		},
		Daily:   []UsageRow{{Key: today, Input: 5000, Total: 5000, Turns: 5}},
		Rollups: map[string]UsageRollup{"macbook": localRL}, // legacy-box missing!
	}
	_, anal := tuiApplyFleetSnapshot(UsageReport{}, ProviderAnalyticsSummary{}, fsMixed, now)
	if anal.Window30dTokens != 5000 {
		t.Fatalf("mixed modern+legacy 30d tokens = %d, want 5000 (legacy peer must not be dropped)", anal.Window30dTokens)
	}

	// 2. applyUsageMsg with mid-flight nav change + online legacy peer sets usageNeedsResync.
	m := newTuiModel(&Args{Tab: "usage", Hosts: "local,legacy-box"}, &ElasticConfig{})
	m.groupIdx = tuiUsageGroupIndex("model") // user navigated to "model" while "agent" sync was in flight
	var lastScan int64
	m.applyUsageMsg(tuiUsageMsg{
		seq: 1, by: "agent", agent: "", sinceLbl: "7d", fleet: true,
		localRollup: &localRL,
		fleetSnap:   &fsMixed,
		scanned:     true, now: now,
	}, 1, &lastScan)
	if !m.usageNeedsResync {
		t.Fatal("expected usageNeedsResync=true when mid-flight nav encounters online legacy peer")
	}

	// 3. Switching fleet -> local-only ('f') rebuilds Live from localLive (never leaking remote live sessions).
	m2 := newTuiModel(&Args{Tab: "usage", Hosts: "local,peer-a"}, &ElasticConfig{})
	m2.localRollup = &localRL
	m2.localLive = []LiveAgentSession{
		{Kind: "claude", Session: "local-1", State: "working", LastTS: now},
		{Kind: "codex", Session: "local-2", State: "idle", LastTS: now},
	}
	m2.snap.fleet = &FleetSnapshot{
		Live: []FleetLiveSession{
			{LiveAgentSession: LiveAgentSession{Kind: "claude", Session: "local-1", State: "working", LastTS: now}, Host: "macbook"},
			{LiveAgentSession: LiveAgentSession{Kind: "claude", Session: "remote-1", State: "working", LastTS: now}, Host: "peer-a"},
		},
		allLive: []FleetLiveSession{
			{LiveAgentSession: LiveAgentSession{Kind: "claude", Session: "local-1", State: "working", LastTS: now}, Host: "macbook"},
			{LiveAgentSession: LiveAgentSession{Kind: "claude", Session: "remote-1", State: "working", LastTS: now}, Host: "peer-a"},
		},
	}
	m2.fleetEnabled = false
	if !m2.recomputeUsageFromRollups(now) {
		t.Fatal("expected local recompute to succeed")
	}
	if len(m2.snap.usage.Live) != 2 {
		t.Fatalf("local-only Live count = %d, want 2: %+v", len(m2.snap.usage.Live), m2.snap.usage.Live)
	}
	for _, ls := range m2.snap.usage.Live {
		if ls.Session == "remote-1" {
			t.Fatal("remote live session leaked into local-only view after toggling fleet off")
		}
	}
	// Narrow agent filter to codex, then widen back to all -> must restore both local sessions.
	m2.setFilterAgent("codex")
	m2.recomputeUsageFromRollups(now)
	if len(m2.snap.usage.Live) != 1 || m2.snap.usage.Live[0].Session != "local-2" {
		t.Fatalf("codex-filtered local Live = %+v, want [local-2]", m2.snap.usage.Live)
	}
	m2.setFilterAgent("")
	m2.recomputeUsageFromRollups(now)
	if len(m2.snap.usage.Live) != 2 {
		t.Fatalf("widened local Live count = %d, want 2", len(m2.snap.usage.Live))
	}

	// 4. FleetCache.Get refreshes metadata once snapshot TTL expires (does not reuse stale baseSnaps for 5m).
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })
	var calls atomic.Int32
	fleetSSHRunFn = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		calls.Add(1)
		return json.Marshal(map[string]any{
			"status": nil,
			"rollup": UsageRollup{Version: usageRollupVersion, GeneratedAt: now, Host: "peer-ttl", Daily: localRL.Daily, Last24h: localRL.Daily},
			"usage":  UsageReport{},
		})
	}
	fc := NewFleetCache(30 * time.Second)
	cur := time.Unix(now, 0)
	fc.now = func() time.Time { return cur }
	_ = fc.Get(context.Background(), nil, FleetOptions{ExplicitHosts: "peer-ttl", SinceSec: 7 * 86400, By: "agent", Now: now})
	if calls.Load() != 1 {
		t.Fatalf("initial calls = %d, want 1", calls.Load())
	}
	// Within 30s TTL: reslice to "model" -> 0 SSH calls.
	cur = cur.Add(10 * time.Second)
	_ = fc.Get(context.Background(), nil, FleetOptions{ExplicitHosts: "peer-ttl", SinceSec: 7 * 86400, By: "model", Now: now})
	if calls.Load() != 1 {
		t.Fatalf("within TTL reslice calls = %d, want 1", calls.Load())
	}
	// Past 30s TTL: dynamic metadata refreshes via SSH!
	cur = cur.Add(35 * time.Second)
	_ = fc.Get(context.Background(), nil, FleetOptions{ExplicitHosts: "peer-ttl", SinceSec: 7 * 86400, By: "repo", Now: now})
	if calls.Load() != 2 {
		t.Fatalf("past TTL calls = %d, want 2 (stale metadata must not be reused for 5m)", calls.Load())
	}
}

func makeBenchFleetRollups(hosts, days int, now int64) []UsageRollup {
	nowLocal := time.Unix(now, 0).Local()
	today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, nowLocal.Location())

	kinds := []string{"claude", "codex", "agy", "copilot", "gemini"}
	models := []string{"claude-opus-4-6", "claude-sonnet-4-5", "gpt-5.3-codex", "gemini-2.5-pro", "gpt-4.1"}
	repos := []string{"agent-coord", "skill-dump", "pr-coord", "web-app", "ml-lab"}

	rollups := make([]UsageRollup, hosts)
	for h := 0; h < hosts; h++ {
		daily := make([]UsageRollupRow, 0, days*10)
		var last24 []UsageRollupRow
		for d := days - 1; d >= 0; d-- {
			dayStr := today.AddDate(0, 0, -d).Format("2006-01-02")
			for combo := 0; combo < 10; combo++ {
				row := UsageRollupRow{
					Day:        dayStr,
					Kind:       kinds[combo%len(kinds)],
					Model:      models[(combo+h)%len(models)],
					Repo:       repos[(combo+d)%len(repos)],
					Input:      15000 + int64(combo*500),
					Output:     4000 + int64(combo*200),
					CacheRead:  40000,
					CacheWrite: 3000,
					Turns:      4,
					Cost:       0.42,
					HasCost:    true,
				}
				daily = append(daily, row)
				if d == 0 {
					last24 = append(last24, row)
				}
			}
		}
		rollups[h] = UsageRollup{
			Version:     usageRollupVersion,
			GeneratedAt: now,
			Host:        fmt.Sprintf("host-%d", h),
			Daily:       daily,
			Last24h:     last24,
		}
	}
	return rollups
}

func BenchmarkQueryRollup(b *testing.B) {
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	rollups := makeBenchFleetRollups(3, 365, now)

	cases := []struct {
		name  string
		since float64
		by    string
		agent string
	}{
		{"24h_agent", 86400, "agent", ""},
		{"7d_agent", 7 * 86400, "agent", ""},
		{"7d_model_claude", 7 * 86400, "model", "claude"},
		{"30d_repo", 30 * 86400, "repo", ""},
		{"365d_day", 365 * 86400, "day", ""},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				rep := QueryRollup(rollups, tc.since, tc.by, tc.agent, now)
				if rep.Totals.Total == 0 {
					b.Fatal("unexpected zero totals")
				}
			}
		})
	}
}

func BenchmarkBuildDailySeriesFromRollups(b *testing.B) {
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	rollups := makeBenchFleetRollups(3, 365, now)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		anal := BuildDailySeriesFromRollups(rollups, "", 30, now)
		if anal.Window30dTokens == 0 {
			b.Fatal("unexpected zero 30d tokens")
		}
	}
}

func BenchmarkBuildUsageRollup(b *testing.B) {
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.Local).Unix()
	// ~10,000 15-minute buckets spanning 365 days.
	buckets := make(map[string]*UsageBucket, 10000)
	kinds := []string{"claude", "codex", "agy", "copilot"}
	models := []string{"claude-opus-4-6", "claude-sonnet-4-5", "gpt-5.3-codex", "gemini-2.5-pro"}
	repos := []string{"agent-coord", "skill-dump", "pr-coord"}
	for i := 0; i < 10000; i++ {
		ts := now - int64(i)*3100
		bts := ts - (ts % usageBucketSec)
		k := kinds[i%len(kinds)]
		m := models[i%len(models)]
		r := repos[i%len(repos)]
		buckets[bucketKey(bts, k, m, r)] = &UsageBucket{
			TS: bts, Kind: k, Model: m, Repo: r,
			Usage: TokenUsage{Input: 5000, Output: 1500, CacheRead: 12000, Turns: 2, Cost: f64ptr(0.15)},
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := BuildUsageRollup(buckets, "macbook", now)
		if len(r.Daily) == 0 {
			b.Fatal("empty daily rollup")
		}
	}
}

func TestFleetRollupCachePrunesStaleAndUnconfiguredHosts(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "fleet-rollup-cache.json")
	now := time.Now().Unix()

	// Seed disk cache with an obsolete host ("MacBookPro") and an expired host (>7d old),
	// plus an active configured host ("lin-omarchy").
	seed := FleetRollupCacheFile{
		Version:   fleetRollupCacheVersion,
		UpdatedAt: now - 300,
		Hosts: map[string]UsageRollup{
			"MacBookPro": {
				Version:     usageRollupVersion,
				GeneratedAt: now - 3600,
				Host:        "MacBookPro",
			},
			"very-old-box": {
				Version:     usageRollupVersion,
				GeneratedAt: now - 10*86400,
				Host:        "very-old-box",
			},
			"lin-omarchy": {
				Version:     usageRollupVersion,
				GeneratedAt: now - 60,
				Host:        "lin-omarchy",
			},
		},
	}
	if err := SaveFleetRollupCache(cachePath, seed); err != nil {
		t.Fatal(err)
	}

	fc := NewFleetCache(30 * time.Second)
	fc.EnableRollupDiskCache(cachePath)
	loaded := fc.LoadRollupsFromDisk()
	if _, ok := loaded["very-old-box"]; ok {
		t.Fatalf("expected >7d stale entry to be skipped on disk load, got %+v", loaded)
	}
	if _, ok := loaded["MacBookPro"]; !ok {
		t.Fatalf("expected recent MacBookPro on initial disk load before refresh, got %+v", loaded)
	}

	setConst(t, &fleetLocalCollectFn, func(_ context.Context, _ *ElasticConfig, _ FleetOptions, n int64) fleetHostResult {
		return fleetHostResult{
			summary: FleetHostSummary{Host: "local-box", Online: true},
			rollup: &UsageRollup{
				Version:     usageRollupVersion,
				GeneratedAt: n,
				Host:        "local-box",
			},
		}
	})
	setConst(t, &fleetSSHRunFn, func(_ context.Context, host string, _ ...string) ([]byte, error) {
		return []byte(`{"status":{"capacity":{"cores":8,"mem":1},"free":{"cores":8,"mem":1}},"rollup":{"version":1,"generated_at":` + fmt.Sprintf("%d", now) + `,"host":"` + host + `"}}`), nil
	})

	cfg := &ElasticConfig{}
	fc.Get(context.Background(), cfg, FleetOptions{
		Hosts:   []string{"local", "lin-omarchy"},
		Now:     now,
		Timeout: 5 * time.Second,
	})

	saved, ok := LoadFleetRollupCache(cachePath)
	if !ok {
		t.Fatal("expected saved fleet-rollup-cache.json")
	}
	if _, ok := saved.Hosts["MacBookPro"]; ok {
		t.Fatalf("expected unconfigured MacBookPro to be pruned from fleet-rollup-cache.json, got %+v", saved.Hosts)
	}
	if _, ok := saved.Hosts["very-old-box"]; ok {
		t.Fatalf("expected expired very-old-box to be pruned, got %+v", saved.Hosts)
	}
	if _, ok := saved.Hosts["lin-omarchy"]; !ok {
		t.Fatalf("expected active configured host lin-omarchy to remain, got %+v", saved.Hosts)
	}
}
