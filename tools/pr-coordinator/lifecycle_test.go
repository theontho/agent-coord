package prcoord

// Lifecycle CLI tests from test_coordinator.py (ProjectCLI).

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestLifecycleClearsStaleAgentQuestionsWithoutTouchingLiveOnes(t *testing.T) {
	c := NewFixture(t)
	c.Command("status")
	c.WriteFile(c.DataPath("state.json"), `{"prs": [{"number": 1}, {"number": 2}, {"number": 3}]}`)
	closedAt := "2024-01-02T00:00:00Z"
	repository := map[string]any{}
	for _, ns := range []struct {
		n     int
		state string
	}{{1, "MERGED"}, {2, "CLOSED"}, {3, "OPEN"}} {
		var closed, merged any
		if ns.state != "OPEN" {
			closed = closedAt
		}
		if ns.state == "MERGED" {
			merged = closedAt
		}
		repository[fmt.Sprintf("p%d", ns.n)] = map[string]any{
			"state":         ns.state,
			"closedAt":      closed,
			"mergedAt":      merged,
			"createdAt":     "2024-01-01T00:00:00Z",
			"headRefName":   "fixture",
			"headRefOid":    "fixture-head",
			"isDraft":       false,
			"title":         fmt.Sprintf("Fixture PR %d", ns.n),
			"timelineItems": map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false}},
		}
	}
	graphql := mustJSON(t, map[string]any{"data": map[string]any{"repository": repository}})
	c.Handle("gh", Rules(
		Rule{Contains: "graphql", Stdout: graphql + "\n"},
		Rule{Contains: "actions/runs", Stdout: `[{"workflow_runs":[]}]` + "\n"},
		Rule{Contains: "check-runs", Stdout: `[{"check_runs":[]}]` + "\n"},
		Rule{Contains: "statuses", Stdout: "[[]]\n"},
	))
	agent := c.DataPath("agent_questions.json")
	owner := c.DataPath("questions.json")
	rows := decodeJSON[[]state.Question](t, `[
		{"id": "merged", "pr": "#1"},
		{"id": "closed", "pr": "2"},
		{"id": "train-3-1", "pr": "#3"},
		{"id": "train-4-1", "pr": "#4"},
		{"id": "train-3-2", "pr": "#3"},
		{"id": "live", "pr": "#3"},
		{"id": "unknown", "pr": "#99"},
		{"id": "unscoped", "pr": ""},
		{"id": "already-answered", "pr": "#1", "answer": "manual answer"}]`)
	c.WriteJSON(agent, rows)
	c.WriteFile(owner, `[{"id": 1, "pr": "#1"}]`)

	collected := c.Invoke("lifecycle")
	if collected.Code != 0 {
		t.Fatal(collected.Stderr)
	}
	results := readJSONFile[[]state.Question](t, agent)
	if warnings := readJSONFile[lcSnapshot](t, c.DataPath("lifecycle.json")).Warnings; len(warnings) != 0 {
		t.Fatal(warnings)
	}
	if len(results) != len(rows) {
		t.Fatalf("%+v", results)
	}
	for i, reason := range []string{"PR #1 merged", "PR #2 closed", "superseded"} {
		row := results[i]
		if !strings.HasPrefix(row.Answer, "(coordinator) auto-resolved: ") || !strings.Contains(row.Answer, reason) {
			t.Fatalf("%+v", row)
		}
		if row.AnsweredAt == "" {
			t.Fatalf("%+v", row)
		}
	}
	assertJSONEqual(t, results[3:], mustJSON(t, rows[3:]))
	assertJSONEqual(t, readJSONFile[[]state.Question](t, owner), `[{"id": 1, "pr": "#1"}]`)
	c.Command("lifecycle")
	assertJSONEqual(t, readJSONFile[[]state.Question](t, agent), mustJSON(t, results))
}

func TestLifecycleCacheAndHistoryRoundTrip(t *testing.T) {
	c := NewFixture(t)
	c.Command("status")
	project, err := NewProject("gadgets", ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	Patch(t, &P, project)
	at, _ := lcInstant("2026-11-24 10:00")
	now := at + 3600
	pr := `{"createdAt": "2026-11-24T00:00:00Z", "mergedAt": "2026-11-24T09:00:00Z", "state": "MERGED",
		"isDraft": false, "headRefName": "pr-7-fix", "headRefOid": "abc", "title": "Fix", "author": {"login": "dev"},
		"events": [{"__typename": "PullRequestReview", "createdAt": "2026-11-24T01:00:00Z", "submittedAt": "2026-11-24T01:05:00Z",
			"state": "COMMENTED", "url": "https://example/r", "author": {"login": "copilot"}, "commit": {"oid": "abc"}},
			{"__typename": "HeadRefForcePushedEvent", "createdAt": "2026-11-24T02:00:00Z", "beforeCommit": {"oid": "old"},
			"afterCommit": {"oid": "abc"}}]}`
	jobs := `[{"id": 11, "name": "ubuntu / test", "created_at": "2026-11-24T03:00:00Z", "started_at": "2026-11-24T03:01:00Z",
		"completed_at": "2026-11-24T03:09:00Z", "labels": ["ubuntu-latest"], "conclusion": "success",
		"html_url": "https://example/j/11", "run_attempt": 1, "status": "completed"}]`
	cache := map[string]*lcRecord{
		"pr:7":               {At: now - 60, Seen: ptr(now - 60), Value: json.RawMessage(pr)},
		"jobs:1:1:completed": {At: now - 60, Value: json.RawMessage(jobs)},
		"unused":             {At: now - 60, Seen: ptr(now - 120), Value: json.RawMessage(`[]`)},
	}
	c.WriteJSON(c.DataPath("lifecycle-cache.json"), cache)
	lc := newLifecycleCache(now)
	got := cacheGet(lc, "pr:7", 3600, func() (*ghPR, error) { t.Fatal("refetched a fresh record"); return nil, nil }, 0)
	if got == nil || len(got.Events) != 2 || got.Events[0].Commit.OID != "abc" || got.Events[1].AfterCommit.OID != "abc" {
		t.Fatalf("%+v", got)
	}
	if jobs := cacheGet(lc, "jobs:1:1:completed", 3600, func() ([]ghJob, error) { return nil, nil }, 0); len(jobs) != 1 || jobs[0].Labels[0] != "ubuntu-latest" {
		t.Fatalf("%+v", jobs)
	}
	if err := lc.Save(); err != nil {
		t.Fatal(err)
	}
	cache["pr:7"].Seen = ptr(now)
	cache["jobs:1:1:completed"].Seen = ptr(now)
	assertJSONEqual(t, readJSONFile[map[string]*lcRecord](t, c.DataPath("lifecycle-cache.json")), mustJSON(t, cache))

	history := `{"log": [["2026-11-24 09:00", "train #7: waiting: lane slot"], ["2026-11-24 09:30", "PR #7: generic cert exit 0 on abc"]],
		"certs": [{"pr": 7, "target": "generic", "status": "pass", "sha": "abc", "host": "worker", "at": "2026-11-24 09:30",
			"pid": 42, "written_by_another_version": {"kept": true}}]}`
	c.WriteFile(c.DataPath("lifecycle-coord-history.json"), history)
	if _, err := lifecycleLocalHistory(&state.State{}, now); err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, readJSONFile[lcHistory](t, c.DataPath("lifecycle-coord-history.json")), history)
}
