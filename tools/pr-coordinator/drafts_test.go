package prcoord

// Draft adoption tests (ProjectCLI in test_coordinator.py).

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func TestOptionalPlatformErrorsDoNotBlockReadiness(t *testing.T) {
	WithProject(t, "[drafts]\nrequired_statuses = [\"local-ci/generic\"]\n", "")
	ok := func(extra ...string) CertStatuses {
		m := CertStatuses{{"local-ci/generic", "success"}}
		for i := 0; i+1 < len(extra); i += 2 {
			m = append(m, CertStatus{extra[i], extra[i+1]})
		}
		return m
	}
	if !draftsComplete(DraftsEvidence{true, ok("local-ci/macos-arm64", "error"), false}, nil) {
		t.Fatal("optional platform error blocked readiness")
	}
	if draftsComplete(DraftsEvidence{true, ok("local-ci/macos-arm64", "failure"), false}, nil) {
		t.Fatal("a failure must block")
	}
	if draftsComplete(DraftsEvidence{true, CertStatuses{{"local-ci/generic", "error"}}, false}, nil) {
		t.Fatal("an error on a required status must block")
	}
	if draftsComplete(DraftsEvidence{true, ok("local-ci/windows-x64", "pending"), false}, nil) {
		t.Fatal("pending must block")
	}
}

func landingPatchWatch(t *testing.T, head string, evidence DraftsEvidence) *[][]any {
	calls := &[][]any{}
	Patch(t, &draftsLandingPr, func(context.Context, int, bool) (*PullRequest, error) {
		return &PullRequest{HeadRefOid: head}, nil
	})
	Patch(t, &draftsEvidence, func(context.Context, int, string, ReviewState) (DraftsEvidence, error) { return evidence, nil })
	Patch(t, &draftsReviewState, func(context.Context, int, string, *PullRequest) (ReviewState, error) {
		return ReviewStateSettled, nil
	})
	Patch(t, &draftsRequestCertification, func(_ context.Context, pr int, h string, targets []string) (int, error) {
		*calls = append(*calls, []any{pr, h, targets})
		return 4242, nil
	})
	Patch(t, &draftsSleep, func(context.Context, time.Duration) error { return nil })
	return calls
}

func TestFinishDraftRequestsMissingCertificationOncePerHead(t *testing.T) {
	c := NewFixture(t)
	landingDraftConfig(c, "", "", true)
	landingInProcess(c)
	head := strings.Repeat("a", 40)
	calls := landingPatchWatch(t, head, DraftsEvidence{true, nil, false})
	_, err := draftsWatch(context.Background(), 7, true)
	landingAssertErr(t, err, "no running certification")
	if want := [][]any{{7, head, []string{}}}; !reflect.DeepEqual(*calls, want) {
		t.Fatalf("requests %v", *calls)
	}
	*calls = nil
	_, err = draftsWatch(context.Background(), 7, true)
	landingAssertErr(t, err, "no running certification")
	if len(*calls) != 0 {
		t.Fatalf("requested again: %v", *calls)
	}
}

func TestCertificationOfAnOlderHeadDoesNotCountForTheNewHead(t *testing.T) {
	root := t.TempDir()
	locks := filepath.Join(root, "locks")
	if err := os.Mkdir(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	old := P
	P = &Project{Name: "gadgets", Data: root, Cfg: config.Default()}
	t.Cleanup(func() { P = old })
	oldHead, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	release := holdLock(t, filepath.Join(locks, "cert-pr-7-"+oldHead+".lock"), true)
	defer release()
	if running, err := draftsRunningCerts(7, oldHead); err != nil || !running {
		t.Fatalf("held lock for the old head not seen as running: %v", err)
	}
	if running, err := draftsRunningCerts(7, newHead); err != nil || running {
		t.Fatal("old head's certification counted for the new head")
	}
}

func TestWatchDraftRequestsOnlyTheMissingRequiredCertificationTarget(t *testing.T) {
	c := NewFixture(t)
	landingDraftConfig(c, "", "", true)
	c.AppendConfig("\n[certification.slots]\ngeneric = [\"worker\"]\nmacos = [\"worker\"]\n[hosts.worker]\nplatform = \"macos-arm64\"\n")
	landingInProcess(c)
	head := strings.Repeat("a", 40)
	calls := landingPatchWatch(t, head, DraftsEvidence{true, CertStatuses{{"local-ci/generic", "success"}}, false})
	_, err := draftsWatch(context.Background(), 7, true)
	landingAssertErr(t, err, "local-ci/generic")
	if want := [][]any{{7, head, []string{"macos"}}}; !reflect.DeepEqual(*calls, want) {
		t.Fatalf("requests %v", *calls)
	}
}

func Test48StaleReadyMarkerDoesNotHoldAdmission(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("d", 40)
	landingInstallGit(c, head)
	landingDraftConfig(c, "", "", true)
	if err := os.MkdirAll(c.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := c.DataPath("ready-admission.json")
	old := strings.Repeat("a", 40)
	previous := readyAdmission{PR: 8, Head: old, Branch: "old-feature",
		Workflow: "pull_request.yml", Since: "2026-01-01T00:00:00Z", Suffix: "/ ready"}
	cases := []struct {
		name  string
		edit  func(*PullRequest)
		stale bool
	}{
		{"unchanged", func(*PullRequest) {}, false},
		{"draft", func(pr *PullRequest) { pr.IsDraft = true }, true},
		{"closed", func(pr *PullRequest) { pr.State = "CLOSED" }, true},
		{"merged", func(pr *PullRequest) { pr.State = "MERGED" }, true},
		{"new head", func(pr *PullRequest) { pr.HeadRefOid = strings.Repeat("b", 40) }, true},
		{"conflicting", func(pr *PullRequest) { pr.Mergeable = "CONFLICTING" }, true},
		{"mergeability unknown", func(pr *PullRequest) { pr.Mergeable = "UNKNOWN" }, false},
	}
	for _, tc := range cases {
		c.WriteJSON(marker, previous)
		prev := func(pr *PullRequest) {
			pr.HeadRefOid, pr.IsDraft = old, false
			tc.edit(pr)
		}
		ready := landingFakeDraft(c, head, landingDraftOpts{Previous: prev, Statuses: landingBothCerts()})
		os.Remove(ready)
		landingRun(c, Opts{Check: true}, "finish-draft", "7")
		if Exists(ready) != tc.stale {
			t.Fatalf("%s: ready=%v", tc.name, Exists(ready))
		}
		want := 8
		if tc.stale {
			want = 7
		}
		if got := readJSONFile[readyAdmission](t, marker); got.PR != want {
			t.Fatalf("%s: marker %s", tc.name, c.ReadFile(marker))
		}
	}
}

func Test48CapacityWaitLeavesAdmissionLockAvailable(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("d", 40)
	landingInstallGit(c, head)
	landingDraftConfig(c, "", "", false)
	ready := landingFakeDraft(c, head, landingDraftOpts{Statuses: landingBothCerts()})
	landingRun(c, Opts{Check: true}, "finish-draft", "7")
	if Exists(ready) {
		t.Fatal("ready without capacity")
	}
	if lockHeld(t, c.DataPath("locks", "draft-admission.lock")) {
		t.Fatal("admission lock held")
	}
}

func TestFinishDraftRejectsStaleReviewAndMissingCertification(t *testing.T) {
	c := NewFixture(t)
	landingDraftConfig(c, "", "", true)
	for _, stale := range []bool{false, true} {
		statuses := landingStatuses("local-ci/generic", "success")
		o := landingDraftOpts{Statuses: statuses}
		if stale {
			o.Statuses = append(statuses, CertStatus{Context: "local-ci/macos", State: "success"})
			o.ReviewHead = strings.Repeat("b", 40)
		}
		ready := landingFakeDraft(c, strings.Repeat("a", 40), o)
		result := landingTry(c, "finish-draft", "7")
		if result.Code != 1 || !strings.Contains(result.Stdout, "ATTENTION") {
			t.Fatalf("stale=%v: %d %s %s", stale, result.Code, result.Stdout, result.Stderr)
		}
		if Exists(ready) || Exists(c.DataPath("train.json")) {
			t.Fatalf("stale=%v: admitted", stale)
		}
	}
}

func TestWatchDraftRequestsCopilotOnceForEachUnreviewedHead(t *testing.T) {
	c := NewFixture(t)
	landingDraftConfig(c, "", "", true)
	requests := filepath.Join(c.Root, "review-requests")
	for _, head := range []string{strings.Repeat("a", 40), strings.Repeat("b", 40)} {
		landingFakeDraft(c, head, landingDraftOpts{Statuses: landingBothCerts(), ReviewHead: strings.Repeat("c", 40)})
		for i := 0; i < 2; i++ {
			result := landingTry(c, "watch-draft", "7")
			if result.Code != 1 || !strings.Contains(result.Stdout, "review couldn't start") {
				t.Fatalf("%d %s %s", result.Code, result.Stdout, result.Stderr)
			}
		}
	}
	if got := splitLines(c.ReadFile(requests)); !reflect.DeepEqual(got, []string{strings.Repeat("a", 40), strings.Repeat("b", 40)}) {
		t.Fatalf("requests %v", got)
	}
}

func Test1632WaitsForReviewPastCertificationGraceThenRequestsCertification(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("d", 40)
	base := landingInstallGit(c, head).base()
	landingDraftConfig(c, "4", "0.2", true)
	landingFakeDraft(c, head, landingDraftOpts{Base: base, ReviewAfter: 5})
	c.AppendConfig(`
[certification]
ready_router = ["ready-router", "{base}", "{head}"]
[certification.slots]
`)
	// The spawned cert-pr ran to completion in-process: its pid is gone.
	c.Handle("ps", Reply("", 1))
	c.Handle("ready-router", func(inv *Invocation) int {
		inv.Printf(`{"base": %s, "head": %s, "layers": ["generic"]}`+"\n", jsonQuote(inv.Args[1]), jsonQuote(inv.Args[2]))
		return 0
	})
	result := landingRun(c, Opts{}, "watch-draft", "7")
	if result.Code != 0 {
		// The router plan is written by the cert-pr command it spawns.
		logs, _ := filepath.Glob(c.DataPath("logs", "cert-pr-7-*-auto.log"))
		for _, log := range logs {
			landingSkipIfStub(t, c.ReadFile(log))
		}
		t.Fatalf("watch-draft exited %d: %s %s", result.Code, result.Stdout, result.Stderr)
	}
	if !strings.Contains(result.Stdout, "requesting certification") ||
		!strings.Contains(result.Stdout, "review and certification plan settled") {
		t.Fatalf("stdout: %s", result.Stdout)
	}
	if got := splitLines(c.ReadFile(filepath.Join(c.Root, "review-requests"))); !reflect.DeepEqual(got, []string{head}) {
		t.Fatalf("requests %v", got)
	}
	if !IsFile(c.DataPath("cert-plans", "7-"+head+"-"+base+".json")) {
		t.Fatal("no saved plan")
	}
}

func Test1632TimeoutAcceptsRecordedIndependentReviewAndLeavesReadyNote(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("d", 40)
	landingInstallGit(c, head)
	landingDraftConfig(c, "", "", true)
	other := strings.Repeat("b", 40)
	ready := landingFakeDraft(c, head, landingDraftOpts{ReviewHead: other, Pending: true, Statuses: landingBothCerts()})
	stale := landingTry(c, "finish-draft", "--independent-review", other, "7")
	if !strings.Contains(stale.Stdout, "full published draft head SHA") {
		t.Fatalf("stdout: %s %s", stale.Stdout, stale.Stderr)
	}
	blocked := landingTry(c, "finish-draft", "7")
	if !strings.Contains(blocked.Stdout, "review couldn't start") {
		t.Fatalf("stdout: %s %s", blocked.Stdout, blocked.Stderr)
	}
	if Exists(ready) || Exists(filepath.Join(c.Root, "review-requests")) {
		t.Fatal("admitted or requested a review")
	}
	landingFakeDraft(c, head, landingDraftOpts{ReviewHead: other, Pending: true, Unresolved: true})
	blocked = landingTry(c, "finish-draft", "--independent-review", head, "7")
	if !strings.Contains(blocked.Stdout, "clear any other review blockers") {
		t.Fatalf("stdout: %s %s", blocked.Stdout, blocked.Stderr)
	}
	if Exists(ready) {
		t.Fatal("admitted with blockers")
	}
	landingFakeDraft(c, head, landingDraftOpts{ReviewHead: other, Pending: true, Statuses: landingBothCerts()})
	landingRun(c, Opts{Check: true}, "finish-draft", "--independent-review", head, "7")
	if !Exists(ready) {
		t.Fatal("not admitted")
	}
	if note := c.ReadFile(filepath.Join(c.Root, "ready-notes")); !strings.Contains(note, "couldn't start before the timeout on `"+head+"`") {
		t.Fatalf("note %s", note)
	}
}

func TestFinishDraftRecoversMissingTrainRegistrationForReadyPr(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("d", 40)
	landingInstallGit(c, head)
	c.WriteFile(landingFakeDraft(c, head, landingDraftOpts{}), "")
	result := landingCmd(c, "finish-draft", "7")
	if !strings.Contains(result.Stdout, "prepared train worktree") || !strings.Contains(result.Stdout, "handed to the landing train") {
		t.Fatalf("stdout: %s", result.Stdout)
	}
	train := c.DataPath("train.json")
	rows := landingTrain(t, train)
	if len(rows) != 1 {
		t.Fatalf("train %+v", rows)
	}
	row := rows[0]
	if row.Head != head || !IsDir(row.Worktree) {
		t.Fatalf("row %+v", row)
	}
	landingCmd(c, "finish-draft", "7")
	landingCmd(c, "train", "add", "7")
	if got := landingTrain(t, train); !reflect.DeepEqual(got, []state.TrainEntry{row}) {
		t.Fatalf("train %+v, want %+v", got, row)
	}
	os.Remove(train)
	landingCmd(c, "train", "add", "7")
	if got := landingTrain(t, train); len(got) != 1 || got[0].Worktree != row.Worktree {
		t.Fatalf("worktree changed: %+v", got)
	}
}

// landingTrain reads train.json.
func landingTrain(t *testing.T, path string) []state.TrainEntry {
	t.Helper()
	return readJSONFile[[]state.TrainEntry](t, path)
}

// landingBot makes the PR an allowlisted bot's automation branch.
func landingBot(pr *PullRequest) {
	pr.Author = ghActor{Typename: "Bot", Login: "github-actions"}
	pr.HeadRefName = "automation/refresh"
}

func TestReadyBotNeedsExactHeadAdmissionBeforeTrainEnqueue(t *testing.T) {
	c := NewFixture(t)
	branch := "automation/refresh"
	bot := landingBot
	c.AppendConfig("\nbot_branches = {\"app/github-actions\" = [\"automation/refresh\"]}\n")
	head := strings.Repeat("d", 40)
	landingInstallGit(c, head).publish(branch, head)
	landingDraftConfig(c, "", "", true)
	statuses := landingBothCerts()
	ready := landingFakeDraft(c, head, landingDraftOpts{Edit: bot, Statuses: statuses, ReviewHead: strings.Repeat("b", 40)})
	c.WriteFile(ready, "")
	for _, args := range [][]string{{"train", "add", "7"}, {"handoff", "7"}} {
		rejected := landingTry(c, args...)
		if rejected.Code == 0 || !strings.Contains(rejected.Stdout+rejected.Stderr, "needs readiness admission") {
			t.Fatalf("%v: %d %s %s", args, rejected.Code, rejected.Stdout, rejected.Stderr)
		}
		if !Exists(ready) {
			t.Fatal("ready state changed")
		}
	}
	rejected := landingTry(c, "finish-draft", "7")
	if !strings.Contains(rejected.Stdout, "review couldn't start") {
		t.Fatalf("stdout: %s %s", rejected.Stdout, rejected.Stderr)
	}
	train := c.DataPath("train.json")
	if Exists(ready) || Exists(train) { // initial ready PR was converted to draft
		t.Fatal("not converted to draft or registered")
	}
	landingFakeDraft(c, head, landingDraftOpts{Edit: bot, Statuses: statuses[:1]})
	rejected = landingTry(c, "finish-draft", "7")
	if !strings.Contains(rejected.Stdout, "no running certification") || Exists(ready) || Exists(train) {
		t.Fatalf("stdout: %s %s", rejected.Stdout, rejected.Stderr)
	}
	landingFakeDraft(c, head, landingDraftOpts{Edit: bot, Statuses: statuses})
	landingRun(c, Opts{Check: true}, "finish-draft", "7")
	if !Exists(ready) {
		t.Fatal("not admitted")
	}
	rows := landingTrain(t, train)
	if len(rows) != 1 || rows[0].Head != head {
		t.Fatalf("train %+v", rows)
	}
	landingRun(c, Opts{Check: true}, "finish-draft", "7")
	landingRun(c, Opts{Check: true}, "train", "add", "7")
	if got := landingTrain(t, train); !reflect.DeepEqual(got, rows) {
		t.Fatalf("train %+v, want %+v", got, rows)
	}

	outcome := func(sha string) EnqueueResult {
		landingInProcess(c)
		r, _, _, err := landingEnqueueResult(context.Background(), 7, sha, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	receipt := filepath.Join(c.Root, "merged-head")
	if got := outcome(head); got != EnqueueRecheck || Exists(receipt) {
		t.Fatalf("outcome %v", got)
	}
	c.WriteFile(filepath.Join(c.Root, "required-checks-passed"), "")
	if got := outcome(head); got != EnqueueQueued || c.ReadFile(receipt) != head {
		t.Fatalf("outcome %v", got)
	}
	landingFakeDraft(c, strings.Repeat("c", 40), landingDraftOpts{Edit: bot, Statuses: statuses})
	if got := outcome(strings.Repeat("c", 40)); got != EnqueueStopped || c.ReadFile(receipt) != head {
		t.Fatalf("outcome %v", got)
	}
}

func TestFinishDraftLeavesUnallowlistedOrProtectedBotPrsUntouched(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("a", 40)
	ready := landingFakeDraft(c, head, landingDraftOpts{Edit: landingBot})
	c.WriteFile(ready, "")
	denied := landingTry(c, "finish-draft", "7")
	if denied.Code == 0 || !Exists(ready) {
		t.Fatalf("not denied: %s", denied.Stdout)
	}
	c.AppendConfig("\nbot_branches = {\"app/github-actions\" = [\"automation/refresh\"]}\n")
	for _, tc := range []struct {
		name   string
		change func(*PullRequest)
	}{
		{"user author", func(pr *PullRequest) { pr.Author = ghActor{Typename: "User", Login: "github-actions"} }},
		{"another app", func(pr *PullRequest) { pr.Author = ghActor{Typename: "Bot", Login: "another-app"} }},
		{"other branch", func(pr *PullRequest) { pr.HeadRefName = "automation/refresh-extra" }},
		{"cross-repository", func(pr *PullRequest) { pr.IsCrossRepository = true }},
		{"other base", func(pr *PullRequest) { pr.BaseRefName = "other" }},
		{"hands-off label", func(pr *PullRequest) { pr.Labels.Nodes = []struct{ Name string }{{Name: "hands-off"}} }},
		{"queued", func(pr *PullRequest) { pr.MergeQueueEntry = &QueueEntry{Position: 1} }},
		{"auto-merge", func(pr *PullRequest) {
			pr.AutoMergeRequest = &struct {
				EnabledAt string `json:"enabledAt"`
			}{EnabledAt: "2026-01-01T00:00:00Z"}
		}},
	} {
		landingFakeDraft(c, head, landingDraftOpts{Edit: func(pr *PullRequest) { landingBot(pr); tc.change(pr) }})
		denied := landingTry(c, "finish-draft", "7")
		if denied.Code == 0 || !Exists(ready) || Exists(c.DataPath("train.json")) {
			t.Fatalf("%s: not denied: %s %s", tc.name, denied.Stdout, denied.Stderr)
		}
	}
}

func TestBotBranchAllowlistRejectsABareBranchString(t *testing.T) {
	c := NewFixture(t)
	c.AppendConfig("\nbot_branches = {\"app/github-actions\" = \"automation/refresh\"}\n")
	rejected := landingTry(c, "status")
	if rejected.Code == 0 || !strings.Contains(rejected.Stderr, "landing.bot_branches") {
		t.Fatalf("%d %s", rejected.Code, rejected.Stderr)
	}
}

func TestIssue37RearmsABlockedTrainEntryAtThePublishedHead(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("d", 40)
	git := landingInstallGit(c, head)
	c.WriteFile(landingFakeDraft(c, head, landingDraftOpts{}), "")
	landingCmd(c, "train", "add", "7")
	path := c.DataPath("train.json")
	row := landingTrain(t, path)[0]
	wt := row.Worktree
	steps := []struct {
		args    []string
		advance bool
	}{
		{[]string{"train", "add", "7"}, false},
		{[]string{"finish-draft", "7"}, false},
		{[]string{"train", "retry", "7"}, false},
		{[]string{"train", "add", "7"}, true},
		{[]string{"finish-draft", "7"}, true},
		{[]string{"train", "retry", "7"}, true},
	}
	for i, step := range steps {
		blocked := row
		blocked.Stage, blocked.Note = "blocked", "missing wheel"
		c.WriteJSON(path, []state.TrainEntry{blocked})
		if step.advance {
			head = fmt.Sprintf("%040x", i+1)
			git.commit(wt, head)
			c.WriteFile(landingFakeDraft(c, head, landingDraftOpts{}), "")
		}
		result := landingTry(c, step.args...)
		if result.Code != 0 {
			t.Fatalf("%v: %s %s", step.args, result.Stdout, result.Stderr)
		}
		rows := landingTrain(t, path)
		if len(rows) != 1 {
			t.Fatalf("rows %+v", rows)
		}
		current := rows[0]
		if current.Head != head || current.Stage != "new" || current.Worktree != wt ||
			current.Token == row.Token || current.Note != "" {
			t.Fatalf("%v: %s", step.args, mustJSON(t, current))
		}
		row = current
	}
	result := landingTry(c, "train", "retry", "7")
	if result.Code == 0 || !strings.Contains(result.Stderr, "no blocked landing train entry") {
		t.Fatalf("%d %s", result.Code, result.Stderr)
	}
	if got := landingTrain(t, path); !reflect.DeepEqual(got, []state.TrainEntry{row}) {
		t.Fatalf("train %+v, want %+v", got, row)
	}
}

func TestDraftsRunningCertsVerifiesProcessIdentity(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("e", 40)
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
	c.WriteJSON(c.DataPath("state.json"), state.State{
		Certs: []state.Cert{{
			PR: 7, SHA: head, Status: "running",
			PID: state.NumberID(os.Getpid()),
		}},
	})
	psOut := "sleep 60\n"
	c.Handle("ps", func(inv *Invocation) int {
		inv.Printf("%s", psOut)
		return 0
	})
	running, err := draftsRunningCerts(7, head)
	if err != nil {
		t.Fatal(err)
	}
	if running {
		t.Fatal("unrelated live process with reused PID falsely treated as running cert")
	}
	psOut = "pr-coord --project " + P.Name + " cert-pr 7\n"
	running, err = draftsRunningCerts(7, head)
	if err != nil {
		t.Fatal(err)
	}
	if !running {
		t.Fatal("live cert-pr process not detected as running")
	}
}
