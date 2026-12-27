package prcoord

// Refresh, validate and land ready PRs handed off by implementers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const trainWaitingCapacity = "waiting-capacity"

// trainNoDecline is a step that never declines (any nonzero exit fails).
const trainNoDecline = -1 << 31

// trainLock serializes train.json updates in-process.
var trainLock sync.Mutex

// prView is `gh pr view --json
// state,isDraft,headRefName,headRefOid,baseRefOid,mergeStateStatus`.
type prView struct {
	State            string `json:"state"`
	IsDraft          bool   `json:"isDraft"`
	HeadRefName      string `json:"headRefName"`
	HeadRefOid       string `json:"headRefOid"`
	BaseRefOid       string `json:"baseRefOid"`
	MergeStateStatus string `json:"mergeStateStatus"`
}

// trainLanding is a train entry being landed, with the base its head was
// last read against.
type trainLanding struct {
	state.TrainEntry
	Base string
}

// Patchable for tests.
var (
	// trainSh runs a command and returns its exit status and output
	// (standard output, plus standard error when it failed). It fails only
	// when the command cannot run, times out or ctx ends.
	trainSh             func(ctx context.Context, argv []string, dir string, timeout time.Duration) (int, string, error)
	trainSleep          func(ctx context.Context, d time.Duration) error
	trainReview         func(ctx context.Context, n int) (*PullRequest, error)
	trainPrInfo         func(ctx context.Context, n int) (*prView, error) // nil when gh cannot say
	trainStatus         func(ctx context.Context, n int, stage, note string) error
	trainNeedAgent      func(ctx context.Context, n int, why string) error
	trainLand           func(ctx context.Context, l *trainLanding) error
	trainRefreshToDraft func(ctx context.Context, n int, wt, branch, head string, active func() bool) error
	// trainPRStates returns GitHub's state (OPEN, MERGED, CLOSED) for each PR.
	trainPRStates func(ctx context.Context, numbers []int) (map[int]string, error)
)

func init() {
	trainSh = trainShImpl
	trainSleep = sleepContext
	trainReview = landingReview
	trainPrInfo = trainPrInfoImpl
	trainStatus = trainStatusImpl
	trainNeedAgent = trainNeedAgentImpl
	trainLand = trainLandImpl
	trainRefreshToDraft = trainRefreshToDraftImpl
	trainPRStates = trainPRStatesImpl
	registerCommand("train", trainMain)
}

func trainPath() string { return filepath.Join(P.Data, "train.json") }

func trainQuickTests() []string { return P.Cfg.Landing.QuickTests }

// runePrefix is the first n code points of s.
func runePrefix(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// runeSuffix is the last n code points of s.
func runeSuffix(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// runesFrom is s without its first n code points.
func runesFrom(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return ""
	}
	return string(r[n:])
}

// optional is s, or nil when it is empty (an unknown head or base).
func optional(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func trainShImpl(ctx context.Context, argv []string, dir string, timeout time.Duration) (int, string, error) {
	r, err := runCaptureIn(ctx, argv, CmdOpts{Dir: dir, Timeout: timeout})
	if err != nil {
		return 0, "", err
	}
	if r.Code == 0 {
		return 0, r.Stdout, nil
	}
	return r.Code, r.Stdout + r.Stderr, nil
}

// trainLog adds a line to the coordinator log.
func trainLog(ctx context.Context, msg string) error {
	_, _, err := trainSh(ctx, CLI("log", msg), "", 0)
	return err
}

// trainRead reads train.json without its lock.
func trainRead() ([]state.TrainEntry, error) { return state.LoadTrain(trainPath()) }

// trainUpdate updates train.json under the in-process and file locks.
func trainUpdate(update func([]state.TrainEntry) ([]state.TrainEntry, error)) error {
	trainLock.Lock()
	defer trainLock.Unlock()
	release, err := lockFile(filepath.Join(P.Data, "locks", "train.lock"), true)
	if err != nil {
		return err
	}
	defer release()
	rows, err := state.LoadTrain(trainPath())
	if err != nil {
		return err
	}
	if rows, err = update(rows); err != nil {
		return err
	}
	return state.SaveTrain(trainPath(), rows)
}

func trainNow() string { return Strftime("%Y-%m-%d %H:%M", app.Clock.Now()) }

func trainStatusImpl(ctx context.Context, n int, stage, note string) error {
	if reflect.ValueOf(trainSh).Pointer() == reflect.ValueOf(trainShImpl).Pointer() {
		if err := updateState(func(s *state.State) error {
			pr := find(&s.PRs, func(p *state.PR) bool { return p.Number == n }, func() state.PR { return state.PR{Number: n} })
			pr.Stage = stage
			pr.Machine = "landing train"
			pr.Note = note
			sortPRs(s.PRs)
			applyLog(s, fmt.Sprintf("train #%d: %s: %s", n, stage, note))
			coordRefresh(s)
			return nil
		}); err != nil {
			return err
		}
	} else {
		if _, _, err := trainSh(ctx, CLI("pr", "--machine", "landing train", "--note", note, strconv.Itoa(n), stage), "", 0); err != nil {
			return err
		}
		if err := trainLog(ctx, fmt.Sprintf("train #%d: %s: %s", n, stage, note)); err != nil {
			return err
		}
	}
	return trainUpdate(func(rows []state.TrainEntry) ([]state.TrainEntry, error) {
		for i := range rows {
			if rows[i].PR == n {
				rows[i].Stage, rows[i].Note, rows[i].At = stage, note, trainNow()
			}
		}
		return rows, nil
	})
}

func trainNeedAgentImpl(ctx context.Context, n int, why string) error {
	if err := updateQuestions(true, func(qs []state.Question) ([]state.Question, bool) {
		return append(qs, state.Question{
			ID:       state.TextID(fmt.Sprintf("train-%d-%d", n, int64(UnixNow()))),
			Agent:    "landing-train",
			PR:       fmt.Sprintf("#%d", n),
			Question: why,
		}), true
	}); err != nil {
		return err
	}
	return trainStatus(ctx, n, "blocked", runePrefix(why, 200))
}

// trainParked reports a stage the train does not work on.
func trainParked(stage string) bool {
	return stage == trainWaitingCapacity || stage == "blocked" || stage == "closed" || stage == "merged"
}

// trainAtHead reports a row for head (rows that predate heads match any).
func trainAtHead(row *state.TrainEntry, head string) bool { return row.Head == "" || row.Head == head }

// trainRegistered: an active (not waiting or parked) entry at this head.
func trainRegistered(pr int, head string) (bool, error) {
	rows, err := trainRead()
	if err != nil {
		return false, err
	}
	for i := range rows {
		if rows[i].PR == pr && trainAtHead(&rows[i], head) && !trainParked(rows[i].Stage) {
			return true, nil
		}
	}
	return false, nil
}

// TrainRegisterOpts are register's options.
type TrainRegisterOpts struct {
	Readd       bool
	BlockedOnly bool
	WaitReason  string // register waiting for readiness capacity, for this reason
	Expected    string // only re-register the entry with this token
}

func trainRegister(ctx context.Context, pr int, wt, head string, o TrainRegisterOpts) error {
	wt = Resolve(wt)
	added := false
	stage := "new"
	if o.WaitReason != "" {
		stage = trainWaitingCapacity
	}
	err := trainUpdate(func(rows []state.TrainEntry) ([]state.TrainEntry, error) {
		if o.Expected != "" && !hasTrainRow(rows, func(r *state.TrainEntry) bool { return r.PR == pr && r.Token == o.Expected }) {
			return rows, nil
		}
		if o.BlockedOnly && !hasTrainRow(rows, func(r *state.TrainEntry) bool { return r.PR == pr && r.Stage == "blocked" }) {
			return nil, fmt.Errorf("#%d has no blocked landing train entry", pr)
		}
		for i := range rows {
			row := &rows[i]
			if row.PR != pr || !trainAtHead(row, head) {
				continue
			}
			current := row.Stage
			if current != "blocked" && current != "closed" && current != "merged" &&
				!((current == trainWaitingCapacity) != (o.WaitReason != "") || (o.Readd && row.Worktree != wt)) {
				if row.Head == "" {
					row.Head = head
				}
				return rows, nil
			}
		}
		added = true
		out := []state.TrainEntry{}
		for _, row := range rows {
			if row.PR != pr {
				out = append(out, row)
			}
		}
		entry := state.TrainEntry{PR: pr, Head: head, Worktree: wt, Stage: stage, Added: trainNow(), Token: UUID4Hex()}
		if o.WaitReason != "" {
			entry.Note, entry.At = o.WaitReason, trainNow()
		}
		return append(out, entry), nil
	})
	if err != nil {
		return err
	}
	switch {
	case o.WaitReason != "":
		if added {
			if err := trainLog(ctx, fmt.Sprintf("train #%d: %s: %s", pr, stage, o.WaitReason)); err != nil {
				return err
			}
		}
		fmt.Fprintf(app.Stdout, "#%d handed to the landing train (%s); the train will mark it ready when admitted. You can stop now.\n", pr, stage)
	case added:
		if err := trainLog(ctx, fmt.Sprintf("#%d: registered %s with the landing train (%s)", pr, runePrefix(head, 9), wt)); err != nil {
			return err
		}
		fmt.Fprintf(app.Stdout, "#%d handed to the landing train (%s); you can stop now.\n", pr, wt)
	case o.Expected == "":
		fmt.Fprintf(app.Stdout, "#%d already registered with the landing train at %s.\n", pr, runePrefix(head, 9))
	}
	return nil
}

func hasTrainRow(rows []state.TrainEntry, match func(*state.TrainEntry) bool) bool {
	for i := range rows {
		if match(&rows[i]) {
			return true
		}
	}
	return false
}

// trainRetry limits repeats of a train step for the PR at head ("" when
// unknown); extra is further input names and values.
func trainRetry(n int, head string, step string, extra ...any) *Retry {
	inputs := map[string]any{"pr": n, "head": optional(head), "settings": P.Cfg.Landing}
	for i := 0; i+1 < len(extra); i += 2 {
		inputs[extra[i].(string)] = extra[i+1]
	}
	return NewRetry(P.Data, "train-"+step, inputs)
}

// trainParkError stops the train's work on a PR until an agent acts.
type trainParkError struct {
	msg string
	err error
}

func (e *trainParkError) Error() string { return e.msg }
func (e *trainParkError) Unwrap() error { return e.err }

// trainParks reports an error that parks the PR rather than being
// retried: a refused retry or a park.
func trainParks(err error) bool {
	var park *trainParkError
	var limit *RetryLimitError
	return errors.As(err, &park) || errors.As(err, &limit)
}

func trainAlways() bool { return true }

func trainEnqueueChecked(ctx context.Context, n int, head string, active func() bool) (bool, error) {
	if active == nil {
		active = trainAlways
	}
	action := trainRetry(n, head, "enqueue")
	dropped, err := trainRetry(n, head, "merge-group").Previous("queue-failed_checks")
	if err != nil {
		return false, err
	}
	if len(dropped) > 0 {
		return false, &trainParkError{msg: fmt.Sprintf("Merge group failed at %s; diagnose before re-enqueueing. Log: %s",
			runePrefix(head, 9), dropped[len(dropped)-1])}
	}
	for attempt := 0; attempt < 2; attempt++ {
		if !active() || landingPaused() {
			return false, nil
		}
		if err := action.Check(); err != nil {
			return false, err
		}
		outcome, kind, detail, err := landingEnqueueResult(ctx, n, head, false, active)
		if err != nil {
			if ctx.Err() != nil || trainParks(err) || unavailable(err) {
				return false, err
			}
			if se := (*StackError)(nil); errors.As(err, &se) {
				log, rerr := action.Record("native-stack", err.Error())
				if rerr != nil {
					return false, rerr
				}
				return false, &trainParkError{fmt.Sprintf("Native stack landing stopped: %s; log %s", err, log), err}
			}
			if _, rerr := action.Record(failureClass(err), err.Error()); rerr != nil {
				return false, rerr
			}
			return false, err
		}
		if outcome == EnqueueQueued {
			if detail != "" {
				if err := trainLog(ctx, fmt.Sprintf("train #%d: %s", n, detail)); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		if outcome == EnqueueStopped {
			if strings.HasPrefix(kind, "stack-") {
				return false, &trainParkError{msg: detail}
			}
			return false, nil
		}
		if kind == "readiness-gate" {
			// Identified by the checks it names, so a rerun is a new attempt.
			action = trainRetry(n, head, "enqueue", "gate", detail)
		}
		log, err := action.Record(kind, detail)
		if err != nil {
			return false, err
		}
		if attempt == 0 {
			if err := action.Check(); err != nil {
				return false, err
			}
			if !active() || landingPaused() {
				return false, nil
			}
			current, err := trainReview(ctx, n)
			if err != nil {
				return false, err
			}
			if current.HeadRefOid == "" || current.HeadRefOid != head {
				return false, nil
			}
			if err := trainLog(ctx, fmt.Sprintf("train #%d: re-checking enqueue gate once; log %s", n, log)); err != nil {
				return false, err
			}
			if err := trainSleep(ctx, seconds(P.Cfg.Landing.EnqueueRetrySeconds)); err != nil {
				return false, err
			}
		}
	}
	return false, action.Check()
}

// trainGhJSON decodes the output of a successful gh call that printed an
// object or array into v, and reports whether it did.
func trainGhJSON(ctx context.Context, v any, args ...string) (bool, error) {
	code, out, err := trainSh(ctx, GhArgv(args...), "", ghTimeout)
	if err != nil {
		return false, err
	}
	trimmed := strings.TrimSpace(out)
	if code != 0 || !(strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) {
		return false, nil
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return false, fmt.Errorf("gh %s: %w", args[0], err)
	}
	return true, nil
}

func trainPrInfoImpl(ctx context.Context, n int) (*prView, error) {
	var info prView
	ok, err := trainGhJSON(ctx, &info, "pr", "view", strconv.Itoa(n), "--json", "state,isDraft,headRefName,headRefOid,baseRefOid,mergeStateStatus")
	if err != nil || !ok {
		return nil, err
	}
	return &info, nil
}

// errTrainPrState reports a failed `gh pr view`.
var errTrainPrState = &unavailableError{"github-unavailable", errors.New("could not read PR state")}

// trainLastRemoval is the PR's latest removal from the merge queue.
func trainLastRemoval(ctx context.Context, n int) (reason, at string, err error) {
	pr, err := landingPull(ctx, n, "timelineItems(last:1,itemTypes:[REMOVED_FROM_MERGE_QUEUE_EVENT])"+
		"{nodes{... on RemovedFromMergeQueueEvent{reason createdAt}}}")
	if err != nil || len(pr.TimelineItems.Nodes) == 0 {
		return "", "", err
	}
	return pr.TimelineItems.Nodes[0].Reason, pr.TimelineItems.Nodes[0].CreatedAt, nil
}

// trainOnlyCancelledRun: a workflow run's only non-success jobs are
// cancelled ones (plus aggregate gates).
func trainOnlyCancelledRun(ctx context.Context, runID string) (bool, error) {
	code, out, err := trainSh(ctx, GhArgv("run", "view", runID, "--json", "jobs"), "", 0)
	if err != nil {
		return false, err
	}
	var run struct {
		Jobs []runJob `json:"jobs"`
	}
	if code == 0 {
		if err := json.Unmarshal([]byte(out), &run); err != nil {
			return false, fmt.Errorf("gh run view %s: %w", runID, err)
		}
	}
	aggregates := map[string]bool{}
	for _, a := range P.Cfg.Landing.AggregateChecks {
		aggregates[a] = true
	}
	return trainOnlyCancelledJobs(run.Jobs, aggregates), nil
}

func trainOnlyCancelledJobs(jobs []runJob, aggregates map[string]bool) bool {
	anyCancelled := false
	for _, j := range jobs {
		if j.Conclusion == "cancelled" {
			anyCancelled = true
			break
		}
	}
	if !anyCancelled {
		return false
	}
	for _, j := range jobs {
		switch c := j.Conclusion; {
		case c == "success" || c == "skipped" || c == "neutral" || c == "cancelled":
		case c == "failure" && aggregates[j.Name]:
		default:
			return false
		}
	}
	return true
}

func trainOnlyCancelled(ctx context.Context, n int) (bool, error) {
	var runs []struct {
		DatabaseID int64  `json:"databaseId"`
		HeadBranch string `json:"headBranch"`
	}
	if _, err := trainGhJSON(ctx, &runs, "run", "list", "--event", "merge_group", "--limit", "40", "--json", "databaseId,headBranch"); err != nil {
		return false, err
	}
	for _, run := range runs {
		if strings.Contains(run.HeadBranch, fmt.Sprintf("pr-%d-", n)) {
			return trainOnlyCancelledRun(ctx, strconv.FormatInt(run.DatabaseID, 10))
		}
	}
	return false, nil
}

func trainUTCStamp() string { return Strftime("%Y-%m-%dT%H:%M:%SZ", app.Clock.Now().UTC()) }

// trainMerged records that the PR, handed to GitHub at head, merged at
// mergedHead. GitHub checks the expected head when auto-merge is armed, not
// when it merges, so another head can have merged unreviewed.
func trainMerged(ctx context.Context, n int, head, mergedHead string) error {
	if head == "" || mergedHead == "" || mergedHead == head {
		return trainStatus(ctx, n, "merged", "landed by the train")
	}
	note := fmt.Sprintf("merged at %s, not at the reviewed head %s", runePrefix(mergedHead, 9), runePrefix(head, 9))
	if err := trainNeedAgent(ctx, n, fmt.Sprintf("#%d %s; review the difference on %s.", n, note, P.Base)); err != nil {
		return err
	}
	return trainStatus(ctx, n, "merged", note)
}

// trainDisarm turns off the PR's auto-merge, if it is armed, so that GitHub
// does not merge it behind a parked entry. It returns what to tell the agent
// if that failed.
func trainDisarm(ctx context.Context, n int) (problem string, err error) {
	pr, err := landingPull(ctx, n, "autoMergeRequest{enabledAt}")
	if err != nil || pr.AutoMergeRequest == nil {
		return "", err
	}
	r, err := landingGh(ctx, ghTimeout, "pr", "merge", strconv.Itoa(n), "--disable-auto")
	if err == nil && r.Code != 0 {
		err = ghFailed(r, "gh pr merge --disable-auto failed")
	}
	if err != nil && (ctx.Err() != nil || unavailable(err)) {
		return "", err
	}
	if err != nil {
		return fmt.Sprintf(" Auto-merge is still armed (%s): turn it off first.", err), nil
	}
	return "", trainLog(ctx, fmt.Sprintf("train #%d: turned off auto-merge", n))
}

// trainWaitMergedOrRemoved returns true once merged, false when parked,
// closed or withdrawn.
func trainWaitMergedOrRemoved(ctx context.Context, n int, head, since string, active func() bool) (bool, error) {
	if active == nil {
		active = trainAlways
	}
	action := trainRetry(n, head, "merge-group")
	limit := time.Duration(P.Cfg.Landing.AutoMergeHours * float64(time.Hour))
	var outside time.Time // since when the PR has not been in the merge queue
	for active() {
		info, err := trainPrInfo(ctx, n)
		if err != nil {
			return false, err
		}
		if info != nil && info.State == "MERGED" {
			return true, trainMerged(ctx, n, head, info.HeadRefOid)
		}
		if info != nil && info.State == "CLOSED" {
			return false, trainStatus(ctx, n, "closed", "closed without merging")
		}
		pr, err := landingPull(ctx, n, "headRefOid mergeQueueEntry{position}")
		if err != nil {
			return false, err
		}
		// Both reads must agree: either can lag behind our own push.
		if info != nil && info.HeadRefOid != head && pr.HeadRefOid != "" && pr.HeadRefOid != head {
			problem, err := trainDisarm(ctx, n)
			if err != nil {
				return false, err
			}
			return false, trainNeedAgent(ctx, n, fmt.Sprintf("#%d: head changed from %s to %s while waiting to merge; review the new head, then use finish-draft.%s",
				n, runePrefix(head, 9), runePrefix(pr.HeadRefOid, 9), problem))
		}
		if pr.MergeQueueEntry != nil {
			outside = time.Time{}
		} else {
			if outside.IsZero() {
				outside = app.Clock.Now()
			}
			reason, at, err := trainLastRemoval(ctx, n)
			if err != nil {
				return false, err
			}
			if at != "" && at >= since {
				if landingPaused() {
					if err := trainSleep(ctx, 120*time.Second); err != nil {
						return false, err
					}
					continue
				}
				cancelled := false
				if reason == "failed_checks" {
					if cancelled, err = trainOnlyCancelled(ctx, n); err != nil {
						return false, err
					}
				}
				if cancelled && (info == nil || info.HeadRefOid != head) {
					return false, trainNeedAgent(ctx, n, fmt.Sprintf("#%d: cancellation-only retry could not safely enqueue; head changed.", n))
				}
				retried, err := action.Previous("queue-cancelled")
				if err != nil {
					return false, err
				}
				if cancelled && len(retried) == 0 {
					// The merge-group run was cancelled (queue rebuilt), not failed: re-enqueue once.
					if !active() {
						return false, nil
					}
					if _, err := action.Record("queue-cancelled", fmt.Sprintf("Merge-group cancellation at %s.", at)); err != nil {
						return false, err
					}
					queued, err := trainEnqueueChecked(ctx, n, head, active)
					if err != nil {
						return false, err
					}
					if !queued {
						return false, trainNeedAgent(ctx, n, fmt.Sprintf("#%d: cancellation-only retry could not safely enqueue.", n))
					}
					if err := trainStatus(ctx, n, "queued", "merge-group run was cancelled (queue rebuilt); re-enqueued"); err != nil {
						return false, err
					}
					since, outside = trainUTCStamp(), time.Time{}
					if err := trainSleep(ctx, 120*time.Second); err != nil {
						return false, err
					}
					continue
				}
				why := fmt.Sprintf("#%d was removed from the merge queue (%s at %s); look at the merge-group run.", n, reason, at)
				log, err := action.Record("queue-"+reason, why)
				if err != nil {
					return false, err
				}
				return false, trainNeedAgent(ctx, n, why+" Log: "+log)
			}
			if limit > 0 && app.Clock.Now().Sub(outside) >= limit {
				problem, err := trainDisarm(ctx, n)
				if err != nil {
					return false, err
				}
				return false, trainNeedAgent(ctx, n, fmt.Sprintf("#%d has not reached the merge queue %s after it was submitted; check what its merge waits for, then use train retry %d.%s",
					n, limit, n, problem))
			}
		}
		if err := trainSleep(ctx, 180*time.Second); err != nil {
			return false, err
		}
	}
	return false, nil
}

// trainSettledHead gives GitHub time to report our own just-pushed head
// before calling it foreign.
func trainSettledHead(ctx context.Context, n int, expected string, attempts int, pause time.Duration) (string, error) {
	read := func() (string, error) {
		info, err := trainPrInfo(ctx, n)
		if err != nil || info == nil {
			return "", err
		}
		return info.HeadRefOid, nil
	}
	head, err := read()
	for i := 0; err == nil && i < attempts && head != expected; i++ {
		if err = trainSleep(ctx, pause); err == nil {
			head, err = read()
		}
	}
	if err != nil {
		return "", err
	}
	if head == "" {
		return "", errTrainPrState
	}
	return head, nil
}

func splitNul(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, "\x00") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func trainAllGenerated(paths []string) bool {
	for _, p := range paths {
		if !P.GeneratedFull(p) {
			return false
		}
	}
	return true
}

// refreshResult is what a refresh did.
type refreshResult int

const (
	refreshStopped   refreshResult = iota // stopped; an agent was asked or the entry withdrawn
	refreshUnchanged                      // the head already contains the base
	refreshPushed                         // a refreshed head was pushed
	refreshQueued                         // the PR is in the merge queue; nothing pushed
)

// trainRefresh merges the base, regenerates and pushes. draftHead, when
// not empty, is the draft head the refresh may replace.
func trainRefresh(ctx context.Context, n int, wt, branch string, active func() bool, draftHead string) (refreshResult, error) {
	if active == nil {
		active = trainAlways
	}
	sh := func(timeout time.Duration, argv ...string) (int, string, error) {
		return trainSh(ctx, argv, wt, timeout)
	}
	ask := func(why string) (refreshResult, error) { return refreshStopped, trainNeedAgent(ctx, n, why) }
	remoteBranch := P.Remote + "/" + branch
	if _, err := trainGitStep(ctx, wt, "fetch", "-q", P.Remote, P.Base, branch); err != nil {
		return 0, err
	}
	_, out, err := sh(0, "git", "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return 0, err
	}
	var dirty []string
	for _, line := range splitLines(out) {
		if strings.TrimSpace(line) != "" {
			dirty = append(dirty, runesFrom(line, 3))
		}
	}
	if len(dirty) > 0 && trainAllGenerated(dirty) {
		// Leftover regeneration from an interrupted refresh: it is regenerated below anyway.
		if _, err := trainGitStep(ctx, wt, append([]string{"checkout", "--"}, dirty...)...); err != nil {
			return 0, err
		}
		out = ""
	}
	if strings.TrimSpace(out) != "" {
		return ask(fmt.Sprintf("#%d: worktree %s has uncommitted changes; train won't touch it.", n, wt))
	}
	// Keep unpushed local commits (e.g. an agent's conflict resolution) when they build on the remote branch.
	_, cur, err := sh(0, "git", "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return 0, err
	}
	onBranch := strings.TrimSpace(cur) == branch
	ahead := false
	if onBranch {
		code, _, err := sh(0, "git", "merge-base", "--is-ancestor", remoteBranch, "HEAD")
		if err != nil {
			return 0, err
		}
		ahead = code == 0
	}
	if !ahead {
		// Never destroy divergent commits (or switch an unrelated branch in a supplied worktree).
		diverged := !onBranch
		if !diverged {
			code, _, err := sh(0, "git", "merge-base", "--is-ancestor", "HEAD", remoteBranch)
			if err != nil {
				return 0, err
			}
			diverged = code != 0
		}
		if diverged {
			return ask(fmt.Sprintf("#%d: worktree branch is wrong or diverged; local commits left intact.", n))
		}
		if _, err := trainGitStep(ctx, wt, "merge", "--ff-only", remoteBranch); err != nil {
			return 0, err
		}
	}
	_, localOnly, err := sh(0, "git", "rev-list", "--count", remoteBranch+"..HEAD")
	if err != nil {
		return 0, err
	}
	code, _, err := sh(0, "git", "merge-base", "--is-ancestor", P.BaseRef(), "HEAD")
	if err != nil {
		return 0, err
	}
	if lo := strings.TrimSpace(localOnly); code == 0 && lo != "" && lo != "0" {
		code = 1 // main already merged locally but unpushed: still run regen/gate/push below
	}
	if code == 0 {
		return refreshUnchanged, nil
	}
	if code, out, err = sh(0, "git", "-c", "merge.generated.driver=true", "merge", "--no-edit", P.BaseRef()); err != nil {
		return 0, err
	}
	if code != 0 {
		_, conflicted, err := sh(0, "git", "diff", "--name-only", "-z", "--diff-filter=U")
		if err != nil {
			return 0, err
		}
		files := splitNul(conflicted)
		if len(files) == 0 {
			return 0, errors.New("git merge failed: " + runeSuffix(out, 500))
		}
		if !trainAllGenerated(files) {
			if _, _, err := sh(0, "git", "merge", "--abort"); err != nil {
				return 0, err
			}
			return ask(fmt.Sprintf("#%d: merging main conflicts in source files %s; needs an agent to resolve.", n, jsonList(files)))
		}
		// Partition conflicted files into those present on base vs deleted on base
		// via chunked ls-tree instead of spawning git cat-file per file.
		inBase := make(map[string]bool, len(files))
		for chunk := range slices.Chunk(files, 250) {
			lsArgs := append([]string{"git", "--literal-pathspecs", "ls-tree", "--name-only", "-z", P.BaseRef(), "--"}, chunk...)
			lsCode, lsOut, err := sh(0, lsArgs...)
			if err != nil {
				return 0, err
			}
			if lsCode != 0 {
				return 0, fmt.Errorf("git ls-tree failed: %s", runeSuffix(lsOut, 500))
			}
			for _, f := range splitNul(lsOut) {
				inBase[f] = true
			}
		}
		var onMain, deleted []string
		for _, f := range files {
			if inBase[f] {
				onMain = append(onMain, f)
			} else {
				deleted = append(deleted, f)
			}
		}
		// Take main's side. If main deleted the file (modify/delete), delete it too; never resurrect it.
		for chunk := range slices.Chunk(deleted, 250) {
			if _, err := trainGitStep(ctx, wt, append([]string{"--literal-pathspecs", "rm", "-q", "--"}, chunk...)...); err != nil {
				return 0, err
			}
		}
		for chunk := range slices.Chunk(onMain, 250) {
			if _, err := trainGitStep(ctx, wt, append([]string{"--literal-pathspecs", "checkout", "--theirs", "--"}, chunk...)...); err != nil {
				return 0, err
			}
			if _, err := trainGitStep(ctx, wt, append([]string{"--literal-pathspecs", "add", "--"}, chunk...)...); err != nil {
				return 0, err
			}
		}
		if _, err := trainGitStep(ctx, wt, "-c", "core.editor=true", "commit", "--no-edit", "-q"); err != nil {
			return 0, err
		}
	}
	_, gone, err := sh(0, "git", "diff", "--name-only", "-z", "--diff-filter=A", P.BaseRef(), "HEAD")
	if err != nil {
		return 0, err
	}
	var genFiles []string
	for _, f := range splitNul(gone) {
		if P.GeneratedFull(f) {
			genFiles = append(genFiles, f)
		}
	}
	var stale []string
	if len(genFiles) > 0 {
		deletedInBase := make(map[string]bool, len(genFiles))
		for chunk := range slices.Chunk(genFiles, 250) {
			logArgs := append([]string{"git", "--literal-pathspecs", "log", "-m", "--no-renames", "--diff-filter=D", "--name-only", "--format=", "-z", P.BaseRef(), "--"}, chunk...)
			logCode, logOut, err := sh(0, logArgs...)
			if err != nil {
				return 0, err
			}
			if logCode != 0 {
				return 0, fmt.Errorf("git log failed: %s", runeSuffix(logOut, 500))
			}
			for _, f := range splitNul(logOut) {
				deletedInBase[f] = true
			}
		}
		for _, f := range genFiles {
			if deletedInBase[f] {
				stale = append(stale, f)
			}
		}
	}
	if len(stale) > 0 { // generated file main deleted but this PR still carries: remove it
		for chunk := range slices.Chunk(stale, 250) {
			if _, err := trainGitStep(ctx, wt, append([]string{"--literal-pathspecs", "rm", "-q", "--"}, chunk...)...); err != nil {
				return 0, err
			}
		}
		if _, err := trainGitStep(ctx, wt, "commit", "-q", "-m", "Drop generated files that main no longer tracks"); err != nil {
			return 0, err
		}
	}
	for _, step := range []struct {
		name string
		cmd  config.Command
	}{{"provision", P.Cfg.Landing.Provision}, {"regenerate", P.Cfg.Landing.Regenerate}} {
		command := P.Expand(step.cmd, map[string]string{"worktree": wt, "pr": strconv.Itoa(n)})
		if len(command) > 0 {
			code, out, log, err := trainRunStep(ctx, n, wt, step.name, command, 1800*time.Second, trainNoDecline)
			if err != nil {
				return 0, err
			}
			if code != 0 {
				return ask(fmt.Sprintf("#%d: %s failed after merging the base; log %s\n%s", n, step.name, log, runeSuffix(out, 1500)))
			}
		}
	}
	_, changed, err := sh(0, "git", "status", "--porcelain")
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(changed) != "" {
		var paths []string
		for _, line := range splitLines(changed) {
			paths = append(paths, runesFrom(line, 3))
		}
		if !trainAllGenerated(paths) {
			return ask(fmt.Sprintf("#%d: regeneration modified non-generated files; review %s.", n, wt))
		}
		if _, err := trainGitStep(ctx, wt, append([]string{"add", "-A", "--"}, paths...)...); err != nil {
			return 0, err
		}
		if _, err := trainGitStep(ctx, wt, "commit", "-q", "-m", "Regenerate references after merging the base"); err != nil {
			return 0, err
		}
	}
	gate := P.Expand(P.Cfg.Landing.QuickGate, map[string]string{"worktree": wt, "pr": strconv.Itoa(n)})
	quick := trainExistingTests(wt)
	code, out, log := 0, "", ""
	if len(gate) > 0 && (len(quick) > 0 || len(trainQuickTests()) == 0) {
		host := P.Cfg.Landing.QuickHost
		if host != "" {
			args := append([]string{"rt", "--admit-now", host, wt, "--"}, gate...)
			if code, out, log, err = trainRunStep(ctx, n, wt, "quick-gate", CLI(append(args, quick...)...), 5400*time.Second, remoteRtNotAdmitted); err != nil {
				return 0, err
			}
		}
		if host == "" || code == remoteRtNotAdmitted {
			command := P.Expand(P.Cfg.Landing.QuickLocalPrefix, map[string]string{"pr": strconv.Itoa(n)})
			argv := append(append(append([]string{}, command...), gate...), quick...)
			if code, out, log, err = trainRunStep(ctx, n, wt, "quick-gate", argv, 5400*time.Second, trainNoDecline); err != nil {
				return 0, err
			}
		}
	}
	if code != 0 {
		var kept []string
		for _, l := range splitLines(out) {
			if !strings.Contains(l, "agent-coord:") {
				kept = append(kept, l)
			}
		}
		tail := runeSuffix(strings.Join(kept, "\n"), 1500)
		return ask(fmt.Sprintf("#%d: quick gate failed after merging main + regen; log %s\n%s", n, log, tail))
	}
	if !active() {
		return refreshStopped, nil
	}
	current, err := trainReview(ctx, n)
	if err != nil {
		return 0, err
	}
	if current.MergeQueueEntry != nil {
		return refreshQueued, nil // preserve any unpushed local resolutions
	}
	remoteHead, err := trainGitStep(ctx, wt, "rev-parse", remoteBranch)
	if err != nil {
		return 0, err
	}
	remoteHead = strings.TrimSpace(remoteHead)
	var allowed bool
	if draftHead == "" {
		allowed = landingEligible(current, DefaultEligible())
	} else {
		ready := *current
		ready.IsDraft = false
		allowed = current.IsDraft && remoteHead == draftHead && landingEligible(&ready, DefaultEligible())
	}
	if !allowed || current.HeadRefOid != remoteHead {
		return ask(fmt.Sprintf("#%d: head or eligibility changed during refresh; no push made.", n))
	}
	if !active() {
		return refreshStopped, nil
	}
	code, out, log, err = trainRunStep(ctx, n, wt, "push", []string{"git", "push", "-q", P.Remote, "HEAD:refs/heads/" + branch}, 180*time.Second, trainNoDecline)
	if err != nil {
		return 0, err
	}
	if code != 0 {
		return ask(fmt.Sprintf("#%d: push failed; log %s: %s", n, log, runeSuffix(out, 500)))
	}
	return refreshPushed, nil
}

// trainGitStep runs git in wt (timeout 180 s) and fails when git does.
func trainGitStep(ctx context.Context, wt string, args ...string) (string, error) {
	code, out, err := trainSh(ctx, append([]string{"git"}, args...), wt, 180*time.Second)
	if err != nil {
		return "", err
	}
	if code != 0 {
		err := fmt.Errorf("git %s failed: %s", args[0], runeSuffix(out, 500))
		if args[0] == "fetch" {
			return "", ghError(err, out)
		}
		return "", err
	}
	return out, nil
}

// trainRefreshRequirements returns conflicts and shared generated paths
// (sorted), not mere distance from base.
func trainRefreshRequirements(ctx context.Context, wt, base, head string) (conflicts, overlap []string, err error) {
	ancestor, err := trainGitStep(ctx, wt, "merge-base", base, head)
	if err != nil {
		return nil, nil, err
	}
	ancestor = strings.TrimSpace(ancestor)
	if ancestor == base {
		return []string{}, []string{}, nil
	}
	changes := func(tip string) (map[string]bool, error) {
		out, err := trainGitStep(ctx, wt, "diff", "--name-only", "--no-renames", "-z", ancestor, tip, "--")
		set := map[string]bool{}
		for _, p := range strings.Split(strings.TrimRight(out, "\x00"), "\x00") {
			set[p] = true
		}
		return set, err
	}
	onBase, err := changes(base)
	if err != nil {
		return nil, nil, err
	}
	onHead, err := changes(head)
	if err != nil {
		return nil, nil, err
	}
	overlap = []string{}
	for p := range onBase {
		if onHead[p] && P.GeneratedFull(p) {
			overlap = append(overlap, p)
		}
	}
	sort.Strings(overlap)
	code, out, err := trainSh(ctx, []string{"git", "-c", laneDriver,
		"merge-tree", "--write-tree", "--name-only", base, head}, wt, 90*time.Second)
	if err != nil {
		return nil, nil, err
	}
	if code != 0 && code != 1 {
		return nil, nil, errors.New("could not compute merge requirements: " + runeSuffix(out, 500))
	}
	conflicts = []string{}
	if code != 0 {
		first, _, _ := strings.Cut(out, "\n\n")
		lines := splitLines(first)
		if len(lines) > 1 {
			for _, p := range lines[1:] {
				if p != "" {
					conflicts = append(conflicts, p)
				}
			}
		}
		if len(conflicts) == 0 {
			return nil, nil, errors.New("could not identify files requiring conflict resolution")
		}
	}
	return conflicts, overlap, nil
}

// trainRequirements is what landing a head on the latest base requires.
type trainRequirements struct {
	base               string
	conflicts, overlap []string
}

func trainLatestRequirements(ctx context.Context, n int, head string) (trainRequirements, error) {
	ref := fmt.Sprintf("refs/coord/train/%d", n)
	if _, err := trainGitStep(ctx, P.Checkout, "fetch", "-q", P.Remote, P.Base, fmt.Sprintf("+pull/%d/head:%s", n, ref)); err != nil {
		return trainRequirements{}, err
	}
	fetched, err := trainGitStep(ctx, P.Checkout, "rev-parse", ref)
	if err != nil {
		return trainRequirements{}, err
	}
	if strings.TrimSpace(fetched) != head {
		return trainRequirements{}, fmt.Errorf("#%d: head changed outside the train", n)
	}
	base, err := trainGitStep(ctx, P.Checkout, "rev-parse", P.BaseRef())
	if err != nil {
		return trainRequirements{}, err
	}
	base = strings.TrimSpace(base)
	conflicts, overlap, err := trainRefreshRequirements(ctx, P.Checkout, base, head)
	return trainRequirements{base, conflicts, overlap}, err
}

// trainUnresolvedSourceConflicts asks an agent (and reports true) when
// source files conflict with the base and the worktree has not resolved
// them.
func trainUnresolvedSourceConflicts(ctx context.Context, n int, wt, head, base string, conflicts []string) (bool, error) {
	var source []string
	for _, p := range conflicts {
		if !P.GeneratedFull(p) {
			source = append(source, p)
		}
	}
	if len(source) == 0 {
		return false, nil
	}
	local, err := trainGitStep(ctx, wt, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	if local = strings.TrimSpace(local); local != head {
		code, _, err := trainSh(ctx, []string{"git", "merge-base", "--is-ancestor", head, local}, wt, 30*time.Second)
		if err != nil {
			return false, err
		}
		if code == 0 {
			localConflicts, _, err := trainRefreshRequirements(ctx, wt, base, local)
			if err != nil {
				return false, err
			}
			if trainAllGenerated(localConflicts) {
				return false, nil
			}
		}
	}
	return true, trainNeedAgent(ctx, n, fmt.Sprintf("#%d: conflicts with main in source files %s; needs an agent to resolve.", n, jsonList(source)))
}

func trainRefreshToDraftImpl(ctx context.Context, n int, wt, branch, head string, active func() bool) error {
	current, err := trainReview(ctx, n)
	if err != nil {
		return err
	}
	if !active() || !landingEligible(current, DefaultEligible()) || current.HeadRefOid != head {
		return nil
	}
	bot := landingAllowedBot(current)
	if bot && (!landingAdmitted(n, current) || current.HeadRefName != branch) {
		return trainNeedAgent(ctx, n, fmt.Sprintf("#%d: bot PR branch or admission changed; no refresh made.", n))
	}
	if current.MergeQueueEntry != nil || current.AutoMergeRequest != nil {
		return trainNeedAgent(ctx, n, fmt.Sprintf("#%d: dequeue or disable auto-merge before refreshing this PR.", n))
	}
	if err := ghDo(ctx, "pr", "ready", strconv.Itoa(n), "--undo"); err != nil {
		return err
	}
	if err := landingDropAdmission(n); err != nil {
		return err
	}
	result, err := trainRefresh(ctx, n, wt, branch, active, head)
	switch {
	case err != nil:
		return err
	case result == refreshPushed:
		return trainNeedAgent(ctx, n, fmt.Sprintf("#%d: refresh changed the head; review the new draft, then use finish-draft.", n))
	case result == refreshUnchanged:
		return trainNeedAgent(ctx, n, fmt.Sprintf("#%d: refresh is no longer needed; re-admit the draft with finish-draft.", n))
	}
	return nil
}

func trainFailed(conclusion string) bool { return conclusion == "failure" || conclusion == "timed_out" }

// trainMainConclusions returns the latest completed conclusion of each named
// check on main's first-parent history from tip (stopping at stop).
func trainMainConclusions(ctx context.Context, tip string, names []string, stop string) (map[string]string, error) {
	limit := P.Cfg.Landing.MainHistoryCommits
	span := []string{tip}
	if stop != "" {
		span = append(span, "^"+stop)
	}
	list, err := trainGitStep(ctx, P.Checkout, append([]string{"rev-list", "--first-parent", fmt.Sprintf("--max-count=%d", limit)}, span...)...)
	if err != nil {
		return nil, err
	}
	shas := strings.Fields(list)
	found := map[string]string{}
	missing := func() bool {
		for _, n := range names {
			if _, ok := found[n]; !ok {
				return true
			}
		}
		return false
	}
	type checkRunPage struct {
		CheckRuns []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	type shaResult struct {
		pages []checkRunPage
		ok    bool
		err   error
	}
	// Fetch commits in parallel waves (4 then 8) so common short-history lookups
	// avoid excess calls while deeper histories finish in ~1-2 RTTs.
	waveSize := 4
	for offset := 0; offset < len(shas) && missing(); {
		if githubPause() > 0 {
			return nil, &unavailableError{"github-unavailable", errors.New("GitHub rate limit pause active")}
		}
		end := min(offset+waveSize, len(shas))
		wave := shas[offset:end]
		offset = end
		waveSize = 8
		results := make([]shaResult, len(wave))
		var wg sync.WaitGroup
		for i, sha := range wave {
			wg.Add(1)
			go func(idx int, sha string) {
				defer wg.Done()
				var pages []checkRunPage
				ok, err := trainGhJSON(ctx, &pages, "api", fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=100&filter=latest", P.Repo, sha), "--paginate", "--slurp")
				if err != nil {
					results[idx].err = err
					return
				}
				results[idx] = shaResult{pages: pages, ok: ok}
			}(i, sha)
		}
		wg.Wait()
		for _, res := range results {
			if res.err != nil {
				return nil, res.err
			}
			if !res.ok {
				return found, nil // unknown history: never guess
			}
			for _, page := range res.pages {
				for _, run := range page.CheckRuns {
					if _, seen := found[run.Name]; !seen && run.Status == "completed" && slicesContains(names, run.Name) {
						found[run.Name] = run.Conclusion
					}
				}
			}
			if !missing() {
				return found, nil
			}
		}
	}
	return found, nil
}

func slicesContains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// trainFixedOnMain returns the failing checks (sorted) that main already
// failed at or before the PR's merge-base and has since fixed. Empty unless
// every non-passing check qualifies, so a real PR failure is never refreshed
// away.
func trainFixedOnMain(ctx context.Context, head string, rows []CheckRow) ([]string, error) {
	set := map[string]bool{}
	for _, row := range rows {
		if row.Bucket == "pass" || row.Bucket == "skipping" {
			continue
		}
		if row.Name == "" || row.Bucket != "fail" {
			return nil, nil
		}
		set[row.Name] = true
	}
	if len(set) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	tip, err := trainGitStep(ctx, P.Checkout, "rev-parse", P.BaseRef())
	if err != nil {
		return nil, err
	}
	fork, err := trainGitStep(ctx, P.Checkout, "merge-base", P.BaseRef(), head)
	if err != nil {
		return nil, err
	}
	tip, fork = strings.TrimSpace(tip), strings.TrimSpace(fork)
	if fork == tip {
		return nil, nil
	}
	var before, after map[string]string
	var beforeErr, afterErr error
	bothCtx, cancelBoth := context.WithCancel(ctx)
	defer cancelBoth()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		before, beforeErr = trainMainConclusions(bothCtx, fork, names, "")
		if beforeErr != nil {
			cancelBoth()
		}
	}()
	go func() {
		defer wg.Done()
		after, afterErr = trainMainConclusions(bothCtx, tip, names, fork)
		if afterErr != nil {
			cancelBoth()
		}
	}()
	wg.Wait()
	if err := firstPoolErr(ctx, beforeErr, afterErr); err != nil {
		return nil, err
	}
	for _, name := range names {
		if !trainFailed(before[name]) || after[name] != "success" {
			return nil, nil
		}
	}
	return names, nil
}

// trainRefreshIfMainFixed refreshes a PR whose checks failed only because it
// is built on a red main that is green again.
func trainRefreshIfMainFixed(ctx context.Context, n int, wt, branch, head string, rows []CheckRow, stacked bool, active func() bool) (bool, error) {
	if stacked {
		return false, nil
	}
	fixed, err := trainFixedOnMain(ctx, head, rows)
	if err != nil || len(fixed) == 0 {
		return false, err
	}
	if err := trainStatus(ctx, n, "fixing", fmt.Sprintf("checks %s failed on main at this PR's base and pass on main now; refreshing with main", jsonList(fixed))); err != nil {
		return false, err
	}
	return true, trainRefreshToDraft(ctx, n, wt, branch, head, active)
}

func trainExistingTests(wt string) []string {
	var out []string
	for _, t := range trainQuickTests() {
		if IsFile(filepath.Join(wt, t)) {
			out = append(out, t)
		}
	}
	return out
}

// trainRunStep runs a step's command in wt and records a failure (any
// nonzero exit other than declined) for the retry limit.
func trainRunStep(ctx context.Context, n int, wt, step string, command []string, timeout time.Duration, declined int) (code int, out, log string, err error) {
	head, err := trainGitStep(ctx, wt, "rev-parse", "HEAD")
	if err != nil {
		return 0, "", "", err
	}
	action := trainRetry(n, strings.TrimSpace(head), step, "argv", command)
	if err := action.Check(); err != nil {
		return 0, "", "", err
	}
	code, out, err = trainSh(ctx, command, wt, timeout)
	if err != nil {
		if ctx.Err() == nil {
			if _, rerr := action.Record(failureClass(err), err.Error()); rerr != nil {
				return 0, "", "", rerr
			}
		}
		return 0, "", "", err
	}
	if code != 0 && code != declined {
		if log, err = action.Record(fmt.Sprintf("exit-%d", code), runeSuffix(out, 16000)); err != nil {
			return 0, "", "", err
		}
	}
	return code, out, log, nil
}

// trainAssigned reports whether the entry's registration is still in
// train.json (an unreadable file assigns nothing).
func trainAssigned(entry *state.TrainEntry) bool {
	rows, err := trainRead()
	if err != nil {
		return false
	}
	ticket := entry.Ticket()
	return hasTrainRow(rows, func(r *state.TrainEntry) bool { return r.PR == entry.PR && r.Ticket() == ticket })
}

func trainAdmitWaiting(ctx context.Context, entry *state.TrainEntry) error {
	n, head := entry.PR, entry.Head
	release, err := lockFile(filepath.Join(P.Data, "locks", fmt.Sprintf("finish-draft-%d.lock", n)), false)
	if err != nil {
		return err
	}
	defer release()
	if !trainAssigned(entry) {
		return nil
	}
	row, err := trainReview(ctx, n)
	if err != nil {
		return err
	}
	if row.State != "OPEN" {
		return trainStatus(ctx, n, strings.ToLower(row.State), "no longer open")
	}
	if row.HeadRefOid != head {
		return trainNeedAgent(ctx, n, fmt.Sprintf("#%d: draft head changed while waiting for capacity; rerun finish-draft.", n))
	}
	if row.IsDraft {
		reason, err := draftsTryAdmit(ctx, n, head, row.HeadRefName, func() bool { return ctx.Err() == nil && trainAssigned(entry) })
		if err != nil || reason != "" {
			return err
		}
	} else {
		// Recover if interrupted after marking ready but before updating train.json.
		ready, err := draftsReadyPr(ctx, n)
		if err != nil {
			return err
		}
		if ready.HeadRefOid != head {
			return errors.New("head changed before train registration")
		}
	}
	return trainRegister(ctx, n, entry.Worktree, head, TrainRegisterOpts{Expected: entry.Token})
}

// trainOutageLimit is how long a worker retries while GitHub does not
// answer before it asks for help.
const trainOutageLimit = time.Hour

// trainLandSafely lands a PR, retrying transient failures before asking for
// help; while GitHub or the network is unavailable it keeps trying for
// trainOutageLimit. land() resumes from the PR's current
// state, so a retry repeats no completed step. Cancelling ctx stops it
// without recording a failure or asking for help.
func trainLandSafely(ctx context.Context, entry state.TrainEntry, attempts int, pause time.Duration) {
	n := entry.PR
	l := &trainLanding{TrainEntry: entry}
	waiting := l.Stage == trainWaitingCapacity
	report := func(err error) {
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(app.Stderr, "train: landing #%d: %v\n", n, err)
		}
	}
	release, err := lockFile(filepath.Join(P.Data, "locks", fmt.Sprintf("land-pr-%d.lock", n)), false)
	if errors.Is(err, errLockHeld) {
		return
	}
	if err != nil {
		report(err)
		return
	}
	defer release()
	withdrawn := func() bool { return l.Added != "" && !trainAssigned(&l.TrainEntry) }
	var outage time.Time // when GitHub stopped answering
	for attempt := 1; attempt <= attempts; {
		if withdrawn() {
			return
		}
		err := trainLandAttempt(ctx, l, waiting)
		if err == nil || ctx.Err() != nil {
			return
		}
		if trainParks(err) {
			if l.Added == "" || trainAssigned(&l.TrainEntry) {
				report(trainNeedAgent(ctx, n, err.Error()))
			}
			return
		}
		if errors.Is(err, errLockHeld) || withdrawn() {
			return
		}
		if unavailable(err) {
			now := app.Clock.Now()
			if outage.IsZero() {
				outage = now
				// Best effort: the log and the status need no network.
				note := "GitHub is unavailable; retrying: " + runePrefix(err.Error(), 160)
				if waiting {
					report(trainLog(ctx, fmt.Sprintf("train #%d: %s", n, note)))
				} else {
					report(trainStatus(ctx, n, "waiting", note))
				}
			}
			if now.Sub(outage) >= trainOutageLimit {
				report(trainNeedAgent(ctx, n, fmt.Sprintf("GitHub has been unavailable for %s; use train retry %d once it answers. Last error: %s",
					now.Sub(outage).Round(time.Minute), n, err)))
				return
			}
			if trainSleep(ctx, max(pause, githubPause())) != nil {
				return
			}
			continue
		}
		outage = time.Time{}
		step := "land"
		if waiting {
			step = "admit"
		}
		action := trainRetry(n, l.Head, step, "base", optional(l.Base))
		log, rerr := action.Record(failureClass(err), err.Error())
		if rerr != nil {
			report(rerr)
			return
		}
		if limit := action.Check(); limit != nil {
			if trainParks(limit) {
				report(trainNeedAgent(ctx, n, limit.Error()))
			} else {
				report(limit)
			}
			return
		}
		if attempt == attempts {
			report(trainNeedAgent(ctx, n, fmt.Sprintf("Train stopped safely: %s; log %s", err, log)))
			return
		}
		if err := trainLog(ctx, fmt.Sprintf("train #%d: retrying after: %s; log %s", n, err, log)); err != nil {
			report(err)
			return
		}
		if trainSleep(ctx, pause*time.Duration(attempt)) != nil {
			return
		}
		attempt++
	}
}

// trainLandAttempt admits a waiting draft, or lands the PR at its current
// head.
func trainLandAttempt(ctx context.Context, l *trainLanding, waiting bool) error {
	if waiting {
		if err := trainRetry(l.PR, l.Head, "admit", "base", nil).Check(); err != nil {
			return err
		}
		return trainAdmitWaiting(ctx, &l.TrainEntry)
	}
	info, err := trainPrInfo(ctx, l.PR)
	if err != nil {
		return err
	}
	if info == nil {
		return errTrainPrState
	}
	if info.State == "MERGED" {
		return trainMerged(ctx, l.PR, l.Head, info.HeadRefOid)
	}
	if err := trainAtHandedOffHead(ctx, l, info); err != nil {
		return err
	}
	l.Head, l.Base = info.HeadRefOid, info.BaseRefOid
	if err := trainRetry(l.PR, l.Head, "land", "base", optional(l.Base)).Check(); err != nil {
		return err
	}
	return trainLand(ctx, l)
}

// trainAtHandedOffHead parks an open PR whose head is no longer the one
// handed to the train: the new head has not been reviewed. Rows that
// predate heads take the head they are first read at.
func trainAtHandedOffHead(ctx context.Context, l *trainLanding, info *prView) error {
	if info.State != "OPEN" || l.Head == "" || info.HeadRefOid == l.Head {
		return nil
	}
	head, err := trainSettledHead(ctx, l.PR, l.Head, 5, 30*time.Second)
	if err != nil {
		return err
	}
	if head != l.Head {
		problem, err := trainDisarm(ctx, l.PR) // submitted before a restart
		if err != nil {
			return err
		}
		return &trainParkError{msg: fmt.Sprintf("#%d: head changed from %s to %s after the handoff; review the new head, then use finish-draft.%s",
			l.PR, runePrefix(l.Head, 9), runePrefix(head, 9), problem)}
	}
	info.HeadRefOid = head
	return nil
}

func trainLandImpl(ctx context.Context, l *trainLanding) error {
	n, wt := l.PR, l.Worktree
	active := func() bool { return ctx.Err() == nil && trainAssigned(&l.TrainEntry) }
	ask := func(why string) error { return trainNeedAgent(ctx, n, why) }
	if !active() {
		return nil
	}
	if !Exists(wt) && !IsSymlink(wt) {
		var err error
		if wt, _, err = draftsHandoffWorktree(ctx, n, l.Head); err != nil {
			return err
		}
		ticket := l.Ticket()
		if err := trainUpdate(func(rows []state.TrainEntry) ([]state.TrainEntry, error) {
			for i := range rows {
				if rows[i].Ticket() == ticket && rows[i].PR == n {
					rows[i].Worktree = wt
				}
			}
			return rows, nil
		}); err != nil {
			return err
		}
	}
	own, err := trainGitStep(ctx, wt, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	checkout, err := trainGitStep(ctx, P.Checkout, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if own != checkout {
		return ask(fmt.Sprintf("#%d: assigned worktree does not belong to the configured checkout.", n))
	}
	for active() {
		done, err := trainLandOnce(ctx, l, wt, active)
		if err != nil || done {
			return err
		}
	}
	return nil
}

// trainLandOnce takes the PR through one round of checks and enqueueing;
// it reports false when the queue was paused before enqueueing, to start
// another round.
func trainLandOnce(ctx context.Context, l *trainLanding, wt string, active func() bool) (bool, error) {
	n := l.PR
	ask := func(why string) (bool, error) { return true, trainNeedAgent(ctx, n, why) }
	info, err := trainPrInfo(ctx, n)
	if err != nil {
		return true, err
	}
	if info == nil {
		return true, errTrainPrState
	}
	if info.State == "MERGED" {
		return true, trainMerged(ctx, n, l.Head, info.HeadRefOid)
	}
	if info.State != "OPEN" {
		return true, trainStatus(ctx, n, strings.ToLower(info.State), "no longer open")
	}
	if err := trainAtHandedOffHead(ctx, l, info); err != nil {
		return true, err
	}
	l.Head, l.Base = info.HeadRefOid, info.BaseRefOid
	if err := trainRetry(n, l.Head, "land", "base", optional(l.Base)).Check(); err != nil {
		return true, err
	}
	stack, err := stackLookup(ctx, n)
	if se := (*StackError)(nil); errors.As(err, &se) && !unavailable(err) {
		return ask("Could not determine stack membership: " + err.Error())
	}
	if err != nil {
		return true, err
	}
	current, err := trainReview(ctx, n)
	if err != nil {
		return true, err
	}
	o := DefaultEligible()
	o.Stack = stack
	if !landingEligible(current, o) {
		return ask(fmt.Sprintf("#%d is not an eligible ready owner or allowlisted bot PR targeting the configured base.", n))
	}
	if admitted, err := draftsEnsureAdmitted(ctx, n, current); err != nil {
		return true, err
	} else if !admitted {
		return ask(fmt.Sprintf("#%d: PR head needs readiness admission via finish-draft.", n))
	}
	queued, err := landingQueued(ctx, n)
	if err != nil {
		return true, err
	}
	if queued {
		if err := trainStatus(ctx, n, "queued", "already in the merge queue; watching"); err != nil {
			return true, err
		}
		_, err := trainWaitMergedOrRemoved(ctx, n, info.HeadRefOid, trainUTCStamp(), active)
		return true, err
	}
	if stack != nil {
		if problem := stackPrefixProblem(stack); problem != "" {
			return ask(problem)
		}
	}
	head, branch := info.HeadRefOid, info.HeadRefName
	req, err := trainLatestRequirements(ctx, n, head)
	if err != nil {
		return true, err
	}
	if stop, err := trainUnresolvedSourceConflicts(ctx, n, wt, head, req.base, req.conflicts); err != nil || stop {
		return true, err
	}
	needsLane, err := laneTouches(ctx, n)
	if err != nil {
		return true, err
	}
	if err := trainStatus(ctx, n, "waiting", "waiting for a conflict-free lane slot"); err != nil {
		return true, err
	}
	for {
		blocked := landingPaused()
		if !blocked && needsLane {
			acquired, err := laneAcquire(ctx, n)
			if err != nil {
				return true, err
			}
			blocked = !acquired
		}
		if !blocked {
			break
		}
		if !active() {
			return true, nil
		}
		if err := trainSleep(ctx, 120*time.Second); err != nil {
			return true, err
		}
	}
	if !active() {
		return true, nil // removed from the train (an agent took it back)
	}
	if req, err = trainLatestRequirements(ctx, n, head); err != nil {
		return true, err
	}
	if len(req.conflicts) > 0 || len(req.overlap) > 0 {
		stop, err := trainUnresolvedSourceConflicts(ctx, n, wt, head, req.base, req.conflicts)
		if err != nil || stop {
			return true, err
		}
		stacked, err := trainStacked(ctx, n, stack)
		if err != nil {
			return true, err
		}
		if stacked {
			return ask(fmt.Sprintf("#%d: the train cannot resolve generated overlap or conflicts in a stack.", n))
		}
		if err := trainStatus(ctx, n, "fixing", "refreshing required generated overlap or conflict"); err != nil {
			return true, err
		}
		return true, trainRefreshToDraft(ctx, n, wt, branch, head, active)
	}
	if err := trainStatus(ctx, n, "waiting", "waiting for PR checks"); err != nil {
		return true, err
	}
	checkedHead := head
	l.Head = checkedHead
	if stop, err := trainAwaitChecks(ctx, n, wt, branch, checkedHead, stack, active); err != nil || stop {
		return true, err
	}
	if !active() {
		return true, nil
	}
	if head, err = trainSettledHead(ctx, n, checkedHead, 5, 30*time.Second); err != nil {
		return true, err
	}
	if head != checkedHead {
		return ask(fmt.Sprintf("#%d: head changed outside the train; no enqueue made.", n))
	}
	since := trainUTCStamp()
	for landingPaused() {
		if !active() {
			return true, nil
		}
		// Re-check requirements while waiting (the result is not acted on
		// until the pause ends), pacing every pass so a conflicting PR does
		// not query GitHub in a tight loop.
		if _, err := trainLatestRequirements(ctx, n, head); err != nil {
			return true, err
		}
		if err := trainSleep(ctx, 120*time.Second); err != nil {
			return true, err
		}
	}
	if !active() {
		return true, nil
	}
	enqueued, err := trainEnqueueChecked(ctx, n, head, active)
	if err != nil {
		return true, err
	}
	if !enqueued {
		if landingPaused() {
			return false, nil
		}
		if active() {
			return ask(fmt.Sprintf("#%d: enqueue gate rejected the current head; parked.", n))
		}
		return true, nil
	}
	if err := trainStatus(ctx, n, "queued", "enqueued at "+runePrefix(head, 9)); err != nil {
		return true, err
	}
	_, err = trainWaitMergedOrRemoved(ctx, n, head, since, active)
	return true, err
}

// trainStacked reports a PR in a native stack.
func trainStacked(ctx context.Context, n int, stack *Stack) (bool, error) {
	if stack != nil {
		return true, nil
	}
	member, err := stackMembership(ctx, n)
	return member != 0, err
}

// trainAwaitChecks waits for the PR's checks to pass at head; it reports
// true when it stopped (an agent was asked, a refresh started, or the
// entry was withdrawn).
func trainAwaitChecks(ctx context.Context, n int, wt, branch, head string, stack *Stack, active func() bool) (bool, error) {
	ask := func(why string) (bool, error) { return true, trainNeedAgent(ctx, n, why) }
	rerunAction := trainRetry(n, head, "cancelled-checks")
	deadline := app.Clock.Now().Add(3 * time.Hour)
	for active() {
		ok, pending, rows, err := landingChecks(ctx, n)
		if err != nil {
			return true, err
		}
		if ok {
			return false, nil
		}
		if !pending {
			// Lost runners/cancellations: rerun the run's failed+cancelled jobs once before asking for help.
			rerun, err := trainRerunCancelled(ctx, n, rows, rerunAction)
			if err != nil {
				return true, err
			}
			if rerun {
				if err := trainSleep(ctx, 180*time.Second); err != nil {
					return true, err
				}
				continue
			}
			stacked, err := trainStacked(ctx, n, stack)
			if err != nil {
				return true, err
			}
			refreshed, err := trainRefreshIfMainFixed(ctx, n, wt, branch, head, rows, stacked, active)
			if err != nil || refreshed {
				return true, err
			}
			why := fmt.Sprintf("#%d: PR checks failed on the current head; see `gh pr checks %d`.", n, n)
			checksAction := trainRetry(n, head, "checks", "failed", checkInputs(rows))
			if err := checksAction.Check(); err != nil {
				return true, err
			}
			log, err := checksAction.Record("failed-checks", why)
			if err != nil {
				return true, err
			}
			return ask(why + " Log: " + log)
		}
		waitAction := trainRetry(n, head, "checks", "pending", checkInputs(rows))
		if err := waitAction.Check(); err != nil {
			return true, err
		}
		if app.Clock.Now().After(deadline) {
			why := fmt.Sprintf("#%d: PR checks still pending after 3 h.", n)
			log, err := waitAction.Record("checks-timeout", why)
			if err != nil {
				return true, err
			}
			return ask(why + " Log: " + log)
		}
		if err := trainSleep(ctx, 180*time.Second); err != nil {
			return true, err
		}
	}
	return true, nil
}

const trainRerunWorkers = 8

// trainRerunCancelled reruns, once per head, the workflow runs whose only
// failures are cancelled jobs, and reports whether it did.
func trainRerunCancelled(ctx context.Context, n int, rows []CheckRow, action *Retry) (bool, error) {
	runSet := map[string]bool{}
	for _, c := range rows {
		if (c.Bucket == "fail" || c.Bucket == "cancel") && strings.Contains(c.Link, "/runs/") {
			runID, _, _ := strings.Cut(strings.SplitN(c.Link, "/runs/", 3)[1], "/")
			runSet[runID] = true
		}
	}
	if len(runSet) == 0 {
		return false, nil
	}
	failedRuns := make([]string, 0, len(runSet))
	for r := range runSet {
		failedRuns = append(failedRuns, r)
	}
	sort.Strings(failedRuns)
	if previous, err := action.Previous("cancelled"); err != nil || len(previous) > 0 {
		return false, err
	}
	if len(failedRuns) == 1 {
		only, err := trainOnlyCancelledRun(ctx, failedRuns[0])
		if err != nil || !only {
			return false, err
		}
	} else {
		type inspectResult struct {
			ran  bool
			only bool
			err  error
		}
		results := make([]inspectResult, len(failedRuns))
		errs := make([]error, len(failedRuns))
		inspectCtx, cancelInspect := context.WithCancel(ctx)
		defer cancelInspect()

		jobs := make(chan int, len(failedRuns))
		for i := range failedRuns {
			jobs <- i
		}
		close(jobs)

		workers := min(len(failedRuns), trainRerunWorkers)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for i := range jobs {
					if inspectCtx.Err() != nil {
						return
					}
					only, err := trainOnlyCancelledRun(inspectCtx, failedRuns[i])
					results[i] = inspectResult{ran: true, only: only, err: err}
					errs[i] = err
					if err != nil || !only {
						cancelInspect()
					}
				}
			})
		}
		wg.Wait()

		if ctx.Err() != nil {
			if err := firstPoolErr(ctx, errs...); err != nil {
				return false, err
			}
			return false, ctx.Err()
		}
		if err := firstPoolErr(ctx, errs...); err != nil && !errors.Is(err, context.Canceled) {
			return false, err
		}
		for _, res := range results {
			if res.ran && res.err == nil && !res.only {
				return false, nil
			}
		}
		for _, res := range results {
			if !res.ran || !res.only || res.err != nil {
				if err := firstPoolErr(ctx, errs...); err != nil {
					return false, err
				}
				return false, errors.New("cancelled run inspection aborted")
			}
		}
	}
	if _, err := action.Record("cancelled", "Cancelled workflows: "+jsonList(failedRuns)); err != nil {
		return false, err
	}
	if len(failedRuns) == 1 {
		if _, _, err := trainSh(ctx, GhArgv("run", "rerun", failedRuns[0], "--failed"), "", 0); err != nil {
			return false, err
		}
	} else {
		// action.Record has already marked the batch as retried, so let every
		// independent rerun finish instead of cancelling siblings on one failure.
		errs := make([]error, len(failedRuns))
		jobs := make(chan int, len(failedRuns))
		for i := range failedRuns {
			jobs <- i
		}
		close(jobs)

		workers := min(len(failedRuns), trainRerunWorkers)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for i := range jobs {
					if ctx.Err() != nil {
						return
					}
					if _, _, err := trainSh(ctx, GhArgv("run", "rerun", failedRuns[i], "--failed"), "", 0); err != nil {
						errs[i] = err
					}
				}
			})
		}
		wg.Wait()

		if err := firstPoolErr(ctx, errs...); err != nil {
			return false, err
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
	return true, trainStatus(ctx, n, "waiting", "reran cancelled jobs; waiting for PR checks")
}

func trainMain(args []string) int {
	cl := newCommandLine("train", "add|retry|remove|list|run [PR]", "hand ready PRs to the landing train")
	worktree := cl.String("worktree", "", "the PR's worktree `path`")
	rest, err := cl.Parse(args)
	if err == nil {
		err = wantArgs(rest, 1, 2, "add|retry|remove|list|run [PR]")
	}
	if err == nil {
		err = checkChoice("command", rest[0], []string{"add", "retry", "remove", "list", "run"})
	}
	var pr int
	if err == nil && len(rest) == 2 {
		pr, err = positionalInt("PR", rest[1])
	}
	cmd := ""
	if err == nil {
		cmd = rest[0]
		if (cmd == "add" || cmd == "retry" || cmd == "remove") && pr < 1 {
			err = usagef("%s requires a positive PR number", cmd)
		}
	}
	if err != nil {
		return cl.Fail(err)
	}
	ctx, stop := signalContext()
	defer stop()
	switch cmd {
	case "add", "retry":
		err = trainAdd(ctx, pr, *worktree, cmd == "retry")
	case "remove":
		err = trainUpdate(func(rows []state.TrainEntry) ([]state.TrainEntry, error) {
			out := []state.TrainEntry{}
			for _, e := range rows {
				if e.PR != pr {
					out = append(out, e)
				}
			}
			return out, nil
		})
		if err == nil {
			fmt.Fprintf(app.Stdout, "#%d removed from the landing train\n", pr)
		}
	case "list":
		var rows []state.TrainEntry
		if rows, err = trainRead(); err == nil {
			for _, e := range rows {
				line, merr := json.Marshal(e)
				if merr != nil {
					err = merr
					break
				}
				fmt.Fprintln(app.Stdout, string(line))
			}
		}
	default:
		if err = assertOwner(ctx); err == nil {
			var release func()
			if release, err = lockFile(filepath.Join(P.Data, "locks", "train-daemon.lock"), false); err == nil {
				err = trainRun(ctx)
				release()
			}
		}
	}
	if err != nil {
		return commandFailed(ctx, err)
	}
	return 0
}

// trainAdd hands the PR's ready head to the train (retry: re-adds a
// parked entry).
func trainAdd(ctx context.Context, pr int, path string, retry bool) error {
	if err := assertOwner(ctx); err != nil {
		return err
	}
	if retry {
		rows, err := trainRead()
		if err != nil {
			return err
		}
		var parked *state.TrainEntry
		for i := range rows {
			if rows[i].PR == pr && rows[i].Stage == "blocked" {
				parked = &rows[i]
				break
			}
		}
		if parked == nil {
			return fmt.Errorf("#%d has no blocked landing train entry", pr)
		}
		if path == "" {
			path = parked.Worktree
		}
	}
	ready, err := draftsReadyPr(ctx, pr)
	if err != nil {
		return err
	}
	head := ready.HeadRefOid
	wt := P.Worktree(pr, "train")
	if path != "" {
		wt = expandUser(path)
	}
	if !Exists(wt) && !IsSymlink(wt) {
		if wt, _, err = draftsHandoffWorktree(ctx, pr, head); err != nil {
			return err
		}
	}
	return trainRegister(ctx, pr, wt, head, TrainRegisterOpts{Readd: true, BlockedOnly: retry})
}

// trainRun starts a landing worker per active entry, every minute, until
// ctx ends; it then waits for the workers to stop.
func trainRun(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	running := map[int]chan struct{}{}
	var settled time.Time
	for {
		if now := app.Clock.Now(); now.Sub(settled) >= trainSettleEvery {
			settled = now
			if err := trainSettleParked(ctx, running); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				fmt.Fprintf(app.Stderr, "train: checking parked PRs: %v\n", err)
			}
		}
		for n, done := range running {
			select {
			case <-done:
				delete(running, n)
			default:
			}
		}
		rows, err := trainRead()
		if err != nil {
			return err
		}
		for _, e := range rows {
			n := e.PR
			if _, ok := running[n]; ok || e.Stage == "merged" || e.Stage == "closed" || e.Stage == "blocked" {
				continue
			}
			done := make(chan struct{})
			running[n] = done
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer close(done)
				defer func() {
					if rec := recover(); rec != nil {
						fmt.Fprintf(app.Stderr, "train: landing #%d failed: %v\n%s", n, rec, debug.Stack())
					}
				}()
				trainLandSafely(ctx, e, 3, 120*time.Second)
			}()
		}
		if err := trainSleep(ctx, 60*time.Second); err != nil {
			return err
		}
	}
}

// trainSettleEvery is how often the train checks parked rows on GitHub.
const trainSettleEvery = 10 * time.Minute

// trainSettleParked marks blocked and waiting rows whose PR was merged or
// closed outside the train, so they stop counting as blocked.
func trainSettleParked(ctx context.Context, running map[int]chan struct{}) error {
	rows, err := trainRead()
	if err != nil {
		return err
	}
	var parked []int
	seen := map[int]bool{}
	for _, r := range rows {
		if _, busy := running[r.PR]; busy || seen[r.PR] {
			continue
		}
		if r.Stage == "blocked" || r.Stage == trainWaitingCapacity {
			seen[r.PR] = true
			parked = append(parked, r.PR)
		}
	}
	if len(parked) == 0 {
		return nil
	}
	states, err := trainPRStates(ctx, parked)
	if err != nil {
		return err
	}
	type settledUpdate struct {
		pr    int
		stage string
		note  string
	}
	var updates []settledUpdate
	for _, n := range parked {
		switch states[n] {
		case "MERGED":
			updates = append(updates, settledUpdate{n, "merged", "merged outside the train"})
		case "CLOSED":
			updates = append(updates, settledUpdate{n, "closed", "closed outside the train"})
		}
	}
	if len(updates) == 0 {
		return nil
	}
	// Preserve test hook overrides when trainStatus or trainSh is patched.
	defaultHooks := reflect.ValueOf(trainStatus).Pointer() == reflect.ValueOf(trainStatusImpl).Pointer() &&
		reflect.ValueOf(trainSh).Pointer() == reflect.ValueOf(trainShImpl).Pointer()
	if !defaultHooks {
		for _, u := range updates {
			if err := trainStatus(ctx, u.pr, u.stage, u.note); err != nil {
				return fmt.Errorf("#%d: %w", u.pr, err)
			}
		}
		return nil
	}
	if err := updateState(func(s *state.State) error {
		for _, u := range updates {
			pr := find(&s.PRs, func(p *state.PR) bool { return p.Number == u.pr }, func() state.PR { return state.PR{Number: u.pr} })
			pr.Stage = u.stage
			pr.Machine = "landing train"
			pr.Note = u.note
			applyLog(s, fmt.Sprintf("train #%d: %s: %s", u.pr, u.stage, u.note))
		}
		sortPRs(s.PRs)
		coordRefresh(s)
		return nil
	}); err != nil {
		return err
	}
	byPR := make(map[int]settledUpdate, len(updates))
	for _, u := range updates {
		byPR[u.pr] = u
	}
	now := trainNow()
	return trainUpdate(func(rows []state.TrainEntry) ([]state.TrainEntry, error) {
		for i := range rows {
			if u, ok := byPR[rows[i].PR]; ok {
				rows[i].Stage, rows[i].Note, rows[i].At = u.stage, u.note, now
			}
		}
		return rows, nil
	})
}

// trainPRStatesImpl asks GitHub for many PRs' states, 50 per GraphQL query.
func trainPRStatesImpl(ctx context.Context, numbers []int) (map[int]string, error) {
	states := make(map[int]string, len(numbers))
	for chunk := range slices.Chunk(numbers, 50) {
		var sel strings.Builder
		for _, n := range chunk {
			fmt.Fprintf(&sel, "p%d:pullRequest(number:%d){state} ", n, n)
		}
		repo, err := landingQuery[map[string]*struct {
			State string `json:"state"`
		}](ctx, sel.String())
		if err != nil {
			return nil, err
		}
		for alias, pr := range *repo {
			if n, err := strconv.Atoi(strings.TrimPrefix(alias, "p")); err == nil && pr != nil {
				states[n] = pr.State
			}
		}
	}
	return states, nil
}

// jsonList is items as a JSON list, for messages.
func jsonList[T any](items []T) string {
	raw, _ := state.Marshal(nonNilSlice(items))
	return string(raw)
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("train.json")
