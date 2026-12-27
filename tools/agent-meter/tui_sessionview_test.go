package meter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeRichTestSession(baseTS int64, numSubs, numJobs int) LinkedSession {
	ownCost := 148.50
	subTotCost := 0.0
	var subTotUsage TokenUsage
	subs := make([]LinkedSubagent, 0, numSubs)
	for i := 0; i < numSubs; i++ {
		c := float64(numSubs-i) * 1.25
		u := TokenUsage{
			Input:      int64(50_000 + i*1000),
			Output:     int64(20_000 + i*500),
			CacheRead:  int64(2_000_000 + (numSubs-i)*100_000),
			CacheWrite: int64(100_000),
			Reasoning:  int64(5_000),
			Turns:      int64(10 + i),
			Cost:       &c,
		}
		subTotUsage.Add(u)
		subTotCost += c
		sStart := baseTS + int64(i*180)
		sEnd := sStart + 900
		subs = append(subs, LinkedSubagent{
			Session: fmt.Sprintf("secret-sub-%03d-abcdef", i+1),
			Model:   "claude-opus-4-6",
			FirstTS: sStart,
			LastTS:  sEnd,
			Usage:   u,
		})
	}

	jobs := make([]LinkedCoordJob, 0, numJobs)
	var totalCoreSec float64
	ooms := 0
	exitFail := 137
	for i := 0; i < numJobs; i++ {
		why := "ok"
		var exitCode *int
		if i%5 == 1 {
			why = "oom"
			exitCode = &exitFail
			ooms++
		}
		runSec := float64(180 + i*60)
		cores := 4.0
		if i%2 == 1 {
			cores = 6.0
		}
		totalCoreSec += cores * runSec
		jobs = append(jobs, LinkedCoordJob{
			ID:       fmt.Sprintf("L%03d", 900+i),
			Agent:    "secret-worker-wt",
			Label:    fmt.Sprintf("cargo test --secret-suite-%d", i),
			Repo:     "secret-monorepo",
			Cores:    cores,
			Mem:      int64(4+i%4) * GiB,
			RunSec:   runSec,
			EndedAt:  baseTS + int64((i+1)*900),
			Why:      why,
			ExitCode: exitCode,
		})
	}

	own := TokenUsage{
		Input:      400_000,
		Output:     200_000,
		CacheRead:  48_000_000,
		CacheWrite: 1_400_000,
		Turns:      320,
		Cost:       &ownCost,
	}
	tot := cloneTokenUsage(own)
	tot.Add(subTotUsage)
	_ = subTotCost

	return LinkedSession{
		Kind:          "claude",
		Session:       "sess-secret-8b21df35",
		Repo:          "secret-monorepo",
		Cwd:           "/Users/alice/src/secret-monorepo",
		Branch:        "feat/secret-branch-73",
		Model:         "claude-opus-4-6",
		Title:         "Super confidential refactor title",
		FirstTS:       baseTS,
		LastTS:        baseTS + 4*3600,
		OwnUsage:      own,
		SubagentCount: len(subs),
		SubagentUsage: subTotUsage,
		TotalUsage:    tot,
		Subagents:     subs,
		CoordJobCount: len(jobs),
		CoordCoreSec:  totalCoreSec,
		CoordOOMs:     ooms,
		CoordJobs:     jobs,
		LinkedPRs:     []string{"secret-monorepo#73", "secret-monorepo#74"},
	}
}

func makeTestUsageTrackerWithBuckets(t *testing.T, baseTS int64, kind, repo string) *UsageTracker {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)

	tr := newUsageTracker(UsageOptions{
		StatePath: filepath.Join(tmp, "usage.json"),
		HomeDir:   tmp,
	})
	tr.mu.Lock()
	tr.loaded = true
	tr.state = emptyUsageState()
	// Populate 8 15-minute buckets across 2 hours.
	for i := 0; i < 8; i++ {
		ts := ((baseTS / usageBucketSec) + int64(i)) * usageBucketSec
		c := 1.50 + float64(i)*0.75
		key := fmt.Sprintf("%d|%s|%s|%s", ts, kind, "claude-opus-4-6", repo)
		tr.state.Buckets[key] = &UsageBucket{
			TS:    ts,
			Kind:  kind,
			Model: "claude-opus-4-6",
			Repo:  repo,
			Usage: TokenUsage{
				Input:      int64(10_000 * (i + 1)),
				Output:     int64(5_000 * (i + 1)),
				CacheRead:  int64(1_500_000 * (i + 1)),
				CacheWrite: int64(50_000),
				Turns:      int64(10 + i),
				Cost:       &c,
			},
		}
	}
	tr.mu.Unlock()
	return tr
}

func TestBuildSessionTimeSeries_BucketsHostAndJobSpans(t *testing.T) {
	origQuery := jobViewHistoryQueryFn
	defer func() { jobViewHistoryQueryFn = origQuery }()

	baseTS := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC).Unix()
	tr := makeTestUsageTrackerWithBuckets(t, baseTS, "claude", "secret-monorepo")
	sess := makeRichTestSession(baseTS, 4, 3)

	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		return &BedsideHistory{
			Start: start,
			Step:  300,
			NB:    4,
			Tier:  "1m",
			Series: []BedsideHistorySeries{
				{Name: "cpu", Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 25.0},
					{Valid: true, Avg: 50.0},
					{Valid: true, Avg: 75.0},
					{Valid: true, Avg: 40.0},
				}},
				{Name: "mem.used", Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 8192},
					{Valid: true, Avg: 16384},
					{Valid: true, Avg: 24576},
					{Valid: true, Avg: 12288},
				}},
				{Name: "p.pkg", Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 24.0},
					{Valid: true, Avg: 48.0},
					{Valid: true, Avg: 60.0},
					{Valid: true, Avg: 36.0},
				}},
			},
		}, nil
	}

	ser := BuildSessionTimeSeries(context.Background(), tr, sess, 100, 12.0, 64*GiB)
	if !ser.Loaded || ser.Source != "usage-buckets" {
		t.Fatalf("expected loaded usage-buckets series, got loaded=%v source=%q", ser.Loaded, ser.Source)
	}
	if len(ser.TokensPerMin) == 0 || ser.PeakTokensPerMin <= 0 {
		t.Fatalf("expected positive TokensPerMin series, got len=%d peak=%v", len(ser.TokensPerMin), ser.PeakTokensPerMin)
	}
	if !ser.HasCost || len(ser.SpendPerHour) != len(ser.TokensPerMin) || ser.PeakSpendPerHour <= 0 {
		t.Fatalf("expected positive SpendPerHour series, got hasCost=%v peak=%v", ser.HasCost, ser.PeakSpendPerHour)
	}
	for i, v := range ser.TokensPerMin {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			t.Fatalf("invalid TokensPerMin[%d]=%v", i, v)
		}
	}
	for i, v := range ser.SpendPerHour {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			t.Fatalf("invalid SpendPerHour[%d]=%v", i, v)
		}
	}
	if !ser.HasHostTelemetry || ser.HostCPUIsPct || !near(ser.HostCPUMax, 9.0) {
		t.Fatalf("expected 75%% of 12 cores = 9.0c, got hasHost=%v isPct=%v max=%v", ser.HasHostTelemetry, ser.HostCPUIsPct, ser.HostCPUMax)
	}
	if !near(ser.HostMemMaxBytes, float64(24576*MiB)) {
		t.Fatalf("expected mem peak 24GiB, got %v", ser.HostMemMaxBytes)
	}
	if ser.HostPowerMetric != "p.pkg" || !near(ser.HostPowerMaxW, 60.0) || ser.HostEnergyWh <= 0 {
		t.Fatalf("power telemetry mismatch: metric=%q max=%v wh=%v", ser.HostPowerMetric, ser.HostPowerMaxW, ser.HostEnergyWh)
	}
	if len(ser.JobSpans) != 3 {
		t.Fatalf("expected 3 mapped job spans, got %d", len(ser.JobSpans))
	}
	for _, sp := range ser.JobSpans {
		if sp.StartCol < 0 || sp.EndCol >= 100 || sp.EndCol < sp.StartCol {
			t.Fatalf("invalid job span cols: %+v", sp)
		}
	}
	if ser.JobSpans[1].State != "OOM" {
		t.Fatalf("expected second job span state OOM, got %q", ser.JobSpans[1].State)
	}
}

func TestBuildSessionTimeSeries_SingleTurnShortAndOfflineBedside(t *testing.T) {
	origQuery := jobViewHistoryQueryFn
	defer func() { jobViewHistoryQueryFn = origQuery }()

	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		return nil, errors.New("bedside socket offline")
	}

	ts := time.Date(2026, 12, 14, 15, 30, 0, 0, time.UTC).Unix()
	cost := 0.42
	single := LinkedSession{
		Kind:       "codex",
		Session:    "single-turn-1",
		Repo:       "agent-coord",
		Model:      "gpt-5",
		FirstTS:    ts,
		LastTS:     ts, // 0-second single-turn session!
		OwnUsage:   TokenUsage{Input: 10_000, Output: 2_000, Turns: 1, Cost: &cost},
		TotalUsage: TokenUsage{Input: 10_000, Output: 2_000, Turns: 1, Cost: &cost},
	}

	ser := BuildSessionTimeSeries(context.Background(), nil, single, 80, 0, 0)
	if !ser.Loaded {
		t.Fatal("expected loaded=true even when bedside is offline")
	}
	if ser.HasHostTelemetry {
		t.Fatal("expected HasHostTelemetry=false when bedside is offline")
	}
	if len(ser.TokensPerMin) == 0 || math.IsNaN(ser.TokensPerMin[0]) || math.IsInf(ser.TokensPerMin[0], 0) {
		t.Fatalf("single-turn produced invalid TokensPerMin: %+v", ser.TokensPerMin)
	}
	if !near(ser.TokensPerMin[0], 12_000.0) {
		t.Fatalf("expected 12000 tok/m for 1-min nominal floor, got %v", ser.TokensPerMin[0])
	}
	if len(ser.SpendPerHour) == 0 || math.IsNaN(ser.SpendPerHour[0]) || math.IsInf(ser.SpendPerHour[0], 0) {
		t.Fatalf("single-turn produced invalid SpendPerHour: %+v", ser.SpendPerHour)
	}

	// Render with offline bedside -> correlated host graph band is omitted and
	// the bedside error is honestly surfaced instead of silently dropped.
	st := DefaultSessionViewState()
	lines := RenderFullScreenSessionView(single, &ser, "macbook", 120, 30, &st, makeTuiPalette(false), nil)
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "correlated host") {
		t.Fatalf("offline bedside should omit correlated host graph cleanly:\n%s", joined)
	}
	if !strings.Contains(joined, "bedside socket offline") {
		t.Fatalf("offline bedside should surface host telemetry error honestly:\n%s", joined)
	}
}

func TestBuildSessionTreeItems_UnlimitedFilterAndSort(t *testing.T) {
	t.Parallel()
	baseTS := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).Unix()
	sess := makeRichTestSession(baseTS, 110, 35)

	allCost := BuildSessionTreeItems(sess, "all", "cost")
	if len(allCost) != 145 {
		t.Fatalf("expected ALL 145 items (110 subs + 35 jobs), never truncated; got %d", len(allCost))
	}
	// First item under sort:cost must be highest-cost subagent (sub-001).
	if allCost[0].Kind != sessionTreeKindSubagent || allCost[0].ID != "secret-sub-001-abcdef" {
		t.Fatalf("expected highest-cost subagent first, got %+v", allCost[0])
	}

	onlySubs := BuildSessionTreeItems(sess, "subagents", "tokens")
	if len(onlySubs) != 110 {
		t.Fatalf("expected 110 subagents, got %d", len(onlySubs))
	}
	for i := 1; i < len(onlySubs); i++ {
		if onlySubs[i].Tokens > onlySubs[i-1].Tokens {
			t.Fatalf("sort:tokens out of order at %d: %d > %d", i, onlySubs[i].Tokens, onlySubs[i-1].Tokens)
		}
	}

	onlyJobs := BuildSessionTreeItems(sess, "jobs", "recent")
	if len(onlyJobs) != 35 {
		t.Fatalf("expected 35 coord jobs, got %d", len(onlyJobs))
	}
	for i := 1; i < len(onlyJobs); i++ {
		if onlyJobs[i].EndTS > onlyJobs[i-1].EndTS {
			t.Fatalf("sort:recent out of order at %d: %d > %d", i, onlyJobs[i].EndTS, onlyJobs[i-1].EndTS)
		}
	}

	// Verify cycle helpers.
	assertEq(t, NextSessionFilterMode("all"), "subagents")
	assertEq(t, NextSessionFilterMode("subagents"), "jobs")
	assertEq(t, NextSessionFilterMode("jobs"), "all")
	assertEq(t, NextSessionSortMode("cost"), "tokens")
	assertEq(t, NextSessionSortMode("tokens"), "recent")
	assertEq(t, NextSessionSortMode("recent"), "cost")

	// Verify JobSummaryFromLinkedCoordJob prefers richer recentJobs entry.
	rich := TuiJobSummary{ID: "L901", State: "OOM", CoresMax: 6.12, EnergyTotalWh: 1.88, HasPSI: true, PSICPUS: 4.2}
	gotRich := JobSummaryFromLinkedCoordJob(sess.CoordJobs[1], []TuiJobSummary{rich})
	if !near(gotRich.EnergyTotalWh, 1.88) || !gotRich.HasPSI {
		t.Fatalf("expected enriched recentJobs match, got %+v", gotRich)
	}
	gotFallback := JobSummaryFromLinkedCoordJob(sess.CoordJobs[1], nil)
	if gotFallback.ID != "L901" || gotFallback.State != "OOM" || !near(gotFallback.ResCores, 6.0) {
		t.Fatalf("fallback JobSummary mismatch: %+v", gotFallback)
	}
}

func TestRenderFullScreenSessionView_AllViewportsExactWidthAndScrub(t *testing.T) {
	origQuery := jobViewHistoryQueryFn
	defer func() { jobViewHistoryQueryFn = origQuery }()

	baseTS := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC).Unix()
	tr := makeTestUsageTrackerWithBuckets(t, baseTS, "claude", "secret-monorepo")
	sess := makeRichTestSession(baseTS, 110, 12)

	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		return &BedsideHistory{
			Start: start,
			Step:  300,
			NB:    8,
			Tier:  "1m",
			Series: []BedsideHistorySeries{
				{Name: "cpu", Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 30}, {Valid: true, Avg: 45}, {Valid: true, Avg: 60}, {Valid: true, Avg: 55},
					{Valid: true, Avg: 40}, {Valid: true, Avg: 70}, {Valid: true, Avg: 50}, {Valid: true, Avg: 35},
				}},
				{Name: "mem.used", Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 12000}, {Valid: true, Avg: 14000}, {Valid: true, Avg: 18000}, {Valid: true, Avg: 16000},
					{Valid: true, Avg: 15000}, {Valid: true, Avg: 22000}, {Valid: true, Avg: 19000}, {Valid: true, Avg: 14000},
				}},
				{Name: "p.wall", Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 28}, {Valid: true, Avg: 35}, {Valid: true, Avg: 44}, {Valid: true, Avg: 41},
					{Valid: true, Avg: 32}, {Valid: true, Avg: 51}, {Valid: true, Avg: 39}, {Valid: true, Avg: 30},
				}},
			},
		}, nil
	}

	ser := BuildSessionTimeSeries(context.Background(), tr, sess, 160, 10.0, 32*GiB)

	viewports := [][2]int{{160, 48}, {132, 32}, {90, 26}, {44, 24}, {36, 16}}
	for _, vp := range viewports {
		w, h := vp[0], vp[1]
		for _, useColor := range []bool{false, true} {
			st := DefaultSessionViewState()
			var lay TuiSessionViewLayout
			lines := RenderFullScreenSessionView(sess, &ser, "dev-box", w, h, &st, makeTuiPalette(useColor), &lay)
			if len(lines) != h {
				t.Fatalf("%dx%d color=%v: got %d lines, want %d", w, h, useColor, len(lines), h)
			}
			for i, ln := range lines {
				if vw := tuiVisibleWidth(ln); vw != w {
					t.Fatalf("%dx%d color=%v line %d: visible width %d != %d (%q)", w, h, useColor, i, vw, w, ln)
				}
			}
			plain := stripANSI(strings.Join(lines, "\n"))
			if !strings.Contains(plain, "/122") {
				t.Fatalf("%dx%d color=%v: expected scroll range with /122 items:\n%s", w, h, useColor, plain)
			}
			if strings.Contains(plain, "... +108 more") {
				t.Fatalf("%dx%d: must never truncate subagents with '... +N more'", w, h)
			}
			if lay.GraphTopRow < 0 || lay.GraphBotRow < lay.GraphTopRow {
				t.Fatalf("%dx%d: expected valid graph hit bounds, got %+v", w, h, lay)
			}
			if lay.TreeStartRow < 0 || len(lay.TreeRowMap) == 0 {
				t.Fatalf("%dx%d: expected valid tree hit map, got %+v", w, h, lay)
			}
		}
	}

	// Test Spend $/h mode, expanded host graphs, [/] crosshair scrubbing, and subagent card expansion.
	st := DefaultSessionViewState()
	st.Metric = "spend"
	st.HostExpanded = true
	st.ExpandedSubID = "secret-sub-001-abcdef"
	SessionViewStepScrub(&st, 160, 1) // start at col 0
	SessionViewStepScrub(&st, 160, 3) // step right into job L900/L901 region
	var lay TuiSessionViewLayout
	lines := RenderFullScreenSessionView(sess, &ser, "dev-box", 160, 48, &st, makeTuiPalette(true), &lay)
	plain := stripANSI(strings.Join(lines, "\n"))
	for _, want := range []string{
		"token spend ($/h)",
		"host cpu cores (bedside)",
		"host memory (bedside)",
		"host power W (bedside)",
		"◆ ",
		"Subagent: secret-sub-001-abcdef",
		"CacheHit:",
		"[Enter:collapse]",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("session view missing %q:\n%s", want, plain)
		}
	}
	// Verify TreeRowMap marks expanded card rows as -1 so clicks don't mis-index.
	hasCardSentinel := false
	for _, idx := range lay.TreeRowMap {
		if idx == -1 {
			hasCardSentinel = true
			break
		}
	}
	if !hasCardSentinel {
		t.Fatalf("expected -1 sentinel in TreeRowMap for expanded subagent card, got %v", lay.TreeRowMap)
	}

	// Test scrolling deep into the 122-item tree (row 105).
	stScroll := DefaultSessionViewState()
	stScroll.Cursor = 105
	linesScroll := RenderFullScreenSessionView(sess, &ser, "dev-box", 132, 32, &stScroll, makeTuiPalette(false), nil)
	plainScroll := stripANSI(strings.Join(linesScroll, "\n"))
	if !strings.Contains(plainScroll, "secret-sub-106-abcdef") && !strings.Contains(plainScroll, "▸") {
		t.Fatalf("expected scrolled selection near item 106:\n%s", plainScroll)
	}
}

func TestRenderFullScreenSessionView_LoadingAndPrivacyRedaction(t *testing.T) {
	origQuery := jobViewHistoryQueryFn
	defer func() { jobViewHistoryQueryFn = origQuery }()

	baseTS := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC).Unix()
	tr := makeTestUsageTrackerWithBuckets(t, baseTS, "claude", "secret-monorepo")
	sess := makeRichTestSession(baseTS, 6, 4)

	// Loading state (series == nil).
	stLoad := DefaultSessionViewState()
	loadLines := RenderFullScreenSessionView(sess, nil, "MacBookPro.localdomain", 120, 30, &stLoad, makeTuiPalette(false), nil)
	loadPlain := stripANSI(strings.Join(loadLines, "\n"))
	if !strings.Contains(loadPlain, "Loading session telemetry...") {
		t.Fatalf("expected loading state banner:\n%s", loadPlain)
	}

	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		return &BedsideHistory{
			Start: start, Step: 300, NB: 2, Tier: "1m",
			Series: []BedsideHistorySeries{
				{Name: "cpu", Buckets: []BedsideHistoryBucket{{Valid: true, Avg: 40}, {Valid: true, Avg: 60}}},
			},
		}, nil
	}
	ser := BuildSessionTimeSeries(context.Background(), tr, sess, 140, 10.0, 32*GiB)

	// Privacy Level 1: zero leaks of host, repo, branch, sessionID, subagentID, title, job label, PR repo.
	st1 := DefaultSessionViewState()
	st1.Privacy = 1
	st1.ScrubCol = 15
	st1.ScrubPinned = true
	st1.ExpandedSubID = sess.Subagents[0].Session
	p1Lines := RenderFullScreenSessionView(sess, &ser, "MacBookPro.localdomain", 140, 38, &st1, makeTuiPalette(true), nil)
	p1Plain := stripANSI(strings.Join(p1Lines, "\n"))
	for i, ln := range p1Lines {
		if vw := tuiVisibleWidth(ln); vw != 140 {
			t.Fatalf("privacy=1 line %d width %d != 140 (%q)", i, vw, ln)
		}
	}
	for _, leak := range []string{
		"MacBookPro.localdomain",
		"secret-monorepo",
		"feat/secret-branch-73",
		"sess-secret-8b21df35",
		"secret-sub-001-abcdef",
		"Super confidential refactor title",
		"cargo test --secret-suite-",
		"secret-worker-wt",
		"/Users/alice",
	} {
		if strings.Contains(p1Plain, leak) {
			t.Fatalf("privacy=1 leaked %q:\n%s", leak, p1Plain)
		}
	}
	// Expanded card must still open using remapped redacted subagent ID!
	if !strings.Contains(p1Plain, "Subagent: sub-1") {
		t.Fatalf("privacy=1 should keep expanded subagent card visible with redacted alias:\n%s", p1Plain)
	}

	// Privacy Level 2: ALSO zero leaks of dollar amounts and job IDs, across desktop AND mobile!
	for _, vp := range [][2]int{{140, 38}, {44, 24}} {
		for _, metric := range []string{"tokens", "spend"} {
			st2 := DefaultSessionViewState()
			st2.Privacy = 2
			st2.Metric = metric
			st2.ScrubCol = min(10, vp[0]-1)
			st2.ScrubPinned = true
			st2.ExpandedSubID = sess.Subagents[0].Session
			p2Lines := RenderFullScreenSessionView(sess, &ser, "MacBookPro.localdomain", vp[0], vp[1], &st2, makeTuiPalette(false), nil)
			p2Plain := stripANSI(strings.Join(p2Lines, "\n"))
			for i, ln := range p2Lines {
				if vw := tuiVisibleWidth(ln); vw != vp[0] {
					t.Fatalf("privacy=2 %dx%d metric=%s line %d width %d != %d (%q)", vp[0], vp[1], metric, i, vw, vp[0], ln)
				}
				if strings.HasPrefix(ln, "│") && !strings.HasSuffix(ln, "│") {
					t.Fatalf("privacy=2 %dx%d metric=%s shifted box border on line %d: %q", vp[0], vp[1], metric, i, ln)
				}
			}
			for _, leak := range []string{
				"MacBookPro.localdomain",
				"secret-monorepo",
				"feat/secret-branch-73",
				"sess-secret-8b21df35",
				"secret-sub-001-abcdef",
				"L900",
				"L901",
				"$148.50",
				"$7.50",
			} {
				if strings.Contains(p2Plain, leak) {
					t.Fatalf("privacy=2 %dx%d metric=%s leaked %q:\n%s", vp[0], vp[1], metric, leak, p2Plain)
				}
			}
		}
	}
}

func TestTuiSessionView_InteractiveFlowMouseAndJobBreadcrumb(t *testing.T) {
	origQuery := jobViewHistoryQueryFn
	defer func() { jobViewHistoryQueryFn = origQuery }()

	baseTS := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC).Unix()
	tr := makeTestUsageTrackerWithBuckets(t, baseTS, "claude", "secret-monorepo")
	sess := makeRichTestSession(baseTS, 12, 4)

	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		return &BedsideHistory{
			Start: start, Step: 300, NB: 4, Tier: "1m",
			Series: []BedsideHistorySeries{
				{Name: "cpu", Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 35}, {Valid: true, Avg: 65}, {Valid: true, Avg: 80}, {Valid: true, Avg: 45},
				}},
				{Name: "mem.used", Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 10240}, {Valid: true, Avg: 16384}, {Valid: true, Avg: 20480}, {Valid: true, Avg: 14336},
				}},
				{Name: "p.wall", Buckets: []BedsideHistoryBucket{
					{Valid: true, Avg: 25}, {Valid: true, Avg: 42}, {Valid: true, Avg: 55}, {Valid: true, Avg: 31},
				}},
			},
		}, nil
	}

	m := sampleTuiModel(baseTS + 4*3600)
	m.snap.host = "MacBookPro.localdomain"
	m.snap.linked.Sessions = []LinkedSession{sess}
	m.snap.recentJobs = []TuiJobSummary{
		{
			ID: "L901", Label: "cargo test --secret-suite-1", Agent: "secret-worker-wt", Repo: "secret-monorepo",
			State: "OOM", StartTS: baseTS + 1200, EndTS: baseTS + 1800, WallSec: 600,
			ResCores: 6.0, ResMemBytes: 5 * GiB, CoresAvg: 5.2, CoresMax: 6.0, MemPeakBytes: 5 * GiB,
			EnergyTotalWh: 1.88, CostUSD: 0.0019, Currency: "$",
		},
	}

	// Switch to 4:Sessions; 'i' toggles quick drawer; Enter opens Full-Screen Session View.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '4'})
	assertEq(t, m.tab, tuiTabSessions)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'i'})
	assertEq(t, m.detailOpen[tuiTabSessions], true)
	if f := stripANSI(m.renderFrame(132, 32, false)); !strings.Contains(f, "Enter:deep-dive") {
		t.Fatalf("Sessions footer/drawer should hint Enter:deep-dive:\n%s", f)
	}

	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.sessionViewOpen || !m.sessionViewNeedsFetch {
		t.Fatalf("expected sessionViewOpen & needsFetch, got open=%v needs=%v", m.sessionViewOpen, m.sessionViewNeedsFetch)
	}
	loadFrame := stripANSI(m.renderFrame(132, 32, false))
	if !strings.Contains(loadFrame, "Loading session telemetry...") {
		t.Fatalf("expected immediate loading state:\n%s", loadFrame)
	}

	// Regression: pressing 'g' BEFORE async series finishes must still toggle HostExpanded
	// (so --dump --keys $'\ng' and eager keypresses work once bedside loads).
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'g'})
	assertEq(t, m.sessionViewState.HostExpanded, true)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'g'})
	assertEq(t, m.sessionViewState.HostExpanded, false)

	// When loaded with offline bedside (!HasHostTelemetry), 'g' reports unavailability cleanly.
	m.sessionViewSeries = &TuiSessionSeries{SessionID: sess.Session, Loaded: true, HasHostTelemetry: false}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'g'})
	assertEq(t, m.sessionViewState.HostExpanded, false)
	if !strings.Contains(m.notice, "bedside offline") {
		t.Fatalf("expected offline bedside notice, got %q", m.notice)
	}

	// Simulate async completion of BuildSessionTimeSeries.
	ser := BuildSessionTimeSeries(context.Background(), tr, sess, 132, 10.0, 32*GiB)
	m.sessionViewSeries = &ser
	m.sessionViewNeedsFetch = false

	// Render loaded frame and check geometry.
	loadedFrame := m.renderFrame(132, 34, true)
	loadedLines := strings.Split(loadedFrame, "\n")
	if len(loadedLines) != 34 {
		t.Fatalf("expected 34 lines, got %d", len(loadedLines))
	}
	for i, ln := range loadedLines {
		if vw := tuiVisibleWidth(ln); vw != 132 {
			t.Fatalf("loaded session view line %d width %d != 132", i, vw)
		}
	}

	// Mouse hover over Braille graph scrubs crosshair without pinning; click pins.
	gRow := m.sessionViewTopRow + m.sessionViewLayout.GraphTopRow
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 40, mouseRow: gRow})
	assertEq(t, m.sessionViewState.ScrubCol, 39)
	assertEq(t, m.sessionViewState.ScrubPinned, false)
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 40, mouseRow: gRow})
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 40, mouseRow: gRow, mouseRelease: true})
	assertEq(t, m.sessionViewState.ScrubPinned, true)
	// First Esc clears pinned scrub crosshair while staying in Session View.
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.sessionViewOpen, true)
	assertEq(t, m.sessionViewState.ScrubCol, -1)

	// Toggle Spend ($/h) with 'c', expand host with 'g', step scrub with ']'.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'c'})
	assertEq(t, m.sessionViewState.Metric, "spend")
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'g'})
	assertEq(t, m.sessionViewState.HostExpanded, true)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: ']'})
	if m.sessionViewState.ScrubCol < 0 || !m.sessionViewState.ScrubPinned {
		t.Fatalf("expected ']' to activate pinned scrub, got %+v", m.sessionViewState)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc}) // clear scrub

	// Enter on selected subagent (item 0) toggles inline inspector card.
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, m.sessionViewState.ExpandedSubID, "secret-sub-001-abcdef")
	expFrame := stripANSI(m.renderFrame(132, 34, false))
	if !strings.Contains(expFrame, "Subagent: secret-sub-001-abcdef") {
		t.Fatalf("expected expanded subagent inspector card:\n%s", expFrame)
	}
	// Second Enter collapses the card.
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, m.sessionViewState.ExpandedSubID, "")

	// Cycle filter with 'f': all -> subagents -> jobs, sort with 's': cost -> tokens -> recent.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
	assertEq(t, m.sessionViewState.FilterMode, "subagents")
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
	assertEq(t, m.sessionViewState.FilterMode, "jobs")
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 's'})
	assertEq(t, m.sessionViewState.SortMode, "tokens")
	m.renderFrame(132, 34, false)

	// Select job L901 (move cursor to it) and press Enter -> jumps into RenderFullScreenJobView!
	items := m.sessionViewTreeItems()
	l901Idx := -1
	for i, it := range items {
		if it.ID == "L901" {
			l901Idx = i
			break
		}
	}
	if l901Idx < 0 {
		t.Fatalf("expected L901 in jobs filter, got %+v", items)
	}
	m.sessionViewState.Cursor = l901Idx
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.jobViewOpen || m.navStackTopKind() != tuiNavSession || m.jobViewJob.ID != "L901" {
		t.Fatalf("expected Enter on L901 to open Job View with session on navStack, got jobOpen=%v top=%v id=%q",
			m.jobViewOpen, m.navStackTopKind(), m.jobViewJob.ID)
	}
	// Verify breadcrumb footer says "Esc back to session" and privacy=2 redacts cleanly.
	m.privacy = 2
	jobFrame := stripANSI(m.renderFrame(120, 30, false))
	if !strings.Contains(jobFrame, "Esc back to session") {
		t.Fatalf("expected breadcrumb footer 'Esc back to session':\n%s", jobFrame)
	}
	for _, leak := range []string{"MacBookPro.localdomain", "secret-monorepo", "L901", "cargo test --secret-suite-1"} {
		if strings.Contains(jobFrame, leak) {
			t.Fatalf("drilled job view privacy=2 leaked %q:\n%s", leak, jobFrame)
		}
	}
	m.privacy = 0

	// First Esc pops cleanly back to Session View (preserving filter/sort/series!).
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.jobViewOpen || len(m.navStack) != 0 || !m.sessionViewOpen {
		t.Fatalf("first Esc from drilled Job View should return to Session View, got jobOpen=%v stack=%d sessOpen=%v",
			m.jobViewOpen, len(m.navStack), m.sessionViewOpen)
	}
	assertEq(t, m.sessionViewState.FilterMode, "jobs")
	assertEq(t, m.sessionViewState.SortMode, "tokens")
	if m.sessionViewSeries == nil {
		t.Fatal("returning from Job View should preserve loaded sessionViewSeries")
	}

	// Second Esc returns cleanly from Session View to 4:Sessions!
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.sessionViewOpen || m.tab != tuiTabSessions {
		t.Fatalf("second Esc should return to 4:Sessions, got sessOpen=%v tab=%v", m.sessionViewOpen, m.tab)
	}
}

func TestTuiSessionView_CopilotReviewRegressions(t *testing.T) {
	origQuery := jobViewHistoryQueryFn
	defer func() { jobViewHistoryQueryFn = origQuery }()
	jobViewHistoryQueryFn = func(ctx context.Context, socketPath string, start, end int64, step uint32, metrics []string) (*BedsideHistory, error) {
		return nil, errors.New("offline")
	}

	baseTS := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC).Unix()

	// 1. Overlapping sibling session in same (kind, repo) falls back to session-attributed synthesis.
	tr := makeTestUsageTrackerWithBuckets(t, baseTS, "claude", "secret-monorepo")
	tr.mu.Lock()
	tr.state.Files["/tmp/sibling.jsonl"] = &TrackedFile{
		Kind: "claude",
		Ctx: ParseCtx{
			Session: "other-root-session",
			Cwd:     "/Users/alice/src/secret-monorepo",
			FirstTS: baseTS + 600,
			LastTS:  baseTS + 3600,
		},
	}
	tr.mu.Unlock()
	sessOverlap := makeRichTestSession(baseTS, 2, 1)
	serOverlap := BuildSessionTimeSeries(context.Background(), tr, sessOverlap, 100, 10, 32*GiB)
	if serOverlap.Source != "session-tree" {
		t.Fatalf("expected session-tree fallback when sibling session overlaps, got %q", serOverlap.Source)
	}

	// 2. Short 120-second fallback session computes exact 6,000 tok/min & $36/h (never 6x understated).
	shortCost := 1.20
	shortSess := LinkedSession{
		Kind:       "claude",
		Session:    "short-120s",
		Repo:       "agent-coord",
		FirstTS:    baseTS,
		LastTS:     baseTS + 120,
		OwnUsage:   TokenUsage{Input: 8_000, Output: 4_000, Turns: 2, Cost: &shortCost},
		TotalUsage: TokenUsage{Input: 8_000, Output: 4_000, Turns: 2, Cost: &shortCost},
	}
	serShort := BuildSessionTimeSeries(context.Background(), nil, shortSess, 100, 0, 0)
	if len(serShort.TokensPerMin) != 2 {
		t.Fatalf("expected 2 whole-minute bins for 120s session, got %d", len(serShort.TokensPerMin))
	}
	if !near(serShort.PeakTokensPerMin, 6_000.0) || !near(serShort.PeakSpendPerHour, 36.0) {
		t.Fatalf("short-session rate mismatch: peakTok=%.1f (want 6000) peakSpend=%.2f (want 36)",
			serShort.PeakTokensPerMin, serShort.PeakSpendPerHour)
	}

	// 3. Non-UTC-aligned session (14:14..14:31): scrubbing 14:17 inspects the 14:15 bucket, not 14:00.
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	trAlign := newUsageTracker(UsageOptions{StatePath: filepath.Join(tmp, "u.json"), HomeDir: tmp})
	c1, c2, c3 := 1.50, 9.00, 3.00
	trAlign.mu.Lock()
	trAlign.loaded = true
	trAlign.state = emptyUsageState()
	trAlign.state.Buckets["b0"] = &UsageBucket{TS: baseTS, Kind: "claude", Model: "m", Repo: "r", Usage: TokenUsage{Input: 15_000, Cost: &c1}}
	trAlign.state.Buckets["b1"] = &UsageBucket{TS: baseTS + 900, Kind: "claude", Model: "m", Repo: "r", Usage: TokenUsage{Input: 150_000, Cost: &c2}}
	trAlign.state.Buckets["b2"] = &UsageBucket{TS: baseTS + 1800, Kind: "claude", Model: "m", Repo: "r", Usage: TokenUsage{Input: 30_000, Cost: &c3}}
	trAlign.mu.Unlock()
	alignSess := LinkedSession{
		Kind: "claude", Session: "align-1", Repo: "r",
		FirstTS: baseTS + 14*60, LastTS: baseTS + 31*60, // 14:14 -> 14:31 (17 min)
	}
	serAlign := BuildSessionTimeSeries(context.Background(), trAlign, alignSess, 100, 0, 0)
	// Column corresponding to 14:17 = 3/17 of plotWidth=100 -> col ~18.
	pt1417 := SessionInspectAtCol(&serAlign, 18, 100)
	// 14:15 bucket rate is 150,000 / 15 min = 10,000 tok/min (vs 14:00 bucket = 1,000 tok/min).
	if pt1417.TokensPerMin < 9_000 {
		t.Fatalf("scrubbing 14:17 should inspect 14:15 bucket (~10000 tok/m), got %.1f tok/m at ts=%d", pt1417.TokensPerMin, pt1417.Timestamp)
	}

	// 4. Small 36x16 terminal with linked jobs & expanded subagent shows full 3-line card (including turns/hit/cost).
	sessSmall := makeRichTestSession(baseTS, 3, 2)
	serSmall := BuildSessionTimeSeries(context.Background(), nil, sessSmall, 36, 0, 0)
	stSmall := DefaultSessionViewState()
	stSmall.ExpandedSubID = sessSmall.Subagents[0].Session
	smallLines := RenderFullScreenSessionView(sessSmall, &serSmall, "dev", 36, 16, &stSmall, makeTuiPalette(false), nil)
	smallPlain := stripANSI(strings.Join(smallLines, "\n"))
	if !strings.Contains(smallPlain, "hit") || !strings.Contains(smallPlain, "In:") {
		t.Fatalf("36x16 expanded subagent card clipped final line:\n%s", smallPlain)
	}

	// 5. Tied coord jobs [L902, L901] at privacy=2 preserve unredacted order so displayed row 0 matches Enter activation.
	tiedSess := LinkedSession{
		Kind: "claude", Session: "tied-sess", Repo: "secret-repo", FirstTS: baseTS, LastTS: baseTS + 3600,
		CoordJobCount: 2,
		CoordJobs: []LinkedCoordJob{
			{ID: "L902", Label: "job-b", Cores: 4, Mem: 4 * GiB, RunSec: 100, EndedAt: baseTS + 1000},
			{ID: "L901", Label: "job-a", Cores: 4, Mem: 4 * GiB, RunSec: 100, EndedAt: baseTS + 1000},
		},
	}
	m := sampleTuiModel(baseTS + 3600)
	m.snap.status = nil // isolate job alias numbering to tiedSess (L902 -> J-1, L901 -> J-2)
	m.snap.recentJobs = nil
	m.snap.linked.Sessions = []LinkedSession{tiedSess}
	m.privacy = 2
	m.tab = tuiTabSessions
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	m.sessionViewSeries = &TuiSessionSeries{SessionID: tiedSess.Session, Loaded: true, StartTS: baseTS, EndTS: baseTS + 3600}
	m.sessionViewNeedsFetch = false
	tiedFrame := stripANSI(m.renderFrame(120, 30, false))
	// Under RedactLinkedSession, L902 gets J-1 and L901 gets J-2; canonical unredacted sort puts L901 (J-2) first!
	if !strings.Contains(tiedFrame, "▸├─• J-2") {
		t.Fatalf("expected canonical first tied job L901 (aliased J-2) selected at row 0:\n%s", tiedFrame)
	}
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.jobViewOpen || m.jobViewJob.ID != "L901" {
		t.Fatalf("expected Enter on row 0 to open L901, got open=%v id=%q", m.jobViewOpen, m.jobViewJob.ID)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})

	// 6. Pressing 'r' reloads using latest matching LinkedSession from m.snap.linked.
	updatedSess := tiedSess
	updatedSess.SubagentCount = 5
	updatedSess.Subagents = []LinkedSubagent{{Session: "new-sub-1", Model: "claude-opus-4-6", Usage: TokenUsage{Input: 1000}}}
	m.snap.linked.Sessions = []LinkedSession{updatedSess}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'r'})
	if len(m.sessionViewSession.Subagents) != 1 || m.sessionViewSession.Subagents[0].Session != "new-sub-1" {
		t.Fatalf("pressing 'r' should refresh m.sessionViewSession from m.snap.linked, got %+v", m.sessionViewSession.Subagents)
	}
}
