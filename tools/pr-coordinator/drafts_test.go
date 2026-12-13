package main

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
)

func TestOptionalPlatformErrorsDoNotBlockReadiness(t *testing.T) {
	defer landingStubGuard(t)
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
	defer landingStubGuard(t)
	c := NewFixture(t)
	landingDraftConfig(c, "", "", true)
	landingInProcess(c)
	head := strings.Repeat("a", 40)
	calls := landingPatchWatch(t, head, DraftsEvidence{true, nil, false})
	_, err := draftsWatch(context.Background(), 7)
	landingAssertErr(t, err, "no running certification")
	if want := [][]any{{7, head, []string{}}}; !reflect.DeepEqual(*calls, want) {
		t.Fatalf("requests %v", *calls)
	}
	*calls = nil
	_, err = draftsWatch(context.Background(), 7)
	landingAssertErr(t, err, "no running certification")
	if len(*calls) != 0 {
		t.Fatalf("requested again: %v", *calls)
	}
}

func TestCertificationOfAnOlderHeadDoesNotCountForTheNewHead(t *testing.T) {
	defer landingStubGuard(t)
	root := t.TempDir()
	locks := filepath.Join(root, "locks")
	if err := os.Mkdir(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	old := P
	P = &Project{Name: "gadgets", Data: root, Cfg: config.Default()}
	t.Cleanup(func() { P = old })
	oldHead, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	release := LockPath(filepath.Join(locks, "cert-pr-7-"+oldHead+".lock"), true)
	defer release()
	if running, err := draftsRunningCerts(7, oldHead); err != nil || !running {
		t.Fatalf("held lock for the old head not seen as running: %v", err)
	}
	if running, err := draftsRunningCerts(7, newHead); err != nil || running {
		t.Fatal("old head's certification counted for the new head")
	}
}

func TestWatchDraftRequestsOnlyTheMissingRequiredCertificationTarget(t *testing.T) {
	defer landingStubGuard(t)
	c := NewFixture(t)
	landingDraftConfig(c, "", "", true)
	c.AppendConfig("\n[certification.slots]\ngeneric = [\"worker\"]\nmacos = [\"worker\"]\n[hosts.worker]\nplatform = \"macos-arm64\"\n")
	landingInProcess(c)
	head := strings.Repeat("a", 40)
	calls := landingPatchWatch(t, head, DraftsEvidence{true, CertStatuses{{"local-ci/generic", "success"}}, false})
	_, err := draftsWatch(context.Background(), 7)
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
	previous := NewMap("pr", 8, "head", old, "branch", "old-feature",
		"workflow", "pull_request.yml", "since", "2026-01-01T00:00:00Z", "suffix", "/ ready")
	cases := []struct {
		details *Map
		stale   bool
	}{
		{NewMap(), false},
		{NewMap("isDraft", true), true},
		{NewMap("state", "CLOSED"), true},
		{NewMap("state", "MERGED"), true},
		{NewMap("headRefOid", strings.Repeat("b", 40)), true},
		{NewMap("mergeable", "CONFLICTING"), true},
		{NewMap("mergeable", "UNKNOWN"), false},
	}
	for _, tc := range cases {
		c.WriteJSON(marker, previous)
		prev := NewMap("headRefOid", old, "isDraft", false).Update(tc.details)
		state := landingFakeDraft(c, head, landingDraftOpts{Previous: prev, Statuses: landingBothCerts()})
		Unlink(state)
		landingRun(c, Opts{Check: true}, "finish-draft", "7")
		if Exists(state) != tc.stale {
			t.Fatalf("%s: ready=%v", JSONCompact(tc.details), Exists(state))
		}
		want := 8
		if tc.stale {
			want = 7
		}
		if IdxInt(c.ReadJSON(marker), "pr") != want {
			t.Fatalf("%s: marker %s", JSONCompact(tc.details), c.ReadFile(marker))
		}
	}
}

func Test48CapacityWaitLeavesAdmissionLockAvailable(t *testing.T) {
	c := NewFixture(t)
	head := strings.Repeat("d", 40)
	landingInstallGit(c, head)
	landingDraftConfig(c, "", "", false)
	state := landingFakeDraft(c, head, landingDraftOpts{Statuses: landingBothCerts()})
	landingRun(c, Opts{Check: true}, "finish-draft", "7")
	if Exists(state) {
		t.Fatal("ready without capacity")
	}
	release := Raises(func() { LockPath(c.DataPath("locks", "draft-admission.lock"), false)() })
	if release != nil {
		t.Fatalf("admission lock held: %v", release.Msg)
	}
}

func TestFinishDraftRejectsStaleReviewAndMissingCertification(t *testing.T) {
	c := NewFixture(t)
	landingDraftConfig(c, "", "", true)
	for _, stale := range []bool{false, true} {
		statuses := landingStatuses("local-ci/generic", "success")
		o := landingDraftOpts{Statuses: statuses}
		if stale {
			o.Statuses = append(statuses, NewMap("context", "local-ci/macos", "state", "success"))
			o.ReviewHead = strings.Repeat("b", 40)
		}
		state := landingFakeDraft(c, strings.Repeat("a", 40), o)
		result := landingTry(c, "finish-draft", "7")
		if result.Code != 1 || !strings.Contains(result.Stdout, "ATTENTION") {
			t.Fatalf("stale=%v: %d %s %s", stale, result.Code, result.Stdout, result.Stderr)
		}
		if Exists(state) || Exists(c.DataPath("train.json")) {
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
		inv.Printf("%s\n", JSONCompact(NewMap("base", inv.Args[1], "head", inv.Args[2], "layers", []any{"generic"})))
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
	state := landingFakeDraft(c, head, landingDraftOpts{ReviewHead: other, Pending: true, Statuses: landingBothCerts()})
	stale := landingTry(c, "finish-draft", "--independent-review", other, "7")
	if !strings.Contains(stale.Stdout, "full published draft head SHA") {
		t.Fatalf("stdout: %s %s", stale.Stdout, stale.Stderr)
	}
	blocked := landingTry(c, "finish-draft", "7")
	if !strings.Contains(blocked.Stdout, "review couldn't start") {
		t.Fatalf("stdout: %s %s", blocked.Stdout, blocked.Stderr)
	}
	if Exists(state) || Exists(filepath.Join(c.Root, "review-requests")) {
		t.Fatal("admitted or requested a review")
	}
	landingFakeDraft(c, head, landingDraftOpts{ReviewHead: other, Pending: true, Unresolved: true})
	blocked = landingTry(c, "finish-draft", "--independent-review", head, "7")
	if !strings.Contains(blocked.Stdout, "clear any other review blockers") {
		t.Fatalf("stdout: %s %s", blocked.Stdout, blocked.Stderr)
	}
	if Exists(state) {
		t.Fatal("admitted with blockers")
	}
	landingFakeDraft(c, head, landingDraftOpts{ReviewHead: other, Pending: true, Statuses: landingBothCerts()})
	landingRun(c, Opts{Check: true}, "finish-draft", "--independent-review", head, "7")
	if !Exists(state) {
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
	row := Idx(c.ReadJSON(train), 0).(*Map)
	if row.Get("head") != head || !IsDir(row.Str("worktree")) {
		t.Fatalf("row %s", JSONCompact(row))
	}
	landingCmd(c, "finish-draft", "7")
	landingCmd(c, "train", "add", "7")
	AssertEqualJSON(t, c.ReadJSON(train), []any{row})
	Unlink(train)
	landingCmd(c, "train", "add", "7")
	if IdxStr(c.ReadJSON(train), 0, "worktree") != row.Str("worktree") {
		t.Fatal("worktree changed")
	}
}

func landingBotFields() *Map {
	return NewMap("author", NewMap("__typename", "Bot", "login", "github-actions"), "headRefName", "automation/refresh")
}

func TestReadyBotNeedsExactHeadAdmissionBeforeTrainEnqueue(t *testing.T) {
	c := NewFixture(t)
	branch := "automation/refresh"
	bot := landingBotFields()
	c.AppendConfig("\nbot_branches = {\"app/github-actions\" = [\"automation/refresh\"]}\n")
	head := strings.Repeat("d", 40)
	landingInstallGit(c, head).publish(branch, head)
	landingDraftConfig(c, "", "", true)
	statuses := landingBothCerts()
	state := landingFakeDraft(c, head, landingDraftOpts{PRFields: bot, Statuses: statuses, ReviewHead: strings.Repeat("b", 40)})
	c.WriteFile(state, "")
	for _, args := range [][]string{{"train", "add", "7"}, {"handoff", "7"}} {
		rejected := landingTry(c, args...)
		if rejected.Code == 0 || !strings.Contains(rejected.Stdout+rejected.Stderr, "needs readiness admission") {
			t.Fatalf("%v: %d %s %s", args, rejected.Code, rejected.Stdout, rejected.Stderr)
		}
		if !Exists(state) {
			t.Fatal("ready state changed")
		}
	}
	rejected := landingTry(c, "finish-draft", "7")
	if !strings.Contains(rejected.Stdout, "review couldn't start") {
		t.Fatalf("stdout: %s %s", rejected.Stdout, rejected.Stderr)
	}
	train := c.DataPath("train.json")
	if Exists(state) || Exists(train) { // initial ready PR was converted to draft
		t.Fatal("not converted to draft or registered")
	}
	landingFakeDraft(c, head, landingDraftOpts{PRFields: bot, Statuses: statuses[:1]})
	rejected = landingTry(c, "finish-draft", "7")
	if !strings.Contains(rejected.Stdout, "no running certification") || Exists(state) || Exists(train) {
		t.Fatalf("stdout: %s %s", rejected.Stdout, rejected.Stderr)
	}
	landingFakeDraft(c, head, landingDraftOpts{PRFields: bot, Statuses: statuses})
	landingRun(c, Opts{Check: true}, "finish-draft", "7")
	if !Exists(state) {
		t.Fatal("not admitted")
	}
	rows := asList(c.ReadJSON(train))
	if len(rows) != 1 || IdxStr(rows[0], "head") != head {
		t.Fatalf("train %v", rows)
	}
	landingRun(c, Opts{Check: true}, "finish-draft", "7")
	landingRun(c, Opts{Check: true}, "train", "add", "7")
	AssertEqualJSON(t, c.ReadJSON(train), rows)

	outcome := func(sha string) string {
		landingInProcess(c)
		r, _, _, err := landingEnqueueResult(context.Background(), 7, sha, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r.String()
	}
	receipt := filepath.Join(c.Root, "merged-head")
	if got := outcome(head); got != "RECHECK" || Exists(receipt) {
		t.Fatalf("outcome %s", got)
	}
	c.WriteFile(filepath.Join(c.Root, "required-checks-passed"), "")
	if got := outcome(head); got != "QUEUED" || c.ReadFile(receipt) != head {
		t.Fatalf("outcome %s", got)
	}
	landingFakeDraft(c, strings.Repeat("c", 40), landingDraftOpts{PRFields: bot, Statuses: statuses})
	if got := outcome(strings.Repeat("c", 40)); got != "STOPPED" || c.ReadFile(receipt) != head {
		t.Fatalf("outcome %s", got)
	}
}

func TestFinishDraftLeavesUnallowlistedOrProtectedBotPrsUntouched(t *testing.T) {
	c := NewFixture(t)
	bot := landingBotFields()
	head := strings.Repeat("a", 40)
	state := landingFakeDraft(c, head, landingDraftOpts{PRFields: bot})
	c.WriteFile(state, "")
	denied := landingTry(c, "finish-draft", "7")
	if denied.Code == 0 || !Exists(state) {
		t.Fatalf("not denied: %s", denied.Stdout)
	}
	c.AppendConfig("\nbot_branches = {\"app/github-actions\" = [\"automation/refresh\"]}\n")
	for _, changes := range []*Map{
		NewMap("author", NewMap("__typename", "User", "login", "github-actions")),
		NewMap("author", NewMap("__typename", "Bot", "login", "another-app")),
		NewMap("headRefName", "automation/refresh-extra"),
		NewMap("isCrossRepository", true),
		NewMap("baseRefName", "other"),
		NewMap("labels", NewMap("nodes", []any{NewMap("name", "hands-off")}, "pageInfo", NewMap("hasNextPage", false))),
		NewMap("mergeQueueEntry", NewMap("position", 1)),
		NewMap("autoMergeRequest", NewMap("enabledAt", "2026-01-01T00:00:00Z")),
	} {
		landingFakeDraft(c, head, landingDraftOpts{PRFields: bot.Copy().Update(changes)})
		denied := landingTry(c, "finish-draft", "7")
		if denied.Code == 0 || !Exists(state) || Exists(c.DataPath("train.json")) {
			t.Fatalf("%s: not denied: %s %s", JSONCompact(changes), denied.Stdout, denied.Stderr)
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
	landingInstallGit(c, head)
	git := landingInstallGit(c, head)
	c.WriteFile(landingFakeDraft(c, head, landingDraftOpts{}), "")
	landingCmd(c, "train", "add", "7")
	path := c.DataPath("train.json")
	row := Idx(c.ReadJSON(path), 0).(*Map)
	wt := row.Str("worktree")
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
		c.WriteJSON(path, []any{row.Copy().UpdateKV("stage", "blocked", "note", "missing wheel")})
		if step.advance {
			head = fmt.Sprintf("%040x", i+1)
			git.commit(wt, head)
			c.WriteFile(landingFakeDraft(c, head, landingDraftOpts{}), "")
		}
		result := landingTry(c, step.args...)
		if result.Code != 0 {
			t.Fatalf("%v: %s %s", step.args, result.Stdout, result.Stderr)
		}
		rows := asList(c.ReadJSON(path))
		if len(rows) != 1 {
			t.Fatalf("rows %v", rows)
		}
		current := rows[0].(*Map)
		if current.Get("head") != head || current.Get("stage") != "new" || current.Get("worktree") != wt ||
			current.Get("token") == row.Get("token") || current.Has("note") {
			t.Fatalf("%v: %s", step.args, JSONCompact(current))
		}
		row = current
	}
	result := landingTry(c, "train", "retry", "7")
	if result.Code == 0 || !strings.Contains(result.Stderr, "no blocked landing train entry") {
		t.Fatalf("%d %s", result.Code, result.Stderr)
	}
	AssertEqualJSON(t, c.ReadJSON(path), []any{row})
}
