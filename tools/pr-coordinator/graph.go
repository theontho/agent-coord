package prcoord

// Compute the open-PR dependency graph for the dashboard (stored under
// state["graph"]).
//
// Nodes: open tracked PRs (ours, bot, priority) with stage info.
// Edges:
//
//	conflict  — the two PR heads have a 3-way text conflict (git merge-tree), so they can't share the queue.
//	waits     — directed: a PR that conflicts with a queued PR or a lane holder must wait for it.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const graphCmdTimeout = 180 * time.Second

// graphG is G: git in the main checkout with the generated-file merge driver.
func graphG(args ...string) []string {
	return append([]string{"git", "-C", P.Checkout, "-c", "merge.generated.driver=git merge-file --marker-size=%L %A %O %B"}, args...)
}

// graphRun runs cmd and returns its exit status and output; a command
// that cannot run counts as failed.
func graphRun(ctx context.Context, cmd []string) (int, string) {
	r, err := runCapture(ctx, cmd, graphCmdTimeout)
	if err != nil {
		return 1, ""
	}
	return r.Code, r.Stdout
}

// graphTriage is the part of a triage.jsonl row the graph shows.
type graphTriage struct {
	N      int      `json:"n"`
	Title  string   `json:"title"`
	Draft  bool     `json:"draft"`
	Queue  *string  `json:"queue"` // merge queue entry state
	Merge  *string  `json:"merge"` // mergeStateStatus
	Labels []string `json:"labels"`
}

// Graph is state.json's "graph".
type Graph struct {
	Nodes     []GraphNode     `json:"nodes"`
	Conflicts []GraphConflict `json:"conflicts"`
	Waits     []GraphWait     `json:"waits"`
	At        string          `json:"at"`
}

// GraphNode is an open tracked PR.
type GraphNode struct {
	N      int      `json:"n"`
	Title  string   `json:"title"`
	Draft  bool     `json:"draft"`
	Queue  *string  `json:"queue"`
	Merge  *string  `json:"merge"`
	Holder bool     `json:"holder"` // holds a lane slot
	Labels []string `json:"labels"`
}

// GraphConflict is a pair of PRs whose heads conflict, with up to six of
// the conflicting files.
type GraphConflict struct {
	A     int      `json:"a"`
	B     int      `json:"b"`
	Files []string `json:"files"`
}

// GraphWait is a PR (From) that must wait for a queued PR or lane holder.
type GraphWait struct {
	From int `json:"from"`
	To   int `json:"to"`
}

func graphMain(args []string) int {
	ctx, stop := signalContext()
	defer stop()
	if err := graphCollect(ctx); err != nil {
		return commandFailed(ctx, err)
	}
	return 0
}

func graphCollect(ctx context.Context) error {
	here := P.Data
	raw, err := os.ReadFile(filepath.Join(here, "triage.jsonl"))
	if err != nil {
		return err
	}
	triage := map[int]graphTriage{}
	for _, line := range splitLines(string(raw)) {
		var row graphTriage
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return fmt.Errorf("triage.jsonl: %w", err)
		}
		triage[row.N] = row
	}
	nums := slices.Sorted(maps.Keys(triage))
	train := map[int]string{}
	if data, err := os.ReadFile(filepath.Join(here, "train.json")); err == nil {
		var rows []struct {
			PR       int    `json:"pr"`
			Worktree string `json:"worktree"`
		}
		if json.Unmarshal(data, &rows) == nil {
			for _, e := range rows {
				train[e.PR] = e.Worktree
			}
		}
	}
	for _, n := range nums {
		graphRun(ctx, graphG("fetch", "-q", P.Remote, fmt.Sprintf("pull/%d/head:refs/coord/graph/%d", n, n)))
		// Prefer the worktree's unpushed resolution when it builds on the pushed head.
		if wt := train[n]; wt != "" {
			code, head := graphRun(ctx, []string{"git", "-C", wt, "rev-parse", "HEAD"})
			if code == 0 {
				if c, _ := graphRun(ctx, graphG("merge-base", "--is-ancestor", fmt.Sprintf("refs/coord/graph/%d", n), strings.TrimSpace(head))); c == 0 {
					graphRun(ctx, graphG("update-ref", fmt.Sprintf("refs/coord/graph/%d", n), strings.TrimSpace(head)))
				}
			}
		}
	}
	files := map[int]map[string]bool{}
	for _, n := range nums {
		ref := fmt.Sprintf("refs/coord/graph/%d", n)
		_, base := graphRun(ctx, graphG("merge-base", P.BaseRef(), ref))
		_, out := graphRun(ctx, graphG("diff", "--name-only", strings.TrimSpace(base), ref))
		files[n] = map[string]bool{}
		for _, f := range strings.Fields(out) {
			files[n][f] = true
		}
	}
	conflicts := []GraphConflict{}
	for i, a := range nums {
		for _, b := range nums[i+1:] {
			shared := false
			for f := range files[a] {
				if files[b][f] {
					shared = true
					break
				}
			}
			if !shared {
				continue
			}
			code, out := graphRun(ctx, graphG("merge-tree", "--write-tree", "--name-only",
				fmt.Sprintf("refs/coord/graph/%d", a), fmt.Sprintf("refs/coord/graph/%d", b)))
			if code == 1 {
				paths := []string{}
				lines := splitLines(out)
				if len(lines) > 0 {
					for _, p := range lines[1:] {
						if p != "" && !strings.HasPrefix(p, "Auto-merging") && !strings.HasPrefix(p, "CONFLICT") {
							paths = append(paths, p)
						}
					}
				}
				conflicts = append(conflicts, GraphConflict{a, b, paths[:min(6, len(paths))]})
			}
		}
	}
	holders := map[int]bool{}
	if data, err := os.ReadFile(filepath.Join(here, "locks/lane.holders")); err == nil {
		for _, line := range splitLines(string(data)) {
			if fields := strings.Fields(line); len(fields) > 0 {
				n, err := strconv.Atoi(fields[0])
				if err != nil {
					return fmt.Errorf("lane.holders: %w", err)
				}
				holders[n] = true
			}
		}
	}
	blockers := maps.Clone(holders)
	for _, n := range nums {
		if q := triage[n].Queue; q != nil && *q != "" {
			blockers[n] = true
		}
	}
	waits := []GraphWait{}
	for _, c := range conflicts {
		if blockers[c.A] && !blockers[c.B] {
			waits = append(waits, GraphWait{c.B, c.A})
		} else if blockers[c.B] && !blockers[c.A] {
			waits = append(waits, GraphWait{c.A, c.B})
		}
	}
	nodes := []GraphNode{}
	for _, n := range nums {
		t := triage[n]
		nodes = append(nodes, GraphNode{N: n, Title: t.Title, Draft: t.Draft, Queue: t.Queue, Merge: t.Merge,
			Holder: holders[n], Labels: nonNilSlice(t.Labels)})
	}
	graph, err := state.Marshal(Graph{nodes, conflicts, waits, Strftime("%Y-%m-%d %H:%M", app.Clock.Now())})
	if err != nil {
		return err
	}
	return updateState(func(s *state.State) error {
		s.Graph = graph
		return nil
	})
}

// nonNilSlice returns s, or an empty slice for nil (a JSON [] not null).
func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func init() { registerCommand("graph", graphMain) }
