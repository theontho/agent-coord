package meter

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeBenchDSHMsgWithGenID(seq int, tsMS, turn, step, inTok, outTok, cacheRead int64, genID string) string {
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

// ---------------------------------------------------------------- Equivalence & Bad-Condition Unit Tests

func Test10WHW2_OpenRouterSlowHungCircuitBreakerAndNegCache(t *testing.T) {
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
	priceCatalogHTTPDo = func(req *http.Request) (int, []byte, error) {
		return http.StatusServiceUnavailable, nil, nil
	}
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test-key")
	t.Setenv("DSH_HOME", "")

	now := int64(1797780000)

	t.Run("404 negative cache 1h TTL without tripping circuit breaker", func(t *testing.T) {
		var calls atomic.Int64
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			calls.Add(1)
			id := req.URL.Query().Get("id")
			if strings.HasPrefix(id, "gen-404-") {
				return http.StatusNotFound, []byte(`{"error":"not found"}`), nil
			}
			return http.StatusOK, []byte(`{"data":{"id":"gen-ok-1","model":"deepseek/deepseek-v4.1-flash-1214","provider_name":"Cohere","native_tokens_prompt":1000,"native_tokens_completion":100,"total_cost":0.001,"upstream_inference_prompt_cost":0.0005,"upstream_inference_completions_cost":0.0005}}`), nil
		}
		cache := &OpenRouterGenCache{Version: openRouterGenCacheVersion, Entries: map[string]OpenRouterGenCost{}}
		reqs := []openRouterGenReq{
			{id: "gen-404-1"}, {id: "gen-404-2"}, {id: "gen-404-3"}, {id: "gen-404-4"},
			{id: "gen-ok-1", requestedModel: "deepseek/deepseek-v4.1-flash-1214"},
		}
		got := resolveOpenRouterGenerations(cache, reqs, 25, now)
		assertEq(t, got, 1)
		assertEq(t, calls.Load(), int64(5))
		if cache.CircuitUntil != 0 {
			t.Fatalf("404s should not trip circuit breaker, got CircuitUntil=%d", cache.CircuitUntil)
		}
		// Persist and reload: 404 entries remain suppressed at now+1800, expire after 1h (now+3601).
		cachePath := filepath.Join(t.TempDir(), "openrouter_generations.json")
		if err := writeOpenRouterGenCache(cachePath, cache, now); err != nil {
			t.Fatal(err)
		}
		reloaded := readOpenRouterGenCache(cachePath)
		callsBefore := calls.Load()
		_ = resolveOpenRouterGenerations(reloaded, reqs, 25, now+1800)
		assertEq(t, calls.Load(), callsBefore)
		_ = resolveOpenRouterGenerations(reloaded, []openRouterGenReq{{id: "gen-404-1"}}, 25, now+3601)
		assertEq(t, calls.Load(), callsBefore+1)
	})

	t.Run("500 circuit breaker aborts batch and suppresses repeated scans for 5m", func(t *testing.T) {
		var calls atomic.Int64
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			calls.Add(1)
			return http.StatusInternalServerError, []byte(`{"error":"boom"}`), nil
		}
		cache := &OpenRouterGenCache{Version: openRouterGenCacheVersion, Entries: map[string]OpenRouterGenCost{}}
		reqs := make([]openRouterGenReq, 25)
		for i := range reqs {
			reqs[i] = openRouterGenReq{id: fmt.Sprintf("gen-500-%02d", i)}
		}
		got := resolveOpenRouterGenerations(cache, reqs, 25, now)
		assertEq(t, got, 0)
		if calls.Load() > 8 {
			t.Fatalf("circuit breaker did not abort early: made %d HTTP calls for 25 IDs", calls.Load())
		}
		if cache.CircuitUntil != now+openRouterGenNegTTLTransient {
			t.Fatalf("CircuitUntil = %d, want %d", cache.CircuitUntil, now+openRouterGenNegTTLTransient)
		}
		// Immediate retry within 5m makes 0 calls.
		c1 := calls.Load()
		_ = resolveOpenRouterGenerations(cache, reqs, 25, now+60)
		assertEq(t, calls.Load(), c1)
		// After 5m cooldown expires, circuit re-opens and retries.
		_ = resolveOpenRouterGenerations(cache, reqs, 25, now+openRouterGenNegTTLTransient+1)
		if calls.Load() <= c1 {
			t.Fatalf("expected retry after 5m cooldown")
		}
	})

	t.Run("hung server does not block Scan and deduplicates concurrent Scans", func(t *testing.T) {
		releaseHung := make(chan struct{})
		var calls atomic.Int64
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			calls.Add(1)
			select {
			case <-releaseHung:
				return http.StatusServiceUnavailable, nil, nil
			case <-req.Context().Done():
				return 0, nil, req.Context().Err()
			}
		}

		home := t.TempDir()
		tsMS := (now - 120) * 1000
		logPath := filepath.Join(home, ".dsh", "sessions", "decen", "s-hung", "session.jsonl")
		lines := []string{
			dshHeaderLine("s-hung", "/tmp/decen", tsMS, false, "", "", 0),
			dshReqHeaderLine(1, tsMS+5, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
			makeBenchDSHMsgWithGenID(2, tsMS, 1, 1, 10000, 500, 1000, "gen-hung-001"),
		}
		writeDSHPlainFile(t, logPath, lines, time.Unix(now-60, 0))
		statePath := filepath.Join(home, "state", "usage.json")
		catPath := filepath.Join(home, "state", "prices_catalog.json")
		_ = writePriceCatalogCache(catPath, &PriceCatalogCache{Version: priceCatalogVersion, FetchedAt: now, AttemptAt: now})

		tr := newUsageTracker(UsageOptions{
			HomeDir:              home,
			ConfigDir:            filepath.Join(home, "cfg"),
			StatePath:            statePath,
			CatalogPath:          catPath,
			AllowNetPriceRefresh: true,
		})
		start := time.Now()
		tr.Scan(now)
		elapsed1 := time.Since(start)
		if elapsed1 > 500*time.Millisecond {
			t.Fatalf("Scan blocked too long on hung server: %v", elapsed1)
		}
		// Immediately usable estimated cost from catalog/defaults.
		rep := tr.Query(86400, "agent", "dsh", false, now)
		if rep.Totals.Total != 11500 || rep.Totals.Cost == nil || *rep.Totals.Cost <= 0 {
			t.Fatalf("expected immediate estimated usage despite hung server, got %+v", rep.Totals)
		}

		// Second scan while first bg goroutine is still hung must deduplicate and wait 0ms.
		lines = append(lines, makeBenchDSHMsgWithGenID(3, tsMS+1000, 2, 1, 5000, 200, 0, "gen-hung-002"))
		writeDSHPlainFile(t, logPath, lines, time.Unix(now-30, 0))
		start2 := time.Now()
		tr.Scan(now + 10)
		elapsed2 := time.Since(start2)
		if elapsed2 > 200*time.Millisecond {
			t.Fatalf("second Scan did not deduplicate in-flight refresh: %v", elapsed2)
		}

		close(releaseHung)
		waitOpenRouterGenRefresh(openRouterGenCachePathForState(statePath))
	})

	t.Run("bounded negative cache eviction at 1024 entries", func(t *testing.T) {
		cache := &OpenRouterGenCache{
			Version:  openRouterGenCacheVersion,
			Entries:  map[string]OpenRouterGenCost{},
			Failures: make(map[string]OpenRouterGenFailure, 1500),
		}
		for i := 0; i < 1500; i++ {
			cache.Failures[fmt.Sprintf("gen-f-%04d", i)] = OpenRouterGenFailure{
				Code:      404,
				ExpiresAt: now + int64(i+1),
			}
		}
		p := filepath.Join(t.TempDir(), "openrouter_generations.json")
		if err := writeOpenRouterGenCache(p, cache, now); err != nil {
			t.Fatal(err)
		}
		got := readOpenRouterGenCache(p)
		assertEq(t, len(got.Failures), openRouterGenMaxFailures)
	})

	t.Run("collectRecentDSHOpenRouterGenIDsAt caps age and pre-checks gen-", func(t *testing.T) {
		dshHome := t.TempDir()
		tsMS := (now - 120) * 1000
		// 1 old log (>30d) with a gen ID that must be excluded by age filter.
		oldLog := filepath.Join(dshHome, "sessions", "proj", "s-old", "session.jsonl")
		writeDSHPlainFile(t, oldLog, []string{
			dshHeaderLine("s-old", "/tmp/proj", (now-40*86400)*1000, false, "", "", 0),
			dshReqHeaderLine(1, (now-40*86400)*1000+5, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
			makeBenchDSHMsgWithGenID(2, (now-40*86400)*1000, 1, 1, 100, 10, 0, "gen-too-old"),
		}, time.Unix(now-40*86400, 0))
		// 1 recent non-OR log without gen-.
		nonOR := filepath.Join(dshHome, "sessions", "proj", "s-nonor", "session.jsonl")
		writeDSHPlainFile(t, nonOR, []string{
			dshHeaderLine("s-nonor", "/tmp/proj", tsMS, false, "", "", 0),
			dshReqHeaderLine(1, tsMS+5, "deepseek-official", "deepseek-v4-pro"),
			dshMsgLine(2, tsMS+10, 1, 1, 1000, 100, 0, 0, 0),
		}, time.Unix(now-10, 0))
		// 1 recent OR log with gen-recent-1.
		orLog := filepath.Join(dshHome, "sessions", "proj", "s-or", "session.jsonl")
		writeDSHPlainFile(t, orLog, []string{
			dshHeaderLine("s-or", "/tmp/proj", tsMS, false, "", "", 0),
			dshReqHeaderLine(1, tsMS+5, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
			makeBenchDSHMsgWithGenID(2, tsMS, 1, 1, 1000, 100, 0, "gen-recent-1"),
		}, time.Unix(now-20, 0))

		reqs := collectRecentDSHOpenRouterGenIDsAt(dshHome, 10, now)
		if len(reqs) != 1 || reqs[0].id != "gen-recent-1" {
			t.Fatalf("collectRecentDSHOpenRouterGenIDsAt = %+v, want [gen-recent-1]", reqs)
		}
	})
}

func Test10WHW2_AgyAndCopilotEquivalenceAndCorrupt(t *testing.T) {
	t.Parallel()
	prices := defaultPriceTable()

	// 1. Agy USER with Model Selection, TOOL with invoke_subagent, MODEL with tokens, MODEL without tokens, and corrupt lines.
	var ctx ParseCtx
	var out ParseOut
	ctx.Session = "parent-sess"

	parseAgyLine([]byte(`{"source":"USER","type":"USER_INPUT","content":"<USER_SETTINGS_CHANGE>\nThe user changed setting `+"`Model Selection`"+` from None to Gemini 3.8 Flash (Medium).\n</USER_SETTINGS_CHANGE>"}`), &ctx, prices, &out)
	assertEq(t, ctx.Model, "gemini-3.8-flash-medium")
	assertEq(t, len(out.Events), 0)

	parseAgyLine([]byte(`{"source":"TOOL","tool":"invoke_subagent","conversationId":"child-a","nested":{"conversation_id":"child-b"}}`), &ctx, prices, &out)
	if !contains(ctx.ChildSessions, "child-a") || !contains(ctx.ChildSessions, "child-b") {
		t.Fatalf("expected child-a and child-b in ChildSessions, got %+v", ctx.ChildSessions)
	}

	// MODEL line without input_tokens/output_tokens must not advance ctx.Seq.
	parseAgyLine([]byte(`{"source":"MODEL","step_index":99,"content":"no tokens"}`), &ctx, prices, &out)
	assertEq(t, ctx.Seq, int64(0))

	// MODEL line with tokens emits and advances ctx.Seq.
	parseAgyLine([]byte(`{"source":"MODEL","step_index":2,"created_at":"2026-12-13T21:00:00Z","input_tokens":500,"cache_read_tokens":100,"output_tokens":80,"thinking_tokens":20}`), &ctx, prices, &out)
	assertEq(t, ctx.Seq, int64(2))
	assertEq(t, len(out.Events), 1)
	assertEq(t, out.Events[0].Model, "gemini-3.8-flash-medium")
	assertEq(t, out.Events[0].Usage.Input, int64(500))

	// Non-leading source field order still works.
	parseAgyLine([]byte(`{"step_index":3,"source":"MODEL","model":"gemini-4-neon","created_at":"2026-12-13T21:01:00Z","output_tokens":40}`), &ctx, prices, &out)
	assertEq(t, ctx.Seq, int64(3))
	assertEq(t, len(out.Events), 2)

	// Corrupt/truncated Agy lines never panic.
	for _, bad := range []string{
		`{"source":"MODEL","input_tokens":`,
		`{"source":"USER","content":"unterminated`,
		`{"source":"TOOL","tool":"invoke_subagent","conversationId":"unterminated`,
		`not json`,
		`{}`,
	} {
		parseAgyLine([]byte(bad), &ctx, prices, &out)
	}

	// 2. Copilot assistant.usage WITH and WITHOUT quotaSnapshots (prefix & non-prefix key order).
	var cctx ParseCtx
	var cout ParseOut
	parseCopilotLine([]byte(`{"type":"assistant.usage","timestamp":"2026-12-13T21:00:00Z","data":{"details":"no quota here"}}`), &cctx, prices, &cout)
	assertEq(t, len(cout.Limits), 0)

	parseCopilotLine([]byte(`{"type":"assistant.usage","timestamp":"2026-12-13T21:00:00Z","data":{"quotaSnapshots":{"premium":{"remainingPercentage":75.0,"resetDate":"2027-01-01T00:00:00Z"}}}}`), &cctx, prices, &cout)
	assertEq(t, len(cout.Limits), 1)
	assertEq(t, cout.Limits[0].RemPct, 75.0)

	// Non-prefix key order with quotaSnapshots.
	parseCopilotLine([]byte(`{"timestamp":"2026-12-13T21:01:00Z","type":"model.model_call_success","data":{"quotaSnapshots":{"chat":{"remainingPercentage":60.0}}}}`), &cctx, prices, &cout)
	assertEq(t, len(cout.Limits), 2)
	assertEq(t, cout.Limits[1].RemPct, 60.0)

	// Corrupt Copilot lines never panic.
	for _, bad := range []string{
		`{"type":"assistant.usage","data":{"quotaSnapshots":{`,
		`{"data":{"quotaSnapshots":"bad"}}`,
		`{`,
	} {
		parseCopilotLine([]byte(bad), &cctx, prices, &cout)
	}
}

func Test10WHW2_HermesIncrementalEquivalenceAndSchemaInvalidation(t *testing.T) {
	bin := findSQLite3()
	if bin == "" {
		t.Skip("sqlite3 binary not available")
	}
	root := t.TempDir()
	now := int64(1797780000)
	cutoff := now - 30*86400
	dbPath := filepath.Join(root, ".hermes", "state.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERMES_HOME", filepath.Dir(dbPath))

	initSQL := fmt.Sprintf(`
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	source TEXT NOT NULL,
	model TEXT,
	started_at REAL NOT NULL,
	ended_at REAL,
	last_activity_at REAL,
	api_call_count INTEGER DEFAULT 0,
	input_tokens INTEGER DEFAULT 0,
	output_tokens INTEGER DEFAULT 0,
	cwd TEXT,
	actual_cost_usd REAL,
	estimated_cost_usd REAL,
	cost_status TEXT
);
CREATE TABLE session_model_usage (
	session_id TEXT NOT NULL,
	model TEXT NOT NULL,
	task TEXT NOT NULL DEFAULT '',
	api_call_count INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	estimated_cost_usd REAL NOT NULL DEFAULT 0,
	actual_cost_usd REAL NOT NULL DEFAULT 0,
	cost_status TEXT,
	first_seen REAL,
	last_seen REAL,
	PRIMARY KEY (session_id, model, task)
);
CREATE INDEX idx_sessions_last_activity ON sessions(last_activity_at);
CREATE INDEX idx_smu_last_seen ON session_model_usage(last_seen);
-- Multi-task session: t1 is old (now-5000), t2 is recent (now-100).
INSERT INTO sessions VALUES ('s-multi', 'cli', 'claude-sonnet-5-5', %d, NULL, %d, 0, 0, 0, '/src/r1', NULL, NULL, NULL);
INSERT INTO session_model_usage VALUES ('s-multi', 'claude-sonnet-5-5', 't1', 1, 1000, 100, 0, 0.10, 'actual', %d, %d);
INSERT INTO session_model_usage VALUES ('s-multi', 'claude-sonnet-5-5', 't2', 1, 2000, 200, 0, 0.20, 'actual', %d, %d);
-- Gateway session with NULL last_activity_at (falls back to ended_at).
INSERT INTO sessions VALUES ('s-null-act', 'telegram', 'gpt-5', %d, %d, NULL, 2, 500, 50, '/src/r2', 0.05, NULL, 'actual');
-- Gateway session with ISO TEXT timestamp.
INSERT INTO sessions VALUES ('s-iso', 'telegram', 'gpt-5', '2026-12-20T10:00:00Z', NULL, '2026-12-20T10:05:00Z', 1, 300, 30, '/src/r3', 0.03, NULL, 'actual');
-- Old session outside lookback once cursor advances.
INSERT INTO sessions VALUES ('s-old', 'cli', 'gpt-5', %d, NULL, %d, 1, 900, 90, '/src/r4', 0.09, NULL, 'actual');
`, now-6000, now-5000, now-6000, now-5000, now-200, now-100,
		now-300, now-150,
		now-10*86400, now-10*86400)

	cmd := exec.Command(bin, dbPath)
	cmd.Stdin = strings.NewReader(initSQL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 init failed: %v: %s", err, out)
	}

	// Count sqlite3 calls to verify schema caching (scan 1 = 2 calls, scan 2 = 1 call).
	var sqlCalls atomic.Int64
	origRun := sqlite3RunFn
	setConst(t, &sqlite3RunFn, func(p, q string) ([]byte, error) {
		sqlCalls.Add(1)
		return origRun(p, q)
	})

	tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(root, "usage.json"), HomeDir: root})
	tr.mu.Lock()
	tr.ensureLoaded()
	tr.scanOneHermesDBLocked(dbPath, cutoff)
	tr.mu.Unlock()

	assertEq(t, sqlCalls.Load(), int64(2)) // 1 probe + 1 query
	rep1 := tr.Query(30*86400, "agent", "hermes", false, now)
	// Total input: 1000+2000 (s-multi) + 500 (s-null-act) + 300 (s-iso) + 900 (s-old) = 4700.
	assertEq(t, rep1.Totals.Input, int64(4700))
	assertEq(t, rep1.Totals.Output, int64(470))

	// Now update ONLY t2 in s-multi (while t1 stays old at now-5000 and sessions.last_activity_at stays at now-5000!):
	// Incremental query MUST still include t1 + t2 so cumulative delta is exact (+500 input, NOT negative/undercounted!).
	upd := exec.Command(bin, dbPath)
	upd.Stdin = strings.NewReader(fmt.Sprintf(
		"UPDATE session_model_usage SET input_tokens = 2500, output_tokens = 250, api_call_count = 2, actual_cost_usd = 0.25, last_seen = %d WHERE session_id = 's-multi' AND task = 't2';",
		now+30,
	))
	if out, err := upd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 update failed: %v: %s", err, out)
	}
	// Ensure mtime changes.
	_ = os.Chtimes(dbPath, time.Unix(now+31, 0), time.Unix(now+31, 0))

	callsBefore := sqlCalls.Load()
	tr.mu.Lock()
	tr.scanOneHermesDBLocked(dbPath, cutoff)
	tr.mu.Unlock()
	assertEq(t, sqlCalls.Load()-callsBefore, int64(1)) // Cached schema -> 0 probe calls!

	rep2 := tr.Query(30*86400, "agent", "hermes", false, now+60)
	assertEq(t, rep2.Totals.Input, int64(4700+500))
	assertEq(t, rep2.Totals.Output, int64(470+50))

	// Schema cache invalidation test: poison cached schema with nonexistent column and verify automatic re-probe succeeds!
	tr.mu.Lock()
	tr.hermesSchemas[dbPath].hasGitRepoRoot = true // column does not exist in this test DB -> triggers SQL error!
	tr.mu.Unlock()
	_ = os.Chtimes(dbPath, time.Unix(now+40, 0), time.Unix(now+40, 0))
	callsBeforeInvalid := sqlCalls.Load()
	tr.mu.Lock()
	tr.scanOneHermesDBLocked(dbPath, cutoff)
	tr.mu.Unlock()
	// Failed query (1) + re-probe (1) + retry query (1) = 3 calls, and cached schema is repaired!
	assertEq(t, sqlCalls.Load()-callsBeforeInvalid, int64(3))
	tr.mu.Lock()
	repaired := tr.hermesSchemas[dbPath] != nil && !tr.hermesSchemas[dbPath].hasGitRepoRoot
	tr.mu.Unlock()
	if !repaired {
		t.Fatal("expected poisoned hermes schema cache entry to be invalidated and re-probed")
	}

	// Corrupt DB file fails cleanly without panic.
	badDB := filepath.Join(root, ".hermes", "corrupt.db")
	if err := os.WriteFile(badDB, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	tr.scanOneHermesDBLocked(badDB, cutoff)
	tr.mu.Unlock()
}

func Test10WHW2_GeminiAndAmpFastParserEquivalenceAndCorrupt(t *testing.T) {
	t.Parallel()

	// 1. Gemini legacy JSON: exact DeepEqual against json.Unmarshal.
	geminiPayload := []byte(`{
		"sessionId": "sess-\"escaped\"-1",
		"projectHash": "abc123",
		"startTime": "2026-12-13T20:00:00Z",
		"lastUpdated": "2026-12-13T20:10:00Z",
		"kind": "main",
		"summary": "Fix \"quotes\" & \\slashes\\ \u00e9",
		"directories": ["/src/a", "/src/b\"c"],
		"extraIgnored": {"nested": [1, true, null, {"deep": "giant blob"}]},
		"messages": [
			{"id": "u1", "timestamp": "2026-12-13T20:00:00Z", "type": "user", "content": [{"text": "hello \"world\""}]},
			{"id": "g1", "timestamp": "2026-12-13T20:01:00Z", "type": "gemini", "model": "gemini-2.5-pro", "content": "big reply", "thoughts": ["t1"], "tokens": {"input": 1000, "output": 200, "cached": 400, "thoughts": 50, "tool": 10, "total": 1260}, "toolCalls": [{"id": "tc1", "status": "success", "args": {"huge": "blob"}}, {"id": "tc2", "status": "executing"}]},
			{"id": "g2", "timestamp": "2026-12-13T20:02:00Z", "type": "gemini", "model": "gemini-2.5-pro", "tokens": null}
		]
	}`)
	var wantGemini geminiLegacySession
	if err := json.Unmarshal(geminiPayload, &wantGemini); err != nil {
		t.Fatal(err)
	}
	gotGemini, ok := parseGeminiLegacySessionFast(geminiPayload)
	if !ok {
		t.Fatal("parseGeminiLegacySessionFast returned false on valid JSON")
	}
	if !reflectDeepEqual(gotGemini, wantGemini) {
		t.Fatalf("Gemini fast parse mismatch:\ngot:  %+v\nwant: %+v", gotGemini, wantGemini)
	}

	// 2. Amp thread JSON (ledger format, empty events array, message-usage format): exact DeepEqual.
	ampPayloads := []string{
		`{
			"id": "T-1",
			"title": "Amp \"Title\"",
			"cwd": "/src/amp",
			"workspace": {"rootPath": "/src/ws"},
			"env": {"initial": {"trees": [{"uri": "file:///src/tree1"}, {"uri": "/src/tree2"}]}},
			"usageLedger": {"events": [
				{"id": "e1", "timestamp": "2026-12-13T20:00:00Z", "model": "claude-sonnet-5-5", "tokens": {"input": 1200, "output": 300, "total": 1500}, "toMessageId": 1, "credits": 0.25},
				{"id": "e2", "timestamp": 1797192000000, "model": "gpt-5", "tokens": {"input": 500, "output": 100}, "toMessageId": null, "credits": null}
			]},
			"messages": [
				{"role": "assistant", "messageId": 1, "timestamp": "2026-12-13T20:00:00Z", "model": "claude-sonnet-5-5", "content": [{"text": "huge"}], "usage": {"inputTokens": 1200, "outputTokens": 300, "cacheCreationInputTokens": 100, "cacheReadInputTokens": 5000, "reasoningTokens": 20, "totalTokens": 6600, "model": "claude-sonnet-5-5", "timestamp": 1797192000000, "credits": 0.25}},
				{"role": "assistant", "messageId": "msg-str-2", "timestamp": 1797192060, "usage": null}
			]
		}`,
		`{"id":"T-empty-ledger","usageLedger":{"events":[]},"messages":[]}`,
		`{"id":"T-null-ledger","usageLedger":{"events":null},"messages":[{"role":"assistant","messageId":"m1","usage":{"inputTokens":400,"outputTokens":50,"credits":0.05}}]}`,
	}
	for idx, raw := range ampPayloads {
		var wantAmp ampThread
		if err := json.Unmarshal([]byte(raw), &wantAmp); err != nil {
			t.Fatalf("amp fixture %d invalid: %v", idx, err)
		}
		gotAmp, ok := parseAmpThreadFast([]byte(raw))
		if !ok {
			t.Fatalf("parseAmpThreadFast returned false on fixture %d", idx)
		}
		if !reflectDeepEqual(gotAmp, wantAmp) {
			t.Fatalf("Amp fixture %d mismatch:\ngot:  %#v\nwant: %#v", idx, gotAmp, wantAmp)
		}
	}

	// 3. Corrupt / truncated JSON bad conditions never panic and cleanly fail.
	corruptInputs := [][]byte{
		[]byte(``),
		[]byte(`{`),
		[]byte(`[]`),
		[]byte(`null`),
		[]byte(`{"sessionId":"abc","messages":[{"id":"m1","content":"unterminated`),
		[]byte(`{"id":"T-bad","messages":[{"role":"assistant","usage":{"inputTokens":123`),
		[]byte(`{"id":"T-bad","usageLedger":{"events":[{"id":"e1","tokens":{"input":`),
	}
	for i, bad := range corruptInputs {
		if _, ok := parseGeminiLegacySessionFast(bad); ok {
			t.Fatalf("corrupt Gemini input %d unexpectedly returned ok=true", i)
		}
		if _, ok := parseAmpThreadFast(bad); ok {
			t.Fatalf("corrupt Amp input %d unexpectedly returned ok=true", i)
		}
	}
}

func Test10WHW2_GeminiDiscoveryEquivalence(t *testing.T) {
	t.Parallel()
	gDir := filepath.Join(t.TempDir(), ".gemini")
	mustTouch := func(rel string) string {
		p := filepath.Join(gDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1 := mustTouch("tmp/proj-b/chats/session-1.jsonl")
	p2 := mustTouch("tmp/proj-a/chats/session-2.json")
	p3 := mustTouch("tmp/proj-a/chats/parent-1/sub-a.jsonl")
	p4 := mustTouch("tmp/proj-a/chats/parent-1/sub-b.json")
	// Non-matching files that must be ignored:
	mustTouch("tmp/proj-a/chats/not-a-session.json")
	mustTouch("tmp/proj-a/chats/session-3.txt")
	mustTouch("tmp/proj-a/chats/parent-1/readme.md")

	got := discoverGeminiSessionFiles(gDir)
	assertEq(t, len(got), 4)
	wantOrder := []string{p3, p4, p2, p1}
	for i, want := range wantOrder {
		assertEq(t, got[i].path, want)
		if got[i].info == nil {
			t.Fatalf("expected captured FileInfo for %s", want)
		}
	}
	assertEq(t, got[0].isSubagent, true)
	assertEq(t, got[0].parentSessionID, "parent-1")
	assertEq(t, got[0].projectDir, "proj-a")
	assertEq(t, got[2].isSubagent, false)
	assertEq(t, got[2].isJSONL, false)
	assertEq(t, got[3].projectDir, "proj-b")
}

func Test10WHW2_OpenCodeStreamingEquivalenceAndBadConditions(t *testing.T) {
	bin := findSQLite3()
	if bin == "" {
		t.Skip("sqlite3 binary not available")
	}
	now := int64(1797780000)
	cutoff := now - 30*86400
	prices := defaultPriceTable()

	// 1. 1.x schema with 5,000 rows (> old 4,000-row batch!), object model vs modelID/providerID,
	//    invalid JSON row, control chars 0x1e/0x1f inside data, user role row, missing completed.
	db1 := filepath.Join(t.TempDir(), "opencode.db")
	var sb strings.Builder
	sb.WriteString(`
PRAGMA synchronous=OFF;
CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT);
CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);
INSERT INTO session VALUES ('s1', '/src/repo-1', 'Title 1');
BEGIN TRANSACTION;
`)
	baseMS := (now - 10*86400) * 1000
	const totalValid = 5000
	for i := 0; i < totalValid; i++ {
		tsMS := baseMS + int64(i)*1000
		var data string
		if i%2 == 0 {
			data = fmt.Sprintf(`{"role":"assistant","model":{"id":"claude-sonnet-5-5","providerID":"openrouter"},"path":{"cwd":"/src/override"},"time":{"completed":%d},"tokens":{"input":100,"output":20,"reasoning":5,"cache":{"read":50,"write":10}},"cost":0.01}`, tsMS)
		} else {
			data = fmt.Sprintf(`{"role":"assistant","modelID":"gpt-5","providerID":"openai","time":{"completed":%d},"tokens":{"input":200,"output":40,"reasoning":0,"cache":{"read":0,"write":0}}}`, tsMS)
		}
		fmt.Fprintf(&sb, "INSERT INTO message VALUES ('m-%05d', 's1', %d, %d, '%s');\n", i, tsMS-500, tsMS, data)
	}
	// Bad/filtered rows that must be cleanly ignored or sanitized:
	fmt.Fprintf(&sb, "INSERT INTO message VALUES ('m-user', 's1', %d, %d, '{\"role\":\"user\",\"time\":{\"completed\":%d},\"tokens\":{\"input\":999}}');\n", baseMS, baseMS, baseMS)
	fmt.Fprintf(&sb, "INSERT INTO message VALUES ('m-corrupt', 's1', %d, %d, '{\"role\":\"assistant\", corrupt json');\n", baseMS, baseMS)
	fmt.Fprintf(&sb, "INSERT INTO message VALUES ('m-nocomp', 's1', %d, %d, '{\"role\":\"assistant\",\"tokens\":{\"input\":999}}');\n", baseMS, baseMS)
	fmt.Fprintf(&sb, "INSERT INTO message VALUES ('m-ctrl', 's1', %d, %d, '{\"role\":\"assistant\",\"modelID\":\"gpt-5\",\"providerID\":\"openai\",\"note\":\"a'||char(30)||'b'||char(31)||'c\",\"time\":{\"completed\":%d},\"tokens\":{\"input\":50,\"output\":10},\"cost\":0}');\n", baseMS, baseMS, baseMS+9999999)
	sb.WriteString("COMMIT;\n")

	cmd := exec.Command(bin, db1)
	cmd.Stdin = strings.NewReader(sb.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 init failed: %v: %s", err, out)
	}

	stats := statOpenCodeDBs([]string{db1})
	res := executeOpenCodeScanJob(openCodeScanJob{stat: stats[0]}, cutoff, prices)
	if !res.updated {
		t.Fatal("expected res.updated=true")
	}
	assertEq(t, len(res.buckets), totalValid+1) // 5000 valid + m-ctrl
	var sumIn, sumOut, sumCR, sumCW, sumReason int64
	var orCount, oaCount, overrideCount int
	for _, bk := range res.buckets {
		sumIn += bk.usage.Input
		sumOut += bk.usage.Output
		sumCR += bk.usage.CacheRead
		sumCW += bk.usage.CacheWrite
		sumReason += bk.usage.Reasoning
		if bk.provider == "openrouter" {
			orCount++
		}
		if bk.provider == "openai" {
			oaCount++
		}
		if bk.repo == "override" {
			overrideCount++
		}
	}
	assertEq(t, sumIn, int64(2500*100+2500*200+50))
	assertEq(t, sumOut, int64(2500*(20+5)+2500*40+10))
	assertEq(t, sumReason, int64(2500*5))
	assertEq(t, sumCR, int64(2500*50))
	assertEq(t, sumCW, int64(2500*10))
	assertEq(t, orCount, 2500)
	assertEq(t, oaCount, 2501)
	assertEq(t, overrideCount, 2500)

	// 2. Corrupt DB file must not set updated=true.
	badDB := filepath.Join(t.TempDir(), "opencode.db")
	if err := os.WriteFile(badDB, []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	badStats := statOpenCodeDBs([]string{badDB})
	badRes := executeOpenCodeScanJob(openCodeScanJob{stat: badStats[0]}, cutoff, prices)
	assertEq(t, badRes.updated, false)
}

func reflectDeepEqual(a, b any) bool {
	return reflect.DeepEqual(a, b)
}

func Test10WHW2_OpenRouterPendingReconciliationQueueAndHalfOpen(t *testing.T) {
	oldGenURL := openRouterGenerationURL
	oldHTTP := quotaOpenRouterHTTPDo
	oldMD := modelsDevCatalogURL
	oldOR := openRouterModelsCatalogURL
	oldCatHTTP := priceCatalogHTTPDo
	oldWait := openRouterGenInlineWait
	t.Cleanup(func() {
		waitAllOpenRouterGenRefreshes()
		openRouterGenerationURL = oldGenURL
		quotaOpenRouterHTTPDo = oldHTTP
		modelsDevCatalogURL = oldMD
		openRouterModelsCatalogURL = oldOR
		priceCatalogHTTPDo = oldCatHTTP
		openRouterGenInlineWait = oldWait
	})

	openRouterGenerationURL = "https://openrouter.example/api/v1/generation"
	modelsDevCatalogURL = "https://models-dev.example/api.json"
	openRouterModelsCatalogURL = "https://openrouter.example/api/v1/models"
	priceCatalogHTTPDo = func(req *http.Request) (int, []byte, error) {
		return http.StatusServiceUnavailable, nil, nil
	}
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test-key")
	t.Setenv("DSH_HOME", "")

	now := int64(1797780000)

	t.Run("delayed receipt reconciles bucket and file sum without recounting tokens", func(t *testing.T) {
		gate := make(chan struct{})
		var calls atomic.Int64
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			calls.Add(1)
			id := req.URL.Query().Get("id")
			if id == "gen-delay-1" {
				<-gate
			}
			body := fmt.Sprintf(`{"data":{"id":%q,"model":"deepseek/deepseek-v4.1-flash-1214","provider_name":"Cohere","native_tokens_prompt":10000,"native_tokens_completion":500,"total_cost":0.42,"upstream_inference_prompt_cost":0.30,"upstream_inference_completions_cost":0.12}}`, id)
			return http.StatusOK, []byte(body), nil
		}

		home := t.TempDir()
		tsMS := (now - 120) * 1000
		logPath := filepath.Join(home, ".dsh", "sessions", "decen", "s-delay", "session.jsonl")
		lines := []string{
			dshHeaderLine("s-delay", "/tmp/decen", tsMS, false, "", "", 0),
			dshReqHeaderLine(1, tsMS+5, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
			makeBenchDSHMsgWithGenID(2, tsMS, 1, 1, 10000, 500, 1000, "gen-delay-1"),
		}
		writeDSHPlainFile(t, logPath, lines, time.Unix(now-60, 0))
		statePath := filepath.Join(home, "state", "usage.json")
		catPath := filepath.Join(home, "state", "prices_catalog.json")
		_ = writePriceCatalogCache(catPath, &PriceCatalogCache{Version: priceCatalogVersion, FetchedAt: now, AttemptAt: now})

		openRouterGenInlineWait = 15 * time.Millisecond
		tr := newUsageTracker(UsageOptions{
			HomeDir:              home,
			ConfigDir:            filepath.Join(home, "cfg"),
			StatePath:            statePath,
			CatalogPath:          catPath,
			AllowNetPriceRefresh: true,
		})
		// Scan 1 exceeds 15ms grace: emits with estimate and commits offset.
		tr.Scan(now)
		rep1 := tr.Query(86400, "agent", "dsh", false, now)
		assertEq(t, rep1.Totals.Input, int64(10000))
		assertEq(t, rep1.Totals.Output, int64(500))
		assertEq(t, rep1.Totals.CacheRead, int64(1000))
		if rep1.Totals.Cost == nil || math.Abs(*rep1.Totals.Cost-0.42) < 1e-6 {
			t.Fatalf("expected estimated cost before receipt, got %v", rep1.Totals.Cost)
		}

		// Append gen-delay-2 while gen-delay-1 is still active -> must queue, not drop!
		lines = append(lines, makeBenchDSHMsgWithGenID(3, tsMS+1000, 2, 1, 2000, 100, 0, "gen-delay-2"))
		writeDSHPlainFile(t, logPath, lines, time.Unix(now-30, 0))
		tr.Scan(now + 10)

		// Unblock gen-delay-1 and wait for both gen-delay-1 and queued gen-delay-2 to finish.
		close(gate)
		waitOpenRouterGenRefresh(openRouterGenCachePathForState(statePath))

		// Scan 3 with NO file changes on disk must reconcile both exact $0.42 receipts!
		tr.Scan(now + 20)
		rep3 := tr.Query(86400, "agent", "dsh", false, now+20)
		assertEq(t, rep3.Totals.Input, int64(12000))
		assertEq(t, rep3.Totals.Output, int64(600))
		assertEq(t, rep3.Totals.CacheRead, int64(1000))
		if rep3.Totals.Cost == nil || math.Abs(*rep3.Totals.Cost-0.84) > 1e-6 {
			t.Fatalf("reconciled cost = %v, want 0.84", rep3.Totals.Cost)
		}
		tr.mu.Lock()
		tf := tr.state.Files[logPath]
		pendingLen := len(tr.state.PendingOpenRouter)
		tr.mu.Unlock()
		assertEq(t, pendingLen, 0)
		if tf == nil || tf.Ctx.Sum.Cost == nil || math.Abs(*tf.Ctx.Sum.Cost-0.84) > 1e-6 {
			t.Fatalf("TrackedFile.Ctx.Sum.Cost = %v, want 0.84", tf.Ctx.Sum.Cost)
		}
		assertEq(t, tf.Ctx.Sum.Input, int64(12000))
	})

	t.Run("half-open probes one request and clears circuit on recovery", func(t *testing.T) {
		var failMode atomic.Bool
		failMode.Store(true)
		var calls atomic.Int64
		quotaOpenRouterHTTPDo = func(req *http.Request) (int, []byte, error) {
			calls.Add(1)
			if failMode.Load() {
				return http.StatusInternalServerError, []byte(`{"error":"down"}`), nil
			}
			id := req.URL.Query().Get("id")
			return http.StatusOK, []byte(fmt.Sprintf(`{"data":{"id":%q,"model":"gpt-5","native_tokens_prompt":100,"native_tokens_completion":10,"total_cost":0.01}}`, id)), nil
		}
		cache := &OpenRouterGenCache{
			Version:      openRouterGenCacheVersion,
			Entries:      map[string]OpenRouterGenCost{},
			CircuitUntil: now + openRouterGenNegTTLTransient,
		}
		reqs := make([]openRouterGenReq, 10)
		for i := range reqs {
			reqs[i] = openRouterGenReq{id: fmt.Sprintf("gen-ho-%02d", i)}
		}
		// Still failing at half-open cooldown -> only 1 probe call before re-tripping.
		callsBefore := calls.Load()
		got := resolveOpenRouterGenerations(cache, reqs, 10, now+openRouterGenNegTTLTransient+1)
		assertEq(t, got, 0)
		assertEq(t, calls.Load()-callsBefore, int64(1))
		assertEq(t, cache.CircuitUntil, now+2*openRouterGenNegTTLTransient+1)

		// Recover at next cooldown -> probe succeeds, clears CircuitUntil, and resolves remaining IDs.
		failMode.Store(false)
		got2 := resolveOpenRouterGenerations(cache, reqs, 10, now+2*openRouterGenNegTTLTransient+2)
		assertEq(t, got2, 10)
		assertEq(t, cache.CircuitUntil, int64(0))
	})
}

func Test10WHW2_ParserNullsEscapesTrailingGarbageAndHermes(t *testing.T) {
	// 1. Gemini/Amp null array entries preserve length & Ctx.Seq positions, and match json.Unmarshal.
	gemWithNulls := []byte(`{"sessionId":"s1","summary":"utf8 日本語 🚀","directories":[null,"/a"],"messages":[null,{"id":"m1","type":"gemini","model":"gemini-2.5-pro","tokens":{"input":100,"output":20},"toolCalls":[null,{"status":"success"}]}]}`)
	var wantGem geminiLegacySession
	if err := json.Unmarshal(gemWithNulls, &wantGem); err != nil {
		t.Fatal(err)
	}
	gotGem, ok := parseGeminiLegacySessionFast(gemWithNulls)
	if !ok || !reflectDeepEqual(gotGem, wantGem) {
		t.Fatalf("Gemini null/utf8 mismatch: ok=%v got=%+v want=%+v", ok, gotGem, wantGem)
	}

	ampWithNulls := []byte(`{"id":"T-nulls","title":"utf8 café 日本語","env":{"initial":{"trees":[null,{"uri":"/t1"}]}},"usageLedger":{"events":[null,{"id":"e1","tokens":{"input":50,"output":10}}]},"messages":[null,{"role":"assistant","messageId":"m1","usage":{"inputTokens":50,"outputTokens":10}}]}`)
	var wantAmp ampThread
	if err := json.Unmarshal(ampWithNulls, &wantAmp); err != nil {
		t.Fatal(err)
	}
	gotAmp, ok := parseAmpThreadFast(ampWithNulls)
	if !ok || !reflectDeepEqual(gotAmp, wantAmp) {
		t.Fatalf("Amp null/utf8 mismatch: ok=%v got=%#v want=%#v", ok, gotAmp, wantAmp)
	}

	// 2. Reject invalid escapes (\q), control chars, and trailing garbage in skipped & parsed fields.
	badJSONs := [][]byte{
		[]byte(`{"sessionId":"s1","content":"bad\qescape","messages":[{"id":"m1","type":"gemini","tokens":{"input":10}}]}`),
		[]byte(`{"sessionId":"s1","messages":[]} trailing`),
		[]byte(`{"sessionId":"s1","content":"raw` + "\x01" + `ctrl","messages":[]}`),
		[]byte(`{"id":"T-1","extra":"bad\u12zz","messages":[{"role":"assistant","usage":{"inputTokens":10}}]}`),
		[]byte(`{"id":"T-1","messages":[123]}`),
	}
	for i, bad := range badJSONs {
		if _, ok := parseGeminiLegacySessionFast(bad); ok {
			t.Fatalf("badJSONs[%d] unexpectedly accepted by parseGeminiLegacySessionFast", i)
		}
		if _, ok := parseAmpThreadFast(bad); ok {
			t.Fatalf("badJSONs[%d] unexpectedly accepted by parseAmpThreadFast", i)
		}
		if _, _, _, _, _, ok := parseOpenCodeDataJSON(bad, false, 0, "", nil); ok {
			t.Fatalf("badJSONs[%d] unexpectedly accepted by parseOpenCodeDataJSON", i)
		}
	}

	// 3. Agy escaped conversationId and multiple occurrences in one line.
	var actx ParseCtx
	var aout ParseOut
	actx.Session = "parent"
	parseAgyLine([]byte(`{"source":"TOOL","tool":"invoke_subagent","conversationId":"","ok":"x","nested":{"conversationId":"child\"escaped","conversation_id":"child-2"}}`), &actx, defaultPriceTable(), &aout)
	if !contains(actx.ChildSessions, `child"escaped`) || !contains(actx.ChildSessions, "child-2") {
		t.Fatalf("expected escaped and second ChildSessions, got %+v", actx.ChildSessions)
	}

	// 4. OpenCode untyped schema with escaped role ("assist\u0061nt") must NOT be dropped.
	bin := findSQLite3()
	if bin == "" {
		return
	}
	now := int64(1797780000)
	cutoff := now - 30*86400
	ocDB := filepath.Join(t.TempDir(), "opencode.db")
	ocSQL := fmt.Sprintf(`
CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT);
CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);
INSERT INTO session VALUES ('s1', '/src/repo-oc', 'Title');
INSERT INTO message VALUES ('m-esc', 's1', %d, %d, '{"role":"assist\u0061nt","modelID":"gpt-5","providerID":"openai","time":{"completed":%d},"tokens":{"input":333,"output":44}}');
INSERT INTO message VALUES ('m-badq', 's1', %d, %d, '{"role":"assistant","note":"bad\q","time":{"completed":%d},"tokens":{"input":999,"output":99}}');
`, (now-60)*1000, (now-60)*1000, (now-60)*1000, (now-60)*1000, (now-60)*1000, (now-60)*1000)
	cmd := exec.Command(bin, ocDB)
	cmd.Stdin = strings.NewReader(ocSQL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 init ocDB failed: %v: %s", err, out)
	}
	ocRes := executeOpenCodeScanJob(openCodeScanJob{stat: statOpenCodeDBs([]string{ocDB})[0]}, cutoff, defaultPriceTable())
	assertEq(t, len(ocRes.buckets), 1)
	assertEq(t, ocRes.buckets[0].usage.Input, int64(333))
	assertEq(t, ocRes.buckets[0].usage.Output, int64(44))

	// 5. Hermes legacy schema (started_at only) retains cutoff & tracks schema_version across additive migrations.
	hRoot := t.TempDir()
	hDB := filepath.Join(hRoot, ".hermes", "state.db")
	if err := os.MkdirAll(filepath.Dir(hDB), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERMES_HOME", filepath.Dir(hDB))
	legacySQL := fmt.Sprintf(`
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	model TEXT,
	started_at REAL NOT NULL,
	input_tokens INTEGER DEFAULT 0,
	output_tokens INTEGER DEFAULT 0
);
INSERT INTO sessions VALUES ('h-old-live', 'gpt-5', %d, 100, 10);
INSERT INTO sessions VALUES ('h-newer', 'gpt-5', %d, 200, 20);
`, now-1000, now-10)
	cmd = exec.Command(bin, hDB)
	cmd.Stdin = strings.NewReader(legacySQL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 init hDB failed: %v: %s", err, out)
	}
	tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(hRoot, "usage.json"), HomeDir: hRoot})
	tr.mu.Lock()
	tr.ensureLoaded()
	tr.scanOneHermesDBLocked(hDB, cutoff)
	tr.mu.Unlock()
	repH1 := tr.Query(30*86400, "agent", "hermes", false, now)
	assertEq(t, repH1.Totals.Input, int64(300))

	// Update older live session AND perform an additive migration (add cache_read_tokens + session_model_usage)!
	migSQL := `
ALTER TABLE sessions ADD COLUMN cache_read_tokens INTEGER DEFAULT 0;
UPDATE sessions SET input_tokens = 250, cache_read_tokens = 500 WHERE id = 'h-old-live';
CREATE TABLE session_model_usage (
	session_id TEXT NOT NULL,
	model TEXT NOT NULL,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (session_id, model)
);
INSERT INTO session_model_usage VALUES ('h-newer', 'gpt-5', 200, 20, 75);
`
	cmd = exec.Command(bin, hDB)
	cmd.Stdin = strings.NewReader(migSQL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 migrate hDB failed: %v: %s", err, out)
	}
	_ = os.Chtimes(hDB, time.Unix(now+5, 0), time.Unix(now+5, 0))
	tr.mu.Lock()
	tr.scanOneHermesDBLocked(hDB, cutoff)
	tr.mu.Unlock()
	repH2 := tr.Query(30*86400, "agent", "hermes", false, now+5)
	assertEq(t, repH2.Totals.Input, int64(450))
	assertEq(t, repH2.Totals.CacheRead, int64(575))
}
