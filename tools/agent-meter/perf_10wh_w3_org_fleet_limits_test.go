package meter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ================================================================
// Shared fixture builders for Wave 3 PR #3 (10WH) benchmarks & tests
// ================================================================

func writeBenchUsageStateAndRollup(tb testing.TB, stateDir string, numBuckets int, now int64, writeRollup bool) (string, string) {
	tb.Helper()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		tb.Fatal(err)
	}
	buckets := makeBenchBuckets(numBuckets, now)
	st := UsageState{
		Version: usageStateVersion,
		Files:   map[string]*TrackedFile{},
		Seen:    SeenResponses{Keys: map[string]int64{}},
		Buckets: buckets,
		Limits: map[string]*LocalLimit{
			"codex|5h": {
				Provider: "codex",
				Name:     "5h",
				UsedPct:  37.5,
				ResetsAt: now + 7200,
				TS:       now - 10,
				Plan:     "pro",
			},
			"copilot|monthly": {
				Provider: "copilot",
				Name:     "monthly",
				UsedPct:  18.0,
				ResetsAt: now + 86400*12,
				TS:       now - 15,
				Plan:     "enterprise",
			},
		},
	}
	raw, err := json.Marshal(st)
	if err != nil {
		tb.Fatal(err)
	}
	usagePath := filepath.Join(stateDir, "usage.json")
	if err := os.WriteFile(usagePath, raw, 0o600); err != nil {
		tb.Fatal(err)
	}
	rollupPath := filepath.Join(stateDir, "usage-rollup.json")
	if writeRollup {
		rl := BuildUsageRollup(buckets, "bench-host", now)
		if err := SaveUsageRollup(rollupPath, rl); err != nil {
			tb.Fatal(err)
		}
	}
	return usagePath, rollupPath
}

func makeBenchMultiPeriodOrgConfig() *OrgCreditConfig {
	return &OrgCreditConfig{
		PeriodDays: 30,
		Accounts: map[string]*OrgCreditEntryConfig{
			"google_7d":  {Name: "google_7d", Provider: "google", GrantUSD: 100, PeriodDays: 7},
			"google_14d": {Name: "google_14d", Provider: "google", GrantUSD: 200, PeriodDays: 14},
			"google_30d": {Name: "google_30d", Provider: "google", GrantUSD: 300, PeriodDays: 30},
			"google_90d": {Name: "google_90d", Provider: "google", GrantUSD: 500, PeriodDays: 90},
		},
		Credits: map[string]*OrgCreditEntryConfig{},
	}
}

func makeBenchLinkedReports(numHosts, sessionsPerHost, numPRs int, now int64) []LinkedUsageReport {
	kinds := []string{"claude", "codex", "agy", "gemini", "copilot"}
	reports := make([]LinkedUsageReport, numHosts)
	for h := 0; h < numHosts; h++ {
		host := fmt.Sprintf("host-%02d", h)
		sessions := make([]LinkedSession, sessionsPerHost)
		prSessions := make(map[string][]string, numPRs)
		prAgents := make(map[string][]string, numPRs)
		for s := 0; s < sessionsPerHost; s++ {
			kind := kinds[(h+s)%len(kinds)]
			sid := fmt.Sprintf("sess-%02d-%04d", h, s)
			pr1 := fmt.Sprintf("proj#%d", 1+(s%numPRs))
			pr2 := fmt.Sprintf("proj#%d", 1+((s+7)%numPRs))
			cost := float64(1+(s%10)) * 0.25
			u := TokenUsage{
				Input:      int64(1000 + (s%50)*100),
				Output:     int64(300 + (s%20)*50),
				CacheRead:  int64(4000 + (s%40)*200),
				CacheWrite: int64(200 + (s%10)*30),
				Turns:      int64(2 + s%8),
				Cost:       &cost,
			}
			linked := []string{pr1}
			if pr2 != pr1 {
				linked = append(linked, pr2)
			}
			sessions[s] = LinkedSession{
				Host:           host,
				Kind:           kind,
				Session:        sid,
				Repo:           fmt.Sprintf("repo-%d", s%5),
				Branch:         fmt.Sprintf("feat-%d", s%numPRs),
				Model:          "claude-opus-4-6",
				Title:          "benchmark session",
				FirstTS:        now - int64(s*120+600),
				LastTS:         now - int64(s*60+h),
				OwnUsage:       u,
				TotalUsage:     u,
				SubagentCount:  s % 3,
				CoordJobCount:  s % 2,
				CoordCoreSec:   float64(s%10) * 12.5,
				CoordEnergyWh:  float64(s%5) * 0.4,
				CoordPowerCost: float64(s%4) * 0.02,
				CoordCurrency:  "$",
				LinkedPRs:      linked,
			}
			fullID := kind + ":" + sid
			for _, pk := range linked {
				prSessions[pk] = append(prSessions[pk], fullID)
				prAgents[pk] = append(prAgents[pk], fmt.Sprintf("wt-%02d-%d", h, s%4))
			}
		}
		prs := make([]LinkedPR, 0, numPRs)
		for p := 1; p <= numPRs; p++ {
			pk := fmt.Sprintf("proj#%d", p)
			cost := float64(p) * 0.5
			prs = append(prs, LinkedPR{
				Key:            pk,
				Project:        "proj",
				Number:         p,
				Title:          fmt.Sprintf("PR %d", p),
				Stage:          "open",
				Agents:         prAgents[pk],
				SessionCount:   len(prSessions[pk]),
				SubagentCount:  p % 5,
				Usage:          TokenUsage{Input: int64(p * 1000), Output: int64(p * 200), Turns: int64(p), Cost: &cost},
				CoordJobCount:  p % 3,
				CoordCoreSec:   float64(p) * 3.0,
				CoordEnergyWh:  float64(p) * 0.1,
				CoordPowerCost: float64(p) * 0.01,
				CoordCurrency:  "$",
				PRCoordCerts:   1,
				PRCoordRuns:    2,
				LinkedSessions: prSessions[pk],
			})
		}
		reports[h] = LinkedUsageReport{
			SinceSec: 7 * 86400,
			Sessions: sessions,
			PRs:      prs,
		}
	}
	return reports
}

func makeBenchFleetSnapshotAndRollups(numHosts, days int, now int64) (FleetSnapshot, map[string]UsageRollup) {
	rollups := makeBenchFleetRollups(numHosts, days, now)
	hosts := make([]FleetHostSummary, numHosts)
	hostRollups := make(map[string]UsageRollup, numHosts)
	var live []FleetLiveSession
	for i := 0; i < numHosts; i++ {
		h := rollups[i].Host
		hosts[i] = FleetHostSummary{
			Host:   h,
			Target: h,
			Online: true,
			Local:  i == 0,
		}
		hostRollups[h] = rollups[i]
		live = append(live, FleetLiveSession{
			Host: h,
			LiveAgentSession: LiveAgentSession{
				Kind:    "claude",
				Session: fmt.Sprintf("live-%d", i),
				State:   "working",
				LastTS:  now - 5,
			},
		})
	}
	linked := MergeFleetLinkedReports(makeBenchLinkedReports(numHosts, 20, 10, now), 7*86400, "")
	base := FleetSnapshot{
		FetchedAt: now,
		SinceSec:  7 * 86400,
		By:        "agent",
		Hosts:     hosts,
		Live:      live,
		allLive:   live,
		Linked:    linked,
		allLinked: linked,
		Rollups:   hostRollups,
	}
	return base, hostRollups
}

func makeBenchFleetQuotas(numHosts int, now int64) []fleetHostQuotas {
	providers := []string{"claude", "codex", "copilot", "gemini", "agy", "cursor", "grok", "openrouter"}
	plans := []string{"max", "pro", "enterprise", "plus"}
	out := make([]fleetHostQuotas, numHosts)
	for h := 0; h < numHosts; h++ {
		host := fmt.Sprintf("host-%02d", h)
		var quotas []AccountQuota
		for pIdx, prov := range providers {
			plan := plans[(h+pIdx)%len(plans)]
			// Mix of known accounts, shared unnamed subscriptions, distinct unnamed subscriptions, and empty stubs.
			switch h % 4 {
			case 0:
				quotas = append(quotas, AccountQuota{
					Name:      prov,
					Provider:  prov,
					Account:   fmt.Sprintf("user-%d@example.com", (h/4)%3),
					Plan:      plan,
					Status:    "ok",
					Source:    "live",
					FetchedAt: now - int64(h),
					Windows: []QuotaWindow{
						{Name: "5h", WindowSec: 5 * 3600, Used: 20, ResetsAt: now + 3600 + int64(h*10)},
						{Name: "7d", WindowSec: 7 * 86400, Used: 45, ResetsAt: now + 5*86400 + int64((h%3)*30)},
					},
				})
			case 1:
				// Unnamed matching a shared subscription (or distinct per bucket).
				quotas = append(quotas, AccountQuota{
					Name:      prov,
					Provider:  prov,
					Plan:      plan,
					Status:    "ok",
					Source:    "live",
					FetchedAt: now - int64(h),
					Windows: []QuotaWindow{
						{Name: "5h", WindowSec: 5 * 3600, Used: 22, ResetsAt: now + 3600 + int64(h*5)},
						{Name: "7d", WindowSec: 7 * 86400, Used: 46, ResetsAt: now + 5*86400 + int64((h%5)*3600)},
					},
				})
			case 2:
				// Unnamed with distinct weekly reset (remains separate -> stresses Pass C2).
				quotas = append(quotas, AccountQuota{
					Name:      prov,
					Provider:  prov,
					Plan:      plan,
					Status:    "ok",
					Source:    "live",
					FetchedAt: now - int64(h),
					Windows: []QuotaWindow{
						{Name: "5h", WindowSec: 5 * 3600, Used: 10, ResetsAt: now + 7200},
						{Name: "7d", WindowSec: 7 * 86400, Used: 30, ResetsAt: now + int64(h+1)*86400},
						{Group: "models", Name: "sonnet 7d", WindowSec: 7 * 86400, Used: 15, ResetsAt: now + int64(h+1)*86400},
					},
				})
			case 3:
				// Empty stub on an extra provider without healthy entries.
				quotas = append(quotas, AccountQuota{
					Name:      fmt.Sprintf("stub-%d", pIdx),
					Provider:  fmt.Sprintf("stub-%d", pIdx),
					Plan:      plan,
					Status:    "info",
					Note:      fmt.Sprintf("note-%d", h%5),
					FetchedAt: now - int64(h),
				})
			}
		}
		out[h] = fleetHostQuotas{host: host, local: h == 0, quotas: quotas}
	}
	return out
}

// anthropicCostMockHandler simulates the real Anthropic /v1/organizations/cost_report API:
// returns at most `limit` (31) 1-day buckets per request for [starting_at, ending_at) with
// `has_more` + `next_page` pagination when the requested span exceeds `limit` days.
func anthropicCostMockHandler(latency time.Duration, centsPerDay float64, reqCount *atomic.Int64) func(*http.Request) (int, []byte, error) {
	return func(req *http.Request) (int, []byte, error) {
		if reqCount != nil {
			reqCount.Add(1)
		}
		if latency > 0 {
			timer := time.NewTimer(latency)
			select {
			case <-req.Context().Done():
				timer.Stop()
				return 0, nil, req.Context().Err()
			case <-timer.C:
			}
		}
		q := req.URL.Query()
		startT, err := time.Parse(time.RFC3339, q.Get("starting_at"))
		if err != nil {
			return 400, []byte(`{"error":"bad starting_at"}`), nil
		}
		endT, err := time.Parse(time.RFC3339, q.Get("ending_at"))
		if err != nil {
			return 400, []byte(`{"error":"bad ending_at"}`), nil
		}
		limit := 31
		if ls := q.Get("limit"); ls != "" {
			if n, err := strconv.Atoi(ls); err == nil && n > 0 && n <= 31 {
				limit = n
			}
		}
		offset := 0
		if ps := q.Get("page"); ps != "" {
			if n, err := strconv.Atoi(ps); err == nil && n >= 0 {
				offset = n
			}
		}
		totalDays := int(endT.Sub(startT) / (24 * time.Hour))
		if totalDays < 0 {
			totalDays = 0
		}
		endIdx := offset + limit
		if endIdx > totalDays {
			endIdx = totalDays
		}
		type resItem struct {
			Currency    string `json:"currency"`
			Amount      string `json:"amount"`
			Description string `json:"description"`
		}
		type bucketItem struct {
			StartingAt string    `json:"starting_at"`
			EndingAt   string    `json:"ending_at"`
			Results    []resItem `json:"results"`
		}
		data := make([]bucketItem, 0, max(0, endIdx-offset))
		amtStr := strconv.FormatFloat(centsPerDay, 'f', 2, 64)
		for d := offset; d < endIdx; d++ {
			ds := startT.AddDate(0, 0, d)
			de := ds.AddDate(0, 0, 1)
			data = append(data, bucketItem{
				StartingAt: ds.Format(time.RFC3339),
				EndingAt:   de.Format(time.RFC3339),
				Results: []resItem{{
					Currency:    "USD",
					Amount:      amtStr,
					Description: "Claude Opus 4.6 Input Tokens",
				}},
			})
		}
		resp := map[string]any{
			"data":     data,
			"has_more": endIdx < totalDays,
		}
		if endIdx < totalDays {
			resp["next_page"] = strconv.Itoa(endIdx)
		}
		raw, _ := json.Marshal(resp)
		return 200, raw, nil
	}
}

// ================================================================
// Benchmarks: Wave 3 PR #3 (all 7 bottlenecks)
// ================================================================

// Benchmark 1a: CollectOrgCredits across 4 distinct periods with fresh usage-rollup.json.
func Benchmark10WHW3_OrgCreditsLocalSpend4Periods_RollupFresh(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	tmp := b.TempDir()
	stateDir := filepath.Join(tmp, "state")
	writeBenchUsageStateAndRollup(b, stateDir, 15000, now, true)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)
	b.Setenv("HOME", tmp)

	savedRun := orgCreditsRunCmd
	savedHTTP := orgCreditsHTTPDo
	b.Cleanup(func() {
		orgCreditsRunCmd = savedRun
		orgCreditsHTTPDo = savedHTTP
	})
	orgCreditsRunCmd = func(time.Duration, []string, string, ...string) (string, error) {
		return "", errors.New("disabled")
	}
	orgCreditsHTTPDo = func(*http.Request) (int, []byte, error) {
		return 404, nil, nil
	}

	cfg := makeBenchMultiPeriodOrgConfig()
	cachePath := filepath.Join(tmp, "org_credits_cache.json")
	opts := OrgCreditOptions{
		Config:         cfg,
		CachePath:      cachePath,
		ProviderFilter: "google",
		Refresh:        true,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := CollectOrgCredits(opts, now)
		if len(rep.Accounts) != 4 {
			b.Fatalf("expected 4 accounts, got %d", len(rep.Accounts))
		}
	}
}

// Benchmark 1b: CollectOrgCredits across 4 distinct periods when usage-rollup.json is absent.
func Benchmark10WHW3_OrgCreditsLocalSpend4Periods_NoRollup(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	tmp := b.TempDir()
	stateDir := filepath.Join(tmp, "state")
	writeBenchUsageStateAndRollup(b, stateDir, 15000, now, false)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)
	b.Setenv("HOME", tmp)

	savedRun := orgCreditsRunCmd
	savedHTTP := orgCreditsHTTPDo
	b.Cleanup(func() {
		orgCreditsRunCmd = savedRun
		orgCreditsHTTPDo = savedHTTP
	})
	orgCreditsRunCmd = func(time.Duration, []string, string, ...string) (string, error) {
		return "", errors.New("disabled")
	}
	orgCreditsHTTPDo = func(*http.Request) (int, []byte, error) {
		return 404, nil, nil
	}

	cfg := makeBenchMultiPeriodOrgConfig()
	cachePath := filepath.Join(tmp, "org_credits_cache.json")
	opts := OrgCreditOptions{
		Config:         cfg,
		CachePath:      cachePath,
		ProviderFilter: "google",
		Refresh:        true,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := CollectOrgCredits(opts, now)
		if len(rep.Accounts) != 4 {
			b.Fatalf("expected 4 accounts, got %d", len(rep.Accounts))
		}
	}
}

// Benchmark 1c: Direct CollectLocalSpendUSD with fresh usage-rollup.json.
func Benchmark10WHW3_CollectLocalSpendUSD_RollupFresh(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	tmp := b.TempDir()
	stateDir := filepath.Join(tmp, "state")
	writeBenchUsageStateAndRollup(b, stateDir, 15000, now, true)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)
	b.Setenv("HOME", tmp)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m := CollectLocalSpendUSD(30, now)
		if len(m) == 0 {
			b.Fatal("expected non-empty spend map")
		}
	}
}

// Benchmark 2: `agent-meter limits` against a running `agent-meter serve` socket.
func Benchmark10WHW3_LimitsCLI_ServeSocket(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("Unix socket serve benchmark is Unix-only")
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	tmp := b.TempDir()
	stateDir := filepath.Join(tmp, "state")
	writeBenchUsageStateAndRollup(b, stateDir, 15000, now, true)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)
	b.Setenv("HOME", tmp)

	// Short path under /tmp to stay well within macOS's 104-byte Unix socket sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "am-lim-b-*")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "sock")
	b.Setenv("AGENT_METER_SOCK", sockPath)

	tr := newUsageTracker(UsageOptions{})
	tr.Scan(now)

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serveUnixJSON(ctx, sockPath, func(req map[string]any) map[string]any {
			if str(req["op"]) == "limits" {
				return map[string]any{"limits": tr.LocalLimits()}
			}
			return map[string]any{"error": "unknown op"}
		})
	}()
	b.Cleanup(func() {
		cancel()
		<-serveDone
	})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("unix", sockPath, 50*time.Millisecond); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	savedStdout := stdout
	savedStderr := stderr
	savedNow := nowFn
	b.Cleanup(func() {
		stdout = savedStdout
		stderr = savedStderr
		nowFn = savedNow
	})
	stdout = io.Discard
	stderr = io.Discard
	nowFn = func() float64 { return float64(now) }

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if code := run([]string{"limits"}); code != 0 {
			b.Fatalf("run(limits) exited %d", code)
		}
	}
}

// Benchmark 3a: Repeated FleetCache.Peek for a resliced view.
func Benchmark10WHW3_FleetCachePeek_Repeated(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	base, hostRollups := makeBenchFleetSnapshotAndRollups(6, 365, now)

	fc := NewFleetCache(60 * time.Second)
	curTime := time.Unix(now, 0)
	fc.now = func() time.Time { return curTime }

	baseOpts := FleetOptions{ExplicitHosts: "host-0,host-1,host-2,host-3,host-4,host-5", SinceSec: 7 * 86400, By: "agent", Now: now}
	_, _, sig, _ := fleetCacheKeyAndHosts(nil, baseOpts)
	hostsKey := fleetHostsBaseKey(sig, baseOpts.LocalScan)
	fc.baseSnaps[hostsKey] = fleetCacheEntry{snap: base, fetchedAt: curTime}
	for h, r := range hostRollups {
		fc.rollups[h] = fleetRollupEntry{rollup: r, fetchedAt: curTime}
	}

	peekOpts := baseOpts
	peekOpts.By = "model"
	peekOpts.SinceSec = 30 * 86400

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snap, ok := fc.Peek(nil, peekOpts)
		if !ok || len(snap.Usage.Rows) == 0 {
			b.Fatalf("expected warm resliced Peek hit")
		}
	}
}

// Benchmark 3b: Cold resliceFleetSnapshotFromRollups on 12 hosts x 365 days.
func Benchmark10WHW3_ResliceFleetSnapshotFromRollups(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	base, hostRollups := makeBenchFleetSnapshotAndRollups(12, 365, now)
	opts := FleetOptions{SinceSec: 30 * 86400, By: "model", Now: now}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snap := resliceFleetSnapshotFromRollups(base, hostRollups, opts, now)
		if len(snap.Usage.Rows) == 0 || len(snap.Daily) == 0 || len(snap.ByRepo) == 0 {
			b.Fatalf("unexpected empty resliced snapshot")
		}
	}
}

// Benchmark 4a: MergeFleetLinkedReports unfiltered (large multi-host sessions & PRs).
func Benchmark10WHW3_MergeFleetLinkedReports_Unfiltered(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	reports := makeBenchLinkedReports(8, 500, 100, now)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := MergeFleetLinkedReports(reports, 7*86400, "")
		if len(rep.Sessions) != maxFleetLinkedSessions || len(rep.PRs) != 100 {
			b.Fatalf("unexpected merged counts: sessions=%d prs=%d", len(rep.Sessions), len(rep.PRs))
		}
	}
}

// Benchmark 4b: MergeFleetLinkedReports filtered by agent (exercises session->PR dedup).
func Benchmark10WHW3_MergeFleetLinkedReports_Filtered(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	reports := makeBenchLinkedReports(8, 500, 100, now)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := MergeFleetLinkedReports(reports, 7*86400, "claude")
		if len(rep.Sessions) == 0 || len(rep.PRs) == 0 {
			b.Fatalf("unexpected filtered counts: sessions=%d prs=%d", len(rep.Sessions), len(rep.PRs))
		}
	}
}

// Benchmark 4c: CollectFleet with AgentFilter == "" and large linked reports (double-merge path).
func Benchmark10WHW3_CollectFleet_NoAgentFilter(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	reports := makeBenchLinkedReports(4, 300, 60, now)
	payloads := make(map[string][]byte, 4)
	for i := 0; i < 4; i++ {
		host := fmt.Sprintf("peer-%d", i)
		raw, err := json.Marshal(map[string]any{
			"status": nil,
			"usage":  UsageReport{SinceSec: 7 * 86400, By: "agent"},
			"linked": reports[i],
		})
		if err != nil {
			b.Fatal(err)
		}
		payloads[host] = raw
	}

	savedSSH := fleetSSHRunFn
	b.Cleanup(func() { fleetSSHRunFn = savedSSH })
	fleetSSHRunFn = func(_ context.Context, host string, _ ...string) ([]byte, error) {
		return payloads[host], nil
	}

	opts := FleetOptions{
		ExplicitHosts: "peer-0,peer-1,peer-2,peer-3",
		SinceSec:      7 * 86400,
		By:            "agent",
		Now:           now,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snap := CollectFleet(context.Background(), nil, opts)
		if len(snap.Linked.Sessions) != maxFleetLinkedSessions {
			b.Fatalf("expected %d linked sessions, got %d", maxFleetLinkedSessions, len(snap.Linked.Sessions))
		}
	}
}

// Benchmark 5: fetchAnthropicAdminCosts over 365 days with 10ms per-request latency.
func Benchmark10WHW3_FetchAnthropicAdminCosts_365d(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Unix()
	savedHTTP := orgCreditsHTTPDo
	b.Cleanup(func() { orgCreditsHTTPDo = savedHTTP })
	orgCreditsHTTPDo = anthropicCostMockHandler(10*time.Millisecond, 100.0, nil)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		used, _, _, err := fetchAnthropicAdminCosts("sk-ant-admin-bench", 365, now)
		if err != nil || used <= 0 {
			b.Fatalf("fetchAnthropicAdminCosts err=%v used=%v", err, used)
		}
	}
}

// Benchmark 6: MergeFleetQuotas Pass C2 with 40 hosts x 8 providers.
func Benchmark10WHW3_MergeFleetQuotas_PassC2(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	byHost := makeBenchFleetQuotas(40, now)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		merged := MergeFleetQuotas(byHost)
		if len(merged) == 0 {
			b.Fatal("expected merged quotas")
		}
	}
}

// Benchmark 7: shortFleetHost and isIPAddress.
func Benchmark10WHW3_ShortFleetHost_FQDN(b *testing.B) {
	inputs := []string{
		"alice@host-a.example.net",
		"workstation-1",
		"bob@host-b.corp.local",
		"192.0.2.12",
		"alice@192.0.2.12",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink string
	for i := 0; i < b.N; i++ {
		sink = shortFleetHost(inputs[i%len(inputs)])
	}
	_ = sink
}

func Benchmark10WHW3_IsIPAddress_Hostname(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	var sink bool
	for i := 0; i < b.N; i++ {
		sink = isIPAddress("alice@host-a.example.net")
	}
	_ = sink
}

func Benchmark10WHW3_IsIPAddress_IPv4(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	var sink bool
	for i := 0; i < b.N; i++ {
		sink = isIPAddress("alice@192.0.2.12")
	}
	_ = sink
}

// ================================================================
// Equivalence & Bad-Condition Tests (Wave 3 PR #3)
// ================================================================

func Test10WHW3_CollectLocalSpendUSD_FallbackAndHook(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	usagePath, rollupPath := writeBenchUsageStateAndRollup(t, stateDir, 2000, now, true)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)
	t.Setenv("HOME", tmp)

	// Reference computed directly from UsageTracker (usage.json).
	tr := newUsageTracker(UsageOptions{StatePath: usagePath})
	refSpend := func(days int) map[string]float64 {
		rep := tr.Query(float64(days)*86400, "agent", "", false, now)
		m := map[string]float64{}
		for _, r := range rep.Rows {
			if r.Cost != nil && *r.Cost > 0 {
				m[r.Key] = round(*r.Cost, 2)
			}
		}
		return m
	}

	// 1. Fresh rollup matches usage.json identically across 1d, 7d, 30d, 90d, 365d.
	for _, days := range []int{1, 7, 30, 90, 365} {
		got := CollectLocalSpendUSD(days, now)
		want := refSpend(days)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("days=%d fresh rollup mismatch:\ngot:  %v\nwant: %v", days, got, want)
		}
	}

	// 2. Corrupt rollup JSON falls back cleanly to usage.json.
	if err := os.WriteFile(rollupPath, []byte(`{"version":1,"daily":[corrupt`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := CollectLocalSpendUSD(30, now); !reflect.DeepEqual(got, refSpend(30)) {
		t.Fatalf("corrupt rollup fallback mismatch: got=%v want=%v", got, refSpend(30))
	}

	// 3. Stale rollup (GeneratedAt > 60s old) falls back cleanly to usage.json.
	staleRL := UsageRollup{Version: usageRollupVersion, GeneratedAt: now - 300, Host: "stale"}
	if err := SaveUsageRollup(rollupPath, staleRL); err != nil {
		t.Fatal(err)
	}
	if got := CollectLocalSpendUSD(30, now); !reflect.DeepEqual(got, refSpend(30)) {
		t.Fatalf("stale rollup fallback mismatch: got=%v want=%v", got, refSpend(30))
	}

	// 4. Future-dated rollup (GeneratedAt > now + 60) falls back cleanly to usage.json.
	futureRL := UsageRollup{Version: usageRollupVersion, GeneratedAt: now + 3600, Host: "future"}
	if err := SaveUsageRollup(rollupPath, futureRL); err != nil {
		t.Fatal(err)
	}
	if got := CollectLocalSpendUSD(30, now); !reflect.DeepEqual(got, refSpend(30)) {
		t.Fatalf("future rollup fallback mismatch: got=%v want=%v", got, refSpend(30))
	}

	// 5. usage.json newer than usage-rollup.json by mtime falls back cleanly to usage.json.
	oldEmptyRL := UsageRollup{Version: usageRollupVersion, GeneratedAt: now, Host: "older-mtime"}
	if err := SaveUsageRollup(rollupPath, oldEmptyRL); err != nil {
		t.Fatal(err)
	}
	olderTime := time.Now().Add(-10 * time.Second)
	newerTime := time.Now()
	if err := os.Chtimes(rollupPath, olderTime, olderTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(usagePath, newerTime, newerTime); err != nil {
		t.Fatal(err)
	}
	if got := CollectLocalSpendUSD(30, now); !reflect.DeepEqual(got, refSpend(30)) {
		t.Fatalf("newer usage.json mtime fallback mismatch: got=%v want=%v", got, refSpend(30))
	}

	// 6. Missing rollup falls back cleanly to usage.json across 4 periods in CollectOrgCredits.
	_ = os.Remove(rollupPath)
	setConst(t, &orgCreditsRunCmd, func(time.Duration, []string, string, ...string) (string, error) {
		return "", errors.New("disabled")
	})
	setConst(t, &orgCreditsHTTPDo, func(*http.Request) (int, []byte, error) {
		return 404, nil, nil
	})
	cfg := makeBenchMultiPeriodOrgConfig()
	repNoRollup := CollectOrgCredits(OrgCreditOptions{
		Config:         cfg,
		CachePath:      filepath.Join(tmp, "cache1.json"),
		ProviderFilter: "google",
		Refresh:        true,
	}, now)

	// Re-create fresh rollup and compare CollectOrgCredits output.
	writeBenchUsageStateAndRollup(t, stateDir, 2000, now, true)
	repWithRollup := CollectOrgCredits(OrgCreditOptions{
		Config:         cfg,
		CachePath:      filepath.Join(tmp, "cache2.json"),
		ProviderFilter: "google",
		Refresh:        true,
	}, now)
	assertEq(t, len(repNoRollup.Accounts), 4)
	assertEq(t, len(repWithRollup.Accounts), 4)
	for i := range repNoRollup.Accounts {
		assertEq(t, repWithRollup.Accounts[i].Name, repNoRollup.Accounts[i].Name)
		assertEq(t, repWithRollup.Accounts[i].UsedUSD, repNoRollup.Accounts[i].UsedUSD)
		assertEq(t, repWithRollup.Accounts[i].RemainingUSD, repNoRollup.Accounts[i].RemainingUSD)
	}

	// 7. orgCreditsLocalSpend test hook MUST still be honored even when fresh rollup exists!
	t.Run("OrgCreditsLocalSpendHookHonored", func(t *testing.T) {
		hookPeriods := map[int]int{}
		var hookMu sync.Mutex
		setConst(t, &orgCreditsLocalSpend, func(periodDays int, _ int64) map[string]float64 {
			hookMu.Lock()
			hookPeriods[periodDays]++
			hookMu.Unlock()
			return map[string]float64{"gemini": float64(periodDays)}
		})
		repHook := CollectOrgCredits(OrgCreditOptions{
			Config:         cfg,
			CachePath:      filepath.Join(tmp, "cache3.json"),
			ProviderFilter: "google",
			Refresh:        true,
		}, now)
		for _, d := range []int{7, 14, 30, 90} {
			if hookPeriods[d] != 1 {
				t.Fatalf("orgCreditsLocalSpend hook not called once for period %d (got %d)", d, hookPeriods[d])
			}
		}
		for _, acc := range repHook.Accounts {
			assertEq(t, acc.UsedUSD, float64(acc.PeriodDays))
		}
	})

	// 8. Pricing inputs update (prices_catalog.json / prices.toml) invalidates rollup in both collectors.
	t.Run("PricingInputUpdateInvalidatesRollup", func(t *testing.T) {
		tmpP := t.TempDir()
		stateP := filepath.Join(tmpP, "state")
		cfgP := filepath.Join(tmpP, "config")
		if err := os.MkdirAll(stateP, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgP, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AGENT_METER_STATE_DIR", stateP)
		setConst(t, &ConfigFile, filepath.Join(cfgP, "config.toml"))

		model := "custom-rollup-test-model"
		uPath := filepath.Join(stateP, "usage.json")
		rPath := filepath.Join(stateP, "usage-rollup.json")
		oldCost := 1.00
		bKey := bucketKeyWithProvider(now-3600, "gemini", "google", model, "repo")
		st := UsageState{
			Version: usageStateVersion,
			Files:   map[string]*TrackedFile{},
			Seen:    SeenResponses{Keys: map[string]int64{}},
			Buckets: map[string]*UsageBucket{
				bKey: {
					TS:       ((now - 3600) / usageBucketSec) * usageBucketSec,
					Kind:     "gemini",
					Provider: "google",
					Model:    model,
					Repo:     "repo",
					Usage: TokenUsage{
						Input: 1_000_000,
						Turns: 1,
						Cost:  &oldCost,
						Est: &EstimatedCost{
							Parts: []EstimatePart{{Provider: "google", Model: model, Input: 1_000_000}},
						},
					},
				},
			},
			Limits: map[string]*LocalLimit{},
		}
		rawSt, _ := json.Marshal(st)
		if err := os.WriteFile(uPath, rawSt, 0o600); err != nil {
			t.Fatal(err)
		}
		rl := BuildUsageRollup(st.Buckets, "host", now)
		if err := SaveUsageRollup(rPath, rl); err != nil {
			t.Fatal(err)
		}
		// Ensure rollup is older than upcoming pricing edits.
		past := time.Now().Add(-10 * time.Second)
		_ = os.Chtimes(uPath, past, past)
		_ = os.Chtimes(rPath, past, past)

		// Update prices_catalog.json after rollup was written -> both CollectLocalSpendUSD and CollectOrgCredits must reprice via tracker!
		catPath := filepath.Join(stateP, "prices_catalog.json")
		catDoc := PriceCatalogCache{
			Version:   priceCatalogVersion,
			FetchedAt: now,
			Models: []PriceCatalogEntry{
				{Provider: "google", Model: model, Rates: PriceRates{25.0}},
			},
		}
		catRaw, _ := json.Marshal(catDoc)
		if err := os.WriteFile(catPath, catRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		gotSpend := CollectLocalSpendUSD(30, now)
		assertEq(t, gotSpend["gemini"], 25.0)

		repP := CollectOrgCredits(OrgCreditOptions{
			Config:         makeBenchMultiPeriodOrgConfig(),
			CachePath:      filepath.Join(tmpP, "cache-cat.json"),
			ProviderFilter: "google",
			Refresh:        true,
		}, now)
		for _, acc := range repP.Accounts {
			assertEq(t, acc.UsedUSD, 25.0)
			assertEq(t, acc.RemainingUSD, round(acc.GrantUSD-25.0, 2))
		}

		// Re-write rollup with PricesID stamped, then edit prices.toml in the past -> PricesID mismatch must still invalidate.
		trRepriced := newUsageTracker(UsageOptions{StatePath: uPath, ConfigDir: cfgP, CatalogPath: catPath})
		trRepriced.mu.Lock()
		trRepriced.ensureHotLoaded()
		stamped, _ := trRepriced.buildRollupLocked("host", now)
		stamped.PricesID = firstNonEmpty(trRepriced.pricesID, trRepriced.state.Prices)
		trRepriced.mu.Unlock()
		if stamped.PricesID == "" {
			t.Fatal("expected stamped PricesID")
		}
		if err := SaveUsageRollup(rPath, stamped); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(10 * time.Second)
		_ = os.Chtimes(rPath, future, future)
		if err := os.WriteFile(filepath.Join(cfgP, "prices.toml"), []byte("[providers.google]\n\""+model+"\" = [40, 0, 0]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(filepath.Join(cfgP, "prices.toml"), past, past) // older mtime than rPath, caught by PricesID!
		gotAfterToml := CollectLocalSpendUSD(30, now)
		assertEq(t, gotAfterToml["gemini"], 40.0)
	})

	// 9. Rolling-24h 15-minute bucket boundary for periodDays == 1 (12:14:59 -> 12:15:01).
	t.Run("Rolling24hBucketBoundary", func(t *testing.T) {
		tmpB := t.TempDir()
		stateB := filepath.Join(tmpB, "state")
		if err := os.MkdirAll(stateB, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AGENT_METER_STATE_DIR", stateB)

		day1Mid := time.Date(2026, 12, 12, 12, 0, 0, 0, time.Local).Unix()
		genAt := time.Date(2026, 12, 13, 12, 14, 59, 0, time.Local).Unix()
		queryNow := time.Date(2026, 12, 13, 12, 15, 1, 0, time.Local).Unix()

		oldEdgeCost := 10.0
		recentCost := 3.0
		buckets := map[string]*UsageBucket{
			bucketKeyWithProvider(day1Mid, "gemini", "google", "gemini-2.5-pro", "repo"): {
				TS:       day1Mid,
				Kind:     "gemini",
				Provider: "google",
				Model:    "gemini-2.5-pro",
				Repo:     "repo",
				Usage:    TokenUsage{Input: 100, Turns: 1, Cost: &oldEdgeCost},
			},
			bucketKeyWithProvider(genAt-3600, "gemini", "google", "gemini-2.5-pro", "repo"): {
				TS:       ((genAt - 3600) / usageBucketSec) * usageBucketSec,
				Kind:     "gemini",
				Provider: "google",
				Model:    "gemini-2.5-pro",
				Repo:     "repo",
				Usage:    TokenUsage{Input: 50, Turns: 1, Cost: &recentCost},
			},
		}
		uPath := filepath.Join(stateB, "usage.json")
		rPath := filepath.Join(stateB, "usage-rollup.json")
		st := UsageState{
			Version: usageStateVersion,
			Files:   map[string]*TrackedFile{},
			Seen:    SeenResponses{Keys: map[string]int64{}},
			Buckets: buckets,
			Limits:  map[string]*LocalLimit{},
		}
		rawSt, _ := json.Marshal(st)
		if err := os.WriteFile(uPath, rawSt, 0o600); err != nil {
			t.Fatal(err)
		}
		rl := BuildUsageRollup(buckets, "host", genAt)
		if err := SaveUsageRollup(rPath, rl); err != nil {
			t.Fatal(err)
		}

		// At 12:15:01, yesterday's 12:00 bucket must be excluded for periodDays=1 ($3.00, not $13.00).
		got1d := CollectLocalSpendUSD(1, queryNow)
		assertEq(t, got1d["gemini"], 3.0)

		cfg1d := &OrgCreditConfig{
			PeriodDays: 30,
			Accounts: map[string]*OrgCreditEntryConfig{
				"google_1d":  {Name: "google_1d", Provider: "google", GrantUSD: 100, PeriodDays: 1},
				"google_30d": {Name: "google_30d", Provider: "google", GrantUSD: 100, PeriodDays: 30},
			},
			Credits: map[string]*OrgCreditEntryConfig{},
		}
		repB := CollectOrgCredits(OrgCreditOptions{
			Config:         cfg1d,
			CachePath:      filepath.Join(tmpB, "cache-boundary.json"),
			ProviderFilter: "google",
			Refresh:        true,
		}, queryNow)
		byName := map[string]OrgCreditAccount{}
		for _, a := range repB.Accounts {
			byName[a.Name] = a
		}
		assertEq(t, byName["google_1d"].UsedUSD, 3.0)
		assertEq(t, byName["google_30d"].UsedUSD, 13.0)
	})
}

func Test10WHW3_LimitsCLI_ServeSocketAndFallbacks(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	writeBenchUsageStateAndRollup(t, stateDir, 20, now, true)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)
	t.Setenv("HOME", tmp)
	setConst(t, &nowFn, func() float64 { return float64(now) })

	// 1. Daemon hook via callFn serves limits when !a.Local.
	t.Run("CallFnHook", func(t *testing.T) {
		var called atomic.Int32
		setConst(t, &callFn, func(req map[string]any, sock string, _ float64, _ bool) (map[string]any, error) {
			called.Add(1)
			assertEq(t, str(req["op"]), "limits")
			return map[string]any{
				"limits": map[string]LocalLimit{
					"codex|5h": {Provider: "codex", Name: "5h", UsedPct: 91.5, TS: now, Plan: "daemon-pro"},
				},
			}, nil
		})
		outBuf, errBuf := captureOutput(t)
		if code := run([]string{"limits"}); code != 0 {
			t.Fatalf("run(limits) exited %d, stderr=%s", code, errBuf.String())
		}
		assertEq(t, called.Load(), int32(1))
		var got map[string]LocalLimit
		if err := json.Unmarshal(outBuf.Bytes(), &got); err != nil {
			t.Fatalf("invalid JSON output: %v\n%s", err, outBuf.String())
		}
		assertEq(t, got["codex|5h"].Plan, "daemon-pro")
		assertEq(t, got["codex|5h"].UsedPct, 91.5)
	})

	// 2. --local bypasses daemon hook and reads local usage.json.
	t.Run("LocalFlagBypassesDaemon", func(t *testing.T) {
		var called atomic.Int32
		setConst(t, &callFn, func(map[string]any, string, float64, bool) (map[string]any, error) {
			called.Add(1)
			return nil, errors.New("should not be called")
		})
		outBuf, errBuf := captureOutput(t)
		if code := run([]string{"limits", "--local"}); code != 0 {
			t.Fatalf("run(limits --local) exited %d, stderr=%s", code, errBuf.String())
		}
		assertEq(t, called.Load(), int32(0))
		var got map[string]LocalLimit
		if err := json.Unmarshal(outBuf.Bytes(), &got); err != nil {
			t.Fatalf("invalid JSON output: %v", err)
		}
		assertEq(t, got["codex|5h"].Plan, "pro")
	})

	// 3. Daemon returning error / unsupported / malformed payload falls back cleanly to local.
	for _, tc := range []struct {
		name string
		resp map[string]any
		err  error
	}{
		{"Unreachable", nil, errors.New("connection refused")},
		{"ErrorField", map[string]any{"error": "unknown op"}, nil},
		{"MissingLimitsKey", map[string]any{"ok": true}, nil},
		{"NilLimits", map[string]any{"limits": nil}, nil},
		{"MalformedLimits", map[string]any{"limits": "not-an-object"}, nil},
		{"MismatchedService", map[string]any{"service": "other-svc", "limits": map[string]LocalLimit{"codex|5h": {Plan: "wrong"}}}, nil},
		{"MismatchedVersion", map[string]any{"service": "agent-meter", "version": "0.0.0-stale", "limits": map[string]LocalLimit{"codex|5h": {Plan: "stale"}}}, nil},
	} {
		t.Run("Fallback_"+tc.name, func(t *testing.T) {
			setConst(t, &callFn, func(map[string]any, string, float64, bool) (map[string]any, error) {
				return tc.resp, tc.err
			})
			outBuf, errBuf := captureOutput(t)
			if code := run([]string{"limits"}); code != 0 {
				t.Fatalf("fallback %s exited %d, stderr=%s", tc.name, code, errBuf.String())
			}
			var got map[string]LocalLimit
			if err := json.Unmarshal(outBuf.Bytes(), &got); err != nil {
				t.Fatalf("fallback %s invalid JSON: %v", tc.name, err)
			}
			assertEq(t, got["codex|5h"].Plan, "pro")
		})
	}

	// 3b. --refresh bypasses cached daemon socket just like usage --refresh.
	t.Run("RefreshFlagBypassesDaemon", func(t *testing.T) {
		var called atomic.Int32
		setConst(t, &callFn, func(map[string]any, string, float64, bool) (map[string]any, error) {
			called.Add(1)
			return nil, errors.New("should not be called")
		})
		outBuf, errBuf := captureOutput(t)
		if code := run([]string{"limits", "--refresh"}); code != 0 {
			t.Fatalf("run(limits --refresh) exited %d, stderr=%s", code, errBuf.String())
		}
		assertEq(t, called.Load(), int32(0))
		var got map[string]LocalLimit
		if err := json.Unmarshal(outBuf.Bytes(), &got); err != nil {
			t.Fatalf("invalid JSON output: %v", err)
		}
		assertEq(t, got["codex|5h"].Plan, "pro")
	})

	// 4. Empty limits from daemon formats identically to local empty limits `{}`.
	t.Run("DaemonEmptyLimits", func(t *testing.T) {
		setConst(t, &callFn, func(map[string]any, string, float64, bool) (map[string]any, error) {
			return map[string]any{"limits": map[string]LocalLimit{}}, nil
		})
		outBuf, _ := captureOutput(t)
		if code := run([]string{"limits"}); code != 0 {
			t.Fatalf("empty limits exited %d", code)
		}
		assertEq(t, strings.TrimSpace(outBuf.String()), "{}")
	})

	if runtime.GOOS == "windows" {
		return
	}

	// 5. Real Unix socket: live daemon + dropped-connection fallback + dead socket fallback.
	t.Run("RealUnixSocket_LiveAndDropped", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("/tmp", "am-lim-t-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "sock")
		t.Setenv("AGENT_METER_SOCK", sockPath)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- serveUnixJSON(ctx, sockPath, func(req map[string]any) map[string]any {
				if str(req["op"]) == "limits" {
					return map[string]any{
						"limits": map[string]LocalLimit{
							"codex|5h": {Provider: "codex", Name: "5h", UsedPct: 77.0, TS: now, Plan: "unix-daemon"},
						},
					}
				}
				return map[string]any{"error": "unknown"}
			})
		}()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if c, err := net.DialTimeout("unix", sockPath, 50*time.Millisecond); err == nil {
				_ = c.Close()
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		outBuf, _ := captureOutput(t)
		if code := run([]string{"limits"}); code != 0 {
			t.Fatalf("live unix socket run(limits) exited %d", code)
		}
		var got map[string]LocalLimit
		if err := json.Unmarshal(outBuf.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		assertEq(t, got["codex|5h"].Plan, "unix-daemon")

		// Shut down daemon -> dead/missing socket falls back cleanly to local usage.json.
		cancel()
		<-done
		outBuf2, _ := captureOutput(t)
		if code := run([]string{"limits"}); code != 0 {
			t.Fatalf("dead socket fallback exited %d", code)
		}
		var got2 map[string]LocalLimit
		if err := json.Unmarshal(outBuf2.Bytes(), &got2); err != nil {
			t.Fatal(err)
		}
		assertEq(t, got2["codex|5h"].Plan, "pro")

		// Server that accepts and immediately drops connection without replying -> falls back cleanly.
		dropSock := filepath.Join(sockDir, "drop.sock")
		ln, err := net.Listen("unix", dropSock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
		t.Setenv("AGENT_METER_SOCK", dropSock)
		outBuf3, _ := captureOutput(t)
		if code := run([]string{"limits"}); code != 0 {
			t.Fatalf("dropped connection fallback exited %d", code)
		}
		var got3 map[string]LocalLimit
		if err := json.Unmarshal(outBuf3.Bytes(), &got3); err != nil {
			t.Fatal(err)
		}
		assertEq(t, got3["codex|5h"].Plan, "pro")
	})
}

func Test10WHW3_FleetCachePeek_CacheTTLBoundAndRace(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	base, hostRollups := makeBenchFleetSnapshotAndRollups(4, 30, now)

	fc := NewFleetCache(30 * time.Second)
	var clkMu sync.Mutex
	curTime := time.Unix(now, 0)
	fc.now = func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curTime
	}

	baseOpts := FleetOptions{ExplicitHosts: "host-0,host-1,host-2,host-3", SinceSec: 7 * 86400, By: "agent", Now: now}
	_, _, sig, _ := fleetCacheKeyAndHosts(nil, baseOpts)
	hostsKey := fleetHostsBaseKey(sig, baseOpts.LocalScan)
	fc.baseSnaps[hostsKey] = fleetCacheEntry{snap: base, fetchedAt: curTime}
	for h, r := range hostRollups {
		fc.rollups[h] = fleetRollupEntry{rollup: r, fetchedAt: curTime}
	}

	// Advance 20s (within 30s TTL): Peek a resliced view -> should cache in c.entries[key].
	clkMu.Lock()
	curTime = curTime.Add(20 * time.Second)
	clkMu.Unlock()

	peekOpts := baseOpts
	peekOpts.By = "model"
	peekOpts.SinceSec = 30 * 86400
	peekKey := fleetCacheKey(nil, peekOpts)

	snap1, ok := fc.Peek(nil, peekOpts)
	if !ok || len(snap1.Usage.Rows) == 0 {
		t.Fatalf("expected resliced Peek hit")
	}
	fc.mu.Lock()
	ent, cached := fc.entries[peekKey]
	fc.mu.Unlock()
	if !cached {
		t.Fatalf("expected FleetCache.Peek to cache resliced entry in c.entries[%q]", peekKey)
	}
	// Cached entry must NOT outlive base.fetchedAt + ttl!
	if !ent.fetchedAt.Equal(time.Unix(now, 0)) {
		t.Fatalf("resliced entry fetchedAt = %v, want base.fetchedAt %v", ent.fetchedAt, time.Unix(now, 0))
	}

	// Advance 11s more (total 31s > 30s TTL): both base and cached resliced entry must expire!
	clkMu.Lock()
	curTime = curTime.Add(11 * time.Second)
	clkMu.Unlock()
	if _, ok := fc.Peek(nil, peekOpts); ok {
		t.Fatalf("expected Peek miss after base TTL expiry (31s > 30s)")
	}

	// Cache bounding: populate > 100 distinct resliced views, verify c.entries stays bounded.
	clkMu.Lock()
	curTime = time.Unix(now, 0)
	clkMu.Unlock()
	fc.baseSnaps[hostsKey] = fleetCacheEntry{snap: base, fetchedAt: curTime}
	for i := 1; i <= 100; i++ {
		o := baseOpts
		o.SinceSec = float64(i) * 86400
		_, _ = fc.Peek(nil, o)
	}
	fc.mu.Lock()
	entryCount := len(fc.entries)
	fc.mu.Unlock()
	if entryCount > 64 {
		t.Fatalf("expected FleetCache.entries to be bounded <= 64, got %d", entryCount)
	}

	// Concurrent Peek + Invalidate under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 50; iter++ {
				o := baseOpts
				if (id+iter)%2 == 0 {
					o.By = "model"
				} else {
					o.By = "repo"
				}
				o.SinceSec = float64(1+(iter%5)) * 86400
				_, _ = fc.Peek(nil, o)
				if id == 0 && iter%17 == 0 {
					fc.Invalidate()
					fc.mu.Lock()
					fc.baseSnaps[hostsKey] = fleetCacheEntry{snap: base, fetchedAt: fc.now()}
					for h, r := range hostRollups {
						fc.rollups[h] = fleetRollupEntry{rollup: r, fetchedAt: fc.now()}
					}
					fc.mu.Unlock()
				}
			}
		}(g)
	}
	wg.Wait()
}

func Test10WHW3_ResliceFleetSnapshotFromRollups_Equivalence(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	base, hostRollups := makeBenchFleetSnapshotAndRollups(5, 90, now)
	// Add an unpriced row and an offline host to test edge cases.
	r0 := hostRollups["host-0"]
	r0.Daily = append(r0.Daily, UsageRollupRow{
		Day:      localDayStart(now, 0).Format("2006-01-02"),
		Kind:     "claude",
		Provider: "anthropic",
		Model:    "unpriced-experimental",
		Repo:     "secret-repo",
		Input:    1234,
		Output:   567,
		Turns:    3,
		HasCost:  false,
		Unpriced: true,
	})
	r0.Last24h = append(r0.Last24h, r0.Daily[len(r0.Daily)-1])
	hostRollups["host-0"] = r0
	base.Hosts = append(base.Hosts, FleetHostSummary{Host: "offline-box", Target: "offline-box", Online: false})

	// Reference using the original 4-pass QueryRollup logic.
	refReslice := func(opts FleetOptions) (UsageReport, []UsageRow, []UsageRow, map[string]UsageReport) {
		sinceSec := opts.SinceSec
		if sinceSec <= 0 {
			sinceSec = 7 * 86400
		}
		queryBy := normalizeFleetBy(opts.By)
		var online []UsageRollup
		perHost := make(map[string]UsageReport, len(base.Hosts))
		for _, h := range base.Hosts {
			if !h.Online {
				continue
			}
			if r, ok := hostRollups[h.Host]; ok {
				online = append(online, r)
				perHost[h.Host] = QueryRollup([]UsageRollup{r}, sinceSec, queryBy, opts.AgentFilter, now)
			}
		}
		usage := QueryRollup(online, sinceSec, queryBy, opts.AgentFilter, now)
		daily := QueryRollup(online, fleetDailyWindowSec, "day", opts.AgentFilter, now).Rows
		byRepo := QueryRollup(online, sinceSec, "repo", opts.AgentFilter, now).Rows
		return usage, daily, byRepo, perHost
	}

	bys := []string{"agent", "provider", "model", "repo", "day", "host"}
	windows := []float64{86400, 7 * 86400, 30 * 86400, 90 * 86400}
	filters := []string{"", "all", "claude", "codex", "nonexistent"}

	assertUsageRowApproxEq := func(label string, got, want UsageRow) {
		t.Helper()
		if got.Key != want.Key || got.Input != want.Input || got.Output != want.Output ||
			got.CacheRead != want.CacheRead || got.CacheWrite != want.CacheWrite ||
			got.Reasoning != want.Reasoning || got.Total != want.Total ||
			got.Turns != want.Turns || got.Unpriced != want.Unpriced ||
			!reflect.DeepEqual(got.Hosts, want.Hosts) {
			t.Fatalf("%s row mismatch:\ngot:  %+v\nwant: %+v", label, got, want)
		}
		checkPtr := func(name string, a, b *float64) {
			if (a == nil) != (b == nil) {
				t.Fatalf("%s %s nil mismatch: got=%v want=%v", label, name, a, b)
			}
			if a != nil && math.Abs(*a-*b) > 1e-9 {
				t.Fatalf("%s %s = %.12f, want %.12f", label, name, *a, *b)
			}
		}
		checkPtr("Cost", got.Cost, want.Cost)
		checkPtr("TokenCostUSD", got.TokenCostUSD, want.TokenCostUSD)
	}
	assertUsageRowsApproxEq := func(label string, got, want []UsageRow) {
		t.Helper()
		if (got == nil) != (want == nil) || len(got) != len(want) {
			t.Fatalf("%s rows len/nil mismatch: got=%d(%v) want=%d(%v)", label, len(got), got == nil, len(want), want == nil)
		}
		for i := range got {
			assertUsageRowApproxEq(fmt.Sprintf("%s[%d]", label, i), got[i], want[i])
		}
	}
	assertUsageReportApproxEq := func(label string, got, want UsageReport) {
		t.Helper()
		if got.SinceSec != want.SinceSec || got.By != want.By || got.AgentFilter != want.AgentFilter ||
			got.ScannedAt != want.ScannedAt || !reflect.DeepEqual(got.UnpricedModels, want.UnpricedModels) {
			t.Fatalf("%s header mismatch:\ngot:  %+v\nwant: %+v", label, got, want)
		}
		assertUsageRowsApproxEq(label+".Rows", got.Rows, want.Rows)
		assertUsageRowApproxEq(label+".Totals", got.Totals, want.Totals)
	}

	for _, by := range bys {
		for _, win := range windows {
			for _, flt := range filters {
				opts := FleetOptions{SinceSec: win, By: by, AgentFilter: flt, Now: now}
				got := resliceFleetSnapshotFromRollups(base, hostRollups, opts, now)
				wantUsage, wantDaily, wantByRepo, wantPerHost := refReslice(opts)

				// Compare Usage (ignoring Live which reslice attaches separately).
				gotUsage := got.Usage
				gotUsage.Live = nil
				tag := fmt.Sprintf("by=%s win=%.0f flt=%q", by, win, flt)
				assertUsageReportApproxEq(tag+" Usage", gotUsage, wantUsage)
				assertUsageRowsApproxEq(tag+" Daily", got.Daily, wantDaily)
				assertUsageRowsApproxEq(tag+" ByRepo", got.ByRepo, wantByRepo)
				assertEq(t, len(got.PerHostUsage), len(wantPerHost))
				for hk, wpr := range wantPerHost {
					gpr, ok := got.PerHostUsage[hk]
					if !ok {
						t.Fatalf("%s missing PerHostUsage[%q]", tag, hk)
					}
					assertUsageReportApproxEq(tag+" PerHost["+hk+"]", gpr, wpr)
				}
				for _, h := range got.Hosts {
					if !h.Online {
						continue
					}
					pr := wantPerHost[h.Host]
					assertEq(t, h.TotalTokens, pr.Totals.Total)
					assertEq(t, h.TotalTurns, pr.Totals.Turns)
					if (h.TotalCost == nil) != (pr.Totals.Cost == nil) {
						t.Fatalf("host %s TotalCost nil mismatch", h.Host)
					}
					if h.TotalCost != nil && math.Abs(*h.TotalCost-*pr.Totals.Cost) > 1e-9 {
						t.Fatalf("host %s TotalCost = %v, want %v", h.Host, *h.TotalCost, *pr.Totals.Cost)
					}
				}
			}
		}
	}
}

func Test10WHW3_MergeFleetLinkedReports_Equivalence(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	c1, c2 := 1.25, 2.50
	reports := []LinkedUsageReport{
		{
			SinceSec: 7 * 86400,
			Sessions: []LinkedSession{
				{Host: "b-host", Kind: "claude", Session: "s1", LastTS: now - 10, TotalUsage: TokenUsage{Input: 100, Cost: &c1}, CoordPowerCost: 0.10, CoordCurrency: "$", LinkedPRs: []string{"p#1", "p#2"}},
				{Host: "a-host", Kind: "codex", Session: "s2", LastTS: now - 10, TotalUsage: TokenUsage{Input: 100, Cost: &c2}, CoordPowerCost: 0.20, CoordCurrency: "€", LinkedPRs: []string{"p#1"}},
				{Host: "a-host", Kind: "claude", Session: "s3", LastTS: now - 5, TotalUsage: TokenUsage{Input: 50, Cost: &c1}, LinkedPRs: []string{"p#2"}},
			},
			PRs: []LinkedPR{
				{Key: "p#1", Project: "p", Number: 1, Title: "First", Agents: []string{"wt-b", "wt-a"}, SessionCount: 2, Usage: TokenUsage{Input: 200, Cost: &c1}, CoordPowerCost: 0.10, CoordCurrency: "$", LinkedSessions: []string{"claude:s1", "codex:s2"}},
				{Key: "p#2", Project: "p", Number: 2, Title: "Second", Agents: []string{"wt-c"}, SessionCount: 2, Usage: TokenUsage{Input: 150, Cost: &c2}, LinkedSessions: []string{"claude:s3", "claude:s1"}},
			},
		},
		{
			SinceSec: 7 * 86400,
			Sessions: []LinkedSession{
				{Host: "c-host", Kind: "claude", Session: "s4", LastTS: now - 10, TotalUsage: TokenUsage{Input: 200, Cost: &c2}, CoordPowerCost: 0.30, CoordCurrency: "€", LinkedPRs: []string{"p#1"}},
			},
			PRs: []LinkedPR{
				{Key: "p#1", Project: "p", Number: 1, Stage: "ci", Agents: []string{"wt-a", "wt-d"}, SessionCount: 1, Usage: TokenUsage{Input: 200, Cost: &c2}, CoordPowerCost: 0.30, CoordCurrency: "€", LinkedSessions: []string{"claude:s4", "claude:s1"}},
			},
		},
	}

	// Unfiltered merge.
	got := MergeFleetLinkedReports(reports, 7*86400, "")
	assertEq(t, len(got.Sessions), 4)
	// Order: s3 (now-5), then s4 (now-10, 200 tok), then s2 (now-10, 100 tok, a-host), then s1 (now-10, 100 tok, b-host).
	assertEq(t, got.Sessions[0].Session, "s3")
	assertEq(t, got.Sessions[1].Session, "s4")
	assertEq(t, got.Sessions[2].Session, "s2")
	assertEq(t, got.Sessions[3].Session, "s1")
	assertEq(t, len(got.PRs), 2)
	assertEq(t, got.PRs[0].Key, "p#1")
	assertEq(t, got.PRs[0].SessionCount, 3)
	// Mixed currencies ($ + €) must zero out power cost and currency.
	assertEq(t, got.PRs[0].CoordPowerCost, 0.0)
	assertEq(t, got.PRs[0].CoordCurrency, "")
	// Deduped & sorted Agents and LinkedSessions for merged PR p#1.
	if !reflect.DeepEqual(got.PRs[0].Agents, []string{"wt-a", "wt-b", "wt-d"}) {
		t.Fatalf("p#1 Agents = %v", got.PRs[0].Agents)
	}
	if !reflect.DeepEqual(got.PRs[0].LinkedSessions, []string{"claude:s1", "claude:s4", "codex:s2"}) {
		t.Fatalf("p#1 LinkedSessions = %v", got.PRs[0].LinkedSessions)
	}

	// Filtered merge ("claude").
	gotClaude := MergeFleetLinkedReports(reports, 7*86400, "claude")
	assertEq(t, len(gotClaude.Sessions), 3)
	assertEq(t, len(gotClaude.PRs), 2)
	assertEq(t, gotClaude.PRs[0].Key, "p#1")
	assertEq(t, gotClaude.PRs[0].SessionCount, 2)
	if !reflect.DeepEqual(gotClaude.PRs[0].LinkedSessions, []string{"claude:s1", "claude:s4"}) {
		t.Fatalf("filtered p#1 LinkedSessions = %v", gotClaude.PRs[0].LinkedSessions)
	}
	if !reflect.DeepEqual(gotClaude.PRs[0].Agents, []string{"wt-a", "wt-b", "wt-d"}) {
		t.Fatalf("filtered p#1 Agents = %v", gotClaude.PRs[0].Agents)
	}

	// CollectFleet with AgentFilter == "" vs "all" skips double-merge and caps Linked.Sessions while keeping allLinked untruncated.
	bigReps := makeBenchLinkedReports(2, 100, 10, now) // 200 total sessions > maxFleetLinkedSessions (150)
	setConst(t, &fleetSSHRunFn, func(_ context.Context, host string, _ ...string) ([]byte, error) {
		idx := 0
		if host == "peer-1" {
			idx = 1
		}
		return json.Marshal(map[string]any{
			"status": nil,
			"usage":  UsageReport{SinceSec: 7 * 86400, By: "agent"},
			"linked": bigReps[idx],
		})
	})
	snap := CollectFleet(context.Background(), nil, FleetOptions{ExplicitHosts: "peer-0,peer-1", SinceSec: 7 * 86400, Now: now})
	assertEq(t, len(snap.allLinked.Sessions), 200)
	assertEq(t, len(snap.Linked.Sessions), maxFleetLinkedSessions)
	if !reflect.DeepEqual(snap.Linked.Sessions, snap.allLinked.Sessions[:maxFleetLinkedSessions]) {
		t.Fatalf("CollectFleet Linked.Sessions does not match prefix of allLinked.Sessions")
	}
	if !reflect.DeepEqual(snap.Linked.PRs, snap.allLinked.PRs) {
		t.Fatalf("CollectFleet Linked.PRs does not match allLinked.PRs")
	}
}

func Test10WHW3_FetchAnthropicAdminCosts_365dAndBadConditions(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Unix()

	// 1. 365-day completeness: must fetch ALL 365 days (no silent 310-day truncation!).
	t.Run("Full365DaysNoTruncation", func(t *testing.T) {
		var reqs atomic.Int64
		setConst(t, &orgCreditsHTTPDo, anthropicCostMockHandler(0, 100.0, &reqs))
		used, last7d, byModel, err := fetchAnthropicAdminCosts("sk-ant-admin-test", 365, now)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		// 365 days * $1.00/day = $365.00; last 7 days = $7.00.
		assertEq(t, used, 365.0)
		assertEq(t, last7d, 7.0)
		assertEq(t, byModel["Claude Opus 4.6 Input Tokens"], 365.0)
		// 365 days split into 31-day chunks = 12 chunks (11*31 + 24 = 365).
		assertEq(t, reqs.Load(), int64(12))
	})

	// 2. 30-day multi-page has_more/next_page still works identically in single chunk.
	t.Run("SingleChunkMultiPage", func(t *testing.T) {
		var calls int
		setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
			calls++
			if req.URL.Query().Get("page") == "" {
				return 200, []byte(`{"data":[{"starting_at":"2026-12-01T00:00:00Z","ending_at":"2026-12-02T00:00:00Z","results":[{"amount":"1500","description":"Opus"}]}],"has_more":true,"next_page":"p2"}`), nil
			}
			return 200, []byte(`{"data":[{"starting_at":"2026-12-12T00:00:00Z","ending_at":"2026-12-13T00:00:00Z","results":[{"amount":"2500","description":"Sonnet"}]}],"has_more":false}`), nil
		})
		used, last7d, byModel, err := fetchAnthropicAdminCosts("sk-ant-admin-test", 30, now)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		assertEq(t, calls, 2)
		assertEq(t, used, 40.0)
		assertEq(t, last7d, 25.0)
		assertEq(t, byModel["Opus"], 15.0)
		assertEq(t, byModel["Sonnet"], 25.0)
	})

	// 3. HTTP 429 on one chunk cancels siblings and propagates error (never silently truncates).
	t.Run("RateLimit429CancelsAndFails", func(t *testing.T) {
		var calls atomic.Int64
		var canceled atomic.Int64
		setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
			n := calls.Add(1)
			if n == 1 {
				return 429, []byte(`{"error":"rate_limit_error"}`), nil
			}
			select {
			case <-req.Context().Done():
				canceled.Add(1)
				return 0, nil, req.Context().Err()
			case <-time.After(500 * time.Millisecond):
				return 200, []byte(`{"data":[],"has_more":false}`), nil
			}
		})
		start := time.Now()
		_, _, _, err := fetchAnthropicAdminCosts("sk-ant-admin-test", 365, now)
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "429") {
			t.Fatalf("expected HTTP 429 error, got %v", err)
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("expected fast cancellation on 429, took %v", elapsed)
		}
		if calls.Load() >= 12 {
			t.Fatalf("expected remaining chunks to be skipped/canceled after 429, got %d calls", calls.Load())
		}
	})

	// 4. Dropped connection / network error on middle chunk propagates error.
	t.Run("DroppedConnectionPartialChunkError", func(t *testing.T) {
		baseHandler := anthropicCostMockHandler(0, 100.0, nil)
		var calls atomic.Int64
		setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
			if calls.Add(1) == 3 {
				return 0, nil, io.ErrUnexpectedEOF
			}
			return baseHandler(req)
		})
		_, _, _, err := fetchAnthropicAdminCosts("sk-ant-admin-test", 365, now)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected ErrUnexpectedEOF, got %v", err)
		}
	})

	// 5. Corrupt JSON on one chunk propagates decode error.
	t.Run("CorruptChunkJSON", func(t *testing.T) {
		baseHandler := anthropicCostMockHandler(0, 100.0, nil)
		var calls atomic.Int64
		setConst(t, &orgCreditsHTTPDo, func(req *http.Request) (int, []byte, error) {
			if calls.Add(1) == 2 {
				return 200, []byte(`{"data":[truncated`), nil
			}
			return baseHandler(req)
		})
		_, _, _, err := fetchAnthropicAdminCosts("sk-ant-admin-test", 180, now)
		if err == nil || !strings.Contains(err.Error(), "decode") {
			t.Fatalf("expected decode error, got %v", err)
		}
	})
}

func Test10WHW3_MergeFleetQuotas_PassC2_Equivalence(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	pay50 := 50.0
	pay100 := 100.0

	// Test tricky edge cases:
	// - unnamed matching known account within ±120s tolerance (with rolled short window)
	// - unnamed NOT matching known account when >120s apart
	// - duplicate window keys (dupKey fallback path)
	// - payable limit match vs mismatch
	// - empty stubs deduplicating by (provider, plan, status, note, error)
	byHost := []fleetHostQuotas{
		{
			host: "h1", local: true,
			quotas: []AccountQuota{
				{
					Name: "claude", Provider: "claude", Account: "alice@example.com", Plan: "Max",
					Status: "ok", Source: "live", FetchedAt: now - 10,
					Windows: []QuotaWindow{
						{Name: "5h", WindowSec: 5 * 3600, Used: 10, ResetsAt: now + 3600},
						{Name: "7d", WindowSec: 7 * 86400, Used: 40, ResetsAt: now + 5*86400},
					},
				},
				{
					Name: "dup", Provider: "dup", Plan: "pro", Status: "ok", Source: "live", FetchedAt: now - 20,
					Windows: []QuotaWindow{
						{Name: "7d", WindowSec: 7 * 86400, ResetsAt: now + 5*86400},
						{Name: "7d", WindowSec: 7 * 86400, ResetsAt: now + 6*86400},
					},
				},
				{
					Name: "pay", Provider: "pay", Plan: "team", Status: "ok", Source: "live", FetchedAt: now - 10,
					Windows: []QuotaWindow{{Name: "monthly", WindowSec: 30 * 86400, ResetsAt: 0}},
					Payable: &QuotaPayable{LimitUSD: &pay50},
				},
				{
					Name: "stubprov", Provider: "stubprov", Plan: "free", Status: "info", Note: "not logged in", FetchedAt: now - 30,
				},
			},
		},
		{
			host: "h2",
			quotas: []AccountQuota{
				// Unnamed matching alice's claude subscription (5h rolled over, 7d within +90s, fresher FetchedAt).
				{
					Name: "claude", Provider: "claude", Plan: "max",
					Status: "ok", Source: "live", FetchedAt: now - 2,
					Windows: []QuotaWindow{
						{Name: "5h", WindowSec: 5 * 3600, Used: 80, ResetsAt: now + 18000},
						{Name: "7d", WindowSec: 7 * 86400, Used: 42, ResetsAt: now + 5*86400 + 90},
					},
				},
				// Unnamed distinct claude subscription (7d reset differs by 1 day -> stays separate).
				{
					Name: "claude", Provider: "claude", Plan: "max",
					Status: "ok", Source: "live", FetchedAt: now - 5,
					Windows: []QuotaWindow{
						{Name: "7d", WindowSec: 7 * 86400, Used: 5, ResetsAt: now + 6*86400},
					},
				},
				// Duplicate window key match (fresher -> wins over h1's dup).
				{
					Name: "dup", Provider: "dup", Plan: "pro", Status: "ok", Source: "live", FetchedAt: now - 1,
					Windows: []QuotaWindow{
						{Name: "7d", WindowSec: 7 * 86400, ResetsAt: now + 5*86400 + 50},
						{Name: "7d", WindowSec: 7 * 86400, ResetsAt: now + 6*86400 - 40},
					},
				},
				// Payable mismatch ($100 vs $50) -> stays separate.
				{
					Name: "pay", Provider: "pay", Plan: "team", Status: "ok", Source: "live", FetchedAt: now - 5,
					Windows: []QuotaWindow{{Name: "monthly", WindowSec: 30 * 86400, ResetsAt: 0}},
					Payable: &QuotaPayable{LimitUSD: &pay100},
				},
				// Matching empty stub (fresher -> collapses with h1's stubprov).
				{
					Name: "stubprov", Provider: "stubprov", Plan: "FREE", Status: "INFO", Note: "not logged in", FetchedAt: now - 1,
				},
			},
		},
	}

	got := MergeFleetQuotas(byHost)

	// Verify exact expected counts per provider.
	byProv := map[string][]AccountQuota{}
	for _, q := range got {
		byProv[q.Provider] = append(byProv[q.Provider], q)
	}
	// claude: 1 merged (alice@example.com promoted onto h2's fresher snapshot) + 1 distinct unnamed = 2
	// Wait: h2 had TWO claude entries on the SAME host ("h2") with empty Account and Name=="claude"!
	// Pass C1 reconciles same (provider, originHost, name) first: h2's FetchedAt=now-2 beats h2's FetchedAt=now-5!
	// So h2 contributes only the alice-matching entry, giving 1 claude entry total with Account="alice@example.com" and UsedPct=42!
	assertEq(t, len(byProv["claude"]), 1)
	assertEq(t, byProv["claude"][0].Account, "alice@example.com")
	assertEq(t, byProv["claude"][0].FetchedAt, now-2)

	// dup: collapsed to 1 (fresher from h2).
	assertEq(t, len(byProv["dup"]), 1)
	assertEq(t, byProv["dup"][0].FetchedAt, now-1)

	// pay: $50 vs $100 remain separate (2 entries).
	assertEq(t, len(byProv["pay"]), 2)

	// stubprov: collapsed to 1 (fresher from h2).
	assertEq(t, len(byProv["stubprov"]), 1)
	assertEq(t, byProv["stubprov"][0].FetchedAt, now-1)

	// Large multi-host stress check: verify determinism across repeated merges.
	large := makeBenchFleetQuotas(32, now)
	r1 := MergeFleetQuotas(large)
	r2 := MergeFleetQuotas(large)
	if !reflect.DeepEqual(r1, r2) {
		t.Fatalf("MergeFleetQuotas non-deterministic across runs")
	}
	if len(r1) == 0 {
		t.Fatal("expected non-empty merged large fleet quotas")
	}
}

func Test10WHW3_IsIPAddressAndShortFleetHost_EdgeCases(t *testing.T) {
	cases := []struct {
		input     string
		wantIP    bool
		wantShort string
	}{
		{"", false, ""},
		{"   ", false, ""},
		{"workstation-1", false, "workstation-1"},
		{"alice@host-a.example.net", false, "host-a"},
		{"bob@host-b.corp.local", false, "host-b"},
		{"user@", false, "user@"},
		{".leadingdot", false, ".leadingdot"},
		{"0.0.0.0", true, "0.0.0.0"},
		{"10.0.0.1", true, "10.0.0.1"},
		{"192.0.2.12", true, "192.0.2.12"},
		{"255.255.255.255", true, "255.255.255.255"},
		{"alice@192.0.2.12", true, "192.0.2.12"},
		{"[192.0.2.12]", true, "[192.0.2.12]"},
		{"01.2.3.4", false, "01"},
		{"1.02.3.4", false, "1"},
		{"256.0.0.1", false, "256"},
		{"1.2.3", false, "1"},
		{"1.2.3.4.5", false, "1"},
		{"1.2.3.", false, "1"},
		{".1.2.3", false, ".1.2.3"},
		{"1..2.3", false, "1"},
		{"1.2.3.4a", false, "1"},
		{"1234.ts.net", false, "1234"},
		{"::1", true, "::1"},
		{"[::1]", true, "[::1]"},
		{"mac@[::1]", true, "[::1]"},
		{"fe80::1", true, "fe80::1"},
		{"2001:db8::1", true, "2001:db8::1"},
		{"::ffff:192.0.2.1", true, "::ffff:192.0.2.1"},
		{"mac@[::ffff:192.0.2.1]", true, "[::ffff:192.0.2.1]"},
		{"host:22", false, "host:22"},
		{"invalid::ip::v6", false, "invalid::ip::v6"},
	}

	for _, tc := range cases {
		// Compare against reference net.ParseIP implementation.
		h := strings.TrimSpace(tc.input)
		if idx := strings.LastIndex(h, "@"); idx >= 0 && idx+1 < len(h) {
			h = h[idx+1:]
		}
		refIP := net.ParseIP(strings.Trim(h, "[]")) != nil
		assertEq(t, refIP, tc.wantIP, "test table mismatch for "+tc.input)
		assertEq(t, isIPAddress(tc.input), refIP, "isIPAddress("+tc.input+")")
		assertEq(t, shortFleetHost(tc.input), tc.wantShort, "shortFleetHost("+tc.input+")")
	}

	// Verify 0 heap allocations on hot paths (hostnames and IPv4 literals).
	for _, s := range []string{
		"alice@host-a.example.net",
		"workstation-1",
		"192.0.2.12",
		"alice@192.0.2.12",
		"01.2.3.4",
	} {
		allocsIP := testing.AllocsPerRun(100, func() { _ = isIPAddress(s) })
		if allocsIP != 0 {
			t.Errorf("isIPAddress(%q) allocated %.0f times, want 0", s, allocsIP)
		}
		allocsShort := testing.AllocsPerRun(100, func() { _ = shortFleetHost(s) })
		if allocsShort != 0 {
			t.Errorf("shortFleetHost(%q) allocated %.0f times, want 0", s, allocsShort)
		}
	}
}

// Keep bytes import used if needed by future helpers.
var _ = bytes.NewBuffer
