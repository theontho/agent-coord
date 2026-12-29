package prcoord

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestLaneTouchesAndMutuallyExclusiveFlags(t *testing.T) {
	c := NewFixture(t)
	c.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("api", "--paginate", "repos/example/gadgets/pulls/11/files?per_page=100") {
			inv.Printf("src/main.go\ngenerated.txt\n")
			return 0
		}
		if inv.Prefix("api", "--paginate", "repos/example/gadgets/pulls/12/files?per_page=100") {
			inv.Printf("src/main.go\nREADME.md\n")
			return 0
		}
		return 1
	})

	if r := c.Run(Opts{}, "lane", "--try", "--touches", "11"); r.Code == 0 {
		t.Fatalf("expected usage failure for --try --touches, got %+v", r)
	}
	if r := c.Run(Opts{}, "lane", "--touches", "11"); r.Code != 0 {
		t.Fatalf("PR #11 touches generated.txt: got %+v", r)
	}
	if r := c.Run(Opts{}, "lane", "--touches", "12"); r.Code != 1 {
		t.Fatalf("PR #12 does not touch generated.txt: got %+v", r)
	}
	// Non-touching PR without --touches succeeds immediately without touching lane.holders.
	if r := c.Run(Opts{Check: true}, "lane", "--try", "12"); r.Code != 0 {
		t.Fatalf("PR #12 lane --try: %+v", r)
	}
	if Exists(c.DataPath("locks", "lane.holders")) {
		t.Fatal("non-touching PR should not create lane.holders")
	}
}

func TestLaneAcquireConflictPauseExpiryAndWorktreeRef(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	wt11 := filepath.Join(c.Root, "wt-11")
	c.WriteJSON(c.DataPath("train.json"), []state.TrainEntry{
		{PR: 11, Worktree: wt11, Stage: "ready"},
	})
	// Pre-populate lane.holders with an expired holder (#5) and an active holder (#10).
	now := int(fixtureUnixNow(c))
	c.WriteFile(c.DataPath("locks", "lane.holders"), "5 100\n10 "+strings.TrimSpace(mustJSON(t, now-10))+"\n")
	c.WriteFile(c.DataPath("locks", "lane.top"), "9\n")

	mergeConflict := true
	var usedWorktreeHead bool
	c.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("api", "--paginate"):
			inv.Printf("generated.txt\n")
			return 0
		case inv.Prefix("api", "graphql"):
			inv.Printf(`{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[]}}}}}`)
			return 0
		case inv.Prefix("pr", "view", "10"), inv.Prefix("pr", "view", "11"):
			inv.Printf(`{"state":"OPEN"}`)
			return 0
		case inv.Prefix("pr", "view", "9"):
			inv.Printf(`{"state":"CLOSED"}`)
			return 0
		}
		return 1
	})
	c.Handle("git", func(inv *Invocation) int {
		switch {
		case inv.Has("fetch"):
			return 0
		case inv.Has("rev-parse"):
			inv.Printf("deadbeef11\n")
			return 0
		case inv.Has("merge-base") && inv.Has("--is-ancestor"):
			usedWorktreeHead = true
			return 0
		case inv.Has("merge-tree"):
			if mergeConflict {
				inv.Printf("tree-oid\ngenerated.txt\nCONFLICT (content): Merge conflict in generated.txt\n")
				return 1
			}
			inv.Printf("clean-tree\n")
			return 0
		}
		return 0
	})

	// Paused landing refuses acquisition with exit 3.
	c.WriteFile(c.DataPath("locks", "pause"), "maintenance\n")
	if r := c.Run(Opts{}, "lane", "--try", "11"); r.Code != 3 {
		t.Fatalf("paused lane --try: got %+v, want exit 3", r)
	}
	os.Remove(c.DataPath("locks", "pause"))

	// Conflicting with active holder #10 exits 3 and writes lane-sim-11.txt.
	if r := c.Run(Opts{}, "lane", "--try", "11"); r.Code != 3 {
		t.Fatalf("conflicting lane --try: got %+v, want exit 3", r)
	}
	if !usedWorktreeHead {
		t.Fatal("expected laneResolveRef to check train worktree HEAD")
	}
	sim := c.ReadFile(c.DataPath("locks", "lane-sim-11.txt"))
	if !strings.Contains(sim, "Blocked by #10") || !strings.Contains(sim, "generated.txt") {
		t.Fatalf("unexpected lane-sim report: %q", sim)
	}

	// Once conflict clears, PR #11 reserves a slot and expired holder #5 is pruned.
	mergeConflict = false
	res := c.Run(Opts{Check: true}, "lane", "--try", "11")
	if !strings.Contains(res.Stdout, "PR #11: reserved a generated-files lane slot") ||
		!strings.Contains(res.Stdout, "PR #11 has a conflict-free lane slot.") {
		t.Fatalf("unexpected stdout: %q", res.Stdout)
	}
	holders := c.ReadFile(c.DataPath("locks", "lane.holders"))
	if strings.Contains(holders, "5 ") || !strings.Contains(holders, "10 ") || !strings.Contains(holders, "11 ") {
		t.Fatalf("unexpected lane.holders: %q", holders)
	}

	// Re-acquiring an already held slot succeeds immediately without merge-tree.
	res2 := c.Run(Opts{Check: true}, "lane", "--try", "11")
	if !strings.Contains(res2.Stdout, "PR #11 has a conflict-free lane slot.") {
		t.Fatalf("re-acquire stdout: %q", res2.Stdout)
	}
}

func TestGraphCollectComputesConflictsAndWaits(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	wt10 := filepath.Join(c.Root, "wt-10")
	c.WriteFile(c.DataPath("triage.jsonl"), strings.Join([]string{
		`{"n":10,"title":"PR ten","draft":false,"queue":"QUEUED","merge":"CLEAN","labels":["priority"]}`,
		`{"n":11,"title":"PR eleven","draft":false,"queue":null,"merge":"DIRTY","labels":[]}`,
		`{"n":12,"title":"PR twelve","draft":true,"queue":null,"merge":"CLEAN","labels":null}`,
	}, "\n")+"\n")
	c.WriteJSON(c.DataPath("train.json"), []state.TrainEntry{{PR: 10, Worktree: wt10}})
	c.WriteFile(c.DataPath("locks", "lane.holders"), "12 1700000000\n")

	var updatedRef bool
	var mergeTreePairs []string
	c.Handle("git", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		switch {
		case inv.Has("fetch"):
			return 0
		case inv.Has("rev-parse"):
			inv.Printf("localhead10\n")
			return 0
		case inv.Has("merge-base") && inv.Has("--is-ancestor"):
			return 0
		case inv.Has("update-ref"):
			updatedRef = true
			return 0
		case inv.Has("merge-base"):
			inv.Printf("base-oid\n")
			return 0
		case inv.Has("diff") && inv.Has("--name-only"):
			switch {
			case strings.Contains(args, "refs/coord/graph/10"):
				inv.Printf("shared.go\nonly10.go\n")
			case strings.Contains(args, "refs/coord/graph/11"):
				inv.Printf("shared.go\nother.go\n")
			case strings.Contains(args, "refs/coord/graph/12"):
				inv.Printf("other.go\n")
			}
			return 0
		case inv.Has("merge-tree"):
			mergeTreePairs = append(mergeTreePairs, args)
			if strings.Contains(args, "refs/coord/graph/10") && strings.Contains(args, "refs/coord/graph/11") {
				inv.Printf("treeoid\nAuto-merging shared.go\nCONFLICT (content): Merge conflict in shared.go\nshared.go\nf2.go\nf3.go\nf4.go\nf5.go\nf6.go\nf7.go\n")
				return 1
			}
			if strings.Contains(args, "refs/coord/graph/11") && strings.Contains(args, "refs/coord/graph/12") {
				inv.Printf("treeoid\nother.go\n")
				return 1
			}
			return 0
		}
		return 0
	})

	c.Command("graph")
	if !updatedRef {
		t.Fatal("expected update-ref for train worktree head")
	}
	// PR 10 and PR 12 share no files so merge-tree must only run for (10,11) and (11,12).
	if len(mergeTreePairs) != 2 {
		t.Fatalf("merge-tree calls = %d (%v), want 2", len(mergeTreePairs), mergeTreePairs)
	}
	s, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g Graph
	if err := json.Unmarshal(s.Graph, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Nodes) != 3 || !g.Nodes[2].Holder || g.Nodes[2].Labels == nil {
		t.Fatalf("unexpected nodes: %+v", g.Nodes)
	}
	if len(g.Conflicts) != 2 || len(g.Conflicts[0].Files) != 6 {
		t.Fatalf("unexpected conflicts: %+v", g.Conflicts)
	}
	wantWaits := []GraphWait{{From: 11, To: 10}, {From: 11, To: 12}}
	if !slices.Equal(g.Waits, wantWaits) {
		t.Fatalf("waits = %+v, want %+v", g.Waits, wantWaits)
	}
}

func TestGraphCollectHandlesSpacesAndGitErrors(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	c.WriteFile(c.DataPath("triage.jsonl"), `{"n":1,"title":"A","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n"+
		`{"n":2,"title":"B","draft":false,"queue":null,"merge":"CLEAN","labels":[]}`+"\n")
	var mergeTreeCalled bool
	failDiff := false
	c.Handle("git", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		switch {
		case inv.Has("fetch"):
			return 0
		case inv.Has("diff") && inv.Has("--name-only"):
			if failDiff {
				return 1
			}
			inv.Printf("dir with spaces/file name.go\n")
			return 0
		case inv.Has("merge-tree"):
			mergeTreeCalled = true
			if strings.Contains(args, "refs/coord/graph/1") && strings.Contains(args, "refs/coord/graph/2") {
				inv.Printf("treeoid\ndir with spaces/file name.go\n")
				return 1
			}
			return 0
		}
		return 0
	})
	c.Command("graph")
	if !mergeTreeCalled {
		t.Fatal("expected merge-tree for shared file path containing spaces")
	}
	failDiff = true
	res := c.Run(Opts{}, "graph")
	if res.Code == 0 {
		t.Fatal("expected graph to fail when git diff fails")
	}
}
