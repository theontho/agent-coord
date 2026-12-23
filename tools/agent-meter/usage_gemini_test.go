package meter

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func makeFakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	pay := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + pay + ".fakesig"
}

func TestGeminiUsageJSONLIncrementalAndDedup(t *testing.T) {
	t.Setenv("GEMINI_CLI_HOME", "")
	root := t.TempDir()
	now := int64(1797200000)
	tsISO := "2026-12-13T21:00:00Z"
	tsISO2 := "2026-12-13T21:05:00Z"

	projDir := filepath.Join(root, ".gemini", "tmp", "steroid-pathway-wgs")
	chatsDir := filepath.Join(projDir, "chats")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".project_root"), []byte("/home/mac/Work/steroid-pathway-wgs\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sessionPath := filepath.Join(chatsDir, "session-2026-12-13T21-00-abcd1234.jsonl")
	// Simulate Gemini CLI's pushMessage pattern:
	// 1. Metadata header
	// 2. User message
	// 3. Gemini message initially without tokens
	// 4. Same message ID re-emitted with tokens (input=10000 includes cached=7000, tool=100, output=500, thoughts=200, total=10800)
	// 5. Same message ID re-emitted again after tool call completion (must NOT double count!)
	// 6. $set summary update
	lines := strings.Join([]string{
		`{"sessionId":"abcd1234-0000-0000-0000-000000000001","projectHash":"` + sha256Hex("/home/mac/Work/steroid-pathway-wgs") + `","startTime":"` + tsISO + `","lastUpdated":"` + tsISO + `","kind":"main"}`,
		`{"id":"u1","timestamp":"` + tsISO + `","type":"user","content":[{"text":"explain pathway"}]}`,
		`{"id":"g1","timestamp":"` + tsISO + `","type":"gemini","model":"gemini-2.5-pro","content":"working","toolCalls":[{"id":"tc1","status":"executing","args":{"huge":"` + strings.Repeat("x", 2048) + `"}}]}`,
		`{"id":"g1","timestamp":"` + tsISO + `","type":"gemini","model":"gemini-2.5-pro","content":"done","tokens":{"input":10000,"output":500,"cached":7000,"thoughts":200,"tool":100,"total":10800},"toolCalls":[{"id":"tc1","status":"executing"}]}`,
		`{"id":"g1","timestamp":"` + tsISO + `","type":"gemini","model":"gemini-2.5-pro","content":"done","tokens":{"input":10000,"output":500,"cached":7000,"thoughts":200,"tool":100,"total":10800},"toolCalls":[{"id":"tc1","status":"success"}]}`,
		`{"$set":{"lastUpdated":"` + tsISO + `","summary":"Pathway analysis"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(sessionPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	statePath := filepath.Join(root, "state", "usage.json")
	tr := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.mu.Lock()
	tr.scanGeminiCLILocked(now - 30*86400)
	tr.saveLocked()
	tr.mu.Unlock()

	rep := tr.Query(7*86400, "agent", "", false, now)
	assertEq(t, len(rep.Rows), 1)
	row := rep.Rows[0]
	assertEq(t, row.Key, "gemini")
	// Fresh input = (10000 - 7000) + 100 = 3100; Output = 500 + 200 = 700; CacheRead = 7000; Reasoning = 200; Total = 10800.
	assertEq(t, row.Input, int64(3100))
	assertEq(t, row.Output, int64(700))
	assertEq(t, row.CacheRead, int64(7000))
	assertEq(t, row.Reasoning, int64(200))
	assertEq(t, row.Total, int64(10800))
	assertEq(t, row.Turns, int64(1))
	// Cost for gemini-2-5-pro: [1.25, 10.0, 0.125]
	// (3100*1.25 + 700*10.0 + 7000*0.125) / 1e6 = (3875 + 7000 + 875)/1e6 = 0.01175
	if row.Cost == nil || math.Abs(*row.Cost-0.01175) > 1e-8 {
		t.Fatalf("gemini cost = %v, want 0.01175", row.Cost)
	}

	// Verify repo label and title were extracted.
	byRepo := tr.Query(7*86400, "repo", "gemini", false, now)
	assertEq(t, len(byRepo.Rows), 1)
	assertEq(t, byRepo.Rows[0].Key, "steroid-pathway-wgs")
	tf := tr.state.Files[sessionPath]
	if tf == nil {
		t.Fatal("expected TrackedFile for gemini session")
	}
	assertEq(t, tf.Ctx.Title, "Pathway analysis")
	assertEq(t, tf.Ctx.TurnOpen, false)

	// Reload from persisted usage.json and rescan unchanged: totals must be idempotent.
	tr2 := newUsageTracker(UsageOptions{
		StatePath: statePath,
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr2.mu.Lock()
	tr2.scanGeminiCLILocked(now - 30*86400)
	tr2.saveLocked()
	tr2.mu.Unlock()
	rep2 := tr2.Query(7*86400, "agent", "gemini", false, now+60)
	assertEq(t, rep2.Rows[0].Total, int64(10800))
	assertEq(t, rep2.Rows[0].Turns, int64(1))

	// Append a second turn (using gemini-3-flash-preview) and rescan: only delta is added.
	f, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"id":"g2","timestamp":"` + tsISO2 + `","type":"gemini","model":"gemini-3-flash-preview","tokens":{"input":2000,"output":300,"cached":500,"thoughts":0,"tool":0,"total":2300}}` + "\n")
	_ = f.Close()

	tr2.mu.Lock()
	tr2.scanGeminiCLILocked(now - 30*86400)
	tr2.saveLocked()
	tr2.mu.Unlock()
	rep3 := tr2.Query(7*86400, "agent", "gemini", false, now+120)
	assertEq(t, rep3.Rows[0].Input, int64(3100+1500))
	assertEq(t, rep3.Rows[0].Output, int64(700+300))
	assertEq(t, rep3.Rows[0].CacheRead, int64(7000+500))
	assertEq(t, rep3.Rows[0].Total, int64(10800+2300))
	assertEq(t, rep3.Rows[0].Turns, int64(2))
}

func TestGeminiUsageLegacyJSONAndMigration(t *testing.T) {
	t.Setenv("GEMINI_CLI_HOME", "")
	root := t.TempDir()
	now := int64(1797200000)
	ts1 := "2026-12-13T20:00:00Z"
	ts2 := "2026-12-13T20:10:00Z"
	ts3 := "2026-12-13T20:20:00Z"

	repoPath := "/Users/mac/src/clearly2"
	projHash := sha256Hex(repoPath)
	gDir := filepath.Join(root, ".gemini")
	if err := os.MkdirAll(filepath.Join(gDir, "tmp", projHash, "chats"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gDir, "projects.json"), []byte(`{"projects":{"`+repoPath+`":"clearly2"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	jsonPath := filepath.Join(gDir, "tmp", projHash, "chats", "session-2026-12-13T20-00-11223344.json")
	// Initial legacy .json with 1 completed gemini turn and 1 in-flight gemini turn (tokens=null).
	doc1 := `{
		"sessionId": "11223344-aaaa-bbbb-cccc-000000000001",
		"projectHash": "` + projHash + `",
		"startTime": "` + ts1 + `",
		"lastUpdated": "` + ts1 + `",
		"messages": [
			{"id":"u1","timestamp":"` + ts1 + `","type":"user","content":"hi"},
			{"id":"m1","timestamp":"` + ts1 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":1000,"output":200,"cached":400,"thoughts":50,"tool":0,"total":1250}},
			{"id":"m2","timestamp":"` + ts2 + `","type":"gemini","model":"gemini-2.5-flash","tokens":null}
		]
	}`
	if err := os.WriteFile(jsonPath, []byte(doc1), 0o644); err != nil {
		t.Fatal(err)
	}

	tr := newUsageTracker(UsageOptions{
		StatePath: filepath.Join(root, "usage.json"),
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.mu.Lock()
	tr.scanGeminiCLILocked(now - 30*86400)
	tr.mu.Unlock()

	rep1 := tr.Query(7*86400, "repo", "gemini", false, now)
	assertEq(t, len(rep1.Rows), 1)
	assertEq(t, rep1.Rows[0].Key, "clearly2")
	assertEq(t, rep1.Rows[0].Input, int64(600))
	assertEq(t, rep1.Rows[0].Output, int64(250))
	assertEq(t, rep1.Rows[0].CacheRead, int64(400))
	assertEq(t, rep1.Rows[0].Turns, int64(1))
	assertEq(t, tr.state.Files[jsonPath].Ctx.TurnOpen, true)
	assertEq(t, tr.state.Files[jsonPath].Ctx.Seq, int64(2)) // held at m2 until m2 gets tokens

	// Rewrite legacy .json with m2 now populated with tokens.
	doc2 := `{
		"sessionId": "11223344-aaaa-bbbb-cccc-000000000001",
		"projectHash": "` + projHash + `",
		"startTime": "` + ts1 + `",
		"lastUpdated": "` + ts2 + `",
		"messages": [
			{"id":"u1","timestamp":"` + ts1 + `","type":"user","content":"hi"},
			{"id":"m1","timestamp":"` + ts1 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":1000,"output":200,"cached":400,"thoughts":50,"tool":0,"total":1250}},
			{"id":"m2","timestamp":"` + ts2 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":500,"output":100,"cached":0,"thoughts":0,"tool":0,"total":600}}
		]
	}`
	if err := os.WriteFile(jsonPath, []byte(doc2), 0o644); err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	tr.scanGeminiCLILocked(now - 30*86400)
	tr.mu.Unlock()

	rep2 := tr.Query(7*86400, "agent", "gemini", false, now)
	assertEq(t, rep2.Rows[0].Total, int64(1250+600))
	assertEq(t, rep2.Rows[0].Turns, int64(2))
	assertEq(t, tr.state.Files[jsonPath].Ctx.TurnOpen, false)
	assertEq(t, tr.state.Files[jsonPath].Ctx.Seq, int64(3))

	// Simulate Gemini CLI migrating the resumed .json session to sibling .jsonl
	// (copying m1, m2 and appending new turn m3), even after Seen is cleared!
	tr.mu.Lock()
	tr.state.Seen.Keys = map[string]int64{} // simulate >7d prune
	tr.mu.Unlock()

	jsonlPath := jsonPath + "l"
	migrated := strings.Join([]string{
		`{"sessionId":"11223344-aaaa-bbbb-cccc-000000000001","projectHash":"` + projHash + `","startTime":"` + ts1 + `","lastUpdated":"` + ts3 + `","kind":"main"}`,
		`{"id":"m1","timestamp":"` + ts1 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":1000,"output":200,"cached":400,"thoughts":50,"tool":0,"total":1250}}`,
		`{"id":"m2","timestamp":"` + ts2 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":500,"output":100,"cached":0,"thoughts":0,"tool":0,"total":600}}`,
		`{"id":"m3","timestamp":"` + ts3 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":300,"output":100,"cached":0,"thoughts":0,"tool":0,"total":400}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(jsonlPath, []byte(migrated), 0o644); err != nil {
		t.Fatal(err)
	}

	tr.mu.Lock()
	tr.scanGeminiCLILocked(now - 30*86400)
	tr.mu.Unlock()

	rep3 := tr.Query(7*86400, "agent", "gemini", false, now)
	// Must only add m3 (400), never double-counting m1/m2!
	assertEq(t, rep3.Rows[0].Total, int64(1250+600+400))
	assertEq(t, rep3.Rows[0].Turns, int64(3))
}

func TestGeminiLegacyMigrationPreservesPendingMessage(t *testing.T) {
	t.Setenv("GEMINI_CLI_HOME", "")
	root := t.TempDir()
	now := int64(1797200000)
	ts1 := "2026-12-13T20:00:00Z"
	ts2 := "2026-12-13T20:05:00Z"
	ts3 := "2026-12-13T20:10:00Z"

	gDir := filepath.Join(root, ".gemini")
	chatsDir := filepath.Join(gDir, "tmp", "demo-proj", "chats")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	jsonPath := filepath.Join(chatsDir, "session-2026-12-13T20-00-pending.json")
	// Scan 1: m1 completed (1000 tokens), m2 pending (tokens: null).
	doc1 := `{
		"sessionId": "pending-mig-sess",
		"startTime": "` + ts1 + `",
		"lastUpdated": "` + ts2 + `",
		"messages": [
			{"id":"m1","timestamp":"` + ts1 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":800,"output":200,"total":1000}},
			{"id":"m2","timestamp":"` + ts2 + `","type":"gemini","model":"gemini-2.5-flash","tokens":null}
		]
	}`
	if err := os.WriteFile(jsonPath, []byte(doc1), 0o644); err != nil {
		t.Fatal(err)
	}

	tr := newUsageTracker(UsageOptions{
		StatePath: filepath.Join(root, "usage.json"),
		HomeDir:   root,
		ConfigDir: filepath.Join(root, "config"),
	})
	tr.mu.Lock()
	tr.scanGeminiCLILocked(now - 30*86400)
	tr.mu.Unlock()

	rep1 := tr.Query(7*86400, "agent", "gemini", false, now)
	assertEq(t, rep1.Totals.Total, int64(1000))
	assertEq(t, rep1.Totals.Turns, int64(1))
	assertEq(t, tr.state.Files[jsonPath].Ctx.Seq, int64(1))

	// Migration happens while m2 is STILL null-token in .json (and even if an unconsumed
	// completed m2b was written to .json before migration without being scanned).
	// Also clear Seen to prove migration guard handles sessions past 7-day Seen retention.
	tr.mu.Lock()
	tr.state.Seen.Keys = map[string]int64{}
	tr.mu.Unlock()

	jsonlPath := jsonPath + "l"
	migrated := strings.Join([]string{
		`{"sessionId":"pending-mig-sess","startTime":"` + ts1 + `","lastUpdated":"` + ts3 + `","kind":"main"}`,
		`{"id":"m1","timestamp":"` + ts1 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":800,"output":200,"total":1000}}`,
		`{"id":"m2","timestamp":"` + ts2 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":500,"output":100,"total":600}}`,
		`{"id":"m3","timestamp":"` + ts3 + `","type":"gemini","model":"gemini-2.5-flash","tokens":{"input":300,"output":100,"total":400}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(jsonlPath, []byte(migrated), 0o644); err != nil {
		t.Fatal(err)
	}

	tr.mu.Lock()
	tr.scanGeminiCLILocked(now - 30*86400)
	tr.mu.Unlock()

	rep2 := tr.Query(7*86400, "agent", "gemini", false, now)
	// m1 skipped (already counted), completed m2 (600) AND m3 (400) MUST both be counted!
	assertEq(t, rep2.Totals.Total, int64(1000+600+400))
	assertEq(t, rep2.Totals.Turns, int64(3))
	if _, stillLegacy := tr.state.Files[jsonPath]; stillLegacy {
		t.Fatal("expected legacy .json TrackedFile entry to be retired after migration")
	}
}

func TestGeminiUsageSubagentLinkingAndEnvOverride(t *testing.T) {
	customHome := t.TempDir()
	t.Setenv("GEMINI_CLI_HOME", customHome)
	now := int64(1797200000)
	tsISO := "2026-12-13T21:10:00Z"

	gDir := filepath.Join(customHome, ".gemini")
	parentID := "parent-session-001"
	subID := "subagent-001"

	chatsDir := filepath.Join(gDir, "tmp", "my-slug", "chats")
	subDir := filepath.Join(chatsDir, parentID)
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(gDir, "history", "my-slug"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Resolve via history/<slug>/.project_root fallback.
	if err := os.WriteFile(filepath.Join(gDir, "history", "my-slug", ".project_root"), []byte("/src/my-repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	parentLines := strings.Join([]string{
		`{"sessionId":"` + parentID + `","projectHash":"` + sha256Hex("/src/my-repo") + `","startTime":"` + tsISO + `","lastUpdated":"` + tsISO + `","kind":"main"}`,
		`{"id":"pm1","timestamp":"` + tsISO + `","type":"gemini","model":"gemini-3-pro-preview","tokens":{"input":1000,"output":400,"cached":0,"thoughts":0,"tool":0,"total":1400}}`,
	}, "\n") + "\n"
	subLines := strings.Join([]string{
		`{"sessionId":"` + subID + `","projectHash":"` + sha256Hex("/src/my-repo") + `","startTime":"` + tsISO + `","lastUpdated":"` + tsISO + `","kind":"subagent","directories":["/src/my-repo"]}`,
		`{"id":"sm1","timestamp":"` + tsISO + `","type":"gemini","model":"gemini-3-flash-preview","tokens":{"input":500,"output":100,"cached":0,"thoughts":0,"tool":0,"total":600}}`,
	}, "\n") + "\n"

	if err := os.WriteFile(filepath.Join(chatsDir, "session-2026-12-13T21-10-parent-s.jsonl"), []byte(parentLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, subID+".jsonl"), []byte(subLines), 0o644); err != nil {
		t.Fatal(err)
	}

	tr := newUsageTracker(UsageOptions{
		StatePath: filepath.Join(customHome, "usage.json"),
		HomeDir:   t.TempDir(), // GEMINI_CLI_HOME overrides HomeDir
		ConfigDir: filepath.Join(customHome, "config"),
	})
	tr.mu.Lock()
	tr.scanGeminiCLILocked(now - 30*86400)
	tr.mu.Unlock()

	linked := tr.BuildLinkedReport(7*86400, "gemini", filepath.Join(customHome, "jobs"), nil, now)
	assertEq(t, len(linked.Sessions), 1)
	rootSess := linked.Sessions[0]
	assertEq(t, rootSess.Kind, "gemini")
	assertEq(t, rootSess.Session, parentID)
	assertEq(t, rootSess.Repo, "my-repo")
	assertEq(t, rootSess.SubagentCount, 1)
	assertEq(t, rootSess.OwnUsage.Total(), int64(1400))
	assertEq(t, rootSess.SubagentUsage.Total(), int64(600))
	assertEq(t, rootSess.TotalUsage.Total(), int64(2000))
}

func TestGeminiQuotaFetchRefreshAndGrouping(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("GEMINI_CLI_HOME", "")

	gDir := filepath.Join(dir, ".gemini")
	if err := os.MkdirAll(gDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gDir, "settings.json"), []byte(`{"security":{"auth":{"selectedType":"oauth-personal"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	now := int64(1797200000)
	idTok := makeFakeJWT(t, map[string]any{"email": "dev@acme.edu", "hd": "acme.edu"})
	credsJSON := `{
		"access_token": "expired-access-secret-value",
		"refresh_token": "refresh-secret-value",
		"id_token": "` + idTok + `",
		"expiry_date": ` + "1797100000000" + `
	}`
	if err := os.WriteFile(filepath.Join(gDir, "oauth_creds.json"), []byte(credsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	setConst(t, &quotaGeminiClientCreds, func() (geminiOAuthClientCreds, bool) {
		return geminiOAuthClientCreds{ClientID: "cid-test", ClientSecret: "csec-secret-value"}, true
	})

	var mu sync.Mutex
	var calls []string
	setConst(t, &quotaGeminiHTTPDo, func(req *http.Request) (int, []byte, error) {
		mu.Lock()
		calls = append(calls, req.Method+" "+req.URL.String())
		mu.Unlock()
		switch req.URL.String() {
		case geminiTokenRefreshEndpoint:
			rawBody, _ := io.ReadAll(req.Body)
			if !strings.Contains(string(rawBody), "grant_type=refresh_token") {
				t.Errorf("unexpected refresh body")
			}
			return http.StatusOK, []byte(`{"access_token":"fresh-access-secret-value","expires_in":3600}`), nil
		case geminiLoadCodeAssistEndpoint:
			if req.Header.Get("Authorization") != "Bearer fresh-access-secret-value" {
				t.Errorf("expected refreshed bearer token")
			}
			// Omit cloudaicompanionProject to also test cloudresourcemanager fallback.
			return http.StatusOK, []byte(`{"currentTier":{"id":"free-tier"}}`), nil
		case geminiProjectsEndpoint:
			return http.StatusOK, []byte(`{"projects":[{"projectId":"other-proj"},{"projectId":"gen-lang-client-12345","labels":{"generative-language":""}}]}`), nil
		case geminiRetrieveQuotaEndpoint:
			rawBody, _ := io.ReadAll(req.Body)
			if !strings.Contains(string(rawBody), `"gen-lang-client-12345"`) {
				t.Errorf("expected discovered project ID in quota body, got %s", string(rawBody))
			}
			return http.StatusOK, []byte(`{
				"buckets": [
					{"modelId":"gemini-2.5-pro","remainingFraction":0.82,"resetTime":"2026-12-14T18:00:00Z","tokenType":"REQUESTS"},
					{"modelId":"gemini-3-pro-preview","remainingFraction":0.65,"resetTime":"2026-12-14T16:00:00Z","tokenType":"REQUESTS"},
					{"modelId":"gemini-2.5-flash","remainingFraction":0.95,"resetTime":"2026-12-14T20:00:00Z","tokenType":"REQUESTS"},
					{"modelId":"gemini-2.5-flash-lite","remainingFraction":1.0,"resetTime":"2026-12-14T20:00:00Z","tokenType":"REQUESTS"}
				]
			}`), nil
		default:
			return http.StatusNotFound, nil, nil
		}
	})

	q := fetchGeminiQuota("gemini", nil, now)
	assertEq(t, q.Provider, "gemini")
	assertEq(t, q.Source, "oauth-api")
	assertEq(t, q.Status, "ok")
	assertEq(t, q.Account, "dev@acme.edu")
	assertEq(t, q.Plan, "Workspace")
	assertEq(t, len(q.Windows), 3)

	// Pro tier: lowest of 0.82 and 0.65 is 65.0% (gemini-3-pro-preview).
	assertEq(t, q.Windows[0].Group, "Pro")
	assertEq(t, q.Windows[0].Name, "daily")
	assertEq(t, q.Windows[0].Remaining, 65.0)
	assertEq(t, q.Windows[0].Used, 35.0)
	assertEq(t, q.Windows[0].WindowSec, int64(86400))
	assertEq(t, q.Windows[0].Models, "gemini-2.5-pro, gemini-3-pro-preview")
	assertEq(t, q.Windows[0].Detail, "limiting: gemini-3-pro-preview")

	// Flash & Flash Lite tiers.
	assertEq(t, q.Windows[1].Group, "Flash")
	assertEq(t, q.Windows[1].Remaining, 95.0)
	assertEq(t, q.Windows[2].Group, "Flash Lite")
	assertEq(t, q.Windows[2].Remaining, 100.0)

	// Verify zero secrets leaked into serialized AccountQuota.
	rawOut, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"expired-access-secret-value", "refresh-secret-value", "fresh-access-secret-value", "csec-secret-value", idTok} {
		if strings.Contains(string(rawOut), secret) {
			t.Fatalf("secret %q leaked into AccountQuota JSON", secret)
		}
	}
	assertEq(t, len(calls), 4)
}

func TestGeminiQuotaConsumerDeprecationAndAuthModes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("GEMINI_CLI_HOME", "")
	now := int64(1797200000)

	// 1. Consumer-tier June 2026 deprecation (matching live Google response).
	consumerDir := filepath.Join(dir, "consumer-gemini")
	if err := os.MkdirAll(consumerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consumerDir, "oauth_creds.json"), []byte(`{
		"access_token": "valid-tok",
		"expiry_date": 1797999999000
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consumerDir, "google_accounts.json"), []byte(`{"active":"user@gmail.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	setConst(t, &quotaGeminiHTTPDo, func(req *http.Request) (int, []byte, error) {
		if req.URL.String() == geminiLoadCodeAssistEndpoint {
			return http.StatusOK, []byte(`{
				"allowedTiers": [{"id": "standard-tier", "name": "Gemini Code Assist"}],
				"ineligibleTiers": [{
					"reasonCode": "UNSUPPORTED_CLIENT",
					"reasonMessage": "This client is no longer supported for Gemini Code Assist for individuals. To continue using Gemini, please migrate to the Antigravity suite of products: https://antigravity.google",
					"tierId": "free-tier"
				}],
				"isWorkspaceUser": false
			}`), nil
		}
		t.Errorf("unexpected request after consumer deprecation: %s", req.URL.String())
		return http.StatusForbidden, nil, nil
	})

	q := fetchGeminiQuota("gemini-personal", &QuotaAccountConfig{Provider: "gemini", ConfigDir: consumerDir}, now)
	assertEq(t, q.Status, "unavailable")
	assertEq(t, q.Account, "user@gmail.com")
	if !strings.Contains(q.Error, "Antigravity") || !strings.Contains(q.Error, "agy") {
		t.Fatalf("expected Antigravity migration message, got %q", q.Error)
	}

	// 2. API key auth mode.
	apiKeyDir := filepath.Join(dir, "apikey-gemini")
	if err := os.MkdirAll(apiKeyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiKeyDir, "settings.json"), []byte(`{"security":{"auth":{"selectedType":"gemini-api-key"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	qAPI := fetchGeminiQuota("gemini-api", &QuotaAccountConfig{Provider: "gemini", ConfigDir: apiKeyDir}, now)
	assertEq(t, qAPI.Status, "unavailable")
	if !strings.Contains(qAPI.Error, "API key") {
		t.Fatalf("expected API key error, got %q", qAPI.Error)
	}

	// 3. Missing credentials.
	emptyDir := filepath.Join(dir, "empty-gemini")
	_ = os.MkdirAll(emptyDir, 0o700)
	qMissing := fetchGeminiQuota("gemini-empty", &QuotaAccountConfig{Provider: "gemini", ConfigDir: emptyDir}, now)
	assertEq(t, qMissing.Status, "unavailable")
	if !strings.Contains(qMissing.Error, "not logged in") {
		t.Fatalf("expected not logged in error, got %q", qMissing.Error)
	}

	// 4. OAuth client credential extraction from synthetic package bundle.
	pkgDir := filepath.Join(dir, "pkg", "bundle")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	js := `var OAUTH_CLIENT_ID = "12345-abc.apps.googleusercontent.com"; const OAUTH_CLIENT_SECRET = "GOCSPX-fake1234";`
	if err := os.WriteFile(filepath.Join(pkgDir, "chunk-TEST.js"), []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}
	creds, ok := extractGeminiOAuthClientFromPackageRoot(filepath.Join(dir, "pkg"))
	if !ok || creds.ClientID != "12345-abc.apps.googleusercontent.com" || creds.ClientSecret != "GOCSPX-fake1234" {
		t.Fatalf("extractGeminiOAuthClientFromPackageRoot = %+v, %v", creds, ok)
	}
}
