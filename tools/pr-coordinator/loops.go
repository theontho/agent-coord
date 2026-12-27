package prcoord

// Foreground supervisor and collection loops; one of each per project.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	loopsReviewBatchSize   = 20
	loopsReviewConcurrency = 5
	loopsQueueEventFields  = "timelineItems(last:1,itemTypes:[ADDED_TO_MERGE_QUEUE_EVENT," +
		"REMOVED_FROM_MERGE_QUEUE_EVENT]){nodes{__typename " +
		"... on RemovedFromMergeQueueEvent{reason createdAt}}}"
)

type prStateUpdate struct {
	number     int
	stage      string
	hasMachine bool
	machine    string
	hasNote    bool
	note       string
}

type stateBatch struct {
	prs  []prStateUpdate
	logs []string
}

func (b *stateBatch) pr(number int, stage, machine, note string, hasMachine, hasNote bool) {
	b.prs = append(b.prs, prStateUpdate{
		number:     number,
		stage:      stage,
		hasMachine: hasMachine,
		machine:    machine,
		hasNote:    hasNote,
		note:       note,
	})
}

func (b *stateBatch) log(msg string) {
	b.logs = append(b.logs, msg)
}

func (b *stateBatch) flush() error {
	if b == nil || (len(b.prs) == 0 && len(b.logs) == 0) {
		return nil
	}
	prs := b.prs
	logs := b.logs
	b.prs = nil
	b.logs = nil
	return updateState(func(s *state.State) error {
		for _, u := range prs {
			pr := find(&s.PRs, func(p *state.PR) bool { return p.Number == u.number }, func() state.PR { return state.PR{Number: u.number} })
			pr.Stage = u.stage
			if u.hasMachine {
				pr.Machine = u.machine
			}
			if u.hasNote {
				pr.Note = u.note
			}
		}
		if len(prs) > 0 {
			sortPRs(s.PRs)
		}
		for _, msg := range logs {
			applyLog(s, msg)
		}
		coordRefresh(s)
		return nil
	})
}

// appendLogsInProcess appends one or more coordinator log entries in a single
// state.json update without spawning child pr-coord subprocesses.
func appendLogsInProcess(msgs ...string) error {
	if len(msgs) == 0 {
		return nil
	}
	return updateState(func(s *state.State) error {
		for _, msg := range msgs {
			applyLog(s, msg)
		}
		coordRefresh(s)
		return nil
	})
}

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
	var numbers []int
	var mergedErr, queueErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		mergedErr = ghJSON(ctx, &merged, "pr", "list", "--state", "merged", "--search", "merged:>="+start,
			"--limit", "500", "--json", "number")
	}()
	go func() {
		defer wg.Done()
		numbers, queueErr = landingQueueNumbers(ctx)
	}()
	wg.Wait()
	if mergedErr != nil {
		return mergedErr
	}
	if queueErr != nil {
		return queueErr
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
	return updateState(func(s *state.State) error {
		s.Headline = text
		coordRefresh(s)
		return nil
	})
}

// loopsQueueEvent is the PR's latest merge-queue event.
func loopsQueueEvent(ctx context.Context, number int) (QueueEvent, error) {
	pr, err := landingPull(ctx, number, loopsQueueEventFields)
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

func loopsPriorityPr(ctx context.Context, n int, current *PullRequest, stackCache *triageStackCache, batch *stateBatch) error {
	if stack, err := stackCache.lookupNumber(ctx, n); err != nil || stack != 0 {
		return err // Do not dequeue or jump only one member of a native stack.
	}
	tags := landingLabels(current)
	entry := current.MergeQueueEntry
	asap := tags[P.Cfg.Labels.LandAsap]
	if !asap && current.AutoMergeRequest == nil && entry == nil {
		batch.pr(n, "waiting", "priority (author)", "Waiting for author to request merge", true, true)
		return nil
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
				batch.log(fmt.Sprintf("priority #%d: reran cancelled jobs in %s", n, rid))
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
		batch.log(fmt.Sprintf("priority #%d: enqueued at front", n))
		return nil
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
	batch.log(fmt.Sprintf("priority #%d: moved to front of merge queue", n))
	return nil
}

// loopsSuperviseBatch fetches landingReview + merge-queue timeline fields for
// numbers in aliased GraphQL batches with bounded concurrency.
func loopsSuperviseBatch(ctx context.Context, numbers []int) (map[int]*PullRequest, map[int]error, error) {
	if len(numbers) == 0 {
		return nil, nil, nil
	}
	chunks := slices.Collect(slices.Chunk(numbers, loopsReviewBatchSize))
	type batchRes struct {
		prs map[int]*PullRequest
		err error
	}
	results := make([]batchRes, len(chunks))
	workers := min(len(chunks), loopsReviewConcurrency)
	jobs := make(chan int, len(chunks))
	for i := range chunks {
		jobs <- i
	}
	close(jobs)
	sel := landingReviewSelection + " " + loopsQueueEventFields
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if err := ctx.Err(); err != nil {
					results[idx].err = err
					continue
				}
				if githubPause() > 0 {
					results[idx].err = &unavailableError{"github-unavailable", errors.New("GitHub rate limit pause active")}
					continue
				}
				chunk := chunks[idx]
				var q strings.Builder
				for _, n := range chunk {
					fmt.Fprintf(&q, "p%d:pullRequest(number:%d){%s} ", n, n, sel)
				}
				repo, err := landingQuery[map[string]*PullRequest](ctx, q.String())
				if err != nil {
					results[idx].err = err
					continue
				}
				prs := make(map[int]*PullRequest, len(chunk))
				for _, n := range chunk {
					pr := (*repo)["p"+strconv.Itoa(n)]
					if pr == nil {
						pr = &PullRequest{}
					}
					prs[n] = pr
				}
				results[idx].prs = prs
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	prefetched := make(map[int]*PullRequest, len(numbers))
	chunkErrs := map[int]error{}
	for idx, chunk := range chunks {
		if results[idx].err != nil {
			for _, n := range chunk {
				chunkErrs[n] = results[idx].err
			}
			continue
		}
		for n, pr := range results[idx].prs {
			prefetched[n] = pr
		}
	}
	return prefetched, chunkErrs, nil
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
	if err := reconcile(ctx); err != nil {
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
	var numbers []int
	stackCache := newTriageStackCache()
	for _, line := range splitLines(triage) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var row struct {
			N     int             `json:"n"`
			Stack json.RawMessage `json:"stack"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return fmt.Errorf("triage: %w", err)
		}
		numbers = append(numbers, row.N)
		if raw := strings.TrimSpace(string(row.Stack)); raw != "" {
			if raw == "null" {
				stackCache.set(row.N, nil)
			} else {
				var st struct {
					Number   int  `json:"number"`
					Position int  `json:"position"`
					Size     int  `json:"size"`
					Unknown  bool `json:"unknown"`
				}
				if json.Unmarshal(row.Stack, &st) == nil && !st.Unknown && st.Number > 0 {
					stackCache.set(row.N, &TriageStack{Number: st.Number, Position: st.Position, Size: st.Size})
				}
			}
		}
	}
	prefetched, chunkErrs, err := loopsSuperviseBatch(ctx, numbers)
	if err != nil {
		return err
	}
	batch := &stateBatch{}
	for _, n := range numbers {
		var current *PullRequest
		hasTimeline := false
		if pr, ok := prefetched[n]; ok {
			current = pr
			hasTimeline = true
		} else if cerr := chunkErrs[n]; cerr != nil && unavailable(cerr) {
			fmt.Fprintf(app.Stderr, "supervise #%d: %v\n", n, cerr)
			continue
		}
		if err := loopsSuperviseOneWith(ctx, n, train, current, hasTimeline, stackCache, batch); err != nil {
			if ctx.Err() != nil {
				_ = batch.flush()
				return err
			}
			if !errors.Is(err, errLockHeld) {
				fmt.Fprintf(app.Stderr, "supervise #%d: %v\n", n, err)
			}
		}
	}
	return batch.flush()
}

func loopsSuperviseOne(ctx context.Context, n int, train map[int]bool) error {
	batch := &stateBatch{}
	err := loopsSuperviseOneWith(ctx, n, train, nil, false, nil, batch)
	flushErr := batch.flush()
	if err != nil {
		return err
	}
	return flushErr
}

func loopsSuperviseOneWith(ctx context.Context, n int, train map[int]bool, current *PullRequest, hasTimeline bool, stackCache *triageStackCache, batch *stateBatch) error {
	if current == nil {
		var err error
		current, err = landingReview(ctx, n)
		if err != nil {
			return err
		}
	}
	o := DefaultEligible()
	o.Owned = false
	if !landingEligible(current, o) {
		return nil
	}
	if current.MergeQueueEntry != nil {
		note := fmt.Sprintf("merge queue: position %d", current.MergeQueueEntry.Position)
		batch.pr(n, "queued", "", note, false, true)
	}
	if tags := landingLabels(current); tags[P.Cfg.Labels.Priority] || tags[P.Cfg.Labels.LandAsap] {
		return loopsPriorityPr(ctx, n, current, stackCache, batch)
	}
	noBots := DefaultEligible()
	noBots.AllowBots = false
	if train[n] || !landingEligible(current, noBots) || current.MergeQueueEntry != nil || current.AutoMergeRequest != nil {
		return nil
	}
	var last QueueEvent
	if hasTimeline {
		if len(current.TimelineItems.Nodes) > 0 {
			last = current.TimelineItems.Nodes[0]
		}
	} else {
		var err error
		last, err = loopsQueueEvent(ctx, n)
		if err != nil {
			return err
		}
	}
	switch reason := last.Reason; reason {
	case "failed_checks":
		batch.pr(n, "fixing", "", "Merge group failed; needs investigation before re-enqueue", false, true)
		return nil
	case "", "manual", "merged":
	default:
		batch.pr(n, "dropped", "", fmt.Sprintf("Removed from the merge queue: %s at %s", reason, last.CreatedAt), false, true)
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
		batch.pr(n, "waiting", "", fmt.Sprintf("Ready, but head %s has no settled exact-head review; run finish-draft %d",
			runePrefix(current.HeadRefOid, 9), n), false, true)
		return nil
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
			batch.pr(n, "waiting", "", "Passable; waiting for generated-files lane", false, true)
			return nil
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
	batch.log(fmt.Sprintf("supervisor: enqueue #%d at %s", n, runePrefix(head, 9)))
	return nil
}

func loopsCollectCycle(ctx context.Context, tick int, mutate bool) error {
	limited := githubPause() > 0 // probe the hosts only
	runJob := func(command string) error {
		return runChecked(ctx, CLI(command), CmdOpts{Timeout: 1200 * time.Second})
	}
	if limited {
		if err := runJob("hosts"); err != nil {
			if ctx.Err() != nil {
				return err
			}
			fmt.Fprintf(app.Stderr, "collect hosts: %v\n", err)
		}
		if pruneDue() {
			if err := runJob("prune"); err != nil {
				if ctx.Err() != nil {
					return err
				}
				fmt.Fprintf(app.Stderr, "collect prune: %v\n", err)
			}
		}
		return nil
	}

	// Run SSH host collection concurrently with GitHub collection jobs.
	type jobOutcome struct {
		name string
		err  error
	}
	var hostsErr error
	var hostsWG sync.WaitGroup
	hostsWG.Add(1)
	go func() {
		defer hostsWG.Done()
		hostsErr = runJob("hosts")
	}()

	var ghOutcomes []jobOutcome
	runParallel := func(cmds ...string) {
		res := make([]jobOutcome, len(cmds))
		var wg sync.WaitGroup
		for i, cmd := range cmds {
			wg.Add(1)
			go func(i int, cmd string) {
				defer wg.Done()
				res[i] = jobOutcome{name: cmd, err: runJob(cmd)}
			}(i, cmd)
		}
		wg.Wait()
		ghOutcomes = append(ghOutcomes, res...)
	}

	var fatalErr error
	if mutate {
		runParallel("yield-runners", "cancel-stale")
	}
	if tick%5 == 0 {
		if !mutate {
			if _, err := loopsRefreshTriage(ctx); err != nil {
				fatalErr = err
			} else if err := loopsHeadline(ctx); err != nil {
				fatalErr = err
			}
		}
		if fatalErr == nil {
			runParallel("lifecycle", "graph")
		}
	}
	hostsWG.Wait()

	if hostsErr != nil {
		if ctx.Err() != nil {
			return hostsErr
		}
		fmt.Fprintf(app.Stderr, "collect hosts: %v\n", hostsErr)
	}
	for _, out := range ghOutcomes {
		if out.err != nil {
			if ctx.Err() != nil {
				return out.err
			}
			fmt.Fprintf(app.Stderr, "collect %s: %v\n", out.name, out.err)
		}
	}
	if fatalErr != nil {
		return fatalErr
	}
	if pruneDue() {
		if err := runJob("prune"); err != nil {
			if ctx.Err() != nil {
				return err
			}
			fmt.Fprintf(app.Stderr, "collect prune: %v\n", err)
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
