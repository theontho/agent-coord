package meter

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustCreateSQLiteDB(t *testing.T, dbPath string, stmts ...string) {
	t.Helper()
	bin := findSQLite3()
	if bin == "" {
		t.Skip("sqlite3 CLI not available")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, dbPath)
	cmd.Stdin = strings.NewReader(strings.Join(stmts, "\n") + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 init %s failed: %v\n%s", dbPath, err, string(out))
	}
}

func makeFakeCursorJWT(t *testing.T, sub, email string, exp int64) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{
		"sub":   sub,
		"email": email,
		"exp":   exp,
	})
	if err != nil {
		t.Fatal(err)
	}
	pay := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return hdr + "." + pay + ".fakesig"
}

func TestCursorAliasModelPricing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"claude-4.5-sonnet", "claude-sonnet-4-5"},
		{"claude-4.6-opus-thinking", "claude-opus-4-6-thinking"},
		{"claude-4-sonnet", "claude-sonnet-4"},
		{"claude-4.5-haiku", "claude-haiku-4-5"},
		{"claude-sonnet-4-5", "claude-sonnet-4-5"},
		{"gpt-5.3-codex", "gpt-5.3-codex"},
	}
	for _, tc := range cases {
		if got := cursorAliasModel(tc.in); got != tc.want {
			t.Errorf("cursorAliasModel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	pt := defaultPriceTable()
	u := TokenUsage{Input: 1_000_000, Output: 100_000, CacheRead: 500_000}
	// claude-4.5-sonnet -> claude-sonnet-4-5 -> [3.0, 15.0, 0.30]
	// 3.0 + 1.5 + 0.15 = 4.65
	setCursorEstimate(pt, "claude-4.5-sonnet", &u)
	if u.Cost == nil || math.Abs(*u.Cost-4.65) > 1e-6 {
		t.Fatalf("estimate for claude-4.5-sonnet = %v, want 4.65", u.Cost)
	}
}

func TestCursorStateDBBubblesUsageDataAndIdempotency(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	cutoff := now - 7*86400
	tsMS := (now - 3600) * 1000
	tsISO := time.Unix(now-3600, 0).UTC().Format(time.RFC3339)

	// Workspace storage mapping ws-1 -> /src/my-cursor-repo
	wsDir := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "workspaceStorage", "ws-1")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "workspace.json"), []byte(`{"folder":"file:///src/my-cursor-repo"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
	mustCreateSQLiteDB(t, dbPath,
		`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
		`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
		`CREATE TABLE composerHeaders (composerId TEXT PRIMARY KEY, workspaceId TEXT, createdAt INTEGER, lastUpdatedAt INTEGER);`,
		`INSERT INTO composerHeaders VALUES ('comp-1', 'ws-1', `+itoa64(tsMS)+`, `+itoa64(tsMS)+`);`,
		`INSERT INTO composerHeaders VALUES ('comp-2', 'ws-1', `+itoa64(tsMS)+`, `+itoa64(tsMS)+`);`,
		`INSERT INTO composerHeaders VALUES ('comp-empty', 'ws-1', `+itoa64(tsMS)+`, `+itoa64(tsMS)+`);`,
		// comp-1 has bubble-level token counts AND usageData (usageData must NOT double-count comp-1).
		`INSERT INTO cursorDiskKV VALUES ('composerData:comp-1', '{"composerId":"comp-1","createdAt":`+itoa64(tsMS)+`,"modelConfig":{"modelName":"claude-4.5-sonnet"},"usageData":{"claude-4.5-sonnet":{"costInCents":99,"amount":5}}}');`,
		// comp-2 has zero-token bubble, so usageData fallback applies.
		`INSERT INTO cursorDiskKV VALUES ('composerData:comp-2', '{"composerId":"comp-2","createdAt":`+itoa64(tsMS)+`,"lastUpdatedAt":`+itoa64(tsMS)+`,"modelConfig":{"modelName":"gpt-5.3-codex"},"usageData":{"gpt-5.3-codex":{"costInCents":25.5,"amount":2}}}');`,
		// comp-empty has only zero-token bubble and empty usageData -> must emit nothing.
		`INSERT INTO cursorDiskKV VALUES ('composerData:comp-empty', '{"composerId":"comp-empty","createdAt":`+itoa64(tsMS)+`,"usageData":{}}');`,
		// User bubble (type 1) with inputTokens only -> skipped.
		`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-1:u1', '{"type":1,"tokenCount":{"inputTokens":9999,"outputTokens":0},"createdAt":"`+tsISO+`"}');`,
		// Assistant bubble with real tokens.
		`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-1:a1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsISO+`","tokenCount":{"inputTokens":1000,"outputTokens":200,"cacheReadTokens":500,"cacheWriteTokens":100}}');`,
		// Zero-token assistant bubbles in comp-2 and comp-empty (must NOT fabricate tokens).
		`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-2:a0', '{"type":2,"tokenCount":{"inputTokens":0,"outputTokens":0},"createdAt":"`+tsISO+`"}');`,
		`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-empty:a0', '{"type":2,"tokenCount":{"inputTokens":0,"outputTokens":0},"createdAt":"`+tsISO+`"}');`,
	)

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
	tr.mu.Lock()
	tr.ensureLoaded()
	tr.scanCursorLocked(cutoff)
	tr.saveLocked()
	tr.mu.Unlock()

	rep := tr.Query(7*86400, "agent", "cursor", false, now)
	assertEq(t, len(rep.Rows), 1)
	r := rep.Rows[0]
	assertEq(t, r.Key, "cursor")
	assertEq(t, r.Input, int64(1000))
	assertEq(t, r.Output, int64(200))
	assertEq(t, r.CacheRead, int64(500))
	assertEq(t, r.CacheWrite, int64(100))
	// 1 turn from comp-1 bubble + 2 turns from comp-2 usageData.
	assertEq(t, r.Turns, int64(3))
	// Cost: comp-1 bubble estimated via claude-sonnet-4 [3, 15, 0.3, 3.75] = 0.003 + 0.003 + 0.00015 + 0.000375 = 0.006525
	//     + comp-2 usageData = $0.255 => total $0.261525.
	if r.Cost == nil || math.Abs(*r.Cost-0.261525) > 1e-6 {
		t.Fatalf("cursor cost = %v, want 0.261525", r.Cost)
	}
	byRepo := tr.Query(7*86400, "repo", "cursor", false, now)
	assertEq(t, len(byRepo.Rows), 1)
	assertEq(t, byRepo.Rows[0].Key, "my-cursor-repo")

	// Reload from disk and rescan unchanged DB -> strictly idempotent.
	tr2 := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
	tr2.mu.Lock()
	tr2.ensureLoaded()
	tr2.scanCursorLocked(cutoff)
	tr2.saveLocked()
	tr2.mu.Unlock()

	rep2 := tr2.Query(7*86400, "agent", "cursor", false, now)
	assertEq(t, rep2.Totals.Total, rep.Totals.Total)
	assertEq(t, rep2.Totals.Turns, rep.Totals.Turns)
	if rep2.Totals.Cost == nil || math.Abs(*rep2.Totals.Cost-*rep.Totals.Cost) > 1e-9 {
		t.Fatalf("idempotent cost mismatch: got %v want %v", rep2.Totals.Cost, rep.Totals.Cost)
	}

	// Mutate DB: append one new bubble to comp-1 and increase comp-2 usageData by 10 cents / 1 turn.
	mustCreateSQLiteDB(t, dbPath,
		`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-1:a2', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsISO+`","tokenUsage":{"inputTokens":400,"outputTokens":100,"totalCents":5.0}}');`,
		`UPDATE cursorDiskKV SET value = '{"composerId":"comp-2","createdAt":`+itoa64(tsMS)+`,"lastUpdatedAt":`+itoa64(tsMS)+`,"modelConfig":{"modelName":"gpt-5.3-codex"},"usageData":{"gpt-5.3-codex":{"costInCents":35.5,"amount":3}}}' WHERE key = 'composerData:comp-2';`,
	)
	// Ensure mtime advances even on fast filesystems.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(dbPath, future, future)

	tr2.mu.Lock()
	tr2.scanCursorLocked(cutoff)
	tr2.saveLocked()
	tr2.mu.Unlock()

	rep3 := tr2.Query(7*86400, "agent", "cursor", false, now)
	assertEq(t, rep3.Totals.Input, int64(1400)) // 1000 + 400
	assertEq(t, rep3.Totals.Output, int64(300)) // 200 + 100
	assertEq(t, rep3.Totals.Turns, int64(5))    // 3 + 1 bubble + 1 usageData delta
	wantCost := 0.261525 + 0.05 + 0.10
	if rep3.Totals.Cost == nil || math.Abs(*rep3.Totals.Cost-wantCost) > 1e-6 {
		t.Fatalf("incremental cost = %v, want %v", rep3.Totals.Cost, wantCost)
	}
}

func TestCursorTokscaleCacheJSONAndCSV(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)
	cutoff := now - 7*86400
	tsMS := (now - 1800) * 1000
	tsISO := time.Unix(now-1800, 0).UTC().Format(time.RFC3339)

	t.Run("usage.json authoritative over CSV and idempotent", func(t *testing.T) {
		root := t.TempDir()
		cacheDir := filepath.Join(root, ".config", "tokscale", "cursor-cache")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Write a decoy CSV that MUST be ignored because usage.json is present.
		csvBody := "Date,Kind,Model,Max Mode,Input (w/ Cache Write),Input (w/o Cache Write),Cache Read,Output Tokens,Total Tokens,Cost\n" +
			tsISO + ",Included,gpt-5,No,99999,99999,0,99999,199998,$99.00\n"
		if err := os.WriteFile(filepath.Join(cacheDir, "usage.csv"), []byte(csvBody), 0o644); err != nil {
			t.Fatal(err)
		}
		// usage.json with duplicate usageEventId (higher token row must win), compact tuple row, and zero-token row.
		jsonBody := `{
			"usageEventsDisplay": [
				{"usageEventId":"ev-1","conversationId":"c1","timestamp":"` + itoa64(tsMS) + `","model":"claude-4.5-sonnet","chargedCents":1.0,"tokenUsage":{"inputTokens":100,"outputTokens":50,"cacheReadTokens":0,"cacheWriteTokens":0,"totalCents":1.0}},
				{"usageEventId":"ev-1","conversationId":"c1","timestamp":"` + itoa64(tsMS) + `","model":"claude-4.5-sonnet","chargedCents":4.0,"tokenUsage":{"inputTokens":500,"outputTokens":100,"cacheReadTokens":200,"cacheWriteTokens":50,"totalCents":4.0}},
				["c2", ` + itoa64(tsMS) + `, "gpt-5", 2.5, [300, 120, 40, 0, 2.5]],
				{"usageEventId":"ev-zero","timestamp":"` + itoa64(tsMS) + `","model":"claude-4.5-sonnet","tokenUsage":{"inputTokens":0,"outputTokens":0}}
			]
		}`
		jsonPath := filepath.Join(cacheDir, "usage.json")
		if err := os.WriteFile(jsonPath, []byte(jsonBody), 0o644); err != nil {
			t.Fatal(err)
		}

		statePath := filepath.Join(root, "usage.json")
		tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanCursorLocked(cutoff)
		tr.saveLocked()
		tr.mu.Unlock()

		rep := tr.Query(7*86400, "agent", "cursor", false, now)
		assertEq(t, len(rep.Rows), 1)
		assertEq(t, rep.Rows[0].Input, int64(800))     // 500 + 300
		assertEq(t, rep.Rows[0].Output, int64(220))    // 100 + 120
		assertEq(t, rep.Rows[0].CacheRead, int64(240)) // 200 + 40
		assertEq(t, rep.Rows[0].CacheWrite, int64(50)) // 50 + 0
		assertEq(t, rep.Rows[0].Turns, int64(2))       // deduped ev-1 + tuple c2
		if rep.Rows[0].Cost == nil || math.Abs(*rep.Rows[0].Cost-0.065) > 1e-6 {
			t.Fatalf("cache JSON cost = %v, want 0.065", rep.Rows[0].Cost)
		}

		// Rescan after reload -> idempotent.
		tr2 := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr2.mu.Lock()
		tr2.ensureLoaded()
		tr2.scanCursorLocked(cutoff)
		tr2.mu.Unlock()
		rep2 := tr2.Query(7*86400, "agent", "cursor", false, now)
		assertEq(t, rep2.Totals.Total, rep.Totals.Total)
	})

	t.Run("CSV fallback when usage.json absent", func(t *testing.T) {
		root := t.TempDir()
		cacheDir := filepath.Join(root, ".config", "tokscale", "cursor-cache")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatal(err)
		}
		csvBody := "Date,Kind,Model,Max Mode,Input (w/ Cache Write),Input (w/o Cache Write),Cache Read,Output Tokens,Total Tokens,Cost\n" +
			tsISO + ",Included,claude-4.5-sonnet,No,1200,1000,500,300,2000,$0.04\n" +
			tsISO + ",Included,claude-4.5-sonnet,No,0,0,0,0,0,$0.00\n"
		if err := os.WriteFile(filepath.Join(cacheDir, "usage-2026.csv"), []byte(csvBody), 0o644); err != nil {
			t.Fatal(err)
		}
		// Backup CSV must be ignored.
		if err := os.WriteFile(filepath.Join(cacheDir, "usage.backup.csv"), []byte(csvBody), 0o644); err != nil {
			t.Fatal(err)
		}

		statePath := filepath.Join(root, "usage.json")
		tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanCursorLocked(cutoff)
		tr.saveLocked()
		tr.mu.Unlock()

		rep := tr.Query(7*86400, "agent", "cursor", false, now)
		assertEq(t, len(rep.Rows), 1)
		assertEq(t, rep.Rows[0].Input, int64(1000))
		assertEq(t, rep.Rows[0].CacheWrite, int64(200)) // 1200 - 1000
		assertEq(t, rep.Rows[0].CacheRead, int64(500))
		assertEq(t, rep.Rows[0].Output, int64(300))
		assertEq(t, rep.Rows[0].Turns, int64(1))
		if rep.Rows[0].Cost == nil || math.Abs(*rep.Rows[0].Cost-0.04) > 1e-6 {
			t.Fatalf("csv cost = %v, want 0.04", rep.Rows[0].Cost)
		}
	})
}

func TestCursorAgentTranscriptsAndStoreDB(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	cutoff := now - 7*86400
	tsISO := time.Unix(now-900, 0).UTC().Format(time.RFC3339)

	// 1. cursor-agent JSONL transcript with one plain message (no tokens),
	//    one assistant response with tokenUsage (duplicated by generation_id).
	tPath := filepath.Join(root, ".cursor", "projects", "my-agent-proj", "agent-transcripts", "sess-1", "sess-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(tPath), 0o755); err != nil {
		t.Fatal(err)
	}
	lineNoTok := `{"role":"user","timestamp":"` + tsISO + `","message":{"content":[{"type":"text","text":"hello"}]}}`
	lineUsage := `{"role":"assistant","conversation_id":"sess-1","generation_id":"gen-1","cwd":"/src/agent-repo","model":"claude-4.5-opus","timestamp":"` + tsISO + `","tokenUsage":{"inputTokens":600,"outputTokens":150,"cacheReadTokens":300,"cacheWriteTokens":50,"totalCents":3.5}}`
	if err := os.WriteFile(tPath, []byte(lineNoTok+"\n"+lineUsage+"\n"+lineUsage+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. cursor-agent store.db with hex-encoded meta and JSON blob with usage + plain text blob without usage.
	storePath := filepath.Join(root, ".cursor", "chats", "deadbeef", "agent-99", "store.db")
	metaHex := hex.EncodeToString([]byte(`{"agentId":"agent-99","lastUsedModel":"gpt-5","cwd":"/src/store-repo","createdAt":` + itoa64((now-600)*1000) + `}`))
	mustCreateSQLiteDB(t, storePath,
		`CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB);`,
		`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);`,
		`INSERT INTO meta VALUES ('0', '`+metaHex+`');`,
		`INSERT INTO blobs VALUES ('b-plain', 'plain text without json');`,
		`INSERT INTO blobs VALUES ('b-usage', '{"role":"assistant","timestamp":"`+tsISO+`","usage":{"input_tokens":250,"output_tokens":75}}');`,
	)

	statePath := filepath.Join(root, "usage.json")
	tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
	tr.mu.Lock()
	tr.ensureLoaded()
	tr.scanCursorLocked(cutoff)
	tr.saveLocked()
	tr.mu.Unlock()

	rep := tr.Query(7*86400, "agent", "cursor-agent", false, now)
	assertEq(t, len(rep.Rows), 1)
	assertEq(t, rep.Rows[0].Input, int64(850))  // 600 + 250
	assertEq(t, rep.Rows[0].Output, int64(225)) // 150 + 75
	assertEq(t, rep.Rows[0].CacheRead, int64(300))
	assertEq(t, rep.Rows[0].CacheWrite, int64(50))
	assertEq(t, rep.Rows[0].Turns, int64(2)) // deduped gen-1 + b-usage

	// Append a new turn to the JSONL transcript and rescan -> only delta added.
	f, err := os.OpenFile(tPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"role":"assistant","conversation_id":"sess-1","generation_id":"gen-2","model":"claude-4.5-opus","timestamp":"` + tsISO + `","tokenUsage":{"inputTokens":100,"outputTokens":50,"totalCents":1.0}}` + "\n")
	_ = f.Close()

	tr2 := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
	tr2.mu.Lock()
	tr2.ensureLoaded()
	tr2.scanCursorLocked(cutoff)
	tr2.mu.Unlock()

	rep2 := tr2.Query(7*86400, "agent", "cursor-agent", false, now)
	assertEq(t, rep2.Totals.Input, int64(950))  // 850 + 100
	assertEq(t, rep2.Totals.Output, int64(275)) // 225 + 50
	assertEq(t, rep2.Totals.Turns, int64(3))
}

func TestCursorQuotaLiveAndLocalFallback(t *testing.T) {
	now := int64(1797200000)

	t.Run("live usage-summary via plaintext cursor-agent JWT", func(t *testing.T) {
		root := t.TempDir()
		secretJWT := makeFakeCursorJWT(t, "auth0|user_abc123", "dev@example.com", now+3600)
		authPath := filepath.Join(root, ".config", "cursor", "auth.json")
		if err := os.MkdirAll(filepath.Dir(authPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(authPath, []byte(`{"accessToken":"`+secretJWT+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		var gotUID, gotTok string
		setConst(t, &quotaCursorAPI, func(uid, tok string) ([]byte, error) {
			gotUID, gotTok = uid, tok
			return []byte(`{
				"billingCycleStart": "2026-12-01T00:00:00Z",
				"billingCycleEnd": "2027-01-01T00:00:00Z",
				"membershipType": "pro",
				"individualUsage": {
					"plan": {"enabled": true, "used": 800, "limit": 2000, "totalPercentUsed": 40.0, "autoPercentUsed": 25.0, "apiPercentUsed": 55.0},
					"onDemand": {"enabled": true, "used": 150, "limit": 5000}
				}
			}`), nil
		})

		q := fetchCursorQuota("cursor", &QuotaAccountConfig{ConfigDir: root}, now)
		assertEq(t, gotUID, "user_abc123")
		assertEq(t, gotTok, secretJWT)
		assertEq(t, q.Provider, "cursor")
		assertEq(t, q.Account, "dev@example.com")
		assertEq(t, q.Plan, "pro")
		assertEq(t, q.Source, "local-auth")
		assertEq(t, q.Status, "ok")
		assertEq(t, len(q.Windows), 3)
		assertEq(t, q.Windows[0].Name, "monthly")
		assertEq(t, q.Windows[0].Used, 40.0)
		assertEq(t, q.Windows[0].Remaining, 60.0)
		if q.Payable == nil || !q.Payable.Enabled || q.Payable.UsedUSD != 1.5 || q.Payable.LimitUSD == nil || *q.Payable.LimitUSD != 50.0 {
			t.Fatalf("unexpected payable: %+v", q.Payable)
		}
		// Ensure secret token never leaks into serialized quota JSON.
		raw, _ := json.Marshal(q)
		if strings.Contains(string(raw), secretJWT) {
			t.Fatal("secret JWT leaked into AccountQuota JSON")
		}
	})

	t.Run("encrypted macOS state.vscdb token falls back safely to local metadata", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
		mustCreateSQLiteDB(t, dbPath,
			`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
			`INSERT INTO ItemTable VALUES ('cursorAuth/cachedEmail', 'mac@example.com');`,
			`INSERT INTO ItemTable VALUES ('cursorAuth/stripeMembershipType', 'premium');`,
			`INSERT INTO ItemTable VALUES ('cursorAuth/stripeSubscriptionStatus', 'active');`,
			`INSERT INTO ItemTable VALUES ('cursorAuth/accessToken', 'cursor-safe-storage:v1:dG9wLXNlY3JldC1ibG9i');`,
		)

		called := false
		setConst(t, &quotaCursorAPI, func(uid, tok string) ([]byte, error) {
			called = true
			return nil, nil
		})

		q := fetchCursorQuota("cursor", &QuotaAccountConfig{ConfigDir: root}, now)
		if called {
			t.Fatal("quotaCursorAPI must not be called for encrypted cursor-safe-storage tokens")
		}
		assertEq(t, q.Account, "mac@example.com")
		assertEq(t, q.Plan, "premium")
		assertEq(t, q.Source, "local-state")
		assertEq(t, q.Status, "info")
		if strings.Contains(q.Note, "dG9wLXNlY3JldC1ibG9i") {
			t.Fatal("encrypted token blob leaked into Note")
		}
	})

	t.Run("no cursor state returns unavailable", func(t *testing.T) {
		root := t.TempDir()
		q := fetchCursorQuota("cursor", &QuotaAccountConfig{ConfigDir: root}, now)
		assertEq(t, q.Status, "unavailable")
		if q.Error == "" {
			t.Fatal("expected error message when cursor auth not found")
		}
	})
}

func TestCursorLiveLocalReadOnly(t *testing.T) {
	if os.Getenv("AGENT_COORD_LIVE_CURSOR_TEST") != "1" {
		t.Skip("set AGENT_COORD_LIVE_CURSOR_TEST=1 to run read-only live probe against local Cursor data")
	}
	home := homeDir()
	now := time.Now().Unix()
	cutoff := now - 365*86400
	statePath := filepath.Join(t.TempDir(), "usage.json")
	tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: home, ConfigDir: filepath.Join(t.TempDir(), "cfg")})
	tr.mu.Lock()
	tr.ensureLoaded()
	tr.scanCursorLocked(cutoff)
	tr.saveLocked()
	tr.mu.Unlock()

	rep := tr.Query(365*86400, "agent", "", false, now)
	dbs := cursorStateDBPaths(home)
	transcripts := cursorTranscriptFiles(home)
	stores := cursorChatStoreDBs(home)
	q := fetchCursorQuota("cursor", nil, now)
	t.Logf("discovered: stateDBs=%v transcripts=%d chatStores=%d", dbs, len(transcripts), len(stores))
	t.Logf("usage report: rows=%+v totals=%+v", rep.Rows, rep.Totals)
	t.Logf("quota probe: status=%s source=%s account=%q plan=%q windows=%d note=%q err=%q",
		q.Status, q.Source, q.Account, q.Plan, len(q.Windows), q.Note, q.Error)
}

func TestCursorStateDBAndDashboardReconciliation(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)
	cutoff := now - 7*86400
	tsOverlap := now - 3600
	tsOverlapISO := time.Unix(tsOverlap, 0).UTC().Format(time.RFC3339)
	tsNewer := now - 300
	tsNewerISO := time.Unix(tsNewer, 0).UTC().Format(time.RFC3339)
	tsOlder := now - 7200

	t.Run("both present on initial scan: dashboard authoritative for covered period, DB fills newer period", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
		mustCreateSQLiteDB(t, dbPath,
			`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-1:a1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsOverlapISO+`","tokenUsage":{"inputTokens":1000,"outputTokens":200,"totalCents":5.0}}');`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-2:a2', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsNewerISO+`","tokenUsage":{"inputTokens":400,"outputTokens":100,"totalCents":2.0}}');`,
		)
		cacheDir := filepath.Join(root, ".config", "tokscale", "cursor-cache")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Authoritative dashboard row covers tsOverlap (+3s server skew).
		jsonBody := `{"usageEventsDisplay":[
			{"usageEventId":"ev-1","conversationId":"comp-1","timestamp":"` + itoa64((tsOverlap+3)*1000) + `","model":"claude-4.5-sonnet","chargedCents":5.0,"tokenUsage":{"inputTokens":1000,"outputTokens":200,"totalCents":5.0}}
		]}`
		if err := os.WriteFile(filepath.Join(cacheDir, "usage.json"), []byte(jsonBody), 0o644); err != nil {
			t.Fatal(err)
		}

		statePath := filepath.Join(root, "state", "usage.json")
		tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanCursorLocked(cutoff)
		tr.saveLocked()
		tr.mu.Unlock()

		rep := tr.Query(7*86400, "agent", "cursor", false, now)
		assertEq(t, len(rep.Rows), 1)
		// comp-1 (1000/200, $0.05) counted ONCE from cache + comp-2 (400/100, $0.02) from DB = 1400/300, 2 turns, $0.07.
		assertEq(t, rep.Rows[0].Input, int64(1400))
		assertEq(t, rep.Rows[0].Output, int64(300))
		assertEq(t, rep.Rows[0].Turns, int64(2))
		if rep.Rows[0].Cost == nil || math.Abs(*rep.Rows[0].Cost-0.07) > 1e-6 {
			t.Fatalf("reconciled cost = %v, want 0.07", rep.Rows[0].Cost)
		}

		// Rescan after reload when DB gets a 3rd bubble outside cache span -> only 3rd bubble added.
		tsLatest := now - 60
		tsLatestISO := time.Unix(tsLatest, 0).UTC().Format(time.RFC3339)
		mustCreateSQLiteDB(t, dbPath,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-1:a3', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsLatestISO+`","tokenUsage":{"inputTokens":200,"outputTokens":50,"totalCents":1.0}}');`,
		)
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(dbPath, future, future)

		tr2 := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr2.mu.Lock()
		tr2.ensureLoaded()
		tr2.scanCursorLocked(cutoff)
		tr2.saveLocked()
		tr2.mu.Unlock()

		rep2 := tr2.Query(7*86400, "agent", "cursor", false, now)
		assertEq(t, rep2.Totals.Input, int64(1600))
		assertEq(t, rep2.Totals.Output, int64(350))
		assertEq(t, rep2.Totals.Turns, int64(3))
	})

	t.Run("DB scanned first then dashboard cache added later does not double-count", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
		mustCreateSQLiteDB(t, dbPath,
			`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:comp-1:a1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsOverlapISO+`","tokenUsage":{"inputTokens":1000,"outputTokens":200,"totalCents":5.0}}');`,
		)

		statePath := filepath.Join(root, "state", "usage.json")
		tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanCursorLocked(cutoff)
		tr.saveLocked()
		tr.mu.Unlock()

		rep1 := tr.Query(7*86400, "agent", "cursor", false, now)
		assertEq(t, rep1.Totals.Input, int64(1000))
		assertEq(t, rep1.Totals.Turns, int64(1))

		// Later, user installs Tokscale and drops usage.json covering both the already-counted
		// comp-1 request and an earlier request (tsOlder) that wasn't in state.vscdb.
		cacheDir := filepath.Join(root, ".config", "tokscale", "cursor-cache")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatal(err)
		}
		jsonBody := `{"usageEventsDisplay":[
			{"usageEventId":"ev-old","conversationId":"comp-old","timestamp":"` + itoa64(tsOlder*1000) + `","model":"claude-4.5-sonnet","chargedCents":3.0,"tokenUsage":{"inputTokens":600,"outputTokens":100,"totalCents":3.0}},
			{"usageEventId":"ev-dup","conversationId":"comp-1","timestamp":"` + itoa64((tsOverlap+4)*1000) + `","model":"claude-4.5-sonnet","chargedCents":5.0,"tokenUsage":{"inputTokens":1000,"outputTokens":200,"totalCents":5.0}}
		]}`
		if err := os.WriteFile(filepath.Join(cacheDir, "usage.json"), []byte(jsonBody), 0o644); err != nil {
			t.Fatal(err)
		}

		tr2 := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
		tr2.mu.Lock()
		tr2.ensureLoaded()
		tr2.scanCursorLocked(cutoff)
		tr2.saveLocked()
		tr2.mu.Unlock()

		rep2 := tr2.Query(7*86400, "agent", "cursor", false, now)
		// Only ev-old (600/100, $0.03) is added; ev-dup (comp-1 at tsOverlap) is NOT doubled!
		assertEq(t, rep2.Totals.Input, int64(1600))
		assertEq(t, rep2.Totals.Output, int64(300))
		assertEq(t, rep2.Totals.Turns, int64(2))
		if rep2.Totals.Cost == nil || math.Abs(*rep2.Totals.Cost-0.08) > 1e-6 {
			t.Fatalf("post-tokscale cost = %v, want 0.08", rep2.Totals.Cost)
		}
	})
}

func TestCursorOverlappingCSVExportsSharedDedup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	cutoff := now - 7*86400
	ts1 := time.Unix(now-7200, 0).UTC().Format(time.RFC3339)
	ts2 := time.Unix(now-3600, 0).UTC().Format(time.RFC3339)
	ts3 := time.Unix(now-1800, 0).UTC().Format(time.RFC3339)
	ts4 := time.Unix(now-900, 0).UTC().Format(time.RFC3339)

	cacheDir := filepath.Join(root, ".config", "tokscale", "cursor-cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	header := "Date,Kind,Model,Max Mode,Input (w/ Cache Write),Input (w/o Cache Write),Cache Read,Output Tokens,Total Tokens,Cost\n"
	rowA := ts1 + ",Included,claude-4.5-sonnet,No,1000,1000,0,100,1100,$0.01\n"
	rowB := ts2 + ",Included,claude-4.5-sonnet,No,2000,2000,0,200,2200,$0.02\n"
	rowC := ts3 + ",Included,claude-4.5-sonnet,No,3000,3000,0,300,3300,$0.03\n"
	rowD := ts4 + ",Included,claude-4.5-sonnet,No,500,500,0,50,550,$0.005\n"

	csv1 := filepath.Join(cacheDir, "usage-jan.csv")
	csv2 := filepath.Join(cacheDir, "usage-feb.csv")
	if err := os.WriteFile(csv1, []byte(header+rowA+rowB), 0o644); err != nil {
		t.Fatal(err)
	}
	// Overlapping export contains rowB again plus new rowC.
	if err := os.WriteFile(csv2, []byte(header+rowB+rowC), 0o644); err != nil {
		t.Fatal(err)
	}

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
	tr.mu.Lock()
	tr.ensureLoaded()
	tr.scanCursorLocked(cutoff)
	tr.saveLocked()
	tr.mu.Unlock()

	rep := tr.Query(7*86400, "agent", "cursor", false, now)
	assertEq(t, len(rep.Rows), 1)
	// rowA (1000/100) + rowB (2000/200, counted ONCE) + rowC (3000/300) = 6000/600, 3 turns, $0.06.
	assertEq(t, rep.Rows[0].Input, int64(6000))
	assertEq(t, rep.Rows[0].Output, int64(600))
	assertEq(t, rep.Rows[0].Turns, int64(3))
	if rep.Rows[0].Cost == nil || math.Abs(*rep.Rows[0].Cost-0.06) > 1e-6 {
		t.Fatalf("shared CSV dedup cost = %v, want 0.06", rep.Rows[0].Cost)
	}

	// Append rowD to csv2 and reload: file fingerprints remain separate and only rowD is added.
	if err := os.WriteFile(csv2, []byte(header+rowB+rowC+rowD), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(csv2, future, future)

	tr2 := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
	tr2.mu.Lock()
	tr2.ensureLoaded()
	tr2.scanCursorLocked(cutoff)
	tr2.saveLocked()
	tr2.mu.Unlock()

	rep2 := tr2.Query(7*86400, "agent", "cursor", false, now)
	assertEq(t, rep2.Totals.Input, int64(6500))
	assertEq(t, rep2.Totals.Output, int64(650))
	assertEq(t, rep2.Totals.Turns, int64(4))
}

func TestCursorJSONCostOnlyPositiveChargedCents(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)
	tsMS := (now - 1800) * 1000
	pt := defaultPriceTable()

	// Both object form and compact tuple form with KNOWN models, absent/zero tokens,
	// no totalCents, and positive chargedCents must be retained (not estimated as $0).
	// Also include a token-bearing row with chargedCents=0 (falls back to estimation).
	raw := []byte(`{
		"usageEventsDisplay": [
			{"usageEventId":"cost-only-obj","conversationId":"c1","timestamp":"` + itoa64(tsMS) + `","model":"claude-4.5-sonnet","chargedCents":12.5},
			["c2", ` + itoa64(tsMS+1000) + `, "gpt-5", 7.5],
			{"usageEventId":"tok-included","conversationId":"c3","timestamp":"` + itoa64(tsMS+2000) + `","model":"gpt-5","chargedCents":0,"tokenUsage":{"inputTokens":1000000,"outputTokens":0}},
			{"usageEventId":"zero-everything","conversationId":"c4","timestamp":"` + itoa64(tsMS+3000) + `","model":"claude-4.5-sonnet","chargedCents":0}
		]
	}`)

	rows := parseCursorUsageJSONFile(raw, pt)
	assertEq(t, len(rows), 3)
	// Row 0: cost-only object -> $0.125
	assertEq(t, rows[0].Usage.Total(), int64(0))
	assertEq(t, rows[0].Usage.Turns, int64(1))
	if rows[0].Usage.Cost == nil || math.Abs(*rows[0].Usage.Cost-0.125) > 1e-9 {
		t.Fatalf("cost-only object row cost = %v, want 0.125", rows[0].Usage.Cost)
	}
	// Row 1: cost-only tuple -> $0.075
	assertEq(t, rows[1].Usage.Total(), int64(0))
	if rows[1].Usage.Cost == nil || math.Abs(*rows[1].Usage.Cost-0.075) > 1e-9 {
		t.Fatalf("cost-only tuple row cost = %v, want 0.075", rows[1].Usage.Cost)
	}
	// Row 2: token-bearing included row (chargedCents=0, no totalCents) -> estimated ($1.25 for 1M gpt-5 input)
	if rows[2].Usage.Cost == nil || math.Abs(*rows[2].Usage.Cost-1.25) > 1e-6 {
		t.Fatalf("token-bearing fallback cost = %v, want 1.25", rows[2].Usage.Cost)
	}
}
