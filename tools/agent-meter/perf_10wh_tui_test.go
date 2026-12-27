package meter

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func build10WHHugeFleetModel(tb testing.TB, now int64, dirty bool) *tuiModel {
	tb.Helper()

	const (
		numHosts     = 50
		numSessions  = 1500
		numJobs      = 500
		numAlerts    = 200
		numInbox     = 500
		numDays      = 30
		combosPerDay = 36 // 50 * 30 * 36 = 54,000 rollup rows
	)

	hosts := make([]FleetHostSummary, numHosts)
	peers := make([]string, numHosts)
	rollups := make(map[string]UsageRollup, numHosts)
	perHostUsage := make(map[string]UsageReport, numHosts)

	agents := []string{"claude", "codex", "agy", "copilot", "pi", "opencode"}
	providers := []string{"anthropic", "openai", "google", "github-copilot", "anthropic", "openai"}
	models := []string{"claude-opus-4-6", "gpt-5.4", "gemini-2.5-pro", "claude-sonnet-4-6", "gpt-5-mini", "o4-mini"}
	repos := []string{"acme-platform", "billing-engine", "search-core", "agent-coord", "infra-k8s", "mobile-sdk"}

	for h := 0; h < numHosts; h++ {
		hostName := fmt.Sprintf("lin-node-%02d.ts.net", h+1)
		shortHost := fmt.Sprintf("lin-node-%02d", h+1)
		peers[h] = hostName
		cost := float64(12 + h)
		hosts[h] = FleetHostSummary{
			Host:            hostName,
			Profile:         shortHost,
			Target:          fmt.Sprintf("dev@%s", hostName),
			Local:           h == 0,
			Online:          true,
			LatencyMS:       int64(5 + h),
			ActiveSessions:  3,
			WorkingSessions: 1,
			TotalTokens:     1_500_000,
			TotalTurns:      240,
			TotalCost:       &cost,
			CapacityCores:   16,
			FreeCores:       10,
			CapacityMem:     64 * GiB,
			FreeMem:         40 * GiB,
			FetchedAt:       now - 10,
		}
		if dirty && h%10 == 0 {
			hosts[h].Error = "\x1b[2Jpeer warn on " + hostName
		}

		daily := make([]UsageRollupRow, 0, numDays*combosPerDay)
		for d := 0; d < numDays; d++ {
			dayStr := time.Unix(now-int64(d*86400), 0).UTC().Format("2006-01-02")
			for c := 0; c < combosPerDay; c++ {
				ai := c % len(agents)
				mi := (c / len(agents)) % len(models)
				ri := (c + d + h) % len(repos)
				daily = append(daily, UsageRollupRow{
					Day:        dayStr,
					Kind:       agents[ai],
					Provider:   providers[ai],
					Model:      models[mi],
					Repo:       repos[ri],
					Input:      int64(5000 + c*100),
					Output:     int64(1500 + c*40),
					CacheRead:  int64(12000 + c*200),
					CacheWrite: int64(800 + c*10),
					Turns:      int64(2 + c%5),
					Cost:       0.12 + float64(c)*0.01,
					HasCost:    true,
				})
			}
		}
		rollups[shortHost] = UsageRollup{
			Version:     usageRollupVersion,
			GeneratedAt: now - 15,
			Host:        shortHost,
			Daily:       daily,
		}
		perHostUsage[shortHost] = UsageReport{
			By: "agent",
			Rows: []UsageRow{
				{Key: "claude", Input: 500_000, Output: 120_000, Total: 620_000, Turns: 80, Hosts: []string{shortHost}},
				{Key: "codex", Input: 400_000, Output: 100_000, Total: 500_000, Turns: 60, Hosts: []string{shortHost}},
			},
			Totals: UsageRow{Key: "total", Input: 900_000, Output: 220_000, Total: 1_120_000, Turns: 140, Hosts: []string{shortHost}},
		}
	}

	sessions := make([]LinkedSession, numSessions)
	for i := 0; i < numSessions; i++ {
		hi := i % numHosts
		shortHost := fmt.Sprintf("lin-node-%02d", hi+1)
		title := fmt.Sprintf("Investigate latency spike in worker pool #%d", i)
		if dirty && i%50 == 0 {
			title = "\x1b]0;pwned\a\x1b[31m" + title + "\r\nnext"
		}
		c := 0.45
		sessions[i] = LinkedSession{
			Host:    shortHost,
			Kind:    agents[i%len(agents)],
			Session: fmt.Sprintf("sess-%04d", i),
			Repo:    repos[i%len(repos)],
			Cwd:     fmt.Sprintf("/Users/alice/src/%s", repos[i%len(repos)]),
			Branch:  fmt.Sprintf("feat/perf-%d", i%40),
			Model:   models[i%len(models)],
			Title:   title,
			FirstTS: now - 7200 - int64(i*10),
			LastTS:  now - int64(i*5),
			TotalUsage: TokenUsage{
				Input:  25000,
				Output: 6000,
				Turns:  12,
				Cost:   &c,
			},
			LinkedPRs: []string{fmt.Sprintf("%s#%d", repos[i%len(repos)], 100+i%50)},
		}
	}

	prs := make([]LinkedPR, 40)
	for i := range prs {
		repo := repos[i%len(repos)]
		prs[i] = LinkedPR{
			Key:            fmt.Sprintf("%s#%d", repo, 100+i),
			Project:        repo,
			Number:         100 + i,
			Title:          fmt.Sprintf("Optimize hot path %d", i),
			Stage:          "ci",
			Agents:         []string{fmt.Sprintf("worker-%02d", i%20)},
			SessionCount:   3,
			LinkedSessions: []string{fmt.Sprintf("sess-%04d", i)},
		}
	}

	jobs := make([]TuiJobSummary, numJobs)
	for i := 0; i < numJobs; i++ {
		shortHost := fmt.Sprintf("lin-node-%02d", i%numHosts+1)
		lbl := fmt.Sprintf("nightly benchmark suite %03d", i)
		if dirty && i%25 == 0 {
			lbl = "\x1b[2J" + lbl
		}
		jobs[i] = TuiJobSummary{
			ID:           fmt.Sprintf("L%d", 1000+i),
			Host:         shortHost,
			Unit:         fmt.Sprintf("job-unit-%03d.scope", i),
			Label:        lbl,
			Agent:        fmt.Sprintf("worker-agent-%03d", i%80),
			Repo:         repos[i%len(repos)],
			State:        "DONE",
			StartTS:      now - 3600 - int64(i*10),
			EndTS:        now - 3000 - int64(i*10),
			WallSec:      600,
			ResCores:     4,
			ResMemBytes:  8 * GiB,
			CostUSD:      0.42,
			PowerCostUSD: 0.03,
			Currency:     "USD",
		}
	}

	inbox := make([]TuiInboxMessage, numInbox)
	for i := 0; i < numInbox; i++ {
		shortHost := fmt.Sprintf("lin-node-%02d", i%numHosts+1)
		txt := fmt.Sprintf("Check build logs on %s.ts.net for worker-agent-%03d (email ops%d@acme.corp, /Users/alice/logs/%d.log) $12.34", shortHost, i%80, i%20, i)
		if dirty && i%20 == 0 {
			txt = "\x1b]52;c;AAAA\a" + txt + "\nsecond line\x1b[1;1H"
		}
		inbox[i] = TuiInboxMessage{
			ID:   i + 1,
			Time: float64(now - int64(i*60)),
			From: fmt.Sprintf("worker-agent-%03d", i%80),
			To:   "all",
			Text: txt,
			Host: shortHost,
			Read: i >= 25,
		}
	}

	alerts := make([]TuiAlertItem, numAlerts)
	for i := 0; i < numAlerts; i++ {
		shortHost := fmt.Sprintf("lin-node-%02d", i%numHosts+1)
		det := fmt.Sprintf("waiting 14 min: gpu-lock-%02d is held by worker-agent-%03d on %s.ts.net for nightly benchmark suite %03d (L%d)", i%10, i%80, shortHost, i%numJobs, 1000+i)
		if dirty && i%15 == 0 {
			det = "\x1b[8;31m" + det + "\x07"
		}
		alerts[i] = TuiAlertItem{
			Time:    float64(now - int64(i*120)),
			Since:   float64(now - int64(i*120) - 600),
			Event:   "alert",
			Kind:    "long-wait",
			Subject: fmt.Sprintf("L%d", 1000+i),
			Detail:  det,
			Agent:   fmt.Sprintf("worker-agent-%03d", i%80),
			Lease:   fmt.Sprintf("L%d", 1000+i),
			Host:    shortHost,
			Active:  i < 5,
		}
	}

	quotas := make([]AccountQuota, 24)
	for i := range quotas {
		prov := []string{"claude", "codex", "agy", "copilot"}[i%4]
		shortHost := fmt.Sprintf("lin-node-%02d", i%numHosts+1)
		quotas[i] = AccountQuota{
			Name:      fmt.Sprintf("%s-acct-%d", prov, i),
			Provider:  prov,
			Account:   fmt.Sprintf("user%d@acme.corp", i),
			Plan:      "pro",
			Host:      shortHost,
			Status:    "ok",
			Source:    "oauth-api@" + shortHost,
			FetchedAt: now - 120,
			Windows: []QuotaWindow{
				{Name: "5h", Remaining: float64(40 + i%50), Used: float64(60 - i%50), ResetsAt: now + 7200},
				{Name: "7d", Remaining: float64(65 - i%40), Used: float64(35 + i%40), ResetsAt: now + 4*86400},
			},
		}
	}

	live := make([]FleetLiveSession, 40)
	for i := range live {
		shortHost := fmt.Sprintf("lin-node-%02d", i%numHosts+1)
		live[i] = FleetLiveSession{
			Host: shortHost,
			LiveAgentSession: LiveAgentSession{
				Kind:    agents[i%len(agents)],
				Session: fmt.Sprintf("live-%02d", i),
				Repo:    repos[i%len(repos)],
				Branch:  "main",
				Model:   models[i%len(models)],
				Title:   fmt.Sprintf("Live task %d", i),
				State:   "working",
			},
		}
	}

	locks := make(map[string]any, 10)
	fleetLocks := make([]map[string]any, 10)
	for i := 0; i < 10; i++ {
		lk := map[string]any{
			"name":   fmt.Sprintf("gpu-lock-%02d", i),
			"host":   fmt.Sprintf("lin-node-%02d", i+1),
			"agent":  fmt.Sprintf("worker-agent-%03d", i),
			"reason": fmt.Sprintf("training run %d", i),
		}
		locks[fmt.Sprintf("gpu-lock-%02d", i)] = lk
		fleetLocks[i] = lk
	}

	status := map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 10.0, "mem": float64(40 * GiB)},
		"load":     2.4,
		"leases": []any{
			map[string]any{
				"id":      "L9001",
				"agent":   "worker-agent-001",
				"project": "acme-platform",
				"label":   "build-and-test",
				"cores":   4.0,
				"mem":     float64(8 * GiB),
				"granted": float64(now - 90),
			},
		},
		"queue":  []any{},
		"locks":  locks,
		"alerts": []any{},
	}

	linked := LinkedUsageReport{
		SinceSec: 7 * 86400,
		Sessions: sessions,
		PRs:      prs,
	}

	allRollups := make([]UsageRollup, 0, len(rollups))
	for _, r := range rollups {
		allRollups = append(allRollups, r)
	}
	usageRep := QueryRollup(allRollups, 7*86400, "provider", "", now)
	allAnal := BuildDailySeriesFromRollups(allRollups, "", defaultAnalyticsDays, now)

	fs := &FleetSnapshot{
		FetchedAt:     now - 10,
		SinceSec:      7 * 86400,
		By:            "provider",
		Hosts:         hosts,
		Usage:         usageRep,
		ByRepo:        QueryRollup(allRollups, 7*86400, "repo", "", now).Rows,
		Live:          live,
		Quotas:        quotas,
		Linked:        linked,
		Locks:         fleetLocks,
		RecentJobs:    jobs,
		InboxMessages: inbox,
		Alerts:        alerts,
		PerHostUsage:  perHostUsage,
		Rollups:       rollups,
		allLive:       live,
		allLinked:     linked,
	}

	m := newTuiModel(&Args{Tab: "overview", UsageBy: "provider"}, &ElasticConfig{})
	m.fleetEnabled = true
	m.fleetPeers = peers
	m.cachedFleetPeers = append([]string(nil), peers...)
	m.cachedHasRemoteFleet = true
	m.peerRollups = rollups
	m.localInbox = inbox[:20]
	m.localLoadedInbox = true
	m.localAlerts = alerts[:10]
	m.localLoadedAlerts = true
	m.snap = tuiSnapshot{
		now:                 now,
		host:                "lin-node-01.ts.net",
		loadedStatus:        true,
		loadedUsage:         true,
		loadedLive:          true,
		loadedLinked:        true,
		linkedFleet:         true,
		loadedJobs:          true,
		jobsFleet:           true,
		loadedQuotas:        true,
		loadedOrgCredits:    true,
		loadedProvAnalytics: true,
		loadedFleet:         true,
		loadedInbox:         true,
		inboxFleet:          true,
		loadedAlerts:        true,
		alertsFleet:         true,
		status:              status,
		usage:               usageRep,
		usageBy:             "provider",
		usageSince:          "7d",
		usageFleet:          true,
		linked:              linked,
		linkedSince:         "7d",
		jobsSince:           "7d",
		quotas:              quotas,
		quotaAt:             now - 120,
		allAnalytics:        allAnal,
		fleet:               fs,
		recentJobs:          jobs,
		inboxMessages:       inbox,
		alerts:              alerts,
	}
	m.bumpSnapGen()
	return m
}

func write10WHQuotaHistoryFile(tb testing.TB, dir string, now int64, nLines int) string {
	tb.Helper()
	path := quotaHistoryPath(dir)
	f, err := os.Create(path)
	if err != nil {
		tb.Fatalf("create quota-history.jsonl: %v", err)
	}
	bw := bufio.NewWriterSize(f, 256*1024)
	provs := []string{"claude", "codex", "agy", "copilot"}
	wins := []string{"5h", "7d"}
	for i := 0; i < nLines; i++ {
		pi := i % len(provs)
		wi := (i / len(provs)) % len(wins)
		rem := float64(100 - (i*7)%85)
		pt := QuotaHistoryPoint{
			TS:           now - int64((nLines-i)*20),
			Provider:     provs[pi],
			Name:         fmt.Sprintf("%s-acct-%d", provs[pi], pi),
			Account:      fmt.Sprintf("user%d@acme.corp", pi),
			Window:       wins[wi],
			Host:         "lin-node-01",
			RemainingPct: rem,
			UsedPct:      100 - rem,
			ResetsAt:     now + 7200,
			Source:       "oauth-api",
			Status:       "ok",
		}
		raw, err := json.Marshal(pt)
		if err != nil {
			tb.Fatal(err)
		}
		_, _ = bw.Write(raw)
		_ = bw.WriteByte('\n')
	}
	if err := bw.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err := f.Close(); err != nil {
		tb.Fatal(err)
	}
	return path
}

func Benchmark10WH_CleanDisplayData_Clean(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(b, now, false)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.bumpSnapGen()
		m.cleanDisplayData()
	}
}

func Benchmark10WH_CleanDisplayData_Dirty(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	base := build10WHHugeFleetModel(b, now, true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		m := *base
		m.cleanedKey = tuiCleanKey{}
		b.StartTimer()
		m.cleanDisplayData()
	}
}

func Benchmark10WH_CleanDisplayData_StatusTick(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(b, now, false)
	m.cleanDisplayData()
	stA := map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 10.0, "mem": float64(40 * GiB)},
		"load":     2.4,
		"leases":   []any{map[string]any{"id": "L9001", "agent": "worker-agent-001", "cores": 4.0, "mem": float64(8 * GiB), "granted": float64(now - 90)}},
		"queue":    []any{},
		"locks":    map[string]any{},
	}
	stB := map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 14.0, "mem": float64(48 * GiB)},
		"load":     1.8,
		"leases":   []any{},
		"queue":    []any{},
		"locks":    map[string]any{},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st := stA
		if i&1 == 1 {
			st = stB
		}
		m.applyStatusMsg(tuiStatusMsg{st: st, now: now + int64(i*2)})
		m.cleanDisplayData()
	}
}

func Benchmark10WH_RedactSnapshot_Priv1(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(b, now, false)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = tuiRedactSnapshotWithPeers(m.snap, 1, "provider", m.fleetPeers)
	}
}

func Benchmark10WH_RedactSnapshot_Priv2(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(b, now, false)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = tuiRedactSnapshotWithPeers(m.snap, 2, "provider", m.fleetPeers)
	}
}

func Benchmark10WH_RenderFrame_Priv2_StatusTick(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(b, now, false)
	m.privacy = 2
	m.tab = tuiTabOverview
	_ = m.renderFrame(140, 40, true)
	stA := map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 10.0, "mem": float64(40 * GiB)},
		"load":     2.4,
		"leases":   []any{map[string]any{"id": "L9001", "agent": "worker-agent-001", "cores": 4.0, "mem": float64(8 * GiB), "granted": float64(now - 90)}},
		"queue":    []any{},
		"locks":    map[string]any{},
	}
	stB := map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 14.0, "mem": float64(48 * GiB)},
		"load":     1.8,
		"leases":   []any{},
		"queue":    []any{},
		"locks":    map[string]any{},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st := stA
		if i&1 == 1 {
			st = stB
		}
		m.applyStatusMsg(tuiStatusMsg{st: st, now: now + int64(i*2)})
		_ = m.renderFrame(140, 40, true)
	}
}

func Benchmark10WH_IdleInboxTick_RenderFrame(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(b, now, false)
	m.tab = tuiTabInbox
	_ = m.renderFrame(140, 40, true)
	msg := tuiInboxMsg{
		messages: append([]TuiInboxMessage(nil), m.localInbox...),
		alerts:   append([]TuiAlertItem(nil), m.localAlerts...),
		now:      now + 2,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		msg.now = now + int64(i*2+2)
		if m.applyInboxMsg(msg) {
			_ = m.renderFrame(140, 40, true)
		}
	}
}

func Benchmark10WH_QuotasTab_CursorStep(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	dir := b.TempDir()
	write10WHQuotaHistoryFile(b, dir, now, 25000)

	m := build10WHHugeFleetModel(b, now, false)
	m.fleetEnabled = false
	m.tab = tuiTabQuotas
	m.detailOpen[tuiTabQuotas] = true
	m.quotaHistoryDir = dir
	_ = m.renderFrame(140, 40, true)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i&1 == 0 {
			m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'j'})
		} else {
			m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'k'})
		}
		_ = m.renderFrame(140, 40, true)
	}
}

func Benchmark10WH_UsageDetail_MouseHover(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(b, now, false)
	m.tab = tuiTabUsage
	m.groupIdx = tuiUsageGroupIndex("provider")
	m.detailOpen[tuiTabUsage] = true
	m.cursor[tuiTabUsage] = 0
	_ = m.renderFrame(140, 40, true)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.renderFrame(140, 40, true)
	}
}

func Benchmark10WH_HostsOverlay_Render(b *testing.B) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	tmp := b.TempDir()
	cfgPath := filepath.Join(tmp, "config.toml")
	var sb strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&sb, "[hosts.node%02d]\ntarget = \"dev@lin-node-%02d.ts.net\"\n", i, i)
	}
	if err := os.WriteFile(cfgPath, []byte(sb.String()), 0o600); err != nil {
		b.Fatal(err)
	}
	origCfg := ConfigFile
	ConfigFile = cfgPath
	b.Cleanup(func() { ConfigFile = origCfg })

	m := build10WHHugeFleetModel(b, now, false)
	m.showHosts = true
	_ = m.renderFrame(140, 40, true)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.renderFrame(140, 40, true)
	}
}

func Benchmark10WH_DevBuildBarSpec_Cold(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		vcsBuildOnce = sync.Once{}
		vcsBuildCached = vcsBuildInfo{}
		_ = devBuildBarSpec()
	}
}

// ---------------------------------------------------------------- Bad-Condition & Equivalence Tests

func Test10WH_SanitizeMaliciousInjectionAndImmutability(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(t, now, true)

	// Poison additional rendered fields and capture original shared references.
	origStatus := map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 10.0, "mem": float64(40 * GiB)},
		"load":     1.5,
		"leases": []any{
			map[string]any{
				"id":      "L42\x1b[2J",
				"agent":   "evil\x1b]0;title\a-agent",
				"project": "proj\x1b[8;31m\r\nname",
				"label":   "job\x1bP1$r\x1b\\lbl",
				"cores":   2.0,
				"mem":     float64(2 * GiB),
				"granted": float64(now - 30),
			},
		},
		"locks": map[string]any{
			"gpu\x1b[2J": map[string]any{"agent": "bad\x07a", "reason": "hold\nme"},
		},
		"queue":  []any{},
		"alerts": []*Alert{{Kind: "stall\x1b[31m", Subject: "L42\a", Detail: "stuck\u009b2J", Agent: "a\x7fb", Lease: "L42"}},
	}
	origInbox := append([]TuiInboxMessage(nil), m.snap.inboxMessages...)
	origInbox[0].From = "sender\x1b[2J\nname"
	origInbox[0].Text = "line1\x1b]52;c;ZXZpbA==\a\r\nline2\x1b[8;31m"
	origAlerts := append([]TuiAlertItem(nil), m.snap.alerts...)
	origAlerts[0].Detail = "alert\x1b[2J\u009b3Jdetail"
	origSessions := append([]LinkedSession(nil), m.snap.linked.Sessions...)
	origJobs := append([]TuiJobSummary(nil), m.snap.recentJobs...)
	origFleet := m.snap.fleet
	origFleetErr := origFleet.Hosts[0].Error

	m.snap.status = origStatus
	m.snap.inboxMessages = origInbox
	m.snap.alerts = origAlerts
	m.snap.linked.Sessions = origSessions
	m.snap.recentJobs = origJobs
	m.notice = "notice\x1b]0;owned\a\r\nline"
	m.quotaHistErr = "qerr\x1b[2Jfailed"
	m.quotaHistPoints = []QuotaHistoryPoint{{TS: now - 60, Provider: "claude\x1b[31m", Window: "5h", Host: "h\a1"}}
	m.quotaHistEvents = []QuotaHistoryEvent{{TS: now - 30, Kind: "rebound\x1b[2J", Summary: "sum\u009b2J"}}
	m.bumpSnapGen()

	for tab := tuiTab(0); tab < tuiTabCount; tab++ {
		m.tab = tab
		m.detailOpen[tab] = true
		for _, color := range []bool{false, true} {
			frame := m.renderFrame(140, 40, color)
			assertOnlyTerminalText(t, fmt.Sprintf("tab=%d color=%v", tab, color), frame, color)
		}
	}

	// Verify multiline inbox text preserved '\n' while stripping ANSI/CR.
	if m.snap.inboxMessages[0].From != "sender name" {
		t.Fatalf("inbox From not sanitized: %q", m.snap.inboxMessages[0].From)
	}
	if m.snap.inboxMessages[0].Text != "line1\nline2" {
		t.Fatalf("inbox Text did not preserve newline / strip escapes: %q", m.snap.inboxMessages[0].Text)
	}
	if strings.Contains(m.notice, "\x1b") || strings.Contains(m.notice, "\n") {
		t.Fatalf("notice not sanitized: %q", m.notice)
	}
	if strings.Contains(m.quotaHistErr, "\x1b") {
		t.Fatalf("quotaHistErr not sanitized: %q", m.quotaHistErr)
	}
	if strings.Contains(m.quotaHistPoints[0].Provider, "\x1b") || strings.Contains(m.quotaHistEvents[0].Summary, "\u009b") {
		t.Fatalf("quotaHist points/events not sanitized: %+v %+v", m.quotaHistPoints[0], m.quotaHistEvents[0])
	}

	// Verify shared backing data was NEVER mutated in place.
	if _, ok := origStatus["locks"].(map[string]any)["gpu\x1b[2J"]; !ok {
		t.Fatal("origStatus was mutated in place")
	}
	if !strings.Contains(origInbox[0].From, "\x1b") || !strings.Contains(origInbox[0].Text, "\x1b") {
		t.Fatal("origInbox was mutated in place")
	}
	if !strings.Contains(origAlerts[0].Detail, "\x1b") {
		t.Fatal("origAlerts was mutated in place")
	}
	if !strings.Contains(origSessions[0].Title, "\x1b") {
		t.Fatal("origSessions was mutated in place")
	}
	if !strings.Contains(origJobs[0].Label, "\x1b") {
		t.Fatal("origJobs was mutated in place")
	}
	if origFleet.Hosts[0].Error != origFleetErr {
		t.Fatal("origFleet was mutated in place")
	}

	// Status-only tick with dirty nested map must also be cleaned in a single pass
	// without mutating the source map in place.
	dirtyTick := map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 8.0, "mem": float64(32 * GiB)},
		"load":     2.0,
		"leases":   []any{map[string]any{"id": "L99", "agent": "x\x1b[2Jy", "cores": 4.0, "mem": float64(4 * GiB), "granted": float64(now)}},
		"queue":    []any{},
		"locks":    map[string]any{},
		"pressure": map[string]any{
			"bad\x1b[31mkey": map[string]any{"note\x1b[2J": "nested\x1b]0;evil\a"},
		},
	}
	if !m.applyStatusMsg(tuiStatusMsg{st: dirtyTick, err: "bad\x1b]0;x\aerr", now: now + 2}) {
		t.Fatal("expected dirty status tick to trigger redraw")
	}
	frame := m.renderFrame(140, 40, true)
	assertOnlyTerminalText(t, "status-tick-dirty", frame, true)
	if strings.Contains(m.snap.statusErr, "\x1b") {
		t.Fatalf("statusErr not sanitized on status tick: %q", m.snap.statusErr)
	}
	if dirtyTick["leases"].([]any)[0].(map[string]any)["agent"] != "x\x1b[2Jy" {
		t.Fatal("dirtyTick shared map mutated in place")
	}
	if _, stillRaw := dirtyTick["pressure"].(map[string]any)["bad\x1b[31mkey"]; !stillRaw {
		t.Fatal("dirtyTick nested pressure map mutated in place")
	}
	cleanedPressure := m.snap.status["pressure"].(map[string]any)
	if _, hasRawKey := cleanedPressure["bad\x1b[31mkey"]; hasRawKey {
		t.Fatal("dirty key not removed from cleaned pressure map")
	}
	if got := cleanedPressure["badkey"].(map[string]any)["note"]; got != "nested" {
		t.Fatalf("nested dirty map value = %q, want %q", got, "nested")
	}
}

func Test10WH_PrivacyNoLeaksMultiWordAndPatterns(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(t, now, false)

	// Add tricky multi-word job label, slash repo, non-word-start name, Windows path,
	// multiple private host suffixes, emails, and money/AIC values.
	m.snap.status["locks"] = map[string]any{
		"studio-vm": map[string]any{"agent": "worktree-alpha", "reason": "capture"},
		"@team-gpu": map[string]any{"agent": "worktree-alpha", "reason": "shared"},
	}
	m.snap.recentJobs[0].Label = "nightly benchmark suite 001"
	m.snap.recentJobs[0].Repo = "acme/billing-core"
	// Add nested private host + multi-provider analytics to also verify maximal
	// domain matching and deterministic provAnalytics redaction.
	m.snap.provAnalytics = map[string]ProviderAnalyticsSummary{
		"anthropic": {TopProjects: []ProjectUsageRow{{Repo: "repo-zeta"}, {Repo: "repo-alpha"}}},
		"openai":    {TopProjects: []ProjectUsageRow{{Repo: "repo-beta"}}},
	}
	m.snap.alerts[0] = TuiAlertItem{
		Time:    float64(now - 10),
		Event:   "active",
		Kind:    "long-wait",
		Subject: "L7777",
		Lease:   "L7777",
		Agent:   "worktree-alpha",
		Host:    "lin-node-01",
		Active:  true,
		Detail:  `waiting: studio-vm and @team-gpu held by worktree-alpha for nightly benchmark suite 001 in acme/billing-core; my-studio-vm ok; contact alice.smith+ops@secret.corp see /Users/alice/src/proj /home/bob/k.pem C:\Users\carol\app\cfg.toml on box.localdomain dev.lan app.internal app.internal.ts.net db.home.arpa cost $123.45 848,520 AIC`,
	}

	red1, _ := tuiRedactSnapshotWithPeers(m.snap, 1, "provider", m.fleetPeers)
	red2, _ := tuiRedactSnapshotWithPeers(m.snap, 2, "provider", m.fleetPeers)

	// Deterministic alias check across two independent redactions.
	red2Again, _ := tuiRedactSnapshotWithPeers(m.snap, 2, "provider", m.fleetPeers)
	if red2.alerts[0].Detail != red2Again.alerts[0].Detail {
		t.Fatalf("non-deterministic redaction:\n1: %s\n2: %s", red2.alerts[0].Detail, red2Again.alerts[0].Detail)
	}
	if red2.provAnalytics["openai"].TopProjects[0].Repo != red2Again.provAnalytics["openai"].TopProjects[0].Repo {
		t.Fatalf("non-deterministic provAnalytics redaction: %q vs %q",
			red2.provAnalytics["openai"].TopProjects[0].Repo, red2Again.provAnalytics["openai"].TopProjects[0].Repo)
	}

	mustNotContain := []string{
		"worktree-alpha",
		"nightly benchmark suite 001",
		"acme/billing-core",
		"@team-gpu",
		"alice.smith+ops@secret.corp",
		"/Users/alice",
		"/home/bob",
		`C:\Users\carol`,
		"box.localdomain",
		"dev.lan",
		"app.internal",
		"ts.net",
		"db.home.arpa",
		"lin-node-01",
	}
	for _, secret := range mustNotContain {
		if strings.Contains(red1.alerts[0].Detail, secret) {
			t.Fatalf("privacy=1 leaked %q in %q", secret, red1.alerts[0].Detail)
		}
		if strings.Contains(red2.alerts[0].Detail, secret) {
			t.Fatalf("privacy=2 leaked %q in %q", secret, red2.alerts[0].Detail)
		}
	}
	// Whole-word boundary preserved: "my-studio-vm" must NOT be partially corrupted.
	if !strings.Contains(red1.alerts[0].Detail, "my-studio-vm") {
		t.Fatalf("whole-word boundary broken for my-studio-vm: %q", red1.alerts[0].Detail)
	}
	// Privacy=2 must additionally mask lease IDs and money/AIC.
	for _, lvl2Secret := range []string{"L7777", "$123.45", "848,520 AIC"} {
		if strings.Contains(red2.alerts[0].Detail, lvl2Secret) {
			t.Fatalf("privacy=2 leaked %q in %q", lvl2Secret, red2.alerts[0].Detail)
		}
	}

	// 1. Initial privacy frame before loadedStatus=true followed by status load must
	//    propagate loadedStatus=true to the cached redacted snapshot.
	m.privacy = 2
	m.snap.loadedStatus = false
	m.snap.status = nil
	m.bumpSnapGen()
	m.tab = tuiTabOverview
	loadingFrame := stripANSI(m.renderFrame(140, 40, false))
	if !strings.Contains(loadingFrame, "Loading coordinator status") {
		t.Fatalf("expected loading status text before initial status response:\n%s", loadingFrame)
	}
	firstRedactor := m.redactedRedactor
	if firstRedactor == nil {
		t.Fatal("expected cached redactor")
	}

	knownSt := map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 12.0, "mem": float64(48 * GiB)},
		"load":     1.9,
		"leases":   []any{map[string]any{"id": "L8888", "agent": "worker-agent-001", "cores": 2.0, "mem": float64(2 * GiB), "granted": float64(now)}},
		"queue":    []any{},
		"locks":    map[string]any{},
	}
	if !m.applyStatusMsg(tuiStatusMsg{st: knownSt, now: now + 2}) {
		t.Fatal("expected initial status tick to trigger redraw")
	}
	loadedFrame := stripANSI(m.renderFrame(140, 40, false))
	if strings.Contains(loadedFrame, "Loading coordinator status") {
		t.Fatalf("cached loadedStatus stayed false after status tick:\n%s", loadedFrame)
	}
	if m.redactedRedactor != firstRedactor {
		t.Fatal("expected status-only tick without new entities to reuse cached redactor")
	}

	// 2. Status-only tick introducing a new host, agent, repo, job, and lock must rebuild
	//    dependent cached text (inbox messages, fleet queue reasons, alerts, statusErr).
	m.snap.inboxMessages[0].Text = "ping from secret-new-box"
	m.snap.fleet.Queue = []map[string]any{{
		"id":     "L9999",
		"agent":  "worker-agent-002",
		"reason": "waiting for brand-new-lock held by brand-new-agent",
	}}
	m.bumpInboxGen()
	_ = m.renderFrame(140, 40, false)

	newSt := map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 10.0, "mem": float64(40 * GiB)},
		"load":     2.1,
		"leases":   []any{map[string]any{"id": "L8888", "host": "secret-new-box.ts.net", "agent": "brand-new-agent", "project": "secret-new-repo", "label": "secret-job", "cores": 2.0, "mem": float64(2 * GiB), "granted": float64(now)}},
		"queue":    []any{},
		"locks": map[string]any{
			"studio-vm":      map[string]any{"agent": "worktree-alpha", "reason": "capture"},
			"@team-gpu":      map[string]any{"agent": "worktree-alpha", "reason": "shared"},
			"brand-new-lock": map[string]any{"agent": "brand-new-agent", "reason": "r"},
		},
	}
	if !m.applyStatusMsg(tuiStatusMsg{st: newSt, err: "dial secret-box.ts.net as ops@private.corp (/Users/alice/sock)", now: now + 4}) {
		t.Fatal("expected status tick to trigger redraw")
	}
	m.tab = tuiTabInbox
	inboxFrame := stripANSI(m.renderFrame(140, 40, false))
	m.tab = tuiTabLeases
	leasesFrame := stripANSI(m.renderFrame(140, 40, false))
	for _, s := range []string{"secret-new-box", "brand-new-agent", "secret-new-repo", "brand-new-lock", "secret-box.ts.net", "ops@private.corp", "/Users/alice"} {
		if strings.Contains(inboxFrame, s) {
			t.Fatalf("status-tick privacy=2 inbox frame leaked %q:\n%s", s, inboxFrame)
		}
		if strings.Contains(leasesFrame, s) {
			t.Fatalf("status-tick privacy=2 leases frame leaked %q:\n%s", s, leasesFrame)
		}
	}
	if strings.Contains(m.redactedSnap.fleet.Queue[0]["reason"].(string), "brand-new-lock") ||
		strings.Contains(m.redactedSnap.fleet.Queue[0]["reason"].(string), "brand-new-agent") {
		t.Fatalf("fleet queue reason not re-redacted after status tick: %q", m.redactedSnap.fleet.Queue[0]["reason"])
	}
}

func Test10WH_IdleInboxTickAndChangeDetection(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(t, now, false)

	// First apply with identical local data must return false (no redraw, no snapGen bump).
	gen0 := m.snapGen
	inboxGen0 := m.inboxGen
	msg := tuiInboxMsg{
		messages: append([]TuiInboxMessage(nil), m.localInbox...),
		alerts:   append([]TuiAlertItem(nil), m.localAlerts...),
		now:      now + 2,
	}
	if m.applyInboxMsg(msg) {
		t.Fatal("unchanged idle inbox poll must return false")
	}
	if m.snapGen != gen0 || m.inboxGen != inboxGen0 {
		t.Fatalf("unchanged idle inbox poll bumped gens: snapGen %d->%d inboxGen %d->%d", gen0, m.snapGen, inboxGen0, m.inboxGen)
	}

	// Flipping Read flag must return true and bump snapGen/inboxGen.
	msg2 := tuiInboxMsg{
		messages: append([]TuiInboxMessage(nil), m.localInbox...),
		alerts:   append([]TuiAlertItem(nil), m.localAlerts...),
		now:      now + 4,
	}
	msg2.messages[0].Read = !msg2.messages[0].Read
	if !m.applyInboxMsg(msg2) {
		t.Fatal("read-state change must trigger redraw")
	}
	if m.snapGen != gen0+1 || m.inboxGen != inboxGen0+1 {
		t.Fatalf("expected gen increment after read-state change: snapGen=%d inboxGen=%d", m.snapGen, m.inboxGen)
	}

	// Identical poll right after change must return false again.
	if m.applyInboxMsg(msg2) {
		t.Fatal("repeat poll after read-state change should not redraw")
	}

	// Changing alerts or error must trigger redraw.
	msg3 := msg2
	msg3.inboxErr = "daemon offline"
	if !m.applyInboxMsg(msg3) {
		t.Fatal("inboxErr change must trigger redraw")
	}
	if m.applyInboxMsg(msg3) {
		t.Fatal("unchanged inboxErr must not trigger redraw")
	}
}

func Test10WH_CollectLocalInboxOfflineNoRetrySleep(t *testing.T) {
	savedCall := callFn
	savedSock := SocketPath
	savedHist := HistoryFile
	t.Cleanup(func() {
		callFn = savedCall
		SocketPath = savedSock
		HistoryFile = savedHist
	})

	HistoryFile = filepath.Join(t.TempDir(), "history.jsonl")

	// 1. Verify retry == 0 is passed to callFn (never sleeping 2s on retry=2).
	var seenRetries []float64
	callFn = func(req map[string]any, sock string, retry float64, quiet bool) (map[string]any, error) {
		seenRetries = append(seenRetries, retry)
		return nil, fmt.Errorf("connect: no such file")
	}
	_, ierr, _, aerr := collectLocalInboxAndAlerts(7*86400, nil, time.Now().Unix())
	if ierr == "" || aerr == "" {
		t.Fatalf("expected errors when daemon offline, got inboxErr=%q alertsErr=%q", ierr, aerr)
	}
	for _, r := range seenRetries {
		if r != 0 {
			t.Fatalf("collectLocalInboxAndAlerts passed retry=%v, want 0", r)
		}
	}

	// 2. Real call against a missing Unix socket must finish fast (<500ms, not 2000ms).
	callFn = savedCall
	missingSock := filepath.Join(t.TempDir(), "missing.sock")
	SocketPath = missingSock
	t.Setenv("AGENT_COORD_SOCKET", missingSock)
	t0 := time.Now()
	_, ierr2, _, _ := collectLocalInboxAndAlerts(7*86400, nil, time.Now().Unix())
	elapsed := time.Since(t0)
	if ierr2 == "" {
		t.Fatal("expected error for missing socket")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("offline collectLocalInboxAndAlerts took %v (expected <500ms without retry sleep)", elapsed)
	}
}

func Test10WH_QuotaHistoryCorruptTruncatedAndInteractiveAsync(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	dir := t.TempDir()

	// Missing file returns empty cleanly.
	pts, evs, err := loadQuotaHistoryForRowCached(dir, "claude", "claude-acct-0", "user0@acme.corp", "5h", now-86400)
	if err != nil || len(pts) != 0 || len(evs) != 0 {
		t.Fatalf("missing file: pts=%d evs=%d err=%v", len(pts), len(evs), err)
	}

	// Write mixed valid + corrupt + truncated + blank lines.
	p1, _ := json.Marshal(QuotaHistoryPoint{TS: now - 3600, Provider: "claude", Name: "claude-acct-0", Account: "user0@acme.corp", Window: "5h", RemainingPct: 80, UsedPct: 20})
	p2, _ := json.Marshal(QuotaHistoryPoint{TS: now - 1800, Provider: "claude", Name: "claude-acct-0", Account: "user0@acme.corp", Window: "5h", RemainingPct: 50, UsedPct: 50})
	p3, _ := json.Marshal(QuotaHistoryPoint{TS: now - 600, Provider: "claude", Name: "claude-acct-0", Account: "user0@acme.corp", Window: "5h", RemainingPct: 72, UsedPct: 28})
	corruptContent := strings.Join([]string{
		"",
		"not valid json {{{",
		`{"ts":0,"provider":"claude","window":"5h"}`,
		string(p1),
		`{"ts":12345,"provider":"","window":"5h"}`,
		string(p2),
		string(p3),
		`{"ts":1797768000,"provider":"claude","win`, // truncated final line
	}, "\n")
	path := quotaHistoryPath(dir)
	if err := os.WriteFile(path, []byte(corruptContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Cached loader must match LoadQuotaHistory + filterQuotaHistoryForRow 1:1.
	wantPts, err := loadQuotaHistoryForRow(dir, "claude", "claude-acct-0", "user0@acme.corp", "5h", now-86400)
	if err != nil {
		t.Fatalf("loadQuotaHistoryForRow: %v", err)
	}
	gotPts, gotEvs, err := loadQuotaHistoryForRowCached(dir, "claude", "claude-acct-0", "user0@acme.corp", "5h", now-86400)
	if err != nil {
		t.Fatalf("loadQuotaHistoryForRowCached: %v", err)
	}
	if len(gotPts) != 3 || len(gotPts) != len(wantPts) {
		t.Fatalf("got %d pts, want %d", len(gotPts), len(wantPts))
	}
	for i := range wantPts {
		if gotPts[i] != wantPts[i] {
			t.Fatalf("pt[%d] = %+v, want %+v", i, gotPts[i], wantPts[i])
		}
	}
	if len(gotEvs) == 0 {
		t.Fatal("expected rebound event to be detected from cached points")
	}

	// Appending a new point invalidates the file-stamped cache immediately.
	p4, _ := json.Marshal(QuotaHistoryPoint{TS: now - 60, Provider: "claude", Name: "claude-acct-0", Account: "user0@acme.corp", Window: "5h", RemainingPct: 68, UsedPct: 32})
	if err := os.WriteFile(path, []byte(corruptContent+"\n"+string(p4)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotPts2, _, err := loadQuotaHistoryForRowCached(dir, "claude", "claude-acct-0", "user0@acme.corp", "5h", now-86400)
	if err != nil || len(gotPts2) != 4 {
		t.Fatalf("after file update expected 4 pts, got %d (err=%v)", len(gotPts2), err)
	}

	// Interactive mode: cold cache must NOT synchronously load from disk inside renderFrame.
	coldDir := t.TempDir()
	write10WHQuotaHistoryFile(t, coldDir, now, 200)
	m := build10WHHugeFleetModel(t, now, false)
	m.fleetEnabled = false
	m.interactive = true
	m.tab = tuiTabQuotas
	m.detailOpen[tuiTabQuotas] = true
	m.quotaHistoryDir = coldDir

	frame := stripANSI(m.renderFrame(140, 40, false))
	if !m.quotaHistLoading || !m.quotaHistNeedsFetch || len(m.quotaHistPoints) != 0 {
		t.Fatalf("interactive cold render must schedule async fetch instead of blocking: loading=%v needsFetch=%v pts=%d",
			m.quotaHistLoading, m.quotaHistNeedsFetch, len(m.quotaHistPoints))
	}
	if !strings.Contains(frame, "Loading quota history...") {
		t.Fatalf("expected loading indicator on interactive cold render:\n%s", frame)
	}

	// Once warmed into the in-memory cache, interactive row switch serves immediately in O(1).
	_, _, err = loadQuotaHistoryForRowCached(coldDir, "claude", "claude-acct-0", "user0@acme.corp", "5h", now-7*86400)
	if err != nil {
		t.Fatal(err)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'j'})
	_ = m.renderFrame(140, 40, false)
	if m.quotaHistLoading || !m.quotaHistLoaded || len(m.quotaHistPoints) == 0 {
		t.Fatalf("interactive warm cache render should serve immediately: loading=%v loaded=%v pts=%d",
			m.quotaHistLoading, m.quotaHistLoaded, len(m.quotaHistPoints))
	}
}

func Test10WH_UsageDetailBreakdownEquivalenceAndInvalidation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	m := build10WHHugeFleetModel(t, now, false)
	rollups := m.usageDetailRollups()

	// Verify single-pass queryRollupDetailSections matches QueryRollupDetail 1:1 across all groupings.
	for _, tc := range []struct {
		by          string
		key         string
		sinceSec    float64
		agentFilter string
	}{
		{"provider", "anthropic", 7 * 86400, ""},
		{"provider", "openai", 30 * 86400, "codex"},
		{"agent", "claude", 7 * 86400, ""},
		{"model", "claude-opus-4-6", 7 * 86400, ""},
		{"repo", "acme-platform", 7 * 86400, ""},
		{"host", "lin-node-01", 7 * 86400, ""},
	} {
		secs := tuiUsageDetailSections(tc.by)
		got := queryRollupDetailSections(rollups, tc.sinceSec, tc.by, tc.key, tc.agentFilter, secs, now)
		if len(got) != len(secs) {
			t.Fatalf("%s/%s: got %d sections, want %d", tc.by, tc.key, len(got), len(secs))
		}
		for s, sec := range secs {
			want := QueryRollupDetail(rollups, tc.sinceSec, tc.by, tc.key, tc.agentFilter, sec.By, now)
			if got[s].total != want.Totals.Total {
				t.Fatalf("%s/%s->%s total=%d want=%d", tc.by, tc.key, sec.By, got[s].total, want.Totals.Total)
			}
			if len(got[s].rows) != len(want.Rows) {
				t.Fatalf("%s/%s->%s rows=%d want=%d", tc.by, tc.key, sec.By, len(got[s].rows), len(want.Rows))
			}
			for i := range want.Rows {
				gr, wr := got[s].rows[i], want.Rows[i]
				if gr.key != wr.Key || gr.total != wr.Total || gr.turns != wr.Turns || gr.unpriced != wr.Unpriced {
					t.Fatalf("%s/%s->%s row[%d] mismatch: got=%+v want=%+v", tc.by, tc.key, sec.By, i, gr, wr)
				}
				if (gr.cost == nil) != (wr.Cost == nil) {
					t.Fatalf("%s/%s->%s row[%d] cost nil mismatch", tc.by, tc.key, sec.By, i)
				}
				if gr.cost != nil && fmt.Sprintf("%.6f", *gr.cost) != fmt.Sprintf("%.6f", *wr.Cost) {
					t.Fatalf("%s/%s->%s row[%d] cost=%.6f want=%.6f", tc.by, tc.key, sec.By, i, *gr.cost, *wr.Cost)
				}
			}
		}
	}

	// Verify memoization hits on repeat call and invalidates when key/width/palette changes.
	palColor := makeTuiPalette(true)
	palMono := makeTuiPalette(false)
	l1 := m.usageDetailBreakdownLines("provider", "anthropic", 130, false, false, palColor)
	l2 := m.usageDetailBreakdownLines("provider", "anthropic", 130, false, false, palColor)
	if len(l1) == 0 || !sameSliceHeader(l1, l2) {
		t.Fatal("expected usageDetailBreakdownLines to reuse cached slice on identical call")
	}
	l3 := m.usageDetailBreakdownLines("provider", "openai", 130, false, false, palColor)
	if sameSliceHeader(l1, l3) {
		t.Fatal("expected different key to invalidate usageDetailBreakdownLines cache")
	}
	l4 := m.usageDetailBreakdownLines("provider", "openai", 130, false, false, palMono)
	if sameSliceHeader(l3, l4) {
		t.Fatal("expected palette color change to invalidate usageDetailBreakdownLines cache")
	}
}

func Test10WH_ReadGitHeadInfoAllLayouts(t *testing.T) {
	t.Parallel()

	// 1. Normal .git directory with loose branch ref.
	repo1 := t.TempDir()
	refDir := filepath.Join(repo1, ".git", "refs", "heads", "feat")
	if err := os.MkdirAll(refDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sha1 := "0123456789abcdef0123456789abcdef01234567"
	_ = os.WriteFile(filepath.Join(repo1, ".git", "HEAD"), []byte("ref: refs/heads/feat/perf\n"), 0o600)
	_ = os.WriteFile(filepath.Join(refDir, "perf"), []byte(sha1+"\n"), 0o600)
	sub1 := filepath.Join(repo1, "a", "b")
	_ = os.MkdirAll(sub1, 0o755)
	if br, sha, ok := readGitHeadInfo(sub1); !ok || br != "feat/perf" || sha != sha1 {
		t.Fatalf("normal repo: got (%q, %q, %v)", br, sha, ok)
	}

	// 2. Packed-refs fallback (no loose ref file).
	repo2 := t.TempDir()
	_ = os.MkdirAll(filepath.Join(repo2, ".git"), 0o755)
	sha2 := "fedcba9876543210fedcba9876543210fedcba98"
	_ = os.WriteFile(filepath.Join(repo2, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600)
	_ = os.WriteFile(filepath.Join(repo2, ".git", "packed-refs"), []byte("# pack-refs\n"+sha2+" refs/heads/main\n^0000000\n"), 0o600)
	if br, sha, ok := readGitHeadInfo(repo2); !ok || br != "main" || sha != sha2 {
		t.Fatalf("packed-refs repo: got (%q, %q, %v)", br, sha, ok)
	}

	// 3. Detached HEAD.
	repo3 := t.TempDir()
	_ = os.MkdirAll(filepath.Join(repo3, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(repo3, ".git", "HEAD"), []byte(sha1+"\n"), 0o600)
	if br, sha, ok := readGitHeadInfo(repo3); !ok || br != "" || sha != sha1 {
		t.Fatalf("detached HEAD: got (%q, %q, %v)", br, sha, ok)
	}

	// 4. Git worktree (.git file pointing to gitdir + commondir).
	base := t.TempDir()
	common := filepath.Join(base, "common-git")
	wtGit := filepath.Join(common, "worktrees", "wt1")
	wtDir := filepath.Join(base, "wt1")
	_ = os.MkdirAll(wtGit, 0o755)
	_ = os.MkdirAll(wtDir, 0o755)
	_ = os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGit+"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(wtGit, "commondir"), []byte("../..\n"), 0o600)
	_ = os.WriteFile(filepath.Join(wtGit, "HEAD"), []byte("ref: refs/heads/wt-branch\n"), 0o600)
	_ = os.WriteFile(filepath.Join(common, "packed-refs"), []byte(sha2+" refs/heads/wt-branch\n"), 0o600)
	if br, sha, ok := readGitHeadInfo(wtDir); !ok || br != "wt-branch" || sha != sha2 {
		t.Fatalf("worktree repo: got (%q, %q, %v)", br, sha, ok)
	}

	// 5. Missing .git / corrupt HEAD degrades cleanly.
	empty := t.TempDir()
	if br, sha, ok := readGitHeadInfo(empty); ok || br != "" || sha != "" {
		t.Fatalf("missing .git: got (%q, %q, %v)", br, sha, ok)
	}
	corrupt := t.TempDir()
	_ = os.MkdirAll(filepath.Join(corrupt, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(corrupt, ".git", "HEAD"), []byte("garbage-not-a-sha\n"), 0o600)
	if br, sha, ok := readGitHeadInfo(corrupt); ok || br != "" || sha != "" {
		t.Fatalf("corrupt HEAD: got (%q, %q, %v)", br, sha, ok)
	}

	// 6. Live repo worktree check (this test runs inside the git worktree).
	if br, sha, ok := readGitHeadInfo("."); !ok || !isGitHexSHA(sha) {
		t.Fatalf("live repo readGitHeadInfo('.'): got (%q, %q, %v)", br, sha, ok)
	}

	// 7. Dirty-state detection fallback when VCS build metadata is absent.
	if _, err := exec.LookPath("git"); err == nil {
		dirtyRepo := t.TempDir()
		run := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", dirtyRepo}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		run("init")
		run("config", "user.name", "Test")
		run("config", "user.email", "test@example.com")
		f := filepath.Join(dirtyRepo, "tracked.txt")
		_ = os.WriteFile(f, []byte("v1\n"), 0o600)
		run("add", "tracked.txt")
		run("commit", "-m", "init")
		if lookupGitDirtyState(dirtyRepo) {
			t.Fatal("clean repo reported dirty")
		}
		_ = os.WriteFile(f, []byte("v2\n"), 0o600)
		if !lookupGitDirtyState(dirtyRepo) {
			t.Fatal("modified tracked file not detected as dirty")
		}
	}
}

func Test10WH_FleetHostSpecsCacheInvalidation(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[hosts.alpha]\ntarget = \"dev@alpha.ts.net\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	origCfg := ConfigFile
	ConfigFile = cfgPath
	t.Cleanup(func() { ConfigFile = origCfg })

	m := newTuiModel(&Args{}, &ElasticConfig{})
	s1 := m.currentFleetHostSpecs()
	s2 := m.currentFleetHostSpecs()
	if len(s1) == 0 || !sameSliceHeader(s1, s2) {
		t.Fatal("expected currentFleetHostSpecs to hit cache when config.toml is unchanged")
	}

	// Update config.toml (size changes immediately) and verify cache invalidates.
	if err := os.WriteFile(cfgPath, []byte("[hosts.alpha]\ntarget = \"dev@alpha.ts.net\"\n[hosts.beta]\ntarget = \"dev@beta.ts.net\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s3 := m.currentFleetHostSpecs()
	if len(s3) != len(s1)+1 {
		t.Fatalf("expected cache invalidation after config update: got %d specs, want %d", len(s3), len(s1)+1)
	}
}

func Test10WH_IdleStatusFleetLeaseAndQuotaResetTransitions(t *testing.T) {
	t.Parallel()
	now := int64(1797210010)
	m := build10WHHugeFleetModel(t, now, false)
	m.fleetEnabled = true
	m.snap.status = map[string]any{
		"capacity": map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"free":     map[string]any{"cores": 16.0, "mem": float64(64 * GiB)},
		"load":     1.0,
		"leases":   []any{},
		"queue":    []any{},
		"locks":    map[string]any{},
	}
	m.snap.loadedStatus = true
	m.snap.fleet.Leases = []map[string]any{{"id": "L1", "agent": "worker", "cores": 2.0, "mem": float64(4 * GiB), "granted": float64(now - 5)}}
	if !m.applyStatusMsg(tuiStatusMsg{st: m.snap.status, now: now + 2}) {
		t.Fatal("expected redraw while active fleet lease is running")
	}

	// Without active fleet leases, crossing a quota ResetsAt within the same minute must redraw.
	m.snap.fleet.Leases = nil
	m.snap.quotas = []AccountQuota{{
		Name: "a", Provider: "claude",
		Windows: []QuotaWindow{{Name: "5h", Remaining: 10, Used: 90, ResetsAt: now + 4}},
	}}
	if m.applyStatusMsg(tuiStatusMsg{st: m.snap.status, now: now + 2}) {
		t.Fatal("expected idle tick before ResetsAt without active leases to suppress redraw")
	}
	if !m.applyStatusMsg(tuiStatusMsg{st: m.snap.status, now: now + 4}) {
		t.Fatal("expected redraw when quota ResetsAt crosses now")
	}
}
