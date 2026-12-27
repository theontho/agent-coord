package meter

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runExtraScanForTest(tr *UsageTracker, now int64) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.ensureLoaded()
	cutoff := now - int64(tr.opts.Retention)*86400
	tr.scanExtraAgentsLocked(cutoff)
	tr.lastScan = now
	tr.saveLocked()
}

func TestGrokDesktopParserAndIncrementalTracking(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	ts1 := "2026-12-13T20:30:02Z"
	ts2 := "2026-12-13T20:59:33Z"
	ts3 := "2026-12-13T21:01:00Z"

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

	// Session 1: mimics real macOS Grok Build Desktop edge case:
	// - turn[0]: zero-token turnNumber=1
	// - turn[1]: turnNumber=2 with turnId="usage:..." (no costUsdTicks)
	// - turn[2]: DUPLICATE turnNumber=2 with distinct turnId (with costUsdTicks)
	ses1 := ".grok/agent-host/sessions/e2872638-0171-4e0a-92b4-4b133ead86f3/"
	mustWrite(ses1+"meta.json", `{
		"schemaVersion": 1,
		"sessionId": "e2872638-0171-4e0a-92b4-4b133ead86f3",
		"title": "Memory Pressure Investigation",
		"workspacePaths": ["/Users/mac/work/vitals"],
		"createdAtMs": 1797195000000,
		"updatedAtMs": 1797199990000
	}`)
	mustWrite(ses1+"grok-session-model", "grok-4.7\n")
	mustWrite(ses1+"grok-last-active-at", time.Unix(now-10, 0).UTC().Format(time.RFC3339)+"\n")
	usage1Path := mustWrite(ses1+"usage.json", `{
		"sessionId": "e2872638-0171-4e0a-92b4-4b133ead86f3",
		"updatedAt": "`+ts2+`",
		"turns": [
			{
				"turnNumber": 1,
				"turnId": "b42ce7ab-1",
				"endedAt": "`+ts1+`",
				"inputTokens": 0,
				"outputTokens": 0,
				"cachedReadTokens": 0,
				"cacheCreationTokens": 0,
				"reasoningTokens": 0
			},
			{
				"turnNumber": 2,
				"turnId": "usage:b42ce7ab-1",
				"endedAt": "`+ts1+`",
				"inputTokens": 67410,
				"outputTokens": 824,
				"cachedReadTokens": 46976,
				"cacheCreationTokens": 0,
				"reasoningTokens": 557,
				"primaryModelId": "grok-4.7"
			},
			{
				"turnNumber": 2,
				"turnId": "cf5916f9-2",
				"endedAt": "`+ts2+`",
				"inputTokens": 162506,
				"outputTokens": 4670,
				"cachedReadTokens": 152960,
				"cacheCreationTokens": 100,
				"reasoningTokens": 2509,
				"costUsdTicks": 500000000,
				"primaryModelId": "grok-4.7"
			}
		]
	}`)

	// Session 2: multi-model turn under agent-host-daemon.
	ses2 := ".grok/agent-host-daemon/sessions/multi-model-ses/"
	mustWrite(ses2+"meta.json", `{"sessionId":"multi-model-ses","title":"Multi Model","workspacePaths":["/src/repo-multi"]}`)
	mustWrite(ses2+"usage.json", `{
		"sessionId": "multi-model-ses",
		"updatedAt": "`+ts2+`",
		"turns": [
			{
				"turnNumber": 1,
				"turnId": "mm-1",
				"endedAt": "`+ts2+`",
				"inputTokens": 1500,
				"outputTokens": 300,
				"cachedReadTokens": 500,
				"primaryModelId": "grok-4.7",
				"modelUsage": {
					"grok-4.7": {"inputTokens": 1000, "cachedReadTokens": 400, "outputTokens": 200, "reasoningTokens": 50, "costUsdTicks": 200000000},
					"claude-sonnet-5-5": {"inputTokens": 500, "cachedReadTokens": 100, "outputTokens": 100, "reasoningTokens": 0}
				}
			}
		]
	}`)

	// Session 3: already tracked by Grok CLI (~/.grok/sessions/*/*/events.jsonl) -> must NOT double-count.
	mustWrite(".grok/sessions/%2Fsrc%2Frepo-cli/cli-dup-ses/events.jsonl",
		`{"type":"turn_started","session_id":"cli-dup-ses","model_id":"grok-4"}`+"\n"+`{"type":"turn_ended"}`+"\n")
	mustWrite(".grok/sessions/%2Fsrc%2Frepo-cli/cli-dup-ses/usage.json",
		`{"sessionId":"cli-dup-ses","turns":[{"turnNumber":1,"primaryModelId":"grok-4","endedAt":"`+ts1+`","inputTokens":1000,"cachedReadTokens":200,"outputTokens":100,"costUsdTicks":100000000}]}`)
	mustWrite(".grok/agent-host/sessions/cli-dup-ses/usage.json",
		`{"sessionId":"cli-dup-ses","turns":[{"turnNumber":1,"turnId":"dup-1","primaryModelId":"grok-4","endedAt":"`+ts1+`","inputTokens":1000,"cachedReadTokens":200,"outputTokens":100,"costUsdTicks":100000000}]}`)

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	// Scan CLI first, then extra agents.
	tr.Scan(now)
	runExtraScanForTest(tr, now)

	rep := tr.Query(7*86400, "agent", "grok", true, now)
	assertEq(t, len(rep.Rows), 1)
	row := rep.Rows[0]
	// Expected fresh input:
	//   ses1 turn[1]: 67410 - 46976 = 20434
	//   ses1 turn[2]: 162506 - 152960 = 9546
	//   ses2 grok-4.7: 1000 - 400 = 600; claude-sonnet-5-5: 500 - 100 = 400
	//   ses3 (CLI only, not doubled): 1000 - 200 = 800
	//   total fresh input = 31780
	assertEq(t, row.Input, int64(31780))
	// CacheRead: 46976 + 152960 + 400 + 100 + 200 = 200636
	assertEq(t, row.CacheRead, int64(200636))
	// CacheWrite: 100
	assertEq(t, row.CacheWrite, int64(100))
	// Output: 824 + 4670 + 200 + 100 + 100 = 5894
	assertEq(t, row.Output, int64(5894))
	// Reasoning: 557 + 2509 + 50 = 3116
	assertEq(t, row.Reasoning, int64(3116))
	// Turns: ses1 (2 non-zero) + ses2 (1 multi-model turn) + ses3 (1) = 4
	assertEq(t, row.Turns, int64(4))
	// ses1 turn[1] omits costUsdTicks, so grok-4.7 falls back to default list pricing.
	if row.Unpriced || row.Cost == nil || *row.Cost <= 0 {
		t.Fatalf("expected priced grok-4.7 fallback cost, got cost=%v unpriced=%v", row.Cost, row.Unpriced)
	}

	// Verify repo grouping picked up "vitals" from meta.json workspacePaths.
	byRepo := tr.Query(7*86400, "repo", "grok", false, now)
	repos := map[string]UsageRow{}
	for _, r := range byRepo.Rows {
		repos[r.Key] = r
	}
	if _, ok := repos["vitals"]; !ok {
		t.Fatalf("expected repo 'vitals' from meta.json, got %+v", byRepo.Rows)
	}
	if _, ok := repos["repo-multi"]; !ok {
		t.Fatalf("expected repo 'repo-multi', got %+v", byRepo.Rows)
	}
	assertEq(t, repos["repo-cli"].Input, int64(800)) // not doubled!

	// Verify live session reported for ses1.
	foundLive := false
	for _, ls := range rep.Live {
		if ls.Session == "e2872638-0171-4e0a-92b4-4b133ead86f3" {
			foundLive = true
			assertEq(t, ls.Repo, "vitals")
			assertEq(t, ls.Title, "Memory Pressure Investigation")
			assertEq(t, ls.Model, "grok-4.7")
		}
	}
	if !foundLive {
		t.Fatalf("expected live session for ses1, got %+v", rep.Live)
	}

	// Reload from persisted state and rescan unchanged: must be idempotent.
	tr2 := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr2.Scan(now + 60)
	runExtraScanForTest(tr2, now+60)
	rep2 := tr2.Query(7*86400, "agent", "grok", false, now+60)
	assertEq(t, rep2.Totals.Total, rep.Totals.Total)
	assertEq(t, rep2.Totals.Turns, rep.Totals.Turns)

	// Append turn 3 to ses1 usage.json and rescan: ONLY the new turn is added.
	updated := `{
		"sessionId": "e2872638-0171-4e0a-92b4-4b133ead86f3",
		"updatedAt": "` + ts3 + `",
		"turns": [
			{"turnNumber": 1, "turnId": "b42ce7ab-1", "endedAt": "` + ts1 + `", "inputTokens": 0, "outputTokens": 0},
			{"turnNumber": 2, "turnId": "usage:b42ce7ab-1", "endedAt": "` + ts1 + `", "inputTokens": 67410, "outputTokens": 824, "cachedReadTokens": 46976, "reasoningTokens": 557, "primaryModelId": "grok-4.7"},
			{"turnNumber": 2, "turnId": "cf5916f9-2", "endedAt": "` + ts2 + `", "inputTokens": 162506, "outputTokens": 4670, "cachedReadTokens": 152960, "cacheCreationTokens": 100, "reasoningTokens": 2509, "costUsdTicks": 500000000, "primaryModelId": "grok-4.7"},
			{"turnNumber": 3, "turnId": "new-turn-3", "endedAt": "` + ts3 + `", "inputTokens": 5000, "outputTokens": 400, "cachedReadTokens": 3000, "reasoningTokens": 100, "costUsdTicks": 100000000, "primaryModelId": "grok-4.7"}
		]
	}`
	if err := os.WriteFile(usage1Path, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	runExtraScanForTest(tr2, now+120)
	rep3 := tr2.Query(7*86400, "agent", "grok", false, now+120)
	assertEq(t, rep3.Totals.Input, int64(31780+2000))
	assertEq(t, rep3.Totals.CacheRead, int64(200636+3000))
	assertEq(t, rep3.Totals.Output, int64(5894+400))
	assertEq(t, rep3.Totals.Turns, int64(5))
}

func TestAmpParserAndIncrementalTracking(t *testing.T) {
	root := t.TempDir()
	now := int64(1797200000)
	ts1 := "2026-12-13T20:30:00Z"
	ts2 := "2026-12-13T20:45:00Z"
	ts3 := "2026-12-13T21:00:00Z"

	t.Setenv("AMP_DATA_DIR", "")
	t.Setenv("XDG_DATA_HOME", "")

	// First verify clean no-op when ~/.local/share/amp/threads does not exist.
	statePath := filepath.Join(root, "state", "usage.json")
	trEmpty := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root})
	runExtraScanForTest(trEmpty, now)
	if rep := trEmpty.Query(7*86400, "agent", "amp", false, now); len(rep.Rows) != 0 {
		t.Fatalf("expected 0 amp rows when threads dir missing, got %+v", rep.Rows)
	}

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

	// Thread 1: usageLedger.events format (joins cache tokens from assistant messages,
	// must NOT double-count messages[].usage).
	t1Path := mustWrite(".local/share/amp/threads/T-ledger.json", `{
		"id": "T-ledger",
		"title": "Fix parser",
		"workspace": {"rootPath": "/src/amp-repo"},
		"usageLedger": {
			"events": [
				{
					"id": "e1",
					"timestamp": "`+ts1+`",
					"model": "claude-sonnet-5-5",
					"tokens": {"input": 1200, "output": 340},
					"toMessageId": 1,
					"credits": 0.25
				}
			]
		},
		"messages": [
			{"role": "user", "messageId": 0},
			{
				"role": "assistant",
				"messageId": 1,
				"usage": {
					"inputTokens": 1200,
					"outputTokens": 340,
					"cacheCreationInputTokens": 500,
					"cacheReadInputTokens": 7000
				}
			}
		]
	}`)

	// Thread 2 (nested subdir): newer message-level usage format (no usageLedger),
	// with env.initial.trees URI and one totalTokens-only assistant message.
	mustWrite(".local/share/amp/threads/sub/T-messages.json", `{
		"id": "T-messages",
		"env": {"initial": {"trees": [{"uri": "file:///src/tree-repo"}]}},
		"messages": [
			{"role": "user", "messageId": 1},
			{
				"role": "assistant",
				"messageId": 10,
				"timestamp": "`+ts2+`",
				"model": "gpt-5",
				"usage": {
					"inputTokens": 1000,
					"outputTokens": 200,
					"cacheCreationInputTokens": 300,
					"cacheReadInputTokens": 4000,
					"credits": 0.15
				}
			},
			{
				"role": "assistant",
				"messageId": "m11",
				"usage": {
					"model": "claude-haiku-5-5",
					"totalTokens": 500,
					"timestamp": "`+ts2+`"
				}
			}
		]
	}`)

	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	runExtraScanForTest(tr, now)

	rep := tr.Query(7*86400, "agent", "amp", false, now)
	assertEq(t, len(rep.Rows), 1)
	r := rep.Rows[0]
	// Input: 1200 (T-ledger) + 1000 (T-messages m10) + 500 (T-messages m11 totalTokens) = 2700
	assertEq(t, r.Input, int64(2700))
	// Output: 340 + 200 = 540
	assertEq(t, r.Output, int64(540))
	// CacheRead: 7000 + 4000 = 11000
	assertEq(t, r.CacheRead, int64(11000))
	// CacheWrite: 500 + 300 = 800
	assertEq(t, r.CacheWrite, int64(800))
	assertEq(t, r.Turns, int64(3))
	// Cost: $0.25 (e1) + $0.15 (m10) + 500 * $0.10/1e6 (m11 haiku-5-5) = $0.40005
	if r.Cost == nil || math.Abs(*r.Cost-0.40005) > 1e-6 {
		t.Fatalf("amp cost = %v, want ~0.40005", r.Cost)
	}

	byRepo := tr.Query(7*86400, "repo", "amp", false, now)
	repos := map[string]bool{}
	for _, rr := range byRepo.Rows {
		repos[rr.Key] = true
	}
	if !repos["amp-repo"] || !repos["tree-repo"] {
		t.Fatalf("expected amp-repo and tree-repo, got %+v", byRepo.Rows)
	}

	// Reload from disk and rescan unchanged -> idempotent.
	tr2 := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	runExtraScanForTest(tr2, now+60)
	rep2 := tr2.Query(7*86400, "agent", "amp", false, now+60)
	assertEq(t, rep2.Totals.Total, rep.Totals.Total)

	// Append event e2 to T-ledger.json -> only delta added.
	updatedT1 := `{
		"id": "T-ledger",
		"title": "Fix parser",
		"workspace": {"rootPath": "/src/amp-repo"},
		"usageLedger": {
			"events": [
				{"id": "e1", "timestamp": "` + ts1 + `", "model": "claude-sonnet-5-5", "tokens": {"input": 1200, "output": 340}, "toMessageId": 1, "credits": 0.25},
				{"id": "e2", "timestamp": "` + ts3 + `", "model": "claude-sonnet-5-5", "tokens": {"input": 600, "output": 100}, "toMessageId": 2, "credits": 0.10}
			]
		},
		"messages": [
			{"role": "assistant", "messageId": 1, "usage": {"cacheCreationInputTokens": 500, "cacheReadInputTokens": 7000}},
			{"role": "assistant", "messageId": 2, "usage": {"cacheCreationInputTokens": 0, "cacheReadInputTokens": 2000}}
		]
	}`
	if err := os.WriteFile(t1Path, []byte(updatedT1), 0o644); err != nil {
		t.Fatal(err)
	}
	runExtraScanForTest(tr2, now+120)
	rep3 := tr2.Query(7*86400, "agent", "amp", false, now+120)
	assertEq(t, rep3.Totals.Input, int64(2700+600))
	assertEq(t, rep3.Totals.Output, int64(540+100))
	assertEq(t, rep3.Totals.CacheRead, int64(11000+2000))
	assertEq(t, rep3.Totals.Turns, int64(4))

	// Test AMP_DATA_DIR override.
	customDir := filepath.Join(root, "custom-amp")
	mustWrite("custom-amp/threads/T-custom.json", `{
		"id": "T-custom",
		"messages": [{"role": "assistant", "messageId": 1, "timestamp": "`+ts3+`", "model": "gpt-5", "usage": {"inputTokens": 400, "outputTokens": 50, "credits": 0.05}}]
	}`)
	t.Setenv("AMP_DATA_DIR", customDir)
	trCustom := newUsageTracker(UsageOptions{StatePath: filepath.Join(root, "state", "custom.json"), HomeDir: root})
	runExtraScanForTest(trCustom, now+120)
	repCustom := trCustom.Query(7*86400, "agent", "amp", false, now+120)
	assertEq(t, repCustom.Totals.Input, int64(400))
	assertEq(t, repCustom.Totals.Output, int64(50))
}

func TestHermesParserAndIncrementalTracking(t *testing.T) {
	root := t.TempDir()
	now := int64(1797200000)
	t.Setenv("HERMES_HOME", "")

	// Fake sqlite3RunFn test (works even without sqlite3 binary installed):
	// Covers modern schema (sessions + session_model_usage), profile DBs,
	// incremental growth diffing, stat-cache short-circuiting, and live sessions.
	mainDB := filepath.Join(root, ".hermes", "state.db")
	profDB := filepath.Join(root, ".hermes", "profiles", "work", "state.db")
	for _, p := range []string{mainDB, profDB} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("fake-v1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	probeFull := strings.Join([]string{
		"sessions\x1fid", "sessions\x1fmodel", "sessions\x1fstarted_at", "sessions\x1fended_at",
		"sessions\x1flast_activity_at", "sessions\x1finput_tokens", "sessions\x1foutput_tokens",
		"sessions\x1fcache_read_tokens", "sessions\x1fcache_write_tokens", "sessions\x1freasoning_tokens",
		"sessions\x1fcwd", "sessions\x1fgit_branch", "sessions\x1ftitle", "sessions\x1fparent_session_id",
		"sessions\x1fapi_call_count", "sessions\x1fmessage_count", "sessions\x1factual_cost_usd",
		"sessions\x1festimated_cost_usd", "sessions\x1fcost_status",
		"session_model_usage\x1fsession_id", "session_model_usage\x1fmodel",
		"session_model_usage\x1finput_tokens", "session_model_usage\x1foutput_tokens",
		"session_model_usage\x1fcache_read_tokens", "session_model_usage\x1fcache_write_tokens",
		"session_model_usage\x1freasoning_tokens", "session_model_usage\x1fapi_call_count",
		"session_model_usage\x1factual_cost_usd", "session_model_usage\x1festimated_cost_usd",
		"session_model_usage\x1fcost_status", "session_model_usage\x1ffirst_seen", "session_model_usage\x1flast_seen",
	}, "\x1e") + "\x1e"

	probeLegacy := strings.Join([]string{
		"sessions\x1fid", "sessions\x1fmodel", "sessions\x1fstarted_at",
		"sessions\x1finput_tokens", "sessions\x1foutput_tokens", "sessions\x1fmessage_count",
	}, "\x1e") + "\x1e"

	stage := 1
	sqlCalls := 0
	setConst(t, &sqlite3RunFn, func(dbPath, sql string) ([]byte, error) {
		sqlCalls++
		if strings.Contains(sql, "sqlite_master") {
			if dbPath == mainDB {
				return []byte(probeFull), nil
			}
			return []byte(probeLegacy), nil
		}
		if dbPath == mainDB {
			if stage == 1 {
				// Row 1: ses-1 on claude-opus-5-5 with actual cost $0.10, active 15s ago
				// Row 2: ses-2 on gpt-5 with subscription-included $0.00 cost
				r1 := fmt.Sprintf("H\x1fses-1\x1fclaude-opus-5-5\x1f/src/hermes-app\x1fmain\x1fDebug SQLite\x1f\x1f%d\x1f%d\x1f3\x1f1000\x1f400\x1f5000\x1f200\x1f100\x1f0.10\x1f0.12\x1factual\x1e", now-300, now-15)
				r2 := fmt.Sprintf("H\x1fses-2\x1fgpt-5\x1f/src/hermes-app\x1f\x1fIncluded Run\x1f\x1f%d\x1f%d\x1f1\x1f800\x1f150\x1f0\x1f0\x1f0\x1f0\x1f0\x1fincluded\x1e", now-600, now-500)
				return []byte(r1 + r2), nil
			}
			// Stage 2: ses-1 grew from (1000,400,5000,200,100,calls=3,$0.10) to (2500,700,8000,200,180,calls=5,$0.22).
			// ses-2 is unchanged -> delta must be 0!
			r1 := fmt.Sprintf("H\x1fses-1\x1fclaude-opus-5-5\x1f/src/hermes-app\x1fmain\x1fDebug SQLite\x1f\x1f%d\x1f%d\x1f5\x1f2500\x1f700\x1f8000\x1f200\x1f180\x1f0.22\x1f0.25\x1factual\x1e", now-300, now+100)
			r2 := fmt.Sprintf("H\x1fses-2\x1fgpt-5\x1f/src/hermes-app\x1f\x1fIncluded Run\x1f\x1f%d\x1f%d\x1f1\x1f800\x1f150\x1f0\x1f0\x1f0\x1f0\x1f0\x1fincluded\x1e", now-600, now-500)
			return []byte(r1 + r2), nil
		}
		// Legacy profile DB: no recorded cost -> falls back to prices.Estimate("gpt-5", ...)
		r3 := fmt.Sprintf("H\x1fprof-1\x1fgpt-5\x1f\x1f\x1f\x1f\x1f%d\x1f%d\x1f2\x1f1000000\x1f100000\x1f0\x1f0\x1f0\x1f\x1f\x1f\x1e", now-200, now-200)
		return []byte(r3), nil
	})

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	runExtraScanForTest(tr, now)

	rep := tr.Query(7*86400, "agent", "hermes", true, now)
	assertEq(t, len(rep.Rows), 1)
	r := rep.Rows[0]
	assertEq(t, r.Input, int64(1001800)) // 1000 + 800 + 1000000
	assertEq(t, r.Output, int64(100550)) // 400 + 150 + 100000
	assertEq(t, r.CacheRead, int64(5000))
	assertEq(t, r.CacheWrite, int64(200))
	assertEq(t, r.Reasoning, int64(100))
	assertEq(t, r.Turns, int64(6)) // 3 + 1 + 2
	// Cost: $0.10 (ses-1 actual) + $0.00 (ses-2 included) + (1M*$1.25 + 0.1M*$10.0 = $2.25) = $2.35
	if r.Cost == nil || math.Abs(*r.Cost-2.35) > 1e-6 {
		t.Fatalf("hermes cost = %v, want 2.35", r.Cost)
	}
	if r.Unpriced {
		t.Fatalf("expected all hermes sessions priced/included, got Unpriced=true")
	}

	// Verify live sessions include ses-1 and NO synthetic DB stat entries.
	foundSes1 := false
	for _, ls := range rep.Live {
		if ls.Kind != "hermes" {
			t.Fatalf("unexpected live kind %q", ls.Kind)
		}
		if ls.Session == "ses-1" {
			foundSes1 = true
			assertEq(t, ls.Repo, "hermes-app")
			assertEq(t, ls.Branch, "main")
		}
	}
	if !foundSes1 {
		t.Fatalf("expected ses-1 in live sessions, got %+v", rep.Live)
	}

	// Reload from disk with unchanged DB files -> MUST make 0 sqlite3 calls!
	callsBefore := sqlCalls
	tr2 := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	runExtraScanForTest(tr2, now+60)
	assertEq(t, sqlCalls, callsBefore)
	rep2 := tr2.Query(7*86400, "agent", "hermes", false, now+60)
	assertEq(t, rep2.Totals.Total, rep.Totals.Total)

	// Simulate WAL growth on mainDB (stage 2): only ses-1 delta added!
	stage = 2
	if err := os.WriteFile(mainDB+"-wal", []byte("wal-growth"), 0o644); err != nil {
		t.Fatal(err)
	}
	runExtraScanForTest(tr2, now+120)
	rep3 := tr2.Query(7*86400, "agent", "hermes", false, now+120)
	assertEq(t, rep3.Totals.Input, int64(1001800+1500))
	assertEq(t, rep3.Totals.Output, int64(100550+300))
	assertEq(t, rep3.Totals.CacheRead, int64(5000+3000))
	assertEq(t, rep3.Totals.Reasoning, int64(100+80))
	assertEq(t, rep3.Totals.Turns, int64(6+2))
	if rep3.Totals.Cost == nil || math.Abs(*rep3.Totals.Cost-2.47) > 1e-6 {
		t.Fatalf("hermes stage 2 cost = %v, want 2.47", rep3.Totals.Cost)
	}
}

func TestHermesRealSQLiteEndToEnd(t *testing.T) {
	bin := findSQLite3()
	if bin == "" {
		t.Skip("sqlite3 binary not available")
	}
	root := t.TempDir()
	now := int64(1797200000)
	dbPath := filepath.Join(root, "custom-hermes", "state.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERMES_HOME", filepath.Dir(dbPath))

	initSQL := fmt.Sprintf(`
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	source TEXT NOT NULL,
	model TEXT,
	parent_session_id TEXT,
	started_at REAL NOT NULL,
	ended_at REAL,
	last_activity_at REAL,
	message_count INTEGER DEFAULT 0,
	api_call_count INTEGER DEFAULT 0,
	input_tokens INTEGER DEFAULT 0,
	output_tokens INTEGER DEFAULT 0,
	cache_read_tokens INTEGER DEFAULT 0,
	cache_write_tokens INTEGER DEFAULT 0,
	reasoning_tokens INTEGER DEFAULT 0,
	cwd TEXT,
	git_branch TEXT,
	git_repo_root TEXT,
	billing_provider TEXT,
	estimated_cost_usd REAL,
	actual_cost_usd REAL,
	cost_status TEXT,
	title TEXT
);
CREATE TABLE session_model_usage (
	session_id TEXT NOT NULL,
	model TEXT NOT NULL,
	billing_provider TEXT NOT NULL DEFAULT '',
	billing_base_url TEXT NOT NULL DEFAULT '',
	billing_mode TEXT NOT NULL DEFAULT '',
	task TEXT NOT NULL DEFAULT '',
	api_call_count INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	cache_write_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning_tokens INTEGER NOT NULL DEFAULT 0,
	estimated_cost_usd REAL NOT NULL DEFAULT 0,
	actual_cost_usd REAL NOT NULL DEFAULT 0,
	cost_status TEXT,
	cost_source TEXT,
	first_seen REAL,
	last_seen REAL,
	PRIMARY KEY (session_id, model, billing_provider, billing_base_url, billing_mode, task)
);
-- Multi-model CLI session (tracked in session_model_usage, must NOT double-count from sessions)
INSERT INTO sessions (id, source, model, started_at, last_activity_at, api_call_count, input_tokens, output_tokens, cache_read_tokens, cwd, git_branch, title)
VALUES ('cli-1', 'cli', 'claude-sonnet-5-5', %d.5, %d.5, 4, 3000, 600, 1000, '/src/real-repo', 'feat-x', 'Real SQLite Test');
INSERT INTO session_model_usage (session_id, model, api_call_count, input_tokens, output_tokens, cache_read_tokens, estimated_cost_usd, actual_cost_usd, cost_status, first_seen, last_seen)
VALUES
  ('cli-1', 'claude-sonnet-5-5', 2, 2000, 400, 1000, 0.04, 0.05, 'actual', %d.0, %d.0),
  ('cli-1', 'gpt-5', 2, 1000, 200, 0, 0.02, 0, 'estimated', %d.0, %d.0);
-- Gateway session (absolute mode: only in sessions table, no session_model_usage rows)
INSERT INTO sessions (id, source, model, started_at, ended_at, message_count, input_tokens, output_tokens, reasoning_tokens, cwd, estimated_cost_usd, cost_status)
VALUES ('gw-1', 'telegram', 'claude-haiku-5-5', %d.0, %d.0, 3, 500, 120, 40, '/src/gw-repo', 0.01, 'estimated');
`, now-500, now-100, now-500, now-200, now-150, now-100, now-400, now-300)

	cmd := exec.Command(bin, dbPath)
	cmd.Stdin = strings.NewReader(initSQL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 init failed: %v: %s", err, out)
	}

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root})
	runExtraScanForTest(tr, now)

	rep := tr.Query(7*86400, "model", "hermes", false, now)
	byModel := map[string]UsageRow{}
	for _, r := range rep.Rows {
		byModel[r.Key] = r
	}
	assertEq(t, byModel["claude-sonnet-5-5"].Input, int64(2000))
	assertEq(t, byModel["claude-sonnet-5-5"].CacheRead, int64(1000))
	assertEq(t, byModel["claude-sonnet-5-5"].Output, int64(400))
	if byModel["claude-sonnet-5-5"].Cost == nil || math.Abs(*byModel["claude-sonnet-5-5"].Cost-0.05) > 1e-6 {
		t.Fatalf("cli-1 sonnet cost = %v, want 0.05", byModel["claude-sonnet-5-5"].Cost)
	}
	assertEq(t, byModel["gpt-5"].Input, int64(1000))
	assertEq(t, byModel["gpt-5"].Output, int64(200))
	if byModel["gpt-5"].Cost == nil || math.Abs(*byModel["gpt-5"].Cost-0.02) > 1e-6 {
		t.Fatalf("cli-1 gpt-5 cost = %v, want 0.02", byModel["gpt-5"].Cost)
	}
	assertEq(t, byModel["claude-haiku-5-5"].Input, int64(500))
	assertEq(t, byModel["claude-haiku-5-5"].Output, int64(120))
	assertEq(t, byModel["claude-haiku-5-5"].Reasoning, int64(40))
	if byModel["claude-haiku-5-5"].Cost == nil || math.Abs(*byModel["claude-haiku-5-5"].Cost-0.01) > 1e-6 {
		t.Fatalf("gw-1 haiku cost = %v, want 0.01", byModel["claude-haiku-5-5"].Cost)
	}

	// Update cli-1 in SQLite and verify incremental delta.
	updCmd := exec.Command(bin, dbPath)
	updCmd.Stdin = strings.NewReader(fmt.Sprintf(
		"UPDATE session_model_usage SET input_tokens = 2500, output_tokens = 500, api_call_count = 3, actual_cost_usd = 0.07, last_seen = %d.0 WHERE session_id = 'cli-1' AND model = 'claude-sonnet-5-5';",
		now+30,
	))
	if out, err := updCmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 update failed: %v: %s", err, out)
	}
	runExtraScanForTest(tr, now+60)
	rep2 := tr.Query(7*86400, "model", "hermes", false, now+60)
	byModel2 := map[string]UsageRow{}
	for _, r := range rep2.Rows {
		byModel2[r.Key] = r
	}
	assertEq(t, byModel2["claude-sonnet-5-5"].Input, int64(2500))
	assertEq(t, byModel2["claude-sonnet-5-5"].Output, int64(500))
	assertEq(t, byModel2["claude-sonnet-5-5"].Turns, int64(3))
	if byModel2["claude-sonnet-5-5"].Cost == nil || math.Abs(*byModel2["claude-sonnet-5-5"].Cost-0.07) > 1e-6 {
		t.Fatalf("updated sonnet cost = %v, want 0.07", byModel2["claude-sonnet-5-5"].Cost)
	}
	// Other models untouched.
	assertEq(t, byModel2["gpt-5"].Input, int64(1000))
	assertEq(t, byModel2["claude-haiku-5-5"].Input, int64(500))
}

func TestGrokTwoWayDedupDesktopFirstThenCLI(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	ts1 := "2026-12-13T20:30:00Z"
	ts2 := "2026-12-13T20:35:00Z"
	ts3 := "2026-12-13T20:40:00Z"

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

	// Scan 1: session tracked from Grok Build Desktop ONLY (includes a 0-token turnNumber=1
	// and two distinct turnIds sharing turnNumber=2 so Desktop's array Seq=3 while maxTurnNumber=2).
	deskPath := mustWrite(".grok/agent-host/sessions/two-way-ses/usage.json", `{
		"sessionId": "two-way-ses",
		"updatedAt": "`+ts2+`",
		"turns": [
			{"turnNumber": 1, "turnId": "t1-zero", "endedAt": "`+ts1+`", "inputTokens": 0, "outputTokens": 0},
			{"turnNumber": 2, "turnId": "usage:t2-a", "endedAt": "`+ts1+`", "inputTokens": 1000, "cachedReadTokens": 200, "outputTokens": 100, "costUsdTicks": 100000000, "primaryModelId": "grok-4"},
			{"turnNumber": 2, "turnId": "t2-b", "endedAt": "`+ts2+`", "inputTokens": 500, "cachedReadTokens": 100, "outputTokens": 50, "costUsdTicks": 50000000, "primaryModelId": "grok-4"}
		]
	}`)

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.Scan(now)

	rep1 := tr.Query(7*86400, "agent", "grok", false, now)
	assertEq(t, len(rep1.Rows), 1)
	// Fresh input: (1000-200) + (500-100) = 1200, CacheRead: 300, Output: 150, Turns: 2.
	assertEq(t, rep1.Rows[0].Input, int64(1200))
	assertEq(t, rep1.Rows[0].CacheRead, int64(300))
	assertEq(t, rep1.Rows[0].Output, int64(150))
	assertEq(t, rep1.Rows[0].Turns, int64(2))

	// Scan 2: same session appears under Grok CLI (~/.grok/sessions/*/*/events.jsonl + usage.json)
	// with turnNumber 1 & 2 (already counted by Desktop) PLUS new turnNumber 3.
	cliEvents := mustWrite(".grok/sessions/%2Fsrc%2Frepo-cli/two-way-ses/events.jsonl",
		`{"type":"turn_started","session_id":"two-way-ses","model_id":"grok-4"}`+"\n"+`{"type":"turn_ended"}`+"\n")
	mustWrite(".grok/sessions/%2Fsrc%2Frepo-cli/two-way-ses/usage.json", `{
		"sessionId": "two-way-ses",
		"turns": [
			{"turnNumber": 1, "primaryModelId": "grok-4", "endedAt": "`+ts1+`", "inputTokens": 0, "outputTokens": 0},
			{"turnNumber": 2, "primaryModelId": "grok-4", "endedAt": "`+ts2+`", "inputTokens": 1500, "cachedReadTokens": 300, "outputTokens": 150, "costUsdTicks": 150000000},
			{"turnNumber": 3, "primaryModelId": "grok-4", "endedAt": "`+ts3+`", "inputTokens": 600, "cachedReadTokens": 100, "outputTokens": 80, "costUsdTicks": 60000000}
		]
	}`)

	tr2 := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr2.Scan(now + 60)

	rep2 := tr2.Query(7*86400, "agent", "grok", false, now+60)
	assertEq(t, len(rep2.Rows), 1)
	// Turn 2 must NOT be doubled; only turn 3 (fresh in 500, cacheR 100, out 80) is added!
	assertEq(t, rep2.Rows[0].Input, int64(1200+500))
	assertEq(t, rep2.Rows[0].CacheRead, int64(300+100))
	assertEq(t, rep2.Rows[0].Output, int64(150+80))
	assertEq(t, rep2.Rows[0].Turns, int64(3))

	tr2.mu.Lock()
	_, hasDesk := tr2.state.Files[deskPath]
	_, hasCLI := tr2.state.Files[cliEvents]
	tr2.mu.Unlock()
	if hasDesk || !hasCLI {
		t.Fatalf("expected ownership transfer from desktop to CLI, hasDesk=%v hasCLI=%v", hasDesk, hasCLI)
	}

	// Scan 3: rescan remains strictly idempotent.
	tr2.Scan(now + 120)
	rep3 := tr2.Query(7*86400, "agent", "grok", false, now+120)
	assertEq(t, rep3.Totals.Input, int64(1700))
	assertEq(t, rep3.Totals.Turns, int64(3))
}

func TestHermesLegacySchemaAndMixedCostStatusRealSQLite(t *testing.T) {
	bin := findSQLite3()
	if bin == "" {
		t.Skip("sqlite3 binary not available")
	}

	t.Run("legacy schema without last_activity_at or ended_at avoids 1-arg COALESCE", func(t *testing.T) {
		root := t.TempDir()
		now := int64(1797200000)
		dbPath := filepath.Join(root, "legacy-hermes", "state.db")
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HERMES_HOME", filepath.Dir(dbPath))

		// Verify SQL builder does not emit 1-argument COALESCE for minimal schema.
		sqlStr := buildHermesQuerySQL(&hermesSchema{}, now-86400)
		if strings.Contains(sqlStr, "COALESCE(CASE WHEN s.started_at") && !strings.Contains(sqlStr, "s.last_activity_at") && !strings.Contains(sqlStr, "s.ended_at") {
			t.Fatalf("unexpected 1-arg COALESCE in legacy Hermes SQL: %s", sqlStr)
		}

		initSQL := fmt.Sprintf(`
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	model TEXT,
	started_at REAL NOT NULL,
	input_tokens INTEGER DEFAULT 0,
	output_tokens INTEGER DEFAULT 0
);
INSERT INTO sessions (id, model, started_at, input_tokens, output_tokens)
VALUES ('legacy-1', 'gpt-5', %d.0, 1000000, 100000);
`, now-300)
		cmd := exec.Command(bin, dbPath)
		cmd.Stdin = strings.NewReader(initSQL)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sqlite3 init failed: %v: %s", err, out)
		}

		tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(root, "usage.json"), HomeDir: root})
		runExtraScanForTest(tr, now)

		rep := tr.Query(7*86400, "agent", "hermes", false, now)
		assertEq(t, len(rep.Rows), 1)
		assertEq(t, rep.Rows[0].Input, int64(1000000))
		assertEq(t, rep.Rows[0].Output, int64(100000))
		// gpt-5 fallback pricing: 1M*$1.25 + 0.1M*$10.0 = $2.25
		if rep.Rows[0].Cost == nil || math.Abs(*rep.Rows[0].Cost-2.25) > 1e-6 {
			t.Fatalf("legacy hermes cost = %v, want 2.25", rep.Rows[0].Cost)
		}
	})

	t.Run("mixed actual/included/estimated rows resolve cost per row before summing", func(t *testing.T) {
		root := t.TempDir()
		now := int64(1797200000)
		dbPath := filepath.Join(root, "mixed-hermes", "state.db")
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HERMES_HOME", filepath.Dir(dbPath))

		initSQL := fmt.Sprintf(`
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	model TEXT,
	started_at REAL NOT NULL,
	last_activity_at REAL,
	input_tokens INTEGER DEFAULT 0,
	output_tokens INTEGER DEFAULT 0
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
INSERT INTO sessions VALUES ('s-mix', 'gpt-5', %d.0, %d.0, 0, 0);
INSERT INTO sessions VALUES ('s-inc-mix', 'claude-sonnet-5-5', %d.0, %d.0, 0, 0);
INSERT INTO sessions VALUES ('s-inc-only', 'claude-haiku-5-5', %d.0, %d.0, 0, 0);
-- s-mix / gpt-5: $1.00 actual (est $1.25) + $2.00 estimated -> must report $3.00!
INSERT INTO session_model_usage VALUES ('s-mix', 'gpt-5', 't1', 1, 1000, 200, 1.25, 1.00, 'actual', %d.0, %d.0);
INSERT INTO session_model_usage VALUES ('s-mix', 'gpt-5', 't2', 1, 2000, 400, 2.00, 0.00, 'estimated', %d.0, %d.0);
-- s-inc-mix / claude-sonnet-5-5: $0.00 included (est $0.75) + $1.50 estimated -> must report $1.50!
INSERT INTO session_model_usage VALUES ('s-inc-mix', 'claude-sonnet-5-5', 't1', 1, 500, 100, 0.75, 0.00, 'included', %d.0, %d.0);
INSERT INTO session_model_usage VALUES ('s-inc-mix', 'claude-sonnet-5-5', 't2', 1, 500, 100, 1.50, 0.00, 'estimated', %d.0, %d.0);
-- s-inc-only / claude-haiku-5-5: $0.00 included (est $0.90) -> must report $0.00 (not estimated)!
INSERT INTO session_model_usage VALUES ('s-inc-only', 'claude-haiku-5-5', 't1', 1, 100000, 20000, 0.90, 0.00, 'included', %d.0, %d.0);
`, now-500, now-100, now-500, now-100, now-500, now-100,
			now-500, now-200, now-200, now-100,
			now-500, now-200, now-200, now-100,
			now-500, now-100)

		cmd := exec.Command(bin, dbPath)
		cmd.Stdin = strings.NewReader(initSQL)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sqlite3 init failed: %v: %s", err, out)
		}

		tr := newUsageTracker(UsageOptions{StatePath: filepath.Join(root, "usage.json"), HomeDir: root})
		runExtraScanForTest(tr, now)

		rep := tr.Query(7*86400, "model", "hermes", false, now)
		byModel := map[string]UsageRow{}
		for _, r := range rep.Rows {
			byModel[r.Key] = r
		}
		assertEq(t, byModel["gpt-5"].Input, int64(3000))
		if byModel["gpt-5"].Cost == nil || math.Abs(*byModel["gpt-5"].Cost-3.00) > 1e-6 {
			t.Fatalf("mixed actual+estimated gpt-5 cost = %v, want 3.00", byModel["gpt-5"].Cost)
		}
		if byModel["claude-sonnet-5-5"].Cost == nil || math.Abs(*byModel["claude-sonnet-5-5"].Cost-1.50) > 1e-6 {
			t.Fatalf("mixed included+estimated sonnet cost = %v, want 1.50", byModel["claude-sonnet-5-5"].Cost)
		}
		if byModel["claude-haiku-5-5"].Cost == nil || math.Abs(*byModel["claude-haiku-5-5"].Cost-0.0) > 1e-6 {
			t.Fatalf("included-only haiku cost = %v, want 0.00", byModel["claude-haiku-5-5"].Cost)
		}
	})
}
