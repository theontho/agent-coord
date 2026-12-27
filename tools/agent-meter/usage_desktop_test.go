package meter

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDesktopClaudeCoworkAndDedup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	cutoff := now - 365*86400
	tsISO := "2026-12-13T21:00:00Z"
	tsAuditISO := "2026-12-13T21:15:00Z"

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

	// 1. Existing Claude Code CLI transcript (already scanned by UsageTracker.Scan).
	cliLine := `{"type":"assistant","sessionId":"cli-s1","cwd":"/src/cli-repo","gitBranch":"main","timestamp":"` + tsISO + `","requestId":"req-cli","message":{"id":"msg-cli","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":500,"cache_creation_input_tokens":100}}}`
	mustWrite(".claude/projects/cli-repo/cli-s1.jsonl", cliLine+"\n")

	// 2. Claude Desktop Cowork session under macOS layout (local-agent-mode-sessions/<acct>/<org>/<session>/).
	//    - Includes duplicate of msg-cli/req-cli (must NOT double-count against CLI).
	//    - Includes Cowork project turn msg-cw1/req-cw1.
	//    - Includes subagent turn msg-sub1/req-sub1.
	//    - audit.jsonl repeats msg-cw1/req-cw1 AND adds an audit-only turn msg-aud1/req-aud1
	//      with _audit_timestamp, _audit_hmac, and no cwd (backfilled from sibling <session>.json).
	coworkBase := "Library/Application Support/Claude/local-agent-mode-sessions/acct-1/org-1"
	coworkProjLine := `{"type":"assistant","sessionId":"cw-s1","cwd":"/src/cowork-repo","gitBranch":"feat","timestamp":"` + tsISO + `","requestId":"req-cw1","message":{"id":"msg-cw1","model":"claude-sonnet-5-5","stop_reason":"end_turn","usage":{"input_tokens":400,"output_tokens":150,"cache_read_input_tokens":300,"cache_creation_input_tokens":50}}}`
	coworkSubLine := `{"type":"assistant","sessionId":"cw-s1","cwd":"/src/cowork-repo","isSidechain":true,"timestamp":"` + tsISO + `","requestId":"req-sub1","message":{"id":"msg-sub1","model":"claude-sonnet-5-5","stop_reason":"end_turn","usage":{"input_tokens":200,"output_tokens":80,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`
	mustWrite(coworkBase+"/local_sess1/.claude/projects/-src-cowork-repo/cw-s1.jsonl", cliLine+"\n"+coworkProjLine+"\n")
	mustWrite(coworkBase+"/local_sess1/.claude/projects/-src-cowork-repo/cw-s1/subagents/sub1.jsonl", coworkSubLine+"\n")
	mustWrite(coworkBase+"/local_sess1.json", `{"sessionId":"local_sess1","cliSessionId":"cw-s1","cwd":"/src/cowork-meta-repo","title":"Cowork Investigation"}`)

	auditDupLine := `{"type":"assistant","session_id":"cw-s1","requestId":"req-cw1","message":{"id":"msg-cw1","model":"claude-sonnet-5-5","stop_reason":"end_turn","usage":{"input_tokens":400,"output_tokens":150,"cache_read_input_tokens":300,"cache_creation_input_tokens":50}},"_audit_timestamp":"` + tsISO + `","_audit_hmac":"deadbeef"}`
	auditOnlyLine := `{"type":"assistant","session_id":"cw-s1","request_id":"req-aud1","message":{"id":"msg-aud1","model":"claude-haiku-5-5","stop_reason":"end_turn","usage":{"input_tokens":300,"output_tokens":100,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}},"_audit_timestamp":"` + tsAuditISO + `","_audit_hmac":"cafebabe"}`
	auditPath := mustWrite(coworkBase+"/local_sess1/audit.jsonl", auditDupLine+"\n"+auditOnlyLine+"\n")

	// 3. Claude Desktop Cowork under Linux layout with agent/<session>/ nesting.
	linuxAgentBase := ".config/Claude/local-agent-mode-sessions/acct-2/org-2/agent"
	linuxLine := `{"type":"assistant","sessionId":"cw-lin","cwd":"/src/linux-cw","timestamp":"` + tsISO + `","requestId":"req-lin","message":{"id":"msg-lin","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":500,"output_tokens":120,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`
	mustWrite(linuxAgentBase+"/local_lin1/.claude/projects/-src-linux-cw/cw-lin.jsonl", linuxLine+"\n")

	// 4. skills-plugin directory must be skipped even if it somehow contains a .jsonl file.
	mustWrite("Library/Application Support/Claude/local-agent-mode-sessions/skills-plugin/org-1/acct-1/.claude/projects/x/noise.jsonl",
		`{"type":"assistant","sessionId":"noise","timestamp":"`+tsISO+`","requestId":"req-noise","message":{"id":"msg-noise","model":"claude-opus-5-5","usage":{"input_tokens":999999,"output_tokens":999999}}}`+"\n")

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	// Run normal CLI scan first, then desktop scan (matching Scan wiring).
	tr.Scan(now)
	tr.mu.Lock()
	tr.scanDesktopAppsLocked(cutoff)
	tr.saveLocked()
	tr.mu.Unlock()

	rep := tr.Query(7*86400, "agent", "claude", false, now)
	if len(rep.Rows) != 1 || rep.Rows[0].Key != "claude" {
		t.Fatalf("expected single claude row, got %+v", rep.Rows)
	}
	got := rep.Rows[0]
	// Expected totals:
	//   cli:   in=1000 out=200 cr=500 cw=100 (1 turn)
	//   cw1:   in=400  out=150 cr=300 cw=50  (1 turn, deduped against audit.jsonl)
	//   sub1:  in=200  out=80  cr=0   cw=0   (1 turn)
	//   aud1:  in=300  out=100 cr=0   cw=0   (1 turn, via _audit_timestamp)
	//   lin1:  in=500  out=120 cr=0   cw=0   (1 turn, via agent/<session>)
	// Total:   in=2400 out=650 cr=800 cw=150 turns=5
	assertEq(t, got.Input, int64(2400))
	assertEq(t, got.Output, int64(650))
	assertEq(t, got.CacheRead, int64(800))
	assertEq(t, got.CacheWrite, int64(150))
	assertEq(t, got.Turns, int64(5))
	if got.Cost == nil || *got.Cost <= 0 {
		t.Fatalf("expected positive estimated cost, got %v", got.Cost)
	}

	// Verify repo backfill from sibling <session>.json worked for audit-only turn.
	repoRep := tr.Query(7*86400, "repo", "claude", false, now)
	repos := map[string]UsageRow{}
	for _, r := range repoRep.Rows {
		repos[r.Key] = r
	}
	if r, ok := repos["cowork-meta-repo"]; !ok || r.Input != 300 || r.Output != 100 {
		t.Fatalf("expected cowork-meta-repo from sibling session.json with 300/100 tokens, got %+v", repos)
	}
	if r, ok := repos["cowork-repo"]; !ok || r.Input != 600 {
		t.Fatalf("expected cowork-repo (proj+sub) with 600 input tokens, got %+v", repos)
	}
	if r, ok := repos["linux-cw"]; !ok || r.Input != 500 {
		t.Fatalf("expected linux-cw with 500 input tokens, got %+v", repos)
	}

	// Reload from disk and rescan with no changes: must be idempotent.
	tr2 := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr2.Scan(now + 60)
	tr2.mu.Lock()
	tr2.scanDesktopAppsLocked(cutoff)
	tr2.saveLocked()
	tr2.mu.Unlock()
	rep2 := tr2.Query(7*86400, "agent", "claude", false, now+60)
	assertEq(t, rep2.Totals.Total, rep.Totals.Total)
	assertEq(t, rep2.Totals.Turns, int64(5))

	// Append a new turn to audit.jsonl and rescan: only delta is added.
	f, err := os.OpenFile(auditPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	appendLine := `{"type":"assistant","session_id":"cw-s1","requestId":"req-aud2","message":{"id":"msg-aud2","model":"claude-haiku-5-5","stop_reason":"end_turn","usage":{"input_tokens":111,"output_tokens":22}},"_audit_timestamp":"2026-12-13T21:30:00Z"}` + "\n"
	if _, err := f.WriteString(appendLine); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	tr2.mu.Lock()
	tr2.scanDesktopAppsLocked(cutoff)
	tr2.saveLocked()
	tr2.mu.Unlock()
	rep3 := tr2.Query(7*86400, "agent", "claude", false, now+120)
	assertEq(t, rep3.Totals.Input, int64(2511))
	assertEq(t, rep3.Totals.Output, int64(672))
	assertEq(t, rep3.Totals.Turns, int64(6))
}

func TestDesktopClaudePlanUsageHistory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	cutoff := now - 365*86400

	// v2 schema (exact Claude.app format) with multiple samples + unknown/overage "xu" key.
	p := filepath.Join(root, "Library", "Application Support", "Claude", "plan-usage-history.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	v2Body := `{
  "version": 2,
  "samples": [
    {"t": 1794026439729, "org": "org-uuid", "u": {"fh": 2, "sd": 27, "sn": 10}},
    {"t": 1794075125950, "org": "org-uuid", "u": {"fh": 3, "sd": 35, "cw": 12.5, "xu": 44}}
  ]
}`
	if err := os.WriteFile(p, []byte(v2Body), 0o644); err != nil {
		t.Fatal(err)
	}

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.mu.Lock()
	tr.scanDesktopAppsLocked(cutoff)
	if !tr.dirty {
		t.Fatal("expected dirty=true after recording initial Claude Desktop limits")
	}
	tr.saveLocked()
	// Rescanning unchanged file must NOT mark dirty again or pollute state.Files.
	tr.scanDesktopAppsLocked(cutoff)
	if tr.dirty {
		t.Fatal("expected dirty=false after rescanning unchanged plan-usage-history.json")
	}
	if len(tr.state.Files) != 0 {
		t.Fatalf("plan-usage-history.json must not pollute state.Files, got %+v", tr.state.Files)
	}
	tr.mu.Unlock()

	limits := tr.LocalLimits()
	checkLim := func(key string, wantUsed, wantRem float64, wantTS int64) {
		t.Helper()
		lim, ok := limits[key]
		if !ok {
			t.Fatalf("missing limit %q in %+v", key, limits)
		}
		if math.Abs(lim.UsedPct-wantUsed) > 1e-6 || math.Abs(lim.RemPct-wantRem) > 1e-6 || lim.TS != wantTS {
			t.Fatalf("limit %q = %+v, want used=%v rem=%v ts=%d", key, lim, wantUsed, wantRem, wantTS)
		}
	}
	checkLim("claude|5h", 3, 97, 1794075125)
	checkLim("claude|weekly", 35, 65, 1794075125)
	checkLim("claude|weekly-cowork", 12.5, 87.5, 1794075125)
	checkLim("claude|weekly-sonnet", 10, 90, 1794026439)
	if _, hasXU := limits["claude|xu"]; hasXU {
		t.Fatalf("unexpected overage key claude|xu in %+v", limits)
	}

	// Ensure a fresher existing limit is never overwritten by an older plan-usage-history sample.
	tr.mu.Lock()
	tr.recordLimitLocked(LocalLimit{Provider: "claude", Name: "5h", UsedPct: 42, RemPct: 58, TS: 1797199999})
	tr.saveLocked()
	tr.scanDesktopAppsLocked(cutoff)
	tr.mu.Unlock()
	if lim := tr.LocalLimits()["claude|5h"]; lim.UsedPct != 42 || lim.TS != 1797199999 {
		t.Fatalf("older plan-usage-history overwrote fresher limit: %+v", lim)
	}

	// Verify v1 schema parsing directly as well.
	v1 := parseClaudePlanUsageHistory([]byte(`{"version":1,"samples":[{"t":1794075125950,"fh":18,"sd":64}]}`), cutoff)
	if len(v1) != 2 || v1[0].Name != "5h" || v1[0].UsedPct != 18 || v1[1].Name != "weekly" || v1[1].UsedPct != 64 {
		t.Fatalf("v1 plan-usage-history parse failed: %+v", v1)
	}
}

func TestDesktopAgyTranscriptDedup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	cutoff := now - 365*86400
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

	step := func(idx int, inTok, outTok int) string {
		return `{"source":"MODEL","step_index":` + strconv.Itoa(idx) + `,"model":"gemini-4-neon","created_at":"` + tsISO + `","input_tokens":` + strconv.Itoa(inTok) + `,"cache_read_tokens":0,"output_tokens":` + strconv.Itoa(outTok) + `,"thinking_tokens":0}`
	}

	// conv-cli exists in BOTH antigravity-cli and antigravity desktop (must count only once).
	mustWrite(".gemini/antigravity-cli/brain/conv-cli/.system_generated/logs/transcript_full.jsonl", step(1, 500, 100)+"\n")
	mustWrite(".gemini/antigravity/brain/conv-cli/.system_generated/logs/transcript_full.jsonl", step(1, 500, 100)+"\n")

	// conv-mirror exists in BOTH antigravity and antigravity-ide (mirrored brain dir — must count only once).
	deskMirrorPath := mustWrite(".gemini/antigravity/brain/conv-mirror/.system_generated/logs/transcript_full.jsonl", step(1, 700, 150)+"\n")
	mustWrite(".gemini/antigravity-ide/brain/conv-mirror/.system_generated/logs/transcript_full.jsonl", step(1, 700, 150)+"\n")

	// conv-ide exists ONLY in antigravity-ide (must be counted).
	mustWrite(".gemini/antigravity-ide/brain/conv-ide/.system_generated/logs/transcript_full.jsonl", step(1, 300, 50)+"\n")

	// Legacy Antigravity Desktop overview.txt (no token counts) & encrypted .pb must NOT fabricate tokens.
	mustWrite(".gemini/antigravity/brain/conv-legacy/.system_generated/logs/overview.txt",
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"`+tsISO+`","content":"hello"}`+"\n")
	mustWrite(".gemini/antigravity/conversations/conv-legacy.pb", "\x92\x97\xf7\xf9\x3f\x62\x31\xdc")

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.Scan(now)
	tr.mu.Lock()
	tr.scanDesktopAppsLocked(cutoff)
	tr.saveLocked()
	tr.mu.Unlock()

	rep := tr.Query(7*86400, "agent", "agy", false, now)
	if len(rep.Rows) != 1 || rep.Rows[0].Key != "agy" {
		t.Fatalf("expected single agy row, got %+v", rep.Rows)
	}
	// Expected: conv-cli (500/100) + conv-mirror (700/150) + conv-ide (300/50) = 1500 in, 300 out, 3 turns.
	assertEq(t, rep.Rows[0].Input, int64(1500))
	assertEq(t, rep.Rows[0].Output, int64(300))
	assertEq(t, rep.Rows[0].Turns, int64(3))

	// Append step 2 to conv-mirror in antigravity and rescan: only step 2 delta is added,
	// and antigravity-ide mirror remains skipped.
	f, err := os.OpenFile(deskMirrorPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(step(2, 250, 40) + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	tr.mu.Lock()
	tr.scanDesktopAppsLocked(cutoff)
	tr.saveLocked()
	tr.mu.Unlock()

	rep2 := tr.Query(7*86400, "agent", "agy", false, now+60)
	assertEq(t, rep2.Rows[0].Input, int64(1750))
	assertEq(t, rep2.Rows[0].Output, int64(340))
	assertEq(t, rep2.Rows[0].Turns, int64(4))
}

func TestDesktopAgyTwoWayDedupDesktopFirstThenCLI(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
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
	step := func(idx, inTok, outTok int) string {
		return `{"source":"MODEL","step_index":` + strconv.Itoa(idx) + `,"model":"gemini-4-neon","created_at":"` + tsISO + `","input_tokens":` + strconv.Itoa(inTok) + `,"cache_read_tokens":0,"output_tokens":` + strconv.Itoa(outTok) + `,"thinking_tokens":0}`
	}

	// Scan 1: conversation tracked from Antigravity Desktop ONLY.
	deskPath := mustWrite(".gemini/antigravity/brain/conv-two-way/.system_generated/logs/transcript_full.jsonl", step(1, 500, 100)+"\n")

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.Scan(now)

	rep1 := tr.Query(7*86400, "agent", "agy", false, now)
	assertEq(t, len(rep1.Rows), 1)
	assertEq(t, rep1.Rows[0].Input, int64(500))
	assertEq(t, rep1.Rows[0].Output, int64(100))
	assertEq(t, rep1.Rows[0].Turns, int64(1))

	// Scan 2: CLI mirror appears with step 1 (already counted) plus new step 2.
	cliPath := mustWrite(".gemini/antigravity-cli/brain/conv-two-way/.system_generated/logs/transcript_full.jsonl",
		step(1, 500, 100)+"\n"+step(2, 300, 50)+"\n")

	tr2 := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr2.Scan(now + 60)

	rep2 := tr2.Query(7*86400, "agent", "agy", false, now+60)
	assertEq(t, len(rep2.Rows), 1)
	// Step 1 must NOT be double-counted; only step 2 (300/50) is added.
	assertEq(t, rep2.Rows[0].Input, int64(800))
	assertEq(t, rep2.Rows[0].Output, int64(150))
	assertEq(t, rep2.Rows[0].Turns, int64(2))

	// Desktop entry should have been retired in favor of the CLI owner.
	tr2.mu.Lock()
	_, hasDesk := tr2.state.Files[deskPath]
	_, hasCLI := tr2.state.Files[cliPath]
	tr2.mu.Unlock()
	if hasDesk || !hasCLI {
		t.Fatalf("expected ownership transfer from desktop to CLI, hasDesk=%v hasCLI=%v", hasDesk, hasCLI)
	}

	// Scan 3: rescanning unchanged files remains strictly idempotent.
	tr2.Scan(now + 120)
	rep3 := tr2.Query(7*86400, "agent", "agy", false, now+120)
	assertEq(t, rep3.Totals.Input, int64(800))
	assertEq(t, rep3.Totals.Output, int64(150))
	assertEq(t, rep3.Totals.Turns, int64(2))
}

func TestAgyDesktopToCLIHandoffStepLessOverCap(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := time.Now().Unix()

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
	row := func(i int) string {
		ts := time.Unix(now-3600+int64(i), 0).UTC().Format(time.RFC3339)
		return `{"source":"MODEL","model":"gemini-3-pro","created_at":"` + ts + `","input_tokens":` + strconv.Itoa(100+i) + `,"cache_read_tokens":0,"output_tokens":50,"thinking_tokens":0}`
	}

	const initialRows = agyMaxLastIDs + 10 // > 64 step-less rows
	const addedRows = 3

	var deskBuf strings.Builder
	var wantIn1 int64
	for i := 0; i < initialRows; i++ {
		deskBuf.WriteString(row(i))
		deskBuf.WriteByte('\n')
		wantIn1 += int64(100 + i)
	}
	deskPath := mustWrite(".gemini/antigravity/brain/conv-stepless/.system_generated/logs/transcript_full.jsonl", deskBuf.String())

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.Scan(now)

	rep1 := tr.Query(7*86400, "agent", "agy", false, now)
	assertEq(t, rep1.Totals.Turns, int64(initialRows))
	assertEq(t, rep1.Totals.Input, wantIn1)
	assertEq(t, rep1.Totals.Output, int64(initialRows*50))

	tr.mu.Lock()
	if got := len(tr.state.Files[deskPath].Ctx.LastIDs); got != agyMaxLastIDs {
		tr.mu.Unlock()
		t.Fatalf("expected desktop LastIDs capped at %d, got %d", agyMaxLastIDs, got)
	}
	tr.mu.Unlock()

	// Scan 2: CLI mirror appears with all initialRows (already counted) plus addedRows new rows.
	var cliBuf strings.Builder
	cliBuf.WriteString(deskBuf.String())
	wantIn2 := wantIn1
	for i := initialRows; i < initialRows+addedRows; i++ {
		cliBuf.WriteString(row(i))
		cliBuf.WriteByte('\n')
		wantIn2 += int64(100 + i)
	}
	cliPath := mustWrite(".gemini/antigravity-cli/brain/conv-stepless/.system_generated/logs/transcript_full.jsonl", cliBuf.String())

	tr2 := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr2.Scan(now + 60)

	rep2 := tr2.Query(7*86400, "agent", "agy", false, now+60)
	assertEq(t, rep2.Totals.Turns, int64(initialRows+addedRows))
	assertEq(t, rep2.Totals.Input, wantIn2)
	assertEq(t, rep2.Totals.Output, int64((initialRows+addedRows)*50))

	tr2.mu.Lock()
	_, hasDesk := tr2.state.Files[deskPath]
	cliTF := tr2.state.Files[cliPath]
	tr2.mu.Unlock()
	if hasDesk || cliTF == nil {
		t.Fatalf("expected handoff to CLI mirror, hasDesk=%v hasCLI=%v", hasDesk, cliTF != nil)
	}
	if got := len(cliTF.Ctx.LastIDs); got != agyMaxLastIDs {
		t.Fatalf("expected CLI LastIDs capped at %d, got %d", agyMaxLastIDs, got)
	}

	// Scan 3: rescanning remains strictly idempotent.
	tr2.Scan(now + 120)
	rep3 := tr2.Query(7*86400, "agent", "agy", false, now+120)
	assertEq(t, rep3.Totals.Turns, int64(initialRows+addedRows))
	assertEq(t, rep3.Totals.Input, wantIn2)
	assertEq(t, rep3.Totals.Output, int64((initialRows+addedRows)*50))
}
