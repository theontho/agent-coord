package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTuiMouseDecodeAndClickNavigation(t *testing.T) {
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

	// 3. Left-click on rightmost column -> pins Dec 13; hovering away keeps it pinned.
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: rightCol, mouseRow: midRow})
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
