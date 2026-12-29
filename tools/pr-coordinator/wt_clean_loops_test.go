package prcoord

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestWorktreeCleanSkipsUnsafeAndArchivesOnApply(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.Checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	wtActive := filepath.Join(c.Root, "wt-active")
	wtDirty := filepath.Join(c.Root, "wt-dirty")
	wtUnpushed := filepath.Join(c.Root, "wt-unpushed")
	wtLinked := filepath.Join(c.Root, "wt-linked")
	wtSibling := filepath.Join(c.Root, "wt-sibling")
	wtClean := filepath.Join(c.Root, "wt-clean")
	for _, d := range []string{wtActive, wtDirty, wtUnpushed, wtLinked, wtSibling, wtClean} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Put archive-worthy and ignored files in wtClean/out.
	outDir := filepath.Join(wtClean, "out")
	if err := os.MkdirAll(filepath.Join(outDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	c.WriteFile(filepath.Join(outDir, "run.log"), "ok log\n")
	c.WriteFile(filepath.Join(outDir, "sub", "report.json"), `{"pass":true}`)
	c.WriteFile(filepath.Join(outDir, "binary.bin"), "ignored extension")
	c.WriteFile(filepath.Join(outDir, "huge.log"), strings.Repeat("x", 1_000_005))
	generated := []string{
		"certify/head/linux-x64/tmp-5", "test-fixtures", "fake_30x", "ci-installer",
		"nested/node_modules", "nested/.pixi", "nested/.cache", "nested/__pycache__",
		"batch/full-fast-tmp", "pytest-server", "popen-gw0", "tmp", "conda/bld",
		"basetemp", "nested/.venv", "venv", ".git", ".pytest_cache", ".mypy_cache",
		".ruff_cache", ".hypothesis", "gocache", "go-modules",
	}
	for _, dir := range generated {
		c.WriteFile(filepath.Join(outDir, dir, "nested", "fixture.json"), `{"generated":true}`)
	}
	c.WriteFile(filepath.Join(outDir, "certify", "head", "linux-x64", "run.log"), "passed\n")
	c.WriteFile(filepath.Join(outDir, "certify", "head", "linux-x64", "tests-5.xml"), "<testsuite/>\n")
	retained := []string{
		"776/report.json", "installlab/results/ablation/summary.txt",
		"tmp-summary.log", "pytest-results.xml",
	}
	for _, name := range retained {
		c.WriteFile(filepath.Join(outDir, name), "evidence\n")
	}

	// Create an inbound symlink from wtSibling into wtLinked (on Unix where symlinks work without elevation).
	hasSymlink := false
	if runtime.GOOS != "windows" {
		targetFile := filepath.Join(wtLinked, "shared.dat")
		c.WriteFile(targetFile, "data")
		if err := os.Symlink(targetFile, filepath.Join(wtSibling, "link.dat")); err == nil {
			hasSymlink = true
		}
	}

	c.WriteJSON(c.DataPath("train.json"), []state.TrainEntry{
		{PR: 1, Worktree: wtActive, Stage: "ready"},
		{PR: 2, Worktree: wtClean, Stage: "merged"},
	})
	fromList := filepath.Join(c.Root, "paths.txt")
	c.WriteFile(fromList, strings.Join([]string{c.Checkout, wtActive, wtDirty, wtUnpushed, wtLinked, wtClean}, "\n")+"\n")

	porcelain := strings.Join([]string{
		"worktree " + c.Checkout,
		"worktree " + wtActive,
		"worktree " + wtDirty,
		"worktree " + wtUnpushed,
		"worktree " + wtLinked,
		"worktree " + wtSibling,
		"worktree " + wtClean,
	}, "\x00\x00") + "\x00\x00"

	var removed []string
	c.Handle("git", func(inv *Invocation) int {
		switch {
		case inv.Has("worktree") && inv.Has("list"):
			inv.Printf("%s", porcelain)
			return 0
		case inv.Has("status") && inv.Has("--porcelain"):
			if inv.After("-C") == wtDirty {
				inv.Printf(" M dirty.go\n")
			}
			return 0
		case inv.Has("rev-parse"):
			if inv.After("-C") == wtUnpushed {
				inv.Printf("unpushedsha\n")
			} else {
				inv.Printf("pushedsha\n")
			}
			return 0
		case inv.Has("for-each-ref"):
			if inv.After("--contains") == "pushedsha" {
				inv.Printf("refs/remotes/origin/main\n")
			}
			return 0
		case inv.Has("worktree") && inv.Has("remove"):
			removed = append(removed, inv.Args[len(inv.Args)-1])
			return 0
		}
		return 0
	})

	// Dry run reports skips and "Would archive and remove" without removing anything.
	dry := c.Run(Opts{Check: true}, "worktree-clean", "--from", fromList)
	for _, want := range []string{
		"SKIP " + c.Checkout + ": not a finished managed worktree",
		"SKIP " + wtActive + ": not a finished managed worktree",
		"SKIP " + wtDirty + ": dirty",
		"SKIP " + wtUnpushed + ": local head not reachable from a remote-tracking ref",
		"Would archive and remove " + wtClean,
	} {
		if !strings.Contains(dry.Stdout, want) {
			t.Errorf("dry run missing %q in:\n%s", want, dry.Stdout)
		}
	}
	if hasSymlink && !strings.Contains(dry.Stdout, "depends on it; relocate the shared input first") {
		t.Errorf("dry run should skip wtLinked with inbound symlink:\n%s", dry.Stdout)
	}
	if len(removed) != 0 {
		t.Fatalf("dry run removed worktrees: %v", removed)
	}

	// --apply archives small allowed files and invokes git worktree remove.
	applied := c.Run(Opts{Check: true}, "worktree-clean", "--apply", wtClean)
	if !strings.Contains(applied.Stdout, "Removed "+wtClean) {
		t.Fatalf("apply stdout: %s", applied.Stdout)
	}
	if len(removed) != 1 || removed[0] != wtClean {
		t.Fatalf("removed = %v, want [%s]", removed, wtClean)
	}
	archDir := c.DataPath("archive", filepath.Base(wtClean))
	if got := c.ReadFile(filepath.Join(archDir, "run.log")); got != "ok log\n" {
		t.Fatalf("archived run.log = %q", got)
	}
	if got := c.ReadFile(filepath.Join(archDir, "sub", "report.json")); got != `{"pass":true}` {
		t.Fatalf("archived report.json = %q", got)
	}
	for _, dir := range generated {
		if Exists(filepath.Join(archDir, dir)) {
			t.Fatalf("generated directory archived: %s", dir)
		}
	}
	for name, want := range map[string]string{"run.log": "passed\n", "tests-5.xml": "<testsuite/>\n"} {
		if got := c.ReadFile(filepath.Join(archDir, "certify", "head", "linux-x64", name)); got != want {
			t.Fatalf("certification evidence %s = %q, want %q", name, got, want)
		}
	}
	for _, name := range retained {
		if got := c.ReadFile(filepath.Join(archDir, name)); got != "evidence\n" {
			t.Fatalf("archived %s = %q", name, got)
		}
	}
	if Exists(filepath.Join(archDir, "binary.bin")) || Exists(filepath.Join(archDir, "huge.log")) {
		t.Fatal("ignored/oversized files should not be archived")
	}
}

func TestWorktreeCleanInboundLinkIgnoresSymlinkedSubdir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevation on Windows")
	}
	c := NewFixture(t)
	p, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	Patch(t, &P, p)
	wtTarget := filepath.Join(c.Root, "wt-target")
	wtOther := filepath.Join(c.Root, "wt-other")
	extDir := filepath.Join(c.Root, "external")
	for _, d := range []string{wtTarget, filepath.Join(wtOther, "sub"), extDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	targetFile := filepath.Join(wtTarget, "data.txt")
	c.WriteFile(targetFile, "ok")
	if err := os.Symlink(targetFile, filepath.Join(extDir, "inbound.txt")); err != nil {
		t.Fatal(err)
	}
	// Symlinked directory at child depth (wtOther/sub/linkdir -> extDir) must not be traversed.
	if err := os.Symlink(extDir, filepath.Join(wtOther, "sub", "linkdir")); err != nil {
		t.Fatal(err)
	}
	if got := wtCleanInboundLink(wtTarget, []string{wtOther}); got != "" {
		t.Fatalf("wtCleanInboundLink traversed symlinked child directory: %q", got)
	}
}

func TestLoopsHeadlineAndCollectCycle(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.Checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	c.WriteJSON(c.DataPath("train.json"), []state.TrainEntry{
		{PR: 10, Worktree: filepath.Join(c.Root, "wt-10"), Stage: "blocked"},
		{PR: 11, Worktree: filepath.Join(c.Root, "wt-11"), Stage: "ready"},
		{PR: 12, Worktree: filepath.Join(c.Root, "wt-12"), Stage: "merged"},
	})
	if err := state.Save(c.DataPath("state.json"), &state.State{
		Runners: &state.RunnerUsage{
			Running: map[string]float64{"Linux": 3},
			Waiting: map[string]float64{"Linux": 1.5},
		},
	}); err != nil {
		t.Fatal(err)
	}

	c.Handle("gh", func(inv *Invocation) int {
		switch {
		case inv.Prefix("pr", "list") && inv.After("--state") == "merged":
			inv.Printf(`[{"number":1},{"number":2}]`)
			return 0
		case inv.Prefix("api", "graphql"):
			inv.Printf(`{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[{"pullRequest":{"number":11}}]}}}}}`)
			return 0
		}
		return 0
	})

	p, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	Patch(t, &P, p)
	Patch(t, &app, &App{
		Stdin: strings.NewReader(""), Stdout: os.Stdout, Stderr: os.Stderr,
		Environ: c.Env, Runner: c.Runner, Clock: c.Clock, Executable: "pr-coord",
	})
	if err := loopsHeadline(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"2 PRs merged since ",
		"merge queue: #11",
		"landing train: 2 PRs (1 blocked: #10)",
		"runners 3 running / 1.5 waiting",
	} {
		if !strings.Contains(s.Headline, want) {
			t.Fatalf("headline %q missing %q", s.Headline, want)
		}
	}
}

func TestLoopsPriorityAndSuperviseOneAndCollectOnce(t *testing.T) {
	c := NewFixture(t)
	c.WriteConfig(strings.Replace(c.ReadFile(c.Config), "[landing]\n", "[landing]\nrequired_checks = [\"unit\"]\n", 1))
	if err := os.MkdirAll(c.Checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	Patch(t, &P, p)
	Patch(t, &app, &App{
		Stdin: strings.NewReader(""), Stdout: os.Stdout, Stderr: os.Stderr,
		Environ: c.Env, Runner: c.Runner, Clock: c.Clock, Executable: "pr-coord",
	})

	var dequeued, jumped bool
	c.Handle("gh", func(inv *Invocation) int {
		args := strings.Join(inv.Args, " ")
		switch {
		case inv.Prefix("api", "graphql") && strings.Contains(args, "dequeuePullRequest"):
			dequeued = true
			inv.Printf(`{"data":{"dequeuePullRequest":{"clientMutationId":"1"}}}`)
			return 0
		case inv.Prefix("api", "graphql") && strings.Contains(args, "enqueuePullRequest"):
			jumped = true
			inv.Printf(`{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"position":1}}}}`)
			return 0
		case inv.Prefix("api", "graphql") && strings.Contains(args, "pullRequest(number:20)"):
			if strings.Contains(args, "statusCheckRollup") {
				inv.Printf(`{"data":{"repository":{"pullRequest":{"headRefOid":"sha200000000","commits":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"nodes":[]}}}}]}}}}}`)
				return 0
			}
			inv.Printf(`{"data":{"repository":{"pullRequest":{
				"id":"PR_20","number":20,"state":"OPEN","isDraft":false,"headRefOid":"sha200000000","baseRefName":"trunk","headRefName":"prio",
				"isCrossRepository":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED",
				"author":{"login":"collab"},
				"labels":{"nodes":[{"name":"priority"}]},
				"mergeQueueEntry":{"state":"QUEUED","position":3},
				"reviewThreads":{"nodes":[]}
			}}}}`)
			return 0
		case inv.Prefix("api", "graphql") && strings.Contains(args, "pullRequest(number:21)"):
			if strings.Contains(args, "timelineItems") {
				inv.Printf(`{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[{"__typename":"RemovedFromMergeQueueEvent","reason":"failed_checks","createdAt":"2026-01-02T10:00:00Z"}]}}}}}`)
				return 0
			}
			inv.Printf(`{"data":{"repository":{"pullRequest":{
				"id":"PR_21","number":21,"state":"OPEN","isDraft":false,"headRefOid":"sha210000000","baseRefName":"trunk","headRefName":"mine",
				"isCrossRepository":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED",
				"author":{"login":"owner"},
				"labels":{"nodes":[]},
				"reviewThreads":{"nodes":[]}
			}}}}`)
			return 0
		case inv.Prefix("api", "graphql") && strings.Contains(args, "pullRequest(number:22)"):
			inv.Printf(`{"data":{"repository":{"pullRequest":{
				"id":"PR_22","number":22,"state":"OPEN","isDraft":false,"headRefOid":"sha220000000","baseRefName":"trunk","headRefName":"prio-wait",
				"isCrossRepository":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"APPROVED",
				"author":{"login":"collab"},
				"labels":{"nodes":[{"name":"priority"}]},
				"reviewThreads":{"nodes":[]}
			}}}}`)
			return 0
		case inv.Prefix("pr", "checks", "20"):
			inv.Printf(`[{"bucket":"pass","name":"unit","workflow":"CI","link":"https://example.test/1"}]`)
			return 0
		case inv.Prefix("api") && strings.Contains(args, "stacks?pull_request="):
			inv.Printf("HTTP/2 200\r\n\r\n[]")
			return 0
		}
		return 0
	})

	// Priority PR #20 at queue position 3 jumps to front of queue.
	if err := loopsSuperviseOne(context.Background(), 20, map[int]bool{}); err != nil {
		t.Fatal(err)
	}
	if !dequeued || !jumped {
		t.Fatalf("expected priority jump: dequeued=%v jumped=%v", dequeued, jumped)
	}
	if !Exists(c.DataPath("locks", "jumped-20-sha200000")) {
		t.Fatal("expected jumped marker file")
	}

	// Owner PR #21 removed for failed_checks is marked fixing.
	if err := loopsSuperviseOne(context.Background(), 21, map[int]bool{}); err != nil {
		t.Fatal(err)
	}
	// Priority PR #22 without auto-merge/queue/land-asap is marked waiting.
	if err := loopsSuperviseOne(context.Background(), 22, map[int]bool{}); err != nil {
		t.Fatal(err)
	}
	s, err := state.Load(c.DataPath("state.json"))
	if err != nil {
		t.Fatal(err)
	}
	stages := map[int]string{}
	for _, pr := range s.PRs {
		stages[pr.Number] = pr.Stage
	}
	if stages[20] != "queued" || stages[21] != "fixing" || stages[22] != "waiting" {
		t.Fatalf("unexpected supervised stages: %+v", stages)
	}
}

func TestTrainCLIListRemoveAndSettleParked(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.DataPath("locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	c.WriteJSON(c.DataPath("train.json"), []state.TrainEntry{
		{PR: 30, Worktree: filepath.Join(c.Root, "wt-30"), Stage: "blocked"},
		{PR: 31, Worktree: filepath.Join(c.Root, "wt-31"), Stage: trainWaitingCapacity},
		{PR: 32, Worktree: filepath.Join(c.Root, "wt-32"), Stage: "ready"},
	})

	list := c.Command("train", "list")
	if len(splitLines(list.Stdout)) != 3 || !strings.Contains(list.Stdout, `"pr":30`) {
		t.Fatalf("train list stdout: %q", list.Stdout)
	}

	rm := c.Command("train", "remove", "32")
	if !strings.Contains(rm.Stdout, "#32 removed from the landing train") {
		t.Fatalf("train remove stdout: %q", rm.Stdout)
	}
	rows := readJSONFile[[]state.TrainEntry](t, c.DataPath("train.json"))
	if len(rows) != 2 {
		t.Fatalf("train rows after remove = %+v", rows)
	}

	// Usage validation for train CLI.
	if r := c.Run(Opts{}, "train", "remove"); r.Code == 0 {
		t.Fatal("train remove without PR should fail")
	}
	if r := c.Run(Opts{}, "train", "bogus"); r.Code == 0 {
		t.Fatal("unknown train subcommand should fail")
	}

	// trainPRStatesImpl + trainSettleParked settles blocked/waiting PRs merged or closed outside the train.
	p, err := NewProject(c.Project, ProjectOpts{ConfigFile: c.Config, DataDir: c.Data, ReadConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	Patch(t, &P, p)
	Patch(t, &app, &App{
		Stdin: strings.NewReader(""), Stdout: os.Stdout, Stderr: os.Stderr,
		Environ: c.Env, Runner: c.Runner, Clock: c.Clock, Executable: "pr-coord",
	})
	c.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("api", "graphql") {
			inv.Printf(`{"data":{"repository":{"p30":{"state":"MERGED"},"p31":{"state":"CLOSED"}}}}`)
			return 0
		}
		return 1
	})
	if err := trainSettleParked(context.Background(), map[int]chan struct{}{}); err != nil {
		t.Fatal(err)
	}
	settled := readJSONFile[[]state.TrainEntry](t, c.DataPath("train.json"))
	got := map[int]string{}
	for _, r := range settled {
		got[r.PR] = r.Stage
	}
	if got[30] != "merged" || got[31] != "closed" {
		t.Fatalf("settled stages = %+v", got)
	}
}
