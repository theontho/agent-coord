package main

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
)

// PriceRates are USD per million tokens: [input, output, cache_read, cache_write_5m, cache_write_1h].
type PriceRates [5]float64

type longPriceTier struct {
	threshold int64
	rates     PriceRates
}

type priceEntry struct {
	model string
	rates PriceRates
	from  string
}

// PriceTable holds model pricing and multipliers loaded from the embedded
// usage_prices.toml plus an optional user override file.
type PriceTable struct {
	Models              []priceEntry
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
		Long:                map[string]longPriceTier{},
		CopilotUSDPerCredit: 0.01,
		WebSearchUSD:        0.01,
		USOnly:              1.1,
		Fast:                2.0,
	}
	_ = t.Apply(defaultPricesTOML, "defaults")
	return t
}

func loadPriceTable(configDir string) *PriceTable {
	t := defaultPriceTable()
	if configDir == "" {
		configDir = filepath.Dir(ConfigFile)
	}
	userPath := filepath.Join(configDir, "prices.toml")
	if data, err := os.ReadFile(userPath); err == nil {
		_ = t.Apply(string(data), userPath)
	}
	return t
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
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(stripTOMLComment(strings.TrimSuffix(raw, "\r")))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec = strings.TrimSpace(line[1 : len(line)-1])
			if sec != "models" && sec != "long" && sec != "settings" {
				return fmt.Errorf("%s line %d: unknown section %q", from, i+1, sec)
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
			nk := normModelKey(k)
			replaced := false
			for j := range t.Models {
				if t.Models[j].model == nk {
					t.Models[j] = priceEntry{nk, r, from}
					replaced = true
					break
				}
			}
			if !replaced {
				t.Models = append(t.Models, priceEntry{nk, r, from})
			}
		case "long":
			nums, ok := parsePriceNums(v)
			if !ok || len(nums) < 4 {
				return fmt.Errorf("%s line %d: invalid long tier", from, i+1)
			}
			r, ok := ratesOf(nums[1:])
			if !ok {
				return fmt.Errorf("%s line %d: invalid long tier rates", from, i+1)
			}
			t.Long[normModelKey(k)] = longPriceTier{threshold: int64(nums[0]), rates: r}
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
	nm := normModelKey(model)
	if t == nil || nm == "" {
		return priceEntry{}, false
	}
	var best priceEntry
	bestRank := -1
	for _, e := range t.Models {
		family, wild := strings.CutSuffix(e.model, "*")
		rest, ok := strings.CutPrefix(nm, family)
		if !ok {
			continue
		}
		rank := len(family)
		if !wild {
			if rest != "" && !snapshotSuffix.MatchString(rest) {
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

// Match returns the rates for model, those of the long-prompt tier when prompt
// is over its threshold.
func (t *PriceTable) Match(model string, prompt int64) (PriceRates, bool) {
	e, ok := t.entry(model)
	if !ok {
		return PriceRates{}, false
	}
	if tier, ok := t.Long[e.model]; ok && prompt > tier.threshold {
		return tier.rates, true
	}
	return e.rates, true
}

// Estimate computes the estimated USD cost of one call. Returns (0, false)
// when model is not in the price table.
func (t *PriceTable) Estimate(model string, u TokenUsage, extra PriceExtra) (float64, bool) {
	return t.partCost(t.part(model, u, extra))
}

// EstimatePart is the calls of one model that are charged at the same rates.
// Whether a call was over the long-prompt threshold is settled when it is
// read, since only sums are kept.
type EstimatePart struct {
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

func (t *PriceTable) part(model string, u TokenUsage, extra PriceExtra) EstimatePart {
	cw1h := min(max(extra.CacheWrite1h, 0), u.CacheWrite)
	p := EstimatePart{Model: model, USOnly: extra.USOnly, Fast: extra.Fast, Input: u.Input, Output: u.Output,
		CacheRead: u.CacheRead, CacheWrite5m: u.CacheWrite - cw1h, CacheWrite1h: cw1h, WebSearches: max(extra.WebSearches, 0)}
	if e, ok := t.entry(model); ok {
		tier, ok := t.Long[e.model]
		p.Long = ok && u.Input+u.CacheRead+u.CacheWrite > tier.threshold
	}
	return p
}

func (t *PriceTable) partCost(p EstimatePart) (float64, bool) {
	e, ok := t.entry(p.Model)
	if !ok {
		return 0, false
	}
	r := e.rates
	if tier, ok := t.Long[e.model]; ok && p.Long {
		r = tier.rates
	}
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

// setEstimate sets the cost of one call whose log has none. The call is
// recorded also when the table lacks the model, so that a price added later
// applies to it.
func (t *PriceTable) setEstimate(us *TokenUsage, model string, extra PriceExtra) {
	if t == nil || normModelKey(model) == "" {
		return
	}
	p := t.part(model, *us, extra)
	us.Est = &EstimatedCost{Parts: []EstimatePart{p}}
	if c, ok := t.partCost(p); ok {
		us.Cost = &c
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
				if q.Model == p.Model && q.Long == p.Long && q.USOnly == p.USOnly && q.Fast == p.Fast {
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

// reprice sets us.Cost from the table. Usage without a record keeps its cost.
func (t *PriceTable) reprice(us *TokenUsage) {
	if us.Est == nil {
		return
	}
	cost := addCosts(us.Est.Fixed, nil)
	for _, p := range us.Est.Parts {
		if c, ok := t.partCost(p); ok {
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
	slices.SortFunc(models, func(a, b priceEntry) int { return strings.Compare(a.model, b.model) })
	sum := sha256.Sum256(fmt.Append(nil, models, t.Long, t.WebSearchUSD, t.USOnly, t.Fast))
	return hex.EncodeToString(sum[:8])
}

// refreshPricesLocked rereads prices.toml if it changed and brings every
// estimate made with another table up to date.
func (u *UsageTracker) refreshPricesLocked() {
	if u.prices == nil {
		return
	}
	dir := u.opts.ConfigDir
	if dir == "" {
		dir = filepath.Dir(ConfigFile)
	}
	info, _ := os.Stat(filepath.Join(dir, "prices.toml"))
	if u.pricesID == "" || !sameUsageFile(info, u.pricesInfo) {
		u.prices, u.pricesInfo = loadPriceTable(u.opts.ConfigDir), info
		u.pricesID = u.prices.id()
	}
	if u.state.Prices == u.pricesID {
		return
	}
	for _, b := range u.state.Buckets {
		u.prices.reprice(&b.Usage)
	}
	for _, tf := range u.state.Files {
		u.prices.reprice(&tf.Ctx.Sum)
	}
	u.state.Prices = u.pricesID
	u.dirty = true
}
