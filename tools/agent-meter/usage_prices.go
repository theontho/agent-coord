package meter

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// PriceRates are USD per million tokens: [input, output, cache_read, cache_write_5m, cache_write_1h].
type PriceRates [5]float64

type longPriceTier struct {
	threshold int64
	rates     PriceRates
}

type priceEntry struct {
	provider string // "" = canonical/any provider; else normalized provider ID
	model    string
	rates    PriceRates
	from     string
}

type priceExactKey struct {
	provider string
	model    string
}

// PriceTable holds model pricing and multipliers loaded from the embedded
// usage_prices.toml, optional cached live catalog, plus an optional user override file.
type PriceTable struct {
	Models              []priceEntry
	exact               map[priceExactKey]int
	byKey               map[priceExactKey]int
	wildcards           map[string][]int
	Long                map[string]longPriceTier
	CopilotUSDPerCredit float64
	WebSearchUSD        float64
	USOnly              float64
	Fast                float64
}

// PriceExtra carries provider-specific cost modifiers (Claude 1h cache writes,
// web searches, US-only inference, fast mode).
type PriceExtra struct {
	CacheWrite1h int64
	WebSearches  int64
	USOnly       bool
	Fast         bool
}

func defaultPriceTable() *PriceTable {
	t := &PriceTable{
		exact:               map[priceExactKey]int{},
		byKey:               map[priceExactKey]int{},
		wildcards:           map[string][]int{},
		Long:                map[string]longPriceTier{},
		CopilotUSDPerCredit: 0.01,
		WebSearchUSD:        0.01,
		USOnly:              1.1,
		Fast:                2.0,
	}
	_ = t.Apply(defaultPricesTOML, "defaults")
	return t
}

func statPriceTableFiles(configDir, catalogPath string) (pricesInfo, catalogInfo os.FileInfo) {
	dir := configDir
	if dir == "" {
		dir = filepath.Dir(ConfigFile)
	}
	pricesInfo, _ = os.Stat(filepath.Join(dir, "prices.toml"))
	if catalogPath != "" {
		catalogInfo, _ = os.Stat(catalogPath)
	}
	return pricesInfo, catalogInfo
}

func loadPriceTable(configDir string) *PriceTable {
	return loadPriceTableWithCatalog(configDir, "")
}

func loadPriceTableWithCatalog(configDir, catalogPath string) *PriceTable {
	t := defaultPriceTable()
	if catalogPath != "" {
		if cat, ok := readPriceCatalogCache(catalogPath); ok {
			applyPriceCatalogCache(t, cat)
		}
	}
	if configDir == "" {
		configDir = filepath.Dir(ConfigFile)
	}
	userPath := filepath.Join(configDir, "prices.toml")
	if data, err := os.ReadFile(userPath); err == nil {
		_ = t.Apply(string(data), userPath)
	}
	return t
}

func longTierKey(provider, model string) string {
	p := normalizeProvider(provider)
	if p == "" {
		return model
	}
	return p + "|" + model
}

func (t *PriceTable) setModelPrice(provider, model string, rates PriceRates, from string) {
	nk := normModelKey(model)
	if nk == "" {
		return
	}
	np := normalizeProvider(provider)
	isExact := !strings.HasSuffix(nk, "*")
	key := priceExactKey{np, nk}
	if t.byKey == nil {
		t.byKey = make(map[priceExactKey]int, len(t.Models)+8)
		for j, e := range t.Models {
			t.byKey[priceExactKey{e.provider, e.model}] = j
		}
	}
	if j, ok := t.byKey[key]; ok && j < len(t.Models) {
		t.Models[j] = priceEntry{provider: np, model: nk, rates: rates, from: from}
		if isExact {
			if t.exact == nil {
				t.exact = map[priceExactKey]int{}
			}
			t.exact[key] = j
		}
		return
	}
	idx := len(t.Models)
	t.Models = append(t.Models, priceEntry{provider: np, model: nk, rates: rates, from: from})
	t.byKey[key] = idx
	if isExact {
		if t.exact == nil {
			t.exact = map[priceExactKey]int{}
		}
		t.exact[key] = idx
	} else {
		if t.wildcards == nil {
			t.wildcards = map[string][]int{}
		}
		t.wildcards[np] = append(t.wildcards[np], idx)
	}
}

func (t *PriceTable) setLongTier(provider, model string, threshold int64, rates PriceRates) {
	nk := normModelKey(model)
	if nk == "" || threshold <= 0 {
		return
	}
	t.Long[longTierKey(provider, nk)] = longPriceTier{threshold: threshold, rates: rates}
}

func normModelKey(m string) string {
	s := strings.ToLower(strings.TrimSpace(m))
	if i := strings.IndexByte(s, '['); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:]
	}
	for _, p := range []string{"anthropic.", "openai.", "google.", "xai.", "bedrock.", "vertex."} {
		s = strings.TrimPrefix(s, p)
	}
	return strings.ReplaceAll(s, ".", "-")
}

func parsePriceNums(v string) ([]float64, bool) {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "[") || !strings.HasSuffix(v, "]") {
		return nil, false
	}
	inner := strings.TrimSpace(v[1 : len(v)-1])
	if inner == "" {
		return nil, false
	}
	parts := strings.Split(inner, ",")
	out := make([]float64, 0, len(parts))
	for _, p := range parts {
		p = strings.ReplaceAll(strings.TrimSpace(p), "_", "")
		if p == "" {
			continue
		}
		x, err := strconv.ParseFloat(p, 64)
		if err != nil || math.IsNaN(x) || math.IsInf(x, 0) || x < 0 {
			return nil, false
		}
		out = append(out, x)
	}
	return out, len(out) > 0
}

func ratesOf(n []float64) (PriceRates, bool) {
	if len(n) < 3 || len(n) > 5 {
		return PriceRates{}, false
	}
	r := PriceRates{n[0], n[1], n[2], n[0] * 1.25, n[0] * 2.0}
	if len(n) >= 4 {
		r[3] = n[3]
	}
	if len(n) >= 5 {
		r[4] = n[4]
	}
	return r, true
}

// Apply overlays a prices.toml document onto t.
func (t *PriceTable) Apply(text, from string) error {
	sec := ""
	secProv := ""
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(stripTOMLComment(strings.TrimSuffix(raw, "\r")))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			rawSec := strings.TrimSpace(line[1 : len(line)-1])
			secProv = ""
			switch {
			case rawSec == "models" || rawSec == "long" || rawSec == "settings":
				sec = rawSec
			case strings.HasPrefix(rawSec, "providers."):
				rest := strings.TrimPrefix(rawSec, "providers.")
				if pName, ok := strings.CutSuffix(rest, ".long"); ok {
					secProv = normalizeProvider(pName)
					sec = "long"
				} else {
					secProv = normalizeProvider(rest)
					sec = "models"
				}
				if secProv == "" {
					return fmt.Errorf("%s line %d: unknown section %q", from, i+1, rawSec)
				}
			default:
				return fmt.Errorf("%s line %d: unknown section %q", from, i+1, rawSec)
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("%s line %d: want key = value", from, i+1)
		}
		k = strings.Trim(strings.TrimSpace(k), `"'`)
		v = strings.TrimSpace(v)
		switch sec {
		case "models":
			nums, ok := parsePriceNums(v)
			if !ok {
				return fmt.Errorf("%s line %d: invalid model rates", from, i+1)
			}
			r, ok := ratesOf(nums)
			if !ok {
				return fmt.Errorf("%s line %d: want 3..5 rate numbers", from, i+1)
			}
			t.setModelPrice(secProv, k, r, from)
		case "long":
			nums, ok := parsePriceNums(v)
			if !ok || len(nums) < 4 {
				return fmt.Errorf("%s line %d: invalid long tier", from, i+1)
			}
			r, ok := ratesOf(nums[1:])
			if !ok {
				return fmt.Errorf("%s line %d: invalid long tier rates", from, i+1)
			}
			t.setLongTier(secProv, k, int64(nums[0]), r)
		case "settings":
			x, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(x) || math.IsInf(x, 0) || x < 0 {
				return fmt.Errorf("%s line %d: invalid number %q", from, i+1, v)
			}
			switch k {
			case "copilot_usd_per_credit":
				t.CopilotUSDPerCredit = x
			case "web_search_usd":
				t.WebSearchUSD = x
			case "us_only":
				t.USOnly = x
			case "fast":
				t.Fast = x
			default:
				return fmt.Errorf("%s line %d: unknown setting %q", from, i+1, k)
			}
		default:
			return fmt.Errorf("%s line %d: expected [models], [long], or [settings] first", from, i+1)
		}
	}
	return nil
}

// snapshotSuffix is what may follow a listed model's name without making it a
// different model: a release date, a build tag or a reasoning effort.
var snapshotSuffix = regexp.MustCompile(`^(?:[-@:](?:20\d\d-\d\d-\d\d|\d{4,8}|v\d+(?::\d+)?|latest|preview(?:-\d\d-\d\d(?:\d\d)?)?|exp|experimental|none|minimal|low|medium|high|xhigh|max|thinking|reasoning))+$`)

// entry finds the rates for model: its own entry or that of the snapshot it
// names, else the longest "name*" entry. A sibling such as gpt-5-mini does not
// get gpt-5's price.
func (t *PriceTable) entry(model string) (priceEntry, bool) {
	return t.entryFor("", model)
}

func (t *PriceTable) entryFor(provider, model string) (priceEntry, bool) {
	nm := normModelKey(model)
	if t == nil || nm == "" {
		return priceEntry{}, false
	}
	return t.entryForNorm(normalizeProvider(provider), nm)
}

// matchSnapshotSuffix is a zero-allocation equivalent of snapshotSuffix.MatchString:
// ^(?:[-@:](?:20\d\d-\d\d-\d\d|\d{4,8}|v\d+(?::\d+)?|latest|preview(?:-\d\d-\d\d(?:\d\d)?)?|exp|experimental|none|minimal|low|medium|high|xhigh|max|thinking|reasoning))+$
func matchSnapshotSuffix(s string) bool {
	if len(s) < 2 {
		return false
	}
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	isDelim := func(b byte) bool { return b == '-' || b == '@' || b == ':' }
	i := 0
	for i < len(s) {
		if !isDelim(s[i]) {
			return false
		}
		i++
		if i >= len(s) {
			return false
		}
		rem := s[i:]
		matched := 0
		switch rem[0] {
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			// 20\d\d-\d\d-\d\d (10 chars)
			if len(rem) >= 10 && rem[0] == '2' && rem[1] == '0' &&
				isDigit(rem[2]) && isDigit(rem[3]) && rem[4] == '-' &&
				isDigit(rem[5]) && isDigit(rem[6]) && rem[7] == '-' &&
				isDigit(rem[8]) && isDigit(rem[9]) &&
				(len(rem) == 10 || isDelim(rem[10])) {
				matched = 10
				break
			}
			// \d{4,8}
			d := 0
			for d < len(rem) && d < 8 && isDigit(rem[d]) {
				d++
			}
			if d >= 4 && (d == len(rem) || isDelim(rem[d])) {
				matched = d
			}
		case 'v':
			// v\d+(?::\d+)? — check both v\d+:\d+ (when remaining suffix matches)
			// and v\d+ followed by another :suffix (e.g. -v1:2026-01-01).
			d := 1
			for d < len(rem) && isDigit(rem[d]) {
				d++
			}
			if d > 1 {
				if d < len(rem) && rem[d] == ':' {
					d2 := d + 1
					for d2 < len(rem) && isDigit(rem[d2]) {
						d2++
					}
					if d2 > d+1 {
						if d2 == len(rem) {
							return true
						}
						if isDelim(rem[d2]) && matchSnapshotSuffix(rem[d2:]) {
							return true
						}
					}
				}
				if d == len(rem) || isDelim(rem[d]) {
					matched = d
				}
			}
		case 'p':
			// preview(?:-\d\d-\d\d(?:\d\d)?)?
			if strings.HasPrefix(rem, "preview") {
				n := 7
				if len(rem) >= n+6 && rem[n] == '-' &&
					isDigit(rem[n+1]) && isDigit(rem[n+2]) && rem[n+3] == '-' &&
					isDigit(rem[n+4]) && isDigit(rem[n+5]) {
					n2 := n + 6
					if len(rem) >= n2+2 && isDigit(rem[n2]) && isDigit(rem[n2+1]) &&
						(len(rem) == n2+2 || isDelim(rem[n2+2])) {
						matched = n2 + 2
						break
					}
					if len(rem) == n2 || isDelim(rem[n2]) {
						matched = n2
						break
					}
				}
				if len(rem) == n || isDelim(rem[n]) {
					matched = n
				}
			}
		case 'e':
			if strings.HasPrefix(rem, "experimental") && (len(rem) == 12 || isDelim(rem[12])) {
				matched = 12
			} else if strings.HasPrefix(rem, "exp") && (len(rem) == 3 || isDelim(rem[3])) {
				matched = 3
			}
		case 'l':
			if strings.HasPrefix(rem, "latest") && (len(rem) == 6 || isDelim(rem[6])) {
				matched = 6
			} else if strings.HasPrefix(rem, "low") && (len(rem) == 3 || isDelim(rem[3])) {
				matched = 3
			}
		case 'm':
			if strings.HasPrefix(rem, "minimal") && (len(rem) == 7 || isDelim(rem[7])) {
				matched = 7
			} else if strings.HasPrefix(rem, "medium") && (len(rem) == 6 || isDelim(rem[6])) {
				matched = 6
			} else if strings.HasPrefix(rem, "max") && (len(rem) == 3 || isDelim(rem[3])) {
				matched = 3
			}
		case 'n':
			if strings.HasPrefix(rem, "none") && (len(rem) == 4 || isDelim(rem[4])) {
				matched = 4
			}
		case 'h':
			if strings.HasPrefix(rem, "high") && (len(rem) == 4 || isDelim(rem[4])) {
				matched = 4
			}
		case 'x':
			if strings.HasPrefix(rem, "xhigh") && (len(rem) == 5 || isDelim(rem[5])) {
				matched = 5
			}
		case 't':
			if strings.HasPrefix(rem, "thinking") && (len(rem) == 8 || isDelim(rem[8])) {
				matched = 8
			}
		case 'r':
			if strings.HasPrefix(rem, "reasoning") && (len(rem) == 9 || isDelim(rem[9])) {
				matched = 9
			}
		}
		if matched == 0 {
			return false
		}
		i += matched
	}
	return true
}

func (t *PriceTable) entryForNorm(np, nm string) (priceEntry, bool) {
	matchProvider := func(wantProv string) (priceEntry, bool) {
		if t.exact == nil && len(t.Models) > 0 {
			var best priceEntry
			bestRank := -1
			for _, e := range t.Models {
				if e.provider != wantProv {
					continue
				}
				family, wild := strings.CutSuffix(e.model, "*")
				rest, ok := strings.CutPrefix(nm, family)
				if !ok {
					continue
				}
				rank := len(family)
				if !wild {
					if rest != "" && !matchSnapshotSuffix(rest) {
						continue
					}
					rank += 1 << 20
				}
				if rank > bestRank {
					best, bestRank = e, rank
				}
			}
			return best, bestRank >= 0
		}
		if idx, ok := t.exact[priceExactKey{wantProv, nm}]; ok && idx < len(t.Models) {
			return t.Models[idx], true
		}
		// Probe candidate exact prefixes from longest to shortest at [-@:] boundaries.
		for i := len(nm) - 1; i >= 1; i-- {
			c := nm[i]
			if c != '-' && c != '@' && c != ':' {
				continue
			}
			if idx, ok := t.exact[priceExactKey{wantProv, nm[:i]}]; ok && idx < len(t.Models) {
				if matchSnapshotSuffix(nm[i:]) {
					return t.Models[idx], true
				}
			}
		}
		// Wildcard fallback: scan only the small wildcard slice for wantProv.
		var best priceEntry
		bestRank := -1
		for _, idx := range t.wildcards[wantProv] {
			if idx >= len(t.Models) {
				continue
			}
			e := t.Models[idx]
			family := e.model[:len(e.model)-1]
			if strings.HasPrefix(nm, family) && len(family) > bestRank {
				best, bestRank = e, len(family)
			}
		}
		return best, bestRank >= 0
	}
	if np != "" {
		if e, ok := matchProvider(np); ok {
			return e, true
		}
	}
	return matchProvider("")
}

func (t *PriceTable) longTierFor(provider, entryModel string) (longPriceTier, bool) {
	return t.longTierForNorm(normalizeProvider(provider), entryModel)
}

func (t *PriceTable) longTierForNorm(np, entryModel string) (longPriceTier, bool) {
	if len(t.Long) == 0 {
		return longPriceTier{}, false
	}
	if np != "" {
		if tier, ok := t.Long[np+"|"+entryModel]; ok {
			return tier, true
		}
	}
	tier, ok := t.Long[entryModel]
	return tier, ok
}

// Match returns the rates for model, those of the long-prompt tier when prompt
// is over its threshold.
func (t *PriceTable) Match(model string, prompt int64) (PriceRates, bool) {
	return t.MatchFor("", model, prompt)
}

// MatchFor resolves rates for (provider, model), falling back to canonical rates.
func (t *PriceTable) MatchFor(provider, model string, prompt int64) (PriceRates, bool) {
	e, ok := t.entryFor(provider, model)
	if !ok {
		return PriceRates{}, false
	}
	if tier, ok := t.longTierFor(provider, e.model); ok && prompt > tier.threshold {
		return tier.rates, true
	}
	return e.rates, true
}

// Estimate computes the estimated USD cost of one call. Returns (0, false)
// when model is not in the price table.
func (t *PriceTable) Estimate(model string, u TokenUsage, extra PriceExtra) (float64, bool) {
	return t.EstimateFor("", model, u, extra)
}

// EstimateFor computes the estimated USD cost of one call for (provider, model).
func (t *PriceTable) EstimateFor(provider, model string, u TokenUsage, extra PriceExtra) (float64, bool) {
	return t.partCost(t.partFor(provider, model, u, extra))
}

// EstimatePart is the calls of one model that are charged at the same rates.
// Whether a call was over the long-prompt threshold is settled when it is
// read, since only sums are kept.
type EstimatePart struct {
	Provider     string `json:"p,omitempty"`
	Model        string `json:"m"`
	Long         bool   `json:"long,omitempty"`
	USOnly       bool   `json:"us,omitempty"`
	Fast         bool   `json:"fast,omitempty"`
	Input        int64  `json:"in,omitempty"`
	Output       int64  `json:"out,omitempty"`
	CacheRead    int64  `json:"cr,omitempty"`
	CacheWrite5m int64  `json:"cw5m,omitempty"`
	CacheWrite1h int64  `json:"cw1h,omitempty"`
	WebSearches  int64  `json:"web,omitempty"`
}

// EstimatedCost records how the estimated part of a cost came about.
type EstimatedCost struct {
	Parts []EstimatePart `json:"parts"`
	// Fixed is the rest of the cost: logged by the agent, or read by a version
	// that did not record parts. A new price table does not change it.
	Fixed *float64 `json:"fixed,omitempty"`
}

func (t *PriceTable) partFor(provider, model string, u TokenUsage, extra PriceExtra) EstimatePart {
	p, _, _ := t.partForNorm(normalizeProvider(provider), normModelKey(model), model, u, extra)
	return p
}

func (t *PriceTable) partForNorm(np, nm, rawModel string, u TokenUsage, extra PriceExtra) (EstimatePart, PriceRates, bool) {
	cw1h := min(max(extra.CacheWrite1h, 0), u.CacheWrite)
	p := EstimatePart{
		Provider:     np,
		Model:        rawModel,
		USOnly:       extra.USOnly,
		Fast:         extra.Fast,
		Input:        u.Input,
		Output:       u.Output,
		CacheRead:    u.CacheRead,
		CacheWrite5m: u.CacheWrite - cw1h,
		CacheWrite1h: cw1h,
		WebSearches:  max(extra.WebSearches, 0),
	}
	if t == nil || nm == "" {
		return p, PriceRates{}, false
	}
	e, hasEntry := t.entryForNorm(np, nm)
	if !hasEntry {
		return p, PriceRates{}, false
	}
	rates := e.rates
	if tier, ok := t.longTierForNorm(np, e.model); ok && u.Input+u.CacheRead+u.CacheWrite > tier.threshold {
		p.Long = true
		rates = tier.rates
	}
	return p, rates, true
}

func (t *PriceTable) partCost(p EstimatePart) (float64, bool) {
	return t.partCostWithFallback(p, "")
}

func (t *PriceTable) calcPartCost(r PriceRates, p EstimatePart) (float64, bool) {
	usd := (float64(p.Input)*r[0] +
		float64(p.Output)*r[1] +
		float64(p.CacheRead)*r[2] +
		float64(p.CacheWrite5m)*r[3] +
		float64(p.CacheWrite1h)*r[4]) / 1e6
	if p.USOnly {
		usd *= t.USOnly
	}
	if p.Fast {
		usd *= t.Fast
	}
	usd += float64(p.WebSearches) * t.WebSearchUSD
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 {
		return 0, false
	}
	return usd, true
}

func (t *PriceTable) partCostWithFallback(p EstimatePart, fallbackProvider string) (float64, bool) {
	prov := p.Provider
	if prov == "" {
		prov = fallbackProvider
	}
	e, ok := t.entryFor(prov, p.Model)
	if !ok {
		return 0, false
	}
	r := e.rates
	if tier, ok := t.longTierFor(prov, e.model); ok && p.Long {
		r = tier.rates
	}
	return t.calcPartCost(r, p)
}

// setEstimate sets the cost of one call whose log has none. The call is
// recorded also when the table lacks the model, so that a price added later
// applies to it.
func (t *PriceTable) setEstimate(us *TokenUsage, model string, extra PriceExtra) {
	t.setEstimateWithProvider(us, "", model, extra)
}

func (t *PriceTable) setEstimateWithProvider(us *TokenUsage, provider, model string, extra PriceExtra) {
	if t == nil {
		return
	}
	nm := normModelKey(model)
	if nm == "" {
		return
	}
	np := normalizeProvider(provider)
	p, rates, hasEntry := t.partForNorm(np, nm, model, *us, extra)
	// Allocate EstimatedCost and its 1-element Parts backing array together.
	var block struct {
		est  EstimatedCost
		part [1]EstimatePart
	}
	block.part[0] = p
	block.est.Parts = block.part[:]
	us.Est = &block.est
	if hasEntry {
		if c, ok := t.calcPartCost(rates, p); ok {
			us.Cost = &c
		}
	}
}

func cloneEstimatedCost(src *EstimatedCost) *EstimatedCost {
	if src == nil {
		return nil
	}
	cp := &EstimatedCost{
		Parts: append([]EstimatePart(nil), src.Parts...),
	}
	if src.Fixed != nil {
		v := *src.Fixed
		cp.Fixed = &v
	}
	return cp
}

func cloneTokenUsageWithEst(src TokenUsage) TokenUsage {
	if src.Cost != nil {
		v := *src.Cost
		src.Cost = &v
	}
	src.Est = cloneEstimatedCost(src.Est)
	return src
}

// addOwned adds o into u, mutating u.Est and u.Cost in place. Caller must
// ensure u does not share u.Est or u.Cost with any other TokenUsage copy;
// if takeEst is true, o.Est and o.Cost may be transferred directly when u
// does not already hold them.
func (u *TokenUsage) addOwned(o TokenUsage, takeEst bool) {
	u.Input += o.Input
	u.Output += o.Output
	u.CacheRead += o.CacheRead
	u.CacheWrite += o.CacheWrite
	u.Reasoning += o.Reasoning
	u.Turns += o.Turns

	if u.Est == nil && o.Est == nil {
		if o.Cost != nil {
			if u.Cost == nil {
				if takeEst {
					u.Cost = o.Cost
				} else {
					v := *o.Cost
					u.Cost = &v
				}
			} else {
				*u.Cost += *o.Cost
			}
		}
		return
	}

	if u.Est == nil {
		// o.Est != nil; preserve any pre-existing u.Cost as Fixed.
		var fixed *float64
		if u.Cost != nil {
			v := *u.Cost
			fixed = &v
		}
		if takeEst {
			u.Est = o.Est
		} else {
			u.Est = cloneEstimatedCost(o.Est)
		}
		if fixed != nil {
			if u.Est.Fixed == nil {
				u.Est.Fixed = fixed
			} else {
				*u.Est.Fixed += *fixed
			}
		}
	} else if o.Est == nil {
		if o.Cost != nil {
			if u.Est.Fixed == nil {
				v := *o.Cost
				u.Est.Fixed = &v
			} else {
				*u.Est.Fixed += *o.Cost
			}
		}
	} else {
		if o.Est.Fixed != nil {
			if u.Est.Fixed == nil {
				v := *o.Est.Fixed
				u.Est.Fixed = &v
			} else {
				*u.Est.Fixed += *o.Est.Fixed
			}
		}
	parts:
		for _, p := range o.Est.Parts {
			for i := range u.Est.Parts {
				q := &u.Est.Parts[i]
				if q.Provider == p.Provider && q.Model == p.Model && q.Long == p.Long && q.USOnly == p.USOnly && q.Fast == p.Fast {
					q.Input += p.Input
					q.Output += p.Output
					q.CacheRead += p.CacheRead
					q.CacheWrite5m += p.CacheWrite5m
					q.CacheWrite1h += p.CacheWrite1h
					q.WebSearches += p.WebSearches
					continue parts
				}
			}
			u.Est.Parts = append(u.Est.Parts, p)
		}
	}

	if o.Cost != nil {
		if u.Cost == nil {
			if takeEst {
				u.Cost = o.Cost
			} else {
				v := *o.Cost
				u.Cost = &v
			}
		} else {
			*u.Cost += *o.Cost
		}
	}
}

func addCosts(a, b *float64) *float64 {
	if a == nil {
		a, b = b, a
	}
	if a == nil {
		return nil
	}
	sum := *a
	if b != nil {
		sum += *b
	}
	return &sum
}

// addEstimates returns the record for a and b together.
func addEstimates(a, b TokenUsage) *EstimatedCost {
	out := &EstimatedCost{}
	for _, u := range []TokenUsage{a, b} {
		if u.Est == nil {
			out.Fixed = addCosts(out.Fixed, u.Cost)
			continue
		}
		out.Fixed = addCosts(out.Fixed, u.Est.Fixed)
	parts:
		for _, p := range u.Est.Parts {
			for i := range out.Parts {
				q := &out.Parts[i]
				if q.Provider == p.Provider && q.Model == p.Model && q.Long == p.Long && q.USOnly == p.USOnly && q.Fast == p.Fast {
					q.Input += p.Input
					q.Output += p.Output
					q.CacheRead += p.CacheRead
					q.CacheWrite5m += p.CacheWrite5m
					q.CacheWrite1h += p.CacheWrite1h
					q.WebSearches += p.WebSearches
					continue parts
				}
			}
			out.Parts = append(out.Parts, p)
		}
	}
	return out
}

// repriceWithProvider sets us.Cost from the table. Usage without a record
// keeps its cost.
func (t *PriceTable) repriceWithProvider(us *TokenUsage, fallbackProvider string) {
	if us.Est == nil {
		return
	}
	cost := addCosts(us.Est.Fixed, nil)
	for _, p := range us.Est.Parts {
		if c, ok := t.partCostWithFallback(p, fallbackProvider); ok {
			cost = addCosts(cost, &c)
		}
	}
	us.Cost = cost
}

// id identifies the table's contents.
func (t *PriceTable) id() string {
	models := slices.Clone(t.Models)
	for i := range models {
		models[i].from = ""
	}
	slices.SortFunc(models, func(a, b priceEntry) int {
		if c := strings.Compare(a.provider, b.provider); c != 0 {
			return c
		}
		return strings.Compare(a.model, b.model)
	})
	sum := sha256.Sum256(fmt.Append(nil, models, t.Long, t.WebSearchUSD, t.USOnly, t.Fast))
	return hex.EncodeToString(sum[:8])
}

// refreshPricesLocked rereads prices.toml and prices_catalog.json if either
// changed and brings every estimate made with another table up to date.
func (u *UsageTracker) refreshPricesLocked() {
	if u.prices == nil {
		return
	}
	dir := u.opts.ConfigDir
	if dir == "" {
		dir = filepath.Dir(ConfigFile)
	}
	info, _ := os.Stat(filepath.Join(dir, "prices.toml"))
	var catInfo os.FileInfo
	if u.opts.CatalogPath != "" {
		catInfo, _ = os.Stat(u.opts.CatalogPath)
	}
	if u.pricesID == "" || !sameUsageFile(info, u.pricesInfo) || !sameUsageFile(catInfo, u.catalogInfo) {
		u.prices = loadPriceTableWithCatalog(u.opts.ConfigDir, u.opts.CatalogPath)
		u.pricesInfo = info
		u.catalogInfo = catInfo
		u.pricesID = u.prices.id()
	}
	if u.state.Prices == u.pricesID {
		return
	}
	// Prices changed: ensure any lazy cold buckets are loaded so they get repriced too.
	u.ensureColdLoadedLocked()
	for _, b := range u.state.Buckets {
		if b != nil {
			u.prices.repriceWithProvider(&b.Usage, b.Provider)
		}
	}
	for _, tf := range u.state.Files {
		if tf != nil {
			u.prices.repriceWithProvider(&tf.Ctx.Sum, tf.Ctx.Provider)
		}
	}
	u.state.Prices = u.pricesID
	u.dirty = true
	u.bumpStateRevLocked()
	if u.coldCutoff > 0 {
		u.coldDirty = true
		u.coldRollup.valid = false
	}
}

type cachedPriceTableIDEntry struct {
	configDir   string
	catalogPath string
	pricesInfo  os.FileInfo
	catalogInfo os.FileInfo
	id          string
}

var (
	priceTableIDMu    sync.Mutex
	priceTableIDCache cachedPriceTableIDEntry
)

func currentPriceTableID(configDir, catalogPath string) string {
	dir := configDir
	if dir == "" {
		dir = filepath.Dir(ConfigFile)
	}
	pricesInfo, catalogInfo := statPriceTableFiles(dir, catalogPath)
	priceTableIDMu.Lock()
	if priceTableIDCache.id != "" &&
		priceTableIDCache.configDir == dir &&
		priceTableIDCache.catalogPath == catalogPath &&
		sameUsageFile(pricesInfo, priceTableIDCache.pricesInfo) &&
		sameUsageFile(catalogInfo, priceTableIDCache.catalogInfo) {
		id := priceTableIDCache.id
		priceTableIDMu.Unlock()
		return id
	}
	priceTableIDMu.Unlock()

	id := loadPriceTableWithCatalog(dir, catalogPath).id()
	priceTableIDMu.Lock()
	priceTableIDCache = cachedPriceTableIDEntry{
		configDir:   dir,
		catalogPath: catalogPath,
		pricesInfo:  pricesInfo,
		catalogInfo: catalogInfo,
		id:          id,
	}
	priceTableIDMu.Unlock()
	return id
}
