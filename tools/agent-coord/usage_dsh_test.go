package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func writeDSHPlainFile(t *testing.T, path string, lines []string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
}

func encodeDSHZstdFrames(t *testing.T, frameLines [][]string) []byte {
	t.Helper()
	var out bytes.Buffer
	for _, lines := range frameLines {
		w, err := zstd.NewWriter(&out)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			if _, err := w.Write([]byte(line + "\n")); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out.Bytes()
}

func writeDSHZstdFile(t *testing.T, path string, frameLines [][]string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encodeDSHZstdFrames(t, frameLines), 0o600); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
}

func dshHeaderLine(id, cwd string, createdMS int64, isSeeded bool, origin, parent string, depth int) string {
	m := map[string]any{
		"type":      "session",
		"version":   4,
		"id":        id,
		"createdAt": createdMS,
		"cwd":       cwd,
		"isSeeded":  isSeeded,
	}
	if origin != "" {
		m["origin"] = origin
	}
	if parent != "" {
		m["parentSession"] = parent
	}
	if depth > 0 {
		m["delegationDepth"] = depth
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func dshReqHeaderLine(seq int, tsMS int64, provider, model string) string {
	m := map[string]any{
		"type": "request/header",
		"seq":  seq,
		"time": tsMS,
		"data": map[string]any{
			"header": map[string]any{
				"config": map[string]any{
					"provider": provider,
					"model":    model,
				},
			},
		},
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func dshMsgLine(seq int, tsMS, turn, step int64, inTok, outTok, cacheRead, cacheWrite, reasoning int64) string {
	usage := map[string]any{
		"inputTokens":  inTok,
		"outputTokens": outTok,
	}
	if cacheRead > 0 {
		usage["cacheReadTokens"] = cacheRead
	}
	if cacheWrite > 0 {
		usage["cacheWriteTokens"] = cacheWrite
	}
	if reasoning > 0 {
		usage["reasoningTokens"] = reasoning
	}
	m := map[string]any{
		"type": "assistant/message",
		"seq":  seq,
		"time": tsMS,
		"data": map[string]any{
			"turn":  turn,
			"step":  step,
			"usage": usage,
		},
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func dshAttemptLine(seq int, tsMS, turn, step int64, inTok, outTok, cacheRead int64) string {
	m := map[string]any{
		"type": "assistant/attempt",
		"seq":  seq,
		"time": tsMS,
		"data": map[string]any{
			"turn": turn,
			"step": step,
			"stream": []any{
				map[string]any{
					"type": "chunk",
					"time": tsMS,
					"chunk": map[string]any{
						"type": "usage",
						"usage": map[string]any{
							"inputTokens":     inTok,
							"outputTokens":    outTok,
							"cacheReadTokens": cacheRead,
						},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestDSHMultiFrameZstdAndPlainJSONL(t *testing.T) {
	t.Setenv("DSH_HOME", "")
	home := t.TempDir()
	now := int64(1797780000)
	tsMS := (now - 120) * 1000
	mtime := time.Unix(now-60, 0)

	cordisPatch := `- id: llm-pi-ai
  config:
    providers:
      openrouter:
        apiKeyEnv: OPENROUTER_API_KEY
      openrouter-deepseek:
        displayName: OpenRouter DeepSeek 1214
        apiKeyEnv: OPENROUTER_API_KEY
        baseURL: https://openrouter.ai/api/v1
`
	patchPath := filepath.Join(home, ".dsh", "profiles", "web", "cordis.patch.yml")
	if err := os.MkdirAll(filepath.Dir(patchPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(patchPath, []byte(cordisPatch), 0o600); err != nil {
		t.Fatal(err)
	}

	zstPath := filepath.Join(home, ".dsh", "sessions", "--home-mac-work-decen--", "sess-zst", "session.v4.jsonl.zstd")
	writeDSHZstdFile(t, zstPath, [][]string{
		{
			dshHeaderLine("sess-zst", "/home/mac/work/decen", tsMS, false, "", "", 0),
			dshReqHeaderLine(1, tsMS+10, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
		},
		{
			dshMsgLine(2, tsMS+200, 1, 1, 6000, 300, 2000, 0, 50),
			dshMsgLine(3, tsMS+400, 1, 2, 1000, 100, 5000, 0, 0),
		},
	}, mtime)

	plainPath := filepath.Join(home, ".dsh", "sessions", "--home-mac-work-app--", "sess-plain", "session.jsonl")
	writeDSHPlainFile(t, plainPath, []string{
		dshHeaderLine("sess-plain", "/home/mac/work/app", tsMS, false, "", "", 0),
		dshReqHeaderLine(1, tsMS+10, "deepseek-official", "deepseek-v4-pro"),
		dshMsgLine(2, tsMS+300, 1, 1, 2000, 500, 1000, 0, 0),
	}, mtime)

	tr := newUsageTracker(UsageOptions{
		HomeDir:   home,
		StatePath: filepath.Join(t.TempDir(), "usage.json"),
	})
	tr.Scan(now)

	byAgent := tr.Query(86400, "agent", "", false, now)
	if len(byAgent.Rows) != 1 || byAgent.Rows[0].Key != "dsh" {
		t.Fatalf("byAgent rows = %+v, want single dsh row", byAgent.Rows)
	}
	row := byAgent.Rows[0]
	assertEq(t, row.Input, int64(9000))
	assertEq(t, row.Output, int64(900))
	assertEq(t, row.CacheRead, int64(8000))
	assertEq(t, row.Reasoning, int64(50))
	assertEq(t, row.Turns, int64(3))
	assertEq(t, row.Unpriced, false)
	if row.Cost == nil || *row.Cost <= 0 {
		t.Fatalf("expected priced dsh cost, got %v", row.Cost)
	}

	byProv := tr.Query(86400, "provider", "dsh", false, now)
	gotProv := map[string]int64{}
	for _, r := range byProv.Rows {
		gotProv[r.Key] = r.Total
	}
	if len(gotProv) != 2 || gotProv["openrouter"] != 14400 || gotProv["deepseek"] != 3500 {
		t.Fatalf("provider split = %+v, want openrouter=14400 deepseek=3500", byProv.Rows)
	}
}

func TestDSHCustomCordisRoutingAndPrefixFallback(t *testing.T) {
	t.Setenv("DSH_HOME", "")
	home := t.TempDir()
	now := int64(1797780000)
	tsMS := (now - 120) * 1000
	mtime := time.Unix(now-60, 0)

	// Custom named provider without openrouter prefix mapped via cordis.patch.yml baseURL.
	cordisPatch := `- id: llm-pi-ai
  config:
    providers:
      my-or-proxy:
        apiKeyEnv: MY_SECRET_VAR
        baseURL: https://openrouter.ai/api/v1
`
	patchPath := filepath.Join(home, ".dsh", "profiles", "headless", "cordis.patch.yml")
	if err := os.MkdirAll(filepath.Dir(patchPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(patchPath, []byte(cordisPatch), 0o600); err != nil {
		t.Fatal(err)
	}

	writeDSHPlainFile(t, filepath.Join(home, ".dsh", "sessions", "p1", "s1", "session.jsonl"), []string{
		dshHeaderLine("s1", "/tmp/p1", tsMS, false, "", "", 0),
		dshReqHeaderLine(1, tsMS+5, "my-or-proxy", "deepseek/deepseek-v4.1-flash-1214"),
		dshMsgLine(2, tsMS+10, 1, 1, 100, 50, 0, 0, 0),
	}, mtime)

	// Second home without cordis.patch.yml tests openrouter-* prefix fallback.
	homeNoCfg := t.TempDir()
	writeDSHPlainFile(t, filepath.Join(homeNoCfg, ".dsh", "sessions", "p2", "s2", "session.jsonl"), []string{
		dshHeaderLine("s2", "/tmp/p2", tsMS, false, "", "", 0),
		dshReqHeaderLine(1, tsMS+5, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
		dshMsgLine(2, tsMS+10, 1, 1, 200, 40, 0, 0, 0),
	}, mtime)

	tr1 := newUsageTracker(UsageOptions{HomeDir: home, StatePath: filepath.Join(t.TempDir(), "u1.json")})
	tr1.Scan(now)
	rep1 := tr1.Query(86400, "provider", "dsh", false, now)
	if len(rep1.Rows) != 1 || rep1.Rows[0].Key != "openrouter" || rep1.Rows[0].Total != 150 {
		t.Fatalf("custom cordis routing got %+v", rep1.Rows)
	}

	tr2 := newUsageTracker(UsageOptions{HomeDir: homeNoCfg, StatePath: filepath.Join(t.TempDir(), "u2.json")})
	tr2.Scan(now)
	rep2 := tr2.Query(86400, "provider", "dsh", false, now)
	if len(rep2.Rows) != 1 || rep2.Rows[0].Key != "openrouter" || rep2.Rows[0].Total != 240 {
		t.Fatalf("prefix fallback got %+v", rep2.Rows)
	}
}

func TestDSHIncrementalRescanAndGenerationMigration(t *testing.T) {
	dshDir := t.TempDir()
	t.Setenv("DSH_HOME", dshDir)
	now := int64(1797780000)
	tsMS := (now - 300) * 1000

	sessDir := filepath.Join(dshDir, "sessions", "proj", "s-mig")
	v3Path := filepath.Join(sessDir, "session.v3.jsonl.zstd")
	frame1 := []string{
		dshHeaderLine("s-mig", "/tmp/proj", tsMS, false, "", "", 0),
		dshReqHeaderLine(1, tsMS+10, "deepseek-account", "deepseek-flash"),
		dshMsgLine(2, tsMS+20, 1, 1, 1000, 200, 0, 0, 0),
	}
	writeDSHZstdFile(t, v3Path, [][]string{frame1}, time.Unix(now-200, 0))

	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.Scan(now)
	assertEq(t, tr.Query(86400, "agent", "", false, now).Totals.Total, int64(1200))

	// Append a second zstd frame to v3 -> incremental rescan adds only new tokens.
	frame2 := []string{
		dshMsgLine(3, tsMS+40, 1, 2, 500, 100, 0, 0, 0),
	}
	writeDSHZstdFile(t, v3Path, [][]string{frame1, frame2}, time.Unix(now-150, 0))
	tr.Scan(now)
	assertEq(t, tr.Query(86400, "agent", "", false, now).Totals.Total, int64(1800))

	// Migrate to v4 in the same directory containing old + new events -> only v4 is read, old events not double-counted.
	v4Path := filepath.Join(sessDir, "session.v4.jsonl.zstd")
	frame3 := []string{
		dshMsgLine(4, tsMS+60, 2, 1, 300, 50, 0, 0, 0),
	}
	writeDSHZstdFile(t, v4Path, [][]string{frame1, frame2, frame3}, time.Unix(now-60, 0))
	tr.Scan(now)
	rep := tr.Query(86400, "agent", "", false, now)
	assertEq(t, rep.Totals.Total, int64(2150))
	assertEq(t, rep.Totals.Turns, int64(3))
}

func TestDSHSettlementRetriesAndTrailingUnsettledAttempt(t *testing.T) {
	dshDir := t.TempDir()
	t.Setenv("DSH_HOME", dshDir)
	now := int64(1797780000)
	tsMS := (now - 120) * 1000
	logPath := filepath.Join(dshDir, "sessions", "proj", "s-retry", "session.jsonl")

	// Scan 1: settled step (attempt + message -> 1 slot), retried step (attempt + retry-started + message -> 2 slots),
	// plus a trailing unsettled attempt on a freshly modified file (mtime = now - 5s -> deferred).
	retryLine, _ := json.Marshal(map[string]any{
		"type": "llm/retry-started",
		"seq":  5,
		"time": tsMS + 50,
		"data": map[string]any{"turn": 1, "step": 2, "retry": 1},
	})
	lines := []string{
		dshHeaderLine("s-retry", "/tmp/proj", tsMS, false, "", "", 0),
		dshReqHeaderLine(1, tsMS+5, "deepseek-official", "deepseek-v4-pro"),
		// Step 1: streaming attempt replaced by settlement.
		dshAttemptLine(2, tsMS+10, 1, 1, 100, 10, 0),
		dshMsgLine(3, tsMS+20, 1, 1, 1000, 200, 0, 0, 0),
		// Step 2: attempt, retry-started, settled message -> both attempts counted.
		dshAttemptLine(4, tsMS+30, 1, 2, 400, 40, 0),
		string(retryLine),
		dshMsgLine(6, tsMS+60, 1, 2, 500, 100, 0, 0, 0),
		// Step 3: trailing in-flight unsettled attempt.
		dshAttemptLine(7, tsMS+80, 1, 3, 700, 70, 0),
	}
	writeDSHPlainFile(t, logPath, lines, time.Unix(now-5, 0))

	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.Scan(now)
	rep := tr.Query(86400, "agent", "", false, now)
	// Expected so far: step 1 (1200) + step 2 attempt1 (440) + step 2 attempt2 (600) = 2240; step 3 deferred.
	assertEq(t, rep.Totals.Total, int64(2240))
	assertEq(t, rep.Totals.Turns, int64(3))

	// Scan 2: step 3 settles with assistant/message -> counted once with settled usage (880), zero double-count.
	lines = append(lines, dshMsgLine(8, tsMS+90, 1, 3, 800, 80, 0, 0, 0))
	writeDSHPlainFile(t, logPath, lines, time.Unix(now-2, 0))
	tr.Scan(now)
	rep2 := tr.Query(86400, "agent", "", false, now)
	assertEq(t, rep2.Totals.Total, int64(3120))
	assertEq(t, rep2.Totals.Turns, int64(4))

	// Scan 3: another trailing unsettled attempt whose mtime is older than quiet threshold -> emitted.
	lines = append(lines, dshAttemptLine(9, tsMS+100, 1, 4, 300, 30, 0))
	writeDSHPlainFile(t, logPath, lines, time.Unix(now-60, 0))
	tr.Scan(now)
	rep3 := tr.Query(86400, "agent", "", false, now)
	assertEq(t, rep3.Totals.Total, int64(3450))
}

func TestDSHSeededAndForkedSessions(t *testing.T) {
	dshDir := t.TempDir()
	t.Setenv("DSH_HOME", dshDir)
	now := int64(1797780000)
	tsMS := (now - 120) * 1000
	mtime := time.Unix(now-60, 0)

	endSeedInherited, _ := json.Marshal(map[string]any{
		"type": "session/end-seed",
		"seq":  4,
		"time": tsMS + 30,
		"data": map[string]any{"inherited": true},
	})
	writeDSHPlainFile(t, filepath.Join(dshDir, "sessions", "proj", "fork-1", "session.jsonl"), []string{
		dshHeaderLine("fork-1", "/tmp/proj", tsMS, true, "fork", "root-1", 0),
		dshReqHeaderLine(1, tsMS+5, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
		// Inherited turn must be skipped, while request/header provider+model remain active.
		dshMsgLine(2, tsMS+20, 1, 1, 9000, 900, 0, 0, 0),
		string(endSeedInherited),
		// New turn after seed boundary must be counted.
		dshMsgLine(5, tsMS+50, 2, 1, 400, 100, 0, 0, 0),
	}, mtime)

	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.Scan(now)

	rep := tr.Query(86400, "provider", "dsh", false, now)
	if len(rep.Rows) != 1 || rep.Rows[0].Key != "openrouter" || rep.Rows[0].Total != 500 {
		t.Fatalf("seeded fork usage = %+v, want openrouter total=500", rep.Rows)
	}
	linked := tr.BuildLinkedReport(86400, "dsh", t.TempDir(), nil, now)
	if len(linked.Sessions) != 1 || linked.Sessions[0].Session != "fork-1" || linked.Sessions[0].SubagentCount != 0 {
		t.Fatalf("forked user session should remain independent root, got %+v", linked.Sessions)
	}
}

func TestDSHSubagentsTitlesAndLiveSessions(t *testing.T) {
	dshDir := t.TempDir()
	t.Setenv("DSH_HOME", dshDir)
	now := int64(1797780000)
	tsMS := (now - 120) * 1000

	titleFallback, _ := json.Marshal(map[string]any{
		"type": "session/title",
		"seq":  2,
		"time": tsMS + 5,
		"data": map[string]any{"title": "Initial fallback"},
	})
	titleUser, _ := json.Marshal(map[string]any{
		"type": "session/title",
		"seq":  4,
		"time": tsMS + 40,
		"data": map[string]any{"title": "d - main"},
	})
	turnStart, _ := json.Marshal(map[string]any{
		"type": "turn/start",
		"seq":  5,
		"time": (now - 10) * 1000,
		"data": map[string]any{"turn": 2},
	})
	turnEnd, _ := json.Marshal(map[string]any{
		"type": "turn/end",
		"seq":  5,
		"time": (now - 90) * 1000,
		"data": map[string]any{"turn": 1},
	})
	subDesc, _ := json.Marshal(map[string]any{
		"type": "subagent/descriptor",
		"seq":  0,
		"time": tsMS + 10,
		"data": map[string]any{"version": 3, "mode": "continuable", "provider": "spawn", "label": "Finish T17 Nicoby miss audit"},
	})

	writeDSHPlainFile(t, filepath.Join(dshDir, "sessions", "decen", "root-1", "session.jsonl"), []string{
		dshHeaderLine("root-1", "/home/mac/work/decen", tsMS, false, "", "", 0),
		dshReqHeaderLine(1, tsMS+2, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
		string(titleFallback),
		dshMsgLine(3, tsMS+20, 1, 1, 1000, 100, 0, 0, 0),
		string(titleUser),
		string(turnStart),
	}, time.Unix(now-10, 0))

	writeDSHPlainFile(t, filepath.Join(dshDir, "sessions", "decen", "sub-1", "session.jsonl"), []string{
		dshHeaderLine("sub-1", "/home/mac/work/decen", tsMS+5, false, "subagent", "root-1", 1),
		string(subDesc),
		dshReqHeaderLine(1, tsMS+12, "openrouter-deepseek", "deepseek/deepseek-v4.1-flash-1214"),
		dshMsgLine(2, tsMS+30, 1, 1, 500, 50, 0, 0, 0),
		string(turnEnd),
	}, time.Unix(now-90, 0))

	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.Scan(now)

	linked := tr.BuildLinkedReport(86400, "dsh", t.TempDir(), nil, now)
	if len(linked.Sessions) != 1 {
		t.Fatalf("expected 1 root session with rolled-up subagent, got %+v", linked.Sessions)
	}
	root := linked.Sessions[0]
	assertEq(t, root.Session, "root-1")
	assertEq(t, root.Title, "d - main")
	assertEq(t, root.SubagentCount, 1)
	assertEq(t, root.OwnUsage.Total(), int64(1100))
	assertEq(t, root.SubagentUsage.Total(), int64(550))
	assertEq(t, root.TotalUsage.Total(), int64(1650))

	live := tr.LiveSessions(now, "dsh")
	states := map[string]string{}
	titles := map[string]string{}
	for _, s := range live {
		states[s.Session] = s.State
		titles[s.Session] = s.Title
	}
	assertEq(t, states["root-1"], "working")
	assertEq(t, states["sub-1"], "idle")
	assertEq(t, titles["sub-1"], "Finish T17 Nicoby miss audit")
}

func TestDSHTornFrameIncompleteLineAndInflationCap(t *testing.T) {
	dshDir := t.TempDir()
	t.Setenv("DSH_HOME", dshDir)
	now := int64(1797780000)
	tsMS := (now - 120) * 1000
	mtime := time.Unix(now-60, 0)

	// Zstd log with a valid frame followed by torn trailing frame bytes.
	validBytes := encodeDSHZstdFrames(t, [][]string{
		{
			dshHeaderLine("s-torn", "/tmp/proj", tsMS, false, "", "", 0),
			dshReqHeaderLine(1, tsMS+5, "deepseek-official", "deepseek-v4-pro"),
			dshMsgLine(2, tsMS+20, 1, 1, 1200, 300, 0, 0, 0),
		},
	})
	tornBytes := append(validBytes, []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0xff, 0xaa}...)
	tornPath := filepath.Join(dshDir, "sessions", "proj", "s-torn", "session.v4.jsonl.zstd")
	if err := os.MkdirAll(filepath.Dir(tornPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tornPath, tornBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(tornPath, mtime, mtime)

	// Plain JSONL with a valid line followed by an unfinished line lacking trailing newline.
	plainPath := filepath.Join(dshDir, "sessions", "proj", "s-unfin", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(plainPath), 0o700); err != nil {
		t.Fatal(err)
	}
	plainContent := strings.Join([]string{
		dshHeaderLine("s-unfin", "/tmp/proj", tsMS, false, "", "", 0),
		dshReqHeaderLine(1, tsMS+5, "deepseek-official", "deepseek-v4-pro"),
		dshMsgLine(2, tsMS+20, 1, 1, 400, 100, 0, 0, 0),
	}, "\n") + "\n" + `{"type":"assistant/message","seq":3`
	if err := os.WriteFile(plainPath, []byte(plainContent), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(plainPath, mtime, mtime)

	// Oversized plain JSONL (>64 MiB) is rejected by the cap without OOM.
	bigPath := filepath.Join(dshDir, "sessions", "proj", "s-big", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(bigPath), 0o700); err != nil {
		t.Fatal(err)
	}
	bigFile, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bigFile.WriteString(dshHeaderLine("s-big", "/tmp/proj", tsMS, false, "", "", 0) + "\n")
	pad := bytes.Repeat([]byte{' '}, 1024*1024)
	for i := 0; i < 65; i++ {
		_, _ = bigFile.Write(pad)
	}
	_ = bigFile.Close()
	_ = os.Chtimes(bigPath, mtime, mtime)
	if _, ok := readDSHLogLines(bigPath); ok {
		t.Fatalf("expected oversized plain log to be skipped by dshMaxLogBytes cap")
	}

	// Oversized compressed zstd payload (>64 MiB inflated) is rejected by the cap.
	bigZstPath := filepath.Join(dshDir, "sessions", "proj", "s-bigz", "session.v4.jsonl.zstd")
	if err := os.MkdirAll(filepath.Dir(bigZstPath), 0o700); err != nil {
		t.Fatal(err)
	}
	zf, err := os.Create(bigZstPath)
	if err != nil {
		t.Fatal(err)
	}
	zw, err := zstd.NewWriter(zf)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zw.Write([]byte(dshHeaderLine("s-bigz", "/tmp/proj", tsMS, false, "", "", 0) + "\n"))
	for i := 0; i < 65; i++ {
		_, _ = zw.Write(pad)
	}
	_ = zw.Close()
	_ = zf.Close()
	_ = os.Chtimes(bigZstPath, mtime, mtime)
	if _, ok := readDSHLogLines(bigZstPath); ok {
		t.Fatalf("expected oversized zstd log to be skipped by dshMaxLogBytes cap")
	}

	tr := newUsageTracker(UsageOptions{HomeDir: t.TempDir(), StatePath: filepath.Join(t.TempDir(), "usage.json")})
	tr.Scan(now)
	rep := tr.Query(86400, "agent", "", false, now)
	if len(rep.Rows) != 1 || rep.Rows[0].Key != "dsh" || rep.Rows[0].Total != 2000 {
		t.Fatalf("expected torn+unfinished logs to total 2000 and oversized to skip, got %+v", rep.Rows)
	}
}

func TestDSHStorageDiscovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DSH_HOME", "")

	dshLog := filepath.Join(home, ".dsh", "sessions", "p", "s1", "session.v4.jsonl.zstd")
	writeDSHZstdFile(t, dshLog, [][]string{{dshHeaderLine("s1", "/tmp/p", 1797780000000, false, "", "", 0)}}, time.Now())

	rep := ScanAgentStorage(home, 1000)
	var found *AgentStorageEntry
	for i := range rep.Entries {
		if rep.Entries[i].Agent == "dsh" {
			found = &rep.Entries[i]
			break
		}
	}
	if found == nil || found.Files != 1 || found.Bytes == 0 {
		t.Fatalf("expected dsh entry in storage report, got %+v", rep.Entries)
	}

	customDSH := filepath.Join(t.TempDir(), "custom-dsh")
	t.Setenv("DSH_HOME", customDSH)
	writeDSHPlainFile(t, filepath.Join(customDSH, "sessions", "p", "s2", "session.jsonl"), []string{
		dshHeaderLine("s2", "/tmp/p", 1797780000000, false, "", "", 0),
	}, time.Now())
	rep2 := ScanAgentStorage("", 1000)
	var foundCustom *AgentStorageEntry
	for i := range rep2.Entries {
		if rep2.Entries[i].Agent == "dsh" {
			foundCustom = &rep2.Entries[i]
			break
		}
	}
	if foundCustom == nil || foundCustom.Files < 2 {
		t.Fatalf("expected dsh storage to include DSH_HOME, got %+v", foundCustom)
	}
}
