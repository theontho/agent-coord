package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sampleTuiModel(now int64) *tuiModel {
	cost1 := 142.50
	cost2 := 48.20
	costTot := cost1 + cost2
	delta := 0.0
	m := newTuiModel(&Args{}, &ElasticConfig{})
	// Isolate unit test fixtures from the host's personal [fleet] config.toml.
	m.fleetPeers = []string{"local"}
	m.cachedFleetPeers = []string{"local"}
	m.cachedHasRemoteFleet = false
	m.fleetEnabled = false
	m.snap = tuiSnapshot{
		now:           now,
		host:          "test-host",
		loadedStatus:  true,
		loadedUsage:   true,
		loadedQuotas:  true,
		loadedStorage: true,
		status: map[string]any{
			"capacity":  map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
			"free":      map[string]any{"cores": 7.0, "mem": float64(42 * GiB)},
			"available": float64(44 * GiB),
			"load":      []any{3.2, 4.1, 3.8},
			"pressure": map[string]any{
				"host": map[string]any{
					"cpu":    map[string]any{"some": 12.5},
					"memory": map[string]any{"some": 0.4},
					"io":     map[string]any{"some": 1.2},
				},
			},
			"leases": []any{
				map[string]any{
					"id": "L101", "agent": "claude-1", "cores": 4.0,
					"mem": float64(8 * GiB), "mem_used": float64(3 * GiB),
					"project": "agent-coord", "label": "go test -race",
				},
			},
			"queue": []any{
				map[string]any{
					"id": "L102", "agent": "codex-2", "cores": 8.0,
					"mem": float64(16 * GiB), "project": "bedside", "label": "cargo test",
				},
			},
			"locks": map[string]any{
				"gpu": map[string]any{"agent": "claude-1", "reason": "bench run"},
			},
		},
		usage: UsageReport{
			By: "agent",
			Rows: []UsageRow{
				{Key: "claude", Input: 100000, Output: 500000, CacheRead: 120000000, CacheWrite: 4000000, Total: 124600000, Turns: 420, Cost: &cost1},
				{Key: "codex", Input: 80000, Output: 220000, CacheRead: 40000000, CacheWrite: 0, Total: 40300000, Turns: 140, Cost: &cost2},
			},
			Totals: UsageRow{Key: "total", Input: 180000, Output: 720000, CacheRead: 160000000, CacheWrite: 4000000, Total: 164900000, Turns: 560, Cost: &costTot},
			Live: []LiveAgentSession{
				{Kind: "claude", State: "working", Repo: "agent-coord", Model: "claude-opus-4-6", Usage: TokenUsage{Input: 1000, Output: 2000, Cost: &cost2}},
			},
		},
		linked: LinkedUsageReport{
			Sessions: []LinkedSession{
				{
					Kind: "claude", Session: "sess-alpha-1234", Repo: "agent-coord", Branch: "feat/pr-67",
					Model: "claude-opus-4-6", FirstTS: now - 3600, LastTS: now - 60,
					OwnUsage:      TokenUsage{Input: 100000, Output: 50000, Cost: &cost2},
					SubagentCount: 2,
					SubagentUsage: TokenUsage{Input: 40000, Output: 20000},
					TotalUsage:    TokenUsage{Input: 140000, Output: 70000, Cost: &cost1},
					Subagents: []LinkedSubagent{
						{Session: "sub-1", Model: "claude-sonnet-4", Usage: TokenUsage{Input: 25000, Output: 12000}},
					},
					CoordJobCount: 1, CoordCoreSec: 1800,
					CoordJobs: []LinkedCoordJob{
						{ID: "L101", Label: "go test -race", Cores: 4, Mem: 8 * GiB, RunSec: 450},
					},
					LinkedPRs: []string{"agent-coord#67"},
				},
			},
			PRs: []LinkedPR{
				{Key: "agent-coord#67", Stage: "ready", SessionCount: 1, SubagentCount: 2, Usage: TokenUsage{Input: 140000, Output: 70000, Cost: &cost1}, CoordJobCount: 1, CoordCoreSec: 1800, PRCoordCerts: 2, Title: "Add interactive TUI"},
			},
		},
		bedsideDS: &BedsideDataset{BucketCount: 100, FilesRead: []string{"days", "state", "journal"}},
		bedsideRows: []BedsideCompareRow{
			{Agent: "claude", CoordTotal: 124600000, BedsideTotal: 124600000, DeltaPct: &delta, CoordCost: &cost1, BedsideCost: &cost1},
		},
		quotas: []AccountQuota{
			{
				Name: "agy", Provider: "agy", Account: "default", Plan: "pro", Source: "agy usage", FetchedAt: now - 30,
				Windows: []QuotaWindow{
					{Group: "Gemini", Name: "weekly", Used: 12, Remaining: 88, ResetsAt: now + 86400},
					{Group: "Gemini", Name: "5h", Used: 45, Remaining: 55, ResetsAt: now + 7200},
				},
			},
			{
				Name: "copilot", Provider: "copilot", Account: "default", Plan: "enterprise", Source: "gh api", FetchedAt: now - 30,
				Windows: []QuotaWindow{{Name: "premium", Unlimited: true}},
			},
			{
				Name: "claude", Provider: "claude", Account: "default", Plan: "max_20x", Source: "claude auth", FetchedAt: now - 30,
			},
		},
		quotaAt: now - 30,
	}
	return m
}

func TestTuiRenderAllTabsWideAndNarrow(t *testing.T) {
	now := time.Now().Unix()
	sizes := [][2]int{{140, 38}, {80, 24}, {60, 22}, {42, 28}, {36, 20}}
	for _, sz := range sizes {
		w, h := sz[0], sz[1]
		for tab := tuiTab(0); tab < tuiTabCount; tab++ {
			m := sampleTuiModel(now)
			m.tab = tab
			m.detailOpen[tab] = true
			if tab == tuiTabUsage {
				m.showBedside = true
			}
			for _, useColor := range []bool{false, true} {
				frame := m.renderFrame(w, h, useColor)
				lines := strings.Split(frame, "\n")
				if len(lines) != h {
					t.Fatalf("tab=%d size=%dx%d color=%v: got %d lines, want %d", tab, w, h, useColor, len(lines), h)
				}
				for i, l := range lines {
					if vw := tuiVisibleWidth(l); vw != w {
						t.Fatalf("tab=%d size=%dx%d color=%v line %d: visible width %d != %d (%q)", tab, w, h, useColor, i, vw, w, l)
					}
				}
			}
		}
	}
}

func TestTuiKeyNavigationAndToggles(t *testing.T) {
	m := sampleTuiModel(time.Now().Unix())

	// Tab 2 (Usage by agent): Enter drills down into that agent's models; Esc backs out.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '2'})
	assertEq(t, m.tab, tuiTabUsage)
	req, _, _ := m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !req || m.filterAgent() != "claude" || m.usageBy() != "model" || !m.drillFromAgent {
		t.Fatalf("expected drill into claude models, got agent=%q by=%q drill=%v", m.filterAgent(), m.usageBy(), m.drillFromAgent)
	}
	// On model view, Enter opens Usage Details drawer; first Esc closes drawer, second Esc backs out of drill-down.
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.detailOpen[tuiTabUsage] {
		t.Fatal("Enter on Usage by model should open Usage Details")
	}
	if frame := m.renderFrame(110, 30, false); !strings.Contains(frame, "Usage Details") {
		t.Fatalf("missing Usage Details:\n%s", frame)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.detailOpen[tuiTabUsage] {
		t.Fatal("first Esc should close Usage Details")
	}
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyEsc})
	if !req || m.usageBy() != "agent" || m.filterAgent() != "" {
		t.Fatalf("second Esc should back out of drill-down, got by=%q agent=%q", m.usageBy(), m.filterAgent())
	}

	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'v'})
	if !req || m.usageBy() != "model" {
		t.Fatalf("expected group=model, got %q (req=%v)", m.usageBy(), req)
	}
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'w'})
	if !req || m.sinceLabel() != "30d" {
		t.Fatalf("expected window=30d, got %q (req=%v)", m.sinceLabel(), req)
	}
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
	if !req || m.filterAgent() != "claude" {
		t.Fatalf("expected filter=claude, got %q", m.filterAgent())
	}
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'b'})
	if !req || !m.showBedside {
		t.Fatalf("expected bedside overlay on")
	}

	// Sessions tab: 'i' toggles quick inline Session Details drawer, Enter opens full-screen Session Telemetry View.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '4'})
	assertEq(t, m.tab, tuiTabSessions)
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'i'})
	if !m.detailOpen[tuiTabSessions] {
		t.Fatal("'i' should toggle quick inline session detail drawer")
	}
	if frame := m.renderFrame(120, 34, false); !strings.Contains(frame, "Session Details") || !strings.Contains(frame, "agent-coord#67") {
		t.Fatalf("session detail missing expected content:\n%s", frame)
	}
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.sessionViewOpen || !m.sessionViewNeedsFetch {
		t.Fatal("Enter on Sessions should open full-screen Session Telemetry View and queue fetch")
	}
	if frame := m.renderFrame(120, 34, false); !strings.Contains(frame, "Loading session telemetry...") || !strings.Contains(frame, "Subagents & Linked Coord Jobs") {
		t.Fatalf("full-screen session view missing expected content:\n%s", frame)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.sessionViewOpen {
		t.Fatal("Esc should close full-screen Session View back to 4:Sessions")
	}

	// Quotas tab + Enter expands Quota Details; selected row shows ▸ and preserves bar ANSI colors.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '3'})
	assertEq(t, m.tab, tuiTabQuotas)
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.detailOpen[tuiTabQuotas] {
		t.Fatal("Enter should toggle quota detail drawer")
	}
	if frame := m.renderFrame(120, 30, true); !strings.Contains(frame, "Quota Details") || !strings.Contains(frame, "▸") || !strings.Contains(frame, "\x1b[38;2;") {
		t.Fatalf("quota detail / truecolor triangle selection missing:\n%s", frame)
	}

	// Jobs/Leases tab + Enter opens full-screen Job Graph View (Esc closes it).
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '5'})
	assertEq(t, m.tab, tuiTabLeases)
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.jobViewOpen {
		t.Fatal("Enter on active lease should open full-screen job graph view")
	}
	if frame := m.renderFrame(120, 30, false); !strings.Contains(frame, "L101") || !strings.Contains(frame, "Esc back") {
		t.Fatalf("full-screen job view missing:\n%s", frame)
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.jobViewOpen {
		t.Fatal("Esc should close full-screen job graph view")
	}

	// Help overlay + Esc closes it.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: '?'})
	if !m.showHelp {
		t.Fatal("? should open help")
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.showHelp {
		t.Fatal("Esc should close help")
	}

	// Live quota refresh key.
	_, _, forceQ := m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'R'})
	if !forceQ {
		t.Fatal("R should trigger force quota refresh")
	}

	// Quit key.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'q'})
	if !m.quit {
		t.Fatal("q should quit")
	}
}

func TestTuiDumpCLI(t *testing.T) {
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
	if code := run([]string{"tui", "--dump", "100x26", "--tab", "overview", "--keys", "3"}); code != 0 {
		t.Fatalf("tui --dump failed code=%d stderr=%s", code, errBuf.String())
	}
	frame := strings.TrimRight(outBuf.String(), "\n")
	lines := strings.Split(frame, "\n")
	if len(lines) != 26 {
		t.Fatalf("got %d lines, want 26:\n%s", len(lines), frame)
	}
	if !strings.Contains(frame, "AI Account Quotas") {
		t.Fatalf("expected Quotas tab after --keys 3:\n%s", frame)
	}
}

func TestTuiDevBuildBar(t *testing.T) {
	now := time.Now().Unix()

	// Release build has no dev bar.
	mRel := sampleTuiModel(now)
	mRel.devBar = ""
	relFrame := mRel.renderFrame(100, 24, false)
	relLines := strings.Split(relFrame, "\n")
	if len(relLines) != 24 {
		t.Fatalf("release frame got %d lines, want 24", len(relLines))
	}
	if strings.Contains(relLines[0], "DEV") {
		t.Fatalf("release frame should not show DEV bar on row 0: %q", relLines[0])
	}

	// Dev build shows amber DEV banner on row 0 and preserves total frame height.
	mDev := sampleTuiModel(now)
	mDev.devBar = "dev-bar - 99b28a7 - 2026-12-13 18:55 UTC"
	for _, useColor := range []bool{false, true} {
		frame := mDev.renderFrame(100, 24, useColor)
		lines := strings.Split(frame, "\n")
		if len(lines) != 24 {
			t.Fatalf("dev frame (color=%v) got %d lines, want 24", useColor, len(lines))
		}
		if vis := tuiVisibleWidth(lines[0]); vis != 100 {
			t.Fatalf("dev bar visible width = %d, want 100 (color=%v)", vis, useColor)
		}
		plain := stripANSI(lines[0])
		if !strings.Contains(plain, "DEV") || !strings.Contains(plain, "dev-bar - 99b28a7") {
			t.Fatalf("unexpected dev bar row 0 (color=%v): %q", useColor, plain)
		}
		if useColor && !strings.Contains(lines[0], "\x1b[38;2;64;43;8;48;2;246;196;83m") {
			t.Fatalf("expected amber RGB ANSI sequence in dev bar: %q", lines[0])
		}
	}

	// Narrow mobile width truncates cleanly without wrapping.
	mobile := mDev.renderFrame(36, 18, true)
	mLines := strings.Split(mobile, "\n")
	if len(mLines) != 18 {
		t.Fatalf("mobile dev frame got %d lines, want 18", len(mLines))
	}
	if vis := tuiVisibleWidth(mLines[0]); vis != 36 {
		t.Fatalf("mobile dev bar visible width = %d, want 36", vis)
	}
}

func TestDevBuildBarTextHelper(t *testing.T) {
	savedTag, savedCommit, savedDev, savedBranch, savedTime := buildTag, buildCommit, buildDev, buildBranch, buildTime
	defer func() {
		buildTag, buildCommit, buildDev, buildBranch, buildTime = savedTag, savedCommit, savedDev, savedBranch, savedTime
	}()

	// Release tag disables dev bar.
	buildTag, buildCommit, buildDev, buildBranch, buildTime = "agent-coord-abc123", "1234567890ab", "", "", ""
	if isDevBuild() || devBuildBarText() != "" {
		t.Fatalf("expected release build to suppress dev bar, got %q", devBuildBarText())
	}

	// Explicit buildDev=true enables dev bar even when buildTag is populated.
	buildDev = "true"
	buildBranch = "feat/tui"
	buildTime = "2026-12-13 18:55 UTC"
	if !isDevBuild() {
		t.Fatal("expected buildDev=true to enable dev build")
	}
	if got, want := devBuildBarText(), "feat/tui - 1234567 - 2026-12-13 18:55 UTC"; got != want {
		t.Fatalf("devBuildBarText() = %q, want %q", got, want)
	}
}

func TestTuiWideNoUnnecessaryTruncation(t *testing.T) {
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.snap.host = "MacBookPro.localdomain"
	m.snap.quotas = append(m.snap.quotas, AccountQuota{
		Name: "agy", Provider: "agy", Source: "cached",
		Windows: []QuotaWindow{
			{Group: "Claude and GPT models", Name: "weekly", Remaining: 100, ResetsAt: now + 3600},
		},
	})
	m.tab = tuiTabQuotas
	frame := m.renderFrame(150, 26, false)
	if !strings.Contains(frame, "MacBookPro.localdomain") {
		t.Fatalf("expected full hostname on 150-col terminal:\n%s", frame)
	}
	if !strings.Contains(frame, "Claude and GPT models/weekly") {
		t.Fatalf("expected full quota window label on 150-col terminal:\n%s", frame)
	}
}

func TestTuiLoadingStatesNeverShowFakeEmpty(t *testing.T) {
	m := newTuiModel(&Args{}, &ElasticConfig{})
	// Isolate unit test fixtures from the host's personal [fleet] config.toml.
	m.fleetPeers = []string{"local"}
	m.cachedFleetPeers = []string{"local"}
	m.cachedHasRemoteFleet = false
	m.fleetEnabled = false
	m.snap.now = time.Now().Unix()
	for tab := tuiTab(0); tab < tuiTabCount; tab++ {
		m.tab = tab
		frame := m.renderFrame(120, 30, false)
		for _, bad := range []string{
			"No active leases",
			"No token usage",
			"No cached quotas",
			"No quota data cached",
			"No linked sessions",
			"service offline",
		} {
			if strings.Contains(frame, bad) {
				t.Fatalf("tab %d showed fake empty/offline state %q before load completed:\n%s", tab, bad, frame)
			}
		}
		if !strings.Contains(frame, "Loading") {
			t.Fatalf("tab %d expected Loading indicator before first fetch:\n%s", tab, frame)
		}
	}
}

func TestTuiOrgCreditsAndSessionsNoUnneededTruncation(t *testing.T) {
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.snap.orgCredits = &OrgCreditReport{
		FetchedAt:    now,
		TotalUsedUSD: 8485.20,
		Accounts: []OrgCreditAccount{
			{
				Name: "copilot", Provider: "copilot", Org: "github, microsoft, MicrosoftCopilot",
				Status: "ok", Source: "live", CreditsUnit: "AIC", CreditsUsed: 848520, UsedUSD: 8485.20,
				CreditExpiresAt: now + 86400*18, Note: "overage enabled",
			},
			{
				Name: "claude", Provider: "claude", Org: "claude@hmmfn.com's Organization",
				Status: "ok", Source: "live", Note: "extra usage off",
			},
		},
	}
	m.tab = tuiTabQuotas
	qFrame := m.renderFrame(155, 34, false)
	for _, want := range []string{"848,520 AIC ($8485.20)", "claude@hmmfn.com's Organization", "github, microsoft, MicrosoftCopilot"} {
		if !strings.Contains(qFrame, want) {
			t.Fatalf("expected untruncated %q on 155-col Quotas tab:\n%s", want, qFrame)
		}
	}

	m.snap.linked.Sessions[0].Repo = "four-breasts-n-animation"
	m.tab = tuiTabSessions
	sFrame := m.renderFrame(155, 34, false)
	if !strings.Contains(sFrame, "four-breasts-n-animation") {
		t.Fatalf("expected untruncated repo name on 155-col Sessions tab:\n%s", sFrame)
	}
}

func TestTuiFooterShowsFleetAndDropsBedsideParityAndJobViewOpens(t *testing.T) {
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.fleetPeers = []string{"local", "lin-big-omarchy"}
	m.fleetEnabled = true
	m.tab = tuiTabUsage
	uFrame := m.renderFrame(140, 28, false)
	if strings.Contains(uFrame, "b bedside") {
		t.Fatalf("Usage footer should not advertise 'b bedside':\n%s", uFrame)
	}
	if !strings.Contains(uFrame, "f:fleet[on]") || !strings.Contains(uFrame, "c:chart") {
		t.Fatalf("Usage footer should show f:fleet[on] and c:chart:\n%s", uFrame)
	}

	// Tab 5 (Jobs) lists completed jobs and Enter opens full-screen Job Graph View.
	m.snap.recentJobs = []TuiJobSummary{
		{
			ID: "L51564", Unit: "agent-coord-L51564.scope", Label: "gate test",
			Agent: "acc-1212-p", Repo: "primed-studio", State: "DONE",
			StartTS: now - 374, EndTS: now, WallSec: 374,
			ResCores: 4.0, ResMemBytes: 9 * GiB,
			CoresAvg: 2.8, CoresP95: 4.0, CoresMax: 4.02,
			MemAvgBytes: 2800 * MiB, MemPeakBytes: 4300 * MiB,
			EnergyCPUWh: 3.32, EnergyTotalWh: 3.32, CostUSD: 0.0018, Currency: "USD",
		},
	}
	m.tab = tuiTabLeases
	m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !m.jobViewOpen {
		t.Fatal("Enter on active lease / job should open full-screen job graph view")
	}
	jFrame := m.renderFrame(130, 32, true)
	if !strings.Contains(stripANSI(jFrame), "L101") || !strings.Contains(stripANSI(jFrame), "Esc back") {
		t.Fatalf("unexpected full-screen job view:\n%s", stripANSI(jFrame))
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})
	if m.jobViewOpen {
		t.Fatal("Esc should close full-screen job graph view")
	}
}

func TestTuiStaleQuotaWhileLoadingShowsLoadingNotLiveBars(t *testing.T) {
	now := time.Now().Unix()
	m := sampleTuiModel(now)
	m.snap.quotaAt = now - (2*3600 + 25*60) // 2h25m old (stale > 5m TTL)
	for i := range m.snap.quotas {
		m.snap.quotas[i].FetchedAt = m.snap.quotaAt
	}
	m.refreshingQuota = true

	// Tab 1 (Overview) wide + narrow: must show loading + cache age, never bright live quota bars.
	m.tab = tuiTabOverview
	for _, sz := range [][2]int{{130, 32}, {76, 28}, {44, 26}} {
		frame := m.renderFrame(sz[0], sz[1], true)
		plain := stripANSI(frame)
		if !strings.Contains(plain, "Loading live quotas") {
			t.Fatalf("Overview %dx%d missing 'Loading live quotas' while refreshing stale cache:\n%s", sz[0], sz[1], plain)
		}
		if !strings.Contains(plain, "2h25m") {
			t.Fatalf("Overview %dx%d missing stale cache age '2h25m':\n%s", sz[0], sz[1], plain)
		}
		if strings.Contains(plain, "probing...") {
			t.Fatalf("Overview %dx%d should not mask stale age with bare 'probing...':\n%s", sz[0], sz[1], plain)
		}
		// Ensure compact quota lines themselves contain no live solid bar blocks.
		qLines := m.buildCompactQuotaLines(sz[0]/2-4, 6, makeTuiPalette(true))
		for _, ql := range qLines {
			if strings.Contains(ql, "█") {
				t.Fatalf("Overview %dx%d quota box rendered live bar block while loading stale cache: %q", sz[0], sz[1], ql)
			}
		}
	}

	// Tab 4 (Quotas) wide + narrow: must show loading banner + age and dimmed stale bars (no █).
	m.tab = tuiTabQuotas
	for _, sz := range [][2]int{{130, 30}, {70, 24}} {
		frame := m.renderFrame(sz[0], sz[1], true)
		plain := stripANSI(frame)
		if !strings.Contains(plain, "Loading live quotas") || !strings.Contains(plain, "2h25m") {
			t.Fatalf("Quotas %dx%d missing loading banner or age:\n%s", sz[0], sz[1], plain)
		}
		if strings.Contains(plain, "█") {
			t.Fatalf("Quotas %dx%d rendered bright live █ bars for stale cache while loading:\n%s", sz[0], sz[1], plain)
		}
	}

	// Stale cache when NOT actively refreshing: still clearly marked stale without live █ bars.
	m.refreshingQuota = false
	m.tab = tuiTabOverview
	staleOv := stripANSI(m.renderFrame(130, 32, true))
	if !strings.Contains(staleOv, "Stale cache (2h25m old)") {
		t.Fatalf("Overview missing stale cache warning:\n%s", staleOv)
	}
	m.tab = tuiTabQuotas
	staleQ := stripANSI(m.renderFrame(130, 30, true))
	if !strings.Contains(staleQ, "Stale quota cache (2h25m old)") || strings.Contains(staleQ, "█") {
		t.Fatalf("Quotas tab should flag stale cache and avoid live █ bars:\n%s", staleQ)
	}

	// Once live refresh finishes (5s old), live bars return and stale/loading indicators disappear.
	m.snap.quotaAt = now - 5
	for i := range m.snap.quotas {
		m.snap.quotas[i].FetchedAt = m.snap.quotaAt
	}
	m.tab = tuiTabOverview
	freshOv := stripANSI(m.renderFrame(130, 32, true))
	if strings.Contains(freshOv, "Loading live quotas") || strings.Contains(freshOv, "Stale") {
		t.Fatalf("Overview should clear stale/loading notices once fresh:\n%s", freshOv)
	}
	if !strings.Contains(freshOv, "cached 5s ago") {
		t.Fatalf("Overview should show fresh cache age 'cached 5s ago':\n%s", freshOv)
	}
	m.tab = tuiTabQuotas
	freshQ := stripANSI(m.renderFrame(130, 30, true))
	if !strings.Contains(freshQ, "█") || strings.Contains(freshQ, "Stale") {
		t.Fatalf("Quotas tab should render live █ bars once fresh:\n%s", freshQ)
	}

	// Verify human age formatting.
	assertEq(t, tuiFormatAge(45), "45s")
	assertEq(t, tuiFormatAge(12*60), "12m")
	assertEq(t, tuiFormatAge(2*3600), "2h")
	assertEq(t, tuiFormatAge(2*3600+25*60), "2h25m")
	assertEq(t, tuiFormatAge(27*3600), "1d3h")
}

func TestTuiApplyFleetSnapshotEmptyAndRemotePriced(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC).Unix()
	today := time.Unix(now, 0).Format("2006-01-02")
	localCost := 99.50
	localRep := UsageReport{
		By:     "agent",
		Rows:   []UsageRow{{Key: "claude", Total: 50000, Turns: 10, Cost: &localCost}},
		Totals: UsageRow{Key: "total", Total: 50000, Turns: 10, Cost: &localCost},
	}
	localAnal := ProviderAnalyticsSummary{
		Daily: []DailyPoint{
			{Date: today, Tokens: 50000, Cost: 99.50, HasCost: true, TopModel: "claude-opus-4-6", TopModelTokens: 50000, TopModelCost: 99.50},
		},
		Window30dTokens:  50000,
		Window30dCost:    99.50,
		Window30dHasCost: true,
	}

	// Case 1: Remote-only selection where peer is offline / has no rows.
	// Local rows and local 30d totals MUST be replaced with empty remote totals.
	emptyFleet := FleetSnapshot{
		Hosts: []FleetHostSummary{{Host: "lin-omarchy", Local: false, Online: false, Error: "offline"}},
		Usage: UsageReport{By: "agent"},
		Daily: nil,
	}
	gotRep, gotAnal := tuiApplyFleetSnapshot(localRep, localAnal, emptyFleet, now)
	assertEq(t, len(gotRep.Rows), 0)
	assertEq(t, gotRep.Totals.Total, int64(0))
	assertEq(t, gotAnal.Window30dTokens, int64(0))
	assertEq(t, gotAnal.Window30dCost, 0.0)
	assertEq(t, gotAnal.Window30dHasCost, false)
	for _, pt := range gotAnal.Daily {
		if pt.TopModel != "" || pt.Tokens != 0 {
			t.Fatalf("remote-only empty fleet leaked local point: %+v", pt)
		}
	}

	// Case 2: Local has zero/unpriced usage; remote-only peer has priced usage.
	remoteCost := 12.75
	remoteFleet := FleetSnapshot{
		Hosts: []FleetHostSummary{{Host: "lin-big-omarchy", Local: false, Online: true}},
		Usage: UsageReport{
			By:     "agent",
			Rows:   []UsageRow{{Key: "codex", Total: 25000, Turns: 5, Cost: &remoteCost}},
			Totals: UsageRow{Key: "total", Total: 25000, Turns: 5, Cost: &remoteCost},
		},
		Daily: []UsageRow{{Key: today, Total: 25000, Turns: 5, Cost: &remoteCost}},
	}
	emptyLocalAnal := ProviderAnalyticsSummary{}
	gotRep2, gotAnal2 := tuiApplyFleetSnapshot(UsageReport{}, emptyLocalAnal, remoteFleet, now)
	assertEq(t, len(gotRep2.Rows), 1)
	assertEq(t, gotAnal2.Window30dTokens, int64(25000))
	assertEq(t, gotAnal2.Window30dCost, 12.75)
	assertEq(t, gotAnal2.Window30dHasCost, true)
}

func TestTuiIndependentRefreshScheduling(t *testing.T) {
	now := int64(1797222000)
	m := sampleTuiModel(now)
	// Quotas are fresh (30s old), while provider status and org credits are missing.
	m.snap.quotaAt = now - 30
	m.snap.providerStatus = ProviderStatusReport{}
	m.snap.orgCredits = nil

	assertEq(t, m.shouldRefreshQuota(now), false)
	assertEq(t, m.shouldRefreshProviderStatus(now), true)
	assertEq(t, m.shouldRefreshOrgCredits(now, 60), true)

	// Once provider status is fetched (e.g. showing an outage), it stays fresh until its TTL.
	m.lastProvStatusRefreshAt = now
	m.snap.providerStatus = ProviderStatusReport{
		FetchedAt: now,
		Statuses:  map[string]ProviderStatus{"claude": {Provider: "claude", Indicator: "major", FetchedAt: now}},
	}
	assertEq(t, m.shouldRefreshProviderStatus(now+60), false)
	// After DefaultProviderStatusCacheTTL, ticker triggers refresh independently of quotas.
	m.snap.quotaAt = now + DefaultProviderStatusCacheTTL - 10 // quotas still fresh
	assertEq(t, m.shouldRefreshQuota(now+DefaultProviderStatusCacheTTL), false)
	assertEq(t, m.shouldRefreshProviderStatus(now+DefaultProviderStatusCacheTTL), true)

	// Org credits respects its own custom TTL (e.g. 60s) independently.
	m.lastOrgCreditsRefreshAt = now
	m.snap.orgCredits = &OrgCreditReport{
		FetchedAt: now,
		Accounts:  []OrgCreditAccount{{Name: "copilot", Provider: "copilot", Status: "ok", FetchedAt: now}},
	}
	assertEq(t, m.shouldRefreshOrgCredits(now+30, 60), false)
	assertEq(t, m.shouldRefreshOrgCredits(now+60, 60), true)

	// Guard against tight-loop retries when a source stays empty after an attempt.
	m.snap.orgCredits = nil
	m.lastOrgCreditsRefreshAt = now + 60
	assertEq(t, m.shouldRefreshOrgCredits(now+62, 60), false)
	assertEq(t, m.shouldRefreshOrgCredits(now+120, 60), true)
}
