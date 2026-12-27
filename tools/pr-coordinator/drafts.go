package prcoord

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
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// DraftsEvidence is a draft head's certification evidence: whether its
// review is settled, its certification statuses, and whether a
// certification is still running.
type DraftsEvidence struct {
	Accepted bool
	Statuses CertStatuses
	Running  bool
}

// Patchable for tests.
var (
	draftsLandingPr            func(ctx context.Context, pr int, draft bool) (*PullRequest, error)
	draftsEvidence             func(ctx context.Context, pr int, head string, review ReviewState) (DraftsEvidence, error)
	draftsReviewState          func(ctx context.Context, pr int, head string, row *PullRequest) (ReviewState, error)
	draftsRequestCertification func(ctx context.Context, pr int, head string, targets []string) (int, error)
	draftsSleep                func(ctx context.Context, d time.Duration) error
)

func init() {
	draftsLandingPr = draftsLandingPrImpl
	draftsEvidence = draftsEvidenceImpl
	draftsReviewState = certPolicyReviewState
	draftsRequestCertification = draftsRequestCertificationImpl
	draftsSleep = sleepContext
	for _, name := range []string{"handoff", "watch-draft", "finish-draft"} {
		command := name
		registerCommand(command, func(args []string) int { return draftsMain(command, args) })
	}
}

func draftsLandingPrImpl(ctx context.Context, pr int, draft bool) (*PullRequest, error) {
	row, err := landingReview(ctx, pr)
	if err != nil {
		return nil, err
	}
	var stack *Stack
	if !draft && row.BaseRefName != P.Base && landingOwnerAuthored(row) {
		if stack, err = stackLookup(ctx, pr); err != nil {
			return nil, err
		}
	}
	o := DefaultEligible()
	o.Draft, o.Stack = draft, stack
	if !landingEligible(row, o) {
		return nil, errors.New("not an eligible owner or allowlisted bot PR in the expected draft state")
	}
	return row, nil
}

func draftsReadyPr(ctx context.Context, pr int) (*PullRequest, error) {
	row, err := draftsLandingPr(ctx, pr, false)
	if err != nil {
		return nil, err
	}
	if admitted, err := draftsEnsureAdmitted(ctx, pr, row); err != nil {
		return nil, err
	} else if !admitted {
		return nil, errors.New("PR head needs readiness admission via finish-draft")
	}
	return row, nil
}

// draftsEnsureAdmitted reports whether the ready PR's head is admitted. An
// owner PR made ready outside finish-draft is admitted here when its exact
// head has the review and certification finish-draft asks for; a bot PR is
// admitted only by finish-draft.
func draftsEnsureAdmitted(ctx context.Context, pr int, row *PullRequest) (bool, error) {
	if landingAdmitted(pr, row) {
		return true, nil
	}
	if !landingOwnerAuthored(row) || row.HeadRefOid == "" {
		return false, nil
	}
	head := row.HeadRefOid
	review, err := draftsReviewState(ctx, pr, head, row)
	if err != nil || !review.Settled() {
		return false, err
	}
	evidence, err := draftsEvidence(ctx, pr, head, review)
	if err != nil || !draftsReadyComplete(evidence) {
		return false, err
	}
	if err := draftsNoteStartTimeout(ctx, pr, head, review); err != nil {
		return false, err
	}
	return true, landingRecordAdmission(pr, head, row.HeadRefName)
}

// draftsNoteStartTimeout comments on a PR admitted with an independent
// review because the configured reviewer never started.
func draftsNoteStartTimeout(ctx context.Context, pr int, head string, review ReviewState) error {
	if review != ReviewStateStartTimeout {
		return nil
	}
	return ghDo(ctx, "pr", "comment", strconv.Itoa(pr), "--body",
		fmt.Sprintf("(AI): Copilot review couldn't start before the timeout on `%s`. "+
			"Clean independent review was recorded for this head.", head))
}

// draftsHandoff submits a ready PR at head ("" means its current head).
func draftsHandoff(ctx context.Context, pr int, head string) error {
	row, err := draftsReadyPr(ctx, pr)
	if err != nil {
		return err
	}
	if head == "" {
		head = row.HeadRefOid
	}
	if row.HeadRefOid != head {
		return errors.New("head changed before handoff")
	}
	registered, err := trainRegistered(pr, head)
	if err != nil {
		return err
	}
	if registered {
		fmt.Fprintf(app.Stdout, "#%d already registered with the landing train at %s.\n", pr, runePrefix(head, 9))
		return nil
	}
	wt, _, err := draftsHandoffWorktree(ctx, pr, head)
	if err != nil {
		return err
	}
	return trainRegister(ctx, pr, wt, head, TrainRegisterOpts{})
}

// draftsHandoffWorktree returns the train worktree and branch; head ""
// skips the head check.
func draftsHandoffWorktree(ctx context.Context, pr int, head string) (string, string, error) {
	release, err := lockFile(filepath.Join(P.Data, "locks", fmt.Sprintf("worktree-pr-%d.lock", pr)), true)
	if err != nil {
		return "", "", err
	}
	defer release()
	var row struct {
		HeadRefName string `json:"headRefName"`
		HeadRefOid  string `json:"headRefOid"`
	}
	if err := ghJSON(ctx, &row, "pr", "view", strconv.Itoa(pr), "--json", "headRefName,headRefOid"); err != nil {
		return "", "", err
	}
	if head != "" && row.HeadRefOid != head {
		return "", "", errors.New("head changed before handoff")
	}
	wt, err := prepareWorktree(ctx, pr, row.HeadRefOid, row.HeadRefName, "train")
	return wt, row.HeadRefName, err
}

// certPID parses a recorded process ID (0 when it is not one).
func certPID(text string) int {
	text = strings.TrimSpace(text)
	if n, err := strconv.Atoi(text); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil {
		return int(f)
	}
	return 0
}

// draftsRunningCerts reports a certification of the head that is still
// running: one holding its lock, the routed request recorded for it, or a
// live job in state.json.
func draftsRunningCerts(pr int, head string) (bool, error) {
	release, err := lockFile(filepath.Join(P.Data, "locks", fmt.Sprintf("cert-pr-%d-%s.lock", pr, head)), false)
	if errors.Is(err, errLockHeld) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	release()
	if marker := loadDraftMarker(pr); marker.Head == head && marker.RouteAttempt != nil &&
		certProcess(marker.RouteAttempt.PID, false) != 0 {
		return true, nil
	}
	s, err := loadState()
	if err != nil {
		return false, err
	}
	for _, c := range s.Certs {
		if c.PR != pr || (c.SHA != head && c.SHA != runePrefix(head, 9)) || (c.Status != "queued" && c.Status != "running") || c.PID.IsZero() {
			continue
		}
		pid := certPID(c.PID.String())
		if pid <= 0 {
			continue
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		if err := proc.Signal(syscall.Signal(0)); err == nil || errors.Is(err, syscall.EPERM) {
			return true, nil
		}
	}
	return false, nil
}

func draftsEvidenceImpl(ctx context.Context, pr int, head string, review ReviewState) (DraftsEvidence, error) {
	statuses, err := certPolicyStatuses(ctx, head)
	if err != nil {
		return DraftsEvidence{}, err
	}
	running, err := draftsRunningCerts(pr, head)
	return DraftsEvidence{review.Settled(), statuses, running}, err
}

func draftsBaseHead(ctx context.Context, pr int, head string) (string, error) {
	var row struct {
		BaseRefOid string `json:"baseRefOid"`
		HeadRefOid string `json:"headRefOid"`
	}
	if err := ghJSON(ctx, &row, "pr", "view", strconv.Itoa(pr), "--json", "baseRefOid,headRefOid"); err != nil {
		return "", err
	}
	if row.HeadRefOid != head {
		return "", errors.New("head changed while checking the certification plan")
	}
	return row.BaseRefOid, nil
}

// draftsBaseHeadFromRow uses the baseRefOid already fetched in row when
// available, falling back to gh pr view if the caller or test stub omitted it.
func draftsBaseHeadFromRow(ctx context.Context, pr int, head string, row *PullRequest) (string, error) {
	if row != nil && row.BaseRefOid != "" {
		if row.HeadRefOid != head {
			return "", errors.New("head changed while checking the certification plan")
		}
		return row.BaseRefOid, nil
	}
	return draftsBaseHead(ctx, pr, head)
}

func draftsRequired() map[string]bool {
	out := map[string]bool{}
	for _, c := range P.Cfg.Drafts.RequiredStatuses {
		out[c] = true
	}
	return out
}

// draftsBlocking returns the certifications that stop readiness: any test
// failure, or an error on a required one. An error on an optional platform
// (host offline, infrastructure) only means hosted CI covers it.
func draftsBlocking(statuses CertStatuses) CertStatuses {
	required := map[string]bool{}
	if !certPolicyRouted() {
		required = draftsRequired()
	}
	var out CertStatuses
	for _, st := range statuses {
		if st.State == "failure" || (st.State == "error" && required[st.Context]) {
			out = append(out, st)
		}
	}
	return out
}

// draftsComplete reports settled, passing evidence: with a ready router,
// planned tells whether its plan completed; without one every required
// status must pass.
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
		if len(statuses) == 0 {
			return false
		}
		for context := range draftsRequired() {
			if statuses.Get(context) != "success" {
				return false
			}
		}
	}
	for _, st := range statuses {
		if st.State == "pending" {
			return false
		}
	}
	return len(draftsBlocking(statuses)) == 0 && !result.Running
}

// draftsReadyComplete is draftsComplete for a PR that is already ready. Its
// required statuses must pass, but a routed plan (made for one base) or a
// project without certification asks for no more than no bad status: the
// landing gate still checks the head.
func draftsReadyComplete(result DraftsEvidence) bool {
	if !certPolicyRouted() && len(draftsRequired()) > 0 {
		return draftsComplete(result, nil)
	}
	planned := true
	return draftsComplete(result, &planned)
}

// draftsRequestCertificationImpl starts cert-pr in the background and
// returns its process ID.
func draftsRequestCertificationImpl(ctx context.Context, pr int, head string, targets []string) (int, error) {
	log := filepath.Join(P.Data, "logs", fmt.Sprintf("cert-pr-%d-%s-auto.log", pr, runePrefix(head, 9)))
	if err := os.MkdirAll(filepath.Dir(log), 0o777); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o666)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	argv := CLI(append([]string{"cert-pr", "--head", head, strconv.Itoa(pr)}, targets...)...)
	// The certification outlives this command.
	proc, err := app.Runner.Start(context.WithoutCancel(ctx), &Cmd{Args: argv, Stdout: out, Stderr: out, NewSession: true})
	if err != nil {
		return 0, fmt.Errorf("%s: %w", argv[0], err)
	}
	go proc.Wait()
	return proc.Pid(), nil
}

// draftsMarker returns the PR's marker path and its marker for head (a
// fresh one when it records another head).
func draftsMarker(pr int, head string) (string, draftMarker) {
	marker := loadDraftMarker(pr)
	if marker.Head != head {
		marker = draftMarker{Head: head}
	}
	return certPolicyReviewMarker(pr), marker
}

// draftsLock takes the PR's draft-prerequisites lock.
func draftsLock(pr int) (func(), error) {
	return lockFile(filepath.Join(P.Data, "locks", fmt.Sprintf("draft-prerequisites-%d.lock", pr)), true)
}

// draftsAwaitReview requests the head's review once and fails when it has
// not started (or finished) in time. When row and review were just fetched in
// the same watch tick, they are reused to avoid duplicate GitHub roundtrips.
func draftsAwaitReview(ctx context.Context, pr int, head string, draft bool, row *PullRequest, review ReviewState) error {
	if review == ReviewStateBlocked {
		return fmt.Errorf("review on %s has unresolved threads or required approvals", runePrefix(head, 9))
	}
	release, err := draftsLock(pr)
	if err != nil {
		return err
	}
	defer release()
	if row == nil || review == 0 {
		row, err = draftsLandingPr(ctx, pr, draft)
		if err != nil || row.HeadRefOid != head {
			return err
		}
		review, err = draftsReviewState(ctx, pr, head, row)
		if err != nil || review.Settled() {
			return err
		}
	} else if row.HeadRefOid != head || review.Settled() {
		return nil
	}
	if review == ReviewStateBlocked {
		return fmt.Errorf("review on %s has unresolved threads or required approvals", runePrefix(head, 9))
	}
	path, marker := draftsMarker(pr, head)
	now := UnixNow()
	if marker.ReviewWaitSince == nil {
		marker.ReviewWaitSince = &now
		if err := state.WriteJSON(path, marker); err != nil {
			return err
		}
	}
	if now-*marker.ReviewWaitSince >= P.Cfg.Drafts.ReviewStartSeconds {
		if review == ReviewStateInProgress {
			return fmt.Errorf("Copilot review has not completed on %s; a review is still in progress", runePrefix(head, 9))
		}
		return fmt.Errorf("Copilot review couldn't start on %s before the review-start timeout; "+
			"record a clean independent review for this head and clear any other review blockers", runePrefix(head, 9))
	}
	if review == ReviewStateMissing && !marker.Review {
		reviewer := P.Cfg.Drafts.Reviewer
		if err := ghDo(ctx, "pr", "edit", strconv.Itoa(pr), "--add-reviewer", reviewer); err != nil {
			return err
		}
		marker.Review = true
		if err := state.WriteJSON(path, marker); err != nil {
			return err
		}
		fmt.Fprintf(app.Stdout, "PR #%d head %s: requested %s review\n", pr, runePrefix(head, 9), reviewer)
	}
	return nil
}

func draftsRecordIndependentReview(ctx context.Context, pr int, head string, draft bool) error {
	err := func() error {
		release, err := draftsLock(pr)
		if err != nil {
			return err
		}
		defer release()
		row, err := draftsLandingPr(ctx, pr, draft)
		if err != nil {
			return err
		}
		if row.HeadRefOid != head {
			return errors.New("--independent-review must match the full published draft head SHA")
		}
		path, marker := draftsMarker(pr, head)
		marker.IndependentReview = true
		return state.WriteJSON(path, marker)
	}()
	if err != nil {
		return err
	}
	fmt.Fprintf(app.Stdout, "PR #%d head %s: recorded clean independent review\n", pr, runePrefix(head, 9))
	return nil
}

// draftsRequestMissing requests certification of missing targets once per
// head (or, with a ready router's base, a planned certification at most
// twice) and reports whether it did.
func draftsRequestMissing(ctx context.Context, pr int, head string, result DraftsEvidence, base *string, draft bool, row *PullRequest, review ReviewState) (bool, error) {
	accepted, statuses, running := result.Accepted, result.Statuses, result.Running
	mapping := P.Cfg.Drafts.StatusTargets
	missing := map[string]bool{}
	for c := range draftsRequired() {
		if !statuses.Has(c) {
			missing[c] = true
		}
	}
	cert := &P.Cfg.Certification
	missingTargets := map[string]bool{}
	for _, target := range P.Cfg.SlotKeys() {
		layer := cert.Layer(target)
		contexts := map[string]bool{}
		if layer == "platform" {
			for _, host := range cert.Slots[target] {
				contexts[cert.StatusPrefix+P.HostSpec(host).Platform] = true
			}
		} else {
			contexts[cert.StatusPrefix+layer] = true
		}
		for key := range missing {
			mapped, isMapped := mapping[key]
			if (isMapped && mapped == target) || (!isMapped && contexts[key]) {
				missingTargets[target] = true
				break
			}
		}
	}
	if !accepted || running || (base == nil && len(statuses) > 0 && len(missingTargets) == 0) {
		return false, nil
	}
	release, err := draftsLock(pr)
	if err != nil {
		return false, err
	}
	defer release()
	path, marker := draftsMarker(pr, head)
	requested := marker.Cert
	requestedSet := map[string]bool{}
	for _, r := range requested {
		requestedSet[r] = true
	}
	targets := []string{}
	for t := range missingTargets {
		if !requestedSet[t] {
			targets = append(targets, t)
		}
	}
	sort.Strings(targets)
	requestDefault := len(statuses) == 0 && len(requested) == 0
	attempt := routeAttempt{}
	if marker.RouteAttempt != nil {
		attempt = *marker.RouteAttempt
	}
	if base == nil || attempt.Base != *base {
		attempt = routeAttempt{}
	}
	requestCert := false
	if base != nil {
		requestCert = certPolicyPlanOutcome(pr, head, *base) == "" && attempt.Requests < 2 && certProcess(attempt.PID, false) == 0
	} else {
		requestCert = requestDefault || (len(targets) > 0 && !requestedSet["*"])
	}
	if !requestCert {
		return false, nil
	}
	if row == nil || review == 0 {
		row, err = draftsLandingPr(ctx, pr, draft)
		if err != nil || row.HeadRefOid != head {
			return false, err
		}
		review, err = draftsReviewState(ctx, pr, head, row)
		if err != nil {
			return false, err
		}
	}
	if row.HeadRefOid != head || !review.Settled() {
		return false, nil
	}
	if running, err := draftsRunningCerts(pr, head); err != nil || running {
		return false, err
	}
	if base != nil || requestDefault {
		targets = []string{}
	}
	suffix := ""
	if len(targets) > 0 {
		suffix = " (" + strings.Join(targets, ", ") + ")"
	}
	fmt.Fprintf(app.Stdout, "PR #%d head %s: requesting certification%s\n", pr, runePrefix(head, 9), suffix)
	pid, err := draftsRequestCertification(ctx, pr, head, targets)
	if err != nil {
		return false, err
	}
	if base == nil {
		add := targets
		if len(add) == 0 {
			add = []string{"*"}
		}
		marker.Cert = append(append([]string{}, requested...), add...)
	} else {
		marker.RouteAttempt = &routeAttempt{Base: *base, PID: pid, Requests: attempt.Requests + 1}
	}
	return true, state.WriteJSON(path, marker)
}

// draftsWatch waits for settled exact-head review and certification of a
// draft, or of a PR that is already ready, and returns the head.
func draftsWatch(ctx context.Context, pr int, draft bool) (string, error) {
	interval := seconds(P.Cfg.Drafts.PollSeconds)
	grace := seconds(P.Cfg.Drafts.IdleSeconds)
	var idleSince time.Time
	previousHead := ""
	deadline := app.Clock.Now().Add(seconds(P.Cfg.Drafts.WatchTimeout))
	for ; ; draftsSleep(ctx, interval) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !app.Clock.Now().Before(deadline) {
			return "", errors.New("timed out waiting for settled review and certification")
		}
		row, err := draftsLandingPr(ctx, pr, draft)
		if err != nil {
			return "", err
		}
		head := row.HeadRefOid
		review, err := draftsReviewState(ctx, pr, head, row)
		if err != nil {
			return "", err
		}
		if !review.Settled() {
			if err := draftsAwaitReview(ctx, pr, head, draft, row, review); err != nil {
				return "", err
			}
			idleSince = time.Time{}
			continue
		}
		var base *string
		outcome := ""
		if draft && certPolicyRouted() {
			b, err := draftsBaseHeadFromRow(ctx, pr, head, row)
			if err != nil {
				return "", err
			}
			base = &b
		}
		result, err := draftsEvidence(ctx, pr, head, review)
		if err != nil {
			return "", err
		}
		var planned *bool
		if base != nil {
			outcome = certPolicyPlanOutcome(pr, head, *base)
			if outcome == "failure" {
				return "", fmt.Errorf("local tests failed on %s", runePrefix(head, 9))
			}
			complete := outcome == "complete"
			planned = &complete
		}
		if previousHead != head || result.Running {
			idleSince = time.Time{}
		}
		previousHead = head
		complete := draftsReadyComplete(result)
		if draft {
			complete = draftsComplete(result, planned)
		}
		if complete {
			again, err := draftsLandingPr(ctx, pr, draft)
			if err != nil {
				return "", err
			}
			if again.HeadRefOid == head {
				fmt.Fprintf(app.Stdout, "PR %d head %s: review and certification plan settled\n", pr, runePrefix(head, 9))
				return head, nil
			}
		}
		if !result.Running && len(draftsBlocking(result.Statuses)) > 0 {
			return "", fmt.Errorf("certification failed on %s: %s", runePrefix(head, 9), result.Statuses)
		}
		requested, err := draftsRequestMissing(ctx, pr, head, result, base, draft, row, review)
		if err != nil {
			return "", err
		}
		if requested {
			idleSince = time.Time{}
			continue
		}
		if !result.Running {
			if idleSince.IsZero() {
				idleSince = app.Clock.Now()
			}
			if app.Clock.Now().Sub(idleSince) >= grace {
				return "", fmt.Errorf("no running certification on %s; exact-head review settled, statuses=%s",
					runePrefix(head, 9), result.Statuses)
			}
		}
	}
}

// readyAdmission is DATA/ready-admission.json: the latest PR marked ready,
// whose ready workflow must start before the next admission.
type readyAdmission struct {
	PR       int    `json:"pr"`
	Head     string `json:"head"`
	Branch   string `json:"branch"`
	Workflow string `json:"workflow"`
	Since    string `json:"since"`
	Suffix   string `json:"suffix"`
}

func readyAdmissionPath() string { return filepath.Join(P.Data, "ready-admission.json") }

// draftsWaitRegistered checks the previous admission once, with the
// admission lock held: it reports whether its ready workflow has started
// (forgetting it then) or it no longer needs one.
func draftsWaitRegistered(ctx context.Context) (bool, error) {
	marker := readyAdmissionPath()
	var previous readyAdmission
	if state.ReadJSON(marker, &previous) != nil || previous.PR == 0 {
		return true, nil
	}
	row, err := landingReview(ctx, previous.PR)
	if err != nil {
		return false, err
	}
	if row.State != "OPEN" || row.IsDraft || row.HeadRefOid != previous.Head ||
		// GitHub runs no pull_request workflow without a merge ref, so a
		// conflicted admission would hold every later admission forever.
		row.Mergeable == "CONFLICTING" {
		return true, os.Remove(marker)
	}
	query := queryString(
		[2]string{"head_sha", previous.Head},
		[2]string{"event", "pull_request"},
		[2]string{"created", ">=" + previous.Since},
	)
	var runs struct {
		WorkflowRuns []workflowRun `json:"workflow_runs"`
	}
	if err := ghJSON(ctx, &runs, "api", fmt.Sprintf("repos/%s/actions/workflows/%s/runs?%s", P.Repo, url.PathEscape(previous.Workflow), query)); err != nil {
		return false, err
	}
	matches := func(run *workflowRun) bool {
		if run.HeadSHA != previous.Head || !strings.HasSuffix(run.DisplayTitle, previous.Suffix) {
			return false
		}
		for _, p := range run.PullRequests {
			if p.Number == previous.PR {
				return true
			}
		}
		return len(run.PullRequests) == 0 && run.HeadBranch == previous.Branch && casefold(run.repo()) == casefold(P.Repo)
	}
	for i := range runs.WorkflowRuns {
		if matches(&runs.WorkflowRuns[i]) {
			return true, os.Remove(marker)
		}
	}
	return false, nil
}

// draftsTryAdmit marks a settled draft ready, or returns the reason
// admission is deferred ("" when admitted).
func draftsTryAdmit(ctx context.Context, pr int, head, branch string, active func() bool) (string, error) {
	if active == nil {
		active = trainAlways
	}
	values := map[string]string{"pr": strconv.Itoa(pr)}
	capacity := P.Expand(P.Cfg.Landing.CICapacity, values)
	if len(capacity) == 0 {
		return "", errors.New("landing.ci_capacity must be configured")
	}
	// Older project configs let the capacity command poll. Only the train may wait now.
	var gate []string
	for _, arg := range append(capacity, P.Expand(P.Cfg.Drafts.CapacityArgs, values)...) {
		if arg != "--wait" {
			gate = append(gate, arg)
		}
	}
	release, err := lockFile(filepath.Join(P.Data, "locks", "draft-admission.lock"), false)
	if errors.Is(err, errLockHeld) {
		return "Another readiness admission is in progress", nil
	}
	if err != nil {
		return "", err
	}
	reason, err := func() (string, error) {
		defer release()
		return draftsAdmitLocked(ctx, pr, head, branch, active, gate)
	}()
	if err != nil || reason != "" {
		return reason, err
	}
	ready, err := draftsReadyPr(ctx, pr)
	if err != nil {
		return "", err
	}
	if ready.HeadRefOid != head {
		return "", errors.New("head changed at readiness; not submitted to train")
	}
	return "", nil
}

// draftsAdmitLocked marks the draft ready, or returns why it waits.
func draftsAdmitLocked(ctx context.Context, pr int, head, branch string, active func() bool, capacity []string) (string, error) {
	if landingPaused() {
		return "PR readiness admission is paused", nil
	}
	if ok, err := draftsWaitRegistered(ctx); err != nil || !ok {
		if err != nil {
			return "", err
		}
		return "Waiting for the previous admission's ready workflow", nil
	}
	code, err := runInherit(ctx, capacity, CmdOpts{Dir: P.Checkout, Timeout: 180 * time.Second})
	if err != nil {
		return "", err
	}
	if code == 3 {
		return "Waiting for spare readiness capacity", nil
	}
	if code != 0 {
		return "", fmt.Errorf("capacity gate exited %d", code)
	}
	row, err := draftsLandingPr(ctx, pr, true)
	if err != nil {
		return "", err
	}
	var base *string
	var planned *bool
	if certPolicyRouted() {
		b, err := draftsBaseHeadFromRow(ctx, pr, head, row)
		if err != nil {
			return "", err
		}
		complete := certPolicyPlanOutcome(pr, head, b) == "complete"
		base, planned = &b, &complete
	}
	review, err := draftsReviewState(ctx, pr, head, row)
	if err != nil {
		return "", err
	}
	if row.HeadRefOid != head {
		return "", errors.New("exact-head review or certification changed")
	}
	evidence, err := draftsEvidence(ctx, pr, head, review)
	if err != nil {
		return "", err
	}
	if !draftsComplete(evidence, planned) {
		return "", errors.New("exact-head review or certification changed")
	}
	if err := draftsNoteStartTimeout(ctx, pr, head, review); err != nil {
		return "", err
	}
	if row, err = draftsStillSettled(ctx, pr, head, base); err != nil {
		return "", err
	}
	if landingPaused() || !active() {
		return "PR readiness admission is paused or withdrawn", nil
	}
	if row.HeadRefName != branch {
		return "", errors.New("PR branch changed before readiness")
	}
	// Recorded first, so an interruption after readiness keeps the evidence;
	// it admits only this head and branch, whatever is pushed meanwhile.
	if err := landingRecordAdmission(pr, head, branch); err != nil {
		return "", err
	}
	since := trainUTCStamp()
	if err := ghDo(ctx, "pr", "ready", strconv.Itoa(pr)); err != nil {
		return "", err
	}
	if workflow := P.Cfg.Drafts.ReadyWorkflow; workflow != "" {
		if err := state.WriteJSON(readyAdmissionPath(), readyAdmission{PR: pr, Head: head, Branch: branch,
			Workflow: workflow, Since: since, Suffix: P.Cfg.Drafts.ReadyRunSuffix}); err != nil {
			return "", err
		}
	}
	return "", nil
}

// draftsStillSettled re-reads the draft just before readiness and returns
// it: same head, settled review and (with a ready router) the same base.
func draftsStillSettled(ctx context.Context, pr int, head string, base *string) (*PullRequest, error) {
	changed := errors.New("draft head, review or certification base changed")
	row, err := draftsLandingPr(ctx, pr, true)
	if err != nil {
		return nil, err
	}
	if row.HeadRefOid != head {
		return nil, changed
	}
	review, err := draftsReviewState(ctx, pr, head, row)
	if err != nil {
		return nil, err
	}
	if !review.Settled() {
		return nil, changed
	}
	if base != nil {
		current, err := draftsBaseHeadFromRow(ctx, pr, head, row)
		if err != nil {
			return nil, err
		}
		if current != *base {
			return nil, changed
		}
	}
	return row, nil
}

// draftsFinish adopts a draft (or a ready PR) after review and
// certification; independentReview "" records none.
func draftsFinish(ctx context.Context, pr int, independentReview string) error {
	release, err := lockFile(filepath.Join(P.Data, "locks", fmt.Sprintf("finish-draft-%d.lock", pr)), false)
	if err != nil {
		return err
	}
	defer release()
	row, err := landingReview(ctx, pr)
	if err != nil {
		return err
	}
	if !row.IsDraft && landingAllowedBot(row) && !landingAdmitted(pr, row) {
		if !landingEligible(row, DefaultEligible()) {
			return errors.New("bot PR is not eligible for readiness admission")
		}
		if landingPaused() || row.MergeQueueEntry != nil || row.AutoMergeRequest != nil {
			return errors.New("cannot draft a bot PR while paused, queued or set to auto-merge")
		}
		if independentReview != "" && row.HeadRefOid != independentReview {
			return errors.New("--independent-review must match the full published head SHA")
		}
		if err := ghDo(ctx, "pr", "ready", strconv.Itoa(pr), "--undo"); err != nil {
			return err
		}
		draft, err := draftsLandingPr(ctx, pr, true)
		if err != nil {
			return err
		}
		if draft.HeadRefOid != row.HeadRefOid {
			return errors.New("bot PR head changed during conversion to draft")
		}
		converted := *row
		converted.IsDraft = true
		row = &converted
	}
	if independentReview != "" {
		if err := draftsRecordIndependentReview(ctx, pr, independentReview, row.IsDraft); err != nil {
			return err
		}
	}
	if !row.IsDraft {
		if landingOwnerAuthored(row) && !landingAdmitted(pr, row) {
			head, err := draftsWatch(ctx, pr, false)
			if err != nil {
				return err
			}
			return draftsHandoff(ctx, pr, head)
		}
		return draftsHandoff(ctx, pr, row.HeadRefOid)
	}
	head, err := draftsWatch(ctx, pr, true)
	if err != nil {
		return err
	}
	wt, branch, err := draftsHandoffWorktree(ctx, pr, head)
	if err != nil {
		return err
	}
	reason, err := draftsTryAdmit(ctx, pr, head, branch, nil)
	if err != nil {
		return err
	}
	return trainRegister(ctx, pr, wt, head, TrainRegisterOpts{Readd: true, WaitReason: reason})
}

func draftsMain(command string, args []string) int {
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
	ctx, stop := signalContext()
	defer stop()
	err = assertOwner(ctx)
	if err == nil {
		switch command {
		case "finish-draft":
			err = draftsFinish(ctx, pr, independentReview)
		case "watch-draft":
			if independentReview != "" {
				err = draftsRecordIndependentReview(ctx, pr, independentReview, true)
			}
			if err == nil {
				_, err = draftsWatch(ctx, pr, true)
			}
		default:
			err = draftsHandoff(ctx, pr, "")
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return 130
		}
		fmt.Fprintf(app.Stdout, "ATTENTION #%d: %s\n", pr, err)
		return 1
	}
	return 0
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("ready-admission.json")
