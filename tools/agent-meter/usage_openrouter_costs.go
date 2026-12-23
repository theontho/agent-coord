package meter

// Exact OpenRouter generation cost lookup & empirical rate calibration.
//
// When a session log (such as dsh via OpenRouter) records an OpenRouter
// generation ID ("gen-..."), agent-coord can query GET /api/v1/generation?id=...
// (using an existing local OpenRouter API key) to obtain the exact billed
// total_cost and per-token upstream cost breakdown, then cache those receipts
// in <stateDir>/openrouter_generations.json and derive token-weighted realized
// rates in prices_catalog.json (openrouter_observed) for any remaining calls.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	openRouterGenCacheVersion = 1
	openRouterGenMaxPerScan   = 25
	openRouterGenSampleMax    = 20
	openRouterGenLookupTO     = 4 * time.Second
	openRouterGenWorkers      = 4
	openRouterGenObservedDays = 30
)

// Hook replaceable in tests.
var openRouterGenerationURL = "https://openrouter.ai/api/v1/generation"

// OpenRouterGenCost stores the cached cost receipt for one OpenRouter generation ID.
type OpenRouterGenCost struct {
	TotalCost      float64 `json:"total_cost"`
	ProviderName   string  `json:"provider_name,omitempty"`
	Model          string  `json:"model,omitempty"`
	RequestedModel string  `json:"requested_model,omitempty"`
	NativePrompt   int64   `json:"native_prompt,omitempty"`
	NativeComp     int64   `json:"native_comp,omitempty"`
	NativeCached   int64   `json:"native_cached,omitempty"`
	PromptCost     float64 `json:"prompt_cost,omitempty"`
	CompCost       float64 `json:"comp_cost,omitempty"`
	CacheDiscount  float64 `json:"cache_discount,omitempty"`
	FetchedAt      int64   `json:"fetched_at"`
}

// OpenRouterGenCache persists resolved OpenRouter generation receipts.
type OpenRouterGenCache struct {
	Version int                          `json:"version"`
	Entries map[string]OpenRouterGenCost `json:"entries"`
}

func openRouterGenCachePathForState(statePath string) string {
	if strings.TrimSpace(statePath) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(statePath), "openrouter_generations.json")
}

func readOpenRouterGenCache(path string) *OpenRouterGenCache {
	c := &OpenRouterGenCache{
		Version: openRouterGenCacheVersion,
		Entries: map[string]OpenRouterGenCost{},
	}
	if strings.TrimSpace(path) == "" {
		return c
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	var decoded OpenRouterGenCache
	if json.Unmarshal(data, &decoded) != nil || decoded.Version != openRouterGenCacheVersion || decoded.Entries == nil {
		return c
	}
	return &decoded
}

func writeOpenRouterGenCache(path string, c *OpenRouterGenCache, now int64) error {
	if strings.TrimSpace(path) == "" || c == nil {
		return nil
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	cutoff := now - int64(usageRetentionDay)*86400
	pruned := make(map[string]OpenRouterGenCost, len(c.Entries))
	for id, e := range c.Entries {
		if e.FetchedAt == 0 || e.FetchedAt >= cutoff {
			pruned[id] = e
		}
	}
	out := OpenRouterGenCache{
		Version: openRouterGenCacheVersion,
		Entries: pruned,
	}
	data, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return writeUsageStateAtomic(path, data)
}

func fetchOpenRouterGenerationCost(ctx context.Context, token, genID string) (OpenRouterGenCost, int, error) {
	endpoint := openRouterGenerationURL + "?id=" + url.QueryEscape(genID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return OpenRouterGenCost{}, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	code, body, err := quotaOpenRouterHTTPDo(req)
	if err != nil {
		return OpenRouterGenCost{}, code, err
	}
	if code < 200 || code >= 300 {
		return OpenRouterGenCost{}, code, fmt.Errorf("openrouter generation HTTP %d", code)
	}
	var doc struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Data == nil {
		return OpenRouterGenCost{}, code, fmt.Errorf("openrouter generation decode failed")
	}
	d := doc.Data
	totalCost, okTotal := openRouterFloat(d, "total_cost", "usage")
	if !okTotal || totalCost < 0 {
		return OpenRouterGenCost{}, code, fmt.Errorf("openrouter generation missing total_cost")
	}
	promptCost, _ := openRouterFloat(d, "upstream_inference_prompt_cost")
	compCost, _ := openRouterFloat(d, "upstream_inference_completions_cost")
	cacheDiscount, _ := openRouterFloat(d, "cache_discount")

	return OpenRouterGenCost{
		TotalCost:     totalCost,
		ProviderName:  strings.TrimSpace(strAt(d, "provider_name")),
		Model:         strings.TrimSpace(strAt(d, "model")),
		NativePrompt:  intAt(d, "native_tokens_prompt"),
		NativeComp:    intAt(d, "native_tokens_completion"),
		NativeCached:  intAt(d, "native_tokens_cached"),
		PromptCost:    promptCost,
		CompCost:      compCost,
		CacheDiscount: cacheDiscount,
	}, code, nil
}

type openRouterGenReq struct {
	id             string
	requestedModel string
}

// resolveOpenRouterGenerations queries /api/v1/generation for up to maxLookups
// uncached genIDs. Returns the number of newly resolved entries.
func resolveOpenRouterGenerations(cache *OpenRouterGenCache, reqs []openRouterGenReq, maxLookups int, now int64) int {
	if cache == nil || maxLookups <= 0 || len(reqs) == 0 {
		return 0
	}
	if cache.Entries == nil {
		cache.Entries = map[string]OpenRouterGenCost{}
	}
	var todo []openRouterGenReq
	seen := map[string]bool{}
	for _, r := range reqs {
		id := strings.TrimSpace(r.id)
		if !strings.HasPrefix(id, "gen-") || seen[id] {
			continue
		}
		seen[id] = true
		if _, ok := cache.Entries[id]; ok {
			continue
		}
		todo = append(todo, openRouterGenReq{id: id, requestedModel: strings.TrimSpace(r.requestedModel)})
		if len(todo) >= maxLookups {
			break
		}
	}
	if len(todo) == 0 {
		return 0
	}
	creds, err := discoverOpenRouterCredentials(nil)
	if err != nil || len(creds) == 0 {
		return 0
	}
	token := creds[0].Token

	if now <= 0 {
		now = time.Now().Unix()
	}
	ctx, cancel := context.WithTimeout(context.Background(), openRouterGenLookupTO)
	defer cancel()

	var (
		nextIdx  atomic.Int64
		mu       sync.Mutex
		resolved int
		wg       sync.WaitGroup
	)
	workers := min(openRouterGenWorkers, len(todo))
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer restoreTerminalOnPanic()
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(todo) {
					return
				}
				item := todo[idx]
				rec, code, err := fetchOpenRouterGenerationCost(ctx, token, item.id)
				if err != nil {
					if code == http.StatusTooManyRequests || code == http.StatusUnauthorized || code == http.StatusForbidden {
						cancel()
						return
					}
					continue
				}
				rec.FetchedAt = now
				if item.requestedModel != "" && normModelKey(item.requestedModel) != normModelKey(rec.Model) {
					rec.RequestedModel = item.requestedModel
				}
				mu.Lock()
				cache.Entries[item.id] = rec
				resolved++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return resolved
}

// deriveOpenRouterObservedRates computes token-weighted realized per-1M rates
// per model from cached OpenRouter generation receipts over the last 30 days.
func deriveOpenRouterObservedRates(cache *OpenRouterGenCache, now int64) map[string]OpenRouterObservedRate {
	if cache == nil || len(cache.Entries) == 0 {
		return nil
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	cutoff := now - openRouterGenObservedDays*86400

	type agg struct {
		sumFullPrompt float64
		sumPromptTok  int64
		sumCompCost   float64
		sumCompTok    int64
		sumCRWeighted float64
		sumCRTok      int64
		samples       int
		updatedAt     int64
		providers     map[string]bool
	}
	byModel := map[string]*agg{}

	for _, rec := range cache.Entries {
		if rec.FetchedAt > 0 && rec.FetchedAt < cutoff {
			continue
		}
		if rec.NativePrompt <= 0 && rec.NativeComp <= 0 {
			continue
		}
		if rec.PromptCost <= 0 && rec.CompCost <= 0 {
			continue
		}
		keys := make([]string, 0, 2)
		if nk := normModelKey(rec.Model); nk != "" {
			keys = append(keys, nk)
		}
		if rk := normModelKey(rec.RequestedModel); rk != "" && !contains(keys, rk) {
			keys = append(keys, rk)
		}
		if len(keys) == 0 {
			continue
		}

		disc := max(0.0, rec.CacheDiscount)
		fullPrompt := max(0.0, rec.PromptCost) + disc
		var callCR float64
		hasCR := false
		if rec.NativeCached > 0 && rec.NativePrompt > 0 {
			genIn := fullPrompt / float64(rec.NativePrompt) * 1e6
			callCR = max(0.0, genIn-disc/float64(rec.NativeCached)*1e6)
			hasCR = true
		}

		for _, mk := range keys {
			a := byModel[mk]
			if a == nil {
				a = &agg{providers: map[string]bool{}}
				byModel[mk] = a
			}
			a.samples++
			if rec.FetchedAt > a.updatedAt {
				a.updatedAt = rec.FetchedAt
			}
			if rec.ProviderName != "" {
				a.providers[rec.ProviderName] = true
			}
			if rec.NativePrompt > 0 {
				a.sumFullPrompt += fullPrompt
				a.sumPromptTok += rec.NativePrompt
			}
			if rec.NativeComp > 0 {
				a.sumCompCost += max(0.0, rec.CompCost)
				a.sumCompTok += rec.NativeComp
			}
			if hasCR {
				a.sumCRWeighted += callCR * float64(rec.NativeCached)
				a.sumCRTok += rec.NativeCached
			}
		}
	}

	if len(byModel) == 0 {
		return nil
	}
	out := make(map[string]OpenRouterObservedRate, len(byModel))
	for mk, a := range byModel {
		if a.sumPromptTok <= 0 && a.sumCompTok <= 0 {
			continue
		}
		var rIn, rOut, rCR float64
		if a.sumPromptTok > 0 {
			rIn = a.sumFullPrompt / float64(a.sumPromptTok) * 1e6
		}
		if a.sumCompTok > 0 {
			rOut = a.sumCompCost / float64(a.sumCompTok) * 1e6
		}
		if a.sumCRTok > 0 {
			rCR = a.sumCRWeighted / float64(a.sumCRTok)
		} else {
			rCR = rIn * 0.1
		}
		provs := make([]string, 0, len(a.providers))
		for p := range a.providers {
			provs = append(provs, p)
		}
		sort.Strings(provs)
		out[mk] = OpenRouterObservedRate{
			Model:     mk,
			Rates:     PriceRates{rIn, rOut, rCR, 0.0, 0.0},
			Samples:   a.samples,
			Providers: provs,
			UpdatedAt: a.updatedAt,
		}
	}
	return out
}

func updateCatalogObservedRates(catalogPath string, observed map[string]OpenRouterObservedRate) bool {
	if strings.TrimSpace(catalogPath) == "" || len(observed) == 0 {
		return false
	}
	cat, ok := readPriceCatalogCache(catalogPath)
	if !ok || cat == nil {
		cat = &PriceCatalogCache{Version: priceCatalogVersion}
	}
	cat.OpenRouterObserved = observed
	return writePriceCatalogCache(catalogPath, cat) == nil
}

// calibrateOpenRouterRatesFromLogs samples recent OpenRouter generation IDs
// from dsh logs, fetches missing receipts, and populates cat.OpenRouterObserved.
func calibrateOpenRouterRatesFromLogs(cat *PriceCatalogCache, catalogPath, dshHome string, now int64) bool {
	if cat == nil || strings.TrimSpace(dshHome) == "" {
		return false
	}
	reqs := collectRecentDSHOpenRouterGenIDs(dshHome, openRouterGenSampleMax)
	if len(reqs) == 0 {
		return false
	}
	var genPath string
	if strings.TrimSpace(catalogPath) != "" {
		genPath = filepath.Join(filepath.Dir(catalogPath), "openrouter_generations.json")
	}
	genCache := readOpenRouterGenCache(genPath)
	resolved := resolveOpenRouterGenerations(genCache, reqs, openRouterGenSampleMax, now)
	if resolved > 0 && genPath != "" {
		_ = writeOpenRouterGenCache(genPath, genCache, now)
	}
	observed := deriveOpenRouterObservedRates(genCache, now)
	if len(observed) == 0 {
		return false
	}
	cat.OpenRouterObserved = observed
	return true
}
