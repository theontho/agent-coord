package prcoord

// Exact-head admission: only a head whose review settled may be enqueued.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// landingAdmit records pr's head and branch as admitted.
func landingAdmit(t testing.TB, number int, pr PullRequest) {
	t.Helper()
	if err := landingRecordAdmission(number, pr.HeadRefOid, pr.HeadRefName); err != nil {
		t.Fatal(err)
	}
}

// landingEnqueueFake answers the enqueue path's gh calls for pr with
// passing checks and returns the heads submitted to the merge queue.
func landingEnqueueFake(c *Fixture, pr *PullRequest) *[]string {
	merged := &[]string{}
	c.Handle("gh", func(inv *Invocation) int {
		switch {
		case strings.Contains(inv.Args[len(inv.Args)-1], "stacks?pull_request="):
			inv.Printf("HTTP/2 200 OK\n\n[]\n")
		case inv.Prefix("api", "graphql"):
			inv.Printf("%s\n", landingPullResponse(c.T, *pr))
		case inv.Prefix("pr", "checks"):
			inv.Printf(`[{"name": "required", "bucket": "pass"}]`)
		case inv.Prefix("pr", "merge"):
			*merged = append(*merged, inv.After("--match-head-commit"))
		default:
			c.T.Errorf("unexpected gh %v", inv.Args)
			return 1
		}
		return 0
	})
	return merged
}

func TestEnqueueRefusesAnOwnerHeadWithoutItsOwnAdmission(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	reviewed, pushed := strings.Repeat("a", 40), strings.Repeat("b", 40)
	pr := landingOpenPR(reviewed)
	pr.HeadRefName = "feature"
	merged := landingEnqueueFake(c, &pr)
	enqueue := func() EnqueueResult {
		t.Helper()
		outcome, _, _, err := landingEnqueueResult(context.Background(), 7, pr.HeadRefOid, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return outcome
	}
	if got := enqueue(); got != EnqueueStopped || len(*merged) != 0 {
		t.Fatalf("unadmitted head: %v, merged %v", got, *merged)
	}
	landingAdmit(t, 7, pr)
	if got := enqueue(); got != EnqueueQueued || len(*merged) != 1 {
		t.Fatalf("admitted head: %v, merged %v", got, *merged)
	}
	// A commit pushed after readiness passes CI but has no admission.
	pr.HeadRefOid = pushed
	if got := enqueue(); got != EnqueueStopped || len(*merged) != 1 {
		t.Fatalf("late push: %v, merged %v", got, *merged)
	}
}

// Entries registered before owner PRs needed a record were handed off at
// an exact head: they land without another handoff, at that head only.
func TestActiveTrainEntriesWithoutARecordStayAdmittedAtTheirHead(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	head := strings.Repeat("a", 40)
	pr := landingOpenPR(head)
	for _, tc := range []struct {
		entry state.TrainEntry
		want  bool
	}{
		{state.TrainEntry{PR: 7, Head: head, Stage: "waiting"}, true},
		{state.TrainEntry{PR: 7, Head: head, Stage: "blocked"}, false},
		{state.TrainEntry{PR: 7, Head: strings.Repeat("b", 40), Stage: "waiting"}, false},
		{state.TrainEntry{PR: 7, Stage: "waiting"}, false},
		{state.TrainEntry{PR: 8, Head: head, Stage: "waiting"}, false},
	} {
		if err := state.SaveTrain(trainPath(), []state.TrainEntry{tc.entry}); err != nil {
			t.Fatal(err)
		}
		if got := landingAdmitted(7, &pr); got != tc.want {
			t.Errorf("%+v: admitted %v", tc.entry, got)
		}
	}
	// A bot PR always needs its record.
	c.AppendConfig("\nbot_branches = {\"app/github-actions\" = [\"automation/refresh\"]}\n")
	landingInProcess(c)
	landingBot(&pr)
	if err := state.SaveTrain(trainPath(), []state.TrainEntry{{PR: 7, Head: head, Stage: "waiting"}}); err != nil {
		t.Fatal(err)
	}
	if landingAdmitted(7, &pr) {
		t.Error("bot PR admitted by its train entry")
	}
}

func TestTrainParksAnActiveEntryWhoseHeadChanged(t *testing.T) {
	c := NewFixture(t)
	landingInProcess(c)
	reviewed, pushed := strings.Repeat("a", 40), strings.Repeat("b", 40)
	entry := state.TrainEntry{PR: 7, Head: reviewed, Worktree: "wt", Stage: "waiting", Added: "x", Token: "t"}
	c.Handle("gh", func(inv *Invocation) int { // auto-merge is not armed
		inv.Printf("%s", landingPullResponse(t, landingOpenPR(pushed)))
		return 0
	})
	for _, tc := range []struct {
		name  string
		reads []string
		lands bool
	}{
		{"unchanged", []string{reviewed}, true},
		{"GitHub lags behind the handoff", []string{pushed, pushed, reviewed}, true},
		{"changed", []string{pushed}, false},
	} {
		if err := state.SaveTrain(trainPath(), []state.TrainEntry{entry}); err != nil {
			t.Fatal(err)
		}
		reads, landed := tc.reads, ""
		Patch(t, &trainSleep, noSleep)
		Patch(t, &trainPrInfo, func(context.Context, int) (*prView, error) {
			head := reads[0]
			if len(reads) > 1 {
				reads = reads[1:]
			}
			return &prView{State: "OPEN", HeadRefOid: head}, nil
		})
		Patch(t, &trainLand, func(_ context.Context, l *trainLanding) error { landed = l.Head; return nil })
		var asked []string
		Patch(t, &trainNeedAgent, func(_ context.Context, n int, why string) error { asked = append(asked, why); return nil })
		trainLandSafely(context.Background(), entry, 3, time.Second)
		if tc.lands {
			if landed != reviewed || len(asked) != 0 {
				t.Errorf("%s: landed %q, asked %v", tc.name, landed, asked)
			}
			continue
		}
		if landed != "" || len(asked) != 1 || !strings.Contains(asked[0], "head changed") || !strings.Contains(asked[0], "finish-draft") {
			t.Errorf("%s: landed %q, asked %v", tc.name, landed, asked)
		}
	}
}

// A ready owner PR is admitted where it stands once its exact head has the
// evidence finish-draft asks for, and refused otherwise.
func TestReadyOwnerPRIsAdmittedOnlyWithAnExactHeadReview(t *testing.T) {
	for _, tc := range []struct {
		name     string
		opts     landingDraftOpts
		admitted bool
	}{
		{"reviewed", landingDraftOpts{Statuses: landingBothCerts()}, true},
		{"reviewed at another head", landingDraftOpts{Statuses: landingBothCerts(), ReviewHead: strings.Repeat("b", 40)}, false},
		{"unresolved thread", landingDraftOpts{Statuses: landingBothCerts(), Unresolved: true}, false},
		{"failed certification", landingDraftOpts{Statuses: landingStatuses("local-ci/generic", "success", "local-ci/macos", "failure")}, false},
		{"missing certification", landingDraftOpts{Statuses: landingStatuses("local-ci/generic", "success")}, false},
	} {
		c := NewFixture(t)
		head := strings.Repeat("d", 40)
		landingInstallGit(c, head)
		landingDraftConfig(c, "", "", true)
		ready := landingFakeDraft(c, head, tc.opts)
		c.WriteFile(ready, "")
		r := landingTry(c, "train", "add", "7")
		if tc.admitted {
			if r.Code != 0 || len(landingTrain(t, c.DataPath("train.json"))) != 1 {
				t.Errorf("%s: %+v", tc.name, r)
			}
			if got := readJSONFile[headAdmission](t, c.DataPath("bot-admissions", "7.json")); got.Head != head || got.Branch != "feature" {
				t.Errorf("%s: admission %+v", tc.name, got)
			}
			continue
		}
		if r.Code == 0 || !strings.Contains(r.Stderr, "needs readiness admission") || Exists(c.DataPath("train.json")) {
			t.Errorf("%s: %+v", tc.name, r)
		}
		if !Exists(ready) {
			t.Errorf("%s: returned to draft", tc.name)
		}
	}
}

// finish-draft on a ready owner PR waits for the head's review without
// returning the PR to draft, also in a project without certification.
func TestFinishDraftAdmitsAReadyOwnerPROnceReviewed(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("d", 40)
	landingInstallGit(c, head)
	c.AppendConfig("\n[drafts]\npoll_seconds = 1\nreview_start_seconds = 60\n")
	ready := landingFakeDraft(c, head, landingDraftOpts{ReviewAfter: 4})
	c.WriteFile(ready, "")
	landingRun(c, Opts{Check: true}, "finish-draft", "7")
	if got := splitLines(c.ReadFile(filepath.Join(c.Root, "review-requests"))); fmt.Sprint(got) != fmt.Sprint([]string{head}) {
		t.Fatalf("requests %v", got)
	}
	if rows := landingTrain(t, c.DataPath("train.json")); len(rows) != 1 || rows[0].Head != head || !Exists(ready) {
		t.Fatalf("train %+v", rows)
	}
	// Without Copilot, a recorded independent review admits it.
	os.Remove(c.DataPath("train.json"))
	os.Remove(c.DataPath("bot-admissions", "7.json"))
	os.Remove(c.DataPath("draft-prerequisites-7.json"))
	landingFakeDraft(c, head, landingDraftOpts{ReviewHead: strings.Repeat("b", 40)})
	if r := landingTry(c, "finish-draft", "7"); r.Code == 0 || !strings.Contains(r.Stdout, "review couldn't start") {
		t.Fatalf("%+v", r)
	}
	landingRun(c, Opts{Check: true}, "finish-draft", "--independent-review", head, "7")
	if rows := landingTrain(t, c.DataPath("train.json")); len(rows) != 1 {
		t.Fatalf("train %+v", rows)
	}
	if note := c.ReadFile(filepath.Join(c.Root, "ready-notes")); !strings.Contains(note, head) {
		t.Fatalf("note %s", note)
	}
}

// An interruption between `gh pr ready` and the train registration leaves
// the admission, so finish-draft resumes without new evidence.
func TestAdmissionIsRecordedBeforeThePRIsMarkedReady(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("d", 40)
	landingInstallGit(c, head)
	landingDraftConfig(c, "", "", true)
	ready := landingFakeDraft(c, head, landingDraftOpts{Statuses: landingBothCerts()})
	gh, _ := c.Runner.lookup("gh")
	recorded := false
	c.Handle("gh", func(inv *Invocation) int {
		if inv.Prefix("pr", "ready") {
			recorded = Exists(c.DataPath("bot-admissions", "7.json"))
		}
		return gh(inv)
	})
	landingRun(c, Opts{Check: true}, "finish-draft", "7")
	if !recorded || !Exists(ready) {
		t.Fatalf("recorded %v ready %v", recorded, Exists(ready))
	}
}

// The supervisor does not enqueue a ready PR whose head has no settled
// review, and says what it waits for.
func TestSupervisorLeavesAnUnreviewedReadyPRAndSaysWhy(t *testing.T) {
	for _, reviewed := range []bool{false, true} {
		c := NewFixture(t)
		head := strings.Repeat("d", 40)
		landingDraftConfig(c, "", "", true)
		o := landingDraftOpts{Statuses: landingBothCerts()}
		if !reviewed {
			o.ReviewHead = strings.Repeat("b", 40)
		}
		c.WriteFile(landingFakeDraft(c, head, o), "")
		c.WriteFile(filepath.Join(c.Root, "required-checks-passed"), "")
		gh, _ := c.Runner.lookup("gh")
		c.Handle("gh", func(inv *Invocation) int {
			if strings.Contains(strings.Join(inv.Args, " "), "/pulls/7/files") {
				return 0
			}
			return gh(inv)
		})
		landingInProcess(c)
		if err := loopsSuperviseOne(context.Background(), 7, nil); err != nil && !errors.Is(err, errLockHeld) {
			t.Fatal(err)
		}
		if got := Exists(filepath.Join(c.Root, "merged-head")); got != reviewed {
			t.Fatalf("reviewed=%v: merged=%v", reviewed, got)
		}
		if reviewed {
			continue
		}
		s := readJSONFile[state.State](t, c.DataPath("state.json"))
		if len(s.PRs) != 1 || s.PRs[0].Stage != "waiting" || !strings.Contains(s.PRs[0].Note, "finish-draft") {
			t.Fatalf("prs %+v", s.PRs)
		}
	}
}
