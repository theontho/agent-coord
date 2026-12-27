package meter

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func richOrgCreditsTestModel(now int64) *tuiModel {
	m := richLayoutTestModel(now)
	m.snap.orgCredits = &OrgCreditReport{
		FetchedAt:    now - 125,
		TotalUsedUSD: 8685.20,
		TotalRemUSD:  1850.00,
		Accounts: []OrgCreditAccount{
			{
				Name:               "claude-org",
				Provider:           "claude",
				Org:                "SecretCorp AI Engineering Platform",
				Account:            "alice@secretcorp.com",
				Plan:               "enterprise_max",
				Status:             "ok",
				Source:             "oauth-api@lin-secret.taile584c3.ts.net",
				FetchedAt:          now - 125,
				CreditsUnit:        "USD",
				GrantUSD:           500.00,
				UsedUSD:            200.00,
				RemainingUSD:       300.00,
				PeriodDays:         30,
				PeriodLabel:        "30d",
				PlanExpiresAt:      now + 5*86400,
				CreditExpiresAt:    now + 20*86400,
				ResetCreditsAvail:  2,
				ResetCreditsExpiry: now + 7*86400,
				OverageEnabled:     true,
				OverageUsedUSD:     24.50,
				OverageLimitUSD:    100.00,
				ByModel:            map[string]float64{"claude-opus-4-6": 150.00, "claude-sonnet-4-6": 50.00},
				Note:               "local 30d logs: $198.40 from /Users/alice/.claude/usage.jsonl",
			},
			{
				Name:             "copilot",
				Provider:         "copilot",
				Org:              "github, microsoft, MicrosoftCopilotEnterprise",
				Account:          "octocat-corp",
				Plan:             "enterprise",
				Status:           "ok",
				Source:           "live",
				FetchedAt:        now - 60,
				CreditsUnit:      "AIC",
				CreditsUsed:      848520,
				UsedUSD:          8485.20,
				CreditsLimit:     1000000,
				GrantUSD:         10000.00,
				CreditsRemaining: 151480,
				RemainingUSD:     1514.80,
				USDPerCredit:     0.01,
				PeriodDays:       30,
				PeriodLabel:      "30d",
				CreditExpiresAt:  now + 18*86400,
				OverageEnabled:   true,
				Note:             "local 30d logs: 848,520 AIC ($8485.20); enterprise metered billing active",
			},
			{
				Name:      "google",
				Provider:  "google",
				Org:       "-",
				Status:    "info",
				Source:    "config",
				FetchedAt: now - 300,
				Note:      "configure [org.credits.google] grant_usd in config.toml",
			},
			{
				Name:      "openai",
				Provider:  "openai",
				Org:       "SecretOpenAIOrg",
				Plan:      "plus",
				Status:    "error",
				Source:    "oauth-api",
				FetchedAt: now - 45,
				Error:     "billing API returned 403 for /Users/alice/.codex/auth.json",
				Note:      "no prepaid credits configured",
			},
		},
	}

	// Attach provider analytics for copilot & codex (fallback for openai).
	m.snap.provAnalytics["copilot"] = ProviderAnalyticsSummary{
		Provider:         "copilot",
		Window30dTokens:  420_000_000,
		Window30dCost:    8485.20,
		Window30dHasCost: true,
		Today:            DailyPoint{Tokens: 28_500_000},
		Daily:            m.snap.allAnalytics.Daily,
		TopProjects:      []ProjectUsageRow{{Repo: "secret-alpha-repo", SharePct: 62}, {Repo: "agent-coord", SharePct: 28}},
	}
	m.snap.provAnalytics["codex"] = ProviderAnalyticsSummary{
		Provider:         "codex",
		Window30dTokens:  95_000_000,
		Window30dCost:    120.00,
		Window30dHasCost: true,
		Today:            DailyPoint{Tokens: 4_200_000},
		Daily:            m.snap.allAnalytics.Daily,
		TopProjects:      []ProjectUsageRow{{Repo: "codex-cli", SharePct: 75}},
	}
	return m
}

func TestTuiQuotas_UnifiedCursorStepsIntoOrgCreditsAndBack(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richOrgCreditsTestModel(now)
	m.tab = tuiTabQuotas

	quotaRows := tuiCountQuotaRows(m.snap.quotas)
	orgRows := len(m.snap.orgCredits.Accounts)
	if quotaRows != 6 || orgRows != 4 {
		t.Fatalf("unexpected fixture counts: quotaRows=%d orgRows=%d", quotaRows, orgRows)
	}
	assertEq(t, m.rowCount(tuiTabQuotas), quotaRows+orgRows)

	// Step down through all 6 subscription quota rows with 'j', then into Org & Extra Credits.
	for step := 0; step < quotaRows; step++ {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'j'})
	}
	assertEq(t, m.cursor[tuiTabQuotas], quotaRows) // first org credit row (claude-org)

	// Render with color enabled: selected Org Credit row shows ▸ and preserves inner ANSI dim/color codes.
	frameColor := m.renderFrame(160, 48, true)
	plain := stripANSI(frameColor)
	if !strings.Contains(plain, "▸claude-org") {
		t.Fatalf("expected ▸ highlight on first Org Credit row:\n%s", plain)
	}
	// Ensure no subscription quota row has ▸ when cursor is in Org & Extra Credits.
	for _, ln := range strings.Split(plain, "\n") {
		if strings.Contains(ln, "▸agy") || strings.Contains(ln, "▸claude ") || strings.Contains(ln, "▸copilot ") {
			t.Fatalf("subscription quota row should not be selected when cursor is in Org Credits: %q", ln)
		}
	}
	// Verify ANSI preservation on the selected org credit row (accent triangle + status color + dim source).
	pal := makeTuiPalette(true)
	foundColoredSelected := false
	for _, ln := range strings.Split(frameColor, "\n") {
		if strings.Contains(ln, "▸") && strings.Contains(stripANSI(ln), "claude-org") {
			if !strings.Contains(ln, pal.accent+"▸") || !strings.Contains(ln, pal.green) || !strings.Contains(ln, pal.dim) {
				t.Fatalf("selected Org Credit row lost inner ANSI colors: %q", ln)
			}
			foundColoredSelected = true
		}
	}
	if !foundColoredSelected {
		t.Fatalf("did not find ANSI-colored selected claude-org row in frame")
	}

	// Step down to the last org credit row and clamp cleanly past the end.
	for step := 0; step < orgRows+2; step++ {
		m.handleKey(tuiKeyEvent{kind: keyDown})
	}
	assertEq(t, m.cursor[tuiTabQuotas], quotaRows+orgRows-1)
	if f := stripANSI(m.renderFrame(160, 48, false)); !strings.Contains(f, "▸openai") {
		t.Fatalf("expected ▸ highlight on last Org Credit row (openai):\n%s", f)
	}

	// Step back up with 'k' from Org & Extra Credits seamlessly into the last subscription quota row.
	for step := 0; step < orgRows; step++ {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'k'})
	}
	assertEq(t, m.cursor[tuiTabQuotas], quotaRows-1)
	if f := stripANSI(m.renderFrame(160, 48, false)); !strings.Contains(f, "▸copilot") {
		t.Fatalf("expected ▸ highlight back on last subscription quota row (copilot):\n%s", f)
	}
}

func TestTuiQuotas_MouseClickSelectsOrgCreditAndSecondClickOpensDetails(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richOrgCreditsTestModel(now)
	m.tab = tuiTabQuotas
	quotaRows := tuiCountQuotaRows(m.snap.quotas)

	for _, sz := range [][2]int{{160, 48}, {68, 30}} {
		m.cursor[tuiTabQuotas] = 0
		m.detailOpen[tuiTabQuotas] = false
		m.viewScroll[tuiTabQuotas] = 0
		_ = m.renderFrame(sz[0], sz[1], false)

		var credReg *tuiRegion
		for i := range m.layout.regions {
			if m.layout.regions[i].Kind == "credits" {
				credReg = &m.layout.regions[i]
				break
			}
		}
		if credReg == nil {
			t.Fatalf("%dx%d: expected credits region in layout: %+v", sz[0], sz[1], m.layout.regions)
		}
		assertEq(t, credReg.ListStartIdx, quotaRows)
		if credReg.ListCount < 2 || credReg.ListStartRow <= 0 {
			t.Fatalf("%dx%d: expected clickable Org Credits list rows, got %+v", sz[0], sz[1], credReg)
		}

		// First click on 2nd Org Credit row (copilot, index quotaRows+1) selects it without opening details yet.
		copilotRow := credReg.ListStartRow + 1
		m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 12, mouseRow: copilotRow})
		assertEq(t, m.cursor[tuiTabQuotas], quotaRows+1)
		assertEq(t, m.detailOpen[tuiTabQuotas], false)

		// Second click on the same already-selected row toggles Org Credit Details open!
		_ = m.renderFrame(sz[0], sz[1], false)
		m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 12, mouseRow: copilotRow})
		assertEq(t, m.detailOpen[tuiTabQuotas], true)
		openFrame := stripANSI(m.renderFrame(sz[0], sz[1], false))
		if !strings.Contains(openFrame, "Org Credit Details") || !strings.Contains(openFrame, "848,520 AIC ($8485.20)") {
			t.Fatalf("%dx%d: second click should open Org Credit Details for copilot:\n%s", sz[0], sz[1], openFrame)
		}

		// Wheel down over the current credits region advances cursor to next org credit row (google).
		var curCredReg *tuiRegion
		for i := range m.layout.regions {
			if m.layout.regions[i].Kind == "credits" {
				curCredReg = &m.layout.regions[i]
				break
			}
		}
		if curCredReg == nil || curCredReg.ListStartRow <= 0 {
			t.Fatalf("%dx%d: expected credits region still visible after opening Org Credit Details: %+v", sz[0], sz[1], m.layout.regions)
		}
		m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 65, mouseCol: 12, mouseRow: curCredReg.ListStartRow})
		assertEq(t, m.cursor[tuiTabQuotas], quotaRows+2)

		// Clicking the Org Credit Details top border closes the drawer.
		_ = m.renderFrame(sz[0], sz[1], false)
		var detReg *tuiRegion
		for i := range m.layout.regions {
			if m.layout.regions[i].Kind == "detail" {
				detReg = &m.layout.regions[i]
				break
			}
		}
		if detReg == nil || detReg.HeaderRow <= 0 {
			t.Fatalf("%dx%d: expected visible detail region with header row, got %+v", sz[0], sz[1], m.layout.regions)
		}
		m.handleKey(tuiKeyEvent{kind: keyMouse, mouseBtn: 0, mouseCol: 12, mouseRow: detReg.HeaderRow})
		assertEq(t, m.detailOpen[tuiTabQuotas], false)
	}
}

func TestTuiQuotas_OrgCreditDetailsRichContentAndStackedVisibility(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richOrgCreditsTestModel(now)
	m.tab = tuiTabQuotas
	quotaRows := tuiCountQuotaRows(m.snap.quotas)

	// Select copilot org credit row and press Enter -> opens Org Credit Details.
	m.cursor[tuiTabQuotas] = quotaRows + 1
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	assertEq(t, m.detailOpen[tuiTabQuotas], true)

	wide := stripANSI(m.renderFrame(160, 48, true))
	for _, want := range []string{
		"AI Account Quotas",
		"Org & Extra Credits",
		"Org Credit Details",
		"github, microsoft, MicrosoftCopilotEnterprise",
		"octocat-corp",
		"848,520 AIC ($8485.20)",
		"151,480 AIC ($1514.80)",
		"1,000,000 AIC ($10000.00)",
		"Period: 30d",
		"Overage / Extra: enabled",
		"Credits expire: 2027-01-01 (in 18d 0h)",
		"1m ago",
		"▕",
		"▏",
		"secret-alpha-repo 62%",
		"enterprise metered billing active",
	} {
		if !strings.Contains(wide, want) {
			t.Fatalf("wide Org Credit Details (copilot) missing %q:\n%s", want, wide)
		}
	}

	// Verify AI Account Quotas -> Org & Extra Credits -> Org Credit Details stacked order.
	idxQuotas := strings.Index(wide, "AI Account Quotas")
	idxOrgBox := strings.Index(wide, "Org & Extra Credits")
	idxDetail := strings.Index(wide, "Org Credit Details")
	if !(idxQuotas < idxOrgBox && idxOrgBox < idxDetail) {
		t.Fatalf("expected stacked order Quotas(%d) < OrgCredits(%d) < OrgDetail(%d)", idxQuotas, idxOrgBox, idxDetail)
	}

	// Move cursor to claude-org (row 0 of org credits) -> PlanExpiresAt + ResetCredits + ByModel + Overage limit.
	m.cursor[tuiTabQuotas] = quotaRows
	claudeFrame := stripANSI(m.renderFrame(160, 48, false))
	for _, want := range []string{
		"SecretCorp AI Engineering Platform",
		"alice@secretcorp.com",
		"enterprise_max",
		"Plan expires: Dec 19, 2026 (in 5d 0h)",
		"Credits expire: 2027-01-03 (in 20d 0h)",
		"Overage / Extra: enabled ($24.50 / $100.00)",
		"Reset Credits: 2 available",
		"claude-opus-4-6 $150.00",
		"2m ago",
	} {
		if !strings.Contains(claudeFrame, want) {
			t.Fatalf("wide Org Credit Details (claude-org) missing %q:\n%s", want, claudeFrame)
		}
	}

	// Move cursor to openai (error + codex analytics fallback).
	m.cursor[tuiTabQuotas] = quotaRows + 3
	openaiFrame := stripANSI(m.renderFrame(160, 48, false))
	for _, want := range []string{
		"SecretOpenAIOrg",
		"Error: billing API returned 403",
		"Note: no prepaid credits configured",
		"codex-cli 75%",
	} {
		if !strings.Contains(openaiFrame, want) {
			t.Fatalf("wide Org Credit Details (openai) missing %q:\n%s", want, openaiFrame)
		}
	}

	// Works even when subscription quotas slice is empty (only orgCredits present).
	mOnly := richOrgCreditsTestModel(now)
	mOnly.tab = tuiTabQuotas
	mOnly.snap.quotas = nil
	assertEq(t, mOnly.rowCount(tuiTabQuotas), 4)
	mOnly.handleKey(tuiKeyEvent{kind: keyChar, ch: ' '})
	assertEq(t, mOnly.detailOpen[tuiTabQuotas], true)
	onlyFrame := stripANSI(mOnly.renderFrame(140, 36, false))
	if !strings.Contains(onlyFrame, "▸claude-org") || !strings.Contains(onlyFrame, "Org Credit Details") {
		t.Fatalf("expected Org Credits selectable & explorable when quotas list is empty:\n%s", onlyFrame)
	}
}

func TestTuiQuotas_OrgCreditDetailsNarrowWrapAndPrivacyLevels(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richOrgCreditsTestModel(now)
	m.tab = tuiTabQuotas
	quotaRows := tuiCountQuotaRows(m.snap.quotas)
	m.cursor[tuiTabQuotas] = quotaRows // claude-org (has org, email, host, path, USD, overage)
	m.handleKey(tuiKeyEvent{kind: keyEnter})

	// 1. Narrow mobile widths (44x24, 36x20): autoReveal keeps Org Credit Details visible with exact borders.
	for _, sz := range [][2]int{{44, 24}, {36, 20}} {
		m.autoReveal = true
		m.viewScroll[tuiTabQuotas] = 0
		frame := stripANSI(m.renderFrame(sz[0], sz[1], false))
		if !strings.Contains(frame, "Org Credit Details") {
			t.Fatalf("%dx%d: expected autoReveal to show Org Credit Details:\n%s", sz[0], sz[1], frame)
		}
		lines := strings.Split(frame, "\n")
		if len(lines) != sz[1] {
			t.Fatalf("%dx%d: got %d lines, want %d", sz[0], sz[1], len(lines), sz[1])
		}
		for i, ln := range lines {
			if w := tuiVisibleWidth(ln); w > sz[0] {
				t.Fatalf("%dx%d line %d width %d > %d: %q", sz[0], sz[1], i, w, sz[0], ln)
			}
			if strings.HasPrefix(ln, "╭") && !strings.HasSuffix(ln, "╮") {
				t.Fatalf("%dx%d broken top border on line %d: %q", sz[0], sz[1], i, ln)
			}
			if strings.HasPrefix(ln, "│") && !strings.HasSuffix(ln, "│") {
				t.Fatalf("%dx%d broken side border on line %d: %q", sz[0], sz[1], i, ln)
			}
			if strings.HasPrefix(ln, "╰") && !strings.HasSuffix(ln, "╯") {
				t.Fatalf("%dx%d broken bottom border on line %d: %q", sz[0], sz[1], i, ln)
			}
		}
	}

	// 2. Privacy level 1 (names): zero leaks of org, email, account, host, paths, or project repo names.
	m.privacy = 1
	for _, orgIdx := range []int{0, 1, 3} {
		m.cursor[tuiTabQuotas] = quotaRows + orgIdx
		m.autoReveal = true
		for _, sz := range [][2]int{{150, 42}, {44, 24}} {
			frame := stripANSI(m.renderFrame(sz[0], sz[1], false))
			for _, leak := range []string{
				"SecretCorp",
				"alice@secretcorp.com",
				"lin-secret.taile584c3.ts.net",
				"/Users/alice",
				"MicrosoftCopilotEnterprise",
				"octocat-corp",
				"secret-alpha-repo",
				"SecretOpenAIOrg",
			} {
				if strings.Contains(frame, leak) {
					t.Fatalf("privacy=1 orgIdx=%d %dx%d leaked %q:\n%s", orgIdx, sz[0], sz[1], leak, frame)
				}
			}
		}
	}

	// 3. Privacy level 2 (all): also zero leaks of $ amounts or bare/unit AIC values AND exact aligned box borders!
	m.privacy = 2
	for _, orgIdx := range []int{0, 1} {
		m.cursor[tuiTabQuotas] = quotaRows + orgIdx
		m.autoReveal = true
		for _, sz := range [][2]int{{150, 42}, {44, 24}, {36, 20}} {
			frame := stripANSI(m.renderFrame(sz[0], sz[1], false))
			for _, leak := range []string{
				"SecretCorp",
				"alice@secretcorp.com",
				"MicrosoftCopilotEnterprise",
				"$8485.20",
				"$1514.80",
				"$10000.00",
				"$200.00",
				"$300.00",
				"$500.00",
				"$24.50",
				"$150.00",
				"8485.20",
				"1514.80",
				"10000.00",
				"848,520",
				"151,480",
				"1,000,000",
				"848,520 AIC",
				"151,480 AIC",
				"1,000,000 AIC",
			} {
				if strings.Contains(frame, leak) {
					t.Fatalf("privacy=2 orgIdx=%d %dx%d leaked %q:\n%s", orgIdx, sz[0], sz[1], leak, frame)
				}
			}
			for i, ln := range strings.Split(frame, "\n") {
				if strings.HasPrefix(ln, "╭") && !strings.HasSuffix(ln, "╮") {
					t.Fatalf("privacy=2 orgIdx=%d %dx%d shifted top border line %d: %q", orgIdx, sz[0], sz[1], i, ln)
				}
				if strings.HasPrefix(ln, "│") && !strings.HasSuffix(ln, "│") {
					t.Fatalf("privacy=2 orgIdx=%d %dx%d shifted side border line %d: %q", orgIdx, sz[0], sz[1], i, ln)
				}
				if strings.HasPrefix(ln, "╰") && !strings.HasSuffix(ln, "╯") {
					t.Fatalf("privacy=2 orgIdx=%d %dx%d shifted bottom border line %d: %q", orgIdx, sz[0], sz[1], i, ln)
				}
			}
		}
	}

	// Fractional AIC values are also masked without shifting width.
	if masked := tuiMaskMoneyLine("│ Used: 1,234.5 AIC ($12.35) │"); strings.Contains(masked, "1,234") || strings.Contains(masked, ".5") || strings.Contains(masked, "$12.35") || tuiVisibleWidth(masked) != tuiVisibleWidth("│ Used: 1,234.5 AIC ($12.35) │") {
		t.Fatalf("fractional AIC mask failed or shifted width: %q", masked)
	}
}

func TestTuiTabOrder_Quotas3Sessions4(t *testing.T) {
	// Enum, names, short labels, parseTuiTab.
	assertEq(t, tuiTabOverview, tuiTab(0))
	assertEq(t, tuiTabUsage, tuiTab(1))
	assertEq(t, tuiTabQuotas, tuiTab(2))
	assertEq(t, tuiTabSessions, tuiTab(3))
	assertEq(t, tuiTabLeases, tuiTab(4))
	assertEq(t, tuiTabNames[tuiTabQuotas], "Quotas")
	assertEq(t, tuiTabNames[tuiTabSessions], "Sessions")
	assertEq(t, tuiTabShort[tuiTabQuotas], "Qu")
	assertEq(t, tuiTabShort[tuiTabSessions], "Se")

	assertEq(t, parseTuiTab("3"), tuiTabQuotas)
	assertEq(t, parseTuiTab("quotas"), tuiTabQuotas)
	assertEq(t, parseTuiTab("quota"), tuiTabQuotas)
	assertEq(t, parseTuiTab("4"), tuiTabSessions)
	assertEq(t, parseTuiTab("sessions"), tuiTabSessions)
	assertEq(t, parseTuiTab("session"), tuiTabSessions)

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	m := richLayoutTestModel(now)

	// Header renders 1:Overview  2:Usage  3:Quotas  4:Sessions  5:Jobs and Overview hints 4:Sessions │ 5:Jobs.
	ov := stripANSI(m.renderFrame(140, 32, false))
	for _, want := range []string{"1:Overview", "2:Usage", "3:Quotas", "4:Sessions", "5:Jobs", "4:Sessions │ 5:Jobs"} {
		if !strings.Contains(ov, want) {
			t.Fatalf("Overview missing %q:\n%s", want, ov)
		}
	}
	if strings.Index(ov, "3:Quotas") > strings.Index(ov, "4:Sessions") {
		t.Fatalf("expected 3:Quotas before 4:Sessions in header:\n%s", ov)
	}

	// Tab cycling: Overview -> Usage -> Quotas -> Sessions -> Jobs.
	m.handleKey(tuiKeyEvent{kind: keyTab})
	assertEq(t, m.tab, tuiTabUsage)
	m.handleKey(tuiKeyEvent{kind: keyTab})
	assertEq(t, m.tab, tuiTabQuotas)
	m.handleKey(tuiKeyEvent{kind: keyTab})
	assertEq(t, m.tab, tuiTabSessions)
	m.handleKey(tuiKeyEvent{kind: keyTab})
	assertEq(t, m.tab, tuiTabLeases)

	// Direct keys '3' -> Quotas, '4' -> Sessions.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '3'})
	assertEq(t, m.tab, tuiTabQuotas)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '4'})
	assertEq(t, m.tab, tuiTabSessions)

	// Help overlay shows Overview/Usage/Quotas/Sessions/Jobs.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '?'})
	help := stripANSI(m.renderFrame(132, 24, false))
	if !strings.Contains(help, "Overview/Usage/Quotas/Sessions/Jobs") {
		t.Fatalf("Help missing updated tab order:\n%s", help)
	}

	// CLI --keys 3 -> Quotas, --keys 4 -> Sessions (with HOME + USERPROFILE for Windows CI).
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(root, ".codex"))
	setConst(t, &StateFile, filepath.Join(root, "state.json"))
	setConst(t, &ConfigFile, filepath.Join(root, "config.toml"))
	savedCall := callFn
	defer func() { callFn = savedCall }()
	callFn = func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
		return map[string]any{
			"capacity": map[string]any{"cores": 8.0, "mem": float64(32 * GiB)},
			"free":     map[string]any{"cores": 6.0, "mem": float64(24 * GiB)},
		}, nil
	}

	outBuf, errBuf := captureOutput(t)
	if code := run([]string{"tui", "--dump", "100x26", "--tab", "overview", "--keys", "4"}); code != 0 {
		t.Fatalf("tui --dump --keys 4 failed code=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(outBuf.String(), "Linked Sessions, Subagents, Jobs & PRs") {
		t.Fatalf("expected Sessions tab after --keys 4:\n%s", outBuf.String())
	}
}
