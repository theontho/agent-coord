package main

// Draft adoption tests (ProjectCLI in test_coordinator.py).

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestOptionalPlatformErrorsDoNotBlockReadiness(t *testing.T) {
	defer landingStubGuard(t)
	WithProject(t, "[drafts]\nrequired_statuses = [\"local-ci/generic\"]\n", "")
	ok := func(extra ...string) *Map {
		m := NewMap("local-ci/generic", "success")
		for i := 0; i+1 < len(extra); i += 2 {
			m.Set(extra[i], extra[i+1])
		}
		return m
	}
	if !draftsComplete(DraftsEvidence{true, ok("local-ci/macos-arm64", "error"), false}, nil) {
		t.Fatal("optional platform error blocked readiness")
	}
	if draftsComplete(DraftsEvidence{true, ok("local-ci/macos-arm64", "failure"), false}, nil) {
		t.Fatal("a failure must block")
	}
	if draftsComplete(DraftsEvidence{true, NewMap("local-ci/generic", "error"), false}, nil) {
		t.Fatal("an error on a required status must block")
	}
	if draftsComplete(DraftsEvidence{true, ok("local-ci/windows-x64", "pending"), false}, nil) {
		t.Fatal("pending must block")
	}
}

func landingPatchWatch(t *testing.T, head string, evidence DraftsEvidence) *[][]any {
	calls := &[][]any{}
	Patch(t, &draftsLandingPr, func(pr int, draft bool) *Map { return NewMap("headRefOid", head) })
	Patch(t, &draftsEvidence, func(pr int, h string, s ReviewState) DraftsEvidence { return evidence })
	Patch(t, &draftsReviewState, func(pr int, h string, row *Map) ReviewState { return ReviewStateSettled })
	Patch(t, &draftsRequestCertification, func(pr int, h string, targets []string) int {
		*calls = append(*calls, []any{pr, h, targets})
		return 4242
	})
	Patch(t, &draftsSleep, func(float64) {})
	return calls
}

func TestFinishDraftRequestsMissingCertificationOncePerHead(t *testing.T) {
	defer landingStubGuard(t)
	c := NewFixture(t)
	landingDraftConfig(c, "", "", true)
	landingInProcess(c)
	head := strings.Repeat("a", 40)
	calls := landingPatchWatch(t, head, DraftsEvidence{true, NewMap(), false})
	landingAssertRaises(t, "ValueError", "no running certification", func() { draftsWatch(7) })
	if want := [][]any{{7, head, []string{}}}; !reflect.DeepEqual(*calls, want) {
		t.Fatalf("requests %v", *calls)
	}
	*calls = nil
	landingAssertRaises(t, "ValueError", "no running certification", func() { draftsWatch(7) })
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
	P = &Project{Name: "gadgets", Data: root, Settings: NewMap(), Hosts: NewMap()}
	t.Cleanup(func() { P = old })
	oldHead, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	release := LockPath(filepath.Join(locks, "cert-pr-7-"+oldHead+".lock"), true)
	defer release()
	if !draftsRunningCerts(7, oldHead) {
		t.Fatal("held lock for the old head not seen as running")
	}
	if draftsRunningCerts(7, newHead) {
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
	calls := landingPatchWatch(t, head, DraftsEvidence{true, NewMap("local-ci/generic", "success"), false})
	landingAssertRaises(t, "ValueError", "local-ci/generic", func() { draftsWatch(7) })
	if want := [][]any{{7, head, []string{"macos"}}}; !reflect.DeepEqual(*calls, want) {
		t.Fatalf("requests %v", *calls)
	}
}

func Test47FinishDraftHandsCapacityWaitToTrainAndLaterAdmits(t *testing.T) {
	c := NewFixture(t)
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
	result := landingRun(c, Opts{Check: true, Timeout: 5e9}, "finish-draft", "7")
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

func Test48StaleReadyMarkerDoesNotHoldAdmission(t *testing.T) {
	c := NewFixture(t)
	_, head := landingCreateGit(c, "", "")
	landingGit(c, "switch", "trunk")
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
		landingRun(c, Opts{Check: true, Timeout: 5e9}, "finish-draft", "7")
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
	_, head := landingCreateGit(c, "", "")
	landingGit(c, "switch", "trunk")
	landingDraftConfig(c, "", "", false)
	state := landingFakeDraft(c, head, landingDraftOpts{Statuses: landingBothCerts()})
	landingRun(c, Opts{Check: true, Timeout: 5e9}, "finish-draft", "7")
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
			result := landingTryTimeout(c, 5, "watch-draft", "7")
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
	_, head := landingCreateGit(c, "feature.txt", "")
	landingGit(c, "switch", "trunk")
	base := landingGit(c, "rev-parse", "HEAD")
	landingGit(c, "push", "origin", "feature:refs/pull/7/head")
	landingDraftConfig(c, "4", "0.2", true)
	landingFakeDraft(c, head, landingDraftOpts{Base: base, ReviewAfter: 5})
	c.AppendConfig(`
[certification]
ready_router = ["python3", "-c", "import json,sys; print(json.dumps(dict(base=sys.argv[1], head=sys.argv[2], layers=['generic'])))", "{base}", "{head}"]
[certification.slots]
`)
	result := landingRun(c, Opts{Timeout: 12e9}, "watch-draft", "7")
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
	_, head := landingCreateGit(c, "feature.txt", "")
	landingGit(c, "switch", "trunk")
	landingDraftConfig(c, "", "", true)
	other := strings.Repeat("b", 40)
	state := landingFakeDraft(c, head, landingDraftOpts{ReviewHead: other, Pending: true, Statuses: landingBothCerts()})
	stale := landingTry(c, "finish-draft", "7", "--independent-review", other)
	if !strings.Contains(stale.Stdout, "full published draft head SHA") {
		t.Fatalf("stdout: %s %s", stale.Stdout, stale.Stderr)
	}
	blocked := landingTryTimeout(c, 5, "finish-draft", "7")
	if !strings.Contains(blocked.Stdout, "review couldn't start") {
		t.Fatalf("stdout: %s %s", blocked.Stdout, blocked.Stderr)
	}
	if Exists(state) || Exists(filepath.Join(c.Root, "review-requests")) {
		t.Fatal("admitted or requested a review")
	}
	landingFakeDraft(c, head, landingDraftOpts{ReviewHead: other, Pending: true, Unresolved: true})
	blocked = landingTryTimeout(c, 5, "finish-draft", "7", "--independent-review", head)
	if !strings.Contains(blocked.Stdout, "clear any other review blockers") {
		t.Fatalf("stdout: %s %s", blocked.Stdout, blocked.Stderr)
	}
	if Exists(state) {
		t.Fatal("admitted with blockers")
	}
	landingFakeDraft(c, head, landingDraftOpts{ReviewHead: other, Pending: true, Statuses: landingBothCerts()})
	landingRun(c, Opts{Check: true, Timeout: 5e9}, "finish-draft", "7", "--independent-review", head)
	if !Exists(state) {
		t.Fatal("not admitted")
	}
	if note := c.ReadFile(filepath.Join(c.Root, "ready-notes")); !strings.Contains(note, "couldn't start before the timeout on `"+head+"`") {
		t.Fatalf("note %s", note)
	}
}

func TestFinishDraftRecoversMissingTrainRegistrationForReadyPr(t *testing.T) {
	c := NewFixture(t)
	_, head := landingCreateGit(c, "", "")
	landingGit(c, "switch", "trunk")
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
	_, head := landingCreateGit(c, "", branch)
	landingGit(c, "switch", "trunk")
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
	rejected := landingTryTimeout(c, 5, "finish-draft", "7")
	if !strings.Contains(rejected.Stdout, "review couldn't start") {
		t.Fatalf("stdout: %s %s", rejected.Stdout, rejected.Stderr)
	}
	train := c.DataPath("train.json")
	if Exists(state) || Exists(train) { // initial ready PR was converted to draft
		t.Fatal("not converted to draft or registered")
	}
	landingFakeDraft(c, head, landingDraftOpts{PRFields: bot, Statuses: statuses[:1]})
	rejected = landingTryTimeout(c, 5, "finish-draft", "7")
	if !strings.Contains(rejected.Stdout, "no running certification") || Exists(state) || Exists(train) {
		t.Fatalf("stdout: %s %s", rejected.Stdout, rejected.Stderr)
	}
	landingFakeDraft(c, head, landingDraftOpts{PRFields: bot, Statuses: statuses})
	landingRun(c, Opts{Check: true, Timeout: 5e9}, "finish-draft", "7")
	if !Exists(state) {
		t.Fatal("not admitted")
	}
	rows := asList(c.ReadJSON(train))
	if len(rows) != 1 || IdxStr(rows[0], "head") != head {
		t.Fatalf("train %v", rows)
	}
	landingRun(c, Opts{Check: true, Timeout: 5e9}, "finish-draft", "7")
	landingRun(c, Opts{Check: true, Timeout: 5e9}, "train", "add", "7")
	AssertEqualJSON(t, c.ReadJSON(train), rows)

	outcome := func(sha string) string {
		if !landingIsGo() {
			script := "import sys\nimport runtime\n" +
				"runtime.P = runtime.Project('gadgets', config_file=sys.argv[1], data_dir=sys.argv[2])\n" +
				"from landing import enqueue_result\nprint(enqueue_result(7, sys.argv[3])[0].name)\n"
			cmd := exec.Command("python3", "-c", script, c.Config, c.Data, sha)
			cmd.Dir, cmd.Env = toolDir(), c.Env
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(string(out))
		}
		landingInProcess(c)
		r, _, _ := landingEnqueueResult(7, sha, false, nil)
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
	denied := landingTryTimeout(c, 5, "finish-draft", "7")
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
		denied := landingTryTimeout(c, 5, "finish-draft", "7")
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
	_, head := landingCreateGit(c, "", "")
	landingGit(c, "switch", "trunk")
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
	for _, step := range steps {
		c.WriteJSON(path, []any{row.Copy().UpdateKV("stage", "blocked", "note", "missing wheel")})
		if step.advance {
			c.Git(wt, "commit", "--allow-empty", "-m", "New PR head")
			c.Git(wt, "push", "origin", "feature")
			head = c.Git(wt, "rev-parse", "HEAD")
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
