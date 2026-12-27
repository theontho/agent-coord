package meter

// Live auto-refreshing model pricing catalog backed by models.dev and
// OpenRouter's public /api/v1/models API, persisted to <stateDir>/prices_catalog.json.
//
// Layer precedence (lowest -> highest):
//   1. Embedded defaultPricesTOML
//   2. Cached live catalog: canonical (models.dev, then OpenRouter fallback)
//   3. Provider-scoped catalog rates (e.g. openrouter, groq, fireworks)
//   4. OpenRouter empirical realized rates (derived from /api/v1/generation)
//   5. User ~/.config/agent-coord/prices.toml ([models], [long], [providers.*])

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	priceCatalogVersion  = 1
	priceCatalogTTLSec   = 24 * 3600
	priceCatalogRetrySec = 15 * 60
	priceCatalogMaxBytes = 16 * 1024 * 1024
	priceCatalogHTTPTO   = 10 * time.Second
)

// Hooks replaceable in tests.
var (
	modelsDevCatalogURL        = "https://models.dev/api.json"
	openRouterModelsCatalogURL = "https://openrouter.ai/api/v1/models"
	priceCatalogHTTPDo         = defaultPriceCatalogHTTPDo
)

// PriceCatalogEntry stores one cached model rate entry (optional long tier).
type PriceCatalogEntry struct {
	Provider      string     `json:"p,omitempty"`
	Model         string     `json:"m"`
	Rates         PriceRates `json:"r"`
	LongThreshold int64      `json:"lt,omitempty"`
	LongRates     PriceRates `json:"lr,omitempty"`
	Source        string     `json:"s,omitempty"`
}

// OpenRouterObservedRate records token-weighted empirical rates learned from
// actual /api/v1/generation receipts.
type OpenRouterObservedRate struct {
	Model     string     `json:"m"`
	Rates     PriceRates `json:"r"`
	Samples   int        `json:"n"`
	Providers []string   `json:"providers,omitempty"`
	UpdatedAt int64      `json:"updated_at"`
}

// PriceCatalogCache is persisted to <stateDir>/prices_catalog.json.
type PriceCatalogCache struct {
	Version            int                               `json:"version"`
	FetchedAt          int64                             `json:"fetched_at"`
	AttemptAt          int64                             `json:"attempt_at,omitempty"`
	Sources            []string                          `json:"sources,omitempty"`
	Models             []PriceCatalogEntry               `json:"models"`
	OpenRouterObserved map[string]OpenRouterObservedRate `json:"openrouter_observed,omitempty"`
}

func defaultPriceCatalogHTTPDo(req *http.Request) (int, []byte, error) {
	resp, err := authHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, priceCatalogMaxBytes))
	return resp.StatusCode, body, err
}

func readPriceCatalogCache(path string) (*PriceCatalogCache, bool) {
	if strings.TrimSpace(path) == "" {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var c PriceCatalogCache
	if json.Unmarshal(data, &c) != nil || c.Version != priceCatalogVersion {
		return nil, false
	}
	return &c, true
}

func writePriceCatalogCache(path string, c *PriceCatalogCache) error {
	if strings.TrimSpace(path) == "" || c == nil {
		return nil
	}
	c.Version = priceCatalogVersion
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return writeUsageStateAtomic(path, data)
}

func applyPriceCatalogCache(t *PriceTable, c *PriceCatalogCache) {
	if t == nil || c == nil {
		return
	}
	if n := len(c.Models) + len(c.OpenRouterObserved); n > 32 {
		want := len(t.Models) + n
		if cap(t.Models) < want {
			grown := make([]priceEntry, len(t.Models), want)
			copy(grown, t.Models)
			t.Models = grown
		}
		if len(t.exact) < want/2 {
			ex := make(map[priceExactKey]int, want)
			for k, v := range t.exact {
				ex[k] = v
			}
			t.exact = ex
		}
		if len(t.byKey) < want/2 {
			bk := make(map[priceExactKey]int, want)
			for k, v := range t.byKey {
				bk[k] = v
			}
			t.byKey = bk
		}
	}
	// Apply canonical entries first, then provider-scoped entries, then observed OpenRouter rates.
	for _, e := range c.Models {
		if normalizeProvider(e.Provider) != "" {
			continue
		}
		t.setModelPrice("", e.Model, e.Rates, firstNonEmptyTrimmed(e.Source, "catalog"))
		if e.LongThreshold > 0 {
			t.setLongTier("", e.Model, e.LongThreshold, e.LongRates)
		}
	}
	for _, e := range c.Models {
		np := normalizeProvider(e.Provider)
		if np == "" {
			continue
		}
		t.setModelPrice(np, e.Model, e.Rates, firstNonEmptyTrimmed(e.Source, "catalog"))
		if e.LongThreshold > 0 {
			t.setLongTier(np, e.Model, e.LongThreshold, e.LongRates)
		}
	}
	if len(c.OpenRouterObserved) > 0 {
		keys := make([]string, 0, len(c.OpenRouterObserved))
		for k := range c.OpenRouterObserved {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			obs := c.OpenRouterObserved[k]
			m := firstNonEmptyTrimmed(obs.Model, k)
			if m != "" {
				t.setModelPrice("openrouter", m, obs.Rates, "openrouter-observed")
			}
		}
	}
}

func providerNoCacheWrite(prov string) bool {
	switch normalizeProvider(prov) {
	case "google", "deepseek", "xai", "openrouter":
		return true
	default:
		return false
	}
}

func makeCatalogRates(prov string, in, out, cr, cw float64, hasCR, hasCW bool) PriceRates {
	r := PriceRates{in, out, 0, 0, 0}
	if hasCR {
		r[2] = cr
	}
	if hasCW {
		r[3] = cw
		r[4] = cw * 1.6
	} else if !providerNoCacheWrite(prov) {
		r[3] = in * 1.25
		r[4] = in * 2.0
	}
	return r
}

func validCatalogNum(v *float64) (float64, bool) {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return 0, false
	}
	return *v, true
}

func isCanonicalVariantSlug(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	if strings.HasPrefix(low, "~") {
		return true
	}
	for _, suf := range []string{":free", ":extended", ":nitro", ":floor", ":batch", ":tee"} {
		if strings.HasSuffix(low, suf) {
			return true
		}
	}
	return false
}

type modelsDevCostTier struct {
	Input      *float64 `json:"input"`
	Output     *float64 `json:"output"`
	CacheRead  *float64 `json:"cache_read"`
	CacheWrite *float64 `json:"cache_write"`
	Tier       *struct {
		Type string `json:"type"`
		Size int64  `json:"size"`
	} `json:"tier"`
}

type modelsDevCost struct {
	Input           *float64            `json:"input"`
	Output          *float64            `json:"output"`
	CacheRead       *float64            `json:"cache_read"`
	CacheWrite      *float64            `json:"cache_write"`
	Tiers           []modelsDevCostTier `json:"tiers"`
	ContextOver200k *modelsDevCostTier  `json:"context_over_200k"`
}

var modelsDevFirstPartyProviders = map[string]string{
	"anthropic":  "anthropic",
	"openai":     "openai",
	"google":     "google",
	"xai":        "xai",
	"deepseek":   "deepseek",
	"alibaba":    "alibaba",
	"dashscope":  "alibaba",
	"moonshotai": "moonshot",
	"zhipuai":    "zhipu",
	"zai":        "zhipu",
	"minimax":    "minimax",
	"mistral":    "mistral",
	"cohere":     "cohere",
	"perplexity": "perplexity",
	"meta":       "meta",
}

var modelsDevResellerProviders = map[string]string{
	"openrouter":     "openrouter",
	"groq":           "groq",
	"fireworks-ai":   "fireworks",
	"togetherai":     "together",
	"deepinfra":      "deepinfra",
	"amazon-bedrock": "amazon",
	"google-vertex":  "google",
}

func fetchModelsDevCatalog(ctx context.Context) ([]PriceCatalogEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsDevCatalogURL, nil)
	if err != nil {
		return nil, err
	}
	code, body, err := priceCatalogHTTPDo(req)
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("models.dev HTTP %d", code)
	}
	var doc map[string]struct {
		Models map[string]struct {
			Cost *modelsDevCost `json:"cost"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("models.dev decode: %w", err)
	}

	var entries []PriceCatalogEntry
	provKeys := make([]string, 0, len(doc))
	for k := range doc {
		provKeys = append(provKeys, k)
	}
	sort.Strings(provKeys)

	for _, rawProv := range provKeys {
		canonProv, isFirstParty := modelsDevFirstPartyProviders[rawProv]
		resellerProv, isReseller := modelsDevResellerProviders[rawProv]
		if !isFirstParty && !isReseller {
			continue
		}
		targetProv := canonProv
		if !isFirstParty {
			targetProv = resellerProv
		}
		models := doc[rawProv].Models
		mKeys := make([]string, 0, len(models))
		for k := range models {
			mKeys = append(mKeys, k)
		}
		sort.Strings(mKeys)

		for _, mid := range mKeys {
			c := models[mid].Cost
			if c == nil {
				continue
			}
			in, okIn := validCatalogNum(c.Input)
			out, okOut := validCatalogNum(c.Output)
			if !okIn || !okOut {
				continue
			}
			nk := normModelKey(mid)
			if nk == "" {
				continue
			}
			cr, hasCR := validCatalogNum(c.CacheRead)
			cw, hasCW := validCatalogNum(c.CacheWrite)
			rates := makeCatalogRates(targetProv, in, out, cr, cw, hasCR, hasCW)

			var longThresh int64
			var longRates PriceRates
			for _, tr := range c.Tiers {
				if tr.Tier != nil && tr.Tier.Type == "context" && tr.Tier.Size > 0 {
					tIn, ok1 := validCatalogNum(tr.Input)
					tOut, ok2 := validCatalogNum(tr.Output)
					if ok1 && ok2 {
						tCR, hasTCR := validCatalogNum(tr.CacheRead)
						tCW, hasTCW := validCatalogNum(tr.CacheWrite)
						longThresh = tr.Tier.Size
						longRates = makeCatalogRates(targetProv, tIn, tOut, tCR, tCW, hasTCR, hasTCW)
						break
					}
				}
			}
			if longThresh == 0 && c.ContextOver200k != nil {
				tIn, ok1 := validCatalogNum(c.ContextOver200k.Input)
				tOut, ok2 := validCatalogNum(c.ContextOver200k.Output)
				if ok1 && ok2 {
					tCR, hasTCR := validCatalogNum(c.ContextOver200k.CacheRead)
					tCW, hasTCW := validCatalogNum(c.ContextOver200k.CacheWrite)
					longThresh = 200000
					longRates = makeCatalogRates(targetProv, tIn, tOut, tCR, tCW, hasTCR, hasTCW)
				}
			}

			entries = append(entries, PriceCatalogEntry{
				Provider:      targetProv,
				Model:         nk,
				Rates:         rates,
				LongThreshold: longThresh,
				LongRates:     longRates,
				Source:        "models.dev",
			})
			if isFirstParty && !isCanonicalVariantSlug(mid) {
				entries = append(entries, PriceCatalogEntry{
					Model:         nk,
					Rates:         rates,
					LongThreshold: longThresh,
					LongRates:     longRates,
					Source:        "models.dev",
				})
			}
		}
	}
	return entries, nil
}

func parseOpenRouterPerTokenUSD(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, false
	}
	return f * 1e6, true
}

func openRouterFirstPartyPrefix(id string) bool {
	prefix, _, ok := strings.Cut(strings.ToLower(strings.TrimSpace(id)), "/")
	if !ok {
		return false
	}
	switch prefix {
	case "anthropic", "openai", "google", "x-ai", "deepseek", "qwen", "moonshotai", "z-ai", "minimax", "mistralai":
		return true
	default:
		return false
	}
}

func fetchOpenRouterModelsCatalog(ctx context.Context) ([]PriceCatalogEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, openRouterModelsCatalogURL, nil)
	if err != nil {
		return nil, err
	}
	code, body, err := priceCatalogHTTPDo(req)
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("openrouter models HTTP %d", code)
	}
	var doc struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing struct {
				Prompt          string `json:"prompt"`
				Completion      string `json:"completion"`
				InputCacheRead  string `json:"input_cache_read"`
				InputCacheWrite string `json:"input_cache_write"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("openrouter models decode: %w", err)
	}

	var entries []PriceCatalogEntry
	for _, m := range doc.Data {
		nk := normModelKey(m.ID)
		if nk == "" {
			continue
		}
		in, okIn := parseOpenRouterPerTokenUSD(m.Pricing.Prompt)
		out, okOut := parseOpenRouterPerTokenUSD(m.Pricing.Completion)
		if !okIn || !okOut {
			continue
		}
		cr, hasCR := parseOpenRouterPerTokenUSD(m.Pricing.InputCacheRead)
		cw, hasCW := parseOpenRouterPerTokenUSD(m.Pricing.InputCacheWrite)
		rates := makeCatalogRates("openrouter", in, out, cr, cw, hasCR, hasCW)

		entries = append(entries, PriceCatalogEntry{
			Provider: "openrouter",
			Model:    nk,
			Rates:    rates,
			Source:   "openrouter",
		})
		if openRouterFirstPartyPrefix(m.ID) && !isCanonicalVariantSlug(m.ID) {
			entries = append(entries, PriceCatalogEntry{
				Model:  nk,
				Rates:  rates,
				Source: "openrouter",
			})
		}
	}
	return entries, nil
}

func mergePriceCatalogEntries(mdEntries, orEntries []PriceCatalogEntry) []PriceCatalogEntry {
	type key struct{ prov, model string }
	byKey := map[key]PriceCatalogEntry{}
	seenCanon := map[string]bool{}

	for _, e := range mdEntries {
		nk := normModelKey(e.Model)
		if nk == "" {
			continue
		}
		np := normalizeProvider(e.Provider)
		e.Provider, e.Model = np, nk
		byKey[key{np, nk}] = e
		if np == "" {
			seenCanon[nk] = true
		}
	}
	for _, e := range orEntries {
		nk := normModelKey(e.Model)
		if nk == "" {
			continue
		}
		np := normalizeProvider(e.Provider)
		e.Provider, e.Model = np, nk
		if np == "" {
			if seenCanon[nk] {
				continue
			}
			seenCanon[nk] = true
		}
		// For provider="openrouter", live OpenRouter /api/v1/models overrides models.dev's mirror.
		if np != "" || byKey[key{np, nk}].Model == "" {
			byKey[key{np, nk}] = e
		}
	}

	keys := make([]key, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].prov != keys[j].prov {
			return keys[i].prov < keys[j].prov
		}
		return keys[i].model < keys[j].model
	})
	out := make([]PriceCatalogEntry, 0, len(keys))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	return out
}

// refreshPriceCatalog fetches live pricing catalogs and calibrates empirical
// OpenRouter rates, updating catalogPath atomically.
func refreshPriceCatalog(catalogPath, dshHome string, now int64) (*PriceCatalogCache, error) {
	if now <= 0 {
		now = time.Now().Unix()
	}
	prev, _ := readPriceCatalogCache(catalogPath)
	cat := &PriceCatalogCache{
		Version: priceCatalogVersion,
	}
	if prev != nil {
		cat.FetchedAt = prev.FetchedAt
		cat.Sources = prev.Sources
		cat.Models = prev.Models
		cat.OpenRouterObserved = prev.OpenRouterObserved
	}
	cat.AttemptAt = now

	ctx, cancel := context.WithTimeout(context.Background(), priceCatalogHTTPTO)
	defer cancel()

	var (
		mdEntries []PriceCatalogEntry
		orEntries []PriceCatalogEntry
		mdErr     error
		orErr     error
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer restoreTerminalOnPanic()
		defer wg.Done()
		mdEntries, mdErr = fetchModelsDevCatalog(ctx)
	}()
	go func() {
		defer restoreTerminalOnPanic()
		defer wg.Done()
		orEntries, orErr = fetchOpenRouterModelsCatalog(ctx)
	}()
	wg.Wait()

	var sources []string
	if mdErr == nil {
		sources = append(sources, "models.dev")
	}
	if orErr == nil {
		sources = append(sources, "openrouter")
	}
	if len(sources) > 0 {
		cat.FetchedAt = now
		cat.Sources = sources
		cat.Models = mergePriceCatalogEntries(mdEntries, orEntries)
	}

	if calibrateOpenRouterRatesFromLogs(cat, catalogPath, dshHome, now) && !contains(cat.Sources, "openrouter-observed") {
		cat.Sources = append(cat.Sources, "openrouter-observed")
	}

	if catalogPath != "" {
		if werr := writePriceCatalogCache(catalogPath, cat); werr != nil {
			return cat, werr
		}
	}
	if len(sources) == 0 {
		return cat, fmt.Errorf("price catalog refresh failed (%v; %v)", mdErr, orErr)
	}
	return cat, nil
}

var (
	priceRefreshMu     sync.Mutex
	priceRefreshActive = map[string]bool{}
)

func priceCatalogNeedsRefresh(cat *PriceCatalogCache, hasUnpriced bool, now int64) bool {
	if cat == nil {
		return true
	}
	if now-cat.AttemptAt < priceCatalogRetrySec {
		return false
	}
	if hasUnpriced {
		return true
	}
	return cat.FetchedAt == 0 || now-cat.FetchedAt >= priceCatalogTTLSec
}

func maybeRefreshPriceCatalogAsync(catalogPath, dshHome string, hasUnpriced bool, now int64) {
	if strings.TrimSpace(catalogPath) == "" {
		return
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	cat, ok := readPriceCatalogCache(catalogPath)
	if !ok {
		cat = nil
	}
	if !priceCatalogNeedsRefresh(cat, hasUnpriced, now) {
		return
	}

	priceRefreshMu.Lock()
	if priceRefreshActive[catalogPath] {
		priceRefreshMu.Unlock()
		return
	}
	priceRefreshActive[catalogPath] = true
	priceRefreshMu.Unlock()

	go func() {
		defer restoreTerminalOnPanic()
		defer func() {
			priceRefreshMu.Lock()
			delete(priceRefreshActive, catalogPath)
			priceRefreshMu.Unlock()
		}()
		_, _ = refreshPriceCatalog(catalogPath, dshHome, now)
	}()
}
