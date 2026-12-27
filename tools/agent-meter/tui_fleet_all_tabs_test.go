package meter

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func buildFleetAllTabsTestModel(now int64, fleetEnabled bool) *tuiModel {
	m := sampleTuiModel(now)
	m.devBar = ""
	m.snap.host = "mac-work"
	m.fleetPeers = []string{"local", "user@lin-box-a.example.ts.net", "user@lin-box-b.example.ts.net"}
	m.cachedFleetPeers = append([]string(nil), m.fleetPeers...)
	m.cachedHasRemoteFleet = true
	m.fleetEnabled = fleetEnabled

	cClaude := 142.50
	cCodex := 48.20
	cGrok := 19.80
	cTot := cClaude + cCodex + cGrok

	localSessions := []LinkedSession{
		{
			Host: "mac-work", Kind: "claude", Session: "sess-mac-1001", Repo: "alpha-app", Branch: "feat/mac-ui",
			Model: "claude-opus-4-6", FirstTS: now - 3600, LastTS: now - 120,
			OwnUsage:      TokenUsage{Input: 100000, Output: 50000, Cost: &cCodex},
			SubagentCount: 2,
			SubagentUsage: TokenUsage{Input: 40000, Output: 20000},
			TotalUsage:    TokenUsage{Input: 140000, Output: 70000, Cost: &cClaude},
			Subagents: []LinkedSubagent{
				{Session: "sub-mac-1", Model: "claude-sonnet-4", Usage: TokenUsage{Input: 25000, Output: 12000}},
			},
			CoordJobCount: 1, CoordCoreSec: 1800,
			CoordJobs: []LinkedCoordJob{
				{ID: "L101", Host: "mac-work", Agent: "claude-1", Label: "mac-unit-test", Repo: "alpha-app", Cores: 4, Mem: 8 * GiB, RunSec: 450, EndedAt: now - 300},
			},
			LinkedPRs: []string{"alpha-app#42"},
		},
	}
	remoteSessions := []LinkedSession{
		{
			Host: "lin-box-a", Kind: "codex", Session: "sess-lina-2002", Repo: "beta-engine", Branch: "fix/lina-worker",
			Model: "gpt-5.4", FirstTS: now - 2400, LastTS: now - 45,
			OwnUsage:      TokenUsage{Input: 90000, Output: 30000, Cost: &cCodex},
			SubagentCount: 1,
			SubagentUsage: TokenUsage{Input: 10000, Output: 5000},
			TotalUsage:    TokenUsage{Input: 100000, Output: 35000, Cost: &cCodex},
			Subagents: []LinkedSubagent{
				{Session: "sub-lina-1", Model: "gpt-5.4-mini", Usage: TokenUsage{Input: 10000, Output: 5000}},
			},
			CoordJobCount: 1, CoordCoreSec: 2400,
			CoordJobs: []LinkedCoordJob{
				{ID: "L502", Host: "lin-box-a", Agent: "codex-a", Label: "lina-cargo-bench", Repo: "beta-engine", Cores: 8, Mem: 16 * GiB, RunSec: 600, EndedAt: now - 100},
			},
			LinkedPRs: []string{"beta-engine#19"},
		},
		{
			Host: "lin-box-b", Kind: "grok", Session: "sess-linb-3003", Repo: "gamma-ml", Branch: "exp/linb-gpu",
			Model: "grok-4", FirstTS: now - 1800, LastTS: now - 90,
			OwnUsage:   TokenUsage{Input: 50000, Output: 18000, Cost: &cGrok},
			TotalUsage: TokenUsage{Input: 50000, Output: 18000, Cost: &cGrok},
		},
	}

	localRecentJobs := []TuiJobSummary{
		{
			ID: "L201", Host: "mac-work", Unit: "ac-L201.scope", Label: "mac-build",
			Agent: "claude-1", Repo: "alpha-app", State: "DONE",
			StartTS: now - 800, EndTS: now - 500, WallSec: 300,
			ResCores: 4, ResMemBytes: 8 * GiB, CoresAvg: 3.1, CoresMax: 4.0, MemPeakBytes: 4 * GiB,
			EnergyTotalWh: 1.5, WattsAvg: 18,
		},
	}
	fleetRecentJobs := []TuiJobSummary{
		{
			ID: "L502", Host: "lin-box-a", Unit: "ac-L502.scope", Label: "lina-cargo-bench",
			Agent: "codex-a", Repo: "beta-engine", State: "DONE",
			StartTS: now - 700, EndTS: now - 100, WallSec: 600,
			ResCores: 8, ResMemBytes: 16 * GiB, CoresAvg: 6.4, CoresMax: 8.0, MemPeakBytes: 11 * GiB,
			EnergyTotalWh: 4.2, WattsAvg: 25,
		},
		{
			ID: "L603", Host: "lin-box-b", Unit: "ac-L603.scope", Label: "linb-train-step",
			Agent: "grok-b", Repo: "gamma-ml", State: "OOM",
			StartTS: now - 600, EndTS: now - 250, WallSec: 350,
			ResCores: 6, ResMemBytes: 24 * GiB, CoresAvg: 5.0, CoresMax: 6.0, MemPeakBytes: 24 * GiB,
		},
		localRecentJobs[0],
	}

	localQuotas := []AccountQuota{
		{
			Name: "claude", Provider: "claude", Account: "dev@example.com", Plan: "max_20x",
			Host: "mac-work", Status: "ok", Source: "oauth-api", FetchedAt: now - 30,
			Windows: []QuotaWindow{{Name: "weekly", Used: 25, Remaining: 75, ResetsAt: now + 86400}},
		},
	}
	fleetQuotas := []AccountQuota{
		localQuotas[0],
		{
			Name: "codex", Provider: "codex", Account: "codex@example.com", Plan: "pro",
			Host: "lin-box-a", Status: "ok", Source: "oauth-api@lin-box-a", FetchedAt: now - 20,
			Windows: []QuotaWindow{{Name: "weekly", Used: 40, Remaining: 60, ResetsAt: now + 172800}},
		},
		{
			Name: "copilot", Provider: "copilot", Account: "gh@example.com", Plan: "enterprise",
			Host: "lin-box-b", Status: "ok", Source: "live@lin-box-b", FetchedAt: now - 15,
			Windows: []QuotaWindow{{Name: "premium", Unlimited: true}},
		},
	}

	localCredits := &OrgCreditReport{
		FetchedAt:    now - 30,
		TotalUsedUSD: 120.50,
		TotalRemUSD:  379.50,
		Accounts: []OrgCreditAccount{
			{
				Name: "acme-claude", Provider: "claude", Org: "AcmeOrg", Host: "mac-work",
				Status: "ok", Source: "oauth-api", FetchedAt: now - 30,
				GrantUSD: 500, UsedUSD: 120.50, RemainingUSD: 379.50,
			},
		},
	}
	fleetCredits := &OrgCreditReport{
		FetchedAt:    now - 15,
		TotalUsedUSD: 370.50,
		TotalRemUSD:  629.50,
		Accounts: []OrgCreditAccount{
			localCredits.Accounts[0],
			{
				Name: "acme-copilot", Provider: "copilot", Org: "AcmeCopilot", Host: "lin-box-a",
				Status: "ok", Source: "live", FetchedAt: now - 15,
				CreditsUnit: "AIC", CreditsUsed: 25000, UsedUSD: 250.00, RemainingUSD: 250.00,
			},
		},
	}

	fleetLive := []FleetLiveSession{
		{
			Host: "mac-work",
			LiveAgentSession: LiveAgentSession{
				Kind: "claude", Session: "sess-mac-1001", State: "working", Repo: "alpha-app",
				Model: "claude-opus-4-6", Title: "local work", LastTS: now - 5,
				Usage: TokenUsage{Input: 10000, Output: 5000, Cost: &cCodex},
			},
		},
		{
			Host: "lin-box-a",
			LiveAgentSession: LiveAgentSession{
				Kind: "codex", Session: "sess-lina-2002", State: "active", Repo: "beta-engine",
				Model: "gpt-5.4", Title: "remote work", LastTS: now - 20,
				Usage: TokenUsage{Input: 8000, Output: 3000, Cost: &cGrok},
			},
		},
	}

	fleetSnap := &FleetSnapshot{
		FetchedAt: now,
		SinceSec:  7 * 86400,
		By:        "agent",
		Hosts: []FleetHostSummary{
			{Host: "mac-work", Local: true, Online: true, ActiveSessions: 1, WorkingSessions: 1, TotalTokens: 124600000, CapacityCores: 12, FreeCores: 7},
			{Host: "lin-box-a", Local: false, Online: true, ActiveSessions: 1, WorkingSessions: 0, TotalTokens: 40300000, CapacityCores: 24, FreeCores: 16},
			{Host: "lin-box-b", Local: false, Online: true, ActiveSessions: 0, WorkingSessions: 0, TotalTokens: 12000000, CapacityCores: 16, FreeCores: 10},
		},
		Live:       fleetLive,
		Quotas:     fleetQuotas,
		OrgCredits: fleetCredits,
		Linked: LinkedUsageReport{
			SinceSec: 7 * 86400,
			Sessions: append(append([]LinkedSession(nil), remoteSessions...), localSessions...),
		},
		Leases: []map[string]any{
			{"id": "L101", "host": "mac-work", "agent": "claude-1", "cores": 4.0, "mem": float64(8 * GiB), "mem_used": float64(3 * GiB), "project": "alpha-app", "label": "mac-unit-test", "granted": float64(now - 90)},
			{"id": "L401", "host": "lin-box-a", "agent": "codex-a", "cores": 8.0, "mem": float64(16 * GiB), "mem_used": float64(10 * GiB), "project": "beta-engine", "label": "lina-rust-check", "granted": float64(now - 45)},
		},
		Queue: []map[string]any{
			{"id": "L402", "host": "lin-box-b", "agent": "grok-b", "cores": 6.0, "mem": float64(12 * GiB), "project": "gamma-ml", "label": "linb-eval-queue", "reason": "waiting for gpu"},
		},
		Locks: []map[string]any{
			{"name": "gpu", "host": "mac-work", "agent": "claude-1", "reason": "local bench"},
			{"name": "nas", "host": "lin-box-b", "agent": "grok-b", "reason": "dataset sync"},
		},
		RecentJobs: fleetRecentJobs,
	}

	m.localLinked = LinkedUsageReport{SinceSec: 7 * 86400, Sessions: localSessions}
	m.localLoadedLinked = true
	m.localLinkedSince = "7d"
	m.localRecentJobs = localRecentJobs
	m.localLoadedJobs = true
	m.localJobsSince = "7d"
	m.localQuotas = localQuotas
	m.localLoadedQuotas = true
	m.localOrgCredits = localCredits
	m.localLoadedOrgCredits = true
	m.localLoadedLive = true

	m.snap.status = map[string]any{
		"capacity":  map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
		"free":      map[string]any{"cores": 7.0, "mem": float64(42 * GiB)},
		"available": float64(44 * GiB),
		"load":      []any{2.1, 2.5, 2.3},
		"leases": []any{
			map[string]any{"id": "L101", "agent": "claude-1", "cores": 4.0, "mem": float64(8 * GiB), "mem_used": float64(3 * GiB), "project": "alpha-app", "label": "mac-unit-test", "granted": float64(now - 90)},
		},
		"queue": []any{
			map[string]any{"id": "L102", "agent": "claude-2", "cores": 4.0, "mem": float64(8 * GiB), "project": "alpha-app", "label": "mac-lint-queue"},
		},
		"locks": map[string]any{
			"gpu": map[string]any{"agent": "claude-1", "reason": "local bench"},
		},
	}

	if fleetEnabled {
		m.snap.fleet = fleetSnap
		m.snap.loadedFleet = true
		m.snap.usage = UsageReport{
			By: "agent",
			Rows: []UsageRow{
				{Key: "claude", Input: 100000, Output: 500000, CacheRead: 120000000, CacheWrite: 4000000, Total: 124600000, Turns: 420, Cost: &cClaude, Hosts: []string{"lin-box-a", "lin-box-b", "mac-work"}},
				{Key: "codex", Input: 80000, Output: 220000, CacheRead: 40000000, Total: 40300000, Turns: 140, Cost: &cCodex, Hosts: []string{"lin-box-a", "mac-work"}},
				{Key: "grok", Input: 50000, Output: 18000, CacheRead: 11932000, Total: 12000000, Turns: 32, Cost: &cGrok, Hosts: []string{"lin-box-b"}},
			},
			Totals: UsageRow{Key: "total", Input: 230000, Output: 738000, CacheRead: 171932000, CacheWrite: 4000000, Total: 176900000, Turns: 592, Cost: &cTot, Hosts: []string{"lin-box-a", "lin-box-b", "mac-work"}},
			Live:   []LiveAgentSession{fleetLive[0].LiveAgentSession, fleetLive[1].LiveAgentSession},
		}
		m.snap.linked = fleetSnap.Linked
		m.snap.linkedFleet = true
		m.snap.recentJobs = fleetRecentJobs
		m.snap.jobsFleet = true
		m.snap.quotas = fleetQuotas
		m.snap.orgCredits = fleetCredits
	} else {
		m.snap.fleet = fleetSnap
		m.snap.loadedFleet = true
		m.snap.usage = UsageReport{
			By: "agent",
			Rows: []UsageRow{
				{Key: "claude", Input: 100000, Output: 500000, CacheRead: 120000000, CacheWrite: 4000000, Total: 124600000, Turns: 420, Cost: &cClaude},
			},
			Totals: UsageRow{Key: "total", Input: 100000, Output: 500000, CacheRead: 120000000, CacheWrite: 4000000, Total: 124600000, Turns: 420, Cost: &cClaude},
			Live:   []LiveAgentSession{fleetLive[0].LiveAgentSession},
		}
		m.snap.linked = m.localLinked
		m.snap.linkedFleet = false
		m.snap.recentJobs = localRecentJobs
		m.snap.jobsFleet = false
		m.snap.quotas = localQuotas
		m.snap.orgCredits = localCredits
	}
	return m
}

func assertTuiBoxBordersAligned(t *testing.T, label, frame string, width, height int) {
	t.Helper()
	lines := strings.Split(frame, "\n")
	if len(lines) != height {
		t.Fatalf("%s: expected %d lines, got %d:\n%s", label, height, len(lines), frame)
	}
	for idx, ln := range lines {
		vis := tuiVisibleWidth(ln)
		if vis != width {
			t.Fatalf("%s line %d: visible width %d != %d: %q", label, idx, vis, width, ln)
		}
		if strings.HasPrefix(ln, "╭") && !strings.HasSuffix(ln, "╮") {
			t.Fatalf("%s line %d: misaligned top border: %q", label, idx, ln)
		}
		if strings.HasPrefix(ln, "│") && !strings.HasSuffix(ln, "│") {
			t.Fatalf("%s line %d: misaligned side border: %q", label, idx, ln)
		}
		if strings.HasPrefix(ln, "╰") && !strings.HasSuffix(ln, "╯") {
			t.Fatalf("%s line %d: misaligned bottom border: %q", label, idx, ln)
		}
	}
}

func TestFleetAllTabsVisualIndicatorAndHostColumns(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	sizes := [][2]int{{150, 42}, {110, 32}, {44, 24}}

	for _, fleetOn := range []bool{false, true} {
		modeName := "local"
		if fleetOn {
			modeName = "fleet"
		}
		for _, sz := range sizes {
			w, h := sz[0], sz[1]
			for tab := tuiTab(0); tab < tuiTabCount; tab++ {
				m := buildFleetAllTabsTestModel(now, fleetOn)
				m.tab = tab
				frame := stripANSI(m.renderFrame(w, h, false))
				tag := fmt.Sprintf("%s tab=%d (%dx%d)", modeName, tab, w, h)
				assertTuiBoxBordersAligned(t, tag, frame, w, h)

				// Also verify ANSI color frame has identical visible border alignment.
				colorFrame := stripANSI(m.renderFrame(w, h, true))
				assertTuiBoxBordersAligned(t, tag+" color", colorFrame, w, h)

				lines := strings.Split(frame, "\n")
				header := lines[0]
				footer := lines[len(lines)-1]

				// 1. Global Header Fleet vs Local badge.
				if fleetOn {
					if w >= 96 {
						if !strings.Contains(header, "[FLEET · 3 hosts]") {
							t.Fatalf("%s: wide fleet header missing [FLEET · 3 hosts]: %q", tag, header)
						}
						if strings.Contains(header, "@mac-work") {
							t.Fatalf("%s: wide fleet header should replace @host with fleet badge: %q", tag, header)
						}
					} else {
						if !strings.Contains(header, "FLEET(3)") {
							t.Fatalf("%s: narrow fleet header missing FLEET(3): %q", tag, header)
						}
					}
				} else {
					if strings.Contains(header, "FLEET") {
						t.Fatalf("%s: local header must not show FLEET badge: %q", tag, header)
					}
					if w >= 100 && !strings.Contains(header, "agent-top@mac-work") {
						t.Fatalf("%s: local wide header missing agent-top@mac-work: %q", tag, header)
					}
				}

				// 2. Footer shows f:fleet[on]/f:fleet[off] consistently across ALL 5 tabs.
				if w >= 110 {
					wantFooter := "f:fleet[off]"
					if fleetOn {
						wantFooter = "f:fleet[on]"
					}
					if !strings.Contains(footer, wantFooter) {
						t.Fatalf("%s: footer missing %q: %q", tag, wantFooter, footer)
					}
				}

				// 3. Per-tab Fleet titles + HOST columns.
				if !fleetOn {
					if strings.Contains(frame, "(fleet)") || strings.Contains(frame, "· fleet") {
						t.Fatalf("%s: local mode should not tag box titles with fleet:\n%s", tag, frame)
					}
					continue
				}

				switch tab {
				case tuiTabOverview:
					if w >= 110 {
						for _, want := range []string{"Fleet Hosts & Coordinator", "AI Account Quotas (fleet)", "Token Usage (7d · fleet)", "Active Leases & Live Sessions (fleet)", "HOST", "lin-box-a"} {
							if !strings.Contains(frame, want) {
								t.Fatalf("%s: missing %q:\n%s", tag, want, frame)
							}
						}
					} else {
						if !strings.Contains(frame, "Fleet Hosts") || !strings.Contains(frame, "Quotas (fleet)") {
							t.Fatalf("%s: narrow overview missing fleet titles:\n%s", tag, frame)
						}
					}
				case tuiTabUsage:
					if !strings.Contains(frame, "Usage by AGENT (7d · fleet)") {
						t.Fatalf("%s: missing fleet usage title:\n%s", tag, frame)
					}
					if w >= 76 {
						if !strings.Contains(frame, "HOSTS") || !strings.Contains(frame, "all (3)") || !strings.Contains(frame, "lin-box-b") {
							t.Fatalf("%s: missing HOSTS column / values:\n%s", tag, frame)
						}
					} else {
						if !strings.Contains(frame, "HOST") || !strings.Contains(frame, "all (3)") {
							t.Fatalf("%s: narrow usage missing HOST column:\n%s", tag, frame)
						}
					}
				case tuiTabQuotas:
					if !strings.Contains(frame, "AI Account Quotas (fleet)") || !strings.Contains(frame, "HOST") {
						t.Fatalf("%s: missing fleet quotas title / HOST column:\n%s", tag, frame)
					}
					if w >= 110 {
						// Explicit HOST column shows lin-box-a, while SOURCE strips @lin-box-a.
						if !strings.Contains(frame, "lin-box-a") || strings.Contains(frame, "oauth-api@lin-box-a") {
							t.Fatalf("%s: expected lin-box-a in HOST column and clean SOURCE without @host:\n%s", tag, frame)
						}
						if !strings.Contains(frame, "Org & Extra Credits (fleet)") || !strings.Contains(frame, "AcmeCopilot") {
							t.Fatalf("%s: missing fleet Org & Extra Credits:\n%s", tag, frame)
						}
					}
				case tuiTabSessions:
					if !strings.Contains(frame, "HOST") {
						t.Fatalf("%s: Sessions tab missing HOST column in fleet mode:\n%s", tag, frame)
					}
					if w >= 110 {
						for _, want := range []string{"Linked Sessions, Subagents, Jobs & PRs (7d · fleet)", "mac-work", "lin-box-a", "lin-box-b", "beta-engine", "gamma-ml"} {
							if !strings.Contains(frame, want) {
								t.Fatalf("%s: Sessions tab missing %q:\n%s", tag, want, frame)
							}
						}
					}
				case tuiTabLeases:
					if !strings.Contains(frame, "Fleet Capacity") || !strings.Contains(frame, "HOST") {
						t.Fatalf("%s: Jobs tab missing Fleet Capacity / HOST column:\n%s", tag, frame)
					}
					if w >= 110 {
						for _, want := range []string{"Active Leases & Recent Jobs (fleet)", "Named Locks (fleet)", "L401", "L402", "L502", "L603", "lin-box-a", "lin-box-b", "nas"} {
							if !strings.Contains(frame, want) {
								t.Fatalf("%s: Jobs tab missing %q:\n%s", tag, want, frame)
							}
						}
					}
				}
			}
		}
	}
}

func TestFleetUsageGroupByHostAndDrillDown(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")

	m := buildFleetAllTabsTestModel(now, true)
	m.tab = tuiTabUsage
	m.localRollup = &UsageRollup{
		Version: usageRollupVersion, GeneratedAt: now, Host: "mac-work",
		Daily: []UsageRollupRow{
			{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "alpha-app", Input: 1000, Output: 2000, Turns: 5, Cost: 12.0, HasCost: true},
		},
	}
	m.peerRollups = map[string]UsageRollup{
		"lin-box-a": {
			Version: usageRollupVersion, GeneratedAt: now, Host: "lin-box-a",
			Daily: []UsageRollupRow{
				{Day: today, Kind: "codex", Model: "gpt-5.4", Repo: "beta-engine", Input: 5000, Output: 4000, Turns: 11, Cost: 25.0, HasCost: true},
			},
		},
	}

	// Cycle 'v' in Fleet mode: agent -> provider -> model -> repo -> day -> host -> pr.
	seen := []string{m.usageBy()}
	for i := 0; i < 6; i++ {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'v'})
		seen = append(seen, m.usageBy())
	}
	wantFleetOrder := "agent,provider,model,repo,day,host,pr"
	if got := strings.Join(seen, ","); got != wantFleetOrder {
		t.Fatalf("fleet 'v' group order = %q, want %q", got, wantFleetOrder)
	}

	// Navigate to 'host' view and recompute from rollups.
	m.groupIdx = tuiUsageGroupIndex("host")
	m.notice = ""
	if !m.recomputeUsageFromRollups(now) {
		t.Fatal("expected recomputeUsageFromRollups to succeed for by=host")
	}
	if len(m.snap.usage.Rows) != 2 {
		t.Fatalf("expected 2 host rows, got %d: %+v", len(m.snap.usage.Rows), m.snap.usage.Rows)
	}
	if m.snap.usage.Rows[0].Key != "lin-box-a" || m.snap.usage.Rows[1].Key != "mac-work" {
		t.Fatalf("unexpected host rows order: %+v", m.snap.usage.Rows)
	}
	hostFrame := stripANSI(m.renderFrame(120, 30, false))
	if !strings.Contains(hostFrame, "Usage by HOST (7d · fleet)") || !strings.Contains(hostFrame, "Enter:drill-host") {
		t.Fatalf("expected HOST usage view and drill-host hint:\n%s", hostFrame)
	}

	// Press Enter on lin-box-a -> drills into lin-box-a agents!
	req, _, _ := m.handleKey(tuiKeyEvent{kind: keyEnter})
	if !req || !m.drillFromHost || m.hostFilter != "lin-box-a" || m.usageBy() != "agent" {
		t.Fatalf("expected drill into lin-box-a: req=%v drill=%v hostFilter=%q by=%q", req, m.drillFromHost, m.hostFilter, m.usageBy())
	}
	if !m.recomputeUsageFromRollups(now) {
		t.Fatal("expected recomputeUsageFromRollups to filter by hostFilter")
	}
	if len(m.snap.usage.Rows) != 1 || m.snap.usage.Rows[0].Key != "codex" {
		t.Fatalf("expected only codex from lin-box-a after drill-down, got %+v", m.snap.usage.Rows)
	}
	drilledFrame := stripANSI(m.renderFrame(120, 30, false))
	if !strings.Contains(drilledFrame, "@lin-box-a") {
		t.Fatalf("expected @lin-box-a badge in drilled usage title:\n%s", drilledFrame)
	}

	// Press Esc -> returns to by=host and clears hostFilter.
	req, _, _ = m.handleKey(tuiKeyEvent{kind: keyEsc})
	if !req || m.drillFromHost || m.hostFilter != "" || m.usageBy() != "host" {
		t.Fatalf("expected Esc to return to host breakdown: req=%v drill=%v hostFilter=%q by=%q", req, m.drillFromHost, m.hostFilter, m.usageBy())
	}

	// Toggle 'f' OFF while on 'host' -> resets to 'agent' and skips 'host' when cycling 'v'.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
	if m.fleetEnabled || m.usageBy() != "agent" {
		t.Fatalf("expected fleet OFF to reset by=host to agent: fleet=%v by=%q", m.fleetEnabled, m.usageBy())
	}
	localSeen := []string{m.usageBy()}
	for i := 0; i < 5; i++ {
		m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'v'})
		localSeen = append(localSeen, m.usageBy())
	}
	if got := strings.Join(localSeen, ","); got != "agent,provider,model,repo,day,pr" {
		t.Fatalf("local 'v' cycle should skip host, got %q", got)
	}
}

func TestFleetCollectRemoteScriptAndMergeAllTabs(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, ".config"))
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	setConst(t, &StateFile, filepath.Join(tmp, "state", "state.json"))

	savedSSH := fleetSSHRunFn
	savedHost := fleetHostnameFn
	savedLocal := fleetLocalCollectFn
	t.Cleanup(func() {
		fleetSSHRunFn = savedSSH
		fleetHostnameFn = savedHost
		fleetLocalCollectFn = savedLocal
		resetFleetHostnameCache()
		resetFleetConfigHostsCache()
		resetFleetPeerQuotaMemCache()
	})

	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }
	resetFleetHostnameCache()

	script := buildFleetRemoteScript(7*86400, "agent", "", false)
	for _, want := range []string{
		`agent-coord credits --cached --json`,
		`agent-coord usage --sessions --since '7d' --limit 60 --json`,
		`agent-coord jobs --since '7d' --top 40 --json`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("buildFleetRemoteScript missing %q:\n%s", want, script)
		}
	}

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")
	cLocal := 20.0
	cPeerA := 35.0
	cLegacy := 10.0

	fleetLocalCollectFn = func(_ context.Context, _ *ElasticConfig, _ FleetOptions, n int64) fleetHostResult {
		rl := UsageRollup{
			Version: usageRollupVersion, GeneratedAt: n, Host: "mac-work",
			Daily: []UsageRollupRow{
				{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "alpha-app", Input: 2000, Output: 1000, Turns: 4, Cost: cLocal, HasCost: true},
			},
		}
		rep := QueryRollup([]UsageRollup{rl}, 7*86400, "agent", "", n)
		return fleetHostResult{
			summary: FleetHostSummary{Host: "mac-work", Local: true, Online: true, FetchedAt: n, LeasesCount: 1},
			usage:   &rep,
			rollup:  &rl,
			quotas: []AccountQuota{
				{Name: "claude", Provider: "claude", Account: "dev@example.com", Plan: "max", Host: "mac-work", Status: "ok", Source: "oauth-api", FetchedAt: n - 60,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 80, ResetsAt: n + 86400}}},
			},
			orgCredits: []OrgCreditAccount{
				{Name: "shared-org", Provider: "copilot", Org: "AcmeOrg", Host: "mac-work", Status: "ok", Source: "cached", FetchedAt: n - 300, UsedUSD: 100, RemainingUSD: 400},
			},
			linked: LinkedUsageReport{
				SinceSec: 7 * 86400,
				Sessions: []LinkedSession{
					{Host: "mac-work", Kind: "claude", Session: "sess-local-1", Repo: "alpha-app", LastTS: n - 120, TotalUsage: TokenUsage{Input: 2000, Output: 1000}},
				},
			},
			leases: []map[string]any{
				{"id": "L1", "host": "mac-work", "agent": "claude-1", "cores": 2.0, "mem": float64(4 * GiB), "label": "local-test"},
			},
			recentJobs: []TuiJobSummary{
				{ID: "L10", Host: "mac-work", Agent: "claude-1", Label: "local-done", State: "DONE", EndTS: n - 200},
			},
		}
	}

	var sshCalls atomic.Int32
	fleetSSHRunFn = func(_ context.Context, host string, _ ...string) ([]byte, error) {
		sshCalls.Add(1)
		switch host {
		case "user@lin-box-a.example.ts.net":
			payload := map[string]any{
				"status": map[string]any{
					"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
					"free":     map[string]any{"cores": 12.0, "mem": float64(48 * GiB)},
					"leases":   []any{map[string]any{"id": "L2", "agent": "codex-a", "cores": 4.0, "mem": float64(8 * GiB), "label": "remote-build"}},
					"queue":    []any{map[string]any{"id": "L3", "agent": "codex-b", "cores": 4.0, "mem": float64(8 * GiB), "label": "remote-wait"}},
					"locks":    map[string]any{"gpu": map[string]any{"agent": "codex-a", "reason": "bench"}},
				},
				"rollup": UsageRollup{
					Version: usageRollupVersion, GeneratedAt: now, Host: "lin-box-a",
					Daily: []UsageRollupRow{
						{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "alpha-app", Input: 3000, Output: 2000, Turns: 6, Cost: cPeerA, HasCost: true},
						{Day: today, Kind: "codex", Model: "gpt-5.4", Repo: "beta-engine", Input: 4000, Output: 1000, Turns: 8, Cost: cPeerA, HasCost: true},
					},
				},
				"usage": UsageReport{
					By: "agent",
					Live: []LiveAgentSession{
						{Kind: "codex", Session: "sess-peer-2", State: "working", Repo: "beta-engine", LastTS: now - 10},
					},
				},
				"quotas": QuotaReport{
					Accounts: []AccountQuota{
						{Name: "codex", Provider: "codex", Account: "codex@example.com", Plan: "pro", Status: "ok", Source: "oauth-api", FetchedAt: now - 10,
							Windows: []QuotaWindow{{Name: "weekly", Remaining: 65, ResetsAt: now + 86400}}},
					},
				},
				"credits": OrgCreditReport{
					FetchedAt: now - 5,
					Accounts: []OrgCreditAccount{
						// Fresher live reading for the same (copilot, shared-org, AcmeOrg) should win over local cached!
						{Name: "shared-org", Provider: "copilot", Org: "AcmeOrg", Status: "ok", Source: "live", FetchedAt: now - 5, UsedUSD: 150, RemainingUSD: 350},
						{Name: "peer-only", Provider: "openai", Org: "PeerAI", Status: "ok", Source: "billing-api", FetchedAt: now - 10, UsedUSD: 42, RemainingUSD: 58},
					},
				},
				"linked": LinkedUsageReport{
					SinceSec: 7 * 86400,
					Sessions: []LinkedSession{
						{
							Kind: "codex", Session: "sess-peer-2", Repo: "beta-engine", LastTS: now - 30,
							TotalUsage: TokenUsage{Input: 4000, Output: 1000},
							CoordJobs:  []LinkedCoordJob{{ID: "L20", Agent: "codex-a", Label: "peer-job", Cores: 4, Mem: 8 * GiB, RunSec: 120, EndedAt: now - 40}},
						},
					},
				},
				"jobs": map[string]any{
					"since_seconds": 7 * 86400,
					"jobs": []map[string]any{
						{"id": "L20", "as": "codex-a", "lb": "peer-job", "repo": "beta-engine", "c": 4.0, "m": float64(8 * GiB), "r": 120.0, "t": float64(now - 40)},
					},
				},
			}
			return json.Marshal(payload)
		case "lin-legacy":
			// Older peer returns ONLY legacy fields (no credits/linked/jobs/rollup) — must never break fleet collection!
			payload := map[string]any{
				"status": map[string]any{"capacity": map[string]any{"cores": 8.0, "mem": float64(32 * GiB)}, "free": map[string]any{"cores": 8.0, "mem": float64(32 * GiB)}},
				"usage": UsageReport{
					By: "agent",
					Rows: []UsageRow{
						{Key: "grok", Input: 500, Output: 500, Total: 1000, Turns: 2, Cost: &cLegacy},
					},
					Totals: UsageRow{Key: "total", Input: 500, Output: 500, Total: 1000, Turns: 2, Cost: &cLegacy},
				},
				"daily":  []UsageRow{},
				"repos":  []UsageRow{},
				"quotas": []AccountQuota{},
			}
			return json.Marshal(payload)
		default:
			return nil, fmt.Errorf("unexpected host %q", host)
		}
	}

	cache := NewFleetCache(30 * time.Second)
	snap := cache.Get(context.Background(), &ElasticConfig{}, FleetOptions{
		Hosts:    []string{"local", "user@lin-box-a.example.ts.net", "lin-legacy"},
		SinceSec: 7 * 86400,
		By:       "agent",
		Now:      now,
	})

	if len(snap.Hosts) != 3 {
		t.Fatalf("expected 3 hosts, got %d", len(snap.Hosts))
	}
	for _, h := range snap.Hosts {
		if !h.Online {
			t.Fatalf("expected host %s online, err=%q", h.Host, h.Error)
		}
	}

	// Verify UsageRow.Hosts tracks contributing short hosts accurately.
	byKey := map[string]UsageRow{}
	for _, r := range snap.Usage.Rows {
		byKey[r.Key] = r
	}
	if got := strings.Join(byKey["claude"].Hosts, ","); got != "lin-box-a,mac-work" {
		t.Fatalf("claude contributing hosts = %q, want lin-box-a,mac-work", got)
	}
	if got := strings.Join(byKey["codex"].Hosts, ","); got != "lin-box-a" {
		t.Fatalf("codex contributing hosts = %q, want lin-box-a", got)
	}
	if got := strings.Join(byKey["grok"].Hosts, ","); got != "lin-legacy" {
		t.Fatalf("grok contributing hosts = %q, want lin-legacy", got)
	}

	// Verify Quotas preserve Host on both local and remote winners.
	qByProv := map[string]AccountQuota{}
	for _, q := range snap.Quotas {
		qByProv[q.Provider] = q
	}
	if qByProv["claude"].Host != "mac-work" || qByProv["codex"].Host != "lin-box-a" {
		t.Fatalf("unexpected quota hosts: claude=%q codex=%q", qByProv["claude"].Host, qByProv["codex"].Host)
	}

	// Verify OrgCredits deduplicates (copilot, shared-org, AcmeOrg) preferring live fresher peer, and keeps peer-only.
	if snap.OrgCredits == nil || len(snap.OrgCredits.Accounts) != 2 {
		t.Fatalf("expected 2 merged org credit accounts, got %+v", snap.OrgCredits)
	}
	for _, oc := range snap.OrgCredits.Accounts {
		if oc.Name == "shared-org" {
			if oc.Host != "lin-box-a" || oc.Source != "live" || oc.UsedUSD != 150 {
				t.Fatalf("expected live fresher lin-box-a to win shared-org, got %+v", oc)
			}
		}
		if oc.Name == "peer-only" && oc.Host != "lin-box-a" {
			t.Fatalf("expected peer-only host=lin-box-a, got %+v", oc)
		}
	}

	// Verify Linked sessions merged & sorted newest-first with Host tagged on sessions & coord jobs.
	if len(snap.Linked.Sessions) != 2 {
		t.Fatalf("expected 2 merged linked sessions, got %d", len(snap.Linked.Sessions))
	}
	if snap.Linked.Sessions[0].Session != "sess-peer-2" || snap.Linked.Sessions[0].Host != "lin-box-a" {
		t.Fatalf("expected newest session from lin-box-a first, got %+v", snap.Linked.Sessions[0])
	}
	if len(snap.Linked.Sessions[0].CoordJobs) != 1 || snap.Linked.Sessions[0].CoordJobs[0].Host != "lin-box-a" {
		t.Fatalf("expected CoordJob host=lin-box-a, got %+v", snap.Linked.Sessions[0].CoordJobs)
	}
	if snap.Linked.Sessions[1].Session != "sess-local-1" || snap.Linked.Sessions[1].Host != "mac-work" {
		t.Fatalf("expected local session second, got %+v", snap.Linked.Sessions[1])
	}

	// Verify Leases, Queue, Locks, and RecentJobs merged with Host tags.
	if len(snap.Leases) != 2 || len(snap.Queue) != 1 || len(snap.Locks) != 1 || len(snap.RecentJobs) != 2 {
		t.Fatalf("unexpected fleet job counts: leases=%d queue=%d locks=%d recent=%d",
			len(snap.Leases), len(snap.Queue), len(snap.Locks), len(snap.RecentJobs))
	}
	if snap.RecentJobs[0].ID != "L20" || snap.RecentJobs[0].Host != "lin-box-a" {
		t.Fatalf("expected newest recent job from lin-box-a first, got %+v", snap.RecentJobs[0])
	}

	// Verify FleetCache caches the full snapshot (zero extra SSH calls on cache hit).
	prevCalls := sshCalls.Load()
	snap2 := cache.Get(context.Background(), &ElasticConfig{}, FleetOptions{
		Hosts:    []string{"local", "user@lin-box-a.example.ts.net", "lin-legacy"},
		SinceSec: 7 * 86400,
		By:       "agent",
		Now:      now,
	})
	if sshCalls.Load() != prevCalls {
		t.Fatalf("expected FleetCache hit with 0 SSH calls, got %d new calls", sshCalls.Load()-prevCalls)
	}
	if len(snap2.Linked.Sessions) != 2 || len(snap2.RecentJobs) != 2 {
		t.Fatalf("cached snapshot lost fleet sessions/jobs: sessions=%d jobs=%d", len(snap2.Linked.Sessions), len(snap2.RecentJobs))
	}
}

func TestFleetSessionAndJobDeepDiveHostCorrelationAndRemoteFallback(t *testing.T) {
	savedHost := fleetHostnameFn
	savedHist := jobViewHistoryQueryFn
	savedRemote := remoteBedsideHistoryQueryFn
	clearRemoteBedsideCache()
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		jobViewHistoryQueryFn = savedHist
		remoteBedsideHistoryQueryFn = savedRemote
		clearRemoteBedsideCache()
		resetFleetHostnameCache()
	})
	fleetHostnameFn = func() (string, error) { return "mac-work.local", nil }
	resetFleetHostnameCache()

	bedsideCalled := false
	jobViewHistoryQueryFn = func(_ context.Context, _ string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, error) {
		bedsideCalled = true
		return nil, fmt.Errorf("should not query local bedside for remote host")
	}
	var remoteTargets []string
	remoteBedsideHistoryQueryFn = func(_ context.Context, sshTarget string, _, _ int64, _ uint32, _ []string) (*BedsideHistory, BedsideInfo, error) {
		remoteTargets = append(remoteTargets, sshTarget)
		return nil, BedsideInfo{}, fmt.Errorf("ssh %s: bedside: command not found", sshTarget)
	}

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	m := buildFleetAllTabsTestModel(now, true)

	// 1. Same-host correlation in FindSessionsForJob:
	// Add a colliding local session with the SAME repo & overlapping time as remote job L502 on lin-box-a.
	m.snap.linked.Sessions = append(m.snap.linked.Sessions, LinkedSession{
		Host: "mac-work", Kind: "codex", Session: "sess-local-collision", Repo: "beta-engine",
		FirstTS: now - 900, LastTS: now - 50,
		TotalUsage: TokenUsage{Input: 1000, Output: 500},
	})
	remoteJob := m.snap.recentJobs[0] // L502 on lin-box-a
	matched := FindSessionsForJob(remoteJob, m.snap.linked.Sessions)
	if len(matched) != 1 || matched[0].Session.Host != "lin-box-a" || matched[0].Session.Session != "sess-lina-2002" {
		t.Fatalf("FindSessionsForJob must correlate only matching host, got %+v", matched)
	}

	// 2. JobSummaryFromLinkedCoordJob enforces same-host match even if job ID collides across hosts.
	recent := []TuiJobSummary{
		{ID: "L999", Host: "mac-work", Label: "wrong-host-job", WallSec: 10},
		{ID: "L999", Host: "lin-box-a", Label: "right-host-job", WallSec: 99},
	}
	picked := JobSummaryFromLinkedCoordJob(LinkedCoordJob{ID: "L999", Host: "lin-box-a", Label: "fallback"}, recent)
	if picked.Host != "lin-box-a" || picked.Label != "right-host-job" {
		t.Fatalf("JobSummaryFromLinkedCoordJob matched wrong host: %+v", picked)
	}

	// 3. Remote job FetchJobTimeSeries skips local bedside and queries remote bedside via SSH.
	jSeries := FetchJobTimeSeries(context.Background(), remoteJob, 100, 12, 64*GiB)
	if bedsideCalled {
		t.Fatal("FetchJobTimeSeries must not query local bedside for a remote host job")
	}
	if !jSeries.Loaded || !strings.Contains(jSeries.Err, "bedside: command not found") || !strings.Contains(jSeries.Err, "lin-box-a") {
		t.Fatalf("expected honest remote bedside error in TuiJobSeries, got %+v", jSeries)
	}

	// 4. Remote session BuildSessionTimeSeries skips local bedside and queries remote bedside via SSH.
	remoteSess := m.snap.linked.Sessions[0] // sess-lina-2002 on lin-box-a
	sSeries := BuildSessionTimeSeries(context.Background(), nil, remoteSess, 100, 12, 64*GiB)
	if bedsideCalled {
		t.Fatal("BuildSessionTimeSeries must not query local bedside for a remote host session")
	}
	if !sSeries.Loaded || !strings.Contains(sSeries.HostErr, "bedside: command not found") || !strings.Contains(sSeries.HostErr, "lin-box-a") {
		t.Fatalf("expected honest remote bedside HostErr in TuiSessionSeries, got %+v", sSeries)
	}
	if len(remoteTargets) != 2 || remoteTargets[0] != "lin-box-a" || remoteTargets[1] != "lin-box-a" {
		t.Fatalf("expected 2 remote bedside queries targeting lin-box-a, got %+v", remoteTargets)
	}

	// 5. Full-screen Session View renders remote Host in header AND breadcrumb.
	m.tab = tuiTabSessions
	m.openSessionViewFromTab(remoteSess)
	m.sessionViewSeries = &sSeries
	m.sessionViewNeedsFetch = false
	sFrame := stripANSI(m.renderFrame(130, 34, false))
	assertTuiBoxBordersAligned(t, "remote session view", sFrame, 130, 34)
	if !strings.Contains(sFrame, "lin-box-a · sessions · codex") {
		t.Fatalf("remote session view header missing host:\n%s", sFrame)
	}
	if !strings.Contains(sFrame, "@lin-box-a") {
		t.Fatalf("remote session view breadcrumb missing @lin-box-a:\n%s", sFrame)
	}

	// 6. Full-screen Job View renders remote Host in header AND breadcrumb and shows graceful fallback.
	m.tab = tuiTabLeases
	m.openJobViewFromTab(remoteJob)
	m.jobViewSeries = &jSeries
	m.jobViewNeedsFetch = false
	jFrame := stripANSI(m.renderFrame(130, 34, false))
	assertTuiBoxBordersAligned(t, "remote job view", jFrame, 130, 34)
	if !strings.Contains(jFrame, "lin-box-a · jobs ·") {
		t.Fatalf("remote job view header missing host:\n%s", jFrame)
	}
	if !strings.Contains(jFrame, "@lin-box-a") {
		t.Fatalf("remote job view breadcrumb missing @lin-box-a:\n%s", jFrame)
	}
	if !strings.Contains(jFrame, "sess-lina-2002") || strings.Contains(jFrame, "sess-local-collision") {
		t.Fatalf("remote job view should associate only same-host session:\n%s", jFrame)
	}
}

func TestFleetAllTabsPrivacyRedactionLevel1And2(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	sensitiveHosts := []string{"mac-work", "lin-box-a", "lin-box-b"}
	sensitiveOther := []string{"AcmeOrg", "AcmeCopilot", "beta-engine", "gamma-ml", "dev@example.com", "codex@example.com"}

	for _, level := range []int{1, 2} {
		m := buildFleetAllTabsTestModel(now, true)
		m.privacy = level
		for tab := tuiTab(0); tab < tuiTabCount; tab++ {
			m.tab = tab
			m.detailOpen[tab] = true
			frame := stripANSI(m.renderFrame(150, 42, false))
			tag := fmt.Sprintf("fleet privacy=%d tab=%d", level, tab)
			assertTuiBoxBordersAligned(t, tag, frame, 150, 42)
			for _, leak := range append(append([]string(nil), sensitiveHosts...), sensitiveOther...) {
				if strings.Contains(frame, leak) {
					t.Fatalf("%s leaked %q:\n%s", tag, leak, frame)
				}
			}
			// Narrow layout must also never leak hostnames or shift borders.
			narrow := stripANSI(m.renderFrame(44, 24, false))
			assertTuiBoxBordersAligned(t, tag+" 44x24", narrow, 44, 24)
			for _, leak := range sensitiveHosts {
				if strings.Contains(narrow, leak) {
					t.Fatalf("%s 44x24 leaked %q:\n%s", tag, leak, narrow)
				}
			}
		}

		// Usage by HOST + pressing Enter to drill into lin-box-a (sets footer notice with raw hostname)
		// must redact hostnames in table, title, AND footer notice!
		m.tab = tuiTabUsage
		m.groupIdx = tuiUsageGroupIndex("host")
		m.snap.usage.By = "host"
		m.snap.usage.Rows = []UsageRow{
			{Key: "lin-box-a", Total: 40300000, Turns: 140, Hosts: []string{"lin-box-a"}},
			{Key: "mac-work", Total: 124600000, Turns: 420, Hosts: []string{"mac-work"}},
		}
		m.cursor[tuiTabUsage] = 0
		m.bumpSnapGen()
		uHostFrame := stripANSI(m.renderFrame(140, 34, false))
		assertTuiBoxBordersAligned(t, fmt.Sprintf("usage host privacy=%d", level), uHostFrame, 140, 34)
		for _, leak := range sensitiveHosts {
			if strings.Contains(uHostFrame, leak) {
				t.Fatalf("usage by host privacy=%d leaked %q:\n%s", level, leak, uHostFrame)
			}
		}
		// Drill into lin-box-a via Enter so m.notice = "lin-box-a usage (Esc: back)" is rendered in footer.
		m.handleKey(tuiKeyEvent{kind: keyEnter})
		if m.hostFilter != "lin-box-a" || !strings.Contains(m.notice, "lin-box-a") {
			t.Fatalf("expected Enter to set hostFilter & notice with lin-box-a, got hostFilter=%q notice=%q", m.hostFilter, m.notice)
		}
		uDrilledFrame := stripANSI(m.renderFrame(140, 34, false))
		assertTuiBoxBordersAligned(t, fmt.Sprintf("usage drilled privacy=%d", level), uDrilledFrame, 140, 34)
		for _, leak := range sensitiveHosts {
			if strings.Contains(uDrilledFrame, leak) {
				t.Fatalf("usage drilled privacy=%d leaked %q (title or footer notice):\n%s", level, leak, uDrilledFrame)
			}
		}

		// Full-screen remote Session View + remote Job View must redact hostnames in headers, breadcrumbs, and fallback errors!
		remoteSess := m.snap.linked.Sessions[0]
		sSeries := &TuiSessionSeries{
			SessionID: remoteSess.Session, Host: "lin-box-a", Loaded: true,
			StartTS: remoteSess.FirstTS, EndTS: remoteSess.LastTS,
			HostErr: "remote host (lin-box-a) — host telemetry is local-only",
		}
		m.openSessionViewFromTab(remoteSess)
		m.sessionViewSeries = sSeries
		m.sessionViewNeedsFetch = false
		sFrame := stripANSI(m.renderFrame(130, 34, false))
		assertTuiBoxBordersAligned(t, fmt.Sprintf("session view privacy=%d", level), sFrame, 130, 34)
		for _, leak := range sensitiveHosts {
			if strings.Contains(sFrame, leak) {
				t.Fatalf("remote session view privacy=%d leaked %q:\n%s", level, leak, sFrame)
			}
		}

		remoteJob := m.snap.recentJobs[0]
		jSeries := &TuiJobSeries{
			JobID: remoteJob.ID, Host: "lin-box-a", Loaded: true,
			StartTS: remoteJob.StartTS, EndTS: remoteJob.EndTS,
			Err: "remote host (lin-box-a) — live bedside telemetry is local-only",
		}
		m.openJobViewFromTab(remoteJob)
		m.jobViewSeries = jSeries
		m.jobViewNeedsFetch = false
		jFrame := stripANSI(m.renderFrame(130, 34, false))
		assertTuiBoxBordersAligned(t, fmt.Sprintf("job view privacy=%d", level), jFrame, 130, 34)
		for _, leak := range sensitiveHosts {
			if strings.Contains(jFrame, leak) {
				t.Fatalf("remote job view privacy=%d leaked %q:\n%s", level, leak, jFrame)
			}
		}
	}
}

func TestFleetToggleRestoresStrictlyLocalData(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	m := buildFleetAllTabsTestModel(now, true)

	// Start in Fleet mode: remote sessions, jobs, leases, locks, quotas, and credits are visible.
	m.tab = tuiTabSessions
	sFleet := stripANSI(m.renderFrame(140, 34, false))
	if !strings.Contains(sFleet, "beta-engine") || !strings.Contains(sFleet, "lin-box-a") {
		t.Fatalf("expected remote session in Fleet mode:\n%s", sFleet)
	}

	// Press 'f' -> Local mode: strictly local across ALL tabs!
	req, _, _ := m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
	if !req || m.fleetEnabled {
		t.Fatalf("expected 'f' to turn fleet OFF and trigger requery: req=%v fleet=%v", req, m.fleetEnabled)
	}

	m.tab = tuiTabSessions
	sLocal := stripANSI(m.renderFrame(140, 34, false))
	if strings.Contains(sLocal, "beta-engine") || strings.Contains(sLocal, "lin-box-a") || strings.Contains(sLocal, "HOST") {
		t.Fatalf("Local Sessions tab leaked fleet data:\n%s", sLocal)
	}
	if !strings.Contains(sLocal, "alpha-app") {
		t.Fatalf("Local Sessions tab missing local session:\n%s", sLocal)
	}

	m.tab = tuiTabLeases
	jLocal := stripANSI(m.renderFrame(140, 34, false))
	if strings.Contains(jLocal, "L401") || strings.Contains(jLocal, "L502") || strings.Contains(jLocal, "lin-box-a") || strings.Contains(jLocal, "nas") {
		t.Fatalf("Local Jobs tab leaked fleet leases/jobs/locks:\n%s", jLocal)
	}
	if !strings.Contains(jLocal, "L101") || !strings.Contains(jLocal, "L201") {
		t.Fatalf("Local Jobs tab missing local lease/job:\n%s", jLocal)
	}

	m.tab = tuiTabQuotas
	qLocal := stripANSI(m.renderFrame(140, 34, false))
	if strings.Contains(qLocal, "AcmeCopilot") || strings.Contains(qLocal, "lin-box-a") {
		t.Fatalf("Local Quotas tab leaked fleet credits/quotas:\n%s", qLocal)
	}

	// Press 'f' again -> Fleet mode restored instantaneously from cached fleet snapshot!
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
	if !m.fleetEnabled {
		t.Fatal("expected 'f' to turn fleet back ON")
	}
	m.tab = tuiTabSessions
	sFleetAgain := stripANSI(m.renderFrame(140, 34, false))
	if !strings.Contains(sFleetAgain, "beta-engine") || !strings.Contains(sFleetAgain, "lin-box-a") {
		t.Fatalf("toggling fleet back ON did not restore fleet sessions:\n%s", sFleetAgain)
	}
}

func TestFleetReviewRegressions(t *testing.T) {
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")

	// 1. Stale unfiltered applyUsageMsg (hostFilter == "") must NOT overwrite a host-drilled view.
	m := buildFleetAllTabsTestModel(now, true)
	m.tab = tuiTabUsage
	m.groupIdx = 0 // agent
	m.hostFilter = "lin-box-a"
	m.drillFromHost = true
	m.localRollup = &UsageRollup{
		Version: usageRollupVersion, GeneratedAt: now, Host: "mac-work",
		Daily: []UsageRollupRow{{Day: today, Kind: "claude", Model: "claude-opus-4-6", Repo: "alpha-app", Input: 1000, Output: 500, Turns: 2}},
	}
	m.peerRollups = map[string]UsageRollup{
		"lin-box-a": {
			Version: usageRollupVersion, GeneratedAt: now, Host: "lin-box-a",
			Daily: []UsageRollupRow{{Day: today, Kind: "codex", Model: "gpt-5.4", Repo: "beta-engine", Input: 4000, Output: 1000, Turns: 5}},
		},
		"lin-box-b": {
			Version: usageRollupVersion, GeneratedAt: now, Host: "lin-box-b",
			Daily: []UsageRollupRow{{Day: today, Kind: "grok", Model: "grok-4", Repo: "gamma-ml", Input: 500, Output: 200, Turns: 1}},
		},
	}
	staleMsg := tuiUsageMsg{
		seq:        1,
		by:         "agent",
		agent:      "",
		hostFilter: "",
		sinceLbl:   m.sinceLabel(),
		fleet:      true,
		rep: UsageReport{
			By: "agent",
			Rows: []UsageRow{
				{Key: "claude", Total: 999999},
				{Key: "codex", Total: 5000},
			},
		},
		now: now,
	}
	var lastScan int64
	m.applyUsageMsg(staleMsg, 1, &lastScan)
	if len(m.snap.usage.Rows) != 1 || m.snap.usage.Rows[0].Key != "codex" {
		t.Fatalf("stale unfiltered applyUsageMsg overwrote host-drilled view: got %+v", m.snap.usage.Rows)
	}

	// 2. Toggling 'f' ON after changing agent filter while local re-filters from allLinked.
	m2 := buildFleetAllTabsTestModel(now, true)
	m2.snap.fleet.allLinked = m2.snap.fleet.Linked // contains claude, codex, grok sessions
	// Simulate previously filtered Linked containing only codex.
	m2.snap.fleet.Linked = MergeFleetLinkedReports([]LinkedUsageReport{m2.snap.fleet.allLinked}, 7*86400, "codex")
	m2.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'}) // OFF -> local
	m2.setFilterAgent("grok")
	m2.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'}) // ON -> fleet should re-filter from allLinked
	if len(m2.snap.linked.Sessions) != 1 || m2.snap.linked.Sessions[0].Kind != "grok" || m2.snap.linked.Sessions[0].Host != "lin-box-b" {
		t.Fatalf("expected fleet ON to re-filter from allLinked for grok, got %+v", m2.snap.linked.Sessions)
	}

	// 3. newTuiModel with --by host and no remote peers falls back to agent.
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, ".config"))
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	resetFleetConfigHostsCache()
	t.Cleanup(resetFleetConfigHostsCache)
	localM := newTuiModel(&Args{UsageBy: "host"}, &ElasticConfig{})
	if localM.usageBy() != "agent" {
		t.Fatalf("expected --by host without remote fleet to fall back to agent, got %q", localM.usageBy())
	}

	// 4. Copilot Thread 1: MergeFleetLinkedReports derives filtered PR membership & totals from sessions
	// rather than comparing pr-coord worktree names in LinkedPR.Agents against agent kinds.
	c10 := 10.0
	c20 := 20.0
	prRep := LinkedUsageReport{
		SinceSec: 7 * 86400,
		Sessions: []LinkedSession{
			{Host: "lin-box-a", Kind: "claude", Session: "s-c1", Repo: "demo", LastTS: now - 10, TotalUsage: TokenUsage{Input: 1000, Cost: &c10}, LinkedPRs: []string{"demo#7"}},
			{Host: "lin-box-a", Kind: "codex", Session: "s-x1", Repo: "demo", LastTS: now - 20, TotalUsage: TokenUsage{Input: 2000, Cost: &c20}, LinkedPRs: []string{"demo#7", "demo#8"}},
		},
		PRs: []LinkedPR{
			{Key: "demo#7", Project: "demo", Number: 7, Title: "Shared PR", Stage: "ready", Agents: []string{"worktree-slot-1"}, SessionCount: 2, Usage: TokenUsage{Input: 3000}},
			{Key: "demo#8", Project: "demo", Number: 8, Title: "Codex Only PR", Stage: "open", Agents: nil, SessionCount: 1, Usage: TokenUsage{Input: 2000}},
		},
	}
	claudePRs := MergeFleetLinkedReports([]LinkedUsageReport{prRep}, 7*86400, "claude")
	if len(claudePRs.PRs) != 1 || claudePRs.PRs[0].Key != "demo#7" || claudePRs.PRs[0].SessionCount != 1 || claudePRs.PRs[0].Usage.Total() != 1000 {
		t.Fatalf("expected only claude's contribution to demo#7 (and demo#8 excluded), got %+v", claudePRs.PRs)
	}

	// 5. Copilot Thread 2: untruncated allLinked preserves sessions beyond 150 cutoff before AgentFilter.
	many := make([]LinkedSession, 0, 170)
	for i := 0; i < 160; i++ {
		many = append(many, LinkedSession{Host: "lin-box-a", Kind: "claude", Session: fmt.Sprintf("c-%03d", i), LastTS: now - int64(i)})
	}
	for i := 0; i < 5; i++ {
		many = append(many, LinkedSession{Host: "lin-box-b", Kind: "grok", Session: fmt.Sprintf("g-%02d", i), LastTS: now - 500 - int64(i)})
	}
	untruncated := mergeFleetLinkedReports([]LinkedUsageReport{{SinceSec: 7 * 86400, Sessions: many}}, 7*86400, "", 0)
	if len(untruncated.Sessions) != 165 {
		t.Fatalf("expected untruncated allLinked to keep 165 sessions, got %d", len(untruncated.Sessions))
	}
	grokFiltered := mergeFleetLinkedReports([]LinkedUsageReport{untruncated}, 7*86400, "grok", maxFleetLinkedSessions)
	if len(grokFiltered.Sessions) != 5 {
		t.Fatalf("expected all 5 grok sessions after filtering untruncated allLinked, got %d", len(grokFiltered.Sessions))
	}

	// 6. Copilot Thread 3: resliceFleetSnapshotFromRollups narrows linked sessions/jobs and clears on widening.
	baseSnap := FleetSnapshot{
		FetchedAt: now,
		SinceSec:  7 * 86400,
		Hosts:     []FleetHostSummary{{Host: "lin-box-a", Online: true}},
		allLinked: LinkedUsageReport{
			SinceSec: 7 * 86400,
			Sessions: []LinkedSession{
				{Host: "lin-box-a", Kind: "claude", Session: "recent-12h", LastTS: now - 12*3600},
				{Host: "lin-box-a", Kind: "claude", Session: "old-4d", LastTS: now - 4*86400},
			},
		},
		RecentJobs: []TuiJobSummary{
			{ID: "J-12h", Host: "lin-box-a", EndTS: now - 12*3600},
			{ID: "J-4d", Host: "lin-box-a", EndTS: now - 4*86400},
		},
	}
	narrowed := resliceFleetSnapshotFromRollups(baseSnap, map[string]UsageRollup{}, FleetOptions{SinceSec: 86400, By: "agent"}, now)
	if len(narrowed.Linked.Sessions) != 1 || narrowed.Linked.Sessions[0].Session != "recent-12h" {
		t.Fatalf("narrowed 24h reslice retained out-of-window session: %+v", narrowed.Linked.Sessions)
	}
	if len(narrowed.RecentJobs) != 1 || narrowed.RecentJobs[0].ID != "J-12h" {
		t.Fatalf("narrowed 24h reslice retained out-of-window job: %+v", narrowed.RecentJobs)
	}
	widened := resliceFleetSnapshotFromRollups(baseSnap, map[string]UsageRollup{}, FleetOptions{SinceSec: 30 * 86400, By: "agent"}, now)
	if len(widened.Linked.Sessions) != 0 || len(widened.RecentJobs) != 0 || widened.Linked.SinceSec != 7*86400 {
		t.Fatalf("widened 30d reslice should not claim 7d linked/jobs cover 30d: linked=%+v jobs=%+v", widened.Linked, widened.RecentJobs)
	}

	// 7. Copilot Thread 4: stale Fleet applyUsageMsg arriving after user toggled to Local mode
	// must NOT install remote sessions, jobs, quotas, or org credits into Local view.
	mStaleMode := buildFleetAllTabsTestModel(now, false)
	mStaleMode.localQuotas = []AccountQuota{{Name: "local-only", Provider: "claude", Host: "mac-work"}}
	mStaleMode.snap.quotas = append([]AccountQuota(nil), mStaleMode.localQuotas...)
	mStaleMode.localOrgCredits = nil
	mStaleMode.snap.orgCredits = nil
	fleetLateMsg := tuiUsageMsg{
		seq:        2,
		by:         "agent",
		sinceLbl:   "7d",
		fleet:      true,
		linked:     mStaleMode.localLinked,
		recentJobs: mStaleMode.localRecentJobs,
		fleetSnap:  buildFleetAllTabsTestModel(now, true).snap.fleet,
		now:        now,
	}
	mStaleMode.applyUsageMsg(fleetLateMsg, 2, &lastScan)
	if len(mStaleMode.snap.linked.Sessions) != 1 || mStaleMode.snap.linked.Sessions[0].Host != "mac-work" {
		t.Fatalf("late fleet refresh installed remote sessions into Local mode: %+v", mStaleMode.snap.linked.Sessions)
	}
	if len(mStaleMode.snap.quotas) != 1 || mStaleMode.snap.quotas[0].Name != "local-only" || mStaleMode.snap.orgCredits != nil {
		t.Fatalf("late fleet refresh installed remote quotas/credits into Local mode: q=%+v oc=%+v", mStaleMode.snap.quotas, mStaleMode.snap.orgCredits)
	}

	// 8. Copilot Thread 5: remote-only fleet excludes local org credits when includeLocal=false.
	remoteCredits := &OrgCreditReport{
		FetchedAt: now,
		Accounts: []OrgCreditAccount{
			{Name: "peer-org", Provider: "copilot", Org: "PeerCo", Host: "lin-box-a", Status: "ok", UsedUSD: 50},
		},
	}
	localOnlyCredits := &OrgCreditReport{
		FetchedAt: now,
		Accounts: []OrgCreditAccount{
			{Name: "local-org", Provider: "claude", Org: "LocalCo", Host: "mac-work", Status: "ok", UsedUSD: 99},
		},
	}
	mergedRemoteOnly := tuiMergeFleetAndLocalOrgCredits(remoteCredits, localOnlyCredits, "mac-work", false)
	if mergedRemoteOnly == nil || len(mergedRemoteOnly.Accounts) != 1 || mergedRemoteOnly.Accounts[0].Name != "peer-org" || mergedRemoteOnly.TotalUsedUSD != 50 {
		t.Fatalf("remote-only fleet included unselected local org credits: %+v", mergedRemoteOnly)
	}

	// 9. Copilot Thread 6: toggling Fleet OFF unconditionally clears fleet-only quotas & org credits
	// even when local quotas are empty and local orgCredits is nil.
	mClear := buildFleetAllTabsTestModel(now, true)
	mClear.localQuotas = nil
	mClear.localOrgCredits = nil
	mClear.handleKey(tuiKeyEvent{kind: keyChar, ch: 'f'})
	if len(mClear.snap.quotas) != 0 || mClear.snap.orgCredits != nil {
		t.Fatalf("toggling Fleet OFF left remote-only quotas/credits when local was empty: q=%+v oc=%+v", mClear.snap.quotas, mClear.snap.orgCredits)
	}
}
