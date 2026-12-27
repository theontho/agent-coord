//go:build integration

package prcoord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func buildRealGitGraphRepo(tb testing.TB, nPRs int) (proj *Project, cleanup func()) {
	tb.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		tb.Skip("git not available")
	}
	root := tb.TempDir()
	bare := filepath.Join(root, "origin.git")
	wt := filepath.Join(root, "checkout")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "locks"), 0o700); err != nil {
		tb.Fatal(err)
	}

	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Bench",
		"GIT_AUTHOR_EMAIL=bench@example.com",
		"GIT_COMMITTER_NAME=Bench",
		"GIT_COMMITTER_EMAIL=bench@example.com",
	)
	runGit := func(dir string, args ...string) string {
		cmd := exec.Command("git", args...)
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			tb.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("", "init", "--bare", "-b", "trunk", bare)
	runGit("", "clone", bare, wt)
	runGit(wt, "config", "user.name", "Bench")
	runGit(wt, "config", "user.email", "bench@example.com")

	// Seed base commit with shared & unique files.
	for i := range 6 {
		if err := os.WriteFile(filepath.Join(wt, fmt.Sprintf("shared_%d.txt", i)), []byte("line1\nline2\nline3\n"), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	for i := range nPRs {
		if err := os.WriteFile(filepath.Join(wt, fmt.Sprintf("file_%d.txt", i)), []byte("base\n"), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	runGit(wt, "add", ".")
	runGit(wt, "commit", "-m", "base")
	runGit(wt, "push", "origin", "HEAD:refs/heads/trunk")
	baseSHA := runGit(wt, "rev-parse", "HEAD")

	// Create nPRs PR heads pushed as refs/pull/<n>/head on origin.
	var triageBuf strings.Builder
	for i := range nPRs {
		num := 101 + i
		runGit(wt, "checkout", "-q", baseSHA)
		sharedName := fmt.Sprintf("shared_%d.txt", i%4)
		var content string
		if i%2 == 0 {
			content = fmt.Sprintf("line1\npr-%d-conflict\nline3\n", num)
		} else {
			content = fmt.Sprintf("line1\npr-%d-alt\nline3\n", num)
		}
		if err := os.WriteFile(filepath.Join(wt, sharedName), []byte(content), 0o644); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, fmt.Sprintf("file_%d.txt", i)), []byte(fmt.Sprintf("pr %d\n", num)), 0o644); err != nil {
			tb.Fatal(err)
		}
		runGit(wt, "commit", "-q", "-am", fmt.Sprintf("PR #%d", num))
		runGit(wt, "push", "-q", "origin", fmt.Sprintf("HEAD:refs/pull/%d/head", num))

		row := graphTriage{
			N:      num,
			Title:  fmt.Sprintf("PR #%d", num),
			Labels: []string{"perf"},
		}
		if i == 0 {
			q := "QUEUED"
			row.Queue = &q
		}
		b, _ := json.Marshal(row)
		triageBuf.Write(b)
		triageBuf.WriteByte('\n')
	}
	runGit(wt, "checkout", "-q", "trunk")

	if err := os.WriteFile(filepath.Join(dataDir, "triage.jsonl"), []byte(triageBuf.String()), 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := state.Save(filepath.Join(dataDir, "state.json"), &state.State{Updated: "2026-12-14 12:00"}); err != nil {
		tb.Fatal(err)
	}

	cfgPath := filepath.Join(root, "bench.toml")
	cfg := DefaultConfig(wt, root)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		tb.Fatal(err)
	}
	p, err := NewProject("bench", ProjectOpts{ConfigFile: cfgPath, DataDir: dataDir, Required: true, ReadConfig: true})
	if err != nil {
		tb.Fatal(err)
	}

	oldP := P
	oldApp := app
	P = p
	app = &App{
		Runner:  ExecRunner{},
		Clock:   SystemClock{},
		Environ: gitEnv,
		Stdout:  &bytes.Buffer{},
		Stderr:  &bytes.Buffer{},
	}
	return p, func() {
		P = oldP
		app = oldApp
	}
}

func deleteGraphRefsAndCache(tb testing.TB, p *Project) {
	tb.Helper()
	_ = os.Remove(filepath.Join(p.Data, "graph-merge-cache.json"))
	cmd := exec.Command("git", "-C", p.Checkout, "for-each-ref", "--format=%(refname)", "refs/coord/graph/")
	out, err := cmd.Output()
	if err != nil {
		return
	}
	for _, ref := range strings.Fields(string(out)) {
		_ = exec.Command("git", "-C", p.Checkout, "update-ref", "-d", ref).Run()
	}
}

func Benchmark10WHW3_GraphCollectCold(b *testing.B) {
	p, cleanup := buildRealGitGraphRepo(b, 12)
	defer cleanup()
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		deleteGraphRefsAndCache(b, p)
		b.StartTimer()
		if err := graphCollect(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func Benchmark10WHW3_GraphCollectWarm(b *testing.B) {
	_, cleanup := buildRealGitGraphRepo(b, 12)
	defer cleanup()
	ctx := context.Background()
	if err := graphCollect(ctx); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := graphCollect(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func Test10WHW3_GraphCollectRealGitEquivalenceAndInvalidation(t *testing.T) {
	p, cleanup := buildRealGitGraphRepo(t, 8)
	defer cleanup()
	ctx := context.Background()

	// 1. Cold run computes graph and writes graph-merge-cache.json.
	if err := graphCollect(ctx); err != nil {
		t.Fatalf("cold graphCollect failed: %v", err)
	}
	loadGraph := func() Graph {
		t.Helper()
		st, err := state.Load(filepath.Join(p.Data, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		var g Graph
		if err := json.Unmarshal(st.Graph, &g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	gCold := loadGraph()
	if len(gCold.Nodes) != 8 || len(gCold.Conflicts) == 0 || len(gCold.Waits) == 0 {
		t.Fatalf("unexpected cold graph: nodes=%d conflicts=%d waits=%d", len(gCold.Nodes), len(gCold.Conflicts), len(gCold.Waits))
	}
	cachePath := filepath.Join(p.Data, graphMergeCacheFile)
	cache := loadGraphMergeCache(cachePath)
	if len(cache.Entries) == 0 {
		t.Fatal("expected non-empty graph-merge-cache.json after cold run")
	}

	// 2. Warm run (with cache) produces identical nodes, conflicts, waits.
	if err := graphCollect(ctx); err != nil {
		t.Fatalf("warm graphCollect failed: %v", err)
	}
	gWarm := loadGraph()
	if len(gWarm.Nodes) != len(gCold.Nodes) || len(gWarm.Conflicts) != len(gCold.Conflicts) || len(gWarm.Waits) != len(gCold.Waits) {
		t.Fatalf("warm graph differs from cold:\ncold=%+v\nwarm=%+v", gCold, gWarm)
	}
	for i := range gCold.Conflicts {
		if gCold.Conflicts[i].A != gWarm.Conflicts[i].A || gCold.Conflicts[i].B != gWarm.Conflicts[i].B ||
			!strings.EqualFold(strings.Join(gCold.Conflicts[i].Files, ","), strings.Join(gWarm.Conflicts[i].Files, ",")) {
			t.Fatalf("conflict[%d] mismatch: cold=%+v warm=%+v", i, gCold.Conflicts[i], gWarm.Conflicts[i])
		}
	}

	// 3. Force-pushing PR #101 to remove its shared_0.txt conflict must invalidate
	//    cached merge results and update local refs via ls-remote + forced fetch.
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", p.Checkout}, args...)...)
		cmd.Env = app.Environ
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	gitRun("checkout", "-q", "trunk")
	if err := os.WriteFile(filepath.Join(p.Checkout, "file_0.txt"), []byte("pr 101 clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("commit", "-q", "-am", "PR #101 resolved")
	gitRun("push", "-q", "--force", "origin", "HEAD:refs/pull/101/head")
	gitRun("reset", "--hard", "-q", "origin/trunk")
	if err := graphCollect(ctx); err != nil {
		t.Fatalf("graphCollect after force-push failed: %v", err)
	}
	gUpdated := loadGraph()
	for _, c := range gUpdated.Conflicts {
		if c.A == 101 || c.B == 101 {
			t.Fatalf("PR #101 should no longer conflict after force-push resolution, got %+v", c)
		}
	}
	if len(gUpdated.Conflicts) >= len(gCold.Conflicts) {
		t.Fatalf("expected fewer conflicts after resolving PR #101: before=%d after=%d", len(gCold.Conflicts), len(gUpdated.Conflicts))
	}

	// 4. Corrupt cache file & wrong version cache transparently recompute and repair.
	for _, bad := range []string{"{corrupt-json", `{"version":999,"entries":{"a:b":{"conflict":true}}}`} {
		if err := os.WriteFile(cachePath, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := graphCollect(ctx); err != nil {
			t.Fatalf("graphCollect with bad cache %q failed: %v", bad, err)
		}
		gRepaired := loadGraph()
		if len(gRepaired.Conflicts) != len(gUpdated.Conflicts) {
			t.Fatalf("repaired conflicts=%d, want %d", len(gRepaired.Conflicts), len(gUpdated.Conflicts))
		}
		repairedCache := loadGraphMergeCache(cachePath)
		if repairedCache.Version != graphMergeCacheVersion || len(repairedCache.Entries) == 0 {
			t.Fatalf("expected repaired cache, got %+v", repairedCache)
		}
	}
}
