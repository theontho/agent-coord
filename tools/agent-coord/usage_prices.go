package main

import (
	_ "embed"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed usage_prices.toml
var defaultPricesTOML string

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

// Match returns the longest matching rates for model (applying long-prompt tier
// when prompt > threshold).
func (t *PriceTable) Match(model string, prompt int64) (PriceRates, bool) {
	nm := normModelKey(model)
	if nm == "" {
		return PriceRates{}, false
	}
	bestLen := -1
	var best PriceRates
	bestKey := ""
	for _, e := range t.Models {
		if strings.HasPrefix(nm, e.model) && len(e.model) > bestLen {
			bestLen = len(e.model)
			best = e.rates
			bestKey = e.model
		}
	}
	if bestLen < 0 {
		return PriceRates{}, false
	}
	if tier, ok := t.Long[bestKey]; ok && prompt > tier.threshold {
		return tier.rates, true
	}
	return best, true
}

// Estimate computes the estimated USD cost of u for model. Returns (0, false)
// when model is not in the price table.
func (t *PriceTable) Estimate(model string, u TokenUsage, extra PriceExtra) (float64, bool) {
	if t == nil {
		return 0, false
	}
	prompt := u.Input + u.CacheRead + u.CacheWrite
	r, ok := t.Match(model, prompt)
	if !ok {
		return 0, false
	}
	cw1h := min(max(extra.CacheWrite1h, 0), u.CacheWrite)
	cw5m := u.CacheWrite - cw1h
	usd := (float64(u.Input)*r[0] +
		float64(u.Output)*r[1] +
		float64(u.CacheRead)*r[2] +
		float64(cw5m)*r[3] +
		float64(cw1h)*r[4]) / 1e6
	if extra.USOnly {
		usd *= t.USOnly
	}
	if extra.Fast {
		usd *= t.Fast
	}
	if extra.WebSearches > 0 {
		usd += float64(extra.WebSearches) * t.WebSearchUSD
	}
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 {
		return 0, false
	}
	return usd, true
}
