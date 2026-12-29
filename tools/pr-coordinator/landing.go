package prcoord

// Fail-closed GitHub checks shared by landing and refresh operations.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

// ghTimeout bounds one gh call.
const ghTimeout = 90 * time.Second

// landingGh runs gh with a timeout and returns its exit status and output;
// tests replace it.
var landingGh = ghCall

func ghCall(ctx context.Context, timeout time.Duration, args ...string) (*Proc, error) {
	r, err := runCapture(ctx, GhArgv(args...), timeout)
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		err = &unavailableError{"github-unavailable", err}
	}
	return r, err
}

// ghFailed is the error of a failed gh call: its standard error, or
// fallback.
func ghFailed(r *Proc, fallback string) error {
	if msg := strings.TrimSpace(r.Stderr); msg != "" {
		return ghError(errors.New(msg), msg)
	}
	return errors.New(fallback)
}

// outageRe matches what gh and git print when GitHub or the network, not
// the request, is at fault.
var outageRe = regexp.MustCompile(`(?i)rate limit|HTTP (?:429|5\d\d)|returned error: (?:429|5\d\d)|error connecting to|` +
	`could not resolve host|no such host|temporary failure in name resolution|network is unreachable|` +
	`connection (?:refused|reset|timed out|closed)|i/o timeout|handshake timeout|timed out|unexpected EOF|early EOF|` +
	`could not read from remote repository|something went wrong while executing your query`)

// ghError is err, marked unavailable when text (the command's output)
// reports an outage.
func ghError(err error, text string) error {
	if outageRe.MatchString(text) {
		return &unavailableError{"github-unavailable", err}
	}
	return err
}

// ghJSON runs gh and decodes its JSON output into v. A failed call and a
// GraphQL error are errors.
func ghJSON(ctx context.Context, v any, args ...string) error {
	r, err := landingGh(ctx, ghTimeout, args...)
	if err != nil {
		return err
	}
	if r.Code != 0 {
		return ghFailed(r, "gh "+args[0]+" failed")
	}
	if msg := graphQLErrors(r.Stdout); msg != "" {
		return ghError(errors.New(msg), msg)
	}
	if err := json.Unmarshal([]byte(r.Stdout), v); err != nil {
		return fmt.Errorf("gh %s: %w", args[0], err)
	}
	return nil
}

// openPRLimit is how many open PRs the repository-wide listings ask for; gh
// fetches them 100 at a time, so a higher limit costs nothing until needed.
const openPRLimit = 1000

// openPRListing is the argv of a listing of the open PRs with fields.
func openPRListing(fields string) []string {
	return []string{"pr", "list", "--state", "open", "--limit", strconv.Itoa(openPRLimit), "--json", fields}
}

// openPRsComplete reports whether a listing of n PRs is all of them, and
// warns when it is not.
func openPRsComplete(n int) bool {
	if n < openPRLimit {
		return true
	}
	fmt.Fprintf(app.Stderr, "pr-coord: there are more open PRs than the %d listed; the others are not seen\n", openPRLimit)
	return false
}

// ghDo runs a gh command that changes something, showing its output, and
// fails with an *ExitError when gh does.
func ghDo(ctx context.Context, args ...string) error {
	return runChecked(ctx, GhArgv(args...), CmdOpts{Timeout: ghTimeout})
}

// graphQLErrors returns the messages of a GraphQL response's errors.
func graphQLErrors(out string) string {
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal([]byte(out), &resp) != nil || len(resp.Errors) == 0 {
		return ""
	}
	msgs := make([]string, len(resp.Errors))
	for i, e := range resp.Errors {
		msgs[i] = e.Message
	}
	return "GraphQL: " + strings.Join(msgs, "; ")
}

// graphQLString quotes s as a GraphQL string literal.
func graphQLString(s string) string {
	b, _ := state.Marshal(s)
	return string(b)
}

// ---- GitHub's view of a pull request ----

// ghConnection is a GraphQL connection's page.
type ghConnection[T any] struct {
	Nodes    []T        `json:"nodes"`
	PageInfo ghPageInfo `json:"pageInfo"`
}

type ghPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

// ghActor is a user or app.
type ghActor struct {
	Typename string `json:"__typename"`
	Login    string `json:"login"`
}

// PullRequest is the landing view of a pull request: the fields of
// landingReviewSelection (narrower queries fill fewer). A PR GitHub does
// not know is the zero value.
type PullRequest struct {
	ID                string      `json:"id"`
	State             string      `json:"state"`
	IsDraft           bool        `json:"isDraft"`
	Author            ghActor     `json:"author"`
	IsCrossRepository bool        `json:"isCrossRepository"`
	BaseRefName       string      `json:"baseRefName"`
	BaseRefOid        string      `json:"baseRefOid"`
	HeadRefName       string      `json:"headRefName"`
	HeadRefOid        string      `json:"headRefOid"`
	Mergeable         string      `json:"mergeable"`
	MergeStateStatus  string      `json:"mergeStateStatus"`
	ReviewDecision    string      `json:"reviewDecision"`
	MergeQueueEntry   *QueueEntry `json:"mergeQueueEntry"`
	AutoMergeRequest  *struct {
		EnabledAt string `json:"enabledAt"`
	} `json:"autoMergeRequest"`
	Labels         ghConnection[struct{ Name string }] `json:"labels"`
	ReviewRequests ghConnection[ReviewRequest]         `json:"reviewRequests"`
	ReviewThreads  ghConnection[struct {
		IsResolved bool `json:"isResolved"`
	}] `json:"reviewThreads"`
	TimelineItems ghConnection[QueueEvent] `json:"timelineItems"`
}

// QueueEntry is a PR's place in the merge queue.
type QueueEntry struct {
	Position int `json:"position"`
}

// ReviewRequest is a pending review request.
type ReviewRequest struct {
	RequestedReviewer *ghActor `json:"requestedReviewer"`
}

// QueueEvent is a merge-queue timeline event; Reason and CreatedAt are
// set for a removal.
type QueueEvent struct {
	Typename  string `json:"__typename"`
	Reason    string `json:"reason"`
	CreatedAt string `json:"createdAt"`
}

// landingQuery runs a repository GraphQL selection and decodes repository
// into a T.
func landingQuery[T any](ctx context.Context, selection string, args ...string) (*T, error) {
	var resp struct {
		Data struct {
			Repository *T `json:"repository"`
		} `json:"data"`
	}
	argv := append([]string{"api", "graphql", "-f", "query=" + P.GraphQL(selection)}, args...)
	if err := ghJSON(ctx, &resp, argv...); err != nil {
		return nil, err
	}
	if resp.Data.Repository == nil {
		return nil, errors.New("GitHub returned no repository")
	}
	return resp.Data.Repository, nil
}

// landingPull returns pullRequest(number){selection}.
func landingPull(ctx context.Context, number int, selection string) (*PullRequest, error) {
	repo, err := landingQuery[struct {
		PullRequest *PullRequest `json:"pullRequest"`
	}](ctx, fmt.Sprintf("pullRequest(number:%d){%s}", number, selection))
	if err != nil {
		return nil, err
	}
	if repo.PullRequest == nil {
		return &PullRequest{}, nil
	}
	return repo.PullRequest, nil
}

func landingQueued(ctx context.Context, number int) (bool, error) {
	pr, err := landingPull(ctx, number, "mergeQueueEntry{position}")
	if err != nil {
		return false, err
	}
	return pr.MergeQueueEntry != nil, nil
}

// landingQueueNumbers lists PR numbers in the base branch merge queue.
func landingQueueNumbers(ctx context.Context) ([]int, error) {
	type page struct {
		MergeQueue *struct {
			Entries ghConnection[struct {
				PullRequest struct {
					Number int `json:"number"`
				} `json:"pullRequest"`
			}] `json:"entries"`
		} `json:"mergeQueue"`
	}
	cursor := ""
	var out []int
	for {
		after := ""
		if cursor != "" {
			after = ",after:" + graphQLString(cursor)
		}
		repo, err := landingQuery[page](ctx, "mergeQueue(branch:"+graphQLString(P.Base)+"){entries(first:100"+after+")"+
			"{nodes{pullRequest{number}} pageInfo{hasNextPage endCursor}}}")
		if err != nil {
			return nil, err
		}
		if repo.MergeQueue == nil {
			return out, nil
		}
		entries := repo.MergeQueue.Entries
		for _, row := range entries.Nodes {
			out = append(out, row.PullRequest.Number)
		}
		if !entries.PageInfo.HasNextPage {
			return out, nil
		}
		cursor = entries.PageInfo.EndCursor
	}
}

// CheckRow is a row of `gh pr checks --json bucket,name,workflow,link`.
type CheckRow struct {
	Bucket   string `json:"bucket"`
	Name     string `json:"name"`
	Workflow string `json:"workflow"`
	Link     string `json:"link"`
}

// checkInputs identifies the runs behind rows, so a rerun (a new job, with a
// new link) is a changed input for the retry limit: the rows that neither
// passed nor were skipped, or all of them when only the gate objects.
func checkInputs(rows []CheckRow) []string {
	var bad, all []string
	for _, r := range rows {
		id := strings.Join([]string{r.Workflow, r.Name, r.Bucket, r.Link}, " ")
		all = append(all, id)
		if r.Bucket != "pass" && r.Bucket != "skipping" {
			bad = append(bad, id)
		}
	}
	if len(bad) == 0 {
		bad = all
	}
	slices.Sort(bad)
	return bad
}

// landingChecks returns whether the PR's checks are ready, whether any is
// pending, and the rows of gh pr checks. Output that is not a list of
// checks (a rate limit, a gateway error, no checks reported yet) is an
// error: it says nothing about the checks.
func landingChecks(ctx context.Context, number int) (ready, pending bool, rows []CheckRow, err error) {
	result, err := landingGh(ctx, ghTimeout, "pr", "checks", strconv.Itoa(number), "--json", "bucket,name,workflow,link")
	if err != nil {
		return false, false, nil, err
	}
	var parsed []*CheckRow
	if json.Unmarshal([]byte(result.Stdout), &parsed) != nil || parsed == nil || slices.Contains(parsed, nil) {
		msg := strings.TrimSpace(result.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("exit status %d without a list of checks", result.Code)
		}
		return false, false, nil, &unavailableError{"github-unavailable", fmt.Errorf("gh pr checks %d: %s", number, msg)}
	}
	for _, r := range parsed {
		rows = append(rows, *r)
		if r.Bucket == "pending" {
			pending = true
		}
	}
	if command := P.Expand(P.Cfg.Landing.PRChecksReady, map[string]string{"pr": strconv.Itoa(number)}); len(command) > 0 {
		gate, err := runCaptureIn(ctx, command, CmdOpts{Dir: P.Checkout, Input: result.Stdout, Timeout: 180 * time.Second})
		if err != nil {
			return false, pending, rows, err
		}
		return gate.Code == 0, pending, rows, nil
	}
	passed := map[string]bool{}
	allOK := true
	for _, row := range rows {
		if row.Bucket == "pass" {
			passed[row.Name] = true
		}
		if row.Bucket != "pass" && row.Bucket != "skipping" {
			allOK = false
		}
	}
	required := P.Cfg.Landing.RequiredChecks
	subset := true
	for _, name := range required {
		if !passed[name] {
			subset = false
		}
	}
	return result.Code == 0 && len(required) > 0 && subset && allOK, pending, rows, nil
}

const landingReviewSelection = "id state isDraft author{__typename login} isCrossRepository baseRefName baseRefOid headRefName headRefOid " +
	"mergeable mergeStateStatus reviewDecision mergeQueueEntry{position} autoMergeRequest{enabledAt} " +
	"labels(first:100){nodes{name} pageInfo{hasNextPage}} " +
	"reviewRequests(first:100){nodes{requestedReviewer{... on Bot{login} ... on User{login}}} " +
	"pageInfo{hasNextPage}} " +
	"reviewThreads(first:100){nodes{isResolved} pageInfo{hasNextPage}}"

// landingReview fetches the fields every landing decision uses.
func landingReview(ctx context.Context, number int) (*PullRequest, error) {
	return landingPull(ctx, number, landingReviewSelection)
}

// landingLabels is the set of label names.
func landingLabels(pr *PullRequest) map[string]bool {
	out := map[string]bool{}
	for _, l := range pr.Labels.Nodes {
		out[l.Name] = true
	}
	return out
}

func landingAllowedBot(pr *PullRequest) bool {
	// GraphQL returns an unprefixed login for a Bot; the config uses app/<login>.
	branches := P.Cfg.Landing.BotBranches["app/"+pr.Author.Login]
	if pr.Author.Typename != "Bot" || pr.IsCrossRepository || pr.BaseRefName != P.Base {
		return false
	}
	return slices.Contains(branches, pr.HeadRefName)
}

func landingOwnerAuthored(pr *PullRequest) bool {
	return pr.Author.Login == P.Owner && !pr.IsCrossRepository
}

// headAdmission is DATA/bot-admissions/PR.json: the exact head and branch a
// PR was admitted to readiness at. Every PR has one; the directory keeps the
// name it had when only bot PRs did.
type headAdmission struct {
	Head   string `json:"head"`
	Branch string `json:"branch"`
}

func landingAdmissionPath(pr int) string {
	return filepath.Join(P.Data, "bot-admissions", fmt.Sprintf("%d.json", pr))
}

// landingRecordAdmission records that the PR's review and certification
// evidence was accepted at head.
func landingRecordAdmission(pr int, head, branch string) error {
	path := landingAdmissionPath(pr)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return state.WriteJSON(path, headAdmission{Head: head, Branch: branch})
}

// landingDropAdmission forgets the PR's admission.
func landingDropAdmission(pr int) error {
	if err := os.Remove(landingAdmissionPath(pr)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// landingAdmitted reports whether the PR's current head was admitted.
func landingAdmitted(number int, pr *PullRequest) bool {
	var admitted headAdmission
	if state.ReadJSON(landingAdmissionPath(number), &admitted) == nil &&
		admitted == (headAdmission{Head: pr.HeadRefOid, Branch: pr.HeadRefName}) {
		return true
	}
	if !landingOwnerAuthored(pr) {
		return false
	}
	// Owner PRs registered before they needed a record were handed to the
	// train at an exact head; registering now requires the admission.
	rows, err := trainRead()
	return err == nil && pr.HeadRefOid != "" && hasTrainRow(rows, func(r *state.TrainEntry) bool {
		return r.PR == number && r.Head == pr.HeadRefOid && !trainParked(r.Stage)
	})
}

// EligibleOpts are landingEligible's options.
type EligibleOpts struct {
	Owned     bool // default true
	Stack     *Stack
	Draft     bool
	AllowBots bool // default true
}

// DefaultEligible is landingEligible's defaults.
func DefaultEligible() EligibleOpts { return EligibleOpts{Owned: true, AllowBots: true} }

func landingEligible(pr *PullRequest, o EligibleOpts) bool {
	if pr == nil || pr.State != "OPEN" || pr.IsDraft != o.Draft {
		return false
	}
	base := pr.BaseRefName
	if o.Stack != nil {
		base = o.Stack.Base
	}
	if base != P.Base {
		return false
	}
	if pr.Labels.PageInfo.HasNextPage || landingLabels(pr)[P.Cfg.Labels.HandsOff] {
		return false
	}
	if o.Owned && !(landingOwnerAuthored(pr) || (o.AllowBots && landingAllowedBot(pr))) {
		return false
	}
	return true
}

func landingReviewed(pr *PullRequest) bool {
	if pr.ReviewThreads.PageInfo.HasNextPage {
		return false
	}
	for _, t := range pr.ReviewThreads.Nodes {
		if !t.IsResolved {
			return false
		}
	}
	decision := pr.ReviewDecision
	if decision == "CHANGES_REQUESTED" || decision == "REVIEW_REQUIRED" {
		return false
	}
	return !P.Cfg.Landing.RequireApproval || decision == "APPROVED"
}

// landingOnlyFailedCertifications checks all contexts on the pinned commit,
// not a branch or merge ref.
func landingOnlyFailedCertifications(ctx context.Context, head string) (bool, error) {
	prefix := P.Cfg.Certification.StatusPrefix
	if prefix == "" {
		return false, nil
	}
	type rollup struct {
		Object *struct {
			Oid               string `json:"oid"`
			StatusCheckRollup *struct {
				Contexts ghConnection[struct {
					Typename   string `json:"__typename"`
					Context    string `json:"context"`
					State      string `json:"state"`
					Status     string `json:"status"`
					Conclusion string `json:"conclusion"`
				}] `json:"contexts"`
			} `json:"statusCheckRollup"`
		} `json:"object"`
	}
	cursor := ""
	failed := false
	for {
		after := ""
		if cursor != "" {
			after = ",after:" + graphQLString(cursor)
		}
		repo, err := landingQuery[rollup](ctx, "object(oid:"+graphQLString(head)+"){... on Commit{oid statusCheckRollup"+
			"{contexts(first:100"+after+"){nodes{__typename "+
			"... on StatusContext{context state} ... on CheckRun{status conclusion}} "+
			"pageInfo{hasNextPage endCursor}}}}}")
		if err != nil {
			return false, err
		}
		commit := repo.Object
		if commit == nil || commit.Oid != head || commit.StatusCheckRollup == nil {
			return false, nil
		}
		contexts := commit.StatusCheckRollup.Contexts
		for _, node := range contexts.Nodes {
			switch node.Typename {
			case "StatusContext":
				if node.State == "SUCCESS" {
					continue
				}
				if (node.State == "FAILURE" || node.State == "ERROR") && strings.HasPrefix(node.Context, prefix) {
					failed = true
					continue
				}
			case "CheckRun":
				c := node.Conclusion
				if node.Status == "COMPLETED" && (c == "SUCCESS" || c == "SKIPPED" || c == "NEUTRAL") {
					continue
				}
			}
			return false, nil
		}
		page := contexts.PageInfo
		if !page.HasNextPage {
			return failed, nil
		}
		if page.EndCursor == "" || page.EndCursor == cursor {
			return false, nil
		}
		cursor = page.EndCursor
	}
}

func landingMergeable(ctx context.Context, pr *PullRequest, readinessPassed bool) (bool, error) {
	if pr.Mergeable != "MERGEABLE" {
		return false, nil
	}
	switch pr.MergeStateStatus {
	case "CLEAN", "BEHIND", "BLOCKED":
		return true, nil
	}
	// A configured readiness gate may accept hosted coverage instead of local
	// attestations. Never turn that verdict into a successful local attestation.
	if pr.MergeStateStatus != "UNSTABLE" || !readinessPassed || len(P.Cfg.Landing.PRChecksReady) == 0 {
		return false, nil
	}
	return landingOnlyFailedCertifications(ctx, pr.HeadRefOid)
}

// landingPaused reports a hold or a live yield marker.
func landingPaused() bool { return landingPause() != "" }

// landingPause is the name of the marker that pauses landing, if any.
func landingPause() string {
	if Exists(filepath.Join(P.Data, "locks", "hold")) {
		return "hold"
	}
	if fi, err := os.Stat(yieldRunnersYield()); err == nil && !yieldRunnersStale(fi) {
		return "yield"
	}
	return ""
}

// EnqueueResult is the outcome of an enqueue attempt.
type EnqueueResult int

const (
	EnqueueQueued EnqueueResult = iota + 1
	EnqueueRecheck
	EnqueueStopped
)

func (r EnqueueResult) String() string {
	return map[EnqueueResult]string{EnqueueQueued: "QUEUED", EnqueueRecheck: "RECHECK", EnqueueStopped: "STOPPED"}[r]
}

func landingEnqueue(ctx context.Context, number int, head string, priority bool) (bool, error) {
	outcome, _, _, err := landingEnqueueResult(ctx, number, head, priority, nil)
	return outcome == EnqueueQueued, err
}

// landingStackAction validates the configured stack merge action against
// the base branch and returns it with the direct-merge method ("" for the
// merge queue).
func landingStackAction(ctx context.Context, stack *Stack) (action, method string, err error) {
	action = P.Cfg.Landing.StackMergeAction
	if action != "merge_queue" && action != "direct_merge" {
		return "", "", stackErrorf("landing.stack_merge_action must be merge_queue or direct_merge")
	}
	if stack.Base != P.Base {
		return "", "", stackErrorf("stack #%d targets unexpected base %s", stack.Number, strconv.Quote(stack.Base))
	}
	repo, err := landingQuery[struct {
		MergeQueue *struct {
			ID string `json:"id"`
		} `json:"mergeQueue"`
	}](ctx, "mergeQueue(branch:"+graphQLString(stack.Base)+"){id}")
	if err != nil {
		if ctx.Err() != nil {
			return "", "", err
		}
		return "", "", &StackError{msg: fmt.Sprintf("cannot determine merge queue for %s: %v", stack.Base, err), err: err}
	}
	if (repo.MergeQueue != nil) != (action == "merge_queue") {
		return "", "", stackErrorf("landing.stack_merge_action does not match the queue on %s", stack.Base)
	}
	if action == "merge_queue" {
		return action, "", nil
	}
	raw, err := stackRead(ctx, "")
	if err != nil {
		return "", "", err
	}
	// The repository's settings, by GitHub's names.
	var allowed map[string]any
	if err := json.Unmarshal(raw, &allowed); err != nil {
		return "", "", err
	}
	methods := []string{P.Cfg.Landing.StackMergeMethod}
	if methods[0] == "" {
		preference := ""
		if repo, err := landingQuery[struct {
			Method string `json:"viewerDefaultMergeMethod"`
		}](ctx, "viewerDefaultMergeMethod"); err == nil {
			preference = strings.ToLower(repo.Method)
		}
		methods = []string{preference, "merge", "squash", "rebase"}
	}
	for _, m := range methods {
		// GitHub's repository settings: allow_merge_commit, allow_squash_merge, allow_rebase_merge.
		setting := map[string]string{"merge": "allow_merge_commit", "squash": "allow_squash_merge", "rebase": "allow_rebase_merge"}[m]
		if setting != "" && allowed[setting] == true {
			return action, m, nil
		}
	}
	return "", "", stackErrorf("no allowed direct stack merge method")
}

// landingStackPulls fetches pull requests in chunks of up to 50 aliased
// GraphQL queries: fullSelection for fullPR and "state" for all other numbers.
// If a stub rejects aliased queries or omits an alias, missing PRs fall back
// to single-PR landingPull calls.
func landingStackPulls(ctx context.Context, numbers []int, fullPR int, fullSelection string) (map[int]*PullRequest, error) {
	out := make(map[int]*PullRequest, len(numbers))
	if len(numbers) == 0 {
		return out, nil
	}
	unique := make([]int, 0, len(numbers))
	seen := make(map[int]bool, len(numbers))
	for _, n := range numbers {
		if !seen[n] {
			seen[n] = true
			unique = append(unique, n)
		}
	}
	if len(unique) == 1 && unique[0] == fullPR {
		row, err := landingPull(ctx, fullPR, fullSelection)
		if err != nil {
			return nil, err
		}
		out[fullPR] = row
		return out, nil
	}
	var missing []int
	for chunk := range slices.Chunk(unique, 50) {
		var sel strings.Builder
		for _, n := range chunk {
			if n == fullPR {
				fmt.Fprintf(&sel, "p%d:pullRequest(number:%d){%s} ", n, n, fullSelection)
			} else {
				fmt.Fprintf(&sel, "p%d:pullRequest(number:%d){state} ", n, n)
			}
		}
		repo, err := landingQuery[map[string]*PullRequest](ctx, sel.String())
		if err != nil {
			var unavail *unavailableError
			if ctx.Err() != nil || errors.As(err, &unavail) {
				return nil, err
			}
			missing = append(missing, chunk...)
			continue
		}
		for _, n := range chunk {
			row, ok := (*repo)[fmt.Sprintf("p%d", n)]
			if !ok {
				missing = append(missing, n)
				continue
			}
			if row == nil {
				row = &PullRequest{}
			}
			out[n] = row
		}
	}
	for _, n := range missing {
		sel := "state"
		if n == fullPR {
			sel = fullSelection
		}
		row, err := landingPull(ctx, n, sel)
		if err != nil {
			return nil, err
		}
		out[n] = row
	}
	return out, nil
}

func landingStackEnqueue(ctx context.Context, pr int, head string, stack *Stack, info *PullRequest, active func() bool) (EnqueueResult, string, string, error) {
	action, method, err := landingStackAction(ctx, stack)
	if err != nil {
		return 0, "", "", err
	}
	preflight := func() error {
		fresh, err := stackLookup(ctx, pr)
		if err != nil {
			return err
		}
		if fresh == nil || fresh.Number != stack.Number || fresh.Base != stack.Base || !sameMembers(fresh.Prefix(), stack.Prefix()) {
			return stackErrorf("stack prefix changed before submission")
		}
		prefix := fresh.Prefix()
		pulls, err := landingStackPulls(ctx, memberNumbers(prefix), pr, landingReviewSelection)
		if err != nil {
			return err
		}
		for _, lower := range prefix[:len(prefix)-1] {
			row := pulls[lower.Number]
			if row == nil || row.State != "MERGED" {
				return stackErrorf("lower stack PR #%d is not merged", lower.Number)
			}
		}
		boundary := prefix[len(prefix)-1]
		current := pulls[pr]
		if current == nil {
			current = &PullRequest{}
		}
		o := DefaultEligible()
		o.Stack = fresh
		if !landingEligible(current, o) ||
			!landingAdmitted(pr, current) ||
			!landingReviewed(current) ||
			current.MergeQueueEntry != nil ||
			current.AutoMergeRequest != nil ||
			current.HeadRefOid != head ||
			current.HeadRefName != info.HeadRefName ||
			current.BaseRefName != info.BaseRefName {
			return stackErrorf("stack boundary changed or is no longer safe to submit")
		}
		mergeable, err := landingMergeable(ctx, current, true)
		if err != nil {
			return err
		}
		if !mergeable ||
			boundary.State != "open" ||
			boundary.Draft == nil || *boundary.Draft ||
			boundary.Head.Ref != current.HeadRefName ||
			boundary.Head.SHA != head ||
			landingPaused() ||
			!active() {
			return stackErrorf("stack boundary changed or is no longer safe to submit")
		}
		return nil
	}
	result, record, err := stackMerge(ctx, pr, head, stack, action, method, preflight)
	if err != nil {
		return 0, "", "", err
	}
	if result == "enqueued" && action != "merge_queue" {
		return 0, "", "", stackErrorf("unexpected queue result for direct stack merge; record: %s", record)
	}
	fresh, err := stackDetail(ctx, stack.Number, pr)
	if err != nil {
		return 0, "", "", err
	}
	if !slices.Equal(memberNumbers(fresh.Prefix()), memberNumbers(stack.Prefix())) {
		return 0, "", "", stackErrorf("stack prefix changed after merge-async; record: %s", record)
	}
	const verifySelection = "state headRefOid mergeQueueEntry{position}"
	verified, err := landingStackPulls(ctx, memberNumbers(fresh.Prefix()), pr, verifySelection)
	if err != nil {
		return 0, "", "", err
	}
	for _, member := range fresh.Prefix() {
		n := member.Number
		current := verified[n]
		if current == nil {
			current = &PullRequest{}
		}
		if current.State != "MERGED" && !(result == "enqueued" && n == pr &&
			current.State == "OPEN" && current.HeadRefOid == head && current.MergeQueueEntry != nil) {
			return 0, "", "", stackErrorf("could not verify #%d %s; record: %s", n, result, record)
		}
	}
	var upper []string
	for _, n := range fresh.Upper() {
		upper = append(upper, fmt.Sprintf("#%d", n))
	}
	remaining := strings.Join(upper, ", ")
	if remaining == "" {
		remaining = "none"
	}
	return EnqueueQueued, "", fmt.Sprintf("stack #%d %s; upper PRs not submitted: %s; record: %s", stack.Number, result, remaining, record), nil
}

// landingEnqueueResult tries to enqueue the PR at head and returns the
// outcome, the failure kind and a detail.
func landingEnqueueResult(ctx context.Context, number int, head string, priority bool, active func() bool) (EnqueueResult, string, string, error) {
	if active == nil {
		active = trainAlways
	}
	stackNumber, err := stackMembership(ctx, number)
	if err != nil {
		return 0, "", "", err
	}
	if stackNumber != 0 && priority {
		return EnqueueStopped, "", "use the landing train for native stacks", nil
	}
	var stack *Stack
	if stackNumber != 0 {
		if stack, err = stackDetail(ctx, stackNumber, number); err != nil {
			return 0, "", "", err
		}
		if problem := stackPrefixProblem(stack); problem != "" {
			return EnqueueStopped, "stack-prefix", problem, nil
		}
	}
	o := DefaultEligible()
	o.Owned = !priority
	o.Stack = stack
	// Check before and after the CI gate: never apply an old verdict to a new head.
	before, err := landingReview(ctx, number)
	if err != nil {
		return 0, "", "", err
	}
	if !landingEligible(before, o) || (!priority && !landingAdmitted(number, before)) || before.HeadRefOid != head {
		return EnqueueStopped, "", "PR head or eligibility changed", nil
	}
	if !priority && landingPaused() {
		return EnqueueStopped, "", "landing paused", nil
	}
	ready, _, rows, err := landingChecks(ctx, number)
	if err != nil {
		return 0, "", "", err
	}
	if !ready {
		var parts []string
		for _, row := range rows {
			parts = append(parts, strings.TrimSpace(row.Name+": "+row.Bucket+" "+row.Link))
		}
		summary := strings.Join(parts, ", ")
		if summary == "" {
			summary = "no checks"
		}
		return EnqueueRecheck, "readiness-gate", fmt.Sprintf("PR readiness gate rejected %s: %s", head, summary), nil
	}
	info, err := landingReview(ctx, number)
	if err != nil {
		return 0, "", "", err
	}
	if !landingEligible(info, o) || (!priority && !landingAdmitted(number, info)) || !landingReviewed(info) || info.HeadRefOid != head {
		return EnqueueStopped, "", "PR head, eligibility or review changed", nil
	}
	if info.MergeQueueEntry != nil {
		return EnqueueQueued, "", "", nil
	}
	mergeable, err := landingMergeable(ctx, info, !priority)
	if err != nil {
		return 0, "", "", err
	}
	if !mergeable {
		// GitHub can still be computing mergeability just after a head update.
		if info.Mergeable == "UNKNOWN" {
			return 0, "", "", &unavailableError{"github-unavailable", errors.New("GitHub has not computed the PR's mergeability yet")}
		}
		return EnqueueStopped, "mergeability", fmt.Sprintf("PR mergeability: %s (%s)", info.Mergeable, info.MergeStateStatus), nil
	}
	if stack != nil {
		if info.AutoMergeRequest != nil {
			return EnqueueStopped, "stack-auto-merge", "disable auto-merge before landing a stack", nil
		}
		return landingStackEnqueue(ctx, number, head, stack, info, active)
	}
	if member, err := stackMembership(ctx, number); err != nil {
		return 0, "", "", err
	} else if member != 0 || !active() {
		return EnqueueStopped, "", "PR membership or train assignment changed", nil
	}
	if priority {
		if !landingLabels(info)[P.Cfg.Labels.LandAsap] {
			return EnqueueStopped, "", "priority label removed", nil
		}
		result, err := landingGh(ctx, ghTimeout, "api", "graphql", "-f",
			"query=mutation($id:ID!,$sha:GitObjectID!){enqueuePullRequest("+
				"input:{pullRequestId:$id,jump:true,expectedHeadOid:$sha}){mergeQueueEntry{position}}}",
			"-f", "id="+info.ID, "-f", "sha="+head)
		if err != nil {
			return 0, "", "", err
		}
		if result.Code == 0 {
			queued, err := enqueuedEntry(result.Stdout)
			if err != nil {
				return 0, "", "", err
			}
			if queued {
				return EnqueueQueued, "", "", nil
			}
		}
		msg := strings.TrimSpace(result.Stderr)
		if msg == "" {
			msg = "priority enqueue rejected"
		}
		return EnqueueRecheck, "priority-enqueue", msg, nil
	}
	if landingPaused() {
		return EnqueueStopped, "", "landing paused", nil
	}
	flags := P.Expand(P.Cfg.Landing.MergeFlags, nil)
	if !slices.Contains(flags, "--auto") || slices.Contains(flags, "--admin") || slices.Contains(flags, "--disable-auto") {
		return 0, "", "", errors.New("landing.merge_flags must enable auto-merge without bypassing protections")
	}
	args := append(append([]string{"pr", "merge", strconv.Itoa(number)}, flags...), "--match-head-commit", head)
	result, err := landingGh(ctx, ghTimeout, args...)
	if err != nil {
		return 0, "", "", err
	}
	if result.Code != 0 {
		msg := strings.TrimSpace(result.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("gh merge exited %d", result.Code)
		}
		return EnqueueRecheck, fmt.Sprintf("merge-exit-%d", result.Code), msg, nil
	}
	return EnqueueQueued, "", "", nil
}

// enqueuedEntry reports whether an enqueuePullRequest mutation's response
// holds a merge queue entry.
func enqueuedEntry(out string) (bool, error) {
	var resp struct {
		Data struct {
			EnqueuePullRequest struct {
				MergeQueueEntry *QueueEntry `json:"mergeQueueEntry"`
			} `json:"enqueuePullRequest"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return false, fmt.Errorf("enqueuePullRequest: %w", err)
	}
	return resp.Data.EnqueuePullRequest.MergeQueueEntry != nil, nil
}

// assertOwner requires the authenticated login to be the owner.
func assertOwner(ctx context.Context) error {
	var user struct {
		Login string `json:"login"`
	}
	if err := ghJSON(ctx, &user, "api", "user"); err != nil {
		return err
	}
	if casefold(user.Login) != casefold(P.Owner) {
		return fmt.Errorf("authenticated GitHub login %s is not configured owner %s", strconv.Quote(user.Login), strconv.Quote(P.Owner))
	}
	return nil
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("bot-admissions/*.json")
