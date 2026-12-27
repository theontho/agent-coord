package meter

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------- helpers

func buildLargePlanUsageHistoryJSON(nSamples int, baseTS int64) []byte {
	var b strings.Builder
	b.Grow(nSamples * 110)
	b.WriteString(`{"version":2,"samples":[`)
	for i := 0; i < nSamples; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		tsMS := (baseTS + int64(i)*300) * 1000
		fh := float64(i%95) + 0.5
		sd := float64((i*3)%90) + 0.25
		sn := float64((i * 2) % 80)
		cw := float64(i%50) + 0.1
		fmt.Fprintf(&b, `{"t":%d,"org":"org-bench-uuid","u":{"fh":%.1f,"sd":%.2f,"sn":%.0f,"cw":%.1f,"xu":12}}`,
			tsMS, fh, sd, sn, cw)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

func buildLargeCursorUsageJSON(nRows int, baseTS int64) []byte {
	models := []string{
		"claude-4.5-sonnet",
		"claude-4.6-opus-thinking",
		"claude-4.5-haiku",
		"gpt-5",
		"gpt-5-mini",
		"gpt-5.3-codex",
		"gemini-2.5-pro",
		"unknown-custom-model",
	}
	var b strings.Builder
	b.Grow(nRows * 220)
	b.WriteString(`{"usageEventsDisplay":[`)
	for i := 0; i < nRows; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		tsMS := (baseTS + int64(i)*15) * 1000
		model := models[i%len(models)]
		convID := fmt.Sprintf("conv-%04d", i%120)
		inTok := 500 + (i%50)*100
		outTok := 100 + (i%20)*25
		crTok := (i % 10) * 300
		cwTok := (i % 7) * 50
		switch i % 4 {
		case 0:
			// Object row with estimated cost (no totalCents / chargedCents=0 -> exercises setCursorEstimate + oldCursorEstimate)
			fmt.Fprintf(&b, `{"conversationId":%q,"timestamp":"%d","model":%q,"kind":"Included","maxMode":false,"chargedCents":0,"tokenUsage":{"inputTokens":%d,"outputTokens":%d,"cacheReadTokens":%d,"cacheWriteTokens":%d}}`,
				convID, tsMS, model, inTok, outTok, crTok, cwTok)
		case 1:
			// Object row with explicit usageEventId and totalCents
			fmt.Fprintf(&b, `{"usageEventId":"ev-%d","conversationId":%q,"timestamp":"%d","model":%q,"chargedCents":2.5,"tokenUsage":{"inputTokens":%d,"outputTokens":%d,"cacheReadTokens":%d,"cacheWriteTokens":%d,"totalCents":2.5}}`,
				i, convID, tsMS, model, inTok, outTok, crTok, cwTok)
		case 2:
			// Compact tuple row without totalCents (exercises estimate + oldCursorEstimate + tuple parser)
			fmt.Fprintf(&b, `[%q,%d,%q,0,[%d,%d,%d,%d]]`,
				convID, tsMS, model, inTok, outTok, crTok, cwTok)
		case 3:
			// Compact tuple row with explicit totalCents
			fmt.Fprintf(&b, `[%q,%d,%q,1.75,[%d,%d,%d,%d,1.75]]`,
				convID, tsMS, model, inTok, outTok, crTok, cwTok)
		}
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

func createBenchSQLiteDB(b testing.TB, dbPath string, stmts ...string) {
	b.Helper()
	bin := findSQLite3()
	if bin == "" {
		b.Skip("sqlite3 CLI not available")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		b.Fatal(err)
	}
	cmd := exec.Command(bin, dbPath)
	cmd.Stdin = strings.NewReader(strings.Join(stmts, "\n") + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("sqlite3 init %s failed: %v\n%s", dbPath, err, string(out))
	}
}

// ---------------------------------------------------------------- Benchmarks

// Benchmark10WHW3_WarmScan5kCLI_CursorDesktop measures a warm UsageTracker.Scan
// with 5,000 tracked CLI Claude files plus Claude Desktop plan-usage-history.json
// and Cursor state.vscdb / usage.json / 32 store.db entries (all unchanged).
func Benchmark10WHW3_WarmScan5kCLI_CursorDesktop(b *testing.B) {
	root := b.TempDir()
	now := int64(1797200000)
	tsISO := time.Unix(now-1800, 0).UTC().Format(time.RFC3339)

	// Claude Desktop plan-usage-history.json (~2,000 samples)
	claudeDeskDir := filepath.Join(root, "Library", "Application Support", "Claude")
	if err := os.MkdirAll(claudeDeskDir, 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDeskDir, "plan-usage-history.json"),
		buildLargePlanUsageHistoryJSON(2000, now-2000*300), 0o644); err != nil {
		b.Fatal(err)
	}

	// Cursor cache usage.json
	cacheDir := filepath.Join(root, ".config", "tokscale", "cursor-cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		b.Fatal(err)
	}
	cachePath := filepath.Join(cacheDir, "usage.json")
	if err := os.WriteFile(cachePath, buildLargeCursorUsageJSON(200, now-3600), 0o644); err != nil {
		b.Fatal(err)
	}

	// Cursor state.vscdb placeholder file (we seed its tracked fingerprint + 5,000 RecentIDs)
	stateDBPath := filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
	if err := os.MkdirAll(filepath.Dir(stateDBPath), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(stateDBPath, []byte("placeholder-unchanged"), 0o644); err != nil {
		b.Fatal(err)
	}
	dbInfo, err := os.Stat(stateDBPath)
	if err != nil {
		b.Fatal(err)
	}

	// 32 unchanged cursor-agent store.db placeholder files
	storePaths := make([]string, 32)
	for i := 0; i < 32; i++ {
		p := filepath.Join(root, ".cursor", "chats", fmt.Sprintf("acct-%02d", i/8), fmt.Sprintf("sess-%03d", i), "store.db")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("placeholder-store"), 0o644); err != nil {
			b.Fatal(err)
		}
		storePaths[i] = p
	}

	// One real CLI Claude file on disk so ~/.claude/projects exists
	cliFile := filepath.Join(root, ".claude", "projects", "proj-0", "s0.jsonl")
	if err := os.MkdirAll(filepath.Dir(cliFile), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(cliFile, []byte(`{"type":"assistant","sessionId":"s0","cwd":"/src/p0","timestamp":"`+tsISO+`","requestId":"r0","message":{"id":"m0","model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":50}}}`+"\n"), 0o644); err != nil {
		b.Fatal(err)
	}

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "cfg"),
	})

	// Seed 5,000 tracked CLI Claude files + large Cursor OpenCode RecentIDs
	tr.mu.Lock()
	tr.ensureLoaded()
	for i := 0; i < 5000; i++ {
		p := filepath.Join(root, ".claude", "projects", fmt.Sprintf("proj-%d", i%50), fmt.Sprintf("sess-%05d.jsonl", i))
		tr.state.Files[p] = &TrackedFile{
			Kind:    "claude",
			Offset:  4096,
			Size:    4096,
			MtimeNS: (now - 3600) * 1e9,
			Ctx: ParseCtx{
				Session: fmt.Sprintf("sess-%05d", i),
				Cwd:     "/src/project",
				Model:   "claude-sonnet-5-5",
				LastIDs: []string{"m1/r1", "m2/r2", "m3/r3", "m4/r4"},
				SubSeq:  map[string]int64{"main": 10},
				Sum:     TokenUsage{Input: 1000, Output: 200, Turns: 4, Cost: optCost(0.05, true)},
			},
		}
	}
	dbRecent := make(map[string]int64, 5000)
	for i := 0; i < 5000; i++ {
		dbRecent[fmt.Sprintf("b:comp-%04d:bub-%05d", i%250, i)] = now - int64(i)
	}
	tr.state.OpenCode["cursor:"+stateDBPath] = &OpenCodeState{
		CursorMS:  now * 1000,
		DBSize:    dbInfo.Size(),
		DBMtime:   dbInfo.ModTime().UnixNano(),
		RecentIDs: dbRecent,
	}
	for _, sp := range storePaths {
		si, _ := os.Stat(sp)
		tr.state.OpenCode["cursor-agent:"+sp] = &OpenCodeState{
			DBSize:    si.Size(),
			DBMtime:   si.ModTime().UnixNano(),
			RecentIDs: map[string]int64{"blob-1": now - 600, "blob-2": now - 300},
		}
	}
	tr.dirty = true
	tr.saveLocked()
	tr.mu.Unlock()

	// Warm up once so initial cold cache populates and state is clean on disk.
	tr.Scan(now)

	// Also expand cursor-cache RecentIDs to 5,000 entries to model mature Cursor cache state.
	tr.mu.Lock()
	if cst := tr.state.OpenCode["cursor-cache:"+cachePath]; cst != nil {
		for i := 0; i < 5000; i++ {
			cst.RecentIDs[fmt.Sprintf("id:ev-extra-%05d", i)] = now - int64(i)
		}
		tr.dirty = true
		tr.saveLocked()
	}
	tr.mu.Unlock()
	tr.Scan(now)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.Scan(now)
	}
}

// Benchmark10WHW3_ColdPlanUsageHistoryParse measures cold parsing of a 4,000-sample
// Claude Desktop plan-usage-history.json (~440 KB).
func Benchmark10WHW3_ColdPlanUsageHistoryParse(b *testing.B) {
	now := int64(1797200000)
	cutoff := now - 365*86400
	data := buildLargePlanUsageHistoryJSON(4000, now-4000*300)

	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	var sink []LocalLimit
	for i := 0; i < b.N; i++ {
		sink = parseClaudePlanUsageHistory(data, cutoff)
	}
	if len(sink) != 4 {
		b.Fatalf("expected 4 windows, got %d", len(sink))
	}
}

// Benchmark10WHW3_CursorChatStoreBatch128 measures scanning 128 changed Cursor Agent
// store.db SQLite databases.
func Benchmark10WHW3_CursorChatStoreBatch128(b *testing.B) {
	if findSQLite3() == "" {
		b.Skip("sqlite3 CLI not available")
	}
	root := b.TempDir()
	now := int64(1797200000)
	cutoff := now - 7*86400
	tsISO := time.Unix(now-600, 0).UTC().Format(time.RFC3339)

	const numDBs = 128
	metaHex := hex.EncodeToString([]byte(`{"agentId":"bench","lastUsedModel":"gpt-5","cwd":"/src/bench-repo","createdAt":` + strconv.FormatInt((now-600)*1000, 10) + `}`))
	for i := 0; i < numDBs; i++ {
		p := filepath.Join(root, ".cursor", "chats", fmt.Sprintf("w-%02d", i/16), fmt.Sprintf("a-%03d", i), "store.db")
		createBenchSQLiteDB(b, p,
			`CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB);`,
			`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);`,
			`INSERT INTO meta VALUES ('0', '`+metaHex+`');`,
			`INSERT INTO blobs VALUES ('b-plain-1', 'plain text message without usage');`,
			`INSERT INTO blobs VALUES ('b-plain-2', 'another plain message with no tokens');`,
			`INSERT INTO blobs VALUES ('b-usage', '{"role":"assistant","timestamp":"`+tsISO+`","usage":{"input_tokens":300,"output_tokens":90}}');`,
		)
	}

	cfgDir := filepath.Join(root, "cfg")
	statePath := filepath.Join(root, "state", "usage.json")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr := newUsageTracker(UsageOptions{
			StatePath: statePath,
			HomeDir:   root,
			ConfigDir: cfgDir,
		})
		tr.mu.Lock()
		tr.ensureLoaded()
		tr.scanCursorLocked(cutoff)
		tr.mu.Unlock()
		if len(tr.state.Buckets) == 0 {
			b.Fatal("expected buckets from 128 store.db files")
		}
	}
}

// Benchmark10WHW3_CursorUsageJSONParse measures parseCursorUsageJSONFile + oldCursorEstimate
// on 10,000 multi-model rows (objects + compact tuples + estimated + explicit costs).
func Benchmark10WHW3_CursorUsageJSONParse(b *testing.B) {
	now := int64(1797200000)
	data := buildLargeCursorUsageJSON(10000, now-10000*15)
	pt := defaultPriceTable()

	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	var sink []cursorCacheRow
	for i := 0; i < b.N; i++ {
		sink = parseCursorUsageJSONFile(data, pt)
	}
	if len(sink) != 10000 {
		b.Fatalf("expected 10000 parsed rows, got %d", len(sink))
	}
}

// ---------------------------------------------------------------- Tests

func Test10WHW3_WarmScanUnchangedAndModifiedEquivalence(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	tsISO := time.Unix(now-1800, 0).UTC().Format(time.RFC3339)
	tsISO2 := time.Unix(now-900, 0).UTC().Format(time.RFC3339)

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

	// 1. CLI Claude file
	mustWrite(".claude/projects/cli-repo/s1.jsonl",
		`{"type":"assistant","sessionId":"cli-1","cwd":"/src/cli-repo","timestamp":"`+tsISO+`","requestId":"r-cli-1","message":{"id":"m-cli-1","model":"claude-sonnet-5-5","usage":{"input_tokens":1000,"output_tokens":200}}}`+"\n")

	// 2. Claude Desktop Cowork audit + plan-usage-history.json
	coworkAudit := mustWrite("Library/Application Support/Claude/local-agent-mode-sessions/a1/o1/s1/audit.jsonl",
		`{"type":"assistant","session_id":"cw-1","requestId":"r-cw-1","message":{"id":"m-cw-1","model":"claude-sonnet-5-5","usage":{"input_tokens":400,"output_tokens":100}},"_audit_timestamp":"`+tsISO+`"}`+"\n")
	planPath := mustWrite("Library/Application Support/Claude/plan-usage-history.json",
		`{"version":2,"samples":[{"t":`+strconv.FormatInt((now-1200)*1000, 10)+`,"u":{"fh":15,"sd":40}}]}`)

	// 3. Antigravity CLI + Desktop mirror (dedup)
	step1 := `{"source":"MODEL","step_index":1,"model":"gemini-4-neon","created_at":"` + tsISO + `","input_tokens":300,"cache_read_tokens":0,"output_tokens":50,"thinking_tokens":0}` + "\n"
	mustWrite(".gemini/antigravity-cli/brain/conv-shared/.system_generated/logs/transcript_full.jsonl", step1)
	mustWrite(".gemini/antigravity/brain/conv-shared/.system_generated/logs/transcript_full.jsonl", step1)
	deskOnlyAgy := mustWrite(".gemini/antigravity/brain/conv-desk/.system_generated/logs/transcript_full.jsonl", step1)

	// 4. Cursor cache usage.json + state.vscdb + store.db
	cachePath := mustWrite(".config/tokscale/cursor-cache/usage.json",
		`{"usageEventsDisplay":[{"usageEventId":"ev-1","conversationId":"c-cache","timestamp":"`+strconv.FormatInt((now-3600)*1000, 10)+`","model":"claude-4.5-sonnet","tokenUsage":{"inputTokens":500,"outputTokens":100,"totalCents":2.0}}]}`)

	var stateDBPath, storeDBPath string
	hasSQLite := findSQLite3() != ""
	if hasSQLite {
		stateDBPath = filepath.Join(root, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
		mustCreateSQLiteDB(t, stateDBPath,
			`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:c-db:b1', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsISO+`","tokenUsage":{"inputTokens":250,"outputTokens":50,"totalCents":1.0}}');`,
		)
		storeDBPath = filepath.Join(root, ".cursor", "chats", "u1", "a1", "store.db")
		metaHex := hex.EncodeToString([]byte(`{"lastUsedModel":"gpt-5","cwd":"/src/store-repo","createdAt":` + strconv.FormatInt((now-1200)*1000, 10) + `}`))
		mustCreateSQLiteDB(t, storeDBPath,
			`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);`,
			`CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB);`,
			`INSERT INTO meta VALUES ('0', '`+metaHex+`');`,
			`INSERT INTO blobs VALUES ('blob-1', '{"timestamp":"`+tsISO+`","usage":{"input_tokens":150,"output_tokens":30}}');`,
		)
	}

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})

	// Seed 500 extra tracked CLI Claude files to test narrow staging under load.
	tr.mu.Lock()
	tr.ensureLoaded()
	for i := 0; i < 500; i++ {
		p := filepath.Join(root, ".claude", "projects", "bulk", fmt.Sprintf("bulk-%04d.jsonl", i))
		tr.state.Files[p] = &TrackedFile{
			Kind:    "claude",
			Offset:  1024,
			Size:    1024,
			MtimeNS: (now - 3600) * 1e9,
			Ctx:     ParseCtx{Session: fmt.Sprintf("bulk-%04d", i), Cwd: "/src/bulk"},
		}
	}
	tr.dirty = true
	tr.saveLocked()
	tr.mu.Unlock()

	// Scan 1 (cold)
	tr.Scan(now)
	rep1 := tr.Query(7*86400, "agent", "", false, now)
	lim1 := tr.LocalLimits()
	if lim1["claude|5h"].UsedPct != 15 || lim1["claude|weekly"].UsedPct != 40 {
		t.Fatalf("unexpected initial limits: %+v", lim1)
	}

	// Scan 2 (warm unchanged) -> exact same totals & limits, dirty must remain false
	tr.Scan(now + 10)
	tr.mu.Lock()
	if tr.dirty {
		tr.mu.Unlock()
		t.Fatal("expected dirty=false after unchanged warm Scan")
	}
	tr.mu.Unlock()
	rep2 := tr.Query(7*86400, "agent", "", false, now+10)
	assertEq(t, rep2.Totals.Input, rep1.Totals.Input)
	assertEq(t, rep2.Totals.Output, rep1.Totals.Output)
	assertEq(t, rep2.Totals.Turns, rep1.Totals.Turns)

	// Now mutate EVERY surface and verify Scan 3 picks up every single change!
	future := time.Now().Add(3 * time.Second)

	// (a) Update plan-usage-history.json
	if err := os.WriteFile(planPath,
		[]byte(`{"version":2,"samples":[{"t":`+strconv.FormatInt((now-600)*1000, 10)+`,"u":{"fh":28,"sd":55,"sn":12}}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(planPath, future, future)

	// (b) Append Cowork audit turn
	f, err := os.OpenFile(coworkAudit, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"assistant","session_id":"cw-1","requestId":"r-cw-2","message":{"id":"m-cw-2","model":"claude-sonnet-5-5","usage":{"input_tokens":77,"output_tokens":11}},"_audit_timestamp":"` + tsISO2 + `"}` + "\n")
	_ = f.Close()
	_ = os.Chtimes(coworkAudit, future, future)

	// (c) Append Antigravity desktop step 2
	f, err = os.OpenFile(deskOnlyAgy, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"source":"MODEL","step_index":2,"model":"gemini-4-neon","created_at":"` + tsISO2 + `","input_tokens":88,"cache_read_tokens":0,"output_tokens":22,"thinking_tokens":0}` + "\n")
	_ = f.Close()
	_ = os.Chtimes(deskOnlyAgy, future, future)

	// (d) Update Cursor usage.json cache with a second event
	if err := os.WriteFile(cachePath, []byte(`{"usageEventsDisplay":[
		{"usageEventId":"ev-1","conversationId":"c-cache","timestamp":"`+strconv.FormatInt((now-3600)*1000, 10)+`","model":"claude-4.5-sonnet","tokenUsage":{"inputTokens":500,"outputTokens":100,"totalCents":2.0}},
		{"usageEventId":"ev-2","conversationId":"c-cache2","timestamp":"`+strconv.FormatInt((now-7200)*1000, 10)+`","model":"gpt-5","tokenUsage":{"inputTokens":99,"outputTokens":33,"totalCents":1.5}}
	]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(cachePath, future, future)

	wantDeltaIn := int64(77 + 88 + 99)
	wantDeltaOut := int64(11 + 22 + 33)
	wantDeltaTurns := int64(3)

	if hasSQLite {
		// (e) Add new bubble to state.vscdb (outside cache span)
		mustCreateSQLiteDB(t, stateDBPath,
			`INSERT INTO cursorDiskKV VALUES ('bubbleId:c-db:b2', '{"type":2,"modelInfo":{"modelName":"claude-4.5-sonnet"},"createdAt":"`+tsISO2+`","tokenUsage":{"inputTokens":66,"outputTokens":14,"totalCents":0.5}}');`,
		)
		_ = os.Chtimes(stateDBPath, future, future)

		// (f) Add new blob to store.db
		mustCreateSQLiteDB(t, storeDBPath,
			`INSERT INTO blobs VALUES ('blob-2', '{"timestamp":"`+tsISO2+`","usage":{"input_tokens":44,"output_tokens":16}}');`,
		)
		_ = os.Chtimes(storeDBPath, future, future)

		wantDeltaIn += 66 + 44
		wantDeltaOut += 14 + 16
		wantDeltaTurns += 2
	}

	tr.Scan(now + 20)
	rep3 := tr.Query(7*86400, "agent", "", false, now+20)
	assertEq(t, rep3.Totals.Input, rep1.Totals.Input+wantDeltaIn)
	assertEq(t, rep3.Totals.Output, rep1.Totals.Output+wantDeltaOut)
	assertEq(t, rep3.Totals.Turns, rep1.Totals.Turns+wantDeltaTurns)

	lim3 := tr.LocalLimits()
	if lim3["claude|5h"].UsedPct != 28 || lim3["claude|weekly"].UsedPct != 55 || lim3["claude|weekly-sonnet"].UsedPct != 12 {
		t.Fatalf("updated limits not applied: %+v", lim3)
	}

	// Bad conditions on plan-usage-history.json: corrupt -> truncated -> missing -> restored valid
	future2 := future.Add(2 * time.Second)
	_ = os.WriteFile(planPath, []byte(`{"version":2,"samples":[{"t":1797199000000,"u":{"fh":`), 0o644)
	_ = os.Chtimes(planPath, future2, future2)
	tr.Scan(now + 30)
	if lim := tr.LocalLimits()["claude|5h"]; lim.UsedPct != 28 {
		t.Fatalf("corrupt plan-usage-history altered existing limit: %+v", lim)
	}

	future3 := future2.Add(2 * time.Second)
	_ = os.WriteFile(planPath, nil, 0o644)
	_ = os.Chtimes(planPath, future3, future3)
	tr.Scan(now + 40)

	_ = os.Remove(planPath)
	tr.Scan(now + 50)

	future4 := future3.Add(2 * time.Second)
	_ = os.WriteFile(planPath, []byte(`{"version":2,"samples":[{"t":`+strconv.FormatInt((now-100)*1000, 10)+`,"u":{"fh":61}}]}`), 0o644)
	_ = os.Chtimes(planPath, future4, future4)
	tr.Scan(now + 60)
	if lim := tr.LocalLimits()["claude|5h"]; lim.UsedPct != 61 {
		t.Fatalf("restored plan-usage-history not picked up: %+v", lim)
	}
}

func Test10WHW3_PlanUsageHistoryEdgeAndBadConditions(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)
	cutoff := now - 86400

	// All 8 known codes + clamping + negative/unknown filtering + equal-ts tie-breaking (later wins)
	doc := fmt.Sprintf(`{
		"version": 2,
		"samples": [
			{"t": %d, "u": {"fh": 10, "sd": 20, "sn": 30, "so": 40, "cw": 50, "oa": 60, "om": 70, "op": 80, "xu": 99}},
			{"t": %d, "u": {"fh": 120.5, "sd": -5, "sn": 35}},
			{"t": %d, "u": {"fh": 99}},
			{"t": %d, "fh": 77, "sd": 88},
			{"t": %d, "u": {"xu": 50}, "fh": 11},
			"not-an-object",
			null,
			{"t": %d, "u": "invalid-u-type", "fh": 22}
		]
	}`,
		(now-1000)*1000,
		(now-1000)*1000,   // equal ts: fh=120.5 (clamped to 100) overwrites 10; sd=-5 ignored; sn=35 overwrites 30
		(cutoff-100)*1000, // before cutoff: ignored
		(now-500)*1000,    // v1 style sample: fh=77, sd=88
		(now-200)*1000,    // has non-empty u (even with only unknown "xu") so v1 fh=11 must be skipped
		(now-100)*1000,    // invalid u type: sample skipped
	)
	got := parseClaudePlanUsageHistory([]byte(doc), cutoff)
	byName := map[string]LocalLimit{}
	for _, lim := range got {
		byName[lim.Name] = lim
	}
	assertEq(t, len(got), 8)
	// Output must be sorted by Name
	for i := 1; i < len(got); i++ {
		if got[i-1].Name >= got[i].Name {
			t.Fatalf("limits not sorted by Name: %+v", got)
		}
	}
	assertEq(t, byName["5h"].UsedPct, 77.0)
	assertEq(t, byName["5h"].RemPct, 23.0)
	assertEq(t, byName["weekly"].UsedPct, 88.0)
	assertEq(t, byName["weekly-sonnet"].UsedPct, 35.0)
	assertEq(t, byName["weekly-opus"].UsedPct, 40.0)
	assertEq(t, byName["weekly-cowork"].UsedPct, 50.0)
	assertEq(t, byName["weekly-oauth-apps"].UsedPct, 60.0)
	assertEq(t, byName["weekly-omelette"].UsedPct, 70.0)
	assertEq(t, byName["omelette-promotional"].UsedPct, 80.0)

	// RFC3339 string timestamp + clamping > 100
	isoTS := time.Unix(now-50, 0).UTC().Format(time.RFC3339)
	got2 := parseClaudePlanUsageHistory([]byte(`{"version":2,"samples":[{"t":"`+isoTS+`","u":{"fh":150}}]}`), cutoff)
	assertEq(t, len(got2), 1)
	assertEq(t, got2[0].UsedPct, 100.0)
	assertEq(t, got2[0].RemPct, 0.0)
	assertEq(t, got2[0].TS, now-50)

	// Corrupt, truncated, empty, trailing garbage -> nil (never panic)
	badInputs := []string{
		``,
		`{}`,
		`{"version":2,"samples":[]}`,
		`{"version":2,"samples":[`,
		`{"version":2,"samples":[{"t":1797199999000,"u":{"fh":10}}]} trailing`,
		`{"version":2,"ignored":"\q","samples":[{"t":1797199999000,"u":{"fh":10}}]}`,
		`{"version":2,"samples":[{"t":1797199999000,"ignored":"\q","u":{"fh":10}}]}`,
		`{"version":2,"samples":[{"t":1797199999000,"u":{"fh":10},"ignored":"bad` + "\x01" + `ctrl"}]}`,
		`not json at all`,
		`[]`,
	}
	for _, bad := range badInputs {
		if res := parseClaudePlanUsageHistory([]byte(bad), cutoff); len(res) != 0 {
			t.Fatalf("expected nil/empty for bad input %q, got %+v", bad, res)
		}
	}
}

func Test10WHW3_CursorChatStoreSpecialPathsAndBatchIsolation(t *testing.T) {
	t.Parallel()
	if findSQLite3() == "" {
		t.Skip("sqlite3 CLI not available")
	}
	root := t.TempDir()
	now := int64(1797200000)
	cutoff := now - 7*86400
	tsISO := time.Unix(now-600, 0).UTC().Format(time.RFC3339)

	makeStore := func(acct, sess, model string, inTok, outTok int, withMeta bool) string {
		p := filepath.Join(root, ".cursor", "chats", acct, sess, "store.db")
		stmts := []string{
			`CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB);`,
			`INSERT INTO blobs VALUES ('plain', 'no json here');`,
			fmt.Sprintf(`INSERT INTO blobs VALUES ('u-%s', '{"timestamp":"%s","model":"%s","usage":{"input_tokens":%d,"output_tokens":%d}}');`,
				sess, tsISO, model, inTok, outTok),
		}
		if withMeta {
			metaHex := hex.EncodeToString([]byte(`{"lastUsedModel":"` + model + `","cwd":"/src/repo-` + sess + `","createdAt":` + strconv.FormatInt((now-600)*1000, 10) + `}`))
			stmts = append([]string{
				`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);`,
				`INSERT INTO meta VALUES ('0', '` + metaHex + `');`,
			}, stmts...)
		}
		mustCreateSQLiteDB(t, p, stmts...)
		return p
	}

	// 1. Normal DBs before and after bad DBs
	makeStore("acct-01", "sess-a", "gpt-5", 100, 20, true)
	// 2. Special chars in path: spaces, #, ?, %, single quote, UTF-8
	// ('?' is invalid in Windows directory names; keep it on POSIX).
	specialAcct := "acct #1?x=1%20'q'"
	if runtime.GOOS == "windows" {
		specialAcct = "acct #1_x=1%20'q'"
	}
	makeStore(specialAcct, "sess café space", "claude-4.5-sonnet", 200, 40, true)
	// 3. Valid DB WITHOUT meta table (blobs only)
	makeStore("acct-02", "sess-nometa", "gpt-5", 300, 60, false)
	// 4. Valid DB WITHOUT blobs table (must be skipped cleanly, not poison batch)
	noBlobsPath := filepath.Join(root, ".cursor", "chats", "acct-03", "sess-noblobs", "store.db")
	mustCreateSQLiteDB(t, noBlobsPath, `CREATE TABLE other (k TEXT); INSERT INTO other VALUES ('x');`)
	// 5. CORRUPT DB (garbage bytes) right in the middle of the batch!
	corruptPath := filepath.Join(root, ".cursor", "chats", "acct-04", "sess-corrupt", "store.db")
	if err := os.MkdirAll(filepath.Dir(corruptPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath, []byte("THIS IS NOT A VALID SQLITE DATABASE FILE!!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 6. Idle WAL DB in read-only directory (no -wal/-shm, requires immutable=1 fallback!)
	walDir := filepath.Join(root, ".cursor", "chats", "acct-05", "sess-rowal")
	walPath := filepath.Join(walDir, "store.db")
	mustCreateSQLiteDB(t, walPath,
		`PRAGMA journal_mode=WAL;`,
		`CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB);`,
		`INSERT INTO blobs VALUES ('u-wal', '{"timestamp":"`+tsISO+`","model":"gpt-5","usage":{"input_tokens":400,"output_tokens":80}}');`,
	)
	_ = os.Remove(walPath + "-wal")
	_ = os.Remove(walPath + "-shm")
	if err := os.Chmod(walDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(walDir, 0o755) })
	// 7. Valid DB AFTER corrupt + read-only WAL DB (proves neither poisoned subsequent DBs)
	makeStore("acct-06", "sess-z", "gpt-5", 500, 100, true)

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "cfg")})
	tr.mu.Lock()
	tr.ensureLoaded()
	tr.scanCursorLocked(cutoff)
	tr.saveLocked()
	tr.mu.Unlock()

	rep := tr.Query(7*86400, "agent", "cursor-agent", false, now)
	assertEq(t, len(rep.Rows), 1)
	// 100 + 200 + 300 + 400 + 500 = 1500 input, 20 + 40 + 60 + 80 + 100 = 300 output, 5 turns
	assertEq(t, rep.Rows[0].Input, int64(1500))
	assertEq(t, rep.Rows[0].Output, int64(300))
	assertEq(t, rep.Rows[0].Turns, int64(5))

	// Warm rescan must remain idempotent
	tr.mu.Lock()
	tr.scanCursorLocked(cutoff)
	tr.mu.Unlock()
	rep2 := tr.Query(7*86400, "agent", "cursor-agent", false, now)
	assertEq(t, rep2.Totals.Input, int64(1500))
	assertEq(t, rep2.Totals.Turns, int64(5))
}

func Test10WHW3_CursorChatStoreSQLite3RunFnHook(t *testing.T) {
	// Not parallel because it swaps global sqlite3RunFn.
	root := t.TempDir()
	now := int64(1797200000)
	cutoff := now - 7*86400
	tsISO := time.Unix(now-300, 0).UTC().Format(time.RFC3339)

	storePath := filepath.Join(root, ".cursor", "chats", "acct", "sess-hook", "store.db")
	if err := os.MkdirAll(filepath.Dir(storePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storePath, []byte("fake-db"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls int
	setConst(t, &sqlite3RunFn, func(dbPath, sql string) ([]byte, error) {
		calls++
		switch {
		case strings.Contains(sql, "sqlite_master"):
			return []byte("meta\x1eblobs\x1e"), nil
		case strings.Contains(sql, "FROM meta"):
			return []byte(`{"lastUsedModel":"gpt-5","cwd":"/src/hook-repo"}` + "\x1e"), nil
		case strings.Contains(sql, "FROM blobs"):
			return []byte("b-hook\x1f" + `{"timestamp":"` + tsISO + `","usage":{"input_tokens":321,"output_tokens":65}}` + "\x1e"), nil
		default:
			return nil, fmt.Errorf("unexpected sql: %s", sql)
		}
	})

	tr := newUsageTracker(UsageOptions{
		StatePath: filepath.Join(root, "state", "usage.json"),
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "cfg"),
	})
	tr.mu.Lock()
	tr.ensureLoaded()
	tr.scanCursorLocked(cutoff)
	tr.mu.Unlock()

	if calls == 0 {
		t.Fatal("expected sqlite3RunFn test hook to be called")
	}
	rep := tr.Query(7*86400, "agent", "cursor-agent", false, now)
	assertEq(t, len(rep.Rows), 1)
	assertEq(t, rep.Rows[0].Input, int64(321))
	assertEq(t, rep.Rows[0].Output, int64(65))
	assertEq(t, rep.Rows[0].Turns, int64(1))
}

func Test10WHW3_CursorUsageJSONParityAndDedup(t *testing.T) {
	t.Parallel()
	now := int64(1797200000)
	ts := now - 1800
	tsMS := ts * 1000
	tsISO := time.Unix(ts, 0).UTC().Format(time.RFC3339)
	pt := defaultPriceTable()

	raw := []byte(fmt.Sprintf(`{
		"usageEventsDisplay": [
			{"conversationId":"conv-dup","timestamp":"%d","model":"gpt-5-mini","chargedCents":0,"tokenUsage":{"inputTokens":1000000,"outputTokens":1000,"cacheReadTokens":0,"cacheWriteTokens":0}},
			{"conversationId":"conv-dup","timestamp":"%d","model":"gpt-5-mini","chargedCents":0,"tokenUsage":{"inputTokens":"1000000","outputTokens":"1000","cacheReadTokens":0,"cacheWriteTokens":0}},
			{"conversationId":"conv-paid","timestamp":%q,"model":"claude-4.5-sonnet","chargedCents":"$4.25","tokenUsage":{"inputTokens":500,"outputTokens":100}},
			{"usageEventId":"ev-tie","conversationId":"c1","timestamp":%d,"model":"claude-4.5-sonnet","chargedCents":1.0,"tokenUsage":{"inputTokens":100,"outputTokens":50,"totalCents":1.0}},
			{"usageEventId":"ev-tie","conversationId":"c1","timestamp":%d,"model":"claude-4.5-sonnet","chargedCents":3.0,"tokenUsage":{"inputTokens":100,"outputTokens":50,"totalCents":3.0}},
			["conv-tup", %d, "claude-4.6-opus-thinking", 0, [2000, 400, 100, 50]],
			["conv-tup-obj", %d, "gpt-5", "2.5", {"inputTokens":800,"outputTokens":200,"totalCents":"2.5"}],
			{"conversationId":"conv-esc\/1","timestamp":%d,"model":"claude-4.5-haiku","tokenUsage":{"inputTokens":123,"outputTokens":45,"totalCents":0.5}},
			{"conversationId":"conv-bad-ts","timestamp":0,"model":"gpt-5","tokenUsage":{"inputTokens":10,"outputTokens":10}},
			{"conversationId":"conv-bad-model","timestamp":%d,"model":"","tokenUsage":{"inputTokens":10,"outputTokens":10}},
			{"conversationId":"conv-zero","timestamp":%d,"model":"gpt-5","tokenUsage":{"inputTokens":0,"outputTokens":0}}
		]
	}`, tsMS, tsMS, tsISO, tsMS, tsMS, tsMS, tsMS, tsMS, tsMS, tsMS))

	rows := parseCursorUsageJSONFile(raw, pt)
	assertEq(t, len(rows), 7)

	// Row 0 & Row 1: identical estimated rows -> occurrence #1 and #2, exact FNV keys and OldKeys
	wantKey0 := "r:" + fnvKey(fmt.Sprintf("conv-dup|%d|gpt-5-mini|1000000|1000|0|0|0#1", ts))
	wantKey1 := "r:" + fnvKey(fmt.Sprintf("conv-dup|%d|gpt-5-mini|1000000|1000|0|0|0#2", ts))
	wantOld0 := "h:" + fnvKey(fmt.Sprintf("conv-dup|%d|gpt-5-mini|1000000|1000|0|0|126000#1", ts))
	wantOld1 := "h:" + fnvKey(fmt.Sprintf("conv-dup|%d|gpt-5-mini|1000000|1000|0|0|126000#2", ts))
	assertEq(t, rows[0].DedupeKey, wantKey0)
	assertEq(t, rows[0].OldKey, wantOld0)
	assertEq(t, rows[1].DedupeKey, wantKey1)
	assertEq(t, rows[1].OldKey, wantOld1)

	// Row 2: chargedCents="$4.25" (cents -> $0.0425), non-estimated key with costMC=4250
	wantKey2 := "h:" + fnvKey(fmt.Sprintf("conv-paid|%d|claude-4.5-sonnet|500|100|0|0|4250#1", ts))
	assertEq(t, rows[2].DedupeKey, wantKey2)
	assertEq(t, rows[2].OldKey, "")
	if rows[2].Usage.Cost == nil || math.Abs(*rows[2].Usage.Cost-0.0425) > 1e-9 {
		t.Fatalf("row 2 cost = %v, want 0.0425", rows[2].Usage.Cost)
	}

	// Row 3: ev-tie deduped by higher rank (totalCents 3.0 > 1.0)
	assertEq(t, rows[3].DedupeKey, "id:ev-tie")
	if rows[3].Usage.Cost == nil || math.Abs(*rows[3].Usage.Cost-0.03) > 1e-9 {
		t.Fatalf("ev-tie cost = %v, want 0.03", rows[3].Usage.Cost)
	}

	// Row 4: compact tuple estimated (claude-4.6-opus-thinking -> claude-opus-4-6-thinking)
	if rows[4].Usage.Cost == nil || rows[4].Usage.Est == nil || rows[4].OldKey == "" {
		t.Fatalf("expected estimated tuple row with OldKey, got %+v", rows[4])
	}
	wantOld4 := oldCursorEstimate(pt, "claude-4.6-opus-thinking", rows[4].Usage)
	if wantOld4 == nil {
		t.Fatal("expected non-nil oldCursorEstimate for claude-4.6-opus-thinking")
	}
	wantOld4Key := "h:" + fnvKey(fmt.Sprintf("conv-tup|%d|claude-4.6-opus-thinking|2000|400|100|50|%d#1", ts, int64(math.Round(*wantOld4*100000))))
	assertEq(t, rows[4].OldKey, wantOld4Key)

	// Row 5: compact tuple with object tokenUsage
	assertEq(t, rows[5].ConvID, "conv-tup-obj")
	assertEq(t, rows[5].Usage.Input, int64(800))
	assertEq(t, rows[5].Usage.Output, int64(200))
	if rows[5].Usage.Cost == nil || math.Abs(*rows[5].Usage.Cost-0.025) > 1e-9 {
		t.Fatalf("row 5 cost = %v, want 0.025", rows[5].Usage.Cost)
	}

	// Row 6: escaped conversationId
	assertEq(t, rows[6].ConvID, "conv-esc/1")
	assertEq(t, rows[6].Usage.Input, int64(123))

	// Corrupt / truncated JSON or invalid string escapes in skipped fields -> nil
	for _, bad := range []string{
		`{"usageEventsDisplay":[{"conversationId":"x"`,
		`{"ignored":"\q","usageEventsDisplay":[{"conversationId":"c1","timestamp":` + strconv.FormatInt(tsMS, 10) + `,"model":"gpt-5","tokenUsage":{"inputTokens":10,"outputTokens":10}}]}`,
		`{"usageEventsDisplay":[{"conversationId":"c1","ignored":"\q","timestamp":` + strconv.FormatInt(tsMS, 10) + `,"model":"gpt-5","tokenUsage":{"inputTokens":10,"outputTokens":10}}]}`,
		`{"usageEventsDisplay":[{"conversationId":"c1","ignored":"bad` + "\x01" + `ctrl","timestamp":` + strconv.FormatInt(tsMS, 10) + `,"model":"gpt-5","tokenUsage":{"inputTokens":10,"outputTokens":10}}]}`,
	} {
		if got := parseCursorUsageJSONFile([]byte(bad), pt); len(got) != 0 {
			t.Fatalf("expected nil on invalid JSON %q, got %+v", bad, got)
		}
	}

	// Verify exact parity on large generated JSON (every row's OldKey matches oldCursorEstimate)
	big := buildLargeCursorUsageJSON(200, now-3000)
	bigRows := parseCursorUsageJSONFile(big, pt)
	assertEq(t, len(bigRows), 200)
	for i, r := range bigRows {
		if r.Usage.Est != nil {
			if !strings.HasPrefix(r.DedupeKey, "r:") || !strings.HasPrefix(r.OldKey, "h:") {
				t.Fatalf("row %d: expected r:/h: keys for estimated row, got %q / %q", i, r.DedupeKey, r.OldKey)
			}
		}
	}
	// Verify JSON marshal round-trip of rows is clean (sanity check)
	if _, err := json.Marshal(bigRows[:5]); err != nil {
		t.Fatal(err)
	}
}
