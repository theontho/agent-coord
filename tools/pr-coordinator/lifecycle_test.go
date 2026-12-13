package main

// Lifecycle CLI tests from test_coordinator.py (ProjectCLI).

import (
	"fmt"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestLifecycleClearsStaleAgentQuestionsWithoutTouchingLiveOnes(t *testing.T) {
	c := NewFixture(t)
	c.Command("status")
	c.WriteJSON(c.DataPath("state.json"), Must(`{"prs": [{"number": 1}, {"number": 2}, {"number": 3}]}`))
	closedAt := "2024-01-02T00:00:00Z"
	repository := NewMap()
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
		repository.Set(fmt.Sprintf("p%d", ns.n), NewMap(
			"state", ns.state,
			"closedAt", closed,
			"mergedAt", merged,
			"createdAt", "2024-01-01T00:00:00Z",
			"headRefName", "fixture",
			"headRefOid", "fixture-head",
			"isDraft", false,
			"title", fmt.Sprintf("Fixture PR %d", ns.n),
			"timelineItems", NewMap("nodes", []any{}, "pageInfo", NewMap("hasNextPage", false)),
		))
	}
	graphql := JSONCompact(NewMap("data", NewMap("repository", repository)))
	c.Handle("gh", Rules(
		Rule{Contains: "graphql", Stdout: graphql + "\n"},
		Rule{Contains: "actions/runs", Stdout: `[{"workflow_runs":[]}]` + "\n"},
		Rule{Contains: "check-runs", Stdout: `[{"check_runs":[]}]` + "\n"},
		Rule{Contains: "statuses", Stdout: "[[]]\n"},
	))
	agent := c.DataPath("agent_questions.json")
	owner := c.DataPath("questions.json")
	rows := Must(`[
		{"id": "merged", "pr": "#1"},
		{"id": "closed", "pr": "2"},
		{"id": "train-3-1", "pr": "#3"},
		{"id": "train-4-1", "pr": "#4"},
		{"id": "train-3-2", "pr": "#3"},
		{"id": "live", "pr": "#3"},
		{"id": "unknown", "pr": "#99"},
		{"id": "unscoped", "pr": ""},
		{"id": "already-answered", "pr": "#1", "answer": "manual answer"}]`).([]any)
	c.WriteJSON(agent, rows)
	c.WriteJSON(owner, Must(`[{"id": 1, "pr": "#1"}]`))

	collected := c.Try("lifecycle")
	if collected.Code != 0 {
		t.Fatal(collected.Stderr)
	}
	results := c.ReadJSON(agent).([]any)
	if warnings := Idx(c.ReadJSON(c.DataPath("lifecycle.json")), "warnings"); Truthy(warnings) {
		t.Fatal(JSONCompact(warnings))
	}
	for i, reason := range []string{"PR #1 merged", "PR #2 closed", "superseded"} {
		row := results[i].(*Map)
		if !strings.HasPrefix(row.Str("answer"), "(coordinator) auto-resolved: ") || !strings.Contains(row.Str("answer"), reason) {
			t.Fatal(JSONCompact(row))
		}
		if !row.Truthy("answered_at") {
			t.Fatal(JSONCompact(row))
		}
	}
	AssertEqualJSON(t, results[3:], rows[3:])
	AssertEqualJSON(t, c.ReadJSON(owner), Must(`[{"id": 1, "pr": "#1"}]`))
	c.Command("lifecycle")
	AssertEqualJSON(t, c.ReadJSON(agent), results)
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
	pr := Must(`{"createdAt": "2026-11-24T00:00:00Z", "mergedAt": "2026-11-24T09:00:00Z", "state": "MERGED",
		"isDraft": false, "headRefName": "pr-7-fix", "headRefOid": "abc", "title": "Fix", "author": {"login": "dev"},
		"events": [{"__typename": "PullRequestReview", "createdAt": "2026-11-24T01:00:00Z", "submittedAt": "2026-11-24T01:05:00Z",
			"state": "COMMENTED", "url": "https://example/r", "author": {"login": "copilot"}, "commit": {"oid": "abc"}},
			{"__typename": "HeadRefForcePushedEvent", "createdAt": "2026-11-24T02:00:00Z", "beforeCommit": {"oid": "old"},
			"afterCommit": {"oid": "abc"}}]}`)
	jobs := Must(`[{"id": 11, "name": "ubuntu / test", "created_at": "2026-11-24T03:00:00Z", "started_at": "2026-11-24T03:01:00Z",
		"completed_at": "2026-11-24T03:09:00Z", "labels": ["ubuntu-latest"], "conclusion": "success",
		"html_url": "https://example/j/11", "run_attempt": 1, "status": "completed"}]`)
	cache := NewMap(
		"pr:7", NewMap("at", now-60, "seen", now-60, "value", pr),
		"jobs:1:1:completed", NewMap("at", now-60, "value", jobs),
		"unused", NewMap("at", now-60, "seen", now-120, "value", []any{}),
	)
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
	cache.Map("pr:7").Set("seen", now)
	cache.Map("jobs:1:1:completed").Set("seen", now)
	AssertEqualJSON(t, c.ReadJSON(c.DataPath("lifecycle-cache.json")), cache)

	history := Must(`{"log": [["2026-11-24 09:00", "train #7: waiting: lane slot"], ["2026-11-24 09:30", "PR #7: generic cert exit 0 on abc"]],
		"certs": [{"pr": 7, "target": "generic", "status": "pass", "sha": "abc", "host": "worker", "at": "2026-11-24 09:30",
			"pid": 42, "written_by_another_version": {"kept": true}}]}`)
	c.WriteJSON(c.DataPath("lifecycle-coord-history.json"), history)
	if _, err := lifecycleLocalHistory(&state.State{}, now); err != nil {
		t.Fatal(err)
	}
	AssertEqualJSON(t, c.ReadJSON(c.DataPath("lifecycle-coord-history.json")), history)
}
