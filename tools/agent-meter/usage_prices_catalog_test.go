package meter

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestHeliumAndUpdatedEmbeddedDefaults(t *testing.T) {
	t.Parallel()
	pt := defaultPriceTable()
	u1M := TokenUsage{Input: 1_000_000, Output: 1_000_000, CacheRead: 1_000_000}
	for _, tc := range []struct {
		model string
		u     TokenUsage
		want  float64
	}{
		{"gemini-helium-high", u1M, 1.5 + 7.5 + 0.075},
		{"gemini-helium-low", u1M, 1.5 + 7.5 + 0.075},
		{"gemini-4-helium", u1M, 1.5 + 7.5 + 0.075},
		{"gemini-4-carbon", u1M, 4.0 + 20.0 + 0.20},
		{"gemini-4-hydrogen", u1M, 1.5 + 7.5 + 0.075},
		{"gpt-6.3-astra", TokenUsage{Input: 50_000, Output: 100_000, CacheRead: 100_000, CacheWrite: 100_000}, 0.4 + 4.0 + 0.04 + 1.0},
		{"gpt-6.3-astra", TokenUsage{Input: 300_000, Output: 100_000, CacheRead: 100_000, CacheWrite: 100_000}, 4.8 + 6.0 + 0.08 + 2.0},
	} {
		got, ok := pt.Estimate(tc.model, tc.u, PriceExtra{})
		if !ok || math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s estimate = (%v, %v), want (%v, true)", tc.model, got, ok, tc.want)
		}
	}
}

func TestProviderScopedPricesAndLegacyBucketRepricing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "cfg")
	statePath := filepath.Join(dir, "state", "usage.json")
	catPath := filepath.Join(dir, "state", "prices_catalog.json")

	cat := &PriceCatalogCache{
		Version:   priceCatalogVersion,
		FetchedAt: 1797780000,
		Models: []PriceCatalogEntry{
			{Model: "brand-new-model", Rates: PriceRates{2, 8, 0.2, 0, 0}, Source: "models.dev"},
			{Provider: "openrouter", Model: "brand-new-model", Rates: PriceRates{0.5, 2.0, 0.05, 0, 0}, Source: "openrouter"},
		},
	}
	if err := writePriceCatalogCache(catPath, cat); err != nil {
		t.Fatal(err)
	}

	// Legacy usage.json bucket has no EstimatePart.Provider ("p"), only bucket.Provider = "openrouter".
	now := int64(1797780000)
	bts := now - 120
	bts -= bts % usageBucketSec
	legacyKey := bucketKeyWithProvider(bts, "dsh", "openrouter", "brand-new-model", "repo")
	stateJSON := fmt.Sprintf(`{"version":3,"files":{},"seen":{"keys":{}},"buckets":{%q:{"ts":%d,"kind":"dsh","provider":"openrouter","model":"brand-new-model","repo":"repo","usage":{"input":1000000,"output":0,"cache_read":0,"cache_write":0,"turns":1,"est":{"parts":[{"m":"brand-new-model","in":1000000}]}}}}}`,
		legacyKey, bts)
	if err := writeUsageStateAtomic(statePath, []byte(stateJSON)); err != nil {
		t.Fatal(err)
	}

	tr := newUsageTracker(UsageOptions{
		HomeDir:     dir,
		ConfigDir:   cfgDir,
		StatePath:   statePath,
		CatalogPath: catPath,
	})
	tr.Scan(now)
	rep := tr.Query(86400, "provider", "dsh", false, now)
	if len(rep.Rows) != 1 || rep.Rows[0].Cost == nil || math.Abs(*rep.Rows[0].Cost-0.5) > 1e-9 {
		t.Fatalf("expected legacy bucket repriced via provider-scoped openrouter rate ($0.50), got %+v", rep.Rows)
	}

	// User [providers.openrouter] override in prices.toml must beat catalog and observed rates.
	writePrices(t, UsageOptions{ConfigDir: cfgDir}, "[providers.openrouter]\n\"brand-new-model\" = [1.25, 4.0, 0.1]\n", now+5)
	tr.Scan(now + 10)
	rep2 := tr.Query(86400, "provider", "dsh", false, now+10)
	if len(rep2.Rows) != 1 || rep2.Rows[0].Cost == nil || math.Abs(*rep2.Rows[0].Cost-1.25) > 1e-9 {
		t.Fatalf("expected user [providers.openrouter] override ($1.25), got %+v", rep2.Rows)
	}
}

func TestLiveCatalogMergePrecedenceAndOfflineResilience(t *testing.T) {
	oldMD := modelsDevCatalogURL
	oldOR := openRouterModelsCatalogURL
	oldDo := priceCatalogHTTPDo
	t.Cleanup(func() {
		modelsDevCatalogURL = oldMD
		openRouterModelsCatalogURL = oldOR
		priceCatalogHTTPDo = oldDo
	})
	modelsDevCatalogURL = "https://models-dev.example/api.json"
	openRouterModelsCatalogURL = "https://openrouter.example/api/v1/models"

	var failRequests atomic.Bool
	priceCatalogHTTPDo = func(req *http.Request) (int, []byte, error) {
		if failRequests.Load() {
			return http.StatusServiceUnavailable, nil, nil
		}
		switch req.URL.Host {
		case "models-dev.example":
			return http.StatusOK, []byte(`{
				"google": {
					"models": {
						"gemini-4-future": {
							"cost": {
								"input": 2.0,
								"output": 10.0,
								"cache_read": 0.1,
								"tiers": [{"input": 4.0, "output": 20.0, "cache_read": 0.2, "tier": {"type": "context", "size": 200000}}]
							}
						}
					}
				},
				"groq": {
					"models": {
						"gemini-4-future": {
							"cost": {"input": 99.0, "output": 99.0}
						}
					}
				}
			}`), nil
		case "openrouter.example":
			return http.StatusOK, []byte(`{
				"data": [
					{
						"id": "google/gemini-4-future",
						"pricing": {"prompt": "0.000003", "completion": "0.000012", "input_cache_read": "0.0000003"}
					},
					{
						"id": "deepseek/deepseek-v5-preview",
						"pricing": {"prompt": "0.0000004", "completion": "0.0000016", "input_cache_read": "0.00000004"}
					},
					{
						"id": "deepseek/deepseek-v5-preview:free",
						"pricing": {"prompt": "0", "completion": "0"}
					},
					{
						"id": "openrouter/auto",
						"pricing": {"prompt": "-1", "completion": "-1"}
					}
				]
			}`), nil
		default:
			return http.StatusNotFound, nil, nil
		}
	}

	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "cfg")
	catPath := filepath.Join(dir, "state", "prices_catalog.json")
	now := int64(1797780000)

	cat, err := refreshPriceCatalog(catPath, "", now)
	if err != nil {
		t.Fatalf("refreshPriceCatalog failed: %v", err)
	}
	if len(cat.Sources) != 2 {
		t.Fatalf("expected 2 sources, got %+v", cat.Sources)
	}
	// Add observed OpenRouter rate to verify precedence over OpenRouter catalog list price.
	cat.OpenRouterObserved = map[string]OpenRouterObservedRate{
		"gemini-4-future": {
			Model: "gemini-4-future",
			Rates: PriceRates{1.2, 6.0, 0.06, 0, 0},
		},
	}
	if err := writePriceCatalogCache(catPath, cat); err != nil {
		t.Fatal(err)
	}

	pt := loadPriceTableWithCatalog(cfgDir, catPath)
	// Canonical first-party model comes from models.dev (2.0), NOT groq (99.0) or openrouter (3.0).
	rCanon, ok := pt.MatchFor("", "gemini-4-future", 1000)
	if !ok || math.Abs(rCanon[0]-2.0) > 1e-9 || rCanon[3] != 0 {
		t.Fatalf("canonical gemini-4-future rates = (%v, %v), want in=2.0 cw=0", rCanon, ok)
	}
	// Long tier from models.dev applies > 200k.
	rLong, ok := pt.MatchFor("", "gemini-4-future", 250_000)
	if !ok || math.Abs(rLong[0]-4.0) > 1e-9 {
		t.Fatalf("canonical gemini-4-future long tier = (%v, %v), want in=4.0", rLong, ok)
	}
	// Reseller provider groq stays isolated to groq.
	rGroq, ok := pt.MatchFor("groq", "gemini-4-future", 1000)
	if !ok || math.Abs(rGroq[0]-99.0) > 1e-9 {
		t.Fatalf("groq gemini-4-future = (%v, %v), want in=99.0", rGroq, ok)
	}
	// Missing canonical model falls back to OpenRouter's first-party vendor listing.
	rDS, ok := pt.MatchFor("", "deepseek-v5-preview", 1000)
	if !ok || math.Abs(rDS[0]-0.4) > 1e-9 || math.Abs(rDS[1]-1.6) > 1e-9 {
		t.Fatalf("fallback canonical deepseek-v5-preview = (%v, %v), want in=0.4 out=1.6", rDS, ok)
	}
	// OpenRouter observed rate beats OpenRouter catalog list price (1.2 vs 3.0).
	rOR, ok := pt.MatchFor("openrouter", "gemini-4-future", 1000)
	if !ok || math.Abs(rOR[0]-1.2) > 1e-9 {
		t.Fatalf("openrouter observed override = (%v, %v), want in=1.2", rOR, ok)
	}
	// Sentinel -1 ("openrouter/auto") is rejected.
	if _, ok := pt.MatchFor("openrouter", "auto", 1000); ok {
		t.Fatalf("negative sentinel pricing for openrouter/auto should be ignored")
	}

	// User prices.toml beats everything (including observed OpenRouter rate).
	writePrices(t, UsageOptions{ConfigDir: cfgDir}, "[providers.openrouter]\n\"gemini-4-future\" = [0.75, 3.0, 0.05, 0, 0]\n", now+1)
	ptUser := loadPriceTableWithCatalog(cfgDir, catPath)
	rUser, ok := ptUser.MatchFor("openrouter", "gemini-4-future", 1000)
	if !ok || math.Abs(rUser[0]-0.75) > 1e-9 {
		t.Fatalf("user override = (%v, %v), want in=0.75", rUser, ok)
	}

	// Failed refresh preserves existing cached models and updates AttemptAt cooldown.
	failRequests.Store(true)
	catFail, err := refreshPriceCatalog(catPath, "", now+3600)
	if err == nil {
		t.Fatalf("expected error when both sources return 503")
	}
	if len(catFail.Models) == 0 || catFail.AttemptAt != now+3600 || catFail.FetchedAt != now {
		t.Fatalf("failed refresh did not preserve models/cooldown: FetchedAt=%d AttemptAt=%d Models=%d",
			catFail.FetchedAt, catFail.AttemptAt, len(catFail.Models))
	}
	if priceCatalogNeedsRefresh(catFail, true, now+3600+60) {
		t.Fatalf("expected AttemptAt cooldown to suppress immediate retry")
	}
}

func TestOpenRouterGenerationCalibrationAndOfflineSafety(t *testing.T) {
	oldGenURL := openRouterGenerationURL
	oldHTTP := quotaOpenRouterHTTPDo
	oldMD := modelsDevCatalogURL
	oldOR := openRouterModelsCatalogURL
	oldCatHTTP := priceCatalogHTTPDo
	t.Cleanup(func() {
		openRouterGenerationURL = oldGenURL
		quotaOpenRouterHTTPDo = oldHTTP
		modelsDevCatalogURL = oldMD
		openRouterModelsCatalogURL = oldOR
		priceCatalogHTTPDo = oldCatHTTP
	})

	openRouterGenerationURL = "https://openrouter.example/api/v1/generation"
	modelsDevCatalogURL = "https://models-dev.example/api.json"
	openRouterModelsCatalogURL = "https://openrouter.example/api/v1/models"

	var netCalls atomic.Int64
	priceCatalogHTTPDo = func(req *http.Request) (int, []byte, error) {
		netCalls.Add(1)
		return http.StatusServiceUnavailable, nil, nil
	}

	var genCalls atomic.Int64
	var return429 atomic.Bool
	quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
		genCalls.Add(1)
		if return429.Load() {
			return http.StatusTooManyRequests, []byte(`{"error":"rate limited"}`), nil
		}
		if req.URL.Query().Get("id") == "gen-cohere-1" {
			return http.StatusOK, []byte(`{
				"data": {
					"id": "gen-cohere-1",
					"model": "deepseek/deepseek-v4.1-flash-20261214",
					"provider_name": "Cohere",
					"native_tokens_prompt": 14409,
					"native_tokens_completion": 467,
					"native_tokens_cached": 384,
					"total_cost": 0.00163696,
					"cache_discount": 0.00003744,
					"upstream_inference_prompt_cost": 0.00140346,
					"upstream_inference_completions_cost": 0.0002335
				}
			}`), nil
		}
		return http.StatusNotFound, nil, nil
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test-key")
	t.Setenv("DSH_HOME", "")

	now := int64(1797780000)
	tsMS := (now - 120) * 1000
	mtime := time.Unix(now-60, 0)

	msgWithGenID := func(seq int, turn, step, inTok, outTok, cacheRead int64, genID string) string {
		m := map[string]any{
			"type": "assistant/message",
			"seq":  seq,
			"time": tsMS + int64(seq)*100,
			"data": map[string]any{
				"turn": turn,
				"step": step,
				"message": map[string]any{
					"role": "assistant",
					"source": map[string]any{
						"kind": "model",
						"replayState": map[string]any{
							"response": map[string]any{
								"responseId": genID,
							},
						},
					},
				},
				"usage": map[string]any{
					"inputTokens":     inTok,
					"outputTokens":    outTok,
					"cacheReadTokens": cacheRead,
				},
			},
		}
		b, _ := json.Marshal(m)
		return string(b)
	}

	// Historical session WITHOUT genID (e.g. already scanned earlier) + newer session WITH gen-cohere-1.
	statePath := filepath.Join(home, "state", "usage.json")
	catPath := filepath.Join(home, "state", "prices_catalog.json")
	logOld := filepath.Join(home, ".dsh", "sessions", "decen", "sess-old", "session.jsonl")
	writeDSHPlainFile(t, logOld, []string{
		dshHeaderLine("sess-old", "/tmp/decen", tsMS, false, "", "", 0),
		dshReqHeaderLine(1, tsMS+5, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
		dshMsgLine(2, tsMS+20, 1, 1, 1_000_000, 1_000_000, 1_000_000, 0, 0),
	}, mtime)

	// 1. Offline safety check: AllowNetPriceRefresh == false performs ZERO HTTP calls.
	trOffline := newUsageTracker(UsageOptions{
		HomeDir:     home,
		ConfigDir:   filepath.Join(home, "cfg"),
		StatePath:   statePath,
		CatalogPath: catPath,
	})
	trOffline.Scan(now)
	if netCalls.Load() != 0 || genCalls.Load() != 0 {
		t.Fatalf("offline scan made HTTP calls: catalog=%d gen=%d", netCalls.Load(), genCalls.Load())
	}
	// List price for deepseek-v4.1-flash-1214 before calibration: 0.034 + 0.60 + 0.0165 = 0.6505.
	repOffline := trOffline.Query(86400, "agent", "dsh", false, now)
	if repOffline.Totals.Cost == nil || math.Abs(*repOffline.Totals.Cost-0.6505) > 1e-6 {
		t.Fatalf("offline default estimate = %v, want 0.6505", repOffline.Totals.Cost)
	}

	// 2. Add new session with gen-cohere-1 and scan with AllowNetPriceRefresh: true.
	// Note: catalog already touched/cached with AttemptAt=now so background catalog fetch doesn't race here.
	_ = writePriceCatalogCache(catPath, &PriceCatalogCache{Version: priceCatalogVersion, FetchedAt: now, AttemptAt: now})
	logNew := filepath.Join(home, ".dsh", "sessions", "decen", "sess-new", "session.jsonl")
	writeDSHPlainFile(t, logNew, []string{
		dshHeaderLine("sess-new", "/tmp/decen", tsMS+1000, false, "", "", 0),
		dshReqHeaderLine(1, tsMS+1010, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
		msgWithGenID(2, 1, 1, 14025, 467, 384, "gen-cohere-1"),
	}, time.Unix(now-30, 0))

	trOnline := newUsageTracker(UsageOptions{
		HomeDir:              home,
		ConfigDir:            filepath.Join(home, "cfg"),
		StatePath:            statePath,
		CatalogPath:          catPath,
		AllowNetPriceRefresh: true,
	})
	trOnline.Scan(now + 10)
	if genCalls.Load() != 1 {
		t.Fatalf("expected 1 generation lookup, got %d", genCalls.Load())
	}

	// Verify derived realized rate: in=0.10/M, out=0.50/M, cr=0.0025/M for both 20261214 and 1214.
	catLoaded, ok := readPriceCatalogCache(catPath)
	if !ok {
		t.Fatal("expected prices_catalog.json to exist")
	}
	obs := catLoaded.OpenRouterObserved["deepseek-v4-1-flash-1214"]
	if obs.Samples != 1 || math.Abs(obs.Rates[0]-0.10) > 1e-6 || math.Abs(obs.Rates[1]-0.50) > 1e-6 || math.Abs(obs.Rates[2]-0.0025) > 1e-6 {
		t.Fatalf("unexpected observed rates for deepseek-v4-1-flash-1214: %+v", obs)
	}

	// Total cost should equal:
	//   sess-old (1M in + 1M out + 1M cr at realized Cohere rates = 0.10 + 0.50 + 0.0025 = 0.6025)
	// + sess-new (exact receipt = 0.00163696)
	// = 0.60413696
	repOnline := trOnline.Query(86400, "agent", "dsh", false, now+10)
	wantTotal := 0.6025 + 0.00163696
	if repOnline.Totals.Cost == nil || math.Abs(*repOnline.Totals.Cost-wantTotal) > 1e-6 {
		t.Fatalf("calibrated + exact total = %v, want %v", repOnline.Totals.Cost, wantTotal)
	}

	// Exact Fixed cost for sess-new must remain 0.00163696 even if catalog prices change later.
	catLoaded.OpenRouterObserved["deepseek-v4-1-flash-1214"] = OpenRouterObservedRate{
		Model: "deepseek-v4-1-flash-1214",
		Rates: PriceRates{2.0, 2.0, 2.0, 0, 0},
	}
	_ = writePriceCatalogCache(catPath, catLoaded)
	trOnline.Scan(now + 20)
	repAfter := trOnline.Query(86400, "agent", "dsh", false, now+20)
	wantAfter := 6.0 + 0.00163696
	if repAfter.Totals.Cost == nil || math.Abs(*repAfter.Totals.Cost-wantAfter) > 1e-6 {
		t.Fatalf("fixed gen cost altered after catalog update: got %v, want %v", repAfter.Totals.Cost, wantAfter)
	}

	// 3. HTTP 429 cancels remaining generation lookups and falls back to estimated rate cleanly.
	return429.Store(true)
	cache := &OpenRouterGenCache{Version: openRouterGenCacheVersion, Entries: map[string]OpenRouterGenCost{}}
	got := resolveOpenRouterGenerations(cache, []openRouterGenReq{
		{id: "gen-rl-1", requestedModel: "deepseek/deepseek-v4.1-flash-1214"},
		{id: "gen-rl-2", requestedModel: "deepseek/deepseek-v4.1-flash-1214"},
		{id: "gen-rl-3", requestedModel: "deepseek/deepseek-v4.1-flash-1214"},
		{id: "gen-rl-4", requestedModel: "deepseek/deepseek-v4.1-flash-1214"},
		{id: "gen-rl-5", requestedModel: "deepseek/deepseek-v4.1-flash-1214"},
	}, 25, now+30)
	if got != 0 {
		t.Fatalf("expected 0 resolved on 429, got %d", got)
	}
}
