package meter

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTuiMouseDecodeAndClickNavigation(t *testing.T) {
	t.Parallel()
	// 1. SGR press, release, wheel up/down, right-click + interleaved chars.
	evs := tuiDecodeKeys("\x1b[<0;25;2M\x1b[<0;25;2m\x1b[<65;10;10M\x1b[<64;10;10M\x1b[<2;12;8Mq")
	if len(evs) != 6 {
		t.Fatalf("expected 6 events, got %d: %+v", len(evs), evs)
	}
	assertEq(t, evs[0].kind, keyMouse)
	assertEq(t, evs[0].mouseBtn, 0)
	assertEq(t, evs[0].mouseCol, 25)
	assertEq(t, evs[0].mouseRow, 2)
	assertEq(t, evs[0].mouseRelease, false)
	assertEq(t, evs[1].mouseRelease, true)
	assertEq(t, evs[2].mouseBtn, 65)
	assertEq(t, evs[3].mouseBtn, 64)
	assertEq(t, evs[4].mouseBtn, 2)
	assertEq(t, evs[5].kind, keyChar)
	assertEq(t, evs[5].ch, 'q')

	// 2. Tab clicks work accurately across wide, compact, and mobile widths (with DEV bar).
	now := time.Now().Unix()
	for _, w := range []int{140, 80, 44} {
		m := sampleTuiModel(now)
		m.devBar = "codexbar-features - deadbee - 2026-12-14 06:00 UTC"
		m.renderFrame(w, 30, false)
		if m.layout.tabRow != 2 {
			t.Fatalf("width=%d with DEV bar: expected tabRow=2, got %d", w, m.layout.tabRow)
		}
		for target := tuiTab(0); target < tuiTabCount; target++ {
			z := m.layout.tabZones[target]
			if z.start <= 0 || z.end < z.start {
				t.Fatalf("width=%d tab=%d invalid zone %+v", w, target, z)
			}
			midCol := (z.start + z.end) / 2
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: midCol, mouseRow: m.layout.tabRow})
			if m.tab != target {
				t.Fatalf("width=%d click (%d,%d): got tab %d, want %d", w, midCol, m.layout.tabRow, m.tab, target)
			}
			m.renderFrame(w, 30, false) // refresh zones after active tab expands on mobile
		}
	}

	// 3. List row click selects; clicking already-selected row activates; right-click backs out.
	m := sampleTuiModel(now)
	m.tab = tuiTabUsage
	m.renderFrame(130, 32, false)
	if m.layout.listCount < 2 {
		t.Fatalf("expected >=2 visible usage rows, got %d", m.layout.listCount)
	}
	// Click row 1 (codex) -> moves cursor to 1 without drilling yet.
	row1 := m.layout.listStartRow + 1
	req, _, _ := m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 10, mouseRow: row1})
	if req || m.cursor[tuiTabUsage] != 1 || m.usageBy() != "agent" {
		t.Fatalf("first click on row 1 should select it: cursor=%d by=%q req=%v", m.cursor[tuiTabUsage], m.usageBy(), req)
	}
	// Second click on row 1 -> activates (drills into codex models).
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 10, mouseRow: row1})
	if !req || m.filterAgent() != "codex" || m.usageBy() != "model" || !m.drillFromAgent {
		t.Fatalf("second click on selected agent row should drill down: agent=%q by=%q drill=%v", m.filterAgent(), m.usageBy(), m.drillFromAgent)
	}
	// Right-click -> backs out of drill-down.
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 2, mouseCol: 10, mouseRow: row1})
	if !req || m.usageBy() != "agent" || m.filterAgent() != "" {
		t.Fatalf("right click should back out of drill-down: by=%q agent=%q", m.usageBy(), m.filterAgent())
	}

	// 4. Wheel down/up scrolls cursor on Quotas tab.
	m.tab = tuiTabQuotas
	m.renderFrame(130, 30, false)
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 65, mouseCol: 15, mouseRow: 10})
	assertEq(t, m.cursor[tuiTabQuotas], 1)
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 64, mouseCol: 15, mouseRow: 10})
	assertEq(t, m.cursor[tuiTabQuotas], 0)

	// 5. Clicking selected lease in Jobs tab opens full-screen Job Graph View; right-click closes it.
	m.tab = tuiTabLeases
	m.renderFrame(130, 32, false)
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 15, mouseRow: m.layout.listStartRow})
	if !m.jobViewOpen {
		t.Fatal("clicking selected lease row should open full-screen job graph view")
	}
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 2, mouseCol: 15, mouseRow: 10})
	if m.jobViewOpen {
		t.Fatal("right-click should close full-screen job graph view")
	}
}

func TestTuiPrivacyRedactionLevelsAndToggle(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.devBar = "secret-feature-branch - 1234567 - 2026-12-14 06:00 UTC"
	m.snap.host = "MacBookPro.localdomain"
	m.snap.quotas = append(m.snap.quotas, AccountQuota{
		Name: "alice@secretcorp.com", Provider: "claude", Account: "alice@secretcorp.com",
		Plan: "max_20x", Source: "cached@lin-secret.taile584c3.ts.net", FetchedAt: now - 10,
		Note:    "token file at /Users/alice/.claude/creds.json",
		Windows: []QuotaWindow{{Name: "weekly", Remaining: 42, ResetsAt: now + 3600}},
	})
	m.snap.orgCredits = &OrgCreditReport{
		FetchedAt:    now,
		TotalUsedUSD: 8485.20,
		Accounts: []OrgCreditAccount{
			{
				Name: "copilot", Provider: "copilot", Org: "SecretMegaCorp",
				Status: "ok", Source: "live", CreditsUnit: "AIC", CreditsUsed: 848520, UsedUSD: 8485.20,
			},
		},
	}
	m.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "MacBookPro.localdomain", Online: true},
			{Host: "lin-secret.taile584c3.ts.net", Online: true},
		},
	}
	m.snap.linked.Sessions[0].Repo = "secret-alpha-repo"
	m.snap.linked.Sessions[0].Branch = "feat/top-secret"
	m.snap.linked.Sessions[0].Title = "Confidential client migration"
	m.snap.linked.Sessions[0].LinkedPRs = []string{"secret-alpha-repo#99"}

	// Press 'p' once -> privacy level 1 (names).
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'p'})
	assertEq(t, m.privacy, 1)

	sensitiveNames := []string{
		"MacBookPro.localdomain",
		"secret-feature-branch",
		"alice@secretcorp.com",
		"lin-secret.taile584c3.ts.net",
		"/Users/alice",
		"SecretMegaCorp",
		"secret-alpha-repo",
		"feat/top-secret",
		"Confidential client migration",
		"go test -race",
	}
	for tab := tuiTab(0); tab < tuiTabCount; tab++ {
		m.tab = tab
		m.detailOpen[tab] = true
		frame := stripANSI(m.renderFrame(150, 36, false))
		if !strings.Contains(frame, "PRIV:names") {
			t.Fatalf("tab %d privacy=1 missing PRIV:names badge:\n%s", tab, frame)
		}
		if !strings.Contains(frame, "development build") {
			t.Fatalf("tab %d privacy=1 should redact DEV bar branch:\n%s", tab, frame)
		}
		for _, leak := range sensitiveNames {
			if strings.Contains(frame, leak) {
				t.Fatalf("tab %d privacy=1 leaked %q:\n%s", tab, leak, frame)
			}
		}
	}
	// Privacy 1 keeps dollar costs visible.
	m.tab = tuiTabUsage
	if !strings.Contains(stripANSI(m.renderFrame(140, 32, false)), "$142.50") {
		t.Fatal("privacy=1 should preserve dollar figures")
	}

	// Press 'p' again -> privacy level 2 (all: also hides costs, AIC credits, lease IDs).
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'p'})
	assertEq(t, m.privacy, 2)
	for tab := tuiTab(0); tab < tuiTabCount; tab++ {
		m.tab = tab
		m.detailOpen[tab] = false
		frame := stripANSI(m.renderFrame(150, 36, false))
		if !strings.Contains(frame, "PRIV:all") {
			t.Fatalf("tab %d privacy=2 missing PRIV:all badge:\n%s", tab, frame)
		}
		for _, leak := range append(append([]string(nil), sensitiveNames...), "$142.50", "$48.20", "$8485.20", "848,520 AIC", "L101") {
			if strings.Contains(frame, leak) {
				t.Fatalf("tab %d privacy=2 leaked %q:\n%s", tab, leak, frame)
			}
		}
		// Ensure money masking preserves exact box right-border alignment.
		for _, ln := range strings.Split(frame, "\n") {
			if strings.HasPrefix(ln, "╭") && !strings.HasSuffix(ln, "╮") {
				t.Fatalf("tab %d privacy=2 shifted top box border: %q", tab, ln)
			}
			if strings.HasPrefix(ln, "│") && !strings.HasSuffix(ln, "│") {
				t.Fatalf("tab %d privacy=2 shifted box side border: %q", tab, ln)
			}
		}
	}
	// Job Graph View also respects privacy level 2.
	m.tab = tuiTabLeases
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.jobViewOpen {
		t.Fatal("expected job view to open")
	}
	jFrame := stripANSI(m.renderFrame(130, 30, false))
	for _, leak := range []string{"MacBookPro.localdomain", "secret-feature-branch", "go test -race", "L101"} {
		if strings.Contains(jFrame, leak) {
			t.Fatalf("job view privacy=2 leaked %q:\n%s", leak, jFrame)
		}
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})

	// Press 'p' third time -> back to 0 (off); original live data was never mutated!
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'p'})
	assertEq(t, m.privacy, 0)
	m.tab = tuiTabSessions
	restored := stripANSI(m.renderFrame(150, 34, false))
	if !strings.Contains(restored, "MacBookPro.localdomain") || !strings.Contains(restored, "secret-alpha-repo") {
		t.Fatalf("disabling privacy should restore live unredacted snapshot:\n%s", restored)
	}
}

func TestTuiPrivacyAndNoMouseCLIFlags(t *testing.T) {
	t.Parallel()
	a, err := parseArgs([]string{"tui", "--privacy", "2", "--no-mouse"})
	if err != nil {
		t.Fatalf("parseArgs failed: %v", err)
	}
	assertEq(t, a.Privacy, 2)
	assertEq(t, a.NoMouse, true)
	m := newTuiModel(a, &ElasticConfig{})
	assertEq(t, m.privacy, 2)
	assertEq(t, m.mouseEnabled, false)

	for _, bad := range []string{"-1", "3", "abc"} {
		if _, err := parseArgs([]string{"tui", "--privacy", bad}); err == nil {
			t.Fatalf("expected error for --privacy %s", fmt.Sprintf("%q", bad))
		}
	}
}

func TestTuiUsageDrillDownShowsLoadingInsteadOfStaleRows(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.snap.usageBy = "agent"
	m.snap.usageSince = "7d"
	m.tab = tuiTabUsage

	// Press Enter on claude -> drills into models; while async fetch runs (usagePending=true),
	// never display stale agent rows under the "Usage by MODEL [claude]" header.
	req, _, _ := m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !req || m.usageBy() != "model" || m.filterAgent() != "claude" {
		t.Fatalf("expected drill into claude models, got req=%v by=%q agent=%q", req, m.usageBy(), m.filterAgent())
	}
	m.usagePending = true
	frame := stripANSI(m.renderFrame(130, 30, false))
	if !strings.Contains(frame, "Loading claude models (7d)") || !strings.Contains(frame, "loading...") {
		t.Fatalf("expected immediate loading indicator during agent->model drill-down:\n%s", frame)
	}
	if strings.Contains(frame, "$142.50") || strings.Contains(frame, "codex") {
		t.Fatalf("drill-down showed stale previous agent rows while loading:\n%s", frame)
	}

	// Press Esc -> returns to AGENT; while async fetch runs, show Loading instead of stale models.
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyEsc})
	if !req || m.usageBy() != "agent" || m.filterAgent() != "" {
		t.Fatalf("expected back to all agents, got req=%v by=%q agent=%q", req, m.usageBy(), m.filterAgent())
	}
	m.usagePending = true
	frameBack := stripANSI(m.renderFrame(130, 30, false))
	if !strings.Contains(frameBack, "Loading usage by AGENT (7d)") {
		t.Fatalf("expected loading indicator when backing out to agents:\n%s", frameBack)
	}
}

func TestTui30DayTrendHoverClickAndKeyboardInspect(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.tab = tuiTabUsage

	// Build 30 daily points ending 2026-12-13 with a distinct peak on Dec 13.
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	daily := make([]DailyPoint, 30)
	var totTok int64
	var totCost float64
	for i := 0; i < 30; i++ {
		d := base.AddDate(0, 0, i).Format("2006-01-02")
		tok := int64(50_000_000 + i*5_000_000)
		cost := 25.0 + float64(i)*3.0
		tm := "claude-sonnet-4-6"
		tmCost := cost * 0.7
		if i == 29 {
			tok = 877_400_000
			cost = 371.67
			tm = "claude-opus-4-6"
			tmCost = 298.40
		}
		daily[i] = DailyPoint{
			Date: d, Tokens: tok, Cost: cost, HasCost: true, Turns: int64(200 + i*10),
			TopModel: tm, TopModelTokens: tok * 7 / 10, TopModelCost: tmCost,
		}
		totTok += tok
		totCost += cost
	}
	m.snap.allAnalytics = ProviderAnalyticsSummary{
		Window30dTokens:  totTok,
		Window30dCost:    totCost,
		Window30dHasCost: true,
		Daily:            daily,
	}

	// Render once to populate chart layout coordinates.
	m.renderFrame(130, 32, true)
	if m.layout.chartPlotWidth <= 0 || m.layout.chartDayCount != 30 {
		t.Fatalf("expected valid 30-day chart hit zone, got %+v", m.layout)
	}

	// 1. Hover over the rightmost column (Dec 13) -> live preview without pinning.
	rightCol := m.layout.chartPlotStartCol + m.layout.chartPlotWidth - 1
	midRow := (m.layout.chartTopRow + m.layout.chartBotRow) / 2
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: rightCol, mouseRow: midRow})
	assertEq(t, m.trendDayIdx, 29)
	assertEq(t, m.trendPinned, false)
	hoverFrame := stripANSI(m.renderFrame(130, 32, true))
	for _, want := range []string{"Dec 13", "$371.67", "877.4M tok", "claude-opus-4-6", "$298.40", "▲"} {
		if !strings.Contains(hoverFrame, want) {
			t.Fatalf("hovered 30-day chart missing %q:\n%s", want, hoverFrame)
		}
	}

	// 2. Hover outside chart -> clears unpinned preview.
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 1, mouseRow: 1})
	assertEq(t, m.trendDayIdx, -1)

	// 3. Left-click (press + release) on rightmost column -> pins Dec 13; hovering away keeps it pinned.
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: rightCol, mouseRow: midRow})
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: rightCol, mouseRow: midRow, mouseRelease: true})
	assertEq(t, m.trendDayIdx, 29)
	assertEq(t, m.trendPinned, true)
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 35, mouseCol: 1, mouseRow: 1})
	assertEq(t, m.trendDayIdx, 29)

	// 4. Keyboard '[' steps back to Dec 12; ']' steps forward to Dec 13; Esc clears pin.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '['})
	assertEq(t, m.trendDayIdx, 28)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: ']'})
	assertEq(t, m.trendDayIdx, 29)

	// Privacy level 2 on inspected day preserves box right borders and masks money.
	m.privacy = 2
	privFrame := stripANSI(m.renderFrame(130, 32, false))
	if strings.Contains(privFrame, "$371.67") || strings.Contains(privFrame, "$298.40") {
		t.Fatalf("privacy=2 leaked inspected day dollars:\n%s", privFrame)
	}
	for _, ln := range strings.Split(privFrame, "\n") {
		if strings.HasPrefix(ln, "│") && !strings.HasSuffix(ln, "│") {
			t.Fatalf("privacy=2 inspected day shifted box border: %q", ln)
		}
	}
	m.privacy = 0

	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.trendPinned, false)
	assertEq(t, m.trendDayIdx, -1)

	// 5. 'd' jumps straight to peak day (Dec 13) and toggles off on second press.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'd'})
	assertEq(t, m.trendDayIdx, 29)
	assertEq(t, m.trendPinned, true)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'd'})
	assertEq(t, m.trendDayIdx, -1)
	assertEq(t, m.trendPinned, false)
}

func TestTuiPrivacyRedactionClosesAllLeakGaps(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)

	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.showBedside = true
	m.snap.statusErr = `dial unix /Users/alice/.local/state/agent-coord/sock: connect refused on MacBookPro.localdomain (fallback C:\Users\alice\AppData\Local\agent-coord\pipe)`
	m.snap.bedsideErr = `open /home/bob/bedside/metrics.db failed for bob@secretcorp.com on lin-secret.ts.net`
	m.snap.quotaErr = `read /Users/alice/.claude/creds.json failed`
	m.snap.allAnalytics = ProviderAnalyticsSummary{
		Provider:         "all",
		Window30dTokens:  500_000,
		Window30dCost:    12.34,
		Window30dHasCost: true,
		TopProjects: []ProjectUsageRow{
			{Repo: "top-secret-monorepo", Tokens: 400_000, Cost: 10.0, HasCost: true, SharePct: 80},
			{Repo: "client-private-app", Tokens: 100_000, Cost: 2.34, HasCost: true, SharePct: 20},
		},
	}
	m.snap.linked.Sessions[0].Cwd = "/Users/alice/src/top-secret-monorepo"
	m.snap.linked.PRs = []LinkedPR{
		{
			Key:     "top-secret-monorepo#77",
			Project: "top-secret-monorepo",
			Number:  77,
			Title:   "Secret PR title",
			Agents:  []string{"claude", "secret-worker-agent"},
		},
	}
	m.snap.storage = &AgentStorageReport{
		TotalBytes: 2048,
		HumanBytes: "2.0 KB",
		TotalFiles: 5,
		Entries: []AgentStorageEntry{
			{
				Agent:      "claude",
				Bytes:      2048,
				HumanBytes: "2.0 KB",
				Files:      5,
				Paths: []string{
					"/Users/alice/.claude/projects/top-secret-monorepo",
					`C:\Users\alice\.codex\sessions`,
				},
			},
		},
	}

	leaks := []string{
		"/Users/alice",
		"/home/bob",
		`C:\Users\alice`,
		"bob@secretcorp.com",
		"MacBookPro.localdomain",
		"lin-secret.ts.net",
		"top-secret-monorepo",
		"client-private-app",
		"secret-worker-agent",
		"Secret PR title",
	}

	for _, level := range []int{1, 2} {
		red, _ := tuiRedactSnapshot(m.snap, level, "agent")
		inspected := strings.Join([]string{
			red.statusErr,
			red.bedsideErr,
			red.quotaErr,
			red.allAnalytics.TopProjects[0].Repo,
			red.allAnalytics.TopProjects[1].Repo,
			red.linked.Sessions[0].Cwd,
			red.linked.PRs[0].Key,
			red.linked.PRs[0].Project,
			red.linked.PRs[0].Title,
			strings.Join(red.linked.PRs[0].Agents, ","),
			strings.Join(red.storage.Entries[0].Paths, ","),
		}, "\n")
		for _, leak := range leaks {
			if strings.Contains(inspected, leak) {
				t.Fatalf("privacy=%d snapshot leaked %q in:\n%s", level, leak, inspected)
			}
		}
		if !strings.HasPrefix(red.linked.Sessions[0].Cwd, "~/path-") {
			t.Fatalf("privacy=%d expected redacted Cwd ~/path-*, got %q", level, red.linked.Sessions[0].Cwd)
		}
		for _, p := range red.storage.Entries[0].Paths {
			if !strings.HasPrefix(p, "~/path-") {
				t.Fatalf("privacy=%d expected redacted storage path ~/path-*, got %q", level, p)
			}
		}

		// Rendered frames across all tabs must also contain zero leaks.
		m.privacy = level
		for tab := tuiTab(0); tab < tuiTabCount; tab++ {
			m.tab = tab
			m.detailOpen[tab] = true
			frame := stripANSI(m.renderFrame(150, 36, false))
			for _, leak := range leaks {
				if strings.Contains(frame, leak) {
					t.Fatalf("tab %d privacy=%d frame leaked %q:\n%s", tab, level, leak, frame)
				}
			}
		}
	}

	// Verify live snapshot was never mutated.
	if !strings.Contains(m.snap.statusErr, "/Users/alice") ||
		!strings.Contains(m.snap.bedsideErr, "/home/bob") ||
		m.snap.allAnalytics.TopProjects[0].Repo != "top-secret-monorepo" ||
		m.snap.linked.Sessions[0].Cwd != "/Users/alice/src/top-secret-monorepo" ||
		!strings.Contains(m.snap.storage.Entries[0].Paths[0], "/Users/alice") {
		t.Fatal("tuiRedactSnapshot mutated live m.snap")
	}
}

func TestTuiPrivacyRedactedSnapshotCachingAndInvalidation(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.privacy = 2
	m.snap.host = "secret-box.local"

	f1 := stripANSI(m.renderFrame(130, 32, false))
	if !m.redactedCacheOK || m.redactedRedactor == nil {
		t.Fatal("expected redacted snapshot cache to be populated")
	}
	firstRedactor := m.redactedRedactor

	// Second render with identical state must reuse cached redactor/snapshot.
	f2 := stripANSI(m.renderFrame(130, 32, false))
	if m.redactedRedactor != firstRedactor || f1 != f2 {
		t.Fatal("expected repeated renderFrame to hit redacted snapshot cache")
	}

	// Bumping snapGen invalidates cache.
	m.bumpSnapGen()
	if m.redactedCacheOK {
		t.Fatal("bumpSnapGen should mark redactedCacheOK=false")
	}
	_ = m.renderFrame(130, 32, false)
	if m.redactedRedactor == firstRedactor {
		t.Fatal("expected new redactor after bumpSnapGen")
	}
	secondRedactor := m.redactedRedactor

	// Changing usageBy invalidates cache.
	m.groupIdx = tuiUsageGroupIndex("repo")
	_ = m.renderFrame(130, 32, false)
	if m.redactedRedactor == secondRedactor {
		t.Fatal("expected new redactor after usageBy change")
	}
	thirdRedactor := m.redactedRedactor

	// Changing privacy level invalidates cache.
	m.privacy = 1
	_ = m.renderFrame(130, 32, false)
	if m.redactedRedactor == thirdRedactor {
		t.Fatal("expected new redactor after privacy level change")
	}
}

func TestTuiMaskMoneyLineFastPathAndMasking(t *testing.T) {
	t.Parallel()
	plain := "claude-opus-4-6   12.3M tokens   42 turns"
	if got := tuiMaskMoneyLine(plain); got != plain {
		t.Fatalf("fast-path line mutated: %q -> %q", plain, got)
	}
	money := "│ Total $142.50 · 848,520 AIC │"
	masked := tuiMaskMoneyLine(money)
	if strings.Contains(masked, "$142.50") || strings.Contains(masked, "848,520") {
		t.Fatalf("money/AIC not masked: %q", masked)
	}
	if len(masked) != len(money) {
		t.Fatalf("masked length = %d, want %d: %q", len(masked), len(money), masked)
	}
}

func TestTuiHasRemoteFleetCaching(t *testing.T) {
	savedHost := fleetHostnameFn
	t.Cleanup(func() { fleetHostnameFn = savedHost })

	var hostCalls atomic.Int32
	fleetHostnameFn = func() (string, error) {
		hostCalls.Add(1)
		return "my-macbook.local", nil
	}

	m := newTuiModel(&Args{}, &ElasticConfig{})
	m.fleetPeers = []string{"local", "lin-big-omarchy"}
	if !m.hasRemoteFleet() {
		t.Fatal("expected remote fleet to be true")
	}
	callsAfterFirst := hostCalls.Load()
	for i := 0; i < 20; i++ {
		if !m.hasRemoteFleet() {
			t.Fatal("cached hasRemoteFleet unexpectedly false")
		}
	}
	if hostCalls.Load() != callsAfterFirst {
		t.Fatalf("hasRemoteFleet invoked hostname %d extra times on cached calls", hostCalls.Load()-callsAfterFirst)
	}

	// Mutating fleetPeers to local-only invalidates cache.
	m.fleetPeers = []string{"local"}
	if m.hasRemoteFleet() {
		t.Fatal("expected local-only fleetPeers to return false")
	}
}

func TestTuiSendOrCancelNonBlockingOnQuit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan int, 1)

	if !tuiSendOrCancel(ctx, ch, 1) {
		t.Fatal("expected send to buffered channel to succeed")
	}
	// Channel is now full; canceling ctx must unblock tuiSendOrCancel immediately.
	done := make(chan bool, 1)
	go func() {
		done <- tuiSendOrCancel(ctx, ch, 2)
	}()
	cancel()
	select {
	case sent := <-done:
		if sent {
			t.Fatal("expected canceled send on full channel to return false")
		}
	case <-time.After(time.Second):
		t.Fatal("tuiSendOrCancel blocked after context cancellation")
	}
}

func TestTuiApplyUsageMsgTimeoutClearsFlagsPreservesData(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.refreshingUsage = true
	m.usagePending = true
	m.notice = "refreshing..."
	origRows := len(m.snap.usage.Rows)
	origTotal := m.snap.usage.Totals.Total
	lastScanAt := int64(1000)

	// 1. Stale sequence is ignored without clearing in-flight flags.
	if m.applyUsageMsg(tuiUsageMsg{seq: 1, canceled: true}, 2, &lastScanAt) {
		t.Fatal("stale sequence should be ignored")
	}
	if !m.refreshingUsage || !m.usagePending {
		t.Fatal("stale sequence must not clear active refresh flags")
	}

	// 2. Current sequence timeout clears flags & notice while preserving valid data.
	if !m.applyUsageMsg(tuiUsageMsg{seq: 2, canceled: true}, 2, &lastScanAt) {
		t.Fatal("current sequence timeout should trigger redraw")
	}
	if m.refreshingUsage || m.usagePending {
		t.Fatal("timeout completion must clear refreshingUsage and usagePending")
	}
	if m.notice != "" {
		t.Fatalf("expected refreshing notice cleared, got %q", m.notice)
	}
	if len(m.snap.usage.Rows) != origRows || m.snap.usage.Totals.Total != origTotal {
		t.Fatal("timeout completion must preserve existing valid usage snapshot")
	}
	if lastScanAt != 1000 {
		t.Fatalf("timeout completion must not advance lastScanAt: got %d", lastScanAt)
	}

	// 3. Normal completion updates data, lastScanAt, and snapGen.
	prevGen := m.snapGen
	m.refreshingUsage = true
	ok := m.applyUsageMsg(tuiUsageMsg{
		seq:     3,
		rep:     UsageReport{Totals: UsageRow{Key: "total", Total: 9999}},
		scanned: true,
		now:     2000,
	}, 3, &lastScanAt)
	if !ok || m.refreshingUsage || m.snap.usage.Totals.Total != 9999 || lastScanAt != 2000 || m.snapGen != prevGen+1 {
		t.Fatalf("normal completion state unexpected: ok=%v refreshing=%v total=%d lastScan=%d gen=%d",
			ok, m.refreshingUsage, m.snap.usage.Totals.Total, lastScanAt, m.snapGen)
	}
}

func TestTuiApplyStatusMsgIdleSkipsSnapGenAndRedraw(t *testing.T) {
	t.Parallel()
	baseNow := int64(1797210000) // divisible by 60
	m := sampleTuiModel(baseNow)
	m.privacy = 2
	m.snap.loadedStatus = false
	m.snap.status = nil
	m.snap.statusErr = ""

	makeStatus := func(heapBytes int, load0 float64, leases []any) map[string]any {
		return map[string]any{
			"capacity":  map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"free":      map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"available": float64(48 * GiB),
			"load":      []any{load0, 0.5, 0.4},
			"pressure": map[string]any{
				"host": map[string]any{
					"cpu":    map[string]any{"some": 0.1},
					"memory": map[string]any{"some": 0.0},
					"io":     map[string]any{"some": 0.2},
				},
			},
			"leases":  leases,
			"queue":   []any{},
			"locks":   map[string]any{},
			"service": map[string]any{"heap_inuse": heapBytes},
			"quota":   map[string]any{"age_sec": heapBytes},
		}
	}

	// 1. First load marks loadedStatus=true, bumps snapGen, and requests redraw.
	gen0 := m.snapGen
	if !m.applyStatusMsg(tuiStatusMsg{st: makeStatus(1000, 0.51, nil), now: baseNow}) {
		t.Fatal("first status load must redraw")
	}
	if !m.snap.loadedStatus || m.snapGen != gen0+1 {
		t.Fatalf("expected loadedStatus=true and snapGen=%d, got loaded=%v gen=%d", gen0+1, m.snap.loadedStatus, m.snapGen)
	}

	// Prime the redacted snapshot cache.
	_ = m.renderFrame(130, 32, false)
	if !m.redactedCacheOK || m.redactedRedactor == nil {
		t.Fatal("expected redacted snapshot cache to be populated")
	}
	cachedRedactor := m.redactedRedactor
	genAfterFirst := m.snapGen

	// 2. Idle poll in the same minute with only daemon-internal noise (service/quota
	//    and sub-0.1 load jitter) must NOT bump snapGen, invalidate cache, or redraw.
	if m.applyStatusMsg(tuiStatusMsg{st: makeStatus(2000, 0.54, []any{}), now: baseNow + 2}) {
		t.Fatal("idle unchanged status within same minute should not redraw")
	}
	if m.snapGen != genAfterFirst || !m.redactedCacheOK {
		t.Fatalf("idle unchanged status must preserve snapGen (%d vs %d) and redactedCacheOK (%v)",
			m.snapGen, genAfterFirst, m.redactedCacheOK)
	}

	// 3. Minute boundary crossing refreshes clock & redraws WITHOUT invalidating
	//    the redacted snapshot cache.
	nextMin := baseNow + 60
	if !m.applyStatusMsg(tuiStatusMsg{st: makeStatus(3000, 0.52, []any{}), now: nextMin}) {
		t.Fatal("minute boundary crossing should trigger redraw for clock/countdowns")
	}
	if m.snap.now != nextMin || m.snapGen != genAfterFirst || !m.redactedCacheOK {
		t.Fatalf("minute tick should update now without bumping snapGen: now=%d gen=%d ok=%v",
			m.snap.now, m.snapGen, m.redactedCacheOK)
	}
	frameNextMin := stripANSI(m.renderFrame(130, 32, false))
	if m.redactedRedactor != cachedRedactor {
		t.Fatal("expected redacted snapshot cache hit across minute tick")
	}
	wantClock := time.Unix(nextMin, 0).Format("15:04:05")
	if !strings.Contains(frameNextMin, wantClock) {
		t.Fatalf("expected header clock %s after minute tick, frame:\n%s", wantClock, frameNextMin)
	}

	// 4. Actual status change (e.g. active lease appears) bumps snapGen and redraws.
	lease := map[string]any{"id": "L1", "agent": "worker", "cores": 2.0, "mem": float64(4 * GiB), "granted": float64(nextMin)}
	if !m.applyStatusMsg(tuiStatusMsg{st: makeStatus(4000, 0.52, []any{lease}), now: nextMin + 2}) {
		t.Fatal("lease change should redraw")
	}
	if m.snapGen != genAfterFirst+1 {
		t.Fatalf("lease change should bump snapGen to %d, got %d", genAfterFirst+1, m.snapGen)
	}
	genWithLease := m.snapGen
	_ = m.renderFrame(130, 32, false)
	leaseRedactor := m.redactedRedactor

	// 5. While a lease is active, unchanged status still redraws elapsed wall time
	//    without bumping snapGen or invalidating the redacted cache.
	if !m.applyStatusMsg(tuiStatusMsg{st: makeStatus(5000, 0.52, []any{lease}), now: nextMin + 4}) {
		t.Fatal("active lease should redraw wall time on 2s tick")
	}
	if m.snapGen != genWithLease || !m.redactedCacheOK {
		t.Fatalf("unchanged active lease should not bump snapGen: gen=%d ok=%v", m.snapGen, m.redactedCacheOK)
	}
	_ = m.renderFrame(130, 32, false)
	if m.redactedRedactor != leaseRedactor {
		t.Fatal("expected redacted cache reuse on unchanged active lease tick")
	}

	// 6. Status error change bumps snapGen and redraws.
	if !m.applyStatusMsg(tuiStatusMsg{st: nil, err: "daemon offline", now: nextMin + 6}) {
		t.Fatal("status error change should redraw")
	}
	if m.snapGen != genWithLease+1 || m.snap.statusErr != "daemon offline" {
		t.Fatalf("status error should bump snapGen and set statusErr, got gen=%d err=%q", m.snapGen, m.snap.statusErr)
	}
}

func TestTuiBuildProviderAnalyticsMapMatchesSingleAndBatchesAll(t *testing.T) {
	t.Parallel()
	now := int64(1797210000)
	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.ensureLoaded()
	c1, c2 := 1.25, 0.75
	tr.state.Buckets = map[string]*UsageBucket{
		"b1": {TS: now - 3600, Kind: "claude", Model: "claude-opus-4-6", Repo: "repo-a", Usage: TokenUsage{Input: 1000, Output: 500, Cost: &c1}},
		"b2": {TS: now - 7200, Kind: "codex", Model: "gpt-5.4", Repo: "repo-b", Usage: TokenUsage{Input: 2000, Output: 400, Cost: &c2}},
		"b3": {TS: now - 86400, Kind: "gemini", Model: "gemini-2.5-pro", Repo: "repo-c", Usage: TokenUsage{Input: 3000, Output: 600}},
	}

	quotas := []AccountQuota{
		{Provider: "claude", Windows: []QuotaWindow{
			{Name: "5h", WindowSec: 5 * 3600, ResetsAt: now + 3600},
			{Name: "weekly", WindowSec: 7 * 86400, ResetsAt: now + 3*86400},
		}},
		{Provider: "claude", Windows: []QuotaWindow{
			{Name: "weekly", WindowSec: 7 * 86400, ResetsAt: now + 5*86400}, // duplicate provider must keep first
		}},
		{Provider: "Codex", Windows: []QuotaWindow{
			{Name: "5h", WindowSec: 5 * 3600, ResetsAt: now + 7200},
		}},
		{Provider: ""},
	}

	gotMap := tuiBuildProviderAnalyticsMap(tr, quotas, now)
	if len(gotMap) != 2 {
		t.Fatalf("expected 2 providers, got %d: %v", len(gotMap), gotMap)
	}
	wantClaude := tr.BuildProviderAnalytics("claude", now+3*86400, 7*86400, now)
	wantCodex := tr.BuildProviderAnalytics("Codex", now+7200, 5*3600, now)
	if !reflect.DeepEqual(gotMap["claude"], wantClaude) {
		t.Fatalf("claude analytics mismatch:\ngot:  %+v\nwant: %+v", gotMap["claude"], wantClaude)
	}
	if !reflect.DeepEqual(gotMap["Codex"], wantCodex) {
		t.Fatalf("Codex analytics mismatch:\ngot:  %+v\nwant: %+v", gotMap["Codex"], wantCodex)
	}

	// Verify combined all + provider analytics for both unfiltered ("") and colliding filter ("claude").
	for _, fa := range []string{"", "claude", "gemini"} {
		gotAll, gotProv := tuiBuildAllAndProviderAnalytics(tr, fa, quotas, now)
		wantAll := tr.BuildProviderAnalytics(fa, 0, 0, now)
		if !reflect.DeepEqual(gotAll, wantAll) {
			t.Fatalf("filter=%q allAnalytics mismatch:\ngot:  %+v\nwant: %+v", fa, gotAll, wantAll)
		}
		if !reflect.DeepEqual(gotProv, gotMap) {
			t.Fatalf("filter=%q provAnalytics mismatch", fa)
		}
	}
}

func BenchmarkTUIRenderFrame(b *testing.B) {
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.fleetPeers = []string{"local", "lin-big-omarchy"}
	m.snap.fleet = &FleetSnapshot{
		Hosts: []FleetHostSummary{
			{Host: "MacBookPro.localdomain", Local: true, Online: true, ActiveSessions: 2},
			{Host: "lin-big-omarchy", Online: true, ActiveSessions: 1},
		},
	}

	b.Run("Overview_130x32_Privacy0", func(b *testing.B) {
		m.tab = tuiTabOverview
		m.privacy = 0
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.renderFrame(130, 32, true)
		}
	})

	b.Run("Overview_130x32_Privacy2", func(b *testing.B) {
		m.tab = tuiTabOverview
		m.privacy = 2
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.renderFrame(130, 32, true)
		}
	})

	b.Run("Quotas_130x32_Privacy2", func(b *testing.B) {
		m.tab = tuiTabQuotas
		m.privacy = 2
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.renderFrame(130, 32, true)
		}
	})
}

func TestTuiFleetQuotaCooperation(t *testing.T) {
	savedHost := fleetHostnameFn
	fleetHostnameFn = func() (string, error) { return "lin-omarchy", nil }
	t.Cleanup(func() { fleetHostnameFn = savedHost })
	now := int64(1797282000)
	m := sampleTuiModel(now)
	m.fleetEnabled = true
	m.snap.host = "lin-omarchy"
	m.snap.fleet = &FleetSnapshot{
		Quotas: []AccountQuota{
			{
				Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Plan: "max_20x",
				Status: "ok", Source: "oauth-api@mahyar-pro-14", FetchedAt: now - 20,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 74, ResetsAt: now + 7200}},
			},
			{
				Name: "grok", Provider: "grok", Account: "grok-1", Plan: "Premium",
				Status: "ok", Source: "live@mahyar-pro-14", FetchedAt: now - 20,
				Windows: []QuotaWindow{{Name: "weekly", Remaining: 55, ResetsAt: now + 86400}},
			},
			{
				Name: "codex", Provider: "codex", Account: "acct-free", Plan: "free",
				Status: "ok", Source: "oauth-api@mahyar-pro-14", FetchedAt: now - 20,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 95, ResetsAt: now + 7200}},
			},
		},
	}
	m.snap.quotas = m.snap.fleet.Quotas
	m.snap.loadedQuotas = true
	m.snap.quotaAt = now - 20

	// 1. Local quota refresh returns a 429 error for claude, status=info for grok,
	//    and a healthy local codex prolite. In fleet mode, healthy peer quotas for
	//    claude & grok MUST NOT be overwritten, and peer codex free MUST be preserved!
	m.applyQuotaMsg([]AccountQuota{
		{Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Status: "unavailable", Source: "live", FetchedAt: now, Error: "HTTP 429"},
		{Name: "grok", Provider: "grok", Account: "", Status: "info", Source: "live", FetchedAt: now, Note: "plan usage unavailable"},
		{Name: "codex", Provider: "codex", Account: "acct-prolite", Plan: "prolite", Status: "ok", Source: "oauth-api", FetchedAt: now,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 62, ResetsAt: now + 9000}}},
	}, now)

	if len(m.snap.quotas) != 4 {
		t.Fatalf("expected 4 merged fleet quotas (claude, 2x codex, grok), got %d: %+v", len(m.snap.quotas), m.snap.quotas)
	}
	var gotClaude, gotGrok AccountQuota
	codexPlans := map[string]bool{}
	for _, q := range m.snap.quotas {
		switch q.Provider {
		case "claude":
			gotClaude = q
		case "grok":
			gotGrok = q
		case "codex":
			codexPlans[q.Plan] = true
		}
	}
	if gotClaude.Status != "ok" || gotClaude.Source != "oauth-api@mahyar-pro-14" {
		t.Fatalf("healthy peer claude was overwritten by local 429: %+v", gotClaude)
	}
	if gotGrok.Status != "ok" || gotGrok.Source != "live@mahyar-pro-14" {
		t.Fatalf("healthy peer grok was overwritten by local info stub: %+v", gotGrok)
	}
	if !codexPlans["free"] || !codexPlans["prolite"] {
		t.Fatalf("expected both codex free and prolite, got %v", codexPlans)
	}

	// 2. After applyQuotaMsg installs a fresher peer-adopted quota (Source contains "@"),
	//    an older fleetSnap arriving via applyUsageMsg MUST NOT overwrite either the
	//    fresher peer-adopted quota OR the fresher local codex prolite!
	m.applyQuotaMsg([]AccountQuota{
		{
			Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Plan: "max_20x",
			Status: "ok", Source: "oauth-api@mahyar-pro-14", FetchedAt: now + 2,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 71, ResetsAt: now + 7200}},
		},
		{
			Name: "codex", Provider: "codex", Account: "acct-prolite", Plan: "prolite",
			Status: "ok", Source: "oauth-api", FetchedAt: now,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 62, ResetsAt: now + 9000}},
		},
	}, now+2)

	olderFleet := &FleetSnapshot{
		Quotas: []AccountQuota{
			{
				Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Plan: "max_20x",
				Status: "ok", Source: "oauth-api@mahyar-pro-14", FetchedAt: now - 30,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 79, ResetsAt: now + 7200}},
			},
			{
				Name: "codex", Provider: "codex", Account: "acct-prolite", Plan: "prolite",
				Status: "ok", Source: "cached", FetchedAt: now - 100,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 80, ResetsAt: now + 9000}},
			},
		},
	}
	m.applyUsageMsg(tuiUsageMsg{seq: 1, fleet: true, fleetSnap: olderFleet, now: now}, 1, nil)
	for _, q := range m.snap.quotas {
		if q.Provider == "claude" {
			if q.FetchedAt != now+2 || q.Windows[0].Remaining != 71 {
				t.Fatalf("older fleetSnap overwrote fresher peer-adopted claude: %+v", q)
			}
		}
		if q.Provider == "codex" && q.Plan == "prolite" {
			if q.FetchedAt != now || q.Windows[0].Remaining != 62 {
				t.Fatalf("older fleetSnap overwrote fresher local codex prolite: %+v", q)
			}
		}
	}

	// 3. In local-only mode (fleetEnabled=false), applyQuotaMsg replaces quotas directly.
	m.fleetEnabled = false
	localOnly := []AccountQuota{
		{Name: "codex", Provider: "codex", Account: "acct-prolite", Plan: "prolite", Status: "ok", Source: "live", FetchedAt: now + 5},
	}
	m.applyQuotaMsg(localOnly, now+5)
	if len(m.snap.quotas) != 1 || m.snap.quotas[0].Plan != "prolite" {
		t.Fatalf("local-only applyQuotaMsg = %+v", m.snap.quotas)
	}
}

func TestTuiMergeFleetAndLocalQuotasDedupAndBoomerang(t *testing.T) {
	now := int64(1797310987)
	resetGemWeekly := int64(1797789889)
	resetClaudeWeekly := int64(1797849709)

	// Reproduces both live TUI 3:Quotas duplication bugs:
	// 1. Stale agy echo ("cached@mahyar-pro-14", expired 5h window) in fleet snapshot
	//    + fresh direct agy ("live", rolled-over 5h window) on MacBookPro -> collapses to 1 live agy.
	// 2. Linux grok info (wins==0, non-empty Account) in fleet snapshot
	//    + fresh live grok Premium (wins==1) on MacBookPro -> collapses to 1 grok Premium.
	// 3. Distinct codex prolite + custom-named grok-work remain preserved.
	fleetQ := []AccountQuota{
		{
			Name: "agy", Provider: "agy", Status: "ok", Source: "cached@mahyar-pro-14", FetchedAt: now - 21001,
			Windows: []QuotaWindow{
				{Group: "Gemini Models", Name: "weekly", Remaining: 44.8, WindowSec: 604800, ResetsAt: resetGemWeekly},
				{Group: "Gemini Models", Name: "5h", Remaining: 65.1, WindowSec: 18000, ResetsAt: 1797293089},
				{Group: "Claude and GPT models", Name: "weekly", Remaining: 50, WindowSec: 604800, ResetsAt: resetClaudeWeekly},
				{Group: "Claude and GPT models", Name: "5h", Remaining: 100, WindowSec: 18000, ResetsAt: 0},
			},
		},
		{
			Name: "grok", Provider: "grok", Account: "grok-user@example.com", Status: "info", Source: "cached@lin-omarchy",
			FetchedAt: now - 20980, Note: "plan usage unavailable via CLI (run /usage in grok)",
		},
		{
			Name: "codex", Provider: "codex", Account: "acct-prolite", Plan: "prolite", Status: "ok", Source: "cached@lin-omarchy",
			FetchedAt: now - 60, Windows: []QuotaWindow{{Name: "5h", Remaining: 70, WindowSec: 18000, ResetsAt: now + 9000}},
		},
		{
			Name: "grok-work", Provider: "grok", Account: "work@example.com", Status: "info", Source: "cached@lin-omarchy",
			FetchedAt: now - 60, Note: "plan usage unavailable via CLI",
		},
		// Self-host tagged entry from an older fleet snapshot must be treated as local (dropped when includeFleetLocal=false).
		{
			Name: "agy", Provider: "agy", Status: "ok", Source: "cached@MacBookPro", FetchedAt: now - 30000,
			Windows: []QuotaWindow{{Group: "Gemini Models", Name: "5h", Remaining: 10, WindowSec: 18000, ResetsAt: 1797200000}},
		},
	}
	localQ := []AccountQuota{
		{
			Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
			Windows: []QuotaWindow{
				{Group: "Gemini Models", Name: "weekly", Remaining: 32.1, WindowSec: 604800, ResetsAt: resetGemWeekly},
				{Group: "Gemini Models", Name: "5h", Remaining: 55.6, WindowSec: 18000, ResetsAt: 1797311089},
				{Group: "Claude and GPT models", Name: "weekly", Remaining: 50, WindowSec: 604800, ResetsAt: resetClaudeWeekly},
				{Group: "Claude and GPT models", Name: "5h", Remaining: 100, WindowSec: 18000, ResetsAt: 0},
			},
		},
		{
			Name: "grok", Provider: "grok", Account: "grok|user_01TESTEXAMPLE", Plan: "Premium", Status: "ok", Source: "live",
			FetchedAt: now, Windows: []QuotaWindow{{Name: "weekly", Remaining: 100, WindowSec: 604800, ResetsAt: now + 593336}},
		},
		{
			Name: "codex", Provider: "codex", Account: "acct-free", Plan: "free", Status: "ok", Source: "live",
			FetchedAt: now, Windows: []QuotaWindow{{Name: "monthly", Remaining: 100, WindowSec: 2592000, ResetsAt: now + 900000}},
		},
	}

	merged, newest := tuiMergeFleetAndLocalQuotas(fleetQ, localQ, "MacBookPro", false)
	if newest != now {
		t.Fatalf("newest = %d, want %d", newest, now)
	}
	if len(merged) != 5 {
		t.Fatalf("expected 5 quotas (1 agy, 2 codex, 1 grok Premium, 1 grok-work), got %d: %+v", len(merged), merged)
	}
	agyCount, defaultGrokCount, customGrokCount, codexCount := 0, 0, 0, 0
	for _, q := range merged {
		switch {
		case q.Provider == "agy":
			agyCount++
			if q.Source != "live" || q.FetchedAt != now {
				t.Fatalf("expected fresh direct agy, got %+v", q)
			}
		case q.Provider == "grok" && q.Name == "grok":
			defaultGrokCount++
			if q.Plan != "Premium" || len(q.Windows) != 1 {
				t.Fatalf("expected live grok Premium, got %+v", q)
			}
		case q.Provider == "grok" && q.Name == "grok-work":
			customGrokCount++
		case q.Provider == "codex":
			codexCount++
		}
	}
	if agyCount != 1 || defaultGrokCount != 1 || customGrokCount != 1 || codexCount != 2 {
		t.Fatalf("unexpected counts agy=%d grok=%d grok-work=%d codex=%d: %+v",
			agyCount, defaultGrokCount, customGrokCount, codexCount, merged)
	}
}
