package meter

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBedsideDatasetReadMergeAndCompare(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bdir := filepath.Join(dir, "bedside", "agents")
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		t.Fatal(err)
	}
	// days: historical bucket (ts 1796000400) + approx bucket (ts 1795000500)
	days := strings.Join([]string{
		"bedside-agents 3",
		`B	1796000400	claude	"claude-opus-5-5"	"/Users/mac/src/agent-coord"	1000	500	2000	300	0	0.05	3	1	2	0`,
		`B	1795000500	opencode	"gpt-6.1-sol"	"/Users/mac/src/demo"	5000	1000	0	0	0	0.02	5	1	4	1`,
	}, "\n") + "\n"
	// state: generation 5 with bucket ts 1797198300
	state := strings.Join([]string{
		"bedside-agents 3",
		"G\t5\t2026-12-13",
		`B	1797198300	agy	"gemini-4-neon"	"/Users/mac/src/agent-coord"	400	100	500	0	0	0.01	2	1	1	0`,
	}, "\n") + "\n"
	// journal: matching generation 5 updates ts 1797198300 (must overwrite state's row, not double-count!)
	journal := strings.Join([]string{
		"bedside-agents 3",
		"G\t5",
		`B	1797198300	agy	"gemini-4-neon"	"/Users/mac/src/agent-coord"	800	200	1000	0	0	0.02	4	1	2	0`,
	}, "\n") + "\n"

	for name, body := range map[string]string{"days": days, "state": state, "journal": journal} {
		if err := os.WriteFile(filepath.Join(bdir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ds, err := readBedsideDataset(bdir)
	if err != nil {
		t.Fatalf("readBedsideDataset: %v", err)
	}
	assertEq(t, ds.Generation, int64(5))
	assertEq(t, ds.BucketCount, 3)
	assertEq(t, ds.ApproxBuckets, 1)

	agyKey := bucketKey(1797198300, "agy", "gemini-4-neon", "agent-coord")
	if ds.Buckets[agyKey] == nil || ds.Buckets[agyKey].Usage.Input != 800 || ds.Buckets[agyKey].Usage.Turns != 4 {
		t.Fatalf("journal did not overwrite state bucket: %+v", ds.Buckets[agyKey])
	}

	// Merging into own buckets: keeps larger overlapping bucket and adds historical buckets without double-counting.
	own := map[string]*UsageBucket{
		agyKey: {
			TS: 1797198300, Kind: "agy", Model: "gemini-4-neon", Repo: "agent-coord",
			Usage: TokenUsage{Input: 1000, Output: 300, CacheRead: 1000, Turns: 5},
		},
	}
	merged := mergeBedsideBuckets(own, ds)
	assertEq(t, merged, 2) // added claude + opencode; kept own's larger agy bucket
	assertEq(t, own[agyKey].Usage.Input, int64(1000))
	assertEq(t, len(own), 3)

	// Side-by-side comparison.
	ownRep := UsageReport{Rows: []UsageRow{{Key: "agy", Total: 2300}}}
	bedRep := queryBedsideBuckets(ds, 30*86400, "agent", "", 1797200000)
	cmp := compareBedsideReports(ownRep, bedRep)
	foundAgy := false
	for _, r := range cmp {
		if r.Agent == "agy" {
			foundAgy = true
			if r.DeltaPct == nil || math.Abs(*r.DeltaPct-15.0) > 0.2 {
				t.Fatalf("agy delta: %+v", r)
			}
		}
	}
	if !foundAgy {
		t.Fatalf("missing agy in compare: %+v", cmp)
	}
}

func TestLinkedSessionsSubagentsCoordJobsAndPRCoord(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	now := int64(1797200000)
	tsISO := "2026-12-13T21:00:00Z"

	mustWrite := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Root Claude session on branch pr-64 + child subagent in subagents/ directory.
	mustWrite(".claude/projects/agent-coord/sess-main.jsonl",
		`{"type":"assistant","sessionId":"sess-main","cwd":"/src/agent-coord","gitBranch":"pr-64","timestamp":"`+tsISO+`","requestId":"r1","message":{"id":"m1","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":500,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`+"\n")
	mustWrite(".claude/projects/agent-coord/sess-main/subagents/agent-sub1.jsonl",
		`{"type":"assistant","sessionId":"sess-main","isSidechain":true,"cwd":"/src/agent-coord","gitBranch":"pr-64","timestamp":"`+tsISO+`","requestId":"r2","message":{"id":"m2","model":"claude-haiku-5-5","stop_reason":"end_turn","usage":{"input_tokens":2000,"output_tokens":400,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`+"\n")

	// 2. Root Agy conversation spawning a child Agy subagent via invoke_subagent.
	mustWrite(".gemini/antigravity-cli/brain/agy-root/.system_generated/logs/transcript_full.jsonl",
		`{"source":"MODEL","step_index":1,"model":"gemini-4-neon","created_at":"`+tsISO+`","input_tokens":500,"output_tokens":100}`+"\n"+
			`{"source":"TOOL","tool":"invoke_subagent","conversationId":"agy-child"}`+"\n")
	mustWrite(".gemini/antigravity-cli/brain/agy-child/.system_generated/logs/transcript_full.jsonl",
		`{"source":"MODEL","step_index":1,"model":"gemini-4-neon","created_at":"`+tsISO+`","input_tokens":300,"output_tokens":50}`+"\n")

	// 3. agent-coord job overlapping the Claude session in agent-coord.
	jobsDir := filepath.Join(root, "jobs")
	jobRec, _ := json.Marshal(map[string]any{
		"id": "L99", "as": "agent-coord", "lb": "go test", "repo": "agent-coord",
		"c": 4.0, "m": float64(4 * GiB), "r": 120.0, "t": float64(1797195660), "why": "oom", "code": 137,
	})
	mustWrite("jobs/2026-12.jsonl", string(jobRec)+"\n")

	// 4. pr-coord state.json with PR #64, an agent, and a cert.
	prCoordDir := filepath.Join(root, "pr-coord")
	mustWrite("pr-coord/agent-coord/state.json", `{
  "prs": [{"number": 64, "title": "Enforced disk pool", "stage": "ci", "machine": "mac"}],
  "agents": [{"name": "agent-coord", "status": "working", "pr": "#64", "task": "implement disk-pool"}],
  "certs": [{"pr": 64, "target": "linux", "status": "pass"}],
  "runs": [{"id": "R1", "label": "pr-64 tests", "status": "pass"}]
}`)

	tr := newUsageTracker(UsageOptions{
		StatePath:   filepath.Join(root, "state", "usage.json"),
		HomeDir:     root,
		OpenCodeDir: filepath.Join(root, "no-opencode"),
	})
	tr.Scan(now)

	linked := tr.BuildLinkedReport(7*86400, "", jobsDir, []string{prCoordDir}, now)

	// Verify Claude root session rolled up subagent + coord job + PR #64.
	var claudeSess, agySess *LinkedSession
	for i := range linked.Sessions {
		s := &linked.Sessions[i]
		if s.Kind == "claude" && s.Session == "sess-main" {
			claudeSess = s
		}
		if s.Kind == "agy" && s.Session == "agy-root" {
			agySess = s
		}
	}
	if claudeSess == nil {
		t.Fatalf("missing root claude session: %+v", linked.Sessions)
	}
	assertEq(t, claudeSess.SubagentCount, 1)
	assertEq(t, claudeSess.OwnUsage.Total(), int64(1500))
	assertEq(t, claudeSess.SubagentUsage.Total(), int64(2400))
	assertEq(t, claudeSess.TotalUsage.Total(), int64(3900))
	assertEq(t, claudeSess.CoordJobCount, 1)
	assertEq(t, claudeSess.CoordOOMs, 1)
	assertEq(t, claudeSess.CoordCoreSec, 480.0)
	if !contains(claudeSess.LinkedPRs, "agent-coord#64") {
		t.Fatalf("claude session not linked to agent-coord#64: %+v", claudeSess.LinkedPRs)
	}

	// Verify Agy parent -> child linking.
	if agySess == nil || agySess.SubagentCount != 1 || agySess.TotalUsage.Total() != 950 {
		t.Fatalf("agy session tree mismatch: %+v", agySess)
	}

	// Verify PR #64 attribution aggregates tokens, subagents, coord jobs, certs, and runs.
	if len(linked.PRs) != 1 {
		t.Fatalf("expected 1 linked PR, got %+v", linked.PRs)
	}
	pr := linked.PRs[0]
	assertEq(t, pr.Key, "agent-coord#64")
	assertEq(t, pr.Title, "Enforced disk pool")
	assertEq(t, pr.Stage, "ci")
	assertEq(t, pr.SessionCount, 1)
	assertEq(t, pr.SubagentCount, 1)
	assertEq(t, pr.Usage.Total(), int64(3900))
	assertEq(t, pr.CoordJobCount, 1)
	assertEq(t, pr.PRCoordCerts, 1)
	assertEq(t, pr.PRCoordRuns, 1)
}

func TestReadBedsideDatasetClearsApproxWhenJournalFinalizes(t *testing.T) {
	bdir := t.TempDir()
	state := strings.Join([]string{
		"bedside-agents 3",
		"G\t1",
		`B	1797198300	claude	"claude-opus-5-5"	"/Users/mac/src/demo"	100	50	0	0	0	0.01	1	1	1	1`,
	}, "\n") + "\n"
	journal := strings.Join([]string{
		"bedside-agents 3",
		"G\t1",
		`B	1797198300	claude	"claude-opus-5-5"	"/Users/mac/src/demo"	100	50	0	0	0	0.01	1	1	1	0`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(bdir, "state"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bdir, "journal"), []byte(journal), 0o600); err != nil {
		t.Fatal(err)
	}
	ds, err := readBedsideDataset(bdir)
	if err != nil {
		t.Fatalf("readBedsideDataset: %v", err)
	}
	if ds.ApproxBuckets != 0 {
		t.Fatalf("ApproxBuckets = %d, want 0 after journal finalized approx state row", ds.ApproxBuckets)
	}
}
