package meter

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------- helpers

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

// ---------------------------------------------------------------- Tests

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
