package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestQuotaAllFiveProvidersAndCaching(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CODEX_HOME", filepath.Join(dir, ".codex"))
	cachePath := filepath.Join(dir, "quota-cache.json")
	setConst(t, &quotaCachePath, func() string { return cachePath })
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "test-token-never-printed")

	now := int64(1797200000)
	var callsMu sync.Mutex
	calls := map[string]int{}
	recordCall := func(k string) {
		callsMu.Lock()
		calls[k]++
		callsMu.Unlock()
	}
	setConst(t, &quotaRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		key := name + " " + strings.Join(args, " ")
		recordCall(key)
		switch {
		case name == "agy":
			return `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.927,"reset_time":"2026-12-20T18:04:49Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.15,"reset_time":"2026-12-13T23:04:49Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","window":"weekly","remaining_fraction":1}]}]}}}`, nil
		case name == "grok":
			return `{"status":"ok","plan":"Premium","period":"weekly","usedPercent":30.2,"resetsAt":"2026-12-15T01:52:03Z","payAsYouGo":{"mode":"unlimited","usedCents":0}}`, nil
		case name == "gh":
			return `{"login":"theontho","copilot_plan":"enterprise","quota_reset_date_utc":"2027-01-01T00:00:00Z","quota_snapshots":{"premium_interactions":{"percent_remaining":100.0,"unlimited":true,"credits_used":829607},"chat":{"percent_remaining":100.0,"unlimited":true}}}`, nil
		case name == "claude":
			return `{"loggedIn":true,"email":"mac@example.com","subscriptionType":"max","planTier":"max_20x"}`, nil
		default:
			return "", errors.New("unexpected command: " + key)
		}
	})
	setConst(t, &quotaCodexRPC, func(codexHome string) ([]byte, error) {
		recordCall("codex-rpc")
		return []byte(`{"id":2,"result":{"accountId":"acct-1","rateLimitsByLimitId":{"codex":{"limitId":"codex","planType":"pro","primary":{"usedPercent":12.5,"windowDurationMins":300,"resetsAt":1797210000},"secondary":{"usedPercent":40.0,"windowDurationMins":10080,"resetsAt":1797800000}}}}}`), nil
	})
	setConst(t, &quotaClaudeAPI, func(token string) ([]byte, error) {
		recordCall("claude-api")
		return []byte(`{"five_hour":{"utilization":22.5,"resets_at":"2026-12-14T01:00:00Z"},"seven_day":{"utilization":61.0,"resets_at":"2026-12-20T00:00:00Z"}}`), nil
	})

	rep := collectQuotas(DefaultElasticConfig(), "", true, false, nil, now)
	assertEq(t, len(rep.Accounts), 5)

	byName := map[string]AccountQuota{}
	for _, a := range rep.Accounts {
		byName[a.Name] = a
	}

	// Agy: 3 windows, min remaining 15% -> status "low".
	assertEq(t, byName["agy"].Status, "low")
	assertEq(t, len(byName["agy"].Windows), 3)
	assertEq(t, byName["agy"].Windows[0].Remaining, 92.7)

	// Claude: max_20x + oauth-api 5h (77.5% rem) & weekly (39% rem).
	assertEq(t, byName["claude"].Plan, "max_20x")
	assertEq(t, byName["claude"].Source, "oauth-api")
	assertEq(t, byName["claude"].Status, "ok")
	assertEq(t, len(byName["claude"].Windows), 2)
	assertEq(t, byName["claude"].Windows[0].Remaining, 77.5)
	assertEq(t, byName["claude"].Windows[1].Remaining, 39.0)

	// Codex: pro, 5h (87.5% rem) & weekly (60% rem).
	assertEq(t, byName["codex"].Plan, "pro")
	assertEq(t, byName["codex"].Status, "ok")
	assertEq(t, len(byName["codex"].Windows), 2)
	assertEq(t, byName["codex"].Windows[0].Remaining, 87.5)

	// Grok: Premium, weekly 69.8% rem.
	assertEq(t, byName["grok"].Plan, "Premium")
	assertEq(t, byName["grok"].Windows[0].Remaining, 69.8)

	// Copilot: enterprise, unlimited.
	assertEq(t, byName["copilot"].Plan, "enterprise")
	assertEq(t, byName["copilot"].Status, "unlimited")

	// Cached fetch within TTL makes zero extra provider calls.
	prevCalls := len(calls)
	totalBefore := 0
	for _, n := range calls {
		totalBefore += n
	}
	repCached := collectQuotas(DefaultElasticConfig(), "", false, false, nil, now+60)
	totalAfter := 0
	for _, n := range calls {
		totalAfter += n
	}
	assertEq(t, len(calls), prevCalls)
	assertEq(t, totalAfter, totalBefore)
	assertEq(t, repCached.Accounts[0].Source, "cached")
}

func TestQuotaFallbacksAndClaudeStatusLineIngest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CODEX_HOME", filepath.Join(dir, ".codex"))
	cachePath := filepath.Join(dir, "quota-cache.json")
	setConst(t, &quotaCachePath, func() string { return cachePath })
	setConst(t, &nowFn, func() float64 { return 1797200000 })
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")

	// Ingest Claude statusLine JSON from stdin.
	setConst(t, &quotaStdin, io.Reader(strings.NewReader(`{"rate_limits":{"five_hour":{"used_percentage":18.5,"resets_at":1797210000},"seven_day":{"used_percentage":42.0,"resets_at":1797800000}}}`)))
	if err := ingestClaudeQuota("claude"); err != nil {
		t.Fatalf("ingestClaudeQuota: %v", err)
	}

	// Make live codex RPC & gh fail so local-log fallbacks are exercised.
	setConst(t, &quotaCodexRPC, func(string) ([]byte, error) { return nil, errors.New("codex not installed") })
	setConst(t, &quotaRunCmd, func(timeout time.Duration, env []string, name string, args ...string) (string, error) {
		if name == "claude" {
			return `{"loggedIn":true,"email":"mac@example.com","planTier":"max_20x"}`, nil
		}
		return "", errors.New("offline")
	})

	localLimits := map[string]LocalLimit{
		"codex|5h":                     {Provider: "codex", Plan: "prolite", Name: "5h", UsedPct: 96.0, RemPct: 4.0, ResetsAt: 1797210000, TS: 1797199900},
		"copilot|premium_interactions": {Provider: "copilot", Name: "premium_interactions", UsedPct: 20.0, RemPct: 80.0, ResetsAt: 1798761600, TS: 1797199900},
	}

	rep := collectQuotas(DefaultElasticConfig(), "claude,codex,copilot", true, false, localLimits, 1797200000)
	byName := map[string]AccountQuota{}
	for _, a := range rep.Accounts {
		byName[a.Name] = a
	}

	assertEq(t, byName["claude"].Source, "statusline")
	assertEq(t, byName["claude"].Windows[0].Remaining, 81.5)
	assertEq(t, byName["claude"].Windows[1].Remaining, 58.0)

	assertEq(t, byName["codex"].Source, "local-log")
	assertEq(t, byName["codex"].Status, "critical") // 4% remaining < 5%
	assertEq(t, byName["codex"].Windows[0].Remaining, 4.0)

	assertEq(t, byName["copilot"].Source, "local-log")
	assertEq(t, byName["copilot"].Status, "ok")
	assertEq(t, byName["copilot"].Windows[0].Remaining, 80.0)
}

func TestQuotaMultiAccountConfigAndCLIJSON(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfgText := `
[quota]
cache_ttl = 120

[quota.accounts.claude-work]
provider = "claude"
config_dir = "` + filepath.ToSlash(filepath.Join(dir, "claude-work")) + `"

[quota.accounts.codex-personal]
provider = "codex"
codex_home = "` + filepath.ToSlash(filepath.Join(dir, "codex-personal")) + `"
`
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(cfgPath)
	if len(cfg.Errors) > 0 {
		t.Fatalf("unexpected config errors: %v", cfg.Errors)
	}
	assertEq(t, cfg.Quota.CacheTTL, 120.0)
	assertEq(t, len(cfg.Quota.Accounts), 2)

	targets := resolveQuotaTargets(cfg, "")
	// 2 configured (claude-work, codex-personal) + 3 remaining defaults (agy, grok, copilot) = 5.
	assertEq(t, len(targets), 5)

	// Test CLI "quota --cached --json" output.
	cachePath := filepath.Join(dir, "quota-cache.json")
	setConst(t, &quotaCachePath, func() string { return cachePath })
	setConst(t, &ConfigFile, cfgPath)
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{
		"agy": {Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: 1797200000,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 72.0, Used: 28.0}}},
	}})

	outBuf, errBuf := captureOutput(t)
	code := run([]string{"quota", "--provider", "agy", "--cached", "--json"})
	if code != 0 {
		t.Fatalf("quota CLI failed: code=%d err=%s", code, errBuf.String())
	}
	var got QuotaReport
	if err := json.Unmarshal(outBuf.Bytes(), &got); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, outBuf.String())
	}
	assertEq(t, len(got.Accounts), 1)
	assertEq(t, got.Accounts[0].Windows[0].Remaining, 72.0)
}

func TestClaudeKeychainAndScopedLimits(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	setConst(t, &goos, "darwin")
	setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, name string, args ...string) (string, error) {
		if name == "security" && len(args) >= 4 && args[0] == "find-generic-password" && args[2] == "Claude Code-credentials" {
			return `{"claudeAiOauth":{"accessToken":"tok-from-keychain"}}`, nil
		}
		return "", errors.New("unexpected command")
	})
	if got := claudeOAuthToken(""); got != "tok-from-keychain" {
		t.Fatalf("claudeOAuthToken = %q, want tok-from-keychain", got)
	}

	raw := []byte(`{
		"five_hour": null,
		"seven_day": {"utilization": 100.0, "utilization_precise": 100.0, "resets_at": "2026-12-16T05:59:59Z"},
		"limits": [
			{"kind": "weekly_all", "group": "weekly", "percent": 100, "percent_precise": 100.0, "resets_at": "2026-12-16T05:59:59Z"},
			{"kind": "weekly_scoped", "group": "weekly", "percent": 0, "percent_precise": 0.0, "resets_at": "2026-12-16T06:00:00Z", "scope": {"model": {"display_name": "Fable"}}}
		]
	}`)
	wins := parseClaudeUsageWindows(raw)
	if len(wins) != 2 {
		t.Fatalf("expected 2 windows (weekly + weekly (Fable)), got %+v", wins)
	}
	assertEq(t, wins[0].Name, "weekly")
	assertEq(t, wins[0].Remaining, 0.0)
	assertEq(t, wins[0].Used, 100.0)
	assertEq(t, wins[1].Name, "weekly (Fable)")
	assertEq(t, wins[1].Remaining, 100.0)
}

func TestQuotaPacePayableAndBreakdown(t *testing.T) {
	now := int64(1797200000)
	// Fast burn: 60% used when only 30% of a 5h window elapsed -> 2.0x pace, ~1h left.
	qFast := AccountQuota{
		Name: "agy", Provider: "agy", FetchedAt: now,
		Windows: []QuotaWindow{{
			Name: "5h", Used: 60, Remaining: 40, WindowSec: 5 * 3600,
			ResetsAt: now + int64(0.7*5*3600),
		}},
	}
	classifyQuota(&qFast)
	if qFast.Windows[0].PaceRatio < 1.9 || qFast.Windows[0].RunwaySec <= 0 || !strings.Contains(qFast.Windows[0].PaceText, "fast") {
		t.Fatalf("expected fast burn pace, got %+v", qFast.Windows[0])
	}

	// On-track burn: 40% used when 80% of 7d window elapsed -> 0.5x pace, ~50% spare.
	qTrack := AccountQuota{
		Name: "grok", Provider: "grok", FetchedAt: now,
		Windows: []QuotaWindow{{
			Name: "weekly", Used: 40, Remaining: 60, WindowSec: 7 * 86400,
			ResetsAt: now + int64(0.2*7*86400),
		}},
	}
	classifyQuota(&qTrack)
	if qTrack.Windows[0].PaceRatio < 0.45 || qTrack.Windows[0].PaceRatio > 0.55 || !strings.Contains(qTrack.Windows[0].PaceText, "on track") {
		t.Fatalf("expected on-track pace, got %+v", qTrack.Windows[0])
	}

	// Claude extras: extra_usage + promo_credits + seven_day_breakdown + cedar_ember reset credits.
	claudeRaw := []byte(`{
		"extra_usage": {"is_enabled": true, "monthly_limit": 5000, "used_credits": 1240, "currency": "USD"},
		"promo_credits": {"remaining": 25.0},
		"seven_day_breakdown": {"rows": [
			{"key": "claude_code", "display_name": "Claude Code", "percent": 92, "percent_of_limit": 92},
			{"key": "chat", "display_name": "Chats", "percent": 8, "percent_of_limit": 8}
		]},
		"cedar_ember": {"eligible": true, "grants": [
			{"id": "secret-redemption-handle-ignored", "resets_left": 2, "ends_at": "2026-12-20T00:00:00Z"}
		]}
	}`)
	cq := AccountQuota{FetchedAt: now}
	parseClaudeOAuthExtras(claudeRaw, &cq)
	if cq.Payable == nil || !cq.Payable.Enabled || cq.Payable.UsedUSD != 12.40 || cq.Payable.ReserveUSD == nil || *cq.Payable.ReserveUSD != 25.0 {
		t.Fatalf("unexpected claude payable: %+v", cq.Payable)
	}
	if !strings.Contains(cq.Payable.Summary, "$12.40 / $50.00") || !strings.Contains(cq.Payable.Summary, "reserve $25.00") {
		t.Fatalf("unexpected payable summary: %q", cq.Payable.Summary)
	}
	assertEq(t, len(cq.Breakdown), 2)
	assertEq(t, cq.Breakdown[0].Name, "Claude Code")
	if cq.ResetCredits == nil || cq.ResetCredits.Available != 2 || !strings.Contains(cq.ResetCredits.Summary, "2 available") {
		t.Fatalf("unexpected reset credits: %+v", cq.ResetCredits)
	}

	// Codex direct wham/usage: additional_rate_limits + credits reserve + spend_control cap.
	codexRaw := []byte(`{
		"account_id": "acc-1",
		"plan_type": "team",
		"rate_limit": {
			"primary_window": {"used_percent": 35, "reset_at": 1797210000, "limit_window_seconds": 18000},
			"secondary_window": {"used_percent": 50, "reset_at": 1797500000, "limit_window_seconds": 604800}
		},
		"additional_rate_limits": [{
			"limit_name": "GPT-5.3-Codex-Spark",
			"rate_limit": {"primary_window": {"used_percent": 20, "reset_at": 1797210000, "limit_window_seconds": 18000}}
		}],
		"credits": {"has_credits": true, "unlimited": false, "balance": "42.50"},
		"spend_control": {"individual_limit": {"limit": 1000, "used": 250}}
	}`)
	var cx AccountQuota
	if !parseCodexWhamUsageJSON(codexRaw, &cx) {
		t.Fatal("parseCodexWhamUsageJSON returned false")
	}
	assertEq(t, cx.Plan, "team")
	assertEq(t, len(cx.Windows), 3)
	assertEq(t, cx.Windows[2].Group, "GPT-5.3-Codex-Spark")
	assertEq(t, cx.Windows[2].Remaining, 80.0)
	if cx.Payable == nil || cx.Payable.ReserveUSD == nil || *cx.Payable.ReserveUSD != 42.50 || !strings.Contains(cx.Payable.Summary, "250 / 1000") {
		t.Fatalf("unexpected codex payable: %+v", cx.Payable)
	}
}

func TestQuotaOptionalProvidersExplicitFilterAndConfig(t *testing.T) {
	// DefaultQuotaProviders must remain the 5 core providers (excluding optional gemini/cursor).
	if contains(DefaultQuotaProviders, "gemini") || contains(DefaultQuotaProviders, "cursor") {
		t.Fatalf("DefaultQuotaProviders should exclude optional gemini/cursor, got %v", DefaultQuotaProviders)
	}
	for _, p := range []string{"gemini", "cursor"} {
		if !contains(SupportedQuotaProviders, p) {
			t.Fatalf("SupportedQuotaProviders missing %q: %v", p, SupportedQuotaProviders)
		}
	}

	// Without filter or config, only DefaultQuotaProviders are targeted.
	defTargets := resolveQuotaTargets(nil, "")
	assertEq(t, len(defTargets), len(DefaultQuotaProviders))
	for _, tgt := range defTargets {
		if tgt.provider == "gemini" || tgt.provider == "cursor" {
			t.Fatalf("unexpected optional provider %q in default targets", tgt.provider)
		}
	}

	// Explicit --provider filters must reach gemini and cursor.
	gemTargets := resolveQuotaTargets(nil, "gemini")
	assertEq(t, len(gemTargets), 1)
	assertEq(t, gemTargets[0].name, "gemini")
	assertEq(t, gemTargets[0].provider, "gemini")

	curTargets := resolveQuotaTargets(nil, "cursor")
	assertEq(t, len(curTargets), 1)
	assertEq(t, curTargets[0].name, "cursor")
	assertEq(t, curTargets[0].provider, "cursor")

	bothTargets := resolveQuotaTargets(nil, "gemini,cursor")
	assertEq(t, len(bothTargets), 2)

	// Configured [quota.accounts.*] for gemini and cursor must pass loadConfig validation
	// without errors and be included in resolveQuotaTargets, while invalid providers fail.
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `
[quota.accounts.gem-work]
provider = "gemini"
config_dir = "` + filepath.ToSlash(filepath.Join(dir, "gem-home")) + `"

[quota.accounts.cur-pro]
provider = "cursor"
config_dir = "` + filepath.ToSlash(filepath.Join(dir, "cur-home")) + `"

[quota.accounts.bad]
provider = "unknown-prov"
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(cfgPath)
	assertEq(t, len(cfg.Errors), 1) // only "bad" should error
	if !strings.Contains(cfg.Errors[0], "quota.accounts.bad.provider") {
		t.Fatalf("unexpected config error: %v", cfg.Errors)
	}
	if cfg.Quota.Accounts["gem-work"] == nil || cfg.Quota.Accounts["gem-work"].Provider != "gemini" {
		t.Fatalf("expected gem-work gemini account, got %+v", cfg.Quota.Accounts)
	}
	if cfg.Quota.Accounts["cur-pro"] == nil || cfg.Quota.Accounts["cur-pro"].Provider != "cursor" {
		t.Fatalf("expected cur-pro cursor account, got %+v", cfg.Quota.Accounts)
	}

	// End-to-end collectQuotas with explicit --provider cursor on configured account.
	now := int64(1797200000)
	curHome := filepath.Join(dir, "cur-home")
	authPath := filepath.Join(curHome, ".config", "cursor", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	jwt := makeFakeCursorJWT(t, "auth0|user_cfg1", "cfg@example.com", now+3600)
	if err := os.WriteFile(authPath, []byte(`{"accessToken":"`+jwt+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &quotaCachePath, func() string { return filepath.Join(dir, "quota-cache.json") })
	setConst(t, &quotaCursorAPI, func(uid, tok string) ([]byte, error) {
		return []byte(`{
			"billingCycleEnd": "2027-01-01T00:00:00Z",
			"membershipType": "pro",
			"individualUsage": {"plan": {"enabled": true, "used": 200, "limit": 1000, "totalPercentUsed": 20.0}}
		}`), nil
	})

	rep := collectQuotas(cfg, "cursor", true, false, nil, now)
	assertEq(t, len(rep.Accounts), 1)
	assertEq(t, rep.Accounts[0].Name, "cur-pro")
	assertEq(t, rep.Accounts[0].Provider, "cursor")
	assertEq(t, rep.Accounts[0].Account, "cfg@example.com")
	assertEq(t, rep.Accounts[0].Status, "ok")
}

func TestSaveQuotaCacheConcurrentAtomic(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "quota-cache.json")

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			saveQuotaCache(cachePath, &QuotaCache{
				Accounts: map[string]*AccountQuota{
					"claude": {
						Name:      "claude",
						Provider:  "claude",
						Status:    "ok",
						FetchedAt: 1797200000 + int64(id),
					},
				},
			})
		}(i)
	}
	wg.Wait()

	loaded := loadQuotaCache(cachePath)
	if loaded == nil || loaded.Accounts["claude"] == nil || loaded.Accounts["claude"].Status != "ok" {
		t.Fatalf("loaded quota cache after concurrent saves = %+v", loaded)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file in quota cache dir: %s", e.Name())
		}
	}
}
