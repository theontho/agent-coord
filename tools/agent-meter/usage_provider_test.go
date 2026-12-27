package meter

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUsageProviderBreakdownPiAndOpenCode(t *testing.T) {
	root := t.TempDir()
	now := time.Now().Unix()
	ts := time.Unix(now-600, 0).UTC().Format(time.RFC3339)

	// Pi: one session switches provider while keeping the same model.
	piPath := filepath.Join(root, ".pi", "agent", "sessions", "repo-pi", "2026-12-14_pi1.jsonl")
	piBody := strings.Join([]string{
		`{"type":"session","id":"pi1","cwd":"/src/repo-pi"}`,
		`{"type":"model_change","provider":"openrouter","modelId":"anthropic/claude-sonnet-5"}`,
		`{"type":"message","timestamp":"` + ts + `","message":{"role":"assistant","provider":"openrouter","model":"anthropic/claude-sonnet-5","stopReason":"stop","usage":{"input":100,"cacheRead":50,"cacheWrite":0,"output":20,"reasoning":5,"cost":{"total":0.01}}}}`,
		`{"type":"model_change","provider":"github-copilot","modelId":"anthropic/claude-sonnet-5"}`,
		`{"type":"message","timestamp":"` + ts + `","message":{"role":"assistant","provider":"github-copilot","model":"anthropic/claude-sonnet-5","stopReason":"stop","usage":{"input":200,"cacheRead":0,"cacheWrite":0,"output":30,"reasoning":0,"cost":{"total":0.02}}}}`,
	}, "\n") + "\n"
	if err := os.MkdirAll(filepath.Dir(piPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piPath, []byte(piBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// OpenCode: same model through two providers in one DB.
	ocDB := filepath.Join(root, ".local", "share", "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(ocDB), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ocDB, []byte("fake-sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	ms := now * 1000
	savedSQL := sqlite3RunFn
	t.Cleanup(func() { sqlite3RunFn = savedSQL })
	sqlite3RunFn = func(dbPath, sql string) ([]byte, error) {
		if dbPath != ocDB {
			return nil, os.ErrNotExist
		}
		if strings.Contains(sql, "sqlite_master") {
			return []byte("session_message\x1fid\x1esession_message\x1fsession_id\x1esession_message\x1ftime_created\x1esession_message\x1fdata\x1esession_message\x1ftype\x1esession_v2\x1fid\x1esession_v2\x1fdirectory\x1esession_v2\x1ftitle\x1e"), nil
		}
		r1 := strings.Join([]string{"M", "msg1", "oc-s1", "/src/repo-oc", "My Session",
			strconv.FormatInt(ms+1000, 10), "gpt-6.1-sol", "500", "100", "0", "0", "0", "0.05", "openrouter"}, "\x1f")
		r2 := strings.Join([]string{"M", "msg2", "oc-s1", "/src/repo-oc", "My Session",
			strconv.FormatInt(ms+2000, 10), "gpt-6.1-sol", "700", "200", "0", "0", "0", "0.07", "github-copilot"}, "\x1f")
		return []byte(r1 + "\x1e" + r2 + "\x1e"), nil
	}

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath:   statePath,
		HomeDir:     root,
		OpenCodeDir: filepath.Join(root, ".local", "share", "opencode"),
		ConfigDir:   filepath.Join(root, "config"),
	})
	tr.Scan(now)

	piProviders := tr.Query(7*86400, "provider", "pi", false, now)
	byKey := map[string]UsageRow{}
	for _, r := range piProviders.Rows {
		byKey[r.Key] = r
	}
	if len(byKey) != 2 || byKey["openrouter"].Total != 170 || byKey["github-copilot"].Total != 230 {
		t.Fatalf("pi provider rows = %+v, want openrouter=170 and github-copilot=230", piProviders.Rows)
	}
	if piAll := tr.Query(7*86400, "agent", "pi", false, now); piAll.Totals.Total != 400 {
		t.Fatalf("pi agent total = %d, want 400", piAll.Totals.Total)
	}
	if piModels := tr.Query(7*86400, "model", "pi", false, now); len(piModels.Rows) != 1 || piModels.Rows[0].Total != 400 {
		t.Fatalf("pi model rows = %+v, want one combined model row", piModels.Rows)
	}

	ocProviders := tr.Query(7*86400, "provider", "opencode", false, now)
	ocByKey := map[string]UsageRow{}
	for _, r := range ocProviders.Rows {
		ocByKey[r.Key] = r
	}
	if len(ocByKey) != 2 || ocByKey["openrouter"].Total != 600 || ocByKey["github-copilot"].Total != 900 {
		t.Fatalf("opencode provider rows = %+v, want openrouter=600 and github-copilot=900", ocProviders.Rows)
	}

	// Provider split must survive state reload and match the rollup path.
	rollup := tr.Rollup("test-host", now)
	for _, agent := range []string{"pi", "opencode"} {
		want := tr.Query(7*86400, "provider", agent, false, now)
		got := QueryRollup([]UsageRollup{rollup}, 7*86400, "provider", agent, now)
		assertUsageReportEqual(t, "rollup/"+agent, got, want)
	}
	reloaded := newUsageTracker(UsageOptions{
		StatePath:   statePath,
		HomeDir:     root,
		OpenCodeDir: filepath.Join(root, ".local", "share", "opencode"),
		ConfigDir:   filepath.Join(root, "config"),
	})
	if got := reloaded.Query(7*86400, "provider", "pi", false, now); len(got.Rows) != 2 {
		t.Fatalf("reloaded pi provider rows = %+v, want 2", got.Rows)
	}

	// Quota/provider analytics can select the same upstream provider dimension
	// (OpenRouter buckets come from both Pi and OpenCode).
	if got := tr.BuildProviderAnalytics("openrouter", 0, 7*86400, now); got.Window30dTokens != 770 || got.Window30dHasCost == false {
		t.Fatalf("openrouter provider analytics = %+v, want 770 tokens with recorded cost", got)
	}
	all := tr.BuildAllProviderAnalytics([]ProviderAnalyticsSpec{{Provider: "", WindowSec: 7 * 86400}, {Provider: "pi", WindowSec: 7 * 86400}, {Provider: "openrouter", WindowSec: 7 * 86400}}, now)
	if all["all"].Window30dTokens != 400+1500 || all["pi"].Window30dTokens != 400 || all["openrouter"].Window30dTokens != 770 {
		t.Fatalf("provider analytics map = %+v, want all=1900 pi=400 openrouter=770", all)
	}

	// Single-provider agents still map to their upstream provider.
	if p := providerFor("claude", "", "claude-sonnet-5-5"); p != "anthropic" {
		t.Fatalf("providerFor(claude) = %q", p)
	}
	if p := providerGroupKey("pi", "", "mystery-model"); p != "unknown" {
		t.Fatalf("providerGroupKey(unknown) = %q", p)
	}
}

func TestProviderInferenceFromModelAndHarness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind, recorded, model, want string
	}{
		{"agy", "", "gemini-4-neon-high", "google"},
		{"agy", "", "gemini-3.8-flash-medium", "google"},
		{"agy", "", "claude-sonnet-5-5-low", "anthropic"},
		{"agy", "", "claude-opus-5.5-medium", "anthropic"},
		{"agy", "", "gpt-6.2-sol", "openai"},
		{"pi", "", "claude-opus-5.5", "anthropic"},
		{"pi", "", "gpt-6.3-astra", "openai"},
		{"pi", "", "gemini-4-neon", "google"},
		{"pi", "", "grok-4.7", "xai"},
		{"pi", "", "deepseek-v4.1-flash", "deepseek"},
		{"pi", "", "deepseek/deepseek-v4.1-flash-1214", "deepseek"},
		{"pi", "", "qwen/qwen3-coder-next", "alibaba"},
		{"opencode", "", "claude-opus-5.5", "anthropic"},
		{"opencode", "", "gpt-5.5", "openai"},
		{"opencode", "", "deepseek-v4.1-flash-free", "deepseek"},
		{"opencode", "", "claude-opus-5-5", "anthropic"},
		{"opencode", "", "big-pickle", "opencode"},
		{"cursor", "", "claude-opus-4-6", "anthropic"},
		{"cursor-agent", "", "gpt-5.4", "openai"},
		{"claude", "", "claude-opus-5.5", "anthropic"},
		{"codex", "", "gpt-5.4", "openai"},
		{"copilot", "", "claude-sonnet-5-5", "github-copilot"},
		{"gemini", "", "gemini-4-neon", "google"},
		{"grok", "", "grok-4.7", "xai"},
		{"pi", "github-copilot", "claude-opus-5.5", "github-copilot"},
		{"pi", "openrouter", "anthropic/claude-opus-5.5", "openrouter"},
		{"opencode", "lm-studio", "qwen/qwen3-coder-next", "lm-studio"},
		{"opencode-go", "opencode-go", "deepseek-v4.1-flash", "opencode-go"},
		{"pi", "", "mystery-model-99", "unknown"},
	} {
		label := fmt.Sprintf("%s/%s/%s", tc.kind, tc.recorded, tc.model)
		if got := providerGroupKey(tc.kind, tc.recorded, tc.model); got != tc.want {
			t.Errorf("%s: providerGroupKey = %q, want %q", label, got, tc.want)
		}
	}

	// Older buckets without a stored provider infer the same provider in both
	// Query and rollups, so historical data is split without a rescan.
	now := time.Now().Unix()
	buckets := map[string]*UsageBucket{
		"a": {TS: now - 120, Kind: "agy", Model: "gemini-4-neon-high", Repo: "repo", Usage: TokenUsage{Input: 100, Turns: 1}},
		"b": {TS: now - 60, Kind: "agy", Model: "claude-sonnet-5-5-low", Repo: "repo", Usage: TokenUsage{Input: 50, Turns: 1}},
	}
	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.loaded, tr.state = true, emptyUsageState()
	tr.state.Buckets = buckets
	rollup := BuildUsageRollup(buckets, "host", now)
	for _, by := range []string{"provider", "model", "agent"} {
		want := tr.Query(7*86400, by, "agy", false, now)
		got := QueryRollup([]UsageRollup{rollup}, 7*86400, by, "agy", now)
		assertUsageReportEqual(t, "inferred/"+by, got, want)
	}
	got := tr.Query(7*86400, "provider", "agy", false, now)
	byKey := map[string]UsageRow{}
	for _, r := range got.Rows {
		byKey[r.Key] = r
	}
	if byKey["google"].Total != 100 || byKey["anthropic"].Total != 50 || len(byKey) != 2 {
		t.Fatalf("inferred provider rows = %+v", got.Rows)
	}
}

func TestUsageByProviderFlag(t *testing.T) {
	t.Parallel()
	for _, argv := range [][]string{
		{"usage", "--by", "provider"},
		{"fleet", "--by", "provider"},
		{"tui", "--by", "provider"},
	} {
		a, err := parseArgs(argv)
		if err != nil {
			t.Fatalf("parseArgs(%v): %v", argv, err)
		}
		assertEq(t, a.UsageBy, "provider")
	}
}

func TestNormalizeUsageBucketsProviderBackfillAndBedsideMerge(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 30, 0, 0, time.UTC).Unix()
	bts := now - (now % usageBucketSec)
	root := t.TempDir()
	statePath := filepath.Join(root, "state", "usage.json")

	// 1. readUsageState recovers stripped provider from 5-part key and merges duplicate legacy 4-part + 5-part keys.
	legacyState := fmt.Sprintf(`{
		"version": 3,
		"files": {},
		"seen": {"keys": {}},
		"buckets": {
			"%d|pi|openrouter|deepseek/deepseek-v4.1-flash|repo-a": {"ts": %d, "kind": "pi", "model": "deepseek/deepseek-v4.1-flash", "repo": "repo-a", "usage": {"input": 100, "output": 20, "turns": 1}},
			"%d|agy|gemini-4-neon-low|repo-a": {"ts": %d, "kind": "agy", "model": "gemini-4-neon-low", "repo": "repo-a", "usage": {"input": 300, "output": 50, "turns": 2}},
			"%d|agy|google|gemini-4-neon-low|repo-a": {"ts": %d, "kind": "agy", "model": "gemini-4-neon-low", "repo": "repo-a", "usage": {"input": 200, "output": 10, "turns": 1}}
		}
	}`, bts, bts, bts, bts, bts, bts)
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(legacyState), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _, normalized, err := readUsageStateNormalized(statePath)
	if err != nil {
		t.Fatalf("readUsageStateNormalized: %v", err)
	}
	if !normalized {
		t.Fatal("expected normalized=true for stripped/duplicate legacy buckets")
	}
	orKey := bucketKeyWithProvider(bts, "pi", "openrouter", "deepseek/deepseek-v4.1-flash", "repo-a")
	agyKey := bucketKeyWithProvider(bts, "agy", "google", "gemini-4-neon-low", "repo-a")
	if len(st.Buckets) != 2 || st.Buckets[orKey] == nil || st.Buckets[orKey].Provider != "openrouter" {
		t.Fatalf("unexpected normalized buckets: %+v", st.Buckets)
	}
	if st.Buckets[agyKey] == nil || st.Buckets[agyKey].Usage.Input != 500 || st.Buckets[agyKey].Usage.Turns != 3 {
		t.Fatalf("merged agy bucket = %+v, want input=500 turns=3", st.Buckets[agyKey])
	}

	// 2. One-time ProviderBackfill migrates legacy pi/opencode buckets from logs,
	// splits mixed 15m buckets accurately, and preserves deleted-log buckets.
	bfRoot := t.TempDir()
	bfStatePath := filepath.Join(bfRoot, "state", "usage.json")
	piPath := filepath.Join(bfRoot, ".pi", "agent", "sessions", "repo-bf", "2026-12-18_s1.jsonl")
	tsStr := time.Unix(bts+60, 0).UTC().Format(time.RFC3339)
	piLines := strings.Join([]string{
		`{"type":"session","id":"s1","cwd":"/src/repo-bf"}`,
		`{"type":"model_change","provider":"openrouter","modelId":"deepseek/deepseek-v4.1-flash"}`,
		`{"type":"message","timestamp":"` + tsStr + `","message":{"role":"assistant","provider":"openrouter","model":"deepseek/deepseek-v4.1-flash","stopReason":"stop","usage":{"input":400,"output":50,"cost":{"total":0.02}}}}`,
		`{"type":"model_change","provider":"opencode-go","modelId":"deepseek/deepseek-v4.1-flash"}`,
		`{"type":"message","timestamp":"` + tsStr + `","message":{"role":"assistant","provider":"opencode-go","model":"deepseek/deepseek-v4.1-flash","stopReason":"stop","usage":{"input":200,"output":30,"cost":{"total":0.01}}}}`,
		`{"type":"model_change","provider":"github-copilot","modelId":"claude-opus-5.5"}`,
		`{"type":"message","timestamp":"` + tsStr + `","message":{"role":"assistant","provider":"github-copilot","model":"claude-opus-5.5","stopReason":"stop","usage":{"input":100,"output":10,"cost":{"total":0.03}}}}`,
	}, "\n") + "\n"
	if err := os.MkdirAll(filepath.Dir(piPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piPath, []byte(piLines), 0o644); err != nil {
		t.Fatal(err)
	}
	piInfo, err := os.Stat(piPath)
	if err != nil {
		t.Fatal(err)
	}

	ocDB := filepath.Join(bfRoot, ".local", "share", "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(ocDB), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ocDB, []byte("fake-sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	ocInfo, err := os.Stat(ocDB)
	if err != nil {
		t.Fatal(err)
	}
	ms := (bts + 120) * 1000
	savedSQL := sqlite3RunFn
	t.Cleanup(func() { sqlite3RunFn = savedSQL })
	sqlite3RunFn = func(dbPath, sql string) ([]byte, error) {
		if dbPath != ocDB {
			return nil, os.ErrNotExist
		}
		if strings.Contains(sql, "sqlite_master") {
			return []byte("session_message\x1fid\x1esession_message\x1fsession_id\x1esession_message\x1ftime_created\x1esession_message\x1fdata\x1esession_message\x1ftype\x1esession_v2\x1fid\x1esession_v2\x1fdirectory\x1esession_v2\x1ftitle\x1e"), nil
		}
		r1 := strings.Join([]string{"M", "m1", "oc1", "/src/repo-oc", "OC",
			strconv.FormatInt(ms, 10), "deepseek-v4.1-flash", "700", "100", "0", "0", "0", "0.04", "openrouter"}, "\x1f")
		return []byte(r1 + "\x1e"), nil
	}

	// Pre-seed v3 state simulating an already-tailed state before provider tracking
	// (including a half-split bucket where openrouter already got part of deepseek-v4.1-flash
	// and a deleted-log bucket from an earlier 15m window).
	deletedTS := bts - 3600
	seed := emptyUsageState()
	seed.Files[piPath] = &TrackedFile{
		Kind: "pi", Offset: piInfo.Size(), Size: piInfo.Size(), MtimeNS: piInfo.ModTime().UnixNano(),
		Ctx: ParseCtx{Session: "s1", Cwd: "/src/repo-bf"},
	}
	seed.OpenCode[ocDB] = &OpenCodeState{
		CursorMS: ms, DBSize: ocInfo.Size(), DBMtime: ocInfo.ModTime().UnixNano(),
		RecentIDs: map[string]int64{"m1": ms},
	}
	// Legacy bucket holds combined unsplit tokens (plus half-split openrouter bucket).
	seed.Buckets[bucketKey(bts, "pi", "deepseek/deepseek-v4.1-flash", "repo-bf")] = &UsageBucket{
		TS: bts, Kind: "pi", Model: "deepseek/deepseek-v4.1-flash", Repo: "repo-bf",
		Usage: TokenUsage{Input: 200, Output: 30, Turns: 1},
	}
	seed.Buckets[bucketKeyWithProvider(bts, "pi", "openrouter", "deepseek/deepseek-v4.1-flash", "repo-bf")] = &UsageBucket{
		TS: bts, Kind: "pi", Provider: "openrouter", Model: "deepseek/deepseek-v4.1-flash", Repo: "repo-bf",
		Usage: TokenUsage{Input: 400, Output: 50, Turns: 1},
	}
	seed.Buckets[bucketKey(bts, "pi", "claude-opus-5.5", "repo-bf")] = &UsageBucket{
		TS: bts, Kind: "pi", Model: "claude-opus-5.5", Repo: "repo-bf",
		Usage: TokenUsage{Input: 100, Output: 10, Turns: 1},
	}
	seed.Buckets[bucketKey(bts, "opencode", "deepseek-v4.1-flash", "repo-oc")] = &UsageBucket{
		TS: bts, Kind: "opencode", Model: "deepseek-v4.1-flash", Repo: "repo-oc",
		Usage: TokenUsage{Input: 700, Output: 100, Turns: 1},
	}
	seed.Buckets[bucketKey(deletedTS, "pi", "grok-4.7", "deleted-repo")] = &UsageBucket{
		TS: deletedTS, Kind: "pi", Model: "grok-4.7", Repo: "deleted-repo",
		Usage: TokenUsage{Input: 999, Output: 1, Turns: 5},
	}
	seedBytes, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(bfStatePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bfStatePath, seedBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	tr := newUsageTracker(UsageOptions{
		StatePath:   bfStatePath,
		HomeDir:     bfRoot,
		OpenCodeDir: filepath.Join(bfRoot, ".local", "share", "opencode"),
		ConfigDir:   filepath.Join(bfRoot, "config"),
	})
	tr.Scan(now)

	provRep := tr.Query(7*86400, "provider", "", false, now)
	byProv := map[string]UsageRow{}
	for _, r := range provRep.Rows {
		byProv[r.Key] = r
	}
	// OpenRouter = 450 (pi) + 800 (opencode) = 1250; deepseek should be 0 (moved out).
	if byProv["openrouter"].Total != 1250 || byProv["openrouter"].Turns != 2 {
		t.Fatalf("openrouter row after backfill = %+v, want total=1250 turns=2", byProv["openrouter"])
	}
	if byProv["opencode-go"].Total != 230 || byProv["github-copilot"].Total != 110 {
		t.Fatalf("opencode-go / github-copilot after backfill = %+v", byProv)
	}
	if _, hasDeepseek := byProv["deepseek"]; hasDeepseek {
		t.Fatalf("unexpected residual deepseek row after backfill: %+v", byProv["deepseek"])
	}
	if byProv["xai"].Total != 1000 || byProv["xai"].Turns != 5 {
		t.Fatalf("deleted-log bucket should remain untouched under xai: %+v", byProv["xai"])
	}
	if tr.state.ProviderBackfill != usageProviderBackfillVersion {
		t.Fatalf("ProviderBackfill = %d, want %d", tr.state.ProviderBackfill, usageProviderBackfillVersion)
	}

	// 3. mergeBedsideBuckets does not double-count when own has multiple providers for the same (TS, Kind, Model, Repo).
	own := map[string]*UsageBucket{
		bucketKeyWithProvider(bts, "pi", "openrouter", "deepseek/deepseek-v4.1-flash", "repo-bf"): {
			TS: bts, Kind: "pi", Provider: "openrouter", Model: "deepseek/deepseek-v4.1-flash", Repo: "repo-bf",
			Usage: TokenUsage{Input: 400, Output: 50, Turns: 1},
		},
		bucketKeyWithProvider(bts, "pi", "opencode-go", "deepseek/deepseek-v4.1-flash", "repo-bf"): {
			TS: bts, Kind: "pi", Provider: "opencode-go", Model: "deepseek/deepseek-v4.1-flash", Repo: "repo-bf",
			Usage: TokenUsage{Input: 200, Output: 30, Turns: 1},
		},
	}
	ds := &BedsideDataset{
		Buckets: map[string]*UsageBucket{
			bucketKey(bts, "pi", "deepseek/deepseek-v4.1-flash", "repo-bf"): {
				TS: bts, Kind: "pi", Model: "deepseek/deepseek-v4.1-flash", Repo: "repo-bf",
				Usage: TokenUsage{Input: 600, Output: 80, Turns: 2},
			},
		},
	}
	if merged := mergeBedsideBuckets(own, ds); merged != 0 {
		t.Fatalf("mergeBedsideBuckets merged %d entries when combined local sum already matches bedside", merged)
	}
	var sumTotal int64
	for _, b := range own {
		sumTotal += b.Usage.Total()
	}
	if sumTotal != 680 {
		t.Fatalf("combined total after bedside merge = %d, want 680", sumTotal)
	}
}
