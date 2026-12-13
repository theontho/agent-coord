package main

// Landing train tests (ProjectCLI in test_coordinator.py).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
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
	c.AppendConfig("\npr_checks_ready = [\"checks-ready\"]\n")
	// The gate passes when the required check passed.
	c.Handle("checks-ready", func(inv *Invocation) int {
		var rows []map[string]any
		json.Unmarshal([]byte(inv.Input()), &rows)
		for _, r := range rows {
			if r["bucket"] == "pass" && r["name"] == "required" {
				return 0
			}
		}
		return 1
	})
	head := strings.Repeat("a", 40)
	pr := landingReviewRow(head).Set("mergeStateStatus", "UNSTABLE")
	cases := asList(Must(c.ReadFile(filepath.Join(toolDir(), "fixtures", "hosted-fallback-rollup.json"))))
	merge := filepath.Join(c.Root, "merge")
	var scenario *Map
	c.Handle("gh", func(inv *Invocation) int {
		args := inv.Args[1:]
		switch {
		case args[0] == "api" && strings.HasSuffix(args[len(args)-1], "/stacks?pull_request=7"):
			inv.Printf("HTTP/2 200 OK\n\n[]\n")
		case inv.Prefix("api", "graphql"):
			var data *Map
			if strings.Contains(args[3], "pullRequest(number:7)") {
				data = NewMap("pullRequest", pr)
			} else {
				if !strings.Contains(args[3], `object(oid:"`+head+`")`) {
					t.Errorf("unexpected query %v", args)
				}
				pages := scenario.List("pages")
				page := 0
				if strings.Contains(args[3], `after:"next"`) {
					page = 1
				}
				more := page+1 < len(pages)
				var cursor any
				if more {
					cursor = "next"
				}
				oid := head
				if Truthy(scenario.Get("wrong_head")) {
					oid = strings.Repeat("b", 40)
				}
				data = NewMap("object", NewMap("oid", oid, "statusCheckRollup", NewMap("contexts", NewMap(
					"nodes", pages[page], "pageInfo", NewMap("hasNextPage", more, "endCursor", cursor)))))
			}
			inv.Printf("%s\n", JSONCompact(NewMap("data", NewMap("repository", data))))
		case inv.Prefix("pr", "checks"):
			inv.Printf("%s\n", JSONCompact([]any{NewMap("name", "required", "bucket", scenario.GetOr("gate", "pass"))}))
		case inv.Prefix("pr", "merge"):
			os.WriteFile(merge, []byte(inv.After("--match-head-commit")), 0o644)
		default:
			t.Errorf("unexpected fake gh invocation: %v", args)
			return 1
		}
		return 0
	})
	landingInProcess(c)
	for _, tc := range cases {
		name := IdxStr(tc, "name")
		Unlink(merge)
		scenario = tc.(*Map)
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

func TestIssue43RetryRefreshesOnlyWhenMainFixedTheFailure(t *testing.T) {
	c := NewFixture(t)
	// Trunk's first-parent history, newest first: the fix on main, main
	// after the PR forked (still red), and the PR's merge-base.
	tip, first, fork := strings.Repeat("3", 40), strings.Repeat("2", 40), strings.Repeat("1", 40)
	trunk := []string{tip, first, fork}
	head := strings.Repeat("4", 40)
	c.Handle("git", func(inv *Invocation) int {
		args := inv.Args[1:]
		switch {
		case inv.Prefix("rev-parse", "origin/trunk"):
			inv.Printf("%s\n", tip)
		case inv.Prefix("merge-base", "origin/trunk", head):
			inv.Printf("%s\n", fork)
		case inv.Prefix("rev-list", "--first-parent"):
			from, stop := args[3], ""
			if len(args) > 4 {
				stop = strings.TrimPrefix(args[4], "^")
			}
			if start := slices.Index(trunk, from); start >= 0 {
				for _, sha := range trunk[start:] {
					if sha == stop {
						break
					}
					inv.Printf("%s\n", sha)
				}
			}
		default:
			t.Errorf("unexpected git %v", args)
			return 1
		}
		return 0
	})
	var history *Map
	shaRe := regexp.MustCompile(`commits/([0-9a-f]+)/check-runs`)
	c.Handle("gh", func(inv *Invocation) int {
		for _, a := range inv.Args {
			if m := shaRe.FindStringSubmatch(a); m != nil && history.Has(m[1]) {
				inv.Printf("%s\n", JSONCompact([]any{NewMap("check_runs", history.Get(m[1]))}))
				return 0
			}
		}
		return 1
	})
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
	run := func(h *Map, rows []any, stacked bool) (bool, []any) {
		history = h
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

func TestQueueRebuildRetryWaitsForHoldAndNeverUsesADifferentHead(t *testing.T) {
	c := NewFixture(t)
	state := filepath.Join(c.Root, "enqueue")
	var head string
	c.Handle("gh", func(inv *Invocation) int {
		args := inv.Args[1:]
		var data any
		switch {
		case inv.Prefix("pr", "view"):
			st := "OPEN"
			if Exists(state) {
				st = "MERGED"
			}
			data = NewMap("state", st, "headRefOid", head)
		case args[0] == "api" && strings.HasSuffix(args[len(args)-1], "/stacks?pull_request=7"):
			inv.Printf("HTTP/2 200 OK\n\n")
			data = []any{}
		case inv.Prefix("api", "graphql"):
			pull := NewMap("mergeQueueEntry", nil, "isDraft", false, "baseRefName", "trunk",
				"state", "OPEN", "author", NewMap("login", "owner"), "isCrossRepository", false,
				"labels", NewMap("nodes", []any{}, "pageInfo", NewMap("hasNextPage", false)),
				"reviewThreads", NewMap("nodes", []any{}, "pageInfo", NewMap("hasNextPage", false)),
				"mergeable", "MERGEABLE", "mergeStateStatus", "CLEAN", "reviewDecision", nil,
				"timelineItems", NewMap("nodes", []any{NewMap("reason", "failed_checks", "createdAt", "2026-01-01T00:00:00Z")}),
				"headRefOid", head)
			data = NewMap("data", NewMap("repository", NewMap("pullRequest", pull)))
		case inv.Prefix("run", "list"):
			data = []any{NewMap("databaseId", 10, "headBranch", "gh-readonly-queue/trunk/pr-7-a")}
		case inv.Prefix("run", "view"):
			data = NewMap("jobs", []any{NewMap("name", "test", "conclusion", "cancelled")})
		case inv.Prefix("pr", "checks"):
			data = []any{NewMap("name", "required", "bucket", "pass")}
		case inv.Prefix("pr", "merge"):
			os.WriteFile(state, []byte(inv.After("--match-head-commit")), 0o644)
			data = NewMap()
		default:
			t.Errorf("unexpected fake gh invocation: %v", args)
			return 1
		}
		inv.Printf("%s\n", JSONCompact(data))
		return 0
	})
	for _, head = range []string{"expected", "changed"} {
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
