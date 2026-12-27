package meter

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func richLayoutTestModel(now int64) *tuiModel {
	m := sampleTuiModel(now)
	m.devBar = "tui-ux-layout - abc1234 - 2026-12-14 07:42 UTC"

	// 5 quota providers so Overview stale-eviction and Quotas stacking are exercised.
	m.snap.quotas = []AccountQuota{
		{
			Name: "agy", Provider: "agy", Account: "agy", Plan: "-", Source: "oauth", Status: "ok", FetchedAt: now - 360,
			Windows: []QuotaWindow{
				{Group: "Gemini Models", Name: "weekly", Used: 21.8, Remaining: 78.2, ResetsAt: now + 6*86400, PaceText: "2.9x fast (~1d21h left)", PaceRatio: 2.9, RunwaySec: 162000},
				{Group: "Gemini Models", Name: "5h", Used: 5.5, Remaining: 94.5, ResetsAt: now + 3*3600, PaceText: "0.2x on track", PaceRatio: 0.2},
			},
		},
		{
			Name: "claude", Provider: "claude", Account: "claude", Plan: "max_20x", Source: "oauth", Status: "ok", FetchedAt: now - 360,
			Windows: []QuotaWindow{{Name: "weekly", Used: 100, Remaining: 0, ResetsAt: now + 86400, PaceText: "exhausted"}},
		},
		{
			Name: "codex", Provider: "codex", Account: "codex", Plan: "free", Source: "cli", Status: "ok", FetchedAt: now - 360,
			Windows: []QuotaWindow{{Name: "monthly", Used: 0, Remaining: 100, ResetsAt: now + 11*86400}},
		},
		{
			Name: "grok", Provider: "grok", Account: "grok", Plan: "Premium", Source: "local", Status: "ok", FetchedAt: now - 360,
			Windows: []QuotaWindow{{Name: "weekly", Used: 85, Remaining: 15, ResetsAt: now + 19*3600}},
		},
		{
			Name: "copilot", Provider: "copilot", Account: "copilot", Plan: "enterprise", Source: "live", Status: "ok", FetchedAt: now - 360,
			Windows: []QuotaWindow{{Name: "premium_interactions", Unlimited: true, ResetsAt: now + 17*86400}},
		},
	}
	m.snap.quotaAt = now - 360 // 6m old (> 5m TTL -> stale)

	m.snap.orgCredits = &OrgCreditReport{
		FetchedAt:    now,
		TotalUsedUSD: 8534.68,
		TotalRemUSD:  0,
		Accounts: []OrgCreditAccount{
			{Name: "claude", Provider: "claude", Org: "acme-eng", Status: "ok", Source: "oauth-api", Note: "extra usage off"},
			{Name: "copilot", Provider: "copilot", Org: "acme-corp", Status: "ok", Source: "live", CreditsUnit: "AIC", CreditsUsed: 853468, UsedUSD: 8534.68, CreditExpiresAt: now + 30*86400},
			{Name: "google", Provider: "google", Org: "-", Status: "info", Source: "config", Note: "configure grant"},
			{Name: "openai", Provider: "openai", Org: "free", Status: "ok", Source: "oauth-api", Note: "no prepaid credits"},
		},
	}

	m.snap.providerStatus = ProviderStatusReport{
		FetchedAt: now,
		Statuses: map[string]ProviderStatus{
			"codex": {Provider: "codex", Indicator: "minor", IncidentTitle: "Elevated error rates in ChatGPT, Codex", FetchedAt: now},
		},
	}

	// Realistic high-value usage + 30-day daily points.
	c1 := 3212.84
	c2 := 347.13
	c3 := 8.29
	c4 := 9.35
	cTot := c1 + c2 + c3 + c4
	m.snap.usage.Rows = []UsageRow{
		{Key: "claude", Input: 91100, Output: 32500000, CacheRead: 7960000000, CacheWrite: 184400000, Total: 8180000000, Turns: 43058, Cost: &c1},
		{Key: "agy", Input: 37900000, Output: 6400000, CacheRead: 1140000000, CacheWrite: 0, Total: 1190000000, Turns: 5424, Cost: &c2},
		{Key: "pi", Input: 213700, Output: 96000, CacheRead: 18600000, CacheWrite: 531800, Total: 19500000, Turns: 185, Cost: &c3},
		{Key: "grok", Input: 500000, Output: 63000, CacheRead: 6900000, CacheWrite: 0, Total: 7400000, Turns: 13, Cost: &c4},
	}
	m.snap.usage.Totals = UsageRow{
		Key: "total", Input: 38704800, Output: 39059000, CacheRead: 9125500000, CacheWrite: 184931800,
		Total: 9396900000, Turns: 48680, Cost: &cTot,
	}

	base := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	daily := make([]DailyPoint, 30)
	var totTok int64
	var totCost float64
	for i := 0; i < 30; i++ {
		tok := int64(50_000_000 + i*20_000_000)
		cost := 40.0 + float64(i)*12.0
		daily[i] = DailyPoint{
			Date:   base.AddDate(0, 0, i).Format("2006-01-02"),
			Tokens: tok, Cost: cost, HasCost: true, Turns: int64(100 + i*10),
			TopModel: "claude-opus-4-6", TopModelTokens: tok / 2, TopModelCost: cost / 2,
		}
		totTok += tok
		totCost += cost
	}
	m.snap.allAnalytics = ProviderAnalyticsSummary{
		Provider:         "all",
		Window30dTokens:  totTok,
		Window30dCost:    totCost,
		Window30dHasCost: true,
		Daily:            daily,
	}
	m.snap.provAnalytics = map[string]ProviderAnalyticsSummary{
		"agy": {
			Provider:         "agy",
			Window30dTokens:  1_190_000_000,
			Window30dCost:    347.00,
			Window30dHasCost: true,
			Today:            DailyPoint{Tokens: 929_400_000},
			Daily:            daily,
			TopProjects:      []ProjectUsageRow{{Repo: "bedside", SharePct: 54}, {Repo: "agent-coord", SharePct: 25}},
		},
	}

	// 32 linked sessions including high subagent counts (+108, +50) for P1-2 and P2-2.
	sessCost := 1044.47
	sessions := make([]LinkedSession, 0, 32)
	for i := 0; i < 32; i++ {
		subs := 108
		repo := "bedside"
		if i == 1 {
			subs = 50
			repo = "repo-3-longname"
		} else if i > 1 {
			subs = i
			repo = fmt.Sprintf("repo-%d", i+1)
		}
		c := sessCost / float64(i+1)
		sessions = append(sessions, LinkedSession{
			Kind: "claude", Session: fmt.Sprintf("sess-%02d-abcdef", i+1),
			Repo: repo, Branch: "main", Model: "claude-opus-4-6",
			FirstTS: now - 7200, LastTS: now - 60,
			SubagentCount: subs,
			TotalUsage:    TokenUsage{Input: 100_000_000, Output: 20_000_000, Cost: &c},
			OwnUsage:      TokenUsage{Input: 50_000_000, Output: 10_000_000, Cost: &c},
			CoordJobCount: 3, CoordCoreSec: 3600,
		})
	}
	m.snap.linked.Sessions = sessions

	// 20 recent jobs with 42 MiB memory peak for P2-5 and pagination P2-2.
	jobs := make([]TuiJobSummary, 0, 20)
	for i := 0; i < 20; i++ {
		jobs = append(jobs, TuiJobSummary{
			ID:           fmt.Sprintf("L%d", 1190-i),
			Label:        fmt.Sprintf("go test pkg-%d", i),
			Agent:        "worker-1",
			Repo:         "agent-coord",
			State:        "DONE",
			StartTS:      now - int64(300*(i+1)),
			EndTS:        now - int64(300*i+60),
			WallSec:      60,
			ResCores:     4.0,
			ResMemBytes:  4 * GiB,
			CoresAvg:     2.0,
			CoresMax:     3.5,
			MemPeakBytes: 42 * MiB,
		})
	}
	m.snap.recentJobs = jobs
	return m
}

// P0-1: Non-replacing stacked boxes on 4:Quotas, 2:Usage, 5:Jobs.
func TestTuiLayout_P0_1_NonReplacingStackedBoxes(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	// 1. 4:Quotas at 160x48 with Quota Details open MUST ALSO show Org & Extra Credits!
	m := richLayoutTestModel(now)
	m.tab = tuiTabQuotas
	m.detailOpen[tuiTabQuotas] = true
	qWide := stripANSI(m.renderFrame(160, 48, true))
	for _, want := range []string{"AI Account Quotas", "Quota Details", "Org & Extra Credits", "853,468 AIC", "openai"} {
		if !strings.Contains(qWide, want) {
			t.Fatalf("Quotas 160x48 with detailOpen missing %q:\n%s", want, qWide)
		}
	}

	// 2. 4:Quotas at 36x20 with Quota Details open still stacks Org Credits reachable via viewport scroll.
	m.viewScroll[tuiTabQuotas] = 0
	qMobileTop := stripANSI(m.renderFrame(36, 20, false))
	if !strings.Contains(qMobileTop, "↓") && !strings.Contains(qMobileTop, "↕") {
		t.Fatalf("Quotas 36x20 expected vertical scroll indicator:\n%s", qMobileTop)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'G'})
	qMobileBot := stripANSI(m.renderFrame(36, 20, false))
	if !strings.Contains(qMobileBot, "Org Credits") || !strings.Contains(qMobileBot, "openai") {
		t.Fatalf("Quotas 36x20 scrolled to bottom missing Org Credits / openai:\n%s", qMobileBot)
	}

	// 3. 2:Usage at 132x24 with Trend + Details + Bedside ALL open keeps all 4 boxes stacked & scrollable.
	m2 := richLayoutTestModel(now)
	m2.tab = tuiTabUsage
	m2.detailOpen[tuiTabUsage] = true
	m2.showBedside = true
	uTop := stripANSI(m2.renderFrame(132, 24, false))
	if !strings.Contains(uTop, "Usage by AGENT") || !strings.Contains(uTop, "30-Day Daily Trend") {
		t.Fatalf("Usage 132x24 top missing Usage or 30-Day Daily Trend:\n%s", uTop)
	}
	m2.handleKey(tuiKeyEvent{kind: keyCtrlD})
	m2.handleKey(tuiKeyEvent{kind: keyCtrlD})
	uBot := stripANSI(m2.renderFrame(132, 24, false))
	if !strings.Contains(uBot, "Usage Details") || !strings.Contains(uBot, "Bedside Parity") {
		t.Fatalf("Usage 132x24 scrolled bottom missing Usage Details or Bedside Parity:\n%s", uBot)
	}

	// 4. 5:Jobs at 44x24 with Lease Details open NEVER drops Named Locks (reachable via scroll).
	m3 := richLayoutTestModel(now)
	m3.tab = tuiTabLeases
	m3.detailOpen[tuiTabLeases] = true
	_ = m3.renderFrame(44, 24, false)
	m3.handleKey(tuiKeyEvent{kind: keyEnd})
	jBot := stripANSI(m3.renderFrame(44, 24, false))
	if !strings.Contains(jBot, "Named Locks") || !strings.Contains(jBot, "gpu") {
		t.Fatalf("Jobs 44x24 scrolled bottom missing Named Locks / gpu:\n%s", jBot)
	}
}

// P0-2 + P2-4: Unified vertical scrolling & multi-region mouse hit-testing across all tabs & Help.
func TestTuiLayout_P0_2_And_P2_4_UnifiedScrollAndMultiRegionMouse(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richLayoutTestModel(now)

	// 1. Overview side-by-side at 132x30 populates distinct overview_quotas and overview_usage regions.
	m.tab = tuiTabOverview
	_ = m.renderFrame(132, 30, false)
	var qReg, uReg *tuiRegion
	for i := range m.layout.regions {
		r := &m.layout.regions[i]
		if r.Kind == "overview_quotas" {
			qReg = r
		}
		if r.Kind == "overview_usage" {
			uReg = r
		}
	}
	if qReg == nil || uReg == nil || qReg.EndCol >= uReg.StartCol {
		t.Fatalf("expected side-by-side overview_quotas and overview_usage regions, got %+v", m.layout.regions)
	}
	// Clicking overview_quotas jumps to 4:Quotas.
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: (qReg.StartCol + qReg.EndCol) / 2, mouseRow: qReg.TopRow + 1})
	assertEq(t, m.tab, tuiTabQuotas)

	// 2. On 4:Quotas at 90x26 with details open, wheel over non-list region scrolls viewport!
	m.detailOpen[tuiTabQuotas] = true
	_ = m.renderFrame(90, 26, false)
	if m.layout.viewTotalLines <= m.layout.viewBodyH {
		t.Fatalf("expected Quotas 90x26 with details+credits to overflow viewport: total=%d bodyH=%d", m.layout.viewTotalLines, m.layout.viewBodyH)
	}
	var detailReg *tuiRegion
	for i := range m.layout.regions {
		if m.layout.regions[i].Kind == "detail" {
			detailReg = &m.layout.regions[i]
			break
		}
	}
	if detailReg == nil {
		t.Fatalf("expected detail region in layout: %+v", m.layout.regions)
	}
	prevScroll := m.viewScroll[tuiTabQuotas]
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 65, mouseCol: 10, mouseRow: detailReg.TopRow + 1})
	if m.viewScroll[tuiTabQuotas] <= prevScroll {
		t.Fatalf("wheel down over detail region should scroll viewport: prev=%d cur=%d", prevScroll, m.viewScroll[tuiTabQuotas])
	}
	// Clicking top border of detail drawer closes it.
	_ = m.renderFrame(90, 26, false)
	for i := range m.layout.regions {
		if m.layout.regions[i].Kind == "detail" {
			m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 10, mouseRow: m.layout.regions[i].TopRow})
			break
		}
	}
	if m.detailOpen[tuiTabQuotas] {
		t.Fatal("clicking top border of detail drawer should close it")
	}

	// 3. Help overlay scrolls smoothly on 36x20 with j/k and wheel without closing!
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '?'})
	assertEq(t, m.showHelp, true)
	hTop := stripANSI(m.renderFrame(36, 20, false))
	if !strings.Contains(hTop, "↓") {
		t.Fatalf("Help 36x20 expected down scroll cue:\n%s", hTop)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'j'})
	m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 65, mouseCol: 10, mouseRow: 8})
	if !m.showHelp || m.helpScroll <= 0 {
		t.Fatalf("Help should stay open and scroll down: showHelp=%v helpScroll=%d", m.showHelp, m.helpScroll)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'G'})
	hBot := stripANSI(m.renderFrame(36, 20, false))
	if !strings.Contains(hBot, "╰") || !strings.Contains(hBot, "╯") {
		t.Fatalf("Help 36x20 scrolled to bottom should reveal bottom border:\n%s", hBot)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	assertEq(t, m.showHelp, false)
}

// P1-1: 2:Usage TOK_COST never clips at 76..100 cols (especially 90x26).
func TestTuiLayout_P1_1_UsageEstCostNoClip(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richLayoutTestModel(now)
	m.tab = tuiTabUsage
	for _, w := range []int{76, 84, 90, 96, 100, 132, 160} {
		frame := stripANSI(m.renderFrame(w, 26, false))
		for _, want := range []string{"TOK_COST", "$3212.84", "$3577.61"} {
			if !strings.Contains(frame, want) {
				t.Fatalf("Usage width=%d clipped %q:\n%s", w, want, frame)
			}
		}
	}
}

// P1-2: 3:Sessions +N subagent count never corrupted at 36x20 or 44x24.
func TestTuiLayout_P1_2_SessionsSubagentCountIntact(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richLayoutTestModel(now)
	m.tab = tuiTabSessions
	for _, sz := range [][2]int{{36, 20}, {44, 24}, {90, 26}} {
		frame := stripANSI(m.renderFrame(sz[0], sz[1], false))
		if sz[0] < 84 {
			if !strings.Contains(frame, "+108") || !strings.Contains(frame, "+50") {
				t.Fatalf("Sessions %dx%d corrupted +108/+50 subagent count:\n%s", sz[0], sz[1], frame)
			}
		} else {
			if !strings.Contains(frame, "108") || !strings.Contains(frame, "CORE_H") {
				t.Fatalf("Sessions %dx%d medium layout missing columns:\n%s", sz[0], sz[1], frame)
			}
		}
	}
}

// P1-3: ?:Help fits unclipped at 132x24 with bottom border & documents b:bedside.
func TestTuiLayout_P1_3_HelpUnclippedAndDocumentsBedside(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richLayoutTestModel(now)
	m.showHelp = true
	frame := stripANSI(m.renderFrame(132, 24, false))
	for _, want := range []string{"╭─ Keybindings", "╰───", "Bedside", "J/K", "f / p", "r / R", "? / q"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("Help 132x24 missing %q:\n%s", want, frame)
		}
	}
}

// P1-4: 1:Overview stale cache banner does not evict 5th quota provider (copilot).
func TestTuiLayout_P1_4_OverviewStaleDoesNotEvict5thProvider(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richLayoutTestModel(now)
	m.tab = tuiTabOverview
	for _, sz := range [][2]int{{90, 26}, {44, 24}} {
		frame := stripANSI(m.renderFrame(sz[0], sz[1], false))
		for _, prov := range []string{"Stale", "agy", "claude", "codex", "grok", "copilot"} {
			if !strings.Contains(frame, prov) {
				t.Fatalf("Overview %dx%d evicted %q when cache stale:\n%s", sz[0], sz[1], prov, frame)
			}
		}
	}

	// Adding 2 extra providers shows explicit "+2 more" indicator instead of dropping silently.
	m.snap.quotas = append(m.snap.quotas,
		AccountQuota{Name: "p6", Provider: "p6", FetchedAt: now - 360, Windows: []QuotaWindow{{Name: "wk", Remaining: 50}}},
		AccountQuota{Name: "p7", Provider: "p7", FetchedAt: now - 360, Windows: []QuotaWindow{{Name: "wk", Remaining: 50}}},
	)
	frameMore := stripANSI(m.renderFrame(90, 28, false))
	if !strings.Contains(frameMore, "+2 more") {
		t.Fatalf("Overview with 7 providers expected '+2 more':\n%s", frameMore)
	}
}

// P1-5: Compact currency header (never "used $8"), wrapped detail drawers, wrapped JobView footer.
func TestTuiLayout_P1_5_SafeNumericHeaderAndWrappedDrawers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	// 1. tuiSafeRightNote never cuts mid-number.
	if got := tuiSafeRightNote("used $8534.68 │ rem $0.00", 7); got != "" {
		t.Fatalf("tuiSafeRightNote truncated mid-number: got %q, want empty", got)
	}
	if got := tuiSafeRightNote("$8.5k used", 10); got != "$8.5k used" {
		t.Fatalf("tuiSafeRightNote dropped fitting compact string: got %q", got)
	}

	// 2. Org Credits at 36x20 displays "$8.5k used" instead of "used $8".
	m := richLayoutTestModel(now)
	m.tab = tuiTabQuotas
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'G'})
	q36 := stripANSI(m.renderFrame(36, 20, false))
	if strings.Contains(q36, "used $8 ") || strings.Contains(q36, "used $8─") {
		t.Fatalf("Quotas 36x20 truncated currency to $8:\n%s", q36)
	}
	if !strings.Contains(q36, "$8.5k used") {
		t.Fatalf("Quotas 36x20 missing compact '$8.5k used':\n%s", q36)
	}

	// 3. Privacy level 2 masks compact "$8.5k" without leaking "k".
	if masked := tuiMaskMoneyLine("╭─ Org Credits ── $8.5k used ─╮"); strings.Contains(masked, "$8.5") || strings.Contains(masked, "k ") {
		t.Fatalf("tuiMaskMoneyLine leaked compact currency: %q", masked)
	}

	// 4. Usage Details at 44x24 wraps CacheW and full Cost without clipping.
	m2 := richLayoutTestModel(now)
	m2.tab = tuiTabUsage
	m2.detailOpen[tuiTabUsage] = true
	u44 := stripANSI(m2.renderFrame(44, 24, false))
	for _, want := range []string{"CacheW: 184.4M", "$3212.84", "$0.39/MTok"} {
		if !strings.Contains(u44, want) {
			t.Fatalf("Usage Details 44x24 clipped %q:\n%s", want, u44)
		}
	}

	// 5. Full-Screen Job View footer wraps cleanly at 44x24 without clipping metrics.
	job := sampleJobForViewTest(false)
	ser := sampleSeriesForViewTest()
	jLines := RenderFullScreenJobView(job, ser, "lin-omarchy", 44, 24, makeTuiPalette(false))
	jPlain := stripANSI(strings.Join(jLines, "\n"))
	for _, want := range []string{"sys 186.4s", "io 0B/0B", "power cost $0.0018", "io 3.8s"} {
		if !strings.Contains(jPlain, want) {
			t.Fatalf("JobView 44x24 clipped footer metric %q:\n%s", want, jPlain)
		}
	}
}

// P2-1, P2-2, P2-3, P2-5, P2-6 polish & interaction verifications.
func TestTuiLayout_P2_Fixes(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richLayoutTestModel(now)

	// P2-1: Stale quota preserves real source ("oauth·6m") and frames 30d sparkline (▕...▏).
	m.tab = tuiTabQuotas
	m.detailOpen[tuiTabQuotas] = true
	qFrame := stripANSI(m.renderFrame(160, 48, true))
	if !strings.Contains(qFrame, "oauth·6m") {
		t.Fatalf("P2-1: expected preserved source 'oauth·6m' when stale:\n%s", qFrame)
	}
	if !strings.Contains(qFrame, "▕") || !strings.Contains(qFrame, "▏") {
		t.Fatalf("P2-1: expected framed 30d sparkline ▕...▏ in Quota Details:\n%s", qFrame)
	}

	// P2-2: Paginated lists show 1-N/total range cue.
	m.tab = tuiTabSessions
	sFrame := stripANSI(m.renderFrame(36, 20, false))
	if !strings.Contains(sFrame, "1-12/32") {
		t.Fatalf("P2-2: expected paginated range '1-12/32' on Sessions 36x20:\n%s", sFrame)
	}

	// P2-3: Mobile 2:Usage shows 30-Day Trend, and 'i' toggles Usage Details on agent rows without drilling.
	m.tab = tuiTabUsage
	m.detailOpen[tuiTabUsage] = false
	uMobile := stripANSI(m.renderFrame(44, 24, false))
	if !strings.Contains(uMobile, "30-Day Trend") {
		t.Fatalf("P2-3: expected 30-Day Trend on mobile 44x24 Usage:\n%s", uMobile)
	}
	req, _, _ := m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'i'})
	if req || m.usageBy() != "agent" || !m.detailOpen[tuiTabUsage] {
		t.Fatalf("P2-3: 'i' on Usage(agent) should toggle inline details without drilling: req=%v by=%q open=%v", req, m.usageBy(), m.detailOpen[tuiTabUsage])
	}

	// P2-5: 5:Jobs uses humanBytesShort ("42M" instead of "0.0G"), omits all-zero PSI when !HasPSI, clamps p95 <= max.
	m.tab = tuiTabLeases
	for _, sz := range [][2]int{{132, 24}, {44, 24}} {
		jTab := stripANSI(m.renderFrame(sz[0], sz[1], false))
		if !strings.Contains(jTab, "42M") {
			t.Fatalf("P2-5: Jobs %dx%d expected '42M' for 42 MiB peak:\n%s", sz[0], sz[1], jTab)
		}
		if strings.Contains(jTab, "0.0G") && strings.Contains(jTab, "L1190") {
			// Verify L1190 row itself doesn't say 0.0G (Host MEM bar might).
			for _, ln := range strings.Split(jTab, "\n") {
				if strings.Contains(ln, "L1190") && strings.Contains(ln, "0.0G") {
					t.Fatalf("P2-5: L1190 row still shows 0.0G: %q", ln)
				}
			}
		}
	}

	// !HasPSI omits pressure stalls line & clamps p95 <= max.
	noPSI := sampleJobForViewTest(false)
	noPSI.HasPSI = false
	noPSI.HasGPU = false
	noPSI.CoresMax = 3.50
	noPSI.CoresP95 = 4.20 // > max -> must clamp to 3.50
	withPSI := sampleJobForViewTest(false)
	withPSI.HasPSI = true
	withPSI.HasGPU = false
	ser := sampleSeriesForViewTest()

	noPSILines := RenderFullScreenJobView(noPSI, ser, "macbook", 100, 24, makeTuiPalette(false))
	withPSILines := RenderFullScreenJobView(withPSI, ser, "linux", 100, 24, makeTuiPalette(false))
	noPSIPlain := stripANSI(strings.Join(noPSILines, "\n"))
	if strings.Contains(noPSIPlain, "pressure stalls") {
		t.Fatalf("P2-5: !HasPSI job should omit all-zero pressure stalls line:\n%s", noPSIPlain)
	}
	if !strings.Contains(noPSIPlain, "p95 3.50 · max 3.50") {
		t.Fatalf("P2-5: expected p95 clamped to max (3.50):\n%s", noPSIPlain)
	}
	countGraphCanvasRows := func(lines []string) int {
		start, end := -1, -1
		for i, ln := range lines {
			plain := stripANSI(ln)
			if start < 0 && strings.Contains(plain, "cpu cores") {
				start = i
			}
			if strings.HasPrefix(strings.TrimSpace(plain), "cores avg") {
				end = i
				break
			}
		}
		if start < 0 || end <= start {
			return 0
		}
		// Subtract the 3 section rule lines (cpu cores, memory, power W).
		return (end - start) - 3
	}
	if gNo, gWith := countGraphCanvasRows(noPSILines), countGraphCanvasRows(withPSILines); gNo != gWith+1 {
		t.Fatalf("P2-5: omitting !HasPSI footer line should add +1 Braille graph canvas row: got %d vs %d", gNo, gWith)
	}

	// P2-6: Narrow (<60 cols) collapses "! Status:" banner into "!1" header badge.
	m.tab = tuiTabOverview
	wide90 := stripANSI(m.renderFrame(90, 26, false))
	if !strings.Contains(wide90, "! Status: codex: minor") {
		t.Fatalf("P2-6: expected full status banner on 90 cols:\n%s", wide90)
	}
	for _, sz := range [][2]int{{44, 24}, {36, 20}} {
		narrow := stripANSI(m.renderFrame(sz[0], sz[1], false))
		if strings.Contains(narrow, "! Status:") {
			t.Fatalf("P2-6: %dx%d should collapse '! Status:' banner into header badge:\n%s", sz[0], sz[1], narrow)
		}
		headerLine := strings.Split(narrow, "\n")[1]
		if !strings.Contains(headerLine, "!1") {
			t.Fatalf("P2-6: %dx%d header missing '!1' badge: %q", sz[0], sz[1], headerLine)
		}
	}
}

// Geometry & border integrity matrix across all 5 audit viewports, all tabs, Help, color, and privacy.
func TestTuiLayout_AllViewportsGeometryAndBorders(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	viewports := [][2]int{{160, 48}, {132, 24}, {90, 26}, {44, 24}, {36, 20}}

	for _, vp := range viewports {
		w, h := vp[0], vp[1]
		for _, priv := range []int{0, 2} {
			for _, useColor := range []bool{false, true} {
				m := richLayoutTestModel(now)
				m.privacy = priv
				m.showBedside = true

				// Tabs 1..5 with details open.
				for tab := tuiTab(0); tab < tuiTabCount; tab++ {
					m.tab = tab
					m.detailOpen[tab] = true
					frame := m.renderFrame(w, h, useColor)
					lines := strings.Split(frame, "\n")
					if len(lines) != h {
						t.Fatalf("vp=%dx%d tab=%d priv=%d color=%v: got %d lines, want %d", w, h, tab, priv, useColor, len(lines), h)
					}
					for i, ln := range lines {
						if vw := tuiVisibleWidth(ln); vw != w {
							t.Fatalf("vp=%dx%d tab=%d priv=%d color=%v line %d: width %d != %d (%q)", w, h, tab, priv, useColor, i, vw, w, stripANSI(ln))
						}
						plain := stripANSI(ln)
						if strings.HasPrefix(plain, "╭") && !strings.HasSuffix(plain, "╮") {
							t.Fatalf("vp=%dx%d tab=%d line %d broken top border: %q", w, h, tab, i, plain)
						}
						if strings.HasPrefix(plain, "│") && !strings.HasSuffix(plain, "│") {
							t.Fatalf("vp=%dx%d tab=%d line %d broken side border: %q", w, h, tab, i, plain)
						}
						if strings.HasPrefix(plain, "╰") && !strings.HasSuffix(plain, "╯") {
							t.Fatalf("vp=%dx%d tab=%d line %d broken bottom border: %q", w, h, tab, i, plain)
						}
					}
				}

				// Help overlay.
				m.showHelp = true
				hFrame := m.renderFrame(w, h, useColor)
				hLines := strings.Split(hFrame, "\n")
				if len(hLines) != h {
					t.Fatalf("vp=%dx%d help priv=%d color=%v: got %d lines, want %d", w, h, priv, useColor, len(hLines), h)
				}
				for i, ln := range hLines {
					if vw := tuiVisibleWidth(ln); vw != w {
						t.Fatalf("vp=%dx%d help line %d: width %d != %d (%q)", w, h, i, vw, w, stripANSI(ln))
					}
				}
			}
		}
	}
}

func TestTuiLayout_VerifierRegressions(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()

	// 1. G/End before first frame renders (e.g. --tab quotas --keys 'G' --dump 36x20)
	// MUST scroll to bottom and reveal Org Credits / openai.
	m := richLayoutTestModel(now)
	m.tab = tuiTabQuotas
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'G'})
	qBot := stripANSI(m.renderFrame(36, 20, false))
	if !strings.Contains(qBot, "Org Credits") || !strings.Contains(qBot, "openai") {
		t.Fatalf("G before first render failed to scroll to Org Credits:\n%s", qBot)
	}

	// Switching from a non-overflowing tab to an overflowing tab + pressing J/End
	// must not clamp against stale viewTotalLines from the prior tab.
	m.tab = tuiTabUsage
	m.detailOpen[tuiTabUsage] = false
	_ = m.renderFrame(160, 48, false) // non-overflowing
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '3'})
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'G'})
	qAfterSwitch := stripANSI(m.renderFrame(36, 20, false))
	if !strings.Contains(qAfterSwitch, "openai") {
		t.Fatalf("G right after tab switch clamped against stale layout:\n%s", qAfterSwitch)
	}

	// 2. Footer preserves scroll cue alongside m.notice, trims cleanly on token
	// boundaries when rightBadge == "", and advertises b:bedside on Usage.
	m2 := richLayoutTestModel(now)
	m2.tab = tuiTabQuotas
	m2.detailOpen[tuiTabQuotas] = true
	m2.notice = "group by: model"
	f44 := stripANSI(m2.renderFrame(44, 24, false))
	lastLine44 := strings.Split(f44, "\n")[23]
	if !strings.Contains(lastLine44, "group by") || (!strings.Contains(lastLine44, "↓") && !strings.Contains(lastLine44, "↕")) {
		t.Fatalf("footer with notice dropped scroll cue: %q", lastLine44)
	}

	m2.tab = tuiTabUsage
	m2.notice = ""
	m2.detailOpen[tuiTabUsage] = false
	m2.fleetPeers = []string{"local", "lin-big-omarchy"}
	m2.fleetEnabled = true
	u90 := stripANSI(m2.renderFrame(90, 26, false))
	u90Footer := strings.TrimRight(strings.Split(u90, "\n")[25], " ")
	if strings.HasSuffix(u90Footer, "  p") || strings.HasSuffix(u90Footer, " p") {
		t.Fatalf("Usage 90x26 footer clipped mid-token: %q", u90Footer)
	}
	u140 := stripANSI(m2.renderFrame(140, 28, false))
	if !strings.Contains(u140, "b:bedside") {
		t.Fatalf("Usage 140x28 footer missing b:bedside:\n%s", u140)
	}

	// 3. 2:Usage with 8 model rows + Usage Details open at 44x24 keeps the full
	// Usage Details box (including Cost dollar figure & bottom border) unclipped.
	m3 := richLayoutTestModel(now)
	m3.tab = tuiTabUsage
	m3.groupIdx = tuiUsageGroupIndex("model")
	cModel := 3212.84
	m3.snap.usage.Rows = make([]UsageRow, 8)
	for i := range m3.snap.usage.Rows {
		c := cModel / float64(i+1)
		m3.snap.usage.Rows[i] = UsageRow{
			Key: fmt.Sprintf("claude-model-%d", i+1), Input: 91100, Output: 32500000,
			CacheRead: 7960000000, CacheWrite: 184400000, Total: 8180000000, Turns: 43058, Cost: &c,
		}
	}
	m3.detailOpen[tuiTabUsage] = true
	u44 := stripANSI(m3.renderFrame(44, 24, false))
	for _, want := range []string{"Usage by MODEL", "30-Day Trend", "Usage Details", "CacheW: 184.4M", "$3212.84"} {
		if !strings.Contains(u44, want) {
			t.Fatalf("Usage 44x24 with 8 models + details clipped %q:\n%s", want, u44)
		}
	}

	// 4. Copilot review regressions:
	// (a) Opening Quota Details on 36x20 with 16 quota rows & row 0 selected
	// immediately reveals Quota Details inside the viewport (never hidden below fold).
	m4 := richLayoutTestModel(now)
	m4.tab = tuiTabQuotas
	m4.snap.quotas = nil
	for i := 0; i < 16; i++ {
		m4.snap.quotas = append(m4.snap.quotas, AccountQuota{
			Name: fmt.Sprintf("acct-%d", i+1), Provider: fmt.Sprintf("prov%d", i+1),
			Source: "oauth", Status: "ok", FetchedAt: now - 30,
			Windows: []QuotaWindow{{Name: "weekly", Remaining: 75}},
		})
	}
	m4.snap.quotaAt = now - 30
	m4.handleKey(tuiKeyEvent{kind: keyEnter})
	q36Detail := stripANSI(m4.renderFrame(36, 20, false))
	if !strings.Contains(q36Detail, "Quota Details") {
		t.Fatalf("Enter on 16-row Quotas at 36x20 hid Quota Details below viewport:\n%s", q36Detail)
	}

	// (b) Scrolling a detail drawer past its top border sets HeaderRow=0 so clicking
	// its first visible content row does NOT unexpectedly close the drawer.
	m4.viewScroll[tuiTabQuotas] = 100
	_ = m4.renderFrame(36, 12, false)
	for _, r := range m4.layout.regions {
		if r.Kind == "detail" && r.HeaderRow == 0 {
			m4.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 10, mouseRow: r.TopRow})
			if !m4.detailOpen[tuiTabQuotas] {
				t.Fatal("clicking visible content row of scrolled detail drawer closed it unexpectedly")
			}
		}
	}
}
