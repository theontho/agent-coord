package meter

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// makeLargeStorageTree creates a realistic multi-agent storage tree across 8
// tracked agent roots with dirsPerAgent directories per agent and filesPerDir
// regular files per directory. Returns the home dir, total file count, total
// byte count, and one target directory inside claude for single-dir mutation
// tests/benchmarks.
func makeLargeStorageTree(tb testing.TB, dirsPerAgent, filesPerDir int) (home string, totalFiles, totalBytes int64, claudeMutDir string) {
	tb.Helper()
	home = tb.TempDir()
	agentRoots := []string{
		filepath.Join(home, ".claude", "projects"),
		filepath.Join(home, ".codex", "sessions"),
		filepath.Join(home, ".gemini", "antigravity-cli", "brain"),
		filepath.Join(home, ".gemini", "tmp"),
		filepath.Join(home, ".grok", "sessions"),
		filepath.Join(home, ".copilot", "logs"),
		filepath.Join(home, ".pi", "agent", "sessions"),
		filepath.Join(home, ".dsh", "sessions"),
	}
	payload := []byte(`{"type":"assistant","model":"claude-opus-4-6","tokens":1234,"ts":1797200000}` + "\n")
	payloadLen := int64(len(payload))

	for aIdx, root := range agentRoots {
		for d := 0; d < dirsPerAgent; d++ {
			// Two-level nesting to mirror real agent storage hierarchies.
			bucket := fmt.Sprintf("grp-%02d", d/25)
			leaf := fmt.Sprintf("sess-%04d", d)
			dir := filepath.Join(root, bucket, leaf)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				tb.Fatal(err)
			}
			if aIdx == 0 && d == 0 {
				claudeMutDir = dir
			}
			for f := 0; f < filesPerDir; f++ {
				p := filepath.Join(dir, fmt.Sprintf("log-%02d.jsonl", f))
				if err := os.WriteFile(p, payload, 0o644); err != nil {
					tb.Fatal(err)
				}
				totalFiles++
				totalBytes += payloadLen
			}
		}
	}
	return home, totalFiles, totalBytes, claudeMutDir
}

func storageCacheDiskBytes(stateDir string) int64 {
	var total int64
	for _, name := range []string{"storage-cache.json", "storage-dirs.bin.zst"} {
		if info, err := os.Stat(filepath.Join(stateDir, name)); err == nil {
			total += info.Size()
		}
	}
	return total
}

func setBenchConst[V any](tb testing.TB, dst *V, val V) {
	tb.Helper()
	prev := *dst
	*dst = val
	tb.Cleanup(func() { *dst = prev })
}

func resetStorageMemCachesForBench() {
	resetStorageCacheMemForTest()
}

func makeLargeModelBuckets(n, numModels int, now int64, includeOpenRouter bool) map[string]*UsageBucket {
	kinds := []string{"claude", "codex", "agy", "gemini", "grok", "copilot", "cursor"}
	if includeOpenRouter {
		kinds = append(kinds, "opencode", "pi")
	}
	models := make([]string, numModels)
	for i := 0; i < numModels; i++ {
		if includeOpenRouter && i%2 == 0 {
			models[i] = fmt.Sprintf("openrouter/provider-%02d/model-%03d", i%12, i)
		} else {
			models[i] = fmt.Sprintf("model-%03d", i)
		}
	}
	repos := []string{"agent-coord", "pr-coord", "skill-dump", "web-app", "ml-pipeline", "infra", "docs", "cli"}
	buckets := make(map[string]*UsageBucket, n)
	for i := 0; i < n; i++ {
		// Spread across 60 days so ~50% fall inside the 30-day window.
		ts := now - int64((i%5760)*900)
		kind := kinds[i%len(kinds)]
		prov := ""
		if includeOpenRouter && (kind == "opencode" || kind == "pi") {
			prov = "openrouter"
		}
		cost := float64(1+i%25) * 0.01
		buckets[fmt.Sprintf("b%d", i)] = &UsageBucket{
			TS:       ts,
			Kind:     kind,
			Provider: prov,
			Model:    models[i%numModels],
			Repo:     repos[i%len(repos)],
			Usage: TokenUsage{
				Input:      int64(400 + i%4000),
				Output:     int64(80 + i%800),
				CacheRead:  int64(1000 + i%6000),
				CacheWrite: int64(40 + i%400),
				Turns:      int64(1 + i%4),
				Cost:       &cost,
			},
		}
	}
	return buckets
}

func Benchmark10WHW2_Storage_WarmInMem_LargeTree(b *testing.B) {
	// 8 agents * 500 leaf dirs = 4,000 leaf dirs (~4,170 total dirs) and 20,000 files.
	home, wantFiles, wantBytes, _ := makeLargeStorageTree(b, 500, 5)
	stateDir := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setBenchConst(b, &storageNowFn, func() time.Time { return curNow })
	setBenchConst(b, &storageCacheTTL, 60*time.Second)

	// Prime cache with 2 signatures (matching agent-meter storage + agent-top).
	rep := ScanAgentStorage(home, 200000)
	if rep.TotalFiles != wantFiles || rep.TotalBytes != wantBytes {
		b.Fatalf("prime scan = (%d, %d), want (%d, %d)", rep.TotalFiles, rep.TotalBytes, wantFiles, wantBytes)
	}
	_ = ScanAgentStorage(home, 100000)
	diskBytes := storageCacheDiskBytes(stateDir)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := ScanAgentStorage(home, 200000)
		if got.TotalFiles != wantFiles || got.TotalBytes != wantBytes {
			b.Fatalf("warm scan = (%d, %d), want (%d, %d)", got.TotalFiles, got.TotalBytes, wantFiles, wantBytes)
		}
	}
	b.ReportMetric(float64(diskBytes), "cache_bytes")
}

func Benchmark10WHW2_Storage_WarmDiskLoad_LargeTree(b *testing.B) {
	home, wantFiles, wantBytes, _ := makeLargeStorageTree(b, 500, 5)
	stateDir := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setBenchConst(b, &storageNowFn, func() time.Time { return curNow })
	setBenchConst(b, &storageCacheTTL, 60*time.Second)

	// Prime cache with 2 signatures to mirror real multi-caller state.
	rep := ScanAgentStorage(home, 200000)
	if rep.TotalFiles != wantFiles || rep.TotalBytes != wantBytes {
		b.Fatalf("prime scan = (%d, %d), want (%d, %d)", rep.TotalFiles, rep.TotalBytes, wantFiles, wantBytes)
	}
	_ = ScanAgentStorage(home, 100000)
	diskBytes := storageCacheDiskBytes(stateDir)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		resetStorageMemCachesForBench()
		b.StartTimer()
		got := ScanAgentStorage(home, 200000)
		if got.TotalFiles != wantFiles || got.TotalBytes != wantBytes {
			b.Fatalf("warm disk scan = (%d, %d), want (%d, %d)", got.TotalFiles, got.TotalBytes, wantFiles, wantBytes)
		}
	}
	b.ReportMetric(float64(diskBytes), "cache_bytes")
}

func Benchmark10WHW2_Storage_SingleDirChange_LargeTree(b *testing.B) {
	home, wantFiles, wantBytes, mutDir := makeLargeStorageTree(b, 500, 5)
	stateDir := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setBenchConst(b, &storageNowFn, func() time.Time { return curNow })
	setBenchConst(b, &storageCacheTTL, 60*time.Second)

	rep := ScanAgentStorage(home, 200000)
	if rep.TotalFiles != wantFiles || rep.TotalBytes != wantBytes {
		b.Fatalf("prime scan = (%d, %d), want (%d, %d)", rep.TotalFiles, rep.TotalBytes, wantFiles, wantBytes)
	}

	extraPath := filepath.Join(mutDir, "active-session.jsonl")
	mt := time.Unix(1_797_300_100, 0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		payload := make([]byte, 128+i%64)
		if err := os.WriteFile(extraPath, payload, 0o644); err != nil {
			b.Fatal(err)
		}
		mt = mt.Add(time.Second)
		if err := os.Chtimes(mutDir, mt, mt); err != nil {
			b.Fatal(err)
		}
		wantF := wantFiles + 1
		wantB := wantBytes + int64(len(payload))
		b.StartTimer()

		got := ScanAgentStorage(home, 200000)
		if got.TotalFiles != wantF || got.TotalBytes != wantB {
			b.Fatalf("single-dir-change scan = (%d, %d), want (%d, %d)", got.TotalFiles, got.TotalBytes, wantF, wantB)
		}
	}
	b.ReportMetric(float64(storageCacheDiskBytes(stateDir)), "cache_bytes")
}

func Benchmark10WHW2_Storage_Past60sRefresh_LargeTree(b *testing.B) {
	home, wantFiles, wantBytes, _ := makeLargeStorageTree(b, 500, 5)
	stateDir := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	b.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setBenchConst(b, &storageNowFn, func() time.Time { return curNow })
	setBenchConst(b, &storageCacheTTL, 60*time.Second)

	rep := ScanAgentStorage(home, 200000)
	if rep.TotalFiles != wantFiles || rep.TotalBytes != wantBytes {
		b.Fatalf("prime scan = (%d, %d), want (%d, %d)", rep.TotalFiles, rep.TotalBytes, wantFiles, wantBytes)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		// Cross the 60s report TTL cliff on every iteration while staying well within 24h.
		curNow = curNow.Add(65 * time.Second)
		b.StartTimer()

		got := ScanAgentStorage(home, 200000)
		if got.TotalFiles != wantFiles || got.TotalBytes != wantBytes {
			b.Fatalf("past-60s scan = (%d, %d), want (%d, %d)", got.TotalFiles, got.TotalBytes, wantFiles, wantBytes)
		}
	}
	b.ReportMetric(float64(storageCacheDiskBytes(stateDir)), "cache_bytes")
}

func Benchmark10WHW2_BuildAllProviderAnalytics(b *testing.B) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	stdProviders := []string{"all", "claude", "codex", "agy", "gemini", "grok", "copilot", "cursor"}
	stdSpecs := make([]ProviderAnalyticsSpec, len(stdProviders))
	for i, p := range stdProviders {
		stdSpecs[i] = ProviderAnalyticsSpec{Provider: p, ResetsAt: now + 3*86400, WindowSec: 7 * 86400}
	}
	withORSpecs := append(append([]ProviderAnalyticsSpec(nil), stdSpecs...),
		ProviderAnalyticsSpec{Provider: "openrouter", ResetsAt: now + 3*86400, WindowSec: 7 * 86400},
		ProviderAnalyticsSpec{Provider: "pi", ResetsAt: now + 3*86400, WindowSec: 7 * 86400},
	)

	b.Run("200kBuckets_5Models_NoByProvider", func(b *testing.B) {
		buckets := makeLargeModelBuckets(200_000, 5, now, false)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := BuildAllProviderAnalytics(buckets, stdSpecs, now)
			if len(res) != len(stdSpecs) {
				b.Fatalf("len=%d", len(res))
			}
		}
	})

	b.Run("200kBuckets_120Models_NoByProvider", func(b *testing.B) {
		buckets := makeLargeModelBuckets(200_000, 120, now, false)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := BuildAllProviderAnalytics(buckets, stdSpecs, now)
			if len(res) != len(stdSpecs) {
				b.Fatalf("len=%d", len(res))
			}
		}
	})

	b.Run("200kBuckets_250Models_WithByProvider", func(b *testing.B) {
		buckets := makeLargeModelBuckets(200_000, 250, now, true)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := BuildAllProviderAnalytics(buckets, withORSpecs, now)
			if len(res) != len(withORSpecs) {
				b.Fatalf("len=%d", len(res))
			}
		}
	})
}

func assertAnalyticsSummaryNearEq(t *testing.T, label string, got, want ProviderAnalyticsSummary) {
	t.Helper()
	nearEq := func(a, b float64) bool { return math.Abs(a-b) <= 1e-9 }
	if got.Provider != want.Provider ||
		got.Window30dTokens != want.Window30dTokens ||
		got.Window30dHasCost != want.Window30dHasCost ||
		!nearEq(got.Window30dCost, want.Window30dCost) ||
		got.TopModel != want.TopModel ||
		got.Today.Date != want.Today.Date ||
		got.Today.Tokens != want.Today.Tokens ||
		got.Today.Turns != want.Today.Turns ||
		got.Today.HasCost != want.Today.HasCost ||
		!nearEq(got.Today.Cost, want.Today.Cost) ||
		got.Today.TopModel != want.Today.TopModel ||
		got.Today.TopModelTokens != want.Today.TopModelTokens ||
		!nearEq(got.Today.TopModelCost, want.Today.TopModelCost) {
		t.Fatalf("%s summary mismatch:\ngot:  %+v\nwant: %+v", label, got, want)
	}
	if len(got.Daily) != len(want.Daily) {
		t.Fatalf("%s daily len %d != %d", label, len(got.Daily), len(want.Daily))
	}
	for i := range got.Daily {
		gd, wd := got.Daily[i], want.Daily[i]
		if gd.Date != wd.Date || gd.Tokens != wd.Tokens || gd.Turns != wd.Turns ||
			gd.HasCost != wd.HasCost || !nearEq(gd.Cost, wd.Cost) ||
			gd.TopModel != wd.TopModel || gd.TopModelTokens != wd.TopModelTokens ||
			!nearEq(gd.TopModelCost, wd.TopModelCost) {
			t.Fatalf("%s daily[%d] mismatch:\ngot:  %+v\nwant: %+v", label, i, gd, wd)
		}
	}
	if len(got.RecentWindows) != len(want.RecentWindows) {
		t.Fatalf("%s recent len %d != %d", label, len(got.RecentWindows), len(want.RecentWindows))
	}
	for i := range got.RecentWindows {
		gr, wr := got.RecentWindows[i], want.RecentWindows[i]
		if gr.Label != wr.Label || gr.StartTS != wr.StartTS || gr.EndTS != wr.EndTS ||
			gr.Tokens != wr.Tokens || gr.Turns != wr.Turns || gr.HasCost != wr.HasCost ||
			!nearEq(gr.Cost, wr.Cost) || gr.TopModel != wr.TopModel {
			t.Fatalf("%s recent[%d] mismatch:\ngot:  %+v\nwant: %+v", label, i, gr, wr)
		}
	}
	if len(got.TopProjects) != len(want.TopProjects) {
		t.Fatalf("%s topProjects len %d != %d", label, len(got.TopProjects), len(want.TopProjects))
	}
	for i := range got.TopProjects {
		gp, wp := got.TopProjects[i], want.TopProjects[i]
		if gp.Repo != wp.Repo || gp.Tokens != wp.Tokens || gp.Turns != wp.Turns ||
			gp.HasCost != wp.HasCost || !nearEq(gp.Cost, wp.Cost) || !nearEq(gp.SharePct, wp.SharePct) {
			t.Fatalf("%s project[%d] mismatch:\ngot:  %+v\nwant: %+v", label, i, gp, wp)
		}
	}
}

func Test10WHW2_BuildAllProviderAnalyticsEquivalenceLargeModels(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local).Unix()
	specs := []ProviderAnalyticsSpec{
		{Provider: "", ResetsAt: now + 3*86400, WindowSec: 7 * 86400},
		{Provider: "claude", ResetsAt: now + 2*86400, WindowSec: 5 * 3600},
		{Provider: "codex", ResetsAt: now + 1*86400, WindowSec: 7 * 86400},
		{Provider: "openrouter", ResetsAt: now + 4*86400, WindowSec: 7 * 86400},
		{Provider: "pi", ResetsAt: now + 4*86400, WindowSec: 7 * 86400},
	}

	for _, numModels := range []int{5, 16, 17, 120, 250} {
		t.Run(fmt.Sprintf("models_%d", numModels), func(t *testing.T) {
			buckets := makeLargeModelBuckets(6000, numModels, now, true)
			// Add edge-case buckets: unknown model, empty model, NaN/Inf cost, ties.
			nanCost := math.NaN()
			infCost := math.Inf(1)
			tieCost := 1.0
			buckets["edge_unknown"] = &UsageBucket{
				TS: now - 600, Kind: "claude", Model: "unknown", Repo: "r1",
				Usage: TokenUsage{Input: 999_999, Turns: 1, Cost: &tieCost},
			}
			buckets["edge_empty"] = &UsageBucket{
				TS: now - 600, Kind: "claude", Model: "", Repo: " ",
				Usage: TokenUsage{Input: 500, Turns: 1, Cost: &nanCost},
			}
			buckets["edge_inf"] = &UsageBucket{
				TS: now - 600, Kind: "codex", Model: "model-tie-a", Repo: "r2",
				Usage: TokenUsage{Input: 500, Turns: 1, Cost: &infCost},
			}
			buckets["edge_tie_b"] = &UsageBucket{
				TS: now - 1200, Kind: "codex", Model: "model-tie-b", Repo: "r2",
				Usage: TokenUsage{Input: 500, Turns: 1, Cost: &tieCost},
			}

			gotAll := BuildAllProviderAnalytics(buckets, specs, now)
			for _, sp := range specs {
				key := sp.Provider
				if key == "" {
					key = "all"
				}
				want := BuildProviderAnalytics(buckets, sp.Provider, sp.ResetsAt, sp.WindowSec, now)
				got, ok := gotAll[key]
				if !ok {
					t.Fatalf("missing key %q", key)
				}
				assertAnalyticsSummaryNearEq(t, fmt.Sprintf("%s(models=%d)", key, numModels), got, want)
			}
		})
	}
}

func Test10WHW2_StorageCacheSizeAndMultiSigNoDuplication(t *testing.T) {
	home, wantFiles, wantBytes, _ := makeLargeStorageTree(t, 100, 3)
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setConst(t, &storageNowFn, func() time.Time { return curNow })
	setConst(t, &storageCacheTTL, 60*time.Second)

	rep1 := ScanAgentStorage(home, 200000)
	if rep1.TotalFiles != wantFiles || rep1.TotalBytes != wantBytes {
		t.Fatalf("sig1 = (%d, %d), want (%d, %d)", rep1.TotalFiles, rep1.TotalBytes, wantFiles, wantBytes)
	}
	rep2 := ScanAgentStorage(home, 100000)
	if rep2.TotalFiles != wantFiles || rep2.TotalBytes != wantBytes {
		t.Fatalf("sig2 = (%d, %d), want (%d, %d)", rep2.TotalFiles, rep2.TotalBytes, wantFiles, wantBytes)
	}

	reportInfo, err := os.Stat(filepath.Join(stateDir, "storage-cache.json"))
	if err != nil {
		t.Fatalf("stat storage-cache.json: %v", err)
	}
	dirsInfo, err := os.Stat(filepath.Join(stateDir, "storage-dirs.bin.zst"))
	if err != nil {
		t.Fatalf("stat storage-dirs.bin.zst: %v", err)
	}
	// Report JSON must remain tiny (no duplicated dir maps across signatures).
	if reportInfo.Size() > 16*1024 {
		t.Fatalf("storage-cache.json unexpectedly large: %d bytes (want <= 16KB)", reportInfo.Size())
	}
	// Compact binary+zstd dir cache for ~840 dirs must stay very compact.
	if dirsInfo.Size() > 32*1024 {
		t.Fatalf("storage-dirs.bin.zst unexpectedly large: %d bytes (want <= 32KB)", dirsInfo.Size())
	}

	// Simulate fresh CLI process: clear in-memory mirrors and reload both sigs.
	resetStorageCacheMemForTest()
	for _, capLimit := range []int{200000, 100000} {
		got := ScanAgentStorage(home, capLimit)
		if got.TotalFiles != wantFiles || got.TotalBytes != wantBytes {
			t.Fatalf("fresh-process sig(%d) = (%d, %d), want (%d, %d)", capLimit, got.TotalFiles, got.TotalBytes, wantFiles, wantBytes)
		}
	}
}

func Test10WHW2_StorageSingleDirChangeSkipsUnchangedAgentsAndUpdatesBytes(t *testing.T) {
	home, wantFiles, wantBytes, claudeMutDir := makeLargeStorageTree(t, 25, 4)
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setConst(t, &storageNowFn, func() time.Time { return curNow })
	setConst(t, &storageCacheTTL, 60*time.Second)

	rep1 := ScanAgentStorage(home, 100000)
	if rep1.TotalFiles != wantFiles || rep1.TotalBytes != wantBytes {
		t.Fatalf("cold = (%d, %d), want (%d, %d)", rep1.TotalFiles, rep1.TotalBytes, wantFiles, wantBytes)
	}
	findAgent := func(r AgentStorageReport, name string) AgentStorageEntry {
		for _, e := range r.Entries {
			if e.Agent == name {
				return e
			}
		}
		t.Fatalf("agent %q not found in report", name)
		return AgentStorageEntry{}
	}
	claudeBefore := findAgent(rep1, "claude")
	codexBefore := findAgent(rep1, "codex")

	// Append +777 bytes in-place to a codex file while preserving codex dir mtime.
	// If codex is genuinely skipped on a claude-only invalidation, codex must
	// still report codexBefore.Bytes (not codexBefore.Bytes + 777).
	codexDir := filepath.Join(home, ".codex", "sessions", "grp-00", "sess-0000")
	codexDirInfo, err := os.Lstat(codexDir)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := os.OpenFile(filepath.Join(codexDir, "log-00.jsonl"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cf.Write(make([]byte, 777)); err != nil {
		_ = cf.Close()
		t.Fatal(err)
	}
	_ = cf.Close()
	if err := os.Chtimes(codexDir, codexDirInfo.ModTime(), codexDirInfo.ModTime()); err != nil {
		t.Fatal(err)
	}

	// Add 1 new file (+333 bytes) inside 1 claude dir, bumping its dir mtime.
	claudeDirBefore, err := os.Lstat(claudeMutDir)
	if err != nil {
		t.Fatal(err)
	}
	writeSizedFile(t, filepath.Join(claudeMutDir, "new-turn.jsonl"), 333)
	tBump := claudeDirBefore.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(claudeMutDir, tBump, tBump); err != nil {
		t.Fatal(err)
	}

	curNow = curNow.Add(5 * time.Second)
	rep2 := ScanAgentStorage(home, 100000)
	claudeAfter := findAgent(rep2, "claude")
	codexAfter := findAgent(rep2, "codex")
	if claudeAfter.Files != claudeBefore.Files+1 || claudeAfter.Bytes != claudeBefore.Bytes+333 {
		t.Fatalf("claude after single-dir change = (%d, %d), want (%d, %d)",
			claudeAfter.Files, claudeAfter.Bytes, claudeBefore.Files+1, claudeBefore.Bytes+333)
	}
	if codexAfter.Files != codexBefore.Files || codexAfter.Bytes != codexBefore.Bytes {
		t.Fatalf("unchanged codex should have reused cached sum (%d, %d), got (%d, %d)",
			codexBefore.Files, codexBefore.Bytes, codexAfter.Files, codexAfter.Bytes)
	}

	// Rename a directory inside claude and delete another directory between scans.
	parentGrp := filepath.Dir(claudeMutDir)
	parentBefore, err := os.Lstat(parentGrp)
	if err != nil {
		t.Fatal(err)
	}
	delDir := filepath.Join(parentGrp, "sess-0001")
	renSrc := filepath.Join(parentGrp, "sess-0002")
	renDst := filepath.Join(parentGrp, "sess-0002-renamed")
	// Count bytes being removed from delDir (4 files).
	delEntries, err := os.ReadDir(delDir)
	if err != nil {
		t.Fatal(err)
	}
	var delFiles, delBytes int64
	for _, de := range delEntries {
		info, err := de.Info()
		if err != nil {
			t.Fatal(err)
		}
		delFiles++
		delBytes += info.Size()
	}
	if err := os.RemoveAll(delDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(renSrc, renDst); err != nil {
		t.Fatal(err)
	}
	tParent := parentBefore.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(parentGrp, tParent, tParent); err != nil {
		t.Fatal(err)
	}

	curNow = curNow.Add(5 * time.Second)
	rep3 := ScanAgentStorage(home, 100000)
	claudeAfterRm := findAgent(rep3, "claude")
	if claudeAfterRm.Files != claudeAfter.Files-delFiles || claudeAfterRm.Bytes != claudeAfter.Bytes-delBytes {
		t.Fatalf("claude after delete+rename = (%d, %d), want (%d, %d)",
			claudeAfterRm.Files, claudeAfterRm.Bytes, claudeAfter.Files-delFiles, claudeAfter.Bytes-delBytes)
	}
	// Verify deleted directory was pruned from storage-dirs.bin.zst.
	resetStorageCacheMemForTest()
	dc := loadStorageDirs(filepath.Join(stateDir, "storage-dirs.bin.zst"))
	if dc == nil {
		t.Fatal("expected storage-dirs.bin.zst to load")
	}
	if _, stillPresent := dc.Dirs[delDir]; stillPresent {
		t.Fatalf("expected deleted dir %q to be pruned from storage-dirs.bin.zst", delDir)
	}
	if _, renamedPresent := dc.Dirs[renDst]; !renamedPresent {
		t.Fatalf("expected renamed dir %q to be present in storage-dirs.bin.zst", renDst)
	}
}

func Test10WHW2_StoragePast60sRefreshesFileBytesAndReuses24hTopology(t *testing.T) {
	home, wantFiles, wantBytes, claudeMutDir := makeLargeStorageTree(t, 15, 3)
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setConst(t, &storageNowFn, func() time.Time { return curNow })
	setConst(t, &storageCacheTTL, 60*time.Second)
	setConst(t, &storageDirMemoTTL, 24*time.Hour)

	rep1 := ScanAgentStorage(home, 100000)
	if rep1.TotalFiles != wantFiles || rep1.TotalBytes != wantBytes {
		t.Fatalf("cold = (%d, %d), want (%d, %d)", rep1.TotalFiles, rep1.TotalBytes, wantFiles, wantBytes)
	}

	dirsPath := filepath.Join(stateDir, "storage-dirs.bin.zst")
	dc0 := loadStorageDirs(dirsPath)
	if dc0 == nil {
		t.Fatal("expected storage-dirs.bin.zst to load")
	}
	parentGrp := filepath.Dir(claudeMutDir) // DirectFiles == 0 container dir
	if memo, ok := dc0.Dirs[parentGrp]; !ok || memo.DirectFiles != 0 {
		t.Fatalf("expected %q to have DirectFiles==0 memo, got ok=%v memo=%+v", parentGrp, ok, memo)
	}

	// Append +555 bytes in-place without changing dir mtime.
	dirInfo, err := os.Lstat(claudeMutDir)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(claudeMutDir, "log-00.jsonl"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 555)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if err := os.Chtimes(claudeMutDir, dirInfo.ModTime(), dirInfo.ModTime()); err != nil {
		t.Fatal(err)
	}

	// Within 60s report TTL: cached bytes are served (in-place append not yet seen).
	curNow = curNow.Add(10 * time.Second)
	repWithin := ScanAgentStorage(home, 100000)
	if repWithin.TotalFiles != wantFiles || repWithin.TotalBytes != wantBytes {
		t.Fatalf("within-60s = (%d, %d), want (%d, %d)", repWithin.TotalFiles, repWithin.TotalBytes, wantFiles, wantBytes)
	}

	// Advance past 60s report TTL (well inside 24h dir-memo TTL):
	// DirectFiles > 0 dirs refresh file-size totals and pick up +555 in-place bytes,
	// while DirectFiles == 0 container dirs keep their original 24h topology CachedAt.
	curNow = curNow.Add(55 * time.Second)
	rep2 := ScanAgentStorage(home, 100000)
	if rep2.TotalFiles != wantFiles || rep2.TotalBytes != wantBytes+555 {
		t.Fatalf("past-60s = (%d, %d), want (%d, %d)", rep2.TotalFiles, rep2.TotalBytes, wantFiles, wantBytes+555)
	}
	resetStorageCacheMemForTest()
	dcAfter65 := loadStorageDirs(dirsPath)
	if dcAfter65 == nil {
		t.Fatal("expected storage-dirs.bin.zst after 65s refresh")
	}
	if dcAfter65.Dirs[parentGrp].CachedAt != dc0.Dirs[parentGrp].CachedAt {
		t.Fatalf("expected DirectFiles==0 topology memo %q CachedAt (%d) to stay reused across 60s refresh, got %d",
			parentGrp, dc0.Dirs[parentGrp].CachedAt, dcAfter65.Dirs[parentGrp].CachedAt)
	}
	if dcAfter65.Dirs[claudeMutDir].CachedAt != curNow.Unix() {
		t.Fatalf("expected DirectFiles>0 memo %q CachedAt updated to %d, got %d",
			claudeMutDir, curNow.Unix(), dcAfter65.Dirs[claudeMutDir].CachedAt)
	}

	// Rolling partial refresh: mutate claude at +40s (bumping report CachedAt),
	// append in-place to codex, then mutate claude again at +40s (total +80s
	// since codex was last scanned): codex must still refresh once its own 60s
	// file-dir TTL expires, not stay starved across rolling claude updates.
	codexDir := filepath.Join(home, ".codex", "sessions", "grp-00", "sess-0000")
	codexInfo, err := os.Lstat(codexDir)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := os.OpenFile(filepath.Join(codexDir, "log-00.jsonl"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cf.Write(make([]byte, 222)); err != nil {
		_ = cf.Close()
		t.Fatal(err)
	}
	_ = cf.Close()
	_ = os.Chtimes(codexDir, codexInfo.ModTime(), codexInfo.ModTime())

	curNow = curNow.Add(40 * time.Second)
	writeSizedFile(t, filepath.Join(claudeMutDir, "roll-1.jsonl"), 100)
	_ = os.Chtimes(claudeMutDir, curNow, curNow)
	repRoll1 := ScanAgentStorage(home, 100000)
	if repRoll1.TotalBytes != wantBytes+555+100 {
		t.Fatalf("roll1 bytes = %d, want %d (codex still within 60s)", repRoll1.TotalBytes, wantBytes+555+100)
	}

	curNow = curNow.Add(40 * time.Second) // 80s since codex was scanned
	writeSizedFile(t, filepath.Join(claudeMutDir, "roll-2.jsonl"), 100)
	_ = os.Chtimes(claudeMutDir, curNow, curNow)
	repRoll2 := ScanAgentStorage(home, 100000)
	if repRoll2.TotalBytes != wantBytes+555+100+100+222 {
		t.Fatalf("roll2 bytes = %d, want %d (codex 60s file-dir refresh)", repRoll2.TotalBytes, wantBytes+555+100+100+222)
	}

	// Advance past 24h dir-memo TTL: container topology memos also expire and refresh.
	curNow = curNow.Add(24*time.Hour + time.Second)
	rep3 := ScanAgentStorage(home, 100000)
	if rep3.TotalFiles != wantFiles+2 || rep3.TotalBytes != wantBytes+555+100+100+222 {
		t.Fatalf("past-24h = (%d, %d), want (%d, %d)", rep3.TotalFiles, rep3.TotalBytes, wantFiles+2, wantBytes+555+100+100+222)
	}
	resetStorageCacheMemForTest()
	dcAfter24h := loadStorageDirs(dirsPath)
	if dcAfter24h == nil || dcAfter24h.Dirs[parentGrp].CachedAt != curNow.Unix() {
		t.Fatalf("expected 24h expiry to refresh %q CachedAt to %d", parentGrp, curNow.Unix())
	}
}

func Test10WHW2_StorageCacheDisabledWhenTTLZero(t *testing.T) {
	home, wantFiles, wantBytes, claudeMutDir := makeLargeStorageTree(t, 5, 2)
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	setConst(t, &storageCacheTTL, 0)

	rep1 := ScanAgentStorage(home, 100000)
	if rep1.TotalFiles != wantFiles || rep1.TotalBytes != wantBytes {
		t.Fatalf("ttl=0 scan1 = (%d, %d), want (%d, %d)", rep1.TotalFiles, rep1.TotalBytes, wantFiles, wantBytes)
	}
	for _, name := range []string{"storage-cache.json", "storage-dirs.bin.zst"} {
		if _, err := os.Stat(filepath.Join(stateDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s NOT to be created when storageCacheTTL=0 (err=%v)", name, err)
		}
	}

	// In-place append with dir mtime preserved must be seen immediately when TTL=0.
	dirInfo, err := os.Lstat(claudeMutDir)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(claudeMutDir, "log-00.jsonl"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 222)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	_ = os.Chtimes(claudeMutDir, dirInfo.ModTime(), dirInfo.ModTime())

	rep2 := ScanAgentStorage(home, 100000)
	if rep2.TotalFiles != wantFiles || rep2.TotalBytes != wantBytes+222 {
		t.Fatalf("ttl=0 scan2 = (%d, %d), want (%d, %d)", rep2.TotalFiles, rep2.TotalBytes, wantFiles, wantBytes+222)
	}
}

func Test10WHW2_StorageCorruptAndTruncatedCacheFiles(t *testing.T) {
	home, wantFiles, wantBytes, _ := makeLargeStorageTree(t, 10, 3)
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setConst(t, &storageNowFn, func() time.Time { return curNow })
	setConst(t, &storageCacheTTL, 60*time.Second)

	reportPath := filepath.Join(stateDir, "storage-cache.json")
	dirsPath := filepath.Join(stateDir, "storage-dirs.bin.zst")

	// 1. Unit-test decodeStorageDirs against crafted hostile/corrupt payloads.
	enc, err := getStorageZstdEncoder()
	if err != nil {
		t.Fatal(err)
	}
	// Crafted payload with invalid subdir traversal ("../escape").
	var badSubRaw []byte
	badSubRaw = append(badSubRaw, storageDirCacheMagic...)
	badSubRaw = append(badSubRaw, storageDirCacheVersion)
	badSubRaw = binary.AppendUvarint(badSubRaw, 1) // count=1
	badSubRaw = binary.AppendUvarint(badSubRaw, 1) // totalSubdirs=1
	badSubRaw = binary.AppendVarint(badSubRaw, curNow.Unix())
	badSubRaw = binary.AppendUvarint(badSubRaw, 0) // pref=0
	badSubRaw = binary.AppendUvarint(badSubRaw, 4) // suf="/tmp"
	badSubRaw = append(badSubRaw, "/tmp"...)
	badSubRaw = binary.AppendVarint(badSubRaw, 1000) // mtime
	badSubRaw = binary.AppendUvarint(badSubRaw, 1)   // files
	badSubRaw = binary.AppendUvarint(badSubRaw, 10)  // bytes
	badSubRaw = binary.AppendVarint(badSubRaw, 0)    // cachedAt delta
	badSubRaw = binary.AppendUvarint(badSubRaw, 1)   // nSub=1
	badSubRaw = binary.AppendUvarint(badSubRaw, 9)   // "../escape"
	badSubRaw = append(badSubRaw, "../escape"...)

	// Crafted payload with huge fake entry count (must not OOM!).
	var fakeCountRaw []byte
	fakeCountRaw = append(fakeCountRaw, storageDirCacheMagic...)
	fakeCountRaw = append(fakeCountRaw, storageDirCacheVersion)
	fakeCountRaw = binary.AppendUvarint(fakeCountRaw, 999_999)
	fakeCountRaw = binary.AppendUvarint(fakeCountRaw, 0)
	fakeCountRaw = binary.AppendVarint(fakeCountRaw, curNow.Unix())

	// Crafted payload with prefixLen > prevKey len.
	var badPrefRaw []byte
	badPrefRaw = append(badPrefRaw, storageDirCacheMagic...)
	badPrefRaw = append(badPrefRaw, storageDirCacheVersion)
	badPrefRaw = binary.AppendUvarint(badPrefRaw, 1)
	badPrefRaw = binary.AppendUvarint(badPrefRaw, 0)
	badPrefRaw = binary.AppendVarint(badPrefRaw, curNow.Unix())
	badPrefRaw = binary.AppendUvarint(badPrefRaw, 99) // pref=99 > 0
	badPrefRaw = binary.AppendUvarint(badPrefRaw, 1)
	badPrefRaw = append(badPrefRaw, 'a', 0, 0, 0, 0, 0)

	// Crafted payload with totalSubdirs = 1<<63 (uint64 multiplication wrap).
	var wrapSubdirsRaw []byte
	wrapSubdirsRaw = append(wrapSubdirsRaw, storageDirCacheMagic...)
	wrapSubdirsRaw = append(wrapSubdirsRaw, storageDirCacheVersion)
	wrapSubdirsRaw = binary.AppendUvarint(wrapSubdirsRaw, 0)     // count=0
	wrapSubdirsRaw = binary.AppendUvarint(wrapSubdirsRaw, 1<<63) // wraps *2 to 0
	wrapSubdirsRaw = binary.AppendVarint(wrapSubdirsRaw, curNow.Unix())

	// Crafted payload with huge fake entry count (1<<63).
	var wrapCountRaw []byte
	wrapCountRaw = append(wrapCountRaw, storageDirCacheMagic...)
	wrapCountRaw = append(wrapCountRaw, storageDirCacheVersion)
	wrapCountRaw = binary.AppendUvarint(wrapCountRaw, 1<<63)
	wrapCountRaw = binary.AppendUvarint(wrapCountRaw, 0)
	wrapCountRaw = binary.AppendVarint(wrapCountRaw, curNow.Unix())

	// Crafted payload with prefix expansion bomb (10,000 entries sharing 8 KiB
	// prefix -> ~80 MiB keyArena from a ~100 KiB raw payload).
	var prefixBombRaw []byte
	prefixBombRaw = append(prefixBombRaw, storageDirCacheMagic...)
	prefixBombRaw = append(prefixBombRaw, storageDirCacheVersion)
	const bombEntries = 10000
	const bombPrefix = 8192
	prefixBombRaw = binary.AppendUvarint(prefixBombRaw, bombEntries)
	prefixBombRaw = binary.AppendUvarint(prefixBombRaw, 0)
	prefixBombRaw = binary.AppendVarint(prefixBombRaw, curNow.Unix())
	bigPrefix := strings.Repeat("/a", bombPrefix/2)
	prefixBombRaw = binary.AppendUvarint(prefixBombRaw, 0)
	prefixBombRaw = binary.AppendUvarint(prefixBombRaw, uint64(len(bigPrefix)))
	prefixBombRaw = append(prefixBombRaw, bigPrefix...)
	prefixBombRaw = binary.AppendVarint(prefixBombRaw, 1000)
	prefixBombRaw = binary.AppendUvarint(prefixBombRaw, 0)
	prefixBombRaw = binary.AppendUvarint(prefixBombRaw, 0)
	prefixBombRaw = binary.AppendVarint(prefixBombRaw, 0)
	prefixBombRaw = binary.AppendUvarint(prefixBombRaw, 0)
	for i := 1; i < bombEntries; i++ {
		suf := fmt.Sprintf("d%04d", i)
		prefixBombRaw = binary.AppendUvarint(prefixBombRaw, uint64(len(bigPrefix)-len(suf)))
		prefixBombRaw = binary.AppendUvarint(prefixBombRaw, uint64(len(suf)))
		prefixBombRaw = append(prefixBombRaw, suf...)
		prefixBombRaw = binary.AppendVarint(prefixBombRaw, 0)
		prefixBombRaw = binary.AppendUvarint(prefixBombRaw, 0)
		prefixBombRaw = binary.AppendUvarint(prefixBombRaw, 0)
		prefixBombRaw = binary.AppendVarint(prefixBombRaw, 0)
		prefixBombRaw = binary.AppendUvarint(prefixBombRaw, 0)
	}

	validEncoded, err := encodeStorageDirs(map[string]storageDirMemo{
		filepath.Join(home, ".claude"): {MtimeNS: 1, CachedAt: curNow.Unix()},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	truncEncoded := append([]byte(nil), validEncoded[:max(1, len(validEncoded)/2)]...)

	corruptDirPayloads := [][]byte{
		{},
		[]byte("not-zstd-at-all"),
		enc.EncodeAll([]byte("NOPE\x01"), nil),
		enc.EncodeAll([]byte("AMSD\x99"), nil),
		enc.EncodeAll(badSubRaw, nil),
		enc.EncodeAll(fakeCountRaw, nil),
		enc.EncodeAll(badPrefRaw, nil),
		enc.EncodeAll(wrapSubdirsRaw, nil),
		enc.EncodeAll(wrapCountRaw, nil),
		enc.EncodeAll(prefixBombRaw, nil),
		truncEncoded,
	}
	for idx, payload := range corruptDirPayloads {
		if _, err := decodeStorageDirs(payload); err == nil {
			t.Fatalf("corruptDirPayloads[%d] unexpectedly decoded without error", idx)
		}
	}

	// 2. End-to-end resilience: corrupt/legacy both files (including oversized
	// "dc" in report JSON paired with a tiny valid dir cache) and verify
	// ScanAgentStorage silently falls back to cold walk and rebuilds clean cache.
	specs := agentStorageSpecs(home)
	sig := buildStorageSpecsSignature(home, 100000, specs)
	oversizedDC, _ := json.Marshal(&storageCacheFile{
		Version: storageCacheVersion,
		Reports: map[string]storageReportMemo{
			sig: {
				Report:   AgentStorageReport{TotalFiles: 1, TotalBytes: 1},
				CachedAt: curNow.Unix(),
				Agents: map[string]storageAgentReportMemo{
					"claude": {
						Paths:    specs[0].paths,
						DirCount: math.MaxInt32,
						DirHash:  1,
						Complete: true,
					},
				},
			},
		},
	})
	badReports := []string{
		`{`,
		`{"version":2,"dirs":{},"reports":{}}`,
		`{"version":3,"dirs":{},"reports":{}}`,
		`{"version":999,"reports":{}}`,
		string(oversizedDC),
	}
	for i, badRep := range badReports {
		resetStorageCacheMemForTest()
		if err := os.WriteFile(reportPath, []byte(badRep), 0o600); err != nil {
			t.Fatal(err)
		}
		dirPayload := corruptDirPayloads[i%len(corruptDirPayloads)]
		if i == len(badReports)-1 {
			dirPayload = validEncoded // pair oversized dc with valid tiny dir cache
		}
		if err := os.WriteFile(dirsPath, dirPayload, 0o600); err != nil {
			t.Fatal(err)
		}
		got := ScanAgentStorage(home, 100000)
		if got.TotalFiles != wantFiles || got.TotalBytes != wantBytes {
			t.Fatalf("corrupt combo %d = (%d, %d), want (%d, %d)", i, got.TotalFiles, got.TotalBytes, wantFiles, wantBytes)
		}
		// Verify rebuilt files are valid.
		raw, err := os.ReadFile(reportPath)
		if err != nil {
			t.Fatal(err)
		}
		var cf storageCacheFile
		if err := json.Unmarshal(raw, &cf); err != nil || cf.Version != storageCacheVersion {
			t.Fatalf("rebuilt storage-cache.json invalid: err=%v cf=%+v", err, cf)
		}
		resetStorageCacheMemForTest()
		if dc := loadStorageDirs(dirsPath); dc == nil || len(dc.Dirs) == 0 {
			t.Fatalf("rebuilt storage-dirs.bin.zst invalid")
		}
	}
}

func Test10WHW2_StorageMaxWalkFilesBudgetDeterminism(t *testing.T) {
	// 8 agents * 4 dirs * 5 files = 160 files (20 per agent).
	home, wantFiles, wantBytes, claudeMutDir := makeLargeStorageTree(t, 4, 5)
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setConst(t, &storageNowFn, func() time.Time { return curNow })
	setConst(t, &storageCacheTTL, 60*time.Second)

	// 1. Capped scan must truncate fairly across all 8 agents without starving any.
	capped := ScanAgentStorage(home, 40)
	if !capped.Truncated || capped.TotalFiles != 40 {
		t.Fatalf("capped(40) = (trunc=%v files=%d), want (true, 40)", capped.Truncated, capped.TotalFiles)
	}
	if len(capped.Entries) != 8 {
		t.Fatalf("expected all 8 agents represented fairly under cap=40, got %d", len(capped.Entries))
	}

	// 2. Full scan within cap=200 primes report cache.
	full := ScanAgentStorage(home, 200)
	if full.Truncated || full.TotalFiles != wantFiles || full.TotalBytes != wantBytes {
		t.Fatalf("full(200) = (%d, %d, trunc=%v), want (%d, %d, false)",
			full.TotalFiles, full.TotalBytes, full.Truncated, wantFiles, wantBytes)
	}

	// 3. Sudden growth in 1 agent (claude adds 100 files -> total 260 > cap 200):
	// partial-walk budget overrun must fall back to fair full walk across all 8 agents.
	beforeInfo, err := os.Lstat(claudeMutDir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		writeSizedFile(t, filepath.Join(claudeMutDir, fmt.Sprintf("burst-%03d.jsonl", i)), 64)
	}
	tNext := beforeInfo.ModTime().Add(2 * time.Second)
	_ = os.Chtimes(claudeMutDir, tNext, tNext)

	curNow = curNow.Add(5 * time.Second)
	burst := ScanAgentStorage(home, 200)
	if !burst.Truncated || burst.TotalFiles != 200 {
		t.Fatalf("burst(200) = (trunc=%v files=%d), want (true, 200)", burst.Truncated, burst.TotalFiles)
	}
	if len(burst.Entries) != 8 {
		t.Fatalf("expected all 8 agents represented fairly after burst, got %d", len(burst.Entries))
	}
}

func Test10WHW2_StoragePausedMultiRoundFinalizesDirMemoAndReport(t *testing.T) {
	home := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	curNow := time.Unix(1_797_300_000, 0)
	setConst(t, &storageNowFn, func() time.Time { return curNow })
	setConst(t, &storageCacheTTL, 60*time.Second)

	// Two agents with flat files: claude has 80 files, codex has 1 file, cap=100.
	// Round 1 gives 50 to each: claude pauses at 50, codex finishes at 1;
	// Round 2 finishes claude's remaining 30 files (total 81 < 100).
	claudeDir := filepath.Join(home, ".claude", "projects")
	codexDir := filepath.Join(home, ".codex", "sessions")
	var wantBytes int64
	for i := 0; i < 80; i++ {
		writeSizedFile(t, filepath.Join(claudeDir, fmt.Sprintf("f-%02d.jsonl", i)), 100)
		wantBytes += 100
	}
	writeSizedFile(t, filepath.Join(codexDir, "c.jsonl"), 250)
	wantBytes += 250

	rep1 := ScanAgentStorage(home, 100)
	if rep1.Truncated || rep1.TotalFiles != 81 || rep1.TotalBytes != wantBytes {
		t.Fatalf("scan1 = (%d, %d, trunc=%v), want (81, %d, false)", rep1.TotalFiles, rep1.TotalBytes, rep1.Truncated, wantBytes)
	}

	// Verify both the dir memo for claudeDir AND the report snapshot were persisted.
	resetStorageCacheMemForTest()
	dc := loadStorageDirs(filepath.Join(stateDir, "storage-dirs.bin.zst"))
	if dc == nil {
		t.Fatal("expected storage-dirs.bin.zst to exist")
	}
	memo, ok := dc.Dirs[claudeDir]
	if !ok || memo.DirectFiles != 80 || memo.DirectBytes != 8000 {
		t.Fatalf("expected finalized memo for %q (80, 8000), got ok=%v memo=%+v", claudeDir, ok, memo)
	}
	cf := loadStorageCache(filepath.Join(stateDir, "storage-cache.json"))
	if cf == nil || len(cf.Reports) != 1 {
		t.Fatalf("expected cached report in storage-cache.json, got %+v", cf)
	}

	// Append in-place while preserving dir mtimes; within TTL, scan2 must hit cache.
	cInfo, _ := os.Lstat(claudeDir)
	f, err := os.OpenFile(filepath.Join(claudeDir, "f-00.jsonl"), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write(make([]byte, 333))
	_ = f.Close()
	_ = os.Chtimes(claudeDir, cInfo.ModTime(), cInfo.ModTime())

	curNow = curNow.Add(5 * time.Second)
	rep2 := ScanAgentStorage(home, 100)
	if rep2.TotalFiles != 81 || rep2.TotalBytes != wantBytes {
		t.Fatalf("expected warm cache hit (%d, %d), got (%d, %d)", 81, wantBytes, rep2.TotalFiles, rep2.TotalBytes)
	}
}

func Test10WHW2_StorageConcurrentRaceAndCorruptChaos(t *testing.T) {
	home, wantFiles, wantBytes, mutDir := makeLargeStorageTree(t, 20, 4)
	stateDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENT_METER_STATE_DIR", stateDir)

	rep := ScanAgentStorage(home, 100000)
	if rep.TotalFiles != wantFiles || rep.TotalBytes != wantBytes {
		t.Fatalf("cold = (%d, %d), want (%d, %d)", rep.TotalFiles, rep.TotalBytes, wantFiles, wantBytes)
	}

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				if id == 0 && i == 2 {
					_ = os.WriteFile(filepath.Join(mutDir, "race.jsonl"), []byte("12345"), 0o644)
				}
				if id == 1 && i == 2 {
					_ = os.WriteFile(filepath.Join(stateDir, "storage-dirs.bin.zst"), []byte("corrupt"), 0o600)
				}
				r := ScanAgentStorage(home, 100000)
				if r.TotalFiles < wantFiles {
					t.Errorf("concurrent scan TotalFiles=%d < %d", r.TotalFiles, wantFiles)
				}
			}
		}(g)
	}
	wg.Wait()
}
