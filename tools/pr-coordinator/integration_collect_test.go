//go:build integration

package prcoord

import (
	"os"
	"strings"
	"testing"
)

// One collect and one supervise cycle against a local origin and a fake gh
// with no open pull requests.
func TestCollectAndSuperviseOnceAgainstLocalOrigin(t *testing.T) {
	t.Parallel()
	c := NewIntegrationFixture(t)
	c.CreateGit("", "")
	c.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("api", "graphql"):
			inv.Printf(`{"data": {"repository": {"mergeQueue": {"entries": {"nodes": [], "pageInfo": {"hasNextPage": false}}}}}}` + "\n")
		case inv.Prefix("api", "user"):
			inv.Printf(`{"login": "owner"}` + "\n")
		default:
			inv.Printf("[]\n")
		}
		return 0
	})
	c.Handle("agent-coord", Reply("{}\n", 0))
	collect := c.Command("collect", "--once")
	if !strings.Contains(collect.Stdout, "0 PRs, 0 merged, 0 API warnings") {
		t.Fatalf("%+v", collect)
	}
	c.Command("supervise", "--once")
	for _, name := range []string{"state.json", "lifecycle.json", "triage.jsonl"} {
		if !Exists(c.DataPath(name)) {
			entries, _ := os.ReadDir(c.Data)
			t.Fatalf("no %s in %v", name, entries)
		}
	}
	if len(c.Runner.CallsTo("gh")) < 8 {
		t.Fatalf("gh calls: %v", c.Runner.Calls())
	}
}
