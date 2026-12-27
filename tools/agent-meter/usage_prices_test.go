package meter

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestPricesApplyToTheModelTheyName(t *testing.T) {
	t.Parallel()
	pt := defaultPriceTable()
	if err := pt.Apply("[models]\n\"acme-*\" = [7, 7, 7]\n\"acme-2\" = [9, 9, 9]\n", "user"); err != nil {
		t.Fatal(err)
	}
	u := TokenUsage{Input: 1_000_000}
	for model, want := range map[string]float64{
		"gpt-5":                    1.25,
		"gpt-5-2025-08-07":         1.25,
		"gpt-5-codex":              1.25,
		"gpt-5.1-codex-max":        1.25,
		"gpt-5.3-codex-high":       1.75,
		"o3-2025-04-16":            2,
		"claude-sonnet-4-20250514": 3,
		"claude-sonnet-4-5":        3,
		"claude-opus-4-1-20250805": 15,
		"claude-opus-4-5@20251101": 5,
		"claude-opus-4.6-thinking": 5,
		"gemini-3.1-pro-preview":   2,
		"acme-1-large":             7,
		"acme-2":                   9,
		"acme-2-latest":            9,
		"acme-2-large":             7,
		"gpt-5-mini":               -1,
		"gpt-5-nano-2025-08-07":    -1,
		"gpt-5.1-codex-mini":       -1,
		"gpt-50":                   -1,
		"o3-mini":                  -1,
		"o3-pro":                   -1,
		"gpt-4.1-mini":             -1,
		"gemini-2.5-flash-lite":    -1,
		"claude-opus-4-9":          -1,
		"anthropic.claude-sonnet-4-5-20250929-v1:0": 3,
	} {
		got, ok := pt.Estimate(model, u, PriceExtra{})
		if !ok {
			got = -1
		}
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s costs %v per million input tokens, want %v", model, got, want)
		}
	}
}

func writePrices(t *testing.T, opts UsageOptions, text string, at int64) {
	t.Helper()
	path := filepath.Join(opts.ConfigDir, "prices.toml")
	if err := os.MkdirAll(opts.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Unix(at, 0), time.Unix(at, 0)); err != nil {
		t.Fatal(err)
	}
}

func claudeLog(t *testing.T, opts UsageOptions, session string, lines ...string) {
	t.Helper()
	path := filepath.Join(opts.ClaudeDir, "projects", "p1", session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i, usage := range lines {
		fmt.Fprintf(f, `{"type":"assistant","timestamp":%q,"sessionId":%q,"requestId":"r%d","message":{"id":"%s-%d-%d","model":"claude-test-9","usage":%s}}`+"\n",
			time.Unix(storeTestNow-60, 0).UTC().Format(time.RFC3339), session, i, session, i, time.Now().UnixNano(), usage)
	}
}

func costOf(t *testing.T, what string, got *float64, want float64) {
	t.Helper()
	if got == nil || math.Abs(*got-want) > 1e-9 {
		g := "none"
		if got != nil {
			g = fmt.Sprint(*got)
		}
		t.Errorf("%s = %s, want %v", what, g, want)
	}
}

// A price added or corrected later applies to calls already counted, with
// their cache, web search and fast-mode charges; logged costs stay.
func TestNewPricesApplyToCountedUsage(t *testing.T) {
	t.Parallel()
	u, opts := storeTestTracker(t)
	claudeLog(t, opts, "s1",
		`{"input_tokens":1000000,"output_tokens":100000,"cache_creation_input_tokens":200000,"cache_creation":{"ephemeral_1h_input_tokens":100000}}`,
		`{"input_tokens":1000000,"speed":"fast","server_tool_use":{"web_search_requests":2}}`)
	pi := filepath.Join(opts.HomeDir, ".pi", "agent", "sessions", "p", "x.jsonl")
	if err := os.MkdirAll(filepath.Dir(pi), 0o755); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(storeTestNow-60, 0).UTC().Format(time.RFC3339)
	if err := os.WriteFile(pi, []byte(fmt.Sprintf(`{"type":"message","timestamp":%q,"message":{"role":"assistant","model":"claude-test-9","timestamp":%q,"usage":{"input":1000,"output":10,"cost":{"total":0.5}}}}`+"\n", stamp, stamp)), 0o644); err != nil {
		t.Fatal(err)
	}
	u.Scan(storeTestNow)
	rep := u.Query(7*86400, "agent", "", false, storeTestNow)
	if !rep.Totals.Unpriced || !slices.Contains(rep.UnpricedModels, "claude-test-9") {
		t.Fatalf("unknown model not reported: %+v", rep)
	}
	costOf(t, "total before", rep.Totals.Cost, 0.5)

	check := func(u *UsageTracker, what string, claude float64) {
		t.Helper()
		byAgent := u.Query(7*86400, "agent", "", false, storeTestNow)
		for _, r := range byAgent.Rows {
			costOf(t, what+" "+r.Key, r.Cost, map[string]float64{"claude": claude, "pi": 0.5}[r.Key])
		}
		for _, s := range u.LiveSessions(storeTestNow, "claude") {
			costOf(t, what+" session", s.Usage.Cost, claude)
			if s.Usage.Est != nil {
				t.Errorf("%s: report contains the estimate's record", what)
			}
		}
		roll := u.Rollup("h", storeTestNow)
		costOf(t, what+" rollup", QueryRollup([]UsageRollup{roll}, 7*86400, "agent", "", storeTestNow).Totals.Cost, claude+0.5)
	}
	writePrices(t, opts, "[models]\n\"claude-test-9\" = [2, 10, 0.2, 4, 8]\n", storeTestNow)
	u.Scan(storeTestNow)
	// 2 + 1 + 0.1*4 + 0.1*8 = 4.2; fast: (2*2) + 2 searches
	check(u, "priced", 4.2+4.02)
	check(newUsageTracker(opts), "priced, reloaded", 4.2+4.02)
	writePrices(t, opts, "[models]\n\"claude-test-9\" = [1, 5, 0.1, 2, 4]\n", storeTestNow+5)
	check(newUsageTracker(opts), "corrected, not scanned", 2.1+2.02)
	u.Scan(storeTestNow)
	check(u, "corrected", 2.1+2.02)
}

// usage.json files from before estimates were recorded keep their costs,
// also where new calls land in the same bucket.
func TestOldUsageRecordsKeepTheirCost(t *testing.T) {
	t.Parallel()
	_, opts := storeTestTracker(t)
	ts := int64(storeTestNow - 60)
	ts -= ts % usageBucketSec
	old := fmt.Sprintf(`{"version":3,"files":{},"seen":{},"buckets":{%q:{"ts":%d,"kind":"claude","model":"claude-test-9","repo":"unknown","usage":{"input":10,"output":1,"cache_read":0,"cache_write":0,"cost":7.5,"turns":1}}}}`,
		bucketKey(ts, "claude", "claude-test-9", "unknown"), ts)
	if err := writeUsageStateAtomic(opts.StatePath, []byte(old)); err != nil {
		t.Fatal(err)
	}
	u := newUsageTracker(opts)
	costOf(t, "old record", u.Query(7*86400, "agent", "", false, storeTestNow).Totals.Cost, 7.5)
	writePrices(t, opts, "[models]\n\"claude-test-9\" = [1, 5, 0.1]\n", storeTestNow)
	claudeLog(t, opts, "s1", `{"input_tokens":1000000}`)
	u.Scan(storeTestNow)
	costOf(t, "old and new", u.Query(7*86400, "agent", "", false, storeTestNow).Totals.Cost, 8.5)
	writePrices(t, opts, "[models]\n\"claude-test-9\" = [3, 5, 0.1]\n", storeTestNow+5)
	u.Scan(storeTestNow)
	rep := u.Query(7*86400, "agent", "", false, storeTestNow)
	costOf(t, "old and repriced", rep.Totals.Cost, 10.5)
	if rep.Totals.Turns != 2 {
		t.Errorf("turns = %d, want 2", rep.Totals.Turns)
	}
}

// Cursor rows without an ID are recognised whatever their estimate is now.
func TestCursorRowKeySurvivesNewPrices(t *testing.T) {
	t.Parallel()
	row := []byte(`{"usageEventsDisplay":[["conv", 1789999000000, "gpt-5-mini", 0, [1000000, 1000, 0, 0]]]}`)
	a, b := defaultPriceTable(), defaultPriceTable()
	if err := b.Apply("[models]\n\"gpt-5-mini\" = [0.25, 2, 0.025]\n", "user"); err != nil {
		t.Fatal(err)
	}
	ra, rb := parseCursorUsageJSONFile(row, a), parseCursorUsageJSONFile(row, b)
	if len(ra) != 1 || len(rb) != 1 || ra[0].DedupeKey != rb[0].DedupeKey {
		t.Fatalf("rows %+v and %+v, want one with the same key", ra, rb)
	}
	// Until now the key held the price of gpt-5: 1.26 dollars.
	old := "h:" + fnvKey(fmt.Sprintf("%s|%d|%s|%d|%d|%d|%d|%d#1", "conv", ra[0].TS, "gpt-5-mini", 1000000, 1000, 0, 0, 126000))
	if ra[0].OldKey != old {
		t.Errorf("old key = %s, want %s", ra[0].OldKey, old)
	}
}
