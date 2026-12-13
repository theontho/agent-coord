package main

// Lifecycle CLI tests from test_coordinator.py (ProjectCLI).

import (
	"fmt"
	"strings"
	"testing"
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
