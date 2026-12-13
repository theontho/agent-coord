package main

// Landing train tests (ProjectCLI in test_coordinator.py).

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestTrainRetriesCancellationsOnlyNotTimeoutsOrTestFailures(t *testing.T) {
	jobs := []any{
		NewMap("name", "required", "conclusion", "failure"),
		NewMap("name", "one", "conclusion", "cancelled"),
	}
	aggregates := map[string]bool{"required": true}
	if !trainOnlyCancelledJobs(jobs, aggregates) {
		t.Fatal("cancellation with a failed aggregate gate should retry")
	}
	for _, result := range []any{"failure", "timed_out", "action_required", nil} {
		more := append(append([]any{}, jobs...), NewMap("name", "tests", "conclusion", result))
		if trainOnlyCancelledJobs(more, aggregates) {
			t.Fatalf("%v counted as cancellation-only", result)
		}
	}
}

func TestTrainWaitsForGithubToReportItsOwnPush(t *testing.T) {
	Patch(t, &trainSleep, func(float64) {})
	reported := []string{"old", "old", "pushed"}
	Patch(t, &trainPrInfo, func(n int) *Map {
		head := reported[0]
		reported = reported[1:]
		return NewMap("headRefOid", head)
	})
	if got := trainSettledHead(7, "pushed", 5, 30); got != "pushed" {
		t.Fatalf("got %s", got)
	}
	Patch(t, &trainPrInfo, func(n int) *Map { return NewMap("headRefOid", "someone-else") })
	if got := trainSettledHead(7, "pushed", 5, 30); got != "someone-else" {
		t.Fatalf("got %s", got)
	}
}

func TestTrainSettledHeadRetriesAFailedPrRead(t *testing.T) {
	Patch(t, &trainSleep, func(float64) {})
	reported := []*Map{nil, NewMap("headRefOid", "pushed")}
	Patch(t, &trainPrInfo, func(n int) *Map {
		info := reported[0]
		reported = reported[1:]
		return info
	})
	if got := trainSettledHead(7, "pushed", 5, 30); got != "pushed" {
		t.Fatalf("got %s", got)
	}
	Patch(t, &trainPrInfo, func(n int) *Map { return nil })
	landingAssertRaises(t, "RuntimeError", "could not read PR state", func() { trainSettledHead(7, "pushed", 5, 30) })
}

func TestTrainStopsAfterTwoIdenticalFailuresAcrossHandoffs(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	var calls, asked []string
	Patch(t, &trainLand, func(entry *Map) {
		calls = append(calls, entry.Str("head"))
		if entry.Get("head") == "old" {
			panic(CalledProcessError(&Proc{Args: []string{"gh", "pr", "diff"}, Code: 1}))
		}
	})
	Patch(t, &trainNeedAgent, func(n int, why string) { asked = append(asked, why) })
	Patch(t, &trainSh, func([]string, string, float64) (int, string) { return 0, "" })
	Patch(t, &trainSleep, func(float64) {})
	head := "old"
	Patch(t, &trainPrInfo, func(n int) *Map { return NewMap("headRefOid", head) })
	entry := NewMap("pr", 7, "worktree", "wt")
	trainLandSafely(entry, 1, 120)
	trainLandSafely(entry, 1, 120)
	trainLandSafely(entry, 3, 120)
	if !reflect.DeepEqual(calls, []string{"old", "old"}) {
		t.Fatalf("calls %v", calls)
	}
	last := asked[len(asked)-1]
	if !strings.Contains(last, "third identical attempt refused") {
		t.Fatalf("asked %v", asked)
	}
	logs, _ := filepath.Glob(c.DataPath("logs", "retry-train-land-*.log"))
	sort.Strings(logs)
	if len(logs) != 2 {
		t.Fatalf("logs %v", logs)
	}
	for _, log := range logs {
		if !strings.Contains(last, log) {
			t.Fatalf("%s not in %s", log, last)
		}
	}
	head = "new"
	trainLandSafely(entry, 3, 120)
	if calls[len(calls)-1] != "new" {
		t.Fatalf("calls %v", calls)
	}
}

func landingReviewRow(head string) *Map {
	return NewMap(
		"state", "OPEN",
		"isDraft", false,
		"headRefOid", head,
		"baseRefName", "trunk",
		"author", NewMap("login", "owner"),
		"isCrossRepository", false,
		"labels", NewMap("nodes", []any{}, "pageInfo", NewMap("hasNextPage", false)),
		"reviewThreads", NewMap("nodes", []any{}, "pageInfo", NewMap("hasNextPage", false)),
		"reviewDecision", nil,
		"mergeQueueEntry", nil,
		"mergeable", "MERGEABLE",
		"mergeStateStatus", "CLEAN",
	)
}

func TestTrainRechecksTransientEnqueueRejectionAndParksAfterTwo(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	head := strings.Repeat("a", 40)
	row := landingReviewRow(head)
	var reads []*Map // landing.review side effects; empty means return row
	var checks []bool
	checksReturn := false
	checkCalls, merges, delays := 0, 0, 0
	Patch(t, &stackGh, func(o RunOpts, args ...string) *Proc { return &Proc{Stdout: "HTTP/2 200 OK\n\n[]"} })
	Patch(t, &landingGh, func(o RunOpts, args ...string) *Proc {
		switch {
		case len(args) > 1 && args[0] == "api" && args[1] == "graphql":
			current := row
			if len(reads) > 0 {
				current, reads = reads[0], reads[1:]
			}
			return &Proc{Stdout: JSONCompact(NewMap("data", NewMap("repository", NewMap("pullRequest", current))))}
		case len(args) > 1 && args[0] == "pr" && args[1] == "checks":
			checkCalls++
			ready := checksReturn
			if len(checks) > 0 {
				ready, checks = checks[0], checks[1:]
			}
			if ready {
				return &Proc{Stdout: `[{"name": "required", "bucket": "pass"}]`}
			}
			return &Proc{Stdout: `[]`}
		case len(args) > 1 && args[0] == "pr" && args[1] == "merge":
			merges++
			return &Proc{}
		}
		t.Fatalf("unexpected gh %v", args)
		return nil
	})
	Patch(t, &trainReview, func(n int) *Map { return row })
	Patch(t, &trainSh, func([]string, string, float64) (int, string) { return 0, "" })
	Patch(t, &trainSleep, func(float64) { delays++ })

	checks = []bool{false, true}
	if !trainEnqueueChecked(7, head, nil) {
		t.Fatal("transient rejection was not rechecked")
	}
	if merges != 1 || delays != 1 {
		t.Fatalf("merges %d delays %d", merges, delays)
	}
	checks, checksReturn = nil, false
	landingAssertRaises(t, "RuntimeError", "third identical attempt refused", func() { trainEnqueueChecked(8, head, nil) })
	before := checkCalls
	landingAssertRaises(t, "RuntimeError", "Previous logs:", func() { trainEnqueueChecked(8, head, nil) })
	if checkCalls != before {
		t.Fatal("refused attempt still read checks")
	}
	checks = []bool{false, true}
	// enqueue_result reads the review twice per attempt; only the attempt's
	// first read matters once the gate rejects.
	reads = []*Map{row, row.Copy().Set("headRefOid", strings.Repeat("b", 40))}
	if trainEnqueueChecked(9, head, nil) {
		t.Fatal("enqueued a changed head")
	}
	if merges != 1 {
		t.Fatalf("merges %d", merges)
	}
}

func TestIssue37UnstableHeadNeedsAPassingGateAndOnlyLocalFailures(t *testing.T) {
	c := NewFixture(t)
	if err := os.MkdirAll(c.Checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	c.AppendConfig("\npr_checks_ready = [\"python3\", \"-c\", " +
		"\"import json,sys; raise SystemExit(not any(r['bucket'] == 'pass' " +
		"and r['name'] == 'required' for r in json.load(sys.stdin)))\"]\n")
	head := strings.Repeat("a", 40)
	pr := landingReviewRow(head).Set("mergeStateStatus", "UNSTABLE")
	cases := asList(Must(c.ReadFile(filepath.Join(toolDir(), "fixtures", "hosted-fallback-rollup.json"))))
	merge := filepath.Join(c.Root, "merge")
	scenario := filepath.Join(c.Root, "scenario.json")
	c.WriteJSON(filepath.Join(c.Root, "pr.json"), pr)
	c.FakeGh("")
	c.WriteExecutable(filepath.Join(c.Root, "gh"), `#!/usr/bin/env python3
import json, sys
from pathlib import Path
root = Path(__file__).parent
head = "`+head+`"
args = sys.argv[1:]
case = json.loads((root / "scenario.json").read_text())
if args[0] == "api" and args[-1].endswith("/stacks?pull_request=7"):
    print("HTTP/2 200 OK\n\n[]")
elif args[:2] == ["api", "graphql"]:
    if "pullRequest(number:7)" in args[3]:
        data = {"pullRequest": json.loads((root / "pr.json").read_text())}
    else:
        assert 'object(oid:"' + head + '")' in args[3], args
        page = 1 if 'after:"next"' in args[3] else 0
        more = page + 1 < len(case["pages"])
        data = {"object": {"oid": "b" * 40 if case.get("wrong_head") else head,
            "statusCheckRollup": {"contexts": {"nodes": case["pages"][page],
                "pageInfo": {"hasNextPage": more, "endCursor": "next" if more else None}}}}}
    print(json.dumps({"data": {"repository": data}}))
elif args[:2] == ["pr", "checks"]:
    print(json.dumps([{"name": "required", "bucket": case.get("gate", "pass")}]))
elif args[:2] == ["pr", "merge"]:
    (root / "merge").write_text(args[args.index("--match-head-commit") + 1])
else:
    raise SystemExit(f"unexpected fake gh invocation: {args}")
`)
	landingInProcess(c)
	for _, tc := range cases {
		name := IdxStr(tc, "name")
		Unlink(merge)
		c.WriteJSON(scenario, tc)
		outcome, _, _ := landingEnqueueResult(7, head, false, nil)
		if Truthy(tc.(*Map).Get("enqueue")) {
			if outcome != EnqueueQueued || c.ReadFile(merge) != head {
				t.Fatalf("%s: %v", name, outcome)
			}
		} else if outcome == EnqueueQueued || Exists(merge) {
			t.Fatalf("%s: enqueued", name)
		}
	}
}

func Test1632MergeableBehindOnlyRefreshesForGeneratedOverlap(t *testing.T) {
	c := NewFixture(t)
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
		conflicts, overlap := trainRefreshRequirements(P.Checkout, base, feature)
		got = append(got, []any{ToAny(conflicts), ToAny(overlap)})
	}
	AssertEqualJSON(t, got, Must(`[[[], []], [[], ["generated.txt"]]]`))
}

func TestIssue43RetryRefreshesOnlyWhenMainFixedTheFailure(t *testing.T) {
	c := NewFixture(t)
	landingCreateGit(c, "", "")
	landingGit(c, "switch", "trunk")
	fork := landingGit(c, "merge-base", "trunk", "feature")
	first := landingGit(c, "rev-parse", "trunk") // main after the fork, before the fix
	landingGit(c, "commit", "--allow-empty", "-m", "fix the red test on main")
	landingGit(c, "push", "origin", "trunk")
	tip := landingGit(c, "rev-parse", "HEAD")
	head := landingGit(c, "rev-parse", "feature")
	historyFile := filepath.Join(c.Root, "main-history.json")
	c.FakeGh("")
	c.WriteExecutable(filepath.Join(c.Root, "gh"), "#!/usr/bin/env python3\nimport json, re, sys\n"+
		"history = json.load(open("+jsonQuote(historyFile)+"))\n"+
		"path = next((a for a in sys.argv if '/check-runs' in a), '')\n"+
		"sha = re.search(r'commits/([0-9a-f]+)/check-runs', path)\n"+
		"if not sha or sha[1] not in history:\n"+
		"    sys.exit(1)\n"+
		"print(json.dumps([{'check_runs': history[sha[1]]}]))\n")
	landingInProcess(c)
	rows := []any{
		NewMap("name", "required", "bucket", "fail"),
		NewMap("name", "unit", "bucket", "fail"),
		NewMap("name", "lint", "bucket", "pass"),
	}
	var calls []any
	Patch(t, &trainStatus, func(n int, stage, note string) { calls = append(calls, []any{"status", stage}) })
	Patch(t, &trainRefreshToDraft, func(n int, wt, branch, h string, active func() bool) {
		calls = append(calls, []any{"refresh", n, branch, h})
	})
	run := func(history *Map, rows []any, stacked bool) (bool, []any) {
		c.WriteJSON(historyFile, history)
		calls = nil
		handled := trainRefreshIfMainFixed(7, "wt", "feature", head, rows, stacked, trainAlways)
		return handled, calls
	}
	runs := func(conclusion any, status string, names ...string) []any {
		out := []any{}
		for _, name := range names {
			out = append(out, NewMap("name", name, "status", status, "conclusion", conclusion))
		}
		return out
	}
	red := runs("failure", "completed", "required", "unit")
	green := runs("success", "completed", "required", "unit")
	// Main was red at the PR's merge-base and is green now: refresh with main.
	handled, got := run(NewMap(fork, red, first, red, tip, green), rows, false)
	if !handled {
		t.Fatal("not handled")
	}
	AssertEqualJSON(t, got[0], []any{"status", "fixing"})
	AssertEqualJSON(t, got[len(got)-1], []any{"refresh", 7, "feature", head})
	// A pending main tip falls back to the latest completed main commit.
	pending := runs(nil, "in_progress", "required", "unit")
	if handled, _ := run(NewMap(fork, red, first, green, tip, pending), rows, false); !handled {
		t.Fatal("pending tip not handled")
	}
	none := func(history *Map, rows []any, stacked bool) {
		t.Helper()
		handled, got := run(history, rows, stacked)
		if handled || len(got) != 0 {
			t.Fatalf("handled %v calls %v", handled, got)
		}
	}
	// Stacked PRs are never refreshed by the train.
	none(NewMap(fork, red, tip, green), rows, true)
	// The checks passed on main at the merge-base: a real PR failure, recheck.
	none(NewMap(fork, green, tip, green), rows, false)
	// Main is still red for one of the checks: recheck, do not refresh.
	stillRed := append(runs("success", "completed", "required"), runs("failure", "completed", "unit")...)
	none(NewMap(fork, red, tip, stillRed), rows, false)
	// A failing check main never ran is not main's failure.
	extra := append(append([]any{}, rows...), NewMap("name", "extra", "bucket", "fail"))
	none(NewMap(fork, red, tip, green), extra, false)
	// Unreadable main history never refreshes.
	none(NewMap(tip, green), rows, false)
}

func TestTrainNeverPushesEnqueuedHeadOrDiscardsUnpushedMerge(t *testing.T) {
	c := NewFixture(t)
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
	if got := landingRefresh(c); got != "True" {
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
	c := NewFixture(t)
	remote, head := landingCreateGit(c, "", "")
	landingFakeReview(c, head, false)
	ran := filepath.Join(c.Root, "local-quick-gate")
	reached := filepath.Join(c.Root, "remote-admission-checked")
	config := c.ReadFile(c.Config)
	config = config[:strings.Index(config, "quick_tests")]
	c.WriteConfig(config + `
quick_host = "worker"
quick_gate = ["python3", "-c", "from pathlib import Path; import sys; Path(sys.argv[1]).touch()", ` + jsonQuote(ran) + `]
[hosts.worker]
ssh = "worker"
rt = true
checkout = "~/src/gadgets"
rt_admission = ["agent-coord", "check", "--cores", "4", "--mem", "8G"]
[remote_tests]
prepare = ["must-not-run"]
`)
	c.WriteExecutable(filepath.Join(c.Root, "ssh"), `#!/usr/bin/env python3
import sys
from pathlib import Path
if not sys.argv[-1].startswith("agent-coord check "):
    raise SystemExit("remote preparation or testing was attempted")
Path(`+jsonQuote(reached)+`).touch()
raise SystemExit(1)
`)
	result := landingTry(c, "rt", "worker", c.Checkout, "--admit-now", "--", "false")
	if result.Code != 75 || !Exists(reached) || Exists(ran) {
		t.Fatalf("rt: %d %s", result.Code, result.Stderr)
	}
	Unlink(reached)
	if got := landingRefresh(c); got != "True" {
		for _, q := range landingQuestions(c) {
			landingSkipIfStub(t, PyStr(Idx(q, "question")))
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

func TestQueueRebuildRetryWaitsForHoldAndNeverUsesADifferentHead(t *testing.T) {
	c := NewFixture(t)
	state := filepath.Join(c.Root, "enqueue")
	c.FakeGh("")
	c.WriteExecutable(filepath.Join(c.Root, "gh"), `#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
kind, action, *rest = sys.argv[1:]
head = os.environ["TEST_PR_HEAD"]
p = Path(`+jsonQuote(state)+`)
if kind == "pr" and action == "view":
    data = {"state": "MERGED" if p.exists() else "OPEN", "headRefOid": head}
elif kind == "api" and sys.argv[-1].endswith("/stacks?pull_request=7"):
    print("HTTP/2 200 OK\n")
    data = []
elif kind == "api" and action == "graphql":
    pull = {"mergeQueueEntry": None, "isDraft": False, "baseRefName": "trunk",
        "state": "OPEN", "author": {"login": "owner"}, "isCrossRepository": False,
        "labels": {"nodes": [], "pageInfo": {"hasNextPage": False}},
        "reviewThreads": {"nodes": [], "pageInfo": {"hasNextPage": False}},
        "mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": None,
        "timelineItems": {"nodes": [{"reason": "failed_checks", "createdAt": "2026-01-01T00:00:00Z"}]}}
    data = {"data": {"repository": {"pullRequest": dict(pull, headRefOid=head)}}}
elif kind == "run" and action == "list":
    data = [{"databaseId": 10, "headBranch": "gh-readonly-queue/trunk/pr-7-a"}]
elif kind == "run" and action == "view":
    data = {"jobs":[{"name":"test", "conclusion":"cancelled"}]}
elif kind == "pr" and action == "checks":
    data = [{"name":"required", "bucket":"pass"}]
elif kind == "pr" and action == "merge":
    p.write_text(rest[rest.index("--match-head-commit") + 1])
    data = {}
else:
    raise SystemExit(f"unexpected fake gh invocation: {sys.argv}")
print(json.dumps(data))
`)
	for _, head := range []string{"expected", "changed"} {
		c.SetEnv("TEST_PR_HEAD", head)
		landingInProcess(c)
		hold := filepath.Join(P.Data, "locks/hold")
		WriteText(hold, "")
		Patch(t, &trainSleep, func(float64) { Unlink(hold) })
		result := trainWaitMergedOrRemoved(7, "expected", "2026-01-01T00:00:00Z", nil)
		if head == "expected" {
			if c.ReadFile(state) != "expected" || !result {
				t.Fatalf("result %v", result)
			}
			Unlink(state)
		} else {
			if Exists(state) || result {
				t.Fatalf("result %v", result)
			}
			rows := landingQuestions(c)
			if !strings.Contains(IdxStr(rows, 0, "question"), "could not safely enqueue") {
				t.Fatalf("questions %s", JSONCompact(rows))
			}
		}
	}
}

func TestSourceConflictAbortsAndRoutesToCoordinator(t *testing.T) {
	c := NewFixture(t)
	remote, head := landingCreateGit(c, "source.txt", "")
	if got := landingRefresh(c); got != "None" {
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
