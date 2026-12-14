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
