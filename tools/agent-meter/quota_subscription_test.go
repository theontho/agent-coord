package meter

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClaudeSubscriptionProfileMarksCanceledFree(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "test-claude-token")
	now := int64(1797511428)

	setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, name string, _ ...string) (string, error) {
		if name == "claude" {
			return `{"loggedIn":true,"email":"claude@hmmfn.com","subscriptionType":"max","planTier":"max_20x"}`, nil
		}
		return "", errors.New("unexpected command: " + name)
	})
	setConst(t, &quotaClaudeProfileAPI, func(token string) ([]byte, error) {
		return []byte(`{
			"account":{"has_claude_max":false,"has_claude_pro":false},
			"organization":{"organization_type":"claude_free","subscription_status":"canceled","rate_limit_tier":"default_claude_ai"}
		}`), nil
	})
	apiCalled := false
	setConst(t, &quotaClaudeAPI, func(string) ([]byte, error) {
		apiCalled = true
		return []byte(`{"five_hour":{"utilization":10}}`), nil
	})
	q := fetchClaudeQuota("claude", nil, now)
	if apiCalled {
		t.Fatal("canceled/free Claude account must not call the usage endpoint")
	}
	assertEq(t, q.Plan, "free")
	assertEq(t, q.SubscriptionStatus, "canceled")
	assertEq(t, q.Status, "info")
	assertEq(t, q.Error, "")
	assertEq(t, len(q.Windows), 0)
	if !strings.Contains(q.Note, "canceled") || !strings.Contains(q.Note, "free tier") {
		t.Fatalf("unexpected note: %q", q.Note)
	}
	if !q.IsCanceled() || !q.IsFree() {
		t.Fatalf("helpers: canceled=%v free=%v, want both true", q.IsCanceled(), q.IsFree())
	}

	// A rejected/expired OAuth grant must not keep showing the stale cached plan.
	setConst(t, &quotaClaudeProfileAPI, func(string) ([]byte, error) { return nil, errors.New("HTTP 401") })
	apiCalled = false
	qExpired := fetchClaudeQuota("claude", nil, now)
	if apiCalled {
		t.Fatal("expired/rejected Claude login must not call the usage endpoint")
	}
	assertEq(t, qExpired.Plan, "")
	assertEq(t, qExpired.SubscriptionStatus, "expired")
	assertEq(t, qExpired.Error, "")
	if !qExpired.IsCanceled() || !strings.Contains(qExpired.Note, "claude auth login") {
		t.Fatalf("expired profile: canceled=%v note=%q", qExpired.IsCanceled(), qExpired.Note)
	}

	// An active paid subscription keeps the auth-status plan and fetches live windows.
	setConst(t, &quotaClaudeProfileAPI, func(string) ([]byte, error) {
		return []byte(`{
			"account":{"has_claude_max":true,"has_claude_pro":false},
			"organization":{"organization_type":"claude_max","subscription_status":"active"}
		}`), nil
	})
	setConst(t, &quotaClaudeAPI, func(string) ([]byte, error) {
		apiCalled = true
		return []byte(`{"five_hour":{"utilization":20,"resets_at":"2026-12-15T00:00:00Z"}}`), nil
	})
	q2 := fetchClaudeQuota("claude", nil, now)
	if !apiCalled || len(q2.Windows) != 1 || q2.Plan != "max_20x" || q2.SubscriptionStatus != "active" || q2.IsCanceled() || q2.IsFree() {
		t.Fatalf("active subscription: api=%v q=%+v", apiCalled, q2)
	}
}

func TestQuotaDollarLeftDisplayedForOpenRouter(t *testing.T) {
	t.Parallel()
	now := int64(1797511428)
	m := sampleTuiModel(now)
	m.tab = tuiTabQuotas
	m.fleetEnabled = false
	m.fleetPeers = []string{"local"}
	m.cachedFleetPeers = []string{"local"}
	m.cachedHasRemoteFleet = false
	m.snap.loadedQuotas = true
	m.snap.quotaAt = now
	remKey, limKey, usedKey := 92.39, 100.0, 7.61
	remCred, limCred, usedCred := 16.93, 24.54, 7.61
	m.snap.quotas = []AccountQuota{{
		Name: "openrouter", Provider: "openrouter", Status: "ok", Source: "live", FetchedAt: now,
		Windows: []QuotaWindow{
			{Name: "key limit", Remaining: 92.4, Used: 7.6, RemainingUSD: &remKey, LimitUSD: &limKey, UsedUSD: &usedKey,
				Detail: "$92.39 remaining of $100.00 key limit"},
			{Name: "credits", Remaining: 69.0, Used: 31.0, RemainingUSD: &remCred, LimitUSD: &limCred, UsedUSD: &usedCred,
				Detail: "$16.93 remaining of $24.54 credits"},
		},
		Payable: &QuotaPayable{Enabled: true, Mode: "credits", Currency: "USD", UsedUSD: 7.61, LimitUSD: &limCred, ReserveUSD: &remCred,
			Summary: "$7.61 used / $24.54 credits ($16.93 left) · key limit $7.61/$100.00"},
	}}
	wide := stripANSI(m.renderFrame(150, 30, false))
	for _, want := range []string{"LEFT", "$92.39", "$16.93", "key limit", "credits"} {
		if !strings.Contains(wide, want) {
			t.Fatalf("quota table missing %q:\n%s", want, wide)
		}
	}
	m.detailOpen[tuiTabQuotas] = true
	m.cursor[tuiTabQuotas] = 1 // credits row
	detail := stripANSI(m.renderFrame(150, 34, false))
	for _, want := range []string{"Usage", "credits", "$16.93 remaining of $24.54 credits", "$16.93 left"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("quota detail missing %q:\n%s", want, detail)
		}
	}
}

func TestTuiHidesFreeAndCanceledQuotasAndHToggles(t *testing.T) {
	t.Parallel()
	now := int64(1797511428)
	m := sampleTuiModel(now)
	m.tab = tuiTabQuotas
	m.snap.loadedQuotas = true
	m.quotaFilter = QuotaConfig{HideFree: true, HideCanceled: true, HideProviders: []string{"copilot"}}
	m.snap.quotas = []AccountQuota{
		{Name: "claude", Provider: "claude", Plan: "free", SubscriptionStatus: "canceled", Status: "info", Note: "Claude subscription canceled; account is on the free tier"},
		{Name: "codex", Provider: "codex", Plan: "free", Status: "ok", Windows: []QuotaWindow{{Name: "5h", Remaining: 90, ResetsAt: now + 3600}}},
		{Name: "copilot", Provider: "copilot", Plan: "enterprise", Status: "unlimited", Windows: []QuotaWindow{{Name: "chat", Unlimited: true}}},
		{Name: "grok", Provider: "grok", Plan: "Premium", Status: "ok", Windows: []QuotaWindow{{Name: "weekly", Remaining: 50, ResetsAt: now + 86400}}},
	}
	frame := stripANSI(m.renderFrame(120, 32, false))
	if strings.Contains(frame, "Claude subscription canceled") || strings.Contains(frame, "codex") || strings.Contains(frame, "copilot") {
		t.Fatalf("hidden quotas should not appear:\n%s", frame)
	}
	if !strings.Contains(frame, "grok") || !strings.Contains(frame, "H:hidden") {
		t.Fatalf("visible grok row or hidden hint missing:\n%s", frame)
	}
	// H shows hidden accounts and the footer offers hiding again.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'H'})
	frame = stripANSI(m.renderFrame(120, 32, false))
	if !strings.Contains(frame, "Claude subscription canceled") || !strings.Contains(frame, "codex") || !strings.Contains(frame, "copilot") || !strings.Contains(frame, "H:all") {
		t.Fatalf("H should reveal hidden quotas:\n%s", frame)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'H'})
	frame = stripANSI(m.renderFrame(120, 32, false))
	if strings.Contains(frame, "Claude subscription canceled") {
		t.Fatalf("second H should hide quotas again:\n%s", frame)
	}
}

func TestQuotaHideFiltersConfigAndFilter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(`
[quota]
hide_free = true
hide_canceled = true
hide_unavailable = true
hide_providers = ["codex", "claude-work"]

[quota.accounts.claude-work]
provider = "claude"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(path)
	if len(cfg.Errors) > 0 {
		t.Fatalf("unexpected config errors: %v", cfg.Errors)
	}
	if !cfg.Quota.HideFree || !cfg.Quota.HideCanceled || !cfg.Quota.HideUnavailable || len(cfg.Quota.HideProviders) != 2 {
		t.Fatalf("unexpected hide config: %+v", cfg.Quota)
	}
	accounts := []AccountQuota{
		{Name: "claude", Provider: "claude", Plan: "free", SubscriptionStatus: "canceled", Status: "info"},
		{Name: "codex", Provider: "codex", Plan: "free", Status: "ok", Windows: []QuotaWindow{{Name: "5h", Remaining: 90}}},
		{Name: "copilot", Provider: "copilot", Plan: "enterprise", Status: "unlimited", Windows: []QuotaWindow{{Name: "chat", Unlimited: true}}},
		{Name: "grok", Provider: "grok", Status: "unavailable", Error: "HTTP 429"},
		{Name: "claude-work", Provider: "claude", Plan: "max_20x", SubscriptionStatus: "active", Status: "ok", Windows: []QuotaWindow{{Name: "5h", Remaining: 80}}},
	}
	got := cfg.Quota.Filter(accounts)
	if len(got) != 1 || got[0].Name != "copilot" {
		t.Fatalf("filtered = %+v, want only copilot", got)
	}
	// No filters leaves the input untouched.
	all := QuotaConfig{}.Filter(accounts)
	if len(all) != len(accounts) {
		t.Fatalf("unfiltered len = %d, want %d", len(all), len(accounts))
	}
	// Individual hide flags are independent.
	onlyFree := QuotaConfig{HideFree: true}.Filter(accounts)
	if len(onlyFree) != 3 {
		t.Fatalf("hide_free len = %d, want 3: %+v", len(onlyFree), onlyFree)
	}
	onlyCanceled := QuotaConfig{HideCanceled: true}.Filter(accounts)
	if len(onlyCanceled) != 4 {
		t.Fatalf("hide_canceled len = %d, want 4: %+v", len(onlyCanceled), onlyCanceled)
	}
}
