package prcoord

// Landing train tests (ProjectCLI in test_coordinator.py).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestTrainRetriesCancellationsOnlyNotTimeoutsOrTestFailures(t *testing.T) {
	t.Parallel()
	jobs := []runJob{
		{Name: "required", Conclusion: "failure"},
		{Name: "one", Conclusion: "cancelled"},
	}
	aggregates := map[string]bool{"required": true}
	if !trainOnlyCancelledJobs(jobs, aggregates) {
		t.Fatal("cancellation with a failed aggregate gate should retry")
	}
	for _, result := range []string{"failure", "timed_out", "action_required", ""} {
		more := append(append([]runJob{}, jobs...), runJob{Name: "tests", Conclusion: result})
		if trainOnlyCancelledJobs(more, aggregates) {
			t.Fatalf("%v counted as cancellation-only", result)
		}
	}
}

func noSleep(context.Context, time.Duration) error { return nil }

func TestTrainWaitsForGithubToReportItsOwnPush(t *testing.T) {
	ctx := context.Background()
	Patch(t, &trainSleep, noSleep)
	reported := []string{"old", "old", "pushed"}
	Patch(t, &trainPrInfo, func(_ context.Context, n int) (*prView, error) {
		head := reported[0]
		reported = reported[1:]
		return &prView{HeadRefOid: head}, nil
	})
	if got, err := trainSettledHead(ctx, 7, "pushed", 5, 30*time.Second); err != nil || got != "pushed" {
		t.Fatalf("got %s, %v", got, err)
	}
	Patch(t, &trainPrInfo, func(context.Context, int) (*prView, error) { return &prView{HeadRefOid: "someone-else"}, nil })
	if got, err := trainSettledHead(ctx, 7, "pushed", 5, 30*time.Second); err != nil || got != "someone-else" {
		t.Fatalf("got %s, %v", got, err)
	}
}

func TestTrainSettledHeadRetriesAFailedPrRead(t *testing.T) {
	ctx := context.Background()
	Patch(t, &trainSleep, noSleep)
	reported := []*prView{nil, {HeadRefOid: "pushed"}}
	Patch(t, &trainPrInfo, func(context.Context, int) (*prView, error) {
		info := reported[0]
		reported = reported[1:]
		return info, nil
	})
	if got, err := trainSettledHead(ctx, 7, "pushed", 5, 30*time.Second); err != nil || got != "pushed" {
		t.Fatalf("got %s, %v", got, err)
	}
	Patch(t, &trainPrInfo, func(context.Context, int) (*prView, error) { return nil, nil })
	_, err := trainSettledHead(ctx, 7, "pushed", 5, 30*time.Second)
	landingAssertErr(t, err, "could not read PR state")
}

func TestTrainStopsAfterTwoIdenticalFailuresAcrossHandoffs(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	var calls, asked []string
	ctx := context.Background()
	Patch(t, &trainLand, func(_ context.Context, l *trainLanding) error {
		calls = append(calls, l.Head)
		if l.Head == "old" {
			return &ExitError{Argv: []string{"gh", "pr", "diff"}, Code: 1}
		}
		return nil
	})
	Patch(t, &trainNeedAgent, func(_ context.Context, n int, why string) error { asked = append(asked, why); return nil })
	Patch(t, &trainSh, func(context.Context, []string, string, time.Duration) (int, string, error) { return 0, "", nil })
	Patch(t, &trainSleep, noSleep)
	head := "old"
	Patch(t, &trainPrInfo, func(context.Context, int) (*prView, error) { return &prView{HeadRefOid: head}, nil })
	entry := state.TrainEntry{PR: 7, Worktree: "wt"}
	trainLandSafely(ctx, entry, 1, 120*time.Second)
	trainLandSafely(ctx, entry, 1, 120*time.Second)
	trainLandSafely(ctx, entry, 3, 120*time.Second)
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
	trainLandSafely(ctx, entry, 3, 120*time.Second)
	if calls[len(calls)-1] != "new" {
		t.Fatalf("calls %v", calls)
	}
}

func TestTrainRechecksTransientEnqueueRejectionAndParksAfterTwo(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	head := strings.Repeat("a", 40)
	row := landingOpenPR(head)
	for n := 7; n <= 9; n++ {
		landingAdmit(t, n, row)
	}
	var reads []PullRequest // landing.review side effects; empty means return row
	var checks []bool
	checksReturn := false
	checkCalls, merges, delays := 0, 0, 0
	ctx := context.Background()
	Patch(t, &stackGh, func(context.Context, time.Duration, ...string) (*Proc, error) {
		return &Proc{Stdout: "HTTP/2 200 OK\n\n[]"}, nil
	})
	Patch(t, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
		switch {
		case len(args) > 1 && args[0] == "api" && args[1] == "graphql":
			current := row
			if len(reads) > 0 {
				current, reads = reads[0], reads[1:]
			}
			return &Proc{Stdout: landingPullResponse(t, current)}, nil
		case len(args) > 1 && args[0] == "pr" && args[1] == "checks":
			checkCalls++
			ready := checksReturn
			if len(checks) > 0 {
				ready, checks = checks[0], checks[1:]
			}
			if ready {
				return &Proc{Stdout: `[{"name": "required", "bucket": "pass"}]`}, nil
			}
			return &Proc{Stdout: `[]`}, nil
		case len(args) > 1 && args[0] == "pr" && args[1] == "merge":
			merges++
			return &Proc{}, nil
		}
		t.Fatalf("unexpected gh %v", args)
		return nil, nil
	})
	Patch(t, &trainReview, func(context.Context, int) (*PullRequest, error) { current := row; return &current, nil })
	Patch(t, &trainSh, func(context.Context, []string, string, time.Duration) (int, string, error) { return 0, "", nil })
	Patch(t, &trainSleep, func(context.Context, time.Duration) error { delays++; return nil })

	checks = []bool{false, true}
	if queued, err := trainEnqueueChecked(ctx, 7, head, nil); err != nil || !queued {
		t.Fatalf("transient rejection was not rechecked: %v", err)
	}
	if merges != 1 || delays != 1 {
		t.Fatalf("merges %d delays %d", merges, delays)
	}
	checks, checksReturn = nil, false
	_, err := trainEnqueueChecked(ctx, 8, head, nil)
	landingAssertErr(t, err, "third identical attempt refused")
	if !trainParks(err) {
		t.Fatalf("a refused retry does not park: %v", err)
	}
	before := checkCalls
	_, err = trainEnqueueChecked(ctx, 8, head, nil)
	landingAssertErr(t, err, "Previous logs:")
	// One look at the checks tells whether they were rerun.
	if checkCalls != before+1 || merges != 1 {
		t.Fatalf("refused attempt read the checks %d times, merges %d", checkCalls-before, merges)
	}
	checks = []bool{false, true}
	// enqueue_result reads the review twice per attempt; only the attempt's
	// first read matters once the gate rejects.
	changed := row
	changed.HeadRefOid = strings.Repeat("b", 40)
	reads = []PullRequest{row, changed}
	if queued, err := trainEnqueueChecked(ctx, 9, head, nil); err != nil || queued {
		t.Fatalf("enqueued a changed head: %v", err)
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
	pr := landingOpenPR(head)
	pr.MergeStateStatus = "UNSTABLE"
	// Each case is a paged status check rollup of head (GraphQL union
	// nodes, served as written), the readiness gate's bucket and whether
	// the train may enqueue.
	type rollupCase struct {
		Name      string              `json:"name"`
		Enqueue   bool                `json:"enqueue"`
		Gate      string              `json:"gate"`
		WrongHead bool                `json:"wrong_head"`
		Pages     [][]json.RawMessage `json:"pages"`
	}
	cases := readJSONFile[[]rollupCase](t, filepath.Join(toolDir(), "fixtures", "hosted-fallback-rollup.json"))
	merge := filepath.Join(c.Root, "merge")
	var scenario rollupCase
	c.Handle("gh", func(inv *Invocation) int {
		args := inv.Args[1:]
		switch {
		case args[0] == "api" && strings.HasSuffix(args[len(args)-1], "/stacks?pull_request=7"):
			inv.Printf("HTTP/2 200 OK\n\n[]\n")
		case inv.Prefix("api", "graphql"):
			if strings.Contains(args[3], "pullRequest(number:7)") {
				inv.Printf("%s\n", landingPullResponse(t, pr))
				break
			}
			if !strings.Contains(args[3], `object(oid:"`+head+`")`) {
				t.Errorf("unexpected query %v", args)
			}
			pages := scenario.Pages
			page := 0
			if strings.Contains(args[3], `after:"next"`) {
				page = 1
			}
			more := page+1 < len(pages)
			cursor := "null"
			if more {
				cursor = `"next"`
			}
			oid := head
			if scenario.WrongHead {
				oid = strings.Repeat("b", 40)
			}
			inv.Printf(`{"data": {"repository": {"object": {"oid": %s, "statusCheckRollup": {"contexts": {`+
				`"nodes": %s, "pageInfo": {"hasNextPage": %t, "endCursor": %s}}}}}}}`+"\n",
				jsonQuote(oid), mustJSON(t, pages[page]), more, cursor)
		case inv.Prefix("pr", "checks"):
			gate := scenario.Gate
			if gate == "" {
				gate = "pass"
			}
			inv.Printf(`[{"name": "required", "bucket": %s}]`+"\n", jsonQuote(gate))
		case inv.Prefix("pr", "merge"):
			os.WriteFile(merge, []byte(inv.After("--match-head-commit")), 0o644)
		default:
			t.Errorf("unexpected fake gh invocation: %v", args)
			return 1
		}
		return 0
	})
	landingInProcess(c)
	landingAdmit(t, 7, pr)
	for _, tc := range cases {
		name := tc.Name
		os.Remove(merge)
		scenario = tc
		outcome, _, _, err := landingEnqueueResult(context.Background(), 7, head, false, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if tc.Enqueue {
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
	// history is each main commit's check runs.
	var history map[string][]runJob
	shaRe := regexp.MustCompile(`commits/([0-9a-f]+)/check-runs`)
	c.Handle("gh", func(inv *Invocation) int {
		for _, a := range inv.Args {
			if m := shaRe.FindStringSubmatch(a); m != nil {
				if runs, ok := history[m[1]]; ok {
					inv.Printf(`[{"check_runs": %s}]`+"\n", mustJSON(t, runs))
					return 0
				}
			}
		}
		return 1
	})
	landingInProcess(c)
	rows := []CheckRow{
		{Name: "required", Bucket: "fail"},
		{Name: "unit", Bucket: "fail"},
		{Name: "lint", Bucket: "pass"},
	}
	var calls []string
	Patch(t, &trainStatus, func(_ context.Context, n int, stage, note string) error {
		calls = append(calls, "status "+stage)
		return nil
	})
	Patch(t, &trainRefreshToDraft, func(_ context.Context, n int, wt, branch, h string, active func() bool) error {
		calls = append(calls, fmt.Sprintf("refresh %d %s %s", n, branch, h))
		return nil
	})
	run := func(h map[string][]runJob, rows []CheckRow, stacked bool) (bool, []string) {
		history = h
		calls = nil
		handled, err := trainRefreshIfMainFixed(context.Background(), 7, "wt", "feature", head, rows, stacked, trainAlways)
		if err != nil {
			t.Fatal(err)
		}
		return handled, calls
	}
	runs := func(conclusion, status string, names ...string) []runJob {
		out := []runJob{}
		for _, name := range names {
			out = append(out, runJob{Name: name, Status: status, Conclusion: conclusion})
		}
		return out
	}
	red := runs("failure", "completed", "required", "unit")
	green := runs("success", "completed", "required", "unit")
	// Main was red at the PR's merge-base and is green now: refresh with main.
	handled, got := run(map[string][]runJob{fork: red, first: red, tip: green}, rows, false)
	if !handled {
		t.Fatal("not handled")
	}
	if got[0] != "status fixing" || got[len(got)-1] != "refresh 7 feature "+head {
		t.Fatalf("calls %q", got)
	}
	// A pending main tip falls back to the latest completed main commit.
	pending := runs("", "in_progress", "required", "unit")
	if handled, _ := run(map[string][]runJob{fork: red, first: green, tip: pending}, rows, false); !handled {
		t.Fatal("pending tip not handled")
	}
	none := func(history map[string][]runJob, rows []CheckRow, stacked bool) {
		t.Helper()
		handled, got := run(history, rows, stacked)
		if handled || len(got) != 0 {
			t.Fatalf("handled %v calls %v", handled, got)
		}
	}
	// Stacked PRs are never refreshed by the train.
	none(map[string][]runJob{fork: red, tip: green}, rows, true)
	// The checks passed on main at the merge-base: a real PR failure, recheck.
	none(map[string][]runJob{fork: green, tip: green}, rows, false)
	// Main is still red for one of the checks: recheck, do not refresh.
	stillRed := append(runs("success", "completed", "required"), runs("failure", "completed", "unit")...)
	none(map[string][]runJob{fork: red, tip: stillRed}, rows, false)
	// A failing check main never ran is not main's failure.
	extra := append(append([]CheckRow{}, rows...), CheckRow{Name: "extra", Bucket: "fail"})
	none(map[string][]runJob{fork: red, tip: green}, extra, false)
	// Unreadable main history never refreshes.
	none(map[string][]runJob{tip: green}, rows, false)
}

func TestQueueRebuildRetryWaitsForHoldAndNeverUsesADifferentHead(t *testing.T) {
	c := NewFixture(t)
	enqueued := filepath.Join(c.Root, "enqueue")
	var head string
	c.Handle("gh", func(inv *Invocation) int {
		args := inv.Args[1:]
		var out string
		switch {
		case inv.Prefix("pr", "view"):
			st := "OPEN"
			if Exists(enqueued) {
				st = "MERGED"
			}
			out = mustJSON(t, prView{State: st, HeadRefOid: head})
		case args[0] == "api" && strings.HasSuffix(args[len(args)-1], "/stacks?pull_request=7"):
			out = "HTTP/2 200 OK\n\n[]"
		case inv.Prefix("api", "graphql"):
			pull := landingOpenPR(head)
			pull.TimelineItems.Nodes = []QueueEvent{{Reason: "failed_checks", CreatedAt: "2026-01-01T00:00:00Z"}}
			out = landingPullResponse(t, pull)
		case inv.Prefix("run", "list"):
			out = `[{"databaseId": 10, "headBranch": "gh-readonly-queue/trunk/pr-7-a"}]`
		case inv.Prefix("run", "view"):
			out = `{"jobs": [{"name": "test", "conclusion": "cancelled"}]}`
		case inv.Prefix("pr", "checks"):
			out = `[{"name": "required", "bucket": "pass"}]`
		case inv.Prefix("pr", "merge"):
			os.WriteFile(enqueued, []byte(inv.After("--match-head-commit")), 0o644)
			out = `{}`
		default:
			t.Errorf("unexpected fake gh invocation: %v", args)
			return 1
		}
		inv.Printf("%s\n", out)
		return 0
	})
	for _, head = range []string{"expected", "changed"} {
		landingInProcess(c)
		landingAdmit(t, 7, landingOpenPR("expected"))
		hold := filepath.Join(P.Data, "locks/hold")
		os.WriteFile(hold, nil, 0o644)
		Patch(t, &trainSleep, func(context.Context, time.Duration) error { os.Remove(hold); return nil })
		result, err := trainWaitMergedOrRemoved(context.Background(), 7, "expected", "2026-01-01T00:00:00Z", nil)
		if err != nil {
			t.Fatal(err)
		}
		if head == "expected" {
			if c.ReadFile(enqueued) != "expected" || !result {
				t.Fatalf("result %v", result)
			}
			os.Remove(enqueued)
		} else {
			if Exists(enqueued) || result {
				t.Fatalf("result %v", result)
			}
			rows := landingQuestions(c)
			if len(rows) == 0 || !strings.Contains(rows[0].Question, "head changed") {
				t.Fatalf("questions %s", mustJSON(t, rows))
			}
		}
	}
}

// A cancelled train stops its workers without recording a failure or
// parking the PR.
func TestTrainRunStopsWorkersOnCancelWithoutRecordingOrAsking(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	if err := state.SaveTrain(trainPath(), []state.TrainEntry{{PR: 7, Head: "h", Worktree: "wt", Stage: "new", Added: "x", Token: "t"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	var asked []string
	Patch(t, &trainPrInfo, func(context.Context, int) (*prView, error) { return &prView{State: "OPEN", HeadRefOid: "h"}, nil })
	Patch(t, &trainNeedAgent, func(_ context.Context, n int, why string) error { asked = append(asked, why); return nil })
	Patch(t, &trainLand, func(ctx context.Context, l *trainLanding) error {
		close(started)
		<-ctx.Done()
		return fmt.Errorf("gh pr checks: %w", ctx.Err())
	})
	Patch(t, &trainSleep, func(ctx context.Context, d time.Duration) error {
		<-started
		cancel()
		return ctx.Err()
	})
	if err := trainRun(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("train run returned %v", err)
	}
	if len(asked) != 0 {
		t.Fatalf("asked %v", asked)
	}
	if logs, _ := filepath.Glob(c.DataPath("logs", "retry-train-*.log")); len(logs) != 0 {
		t.Fatalf("recorded %v", logs)
	}
}

// Errors keep the failure classes the Python-era retry records used.
func TestTrainFailureClasses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&ExitError{Argv: []string{"git"}, Code: 2}, "exit-2"},
		{fmt.Errorf("gh: %w", &TimeoutError{Argv: []string{"gh"}}), "TimeoutExpired"},
		{&os.PathError{Op: "open", Path: "x", Err: os.ErrNotExist}, "OSError"},
		{errors.New("git merge failed"), "RuntimeError"},
	} {
		if got := failureClass(tc.err); got != tc.want {
			t.Errorf("%v: %s, want %s", tc.err, got, tc.want)
		}
	}
	if !trainParks(fmt.Errorf("x: %w", &trainParkError{msg: "stop"})) || trainParks(errors.New("other")) {
		t.Fatal("park classification")
	}
}

// train.json rows keep unknown keys and rows without a head match any.
func TestTrainEntriesRoundTripAndMatchHeadlessRows(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	raw := `[{"pr": 7, "worktree": "/wt", "stage": "new", "added": "2026-01-01 00:00", "future": [1]}]`
	c.WriteFile(trainPath(), raw)
	if ok, err := trainRegistered(7, "anything"); err != nil || !ok {
		t.Fatalf("headless row not registered: %v %v", ok, err)
	}
	Patch(t, &trainSh, func(context.Context, []string, string, time.Duration) (int, string, error) { return 0, "", nil })
	if err := trainStatus(context.Background(), 7, "waiting", "note"); err != nil {
		t.Fatal(err)
	}
	rows, err := trainRead()
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %v %v", rows, err)
	}
	if rows[0].Stage != "waiting" || rows[0].Ticket() != "2026-01-01 00:00" || strings.Join(strings.Fields(string(rows[0].Extra["future"])), "") != "[1]" {
		t.Fatalf("row %+v", rows[0])
	}
}

// The train settles parked rows whose PR was merged or closed outside it,
// asks GitHub once for all of them, and leaves open ones parked.
func TestTrainSettlesParkedRowsMergedOrClosedOutsideIt(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	rows := []state.TrainEntry{
		{PR: 1, Stage: "blocked", Note: "checks failed"},
		{PR: 2, Stage: "blocked", Note: "conflicts"},
		{PR: 3, Stage: "blocked", Note: "gate rejected"},
		{PR: 4, Stage: trainWaitingCapacity},
		{PR: 5, Stage: "merged", Note: "landed by the train"},
		{PR: 6, Stage: "blocked", Note: "busy"},
	}
	if err := state.SaveTrain(trainPath(), rows); err != nil {
		t.Fatal(err)
	}
	var asked [][]int
	Patch(t, &trainPRStates, func(_ context.Context, ns []int) (map[int]string, error) {
		asked = append(asked, ns)
		return map[int]string{1: "MERGED", 2: "CLOSED", 3: "OPEN", 4: "MERGED", 6: "MERGED"}, nil
	})
	got := map[int]string{}
	Patch(t, &trainStatus, func(_ context.Context, n int, stage, note string) error {
		got[n] = stage + ": " + note
		return nil
	})
	running := map[int]chan struct{}{6: make(chan struct{})}
	if err := trainSettleParked(context.Background(), running); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || fmt.Sprint(asked[0]) != "[1 2 3 4]" {
		t.Fatalf("asked %v", asked)
	}
	want := map[int]string{1: "merged: merged outside the train", 2: "closed: closed outside the train", 4: "merged: merged outside the train"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v", got)
	}
}
