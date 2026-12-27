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
	openRouterGenCacheVersion    = 1
	openRouterGenMaxPerScan      = 25
	openRouterGenSampleMax       = 20
	openRouterGenLookupTO        = 4 * time.Second
	openRouterGenWorkers         = 4
	openRouterGenObservedDays    = 30
	openRouterGenNegTTLNotFound  = int64(3600) // 1h TTL for 404/410 expired/missing IDs
	openRouterGenNegTTLTransient = int64(300)  // 5m TTL for 5xx/transport errors & circuit breaker
	openRouterGenMaxFailures     = 1024
	openRouterGenCircuitLimit    = 3
	openRouterGenMaxScanFiles    = 50
)

// Hooks replaceable in tests.
var (
	openRouterGenerationURL = "https://openrouter.ai/api/v1/generation"
	openRouterGenInlineWait = 40 * time.Millisecond
)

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

// OpenRouterGenFailure stores a bounded negative-cache entry for a failed
// generation lookup so repeated scans do not hammer missing or failing IDs.
type OpenRouterGenFailure struct {
	Code      int   `json:"code,omitempty"`
	ExpiresAt int64 `json:"expires_at"`
}

// OpenRouterGenCache persists resolved OpenRouter generation receipts.
type OpenRouterGenCache struct {
	Version      int                             `json:"version"`
	Entries      map[string]OpenRouterGenCost    `json:"entries"`
	Failures     map[string]OpenRouterGenFailure `json:"failures,omitempty"`
	CircuitUntil int64                           `json:"circuit_until,omitempty"`
}

func openRouterGenCircuitOpen(c *OpenRouterGenCache, now int64) bool {
	if c == nil || c.CircuitUntil <= 0 {
		return false
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	if c.CircuitUntil-now > openRouterGenNegTTLTransient {
		c.CircuitUntil = now + openRouterGenNegTTLTransient
	}
	return c.CircuitUntil > now
}

func openRouterGenIsSuppressed(c *OpenRouterGenCache, id string, now int64) bool {
	if c == nil {
		return false
	}
	if _, ok := c.Entries[id]; ok {
		return true
	}
	if f, ok := c.Failures[id]; ok {
		if now <= 0 {
			now = time.Now().Unix()
		}
		if f.ExpiresAt > now {
			return true
		}
	}
	return false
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
	if decoded.Failures == nil {
		decoded.Failures = map[string]OpenRouterGenFailure{}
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
	var prunedFailures map[string]OpenRouterGenFailure
	if len(c.Failures) > 0 {
		type failItem struct {
			id string
			f  OpenRouterGenFailure
		}
		active := make([]failItem, 0, len(c.Failures))
		for id, f := range c.Failures {
			if f.ExpiresAt > now {
				active = append(active, failItem{id: id, f: f})
			}
		}
		if len(active) > openRouterGenMaxFailures {
			sort.Slice(active, func(i, j int) bool {
				if active[i].f.ExpiresAt != active[j].f.ExpiresAt {
					return active[i].f.ExpiresAt > active[j].f.ExpiresAt
				}
				return active[i].id < active[j].id
			})
			active = active[:openRouterGenMaxFailures]
		}
		if len(active) > 0 {
			prunedFailures = make(map[string]OpenRouterGenFailure, len(active))
			for _, item := range active {
				prunedFailures[item.id] = item.f
			}
		}
	}
	circuitUntil := int64(0)
	if c.CircuitUntil > now {
		circuitUntil = c.CircuitUntil
	}
	out := OpenRouterGenCache{
		Version:      openRouterGenCacheVersion,
		Entries:      pruned,
		Failures:     prunedFailures,
		CircuitUntil: circuitUntil,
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
	resolved, _ := resolveOpenRouterGenerationsWithStats(cache, reqs, maxLookups, now)
	return resolved
}

func resolveOpenRouterGenerationsWithStats(cache *OpenRouterGenCache, reqs []openRouterGenReq, maxLookups int, now int64) (int, bool) {
	if cache == nil || maxLookups <= 0 || len(reqs) == 0 {
		return 0, false
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	if openRouterGenCircuitOpen(cache, now) {
		return 0, false
	}
	if cache.Entries == nil {
		cache.Entries = map[string]OpenRouterGenCost{}
	}
	if cache.Failures == nil {
		cache.Failures = map[string]OpenRouterGenFailure{}
	}
	halfOpen := cache.CircuitUntil > 0 && cache.CircuitUntil <= now

	var todo []openRouterGenReq
	seen := map[string]bool{}
	for _, r := range reqs {
		id := strings.TrimSpace(r.id)
		if !strings.HasPrefix(id, "gen-") || seen[id] {
			continue
		}
		seen[id] = true
		if openRouterGenIsSuppressed(cache, id, now) {
			continue
		}
		todo = append(todo, openRouterGenReq{id: id, requestedModel: strings.TrimSpace(r.requestedModel)})
		if len(todo) >= maxLookups {
			break
		}
	}
	if len(todo) == 0 {
		return 0, false
	}
	creds, err := discoverOpenRouterCredentials(nil)
	if err != nil || len(creds) == 0 {
		return 0, false
	}
	token := creds[0].Token

	ctx, cancel := context.WithTimeout(context.Background(), openRouterGenLookupTO)
	defer cancel()

	var (
		nextIdx        atomic.Int64
		consecNetErr   atomic.Int64
		circuitTripped atomic.Bool
		mu             sync.Mutex
		resolved       int
		changed        bool
		wg             sync.WaitGroup
	)

	// Half-open recovery after circuit cooldown: probe one non-404 request
	// sequentially before unleashing parallel workers.
	if halfOpen {
		for len(todo) > 0 {
			item := todo[0]
			todo = todo[1:]
			rec, code, perr := fetchOpenRouterGenerationCost(ctx, token, item.id)
			if perr != nil {
				if code == http.StatusNotFound || code == http.StatusGone {
					cache.Failures[item.id] = OpenRouterGenFailure{
						Code:      code,
						ExpiresAt: now + openRouterGenNegTTLNotFound,
					}
					changed = true
					continue
				}
				if code == http.StatusTooManyRequests || code == http.StatusUnauthorized || code == http.StatusForbidden || code == 0 || code >= 500 {
					cache.CircuitUntil = now + openRouterGenNegTTLTransient
					if code != http.StatusTooManyRequests && code != http.StatusUnauthorized && code != http.StatusForbidden {
						cache.Failures[item.id] = OpenRouterGenFailure{
							Code:      code,
							ExpiresAt: now + openRouterGenNegTTLTransient,
						}
					}
					return 0, true
				}
				cache.Failures[item.id] = OpenRouterGenFailure{
					Code:      code,
					ExpiresAt: now + openRouterGenNegTTLTransient,
				}
				changed = true
				continue
			}
			rec.FetchedAt = now
			if item.requestedModel != "" && normModelKey(item.requestedModel) != normModelKey(rec.Model) {
				rec.RequestedModel = item.requestedModel
			}
			cache.Entries[item.id] = rec
			delete(cache.Failures, item.id)
			cache.CircuitUntil = 0
			resolved++
			changed = true
			break
		}
		if len(todo) == 0 {
			return resolved, changed
		}
	}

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
						circuitTripped.Store(true)
						mu.Lock()
						if cache.CircuitUntil < now+openRouterGenNegTTLTransient {
							cache.CircuitUntil = now + openRouterGenNegTTLTransient
						}
						changed = true
						mu.Unlock()
						cancel()
						return
					}
					if code == http.StatusNotFound || code == http.StatusGone {
						consecNetErr.Store(0)
						mu.Lock()
						cache.Failures[item.id] = OpenRouterGenFailure{
							Code:      code,
							ExpiresAt: now + openRouterGenNegTTLNotFound,
						}
						changed = true
						mu.Unlock()
						continue
					}
					// If another worker already tripped the circuit breaker and canceled ctx,
					// exit cleanly without polluting unaffected IDs.
					if circuitTripped.Load() && code == 0 {
						return
					}
					mu.Lock()
					cache.Failures[item.id] = OpenRouterGenFailure{
						Code:      code,
						ExpiresAt: now + openRouterGenNegTTLTransient,
					}
					changed = true
					mu.Unlock()
					if code == 0 || code >= 500 {
						if consecNetErr.Add(1) >= openRouterGenCircuitLimit || ctx.Err() == context.DeadlineExceeded {
							circuitTripped.Store(true)
							mu.Lock()
							if cache.CircuitUntil < now+openRouterGenNegTTLTransient {
								cache.CircuitUntil = now + openRouterGenNegTTLTransient
							}
							changed = true
							mu.Unlock()
							cancel()
							return
						}
					}
					continue
				}
				consecNetErr.Store(0)
				rec.FetchedAt = now
				if item.requestedModel != "" && normModelKey(item.requestedModel) != normModelKey(rec.Model) {
					rec.RequestedModel = item.requestedModel
				}
				mu.Lock()
				cache.Entries[item.id] = rec
				delete(cache.Failures, item.id)
				cache.CircuitUntil = 0
				resolved++
				changed = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return resolved, changed
}

type openRouterGenAsyncJob struct {
	done           chan struct{}
	newEntries     map[string]OpenRouterGenCost
	updatedCatalog bool
}

type openRouterGenRefreshEntry struct {
	job     *openRouterGenAsyncJob
	pending []openRouterGenReq
	now     int64
	catPath string
}

const openRouterGenPendingQueueCap = openRouterGenMaxPerScan * 8

var (
	openRouterGenRefreshMu     sync.Mutex
	openRouterGenRefreshActive = map[string]*openRouterGenRefreshEntry{}
)

func mergeOpenRouterPendingReqs(dst, incoming []openRouterGenReq) []openRouterGenReq {
	if len(incoming) == 0 {
		return dst
	}
	seen := make(map[string]bool, len(dst)+len(incoming))
	for _, r := range dst {
		seen[r.id] = true
	}
	for _, r := range incoming {
		id := strings.TrimSpace(r.id)
		if !strings.HasPrefix(id, "gen-") || seen[id] {
			continue
		}
		seen[id] = true
		dst = append(dst, openRouterGenReq{id: id, requestedModel: strings.TrimSpace(r.requestedModel)})
		if len(dst) >= openRouterGenPendingQueueCap {
			break
		}
	}
	return dst
}

// startOpenRouterGenResolveAsync deduplicates and launches OpenRouter
// generation cost lookups off Scan()'s synchronous critical path. If a refresh
// is already running for genCachePath, new IDs are merged into its pending
// queue so they are processed automatically instead of being discarded.
// Callers may briefly wait on job.done (up to openRouterGenInlineWait) or
// immediately proceed using cached receipts + observed/catalog rates.
func startOpenRouterGenResolveAsync(genCachePath, catalogPath string, reqs []openRouterGenReq, now int64) (*openRouterGenAsyncJob, bool) {
	if len(reqs) == 0 {
		return nil, false
	}
	key := strings.TrimSpace(genCachePath)
	if key == "" {
		key = "<memory>"
	}
	openRouterGenRefreshMu.Lock()
	if existing, active := openRouterGenRefreshActive[key]; active {
		existing.pending = mergeOpenRouterPendingReqs(existing.pending, reqs)
		if now > existing.now {
			existing.now = now
		}
		if existing.catPath == "" && catalogPath != "" {
			existing.catPath = catalogPath
		}
		openRouterGenRefreshMu.Unlock()
		return nil, false
	}
	job := &openRouterGenAsyncJob{done: make(chan struct{})}
	entry := &openRouterGenRefreshEntry{
		job:     job,
		now:     now,
		catPath: catalogPath,
	}
	openRouterGenRefreshActive[key] = entry
	openRouterGenRefreshMu.Unlock()

	curBatch := append([]openRouterGenReq(nil), reqs...)
	curJob := job
	curNow := now
	curCatPath := catalogPath
	go func() {
		defer restoreTerminalOnPanic()
		for {
			bgCache := readOpenRouterGenCache(genCachePath)
			resolved, changed := resolveOpenRouterGenerationsWithStats(bgCache, curBatch, openRouterGenMaxPerScan, curNow)
			if changed && genCachePath != "" {
				_ = writeOpenRouterGenCache(genCachePath, bgCache, curNow)
			}
			if resolved > 0 {
				entries := make(map[string]OpenRouterGenCost, len(curBatch))
				for _, r := range curBatch {
					if rec, ok := bgCache.Entries[r.id]; ok {
						entries[r.id] = rec
					}
				}
				curJob.newEntries = entries
				if observed := deriveOpenRouterObservedRates(bgCache, curNow); len(observed) > 0 && curCatPath != "" {
					curJob.updatedCatalog = updateCatalogObservedRates(curCatPath, observed)
				}
			}

			openRouterGenRefreshMu.Lock()
			nextNow := max(curNow, entry.now)
			var nextBatch []openRouterGenReq
			if len(entry.pending) > 0 && !openRouterGenCircuitOpen(bgCache, nextNow) {
				for _, r := range entry.pending {
					if !openRouterGenIsSuppressed(bgCache, r.id, nextNow) {
						nextBatch = append(nextBatch, r)
					}
				}
				entry.pending = nil
			}
			if len(nextBatch) > 0 {
				if len(nextBatch) > openRouterGenMaxPerScan {
					entry.pending = append([]openRouterGenReq(nil), nextBatch[openRouterGenMaxPerScan:]...)
					nextBatch = nextBatch[:openRouterGenMaxPerScan]
				}
				nextJob := &openRouterGenAsyncJob{done: make(chan struct{})}
				entry.job = nextJob
				if entry.catPath != "" {
					curCatPath = entry.catPath
				}
				openRouterGenRefreshMu.Unlock()
				close(curJob.done)
				curJob = nextJob
				curBatch = nextBatch
				curNow = nextNow
				continue
			}
			delete(openRouterGenRefreshActive, key)
			openRouterGenRefreshMu.Unlock()
			close(curJob.done)
			return
		}
	}()
	return job, true
}

func waitOpenRouterGenRefresh(genCachePath string) {
	key := strings.TrimSpace(genCachePath)
	if key == "" {
		key = "<memory>"
	}
	for {
		openRouterGenRefreshMu.Lock()
		var job *openRouterGenAsyncJob
		if entry := openRouterGenRefreshActive[key]; entry != nil {
			job = entry.job
		}
		openRouterGenRefreshMu.Unlock()
		if job == nil {
			return
		}
		<-job.done
	}
}

func waitAllOpenRouterGenRefreshes() {
	for {
		openRouterGenRefreshMu.Lock()
		var jobs []*openRouterGenAsyncJob
		for _, entry := range openRouterGenRefreshActive {
			if entry != nil && entry.job != nil {
				jobs = append(jobs, entry.job)
			}
		}
		openRouterGenRefreshMu.Unlock()
		if len(jobs) == 0 {
			return
		}
		for _, job := range jobs {
			<-job.done
		}
	}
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
	reqs := collectRecentDSHOpenRouterGenIDsAt(dshHome, openRouterGenSampleMax, now)
	if len(reqs) == 0 {
		return false
	}
	var genPath string
	if strings.TrimSpace(catalogPath) != "" {
		genPath = filepath.Join(filepath.Dir(catalogPath), "openrouter_generations.json")
	}
	genCache := readOpenRouterGenCache(genPath)
	_, changed := resolveOpenRouterGenerationsWithStats(genCache, reqs, openRouterGenSampleMax, now)
	if changed && genPath != "" {
		_ = writeOpenRouterGenCache(genPath, genCache, now)
	}
	observed := deriveOpenRouterObservedRates(genCache, now)
	if len(observed) == 0 {
		return false
	}
	cat.OpenRouterObserved = observed
	return true
}
