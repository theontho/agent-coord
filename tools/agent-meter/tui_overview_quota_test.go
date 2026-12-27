package meter

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSelectOverviewQuotaWindowPrioritizesPrimaryWeekly(t *testing.T) {
	t.Parallel()
	now := int64(1797800000)

	// 1. agy: Gemini Models weekly (98.1%) beats 5h (92.2%) and secondary Claude and GPT models (0%).
	agy := AccountQuota{
		Name: "agy", Provider: "agy", Status: "critical", FetchedAt: now,
		Windows: []QuotaWindow{
			{Group: "Gemini Models", Name: "weekly", Remaining: 98.1, Used: 1.9, WindowSec: 7 * 86400, ResetsAt: now + 6*86400},
			{Group: "Gemini Models", Name: "5h", Remaining: 92.2, Used: 7.8, WindowSec: 5 * 3600, ResetsAt: now + 8200},
			{Group: "Claude and GPT models", Name: "weekly", Remaining: 0, Used: 100, WindowSec: 7 * 86400, ResetsAt: now + 49000},
			{Group: "Claude and GPT models", Name: "5h", Remaining: 100, Used: 0, WindowSec: 5 * 3600},
		},
	}
	wAgy, ok := selectOverviewQuotaWindow(agy)
	if !ok || wAgy.Group != "Gemini Models" || wAgy.Name != "weekly" || wAgy.Remaining != 98.1 {
		t.Fatalf("agy primary = %+v, want Gemini Models weekly 98.1%%", wAgy)
	}

	// 2. claude: unscoped weekly (64%) beats 5h (35%) and secondary weekly-sonnet (0%) / weekly-opus (5%).
	claude := AccountQuota{
		Name: "claude", Provider: "claude", Status: "ok", FetchedAt: now,
		Windows: []QuotaWindow{
			{Name: "5h", Remaining: 35, Used: 65, WindowSec: 5 * 3600, ResetsAt: now + 3600},
			{Name: "weekly", Remaining: 64, Used: 36, WindowSec: 7 * 86400, ResetsAt: now + 3*86400},
			{Name: "weekly-sonnet", Remaining: 0, Used: 100, WindowSec: 7 * 86400},
			{Name: "weekly-opus", Remaining: 5, Used: 95, WindowSec: 7 * 86400},
		},
	}
	wClaude, ok := selectOverviewQuotaWindow(claude)
	if !ok || wClaude.Name != "weekly" || wClaude.Remaining != 64 {
		t.Fatalf("claude primary = %+v, want weekly 64%%", wClaude)
	}

	// 3. opencode-go: weekly (0%) beats monthly (63%) and 5h (100%).
	og := AccountQuota{
		Name: "opencode-go", Provider: "opencode-go", Status: "critical", FetchedAt: now,
		Windows: []QuotaWindow{
			{Name: "5h", Remaining: 100, Used: 0, WindowSec: 5 * 3600},
			{Name: "weekly", Remaining: 0, Used: 100, WindowSec: 7 * 86400, ResetsAt: now + 10000},
			{Name: "monthly", Remaining: 63, Used: 37, WindowSec: 30 * 86400, ResetsAt: now + 2400000},
		},
	}
	wOG, ok := selectOverviewQuotaWindow(og)
	if !ok || wOG.Name != "weekly" || wOG.Remaining != 0 {
		t.Fatalf("opencode-go primary = %+v, want weekly 0%%", wOG)
	}

	// 4. openrouter: picks whichever non-unlimited USD limit binds first.
	rem75, rem11 := 75.59, 11.81
	orCredBind := AccountQuota{
		Name: "openrouter", Provider: "openrouter", Status: "ok", FetchedAt: now,
		Windows: []QuotaWindow{
			{Name: "key limit", Remaining: 75.6, RemainingUSD: &rem75},
			{Name: "credits", Remaining: 30.2, RemainingUSD: &rem11},
		},
	}
	wOR1, ok := selectOverviewQuotaWindow(orCredBind)
	if !ok || wOR1.Name != "credits" {
		t.Fatalf("openrouter credits-bound = %+v, want credits", wOR1)
	}
	rem5, rem50 := 5.00, 50.00
	orKeyBind := AccountQuota{
		Name: "openrouter", Provider: "openrouter", Status: "ok", FetchedAt: now,
		Windows: []QuotaWindow{
			{Name: "key limit", Remaining: 5.0, RemainingUSD: &rem5},
			{Name: "credits", Remaining: 80.0, RemainingUSD: &rem50},
		},
	}
	wOR2, ok := selectOverviewQuotaWindow(orKeyBind)
	if !ok || wOR2.Name != "key limit" {
		t.Fatalf("openrouter key-bound = %+v, want key limit", wOR2)
	}

	// 5. copilot: picks premium_interactions over chat/completions.
	cop := AccountQuota{
		Name: "copilot", Provider: "copilot", Status: "unlimited", FetchedAt: now,
		Windows: []QuotaWindow{
			{Name: "chat", Unlimited: true, Remaining: 100},
			{Name: "premium_interactions", Unlimited: true, Remaining: 100},
			{Name: "completions", Unlimited: true, Remaining: 100},
		},
	}
	wCop, ok := selectOverviewQuotaWindow(cop)
	if !ok || wCop.Name != "premium_interactions" {
		t.Fatalf("copilot primary = %+v, want premium_interactions", wCop)
	}

	// 6. codex: unscoped weekly beats 5h and secondary scoped window; falls back to 5h if only 5h.
	codex := AccountQuota{
		Name: "codex", Provider: "codex", Status: "ok", FetchedAt: now,
		Windows: []QuotaWindow{
			{Name: "5h", Remaining: 80, WindowSec: 5 * 3600},
			{Name: "weekly", Remaining: 90, WindowSec: 7 * 86400},
			{Group: "Spark", Name: "weekly", Remaining: 10, WindowSec: 7 * 86400},
		},
	}
	wCodex, ok := selectOverviewQuotaWindow(codex)
	if !ok || wCodex.Name != "weekly" || wCodex.Group != "" || wCodex.Remaining != 90 {
		t.Fatalf("codex primary = %+v, want unscoped weekly 90%%", wCodex)
	}
	codex5h := AccountQuota{
		Name: "codex", Provider: "codex", Status: "ok", FetchedAt: now,
		Windows: []QuotaWindow{{Name: "5h", Remaining: 72, WindowSec: 5 * 3600}},
	}
	wCodex5h, ok := selectOverviewQuotaWindow(codex5h)
	if !ok || wCodex5h.Name != "5h" || wCodex5h.Remaining != 72 {
		t.Fatalf("codex 5h fallback = %+v, want 5h 72%%", wCodex5h)
	}
}

func TestOverviewQuotaRenderingAndWidthSafety(t *testing.T) {
	t.Parallel()
	now := int64(1797800000)
	rem75, rem11 := 75.59, 11.81
	quotas := []AccountQuota{
		{
			Name: "agy", Provider: "agy", Status: "critical", FetchedAt: now,
			Windows: []QuotaWindow{
				{Group: "Gemini Models", Name: "weekly", Remaining: 98.1, Used: 1.9, WindowSec: 7 * 86400, ResetsAt: now + 6*86400},
				{Group: "Gemini Models", Name: "5h", Remaining: 92.2, Used: 7.8, WindowSec: 5 * 3600, ResetsAt: now + 8200},
				{Group: "Claude and GPT models", Name: "weekly", Remaining: 0, Used: 100, WindowSec: 7 * 86400, ResetsAt: now + 49000},
				{Group: "Claude and GPT models", Name: "5h", Remaining: 100, Used: 0, WindowSec: 5 * 3600},
			},
		},
		{
			Name: "claude", Provider: "claude", Status: "ok", FetchedAt: now,
			Windows: []QuotaWindow{
				{Name: "5h", Remaining: 35, Used: 65, WindowSec: 5 * 3600, ResetsAt: now + 3600},
				{Name: "weekly", Remaining: 64, Used: 36, WindowSec: 7 * 86400, ResetsAt: now + 3*86400},
				{Name: "weekly-sonnet", Remaining: 0, Used: 100, WindowSec: 7 * 86400},
			},
		},
		{
			Name: "grok", Provider: "grok", Plan: "Premium", Status: "critical", FetchedAt: now,
			Windows: []QuotaWindow{{Name: "weekly", Remaining: 0, Used: 100, WindowSec: 7 * 86400, ResetsAt: now + 100000}},
			Payable: &QuotaPayable{Enabled: true, Mode: "unlimited"},
		},
		{
			Name: "copilot", Provider: "copilot", Plan: "enterprise", Status: "unlimited", FetchedAt: now,
			Windows: []QuotaWindow{
				{Name: "premium_interactions", Unlimited: true, Remaining: 100},
				{Name: "chat", Unlimited: true, Remaining: 100},
			},
		},
		{
			Name: "opencode-go", Provider: "opencode-go", Status: "critical", FetchedAt: now,
			Windows: []QuotaWindow{
				{Name: "5h", Remaining: 100, Used: 0, WindowSec: 5 * 3600},
				{Name: "weekly", Remaining: 0, Used: 100, WindowSec: 7 * 86400, ResetsAt: now + 10600},
				{Name: "monthly", Remaining: 63, Used: 37, WindowSec: 30 * 86400, ResetsAt: now + 2400000},
			},
		},
		{
			Name: "openrouter", Provider: "openrouter", Status: "ok", FetchedAt: now,
			Windows: []QuotaWindow{
				{Name: "key limit", Remaining: 75.6, RemainingUSD: &rem75},
				{Name: "credits", Remaining: 30.2, RemainingUSD: &rem11},
			},
		},
	}

	m := &tuiModel{
		snap: tuiSnapshot{
			now:          now,
			quotas:       quotas,
			quotaAt:      now,
			loadedQuotas: true,
		},
	}
	pal := makeTuiPalette(true)

	// Stale summary should report agy 98% and claude 64%, never 0% from secondary model limits.
	staleSum := m.buildStaleQuotaSummary()
	if !strings.Contains(staleSum, "agy 98%") || !strings.Contains(staleSum, "claude 64%") {
		t.Fatalf("stale summary = %q, want agy 98%% and claude 64%%", staleSum)
	}
	if strings.Contains(staleSum, "agy 0%") || strings.Contains(staleSum, "claude 0%") {
		t.Fatalf("stale summary should not report secondary 0%%: %q", staleSum)
	}

	// Wide rendering should show primary metrics and companion hints without overflowing innerW.
	wideLines := m.buildCompactQuotaLines(95, 10, pal)
	joined := stripANSI(strings.Join(wideLines, "\n"))
	for _, want := range []string{
		"98.1% Gemini wk",
		"5h 92%",
		"Claude/GPT 0%",
		"64.0% weekly",
		"5h 35%",
		"0.0% weekly",
		"PAYG",
		"premium_interactions",
		"mo 63%",
		"30.2% credits $11.81",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("wide Overview quota lines missing %q:\n%s", want, joined)
		}
	}

	// Check visible rune widths across narrow, compact, medium, and wide panels,
	// and ensure companion hints are never clipped mid-word (e.g. "· Claud").
	for _, innerW := range []int{32, 46, 70, 76, 95} {
		lines := m.buildCompactQuotaLines(innerW, 8, pal)
		for _, line := range lines {
			plain := stripANSI(line)
			if w := utf8.RuneCountInString(plain); w > innerW {
				t.Errorf("innerW=%d line overflow (%d > %d): %q", innerW, w, innerW, plain)
			}
			if strings.Contains(plain, "· Claud") && !strings.Contains(plain, "Claude/GPT") {
				t.Errorf("innerW=%d clipped companion segment mid-word: %q", innerW, plain)
			}
			if strings.Contains(plain, "· ") && !strings.Contains(plain, "Claude/GPT") &&
				!strings.Contains(plain, "5h ") && !strings.Contains(plain, "mo ") && !strings.Contains(plain, "PAYG") {
				t.Errorf("innerW=%d rendered partial companion segment: %q", innerW, plain)
			}
		}
	}
}
