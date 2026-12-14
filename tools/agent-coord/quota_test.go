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
