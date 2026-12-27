package meter

import (
	"strings"
	"testing"
	"time"
)

func TestUsageDetailBreakdownByProviderAndOtherGroups(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Unix()
	today := time.Unix(now, 0).Local().Format("2006-01-02")
	row := func(kind, provider, model, repo string, in, out int64) UsageRollupRow {
		return UsageRollupRow{
			Day: today, Kind: kind, Provider: provider, Model: model, Repo: repo,
			Input: in, Output: out, Turns: 2, Cost: 0.5, HasCost: true,
		}
	}
	rollup := UsageRollup{
		Version: usageRollupVersion, GeneratedAt: now, Host: "test-host",
		Daily: []UsageRollupRow{
			row("copilot", "github-copilot", "gpt-5.5", "agent-coord", 800, 200),
			row("pi", "github-copilot", "claude-opus-5.5", "agent-coord", 400, 100),
			row("opencode", "github-copilot", "gpt-5.5", "other-repo", 250, 50),
			row("claude", "anthropic", "claude-opus-5.5", "agent-coord", 150, 50),
			row("agy", "google", "gemini-4-neon", "agent-coord", 300, 100),
		},
	}

	byHarness := QueryRollupDetail([]UsageRollup{rollup}, 7*86400, "provider", "github-copilot", "", "agent", now)
	gotHarness := map[string]int64{}
	for _, r := range byHarness.Rows {
		gotHarness[r.Key] = r.Total
	}
	if len(gotHarness) != 3 || gotHarness["copilot"] != 1000 || gotHarness["pi"] != 500 || gotHarness["opencode"] != 300 {
		t.Fatalf("provider→harness breakdown = %+v", byHarness.Rows)
	}
	if byHarness.Totals.Total != 1800 {
		t.Fatalf("provider→harness total = %d, want 1800", byHarness.Totals.Total)
	}
	byModel := QueryRollupDetail([]UsageRollup{rollup}, 7*86400, "provider", "github-copilot", "pi", "model", now)
	if len(byModel.Rows) != 1 || byModel.Rows[0].Key != "claude-opus-5.5" || byModel.Rows[0].Total != 500 {
		t.Fatalf("agent-filtered provider→model breakdown = %+v", byModel.Rows)
	}
	byProvider := QueryRollupDetail([]UsageRollup{rollup}, 7*86400, "agent", "agy", "", "provider", now)
	if len(byProvider.Rows) != 1 || byProvider.Rows[0].Key != "google" || byProvider.Rows[0].Total != 400 {
		t.Fatalf("agent→provider breakdown = %+v", byProvider.Rows)
	}

	m := newTuiModel(&Args{Tab: "usage", UsageBy: "provider"}, &ElasticConfig{})
	m.tab = tuiTabUsage
	m.groupIdx = tuiUsageGroupIndex("provider")
	m.snap.now = now
	m.localRollup = &rollup
	m.snap.loadedUsage = true
	m.snap.usage = QueryRollup([]UsageRollup{rollup}, 7*86400, "provider", "", now)
	m.detailOpen[tuiTabUsage] = true
	m.cursor[tuiTabUsage] = 0
	wide := stripANSI(m.renderFrame(130, 42, false))
	for _, want := range []string{"Usage Details", "By harness (3)", "copilot", "pi", "opencode", "By model (2)", "gpt-5.5", "claude-opus-5.5", "By repo (2)", "agent-coord", "other-repo"} {
		if !strings.Contains(wide, want) {
			t.Fatalf("provider detail missing %q:\n%s", want, wide)
		}
	}
	// Compact detail keeps one section with the top two harnesses.
	narrow := stripANSI(m.renderFrame(60, 30, false))
	if !strings.Contains(narrow, "By harness (3)") || strings.Contains(narrow, "By model") {
		t.Fatalf("narrow provider detail should show compact harness section only:\n%s", narrow)
	}
	// Selecting an agent row in an agent→provider view shows provider split.
	m.groupIdx = tuiUsageGroupIndex("agent")
	m.snap.usage = QueryRollup([]UsageRollup{rollup}, 7*86400, "agent", "", now)
	m.cursor[tuiTabUsage] = 0 // agy (400) vs claude (200), copilot... wait top provider rows by kind totals? check
	_ = m
	byAgentRows := QueryRollup([]UsageRollup{rollup}, 7*86400, "agent", "", now)
	if len(byAgentRows.Rows) < 1 {
		t.Fatal("expected agent rows")
	}
	// Find pi row explicitly and render agent detail with provider split.
	for i, r := range m.snap.usage.Rows {
		if r.Key == "pi" {
			m.cursor[tuiTabUsage] = i
		}
	}
	agentDetail := stripANSI(m.renderFrame(130, 42, false))
	if !strings.Contains(agentDetail, "By provider (1)") || !strings.Contains(agentDetail, "github-copilot") {
		t.Fatalf("agent detail missing provider breakdown:\n%s", agentDetail)
	}
}
