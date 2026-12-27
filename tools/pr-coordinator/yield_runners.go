package prcoord

// Yield hosted runners to priority (human collaborator) PRs.
//
// Each call: if a `priority` PR has a job waiting for a runner for more than
// GRACE minutes, write locks/yield (agents and coordinator tools hold new CI
// while it exists) and cancel agent `pull_request` runs whose jobs have not
// started yet, remembering them. When no priority job is waiting, remove
// locks/yield and rerun the cancelled agent runs. Merge-group runs are never
// cancelled (that would drop PRs from the merge queue).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const yieldRunnersConcurrency = 8

func init() {
	registerCommand("yield-runners", func(args []string) int {
		ctx, stop := signalContext()
		defer stop()
		if err := yieldRunners(ctx); err != nil {
			return commandFailed(ctx, err)
		}
		return 0
	})
}

func yieldRunnersYield() string { return filepath.Join(P.Data, "locks", "yield") }

// yieldRunnersExpiry is how long after its last refresh the yield marker
// still pauses landing. yield-runners runs about once a minute, or after a
// slower collection cycle, and refreshes it each time it finds a priority PR
// waiting; only a later pass removes it, so a marker left by a collector that
// stopped or keeps failing must not count.
const yieldRunnersExpiry = 30 * time.Minute

func yieldRunnersStale(marker os.FileInfo) bool {
	return app.Clock.Now().Sub(marker.ModTime()) > yieldRunnersExpiry
}

func yieldRunnersCancelled() string { return filepath.Join(P.Data, "yield_cancelled.json") }

// yieldCancelled is a row of yield_cancelled.json: an agent run cancelled
// for a priority PR, to rerun when the priority work has runners.
type yieldCancelled struct {
	ID     int64  `json:"id"`
	Branch string `json:"branch"`
	SHA    string `json:"sha"`
	At     string `json:"at"`
}

// runJob is a workflow run's job.
type runJob struct {
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	Conclusion string   `json:"conclusion"`
	Labels     []string `json:"labels"`
	CreatedAt  string   `json:"created_at"`
}

func yieldRunnersOsOf(job *runJob) string {
	text := strings.ToLower(strings.Join(job.Labels, " "))
	for _, kv := range [][2]string{{"macos", "macOS"}, {"windows", "Windows"}, {"arm", "Linux ARM"}, {"ubuntu", "Linux"}, {"linux", "Linux"}} {
		if strings.Contains(text, kv[0]) {
			return kv[1]
		}
	}
	return "other"
}

// yieldRunnersAge is the minutes since a job was created.
func yieldRunnersAge(now time.Time, job *runJob) (float64, error) {
	created, naive, ok := ParseISO(job.CreatedAt)
	if !ok || naive {
		return 0, fmt.Errorf("job %s: invalid created_at %q", job.Name, job.CreatedAt)
	}
	return now.Sub(created).Minutes(), nil
}

type yieldRunJobs struct {
	run  workflowRun
	jobs []runJob
}

// yieldRunnersRecordRunnerUsage stores hosted runner usage (running/waiting
// jobs by OS and by kind) in state.json for the dashboard.
func yieldRunnersRecordRunnerUsage(runsJobs []yieldRunJobs, priorityBranches map[string]bool) error {
	usage := &state.RunnerUsage{Running: map[string]float64{}, Waiting: map[string]float64{},
		ByKind: map[string]float64{}, OldestWaitMin: map[string]float64{}}
	now := app.Clock.Now().UTC()
	kinds := map[string]string{"merge_group": "merge queue", "pull_request": "agent PR", "push": "main push"}
	for _, rj := range runsJobs {
		kind, ok := kinds[rj.run.Event]
		if !ok {
			kind = rj.run.Event
		}
		if priorityBranches[rj.run.HeadBranch] {
			kind = "priority PR"
		}
		for i := range rj.jobs {
			job := &rj.jobs[i]
			switch job.Status {
			case "in_progress":
				usage.Running[yieldRunnersOsOf(job)]++
				usage.ByKind[kind]++
			case "queued", "waiting":
				usage.Waiting[yieldRunnersOsOf(job)]++
				age, err := yieldRunnersAge(now, job)
				if err != nil {
					return err
				}
				usage.OldestWaitMin[kind] = float64(roundInt(math.Max(age, usage.OldestWaitMin[kind])))
			}
		}
	}
	usage.At = Strftime("%H:%M:%S", app.Clock.Now())
	sum := func(m map[string]float64) (total float64) {
		for _, v := range m {
			total += v
		}
		return total
	}
	return updateState(func(s *state.State) error {
		hist := s.RunnerHistory
		if len(hist) > 180 {
			hist = hist[len(hist)-180:]
		}
		s.Runners = usage
		s.RunnerHistory = append(append([]state.RunnerSample{}, hist...),
			state.RunnerSample{At: usage.At, Running: sum(usage.Running), Waiting: sum(usage.Waiting)})
		return nil
	})
}

func yieldRunnersSameRepo(run *workflowRun) bool {
	return casefold(run.repo()) == casefold(P.Repo)
}

// yieldRunnersAPI decodes a REST API response into v.
func yieldRunnersAPI(ctx context.Context, v any, path string) error {
	return ghJSON(ctx, v, "api", path)
}

func yieldRunners(ctx context.Context) error {
	var prs []openPR
	var queuedPage, inProgressPage struct {
		WorkflowRuns []workflowRun `json:"workflow_runs"`
	}
	var prErr, queuedErr, inProgressErr error
	var listWG sync.WaitGroup
	listWG.Add(3)
	go func() {
		defer listWG.Done()
		prErr = ghJSON(ctx, &prs, openPRListing("headRefName,headRefOid,labels,author,isCrossRepository")...)
	}()
	go func() {
		defer listWG.Done()
		queuedErr = yieldRunnersAPI(ctx, &queuedPage, fmt.Sprintf("repos/%s/actions/runs?status=queued&per_page=100", P.Repo))
	}()
	go func() {
		defer listWG.Done()
		inProgressErr = yieldRunnersAPI(ctx, &inProgressPage, fmt.Sprintf("repos/%s/actions/runs?status=in_progress&per_page=100", P.Repo))
	}()
	listWG.Wait()
	if prErr != nil {
		return prErr
	}
	if queuedErr != nil {
		return queuedErr
	}
	if inProgressErr != nil {
		return inProgressErr
	}
	openPRsComplete(len(prs))
	labels := P.Cfg.Labels
	priorityBranches := map[string]bool{}
	ours := map[[2]string]bool{}
	for _, p := range prs {
		names := p.labels()
		if (names[labels.Priority] || names[labels.LandAsap]) && !names[labels.HandsOff] {
			priorityBranches[p.HeadRefName] = true
		}
		if p.Author.Login == P.Owner && !p.IsCrossRepository &&
			!(names[labels.HandsOff] || names[labels.Priority] || names[labels.LandAsap]) {
			ours[[2]string{p.HeadRefName, p.HeadRefOid}] = true
		}
	}
	runs := make([]workflowRun, 0, len(queuedPage.WorkflowRuns)+len(inProgressPage.WorkflowRuns))
	runs = append(runs, queuedPage.WorkflowRuns...)
	runs = append(runs, inProgressPage.WorkflowRuns...)

	// Fetch jobs for each run concurrently with a bounded pool, stopping promptly
	// if GitHub's secondary rate-limit pause triggers.
	type jobsRes struct {
		jobs []runJob
		err  error
	}
	jobResults := make([]jobsRes, len(runs))
	if len(runs) > 0 {
		jobCtx, cancelJobs := context.WithCancel(ctx)
		defer cancelJobs()
		workers := min(len(runs), yieldRunnersConcurrency)
		ch := make(chan int, len(runs))
		for i := range runs {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range ch {
					if err := jobCtx.Err(); err != nil {
						jobResults[i].err = err
						continue
					}
					if githubPause() > 0 {
						jobResults[i].err = &unavailableError{"github-unavailable", errors.New("GitHub rate limit pause active")}
						cancelJobs()
						continue
					}
					var page struct {
						Jobs []runJob `json:"jobs"`
					}
					if err := yieldRunnersAPI(jobCtx, &page, fmt.Sprintf("repos/%s/actions/runs/%s/jobs?per_page=100", P.Repo, runs[i].id())); err != nil {
						jobResults[i].err = err
						cancelJobs()
						continue
					}
					jobResults[i].jobs = page.Jobs
				}
			}()
		}
		wg.Wait()
	}

	now := app.Clock.Now().UTC()
	var starving []string
	var agentUnstarted []workflowRun
	runsJobs := make([]yieldRunJobs, 0, len(runs))
	grace := P.Cfg.Landing.YieldGraceMinutes
	jobErrs := make([]error, len(runs))
	for i := range runs {
		jobErrs[i] = jobResults[i].err
	}
	if err := firstPoolErr(ctx, jobErrs...); err != nil {
		return err
	}
	for i, run := range runs {
		jobs := jobResults[i].jobs
		runsJobs = append(runsJobs, yieldRunJobs{run, jobs})
		branch := run.HeadBranch
		if priorityBranches[branch] {
			for j := range jobs {
				job := &jobs[j]
				if job.Status != "queued" && job.Status != "waiting" {
					continue
				}
				age, err := yieldRunnersAge(now, job)
				if err != nil {
					return err
				}
				if age >= grace {
					starving = append(starving, fmt.Sprintf("%s: %s waiting %s min", branch, job.Name, FormatFloat(age, 0)))
				}
			}
			continue
		}
		if run.Event != "pull_request" || !yieldRunnersSameRepo(&run) || !ours[[2]string{branch, run.HeadSHA}] || len(jobs) == 0 {
			continue
		}
		unstarted := true
		for _, j := range jobs {
			if j.Status != "queued" && j.Status != "waiting" {
				unstarted = false
			}
		}
		if unstarted {
			agentUnstarted = append(agentUnstarted, run)
		}
	}
	if err := yieldRunnersRecordRunnerUsage(runsJobs, priorityBranches); err != nil {
		return err
	}
	var cancelled []yieldCancelled
	if err := state.ReadJSON(yieldRunnersCancelled(), &cancelled); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(starving) > 0 {
		var logs []string
		if !Exists(yieldRunnersYield()) {
			logs = append(logs, "YIELD to priority PRs: "+strings.Join(starving[:min(3, len(starving))], "; "))
		}
		if err := state.WriteFileAtomic(yieldRunnersYield(), []byte(strings.Join(starving, "\n")+"\n")); err != nil {
			return err
		}
		known := make(map[int64]bool, len(cancelled))
		for _, row := range cancelled {
			known[row.ID] = true
		}
		var toCancel []workflowRun
		for _, run := range agentUnstarted {
			if !known[run.ID] {
				known[run.ID] = true
				toCancel = append(toCancel, run)
			}
		}
		type cancelRes struct {
			ok  bool
			at  string
			err error
		}
		cancelResults := make([]cancelRes, len(toCancel))
		var persistMu sync.Mutex
		var writeErr error
		if len(toCancel) > 0 {
			cancelCtx, stopCancel := context.WithCancel(ctx)
			defer stopCancel()
			workers := min(len(toCancel), yieldRunnersConcurrency)
			ch := make(chan int, len(toCancel))
			for i := range toCancel {
				ch <- i
			}
			close(ch)
			var wg sync.WaitGroup
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range ch {
						if err := cancelCtx.Err(); err != nil {
							cancelResults[i].err = err
							continue
						}
						if githubPause() > 0 {
							cancelResults[i].err = &unavailableError{"github-unavailable", errors.New("GitHub rate limit pause active")}
							stopCancel()
							continue
						}
						r, err := runCaptureIn(cancelCtx, GhArgv("run", "cancel", toCancel[i].id()), CmdOpts{Timeout: ghTimeout})
						if err != nil {
							cancelResults[i].err = err
							stopCancel()
							continue
						}
						if r.Code == 0 {
							at := Strftime("%H:%M", app.Clock.Now())
							persistMu.Lock()
							cancelResults[i].ok = true
							cancelResults[i].at = at
							if writeErr == nil {
								snapshot := make([]yieldCancelled, len(cancelled), len(cancelled)+len(toCancel))
								copy(snapshot, cancelled)
								for j, run := range toCancel {
									if cancelResults[j].ok {
										snapshot = append(snapshot, yieldCancelled{ID: run.ID, Branch: run.HeadBranch, SHA: run.HeadSHA, At: cancelResults[j].at})
									}
								}
								writeErr = state.WriteJSON(yieldRunnersCancelled(), nonNilSlice(snapshot))
							}
							persistMu.Unlock()
						}
					}
				}()
			}
			wg.Wait()
		}
		cancelErrs := make([]error, len(toCancel))
		for i, run := range toCancel {
			if cancelResults[i].ok {
				cancelled = append(cancelled, yieldCancelled{ID: run.ID, Branch: run.HeadBranch, SHA: run.HeadSHA, At: cancelResults[i].at})
				logs = append(logs, fmt.Sprintf("yield: cancelled unstarted agent run %s (%s)", run.id(), run.HeadBranch))
			}
			cancelErrs[i] = cancelResults[i].err
		}
		if len(toCancel) == 0 {
			if err := state.WriteJSON(yieldRunnersCancelled(), nonNilSlice(cancelled)); err != nil {
				return err
			}
		}
		if err := appendLogsInProcess(logs...); err != nil {
			return err
		}
		if writeErr != nil {
			return writeErr
		}
		return firstPoolErr(ctx, cancelErrs...)
	}
	if !Exists(yieldRunnersYield()) && len(cancelled) == 0 {
		return nil
	}
	if err := os.Remove(yieldRunnersYield()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	type recoverRes struct {
		keep    bool
		retried bool
		err     error
	}
	recoverResults := make([]recoverRes, len(cancelled))
	if len(cancelled) > 0 {
		recCtx, cancelRec := context.WithCancel(ctx)
		defer cancelRec()
		workers := min(len(cancelled), yieldRunnersConcurrency)
		ch := make(chan int, len(cancelled))
		for i := range cancelled {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range ch {
					c := cancelled[i]
					if err := recCtx.Err(); err != nil {
						recoverResults[i] = recoverRes{keep: true, err: err}
						continue
					}
					if githubPause() > 0 {
						recoverResults[i] = recoverRes{keep: true, err: &unavailableError{"github-unavailable", errors.New("GitHub rate limit pause active")}}
						cancelRec()
						continue
					}
					var run workflowRun
					if err := yieldRunnersAPI(recCtx, &run, fmt.Sprintf("repos/%s/actions/runs/%d", P.Repo, c.ID)); err != nil {
						recoverResults[i] = recoverRes{keep: true, err: err}
						cancelRec()
						continue
					}
					if run.Event != "pull_request" || !ours[[2]string{run.HeadBranch, run.HeadSHA}] || !yieldRunnersSameRepo(&run) {
						continue
					}
					if run.Status != "completed" {
						recoverResults[i].keep = true
						continue
					}
					if run.Conclusion != "cancelled" {
						continue
					}
					onlyCancelled, err := trainOnlyCancelledRun(recCtx, run.id())
					if err != nil {
						recoverResults[i] = recoverRes{keep: true, err: err}
						cancelRec()
						continue
					}
					if !onlyCancelled {
						continue
					}
					result, err := runCaptureIn(recCtx, GhArgv("run", "rerun", run.id(), "--failed"), CmdOpts{Timeout: ghTimeout})
					if err != nil {
						recoverResults[i] = recoverRes{keep: true, err: err}
						cancelRec()
						continue
					}
					if result.Code != 0 {
						recoverResults[i].keep = true
					} else {
						recoverResults[i].retried = true
					}
				}
			}()
		}
		wg.Wait()
	}
	remaining, retried := []yieldCancelled{}, 0
	recErrs := make([]error, len(cancelled))
	for i, c := range cancelled {
		res := recoverResults[i]
		if res.keep {
			remaining = append(remaining, c)
		}
		if res.retried {
			retried++
		}
		recErrs[i] = res.err
	}
	if err := state.WriteJSON(yieldRunnersCancelled(), remaining); err != nil {
		return err
	}
	if retried > 0 {
		if err := appendLogsInProcess(fmt.Sprintf("yield over: reran %d agent runs", retried)); err != nil {
			return err
		}
	}
	return firstPoolErr(ctx, recErrs...)
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("yield_cancelled.json")
