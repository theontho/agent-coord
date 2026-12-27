package meter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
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
	setConst(t, &quotaClaudeProfileAPI, func(string) ([]byte, error) {
		return []byte(`{"account":{"has_claude_max":true},"organization":{"organization_type":"claude_max","subscription_status":"active","rate_limit_tier":"default_claude_max_20x"}}`), nil
	})
	setConst(t, &quotaClaudeAPI, func(token string) ([]byte, error) {
		recordCall("claude-api")
		return []byte(`{"five_hour":{"utilization":22.5,"resets_at":"2026-12-14T01:00:00Z"},"seven_day":{"utilization":61.0,"resets_at":"2026-12-20T00:00:00Z"}}`), nil
	})

	rep := collectQuotas(DefaultElasticConfig(), "", true, false, nil, now)
	assertEq(t, len(rep.Accounts), len(DefaultQuotaProviders))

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
	// 2 configured (claude-work, codex-personal) + 4 remaining defaults (agy, grok, copilot, opencode-go) = 6.
	assertEq(t, len(targets), 6)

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
	t.Parallel()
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
	// DefaultQuotaProviders must include opencode-go and exclude optional gemini/cursor.
	if !contains(DefaultQuotaProviders, "opencode-go") {
		t.Fatalf("DefaultQuotaProviders should include opencode-go, got %v", DefaultQuotaProviders)
	}
	if contains(DefaultQuotaProviders, "gemini") || contains(DefaultQuotaProviders, "cursor") {
		t.Fatalf("DefaultQuotaProviders should exclude optional gemini/cursor, got %v", DefaultQuotaProviders)
	}
	for _, p := range []string{"gemini", "cursor", "opencode-go"} {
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

func TestQuotaAccountIdentityExtractionNoSecrets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	t.Setenv("GH_CONFIG_DIR", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", filepath.Join(dir, ".codex"))
	t.Setenv("GROK_HOME", filepath.Join(dir, ".grok"))

	// Seed auth files containing BOTH non-secret IDs and fake secret tokens.
	if err := os.MkdirAll(filepath.Join(dir, ".grok"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".grok", "auth.json"), []byte(`{
		"cursor::session": {
			"key": "SECRET-GROK-KEY-MUST-NEVER-LEAK",
			"refresh_token": "SECRET-GROK-REFRESH-MUST-NEVER-LEAK",
			"user_id": "grok-user-42",
			"email": null
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(dir, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".codex", "auth.json"), []byte(`{
		"tokens": {
			"access_token": "SECRET-CODEX-TOKEN",
			"refresh_token": "SECRET-CODEX-REFRESH",
			"account_id": "codex-acct-uuid-99"
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(`{
		"oauthAccount": {"emailAddress": "claude-user@example.com"}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ghDir := filepath.Join(dir, ".config", "gh")
	if err := os.MkdirAll(ghDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ghDir, "hosts.yml"), []byte("github.com:\n    oauth_token: SECRET-GH-TOKEN\n    user: octocat\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := int64(1797280000)

	// 1. Agy picks up optional email/account from CLI JSON.
	setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, name string, args ...string) (string, error) {
		switch name {
		case "agy":
			return `{"status":"SUCCESS","command":{"data":{"email":"agy-user@example.com","groups":[{"name":"Gemini","buckets":[{"id":"g-w","window":"weekly","remaining_fraction":0.8,"reset_time":"2026-12-20T00:00:00Z"}]}]}}}`, nil
		case "grok":
			return `{"status":"ok","plan":"Premium","period":"weekly","usedPercent":25,"resetsAt":"2026-12-20T00:00:00Z"}`, nil
		default:
			return "", errors.New("unexpected")
		}
	})
	agyQ := fetchAgyQuota("agy", now)
	assertEq(t, agyQ.Account, "agy-user@example.com")

	// 2. Grok falls back to non-secret user_id from auth.json without leaking secrets.
	grokQ := fetchGrokQuota("grok", nil, now)
	assertEq(t, grokQ.Account, "grok-user-42")
	rawGrok, _ := json.Marshal(grokQ)
	if strings.Contains(string(rawGrok), "SECRET-") {
		t.Fatalf("grok quota leaked secret: %s", string(rawGrok))
	}

	// 3. Grok Linux info branch also attaches non-secret account ID.
	setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, name string, _ ...string) (string, error) {
		return "", errors.New("can't show your plan; run /usage inside grok")
	})
	grokInfo := fetchGrokQuota("grok", nil, now)
	assertEq(t, grokInfo.Status, "info")
	assertEq(t, grokInfo.Account, "grok-user-42")

	// 4. Codex local-log fallback populates Account from auth.json account_id without leaking secrets.
	setConst(t, &quotaCodexOAuthAPI, func(string, string) ([]byte, error) { return nil, errors.New("offline") })
	setConst(t, &quotaCodexRPC, func(string) ([]byte, error) { return nil, errors.New("rpc unavailable") })
	codexQ := fetchCodexQuota("codex", nil, map[string]LocalLimit{
		"codex|5h": {Provider: "codex", Plan: "prolite", Name: "5h", UsedPct: 20, RemPct: 80, ResetsAt: now + 3600},
	}, now)
	assertEq(t, codexQ.Source, "local-log")
	assertEq(t, codexQ.Account, "codex-acct-uuid-99")
	assertEq(t, codexQ.Plan, "prolite")
	rawCodex, _ := json.Marshal(codexQ)
	if strings.Contains(string(rawCodex), "SECRET-") {
		t.Fatalf("codex quota leaked secret: %s", string(rawCodex))
	}

	// 5. Claude & GitHub local identity helpers read only non-secret identifiers.
	assertEq(t, claudeAuthAccount(""), "claude-user@example.com")
	assertEq(t, ghHostUser(""), "octocat")
}

func TestQuotaPeerFirstAdoption(t *testing.T) {
	resetFleetHostnameCache()
	resetFleetConfigHostsCache()
	resetFleetPeerQuotaMemCache()
	t.Cleanup(func() {
		resetFleetHostnameCache()
		resetFleetConfigHostsCache()
		resetFleetPeerQuotaMemCache()
	})

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	t.Setenv("CODEX_HOME", filepath.Join(dir, ".codex"))
	t.Setenv("GROK_HOME", filepath.Join(dir, ".grok"))
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "test-token")

	cachePath := filepath.Join(dir, "quota-cache.json")
	setConst(t, &quotaCachePath, func() string { return cachePath })
	setConst(t, &fleetHostnameFn, func() (string, error) { return "lin-omarchy", nil })

	// Local machine has codex prolite (distinct from Mac's codex free!),
	// while sharing claude@hmmfn.com, grok-user-1, copilot theontho, and agy.
	if err := os.MkdirAll(filepath.Join(dir, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".codex", "auth.json"), []byte(`{"tokens":{"account_id":"acct-prolite"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".grok"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".grok", "auth.json"), []byte(`{"cursor::session":{"user_id":"grok-user-1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"claude@hmmfn.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	now := int64(1797282000)
	var probeMu sync.Mutex
	localProbes := map[string]int{}
	recordProbe := func(k string) {
		probeMu.Lock()
		localProbes[k]++
		probeMu.Unlock()
	}
	resetProbes := func() {
		probeMu.Lock()
		localProbes = map[string]int{}
		probeMu.Unlock()
	}

	setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, name string, _ ...string) (string, error) {
		recordProbe(name)
		switch name {
		case "agy":
			return `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini","buckets":[{"id":"g-w","window":"weekly","remaining_fraction":0.9,"reset_time":"2026-12-20T00:00:00Z"}]}]}}}`, nil
		case "grok":
			return `{"status":"ok","plan":"Premium","period":"weekly","usedPercent":10,"resetsAt":"2026-12-20T00:00:00Z"}`, nil
		case "gh":
			return `{"login":"theontho","copilot_plan":"enterprise","quota_snapshots":{"chat":{"percent_remaining":100,"unlimited":true}}}`, nil
		case "claude":
			return `{"loggedIn":true,"email":"claude@hmmfn.com","planTier":"max_20x"}`, nil
		default:
			return "", errors.New("unexpected cmd: " + name)
		}
	})
	setConst(t, &quotaClaudeProfileAPI, func(string) ([]byte, error) {
		return []byte(`{"account":{"has_claude_max":true},"organization":{"organization_type":"claude_max","subscription_status":"active"}}`), nil
	})
	setConst(t, &quotaClaudeAPI, func(string) ([]byte, error) {
		recordProbe("claude-api")
		return []byte(`{"five_hour":{"utilization":20,"resets_at":"2026-12-15T00:00:00Z"}}`), nil
	})
	setConst(t, &quotaCodexRPC, func(string) ([]byte, error) {
		recordProbe("codex-rpc")
		return []byte(`{"id":2,"result":{"accountId":"acct-prolite","rateLimitsByLimitId":{"codex":{"limitId":"codex","planType":"prolite","primary":{"usedPercent":15,"windowDurationMins":300,"resetsAt":1797290000}}}}}`), nil
	})

	peerPullCalls := 0
	var peerPayload []fleetHostQuotas
	setConst(t, &fleetPeerQuotasFn, func(_ context.Context, peers []string, _ time.Duration) []fleetHostQuotas {
		peerPullCalls++
		return peerPayload
	})

	cfg := DefaultElasticConfig()
	cfg.Fleet.Hosts = []string{"mahyar-pro-14"}

	// Case 1: Peer holds fresh healthy claude, agy, grok, copilot, and codex(free).
	// Local has distinct codex(prolite) -> must adopt 4 from Mac (0 local probes!)
	// and probe ONLY codex locally!
	peerPayload = []fleetHostQuotas{
		{
			host: "mahyar-pro-14", local: false,
			quotas: []AccountQuota{
				{Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now - 30,
					Windows: []QuotaWindow{{Group: "Gemini", Name: "weekly", Remaining: 50, ResetsAt: now + 86400}}},
				{Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Plan: "max_20x", Status: "ok", Source: "oauth-api", FetchedAt: now - 30,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 72, ResetsAt: now + 7200}}},
				{Name: "grok", Provider: "grok", Account: "grok-user-1", Plan: "Premium", Status: "ok", Source: "live", FetchedAt: now - 30,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 40, ResetsAt: now + 86400}}},
				{Name: "copilot", Provider: "copilot", Account: "theontho", Plan: "enterprise", Status: "unlimited", Source: "live", FetchedAt: now - 30,
					Windows: []QuotaWindow{{Name: "chat", Unlimited: true}}},
				{Name: "codex", Provider: "codex", Account: "acct-free", Plan: "free", Status: "ok", Source: "oauth-api", FetchedAt: now - 30,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 95, ResetsAt: now + 7200}}},
				{Name: "opencode-go", Provider: "opencode-go", Status: "ok", Source: "live", FetchedAt: now - 30,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 80, ResetsAt: now + 7200}}},
			},
		},
	}

	localLimits := map[string]LocalLimit{
		"codex|5h": {Provider: "codex", Plan: "prolite", Name: "5h", UsedPct: 15, RemPct: 85, ResetsAt: now + 7200},
	}

	rep := collectQuotas(cfg, "", false, false, localLimits, now)
	assertEq(t, peerPullCalls, 1)
	if localProbes["agy"] != 0 || localProbes["claude"] != 0 || localProbes["claude-api"] != 0 || localProbes["grok"] != 0 || localProbes["gh"] != 0 {
		t.Fatalf("expected 0 local probes for adopted providers, got %v", localProbes)
	}
	if localProbes["codex-rpc"] != 1 {
		t.Fatalf("expected local codex probe for distinct prolite account, got %v", localProbes)
	}
	byName := map[string]AccountQuota{}
	for _, a := range rep.Accounts {
		byName[a.Name] = a
	}
	assertEq(t, byName["agy"].Source, "live@mahyar-pro-14")
	assertEq(t, byName["claude"].Source, "oauth-api@mahyar-pro-14")
	assertEq(t, byName["grok"].Source, "live@mahyar-pro-14")
	assertEq(t, byName["copilot"].Source, "live@mahyar-pro-14")
	assertEq(t, byName["opencode-go"].Source, "live@mahyar-pro-14")
	assertEq(t, byName["codex"].Plan, "prolite")
	assertEq(t, byName["codex"].Account, "acct-prolite")
	assertEq(t, byName["codex"].Source, "live")

	// Case 2: Subsequent collectQuotas within TTL reuses local cache (including
	// peer-adopted entries) with 0 peer SSH pulls and 0 local upstream probes,
	// preserving "@mahyar-pro-14" provenance!
	resetProbes()
	peerPullCalls = 0
	resetFleetPeerQuotaMemCache()
	rep2 := collectQuotas(cfg, "", false, false, localLimits, now+60)
	assertEq(t, peerPullCalls, 0)
	assertEq(t, len(localProbes), 0)
	byName2 := map[string]AccountQuota{}
	for _, a := range rep2.Accounts {
		byName2[a.Name] = a
	}
	assertEq(t, byName2["claude"].Source, "cached@mahyar-pro-14")
	assertEq(t, byName2["agy"].Source, "cached@mahyar-pro-14")
	assertEq(t, byName2["codex"].Source, "cached")

	// Case 3: Warm in-memory peer cache avoids extra SSH pull even after local cache expires.
	resetProbes()
	peerPullCalls = 0
	freshAt := now + 400
	recordFleetPeerQuotas([]fleetHostQuotas{{
		host: "mahyar-pro-14", local: false,
		quotas: []AccountQuota{
			{Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Plan: "max_20x", Status: "ok", Source: "oauth-api", FetchedAt: freshAt - 10,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 60, ResetsAt: freshAt + 7200}}},
		},
	}})
	repWarm := collectQuotas(cfg, "claude", false, false, nil, freshAt)
	assertEq(t, peerPullCalls, 0)
	assertEq(t, localProbes["claude"], 0)
	assertEq(t, localProbes["claude-api"], 0)
	assertEq(t, repWarm.Accounts[0].Source, "oauth-api@mahyar-pro-14")
	assertEq(t, repWarm.Accounts[0].Windows[0].Remaining, 60.0)

	// Case 4: Fresh unhealthy local cache (wins==0, e.g. 429 error) upgrades from healthy peer.
	resetProbes()
	resetFleetPeerQuotaMemCache()
	peerPullCalls = 0
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{
		"claude": {Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Status: "unavailable", Source: "live", FetchedAt: now - 10, Error: "HTTP 429"},
	}})
	repUpgrade := collectQuotas(cfg, "claude", false, false, nil, now)
	assertEq(t, peerPullCalls, 1)
	assertEq(t, localProbes["claude"], 0)
	assertEq(t, localProbes["claude-api"], 0)
	assertEq(t, repUpgrade.Accounts[0].Status, "ok")
	assertEq(t, repUpgrade.Accounts[0].Source, "oauth-api@mahyar-pro-14")

	// Case 5: Peer stale (> TTL) or offline -> transparently falls back to local probing.
	resetProbes()
	resetFleetPeerQuotaMemCache()
	peerPullCalls = 0
	peerPayload = []fleetHostQuotas{{
		host: "mahyar-pro-14", local: false,
		quotas: []AccountQuota{
			{Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Status: "ok", Source: "oauth-api", FetchedAt: now - DefaultQuotaCacheTTL - 50,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 70}}},
		},
	}}
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{}})
	repStale := collectQuotas(cfg, "claude", false, false, nil, now)
	assertEq(t, peerPullCalls, 1)
	assertEq(t, localProbes["claude"], 1)
	assertEq(t, localProbes["claude-api"], 1)
	assertEq(t, repStale.Accounts[0].Source, "oauth-api")

	// Case 6: force == true (--refresh) always probes locally directly (0 peer pulls).
	resetProbes()
	resetFleetPeerQuotaMemCache()
	peerPullCalls = 0
	peerPayload = []fleetHostQuotas{{
		host: "mahyar-pro-14", local: false,
		quotas: []AccountQuota{
			{Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Status: "ok", Source: "oauth-api", FetchedAt: now - 5,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 99}}},
		},
	}}
	repForce := collectQuotas(cfg, "claude", true, false, nil, now)
	assertEq(t, peerPullCalls, 0)
	assertEq(t, localProbes["claude"], 1)
	assertEq(t, localProbes["claude-api"], 1)
	assertEq(t, repForce.Accounts[0].Source, "oauth-api")

	// Case 7: share_quotas = false skips peer pulls and probes locally.
	resetProbes()
	resetFleetPeerQuotaMemCache()
	peerPullCalls = 0
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{}})
	falseVal := false
	cfgNoShare := DefaultElasticConfig()
	cfgNoShare.Fleet.Hosts = []string{"mahyar-pro-14"}
	cfgNoShare.Fleet.ShareQuotas = &falseVal
	_ = collectQuotas(cfgNoShare, "claude", false, false, nil, now)
	assertEq(t, peerPullCalls, 0)
	assertEq(t, localProbes["claude"], 1)

	// Case 8: Designated primary quota_host matching local host (including user@host.ts.net)
	// probes locally on expiry and never tries to SSH to itself.
	resetProbes()
	resetFleetPeerQuotaMemCache()
	peerPullCalls = 0
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{}})
	cfgPrimary := DefaultElasticConfig()
	cfgPrimary.Fleet.Hosts = []string{"mahyar-pro-14"}
	cfgPrimary.Fleet.QuotaHost = "mac@lin-omarchy.taile584c3.ts.net"
	_ = collectQuotas(cfgPrimary, "claude", false, false, nil, now)
	assertEq(t, peerPullCalls, 0)
	assertEq(t, localProbes["claude"], 1)

	// Case 9: Short quota_host ("mahyar-pro-14") matching configured SSH spec
	// ("mac@mahyar-pro-14.taile584c3.ts.net") prioritizes that configured spec
	// without duplicating bare "mahyar-pro-14", and hits warm mem cache cleanly.
	resetProbes()
	resetFleetPeerQuotaMemCache()
	var pulledPeers []string
	peerPullCalls = 0
	setConst(t, &fleetPeerQuotasFn, func(_ context.Context, peers []string, _ time.Duration) []fleetHostQuotas {
		peerPullCalls++
		pulledPeers = append([]string(nil), peers...)
		return []fleetHostQuotas{{
			host: "mac@mahyar-pro-14.taile584c3.ts.net", local: false,
			quotas: []AccountQuota{
				{Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Plan: "max_20x", Status: "ok", Source: "oauth-api", FetchedAt: now - 5,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 88, ResetsAt: now + 7200}}},
			},
		}}
	})
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{}})
	cfgFQDN := DefaultElasticConfig()
	cfgFQDN.Fleet.Hosts = []string{"lin-big-omarchy", "mac@mahyar-pro-14.taile584c3.ts.net", "mac@lin-omarchy.taile584c3.ts.net"}
	cfgFQDN.Fleet.QuotaHost = "mahyar-pro-14"
	repFQDN := collectQuotas(cfgFQDN, "claude", false, false, nil, now)
	assertEq(t, peerPullCalls, 1)
	assertEq(t, strings.Join(pulledPeers, ","), "mac@mahyar-pro-14.taile584c3.ts.net,lin-big-omarchy")
	assertEq(t, repFQDN.Accounts[0].Source, "oauth-api@mahyar-pro-14")
	assertEq(t, localProbes["claude"], 0)

	// Second call after clearing disk cache still reuses warm mem cache for
	// mac@mahyar-pro-14.taile584c3.ts.net (0 extra SSH pull for it).
	peerPullCalls = 0
	pulledPeers = nil
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{}})
	// Warm lin-big-omarchy too under short host to confirm fleetHostsMatch warm lookup.
	recordFleetPeerQuotas([]fleetHostQuotas{{host: "lin-big-omarchy", local: false, quotas: nil}})
	repFQDN2 := collectQuotas(cfgFQDN, "claude", false, false, nil, now)
	assertEq(t, peerPullCalls, 0)
	assertEq(t, repFQDN2.Accounts[0].Source, "oauth-api@mahyar-pro-14")

	// Case 10: Local host knows its own Account ID ("claude@hmmfn.com"), but peer
	// quota has empty Account "" -> must NOT adopt or relabel the unidentified peer;
	// probes locally instead.
	resetProbes()
	resetFleetPeerQuotaMemCache()
	peerPullCalls = 0
	setConst(t, &fleetPeerQuotasFn, func(_ context.Context, _ []string, _ time.Duration) []fleetHostQuotas {
		peerPullCalls++
		return []fleetHostQuotas{{
			host: "mahyar-pro-14", local: false,
			quotas: []AccountQuota{
				{Name: "claude", Provider: "claude", Account: "", Plan: "max_20x", Status: "ok", Source: "oauth-api", FetchedAt: now - 5,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 99, ResetsAt: now + 7200}}},
			},
		}}
	})
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{}})
	repUnident := collectQuotas(cfg, "claude", false, false, nil, now)
	assertEq(t, peerPullCalls, 1)
	assertEq(t, localProbes["claude"], 1)
	assertEq(t, localProbes["claude-api"], 1)
	assertEq(t, repUnident.Accounts[0].Source, "oauth-api")

	// Case 11: Peer holds ONLY a peer-borrowed boomerang entry ("cached@mahyar-pro-14")
	// while local hostname is a different OS alias ("MacBookPro.localdomain").
	// Must NEVER boomerang-adopt any "@peer" entry; must probe locally instead.
	resetProbes()
	resetFleetPeerQuotaMemCache()
	resetFleetOfflineBackoff()
	resetFleetHostnameCache()
	setConst(t, &fleetHostnameFn, func() (string, error) { return "MacBookPro.localdomain", nil })
	peerPullCalls = 0
	setConst(t, &fleetPeerQuotasFn, func(_ context.Context, _ []string, _ time.Duration) []fleetHostQuotas {
		peerPullCalls++
		return []fleetHostQuotas{{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{
				{Name: "agy", Provider: "agy", Status: "ok", Source: "cached@mahyar-pro-14", FetchedAt: now - 30,
					Windows: []QuotaWindow{{Group: "Gemini", Name: "weekly", Remaining: 45, ResetsAt: now + 86400}}},
			},
		}}
	})
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{}})
	cfgMac := DefaultElasticConfig()
	cfgMac.Fleet.Hosts = []string{"lin-omarchy"}
	repNoBoomerang := collectQuotas(cfgMac, "agy", false, false, nil, now)
	assertEq(t, peerPullCalls, 1)
	assertEq(t, localProbes["agy"], 1)
	assertEq(t, repNoBoomerang.Accounts[0].Source, "live")
}

func TestQuotaFreshUnavailableSkipsPeerFanout(t *testing.T) {
	resetFleetHostnameCache()
	resetFleetConfigHostsCache()
	resetFleetPeerQuotaMemCache()
	resetFleetOfflineBackoff()
	t.Cleanup(func() {
		resetFleetHostnameCache()
		resetFleetConfigHostsCache()
		resetFleetPeerQuotaMemCache()
		resetFleetOfflineBackoff()
	})

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")

	cachePath := filepath.Join(dir, "quota-cache.json")
	setConst(t, &quotaCachePath, func() string { return cachePath })
	setConst(t, &fleetHostnameFn, func() (string, error) { return "lin-omarchy", nil })

	now := int64(1797290000)
	setConst(t, &nowFn, func() float64 { return float64(now) })

	var mu sync.Mutex
	localProbes := 0
	peerPulls := 0
	setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, name string, _ ...string) (string, error) {
		if name == "claude" {
			mu.Lock()
			localProbes++
			mu.Unlock()
			// Logged in without OAuth/statusline -> 0 windows (Status "info").
			return `{"loggedIn":true,"email":"claude@example.com","planTier":"free"}`, nil
		}
		return "", errors.New("unexpected cmd: " + name)
	})
	setConst(t, &fleetPeerQuotasFn, func(_ context.Context, _ []string, _ time.Duration) []fleetHostQuotas {
		mu.Lock()
		peerPulls++
		mu.Unlock()
		return nil // peer unreachable / missing healthy entry
	})

	cfg := DefaultElasticConfig()
	cfg.Fleet.Hosts = []string{"mahyar-pro-14"}

	// 1. Cold start checks peers once, falls back to local probe (returns 0-window "info"),
	// and negative-caches peer check timestamp.
	rep1 := collectQuotas(cfg, "claude", false, false, nil, now)
	assertEq(t, peerPulls, 1)
	assertEq(t, localProbes, 1)
	assertEq(t, len(rep1.Accounts[0].Windows), 0)
	assertEq(t, rep1.Accounts[0].Status, "info")

	// 2. Subsequent warm calls within TTL skip peer SSH fan-out and local probes completely.
	peerPulls, localProbes = 0, 0
	resetFleetPeerQuotaMemCache()
	rep2 := collectQuotas(cfg, "claude", false, false, nil, now+60)
	assertEq(t, peerPulls, 0)
	assertEq(t, localProbes, 0)
	assertEq(t, rep2.Accounts[0].Source, "cached")
	assertEq(t, rep2.Accounts[0].Status, "info")

	// 3. Explicit --refresh probes locally (no peer pull) and keeps negative cache fresh
	// so the very next ordinary call within TTL also skips peer SSH fan-out.
	peerPulls, localProbes = 0, 0
	repRefresh := collectQuotas(cfg, "claude", true, false, nil, now+90)
	assertEq(t, peerPulls, 0)
	assertEq(t, localProbes, 1)
	assertEq(t, repRefresh.Accounts[0].Status, "info")

	peerPulls, localProbes = 0, 0
	resetFleetPeerQuotaMemCache()
	repAfterRefresh := collectQuotas(cfg, "claude", false, false, nil, now+120)
	assertEq(t, peerPulls, 0)
	assertEq(t, localProbes, 0)
	assertEq(t, repAfterRefresh.Accounts[0].Source, "cached")

	// 4. Legacy unavailable cache entry (PeerCheckedAt == 0) checks peers at most once
	// when peer returns nothing, then skips peer SSH fan-out for the rest of the TTL.
	saveQuotaCache(cachePath, &QuotaCache{Accounts: map[string]*AccountQuota{
		"claude": {Name: "claude", Provider: "claude", Status: "unavailable", Source: "live", FetchedAt: now + 100, Error: "HTTP 429"},
	}})
	peerPulls, localProbes = 0, 0
	resetFleetPeerQuotaMemCache()
	repLegacy1 := collectQuotas(cfg, "claude", false, false, nil, now+130)
	assertEq(t, peerPulls, 1)
	assertEq(t, localProbes, 0)
	assertEq(t, repLegacy1.Accounts[0].Status, "unavailable")

	peerPulls, localProbes = 0, 0
	resetFleetPeerQuotaMemCache()
	repLegacy2 := collectQuotas(cfg, "claude", false, false, nil, now+160)
	assertEq(t, peerPulls, 0)
	assertEq(t, localProbes, 0)
	assertEq(t, repLegacy2.Accounts[0].Status, "unavailable")

	// 5. Once TTL expires, peer check and local probe run again.
	peerPulls, localProbes = 0, 0
	resetFleetPeerQuotaMemCache()
	expiredAt := now + 100 + DefaultQuotaCacheTTL + 5
	repExpired := collectQuotas(cfg, "claude", false, false, nil, expiredAt)
	assertEq(t, peerPulls, 1)
	assertEq(t, localProbes, 1)
	assertEq(t, repExpired.Accounts[0].Status, "info")
}

func TestQuotaLazyLocalLimits(t *testing.T) {
	resetFleetHostnameCache()
	resetFleetConfigHostsCache()
	resetFleetPeerQuotaMemCache()
	t.Cleanup(func() {
		resetFleetHostnameCache()
		resetFleetConfigHostsCache()
		resetFleetPeerQuotaMemCache()
	})

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	t.Setenv("CODEX_HOME", filepath.Join(dir, ".codex"))
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")

	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[fleet]\nshare_quotas = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setConst(t, &ConfigFile, cfgPath)

	cachePath := filepath.Join(dir, "quota-cache.json")
	setConst(t, &quotaCachePath, func() string { return cachePath })
	statusPath := filepath.Join(dir, "provider-status.json")
	setConst(t, &providerStatusCachePath, func() string { return statusPath })

	now := int64(1797295000)
	setConst(t, &nowFn, func() float64 { return float64(now) })

	// Disable default status providers and stub HTTP so quota-only unit tests
	// (including --refresh) never make live external HTTP requests.
	setConst(t, &DefaultStatusProviders, nil)
	setConst(t, &providerStatusHTTPDo, func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected provider status HTTP request in unit test: " + req.URL.String())
	})

	var mu sync.Mutex
	localLimitsCalls := 0
	setConst(t, &quotaLoadLocalLimits, func() map[string]LocalLimit {
		mu.Lock()
		localLimitsCalls++
		mu.Unlock()
		return map[string]LocalLimit{
			"codex|5h":                     {Provider: "codex", Plan: "prolite", Name: "5h", UsedPct: 10, RemPct: 90, ResetsAt: now + 3600},
			"copilot|premium_interactions": {Provider: "copilot", Name: "premium_interactions", UsedPct: 25, RemPct: 75, ResetsAt: now + 7200},
		}
	})

	// Populate fresh cache for all default providers (including 0-window claude).
	freshAccounts := map[string]*AccountQuota{
		"agy":         {Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now - 10, Windows: []QuotaWindow{{Name: "5h", Remaining: 80}}},
		"claude":      {Name: "claude", Provider: "claude", Status: "info", Source: "live", FetchedAt: now - 10},
		"codex":       {Name: "codex", Provider: "codex", Status: "ok", Source: "live", FetchedAt: now - 10, Windows: []QuotaWindow{{Name: "5h", Remaining: 90}}},
		"grok":        {Name: "grok", Provider: "grok", Status: "ok", Source: "live", FetchedAt: now - 10, Windows: []QuotaWindow{{Name: "weekly", Remaining: 70}}},
		"copilot":     {Name: "copilot", Provider: "copilot", Status: "unlimited", Source: "live", FetchedAt: now - 10, Windows: []QuotaWindow{{Name: "chat", Unlimited: true}}},
		"opencode-go": {Name: "opencode-go", Provider: "opencode-go", Status: "ok", Source: "live", FetchedAt: now - 10, Windows: []QuotaWindow{{Name: "5h", Remaining: 85}}},
	}
	saveQuotaCache(cachePath, &QuotaCache{
		Accounts:      freshAccounts,
		PeerCheckedAt: map[string]int64{"claude": now - 10},
	})

	// 1. Warm cache-hit "quota --json" must NOT invoke LocalLimits/usage scan.
	outBuf, errBuf := captureOutput(t)
	if code := run([]string{"quota", "--json"}); code != 0 {
		t.Fatalf("quota --json failed: %d (%s)", code, errBuf.String())
	}
	assertEq(t, localLimitsCalls, 0)
	var cachedRep QuotaReport
	if err := json.Unmarshal(outBuf.Bytes(), &cachedRep); err != nil {
		t.Fatalf("unmarshal cache-hit report: %v", err)
	}
	assertEq(t, len(cachedRep.Accounts), len(DefaultQuotaProviders))

	// 2. "--cached --json" must NOT invoke LocalLimits.
	outBuf.Reset()
	if code := run([]string{"quota", "--cached", "--json"}); code != 0 {
		t.Fatalf("quota --cached --json failed: %d (%s)", code, errBuf.String())
	}
	assertEq(t, localLimitsCalls, 0)

	// 3. "--refresh --provider claude --json" (no codex/copilot) must NOT invoke LocalLimits.
	setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, name string, _ ...string) (string, error) {
		switch name {
		case "claude":
			return `{"loggedIn":true,"email":"claude@example.com","planTier":"free"}`, nil
		case "gh":
			return `{"login":"octocat","copilot_plan":"enterprise","quota_snapshots":{"chat":{"percent_remaining":100,"unlimited":true}}}`, nil
		default:
			return "", errors.New("unexpected cmd: " + name)
		}
	})
	outBuf.Reset()
	if code := run([]string{"quota", "--refresh", "--provider", "claude", "--json"}); code != 0 {
		t.Fatalf("quota --refresh --provider claude failed: %d (%s)", code, errBuf.String())
	}
	assertEq(t, localLimitsCalls, 0)

	// 4. "--refresh --provider codex,copilot --json" when live probes succeed must NOT invoke LocalLimits.
	setConst(t, &quotaCodexRPC, func(string) ([]byte, error) {
		return []byte(`{"id":2,"result":{"accountId":"acct-1","rateLimitsByLimitId":{"codex":{"limitId":"codex","planType":"pro","primary":{"usedPercent":15,"windowDurationMins":300,"resetsAt":1797300000}}}}}`), nil
	})
	outBuf.Reset()
	if code := run([]string{"quota", "--refresh", "--provider", "codex,copilot", "--json"}); code != 0 {
		t.Fatalf("quota --refresh --provider codex,copilot failed: %d (%s)", code, errBuf.String())
	}
	assertEq(t, localLimitsCalls, 0)

	// 5. "--refresh --provider codex,copilot --json" when live probes fail falls back to LocalLimits
	// and loads it exactly once across concurrent provider goroutines.
	setConst(t, &quotaCodexRPC, func(string) ([]byte, error) { return nil, errors.New("rpc down") })
	setConst(t, &quotaCodexOAuthAPI, func(string, string) ([]byte, error) { return nil, errors.New("oauth down") })
	setConst(t, &quotaRunCmd, func(_ time.Duration, _ []string, name string, _ ...string) (string, error) {
		return "", errors.New(name + " offline")
	})
	outBuf.Reset()
	if code := run([]string{"quota", "--refresh", "--provider", "codex,copilot", "--json"}); code != 0 {
		t.Fatalf("quota --refresh fallback failed: %d (%s)", code, errBuf.String())
	}
	assertEq(t, localLimitsCalls, 1)

	var fallbackRep QuotaReport
	if err := json.Unmarshal(outBuf.Bytes(), &fallbackRep); err != nil {
		t.Fatalf("unmarshal fallback report: %v", err)
	}
	assertEq(t, len(fallbackRep.Accounts), 2)
	for _, a := range fallbackRep.Accounts {
		assertEq(t, a.Source, "local-log")
	}
}
