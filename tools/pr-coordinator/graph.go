package main

// Compute the open-PR dependency graph for the dashboard (stored under
// state["graph"]) (graph.py).
//
// Nodes: open tracked PRs (ours, bot, priority) with stage info.
// Edges:
//
//	conflict  — the two PR heads have a 3-way text conflict (git merge-tree), so they can't share the queue.
//	waits     — directed: a PR that conflicts with a queued PR or a lane holder must wait for it.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// graphG is G: git in the main checkout with the generated-file merge driver.
func graphG(args ...string) []string {
	return append([]string{"git", "-C", P.Checkout, "-c", "merge.generated.driver=git merge-file --marker-size=%L %A %O %B"}, args...)
}

// graphRun is run(cmd): (returncode, stdout) with stderr captured.
var graphRun = func(cmd []string) (int, string) {
	r := Run(cmd, RunOpts{Capture: true})
	return r.Code, r.Stdout
}

func graphMain(args []string) int {
	here := P.Data
	triage := map[int]*Map{}
	for _, line := range splitLines(ReadText(filepath.Join(here, "triage.jsonl"))) {
		d, err := JSONLoadsString(line)
		if err != nil {
			panic(err)
		}
		n, _ := AsInt(Idx(d, "n"))
		triage[n] = d.(*Map)
	}
	nums := make([]int, 0, len(triage))
	for n := range triage {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	train := map[int]string{}
	if data, err := os.ReadFile(filepath.Join(here, "train.json")); err == nil {
		if v, perr := JSONLoads(data); perr == nil {
			for _, e := range eventsIter(v) {
				pr, _ := AsInt(Idx(e, "pr"))
				train[pr] = PyStr(Idx(e, "worktree"))
			}
		}
	}
	for _, n := range nums {
		graphRun(graphG("fetch", "-q", P.Remote, fmt.Sprintf("pull/%d/head:refs/coord/graph/%d", n, n)))
		// Prefer the worktree's unpushed resolution when it builds on the pushed head.
		if wt := train[n]; wt != "" {
			code, head := graphRun([]string{"git", "-C", wt, "rev-parse", "HEAD"})
			if code == 0 {
				if c, _ := graphRun(graphG("merge-base", "--is-ancestor", fmt.Sprintf("refs/coord/graph/%d", n), strings.TrimSpace(head))); c == 0 {
					graphRun(graphG("update-ref", fmt.Sprintf("refs/coord/graph/%d", n), strings.TrimSpace(head)))
				}
			}
		}
	}
	files := map[int]map[string]bool{}
	for _, n := range nums {
		ref := fmt.Sprintf("refs/coord/graph/%d", n)
		_, base := graphRun(graphG("merge-base", P.BaseRef(), ref))
		_, out := graphRun(graphG("diff", "--name-only", strings.TrimSpace(base), ref))
		files[n] = map[string]bool{}
		for _, f := range strings.Fields(out) {
			files[n][f] = true
		}
	}
	conflicts := []any{}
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
			code, out := graphRun(graphG("merge-tree", "--write-tree", "--name-only",
				fmt.Sprintf("refs/coord/graph/%d", a), fmt.Sprintf("refs/coord/graph/%d", b)))
			if code == 1 {
				paths := []any{}
				lines := splitLines(out)
				if len(lines) > 0 {
					for _, p := range lines[1:] {
						if p != "" && !strings.HasPrefix(p, "Auto-merging") && !strings.HasPrefix(p, "CONFLICT") {
							paths = append(paths, p)
						}
					}
				}
				if len(paths) > 6 {
					paths = paths[:6]
				}
				conflicts = append(conflicts, NewMap("a", a, "b", b, "files", paths))
			}
		}
	}
	holders := map[int]bool{}
	if data, err := os.ReadFile(filepath.Join(here, "locks/lane.holders")); err == nil {
		for _, line := range splitLines(string(data)) {
			if strings.TrimSpace(line) != "" {
				holders[PyInt(strings.Fields(line)[0])] = true
			}
		}
	}
	blockers := map[int]bool{}
	for _, n := range nums {
		if triage[n].Truthy("queue") {
			blockers[n] = true
		}
	}
	for n := range holders {
		blockers[n] = true
	}
	waits := []any{}
	for _, c := range conflicts {
		cm := c.(*Map)
		a, b := cm.Int("a"), cm.Int("b")
		if blockers[a] && !blockers[b] {
			waits = append(waits, NewMap("from", b, "to", a))
		} else if blockers[b] && !blockers[a] {
			waits = append(waits, NewMap("from", a, "to", b))
		}
	}
	nodes := []any{}
	for _, n := range nums {
		t := triage[n]
		nodes = append(nodes, NewMap(
			"n", n,
			"title", Idx(t, "title"),
			"draft", Idx(t, "draft"),
			"queue", t.Get("queue"),
			"merge", Idx(t, "merge"),
			"holder", holders[n],
			"labels", t.GetOr("labels", []any{}),
		))
	}
	graph := NewMap("nodes", nodes, "conflicts", conflicts, "waits", waits, "at", Strftime("%Y-%m-%d %H:%M", time.Now()))
	release := LockPath(filepath.Join(here, "state.lock"), true)
	defer release()
	s, ok := Load(filepath.Join(here, "state.json"), nil).(*Map)
	if !ok {
		s = NewMap("prs", []any{}, "machines", []any{}, "log", []any{})
	}
	s.Set("graph", graph)
	Save(filepath.Join(here, "state.json"), s)
	return 0
}

func init() { registerCommand("graph", graphMain) }
