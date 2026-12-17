package prcoord

// Foreground supervisor and collection loops; one of each per project.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func init() {
	for _, name := range []string{"supervise", "collect"} {
		kind := name
		registerCommand(kind, func(args []string) int { return loopsLoop(kind, args) })
	}
}

// loopsRecord runs a coordinator state command.
func loopsRecord(ctx context.Context, args ...string) error {
	return runChecked(ctx, CLI(args...), CmdOpts{Timeout: ghTimeout})
}

// formatCount formats a runner count.
func formatCount(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }

func loopsHeadline(ctx context.Context) error {
	start := P.Cfg.Dashboard.HeadlineSince
	if start == "" {
		hours := P.Cfg.Dashboard.HeadlineHours
		start = Strftime("%Y-%m-%dT%H:%M:%SZ", app.Clock.Now().UTC().Add(-time.Duration(hours*float64(time.Hour))))
	}
	var merged []struct {
		Number int `json:"number"`
	}
	if err := ghJSON(ctx, &merged, "pr", "list", "--state", "merged", "--search", "merged:>="+start,
		"--limit", "500", "--json", "number"); err != nil {
		return err
	}
	numbers, err := landingQueueNumbers(ctx)
	if err != nil {
		return err
	}
	var queue []string
	for _, n := range numbers {
		queue = append(queue, fmt.Sprintf("#%d", n))
	}
	queueText := strings.Join(queue, " ")
	if queueText == "" {
		queueText = "empty"
	}
	rows, err := trainRead()
	if err != nil {
		return err
	}
	train, blocked := 0, []string{}
	for _, row := range rows {
		if row.Stage == "merged" || row.Stage == "closed" {
			continue
		}
		train++
		if row.Stage == "blocked" {
			blocked = append(blocked, fmt.Sprintf("#%d", row.PR))
		}
	}
	s, err := loadState()
	if err != nil {
		return err
	}
	var running, waiting float64
	if s.Runners != nil {
		for _, v := range s.Runners.Running {
			running += v
		}
		for _, v := range s.Runners.Waiting {
			waiting += v
		}
	}
	text := fmt.Sprintf("%d PRs merged since %s · merge queue: %s · landing train: %d PRs",
		len(merged), start, queueText, train)
	if len(blocked) > 0 {
		text += fmt.Sprintf(" (%d blocked: %s)", len(blocked), strings.Join(blocked, " "))
	}
	text += fmt.Sprintf(" · runners %s running / %s waiting", formatCount(running), formatCount(waiting))
	return loopsRecord(ctx, "headline", text)
}

// loopsQueueEvent is the PR's latest merge-queue event.
func loopsQueueEvent(ctx context.Context, number int) (QueueEvent, error) {
	pr, err := landingPull(ctx, number, "timelineItems(last:1,itemTypes:[ADDED_TO_MERGE_QUEUE_EVENT,"+
		"REMOVED_FROM_MERGE_QUEUE_EVENT]){nodes{__typename "+
		"... on RemovedFromMergeQueueEvent{reason createdAt}}}")
	if err != nil || len(pr.TimelineItems.Nodes) == 0 {
		return QueueEvent{}, err
	}
	return pr.TimelineItems.Nodes[0], nil
}

func loopsTouch(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return err
	}
	f.Close()
	now := app.Clock.Now()
	return os.Chtimes(path, now, now)
}

func loopsPriorityPr(ctx context.Context, n int, current *PullRequest) error {
	if stack, err := stackMembership(ctx, n); err != nil || stack != 0 {
		return err // Do not dequeue or jump only one member of a native stack.
	}
	tags := landingLabels(current)
	entry := current.MergeQueueEntry
	asap := tags[P.Cfg.Labels.LandAsap]
	if !asap && current.AutoMergeRequest == nil && entry == nil {
		return loopsRecord(ctx, "pr", "--machine", "priority (author)", "--note", "Waiting for author to request merge", strconv.Itoa(n), "waiting")
	}
	head := current.HeadRefOid
	if asap && entry == nil {
		var runs []struct {
			DatabaseID int64  `json:"databaseId"`
			Conclusion string `json:"conclusion"`
			Event      string `json:"event"`
		}
		if err := ghJSON(ctx, &runs, "run", "list", "--commit", head, "--limit", "10", "--json", "databaseId,conclusion,event"); err != nil {
			return err
		}
		for _, run := range runs {
			rid := strconv.FormatInt(run.DatabaseID, 10)
			marker := filepath.Join(P.Data, "locks", "rerun-"+rid)
			if run.Event != "pull_request" || run.Conclusion != "cancelled" || Exists(marker) {
				continue
			}
			if only, err := trainOnlyCancelledRun(ctx, rid); err != nil || !only {
				if err != nil {
					return err
				}
				continue
			}
			outcome, err := landingGh(ctx, ghTimeout, "run", "rerun", rid, "--failed")
			if err != nil {
				return err
			}
			if outcome.Code == 0 {
				if err := loopsTouch(marker); err != nil {
					return err
				}
				if err := loopsRecord(ctx, "log", fmt.Sprintf("priority #%d: reran cancelled jobs in %s", n, rid)); err != nil {
					return err
				}
			}
		}
	}
	if !landingReviewed(current) {
		return nil
	}
	if ok, err := landingMergeable(ctx, current, false); err != nil || !ok {
		return err
	}
	if entry == nil {
		if !asap {
			return nil
		}
		ok, err := landingEnqueue(ctx, n, head, true)
		if err != nil || !ok {
			return err
		}
		return loopsRecord(ctx, "log", fmt.Sprintf("priority #%d: enqueued at front", n))
	}
	marker := filepath.Join(P.Data, "locks", fmt.Sprintf("jumped-%d-%s", n, runePrefix(head, 9)))
	if entry.Position <= 1 || Exists(marker) {
		return nil
	}
	if ready, _, _, err := landingChecks(ctx, n); !ready {
		if unavailable(err) {
			return nil // the next pass looks again
		}
		return err
	}
	// Re-read before moving an entry; do not touch anyone's branch.
	now, err := landingReview(ctx, n)
	if err != nil {
		return err
	}
	o := DefaultEligible()
	o.Owned = false
	nowTags := landingLabels(now)
	if !landingEligible(now, o) || !(nowTags[P.Cfg.Labels.Priority] || nowTags[P.Cfg.Labels.LandAsap]) ||
		now.HeadRefOid != head || now.MergeQueueEntry == nil {
		return nil
	}
	if now.MergeQueueEntry.Position <= 1 || !landingReviewed(now) {
		return nil
	}
	if ok, err := landingMergeable(ctx, now, false); err != nil || !ok {
		return err
	}
	var dequeued struct {
		Data map[string]any `json:"data"`
	}
	if err := ghJSON(ctx, &dequeued, "api", "graphql", "-f",
		"query=mutation($id:ID!){dequeuePullRequest(input:{id:$id}){clientMutationId}}",
		"-f", "id="+now.ID); err != nil {
		return err
	}
	if len(dequeued.Data) == 0 {
		return nil
	}
	// Use the same previously validated SHA; dequeue also disables auto-merge.
	var enqueued json.RawMessage
	if err := ghJSON(ctx, &enqueued, "api", "graphql", "-f",
		"query=mutation($id:ID!,$sha:GitObjectID!){enqueuePullRequest("+
			"input:{pullRequestId:$id,jump:true,expectedHeadOid:$sha}){mergeQueueEntry{position}}}",
		"-f", "id="+now.ID, "-f", "sha="+head); err != nil {
		return err
	}
	if queued, err := enqueuedEntry(string(enqueued)); err != nil || !queued {
		return fmt.Errorf("priority #%d dequeued but could not be re-enqueued", n)
	}
	if err := loopsTouch(marker); err != nil {
		return err
	}
	return loopsRecord(ctx, "log", fmt.Sprintf("priority #%d: moved to front of merge queue", n))
}

func loopsRefreshTriage(ctx context.Context) (string, error) {
	if err := runChecked(ctx, []string{"git", "fetch", "-q", P.Remote, P.Base}, CmdOpts{Dir: P.Checkout, Timeout: 180 * time.Second}); err != nil {
		return "", err
	}
	r, err := runCaptureIn(ctx, CLI("triage"), CmdOpts{Timeout: 300 * time.Second})
	if err != nil {
		return "", err
	}
	if err := checkExit(r); err != nil {
		return "", err
	}
	if err := state.WriteFileAtomic(filepath.Join(P.Data, "triage.jsonl"), []byte(r.Stdout)); err != nil {
		return "", err
	}
	return r.Stdout, loopsRecord(ctx, "sync")
}

func loopsSuperviseCycle(ctx context.Context) error {
	triage, err := loopsRefreshTriage(ctx)
	if err != nil {
		return err
	}
	if err := loopsRecord(ctx, "reconcile"); err != nil {
		return err
	}
	if err := loopsHeadline(ctx); err != nil {
		return err
	}
	rows, err := trainRead()
	if err != nil {
		return err
	}
	train := map[int]bool{}
	for _, r := range rows {
		if r.Stage != "closed" && r.Stage != "merged" {
			train[r.PR] = true
		}
	}
	for _, line := range splitLines(triage) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var row struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return fmt.Errorf("triage: %w", err)
		}
		if err := loopsSuperviseOne(ctx, row.N, train); err != nil {
			if ctx.Err() != nil {
				return err
			}
			if !errors.Is(err, errLockHeld) {
				fmt.Fprintf(app.Stderr, "supervise #%d: %v\n", row.N, err)
			}
		}
	}
	return nil
}

func loopsSuperviseOne(ctx context.Context, n int, train map[int]bool) error {
	current, err := landingReview(ctx, n)
	if err != nil {
		return err
	}
	o := DefaultEligible()
	o.Owned = false
	if !landingEligible(current, o) {
		return nil
	}
	pr := strconv.Itoa(n)
	if current.MergeQueueEntry != nil {
		note := fmt.Sprintf("merge queue: position %d", current.MergeQueueEntry.Position)
		if err := loopsRecord(ctx, "pr", "--note", note, pr, "queued"); err != nil {
			return err
		}
	}
	if tags := landingLabels(current); tags[P.Cfg.Labels.Priority] || tags[P.Cfg.Labels.LandAsap] {
		return loopsPriorityPr(ctx, n, current)
	}
	noBots := DefaultEligible()
	noBots.AllowBots = false
	if train[n] || !landingEligible(current, noBots) || current.MergeQueueEntry != nil || current.AutoMergeRequest != nil {
		return nil
	}
	last, err := loopsQueueEvent(ctx, n)
	if err != nil {
		return err
	}
	switch reason := last.Reason; reason {
	case "failed_checks":
		return loopsRecord(ctx, "pr", "--note", "Merge group failed; needs investigation before re-enqueue", pr, "fixing")
	case "", "manual", "merged":
	default:
		if err := loopsRecord(ctx, "pr", "--note", fmt.Sprintf("Removed from the merge queue: %s at %s", reason, last.CreatedAt), pr, "dropped"); err != nil {
			return err
		}
	}
	if landingPaused() || !landingReviewed(current) {
		return nil
	}
	if ok, err := landingMergeable(ctx, current, false); err != nil || !ok {
		return err
	}
	if ready, _, _, err := landingChecks(ctx, n); !ready {
		if unavailable(err) {
			return nil // the next pass looks again
		}
		return err
	}
	if admitted, err := draftsEnsureAdmitted(ctx, n, current); err != nil {
		return err
	} else if !admitted {
		return loopsRecord(ctx, "pr", "--note", fmt.Sprintf("Ready, but head %s has no settled exact-head review; run finish-draft %d",
			runePrefix(current.HeadRefOid, 9), n), pr, "waiting")
	}
	touches, err := laneTouches(ctx, n)
	if err != nil {
		return err
	}
	if touches {
		acquired, err := laneAcquire(ctx, n)
		if err != nil {
			return err
		}
		if !acquired {
			return loopsRecord(ctx, "pr", "--note", "Passable; waiting for generated-files lane", pr, "waiting")
		}
	}
	release, err := lockFile(filepath.Join(P.Data, "locks", fmt.Sprintf("land-pr-%d.lock", n)), false)
	if err != nil {
		return err
	}
	defer release()
	rows, err := trainRead()
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.PR == n && row.Stage != "closed" && row.Stage != "merged" {
			return nil
		}
	}
	head := current.HeadRefOid
	queued, err := trainEnqueueChecked(ctx, n, head, nil)
	if err != nil || !queued {
		return err
	}
	return loopsRecord(ctx, "log", fmt.Sprintf("supervisor: enqueue #%d at %s", n, runePrefix(head, 9)))
}

func loopsCollectCycle(ctx context.Context, tick int, mutate bool) error {
	jobs := []string{"hosts"}
	limited := githubPause() > 0 // probe the hosts only
	if mutate && !limited {
		jobs = append(jobs, "yield-runners", "cancel-stale")
	}
	if tick%5 == 0 && !limited {
		if !mutate {
			if _, err := loopsRefreshTriage(ctx); err != nil {
				return err
			}
			if err := loopsHeadline(ctx); err != nil {
				return err
			}
		}
		jobs = append(jobs, "lifecycle", "graph")
	}
	if pruneDue() {
		jobs = append(jobs, "prune")
	}
	for _, command := range jobs {
		if err := runChecked(ctx, CLI(command), CmdOpts{Timeout: 1200 * time.Second}); err != nil {
			if ctx.Err() != nil {
				return err
			}
			fmt.Fprintf(app.Stderr, "collect %s: %v\n", command, err)
		}
	}
	return nil
}

func loopsLoop(kind string, args []string) int {
	cl := newCommandLine(kind, "", fmt.Sprintf("Run the project %s loop in the foreground.", kind))
	once := cl.Bool("once", false, "run one cycle and exit")
	mutate := kind == "supervise"
	if kind == "collect" {
		cl.BoolVar(&mutate, "mutate", false, "yield and cancel GitHub runs, not just collect state")
	}
	if _, err := cl.Parse(args); err != nil {
		return cl.Fail(err)
	}
	ctx, stop := signalContext()
	defer stop()
	if mutate {
		if err := assertOwner(ctx); err != nil {
			return commandFailed(ctx, err)
		}
	}
	release, err := lockFile(filepath.Join(P.Data, "locks", kind+".lock"), false)
	if err != nil {
		return commandFailed(ctx, err)
	}
	defer release()
	delay := P.Cfg.Loops.CollectSeconds
	if kind == "supervise" {
		delay = P.Cfg.Loops.SuperviseSeconds
	}
	for tick := 0; ; tick++ {
		var err error
		if kind == "supervise" && !*once {
			if err := sleepContext(ctx, githubPause()); err != nil {
				return 130
			}
		}
		if kind == "supervise" {
			err = loopsSuperviseCycle(ctx)
		} else {
			err = loopsCollectCycle(ctx, tick, mutate)
		}
		if ctx.Err() != nil {
			return 130
		}
		if err != nil {
			fmt.Fprintf(app.Stderr, "%s: %v\n", kind, err)
			if *once {
				return 1
			}
		}
		if *once {
			return 0
		}
		if sleepContext(ctx, seconds(delay)) != nil {
			return 130
		}
	}
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("triage.jsonl")
