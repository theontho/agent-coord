package meter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// make10WHHugeBuckets creates n realistic 15-minute buckets spread over
// 180 days (coldCount older than 48h, hotCount within last 24h).
func make10WHHugeBuckets(coldCount, hotCount int, now int64) map[string]*UsageBucket {
	kinds := []string{"claude", "codex", "agy", "gemini", "grok", "copilot", "cursor", "dsh"}
	provs := []string{"anthropic", "openai", "google", "google", "xai", "github-copilot", "anthropic", "openrouter"}
	models := []string{"claude-opus-4-6", "gpt-5.4", "gemini-2.5-pro", "gemini-2.5-flash", "grok-4", "claude-sonnet-4-6", "claude-sonnet-4-5", "deepseek-v3"}
	repos := []string{"agent-coord", "pr-coord", "skill-dump", "web-app", "ml-pipeline", "infra", "cli-tools", "backend"}

	buckets := make(map[string]*UsageBucket, coldCount+hotCount)
	coldBase := ((now - 72*3600) / usageBucketSec) * usageBucketSec
	for i := 0; i < coldCount; i++ {
		daySlot := int64(i % 16000)
		ts := coldBase - daySlot*usageBucketSec
		idx := i % len(kinds)
		model := models[(i/len(kinds))%len(models)]
		repo := repos[(i/(len(kinds)*len(models)))%len(repos)]
		prov := provs[idx]
		// Ensure distinct keys across large counts by cycling repos/models cleanly.
		if i >= 16000*len(kinds) {
			repo = fmt.Sprintf("%s-%d", repo, (i/(16000*len(kinds)))%16)
		}
		cost := float64(1+i%50) * 0.005
		estCost := cost
		k := bucketKeyWithProvider(ts, kinds[idx], prov, model, repo)
		buckets[k] = &UsageBucket{
			TS:       ts,
			Kind:     kinds[idx],
			Provider: prov,
			Model:    model,
			Repo:     repo,
			Usage: TokenUsage{
				Input:      int64(800 + i%4000),
				Output:     int64(150 + i%1200),
				CacheRead:  int64(2500 + i%12000),
				CacheWrite: int64(100 + i%600),
				Reasoning:  int64(20 + i%200),
				Turns:      int64(1 + i%4),
				Cost:       &cost,
				Est: &EstimatedCost{
					Parts: []EstimatePart{{
						Provider:     prov,
						Model:        model,
						Input:        int64(800 + i%4000),
						Output:       int64(150 + i%1200),
						CacheRead:    int64(2500 + i%12000),
						CacheWrite5m: int64(100 + i%600),
					}},
					Fixed: &estCost,
				},
			},
		}
	}
	hotBase := ((now - 1800) / usageBucketSec) * usageBucketSec
	for i := 0; i < hotCount; i++ {
		ts := hotBase - int64(i%80)*usageBucketSec
		idx := i % len(kinds)
		model := models[(i/len(kinds))%len(models)]
		repo := repos[(i/(len(kinds)*len(models)))%len(repos)]
		if i >= 80*len(kinds) {
			repo = fmt.Sprintf("hot-%s-%d", repo, i)
		}
		prov := provs[idx]
		cost := float64(1+i%20) * 0.01
		k := bucketKeyWithProvider(ts, kinds[idx], prov, model, repo)
		buckets[k] = &UsageBucket{
			TS:       ts,
			Kind:     kinds[idx],
			Provider: prov,
			Model:    model,
			Repo:     repo,
			Usage: TokenUsage{
				Input:      int64(1000 + i%3000),
				Output:     int64(200 + i%800),
				CacheRead:  int64(3000 + i%9000),
				CacheWrite: int64(80 + i%400),
				Turns:      int64(1 + i%3),
				Cost:       &cost,
			},
		}
	}
	return buckets
}

// ================================================================
// Bad-Condition, Edge-Case & Backwards-Compatibility Tests
// ================================================================

func Test10WH_TransferDeterminismAndAgedSkip(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	tr := newUsageTracker(UsageOptions{
		StatePath:   filepath.Join(root, "state", "usage.json"),
		HomeDir:     home,
		ClaudeDir:   filepath.Join(home, ".claude"),
		CodexDir:    filepath.Join(home, ".codex"),
		OpenCodeDir: filepath.Join(home, "no-opencode"),
		ConfigDir:   filepath.Join(root, "cfg"),
	})
	tr.mu.Lock()
	tr.ensureLoaded()

	// 1. Agy: two tracked mirror paths for the same convID -> lexicographically smallest must win.
	// Note: in ASCII, '-' (45) < '/' (47), so ".../antigravity-ide/..." < ".../antigravity/...".
	convID := "conv-tie-1"
	pA := filepath.Join(home, ".gemini", "antigravity-ide", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	pB := filepath.Join(home, ".gemini", "antigravity", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	if pA >= pB {
		t.Fatalf("expected %q < %q", pA, pB)
	}
	pCLI := filepath.Join(home, ".gemini", "antigravity-cli", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(pCLI), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pCLI, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tr.state.Files[pB] = &TrackedFile{Kind: "agy", Ctx: ParseCtx{Session: convID, Seq: 99}}
	tr.state.Files[pA] = &TrackedFile{Kind: "agy", Ctx: ParseCtx{Session: convID, Seq: 42}}
	var agyIdx map[string]string
	tr.transferAgyConversationWithIndexLocked(pCLI, &agyIdx, true)
	if got := tr.state.Files[pCLI]; got == nil || got.Ctx.Seq != 42 {
		t.Fatalf("agy tie-break transferred %+v, want Seq=42 from %s", got, pA)
	}
	if tr.state.Files[pA] != nil {
		t.Fatalf("expected %s to be deleted after transfer", pA)
	}

	// 2. Grok: lexicographically smallest tracked path for session ID wins.
	// Note: in ASCII, '-' (45) < '/' (47), so ".../agent-host-daemon/..." < ".../agent-host/...".
	gA := filepath.Join(home, ".grok", "agent-host-daemon", "sessions", "gs-1", "usage.json")
	gB := filepath.Join(home, ".grok", "agent-host", "sessions", "gs-1", "usage.json")
	if gA >= gB {
		t.Fatalf("expected %q < %q", gA, gB)
	}
	gCLI := filepath.Join(home, ".grok", "sessions", "proj", "gs-1", "events.jsonl")
	if err := os.MkdirAll(filepath.Dir(gCLI), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gCLI, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tr.state.Files[gB] = &TrackedFile{Kind: "grok", Ctx: ParseCtx{Session: "gs-1", Seq: 88}}
	tr.state.Files[gA] = &TrackedFile{Kind: "grok", Ctx: ParseCtx{Session: "gs-1", Seq: 17}}
	var grokIdx map[string]string
	tr.transferGrokSessionWithIndexLocked(gCLI, &grokIdx, true)
	if got := tr.state.Files[gCLI]; got == nil || got.Ctx.Seq != 17 {
		t.Fatalf("grok tie-break transferred %+v, want Seq=17 from %s", got, gA)
	}

	// 3. DSH: lexicographically smallest tracked path in same session dir wins.
	dshDir := filepath.Join(home, ".dsh", "sessions", "proj", "s1")
	dA := filepath.Join(dshDir, "session.jsonl")
	dB := filepath.Join(dshDir, "session.v2.jsonl")
	dNew := filepath.Join(dshDir, "session.v4.jsonl.zstd")
	tr.state.Files[dB] = &TrackedFile{Kind: dshKind, Ctx: ParseCtx{Session: "s1", Seq: 77}}
	tr.state.Files[dA] = &TrackedFile{Kind: dshKind, Ctx: ParseCtx{Session: "s1", Seq: 12}}
	var dshIdx map[string]string
	tr.transferDSHGenerationWithIndexLocked(dNew, &dshIdx)
	if got := tr.state.Files[dNew]; got == nil || got.Ctx.Seq != 12 {
		t.Fatalf("dsh tie-break transferred %+v, want Seq=12 from %s", got, dA)
	}

	// 4. Aged (>365d) untracked agy file is skipped during Scan without touching tracked files.
	agedPath := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "aged-only", ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(agedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agedPath, []byte(`{"source":"MODEL","step_index":1,"model":"gemini-2.5-pro","input_tokens":500}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldT := time.Unix(now-400*86400, 0)
	_ = os.Chtimes(agedPath, oldT, oldT)
	tr.mu.Unlock()

	tr.Scan(now)
	tr.mu.Lock()
	if tr.state.Files[agedPath] != nil {
		t.Fatalf("aged untracked agy file should not be tracked")
	}
	tr.mu.Unlock()
}

func Test10WH_ColdArchiveLegacyCompatFutureReadOnlyAndLazy(t *testing.T) {
	now := int64(1797200000)

	t.Run("canonical usage-cold.json.zst downgrade compat, lazy load, and optional bin.zst cache", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		statePath := filepath.Join(stateDir, "usage.json")
		opts := UsageOptions{
			StatePath:   statePath,
			HomeDir:     root,
			ClaudeDir:   filepath.Join(root, ".claude"),
			CodexDir:    filepath.Join(root, ".codex"),
			OpenCodeDir: filepath.Join(root, "no-opencode"),
			ConfigDir:   filepath.Join(root, "cfg"),
		}
		coldTS := ((now - 10*86400) / usageBucketSec) * usageBucketSec
		hotTS := ((now - 1800) / usageBucketSec) * usageBucketSec
		coldCost := 1.25
		hotCost := 0.50
		coldKey := bucketKeyWithProvider(coldTS, "claude", "anthropic", "claude-opus-4-6", "repo-cold")
		hotKey := bucketKeyWithProvider(hotTS, "claude", "anthropic", "claude-opus-4-6", "repo-hot")

		coldBuckets := map[string]*UsageBucket{
			coldKey: {
				TS: coldTS, Kind: "claude", Provider: "anthropic", Model: "claude-opus-4-6", Repo: "repo-cold",
				Usage: TokenUsage{
					Input: 10000, Output: 2000, CacheRead: 5000, CacheWrite: 500, Reasoning: 300, Turns: 4,
					Cost: &coldCost,
					Est: &EstimatedCost{
						Parts: []EstimatePart{{Provider: "anthropic", Model: "claude-opus-4-6", Input: 10000, Output: 2000, CacheRead: 5000, CacheWrite5m: 500, Long: true, Fast: true}},
						Fixed: &hotCost,
					},
				},
			},
		}
		canonBytes, err := encodeUsageColdState(coldBuckets)
		if err != nil {
			t.Fatal(err)
		}
		coldPath := usageColdPathForState(statePath)
		cachePath := usageColdCachePathForState(statePath)
		if err := writeUsageStateAtomic(coldPath, canonBytes); err != nil {
			t.Fatal(err)
		}

		// Write hot usage.json with ColdCutoff persisted (no bin.zst yet, like an older binary).
		pt := loadPriceTableWithCatalog(opts.ConfigDir, opts.CatalogPath)
		hotState := emptyUsageState()
		hotState.Prices = pt.id()
		hotState.ProviderBackfill = usageProviderBackfillVersion
		hotState.ColdCutoff = coldTS + usageBucketSec
		hotState.ColdMinTS = coldTS
		hotState.Buckets[hotKey] = &UsageBucket{
			TS: hotTS, Kind: "claude", Provider: "anthropic", Model: "claude-opus-4-6", Repo: "repo-hot",
			Usage: TokenUsage{Input: 1000, Output: 200, Turns: 1, Cost: &hotCost},
		}
		hotRaw, _ := json.Marshal(hotState)
		if err := writeUsageStateAtomic(statePath, hotRaw); err != nil {
			t.Fatal(err)
		}

		// 1. Fresh tracker querying 24h must NOT load cold archive.
		tr24 := newUsageTracker(opts)
		rep24 := tr24.Query(86400, "agent", "", false, now)
		assertEq(t, rep24.Totals.Turns, int64(1))
		assertEq(t, rep24.Totals.Input, int64(1000))
		tr24.mu.Lock()
		if tr24.coldLoaded {
			t.Fatalf("expected 24h query to keep coldLoaded=false")
		}
		tr24.mu.Unlock()

		// 2. Querying 30d reads canonical usage-cold.json.zst and populates optional usage-cold.bin.zst cache!
		rep30 := tr24.Query(30*86400, "agent", "", false, now)
		assertEq(t, rep30.Totals.Turns, int64(5))
		assertEq(t, rep30.Totals.Input, int64(11000))
		assertEq(t, rep30.Totals.Reasoning, int64(300))
		tr24.mu.Lock()
		if !tr24.coldLoaded {
			t.Fatalf("expected 30d query to load cold archive")
		}
		// 3. Force cold rewrite -> writes canonical usage-cold.json.zst AND optional usage-cold.bin.zst cache.
		tr24.dirty = true
		tr24.coldDirty = true
		tr24.lastScan = now
		tr24.saveLocked()
		tr24.mu.Unlock()

		if _, err := os.Stat(coldPath); err != nil {
			t.Fatalf("expected canonical %s to remain present: %v", coldPath, err)
		}
		if _, err := os.Stat(cachePath); err != nil {
			t.Fatalf("expected optional cache %s to exist: %v", cachePath, err)
		}

		// 4. Verify 100% downgrade compatibility: an older reader reading ONLY usage-cold.json.zst + usage.json
		// sees 100% of the data (buckets, tokens, costs, Est parts)!
		canonCold, _, err := readUsageColdJSONOnly(coldPath)
		if err != nil {
			t.Fatalf("readUsageColdJSONOnly failed: %v", err)
		}
		hotOnly, _, err := readUsageHotState(statePath)
		if err != nil {
			t.Fatalf("readUsageHotState failed: %v", err)
		}
		if canonCold.Buckets[coldKey] == nil || hotOnly.Buckets[hotKey] == nil {
			t.Fatalf("downgrade check missing buckets: cold=%v hot=%v", canonCold.Buckets[coldKey] != nil, hotOnly.Buckets[hotKey] != nil)
		}
		if canonCold.Buckets[coldKey].Usage.Input != 10000 || canonCold.Buckets[coldKey].Usage.Est == nil || len(canonCold.Buckets[coldKey].Usage.Est.Parts) != 1 {
			t.Fatalf("canonical usage-cold.json.zst lost fields: %+v", canonCold.Buckets[coldKey])
		}

		// 5. Reload via optional usage-cold.bin.zst cache and verify exact round-trip fidelity + lazy 24h skip.
		trBin := newUsageTracker(opts)
		repBin24 := trBin.Query(86400, "agent", "", false, now)
		assertEq(t, repBin24.Totals.Turns, int64(1))
		trBin.mu.Lock()
		if trBin.coldLoaded {
			t.Fatalf("expected 24h query to keep coldLoaded=false")
		}
		trBin.mu.Unlock()

		anal := trBin.BuildProviderAnalytics("claude", 0, 7*86400, now)
		assertEq(t, anal.Window30dTokens, int64(10000+2000+5000+500+1000+200))
		trBin.mu.Lock()
		gotCold := trBin.state.Buckets[coldKey]
		trBin.mu.Unlock()
		if gotCold == nil || gotCold.Usage.Est == nil || len(gotCold.Usage.Est.Parts) != 1 ||
			!gotCold.Usage.Est.Parts[0].Long || !gotCold.Usage.Est.Parts[0].Fast ||
			gotCold.Usage.Est.Fixed == nil || *gotCold.Usage.Est.Fixed != hotCost {
			t.Fatalf("binary cold cache round-trip lost Est fields: %+v", gotCold)
		}

		// 6. Deleting optional usage-cold.bin.zst completely still loads 100% identically from usage-cold.json.zst!
		if err := os.Remove(cachePath); err != nil {
			t.Fatal(err)
		}
		trNoCache := newUsageTracker(opts)
		repNoCache := trNoCache.Query(30*86400, "agent", "", false, now)
		assertEq(t, repNoCache.Totals.Turns, int64(5))
		assertEq(t, repNoCache.Totals.Input, int64(11000))
	})

	t.Run("optional bin.zst cache corruption, mismatch, future version, and ghost file all fall back cleanly", func(t *testing.T) {
		root := t.TempDir()
		statePath := filepath.Join(root, "state", "usage.json")
		opts := UsageOptions{StatePath: statePath, HomeDir: root, OpenCodeDir: filepath.Join(root, "no-opencode"), ConfigDir: filepath.Join(root, "cfg")}
		coldTS := ((now - 10*86400) / usageBucketSec) * usageBucketSec
		coldKey := bucketKeyWithProvider(coldTS, "claude", "anthropic", "claude-opus-4-6", "repo-cold")
		canonBytes, err := encodeUsageColdState(map[string]*UsageBucket{
			coldKey: {TS: coldTS, Kind: "claude", Provider: "anthropic", Model: "claude-opus-4-6", Repo: "repo-cold", Usage: TokenUsage{Input: 4321, Output: 100, Turns: 2}},
		})
		if err != nil {
			t.Fatal(err)
		}
		coldPath := usageColdPathForState(statePath)
		cachePath := usageColdCachePathForState(statePath)
		if err := writeUsageStateAtomic(coldPath, canonBytes); err != nil {
			t.Fatal(err)
		}
		pt := loadPriceTableWithCatalog(opts.ConfigDir, opts.CatalogPath)
		hotState := emptyUsageState()
		hotState.Prices = pt.id()
		hotState.ProviderBackfill = usageProviderBackfillVersion
		hotState.ColdCutoff = coldTS + usageBucketSec
		hotState.ColdMinTS = coldTS
		hotRaw, _ := json.Marshal(hotState)
		if err := writeUsageStateAtomic(statePath, hotRaw); err != nil {
			t.Fatal(err)
		}

		// Case A: corrupt cache bytes -> silently ignored & rebuilt from canonical usage-cold.json.zst (not readOnly!).
		if err := writeUsageStateAtomic(cachePath, []byte("corrupt-cache-garbage")); err != nil {
			t.Fatal(err)
		}
		trA := newUsageTracker(opts)
		repA := trA.Query(30*86400, "agent", "", false, now)
		assertEq(t, repA.Totals.Input, int64(4321))
		trA.mu.Lock()
		if trA.readOnly {
			t.Fatalf("corrupt optional cache must not set readOnly=true")
		}
		trA.mu.Unlock()

		// Case B: future binVersion=99 in optional cache -> silently ignored & rebuilt (not readOnly!).
		futureCache := make([]byte, usageColdCacheHeaderSize+16)
		copy(futureCache[0:4], usageColdCacheMagic)
		futureCache[4] = 99
		futureCache[6] = byte(usageStateVersion)
		if err := writeUsageStateAtomic(cachePath, futureCache); err != nil {
			t.Fatal(err)
		}
		trB := newUsageTracker(opts)
		repB := trB.Query(30*86400, "agent", "", false, now)
		assertEq(t, repB.Totals.Input, int64(4321))
		trB.mu.Lock()
		if trB.readOnly {
			t.Fatalf("unknown optional cache binVersion must not set readOnly=true")
		}
		trB.mu.Unlock()

		// Case C: cache stamped with stale mtime (canonical usage-cold.json.zst modified externally) -> rebuilt!
		newCanonBytes, err := encodeUsageColdState(map[string]*UsageBucket{
			coldKey: {TS: coldTS, Kind: "claude", Provider: "anthropic", Model: "claude-opus-4-6", Repo: "repo-cold", Usage: TokenUsage{Input: 9876, Output: 200, Turns: 3}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := writeUsageStateAtomic(coldPath, newCanonBytes); err != nil {
			t.Fatal(err)
		}
		futureT := time.Now().Add(5 * time.Second)
		_ = os.Chtimes(coldPath, futureT, futureT)
		trC := newUsageTracker(opts)
		repC := trC.Query(30*86400, "agent", "", false, now)
		assertEq(t, repC.Totals.Input, int64(9876))

		// Case D: ghost cache (canonical usage-cold.json.zst deleted, cache left behind) -> ignored (0 ghost buckets).
		if err := os.Remove(coldPath); err != nil {
			t.Fatal(err)
		}
		trD := newUsageTracker(opts)
		repD := trD.Query(30*86400, "agent", "", false, now)
		assertEq(t, repD.Totals.Input, int64(0))
	})

	t.Run("future canonical usage-cold.json.zst version stays strictly read-only", func(t *testing.T) {
		captureWarnings(t)
		root := t.TempDir()
		statePath := filepath.Join(root, "state", "usage.json")
		opts := UsageOptions{StatePath: statePath, HomeDir: root, OpenCodeDir: filepath.Join(root, "no-opencode"), ConfigDir: filepath.Join(root, "cfg")}
		hotRaw, _ := json.Marshal(emptyUsageState())
		if err := writeUsageStateAtomic(statePath, hotRaw); err != nil {
			t.Fatal(err)
		}
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		futureCanon := enc.EncodeAll([]byte(`{"version":99,"buckets":{}}`), nil)
		_ = enc.Close()
		coldPath := usageColdPathForState(statePath)
		if err := writeUsageStateAtomic(coldPath, futureCanon); err != nil {
			t.Fatal(err)
		}

		tr := newUsageTracker(opts)
		tr.mu.Lock()
		tr.ensureLoaded()
		if !tr.readOnly {
			t.Fatalf("expected future canonical usage-cold.json.zst version=99 to force readOnly=true")
		}
		tr.dirty = true
		tr.saveLocked()
		tr.mu.Unlock()

		got, _ := os.ReadFile(coldPath)
		if !bytes.Equal(got, futureCanon) {
			t.Fatalf("future canonical cold archive was overwritten!")
		}
	})

	t.Run("corrupt canonical usage-cold.json.zst is moved aside and removes stale cache", func(t *testing.T) {
		captureWarnings(t)
		root := t.TempDir()
		statePath := filepath.Join(root, "state", "usage.json")
		opts := UsageOptions{StatePath: statePath, HomeDir: root, OpenCodeDir: filepath.Join(root, "no-opencode"), ConfigDir: filepath.Join(root, "cfg")}
		hotRaw, _ := json.Marshal(emptyUsageState())
		if err := writeUsageStateAtomic(statePath, hotRaw); err != nil {
			t.Fatal(err)
		}
		coldPath := usageColdPathForState(statePath)
		cachePath := usageColdCachePathForState(statePath)
		if err := writeUsageStateAtomic(coldPath, []byte("not-valid-zstd")); err != nil {
			t.Fatal(err)
		}
		if err := writeUsageStateAtomic(cachePath, []byte("stale-cache")); err != nil {
			t.Fatal(err)
		}

		tr := newUsageTracker(opts)
		tr.mu.Lock()
		tr.ensureLoaded()
		if tr.readOnly {
			t.Fatalf("expected corrupt cold archive to be moved aside rather than leaving readOnly=true")
		}
		tr.mu.Unlock()

		found, _ := filepath.Glob(coldPath + ".bad-*")
		if len(found) != 1 {
			t.Fatalf("expected corrupt cold archive moved aside to .bad-*, got %v", found)
		}
		if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
			t.Fatalf("expected stale cache %s to be removed when canonical cold archive is corrupt", cachePath)
		}
	})

	t.Run("prunes stale deleted Files beyond retention while keeping live/recent", func(t *testing.T) {
		root := t.TempDir()
		statePath := filepath.Join(root, "state", "usage.json")
		opts := UsageOptions{StatePath: statePath, HomeDir: root, OpenCodeDir: filepath.Join(root, "no-opencode"), ConfigDir: filepath.Join(root, "cfg")}
		tr := newUsageTracker(opts)
		tr.mu.Lock()
		tr.ensureLoaded()
		staleMissing := filepath.Join(root, "gone-old.jsonl")
		recentMissing := filepath.Join(root, "gone-recent.jsonl")
		tr.state.Files[staleMissing] = &TrackedFile{Kind: "claude", MtimeNS: (now - 400*86400) * 1e9, Ctx: ParseCtx{LastTS: now - 400*86400}}
		tr.state.Files[recentMissing] = &TrackedFile{Kind: "claude", MtimeNS: (now - 3600) * 1e9, Ctx: ParseCtx{LastTS: now - 3600}}
		tr.mu.Unlock()

		tr.Scan(now)
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if tr.state.Files[staleMissing] != nil {
			t.Fatalf("expected deleted file beyond retention to be pruned")
		}
		if tr.state.Files[recentMissing] == nil {
			t.Fatalf("expected recent file within retention to be kept")
		}
	})
}

func Test10WH_CursorStateDB_EmptyHeadersAndBoundedRecentIDs(t *testing.T) {
	t.Parallel()
	if findSQLite3() == "" {
		t.Skip("sqlite3 CLI not available")
	}
	now := int64(1797200000)
	cutoff := now - 365*86400

	t.Run("empty composerHeaders falls back cleanly to full cursorDiskKV scan", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		dbPath := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
		tsISO := time.Unix(now-3600, 0).UTC().Format(time.RFC3339)
		mustCreateSQLiteDB(t, dbPath,
			`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
			`CREATE TABLE composerHeaders (composerId TEXT PRIMARY KEY, workspaceId TEXT, createdAt INTEGER, lastUpdatedAt INTEGER);`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:orphan-1:a1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsISO+`","tokenCount":{"inputTokens":800,"outputTokens":200}}');`,
		)
		tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(root, "state", "usage.json"), HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanCursorStateDBLocked(dbPath, cutoff, nil)
		// Force a second incremental scan with st.CursorMS > 0 and an added bubble!
		st := tr.state.OpenCode["cursor:"+dbPath]
		st.DBMtime = 0
		tr.mu.Unlock()

		mustCreateSQLiteDB(t, dbPath,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:orphan-1:a2', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsISO+`","tokenCount":{"inputTokens":400,"outputTokens":100}}');`,
		)
		tr.mu.Lock()
		tr.scanCursorStateDBLocked(dbPath, cutoff, nil)
		tr.mu.Unlock()

		rep := tr.Query(7*86400, "agent", "cursor", false, now)
		assertEq(t, rep.Totals.Input, int64(1200))
		assertEq(t, rep.Totals.Output, int64(300))
		assertEq(t, rep.Totals.Turns, int64(2))
	})

	t.Run("populated composerHeaders bounds RecentIDs and preserves inactive usageData watermarks", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		dbPath := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
		oldTS := now - 30*86400
		oldMS := oldTS * 1000
		oldISO := time.Unix(oldTS, 0).UTC().Format(time.RFC3339)
		hotTS := now - 300
		hotMS := hotTS * 1000
		hotISO := time.Unix(hotTS, 0).UTC().Format(time.RFC3339)

		mustCreateSQLiteDB(t, dbPath,
			`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
			`CREATE TABLE composerHeaders (composerId TEXT PRIMARY KEY, workspaceId TEXT, createdAt INTEGER, lastUpdatedAt INTEGER);`,
			`INSERT INTO composerHeaders VALUES ('old-bubble-comp', '', `+itoa64(oldMS)+`, `+itoa64(oldMS)+`);`,
			`INSERT INTO composerHeaders VALUES ('old-ud-comp', '', `+itoa64(oldMS)+`, `+itoa64(oldMS)+`);`,
			`INSERT INTO composerHeaders VALUES ('hot-comp', '', `+itoa64(hotMS)+`, `+itoa64(hotMS)+`);`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:old-bubble-comp:b1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+oldISO+`","tokenCount":{"inputTokens":500,"outputTokens":100}}');`,
			`INSERT INTO cursorDiskKV VALUES ('composerData:old-ud-comp', '{"composerId":"old-ud-comp","createdAt":`+itoa64(oldMS)+`,"lastUpdatedAt":`+itoa64(oldMS)+`,"usageData":{"gpt-5":{"costInCents":20,"amount":2}}}');`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:hot-comp:b1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+hotISO+`","tokenCount":{"inputTokens":300,"outputTokens":50}}');`,
		)

		tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(root, "state", "usage.json"), HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanCursorStateDBLocked(dbPath, cutoff, nil)
		st := tr.state.OpenCode["cursor:"+dbPath]
		// Old 30d bubble key should be pruned out of RecentIDs while hot bubble and old usageData watermark remain!
		if _, exists := st.RecentIDs["b:old-bubble-comp:b1"]; exists {
			t.Fatalf("expected 30d-old bubble ID to be pruned from RecentIDs")
		}
		if _, exists := st.RecentIDs["b:hot-comp:b1"]; !exists {
			t.Fatalf("expected recent bubble ID to stay in RecentIDs")
		}
		if st.RecentIDs["u:old-ud-comp|gpt-5|turns"] != 2 {
			t.Fatalf("expected old usageData watermark to persist, got %d", st.RecentIDs["u:old-ud-comp|gpt-5|turns"])
		}
		st.DBMtime = 0
		tr.mu.Unlock()

		// Incremental scan with a new hot bubble must keep old-ud-comp watermark intact!
		mustCreateSQLiteDB(t, dbPath,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:hot-comp:b2', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+hotISO+`","tokenCount":{"inputTokens":200,"outputTokens":40}}');`,
		)
		tr.mu.Lock()
		tr.scanCursorStateDBLocked(dbPath, cutoff, nil)
		if st.RecentIDs["u:old-ud-comp|gpt-5|turns"] != 2 {
			t.Fatalf("incremental scan dropped inactive composer's usageData watermark!")
		}
		st.DBMtime = 0
		tr.mu.Unlock()

		// Reopening old-bubble-comp 30 days later with a new bubble must NOT recount b1!
		mustCreateSQLiteDB(t, dbPath,
			fmt.Sprintf(`UPDATE composerHeaders SET lastUpdatedAt = %d WHERE composerId = 'old-bubble-comp';`, hotMS),
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:old-bubble-comp:b2', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+hotISO+`","tokenCount":{"inputTokens":150,"outputTokens":30}}');`,
		)
		tr.mu.Lock()
		tr.scanCursorStateDBLocked(dbPath, cutoff, nil)
		tr.mu.Unlock()

		rep := tr.Query(60*86400, "agent", "cursor", false, now)
		assertEq(t, rep.Totals.Input, int64(1150)) // 500 (old b1) + 300 + 200 + 150 (new b2)
		assertEq(t, rep.Totals.Output, int64(220)) // 100 + 50 + 40 + 30
		assertEq(t, rep.Totals.Turns, int64(6))    // 1 + 2 + 1 + 1 + 1
	})

	t.Run("missing composerHeaders table falls back to full scan across incremental updates", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		dbPath := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
		tsISO := time.Unix(now-1800, 0).UTC().Format(time.RFC3339)
		mustCreateSQLiteDB(t, dbPath,
			`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:nohdr-1:b1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsISO+`","tokenCount":{"inputTokens":600,"outputTokens":150}}');`,
		)
		tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(root, "state", "usage.json"), HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanCursorStateDBLocked(dbPath, cutoff, nil)
		tr.state.OpenCode["cursor:"+dbPath].DBMtime = 0
		tr.mu.Unlock()

		mustCreateSQLiteDB(t, dbPath,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:nohdr-1:b2', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsISO+`","tokenCount":{"inputTokens":300,"outputTokens":50}}');`,
		)
		tr.mu.Lock()
		tr.scanCursorStateDBLocked(dbPath, cutoff, nil)
		tr.mu.Unlock()

		rep := tr.Query(7*86400, "agent", "cursor", false, now)
		assertEq(t, rep.Totals.Input, int64(900))
		assertEq(t, rep.Totals.Output, int64(200))
		assertEq(t, rep.Totals.Turns, int64(2))
	})

	t.Run("late-flushed bubbles with stale or zero lastUpdatedAt are captured on incremental scan", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		dbPath := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
		hotTS := now - 120
		hotMS := hotTS * 1000
		hotISO := time.Unix(hotTS, 0).UTC().Format(time.RFC3339)
		stale12hMS := (now - 12*3600) * 1000 // within 24h lookback window despite stale lastUpdatedAt
		stale12hISO := time.Unix(now-12*3600, 0).UTC().Format(time.RFC3339)

		mustCreateSQLiteDB(t, dbPath,
			`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
			`CREATE TABLE composerHeaders (composerId TEXT PRIMARY KEY, workspaceId TEXT, createdAt INTEGER, lastUpdatedAt INTEGER);`,
			`INSERT INTO composerHeaders VALUES ('hot-comp', '', `+itoa64(hotMS)+`, `+itoa64(hotMS)+`);`,
			`INSERT INTO composerHeaders VALUES ('stale-hdr-comp', '', `+itoa64(stale12hMS)+`, `+itoa64(stale12hMS)+`);`,
			`INSERT INTO composerHeaders VALUES ('zero-upd-comp', '', `+itoa64(hotMS)+`, 0);`,
			`INSERT INTO composerHeaders VALUES ('zero-both-comp', '', 0, 0);`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:hot-comp:b1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+hotISO+`","tokenCount":{"inputTokens":100,"outputTokens":20}}');`,
		)

		tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(root, "state", "usage.json"), HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanCursorStateDBLocked(dbPath, cutoff, nil)
		tr.state.OpenCode["cursor:"+dbPath].DBMtime = 0
		tr.mu.Unlock()

		// Now flush late bubbles WITHOUT updating lastUpdatedAt on stale-hdr-comp, zero-upd-comp, or zero-both-comp!
		mustCreateSQLiteDB(t, dbPath,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:stale-hdr-comp:late1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+stale12hISO+`","tokenCount":{"inputTokens":200,"outputTokens":30}}');`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:zero-upd-comp:late2', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+hotISO+`","tokenCount":{"inputTokens":300,"outputTokens":40}}');`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:zero-both-comp:late3', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+hotISO+`","tokenCount":{"inputTokens":400,"outputTokens":50}}');`,
		)

		tr.mu.Lock()
		tr.scanCursorStateDBLocked(dbPath, cutoff, nil)
		tr.mu.Unlock()

		rep := tr.Query(7*86400, "agent", "cursor", false, now)
		assertEq(t, rep.Totals.Input, int64(1000)) // 100 + 200 + 300 + 400
		assertEq(t, rep.Totals.Output, int64(140)) // 20 + 30 + 40 + 50
		assertEq(t, rep.Totals.Turns, int64(4))
	})
}

func Test10WH_RollupIncrementalMatchesFullAndDailyQuery(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 15, 30, 0, 0, time.Local).Unix()
	root := t.TempDir()
	opts := UsageOptions{
		StatePath:   filepath.Join(root, "state", "usage.json"),
		HomeDir:     root,
		OpenCodeDir: filepath.Join(root, "no-opencode"),
		ConfigDir:   filepath.Join(root, "cfg"),
	}
	// Include buckets straddling the local midnight boundary around coldCutoff (~48h ago),
	// plus older cold buckets, plus hot buckets, plus an unpriced bucket!
	buckets := make10WHHugeBuckets(500, 120, now)
	boundaryTS := ((now - usageColdAgeSec - usageBucketSec) / usageBucketSec) * usageBucketSec
	buckets[bucketKeyWithProvider(boundaryTS, "claude", "anthropic", "unpriced-model-xyz", "boundary-repo")] = &UsageBucket{
		TS: boundaryTS, Kind: "claude", Provider: "anthropic", Model: "unpriced-model-xyz", Repo: "boundary-repo",
		Usage: TokenUsage{Input: 777, Output: 111, Turns: 1},
	}
	buckets[bucketKeyWithProvider(boundaryTS+2*usageBucketSec, "claude", "anthropic", "unpriced-model-xyz", "boundary-repo")] = &UsageBucket{
		TS: boundaryTS + 2*usageBucketSec, Kind: "claude", Provider: "anthropic", Model: "unpriced-model-xyz", Repo: "boundary-repo",
		Usage: TokenUsage{Input: 333, Output: 222, Turns: 1},
	}

	tr := newUsageTracker(opts)
	tr.mu.Lock()
	tr.ensureLoaded()
	tr.state.Buckets = buckets
	tr.state.ProviderBackfill = usageProviderBackfillVersion
	tr.dirty = true
	tr.coldDirty = true
	tr.lastScan = now
	tr.saveLocked()
	tr.mu.Unlock()

	// Warm incremental rollup, add one more hot bucket, and compare against full BuildUsageRollup.
	_ = tr.Rollup("host-a", now)
	tr.mu.Lock()
	tr.addBucketWithProviderLocked(now-120, "claude", "anthropic", "claude-opus-4-6", "agent-coord", TokenUsage{Input: 555, Output: 99, Turns: 1})
	fullCopy := make(map[string]*UsageBucket, len(tr.state.Buckets))
	for k, v := range tr.state.Buckets {
		fullCopy[k] = v
	}
	tr.mu.Unlock()

	got := tr.Rollup("host-a", now)
	want := BuildUsageRollup(fullCopy, "host-a", now)
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("incremental rollup diverged from full BuildUsageRollup:\ngot len daily=%d 24h=%d\nwant len daily=%d 24h=%d",
			len(got.Daily), len(got.Last24h), len(want.Daily), len(want.Last24h))
	}

	// Verify fresh tracker using sidecar cold rollup also produces identical output without loading cold!
	trFresh := newUsageTracker(opts)
	trFresh.mu.Lock()
	trFresh.ensureHotLoaded()
	trFresh.addBucketWithProviderLocked(now-120, "claude", "anthropic", "claude-opus-4-6", "agent-coord", TokenUsage{Input: 555, Output: 99, Turns: 1})
	trFresh.mu.Unlock()
	gotSidecar := trFresh.Rollup("host-a", now)
	trFresh.mu.Lock()
	if trFresh.coldLoaded {
		t.Fatalf("expected sidecar cold rollup to avoid loading cold archive")
	}
	trFresh.mu.Unlock()
	sidecarJSON, _ := json.Marshal(gotSidecar)
	if !bytes.Equal(sidecarJSON, wantJSON) {
		t.Fatalf("sidecar incremental rollup diverged from full BuildUsageRollup")
	}

	// Verify sidecar strict validation: corrupt JSON, mismatched ColdSize, mismatched TZLocation,
	// and backward clock skew (WindowStart > curWinStart) all fall back silently to canonical cold archive!
	sidecarPath := usageColdRollupPathForState(opts.StatePath)
	rawSC, err := os.ReadFile(sidecarPath)
	if err != nil {
		t.Fatalf("expected sidecar %s to exist: %v", sidecarPath, err)
	}
	var origSC coldRollupSidecar
	if err := json.Unmarshal(rawSC, &origSC); err != nil {
		t.Fatal(err)
	}
	poisonCases := []struct {
		name  string
		write func()
	}{
		{"corrupt json", func() { _ = os.WriteFile(sidecarPath, []byte("{corrupt"), 0o600) }},
		{"mismatched cold size", func() {
			sc := origSC
			sc.ColdSize++
			sc.Daily = nil // would diverge if mistakenly accepted!
			b, _ := json.Marshal(sc)
			_ = os.WriteFile(sidecarPath, b, 0o600)
		}},
		{"mismatched tz location", func() {
			sc := origSC
			sc.TZLocation = "Pacific/Kiritimati"
			sc.Daily = nil
			b, _ := json.Marshal(sc)
			_ = os.WriteFile(sidecarPath, b, 0o600)
		}},
		{"backward clock window_start", func() {
			sc := origSC
			sc.WindowStart = "2099-01-01"
			sc.Daily = nil
			b, _ := json.Marshal(sc)
			_ = os.WriteFile(sidecarPath, b, 0o600)
		}},
	}
	for _, tc := range poisonCases {
		tc.write()
		trBad := newUsageTracker(opts)
		trBad.mu.Lock()
		trBad.ensureHotLoaded()
		trBad.addBucketWithProviderLocked(now-120, "claude", "anthropic", "claude-opus-4-6", "agent-coord", TokenUsage{Input: 555, Output: 99, Turns: 1})
		trBad.mu.Unlock()
		gotFallback := trBad.Rollup("host-a", now)
		trBad.mu.Lock()
		loaded := trBad.coldLoaded
		trBad.mu.Unlock()
		if !loaded {
			t.Fatalf("%s: expected invalid sidecar to fall back to loading cold archive", tc.name)
		}
		fbJSON, _ := json.Marshal(gotFallback)
		if !bytes.Equal(fbJSON, wantJSON) {
			t.Fatalf("%s: fallback rollup diverged from full BuildUsageRollup", tc.name)
		}
	}

	// Verify Query("day") matches manual per-bucket local calendar day sums.
	dayRep := tr.Query(365*86400, "day", "", false, now)
	fromTS, toTS := usageWindow(365*86400, now)
	manual := map[string]int64{}
	for _, b := range fullCopy {
		if b.TS < fromTS || b.TS >= toTS {
			continue
		}
		d := time.Unix(b.TS, 0).Local().Format("2006-01-02")
		manual[d] += b.Usage.Total()
	}
	assertEq(t, len(dayRep.Rows), len(manual))
	for _, row := range dayRep.Rows {
		assertEq(t, row.Total, manual[row.Key])
	}
}

func Test10WH_QuotaHistory_BadConditions(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)

	t.Run("out-of-order timestamps, corrupt lines, and escaped provider/window in >64KiB file", func(t *testing.T) {
		stateDir := t.TempDir()
		path := quotaHistoryPath(stateDir)
		var buf bytes.Buffer
		// Put a RECENT point right at the very beginning (out-of-order!).
		earlyRecent, _ := json.Marshal(QuotaHistoryPoint{
			TS: now - 300, Provider: "claude", Window: "5h", RemainingPct: 77, UsedPct: 23, Status: "ok",
		})
		buf.Write(earlyRecent)
		buf.WriteByte('\n')
		buf.WriteString("{corrupt truncated json line\n")
		// Write >100 KiB of older lines.
		for i := 0; i < 600; i++ {
			ts := now - 30*86400 + int64(i*600)
			enc, _ := json.Marshal(QuotaHistoryPoint{
				TS: ts, Host: "host-1", Provider: "codex", Window: "weekly", RemainingPct: 80, UsedPct: 20, Status: "ok",
			})
			buf.Write(enc)
			buf.WriteByte('\n')
		}
		// Add a recent line with JSON-escaped provider name (\u0061 = 'a').
		buf.WriteString(fmt.Sprintf(`{"ts":%d,"provider":"cl\u0061ude","window":"5h","remaining_percent":65,"used_percent":35,"status":"ok"}`+"\n", now-120))
		// Put an OLD timestamp at the very end to break monotonicity at EOF too.
		lateOld, _ := json.Marshal(QuotaHistoryPoint{
			TS: now - 60*86400, Provider: "claude", Window: "5h", RemainingPct: 90, UsedPct: 10, Status: "ok",
		})
		buf.Write(lateOld)
		buf.WriteByte('\n')

		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if buf.Len() <= int(quotaHistorySeekMinBytes) {
			t.Fatalf("expected file > %d bytes, got %d", quotaHistorySeekMinBytes, buf.Len())
		}

		pts, err := LoadQuotaHistory(stateDir, QuotaHistoryQuery{
			Provider: "claude",
			Window:   "5h",
			SinceTS:  now - 3600,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertEq(t, len(pts), 2)
		assertEq(t, pts[0].TS, now-300)
		assertEq(t, pts[1].TS, now-120)
	})

	t.Run("out-of-order recent sample between sparse 1/4 checkpoints is never missed", func(t *testing.T) {
		stateDir := t.TempDir()
		path := quotaHistoryPath(stateDir)
		var buf bytes.Buffer
		for i := 0; i < 600; i++ {
			if i == 75 {
				// ~1/8th into file (strictly between byte 0 and 1/4 checkpoints!)
				midRecent, _ := json.Marshal(QuotaHistoryPoint{
					TS: now - 200, Provider: "claude", Window: "5h", RemainingPct: 61, UsedPct: 39, Status: "ok",
				})
				buf.Write(midRecent)
				buf.WriteByte('\n')
			}
			ts := now - 30*86400 + int64(i*600)
			enc, _ := json.Marshal(QuotaHistoryPoint{
				TS: ts, Host: "host-1", Provider: "codex", Window: "weekly", RemainingPct: 80, UsedPct: 20, Status: "ok",
			})
			buf.Write(enc)
			buf.WriteByte('\n')
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if buf.Len() <= int(quotaHistorySeekMinBytes) {
			t.Fatalf("expected file > %d bytes, got %d", quotaHistorySeekMinBytes, buf.Len())
		}
		pts, err := LoadQuotaHistory(stateDir, QuotaHistoryQuery{
			Provider: "claude",
			Window:   "5h",
			SinceTS:  now - 3600,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertEq(t, len(pts), 1)
		assertEq(t, pts[0].TS, now-200)
	})

	t.Run("corrupt tail sidecar and external pure append recover cleanly", func(t *testing.T) {
		stateDir := t.TempDir()
		path := quotaHistoryPath(stateDir)
		sidecarPath := quotaHistoryTailSidecarPath(path)

		n, err := RecordQuotaHistory(stateDir, []AccountQuota{{
			Provider: "claude", Account: "a@b.com", Name: "claude", Status: "ok", Source: "oauth-api", FetchedAt: now - 3600,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 90, Used: 10}},
		}}, "h1", now-3600)
		if err != nil || n != 1 {
			t.Fatalf("initial RecordQuotaHistory n=%d err=%v", n, err)
		}

		// 1. Corrupt sidecar and clear in-memory cache -> must recover by full scan.
		if err := os.WriteFile(sidecarPath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		quotaHistoryMu.Lock()
		delete(quotaHistoryTail, path)
		quotaHistoryMu.Unlock()
		n, err = RecordQuotaHistory(stateDir, []AccountQuota{{
			Provider: "claude", Account: "a@b.com", Name: "claude", Status: "ok", Source: "oauth-api", FetchedAt: now - 3590,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 90, Used: 10}},
		}}, "h1", now-3590)
		if err != nil || n != 0 {
			t.Fatalf("dedup after corrupt sidecar: n=%d err=%v, want 0", n, err)
		}

		// 2. Externally append 1 line to quota-history.jsonl (sidecar lags behind) -> incremental seek must pick it up!
		extLine, _ := json.Marshal(QuotaHistoryPoint{
			TS: now - 100, Host: "h1", Provider: "claude", Account: "a@b.com", Name: "claude", Window: "5h",
			RemainingPct: 50, UsedPct: 50, Source: "oauth-api", Status: "ok",
		})
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(append(extLine, '\n'))
		_ = f.Close()

		quotaHistoryMu.Lock()
		delete(quotaHistoryTail, path)
		quotaHistoryMu.Unlock()
		// Sending the exact same 50% sample at now-90 must be deduplicated because incremental seek saw the appended line!
		n, err = RecordQuotaHistory(stateDir, []AccountQuota{{
			Provider: "claude", Account: "a@b.com", Name: "claude", Status: "ok", Source: "oauth-api", FetchedAt: now - 90,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 50, Used: 50}},
		}}, "h1", now-90)
		if err != nil || n != 0 {
			t.Fatalf("dedup after external append: n=%d err=%v, want 0", n, err)
		}

		// 3. Same-size, same-mtime external rewrite (boundary hash mismatch) must invalidate sidecar!
		origInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		origBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// Change remaining_percent 50 -> 40 and used_percent 50 -> 60 (exact same byte length!).
		rewritten := bytes.Replace(origBytes, []byte(`"remaining_percent":50,"used_percent":50`), []byte(`"remaining_percent":40,"used_percent":60`), 1)
		if len(rewritten) != len(origBytes) || bytes.Equal(rewritten, origBytes) {
			t.Fatalf("expected same-size rewrite")
		}
		if err := os.WriteFile(path, rewritten, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(path, origInfo.ModTime(), origInfo.ModTime())
		quotaHistoryMu.Lock()
		delete(quotaHistoryTail, path)
		quotaHistoryMu.Unlock()
		// Now recording 50% again must NOT be deduplicated because the rewritten file's latest value is 40%!
		n, err = RecordQuotaHistory(stateDir, []AccountQuota{{
			Provider: "claude", Account: "a@b.com", Name: "claude", Status: "ok", Source: "oauth-api", FetchedAt: now - 80,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 50, Used: 50}},
		}}, "h1", now-80)
		if err != nil || n != 1 {
			t.Fatalf("expected same-size/same-mtime rewrite to bust sidecar via boundary hash: n=%d err=%v, want 1", n, err)
		}

		// 4. Truncating quota-history.jsonl to 0 bytes must clear stale sidecar and record cleanly.
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		quotaHistoryMu.Lock()
		delete(quotaHistoryTail, path)
		quotaHistoryMu.Unlock()
		n, err = RecordQuotaHistory(stateDir, []AccountQuota{{
			Provider: "claude", Account: "a@b.com", Name: "claude", Status: "ok", Source: "oauth-api", FetchedAt: now - 70,
			Windows: []QuotaWindow{{Name: "5h", Remaining: 50, Used: 50}},
		}}, "h1", now-70)
		if err != nil || n != 1 {
			t.Fatalf("expected 0-byte truncation to ignore stale sidecar: n=%d err=%v, want 1", n, err)
		}
	})
}

func Test10WH_VSCodeCopilot_IncrementalBadConditions(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)
	cutoff := now - 7*86400
	root := t.TempDir()
	wsDir := filepath.Join(root, "workspaceStorage", "ws1")
	chatDir := filepath.Join(wsDir, "chatSessions")
	if err := os.MkdirAll(chatDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(chatDir, "sess-edge.jsonl")

	tr := newUsageTracker(UsageOptions{
		StatePath:   filepath.Join(root, "state", "usage.json"),
		HomeDir:     root,
		OpenCodeDir: filepath.Join(root, "no-opencode"),
		ConfigDir:   filepath.Join(root, "cfg"),
	})
	wsCache := map[string]string{}

	appendBytes := func(s string) {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()
	}
	scan := func() {
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanVSCodeCopilotFileLocked(p, cutoff, wsCache)
		tr.mu.Unlock()
	}

	tsMS := (now - 600) * 1000
	// Scan 1: kind:0 snapshot + kind:2 uncompleted request + noisy response patch + truncated trailing line (no newline!).
	appendBytes(fmt.Sprintf(`{"kind":0,"v":{"sessionId":"sess-edge","creationDate":%d,"requests":[]}}`+"\n", tsMS))
	appendBytes(fmt.Sprintf(`{"kind":2,"k":["requests"],"v":[{"requestId":"r1","timestamp":%d,"modelId":"copilot/claude-sonnet-4-5"}]}`+"\n", tsMS))
	appendBytes(`{"kind":1,"k":["requests",0,"response"],"v":[{"value":"giant streaming chunk"}]}` + "\n")
	appendBytes(`{"kind":1,"k":["requests",0,"result"],"v":{}`) // truncated mid-write!
	scan()
	assertEq(t, tr.Query(7*86400, "agent", vscodeCopilotKind, false, now).Totals.Turns, int64(0))

	// Scan 2: finish the truncated line (empty result:{}) -> still 0 tokens, stays pending.
	appendBytes("}\n")
	scan()
	assertEq(t, tr.Query(7*86400, "agent", vscodeCopilotKind, false, now).Totals.Turns, int64(0))

	// Scan 3: reordered JSON keys deliver result.metadata -> request r1 counted ONCE!
	appendBytes(`{"v":{"resolvedModel":"claude-sonnet-4-5","promptTokens":1000,"outputTokens":250},"k":["requests",0,"result","metadata"],"kind":1}` + "\n")
	scan()
	rep := tr.Query(7*86400, "agent", vscodeCopilotKind, false, now)
	assertEq(t, rep.Totals.Turns, int64(1))
	assertEq(t, rep.Totals.Input, int64(1000))
	assertEq(t, rep.Totals.Output, int64(250))

	// Scan 4: mid-file kind:0 compaction snapshot containing r1 + new r2 -> r1 NOT double-counted, r2 counted!
	appendBytes(fmt.Sprintf(`{"kind":0,"v":{"sessionId":"sess-edge","creationDate":%d,"requests":[{"requestId":"r1","timestamp":%d,"modelId":"copilot/claude-sonnet-4-5","result":{"metadata":{"resolvedModel":"claude-sonnet-4-5","promptTokens":1000,"outputTokens":250}}},{"requestId":"r2","timestamp":%d,"modelId":"copilot/claude-sonnet-4-5","result":{"metadata":{"resolvedModel":"claude-sonnet-4-5","promptTokens":400,"outputTokens":100}}}]}}`+"\n", tsMS, tsMS, tsMS+5000))
	scan()
	rep2 := tr.Query(7*86400, "agent", vscodeCopilotKind, false, now)
	assertEq(t, rep2.Totals.Turns, int64(2))
	assertEq(t, rep2.Totals.Input, int64(1400))
	assertEq(t, rep2.Totals.Output, int64(350))

	// Scan 5: file truncation / rewrite containing r1 + r2 + r3 (smaller than previous Offset) -> only r3 added!
	shortRewrite := fmt.Sprintf(`{"kind":0,"v":{"sessionId":"sess-edge","creationDate":%d,"requests":[{"requestId":"r1","timestamp":%d,"result":{"metadata":{"resolvedModel":"claude-sonnet-4-5","promptTokens":1000,"outputTokens":250}}},{"requestId":"r3","timestamp":%d,"result":{"metadata":{"resolvedModel":"claude-sonnet-4-5","promptTokens":300,"outputTokens":50}}}]}}`+"\n", tsMS, tsMS, tsMS+9000)
	if err := os.WriteFile(p, []byte(shortRewrite), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(p, future, future)
	scan()
	rep3 := tr.Query(7*86400, "agent", vscodeCopilotKind, false, now)
	assertEq(t, rep3.Totals.Turns, int64(3))
	assertEq(t, rep3.Totals.Input, int64(1700))
	assertEq(t, rep3.Totals.Output, int64(400))

	// Scan 6: rewrite file with a LARGER kind:0 snapshot (size >= tf.Offset!) containing r4 ->
	// prefix hash validation must detect the rewrite, reset to offset 0, and count r4!
	tr.mu.Lock()
	prevOff := tr.state.Files[p].Offset
	tr.mu.Unlock()
	padComment := strings.Repeat("x", int(prevOff)+256)
	largerRewrite := fmt.Sprintf(`{"kind":0,"v":{"sessionId":"sess-edge","customTitle":%q,"creationDate":%d,"requests":[{"requestId":"r1","timestamp":%d,"result":{"metadata":{"resolvedModel":"claude-sonnet-4-5","promptTokens":1000,"outputTokens":250}}},{"requestId":"r4","timestamp":%d,"result":{"metadata":{"resolvedModel":"claude-sonnet-4-5","promptTokens":220,"outputTokens":60}}}]}}`+"\n", padComment, tsMS, tsMS, tsMS+12000)
	if int64(len(largerRewrite)) < prevOff {
		t.Fatalf("expected largerRewrite >= prevOff")
	}
	if err := os.WriteFile(p, []byte(largerRewrite), 0o644); err != nil {
		t.Fatal(err)
	}
	future2 := time.Now().Add(4 * time.Second)
	_ = os.Chtimes(p, future2, future2)
	scan()
	rep4 := tr.Query(7*86400, "agent", vscodeCopilotKind, false, now)
	assertEq(t, rep4.Totals.Turns, int64(4))
	assertEq(t, rep4.Totals.Input, int64(1920))
	assertEq(t, rep4.Totals.Output, int64(460))
}

func Test10WH_DSH_And_CursorAgent_BadConditions(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)

	// DSH: reordered keys ("data" before "type"), decoy "type":"turn/end" inside tool output, corrupt line, stream usage fallback.
	lines := [][]byte{
		[]byte(fmt.Sprintf(`{"cwd":"/src/repo","id":"s-bad","isSeeded":false,"createdAt":%d,"type":"session"}`, (now-600)*1000)),
		[]byte(`{corrupt line`),
		[]byte(fmt.Sprintf(`{"data":{"model":"deepseek/deepseek-v3","provider":"openrouter"},"time":%d,"type":"model/selection"}`, (now-590)*1000)),
		[]byte(fmt.Sprintf(`{"data":{"output":"decoy \"type\":\"turn/end\" and \"usage\":{\"inputTokens\":99999}"},"time":%d,"type":"tool/result"}`, (now-580)*1000)),
		[]byte(fmt.Sprintf(`{"data":{"turn":1,"step":1,"stream":[{"chunk":{"text":"hi","type":"text"},"type":"chunk"},{"chunk":{"type":"usage","usage":{"inputTokens":600,"outputTokens":120,"cacheReadTokens":300}},"type":"chunk"}]},"time":%d,"type":"assistant/attempt"}`, (now-570)*1000)),
		[]byte(fmt.Sprintf(`{"data":{"turn":1,"step":1,"message":{"content":"big","source":{"replayState":{"response":{"responseId":"gen-xyz"}}}},"usage":{"inputTokens":650,"outputTokens":150,"cacheReadTokens":350}},"time":%d,"type":"assistant/message"}`, (now-560)*1000)),
	}
	var ctx ParseCtx
	parsed, _, _, ok := parseDSHFramesIncremental([]dshRawFrame{{startOff: 0, endOff: 1000, lines: lines}}, 0, "/tmp/s/session.jsonl", nil, now-100, now, &ctx)
	if !ok || parsed.emitLimit != 1 {
		t.Fatalf("parseDSHFramesIncremental ok=%v emitLimit=%d", ok, parsed.emitLimit)
	}
	s := parsed.slots[0]
	assertEq(t, s.usage.Input, int64(650))
	assertEq(t, s.usage.Output, int64(150))
	assertEq(t, s.usage.CacheRead, int64(350))
	assertEq(t, s.genID, "gen-xyz")
	assertEq(t, s.provider, "openrouter")

	// DSH: escaped first-field types (assistant\/message and assistant\u002fmessage) must not be dropped by prefixType.
	escLines := [][]byte{
		[]byte(fmt.Sprintf(`{"type":"session","cwd":"/src/repo","id":"s-esc","isSeeded":false,"createdAt":%d}`, (now-600)*1000)),
		[]byte(fmt.Sprintf(`{"type":"model/selection","time":%d,"data":{"provider":"anthropic","model":"claude-sonnet-4-5"}}`, (now-590)*1000)),
		[]byte(fmt.Sprintf(`{"type":"assistant\/message","time":%d,"data":{"turn":1,"step":1,"usage":{"inputTokens":111,"outputTokens":22}}}`, (now-580)*1000)),
		[]byte(fmt.Sprintf(`{"type":"assistant\u002fmessage","time":%d,"data":{"turn":2,"step":1,"usage":{"inputTokens":333,"outputTokens":44}}}`, (now-570)*1000)),
	}
	var escCtx ParseCtx
	escParsed, _, _, escOK := parseDSHFramesIncremental([]dshRawFrame{{startOff: 0, endOff: 1000, lines: escLines}}, 0, "/tmp/s-esc/session.jsonl", nil, now-100, now, &escCtx)
	if !escOK || escParsed.emitLimit != 2 {
		t.Fatalf("escaped DSH types: ok=%v emitLimit=%d, want 2", escOK, escParsed.emitLimit)
	}
	assertEq(t, escParsed.slots[0].usage.Input, int64(111))
	assertEq(t, escParsed.slots[1].usage.Input, int64(333))

	// cursor-agent: corrupt line, top-level snake_case tokens, message.usage priority vs tokenUsage.
	prices := defaultPriceTable()
	var caCtx ParseCtx
	var caOut ParseOut
	parseCursorAgentLine([]byte(`{corrupt`), &caCtx, nil, prices, &caOut)
	parseCursorAgentLine([]byte(`{"role":"assistant","model":"claude-4.5-sonnet","timestamp":1797199000,"input_tokens":400,"output_tokens":80,"cache_read_input_tokens":100}`), &caCtx, nil, prices, &caOut)
	parseCursorAgentLine([]byte(`{"role":"assistant","model":"claude-4.5-sonnet","timestamp":1797199100,"message":{"content":"giant blob","usage":{"input_tokens":10,"output_tokens":5}},"tokenUsage":{"inputTokens":700,"outputTokens":140}}`), &caCtx, nil, prices, &caOut)
	assertEq(t, len(caOut.Events), 2)
	assertEq(t, caOut.Events[0].Usage.Input, int64(400))
	assertEq(t, caOut.Events[0].Usage.CacheRead, int64(100))
	// tokenUsage takes priority over message.usage (matching extractCursorUsageMap).
	assertEq(t, caOut.Events[1].Usage.Input, int64(700))
	assertEq(t, caOut.Events[1].Usage.Output, int64(140))
}

func Test10WH_ColdArchive_HardeningAndRegressionFixes(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)

	t.Run("decodeUsageColdCache rejects inflated string/bucket counts before huge allocations", func(t *testing.T) {
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer enc.Close()
		makeBlob := func(bucketCount uint32, body []byte) []byte {
			out := make([]byte, usageColdCacheHeaderSize)
			copy(out[0:4], usageColdCacheMagic)
			out[4] = byte(usageColdCacheVersion)
			out[6] = byte(usageStateVersion)
			out[8] = byte(bucketCount)
			out[9] = byte(bucketCount >> 8)
			out[10] = byte(bucketCount >> 16)
			out[11] = byte(bucketCount >> 24)
			out[32] = 10 // SrcSize = 10
			out[40] = 20 // SrcMtimeNS = 20
			return enc.EncodeAll(body, out)
		}
		// 1. Corrupt string-table count (1<<24) on a 5-byte body.
		badStrs := makeBlob(0, []byte{0x80, 0x80, 0x80, 0x08})
		if got, ok := decodeUsageColdCache(badStrs, 10, 20); ok || got != nil {
			t.Fatalf("expected inflated numStrs to be rejected")
		}
		// 2. Corrupt bucket count (19_999_999) on a 2-byte body (numStrs=1).
		badBuckets := makeBlob(19_999_999, []byte{0x01})
		if got, ok := decodeUsageColdCache(badBuckets, 10, 20); ok || got != nil {
			t.Fatalf("expected inflated bucketCount to be rejected")
		}
	})

	t.Run("Scan stays read-only on future usage-cold.json.zst even on hot-only path", func(t *testing.T) {
		captureWarnings(t)
		root := t.TempDir()
		statePath := filepath.Join(root, "state", "usage.json")
		opts := UsageOptions{StatePath: statePath, HomeDir: root, OpenCodeDir: filepath.Join(root, "no-opencode"), ConfigDir: filepath.Join(root, "cfg")}
		hotState := emptyUsageState()
		hotState.ColdCutoff = ((now - usageColdAgeSec) / usageBucketSec) * usageBucketSec
		hotRaw, _ := json.Marshal(hotState)
		if err := writeUsageStateAtomic(statePath, hotRaw); err != nil {
			t.Fatal(err)
		}
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		futureCold := enc.EncodeAll([]byte(`{"version":99,"buckets":{}}`), nil)
		_ = enc.Close()
		if err := writeUsageStateAtomic(usageColdPathForState(statePath), futureCold); err != nil {
			t.Fatal(err)
		}
		// Write a fresh Claude log file so Scan would normally advance usage.json!
		claudeFile := filepath.Join(root, ".claude", "projects", "p1", "s1.jsonl")
		if err := os.MkdirAll(filepath.Dir(claudeFile), 0o755); err != nil {
			t.Fatal(err)
		}
		tsStr := time.Unix(now-60, 0).UTC().Format(time.RFC3339)
		if err := os.WriteFile(claudeFile, []byte(`{"type":"assistant","timestamp":"`+tsStr+`","requestId":"req-ro-1","message":{"id":"msg-ro-1","model":"claude-sonnet-4-5","usage":{"input_tokens":100,"output_tokens":50}}}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		tr := newUsageTracker(opts)
		tr.Scan(now)
		tr.mu.Lock()
		ro := tr.readOnly
		tr.mu.Unlock()
		if !ro {
			t.Fatalf("expected Scan to mark tracker readOnly when usage-cold.json.zst has version 99")
		}
		gotHot, _ := os.ReadFile(statePath)
		if !bytes.Equal(gotHot, hotRaw) {
			t.Fatalf("Scan overwrote usage.json despite future usage-cold.json.zst!")
		}
	})

	t.Run("sparse cold archive preserves persisted coldCutoff on lazy load", func(t *testing.T) {
		root := t.TempDir()
		statePath := filepath.Join(root, "state", "usage.json")
		opts := UsageOptions{StatePath: statePath, HomeDir: root, OpenCodeDir: filepath.Join(root, "no-opencode"), ConfigDir: filepath.Join(root, "cfg")}
		sparseColdTS := ((now - 10*86400) / usageBucketSec) * usageBucketSec
		persistedCutoff := ((now - usageColdAgeSec) / usageBucketSec) * usageBucketSec

		tr := newUsageTracker(opts)
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.addBucketWithProviderLocked(sparseColdTS, "claude", "anthropic", "claude-sonnet-4-5", "repo-a", TokenUsage{Input: 1000, Output: 100, Turns: 1})
		tr.coldCutoff = persistedCutoff
		tr.coldDirty = true
		tr.dirty = true
		tr.lastScan = now
		tr.saveLocked()
		tr.mu.Unlock()

		// Warm sidecar for persistedCutoff.
		_ = tr.Rollup("host-a", now)

		// Reload in fresh tracker, call ensureLoaded() (lazy cold load), verify coldCutoff didn't move backward!
		tr2 := newUsageTracker(opts)
		tr2.mu.Lock()
		tr2.ensureLoaded()
		gotCutoff := tr2.coldCutoff
		tr2.mu.Unlock()
		if gotCutoff != persistedCutoff {
			t.Fatalf("ensureColdLoadedLocked moved sparse coldCutoff backward: got %d, want %d", gotCutoff, persistedCutoff)
		}
	})

	t.Run("adding delta to archived bucket loads cold first (both known and unknown cutoff)", func(t *testing.T) {
		root := t.TempDir()
		statePath := filepath.Join(root, "state", "usage.json")
		opts := UsageOptions{StatePath: statePath, HomeDir: root, OpenCodeDir: filepath.Join(root, "no-opencode"), ConfigDir: filepath.Join(root, "cfg")}
		coldTS := ((now - 10*86400) / usageBucketSec) * usageBucketSec

		tr := newUsageTracker(opts)
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.addBucketWithProviderLocked(coldTS, "claude", "anthropic", "claude-sonnet-4-5", "repo-a", TokenUsage{Input: 1000, Output: 100, Turns: 1})
		tr.dirty = true
		tr.coldDirty = true
		tr.lastScan = now
		tr.saveLocked()
		tr.mu.Unlock()

		// Case A: known coldCutoff -> direct addBucketWithProviderLocked on unloaded cold.
		trA := newUsageTracker(opts)
		trA.mu.Lock()
		trA.ensureHotLoaded()
		if trA.coldLoaded {
			t.Fatalf("expected cold to start unloaded")
		}
		trA.addBucketWithProviderLocked(coldTS, "claude", "anthropic", "claude-sonnet-4-5", "repo-a", TokenUsage{Input: 250, Output: 25, Turns: 1})
		trA.mu.Unlock()
		repA := trA.Query(30*86400, "agent", "", false, now)
		assertEq(t, repA.Totals.Input, int64(1250))
		assertEq(t, repA.Totals.Turns, int64(2))

		// Case B: unknown coldCutoff (0) + mergeSurfaceStageLocked on unloaded cold.
		rawHot, _ := os.ReadFile(statePath)
		var stHot UsageState
		if err := json.Unmarshal(rawHot, &stHot); err != nil {
			t.Fatal(err)
		}
		stHot.ColdCutoff = 0
		stHot.ColdMinTS = 0
		patchedHot, _ := json.Marshal(stHot)
		if err := writeUsageStateAtomic(statePath, patchedHot); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(usageColdCachePathForState(statePath))

		trB := newUsageTracker(opts)
		trB.mu.Lock()
		trB.ensureHotLoaded()
		if trB.coldLoaded || trB.coldCutoff != 0 {
			t.Fatalf("expected unloaded cold with unknown cutoff=0, got loaded=%v cutoff=%d", trB.coldLoaded, trB.coldCutoff)
		}
		stage := trB.newSurfaceStageLocked(nil, "", false, false)
		stage.tracker.addBucketWithProviderLocked(coldTS, "claude", "anthropic", "claude-sonnet-4-5", "repo-a", TokenUsage{Input: 500, Output: 50, Turns: 1})
		trB.mergeSurfaceStageLocked(stage)
		trB.mu.Unlock()
		repB := trB.Query(30*86400, "agent", "", false, now)
		assertEq(t, repB.Totals.Input, int64(1500))
		assertEq(t, repB.Totals.Turns, int64(2))
	})
}
