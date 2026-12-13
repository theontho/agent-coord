//go:build integration

package main

// Landing and train flows against real Git: merges of generated files,
// conflict aborts, never pushing an enqueued head, and the finish-draft to
// train handoff with a separate `train run` process.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// landingCreateGit makes the remote, checkout and feature branch.
func landingCreateGit(c *Fixture, name, branch string) (string, string) {
	c.T.Helper()
	return c.CreateGit(name, branch)
}

// landingGit runs git in the checkout.
func landingGit(c *Fixture, args ...string) string {
	c.T.Helper()
	return c.Git(c.Checkout, args...)
}

// landingRefresh runs train.refresh(7, checkout, "feature") in-process
// against the real checkout; sub-commands run the built binary.
func landingRefresh(c *Fixture) string {
	c.T.Helper()
	landingInProcess(c)
	app.Executable = prCoordBinary(c.T)
	defer landingStubGuard(c.T)
	result, err := trainRefresh(context.Background(), 7, c.Checkout, "feature", nil, "")
	if err != nil {
		c.T.Fatal(err)
	}
	return result.String()
}

func Test47FinishDraftHandsCapacityWaitToTrainAndLaterAdmits(t *testing.T) {
	c := NewIntegrationFixture(t)
	_, head := landingCreateGit(c, "", "")
	landingGit(c, "switch", "trunk")
	cert := filepath.Join(c.Root, "wt-cert7")
	landingGit(c, "worktree", "add", cert, "feature")
	capacity := landingDraftConfig(c, "", "", false)
	state := landingFakeDraft(c, head, landingDraftOpts{Statuses: landingStatuses(
		"local-ci/generic", "success",
		"local-ci/macos", "success",
		"local-ci/generic", "failure", // superseded
	)})
	result := landingRun(c, Opts{Check: true, Timeout: 30 * time.Second}, "finish-draft", "7")
	if !strings.Contains(result.Stdout, "You can stop now") {
		t.Fatalf("stdout: %s", result.Stdout)
	}
	if Exists(state) {
		t.Fatal("PR was marked ready without capacity")
	}
	marker := c.DataPath("ready-admission.json")
	if Exists(marker) {
		t.Fatal("admission marker written without readiness")
	}
	train := c.DataPath("train.json")
	rows := asList(c.ReadJSON(train))
	if len(rows) != 1 {
		t.Fatalf("train %v", rows)
	}
	waiting := rows[0].(*Map)
	if waiting.Get("stage") != "waiting-capacity" || waiting.Get("head") != head {
		t.Fatalf("entry %s", JSONCompact(waiting))
	}
	// Training never uses the certification worktree, even as the sole holder.
	if waiting.Get("worktree") != filepath.Join(c.Root, "wt-pr7") {
		t.Fatalf("worktree %v", waiting.Get("worktree"))
	}
	t.Log("skipped: dashboard page assertions (needs dashboard, another group's module)")

	c.WriteFile(capacity, "")
	worker := c.Background("train", "run")
	c.WaitUntil(func() bool {
		return Idx(c.ReadJSON(train), 0, "stage") != "waiting-capacity"
	})
	if worker.Exited() {
		_, out, errText, _ := worker.Wait(0)
		landingSkipIfStub(t, out+errText)
		t.Fatalf("train exited: %s %s", out, errText)
	}
	if !Exists(state) {
		out, errText := worker.Output()
		landingSkipIfStub(t, out+errText)
		t.Fatal("train did not admit the PR")
	}
	if IdxStr(c.ReadJSON(marker), "head") != head {
		t.Fatal("admission marker head")
	}
	// Let the stopped train's last subprocess finish before the temporary
	// directory is removed.
	worker.Terminate()
	worker.Wait(15 * time.Second)
	time.Sleep(500 * time.Millisecond)
}

func Test1632MergeableBehindOnlyRefreshesForGeneratedOverlap(t *testing.T) {
	c := NewIntegrationFixture(t)
	landingCreateGit(c, "", "")
	common := landingGit(c, "rev-parse", "HEAD^")
	landingGit(c, "switch", "-c", "clean-base", common)
	c.WriteFile(filepath.Join(c.Checkout, "separate.txt"), "unrelated")
	landingGit(c, "add", "separate.txt")
	landingGit(c, "commit", "-m", "unrelated main advancement")
	cleanBase := landingGit(c, "rev-parse", "HEAD")
	c.WriteFile(filepath.Join(c.Checkout, "generated.txt"), "changed on branch")
	landingGit(c, "commit", "-am", "identical generated change on base")
	overlapBase := landingGit(c, "rev-parse", "HEAD")
	feature := landingGit(c, "rev-parse", "feature")
	landingInProcess(c)
	var got []any
	for _, base := range []string{cleanBase, overlapBase} {
		conflicts, overlap, err := trainRefreshRequirements(context.Background(), P.Checkout, base, feature)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, []any{ToAny(conflicts), ToAny(overlap)})
	}
	AssertEqualJSON(t, got, Must(`[[[], []], [[], ["generated.txt"]]]`))
}

func TestTrainNeverPushesEnqueuedHeadOrDiscardsUnpushedMerge(t *testing.T) {
	c := NewIntegrationFixture(t)
	remote, head := landingCreateGit(c, "", "")
	landingFakeReview(c, head, true)
	if got := landingRefresh(c); got != "queued" {
		t.Fatalf("refresh %s", got)
	}
	merged := landingGit(c, "rev-parse", "HEAD")
	if merged == head || c.Git(c.Root, "--git-dir", remote, "rev-parse", "feature") != head {
		t.Fatal("queued head was pushed or not merged locally")
	}
	landingFakeReview(c, head, false)
	if got := landingRefresh(c); got != "pushed" {
		t.Fatalf("refresh %s", got)
	}
	if c.Git(c.Root, "--git-dir", remote, "rev-parse", "feature") != merged {
		t.Fatal("unpushed merge was discarded")
	}
	if Exists(filepath.Join(c.Checkout, "generated.txt")) {
		t.Fatal("generated file resurrected")
	}
}

func TestBusyRemoteQuickGateFallsBackWithoutSynchronizing(t *testing.T) {
	c := NewIntegrationFixture(t)
	remote, head := landingCreateGit(c, "", "")
	landingFakeReview(c, head, false)
	ran := filepath.Join(c.Root, "local-quick-gate")
	reached := filepath.Join(c.Root, "remote-admission-checked")
	config := c.ReadFile(c.Config)
	config = config[:strings.Index(config, "quick_tests")]
	c.WriteConfig(config + `
quick_host = "worker"
quick_gate = ["quick-gate", ` + jsonQuote(ran) + `]
[hosts.worker]
ssh = "worker"
rt = true
checkout = "~/src/gadgets"
rt_admission = ["agent-coord", "check", "--cores", "4", "--mem", "8G"]
[remote_tests]
prepare = ["must-not-run"]
`)
	c.Handle("quick-gate", func(inv *Invocation) int {
		os.WriteFile(inv.Args[1], nil, 0o644)
		return 0
	})
	// Only the admission check may reach the busy worker.
	c.Handle("ssh", func(inv *Invocation) int {
		if !strings.HasPrefix(inv.Args[len(inv.Args)-1], "agent-coord check ") {
			inv.Errorf("remote preparation or testing was attempted\n")
			return 1
		}
		os.WriteFile(reached, nil, 0o644)
		return 1
	})
	result := landingTry(c, "rt", "--admit-now", "worker", c.Checkout, "--", "false")
	if result.Code != 75 || !Exists(reached) || Exists(ran) {
		t.Fatalf("rt: %d %s", result.Code, result.Stderr)
	}
	Unlink(reached)
	if got := landingRefresh(c); got != "pushed" {
		for _, q := range landingQuestions(c) {
			landingSkipIfStub(t, Str(Idx(q, "question")))
		}
		t.Fatalf("refresh %s", got)
	}
	if !Exists(reached) || !Exists(ran) {
		t.Fatal("remote admission or local gate not run")
	}
	if c.Git(c.Root, "--git-dir", remote, "rev-parse", "feature") == head {
		t.Fatal("not pushed")
	}
}

func TestSourceConflictAbortsAndRoutesToCoordinator(t *testing.T) {
	c := NewIntegrationFixture(t)
	remote, head := landingCreateGit(c, "source.txt", "")
	if got := landingRefresh(c); got != "stopped" {
		t.Fatalf("refresh %s", got)
	}
	if Exists(filepath.Join(c.Checkout, ".git/MERGE_HEAD")) {
		t.Fatal("merge not aborted")
	}
	if c.Git(c.Root, "--git-dir", remote, "rev-parse", "feature") != head {
		t.Fatal("pushed")
	}
	if q := IdxStr(landingQuestions(c), 0, "question"); !strings.Contains(q, "source.txt") {
		t.Fatalf("question %s", q)
	}
}
