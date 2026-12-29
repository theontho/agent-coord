package meter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func floatPtr(v float64) *float64 { return &v }

func TestFleetDiscoverHosts(t *testing.T) {
	savedHost := fleetHostnameFn
	t.Cleanup(func() { fleetHostnameFn = savedHost })
	fleetHostnameFn = func() (string, error) { return "mahyar-pro-14.local", nil }

	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, ".config"))
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")

	// No config and no explicit hosts -> ["local"].
	got := DiscoverFleetHosts(nil, "")
	if len(got) != 1 || got[0] != "local" {
		t.Fatalf("empty discovery = %v, want [local]", got)
	}

	// Explicit --hosts: trims, normalizes local aliases & hostname, deduplicates.
	got = DiscoverFleetHosts(nil, " mahyar-pro-14.local, lin-big-omarchy , localhost, LIN-BIG-OMARCHY, lin-omarchy, 127.0.0.1, mahyar-pro-14 ")
	want := []string{"local", "lin-big-omarchy", "lin-omarchy"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("explicit discovery = %v, want %v", got, want)
	}

	// Explicit without local preserves caller's remote-only selection.
	got = DiscoverFleetHosts(nil, "lin-big-omarchy,lin-omarchy")
	want = []string{"lin-big-omarchy", "lin-omarchy"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("remote-only explicit = %v, want %v", got, want)
	}

	// Config: [fleet] hosts = [...] auto-prepends local.
	cfgPath := filepath.Join(tmp, ".config", "agent-coord", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`
[fleet]
hosts = ["lin-big-omarchy", "lin-omarchy"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got = DiscoverFleetHosts(nil, "")
	want = []string{"local", "lin-big-omarchy", "lin-omarchy"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("[fleet] config = %v, want %v", got, want)
	}

	// Config: [fleet] include_local = false omits local.
	if err := os.WriteFile(cfgPath, []byte(`
[fleet]
include_local = false
peers = ["lin-big-omarchy", "lin-omarchy"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got = DiscoverFleetHosts(nil, "")
	want = []string{"lin-big-omarchy", "lin-omarchy"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("[fleet] include_local=false = %v, want %v", got, want)
	}

	// Config: top-level hosts = [...]
	if err := os.WriteFile(cfgPath, []byte(`
hosts = ["mahyar-pro-14", "lin-omarchy"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got = DiscoverFleetHosts(nil, "")
	want = []string{"local", "lin-omarchy"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("top-level hosts = %v, want %v", got, want)
	}

	// Config: [hosts.<name>] subtables with enabled=false and ssh override.
	if err := os.WriteFile(cfgPath, []byte(`
[hosts.lin-big-omarchy]
enabled = true

[hosts.winbox]
enabled = false

[hosts.omarchy]
ssh = "mac@lin-omarchy"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got = DiscoverFleetHosts(nil, "")
	want = []string{"local", "lin-big-omarchy", "mac@lin-omarchy"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("[hosts.<name>] = %v, want %v", got, want)
	}

	// Env var overrides config when explicit is empty.
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "lin-omarchy")
	got = DiscoverFleetHosts(nil, "")
	want = []string{"local", "lin-omarchy"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("env discovery = %v, want %v", got, want)
	}

	if !HasRemoteFleetHosts(got) {
		t.Fatalf("expected HasRemoteFleetHosts(%v) = true", got)
	}
	if HasRemoteFleetHosts([]string{"local"}) {
		t.Fatalf("expected HasRemoteFleetHosts([local]) = false")
	}
}

func TestFleetCollectAndMerge(t *testing.T) {
	savedHost := fleetHostnameFn
	savedSSH := fleetSSHRunFn
	savedLocal := fleetLocalCollectFn
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		fleetSSHRunFn = savedSSH
		fleetLocalCollectFn = savedLocal
	})

	fleetHostnameFn = func() (string, error) { return "mahyar-pro-14.local", nil }

	now := int64(1797222000)

	// Local host fixture.
	fleetLocalCollectFn = func(_ context.Context, _ *ElasticConfig, _ FleetOptions, ts int64) fleetHostResult {
		localUsage := UsageReport{
			SinceSec: 7 * 86400,
			By:       "agent",
			Rows: []UsageRow{
				{Key: "claude", Input: 1000, Output: 500, CacheRead: 8000, CacheWrite: 500, Reasoning: 100, Total: 10000, Turns: 10, Cost: floatPtr(1.50)},
				{Key: "agy", Input: 2000, Output: 1000, Total: 3000, Turns: 4, Unpriced: true},
			},
			Totals:         UsageRow{Key: "total", Input: 3000, Output: 1500, CacheRead: 8000, CacheWrite: 500, Reasoning: 100, Total: 13000, Turns: 14, Cost: floatPtr(1.50), Unpriced: true},
			UnpricedModels: []string{"gemini-4-neon"},
		}
		return fleetHostResult{
			summary: FleetHostSummary{
				Host:            "mahyar-pro-14",
				Local:           true,
				Online:          true,
				LatencyMS:       5,
				ActiveSessions:  1,
				WorkingSessions: 1,
				TotalTokens:     13000,
				TotalTurns:      14,
				TotalCost:       floatPtr(1.50),
				CapacityCores:   10,
				FreeCores:       6.5,
				CapacityMem:     32 * GiB,
				FreeMem:         18 * GiB,
				FetchedAt:       ts,
			},
			usage: &localUsage,
			daily: []UsageRow{
				{Key: "2026-12-12", Input: 1000, Total: 5000, Turns: 5, Cost: floatPtr(0.50)},
				{Key: "2026-12-13", Input: 2000, Total: 8000, Turns: 9, Cost: floatPtr(1.00)},
			},
			repos: []UsageRow{
				{Key: "agent-coord", Input: 1000, Total: 8000, Turns: 8, Cost: floatPtr(1.00)},
				{Key: "primed-studio", Input: 500, Total: 5000, Turns: 6, Cost: floatPtr(0.50)},
			},
			live: []FleetLiveSession{
				{
					Host: "mahyar-pro-14",
					LiveAgentSession: LiveAgentSession{
						Kind: "claude", Session: "s-local-work", Repo: "agent-coord",
						State: "working", LastTS: ts - 5, Usage: TokenUsage{Input: 200, Output: 300},
					},
				},
				{
					Host: "mahyar-pro-14",
					LiveAgentSession: LiveAgentSession{
						Kind: "codex", Session: "s-local-recent", Repo: "bedside",
						State: "recent", LastTS: ts - 900, Usage: TokenUsage{Input: 9000, Output: 1000},
					},
				},
			},
			quotas: []AccountQuota{
				{
					Name: "claude", Provider: "claude", Account: "claude@hmmfn.com",
					Plan: "max_20x", Status: "ok", Source: "cached", FetchedAt: ts - 100,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 72.0, Used: 28.0}},
				},
				{
					Name: "agy", Provider: "agy", Account: "agy@hmmfn.com", Status: "unavailable", Source: "cached",
					FetchedAt: ts - 10, Error: "agy usage failed",
				},
			},
		}
	}

	// Track SSH calls per host to confirm ONE batched invocation per remote host.
	var sshCallsMu sync.Mutex
	sshCalls := map[string]int{}

	fleetSSHRunFn = func(_ context.Context, host string, args ...string) ([]byte, error) {
		sshCallsMu.Lock()
		sshCalls[host]++
		sshCallsMu.Unlock()

		switch host {
		case "lin-big-omarchy":
			payload := map[string]any{
				"status": map[string]any{
					"capacity": map[string]any{"cores": 12.0, "mem": float64(64 * GiB)},
					"free":     map[string]any{"cores": 8.0, "mem": float64(48 * GiB)},
				},
				"usage": UsageReport{
					SinceSec: 7 * 86400,
					By:       "agent",
					Rows: []UsageRow{
						{Key: "claude", Input: 5000, Output: 2500, CacheRead: 40000, CacheWrite: 2500, Reasoning: 400, Total: 50000, Turns: 40, Cost: floatPtr(6.25)},
						{Key: "codex", Input: 4000, Output: 2000, Total: 6000, Turns: 12, Cost: floatPtr(0.75)},
					},
					Totals:         UsageRow{Key: "total", Input: 9000, Output: 4500, CacheRead: 40000, CacheWrite: 2500, Reasoning: 400, Total: 56000, Turns: 52, Cost: floatPtr(7.00)},
					UnpricedModels: []string{"custom-local-llm"},
					Live: []LiveAgentSession{
						{Kind: "claude", Session: "s-big-work", Repo: "primed-studio", State: "working", LastTS: now - 2, Usage: TokenUsage{Input: 4000, Output: 1000}},
						{Kind: "codex", Session: "s-big-idle", Repo: "primed-studio", State: "idle", LastTS: now - 120, Usage: TokenUsage{Input: 3000, Output: 500}},
					},
				},
				"daily": UsageReport{
					By: "day",
					Rows: []UsageRow{
						{Key: "2026-12-13", Input: 5000, Total: 30000, Turns: 22, Cost: floatPtr(3.50)},
						{Key: "2026-12-14", Input: 4000, Total: 26000, Turns: 30, Cost: floatPtr(3.50)},
					},
				},
				"repos": UsageReport{
					By: "repo",
					Rows: []UsageRow{
						{Key: "primed-studio", Input: 9000, Total: 56000, Turns: 52, Cost: floatPtr(7.00)},
					},
				},
				"quotas": QuotaReport{
					FetchedAt: now,
					Accounts: []AccountQuota{
						// Fresher non-error claude for same account -> should beat local!
						{
							Name: "claude", Provider: "claude", Account: "claude@hmmfn.com",
							Plan: "max_20x", Status: "ok", Source: "live", FetchedAt: now - 20,
							Windows: []QuotaWindow{{Name: "weekly", Remaining: 70.0, Used: 30.0}},
						},
						// Healthy agy (older FetchedAt than local error) -> must STILL beat local error!
						{
							Name: "agy", Provider: "agy", Account: "agy@hmmfn.com", Status: "ok", Source: "cached",
							FetchedAt: now - 200,
							Windows:   []QuotaWindow{{Name: "weekly", Remaining: 88.0, Used: 12.0}},
						},
						// Distinct codex account on remote.
						{
							Name: "codex", Provider: "codex", Account: "remote-acct",
							Plan: "pro", Status: "ok", Source: "cached", FetchedAt: now - 50,
							Windows: []QuotaWindow{{Name: "weekly", Remaining: 90.0, Used: 10.0}},
						},
					},
				},
			}
			return json.Marshal(payload)
		case "lin-omarchy":
			return nil, errors.New("ssh: connect to host lin-omarchy port 22: No route to host")
		default:
			return nil, errors.New("unexpected host: " + host)
		}
	}

	snap := CollectFleet(context.Background(), nil, FleetOptions{
		ExplicitHosts: "local,lin-big-omarchy,lin-omarchy",
		SinceSec:      7 * 86400,
		By:            "agent",
		Now:           now,
	})

	// Confirm exactly 1 SSH call per remote host (never 4, never for local).
	if sshCalls["lin-big-omarchy"] != 1 || sshCalls["lin-omarchy"] != 1 || sshCalls["local"] != 0 {
		t.Fatalf("unexpected ssh call counts: %v", sshCalls)
	}

	// Confirm hosts order & online/offline status.
	if len(snap.Hosts) != 3 {
		t.Fatalf("len(Hosts) = %d, want 3", len(snap.Hosts))
	}
	if !snap.Hosts[0].Local || !snap.Hosts[0].Online || snap.Hosts[0].Host != "mahyar-pro-14" {
		t.Fatalf("host[0] = %+v", snap.Hosts[0])
	}
	if snap.Hosts[1].Host != "lin-big-omarchy" || !snap.Hosts[1].Online || snap.Hosts[1].ActiveSessions != 2 || snap.Hosts[1].WorkingSessions != 1 {
		t.Fatalf("host[1] = %+v", snap.Hosts[1])
	}
	if snap.Hosts[1].CapacityCores != 12 || snap.Hosts[1].FreeCores != 8 || snap.Hosts[1].FreeMem != 48*GiB {
		t.Fatalf("host[1] capacity = %+v", snap.Hosts[1])
	}
	if snap.Hosts[2].Host != "lin-omarchy" || snap.Hosts[2].Online || !strings.Contains(snap.Hosts[2].Error, "No route to host") {
		t.Fatalf("host[2] = %+v", snap.Hosts[2])
	}

	// Merged Usage: claude (60000) > codex (6000) > agy (3000), sorted by Total desc.
	if len(snap.Usage.Rows) != 3 {
		t.Fatalf("len(Usage.Rows) = %d, want 3", len(snap.Usage.Rows))
	}
	if snap.Usage.Rows[0].Key != "claude" || snap.Usage.Rows[0].Total != 60000 || snap.Usage.Rows[0].Turns != 50 || snap.Usage.Rows[0].Reasoning != 500 {
		t.Fatalf("rows[0] = %+v", snap.Usage.Rows[0])
	}
	if snap.Usage.Rows[0].Cost == nil || *snap.Usage.Rows[0].Cost != 7.75 {
		t.Fatalf("claude merged cost = %v, want 7.75", snap.Usage.Rows[0].Cost)
	}
	if snap.Usage.Rows[1].Key != "codex" || snap.Usage.Rows[1].Total != 6000 {
		t.Fatalf("rows[1] = %+v", snap.Usage.Rows[1])
	}
	if snap.Usage.Rows[2].Key != "agy" || snap.Usage.Rows[2].Total != 3000 || !snap.Usage.Rows[2].Unpriced {
		t.Fatalf("rows[2] = %+v", snap.Usage.Rows[2])
	}
	if snap.Usage.Totals.Total != 69000 || snap.Usage.Totals.Turns != 66 || !snap.Usage.Totals.Unpriced {
		t.Fatalf("totals = %+v", snap.Usage.Totals)
	}
	if snap.Usage.Totals.Cost == nil || *snap.Usage.Totals.Cost != 8.50 {
		t.Fatalf("total cost = %v, want 8.50", snap.Usage.Totals.Cost)
	}
	wantUnpriced := "custom-local-llm,gemini-4-neon"
	if strings.Join(snap.Usage.UnpricedModels, ",") != wantUnpriced {
		t.Fatalf("UnpricedModels = %v, want %s", snap.Usage.UnpricedModels, wantUnpriced)
	}

	// Merged Daily: chronological 2026-12-12 (5000), 2026-12-13 (38000), 2026-12-14 (26000).
	if len(snap.Daily) != 3 {
		t.Fatalf("len(Daily) = %d, want 3", len(snap.Daily))
	}
	if snap.Daily[0].Key != "2026-12-12" || snap.Daily[1].Key != "2026-12-13" || snap.Daily[1].Total != 38000 || snap.Daily[2].Key != "2026-12-14" {
		t.Fatalf("Daily = %+v", snap.Daily)
	}

	// Merged ByRepo: primed-studio (5000+56000=61000) > agent-coord (8000).
	if len(snap.ByRepo) != 2 || snap.ByRepo[0].Key != "primed-studio" || snap.ByRepo[0].Total != 61000 || snap.ByRepo[1].Key != "agent-coord" {
		t.Fatalf("ByRepo = %+v", snap.ByRepo)
	}

	// Merged Live: working (5000 > 500) > idle (3500) > recent (10000).
	if len(snap.Live) != 4 {
		t.Fatalf("len(Live) = %d, want 4", len(snap.Live))
	}
	gotOrder := []string{snap.Live[0].Session, snap.Live[1].Session, snap.Live[2].Session, snap.Live[3].Session}
	wantOrder := []string{"s-big-work", "s-local-work", "s-big-idle", "s-local-recent"}
	if strings.Join(gotOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("live order = %v, want %v", gotOrder, wantOrder)
	}
	if snap.Live[0].Host != "lin-big-omarchy" || snap.Live[1].Host != "mahyar-pro-14" {
		t.Fatalf("live hosts = %q, %q", snap.Live[0].Host, snap.Live[1].Host)
	}

	// Merged Quotas: agy (healthy from lin-big-omarchy beats local error), claude (fresher from lin-big-omarchy), codex.
	if len(snap.Quotas) != 3 {
		t.Fatalf("len(Quotas) = %d, want 3 (%+v)", len(snap.Quotas), snap.Quotas)
	}
	qByProv := map[string]AccountQuota{}
	for _, q := range snap.Quotas {
		qByProv[q.Provider] = q
	}
	if qByProv["agy"].Status != "ok" || qByProv["agy"].Source != "cached@lin-big-omarchy" {
		t.Fatalf("merged agy quota = %+v", qByProv["agy"])
	}
	if qByProv["claude"].Source != "live@lin-big-omarchy" || qByProv["claude"].Windows[0].Remaining != 70.0 {
		t.Fatalf("merged claude quota = %+v", qByProv["claude"])
	}
	if qByProv["codex"].Source != "cached@lin-big-omarchy" || qByProv["codex"].Account != "remote-acct" {
		t.Fatalf("merged codex quota = %+v", qByProv["codex"])
	}
}

func TestFleetQuotaDedupeLocalTieBreak(t *testing.T) {
	t.Parallel()
	now := int64(1797222000)
	merged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{
				{Name: "claude", Provider: "claude", Account: "a@b.com", Status: "ok", Source: "cached", FetchedAt: now, Windows: []QuotaWindow{{Name: "weekly", Remaining: 50}}},
			},
		},
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{
				{Name: "claude", Provider: "claude", Account: "a@b.com", Status: "ok", Source: "cached", FetchedAt: now, Windows: []QuotaWindow{{Name: "weekly", Remaining: 50}}},
			},
		},
	})
	if len(merged) != 1 {
		t.Fatalf("len = %d, want 1", len(merged))
	}
	// Exact FetchedAt tie prefers local and leaves Source unannotated.
	if merged[0].Source != "cached" {
		t.Fatalf("expected local winner with unannotated source, got %q", merged[0].Source)
	}
}

func TestFleetQuotaDoesNotDeduplicateEmptyAccount(t *testing.T) {
	t.Parallel()
	now := int64(1797222000)
	merged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{
				{Name: "agy", Provider: "agy", Account: "", Status: "ok", Source: "agy usage", FetchedAt: now, Windows: []QuotaWindow{{Name: "weekly", Remaining: 80}}},
				{Name: "grok-work", Provider: "grok", Account: "", Status: "ok", Source: "grok api", FetchedAt: now, Windows: []QuotaWindow{{Name: "daily", Remaining: 70}}},
				{Name: "grok-personal", Provider: "grok", Account: "", Status: "ok", Source: "grok api", FetchedAt: now, Windows: []QuotaWindow{{Name: "daily", Remaining: 90}}},
			},
		},
		{
			host: "lin-big-omarchy", local: false,
			quotas: []AccountQuota{
				{Name: "agy", Provider: "agy", Account: "", Status: "ok", Source: "agy usage", FetchedAt: now - 10, Windows: []QuotaWindow{{Name: "weekly", Remaining: 50}}},
				{Name: "grok-work", Provider: "grok", Account: "", Status: "ok", Source: "grok api", FetchedAt: now - 10, Windows: []QuotaWindow{{Name: "daily", Remaining: 40}}},
			},
		},
	})
	if len(merged) != 5 {
		t.Fatalf("len(merged) = %d, want 5 (empty accounts must not collapse): %+v", len(merged), merged)
	}
	seenSources := map[string]int{}
	for _, q := range merged {
		seenSources[q.Provider+":"+q.Name+":"+q.Source]++
	}
	for _, want := range []string{
		"agy:agy:agy usage",
		"agy:agy:agy usage@lin-big-omarchy",
		"grok:grok-work:grok api",
		"grok:grok-work:grok api@lin-big-omarchy",
		"grok:grok-personal:grok api",
	} {
		if seenSources[want] != 1 {
			t.Fatalf("missing expected quota %q in %+v", want, seenSources)
		}
	}
}

func TestCmdUsageRejectsUnsupportedFleetCombinations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		argv    []string
		wantSub string
	}{
		{"by pr", []string{"usage", "--hosts", "local", "--by", "pr"}, "--by pr"},
		{"sessions", []string{"usage", "--hosts", "local", "--sessions"}, "--sessions"},
		{"storage", []string{"usage", "--hosts", "local", "--storage"}, "--storage"},
		{"bedside", []string{"usage", "--hosts", "local", "--bedside"}, "--bedside"},
		{"live", []string{"usage", "--hosts", "local", "--live"}, "--live"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, err := parseArgs(tc.argv)
			if err != nil {
				t.Fatalf("parseArgs(%v): %v", tc.argv, err)
			}
			err = cmdUsage(a)
			if err == nil {
				t.Fatalf("expected error for %v, got nil", tc.argv)
			}
			if !strings.Contains(err.Error(), tc.wantSub) || !strings.Contains(err.Error(), "--hosts") {
				t.Fatalf("error %q missing %q or --hosts", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestFleetTimeoutDoesNotStall(t *testing.T) {
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })

	fleetSSHRunFn = func(ctx context.Context, host string, _ ...string) ([]byte, error) {
		if host == "sleepy-laptop" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []byte(`{"status":{"capacity":{"cores":8,"mem":17179869184},"free":{"cores":4,"mem":8589934592}},"usage":{"since_seconds":604800,"by":"agent","rows":[{"key":"claude","input":100,"total":100,"turns":1}],"totals":{"key":"total","input":100,"total":100,"turns":1}},"daily":null,"repos":null,"quotas":null}`), nil
	}

	start := time.Now()
	snap := CollectFleet(context.Background(), nil, FleetOptions{
		ExplicitHosts: "fast-box,sleepy-laptop",
		Timeout:       120 * time.Millisecond,
		Now:           1797222000,
	})
	elapsed := time.Since(start)
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("CollectFleet took %v, expected prompt per-host timeout", elapsed)
	}
	if len(snap.Hosts) != 2 {
		t.Fatalf("len(Hosts) = %d, want 2", len(snap.Hosts))
	}
	if !snap.Hosts[0].Online || snap.Hosts[0].Host != "fast-box" {
		t.Fatalf("fast-box = %+v", snap.Hosts[0])
	}
	if snap.Hosts[1].Online || snap.Hosts[1].Host != "sleepy-laptop" || !strings.Contains(snap.Hosts[1].Error, "deadline") {
		t.Fatalf("sleepy-laptop = %+v", snap.Hosts[1])
	}
	if snap.Usage.Totals.Total != 100 {
		t.Fatalf("fast-box usage lost: %+v", snap.Usage)
	}
}

func TestFleetPartialRemoteFailureAndBanner(t *testing.T) {
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })

	fleetSSHRunFn = func(_ context.Context, host string, _ ...string) ([]byte, error) {
		switch host {
		case "noisy-host":
			// Shell login banner before JSON + partial nulls (daemon down, no quotas).
			return []byte("Welcome to Linux!\n" + `{"status":null,"usage":{"since_seconds":604800,"by":"agent","rows":[{"key":"pi","input":500,"total":500,"turns":2}],"totals":{"key":"total","input":500,"total":500,"turns":2}},"daily":null,"repos":null,"quotas":null}`), nil
		case "empty-host":
			return []byte(`{"status":null,"usage":null,"daily":null,"repos":null,"quotas":null}`), nil
		}
		return nil, errors.New("unexpected")
	}

	snap := CollectFleet(context.Background(), nil, FleetOptions{
		ExplicitHosts: "noisy-host,empty-host",
		Now:           1797222000,
	})
	if !snap.Hosts[0].Online || snap.Hosts[0].TotalTokens != 500 {
		t.Fatalf("noisy-host = %+v", snap.Hosts[0])
	}
	if snap.Hosts[1].Online || snap.Hosts[1].Error == "" {
		t.Fatalf("empty-host should be offline with error: %+v", snap.Hosts[1])
	}
}

func TestFleetCacheTTLAndInvalidate(t *testing.T) {
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })

	var calls atomic.Int32
	fleetSSHRunFn = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		n := calls.Add(1)
		return json.Marshal(map[string]any{
			"status": nil,
			"usage": UsageReport{
				SinceSec: 7 * 86400,
				By:       "agent",
				Rows:     []UsageRow{{Key: "claude", Input: int64(n * 100), Total: int64(n * 100), Turns: int64(n)}},
				Totals:   UsageRow{Key: "total", Input: int64(n * 100), Total: int64(n * 100), Turns: int64(n)},
			},
			"daily":  nil,
			"repos":  nil,
			"quotas": nil,
		})
	}

	fc := NewFleetCache(30 * time.Second)
	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC)
	fc.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	opts := FleetOptions{ExplicitHosts: "lin-big-omarchy", SinceSec: 7 * 86400, By: "agent", Now: 1797222000}

	if _, ok := fc.Peek(nil, opts); ok {
		t.Fatal("expected cold Peek miss")
	}

	s1 := fc.Get(context.Background(), nil, opts)
	if calls.Load() != 1 || s1.Usage.Totals.Total != 100 {
		t.Fatalf("first Get: calls=%d total=%d", calls.Load(), s1.Usage.Totals.Total)
	}

	// Within TTL: Peek and Get hit cache with zero extra SSH calls.
	if p, ok := fc.Peek(nil, opts); !ok || p.Usage.Totals.Total != 100 {
		t.Fatalf("warm Peek: ok=%v total=%d", ok, p.Usage.Totals.Total)
	}
	s2 := fc.Get(context.Background(), nil, opts)
	if calls.Load() != 1 || s2.Usage.Totals.Total != 100 {
		t.Fatalf("cached Get: calls=%d total=%d", calls.Load(), s2.Usage.Totals.Total)
	}

	// Different window uses a separate cache key.
	opts30d := opts
	opts30d.SinceSec = 30 * 86400
	_ = fc.Get(context.Background(), nil, opts30d)
	if calls.Load() != 2 {
		t.Fatalf("distinct key Get: calls=%d, want 2", calls.Load())
	}

	// Manual Invalidate forces re-fetch on next Get.
	fc.Invalidate()
	if _, ok := fc.Peek(nil, opts); ok {
		t.Fatal("expected Peek miss after Invalidate")
	}
	s3 := fc.Get(context.Background(), nil, opts)
	if calls.Load() != 3 || s3.Usage.Totals.Total != 300 {
		t.Fatalf("post-Invalidate Get: calls=%d total=%d", calls.Load(), s3.Usage.Totals.Total)
	}

	// Advance clock past TTL -> expires automatically.
	clockMu.Lock()
	curTime = curTime.Add(31 * time.Second)
	clockMu.Unlock()
	if _, ok := fc.Peek(nil, opts); ok {
		t.Fatal("expected Peek miss after TTL expiry")
	}
	s4 := fc.Get(context.Background(), nil, opts)
	if calls.Load() != 4 || s4.Usage.Totals.Total != 400 {
		t.Fatalf("post-TTL Get: calls=%d total=%d", calls.Load(), s4.Usage.Totals.Total)
	}

	// Concurrent Get + Invalidate race test.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%3 == 0 {
				fc.Invalidate()
			}
			_ = fc.Get(context.Background(), nil, opts)
		}(i)
	}
	wg.Wait()
}

func TestFleetFormatters(t *testing.T) {
	t.Parallel()
	snap := FleetSnapshot{
		By: "agent",
		Hosts: []FleetHostSummary{
			{Host: "mahyar-pro-14", Local: true, Online: true, ActiveSessions: 2, TotalTokens: 1_500_000, TotalTurns: 40, TotalCost: floatPtr(12.34), CapacityCores: 10, FreeCores: 5.5, CapacityMem: 32 * GiB, FreeMem: 16 * GiB, LatencyMS: 8},
			{Host: "lin-big-omarchy", Online: true, ActiveSessions: 0, TotalTokens: 9_900_000_000, TotalTurns: 53856, TotalCost: floatPtr(3758.97), CapacityCores: 12, FreeCores: 6.8, CapacityMem: 64 * GiB, FreeMem: 50 * GiB, LatencyMS: 470},
			{Host: "lin-omarchy", Online: false, Error: "connection refused", LatencyMS: 3002},
		},
		Usage: UsageReport{
			By: "agent",
			Rows: []UsageRow{
				{Key: "claude", Input: 100000, Output: 50000, CacheRead: 9_800_000_000, CacheWrite: 100000, Total: 9_800_250_000, Turns: 53856, Cost: floatPtr(3771.31)},
				{Key: "agy", Input: 1_500_000, Total: 1_500_000, Turns: 40, Unpriced: true},
			},
			Totals:         UsageRow{Key: "total", Input: 1_600_000, Output: 50000, CacheRead: 9_800_000_000, CacheWrite: 100000, Total: 9_801_750_000, Turns: 53896, Cost: floatPtr(3771.31), Unpriced: true},
			UnpricedModels: []string{"gemini-4-neon"},
		},
	}

	fullStrip := FormatFleetHostStrip(snap, 0)
	wantStrip := "mahyar-pro-14 — 2 │ lin-big-omarchy — 0 │ lin-omarchy — off"
	if fullStrip != wantStrip {
		t.Fatalf("fullStrip = %q, want %q", fullStrip, wantStrip)
	}

	// Narrow width collapses trailing hosts into +N without exceeding maxW runes.
	narrow := FormatFleetHostStrip(snap, 46)
	if utf8.RuneCountInString(narrow) > 46 {
		t.Fatalf("narrow strip exceeded 46 runes (%d): %q", utf8.RuneCountInString(narrow), narrow)
	}
	if !strings.Contains(narrow, "+1") && !strings.Contains(narrow, "+2") {
		t.Fatalf("expected collapsed +N suffix in narrow strip, got %q", narrow)
	}

	// Ultra-narrow width still respects maxW runes.
	tiny := FormatFleetHostStrip(snap, 12)
	if utf8.RuneCountInString(tiny) > 12 {
		t.Fatalf("tiny strip exceeded 12 runes (%d): %q", utf8.RuneCountInString(tiny), tiny)
	}

	// Full table contains host strip, online/offline rows, usage table, totals, unpriced note.
	table := FormatFleetUsageTable(snap)
	for _, needle := range []string{
		"fleet (2/3 online):",
		"mahyar-pro-14 *",
		"lin-big-omarchy",
		"lin-omarchy",
		"offline",
		"connection refused",
		"AGENT",
		"claude",
		"$3771.31",
		"TOTAL",
		"unpriced models",
		"gemini-4-neon",
	} {
		if !strings.Contains(table, needle) {
			t.Errorf("FormatFleetUsageTable missing %q\n%s", needle, table)
		}
	}
}

func TestFleetBuildRemoteScript(t *testing.T) {
	t.Parallel()
	s := buildFleetRemoteScript(7*86400, "agent", "claude", true)
	for _, want := range []string{
		`PATH="$HOME/.local/bin:$PATH"`,
		`agent-coord status --json`,
		`agent-coord usage --local --agent 'claude' --live --since '7d' --by 'agent' --json`,
		`agent-coord usage --local --agent 'claude' --since '30d' --by 'day' --json`,
		`agent-coord usage --local --agent 'claude' --since '7d' --by 'repo' --json`,
		`agent-coord quota --cached --json`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("remote script missing %q\nscript: %s", want, s)
		}
	}

	// Grouping by repo reuses $us for $rp to avoid redundant remote invocation.
	sRepo := buildFleetRemoteScript(7*86400, "repo", "", false)
	if !strings.Contains(sRepo, `rp="$us"`) {
		t.Errorf("expected repo grouping to reuse $us, got: %s", sRepo)
	}

	// Grouping by 30d day reuses $us for $dy.
	sDay := buildFleetRemoteScript(30*86400, "day", "", false)
	if !strings.Contains(sDay, `dy="$us"`) {
		t.Errorf("expected 30d day grouping to reuse $us, got: %s", sDay)
	}
}

func TestFleetCollectLocalHost(t *testing.T) {
	savedHost := fleetHostnameFn
	savedCall := callFn
	savedQuotaCache := quotaCachePath
	t.Cleanup(func() {
		fleetHostnameFn = savedHost
		callFn = savedCall
		quotaCachePath = savedQuotaCache
	})

	fleetHostnameFn = func() (string, error) { return "mahyar-pro-14.local", nil }
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, ".config"))
	t.Setenv("AGENT_COORD_CONFIG", "")
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	setConst(t, &StateFile, filepath.Join(tmp, "state", "state.json"))

	// Seed a cached quota file so collectLocalFleetHost picks it up without probing network.
	qPath := filepath.Join(tmp, "state", "quota-cache.json")
	quotaCachePath = func() string { return qPath }
	now := int64(1797222000)
	saveQuotaCache(qPath, &QuotaCache{
		Accounts: map[string]*AccountQuota{
			"claude": {
				Name: "claude", Provider: "claude", Account: "test@example.com",
				Plan: "max_20x", Status: "ok", Source: "cached", FetchedAt: now - 30,
				Windows: []QuotaWindow{{Name: "weekly", Remaining: 80, Used: 20}},
			},
		},
	})

	callFn = func(req map[string]any, _ string, _ float64) (map[string]any, error) {
		if req["op"] == "status" {
			return map[string]any{
				"capacity": map[string]any{"cores": 10.0, "mem": float64(32 * GiB)},
				"free":     map[string]any{"cores": 6.0, "mem": float64(20 * GiB)},
			}, nil
		}
		return nil, errors.New("unexpected op")
	}

	// Build a tracker with pre-seeded buckets & live file in tmp.
	tr := newUsageTracker(UsageOptions{
		StatePath: filepath.Join(tmp, "state", "usage.json"),
		HomeDir:   tmp,
	})
	tr.ensureLoaded()
	tr.state.Buckets["b1"] = &UsageBucket{
		TS:    now - 600,
		Kind:  "claude",
		Model: "claude-opus-4-6",
		Repo:  "agent-coord",
		Usage: TokenUsage{Input: 1000, Output: 500, Turns: 2, Cost: floatPtr(0.42)},
	}
	tr.dirty = true
	tr.saveLocked()

	snap := CollectFleet(context.Background(), DefaultElasticConfig(), FleetOptions{
		ExplicitHosts: "local",
		SinceSec:      7 * 86400,
		By:            "agent",
		LocalTracker:  tr,
		Now:           now,
	})
	if len(snap.Hosts) != 1 || !snap.Hosts[0].Local || !snap.Hosts[0].Online || snap.Hosts[0].Host != "mahyar-pro-14" {
		t.Fatalf("local host summary = %+v", snap.Hosts)
	}
	if snap.Hosts[0].CapacityCores != 10 || snap.Hosts[0].FreeCores != 6 || snap.Hosts[0].TotalTokens != 1500 {
		t.Fatalf("local host metrics = %+v", snap.Hosts[0])
	}
	if len(snap.Usage.Rows) != 1 || snap.Usage.Rows[0].Key != "claude" || snap.Usage.Rows[0].Total != 1500 {
		t.Fatalf("local usage = %+v", snap.Usage)
	}
	if len(snap.ByRepo) != 1 || snap.ByRepo[0].Key != "agent-coord" {
		t.Fatalf("local by_repo = %+v", snap.ByRepo)
	}
	if len(snap.Daily) != 1 {
		t.Fatalf("local daily = %+v", snap.Daily)
	}
	if len(snap.Quotas) != 1 || snap.Quotas[0].Provider != "claude" || snap.Quotas[0].Source != "cached" {
		t.Fatalf("local quotas = %+v", snap.Quotas)
	}
}

func TestFleetRealReadOnly(t *testing.T) {
	hosts := strings.TrimSpace(os.Getenv("AGENT_COORD_FLEET_LIVE_TEST"))
	if hosts == "" {
		t.Skip("set AGENT_COORD_FLEET_LIVE_TEST=local,lin-big-omarchy,lin-omarchy for live read-only SSH check")
	}
	start := time.Now()
	snap := CollectFleet(context.Background(), loadConfig(ConfigFile), FleetOptions{
		ExplicitHosts: hosts,
		SinceSec:      7 * 86400,
		By:            "agent",
	})
	t.Logf("wall=%v hosts=%d daily=%d repos=%d live=%d quotas=%d",
		time.Since(start).Round(time.Millisecond),
		len(snap.Hosts), len(snap.Daily), len(snap.ByRepo), len(snap.Live), len(snap.Quotas))
	t.Logf("strip: %s", FormatFleetHostStrip(snap, 0))
	t.Logf("\n%s", FormatFleetUsageTable(snap))
	for _, h := range snap.Hosts {
		if !h.Online {
			t.Errorf("host %s offline: %s", h.Host, h.Error)
		}
	}
}

func TestFleetCacheSingleflightConcurrentMiss(t *testing.T) {
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })

	var sshCalls atomic.Int32
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	fleetSSHRunFn = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		n := sshCalls.Add(1)
		started <- struct{}{}
		<-release
		return json.Marshal(map[string]any{
			"status": nil,
			"usage": UsageReport{
				SinceSec: 7 * 86400,
				By:       "agent",
				Rows:     []UsageRow{{Key: "claude", Input: int64(n * 100), Total: int64(n * 100), Turns: 1}},
				Totals:   UsageRow{Key: "total", Input: int64(n * 100), Total: int64(n * 100), Turns: 1},
			},
			"daily": nil, "repos": nil, "quotas": nil,
		})
	}

	fc := NewFleetCache(30 * time.Second)
	opts := FleetOptions{ExplicitHosts: "peer-a,peer-b,peer-c", SinceSec: 7 * 86400, By: "agent", Now: 1797222000}

	const callers = 4
	results := make([]FleetSnapshot, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = fc.Get(context.Background(), nil, opts)
		}(i)
	}

	// Wait for the 3 hosts of the single shared CollectFleet flight to start.
	for i := 0; i < 3; i++ {
		<-started
	}
	close(release)
	wg.Wait()

	if got := sshCalls.Load(); got != 3 {
		t.Fatalf("singleflight sshCalls = %d, want 3 (1 per host across 4 concurrent callers)", got)
	}
	for i := 0; i < callers; i++ {
		if len(results[i].Hosts) != 3 {
			t.Fatalf("caller %d got %d hosts, want 3", i, len(results[i].Hosts))
		}
	}
}

func TestFleetCacheSingleflightCallerCancellation(t *testing.T) {
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })

	var sshCalls atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	flightCanceled := make(chan struct{}, 1)
	fleetSSHRunFn = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		sshCalls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return json.Marshal(map[string]any{
				"status": nil,
				"usage": UsageReport{
					SinceSec: 7 * 86400,
					By:       "agent",
					Rows:     []UsageRow{{Key: "claude", Input: 500, Total: 500, Turns: 1}},
					Totals:   UsageRow{Key: "total", Input: 500, Total: 500, Turns: 1},
				},
			})
		case <-ctx.Done():
			select {
			case flightCanceled <- struct{}{}:
			default:
			}
			return nil, ctx.Err()
		}
	}

	fc := NewFleetCache(30 * time.Second)
	opts := FleetOptions{ExplicitHosts: "peer-x", SinceSec: 7 * 86400, By: "agent", Now: 1797222000}

	// 1. Caller A cancels while Caller B stays alive -> B still gets full result & caches it.
	ctxA, cancelA := context.WithCancel(context.Background())
	doneA := make(chan FleetSnapshot, 1)
	doneB := make(chan FleetSnapshot, 1)
	go func() { doneA <- fc.Get(ctxA, nil, opts) }()
	<-started
	go func() { doneB <- fc.Get(context.Background(), nil, opts) }()

	// Wait until B has joined the in-flight flight before canceling A.
	for {
		fc.mu.Lock()
		key := fleetCacheKey(nil, opts)
		f := fc.inflight[key]
		joined := f != nil && f.waiters >= 2
		fc.mu.Unlock()
		if joined {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancelA()
	if snapA := <-doneA; len(snapA.Hosts) != 0 {
		t.Fatalf("canceled caller A got unexpected hosts: %+v", snapA.Hosts)
	}
	close(release)
	snapB := <-doneB
	if len(snapB.Hosts) != 1 || !snapB.Hosts[0].Online || snapB.Usage.Totals.Total != 500 {
		t.Fatalf("caller B should receive full snapshot: %+v", snapB)
	}
	if _, ok := fc.Peek(nil, opts); !ok {
		t.Fatal("expected completed flight to populate cache")
	}

	// 2. Sole caller cancels -> the flight goes on, a repeated request joins it
	// and its answer is cached. A request for another view replaces it.
	fc.Invalidate()
	release = make(chan struct{})
	ctxSole, cancelSole := context.WithCancel(context.Background())
	doneSole := make(chan FleetSnapshot, 1)
	go func() { doneSole <- fc.Get(ctxSole, nil, opts) }()
	<-started
	cancelSole()
	<-doneSole
	calls := sshCalls.Load()
	close(release)
	if snap := fc.Get(context.Background(), nil, opts); snap.Usage.Totals.Total != 500 {
		t.Fatalf("repeated request got %+v", snap)
	}
	if _, ok := fc.Peek(nil, opts); !ok || sshCalls.Load() != calls {
		t.Fatalf("abandoned flight: cached %v, %d more ssh calls; want it cached and joined", ok, sshCalls.Load()-calls)
	}

	fc.Invalidate()
	release = make(chan struct{})
	ctxOld, cancelOld := context.WithCancel(context.Background())
	doneOld := make(chan FleetSnapshot, 1)
	go func() { doneOld <- fc.Get(ctxOld, nil, opts) }()
	<-started
	cancelOld()
	<-doneOld
	other := opts
	other.SinceSec = 30 * 86400
	doneOther := make(chan FleetSnapshot, 1)
	go func() { doneOther <- fc.Get(context.Background(), nil, other) }()
	select {
	case <-flightCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("a flight without waiters kept running next to its replacement")
	}
	close(release)
	<-doneOther
}

func TestFleetCacheEvictsExpiredEntries(t *testing.T) {
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })
	fleetSSHRunFn = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"status":null,"usage":{"since_seconds":604800,"by":"agent","rows":[],"totals":{"key":"total"}}}`), nil
	}

	fc := NewFleetCache(10 * time.Second)
	var mu sync.Mutex
	cur := time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC)
	fc.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}

	opts1 := FleetOptions{ExplicitHosts: "peer-1", SinceSec: 7 * 86400, By: "agent"}
	opts2 := FleetOptions{ExplicitHosts: "peer-2", SinceSec: 7 * 86400, By: "agent"}
	opts3 := FleetOptions{ExplicitHosts: "peer-3", SinceSec: 7 * 86400, By: "agent"}

	fc.Get(context.Background(), nil, opts1)
	fc.Get(context.Background(), nil, opts2)

	// Advance clock past TTL.
	mu.Lock()
	cur = cur.Add(15 * time.Second)
	mu.Unlock()

	// Peek on expired key evicts it.
	if _, ok := fc.Peek(nil, opts1); ok {
		t.Fatal("expected expired opts1 Peek miss")
	}
	fc.mu.Lock()
	_, still1 := fc.entries[fleetCacheKey(nil, opts1)]
	fc.mu.Unlock()
	if still1 {
		t.Fatal("Peek should have evicted expired opts1")
	}

	// Get on opts3 evicts expired opts2 during insertion.
	fc.Get(context.Background(), nil, opts3)
	fc.mu.Lock()
	count := len(fc.entries)
	_, still2 := fc.entries[fleetCacheKey(nil, opts2)]
	fc.mu.Unlock()
	if still2 || count != 1 {
		t.Fatalf("expected only opts3 in cache after eviction, still2=%v len=%d", still2, count)
	}
}

func TestFleetHostnameAndConfigHostsCaching(t *testing.T) {
	resetFleetHostnameCache()
	resetFleetConfigHostsCache()
	t.Cleanup(func() {
		resetFleetHostnameCache()
		resetFleetConfigHostsCache()
	})

	h1, err1 := defaultFleetHostname()
	h2, err2 := defaultFleetHostname()
	if err1 != nil || err2 != nil || h1 != h2 {
		t.Fatalf("defaultFleetHostname mismatch: (%q, %v) vs (%q, %v)", h1, err1, h2, err2)
	}

	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[fleet]\nhosts = [\"peer-a\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hosts1, inc1 := readFleetHostsFromConfig(cfgPath)
	hosts2, inc2 := readFleetHostsFromConfig(cfgPath)
	if !inc1 || !inc2 || strings.Join(hosts1, ",") != "peer-a" || strings.Join(hosts2, ",") != "peer-a" {
		t.Fatalf("cached config hosts = %v/%v, want [peer-a]", hosts1, hosts2)
	}

	// Update config with different size -> cache invalidates automatically.
	if err := os.WriteFile(cfgPath, []byte("[fleet]\ninclude_local = false\nhosts = [\"peer-a\", \"peer-b\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hosts3, inc3 := readFleetHostsFromConfig(cfgPath)
	if inc3 || strings.Join(hosts3, ",") != "peer-a,peer-b" {
		t.Fatalf("updated config hosts = %v inc=%v, want [peer-a peer-b] inc=false", hosts3, inc3)
	}
}

func TestFleetConfigShareQuotasAndQuotaHost(t *testing.T) {
	resetFleetConfigHostsCache()
	t.Cleanup(resetFleetConfigHostsCache)

	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, ".config"))
	t.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	cfgPath := filepath.Join(tmp, "config.toml")
	t.Setenv("AGENT_COORD_CONFIG", cfgPath)

	// Default config: share_quotas defaults to true, quota_host defaults to "".
	if err := os.WriteFile(cfgPath, []byte("[fleet]\nhosts = [\"mahyar-pro-14\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(cfgPath)
	if len(cfg.Errors) != 0 {
		t.Fatalf("unexpected config errors: %v", cfg.Errors)
	}
	if !fleetShareQuotasEnabled(cfg) {
		t.Fatal("expected share_quotas default true")
	}
	if got := fleetQuotaHost(cfg); got != "" {
		t.Fatalf("quota_host default = %q, want empty", got)
	}

	// Explicit share_quotas = false and quota_host.
	if err := os.WriteFile(cfgPath, []byte("[fleet]\nhosts = [\"mahyar-pro-14\"]\nshare_quotas = false\nquota_host = \"mahyar-pro-14\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg = loadConfig(cfgPath)
	if len(cfg.Errors) != 0 {
		t.Fatalf("unexpected config errors: %v", cfg.Errors)
	}
	if fleetShareQuotasEnabled(cfg) {
		t.Fatal("expected share_quotas = false")
	}
	if got := fleetQuotaHost(cfg); got != "mahyar-pro-14" {
		t.Fatalf("quota_host = %q, want mahyar-pro-14", got)
	}
	// Also works via file cache when cfg is nil.
	if fleetShareQuotasEnabled(nil) {
		t.Fatal("expected share_quotas = false when reading via file cache")
	}
	if got := fleetQuotaHost(nil); got != "mahyar-pro-14" {
		t.Fatalf("file-cached quota_host = %q, want mahyar-pro-14", got)
	}

	// Compatible alias quota_sharing = false.
	if err := os.WriteFile(cfgPath, []byte("[fleet]\nhosts = [\"peer-a\"]\nquota_sharing = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg = loadConfig(cfgPath)
	if len(cfg.Errors) != 0 {
		t.Fatalf("unexpected config errors for quota_sharing: %v", cfg.Errors)
	}
	if fleetShareQuotasEnabled(cfg) {
		t.Fatal("expected quota_sharing = false to disable sharing")
	}

	// Invalid types report errors without panicking.
	if err := os.WriteFile(cfgPath, []byte("[fleet]\nshare_quotas = \"yes\"\nquota_host = 42\nunknown_knob = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg = loadConfig(cfgPath)
	if len(cfg.Errors) != 3 {
		t.Fatalf("expected 3 fleet config errors, got %d: %v", len(cfg.Errors), cfg.Errors)
	}
}

func TestMergeFleetQuotasSmartDedupAndNoiseSuppression(t *testing.T) {
	now := int64(1797281286)
	resetWeeklyGem := now + 5*86400
	reset5hGem := now + 3*3600
	resetWeekly3p := now + 6*86400

	// 1. 3 hosts with identical unnamed agy (4 windows, ResetsAt within ±120s,
	//    one unused 5h window with ResetsAt==0) -> collapse to 1 cleanest/freshest agy.
	// 2. 1 host with live grok Premium (wins=1) + 2 Linux hosts with grok status=info (wins=0)
	//    -> collapse to 1 grok Premium.
	// 3. 1 host with healthy claude + 1 host with unnamed claude 429 error (wins=0)
	//    -> collapse to 1 healthy claude.
	// 4. Distinct codex plans/accounts (prolite on lin-omarchy vs free on Mac) -> stay 2.
	// 5. Distinct explicitly named accounts (grok-work vs grok-personal) -> stay separate.
	merged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{
				{
					Name: "agy", Provider: "agy", Account: "", Plan: "", Status: "ok", Source: "live", FetchedAt: now - 30,
					Windows: []QuotaWindow{
						{Group: "Gemini Models", Name: "weekly", Remaining: 50, ResetsAt: resetWeeklyGem},
						{Group: "Gemini Models", Name: "5h", Remaining: 87, ResetsAt: reset5hGem},
						{Group: "Claude and GPT models", Name: "weekly", Remaining: 50, ResetsAt: resetWeekly3p},
						{Group: "Claude and GPT models", Name: "5h", Remaining: 100, ResetsAt: 0},
					},
				},
				{
					Name: "grok", Provider: "grok", Account: "", Plan: "Premium", Status: "critical", Source: "live", FetchedAt: now - 20,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 0, Used: 100, ResetsAt: now + 3600}},
				},
				{
					Name: "claude", Provider: "claude", Account: "claude@hmmfn.com", Plan: "max_20x", Status: "ok", Source: "oauth-api", FetchedAt: now - 10,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 70, ResetsAt: now + 7200}},
				},
				{
					Name: "codex", Provider: "codex", Account: "acct-free", Plan: "free", Status: "ok", Source: "oauth-api", FetchedAt: now - 15,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 90, ResetsAt: now + 7200}},
				},
				{
					Name: "grok-work", Provider: "grok", Account: "", Plan: "Enterprise", Status: "ok", Source: "live", FetchedAt: now - 15,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 80, ResetsAt: now + 7200}},
				},
				{
					Name: "grok-personal", Provider: "grok", Account: "", Plan: "Premium", Status: "ok", Source: "live", FetchedAt: now - 15,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 40, ResetsAt: now + 7200}},
				},
			},
		},
		{
			host: "lin-big-omarchy", local: false,
			quotas: []AccountQuota{
				// Fresher agy with ResetsAt drifting by 45s (within ±120s) -> wins as single agy!
				{
					Name: "agy", Provider: "agy", Account: "", Plan: "", Status: "ok", Source: "live", FetchedAt: now - 5,
					Windows: []QuotaWindow{
						{Group: "Claude and GPT models", Name: "5h", Remaining: 100, ResetsAt: 0},
						{Group: "Claude and GPT models", Name: "weekly", Remaining: 49, ResetsAt: resetWeekly3p + 30},
						{Group: "Gemini Models", Name: "5h", Remaining: 85, ResetsAt: reset5hGem - 45},
						{Group: "Gemini Models", Name: "weekly", Remaining: 49, ResetsAt: resetWeeklyGem + 15},
					},
				},
				{
					Name: "grok", Provider: "grok", Account: "", Status: "info", Source: "cached", FetchedAt: now - 5,
					Note: "plan usage unavailable via CLI (run /usage in grok)",
				},
				{
					Name: "claude", Provider: "claude", Account: "", Status: "unavailable", Source: "live", FetchedAt: now - 2,
					Error: "HTTP 429",
				},
			},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{
				{
					Name: "agy", Provider: "agy", Account: "", Plan: "", Status: "ok", Source: "cached", FetchedAt: now - 100,
					Windows: []QuotaWindow{
						{Group: "Gemini Models", Name: "weekly", Remaining: 52, ResetsAt: resetWeeklyGem - 10},
						{Group: "Gemini Models", Name: "5h", Remaining: 90, ResetsAt: reset5hGem + 20},
						{Group: "Claude and GPT models", Name: "weekly", Remaining: 52, ResetsAt: resetWeekly3p},
						{Group: "Claude and GPT models", Name: "5h", Remaining: 100, ResetsAt: 0},
					},
				},
				{
					Name: "grok", Provider: "grok", Account: "", Status: "info", Source: "cached", FetchedAt: now - 5,
					Note: "plan usage unavailable via CLI (run /usage in grok)",
				},
				{
					Name: "codex", Provider: "codex", Account: "acct-prolite", Plan: "prolite", Status: "ok", Source: "oauth-api", FetchedAt: now - 10,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 65, ResetsAt: now + 9000}},
				},
			},
		},
	})

	// Expect exactly 7 entries:
	// 1 agy, 1 claude, 2 codex (free + prolite), 3 grok (default Premium + grok-personal + grok-work).
	counts := map[string]int{}
	for _, q := range merged {
		counts[q.Provider]++
	}
	if len(merged) != 7 {
		t.Fatalf("len(merged) = %d, want 7 (counts=%v): %+v", len(merged), counts, merged)
	}
	if counts["agy"] != 1 || counts["claude"] != 1 || counts["codex"] != 2 || counts["grok"] != 3 {
		t.Fatalf("unexpected provider counts = %v", counts)
	}
	// Verify agy picked the freshest winner from lin-big-omarchy.
	for _, q := range merged {
		switch {
		case q.Provider == "agy":
			if q.Source != "live@lin-big-omarchy" || q.FetchedAt != now-5 {
				t.Fatalf("expected freshest agy from lin-big-omarchy, got %+v", q)
			}
		case q.Provider == "grok" && q.Name == "grok":
			if q.Plan != "Premium" || len(q.Windows) != 1 || q.Status == "info" {
				t.Fatalf("expected live grok Premium (suppressing Linux info stubs), got %+v", q)
			}
		case q.Provider == "claude":
			if q.Status != "ok" || q.Account != "claude@hmmfn.com" {
				t.Fatalf("expected healthy claude (suppressing 429 error), got %+v", q)
			}
		}
	}

	// Distinct unnamed codex plans (prolite vs free with empty Account and identical ResetsAt)
	// MUST stay separate.
	planMerged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{
				{Name: "codex", Provider: "codex", Account: "", Plan: "free", Status: "ok", Source: "local-log", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 80, ResetsAt: now + 3600}}},
			},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{
				{Name: "codex", Provider: "codex", Account: "", Plan: "prolite", Status: "ok", Source: "local-log", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 80, ResetsAt: now + 3600}}},
			},
		},
	})
	if len(planMerged) != 2 {
		t.Fatalf("distinct empty-account plans collapsed: got %d, want 2 (%+v)", len(planMerged), planMerged)
	}

	// Distinct ResetsAt (>120s apart) on unnamed agy MUST stay separate.
	resetDiffMerged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{
				{Name: "agy", Provider: "agy", Account: "", Status: "ok", Source: "live", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 50, ResetsAt: now + 10000}}},
			},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{
				{Name: "agy", Provider: "agy", Account: "", Status: "ok", Source: "live", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 50, ResetsAt: now + 10500}}},
			},
		},
	})
	if len(resetDiffMerged) != 2 {
		t.Fatalf("distinct ResetsAt (>120s) collapsed: got %d, want 2 (%+v)", len(resetDiffMerged), resetDiffMerged)
	}

	// Unlimited unnamed windows collapse to 1.
	unlimMerged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{
				{Name: "copilot", Provider: "copilot", Account: "", Plan: "enterprise", Status: "unlimited", Source: "live", FetchedAt: now - 10,
					Windows: []QuotaWindow{{Name: "chat", Unlimited: true}, {Name: "premium_interactions", Unlimited: true}}},
			},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{
				{Name: "copilot", Provider: "copilot", Account: "", Plan: "enterprise", Status: "unlimited", Source: "live", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "premium_interactions", Unlimited: true}, {Name: "chat", Unlimited: true}}},
			},
		},
	})
	if len(unlimMerged) != 1 || unlimMerged[0].Source != "live@lin-omarchy" {
		t.Fatalf("expected unlimited unnamed entries to collapse to freshest, got %+v", unlimMerged)
	}

	// Rolling upgrade: known-account entry + empty-account entry with same subscription
	// collapse to 1 and preserve known Account even when unnamed entry is fresher.
	rollingMerged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{
				{Name: "grok", Provider: "grok", Account: "user-123", Plan: "Premium", Status: "ok", Source: "live", FetchedAt: now - 30,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 70, ResetsAt: now + 86400}}},
			},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{
				{Name: "grok", Provider: "grok", Account: "", Plan: "Premium", Status: "ok", Source: "live", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 68, ResetsAt: now + 86405}}},
			},
		},
	})
	if len(rollingMerged) != 1 || rollingMerged[0].Account != "user-123" || rollingMerged[0].FetchedAt != now {
		t.Fatalf("rolling upgrade dedup = %+v", rollingMerged)
	}

	// Identical unnamed wins==0 stubs when no host has healthy windows collapse to 1.
	stubMerged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "lin-big-omarchy", local: false,
			quotas: []AccountQuota{{Name: "grok", Provider: "grok", Status: "info", Source: "cached", FetchedAt: now - 20, Note: "plan usage unavailable via CLI"}},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{{Name: "grok", Provider: "grok", Status: "info", Source: "cached", FetchedAt: now - 5, Note: "plan usage unavailable via CLI"}},
		},
	})
	if len(stubMerged) != 1 || stubMerged[0].Source != "cached@lin-omarchy" {
		t.Fatalf("identical unnamed 0-window stubs = %+v", stubMerged)
	}

	// Default-named wins==0 info row (even with non-empty Account) IS suppressed
	// when any host has a healthy wins>0 quota for that provider, while an
	// explicitly configured custom account (Name != Provider) is preserved.
	identifiedMerged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{{Name: "grok", Provider: "grok", Account: "", Plan: "Enterprise", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{{Name: "weekly", Remaining: 70, ResetsAt: now + 86400}}}},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{
				{Name: "grok", Provider: "grok", Account: "personal-id", Status: "info", Source: "live", FetchedAt: now, Note: "plan usage unavailable"},
				{Name: "grok-work", Provider: "grok", Account: "work-id", Status: "info", Source: "live", FetchedAt: now, Note: "plan usage unavailable"},
			},
		},
	})
	if len(identifiedMerged) != 2 {
		t.Fatalf("expected healthy grok + custom grok-work (suppressing default-named info row), got %d (%+v)", len(identifiedMerged), identifiedMerged)
	}
	for _, q := range identifiedMerged {
		if q.Name == "grok" && len(q.Windows) == 0 {
			t.Fatalf("default-named wins==0 info row with Account should have been suppressed: %+v", identifiedMerged)
		}
	}

	// Forwarded/peer-adopted named quota collapses with its origin while host-local
	// accounts on other hosts remain separate.
	forwardedNamed := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "lin-omarchy", local: true,
			quotas: []AccountQuota{{Name: "grok-work", Provider: "grok", Account: "", Status: "ok", Source: "live@mahyar-pro-14", FetchedAt: now - 10,
				Windows: []QuotaWindow{{Name: "weekly", Remaining: 70}}}},
		},
		{
			host: "mahyar-pro-14", local: false,
			quotas: []AccountQuota{{Name: "grok-work", Provider: "grok", Account: "", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{{Name: "weekly", Remaining: 68}}}},
		},
		{
			host: "lin-big-omarchy", local: false,
			quotas: []AccountQuota{{Name: "grok-work", Provider: "grok", Account: "", Status: "ok", Source: "live", FetchedAt: now - 5,
				Windows: []QuotaWindow{{Name: "weekly", Remaining: 50}}}},
		},
	})
	if len(forwardedNamed) != 2 {
		t.Fatalf("forwarded named quota should collapse with origin (want 2, got %d): %+v", len(forwardedNamed), forwardedNamed)
	}

	// Same-host rolled-over anonymous agy (>120s ResetsAt shift) reconciles to 1 freshest entry.
	rolloverMerged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{{Name: "agy", Provider: "agy", Account: "", Status: "ok", Source: "live", FetchedAt: now - 60,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 10, ResetsAt: now + 60}}}},
		},
		{
			host: "mahyar-pro-14", local: true,
			quotas: []AccountQuota{{Name: "agy", Provider: "agy", Account: "", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 100, ResetsAt: now + 18000}}}},
		},
	})
	if len(rolloverMerged) != 1 || rolloverMerged[0].FetchedAt != now || rolloverMerged[0].Windows[0].Remaining != 100 {
		t.Fatalf("same-host window rollover should reconcile to freshest entry, got %+v", rolloverMerged)
	}
}

func TestDefaultPullFleetPeerQuotas(t *testing.T) {
	savedSSH := fleetSSHRunFn
	t.Cleanup(func() { fleetSSHRunFn = savedSSH })

	now := int64(1797282000)
	fleetSSHRunFn = func(ctx context.Context, host string, args ...string) ([]byte, error) {
		if len(args) == 0 || !strings.Contains(args[0], "agent-coord quota --cached --json") {
			return nil, errors.New("expected cached-only quota command")
		}
		switch host {
		case "mahyar-pro-14":
			// Simulate noisy shell login banner before JSON.
			payload, _ := json.Marshal(QuotaReport{
				FetchedAt: now,
				Accounts: []AccountQuota{
					{Name: "claude", Provider: "claude", Account: "a@b.com", Status: "ok", Source: "oauth-api", FetchedAt: now - 10,
						Windows: []QuotaWindow{{Name: "5h", Remaining: 80}}},
					// Peer-borrowed entry must be filtered out on pull so it never boomerangs.
					{Name: "agy", Provider: "agy", Status: "ok", Source: "cached@other-peer", FetchedAt: now - 100,
						Windows: []QuotaWindow{{Group: "Gemini Models", Name: "weekly", Remaining: 50, ResetsAt: now + 86400}}},
				},
			})
			return append([]byte("Welcome to macOS\n"), payload...), nil
		case "slow-peer":
			<-ctx.Done()
			return nil, ctx.Err()
		default:
			return nil, errors.New("connection refused")
		}
	}

	start := time.Now()
	got := defaultPullFleetPeerQuotas(context.Background(), []string{"mahyar-pro-14", "slow-peer", "offline-peer"}, 120*time.Millisecond)
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("defaultPullFleetPeerQuotas took %v, expected bounded timeout", elapsed)
	}
	if len(got) != 1 || got[0].host != "mahyar-pro-14" || len(got[0].quotas) != 1 || got[0].quotas[0].Provider != "claude" {
		t.Fatalf("defaultPullFleetPeerQuotas = %+v", got)
	}
}

func TestMergeFleetQuotasLiveScreenshotScenariosAndAnchorMatching(t *testing.T) {
	now := int64(1797310987)
	resetGemWeekly := int64(1797789889)
	resetClaudeWeekly := int64(1797849709)
	resetGem5hOld := int64(1797293089) // expired / prior 5h rolling window
	resetGem5hNew := int64(1797311089) // rolled over +18000s (5h)

	// 1. Live screenshot bug 1a: Two direct agy snapshots from different hosts where
	//    the short 5h window rolled over (+5h) while both weekly anchor windows match
	//    -> collapses to the single fresher direct snapshot.
	agyRollover := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "MacBookPro", local: true,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{
					{Group: "Gemini Models", Name: "weekly", Remaining: 32.1, WindowSec: 604800, ResetsAt: resetGemWeekly},
					{Group: "Gemini Models", Name: "5h", Remaining: 55.6, WindowSec: 18000, ResetsAt: resetGem5hNew},
					{Group: "Claude and GPT models", Name: "weekly", Remaining: 50, WindowSec: 604800, ResetsAt: resetClaudeWeekly},
					{Group: "Claude and GPT models", Name: "5h", Remaining: 100, WindowSec: 18000, ResetsAt: 0},
				},
			}},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "cached", FetchedAt: now - 21001,
				Windows: []QuotaWindow{
					{Group: "Gemini Models", Name: "weekly", Remaining: 44.8, WindowSec: 604800, ResetsAt: resetGemWeekly + 15},
					{Group: "Gemini Models", Name: "5h", Remaining: 65.1, WindowSec: 18000, ResetsAt: resetGem5hOld},
					{Group: "Claude and GPT models", Name: "weekly", Remaining: 50, WindowSec: 604800, ResetsAt: resetClaudeWeekly - 10},
					{Group: "Claude and GPT models", Name: "5h", Remaining: 100, WindowSec: 18000, ResetsAt: 0},
				},
			}},
		},
	})
	if len(agyRollover) != 1 || agyRollover[0].Source != "live" || agyRollover[0].FetchedAt != now {
		t.Fatalf("5h rollover with matching weekly anchors should collapse to 1 freshest agy, got %+v", agyRollover)
	}

	// 1b. Unused 5h window (ResetsAt==0) becoming active (ResetsAt>0) while weekly anchors match -> collapses to 1.
	agy5hActivated := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "MacBookPro", local: true,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{
					{Group: "Gemini Models", Name: "weekly", Remaining: 32.1, ResetsAt: resetGemWeekly},
					{Group: "Gemini Models", Name: "5h", Remaining: 55.6, ResetsAt: resetGem5hNew},
					{Group: "Claude and GPT models", Name: "weekly", Remaining: 45, ResetsAt: resetClaudeWeekly},
					{Group: "Claude and GPT models", Name: "5h", Remaining: 90, ResetsAt: now + 17000},
				},
			}},
		},
		{
			host: "lin-big-omarchy", local: false,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "cached", FetchedAt: now - 1000,
				Windows: []QuotaWindow{
					{Group: "Gemini Models", Name: "weekly", Remaining: 35, ResetsAt: resetGemWeekly},
					{Group: "Gemini Models", Name: "5h", Remaining: 60, ResetsAt: resetGem5hOld},
					{Group: "Claude and GPT models", Name: "weekly", Remaining: 50, ResetsAt: resetClaudeWeekly},
					{Group: "Claude and GPT models", Name: "5h", Remaining: 100, ResetsAt: 0},
				},
			}},
		},
	})
	if len(agy5hActivated) != 1 || agy5hActivated[0].Source != "live" {
		t.Fatalf("5h transitioning 0->active with matching weekly anchors should collapse to 1, got %+v", agy5hActivated)
	}

	// 1c. Live screenshot bug 1b: Remote peer echoes peer-borrowed cached@mahyar-pro-14
	//     back to MacBookPro (OS hostname != Tailscale alias mahyar-pro-14) -> dropped as
	//     cross-host echo and never duplicated even if only a short window existed!
	agyBoomerang := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "MacBookPro", local: true,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{
					{Group: "Gemini Models", Name: "5h", Remaining: 55.6, WindowSec: 18000, ResetsAt: resetGem5hNew},
				},
			}},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "cached@mahyar-pro-14", FetchedAt: now - 21001,
				Windows: []QuotaWindow{
					{Group: "Gemini Models", Name: "5h", Remaining: 65.1, WindowSec: 18000, ResetsAt: resetGem5hOld},
				},
			}},
		},
	})
	if len(agyBoomerang) != 1 || agyBoomerang[0].Source != "live" {
		t.Fatalf("peer-borrowed boomerang echo should be dropped, got %+v", agyBoomerang)
	}

	// 1d. Direct observation beats peer-borrowed snapshot on exact FetchedAt tie.
	directTie := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "lin-omarchy", local: true,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "cached@mahyar-pro-14", FetchedAt: now,
				Windows: []QuotaWindow{{Group: "Gemini Models", Name: "weekly", Remaining: 50, ResetsAt: resetGemWeekly}},
			}},
		},
		{
			host: "mahyar-pro-14", local: false,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{{Group: "Gemini Models", Name: "weekly", Remaining: 50, ResetsAt: resetGemWeekly}},
			}},
		},
	})
	if len(directTie) != 1 || directTie[0].Source != "live@mahyar-pro-14" {
		t.Fatalf("expected direct live@mahyar-pro-14 to beat borrowed cached@mahyar-pro-14 on tie, got %+v", directTie)
	}

	// 2. Live screenshot bug 2: grok Premium (wins=1) on Mac + grok status=info (wins=0)
	//    with non-empty local auth Account on lin-omarchy -> collapses to 1 grok Premium.
	grokMerged := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "MacBookPro", local: true,
			quotas: []AccountQuota{{
				Name: "grok", Provider: "grok", Account: "grok|user_01TESTEXAMPLE",
				Plan: "Premium", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{{Name: "weekly", Remaining: 100, WindowSec: 604800, ResetsAt: now + 593336}},
			}},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{{
				Name: "grok", Provider: "grok", Account: "grok-user@example.com",
				Status: "info", Source: "cached", FetchedAt: now - 20980,
				Note: "plan usage unavailable via CLI (run /usage in grok)",
			}},
		},
	})
	if len(grokMerged) != 1 || grokMerged[0].Plan != "Premium" || len(grokMerged[0].Windows) != 1 {
		t.Fatalf("live grok screenshot scenario should collapse to 1 Premium row, got %+v", grokMerged)
	}

	// 3. Distinct accounts MUST stay separate:
	//    - two agy accounts with different weekly resets (even if one weekly group matches!)
	//    - two 5h-only accounts with different 5h resets (no long anchor)
	//    - two healthy wins>0 grok accounts with distinct Account IDs
	//    - codex prolite vs codex free
	//    - explicitly configured custom [quota.accounts.work] (Name != Provider) even with wins==0
	distinctAgy := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "MacBookPro", local: true,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{
					{Group: "Gemini Models", Name: "weekly", Remaining: 50, WindowSec: 604800, ResetsAt: resetGemWeekly},
					{Group: "Gemini Models", Name: "5h", Remaining: 80, WindowSec: 18000, ResetsAt: resetGem5hNew},
					{Group: "Claude and GPT models", Name: "weekly", Remaining: 50, WindowSec: 604800, ResetsAt: resetClaudeWeekly},
				},
			}},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{
					{Group: "Gemini Models", Name: "weekly", Remaining: 50, WindowSec: 604800, ResetsAt: resetGemWeekly},
					{Group: "Gemini Models", Name: "5h", Remaining: 80, WindowSec: 18000, ResetsAt: resetGem5hNew},
					// Conflicting long anchor window -> must NOT collapse!
					{Group: "Claude and GPT models", Name: "weekly", Remaining: 50, WindowSec: 604800, ResetsAt: resetClaudeWeekly + 3600},
				},
			}},
		},
	})
	if len(distinctAgy) != 2 {
		t.Fatalf("two agy accounts with conflicting weekly anchor collapsed: got %d (%+v)", len(distinctAgy), distinctAgy)
	}

	distinct5hOnly := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "MacBookPro", local: true,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 80, WindowSec: 18000, ResetsAt: resetGem5hNew}},
			}},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{{
				Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
				Windows: []QuotaWindow{{Name: "5h", Remaining: 80, WindowSec: 18000, ResetsAt: resetGem5hOld}},
			}},
		},
	})
	if len(distinct5hOnly) != 2 {
		t.Fatalf("two 5h-only accounts with diverging resets collapsed: got %d (%+v)", len(distinct5hOnly), distinct5hOnly)
	}

	distinctHealthyAndCustom := MergeFleetQuotas([]fleetHostQuotas{
		{
			host: "MacBookPro", local: true,
			quotas: []AccountQuota{
				{Name: "codex", Provider: "codex", Account: "acct-free", Plan: "free", Status: "ok", Source: "oauth-api", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "monthly", Remaining: 100, ResetsAt: now + 864000}}},
				{Name: "grok", Provider: "grok", Account: "grok-acct-1", Plan: "Premium", Status: "ok", Source: "live", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 90, ResetsAt: now + 500000}}},
				{Name: "work", Provider: "grok", Account: "work@example.com", Status: "info", Source: "live", FetchedAt: now,
					Note: "plan usage unavailable via CLI"},
			},
		},
		{
			host: "lin-omarchy", local: false,
			quotas: []AccountQuota{
				{Name: "codex", Provider: "codex", Account: "acct-prolite", Plan: "prolite", Status: "ok", Source: "oauth-api", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "5h", Remaining: 65, ResetsAt: now + 9000}}},
				{Name: "grok", Provider: "grok", Account: "grok-acct-2", Plan: "Premium", Status: "ok", Source: "live", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 85, ResetsAt: now + 500000}}},
			},
		},
	})
	if len(distinctHealthyAndCustom) != 5 {
		t.Fatalf("expected 5 distinct entries (2 codex + 2 healthy grok + 1 custom work), got %d: %+v", len(distinctHealthyAndCustom), distinctHealthyAndCustom)
	}
}

func TestCollectFleetFiltersPeerBorrowedBoomerangQuotas(t *testing.T) {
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

	now := int64(1797310987)
	setConst(t, &fleetHostnameFn, func() (string, error) { return "MacBookPro.localdomain", nil })
	setConst(t, &fleetLocalCollectFn, func(_ context.Context, _ *ElasticConfig, _ FleetOptions, n int64) fleetHostResult {
		return fleetHostResult{
			summary: FleetHostSummary{Host: "MacBookPro", Local: true, Online: true, FetchedAt: n},
			quotas: []AccountQuota{
				{
					Name: "agy", Provider: "agy", Status: "ok", Source: "live", FetchedAt: now,
					Windows: []QuotaWindow{
						{Group: "Gemini Models", Name: "weekly", Remaining: 32.1, WindowSec: 604800, ResetsAt: 1797789889},
						{Group: "Gemini Models", Name: "5h", Remaining: 55.6, WindowSec: 18000, ResetsAt: 1797311089},
					},
				},
				{
					Name: "grok", Provider: "grok", Account: "grok|user_01", Plan: "Premium", Status: "ok", Source: "live", FetchedAt: now,
					Windows: []QuotaWindow{{Name: "weekly", Remaining: 100, WindowSec: 604800, ResetsAt: 1797904323}},
				},
			},
		}
	})
	setConst(t, &fleetSSHRunFn, func(_ context.Context, host string, _ ...string) ([]byte, error) {
		payload := map[string]any{
			"status": nil,
			"usage":  UsageReport{SinceSec: 604800, By: "agent"},
			"daily":  []UsageRow{},
			"repos":  []UsageRow{},
			"quotas": QuotaReport{
				FetchedAt: now - 10,
				Accounts: []AccountQuota{
					// Stale peer-borrowed echo of MacBookPro's Tailscale alias mahyar-pro-14!
					{
						Name: "agy", Provider: "agy", Status: "ok", Source: "cached@mahyar-pro-14", FetchedAt: now - 21001,
						Windows: []QuotaWindow{
							{Group: "Gemini Models", Name: "weekly", Remaining: 44.8, WindowSec: 604800, ResetsAt: 1797789889},
							{Group: "Gemini Models", Name: "5h", Remaining: 65.1, WindowSec: 18000, ResetsAt: 1797293089},
						},
					},
					// Linux's own grok info row with non-empty Account
					{
						Name: "grok", Provider: "grok", Account: "grok-user@example.com", Status: "info", Source: "cached", FetchedAt: now - 20980,
						Note: "plan usage unavailable via CLI (run /usage in grok)",
					},
					// Linux's own direct codex prolite quota (MUST survive!)
					{
						Name: "codex", Provider: "codex", Account: "acct-prolite", Plan: "prolite", Status: "ok", Source: "cached", FetchedAt: now - 30,
						Windows: []QuotaWindow{{Name: "5h", Remaining: 75, WindowSec: 18000, ResetsAt: now + 9000}},
					},
				},
			},
		}
		return json.Marshal(payload)
	})

	snap := CollectFleet(context.Background(), nil, FleetOptions{
		Hosts: []string{"local", "mac@lin-omarchy.taile584c3.ts.net"},
		Now:   now,
	})
	if len(snap.Quotas) != 3 {
		t.Fatalf("expected 3 clean quotas (1 agy, 1 codex prolite, 1 grok Premium), got %d: %+v", len(snap.Quotas), snap.Quotas)
	}
	byProv := map[string]AccountQuota{}
	for _, q := range snap.Quotas {
		byProv[q.Provider] = q
	}
	if byProv["agy"].Source != "live" || byProv["agy"].FetchedAt != now {
		t.Fatalf("expected MacBookPro live agy, got %+v", byProv["agy"])
	}
	if byProv["grok"].Plan != "Premium" || len(byProv["grok"].Windows) != 1 {
		t.Fatalf("expected MacBookPro grok Premium, got %+v", byProv["grok"])
	}
	if byProv["codex"].Plan != "prolite" || byProv["codex"].Source != "cached@lin-omarchy" {
		t.Fatalf("expected lin-omarchy direct codex prolite, got %+v", byProv["codex"])
	}

	// Verify fleetPeerQuotaMem did NOT record lin-omarchy's peer-borrowed agy echo.
	fleetPeerQuotaMemMu.RLock()
	entry := fleetPeerQuotaMem["mac@lin-omarchy.taile584c3.ts.net"]
	fleetPeerQuotaMemMu.RUnlock()
	for _, q := range entry.quotas {
		if isPeerBorrowedQuota(q) {
			t.Fatalf("fleetPeerQuotaMem recorded peer-borrowed echo: %+v", q)
		}
	}
}

func BenchmarkFleetCache(b *testing.B) {
	savedSSH := fleetSSHRunFn
	b.Cleanup(func() { fleetSSHRunFn = savedSSH })
	payload := []byte(`{"status":null,"usage":{"since_seconds":604800,"by":"agent","rows":[{"key":"claude","input":1000,"total":1000,"turns":1}],"totals":{"key":"total","input":1000,"total":1000,"turns":1}}}`)
	fleetSSHRunFn = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return payload, nil
	}

	tmp := b.TempDir()
	b.Setenv("HOME", tmp)
	b.Setenv("USERPROFILE", tmp)
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[fleet]\nhosts = [\"peer-a\", \"peer-b\"]\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	b.Setenv("AGENT_COORD_CONFIG", cfgPath)
	b.Setenv("AGENT_COORD_FLEET_HOSTS", "")
	resetFleetConfigHostsCache()

	b.Run("PeekHit_Explicit", func(b *testing.B) {
		fc := NewFleetCache(time.Hour)
		opts := FleetOptions{ExplicitHosts: "peer-a,peer-b", SinceSec: 7 * 86400, By: "agent"}
		fc.Get(context.Background(), nil, opts)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, ok := fc.Peek(nil, opts); !ok {
				b.Fatal("expected hit")
			}
		}
	})

	b.Run("PeekHit_DiscoverFromConfig", func(b *testing.B) {
		fc := NewFleetCache(time.Hour)
		opts := FleetOptions{SinceSec: 7 * 86400, By: "agent"}
		fc.Get(context.Background(), nil, opts)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, ok := fc.Peek(nil, opts); !ok {
				b.Fatal("expected hit")
			}
		}
	})

	b.Run("ConcurrentMiss_4Callers", func(b *testing.B) {
		opts := FleetOptions{ExplicitHosts: "peer-a,peer-b,peer-c", SinceSec: 7 * 86400, By: "agent"}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			fc := NewFleetCache(time.Hour)
			var wg sync.WaitGroup
			for c := 0; c < 4; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					fc.Get(context.Background(), nil, opts)
				}()
			}
			wg.Wait()
		}
	})
}

func TestResliceFleetSnapshotPreservesJobsPower(t *testing.T) {
	now := int64(1800000000)
	base := FleetSnapshot{
		FetchedAt: now,
		SinceSec:  7 * 86400,
		By:        "agent",
		Hosts:     []FleetHostSummary{{Host: "local", Local: true, Online: true}},
		RecentJobs: []TuiJobSummary{
			{ID: "j1", Host: "local", StartTS: now - 3600, EndTS: now - 3500, EnergyTotalWh: 10, PowerCostUSD: 0.01, Currency: "$"},
			{ID: "j2", Host: "local", StartTS: now - 3*86400, EndTS: now - 3*86400 + 60, EnergyTotalWh: 20, PowerCostUSD: 0.02, Currency: "$"},
		},
		JobsPower: &TuiPowerTotals{
			TotalWh:    150,
			ByCurrency: map[string]float64{"$": 0.15},
		},
	}

	// Same-window reslice (e.g. changing By or AgentFilter) must preserve untruncated JobsPower.
	same := resliceFleetSnapshotFromRollups(base, nil, FleetOptions{SinceSec: 7 * 86400, By: "model", AgentFilter: "claude"}, now)
	if same.JobsPower == nil || same.JobsPower.TotalWh != 150 || same.JobsPower.ByCurrency["$"] != 0.15 {
		t.Fatalf("same-window reslice dropped/altered JobsPower: %+v", same.JobsPower)
	}
	// Returned JobsPower must be a defensive copy.
	same.JobsPower.TotalWh = 999
	if base.JobsPower.TotalWh != 150 {
		t.Fatalf("reslice shared JobsPower pointer with base snapshot")
	}

	// Narrowed window must not carry stale full-window JobsPower.
	narrow := resliceFleetSnapshotFromRollups(base, nil, FleetOptions{SinceSec: 86400, By: "agent"}, now)
	if narrow.JobsPower != nil {
		t.Fatalf("narrowed window should clear stale full-window JobsPower, got %+v", narrow.JobsPower)
	}
	if len(narrow.RecentJobs) != 1 || narrow.RecentJobs[0].ID != "j1" {
		t.Fatalf("narrowed RecentJobs = %+v, want [j1]", narrow.RecentJobs)
	}
}

func TestMergeFleetLinkedReportsImplicitUSDNormalization(t *testing.T) {
	repA := LinkedUsageReport{
		SinceSec: 86400,
		PRs: []LinkedPR{{
			Key:            "proj#1",
			CoordPowerCost: 0.25,
			CoordCurrency:  "", // implicit "$"
		}},
	}
	repB := LinkedUsageReport{
		SinceSec: 86400,
		PRs: []LinkedPR{{
			Key:            "proj#1",
			CoordPowerCost: 0.75,
			CoordCurrency:  "$",
		}},
	}
	merged := mergeFleetLinkedReports([]LinkedUsageReport{repA, repB}, 86400, "", 10)
	if len(merged.PRs) != 1 {
		t.Fatalf("merged PRs = %+v, want 1", merged.PRs)
	}
	if merged.PRs[0].CoordPowerCost != 1.0 || merged.PRs[0].CoordCurrency != "$" {
		t.Fatalf("implicit USD PRs dropped or mis-summed: %+v", merged.PRs[0])
	}

	// Genuinely mixed currencies (implicit "$" + "EUR") must still zero out.
	repEUR := LinkedUsageReport{
		SinceSec: 86400,
		PRs: []LinkedPR{{
			Key:            "proj#1",
			CoordPowerCost: 0.50,
			CoordCurrency:  "EUR",
		}},
	}
	mixed := mergeFleetLinkedReports([]LinkedUsageReport{repA, repEUR}, 86400, "", 10)
	if mixed.PRs[0].CoordPowerCost != 0 || mixed.PRs[0].CoordCurrency != "" {
		t.Fatalf("mixed currency PR should zero CoordPowerCost, got %+v", mixed.PRs[0])
	}
}
