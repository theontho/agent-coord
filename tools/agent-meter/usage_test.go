package meter

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPriceTableDefaultsOverridesAndLongTier(t *testing.T) {
	t.Parallel()
	pt := defaultPriceTable()
	u := TokenUsage{Input: 1_000_000, Output: 100_000, CacheRead: 500_000, CacheWrite: 200_000}
	// claude-opus-5-5: [4.0, 20.0, 0.20, 5.0, 8.0]
	// 4.0 + 2.0 + 0.1 + 0.1*5.0 (5m) + 0.1*8.0 (1h) = 7.40; + 2 web searches ($0.02) = 7.42
	cost, ok := pt.Estimate("anthropic.claude-opus-5.5[1m]", u, PriceExtra{CacheWrite1h: 100_000, WebSearches: 2})
	if !ok || math.Abs(cost-7.42) > 1e-6 {
		t.Fatalf("opus estimate: cost=%v ok=%v, want 7.42", cost, ok)
	}
	// Fast + US-only multipliers.
	fastCost, ok := pt.Estimate("claude-opus-5-5", TokenUsage{Input: 1_000_000}, PriceExtra{Fast: true, USOnly: true})
	if !ok || math.Abs(fastCost-4.0*2.0*1.1) > 1e-6 {
		t.Fatalf("fast+us estimate: %v", fastCost)
	}
	// Long-prompt tier for claude-haiku-5-5 (>100k prompt -> $0.50/M input instead of $0.10/M).
	shortH, ok := pt.Estimate("claude-haiku-5-5", TokenUsage{Input: 50_000}, PriceExtra{})
	longH, ok2 := pt.Estimate("claude-haiku-5-5", TokenUsage{Input: 200_000}, PriceExtra{})
	if !ok || !ok2 || math.Abs(shortH-0.005) > 1e-6 || math.Abs(longH-0.10) > 1e-6 {
		t.Fatalf("haiku tiers: short=%v long=%v", shortH, longH)
	}
	// Unknown model returns ok=false.
	if _, ok := pt.Estimate("mystery-model-99", u, PriceExtra{}); ok {
		t.Fatal("unknown model should not be priced")
	}
	// User override.
	if err := pt.Apply("[models]\n\"mystery-model-99\" = [1.0, 2.0, 0.1]\n", "user"); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	mc, ok := pt.Estimate("mystery-model-99", TokenUsage{Input: 1_000_000, Output: 1_000_000}, PriceExtra{})
	if !ok || math.Abs(mc-3.0) > 1e-6 {
		t.Fatalf("override estimate: %v ok=%v", mc, ok)
	}
}

func TestAllSevenAgentParsersAndIncrementalTracking(t *testing.T) {
	root := t.TempDir()
	now := int64(1797200000) // fixed timestamp
	tsISO := "2026-12-13T21:00:00Z"

	mustWrite := func(rel, body string) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Claude (with duplicate streaming lines deduplicated by message.id/requestId)
	claudeLine := `{"type":"assistant","sessionId":"cs1","cwd":"/src/repo-a","gitBranch":"main","timestamp":"` + tsISO + `","requestId":"r1","message":{"id":"m1","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":500,"cache_read_input_tokens":2000,"cache_creation_input_tokens":300}}}`
	mustWrite(".claude/projects/repo-a/cs1.jsonl", claudeLine+"\n"+claudeLine+"\n")

	// 2. Codex (cumulative diffing + rate_limits extraction)
	codexLines := strings.Join([]string{
		`{"type":"session_meta","timestamp":"` + tsISO + `","payload":{"id":"cx1","cwd":"/src/repo-b","git":{"branch":"dev"}}}`,
		`{"type":"turn_context","timestamp":"` + tsISO + `","payload":{"model":"gpt-6.1-sol","cwd":"/src/repo-b"}}`,
		`{"type":"event_msg","timestamp":"` + tsISO + `","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1200,"cached_input_tokens":200,"output_tokens":300,"reasoning_output_tokens":50,"cache_write_input_tokens":0}},"rate_limits":{"plan_type":"prolite","primary":{"used_percent":25.0,"window_minutes":300,"resets_at":1797210000}}}}`,
		`{"type":"event_msg","timestamp":"` + tsISO + `","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1700,"cached_input_tokens":300,"output_tokens":400,"reasoning_output_tokens":50,"cache_write_input_tokens":0}}}}`,
	}, "\n") + "\n"
	mustWrite(".codex/sessions/2026/12/13/rollout-cx1.jsonl", codexLines)

	// 3. Agy (step_index monotonic dedup)
	agyStep := `{"source":"MODEL","step_index":1,"model":"gemini-4-neon","created_at":"` + tsISO + `","input_tokens":800,"cache_read_tokens":400,"output_tokens":200,"thinking_tokens":80}`
	mustWrite(".gemini/antigravity-cli/brain/conv-1/.system_generated/logs/transcript_full.jsonl", agyStep+"\n"+agyStep+"\n")

	// 4. Grok (events.jsonl + usage.json with costUsdTicks + percent-encoded cwd)
	mustWrite(".grok/sessions/%2Fsrc%2Frepo-grok/g1/events.jsonl",
		`{"type":"turn_started","session_id":"g1","model_id":"grok-4"}`+"\n"+
			`{"type":"turn_ended"}`+"\n")
	mustWrite(".grok/sessions/%2Fsrc%2Frepo-grok/g1/usage.json",
		`{"sessionId":"g1","turns":[{"turnNumber":1,"primaryModelId":"grok-4","endedAt":"`+tsISO+`","inputTokens":600,"cachedReadTokens":100,"cacheCreationTokens":0,"outputTokens":250,"reasoningTokens":40,"costUsdTicks":500000000}]}`)

	// 5. Copilot (sequence dedup + totalNanoAiu credits + quotaSnapshots)
	copilotLines := strings.Join([]string{
		`{"type":"session.start","timestamp":"` + tsISO + `","data":{"sessionId":"cp1","context":{"cwd":"/src/repo-cp","branch":"feat"}}}`,
		`{"type":"session.usage_record","timestamp":"` + tsISO + `","data":{"usage":{"model":"claude-sonnet-5-5","accounting":{"sequence":1},"inputTokens":900,"cacheReadTokens":400,"cacheWriteTokens":0,"outputTokens":150,"copilotUsage":{"totalNanoAiu":2000000000}},"quotaSnapshots":{"premium_interactions":{"isUnlimitedEntitlement":false,"remainingPercentage":82.5,"resetDate":"2027-01-01T00:00:00Z"}}}}`,
		`{"type":"session.usage_record","timestamp":"` + tsISO + `","data":{"usage":{"model":"claude-sonnet-5-5","accounting":{"sequence":1},"inputTokens":900,"cacheReadTokens":400,"cacheWriteTokens":0,"outputTokens":150}}}`,
	}, "\n") + "\n"
	mustWrite(".copilot/session-state/cp1/events.jsonl", copilotLines)

	// 6. Pi (native cost + subagent session linking; remote-* mirror under .omp is skipped)
	piLines := strings.Join([]string{
		`{"type":"session","id":"pi1","cwd":"/src/repo-pi"}`,
		`{"type":"message","timestamp":"` + tsISO + `","message":{"role":"assistant","model":"claude-sonnet-5-5","stopReason":"stop","usage":{"input":700,"cacheRead":100,"cacheWrite":50,"output":220,"reasoning":0,"cost":{"total":0.0123}}}}`,
	}, "\n") + "\n"
	mustWrite(".pi/agent/sessions/repo-pi/2026-12-13_pi1.jsonl", piLines)
	mustWrite(".omp/agent/sessions/remote-other/--home-x--/2026-12-13_remote1.jsonl", piLines)

	// 7. OpenCode (fake sqlite3RunFn for 2.x schema)
	ocDB := mustWrite(".local/share/opencode/opencode.db", "fake-sqlite-bytes")
	setConst(t, &sqlite3RunFn, func(dbPath, sql string) ([]byte, error) {
		if dbPath != ocDB {
			return nil, os.ErrNotExist
		}
		if strings.Contains(sql, "sqlite_master") {
			return []byte("session_message\x1fid\x1esession_message\x1fsession_id\x1esession_message\x1ftime_created\x1esession_message\x1fdata\x1esession_message\x1ftype\x1esession_v2\x1fid\x1esession_v2\x1fdirectory\x1esession_v2\x1ftitle\x1e"), nil
		}
		// 'M', id, session_id, cwd, title, completed_ms, model, in, out, reason, cache_r, cache_w, cost
		return []byte("M\x1fmsg1\x1foc-s1\x1f/src/repo-oc\x1fMy Session\x1f1797195600000\x1fgpt-6.1-sol\x1f500\x1f100\x1f40\x1f200\x1f0\x1f0.05\x1fopencode-go\x1e"), nil
	})

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath:   statePath,
		HomeDir:     root,
		OpenCodeDir: filepath.Join(root, ".local", "share", "opencode"),
		ConfigDir:   filepath.Join(root, "config"),
	})
	tr.Scan(now)

	rep := tr.Query(7*86400, "agent", "", true, now)
	byKey := map[string]UsageRow{}
	for _, r := range rep.Rows {
		byKey[r.Key] = r
	}
	for _, kind := range []string{"claude", "codex", "agy", "grok", "copilot", "pi", "opencode"} {
		if _, ok := byKey[kind]; !ok {
			t.Fatalf("missing agent %q in report rows: %+v", kind, rep.Rows)
		}
	}
	// Verify exact normalized token counts per agent.
	assertEq(t, byKey["claude"].Input, int64(1000)) // deduped!
	assertEq(t, byKey["claude"].Output, int64(500))
	assertEq(t, byKey["claude"].CacheRead, int64(2000))
	assertEq(t, byKey["claude"].CacheWrite, int64(300))

	// Codex: tot went (1200,200,300) -> (1700,300,400); fresh input = (1200-200) + (500-100) = 1400.
	assertEq(t, byKey["codex"].Input, int64(1400))
	assertEq(t, byKey["codex"].CacheRead, int64(300))
	assertEq(t, byKey["codex"].Output, int64(400))
	assertEq(t, byKey["codex"].Turns, int64(2))

	// Agy: deduped by step_index.
	assertEq(t, byKey["agy"].Input, int64(800))
	assertEq(t, byKey["agy"].Reasoning, int64(80))

	// Grok: inputTokens(600) - cachedReadTokens(100) = 500 fresh, cost = 5e8/1e10 = $0.05.
	assertEq(t, byKey["grok"].Input, int64(500))
	assertEq(t, byKey["grok"].CacheRead, int64(100))
	if byKey["grok"].Cost == nil || math.Abs(*byKey["grok"].Cost-0.05) > 1e-6 {
		t.Fatalf("grok cost: %v", byKey["grok"].Cost)
	}

	// Copilot: deduped sequence 1, fresh input = 900 - 400 = 500, cost = 2 credits * $0.01 = $0.02.
	assertEq(t, byKey["copilot"].Input, int64(500))
	if byKey["copilot"].Cost == nil || math.Abs(*byKey["copilot"].Cost-0.02) > 1e-6 {
		t.Fatalf("copilot cost: %v", byKey["copilot"].Cost)
	}

	// Pi: native cost $0.0123.
	assertEq(t, byKey["pi"].Input, int64(700))
	if byKey["pi"].Cost == nil || math.Abs(*byKey["pi"].Cost-0.0123) > 1e-6 {
		t.Fatalf("pi cost: %v", byKey["pi"].Cost)
	}

	// OpenCode: output(100) + reasoning(40) = 140, cost $0.05.
	assertEq(t, byKey["opencode"].Input, int64(500))
	assertEq(t, byKey["opencode"].Output, int64(140))
	assertEq(t, byKey["opencode"].Reasoning, int64(40))

	// Local limits captured from Codex and Copilot logs.
	limits := tr.LocalLimits()
	if lim, ok := limits["codex|5h"]; !ok || lim.UsedPct != 25.0 || lim.Plan != "prolite" {
		t.Fatalf("codex local limit: %+v", limits)
	}
	if lim, ok := limits["copilot|premium_interactions"]; !ok || lim.RemPct != 82.5 {
		t.Fatalf("copilot local limit: %+v", limits)
	}

	// Reload from disk and rescan with no changes: totals must stay identical (idempotent).
	tr2 := newUsageTracker(UsageOptions{
		StatePath:   statePath,
		HomeDir:     root,
		OpenCodeDir: filepath.Join(root, ".local", "share", "opencode"),
		ConfigDir:   filepath.Join(root, "config"),
	})
	tr2.Scan(now + 60)
	rep2 := tr2.Query(7*86400, "agent", "", false, now+60)
	assertEq(t, rep2.Totals.Total, rep.Totals.Total)

	// Append a new Agy step (step_index 2) and rescan: only the delta is added.
	agyPath := filepath.Join(root, ".gemini/antigravity-cli/brain/conv-1/.system_generated/logs/transcript_full.jsonl")
	f, err := os.OpenFile(agyPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"source":"MODEL","step_index":2,"model":"gemini-4-neon","created_at":"` + tsISO + `","input_tokens":200,"cache_read_tokens":0,"output_tokens":100,"thinking_tokens":0}` + "\n")
	_ = f.Close()
	tr2.Scan(now + 120)
	rep3 := tr2.Query(7*86400, "agent", "agy", false, now+120)
	assertEq(t, len(rep3.Rows), 1)
	assertEq(t, rep3.Rows[0].Input, int64(1000)) // 800 + 200
	assertEq(t, rep3.Rows[0].Output, int64(300)) // 200 + 100

	// Test grouping by repo and by day.
	byRepo := tr2.Query(7*86400, "repo", "", false, now+120)
	if len(byRepo.Rows) < 5 {
		t.Fatalf("expected >=5 repos, got %+v", byRepo.Rows)
	}
	byDay := tr2.Query(7*86400, "day", "", false, now+120)
	if len(byDay.Rows) == 0 || byDay.Rows[0].Total != rep2.Totals.Total+300 {
		t.Fatalf("byDay mismatch: %+v", byDay.Rows)
	}

	// Verify JSON marshalling works cleanly.
	if _, err := json.Marshal(rep3); err != nil {
		t.Fatalf("marshal report: %v", err)
	}
}

func TestParseJSONFilteredMatchesStdlibAndSkipsHugeFields(t *testing.T) {
	t.Parallel()
	hugeBlob := strings.Repeat(`quote \" and \\ and \\\" and [1,2,{\"a\":\"b\"}] `, 500)
	sample := `{"type":"assistant","sessionId":"s-1","cwd":"/tmp/a\"b","big_ignored":"` + hugeBlob + `","nested_ignored":{"arr":[1,true,null,-3.5e2,{"deep":"x"}]},"message":{"id":"m1","content":[{"type":"text","text":"` + hugeBlob + `"}],"model":"claude-opus-5","usage":{"input_tokens":123,"output_tokens":45,"cache_read_input_tokens":67890,"speed":"fast"}}}`
	if !json.Valid([]byte(sample)) {
		t.Fatal("test fixture sample is not valid JSON")
	}

	v, ok := parseJSONFiltered([]byte(sample), keepClaudeJSON)
	if !ok {
		t.Fatal("parseJSONFiltered returned !ok")
	}
	if _, has := v["big_ignored"]; has {
		t.Fatal("big_ignored should have been skipped")
	}
	if _, has := v["nested_ignored"]; has {
		t.Fatal("nested_ignored should have been skipped")
	}
	assertEq(t, strAt(v, "type"), "assistant")
	assertEq(t, strAt(v, "sessionId"), "s-1")
	assertEq(t, strAt(v, "cwd"), `/tmp/a"b`)
	assertEq(t, strAt(v, "message", "model"), "claude-opus-5")
	assertEq(t, intAt(v, "message", "usage", "input_tokens"), int64(123))
	assertEq(t, intAt(v, "message", "usage", "output_tokens"), int64(45))
	assertEq(t, intAt(v, "message", "usage", "cache_read_input_tokens"), int64(67890))
	if msg, ok := v["message"].(map[string]any); ok {
		if _, has := msg["content"]; has {
			t.Fatal("message.content should have been skipped")
		}
	}

	// Prefix type helpers.
	ty, ok := prefixType([]byte(`{"type":"session.usage_record","data":{}}`))
	if !ok || string(ty) != "session.usage_record" {
		t.Fatalf("prefixType = %q, %v", ty, ok)
	}
	cty, ok := codexPrefixType([]byte(`{"timestamp":"2026-12-13T10:00:00Z","type":"event_msg","payload":{}}`))
	if !ok || string(cty) != "event_msg" {
		t.Fatalf("codexPrefixType = %q, %v", cty, ok)
	}
}

func TestParallelScanDeterministicClaudeDedup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := time.Now().Unix() - 120
	tsISO := time.Unix(now, 0).UTC().Format(time.RFC3339)

	// Two Claude logs sharing the same message.id/requestId (forked subagent copy),
	// plus a unique turn in the second file.
	sharedLine := `{"type":"assistant","sessionId":"s-main","cwd":"/work/repo","timestamp":"` + tsISO + `","requestId":"req-shared","message":{"id":"msg-shared","model":"claude-opus-4-6","stop_reason":"end_turn","usage":{"input_tokens":500,"output_tokens":100}}}` + "\n"
	uniqueLine := `{"type":"assistant","sessionId":"s-sub","isSidechain":true,"cwd":"/work/repo","timestamp":"` + tsISO + `","requestId":"req-unique","message":{"id":"msg-unique","model":"claude-opus-4-6","stop_reason":"end_turn","usage":{"input_tokens":200,"output_tokens":50}}}` + "\n"

	pdir := filepath.Join(root, ".claude/projects/p1")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdir, "a-main.jsonl"), []byte(sharedLine+sharedLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdir, "b-sub.jsonl"), []byte(sharedLine+uniqueLine), 0o644); err != nil {
		t.Fatal(err)
	}

	tr := newUsageTracker(UsageOptions{
		StatePath:   filepath.Join(root, "usage.json"),
		HomeDir:     root,
		ClaudeDir:   filepath.Join(root, ".claude"),
		OpenCodeDir: filepath.Join(root, "none"),
		ConfigDir:   filepath.Join(root, "config"),
	})
	tr.Scan(now + 10)
	rep := tr.Query(7*86400, "agent", "claude", false, now+10)
	assertEq(t, len(rep.Rows), 1)
	assertEq(t, rep.Rows[0].Input, int64(700))  // 500 (shared counted once) + 200
	assertEq(t, rep.Rows[0].Output, int64(150)) // 100 + 50
	assertEq(t, rep.Rows[0].Turns, int64(2))
}

func TestVersionFlag(t *testing.T) {
	outBuf, _ := captureOutput(t)
	if code := run([]string{"--version"}); code != 0 {
		t.Fatalf("--version exit code %d", code)
	}
	if !strings.HasPrefix(strings.TrimSpace(outBuf.String()), "agent-coord ") {
		t.Fatalf("unexpected --version output: %q", outBuf.String())
	}
	outBuf.Reset()
	if code := run([]string{"version"}); code != 0 {
		t.Fatalf("version exit code %d", code)
	}
	if !strings.HasPrefix(strings.TrimSpace(outBuf.String()), "agent-coord ") {
		t.Fatalf("unexpected version output: %q", outBuf.String())
	}
}

func TestNoUnhashedGoEmbeds(t *testing.T) {
	t.Parallel()
	// scripts/release-tag and skill-dump's source_hash hash only *.go, go.mod,
	// and go.sum. Guard against introducing a //go:embed on a non-Go file that
	// could silently miss a release tag bump.
	matches, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range matches {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "//go:embed ") {
				t.Fatalf("%s uses //go:embed (scripts/release-tag only hashes *.go, go.mod, go.sum)", path)
			}
		}
	}
}

func TestAgyMetadataEnrichment(t *testing.T) {
	root := t.TempDir()
	now := time.Now().Unix()
	ts := time.Unix(now-20, 0).UTC().Format(time.RFC3339)
	writeF := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Parent and subagent agy transcripts (neither has cwd inside the JSONL).
	parentID := "parent-conv-1111"
	childID := "child-conv-2222"
	for _, id := range []string{parentID, childID} {
		p := filepath.Join(root, ".gemini", "antigravity-cli", "brain", id, ".system_generated", "logs", "transcript_full.jsonl")
		writeF(p, fmt.Sprintf(`{"step_index":1,"source":"MODEL","model":"gemini-4-neon-high","created_at":%q,"input_tokens":500,"output_tokens":100}`+"\n", ts))
	}

	// Plaintext history.jsonl gives parent workspace; mocked conversation_summaries.db gives title + child parent link.
	writeF(filepath.Join(root, ".gemini", "antigravity-cli", "history.jsonl"),
		fmt.Sprintf(`{"conversationId":%q,"workspace":"/Users/dev/src/agent-coord"}`+"\n", parentID))
	dbPath := filepath.Join(root, ".gemini", "antigravity-cli", "conversation_summaries.db")
	writeF(dbPath, "stub")

	savedSQL := sqlite3RunFn
	defer func() { sqlite3RunFn = savedSQL }()
	sqlite3RunFn = func(gotDB, _ string) ([]byte, error) {
		if gotDB == dbPath {
			r1 := strings.Join([]string{parentID, "Fix TUI", `["file:///Users/dev/src/agent-coord"]`, ""}, "\x1f")
			r2 := strings.Join([]string{childID, "", fmt.Sprintf(`["file:///Users/dev/.gemini/antigravity-cli/worktrees/%s/subagent-1"]`, parentID), parentID}, "\x1f")
			return []byte(r1 + "\x1e" + r2 + "\x1e"), nil
		}
		return nil, fmt.Errorf("unexpected db %s", gotDB)
	}

	tr := newUsageTracker(UsageOptions{
		StatePath: filepath.Join(root, "state", "usage.json"),
		HomeDir:   root,
	})
	tr.Scan(now)

	rep := tr.Query(86400, "repo", "agy", true, now)
	if len(rep.Live) != 2 {
		t.Fatalf("expected 2 live agy sessions, got %d: %+v", len(rep.Live), rep.Live)
	}
	for _, ls := range rep.Live {
		if ls.Repo != "agent-coord" {
			t.Fatalf("expected agy live session %s repo=agent-coord, got %q", ls.Session, ls.Repo)
		}
	}
	// Verify repo bucket is populated (not "unknown") and child inherited parent link.
	foundRepo := false
	for _, row := range rep.Rows {
		if row.Key == "agent-coord" && row.Total == 1200 {
			foundRepo = true
		}
	}
	if !foundRepo {
		t.Fatalf("expected agy repo bucket agent-coord=1200, got rows: %+v", rep.Rows)
	}
	childFile := filepath.Join(root, ".gemini", "antigravity-cli", "brain", childID, ".system_generated", "logs", "transcript_full.jsonl")
	tf := tr.state.Files[childFile]
	if tf == nil || tf.Ctx.ParentSession != parentID || !tf.Ctx.Sub {
		t.Fatalf("expected child agy session to link to parent %s, got %+v", parentID, tf)
	}
}

func TestAgyLegacyModelSelectionAndNewPricing(t *testing.T) {
	pt := defaultPriceTable()
	// Verify newly added historical models price cleanly (including grok-4.7 exact rate & long tier).
	for _, tc := range []struct {
		model string
		u     TokenUsage
		want  float64
	}{
		{"gpt-6-sol", TokenUsage{Input: 100_000, Output: 10_000, CacheRead: 50_000}, 0.20 + 0.10 + 0.01},
		{"gpt-6-sol", TokenUsage{Input: 300_000, Output: 100_000, CacheRead: 500_000}, 1.20 + 1.50 + 0.20}, // >=272K long-context tier
		{"gemini-4-argon-medium", TokenUsage{Input: 1_000_000, Output: 100_000, CacheRead: 500_000}, 4.0 + 2.0 + 0.10},
		{"gemini-3.8-flash-medium", TokenUsage{Input: 1_000_000, Output: 100_000, CacheRead: 500_000}, 0.75 + 0.375 + 0.0375},
		{"grok-4.7", TokenUsage{Input: 21489, CacheRead: 1664, Output: 129}, 0.044584},
		{"grok-4.7", TokenUsage{Input: 250_000, Output: 10_000}, 1.0 + 0.12}, // >=200K long-context tier
	} {
		got, ok := pt.Estimate(tc.model, tc.u, PriceExtra{})
		if !ok {
			t.Fatalf("expected price for %q", tc.model)
		}
		if math.Abs(got-tc.want) > 1e-6 {
			t.Fatalf("price(%q) = %.6f, want %.6f", tc.model, got, tc.want)
		}
	}

	// Verify older agy transcripts without per-line "model" inherit Model Selection from <USER_SETTINGS_CHANGE>.
	var ctx ParseCtx
	var out ParseOut
	settingsLine := []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_SETTINGS_CHANGE>\nThe user changed setting ` + "`Model Selection`" + ` from None to Gemini 3.8 Flash (Medium). No need to comment.\n</USER_SETTINGS_CHANGE>"}`)
	parseAgyLine(settingsLine, &ctx, pt, &out)
	if ctx.Model != "gemini-3.8-flash-medium" {
		t.Fatalf("ctx.Model = %q, want gemini-3.8-flash-medium", ctx.Model)
	}
	turnLine := []byte(`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-10-16T08:53:17Z","input_tokens":10000,"cache_read_tokens":20000,"output_tokens":1000}`)
	parseAgyLine(turnLine, &ctx, pt, &out)
	if len(out.Events) != 1 || out.Events[0].Model != "gemini-3.8-flash-medium" || out.Events[0].Usage.Cost == nil {
		t.Fatalf("expected priced gemini-3.8-flash-medium event, got %+v", out.Events)
	}
}

func TestCopilotSubagentSequenceNotDropped(t *testing.T) {
	pt := defaultPriceTable()
	ctx := ParseCtx{Session: "root-sess"}
	var out ParseOut

	lines := []string{
		// Root session hits sequence 10 (5.00 AIC = $0.05).
		`{"type":"session.usage_record","timestamp":"2026-12-13T10:00:00Z","data":{"usage":{"model":"claude-opus-5.5","inputTokens":1000,"outputTokens":100,"accounting":{"sourceSessionId":"root-sess","sequence":10},"copilotUsage":{"totalNanoAiu":5000000000}}}}`,
		// Subagent A starts at sequence 1 and 2 (must NOT be dropped because root is at 10).
		`{"type":"session.usage_record","timestamp":"2026-12-13T10:00:05Z","data":{"usage":{"model":"claude-opus-5.5","inputTokens":2000,"outputTokens":200,"accounting":{"sourceSessionId":"sub-a","sequence":1},"copilotUsage":{"totalNanoAiu":4000000000}}}}`,
		`{"type":"session.usage_record","timestamp":"2026-12-13T10:00:06Z","data":{"usage":{"model":"claude-opus-5.5","inputTokens":2000,"outputTokens":200,"accounting":{"sourceSessionId":"sub-a","sequence":2},"copilotUsage":{"totalNanoAiu":3000000000}}}}`,
		// Replay of subagent A sequence 2 must be deduped.
		`{"type":"session.usage_record","timestamp":"2026-12-13T10:00:06Z","data":{"usage":{"model":"claude-opus-5.5","inputTokens":2000,"outputTokens":200,"accounting":{"sourceSessionId":"sub-a","sequence":2},"copilotUsage":{"totalNanoAiu":3000000000}}}}`,
		// Subagent B starts at sequence 1 independently.
		`{"type":"session.usage_record","timestamp":"2026-12-13T10:00:10Z","data":{"usage":{"model":"gpt-6.2-sol","inputTokens":1500,"outputTokens":150,"accounting":{"sourceSessionId":"sub-b","sequence":1},"copilotUsage":{"totalNanoAiu":2000000000}}}}`,
	}
	for _, l := range lines {
		parseCopilotLine([]byte(l), &ctx, pt, &out)
	}
	if len(out.Events) != 4 {
		t.Fatalf("expected 4 unique copilot events (root + sub-a*2 + sub-b), got %d", len(out.Events))
	}
	var sumUSD float64
	for _, ev := range out.Events {
		if ev.Usage.Cost != nil {
			sumUSD += *ev.Usage.Cost
		}
	}
	// (5 + 4 + 3 + 2) AIC * $0.01 = $0.14.
	if math.Abs(sumUSD-0.14) > 1e-6 {
		t.Fatalf("sumUSD = %.6f, want 0.140000", sumUSD)
	}
}

func TestUsageTrackerAgyMetadataCacheByMtimeAndSize(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	now := int64(1797200000)

	base := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	histPath := filepath.Join(base, "history.jsonl")
	dbPath := filepath.Join(base, "conversation_summaries.db")
	if err := os.WriteFile(histPath, []byte(`{"conversationId":"conv-1","workspace":"/src/repo-one"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("fake-db-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	agyLog := filepath.Join(base, "brain", "conv-1", ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(agyLog), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyLog, []byte(`{"source":"MODEL","step_index":1,"model":"gemini-3.8-flash","created_at":"2026-12-13T21:00:00Z","input_tokens":500,"output_tokens":100}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	title := "Initial Title"
	setConst(t, &sqlite3RunFn, func(gotDB, _ string) ([]byte, error) {
		if gotDB != dbPath {
			return nil, os.ErrNotExist
		}
		calls.Add(1)
		return []byte("conv-1\x1f" + title + "\x1f[\"file:///src/repo-one\"]\x1f\x1e"), nil
	})

	tr := newUsageTracker(UsageOptions{
		StatePath:   filepath.Join(home, "state", "usage.json"),
		HomeDir:     home,
		OpenCodeDir: filepath.Join(home, "no-opencode"),
	})

	// First scan populates the cache -> 1 sqlite3 call.
	tr.Scan(now)
	assertEq(t, calls.Load(), int32(1))

	// Repeated scans with unchanged history.jsonl & db -> 0 additional sqlite3 calls!
	tr.Scan(now + 10)
	tr.Scan(now + 20)
	assertEq(t, calls.Load(), int32(1))

	// Modifying conversation_summaries.db-wal invalidates cache -> triggers 2nd sqlite3 call.
	title = "Updated Title"
	if err := os.WriteFile(dbPath+"-wal", []byte("wal-bytes-123"), 0o644); err != nil {
		t.Fatal(err)
	}
	tr.Scan(now + 30)
	assertEq(t, calls.Load(), int32(2))

	// Unchanged again -> stays at 2 calls.
	tr.Scan(now + 40)
	assertEq(t, calls.Load(), int32(2))
}

func TestUsageTrackerConcurrentScanAndNonBlockingQuery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	now := int64(1797200000)

	// Seed one Claude file and a fake agy DB whose sqlite3RunFn pauses on a gate
	// so we can prove Query/BuildProviderAnalytics/BuildLinkedReport do NOT block
	// while Scan() performs external SQLite I/O.
	claudeLog := filepath.Join(home, ".claude", "projects", "agent-coord", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(claudeLog), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeLog, []byte(`{"type":"assistant","sessionId":"s1","cwd":"/src/agent-coord","gitBranch":"main","timestamp":"2026-12-13T21:00:00Z","requestId":"r1","message":{"id":"m1","model":"claude-opus-4-6","stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":200}}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("fake-db"), 0o644); err != nil {
		t.Fatal(err)
	}

	inSQL := make(chan struct{})
	releaseSQL := make(chan struct{})
	var gateOnce sync.Once
	setConst(t, &sqlite3RunFn, func(gotDB, _ string) ([]byte, error) {
		if gotDB == dbPath {
			gateOnce.Do(func() {
				close(inSQL)
				<-releaseSQL
			})
			return []byte("conv-1\x1fTitle\x1f[\"file:///src/agent-coord\"]\x1f\x1e"), nil
		}
		return nil, os.ErrNotExist
	})

	tr := newUsageTracker(UsageOptions{
		StatePath:   filepath.Join(home, "state", "usage.json"),
		HomeDir:     home,
		OpenCodeDir: filepath.Join(home, "no-opencode"),
	})

	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		tr.Scan(now)
	}()

	<-inSQL // Scan is now blocked inside sqlite3RunFn; u.mu MUST NOT be held!

	queryDone := make(chan struct{})
	go func() {
		defer close(queryDone)
		_ = tr.Query(7*86400, "agent", "", true, now)
		_ = tr.LocalLimits()
		_ = tr.BuildProviderAnalytics("claude", 0, 7*86400, now)
		_ = tr.BuildAllProviderAnalytics([]ProviderAnalyticsSpec{{Provider: "all"}, {Provider: "claude"}}, now)
		_ = tr.BuildLinkedReport(7*86400, "", filepath.Join(home, "jobs"), nil, now)
	}()

	select {
	case <-queryDone:
	case <-time.After(2 * time.Second):
		close(releaseSQL)
		<-scanDone
		t.Fatal("readers blocked while Scan() was performing SQLite I/O")
	}

	close(releaseSQL)
	<-scanDone

	// Concurrent stress test under -race: parallel Scans + Queries + Analytics + Linked reports.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func(k int) {
			defer wg.Done()
			tr.Scan(now + int64(k))
		}(i)
		go func(k int) {
			defer wg.Done()
			_ = tr.Query(7*86400, "agent", "", true, now+int64(k))
			_ = tr.BuildAllProviderAnalytics([]ProviderAnalyticsSpec{{Provider: ""}, {Provider: "claude"}}, now+int64(k))
			_ = tr.BuildLinkedReport(7*86400, "", filepath.Join(home, "jobs"), nil, now+int64(k))
		}(i)
	}
	wg.Wait()

	rep := tr.Query(7*86400, "agent", "", false, now)
	if rep.Totals.Total != 1200 {
		t.Fatalf("expected 1200 total tokens after concurrent scans, got %d", rep.Totals.Total)
	}
}

func TestFastTypedJSONLParsersEdgeCases(t *testing.T) {
	t.Parallel()
	pt := defaultPriceTable()

	// 1. parseISO8601Bytes vs time.Parse across timezones, fractional seconds, and invalid calendar date.
	for _, tsStr := range []string{
		"2026-12-13T21:00:00Z",
		"2026-12-13T21:00:00.123456789Z",
		"2026-12-13T23:30:00+02:30",
		"2026-12-13T13:00:00-08:00",
	} {
		wantT, err := time.Parse(time.RFC3339Nano, tsStr)
		if err != nil {
			t.Fatalf("stdlib parse %q: %v", tsStr, err)
		}
		got, ok := parseISO8601Bytes([]byte(tsStr))
		if !ok || got != wantT.Unix() {
			t.Fatalf("parseISO8601Bytes(%q) = (%d, %v), want (%d, true)", tsStr, got, ok, wantT.Unix())
		}
	}
	if _, ok := parseISO8601Bytes([]byte("2026-02-30T12:00:00Z")); ok {
		t.Fatal("expected Feb 30 to be rejected by parseISO8601Bytes")
	}

	// 2. Claude line with key order reversed ("message" before "type"), escaped cwd,
	//    thinking_tokens, ephemeral_1h_input_tokens, web_search_requests, inference_geo, speed.
	var cctx ParseCtx
	var cout ParseOut
	claudeLine := []byte(`{"message":{"usage":{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":500,"cache_creation_input_tokens":300,"output_tokens_details":{"thinking_tokens":50},"cache_creation":{"ephemeral_1h_input_tokens":100},"server_tool_use":{"web_search_requests":2},"inference_geo":"us","speed":"fast"},"model":"claude-opus-5-5","stop_reason":"tool_use","id":"m9"},"requestId":"r9","cwd":"/tmp/a\"b","isSidechain":true,"sessionId":"s9","gitBranch":"feat-9","timestamp":"2026-12-13T21:00:00Z","type":"assistant"}`)
	parseClaudeLine(claudeLine, &cctx, nil, pt, &cout)
	assertEq(t, cctx.Session, "s9")
	assertEq(t, cctx.Cwd, `/tmp/a"b`)
	assertEq(t, cctx.Branch, "feat-9")
	assertEq(t, cctx.Sub, true)
	assertEq(t, cctx.TurnOpen, true)
	assertEq(t, len(cout.Events), 1)
	assertEq(t, cout.Events[0].Usage.Reasoning, int64(50))
	assertEq(t, cout.Events[0].DedupeKey, "m9/r9")
	if cout.Events[0].Usage.Cost == nil {
		t.Fatal("expected priced claude event")
	}

	// 3. Codex backward cumulative counter falls back to last_token_usage + subagent parent parsing.
	var xctx ParseCtx
	var xout ParseOut
	parseCodexLine([]byte(`{"timestamp":"2026-12-13T21:00:00Z","type":"session_meta","payload":{"id":"sub-1","cwd":"/src/app","git":{"branch":"pr-7"},"source":{"subagent":{"thread_spawn":{"parent_thread_id":"root-1"}}}}}`), &xctx, pt, &xout)
	assertEq(t, xctx.Sub, true)
	assertEq(t, xctx.ParentSession, "root-1")
	parseCodexLine([]byte(`{"timestamp":"2026-12-13T21:00:01Z","type":"turn_context","payload":{"model":"gpt-5.4"}}`), &xctx, pt, &xout)
	xctx.Tot = [5]int64{5000, 1000, 500, 100, 0}
	parseCodexLine([]byte(`{"timestamp":"2026-12-13T21:00:02Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"plan_type":"pro","primary":{"used_percent":35.5,"window_minutes":300,"resets_at":1797210000}},"info":{"total_token_usage":{"input_tokens":1000,"cached_input_tokens":200,"output_tokens":100,"reasoning_output_tokens":20,"cache_write_input_tokens":0},"last_token_usage":{"input_tokens":600,"cached_input_tokens":100,"output_tokens":80,"reasoning_output_tokens":10,"cache_write_input_tokens":0}}}}`), &xctx, pt, &xout)
	assertEq(t, len(xout.Limits), 1)
	assertEq(t, xout.Limits[0].Name, "5h")
	assertEq(t, len(xout.Events), 1)
	assertEq(t, xout.Events[0].Usage.Input, int64(500)) // 600 - 100 cached
	assertEq(t, xout.Events[0].Usage.CacheRead, int64(100))
	assertEq(t, xout.Events[0].Usage.Output, int64(80))
}

func TestParseAgyLineLastIDsBoundedAndDedup(t *testing.T) {
	pt := defaultPriceTable()
	var ctx ParseCtx
	var out ParseOut

	baseTS := int64(1797210000)
	makeLine := func(i int) []byte {
		ts := time.Unix(baseTS+int64(i), 0).UTC().Format(time.RFC3339)
		return []byte(fmt.Sprintf(
			`{"source":"MODEL","model":"gemini-3-pro","created_at":%q,"input_tokens":%d,"output_tokens":50,"cache_read_tokens":10,"thinking_tokens":5}`,
			ts, 100+i,
		))
	}

	totalUnique := agyMaxLastIDs + 40
	for i := 0; i < totalUnique; i++ {
		line := makeLine(i)
		parseAgyLine(line, &ctx, pt, &out)
		// Immediate duplicate must be deduplicated without growing LastIDs.
		parseAgyLine(line, &ctx, pt, &out)
		if len(ctx.LastIDs) > agyMaxLastIDs {
			t.Fatalf("step %d: len(ctx.LastIDs)=%d exceeds cap %d", i, len(ctx.LastIDs), agyMaxLastIDs)
		}
	}

	// Replaying an entry still inside the trailing window must be deduplicated.
	parseAgyLine(makeLine(totalUnique-agyMaxLastIDs), &ctx, pt, &out)
	parseAgyLine(makeLine(totalUnique-1), &ctx, pt, &out)

	assertEq(t, len(out.Events), totalUnique)
	assertEq(t, len(ctx.LastIDs), agyMaxLastIDs)
}

func TestDiscoverLogFilesJSONLDirsAndClaudeParentFirstOrder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	claudeDir := filepath.Join(home, ".claude")
	codexDir := filepath.Join(home, ".codex")
	now := int64(1797200000)
	tsISO := "2026-12-13T21:00:00Z"

	mustWrite := func(rel, body string) string {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Claude: "session" sorts lexicographically before "session.jsonl", and
	// "a-proj" sorts before "z-proj". All top-level *.jsonl files for the Claude
	// root must be discovered before any */subagents/*.jsonl file.
	subAgentPath := mustWrite(".claude/projects/a-proj/session/subagents/agent.jsonl",
		`{"type":"assistant","sessionId":"sub-1","cwd":"/src/app","timestamp":"`+tsISO+`","requestId":"r-shared","message":{"id":"m-shared","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":9000,"output_tokens":500}}}`+"\n"+
			`{"type":"assistant","sessionId":"sub-1","cwd":"/src/app","timestamp":"`+tsISO+`","requestId":"r-sub","message":{"id":"m-sub","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":50}}}`+"\n")
	parentPath := mustWrite(".claude/projects/a-proj/session.jsonl",
		`{"type":"assistant","sessionId":"parent-1","cwd":"/src/app","timestamp":"`+tsISO+`","requestId":"r-shared","message":{"id":"m-shared","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":200}}}`+"\n")
	otherTopPath := mustWrite(".claude/projects/z-proj/top.jsonl",
		`{"type":"assistant","sessionId":"top-z","cwd":"/src/app","timestamp":"`+tsISO+`","requestId":"r-top","message":{"id":"m-top","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":50,"output_tokens":10}}}`+"\n")

	// 2. Claude directory whose own name ends in ".jsonl" must still traverse subagents/.
	claudeJSONLDirAgent := mustWrite(".claude/projects/a-proj/dir-named.jsonl/subagents/agent2.jsonl",
		`{"type":"assistant","sessionId":"sub-2","cwd":"/src/app","timestamp":"`+tsISO+`","requestId":"r-dir","message":{"id":"m-dir","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":300,"output_tokens":40}}}`+"\n")

	// 3. OMP second-level directory whose name ends in ".jsonl" must reach scanJSONLDir.
	ompJSONLDirSession := mustWrite(".omp/agent/sessions/local/group.jsonl/session.jsonl",
		`{"type":"session","id":"omp-1","cwd":"/src/omp"}`+"\n"+
			`{"type":"message","timestamp":"`+tsISO+`","message":{"role":"assistant","model":"claude-sonnet-5-5","stopReason":"stop","usage":{"input":400,"output":60,"cost":{"total":0.01}}}}`+"\n")

	discovered := discoverLogFiles(home, claudeDir, codexDir)
	indexOf := make(map[string]int, len(discovered))
	kindOf := make(map[string]string, len(discovered))
	for i, d := range discovered {
		indexOf[d.path] = i
		kindOf[d.path] = d.kind
	}

	for _, want := range []struct {
		path string
		kind string
	}{
		{parentPath, "claude"},
		{otherTopPath, "claude"},
		{subAgentPath, "claude"},
		{claudeJSONLDirAgent, "claude"},
		{ompJSONLDirSession, "pi"},
	} {
		if gotKind, ok := kindOf[want.path]; !ok || gotKind != want.kind {
			t.Fatalf("discovered[%q] = (%q, %v), want (%q, true); all=%+v", want.path, gotKind, ok, want.kind, discovered)
		}
	}

	if indexOf[parentPath] >= indexOf[subAgentPath] {
		t.Fatalf("expected parent %q (idx %d) before subagent %q (idx %d)", parentPath, indexOf[parentPath], subAgentPath, indexOf[subAgentPath])
	}
	if indexOf[otherTopPath] >= indexOf[subAgentPath] {
		t.Fatalf("expected top-level %q (idx %d) in later project dir before subagent %q (idx %d)", otherTopPath, indexOf[otherTopPath], subAgentPath, indexOf[subAgentPath])
	}
	if indexOf[otherTopPath] >= indexOf[claudeJSONLDirAgent] {
		t.Fatalf("expected top-level %q (idx %d) before .jsonl-dir subagent %q (idx %d)", otherTopPath, indexOf[otherTopPath], claudeJSONLDirAgent, indexOf[claudeJSONLDirAgent])
	}

	// End-to-end scan confirms parent-first response deduplication and inclusion
	// of .jsonl-named subdirectories in both Claude and OMP.
	tr := newUsageTracker(UsageOptions{
		StatePath:   filepath.Join(home, "state", "usage.json"),
		HomeDir:     home,
		ClaudeDir:   claudeDir,
		CodexDir:    codexDir,
		OpenCodeDir: filepath.Join(home, "no-opencode"),
	})
	tr.Scan(now)

	rep := tr.Query(7*86400, "agent", "", true, now)
	byKey := map[string]UsageRow{}
	for _, r := range rep.Rows {
		byKey[r.Key] = r
	}
	// Claude: parent (1000+200) + sub-only (100+50) + z-proj top (50+10) + dir-named.jsonl subagent (300+40).
	// Shared response m-shared/r-shared must be attributed to parent (1000/200), not subagent (9000/500).
	assertEq(t, byKey["claude"].Input, int64(1450))
	assertEq(t, byKey["claude"].Output, int64(300))
	// OMP (recorded under "pi"): group.jsonl/session.jsonl (400+60).
	assertEq(t, byKey["pi"].Input, int64(400))
	assertEq(t, byKey["pi"].Output, int64(60))
}

func TestDiscoverLogFilesIncludesOlderCodexDateDirsAndResumedSessions(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	codexDir := filepath.Join(home, ".codex")

	mustWrite := func(rel, body string, mtime time.Time) string {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if !mtime.IsZero() {
			if err := os.Chtimes(p, mtime, mtime); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}

	nowT := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	now := nowT.Unix()
	oldTime := nowT.Add(-60 * 24 * time.Hour) // well before 30d retention cutoff
	recentTime := nowT.Add(-5 * time.Minute)

	oldYear := mustWrite(".codex/sessions/2024/06/15/rollout-old-year.jsonl",
		fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"codex-resumed","cwd":"/src/app"}}`+"\n"+
			`{"timestamp":%q,"type":"turn_context","payload":{"model":"gpt-5.4"}}`+"\n"+
			`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":5000,"cached_input_tokens":0,"output_tokens":500,"reasoning_output_tokens":0,"cache_write_input_tokens":0},"last_token_usage":{"input_tokens":5000,"cached_input_tokens":0,"output_tokens":500,"reasoning_output_tokens":0,"cache_write_input_tokens":0}}}}`+"\n"+
			`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":5400,"cached_input_tokens":0,"output_tokens":550,"reasoning_output_tokens":0,"cache_write_input_tokens":0},"last_token_usage":{"input_tokens":400,"cached_input_tokens":0,"output_tokens":50,"reasoning_output_tokens":0,"cache_write_input_tokens":0}}}}`+"\n",
			oldTime.Format(time.RFC3339),
			oldTime.Format(time.RFC3339),
			oldTime.Format(time.RFC3339),
			recentTime.Format(time.RFC3339),
		), recentTime)
	staleYear := mustWrite(".codex/sessions/2024/06/14/rollout-stale.jsonl",
		fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"codex-stale","cwd":"/src/app"}}`+"\n"+
			`{"timestamp":%q,"type":"turn_context","payload":{"model":"gpt-5.4"}}`+"\n"+
			`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":9000,"cached_input_tokens":0,"output_tokens":900,"reasoning_output_tokens":0,"cache_write_input_tokens":0},"last_token_usage":{"input_tokens":9000,"cached_input_tokens":0,"output_tokens":900,"reasoning_output_tokens":0,"cache_write_input_tokens":0}}}}`+"\n",
			oldTime.Format(time.RFC3339),
			oldTime.Format(time.RFC3339),
			oldTime.Format(time.RFC3339),
		), oldTime)
	oldMonth := mustWrite(".codex/sessions/2026/03/10/rollout-old-month.jsonl", `{"type":"session_meta"}`+"\n", oldTime)
	oldDay := mustWrite(".codex/sessions/2026/12/01/rollout-old-day.jsonl", `{"type":"session_meta"}`+"\n", oldTime)
	inWindow := mustWrite(".codex/sessions/2026/12/13/rollout-in-window.jsonl", `{"type":"session_meta"}`+"\n", recentTime)
	nonDate := mustWrite(".codex/sessions/misc/01/02/rollout-nondate.jsonl", `{"type":"session_meta"}`+"\n", recentTime)

	all := discoverLogFiles(home, claudeDir, codexDir)
	got := make(map[string]bool, len(all))
	for _, d := range all {
		got[d.path] = true
	}
	for _, want := range []string{oldYear, staleYear, oldMonth, oldDay, inWindow, nonDate} {
		if !got[want] {
			t.Fatalf("expected Codex file %q to be discovered regardless of date dir; got=%v", want, all)
		}
	}

	// End-to-end Scan with 30-day retention: stale file is skipped by file-mtime
	// cutoff, old event in resumed file is dropped by event-timestamp cutoff,
	// and newly appended event in the 2024 date directory is counted.
	tr := newUsageTracker(UsageOptions{
		StatePath:   filepath.Join(home, "state", "usage.json"),
		HomeDir:     home,
		ClaudeDir:   claudeDir,
		CodexDir:    codexDir,
		OpenCodeDir: filepath.Join(home, "no-opencode"),
		Retention:   30,
	})
	tr.Scan(now)
	rep := tr.Query(30*86400, "agent", "", true, now)
	if len(rep.Rows) != 1 || rep.Rows[0].Key != "codex" {
		t.Fatalf("expected single codex row, got %+v", rep.Rows)
	}
	assertEq(t, rep.Rows[0].Input, int64(400))
	assertEq(t, rep.Rows[0].Output, int64(50))
	if _, scannedStale := tr.state.Files[staleYear]; scannedStale {
		t.Fatalf("expected stale pre-cutoff file %q to be skipped by file-mtime cutoff", staleYear)
	}
}

func TestUsageTrackerRollupRepairOnStaleOrCorruptRollup(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, "state")
	usagePath := filepath.Join(stateDir, "usage.json")
	rollupPath := usageRollupPathForState(usagePath)
	claudeDir := filepath.Join(home, ".claude")
	projDir := filepath.Join(claudeDir, "projects", "demo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Unix()
	logLine := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":"/work/app","sessionId":"s1","message":{"id":"m1","model":"claude-opus-4-6","usage":{"input_tokens":1000,"output_tokens":200}}}`,
		time.Unix(now-300, 0).UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(projDir, "s1.jsonl"), []byte(logLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := UsageOptions{
		StatePath:   usagePath,
		HomeDir:     home,
		ClaudeDir:   claudeDir,
		CodexDir:    filepath.Join(home, ".codex"),
		OpenCodeDir: filepath.Join(home, "no-opencode"),
	}
	tr := newUsageTracker(opts)
	tr.Scan(now)
	if tr.lastRollupAt != now {
		t.Fatalf("initial lastRollupAt = %d, want %d", tr.lastRollupAt, now)
	}
	if r, ok := LoadUsageRollup(rollupPath); !ok || r.GeneratedAt != now {
		t.Fatalf("expected valid initial rollup at %d, got ok=%v r=%+v", now, ok, r)
	}

	recentMtime := time.Unix(now-5, 0)
	olderMtime := time.Unix(now-20, 0)
	newerMtime := time.Unix(now-2, 0)

	// 1. Corrupt rollup with recent filesystem mtime must be repaired immediately.
	if err := os.WriteFile(rollupPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(rollupPath, recentMtime, recentMtime)
	trCorrupt := newUsageTracker(opts)
	trCorrupt.Scan(now)
	if r, ok := LoadUsageRollup(rollupPath); !ok || r.GeneratedAt != now || len(r.Daily) == 0 {
		t.Fatalf("corrupt rollup was not repaired: ok=%v r=%+v", ok, r)
	}

	// 2. Unsupported version with recent filesystem mtime must be repaired immediately.
	if err := os.WriteFile(rollupPath, []byte(fmt.Sprintf(`{"version":999,"generated_at":%d}`, now-5)), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(rollupPath, recentMtime, recentMtime)
	trVer := newUsageTracker(opts)
	trVer.Scan(now)
	if r, ok := LoadUsageRollup(rollupPath); !ok || r.Version != usageRollupVersion || r.GeneratedAt != now {
		t.Fatalf("unsupported-version rollup was not repaired: ok=%v r=%+v", ok, r)
	}

	// 3. Stale GeneratedAt with recent filesystem mtime must be repaired immediately.
	staleRollup := BuildUsageRollup(tr.state.Buckets, LocalHostLabel(), now-120)
	if err := SaveUsageRollup(rollupPath, staleRollup); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(rollupPath, recentMtime, recentMtime)
	trStaleGen := newUsageTracker(opts)
	trStaleGen.Scan(now)
	if r, ok := LoadUsageRollup(rollupPath); !ok || r.GeneratedAt != now {
		t.Fatalf("stale-GeneratedAt rollup was not repaired: ok=%v r=%+v", ok, r)
	}

	// 4. usage.json newer than usage-rollup.json (e.g. previous process failed saving rollup)
	// must trigger immediate repair even when rollup GeneratedAt < 60s old.
	recentRollup := BuildUsageRollup(tr.state.Buckets, LocalHostLabel(), now-10)
	if err := SaveUsageRollup(rollupPath, recentRollup); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(rollupPath, olderMtime, olderMtime)
	_ = os.Chtimes(usagePath, newerMtime, newerMtime)
	trNewerState := newUsageTracker(opts)
	trNewerState.Scan(now)
	if r, ok := LoadUsageRollup(rollupPath); !ok || r.GeneratedAt != now {
		t.Fatalf("rollup older than usage.json was not repaired: ok=%v r=%+v", ok, r)
	}

	// 5. Valid, fresh rollup newer than usage.json skips regeneration and tracks
	// GeneratedAt rather than the filesystem mtime.
	validRollup := BuildUsageRollup(tr.state.Buckets, LocalHostLabel(), now-15)
	if err := SaveUsageRollup(rollupPath, validRollup); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(usagePath, olderMtime, olderMtime)
	_ = os.Chtimes(rollupPath, recentMtime, recentMtime) // mtime is now-5, GeneratedAt is now-15
	trFresh := newUsageTracker(opts)
	trFresh.Scan(now)
	if trFresh.lastRollupAt != now-15 {
		t.Fatalf("lastRollupAt = %d, want GeneratedAt %d (not mtime %d)", trFresh.lastRollupAt, now-15, now-5)
	}
	if r, ok := LoadUsageRollup(rollupPath); !ok || r.GeneratedAt != now-15 {
		t.Fatalf("fresh rollup should not have been overwritten: ok=%v r=%+v", ok, r)
	}
}

func TestDiscoverLogFilesParallelDeterminism(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	codexDir := filepath.Join(home, ".codex")

	mustWrite := func(rel, body string) {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < 12; i++ {
		mustWrite(fmt.Sprintf(".claude/projects/proj-%02d/top.jsonl", i), "{}\n")
		mustWrite(fmt.Sprintf(".claude/projects/proj-%02d/sess.jsonl/subagents/sub.jsonl", i), "{}\n")
		mustWrite(fmt.Sprintf(".codex/sessions/2026/12/%02d/rollout-%02d.jsonl", 10+i%5, i), "{}\n")
		mustWrite(fmt.Sprintf(".pi/agent/sessions/p-%02d/s.jsonl", i), "{}\n")
		mustWrite(fmt.Sprintf(".omp/agent/sessions/o-%02d/dir.jsonl/s.jsonl", i), "{}\n")
		mustWrite(fmt.Sprintf(".copilot/session-state/cp-%02d/events.jsonl", i), "{}\n")
		mustWrite(fmt.Sprintf(".gemini/antigravity-cli/brain/agy-%02d/.system_generated/logs/transcript_full.jsonl", i), "{}\n")
		mustWrite(fmt.Sprintf(".grok/sessions/repo-%02d/s-%02d/events.jsonl", i, i), "{}\n")
		mustWrite(fmt.Sprintf(".grok/sessions/repo-%02d/s-%02d/usage.json", i, i), "{}")
	}
	mustWrite(".omp/agent/sessions/remote-peer/p/s.jsonl", "{}\n")

	baseline := discoverLogFiles(home, claudeDir, codexDir)
	if len(baseline) != 12*8 {
		t.Fatalf("expected %d discovered files, got %d", 12*8, len(baseline))
	}

	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < 3; r++ {
				got := discoverLogFiles(home, claudeDir, codexDir)
				if len(got) != len(baseline) {
					errs <- fmt.Sprintf("len mismatch: %d != %d", len(got), len(baseline))
					return
				}
				for i := range got {
					if got[i] != baseline[i] {
						errs <- fmt.Sprintf("idx %d mismatch: %+v != %+v", i, got[i], baseline[i])
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}

func BenchmarkDiscoverLogFiles(b *testing.B) {
	home := b.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	codexDir := filepath.Join(home, ".codex")
	write := func(rel string) {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}\n"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i < 40; i++ {
		write(fmt.Sprintf(".claude/projects/p-%02d/top.jsonl", i))
		write(fmt.Sprintf(".claude/projects/p-%02d/s/subagents/sub.jsonl", i))
		write(fmt.Sprintf(".gemini/antigravity-cli/brain/agy-%02d/.system_generated/logs/transcript_full.jsonl", i))
		write(fmt.Sprintf(".grok/sessions/r-%02d/s/events.jsonl", i))
		write(fmt.Sprintf(".copilot/session-state/cp-%02d/events.jsonl", i))
	}
	for y := 2024; y <= 2026; y++ {
		for m := 1; m <= 12; m++ {
			write(fmt.Sprintf(".codex/sessions/%04d/%02d/15/rollout-1.jsonl", y, m))
		}
	}
	b.Run("AllSurfaces", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got := discoverLogFiles(home, claudeDir, codexDir)
			if len(got) != 236 {
				b.Fatalf("got %d files, want 236", len(got))
			}
		}
	})
}
