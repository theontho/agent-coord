package main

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
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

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

func yieldRunnersLog(ctx context.Context, msg string) error {
	_, err := runInherit(ctx, CLI("log", msg), CmdOpts{})
	return err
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
	if err := ghJSON(ctx, &prs, "pr", "list", "--state", "open", "--limit", "100", "--json",
		"headRefName,headRefOid,labels,author,isCrossRepository"); err != nil {
		return err
	}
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
	var runs []workflowRun
	for _, status := range []string{"queued", "in_progress"} {
		var page struct {
			WorkflowRuns []workflowRun `json:"workflow_runs"`
		}
		if err := yieldRunnersAPI(ctx, &page, fmt.Sprintf("repos/%s/actions/runs?status=%s&per_page=100", P.Repo, status)); err != nil {
			return err
		}
		runs = append(runs, page.WorkflowRuns...)
	}
	now := app.Clock.Now().UTC()
	var starving []string
	var agentUnstarted []workflowRun
	var runsJobs []yieldRunJobs
	grace := P.Cfg.Landing.YieldGraceMinutes
	for _, run := range runs {
		var page struct {
			Jobs []runJob `json:"jobs"`
		}
		if err := yieldRunnersAPI(ctx, &page, fmt.Sprintf("repos/%s/actions/runs/%s/jobs?per_page=100", P.Repo, run.id())); err != nil {
			return err
		}
		jobs := page.Jobs
		runsJobs = append(runsJobs, yieldRunJobs{run, jobs})
		branch := run.HeadBranch
		if priorityBranches[branch] {
			for i := range jobs {
				job := &jobs[i]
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
		if !Exists(yieldRunnersYield()) {
			if err := yieldRunnersLog(ctx, "YIELD to priority PRs: "+strings.Join(starving[:min(3, len(starving))], "; ")); err != nil {
				return err
			}
		}
		if err := state.WriteFileAtomic(yieldRunnersYield(), []byte(strings.Join(starving, "\n")+"\n")); err != nil {
			return err
		}
		for _, run := range agentUnstarted {
			known := false
			for _, row := range cancelled {
				if row.ID == run.ID {
					known = true
					break
				}
			}
			if known {
				continue
			}
			r, err := runCaptureIn(ctx, GhArgv("run", "cancel", run.id()), CmdOpts{Timeout: ghTimeout})
			if err != nil {
				return err
			}
			if r.Code == 0 {
				cancelled = append(cancelled, yieldCancelled{ID: run.ID, Branch: run.HeadBranch, SHA: run.HeadSHA,
					At: Strftime("%H:%M", app.Clock.Now())})
				if err := state.WriteJSON(yieldRunnersCancelled(), cancelled); err != nil {
					return err
				}
				if err := yieldRunnersLog(ctx, fmt.Sprintf("yield: cancelled unstarted agent run %s (%s)", run.id(), run.HeadBranch)); err != nil {
					return err
				}
			}
		}
		return state.WriteJSON(yieldRunnersCancelled(), nonNilSlice(cancelled))
	}
	if !Exists(yieldRunnersYield()) && len(cancelled) == 0 {
		return nil
	}
	if err := os.Remove(yieldRunnersYield()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	remaining, retried := []yieldCancelled{}, 0
	for _, c := range cancelled {
		var run workflowRun
		if err := yieldRunnersAPI(ctx, &run, fmt.Sprintf("repos/%s/actions/runs/%d", P.Repo, c.ID)); err != nil {
			return err
		}
		if run.Event != "pull_request" || !ours[[2]string{run.HeadBranch, run.HeadSHA}] || !yieldRunnersSameRepo(&run) {
			continue
		}
		if run.Status != "completed" {
			remaining = append(remaining, c)
			continue
		}
		if run.Conclusion != "cancelled" {
			continue
		}
		onlyCancelled, err := trainOnlyCancelledRun(ctx, run.id())
		if err != nil {
			return err
		}
		if !onlyCancelled {
			continue
		}
		result, err := runCaptureIn(ctx, GhArgv("run", "rerun", run.id(), "--failed"), CmdOpts{Timeout: ghTimeout})
		if err != nil {
			return err
		}
		if result.Code != 0 {
			remaining = append(remaining, c)
		} else {
			retried++
		}
	}
	if err := state.WriteJSON(yieldRunnersCancelled(), remaining); err != nil {
		return err
	}
	if retried > 0 {
		return yieldRunnersLog(ctx, fmt.Sprintf("yield over: reran %d agent runs", retried))
	}
	return nil
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("yield_cancelled.json")
