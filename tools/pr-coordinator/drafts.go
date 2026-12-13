package main

// Verify and adopt a draft without bypassing the landing train.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// DraftsEvidence is evidence()'s (accepted, statuses, running) tuple.
type DraftsEvidence struct {
	Accepted bool
	Statuses *Map
	Running  bool
}

// Patchable for tests (mock.patch.object(drafts, ...)).
var (
	draftsLandingPr            func(pr int, draft bool) *Map
	draftsEvidence             func(pr int, head string, state ReviewState) DraftsEvidence
	draftsReviewState          func(pr int, head string, row *Map) ReviewState
	draftsRequestCertification func(pr int, head string, targets []string) int
	draftsSleep                func(seconds float64)
	draftsMonotonic            func() float64
	draftsGh                   func(o RunOpts, args ...string) *Proc
)

func init() {
	draftsLandingPr = draftsLandingPrImpl
	draftsEvidence = draftsEvidenceImpl
	draftsReviewState = certPolicyReviewState
	draftsRequestCertification = draftsRequestCertificationImpl
	draftsSleep = sleepSeconds
	draftsMonotonic = func() float64 { return float64(app.Clock.Now().UnixNano()) / 1e9 }
	draftsGh = Gh
	for _, name := range []string{"handoff", "watch-draft", "finish-draft"} {
		command := name
		registerCommand(command, func(args []string) int { return draftsMain(command, args) })
	}
}

func draftsLandingPrImpl(pr int, draft bool) *Map {
	row := landingReview(pr)
	var stack *Stack
	if !draft && !JSONEqual(Idx(row, "baseRefName"), P.Base) && landingOwnerAuthored(row) {
		stack = stackLookup(pr)
	}
	o := DefaultEligible()
	o.Draft, o.Stack = draft, stack
	if !landingEligible(row, o) {
		panic(ValueError("not an eligible owner or allowlisted bot PR in the expected draft state"))
	}
	return row
}

func draftsReadyPr(pr int) *Map {
	row := draftsLandingPr(pr, false)
	if !landingBotAdmitted(pr, row) {
		panic(ValueError("bot PR head needs readiness admission via finish-draft"))
	}
	return row
}

// draftsHandoff submits a ready PR at head ("" means its current head).
func draftsHandoff(pr int, head string) int {
	row := draftsReadyPr(pr)
	if head == "" {
		head = IdxStr(row, "headRefOid")
	}
	if !JSONEqual(Idx(row, "headRefOid"), head) {
		panic(ValueError("head changed before handoff"))
	}
	if trainRegistered(pr, head) {
		fmt.Fprintf(app.Stdout, "#%d already registered with the landing train at %s.\n", pr, pyPrefix(head, 9))
		return 0
	}
	wt, _ := draftsHandoffWorktree(pr, head)
	return draftsSubmit(pr, wt, head, TrainRegisterOpts{})
}

func draftsSubmit(pr int, wt, head string, o TrainRegisterOpts) int {
	trainRegister(pr, wt, head, o)
	return 0
}

// draftsHandoffWorktree returns the train worktree and branch; head ""
// skips the head check.
func draftsHandoffWorktree(pr int, head string) (string, string) {
	release := Locked(fmt.Sprintf("worktree-pr-%d.lock", pr), true, "")
	defer release()
	row := IdxMap(landingJSONGh("pr", "view", strconv.Itoa(pr), "--json", "headRefName,headRefOid"))
	if head != "" && !JSONEqual(Idx(row, "headRefOid"), head) {
		panic(ValueError("head changed before handoff"))
	}
	return worktreesPrepare(pr, row, "train"), IdxStr(row, "headRefName")
}

// draftsPyInt is int(value) for the values a state row can hold; ok=false
// stands for the TypeError/ValueError Python raises.
func draftsPyInt(v any) (int, bool) {
	switch x := v.(type) {
	case string:
		var n int
		if e := Try(func() { n = parseInt(x) }, "ValueError"); e != nil {
			return 0, false
		}
		return n, true
	case float64:
		return int(x), true
	}
	return AsInt(v)
}

func draftsRunningCerts(pr int, head string) bool {
	if e := Try(func() {
		release := Locked(fmt.Sprintf("cert-pr-%d-%s.lock", pr, head), false, "")
		release()
	}, "BlockingIOError"); e != nil {
		return true
	}
	marker, _ := Load(certPolicyReviewMarker(pr), NewMap()).(*Map)
	if JSONEqual(marker.Get("head"), head) {
		attempt, _ := marker.GetOr("route_attempt", NewMap()).(*Map)
		if reconcileCertPid(attempt, false) != 0 {
			return true
		}
	}
	state, _ := Load(filepath.Join(P.Data, "state.json"), NewMap()).(*Map)
	certs, _ := state.GetOr("certs", []any{}).([]any)
	for _, r := range certs {
		row, _ := r.(*Map)
		sha := row.Get("sha")
		st := row.Get("status")
		if !JSONEqual(row.Get("pr"), pr) || !(sha == head || sha == pyPrefix(head, 9)) || (st != "queued" && st != "running") {
			continue
		}
		raw, ok := row.Lookup("pid")
		if !ok {
			continue
		}
		pid, ok := draftsPyInt(raw)
		if !ok || pid <= 0 {
			continue
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		err = proc.Signal(syscall.Signal(0))
		if err == nil || errors.Is(err, syscall.EPERM) {
			return true
		}
	}
	return false
}

func draftsEvidenceImpl(pr int, head string, state ReviewState) DraftsEvidence {
	return DraftsEvidence{state.Settled(), certPolicyStatuses(head), draftsRunningCerts(pr, head)}
}

func draftsBaseHead(pr int, head string) string {
	row := landingJSONGh("pr", "view", strconv.Itoa(pr), "--json", "baseRefOid,headRefOid")
	if !JSONEqual(Idx(row, "headRefOid"), head) {
		panic(ValueError("head changed while checking the certification plan"))
	}
	return IdxStr(row, "baseRefOid")
}

func draftsRequired() map[string]bool {
	out := map[string]bool{}
	for _, c := range asList(P.Get("drafts", "required_statuses", []any{})) {
		out[Str(c)] = true
	}
	return out
}

// draftsBlocking returns the certifications that stop readiness: any test
// failure, or an error on a required one. An error on an optional platform
// (host offline, infrastructure) only means hosted CI covers it.
func draftsBlocking(statuses *Map) *Map {
	required := map[string]bool{}
	if !certPolicyRouted() {
		required = draftsRequired()
	}
	out := NewMap()
	for _, context := range statuses.Keys() {
		state := statuses.Get(context)
		if state == "failure" || (state == "error" && required[context]) {
			out.Set(context, state)
		}
	}
	return out
}

func draftsComplete(result DraftsEvidence, planned *bool) bool {
	if !result.Accepted {
		return false
	}
	statuses := result.Statuses
	if planned != nil {
		if !*planned {
			return false
		}
	} else {
		if statuses.Len() == 0 {
			return false
		}
		for context := range draftsRequired() {
			if statuses.Get(context) != "success" {
				return false
			}
		}
	}
	for _, v := range statuses.Values() {
		if v == "pending" {
			return false
		}
	}
	return draftsBlocking(statuses).Len() == 0 && !result.Running
}

func draftsRequestCertificationImpl(pr int, head string, targets []string) int {
	log := filepath.Join(P.Data, "logs", fmt.Sprintf("cert-pr-%d-%s-auto.log", pr, pyPrefix(head, 9)))
	MkdirMode(filepath.Dir(log), 0o777, true, true)
	out, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o666)
	if err != nil {
		panic(FromOSError(err, log))
	}
	defer out.Close()
	argv := CLI(append([]string{"cert-pr", "--head", head, strconv.Itoa(pr)}, targets...)...)
	proc, err := app.Runner.Start(context.Background(), &Cmd{Args: argv, Stdout: out, Stderr: out, NewSession: true})
	if err != nil {
		panic(FromOSError(err, argv[0]))
	}
	go proc.Wait()
	return proc.Pid()
}

func draftsMarker(pr int, head string) (string, *Map) {
	path := certPolicyReviewMarker(pr)
	marker, _ := Load(path, NewMap()).(*Map)
	if marker == nil || !JSONEqual(marker.Get("head"), head) {
		marker = NewMap("head", head)
	}
	return path, marker
}

func draftsAwaitReview(pr int, head string) {
	release := Locked(fmt.Sprintf("draft-prerequisites-%d.lock", pr), true, "")
	defer release()
	row := draftsLandingPr(pr, true)
	if !JSONEqual(Idx(row, "headRefOid"), head) {
		return
	}
	state := draftsReviewState(pr, head, row)
	if state.Settled() {
		return
	}
	if state == ReviewStateBlocked {
		panic(ValueError(fmt.Sprintf("review on %s has unresolved threads or required approvals", pyPrefix(head, 9))))
	}
	path, marker := draftsMarker(pr, head)
	now := UnixNow()
	if !marker.Has("review_wait_since") {
		marker.Set("review_wait_since", now)
		Save(path, marker)
	}
	since, _ := AsFloat(marker.Get("review_wait_since"))
	if now-since >= certPolicyReviewStartSeconds() {
		if state == ReviewStateInProgress {
			panic(ValueError(fmt.Sprintf("Copilot review has not completed on %s; a review is still in progress", pyPrefix(head, 9))))
		}
		panic(ValueError(fmt.Sprintf("Copilot review couldn't start on %s before the review-start timeout; "+
			"record a clean independent review for this head and clear any other review blockers", pyPrefix(head, 9))))
	}
	if state == ReviewStateMissing && !Truthy(marker.Get("review")) {
		reviewer := Str(P.Get("drafts", "reviewer", "@copilot"))
		draftsGh(RunOpts{Check: true, Timeout: 90}, "pr", "edit", strconv.Itoa(pr), "--add-reviewer", reviewer)
		marker.Set("review", true)
		Save(path, marker)
		fmt.Fprintf(app.Stdout, "PR #%d head %s: requested %s review\n", pr, pyPrefix(head, 9), reviewer)
	}
}

func draftsRecordIndependentReview(pr int, head string) {
	func() {
		release := Locked(fmt.Sprintf("draft-prerequisites-%d.lock", pr), true, "")
		defer release()
		row := draftsLandingPr(pr, true)
		if !JSONEqual(Idx(row, "headRefOid"), head) {
			panic(ValueError("--independent-review must match the full published draft head SHA"))
		}
		path, marker := draftsMarker(pr, head)
		marker.Set("independent_review", true)
		Save(path, marker)
	}()
	fmt.Fprintf(app.Stdout, "PR #%d head %s: recorded clean independent review\n", pr, pyPrefix(head, 9))
}

// draftsRequestMissing requests certification of missing targets; base ""
// means None (no ready router).
func draftsRequestMissing(pr int, head string, result DraftsEvidence, base *string) bool {
	accepted, statuses, running := result.Accepted, result.Statuses, result.Running
	mapping, _ := P.Get("drafts", "status_targets", NewMap()).(*Map)
	missing := map[string]bool{}
	for c := range draftsRequired() {
		if !statuses.Has(c) {
			missing[c] = true
		}
	}
	slots, _ := P.Get("certification", "slots", NewMap()).(*Map)
	layers, _ := P.Get("certification", "layers", NewMap()).(*Map)
	missingTargets := map[string]bool{}
	for _, target := range slots.Keys() {
		layer := Str(layers.GetOr(target, target))
		contexts := map[string]bool{}
		if layer == "platform" {
			for _, host := range asList(slots.Get(target)) {
				contexts[P.CertPrefix+Str(IdxMap(P.Hosts, Str(host)).GetOr("platform", ""))] = true
			}
		} else {
			contexts[P.CertPrefix+layer] = true
		}
		for key := range missing {
			if (mapping.Has(key) && JSONEqual(mapping.Get(key), target)) || (!mapping.Has(key) && contexts[key]) {
				missingTargets[target] = true
				break
			}
		}
	}
	if accepted && (running || (base == nil && statuses.Len() > 0 && len(missingTargets) == 0)) {
		return false
	}
	release := Locked(fmt.Sprintf("draft-prerequisites-%d.lock", pr), true, "")
	defer release()
	path, marker := draftsMarker(pr, head)
	row := draftsLandingPr(pr, true)
	if !JSONEqual(Idx(row, "headRefOid"), head) {
		return false
	}
	requested := asList(marker.GetOr("cert", []any{}))
	requestedSet := map[string]bool{}
	for _, r := range requested {
		requestedSet[Str(r)] = true
	}
	targets := []string{}
	for t := range missingTargets {
		if !requestedSet[t] {
			targets = append(targets, t)
		}
	}
	sort.Strings(targets)
	requestDefault := statuses.Len() == 0 && len(requested) == 0
	routeAttempt, _ := marker.GetOr("route_attempt", NewMap()).(*Map)
	var wantBase any
	if base != nil {
		wantBase = *base
	}
	if !JSONEqual(routeAttempt.Get("base"), wantBase) {
		routeAttempt = NewMap()
	}
	requestCert := accepted && draftsReviewState(pr, head, row).Settled() && !running
	if requestCert {
		if base != nil {
			requests, _ := AsFloat(routeAttempt.GetOr("requests", 0))
			requestCert = draftsPlanOutcome(pr, head, *base) == "" && requests < 2 && reconcileCertPid(routeAttempt, false) == 0
		} else {
			requestCert = requestDefault || (len(targets) > 0 && !requestedSet["*"])
		}
	}
	if !requestCert || draftsRunningCerts(pr, head) {
		return false
	}
	if base != nil || requestDefault {
		targets = []string{}
	}
	suffix := ""
	if len(targets) > 0 {
		suffix = " (" + strings.Join(targets, ", ") + ")"
	}
	fmt.Fprintf(app.Stdout, "PR #%d head %s: requesting certification%s\n", pr, pyPrefix(head, 9), suffix)
	pid := draftsRequestCertification(pr, head, targets)
	if base == nil {
		add := ToAny(targets)
		if len(add) == 0 {
			add = []any{"*"}
		}
		marker.Set("cert", append(append([]any{}, requested...), add...))
	} else {
		requests := routeAttempt.GetOr("requests", 0)
		next := any(nil)
		if n, ok := requests.(int); ok {
			next = n + 1
		} else {
			f, _ := AsFloat(requests)
			next = f + 1
		}
		marker.Set("route_attempt", NewMap("base", *base, "pid", pid, "requests", next))
	}
	Save(path, marker)
	return true
}

func draftsFloatSetting(section, key string, def any) float64 {
	f, _ := AsFloat(P.Get(section, key, def))
	return f
}

// draftsWatch waits for settled exact-head review and certification and
// returns the head.
func draftsWatch(pr int) string {
	interval := draftsFloatSetting("drafts", "poll_seconds", 120)
	grace := draftsFloatSetting("drafts", "idle_seconds", 480)
	var idleSince *float64
	previousHead := ""
	deadline := draftsMonotonic() + draftsFloatSetting("drafts", "watch_timeout", 21600)
	for {
		if draftsMonotonic() >= deadline {
			panic(ValueError("timed out waiting for settled review and certification"))
		}
		row := draftsLandingPr(pr, true)
		head := IdxStr(row, "headRefOid")
		state := draftsReviewState(pr, head, row)
		if !state.Settled() {
			draftsAwaitReview(pr, head)
			idleSince = nil
			draftsSleep(interval)
			continue
		}
		var base *string
		if certPolicyRouted() {
			b := draftsBaseHead(pr, head)
			base = &b
		}
		result := draftsEvidence(pr, head, state)
		outcome := ""
		if base != nil {
			outcome = draftsPlanOutcome(pr, head, *base)
		}
		if outcome == "failure" {
			panic(ValueError(fmt.Sprintf("local tests failed on %s", pyPrefix(head, 9))))
		}
		var planned *bool
		if base != nil {
			p := outcome == "complete"
			planned = &p
		}
		if previousHead != head || result.Running {
			idleSince = nil
		}
		previousHead = head
		if draftsComplete(result, planned) && JSONEqual(Idx(draftsLandingPr(pr, true), "headRefOid"), head) {
			fmt.Fprintf(app.Stdout, "PR %d head %s: review and certification plan settled\n", pr, pyPrefix(head, 9))
			return head
		}
		statuses, running := result.Statuses, result.Running
		if !running && draftsBlocking(statuses).Len() > 0 {
			panic(ValueError(fmt.Sprintf("certification failed on %s: %s", pyPrefix(head, 9), Repr(statuses))))
		}
		if draftsRequestMissing(pr, head, result, base) {
			idleSince = nil
			draftsSleep(interval)
			continue
		}
		if !running {
			if idleSince == nil {
				now := draftsMonotonic()
				idleSince = &now
			}
			if draftsMonotonic()-*idleSince >= grace {
				panic(ValueError(fmt.Sprintf("no running certification on %s; exact-head review settled, statuses=%s",
					pyPrefix(head, 9), Repr(statuses))))
			}
		}
		draftsSleep(interval)
	}
}

// draftsWaitRegistered checks the previous admission once, with the
// admission lock held.
func draftsWaitRegistered() bool {
	marker := filepath.Join(P.Data, "ready-admission.json")
	previous := Load(marker, nil)
	if !Truthy(previous) {
		return true
	}
	row := landingReview(IdxInt(previous, "pr"))
	if row.Len() == 0 ||
		Idx(row, "state") != "OPEN" ||
		Truthy(Idx(row, "isDraft")) ||
		!JSONEqual(Idx(row, "headRefOid"), Idx(previous, "head")) ||
		// GitHub runs no pull_request workflow without a merge ref, so a
		// conflicted admission would hold every later admission forever.
		row.Get("mergeable") == "CONFLICTING" {
		Check(os.Remove(marker))
		return true
	}
	query := queryString(
		[2]any{"head_sha", Idx(previous, "head")},
		[2]any{"event", "pull_request"},
		[2]any{"created", ">=" + IdxStr(previous, "since")},
	)
	workflow := url.PathEscape(IdxStr(previous, "workflow"))
	runs := landingJSONGh("api", fmt.Sprintf("repos/%s/actions/workflows/%s/runs?%s", P.Repo, workflow, query))
	matches := func(r any) bool {
		row := r.(*Map)
		pulls, _ := row.Get("pull_requests").([]any)
		repoMap, _ := row.Get("head_repository").(*Map)
		repo := Str(repoMap.GetOr("full_name", ""))
		title, _ := row.GetOr("display_title", "").(string)
		if !JSONEqual(row.Get("head_sha"), Idx(previous, "head")) || !strings.HasSuffix(title, IdxStr(previous, "suffix")) {
			return false
		}
		for _, p := range pulls {
			if JSONEqual(Idx(p, "number"), Idx(previous, "pr")) {
				return true
			}
		}
		return len(pulls) == 0 && JSONEqual(row.Get("head_branch"), Idx(previous, "branch")) && casefold(repo) == casefold(P.Repo)
	}
	for _, r := range IdxList(runs, "workflow_runs") {
		if matches(r) {
			Check(os.Remove(marker))
			return true
		}
	}
	return false
}

// draftsTryAdmit marks a settled draft ready, or returns the reason
// admission is deferred ("" when admitted).
func draftsTryAdmit(pr int, head, branch string, active func() bool) string {
	if active == nil {
		active = trainAlways
	}
	values := map[string]any{"pr": pr}
	capacity := P.Command("landing", "ci_capacity", nil, values)
	if len(capacity) == 0 {
		panic(ValueError("landing.ci_capacity must be configured"))
	}
	capacity = append(capacity, P.Command("drafts", "capacity_args", nil, values)...)
	// Older project configs let the capacity command poll. Only the train may wait now.
	filtered := []string{}
	for _, arg := range capacity {
		if arg != "--wait" {
			filtered = append(filtered, arg)
		}
	}
	capacity = filtered
	reason, returned := "", false
	if e := Try(func() {
		release := Locked("draft-admission.lock", false, "")
		defer release()
		reason, returned = draftsAdmitLocked(pr, head, branch, active, capacity)
	}, "BlockingIOError"); e != nil {
		return "Another readiness admission is in progress"
	}
	if returned {
		return reason
	}
	if !JSONEqual(Idx(draftsReadyPr(pr), "headRefOid"), head) {
		panic(ValueError("head changed at readiness; not submitted to train"))
	}
	return ""
}

func draftsAdmitLocked(pr int, head, branch string, active func() bool, capacity []string) (string, bool) {
	if landingPaused() {
		return "PR readiness admission is paused", true
	}
	if !draftsWaitRegistered() {
		return "Waiting for the previous admission's ready workflow", true
	}
	code := Run(capacity, RunOpts{Cwd: P.Checkout, Timeout: 180}).Code
	if code == 3 {
		return "Waiting for spare readiness capacity", true
	}
	if code != 0 {
		panic(ValueError(fmt.Sprintf("capacity gate exited %d", code)))
	}
	var base *string
	var planned *bool
	if certPolicyRouted() {
		b := draftsBaseHead(pr, head)
		base = &b
		p := draftsPlanOutcome(pr, head, b) == "complete"
		planned = &p
	}
	row := draftsLandingPr(pr, true)
	state := draftsReviewState(pr, head, row)
	if !JSONEqual(Idx(row, "headRefOid"), head) || !draftsComplete(draftsEvidence(pr, head, state), planned) {
		panic(ValueError("exact-head review or certification changed"))
	}
	if state == ReviewStateStartTimeout {
		draftsGh(RunOpts{Check: true, Timeout: 90}, "pr", "comment", strconv.Itoa(pr), "--body",
			fmt.Sprintf("(AI): Copilot review couldn't start before the timeout on `%s`. "+
				"Clean independent review was recorded for this head.", head))
	}
	row = draftsLandingPr(pr, true)
	if !JSONEqual(Idx(row, "headRefOid"), head) || !draftsReviewState(pr, head, row).Settled() ||
		(base != nil && draftsBaseHead(pr, head) != *base) {
		panic(ValueError("draft head, review or certification base changed"))
	}
	if landingPaused() || !active() {
		return "PR readiness admission is paused or withdrawn", true
	}
	admission := ""
	if landingAllowedBot(row) {
		admission = landingBotAdmission(pr)
	}
	if admission != "" {
		if !JSONEqual(Idx(row, "headRefName"), branch) {
			panic(ValueError("bot PR branch changed before readiness"))
		}
		// Never reuse an earlier admission when re-admitting the same head.
		MkdirMode(filepath.Dir(admission), 0o700, false, true)
		Unlink(admission)
	}
	since := trainUTCStamp()
	draftsGh(RunOpts{Check: true, Timeout: 90}, "pr", "ready", strconv.Itoa(pr))
	if workflow := P.Get("drafts", "ready_workflow", nil); Truthy(workflow) {
		Save(filepath.Join(P.Data, "ready-admission.json"), NewMap(
			"pr", pr,
			"head", head,
			"branch", branch,
			"workflow", workflow,
			"since", since,
			"suffix", P.Get("drafts", "ready_run_suffix", "/ ready"),
		))
	}
	if admission != "" {
		ready := draftsLandingPr(pr, false)
		if !landingAllowedBot(ready) || !JSONEqual(Idx(ready, "headRefOid"), head) || !JSONEqual(Idx(ready, "headRefName"), branch) {
			panic(ValueError("bot PR head or eligibility changed at readiness"))
		}
		Save(admission, NewMap("head", head, "branch", branch))
	}
	return "", false
}

// draftsFinish adopts a draft (or a ready bot PR) after review and
// certification; independentReview "" means None.
func draftsFinish(pr int, independentReview string) int {
	release := Locked(fmt.Sprintf("finish-draft-%d.lock", pr), false, "")
	defer release()
	row := landingReview(pr)
	if !Truthy(Idx(row, "isDraft")) && landingAllowedBot(row) && !landingBotAdmitted(pr, row) {
		if !landingEligible(row, DefaultEligible()) {
			panic(ValueError("bot PR is not eligible for readiness admission"))
		}
		if landingPaused() || Truthy(Idx(row, "mergeQueueEntry")) || Truthy(Idx(row, "autoMergeRequest")) {
			panic(ValueError("cannot draft a bot PR while paused, queued or set to auto-merge"))
		}
		if independentReview != "" && !JSONEqual(Idx(row, "headRefOid"), independentReview) {
			panic(ValueError("--independent-review must match the full published head SHA"))
		}
		draftsGh(RunOpts{Check: true, Timeout: 90}, "pr", "ready", strconv.Itoa(pr), "--undo")
		if !JSONEqual(Idx(draftsLandingPr(pr, true), "headRefOid"), Idx(row, "headRefOid")) {
			panic(ValueError("bot PR head changed during conversion to draft"))
		}
		row = row.Copy().Set("isDraft", true)
	}
	if independentReview != "" {
		draftsRecordIndependentReview(pr, independentReview)
	}
	if !Truthy(Idx(row, "isDraft")) {
		marker, _ := Load(filepath.Join(P.Data, "ready-admission.json"), NewMap()).(*Map)
		head := ""
		if JSONEqual(marker.Get("pr"), pr) {
			head = IdxStr(marker, "head")
		}
		return draftsHandoff(pr, head)
	}
	head := draftsWatch(pr)
	wt, branch := draftsHandoffWorktree(pr, head)
	reason := draftsTryAdmit(pr, head, branch, nil)
	return draftsSubmit(pr, wt, head, TrainRegisterOpts{Readd: true, WaitReason: reason})
}

func draftsMain(command string, args []string) (code int) {
	cl := newCommandLine(command, "PR", localDesc(command))
	var independentReview string
	if command != "handoff" {
		cl.StringVar(&independentReview, "independent-review", "",
			"record a completed, clean independent review of the full exact head `SHA`")
	}
	rest, err := cl.Parse(args)
	if err == nil {
		err = wantArgs(rest, 1, 1, "PR")
	}
	var pr int
	if err == nil {
		pr, err = positionalInt("PR", rest[0])
	}
	if err == nil && pr < 1 {
		err = usagef("provide a positive PR number")
	}
	if err != nil {
		return cl.Fail(err)
	}
	if e := Try(func() {
		landingAssertOwner()
		switch command {
		case "finish-draft":
			code = draftsFinish(pr, independentReview)
		case "watch-draft":
			if independentReview != "" {
				draftsRecordIndependentReview(pr, independentReview)
			}
			draftsWatch(pr)
			code = 0
		default:
			code = draftsHandoff(pr, "")
		}
	}, "OSError", "RuntimeError", "ValueError", "KeyError", "SubprocessError"); e != nil {
		fmt.Fprintf(app.Stdout, "ATTENTION #%d: %s\n", pr, e.Msg)
		return 1
	}
	return code
}

// draftsPlanOutcome is cert_policy.plan_outcome as a string ("" for None).
func draftsPlanOutcome(pr int, head, base string) string {
	switch v := certPolicyPlanOutcome(pr, head, base).(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return Str(v)
	}
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("ready-admission.json")
