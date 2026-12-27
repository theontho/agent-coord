package meter

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func f64ptr(v float64) *float64 { return &v }

func makeTestBucket(ts int64, kind, model, repo string, in, out, cacheR, cacheW, turns int64, cost *float64) *UsageBucket {
	return &UsageBucket{
		TS:    ts,
		Kind:  kind,
		Model: model,
		Repo:  repo,
		Usage: TokenUsage{
			Input:      in,
			Output:     out,
			CacheRead:  cacheR,
			CacheWrite: cacheW,
			Turns:      turns,
			Cost:       cost,
		},
	}
}

func TestAnalyticsDailySeries(t *testing.T) {
	t.Parallel()
	// Anchor at local noon on 2026-12-13 so local calendar day boundaries are unambiguous.
	nowT := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local)
	now := nowT.Unix()
	day0 := nowT.AddDate(0, 0, -29).Unix() // 2026-11-14
	day15 := nowT.AddDate(0, 0, -14).Unix()
	dayOld := nowT.AddDate(0, 0, -35).Unix() // outside 30-day window

	buckets := map[string]*UsageBucket{
		"b1": makeTestBucket(now-3600, "claude", "claude-opus-4-6", "agent-coord", 1000, 500, 200, 100, 3, f64ptr(12.50)),
		"b2": makeTestBucket(now-1800, "claude", "claude-sonnet-4-6", "agent-coord", 400, 200, 0, 0, 2, f64ptr(1.25)),
		"b3": makeTestBucket(now-900, "codex", "gpt-5.4", "pr-coord", 5000, 1000, 0, 0, 5, f64ptr(8.00)),
		"b4": makeTestBucket(day15, "claude", "claude-opus-4-6", "skill-dump", 2000, 1000, 0, 0, 4, f64ptr(25.00)),
		"b5": makeTestBucket(day0, "claude", "claude-haiku-4-5", "agent-coord", 500, 100, 0, 0, 1, f64ptr(0.50)),
		"b6": makeTestBucket(dayOld, "claude", "claude-opus-4-6", "agent-coord", 99999, 0, 0, 0, 99, f64ptr(999.00)),
	}

	// Default days (0 -> 30), all agents.
	all := BuildDailySeries(buckets, "", 0, now)
	if len(all) != 30 {
		t.Fatalf("len(all) = %d, want 30", len(all))
	}
	if all[0].Date != "2026-11-14" || all[29].Date != "2026-12-13" {
		t.Fatalf("date span = %s..%s, want 2026-11-14..2026-12-13", all[0].Date, all[29].Date)
	}
	// Verify zero-filled gap day.
	if all[1].Tokens != 0 || all[1].Cost != 0 || all[1].HasCost || all[1].Turns != 0 {
		t.Fatalf("expected zero-filled gap day at index 1, got %+v", all[1])
	}
	// Today should combine claude + codex; codex gpt-5.4 has highest tokens (6000 vs 1800 vs 600).
	today := all[29]
	if today.Tokens != 8400 || today.Turns != 10 || !today.HasCost || math.Abs(today.Cost-21.75) > 1e-6 {
		t.Fatalf("unexpected today totals: %+v", today)
	}
	if today.TopModel != "gpt-5.4" || today.TopModelTokens != 6000 || math.Abs(today.TopModelCost-8.00) > 1e-6 {
		t.Fatalf("unexpected today top model: %+v", today)
	}

	// Filtered to claude only.
	claudeOnly := BuildDailySeries(buckets, "claude", 30, now)
	if claudeOnly[29].Tokens != 2400 || claudeOnly[29].TopModel != "claude-opus-4-6" {
		t.Fatalf("unexpected claude-only today: %+v", claudeOnly[29])
	}
	if math.Abs(claudeOnly[29].Cost-13.75) > 1e-6 {
		t.Fatalf("claude-only today cost = %.4f, want 13.75", claudeOnly[29].Cost)
	}
	if claudeOnly[0].Tokens != 600 || claudeOnly[0].TopModel != "claude-haiku-4-5" {
		t.Fatalf("unexpected claude-only day0: %+v", claudeOnly[0])
	}

	// BuildDailySeriesFromRows (including duplicate date merge & Total fallback).
	rows := []UsageRow{
		{Key: "2026-12-13", Total: 3000, Turns: 4, Cost: f64ptr(5.50)},
		{Key: "2026-12-13", Input: 1000, Output: 500, Turns: 2, Cost: f64ptr(2.25)}, // merged into same day
		{Key: "2026-12-10", Total: 700, Turns: 1},
		{Key: "2026-10-01", Total: 9999, Turns: 9, Cost: f64ptr(99.0)}, // outside 7d
	}
	fromRows := BuildDailySeriesFromRows(rows, 7, now)
	if len(fromRows) != 7 {
		t.Fatalf("len(fromRows) = %d, want 7", len(fromRows))
	}
	if fromRows[0].Date != "2026-12-07" || fromRows[6].Date != "2026-12-13" {
		t.Fatalf("fromRows span = %s..%s, want 2026-12-07..2026-12-13", fromRows[0].Date, fromRows[6].Date)
	}
	if fromRows[6].Tokens != 4500 || fromRows[6].Turns != 6 || !fromRows[6].HasCost || math.Abs(fromRows[6].Cost-7.75) > 1e-6 {
		t.Fatalf("unexpected merged row today: %+v", fromRows[6])
	}
	if fromRows[3].Date != "2026-12-10" || fromRows[3].Tokens != 700 || fromRows[3].HasCost {
		t.Fatalf("unexpected unpriced day row: %+v", fromRows[3])
	}
	if fromRows[2].Tokens != 0 {
		t.Fatalf("expected 0-filled gap on 2026-12-09, got %+v", fromRows[2])
	}

	// UsageTracker.BuildDailySeries wrapper.
	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.ensureLoaded()
	tr.state.Buckets = buckets
	got := tr.BuildDailySeries("codex", 7, now)
	if len(got) != 7 || got[6].Tokens != 6000 {
		t.Fatalf("tracker BuildDailySeries unexpected: len=%d today=%+v", len(got), got[len(got)-1])
	}
}

func TestSparklineAndBarChart(t *testing.T) {
	t.Parallel()
	nowT := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local)
	pts, _ := makeContiguousDays(30, nowT.Unix())
	pts[0].Tokens, pts[0].Cost, pts[0].HasCost = 100_000, 120.0, true
	pts[10].Tokens, pts[10].Cost, pts[10].HasCost = 6_200_000, 854.5, true
	pts[20].Tokens, pts[20].Cost, pts[20].HasCost = 12_400_000, 1709.4, true
	pts[29].Tokens, pts[29].Cost, pts[29].HasCost = 3_100_000, 420.0, true

	// 1. RenderSparkline 1:1 width.
	s30 := RenderSparkline(pts, true, 30)
	if got := len([]rune(s30)); got != 30 {
		t.Fatalf("sparkline rune len = %d, want 30", got)
	}
	runes := []rune(s30)
	if runes[1] != ' ' {
		t.Fatalf("expected space for zero day, got %q", runes[1])
	}
	if runes[20] != '█' {
		t.Fatalf("expected full block '█' for peak day, got %q", runes[20])
	}
	if runes[0] != '▁' {
		t.Fatalf("expected lowest block '▁' for small positive day, got %q", runes[0])
	}

	// 2. Downsampling (30 -> 10) preserves peak block '█'.
	s10 := RenderSparkline(pts, true, 10)
	if len([]rune(s10)) != 10 {
		t.Fatalf("downsampled sparkline len = %d, want 10", len([]rune(s10)))
	}
	if !strings.ContainsRune(s10, '█') {
		t.Fatalf("downsampled sparkline lost peak '█': %q", s10)
	}

	// 3. Upsampling (5 -> 15).
	sUp := RenderSparkline(pts[18:23], false, 15)
	if len([]rune(sUp)) != 15 || !strings.ContainsRune(sUp, '█') {
		t.Fatalf("upsampled sparkline unexpected: %q (len %d)", sUp, len([]rune(sUp)))
	}

	// 4. All-zero & empty edge cases.
	zeroPts, _ := makeContiguousDays(5, nowT.Unix())
	if got := RenderSparkline(zeroPts, true, 5); got != "     " {
		t.Fatalf("all-zero sparkline = %q, want 5 spaces", got)
	}
	if got := RenderSparkline(nil, true, 10); got != "" {
		t.Fatalf("empty sparkline = %q, want empty", got)
	}
	if got := RenderSparkline(pts, true, 0); got != "" {
		t.Fatalf("zero-width sparkline = %q, want empty", got)
	}

	// 5. RenderDailyBarChart full multi-row (cost mode, plain text).
	plainPal := makeTuiPalette(false)
	chart := RenderDailyBarChart(pts, true, 48, 5, plainPal)
	if len(chart) != 5 {
		t.Fatalf("chart height = %d, want 5", len(chart))
	}
	joined := strings.Join(chart, "\n")
	if strings.Contains(joined, "\x1b[") {
		t.Fatalf("plain palette chart unexpectedly contains ANSI escapes: %q", joined)
	}
	for i, line := range chart {
		if w := tuiVisibleWidth(line); w != 48 {
			t.Fatalf("line %d visible width = %d, want 48: %q", i, w, line)
		}
	}
	for _, want := range []string{"$1,709", "$854", "$0", "Nov 14", "Dec 13"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("chart missing %q:\n%s", want, joined)
		}
	}

	// 6. Token mode with color palette.
	colorPal := makeTuiPalette(true)
	tokChart := RenderDailyBarChart(pts, false, 48, 5, colorPal)
	if len(tokChart) != 5 {
		t.Fatalf("token chart height = %d, want 5", len(tokChart))
	}
	tokJoined := strings.Join(tokChart, "\n")
	if !strings.Contains(tokJoined, "\x1b[") {
		t.Fatalf("color chart missing ANSI codes")
	}
	tokPlain := stripANSI(tokJoined)
	for _, want := range []string{"12.4M", "6.2M", "0", "Nov 14", "Dec 13"} {
		if !strings.Contains(tokPlain, want) {
			t.Fatalf("token chart missing %q:\n%s", want, tokPlain)
		}
	}
	for i, line := range tokChart {
		if w := tuiVisibleWidth(line); w != 48 {
			t.Fatalf("color line %d visible width = %d, want 48", i, w)
		}
	}

	// 7. Graceful degradation on short & narrow screens.
	short1 := RenderDailyBarChart(pts, true, 30, 1, plainPal)
	if len(short1) != 1 || tuiVisibleWidth(short1[0]) != 30 || !strings.ContainsRune(short1[0], '█') {
		t.Fatalf("height=1 degradation unexpected: %#v", short1)
	}
	short2 := RenderDailyBarChart(pts, true, 30, 2, plainPal)
	if len(short2) != 2 || !strings.Contains(short2[1], "Nov 14") || !strings.Contains(short2[1], "Dec 13") {
		t.Fatalf("height=2 degradation unexpected: %#v", short2)
	}
	narrow := RenderDailyBarChart(pts, true, 16, 5, plainPal)
	if len(narrow) != 1 || tuiVisibleWidth(narrow[0]) != 16 || !strings.ContainsRune(narrow[0], '█') {
		t.Fatalf("narrow width=16 degradation unexpected: %#v", narrow)
	}

	// 8. All-zero multi-row chart does not panic or repeat bogus labels.
	zeroChart := RenderDailyBarChart(zeroPts, true, 36, 4, plainPal)
	if len(zeroChart) != 4 {
		t.Fatalf("zero chart len = %d, want 4", len(zeroChart))
	}
}

func TestRollingWindowsAndProviderAnalytics(t *testing.T) {
	t.Parallel()
	const week = int64(7 * 86400)
	nowT := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local)
	now := nowT.Unix()
	resetsAt := now + 2*86400 // Current window: [now-5d, now+2d)

	// Place one bucket cleanly inside each of the 4 rolling windows for copilot + vscode-copilot,
	// plus an unrelated claude bucket to verify provider filtering.
	curStart := resetsAt - week
	prevStart := curStart - week
	twoAgoStart := prevStart - week
	threeAgoStart := twoAgoStart - week

	buckets := map[string]*UsageBucket{
		"cur_cli":     makeTestBucket(curStart+3600, "copilot", "gpt-5.4", "agent-coord", 1000, 500, 0, 0, 3, f64ptr(4.0)),
		"cur_vsc":     makeTestBucket(now-900, "vscode-copilot", "claude-sonnet-4-6", "pr-coord", 2000, 1000, 0, 0, 5, f64ptr(6.0)),
		"prev_cli":    makeTestBucket(prevStart+7200, "copilot", "gpt-5.4", "agent-coord", 4000, 1000, 0, 0, 8, f64ptr(10.0)),
		"two_ago":     makeTestBucket(twoAgoStart+7200, "vscode-copilot", "gpt-5.2", "skill-dump", 800, 200, 0, 0, 2, f64ptr(1.5)),
		"three_ago":   makeTestBucket(threeAgoStart+7200, "copilot", "gpt-5.1", "agent-coord", 300, 100, 0, 0, 1, f64ptr(0.5)),
		"boundary_in": makeTestBucket(prevStart, "copilot", "gpt-5.4", "agent-coord", 500, 0, 0, 0, 1, f64ptr(0.25)), // exactly at prevStart -> previous window, NOT 2 windows ago
		"other_agent": makeTestBucket(now-900, "claude", "claude-opus-4-6", "secret-repo", 999999, 0, 0, 0, 99, f64ptr(500.0)),
	}

	summary := BuildProviderAnalytics(buckets, "copilot", resetsAt, week, now)
	if summary.Provider != "copilot" {
		t.Fatalf("Provider = %q, want copilot", summary.Provider)
	}
	if len(summary.RecentWindows) != 4 {
		t.Fatalf("len(RecentWindows) = %d, want 4", len(summary.RecentWindows))
	}
	wantLabels := []string{"Current window", "Previous window", "2 windows ago", "3 windows ago"}
	wantTokens := []int64{4500, 5500, 1000, 400}
	wantModels := []string{"claude-sonnet-4-6", "gpt-5.4", "gpt-5.2", "gpt-5.1"}
	for i := 0; i < 4; i++ {
		rw := summary.RecentWindows[i]
		if rw.Label != wantLabels[i] {
			t.Fatalf("window[%d].Label = %q, want %q", i, rw.Label, wantLabels[i])
		}
		if rw.Tokens != wantTokens[i] {
			t.Fatalf("window[%d] (%s) Tokens = %d, want %d", i, rw.Label, rw.Tokens, wantTokens[i])
		}
		if rw.TopModel != wantModels[i] {
			t.Fatalf("window[%d] (%s) TopModel = %q, want %q", i, rw.Label, rw.TopModel, wantModels[i])
		}
		if rw.EndTS-rw.StartTS != week {
			t.Fatalf("window[%d] span = %d, want %d", i, rw.EndTS-rw.StartTS, week)
		}
	}

	// Verify 30d totals == sum(Daily) == sum(TopProjects), and claude bucket was excluded.
	var dailySum int64
	for _, d := range summary.Daily {
		dailySum += d.Tokens
	}
	if summary.Window30dTokens != 11400 || dailySum != summary.Window30dTokens {
		t.Fatalf("30d tokens mismatch: summary=%d dailySum=%d want=11400", summary.Window30dTokens, dailySum)
	}
	if math.Abs(summary.Window30dCost-22.25) > 1e-6 {
		t.Fatalf("30d cost = %.4f, want 22.25", summary.Window30dCost)
	}
	if summary.Today.Tokens != 3000 {
		t.Fatalf("Today.Tokens = %d, want 3000", summary.Today.Tokens)
	}
	if summary.TopModel != "gpt-5.4" {
		t.Fatalf("TopModel = %q, want gpt-5.4", summary.TopModel)
	}
	if len(summary.TopProjects) != 3 {
		t.Fatalf("len(TopProjects) = %d, want 3: %+v", len(summary.TopProjects), summary.TopProjects)
	}
	// agent-coord: 1500+5000+400+500 = 7400 (64.9%), pr-coord: 3000 (26.3%), skill-dump: 1000 (8.8%).
	if summary.TopProjects[0].Repo != "agent-coord" || summary.TopProjects[0].Tokens != 7400 || math.Abs(summary.TopProjects[0].SharePct-64.9) > 0.1 {
		t.Fatalf("TopProjects[0] = %+v", summary.TopProjects[0])
	}
	if summary.TopProjects[1].Repo != "pr-coord" || summary.TopProjects[1].Tokens != 3000 {
		t.Fatalf("TopProjects[1] = %+v", summary.TopProjects[1])
	}

	// Stale resetsAt in the past (2 weeks earlier) must align to the exact same window boundaries.
	stale := BuildProviderAnalytics(buckets, "copilot", resetsAt-2*week, week, now)
	if stale.RecentWindows[0].StartTS != curStart || stale.RecentWindows[0].EndTS != resetsAt {
		t.Fatalf("stale resetsAt alignment = [%d,%d), want [%d,%d)",
			stale.RecentWindows[0].StartTS, stale.RecentWindows[0].EndTS, curStart, resetsAt)
	}
	if stale.RecentWindows[0].Tokens != 4500 {
		t.Fatalf("stale resetsAt current window tokens = %d, want 4500", stale.RecentWindows[0].Tokens)
	}

	// resetsAt == 0 aligns rolling 7d windows ending at now (including exact TS == now).
	exactNowBuckets := map[string]*UsageBucket{
		"at_now":  makeTestBucket(now, "cursor", "claude-sonnet-4-6", "repo-a", 100, 50, 0, 0, 1, f64ptr(1.0)),
		"cli_cur": makeTestBucket(now-86400, "cursor-agent", "gpt-5.4", "repo-a", 200, 100, 0, 0, 2, f64ptr(2.0)),
		"prev":    makeTestBucket(now-8*86400, "cursor", "gpt-5.4", "repo-b", 400, 100, 0, 0, 3, f64ptr(3.0)),
	}
	curSummary := BuildProviderAnalytics(exactNowBuckets, "cursor", 0, 0, now)
	if curSummary.RecentWindows[0].EndTS != now || curSummary.RecentWindows[0].StartTS != now-week {
		t.Fatalf("resetsAt=0 window = [%d,%d], want [%d,%d]",
			curSummary.RecentWindows[0].StartTS, curSummary.RecentWindows[0].EndTS, now-week, now)
	}
	if curSummary.RecentWindows[0].Tokens != 450 || curSummary.RecentWindows[1].Tokens != 500 {
		t.Fatalf("cursor rolling tokens = [%d, %d], want [450, 500]",
			curSummary.RecentWindows[0].Tokens, curSummary.RecentWindows[1].Tokens)
	}

	// Empty provider matches all agents.
	allSummary := BuildProviderAnalytics(buckets, "", resetsAt, week, now)
	if allSummary.Window30dTokens != 11400+999999 {
		t.Fatalf("all-provider 30d tokens = %d, want %d", allSummary.Window30dTokens, 11400+999999)
	}
}

func TestAnalyticsReserveExpiryAndCredits(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Unix()
	const week = int64(7 * 86400)

	// 1. Reserve projected at reset: 50% elapsed, 15% used -> pace 0.30 -> 70% in reserve.
	wSpare := QuotaWindow{
		Name:      "weekly",
		Used:      15,
		Remaining: 85,
		WindowSec: week,
		ResetsAt:  now + week/2,
	}
	if got := FormatReserveSummary(wSpare, now); got != "70% in reserve · Lasts until reset" {
		t.Fatalf("FormatReserveSummary(spare) = %q, want %q", got, "70% in reserve · Lasts until reset")
	}
	// Same result after enrichQuotaMetrics.
	aq := AccountQuota{Name: "claude", Provider: "claude", FetchedAt: now, Windows: []QuotaWindow{wSpare}}
	enrichQuotaMetrics(&aq, now)
	if got := FormatReserveSummary(aq.Windows[0], now); got != "70% in reserve · Lasts until reset" {
		t.Fatalf("FormatReserveSummary(enriched spare) = %q, want %q", got, "70% in reserve · Lasts until reset")
	}

	// 2. Fast burn projected to exhaust before reset:
	// 2d elapsed (5d remaining), 50% used -> 25%/day -> 2d runway -> exhausts 3d before reset.
	wFast := QuotaWindow{
		Name:      "weekly",
		Used:      50,
		Remaining: 50,
		WindowSec: week,
		ResetsAt:  now + 5*86400,
	}
	if got := FormatReserveSummary(wFast, now); got != "Exhausts ~3d before reset" {
		t.Fatalf("FormatReserveSummary(fast 3d) = %q, want %q", got, "Exhausts ~3d before reset")
	}

	// 3. Fractional day exhaustion: 3.5d elapsed (3.5d rem), 87.5% used (12.5% rem)
	// -> runway = 0.5d -> exhausts 3d before reset; try 2.5d (2d 12h):
	// 3.5d elapsed, 3.5d rem; want runway = 1d -> rem/used = 1/3.5 -> used = 77.7778%, rem = 22.2222% -> early = 2d 12h.
	wFast2 := QuotaWindow{
		Name:      "weekly",
		Used:      700.0 / 9.0,
		Remaining: 200.0 / 9.0,
		WindowSec: week,
		ResetsAt:  now + 84*3600,
	}
	if got := FormatReserveSummary(wFast2, now); got != "Exhausts ~2d 12h before reset" {
		t.Fatalf("FormatReserveSummary(fast 2d 12h) = %q, want %q", got, "Exhausts ~2d 12h before reset")
	}

	// 4. Unlimited, Idle, Exhausted, Early.
	if got := FormatReserveSummary(QuotaWindow{Name: "chat", Unlimited: true}, now); got != "Unlimited" {
		t.Fatalf("FormatReserveSummary(unlimited) = %q", got)
	}
	if got := FormatReserveSummary(QuotaWindow{Name: "weekly", Used: 0, Remaining: 100, WindowSec: week, ResetsAt: now + 3*86400}, now); got != "100% in reserve · Lasts until reset" {
		t.Fatalf("FormatReserveSummary(idle) = %q", got)
	}
	if got := FormatReserveSummary(QuotaWindow{Name: "5h", Used: 100, Remaining: 0, WindowSec: 5 * 3600, ResetsAt: now + 2*3600 + 15*60}, now); got != "Exhausted · Resets in 2h 15m" {
		t.Fatalf("FormatReserveSummary(exhausted) = %q", got)
	}
	if got := FormatReserveSummary(QuotaWindow{Name: "weekly", Used: 5, Remaining: 95, WindowSec: week, ResetsAt: now + week - 600}, now); got != "95% remaining · Early in window" {
		t.Fatalf("FormatReserveSummary(early) = %q", got)
	}

	// 5. FormatResetCreditsBadge.
	rc := &QuotaResetCredits{Available: 1, NextExpiresAt: now + 85*86400 + 4*3600}
	if got := FormatResetCreditsBadge(rc, now); got != "1 avail · 85d 4h" {
		t.Fatalf("FormatResetCreditsBadge = %q, want %q", got, "1 avail · 85d 4h")
	}
	if got := FormatResetCreditsBadge(&QuotaResetCredits{Available: 2}, now); got != "2 avail" {
		t.Fatalf("FormatResetCreditsBadge(no exp) = %q, want %q", got, "2 avail")
	}
	if got := FormatResetCreditsBadge(&QuotaResetCredits{Available: 1, NextExpiresAt: now - 10}, now); got != "" {
		t.Fatalf("FormatResetCreditsBadge(expired) = %q, want empty", got)
	}
	if got := FormatResetCreditsBadge(nil, now); got != "" {
		t.Fatalf("FormatResetCreditsBadge(nil) = %q, want empty", got)
	}

	// 6. FormatPlanExpiry.
	dec16 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC).Unix()
	if got := FormatPlanExpiry(dec16); got != "Plan expires: Dec 16, 2026" {
		t.Fatalf("FormatPlanExpiry = %q, want %q", got, "Plan expires: Dec 16, 2026")
	}
	if got := FormatPlanExpiry(0); got != "" {
		t.Fatalf("FormatPlanExpiry(0) = %q, want empty", got)
	}
}

func writeSizedFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestStorageScanner(t *testing.T) {
	t.Parallel()
	home := t.TempDir()

	// Create synthetic storage across tracked agents.
	writeSizedFile(t, filepath.Join(home, ".claude", "projects", "p1", "sess.jsonl"), 4096)
	writeSizedFile(t, filepath.Join(home, ".codex", "sessions", "2026", "12", "13", "rollout-1.jsonl"), 10240)
	writeSizedFile(t, filepath.Join(home, ".gemini", "antigravity-cli", "brain", "s1", "transcript.jsonl"), 8192)
	writeSizedFile(t, filepath.Join(home, ".gemini", "tmp", "proj", "chats", "session-1.jsonl"), 1024)
	writeSizedFile(t, filepath.Join(home, ".grok", "sessions", "p", "s", "events.jsonl"), 2048)
	writeSizedFile(t, filepath.Join(home, ".copilot", "session-state", "s1", "events.jsonl"), 512)
	writeSizedFile(t, filepath.Join(home, ".pi", "agent", "sessions", "s1.jsonl"), 700)
	writeSizedFile(t, filepath.Join(home, ".omp", "agent", "sessions", "s2.jsonl"), 300)
	writeSizedFile(t, filepath.Join(home, ".local", "share", "opencode", "opencode.db"), 3072)
	writeSizedFile(t, filepath.Join(home, ".cursor", "projects", "p", "a.jsonl"), 1536)
	writeSizedFile(t, filepath.Join(home, "Library", "Application Support", "Code", "User", "workspaceStorage", "ws1", "chatSessions", "c1.jsonl"), 600)
	writeSizedFile(t, filepath.Join(home, "Library", "Application Support", "Code", "User", "globalStorage", "emptyWindowChatSessions", "c2.jsonl"), 400)
	writeSizedFile(t, filepath.Join(home, "Library", "Application Support", "Claude", "cache.bin"), 6144)

	// Add a symlink inside ~/.claude pointing outside to a large file; walker must NOT follow it.
	outside := filepath.Join(t.TempDir(), "giant.bin")
	writeSizedFile(t, outside, 500_000)
	_ = os.Symlink(outside, filepath.Join(home, ".claude", "outside-link.bin"))
	// Also add a symlink loop inside ~/.codex.
	_ = os.Symlink(filepath.Join(home, ".codex"), filepath.Join(home, ".codex", "loop"))

	rep := ScanAgentStorage(home, 10000)
	if rep.Truncated {
		t.Fatalf("unexpected truncation on small temp dir: %+v", rep)
	}
	wantTotal := int64(4096 + 10240 + 8192 + 1024 + 2048 + 512 + 700 + 300 + 3072 + 1536 + 600 + 400 + 6144)
	if rep.TotalBytes != wantTotal {
		t.Fatalf("TotalBytes = %d, want %d (entries: %+v)", rep.TotalBytes, wantTotal, rep.Entries)
	}
	if rep.TotalFiles != 13 {
		t.Fatalf("TotalFiles = %d, want 13", rep.TotalFiles)
	}
	if len(rep.Entries) != 11 {
		t.Fatalf("len(Entries) = %d, want 11: %+v", len(rep.Entries), rep.Entries)
	}
	// Sorted largest first: codex (10240) -> agy (8192) -> claude-desktop (6144) -> claude (4096) ...
	if rep.Entries[0].Agent != "codex" || rep.Entries[0].Bytes != 10240 {
		t.Fatalf("Entries[0] = %+v, want codex 10240", rep.Entries[0])
	}
	if rep.Entries[1].Agent != "agy" || rep.Entries[1].Bytes != 8192 {
		t.Fatalf("Entries[1] = %+v, want agy 8192", rep.Entries[1])
	}
	if rep.Entries[2].Agent != "claude-desktop" || rep.Entries[2].Bytes != 6144 {
		t.Fatalf("Entries[2] = %+v, want claude-desktop 6144", rep.Entries[2])
	}
	for i := 1; i < len(rep.Entries); i++ {
		if rep.Entries[i].Bytes > rep.Entries[i-1].Bytes {
			t.Fatalf("entries not sorted descending at %d: %+v", i, rep.Entries)
		}
	}

	// Verify pi combined ~/.pi + ~/.omp (1000 bytes, 2 paths) and vscode-copilot combined both chat dirs (1000 bytes, 2 paths).
	byAgent := map[string]AgentStorageEntry{}
	for _, e := range rep.Entries {
		byAgent[e.Agent] = e
	}
	if byAgent["pi"].Bytes != 1000 || len(byAgent["pi"].Paths) != 2 {
		t.Fatalf("pi entry unexpected: %+v", byAgent["pi"])
	}
	if byAgent["vscode-copilot"].Bytes != 1000 || len(byAgent["vscode-copilot"].Paths) != 2 {
		t.Fatalf("vscode-copilot entry unexpected: %+v", byAgent["vscode-copilot"])
	}

	// Verify bounded walk & fairness: one huge dir (120 files) + one small dir (5 files) with maxWalkFiles=40.
	boundHome := t.TempDir()
	for i := 0; i < 120; i++ {
		writeSizedFile(t, filepath.Join(boundHome, ".claude", fmt.Sprintf("f%03d.jsonl", i)), 100)
	}
	for i := 0; i < 5; i++ {
		writeSizedFile(t, filepath.Join(boundHome, ".codex", fmt.Sprintf("c%02d.jsonl", i)), 100)
	}
	bounded := ScanAgentStorage(boundHome, 40)
	if !bounded.Truncated {
		t.Fatalf("expected Truncated=true when file count exceeds maxWalkFiles")
	}
	if bounded.TotalFiles > 40 {
		t.Fatalf("TotalFiles = %d, exceeded maxWalkFiles=40", bounded.TotalFiles)
	}
	bMap := map[string]AgentStorageEntry{}
	for _, e := range bounded.Entries {
		bMap[e.Agent] = e
	}
	// Small agent (codex) must finish completely without starvation.
	if bMap["codex"].Files != 5 || bMap["codex"].Truncated {
		t.Fatalf("codex should not be starved: %+v", bMap["codex"])
	}
	if bMap["claude"].Files != 35 || !bMap["claude"].Truncated {
		t.Fatalf("claude should receive remaining 35 files and be truncated: %+v", bMap["claude"])
	}

	// Empty home directory.
	emptyRep := ScanAgentStorage(t.TempDir(), 100)
	if emptyRep.TotalBytes != 0 || emptyRep.HumanBytes != "0 B" || len(emptyRep.Entries) != 0 {
		t.Fatalf("empty home report unexpected: %+v", emptyRep)
	}

	// FormatStorageBytes formatting cases.
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1536, "1.5 KB"},
		{5 * 1024 * 1024, "5.0 MB"},
		{10*GiB + 205*MiB, "10.2 GB"},
		{2 * 1024 * 1024 * 1024 * 1024, "2.00 TB"},
	}
	for _, tc := range cases {
		if got := FormatStorageBytes(tc.in); got != tc.want {
			t.Fatalf("FormatStorageBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestScanAgentStorageDeduplicatesOverlappingRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	codexRoot := filepath.Join(home, ".codex")
	codexWork := filepath.Join(codexRoot, "work")
	codexSibling := filepath.Join(home, ".codex-extra")
	t.Setenv("CODEX_HOME", codexWork)

	writeSizedFile(t, filepath.Join(codexRoot, "top.jsonl"), 1000)
	writeSizedFile(t, filepath.Join(codexWork, "nested.jsonl"), 2500)
	writeSizedFile(t, filepath.Join(codexSibling, "other.jsonl"), 500)

	// existingUniquePaths must drop descendant .codex/work covered by .codex,
	// while keeping sibling .codex-extra whose name merely shares a string prefix.
	uniq := existingUniquePaths([]string{codexWork, codexRoot, codexSibling})
	if len(uniq) != 2 || uniq[0] != codexRoot || uniq[1] != codexSibling {
		t.Fatalf("existingUniquePaths = %v, want [%s %s]", uniq, codexRoot, codexSibling)
	}

	// ScanAgentStorage must count nested.jsonl once (3500 bytes, 2 files, not 6000 / 3).
	rep := ScanAgentStorage(home, 1000)
	if len(rep.Entries) != 1 || rep.Entries[0].Agent != "codex" {
		t.Fatalf("unexpected entries: %+v", rep.Entries)
	}
	if rep.Entries[0].Bytes != 3500 || rep.Entries[0].Files != 2 {
		t.Fatalf("overlapping root double-counted: bytes=%d files=%d (want 3500, 2)", rep.Entries[0].Bytes, rep.Entries[0].Files)
	}
	if len(rep.Entries[0].Paths) != 1 || rep.Entries[0].Paths[0] != codexRoot {
		t.Fatalf("codex paths = %v, want [%s]", rep.Entries[0].Paths, codexRoot)
	}
}

func TestDayIndexForTSBoundaries(t *testing.T) {
	t.Parallel()
	nowT := time.Date(2026, 12, 13, 15, 30, 0, 0, time.Local)
	pts, bounds := makeContiguousDayWindow(30, nowT.Unix())
	if len(pts) != 30 || len(bounds) != 31 {
		t.Fatalf("unexpected lengths: pts=%d bounds=%d", len(pts), len(bounds))
	}
	if got := dayIndexForTS(bounds[0]-1, bounds); got != -1 {
		t.Fatalf("before start = %d, want -1", got)
	}
	if got := dayIndexForTS(bounds[30], bounds); got != -1 {
		t.Fatalf("at exclusive end = %d, want -1", got)
	}
	for i := 0; i < len(pts); i++ {
		for _, ts := range []int64{bounds[i], bounds[i] + 3600, bounds[i+1] - 1} {
			got := dayIndexForTS(ts, bounds)
			if got != i {
				t.Fatalf("dayIndexForTS(%d) = %d, want %d", ts, got, i)
			}
			wantDate := time.Unix(ts, 0).Local().Format("2006-01-02")
			if pts[got].Date != wantDate {
				t.Fatalf("pts[%d].Date = %q, want %q for ts=%d", got, pts[got].Date, wantDate, ts)
			}
		}
	}
}

func TestBuildAllProviderAnalyticsMatchesSingleProvider(t *testing.T) {
	t.Parallel()
	nowT := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local)
	now := nowT.Unix()
	buckets := map[string]*UsageBucket{
		"c1":  makeTestBucket(now-1800, "claude", "claude-opus-4-6", "agent-coord", 1000, 300, 500, 100, 2, f64ptr(1.50)),
		"c2":  makeTestBucket(now-3*86400, "claude", "claude-sonnet-4-6", "pr-coord", 2000, 400, 0, 0, 3, f64ptr(0.80)),
		"x1":  makeTestBucket(now-3600, "codex", "gpt-5.4", "agent-coord", 5000, 800, 0, 0, 4, f64ptr(2.20)),
		"cp1": makeTestBucket(now-900, "copilot", "gpt-5.4", "skill-dump", 700, 200, 0, 0, 1, f64ptr(0.10)),
		"cp2": makeTestBucket(now-2*86400, "vscode-copilot", "claude-opus-4-6", "skill-dump", 900, 300, 0, 0, 2, f64ptr(0.25)),
		"cu1": makeTestBucket(now-4*86400, "cursor", "claude-opus-4-6", "web-app", 1200, 300, 0, 0, 1, f64ptr(0.40)),
		"cu2": makeTestBucket(now-5*86400, "cursor-agent", "gpt-5.4", "web-app", 800, 100, 0, 0, 1, f64ptr(0.15)),
		"old": makeTestBucket(now-60*86400, "claude", "claude-opus-4-6", "agent-coord", 99999, 0, 0, 0, 99, f64ptr(99.0)),
	}

	specs := []ProviderAnalyticsSpec{
		{Provider: "", ResetsAt: 0, WindowSec: 7 * 86400},
		{Provider: "claude", ResetsAt: now + 2*86400, WindowSec: 7 * 86400},
		{Provider: "codex", ResetsAt: now + 3600, WindowSec: 5 * 3600},
		{Provider: "copilot", ResetsAt: now + 10*86400, WindowSec: 30 * 86400},
		{Provider: "cursor", ResetsAt: 0, WindowSec: 7 * 86400},
		{Provider: "gemini", ResetsAt: 0, WindowSec: 7 * 86400},
	}

	assertSummaryEq := func(label string, got, want ProviderAnalyticsSummary) {
		t.Helper()
		const eps = 1e-9
		if got.Provider != want.Provider || got.Window30dTokens != want.Window30dTokens ||
			got.Window30dHasCost != want.Window30dHasCost || got.TopModel != want.TopModel ||
			math.Abs(got.Window30dCost-want.Window30dCost) > eps {
			t.Fatalf("%s summary mismatch:\ngot:  %+v\nwant: %+v", label, got, want)
		}
		if len(got.Daily) != len(want.Daily) {
			t.Fatalf("%s daily len %d != %d", label, len(got.Daily), len(want.Daily))
		}
		for i := range got.Daily {
			g, w := got.Daily[i], want.Daily[i]
			if g.Date != w.Date || g.Tokens != w.Tokens || g.Turns != w.Turns || g.HasCost != w.HasCost ||
				g.TopModel != w.TopModel || g.TopModelTokens != w.TopModelTokens ||
				math.Abs(g.Cost-w.Cost) > eps || math.Abs(g.TopModelCost-w.TopModelCost) > eps {
				t.Fatalf("%s daily[%d] mismatch:\ngot:  %+v\nwant: %+v", label, i, g, w)
			}
		}
		if len(got.RecentWindows) != len(want.RecentWindows) {
			t.Fatalf("%s recent len %d != %d", label, len(got.RecentWindows), len(want.RecentWindows))
		}
		for i := range got.RecentWindows {
			g, w := got.RecentWindows[i], want.RecentWindows[i]
			if g.Label != w.Label || g.StartTS != w.StartTS || g.EndTS != w.EndTS ||
				g.Tokens != w.Tokens || g.Turns != w.Turns || g.HasCost != w.HasCost ||
				g.TopModel != w.TopModel || math.Abs(g.Cost-w.Cost) > eps {
				t.Fatalf("%s recent[%d] mismatch:\ngot:  %+v\nwant: %+v", label, i, g, w)
			}
		}
		if len(got.TopProjects) != len(want.TopProjects) {
			t.Fatalf("%s top_projects len %d != %d", label, len(got.TopProjects), len(want.TopProjects))
		}
		for i := range got.TopProjects {
			g, w := got.TopProjects[i], want.TopProjects[i]
			if g.Repo != w.Repo || g.Tokens != w.Tokens || g.Turns != w.Turns ||
				g.HasCost != w.HasCost || g.SharePct != w.SharePct || math.Abs(g.Cost-w.Cost) > eps {
				t.Fatalf("%s project[%d] mismatch:\ngot:  %+v\nwant: %+v", label, i, g, w)
			}
		}
	}

	gotAll := BuildAllProviderAnalytics(buckets, specs, now)
	if len(gotAll) != len(specs) {
		t.Fatalf("len(gotAll) = %d, want %d", len(gotAll), len(specs))
	}
	for _, sp := range specs {
		key := sp.Provider
		if key == "" {
			key = "all"
		}
		got, ok := gotAll[key]
		if !ok {
			t.Fatalf("missing key %q in BuildAllProviderAnalytics", key)
		}
		want := BuildProviderAnalytics(buckets, sp.Provider, sp.ResetsAt, sp.WindowSec, now)
		assertSummaryEq("batch/"+key, got, want)
	}

	// Verify UsageTracker.BuildAllProviderAnalytics wrapper.
	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.ensureLoaded()
	tr.state.Buckets = buckets
	trAll := tr.BuildAllProviderAnalytics(specs, now)
	if len(trAll) != len(gotAll) {
		t.Fatalf("tracker BuildAllProviderAnalytics len %d != %d", len(trAll), len(gotAll))
	}
	for k, want := range gotAll {
		assertSummaryEq("tracker/"+k, trAll[k], want)
	}
}

func TestScanAgentStorageCacheHitMtimeInvalidationAndExpiry(t *testing.T) {
	home := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_200_000, 0)
	setConst(t, &storageNowFn, func() time.Time { return curNow })
	setConst(t, &storageCacheTTL, 60*time.Second)

	p1 := filepath.Join(home, ".claude", "projects", "p1")
	p2 := filepath.Join(home, ".claude", "projects", "p2")
	jsonlDir := filepath.Join(p1, "dir.jsonl")
	writeSizedFile(t, filepath.Join(p1, "a.jsonl"), 1000)
	writeSizedFile(t, filepath.Join(p2, "b.jsonl"), 2000)
	writeSizedFile(t, filepath.Join(jsonlDir, "nested.jsonl"), 400)
	writeSizedFile(t, filepath.Join(home, ".codex", "sessions", "2026", "12", "13", "rollout-1.jsonl"), 500)

	// Symlink outside home must still be ignored by both walk and cached walk.
	outside := filepath.Join(t.TempDir(), "giant.bin")
	writeSizedFile(t, outside, 900_000)
	_ = os.Symlink(outside, filepath.Join(p1, "link.jsonl"))

	// 1. Cold walk populates <stateDir>/storage-cache.json.
	rep1 := ScanAgentStorage(home, 10000)
	if rep1.TotalFiles != 4 || rep1.TotalBytes != 3900 {
		t.Fatalf("cold scan = (%d files, %d bytes), want (4, 3900)", rep1.TotalFiles, rep1.TotalBytes)
	}
	cachePath := filepath.Join(stateDir, "storage-cache.json")
	rawCache, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("expected %s to exist: %v", cachePath, err)
	}
	var cf storageCacheFile
	if err := json.Unmarshal(rawCache, &cf); err != nil || cf.Version != storageCacheVersion {
		t.Fatalf("invalid storage-cache.json: err=%v cf=%+v", err, cf)
	}
	dirCache := loadStorageDirs(filepath.Join(stateDir, "storage-dirs.bin.zst"))
	if dirCache == nil {
		t.Fatalf("expected storage-dirs.bin.zst to exist and decode cleanly")
	}
	if _, ok := dirCache.Dirs[jsonlDir]; !ok {
		t.Fatalf("expected .jsonl-named directory %q to be memoized in storage-dirs.bin.zst", jsonlDir)
	}

	// 2. Append in-place to p1/a.jsonl while keeping p1's dir mtime unchanged:
	// within TTL, cache hit skips re-walking and returns cached 3900 bytes.
	p1InfoBefore, err := os.Lstat(p1)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(p1, "a.jsonl"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 500)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	_ = os.Chtimes(p1, p1InfoBefore.ModTime(), p1InfoBefore.ModTime())

	curNow = curNow.Add(5 * time.Second)
	rep2 := ScanAgentStorage(home, 10000)
	if rep2.TotalFiles != 4 || rep2.TotalBytes != 3900 {
		t.Fatalf("warm cache hit = (%d files, %d bytes), want cached (4, 3900)", rep2.TotalFiles, rep2.TotalBytes)
	}

	// 3. Modify p2 by adding c.jsonl (changing p2's mtime): Report invalidates
	// immediately and re-walks p2 (+700), while unchanged p1 still hits memo!
	p2InfoBefore, err := os.Lstat(p2)
	if err != nil {
		t.Fatal(err)
	}
	writeSizedFile(t, filepath.Join(p2, "c.jsonl"), 700)
	p2InfoAfter, err := os.Lstat(p2)
	if err != nil {
		t.Fatal(err)
	}
	if !p2InfoAfter.ModTime().After(p2InfoBefore.ModTime()) {
		tNext := p2InfoBefore.ModTime().Add(time.Second)
		_ = os.Chtimes(p2, tNext, tNext)
	}

	curNow = curNow.Add(5 * time.Second)
	rep3 := ScanAgentStorage(home, 10000)
	if rep3.TotalFiles != 5 || rep3.TotalBytes != 4600 {
		t.Fatalf("after p2 mtime change = (%d files, %d bytes), want (5, 4600)", rep3.TotalFiles, rep3.TotalBytes)
	}

	// 4. Advance clock past storageCacheTTL (60s): report TTL expires, while
	// 24h dir memos remain valid and avoid a full 200k-file re-walk.
	curNow = curNow.Add(61 * time.Second)
	rep4a := ScanAgentStorage(home, 10000)
	if rep4a.TotalFiles != 5 || rep4a.TotalBytes != 4600 {
		t.Fatalf("past report TTL within dir-memo TTL = (%d files, %d bytes), want (5, 4600)", rep4a.TotalFiles, rep4a.TotalBytes)
	}

	// 4b. Advance clock past storageDirMemoTTL (24h): dir-memo expiry forces a
	// full re-walk and picks up the 500 in-place bytes appended to p1/a.jsonl.
	curNow = curNow.Add(storageDirMemoTTL + time.Second)
	rep4 := ScanAgentStorage(home, 10000)
	if rep4.TotalFiles != 5 || rep4.TotalBytes != 5100 {
		t.Fatalf("after dir-memo TTL expiry = (%d files, %d bytes), want (5, 5100)", rep4.TotalFiles, rep4.TotalBytes)
	}

	// 5. Remove .jsonl-named directory and ensure mtime invalidation drops it.
	p1InfoBeforeRm, err := os.Lstat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(jsonlDir); err != nil {
		t.Fatal(err)
	}
	if p1InfoAfterRm, err := os.Lstat(p1); err == nil && !p1InfoAfterRm.ModTime().After(p1InfoBeforeRm.ModTime()) {
		tNext := p1InfoBeforeRm.ModTime().Add(time.Second)
		_ = os.Chtimes(p1, tNext, tNext)
	}
	rep5 := ScanAgentStorage(home, 10000)
	if rep5.TotalFiles != 4 || rep5.TotalBytes != 4700 {
		t.Fatalf("after removing .jsonl dir = (%d files, %d bytes), want (4, 4700)", rep5.TotalFiles, rep5.TotalBytes)
	}

	// 6. Different maxWalkFiles must not reuse truncated report cache.
	repCap := ScanAgentStorage(home, 2)
	if !repCap.Truncated || repCap.TotalFiles > 2 {
		t.Fatalf("expected truncated cap=2 report, got %+v", repCap)
	}
	repFull := ScanAgentStorage(home, 10000)
	if repFull.Truncated || repFull.TotalFiles != 4 || repFull.TotalBytes != 4700 {
		t.Fatalf("full walk after capped walk unexpected: %+v", repFull)
	}
}

func TestScanAgentStorageDoesNotCacheReportWhenContributingDirsTrimmed(t *testing.T) {
	home := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_200_000, 0)
	setConst(t, &storageNowFn, func() time.Time { return curNow })
	setConst(t, &storageCacheTTL, 60*time.Second)
	setConst(t, &storageCacheMaxDirs, 3)

	// 6 contributing directories: .claude, .claude/projects, and sub1..sub4.
	var leafDirs []string
	for i := 1; i <= 4; i++ {
		d := filepath.Join(home, ".claude", "projects", fmt.Sprintf("sub-%d", i))
		writeSizedFile(t, filepath.Join(d, "a.jsonl"), 100)
		leafDirs = append(leafDirs, d)
	}

	rep1 := ScanAgentStorage(home, 10000)
	if rep1.TotalFiles != 4 || rep1.TotalBytes != 400 {
		t.Fatalf("initial scan = (%d, %d), want (4, 400)", rep1.TotalFiles, rep1.TotalBytes)
	}

	cachePath := filepath.Join(stateDir, "storage-cache.json")
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	var cf storageCacheFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		t.Fatalf("unmarshal cache: %v", err)
	}
	dirCache := loadStorageDirs(filepath.Join(stateDir, "storage-dirs.bin.zst"))
	if dirCache == nil {
		t.Fatal("expected storage-dirs.bin.zst to exist")
	}
	if len(dirCache.Dirs) > 3 {
		t.Fatalf("expected Dirs trimmed to <=3, got %d", len(dirCache.Dirs))
	}
	if len(cf.Reports) != 0 {
		t.Fatalf("expected no report snapshot cached when contributing dirs were trimmed, got %+v", cf.Reports)
	}

	// Pick an evicted leaf directory and add a file inside it; ancestors' mtimes
	// remain unchanged, yet ScanAgentStorage must observe the new file.
	var evictedLeaf string
	for _, d := range leafDirs {
		if _, ok := dirCache.Dirs[d]; !ok {
			evictedLeaf = d
			break
		}
	}
	if evictedLeaf == "" {
		t.Fatalf("expected at least one leaf dir to be evicted from dirCache.Dirs=%v", dirCache.Dirs)
	}
	writeSizedFile(t, filepath.Join(evictedLeaf, "b.jsonl"), 250)

	curNow = curNow.Add(5 * time.Second)
	rep2 := ScanAgentStorage(home, 10000)
	if rep2.TotalFiles != 5 || rep2.TotalBytes != 650 {
		t.Fatalf("scan after modifying evicted leaf = (%d, %d), want (5, 650)", rep2.TotalFiles, rep2.TotalBytes)
	}

	// Also verify tryCachedStorageReport refuses to serve a report snapshot if
	// any of its contributing Dirs are missing from the dir cache.
	specs := agentStorageSpecs(home)
	sig := buildStorageSpecsSignature(home, 10000, specs)
	fakeCache := &storageCacheFile{
		Version: storageCacheVersion,
		Reports: map[string]storageReportMemo{
			sig: {
				Report: AgentStorageReport{TotalFiles: 999, TotalBytes: 99999},
				Agents: map[string]storageAgentReportMemo{
					"claude": {
						Paths:    specs[0].paths,
						Entry:    AgentStorageEntry{Agent: "claude", Files: 999, Bytes: 99999, Paths: specs[0].paths},
						HasEntry: true,
						DirCount: 1,
						DirHash:  storageDirEntryHash(leafDirs[0], 123),
						Complete: true,
					},
				},
				CachedAt: curNow.Unix(),
			},
		},
	}
	emptyDirs := &storageDirCache{Dirs: map[string]storageDirMemo{}}
	if _, hit := tryCachedStorageReport(fakeCache, emptyDirs, sig, specs, 2, curNow.Unix(), 60, 86400); hit {
		t.Fatal("expected tryCachedStorageReport to reject snapshot with evicted dir dependency")
	}
}

func TestScanAgentStorageDifferentMaxWalkFilesDoesNotValidateStaleFullReport(t *testing.T) {
	home := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_200_000, 0)
	setConst(t, &storageNowFn, func() time.Time { return curNow })
	setConst(t, &storageCacheTTL, 60*time.Second)

	p1 := filepath.Join(home, ".claude", "projects", "p1")
	p2 := filepath.Join(home, ".claude", "projects", "p2")
	writeSizedFile(t, filepath.Join(p1, "a.jsonl"), 1000)
	writeSizedFile(t, filepath.Join(p2, "b.jsonl"), 2000)
	writeSizedFile(t, filepath.Join(p2, "c.jsonl"), 500)

	// 1. Full scan populates cached report for maxWalkFiles=10000.
	repFull1 := ScanAgentStorage(home, 10000)
	if repFull1.Truncated || repFull1.TotalFiles != 3 || repFull1.TotalBytes != 3500 {
		t.Fatalf("initial full scan = %+v, want (3, 3500)", repFull1)
	}

	// 2. Add a file to p2 (advancing p2's mtime).
	p2Before, err := os.Lstat(p2)
	if err != nil {
		t.Fatal(err)
	}
	writeSizedFile(t, filepath.Join(p2, "d.jsonl"), 800)
	if p2After, err := os.Lstat(p2); err == nil && !p2After.ModTime().After(p2Before.ModTime()) {
		tNext := p2Before.ModTime().Add(time.Second)
		_ = os.Chtimes(p2, tNext, tNext)
	}

	// 3. Capped scan with a different maxWalkFiles updates shared cf.Dirs[p2] to
	// the new mtime, which must NOT falsely validate the older full report.
	curNow = curNow.Add(5 * time.Second)
	repCap := ScanAgentStorage(home, 2)
	if !repCap.Truncated || repCap.TotalFiles > 2 {
		t.Fatalf("expected truncated cap=2 scan, got %+v", repCap)
	}

	// 4. Subsequent full scan must invalidate the stale full report and return
	// the updated counts (4 files, 4300 bytes).
	curNow = curNow.Add(5 * time.Second)
	repFull2 := ScanAgentStorage(home, 10000)
	if repFull2.Truncated || repFull2.TotalFiles != 4 || repFull2.TotalBytes != 4300 {
		t.Fatalf("full scan after capped scan = %+v, want (4, 4300)", repFull2)
	}
}

func TestScanAgentStorageCorruptCacheAndConcurrentRace(t *testing.T) {
	home := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	writeSizedFile(t, filepath.Join(home, ".claude", "projects", "p1", "s1.jsonl"), 1200)
	writeSizedFile(t, filepath.Join(home, ".codex", "sessions", "2026", "12", "13", "rollout-1.jsonl"), 800)

	cachePath := filepath.Join(stateDir, "storage-cache.json")
	for _, bad := range []string{`{"version":1,"dirs":{`, `{"version":999,"dirs":{}}`} {
		if err := os.WriteFile(cachePath, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		rep := ScanAgentStorage(home, 10000)
		if rep.TotalFiles != 2 || rep.TotalBytes != 2000 {
			t.Fatalf("corrupt/wrong-version cache fallback = (%d, %d), want (2, 2000)", rep.TotalFiles, rep.TotalBytes)
		}
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				rep := ScanAgentStorage(home, 10000)
				if rep.TotalFiles < 2 {
					t.Errorf("unexpected TotalFiles=%d", rep.TotalFiles)
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkScanAgentStorageCached(b *testing.B) {
	home := b.TempDir()
	stateDir := b.TempDir()
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)
	payload := []byte(`{"type":"assistant","tokens":123}`)
	for d := 0; d < 50; d++ {
		dir := filepath.Join(home, ".claude", "projects", fmt.Sprintf("proj-%02d", d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := 0; f < 100; f++ {
			p := filepath.Join(dir, fmt.Sprintf("sess-%03d.jsonl", f))
			if err := os.WriteFile(p, payload, 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}

	b.Run("WarmInMemReport", func(b *testing.B) {
		_ = ScanAgentStorage(home, 200000) // prime cache
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rep := ScanAgentStorage(home, 200000)
			if rep.TotalFiles != 5000 {
				b.Fatalf("expected 5000 files, got %d", rep.TotalFiles)
			}
		}
	})

	b.Run("WarmDiskCacheLoad", func(b *testing.B) {
		_ = ScanAgentStorage(home, 200000) // prime disk cache
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			resetStorageCacheMemForTest()
			b.StartTimer()
			rep := ScanAgentStorage(home, 200000)
			if rep.TotalFiles != 5000 {
				b.Fatalf("expected 5000 files, got %d", rep.TotalFiles)
			}
		}
	})
}
