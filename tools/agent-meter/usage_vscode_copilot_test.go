package meter

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func vscodeTestUserDir(home string) string {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Code", "User")
	case "windows":
		return filepath.Join(home, "AppData", "Roaming", "Code", "User")
	default:
		return filepath.Join(home, ".config", "Code", "User")
	}
}

func writeVSCodeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVSCodeCopilotDiscoveryCrossPlatform(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// macOS layout: Code + Code - Insiders + empty window + duplicate stem (.json vs .jsonl)
	macWS := filepath.Join(root, "Library", "Application Support", "Code", "User", "workspaceStorage", "h1", "chatSessions")
	macIns := filepath.Join(root, "Library", "Application Support", "Code - Insiders", "User", "workspaceStorage", "h2", "chatSessions")
	macEmpty := filepath.Join(root, "Library", "Application Support", "Code", "User", "globalStorage", "emptyWindowChatSessions")
	writeVSCodeTestFile(t, filepath.Join(macWS, "dup.json"), `{}`)
	writeVSCodeTestFile(t, filepath.Join(macWS, "dup.jsonl"), `{}`)
	writeVSCodeTestFile(t, filepath.Join(macWS, "old.json"), `{}`)
	writeVSCodeTestFile(t, filepath.Join(macIns, "ins.jsonl"), `{}`)
	writeVSCodeTestFile(t, filepath.Join(macEmpty, "empty.json"), `{}`)

	gotMac := discoverVSCodeSessionFiles("darwin", root, "", "")
	if len(gotMac) != 4 {
		t.Fatalf("darwin discovery got %d files (%v), want 4 (deduping dup.json in favor of dup.jsonl)", len(gotMac), gotMac)
	}
	joinedMac := strings.Join(gotMac, "\n")
	if strings.Contains(joinedMac, "dup.json\n") || strings.HasSuffix(joinedMac, "dup.json") {
		t.Fatalf("expected dup.jsonl to win over dup.json, got %v", gotMac)
	}
	if !strings.Contains(joinedMac, "dup.jsonl") || !strings.Contains(joinedMac, "ins.jsonl") || !strings.Contains(joinedMac, "empty.json") {
		t.Fatalf("missing expected darwin session files: %v", gotMac)
	}

	// Linux layout: XDG_CONFIG_HOME + ~/.config
	xdgDir := filepath.Join(root, "xdg")
	writeVSCodeTestFile(t, filepath.Join(xdgDir, "Code", "User", "workspaceStorage", "lx1", "chatSessions", "a.jsonl"), `{}`)
	writeVSCodeTestFile(t, filepath.Join(root, ".config", "Code - Insiders", "User", "globalStorage", "emptyWindowChatSessions", "b.json"), `{}`)
	gotLinux := discoverVSCodeSessionFiles("linux", root, xdgDir, "")
	if len(gotLinux) != 2 {
		t.Fatalf("linux discovery got %d files (%v), want 2", len(gotLinux), gotLinux)
	}

	// Windows layout: APPDATA + Home/AppData/Roaming
	appData := filepath.Join(root, "CustomAppData")
	writeVSCodeTestFile(t, filepath.Join(appData, "Code", "User", "workspaceStorage", "w1", "chatSessions", "w1.jsonl"), `{}`)
	writeVSCodeTestFile(t, filepath.Join(root, "AppData", "Roaming", "Code - Insiders", "User", "workspaceStorage", "w2", "chatSessions", "w2.json"), `{}`)
	gotWin := discoverVSCodeSessionFiles("windows", root, "", appData)
	if len(gotWin) != 2 {
		t.Fatalf("windows discovery got %d files (%v), want 2", len(gotWin), gotWin)
	}
}

func TestVSCodeCopilotWorkspaceURI(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw       string
		isWSFile  bool
		wantCwd   string
		wantLabel string
	}{
		{"file:///Users/mac/src/agent-coord", false, "/Users/mac/src/agent-coord", "agent-coord"},
		{"file:///Users/mac/My%20Projects/cool%20app/", false, "/Users/mac/My Projects/cool app", "cool app"},
		{"file:///c%3A/Users/dev/src/win-repo", false, "c:/Users/dev/src/win-repo", "win-repo"},
		{"vscode-remote://ssh-remote+box/home/dev/remote-repo", false, "/home/dev/remote-repo", "remote-repo"},
		{"file:///Users/mac/src/multi/team-app.code-workspace", true, "/Users/mac/src/multi/team-app", "team-app"},
		{"", false, "", "unknown"},
	}
	for _, tc := range cases {
		cwd := parseVSCodeWorkspaceURI(tc.raw, tc.isWSFile)
		if cwd != tc.wantCwd {
			t.Errorf("parseVSCodeWorkspaceURI(%q, %v) = %q, want %q", tc.raw, tc.isWSFile, cwd, tc.wantCwd)
		}
		if got := repoLabel(cwd); got != tc.wantLabel {
			t.Errorf("repoLabel(%q) = %q, want %q", cwd, got, tc.wantLabel)
		}
	}
}

func TestVSCodeCopilotDetailsAndModelResolution(t *testing.T) {
	t.Parallel()
	cases := []struct {
		details     string
		wantModel   string
		wantCredits float64
		wantHasCred bool
	}{
		{"GPT-4.1 • 5.7 credits", "gpt-4.1", 5.7, true},
		{"Gemini 3.5 Flash • 7.6 credits", "gemini-3.5-flash", 7.6, true},
		{"GPT-5 • 1 credit", "gpt-5", 1.0, true},
		{"Claude Haiku 4.5 • 0.3x", "claude-haiku-4.5", 0, false},
		{"GPT-5-Codex (Preview) • 1x", "gpt-5-codex", 0, false},
		{"Claude Sonnet 4.5 • 0.9x", "claude-sonnet-4.5", 0, false},
	}
	for _, tc := range cases {
		m, c, ok := parseVSCodeDetails(tc.details)
		if m != tc.wantModel || ok != tc.wantHasCred || math.Abs(c-tc.wantCredits) > 1e-9 {
			t.Errorf("parseVSCodeDetails(%q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.details, m, c, ok, tc.wantModel, tc.wantCredits, tc.wantHasCred)
		}
	}

	// pickVSCodeModel prefers resolvedModel > usageModel > roundModel > non-auto reqModel > detailsModel.
	assertEq(t, pickVSCodeModel("claude-haiku-4-5-20251001", "", "", "copilot/auto", "claude-haiku-4.5"), "claude-haiku-4-5-20251001")
	assertEq(t, pickVSCodeModel("", "", "", "copilot/auto", "gpt-5"), "gpt-5")
	assertEq(t, pickVSCodeModel("", "", "", "copilot/claude-sonnet-4.5", "claude-sonnet-4.5"), "claude-sonnet-4.5")
	assertEq(t, pickVSCodeModel("", "", "gpt-4.1", "copilot/auto", "gpt-4.1"), "gpt-4.1")
}

func TestVSCodeCopilotJSONIncremental(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	tsMS := (now - 120) * 1000
	userDir := vscodeTestUserDir(root)

	wsDir := filepath.Join(userDir, "workspaceStorage", "ws-alpha")
	writeVSCodeTestFile(t, filepath.Join(wsDir, "workspace.json"), `{"folder": "file:///Users/dev/src/alpha-repo"}`)

	sessPath := filepath.Join(wsDir, "chatSessions", "sess-json-1.json")
	// Scan 1: Turn 1 (structured OpenAI-style usage with cache + nano credits),
	// Turn 2 (legacy thinking-only tokens with copilot/auto + details "GPT-5 • 0.9x"),
	// Turn 3 (in-progress streaming request: result == null).
	scan1Doc := `{
		"version": 3,
		"sessionId": "sess-json-1",
		"customTitle": "Refactor parser",
		"creationDate": ` + jsonInt(tsMS-60000) + `,
		"requests": [
			{
				"requestId": "req-1",
				"timestamp": ` + jsonInt(tsMS-30000) + `,
				"modelId": "copilot/claude-sonnet-4",
				"result": {
					"details": "Claude Sonnet 4 • 1x",
					"metadata": {
						"usage": {
							"promptTokens": 1000,
							"cacheReadTokens": 400,
							"cacheWriteTokens": 100,
							"outputTokens": 200,
							"copilotUsage": {"totalNanoAiu": 3000000000}
						}
					}
				}
			},
			{
				"requestId": "req-2",
				"timestamp": ` + jsonInt(tsMS-15000) + `,
				"modelId": "copilot/auto",
				"result": {
					"details": "GPT-5 • 0.9x",
					"metadata": {
						"toolCallRounds": [
							{"thinking": {"tokens": 1000}},
							{"thinking": {"tokens": 500}}
						]
					}
				}
			},
			{
				"requestId": "req-3",
				"timestamp": ` + jsonInt(tsMS) + `,
				"modelId": "copilot/claude-sonnet-4"
			}
		]
	}`
	writeVSCodeTestFile(t, sessPath, scan1Doc)

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.mu.Lock()
	tr.scanVSCodeCopilotLocked(now - 365*86400)
	tr.saveLocked()
	tr.mu.Unlock()

	rep := tr.Query(7*86400, "agent", vscodeCopilotKind, true, now)
	assertEq(t, len(rep.Rows), 1)
	// Turn 1: freshIn = 1000 - 400 - 100 = 500, cacheR = 400, cacheW = 100, out = 200, cost = 3.0 * $0.01 = $0.03.
	// Turn 2: reasoning = 1500 -> output = 1500, model = gpt-5 ($10/M output -> $0.015).
	// Turn 3: no result yet -> NOT counted, TurnOpen = true.
	assertEq(t, rep.Rows[0].Input, int64(500))
	assertEq(t, rep.Rows[0].CacheRead, int64(400))
	assertEq(t, rep.Rows[0].CacheWrite, int64(100))
	assertEq(t, rep.Rows[0].Output, int64(1700))
	assertEq(t, rep.Rows[0].Reasoning, int64(1500))
	assertEq(t, rep.Rows[0].Turns, int64(2))
	if rep.Rows[0].Cost == nil || math.Abs(*rep.Rows[0].Cost-0.045) > 1e-6 {
		t.Fatalf("scan1 cost = %v, want 0.045", rep.Rows[0].Cost)
	}
	assertEq(t, len(rep.Live), 1)
	assertEq(t, rep.Live[0].State, "working")
	assertEq(t, rep.Live[0].Repo, "alpha-repo")
	assertEq(t, rep.Live[0].Title, "Refactor parser")

	// Reload from disk and rescan unchanged: totals must remain identical.
	tr2 := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr2.mu.Lock()
	tr2.scanVSCodeCopilotLocked(now - 365*86400)
	tr2.saveLocked()
	tr2.mu.Unlock()
	rep2 := tr2.Query(7*86400, "agent", vscodeCopilotKind, false, now)
	assertEq(t, rep2.Totals.Total, rep.Totals.Total)
	assertEq(t, rep2.Totals.Turns, int64(2))

	// Scan 2: Turn 3 completes with Anthropic-style usage AND Turn 4 is added (10 days later,
	// simulating reopening an old session well past SeenResponses's 7-day retention).
	laterNow := now + 10*86400
	laterMS := (laterNow - 60) * 1000
	scan2Doc := `{
		"version": 3,
		"sessionId": "sess-json-1",
		"customTitle": "Refactor parser",
		"creationDate": ` + jsonInt(tsMS-60000) + `,
		"requests": [
			{
				"requestId": "req-1",
				"timestamp": ` + jsonInt(tsMS-30000) + `,
				"modelId": "copilot/claude-sonnet-4",
				"result": {
					"details": "Claude Sonnet 4 • 1x",
					"metadata": {
						"usage": {
							"promptTokens": 1000,
							"cacheReadTokens": 400,
							"cacheWriteTokens": 100,
							"outputTokens": 200,
							"copilotUsage": {"totalNanoAiu": 3000000000}
						}
					}
				}
			},
			{
				"requestId": "req-2",
				"timestamp": ` + jsonInt(tsMS-15000) + `,
				"modelId": "copilot/auto",
				"result": {
					"details": "GPT-5 • 0.9x",
					"metadata": {
						"toolCallRounds": [
							{"thinking": {"tokens": 1000}},
							{"thinking": {"tokens": 500}}
						]
					}
				}
			},
			{
				"requestId": "req-3",
				"timestamp": ` + jsonInt(tsMS) + `,
				"modelId": "copilot/claude-sonnet-4",
				"result": {
					"details": "Claude Sonnet 4 • 1x",
					"metadata": {
						"usage": {
							"input_tokens": 800,
							"cache_read_input_tokens": 200,
							"cache_creation_input_tokens": 50,
							"output_tokens": 300
						}
					}
				}
			},
			{
				"requestId": "req-4",
				"timestamp": ` + jsonInt(laterMS) + `,
				"modelId": "copilot/claude-haiku-4.5",
				"result": {
					"details": "Claude Haiku 4.5 • 2.5 credits",
					"metadata": {
						"promptTokens": 2000,
						"outputTokens": 100
					}
				}
			}
		]
	}`
	writeVSCodeTestFile(t, sessPath, scan2Doc)
	// Set mtime to 60s before laterNow (> usageWorkingSec, <= usageActiveSec)
	// so the completed session reports as "idle" rather than "working".
	laterMod := time.Unix(laterNow-60, 0)
	_ = os.Chtimes(sessPath, laterMod, laterMod)

	tr2.mu.Lock()
	tr2.state.Seen.Prune(laterNow - seenRetentionSec)
	tr2.scanVSCodeCopilotLocked(laterNow - 365*86400)
	tr2.saveLocked()
	tr2.mu.Unlock()

	rep3 := tr2.Query(30*86400, "agent", vscodeCopilotKind, true, laterNow)
	assertEq(t, len(rep3.Rows), 1)
	// Added Turn 3 (800 in, 200 cacheR, 50 cacheW, 300 out) + Turn 4 (2000 in, 100 out).
	// Turns 1 & 2 must NOT be double-counted even after 10 days!
	assertEq(t, rep3.Rows[0].Input, int64(500+800+2000))
	assertEq(t, rep3.Rows[0].CacheRead, int64(400+200))
	assertEq(t, rep3.Rows[0].CacheWrite, int64(100+50))
	assertEq(t, rep3.Rows[0].Output, int64(1700+300+100))
	assertEq(t, rep3.Rows[0].Turns, int64(4))
	assertEq(t, len(rep3.Live), 1)
	assertEq(t, rep3.Live[0].State, "idle")
}

func TestVSCodeCopilotJSONLPatchLogAndIncremental(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	baseMS := (now - 300) * 1000
	userDir := vscodeTestUserDir(root)

	wsDir := filepath.Join(userDir, "workspaceStorage", "ws-beta")
	writeVSCodeTestFile(t, filepath.Join(wsDir, "workspace.json"), `{"workspace": "file:///Users/dev/src/beta-app.code-workspace"}`)
	sessPath := filepath.Join(wsDir, "chatSessions", "sess-jsonl-1.jsonl")

	// Empty window session too (verifies unknown repo fallback).
	emptyPath := filepath.Join(userDir, "globalStorage", "emptyWindowChatSessions", "empty-1.jsonl")
	writeVSCodeTestFile(t, emptyPath,
		`{"kind":0,"v":{"version":3,"sessionId":"empty-1","creationDate":`+jsonInt(baseMS)+`,"requests":[{"requestId":"e1","timestamp":`+jsonInt(baseMS)+`,"modelId":"copilot/auto","completionTokens":400,"modelState":{"value":1,"completedAt":`+jsonInt(baseMS+5000)+`},"result":{"details":"Claude Haiku 4.5 • 0.3x","metadata":{"resolvedModel":"claude-haiku-4-5-20251001","promptTokens":10000,"outputTokens":100}}}]}}`+"\n")

	// Stage 1: kind 0 snapshot with req[0] + kind 1 result/modelState/completionTokens
	// + kind 2 append req[1] (canceled/replaced later) + kind 2 streaming req[2] with partial completionTokens and NO result yet.
	stage1Lines := []string{
		`{"kind":0,"v":{"version":3,"sessionId":"sess-jsonl-1","customTitle":"Copy subs","creationDate":` + jsonInt(baseMS) + `,"requests":[{"requestId":"r0","timestamp":` + jsonInt(baseMS+1000) + `,"modelId":"copilot/auto"}]}}`,
		`{"kind":1,"k":["requests",0,"result"],"v":{"details":"GPT-4.1 • 5.7 credits","metadata":{"promptTokens":21101,"outputTokens":29,"resolvedModel":"gpt-4.1-2025-04-14","toolCallRounds":[{"modelId":"gpt-4.1"},{"modelId":"gpt-4.1"}]}}}`,
		`{"kind":1,"k":["requests",0,"modelState"],"v":{"value":1,"completedAt":` + jsonInt(baseMS+50000) + `}}`,
		`{"kind":1,"k":["requests",0,"completionTokens"],"v":1206}`,
		// Ignored noisy patch (must be skipped cleanly)
		`{"kind":2,"k":["requests",0,"response"],"i":1,"v":[{"value":"giant markdown blob"}]}`,
		// Pending/streaming request with partial completionTokens but NO result yet -> must NOT be counted yet!
		`{"kind":2,"k":["requests"],"v":[{"requestId":"r1-canceled","timestamp":` + jsonInt(baseMS+60000) + `,"modelId":"copilot/auto","completionTokens":500}]}`,
	}
	writeVSCodeTestFile(t, sessPath, strings.Join(stage1Lines, "\n")+"\n")

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.mu.Lock()
	tr.scanVSCodeCopilotLocked(now - 365*86400)
	tr.saveLocked()
	tr.mu.Unlock()

	byRepo := tr.Query(7*86400, "repo", vscodeCopilotKind, false, now)
	repoMap := map[string]UsageRow{}
	for _, r := range byRepo.Rows {
		repoMap[r.Key] = r
	}
	// beta-app: only r0 counted (21101 in, 1206 out from completionTokens > outputTokens=29, cost = 5.7 * $0.01 = $0.057).
	// r1-canceled must NOT have been counted prematurely!
	assertEq(t, repoMap["beta-app"].Input, int64(21101))
	assertEq(t, repoMap["beta-app"].Output, int64(1206))
	assertEq(t, repoMap["beta-app"].Turns, int64(1))
	if repoMap["beta-app"].Cost == nil || math.Abs(*repoMap["beta-app"].Cost-0.057) > 1e-6 {
		t.Fatalf("beta-app stage1 cost = %v, want 0.057", repoMap["beta-app"].Cost)
	}
	// empty window session: repo "unknown", claude-haiku-4-5-20251001 ($1/M in + $5/M out -> 10000*1 + 400*5 = $0.012).
	assertEq(t, repoMap["unknown"].Input, int64(10000))
	assertEq(t, repoMap["unknown"].Output, int64(400))
	if repoMap["unknown"].Cost == nil || math.Abs(*repoMap["unknown"].Cost-0.012) > 1e-6 {
		t.Fatalf("empty window cost = %v, want 0.012", repoMap["unknown"].Cost)
	}

	// Stage 2: splice at i=1 replaces r1-canceled with completed r1-real (Gemini 3.5 Flash • 7.6 credits).
	f, err := os.OpenFile(sessPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"kind":2,"k":["requests"],"i":1,"v":[{"requestId":"r1-real","timestamp":` + jsonInt(baseMS+70000) + `,"modelId":"copilot/gemini-3.5-flash","completionTokens":245,"modelState":{"value":1,"completedAt":` + jsonInt(baseMS+75000) + `},"result":{"details":"Gemini 3.5 Flash • 7.6 credits","metadata":{"promptTokens":24765,"outputTokens":43,"resolvedModel":"gemini-3.5-flash"}}}]}` + "\n")
	_ = f.Close()
	mod2 := time.Unix(now+10, 0)
	_ = os.Chtimes(sessPath, mod2, mod2)

	tr.mu.Lock()
	tr.scanVSCodeCopilotLocked(now - 365*86400)
	tr.saveLocked()
	tr.mu.Unlock()

	byModel := tr.Query(7*86400, "model", vscodeCopilotKind, false, now+10)
	modelMap := map[string]UsageRow{}
	for _, r := range byModel.Rows {
		modelMap[r.Key] = r
	}
	assertEq(t, modelMap["gpt-4.1-2025-04-14"].Input, int64(21101))
	assertEq(t, modelMap["gpt-4.1-2025-04-14"].Output, int64(1206))
	assertEq(t, modelMap["gemini-3.5-flash"].Input, int64(24765))
	assertEq(t, modelMap["gemini-3.5-flash"].Output, int64(245))
	if modelMap["gemini-3.5-flash"].Cost == nil || math.Abs(*modelMap["gemini-3.5-flash"].Cost-0.076) > 1e-6 {
		t.Fatalf("gemini-3.5-flash cost = %v, want 0.076", modelMap["gemini-3.5-flash"].Cost)
	}

	// Stage 3: VS Code compacts the .jsonl file into a single kind=0 snapshot containing
	// r0 + r1-real + a brand new r2. Only r2 may be added!
	compacted := `{"kind":0,"v":{"version":3,"sessionId":"sess-jsonl-1","customTitle":"Copy subs","creationDate":` + jsonInt(baseMS) + `,"requests":[` +
		`{"requestId":"r0","timestamp":` + jsonInt(baseMS+1000) + `,"modelId":"copilot/auto","completionTokens":1206,"result":{"details":"GPT-4.1 • 5.7 credits","metadata":{"promptTokens":21101,"outputTokens":29,"resolvedModel":"gpt-4.1-2025-04-14"}}},` +
		`{"requestId":"r1-real","timestamp":` + jsonInt(baseMS+70000) + `,"modelId":"copilot/gemini-3.5-flash","completionTokens":245,"result":{"details":"Gemini 3.5 Flash • 7.6 credits","metadata":{"promptTokens":24765,"outputTokens":43,"resolvedModel":"gemini-3.5-flash"}}},` +
		`{"requestId":"r2","timestamp":` + jsonInt(baseMS+90000) + `,"modelId":"copilot/gemini-3.5-flash","completionTokens":300,"result":{"details":"Gemini 3.5 Flash • 4.0 credits","metadata":{"promptTokens":15000,"outputTokens":50,"resolvedModel":"gemini-3.5-flash"}}}` +
		`]}}` + "\n"
	writeVSCodeTestFile(t, sessPath, compacted)
	mod3 := time.Unix(now+20, 0)
	_ = os.Chtimes(sessPath, mod3, mod3)

	tr.mu.Lock()
	tr.scanVSCodeCopilotLocked(now - 365*86400)
	tr.saveLocked()
	tr.mu.Unlock()

	byModel2 := tr.Query(7*86400, "model", vscodeCopilotKind, false, now+20)
	modelMap2 := map[string]UsageRow{}
	for _, r := range byModel2.Rows {
		modelMap2[r.Key] = r
	}
	// r0 unchanged, r1-real + r2 combined cleanly!
	assertEq(t, modelMap2["gpt-4.1-2025-04-14"].Turns, int64(1))
	assertEq(t, modelMap2["gemini-3.5-flash"].Turns, int64(2))
	assertEq(t, modelMap2["gemini-3.5-flash"].Input, int64(24765+15000))
	assertEq(t, modelMap2["gemini-3.5-flash"].Output, int64(245+300))
	if modelMap2["gemini-3.5-flash"].Cost == nil || math.Abs(*modelMap2["gemini-3.5-flash"].Cost-0.116) > 1e-6 {
		t.Fatalf("compacted gemini-3.5-flash cost = %v, want 0.116", modelMap2["gemini-3.5-flash"].Cost)
	}
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestVSCodeCopilotJSONToJSONLMigrationTransfer(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	tsMS := (now - 120) * 1000
	userDir := vscodeTestUserDir(root)

	wsDir := filepath.Join(userDir, "workspaceStorage", "ws-mig")
	writeVSCodeTestFile(t, filepath.Join(wsDir, "workspace.json"), `{"folder": "file:///Users/dev/src/mig-repo"}`)

	jsonPath := filepath.Join(wsDir, "chatSessions", "sess-mig-1.json")
	jsonlPath := filepath.Join(wsDir, "chatSessions", "sess-mig-1.jsonl")

	// Scan 1: legacy .json session with req-1 and req-2.
	jsonDoc := `{
		"version": 3,
		"sessionId": "sess-mig-1",
		"customTitle": "Migrate session",
		"creationDate": ` + jsonInt(tsMS-60000) + `,
		"requests": [
			{"requestId": "req-1", "timestamp": ` + jsonInt(tsMS-30000) + `, "modelId": "copilot/claude-sonnet-4", "result": {"details": "Claude Sonnet 4 • 3 credits", "metadata": {"promptTokens": 500, "outputTokens": 200}}},
			{"requestId": "req-2", "timestamp": ` + jsonInt(tsMS-15000) + `, "modelId": "copilot/claude-sonnet-4", "result": {"details": "Claude Sonnet 4 • 2 credits", "metadata": {"promptTokens": 300, "outputTokens": 100}}}
		]
	}`
	writeVSCodeTestFile(t, jsonPath, jsonDoc)

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "config")})
	tr.mu.Lock()
	tr.scanVSCodeCopilotLocked(now - 365*86400)
	tr.saveLocked()
	tr.mu.Unlock()

	rep1 := tr.Query(7*86400, "agent", vscodeCopilotKind, false, now)
	assertEq(t, rep1.Totals.Input, int64(800))
	assertEq(t, rep1.Totals.Output, int64(300))
	assertEq(t, rep1.Totals.Turns, int64(2))

	// Scan 2: VS Code migrates sess-mig-1.json -> sess-mig-1.jsonl containing req-1, req-2,
	// plus a new req-3 (legacy .json remains alongside).
	jsonlDoc := `{"kind":0,"v":{"version":3,"sessionId":"sess-mig-1","customTitle":"Migrate session","creationDate":` + jsonInt(tsMS-60000) + `,"requests":[` +
		`{"requestId":"req-1","timestamp":` + jsonInt(tsMS-30000) + `,"modelId":"copilot/claude-sonnet-4","result":{"details":"Claude Sonnet 4 • 3 credits","metadata":{"promptTokens":500,"outputTokens":200}}},` +
		`{"requestId":"req-2","timestamp":` + jsonInt(tsMS-15000) + `,"modelId":"copilot/claude-sonnet-4","result":{"details":"Claude Sonnet 4 • 2 credits","metadata":{"promptTokens":300,"outputTokens":100}}},` +
		`{"requestId":"req-3","timestamp":` + jsonInt(tsMS) + `,"modelId":"copilot/claude-sonnet-4","result":{"details":"Claude Sonnet 4 • 1 credit","metadata":{"promptTokens":400,"outputTokens":50}}}` +
		`]}}` + "\n"
	writeVSCodeTestFile(t, jsonlPath, jsonlDoc)

	tr2 := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "config")})
	tr2.mu.Lock()
	tr2.scanVSCodeCopilotLocked(now - 365*86400)
	tr2.saveLocked()
	_, hasOld := tr2.state.Files[jsonPath]
	newTF := tr2.state.Files[jsonlPath]
	tr2.mu.Unlock()

	if hasOld {
		t.Fatal("expected migrated .json TrackedFile entry to be retired")
	}
	if newTF == nil || newTF.Ctx.Sum.Turns != 3 {
		t.Fatalf("expected migrated .jsonl TrackedFile to preserve 3 total turns, got %+v", newTF)
	}

	rep2 := tr2.Query(7*86400, "agent", vscodeCopilotKind, true, now)
	// req-1 & req-2 must NOT be double-counted; only req-3 (400/50, $0.01) is added.
	assertEq(t, rep2.Totals.Input, int64(1200))
	assertEq(t, rep2.Totals.Output, int64(350))
	assertEq(t, rep2.Totals.Turns, int64(3))
	if rep2.Totals.Cost == nil || math.Abs(*rep2.Totals.Cost-0.06) > 1e-6 {
		t.Fatalf("migrated cost = %v, want 0.06", rep2.Totals.Cost)
	}
	assertEq(t, len(rep2.Live), 1)
	assertEq(t, rep2.Live[0].Usage.Turns, int64(3))
}

func TestVSCodeCopilotRetainsOver1024RequestIDs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	baseMS := (now - 1800) * 1000
	userDir := vscodeTestUserDir(root)

	sessPath := filepath.Join(userDir, "globalStorage", "emptyWindowChatSessions", "sess-many.jsonl")
	buildReq := func(i int) string {
		return `{"requestId":"req-` + itoa64(int64(i)) + `","timestamp":` + jsonInt(baseMS+int64(i)*1000) + `,"modelId":"copilot/gpt-4.1","result":{"details":"GPT-4.1 • 1 credit","metadata":{"promptTokens":10,"outputTokens":5}}}`
	}

	const initialCount = 1100
	var b strings.Builder
	b.WriteString(`{"kind":0,"v":{"version":3,"sessionId":"sess-many","creationDate":` + jsonInt(baseMS) + `,"requests":[`)
	for i := 0; i < initialCount; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(buildReq(i))
	}
	b.WriteString("]}}\n")
	writeVSCodeTestFile(t, sessPath, b.String())

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "config")})
	tr.mu.Lock()
	tr.scanVSCodeCopilotLocked(now - 365*86400)
	tr.saveLocked()
	tr.mu.Unlock()

	rep1 := tr.Query(7*86400, "agent", vscodeCopilotKind, false, now)
	assertEq(t, rep1.Totals.Turns, int64(initialCount))
	assertEq(t, rep1.Totals.Input, int64(initialCount*10))

	// Append 1 more request via kind=2 patch -> full replay must NOT double-count earlier evicted IDs!
	f, err := os.OpenFile(sessPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"kind":2,"k":["requests"],"v":[` + buildReq(initialCount) + `]}` + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	mod2 := time.Unix(now+10, 0)
	_ = os.Chtimes(sessPath, mod2, mod2)

	tr2 := newUsageTracker(UsageOptions{StatePath: statePath, HomeDir: root, ConfigDir: filepath.Join(root, "config")})
	tr2.mu.Lock()
	tr2.scanVSCodeCopilotLocked(now - 365*86400)
	tr2.saveLocked()
	tr2.mu.Unlock()

	rep2 := tr2.Query(7*86400, "agent", vscodeCopilotKind, false, now+10)
	assertEq(t, rep2.Totals.Turns, int64(initialCount+1))
	assertEq(t, rep2.Totals.Input, int64((initialCount+1)*10))
	assertEq(t, rep2.Totals.Output, int64((initialCount+1)*5))
}
