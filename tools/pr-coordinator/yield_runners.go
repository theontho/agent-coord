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
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func init() {
	registerCommand("yield-runners", func(args []string) int { yieldRunnersMain(); return 0 })
}

func yieldRunnersYield() string     { return filepath.Join(P.Data, "locks", "yield") }
func yieldRunnersCancelled() string { return filepath.Join(P.Data, "yield_cancelled.json") }

// yieldRunnersGrace is the minutes a priority job may wait before agents yield.
func yieldRunnersGrace() float64 {
	return P.Cfg.Landing.YieldGraceMinutes
}

func yieldRunnersAPI(path string) *Map {
	m, _ := landingJSONGh("api", path).(*Map)
	return m
}

func yieldRunnersLog(msg string) { Run(append(CLI(), "log", msg), RunOpts{}) }

func yieldRunnersOsOf(job *Map) string {
	var labels []string
	for _, l := range asList(job.Get("labels")) {
		labels = append(labels, Str(l))
	}
	text := strings.ToLower(strings.Join(labels, " "))
	for _, kv := range [][2]string{{"macos", "macOS"}, {"windows", "Windows"}, {"arm", "Linux ARM"}, {"ubuntu", "Linux"}, {"linux", "Linux"}} {
		if strings.Contains(text, kv[0]) {
			return kv[1]
		}
	}
	return "other"
}

// yieldRunnersAge is the minutes since a job was created.
func yieldRunnersAge(now time.Time, job *Map) float64 {
	raw := strings.ReplaceAll(IdxStr(job, "created_at"), "Z", "+00:00")
	created, naive, ok := ParseISO(raw)
	if !ok {
		panic(ValueError("Invalid isoformat string: " + strconv.Quote(raw)))
	}
	if naive {
		panic(TypeError("can't subtract offset-naive and offset-aware datetimes"))
	}
	return now.Sub(created).Seconds() / 60
}

func yieldRunnersIncr(m *Map, key string) {
	n, _ := AsInt(m.GetOr(key, 0))
	m.Set(key, n+1)
}

type yieldRunJobs struct {
	run  *Map
	jobs []any
}

// yieldRunnersRecordRunnerUsage stores hosted runner usage (running/waiting
// jobs by OS and by kind) in state.json for the dashboard.
func yieldRunnersRecordRunnerUsage(runsJobs []yieldRunJobs, priorityBranches map[string]bool) {
	usage := NewMap("running", NewMap(), "waiting", NewMap(), "by_kind", NewMap(), "oldest_wait_min", NewMap())
	now := app.Clock.Now().UTC()
	kinds := map[string]string{"merge_group": "merge queue", "pull_request": "agent PR", "push": "main push"}
	for _, rj := range runsJobs {
		event := Str(Idx(rj.run, "event"))
		kind, ok := kinds[event]
		if !ok {
			kind = event
		}
		if priorityBranches[Str(Idx(rj.run, "head_branch"))] {
			kind = "priority PR"
		}
		for _, j := range rj.jobs {
			job := j.(*Map)
			switch Idx(job, "status") {
			case "in_progress":
				o := yieldRunnersOsOf(job)
				yieldRunnersIncr(usage.Map("running"), o)
				yieldRunnersIncr(usage.Map("by_kind"), kind)
			case "queued", "waiting":
				o := yieldRunnersOsOf(job)
				yieldRunnersIncr(usage.Map("waiting"), o)
				age := yieldRunnersAge(now, job)
				old, _ := AsFloat(usage.Map("oldest_wait_min").GetOr(kind, 0))
				usage.Map("oldest_wait_min").Set(kind, roundInt(math.Max(age, old)))
			}
		}
	}
	usage.Set("at", Strftime("%H:%M:%S", app.Clock.Now()))
	release := LockPath(filepath.Join(P.Data, "state.lock"), true)
	defer release()
	s, _ := Load(filepath.Join(P.Data, "state.json"), NewMap("prs", []any{}, "machines", []any{}, "log", []any{})).(*Map)
	if s == nil {
		s = NewMap()
	}
	hist := asList(s.GetOr("runner_history", []any{}))
	if len(hist) > 180 {
		hist = hist[len(hist)-180:]
	}
	hist = append(append([]any{}, hist...), []any{usage.Get("at"), loopsSum(usage.Map("running")), loopsSum(usage.Map("waiting"))})
	s.Set("runners", usage)
	s.Set("runner_history", hist)
	tmp := filepath.Join(P.Data, "state.tmp")
	WriteText(tmp, JSONIndent(s, 1))
	if err := os.Rename(tmp, filepath.Join(P.Data, "state.json")); err != nil {
		panic(FromOSError(err, tmp))
	}
}

func yieldRunnersLabelNames(p *Map) map[string]bool {
	out := map[string]bool{}
	for _, l := range IdxList(p, "labels") {
		out[Str(Idx(l, "name"))] = true
	}
	return out
}

func yieldRunnersSameRepo(run *Map) bool {
	repo, _ := run.Get("head_repository").(*Map)
	return casefold(Str(repo.GetOr("full_name", ""))) == casefold(P.Repo)
}

func yieldRunnersMain() {
	prs := IdxList(landingJSONGh("pr", "list", "--state", "open", "--limit", "100", "--json",
		"headRefName,headRefOid,labels,author,isCrossRepository"))
	priorityBranches := map[string]bool{}
	ours := map[[2]string]bool{}
	for _, p := range prs {
		pm := p.(*Map)
		names := yieldRunnersLabelNames(pm)
		if (names[P.Cfg.Labels.Priority] || names[P.Cfg.Labels.LandAsap]) && !names[P.Cfg.Labels.HandsOff] {
			priorityBranches[Str(Idx(pm, "headRefName"))] = true
		}
		author, _ := pm.Get("author").(*Map)
		if JSONEqual(author.Get("login"), P.Owner) && !Truthy(pm.Get("isCrossRepository")) &&
			!(names[P.Cfg.Labels.HandsOff] || names[P.Cfg.Labels.Priority] || names[P.Cfg.Labels.LandAsap]) {
			ours[[2]string{Str(Idx(pm, "headRefName")), Str(Idx(pm, "headRefOid"))}] = true
		}
	}
	var runs []any
	for _, status := range []string{"queued", "in_progress"} {
		page := yieldRunnersAPI(fmt.Sprintf("repos/%s/actions/runs?status=%s&per_page=100", P.Repo, status))
		runs = append(runs, asList(page.GetOr("workflow_runs", []any{}))...)
	}
	now := app.Clock.Now().UTC()
	var starving []string
	var agentUnstarted []*Map
	var runsJobs []yieldRunJobs
	grace := yieldRunnersGrace()
	for _, r := range runs {
		run := r.(*Map)
		page := yieldRunnersAPI(fmt.Sprintf("repos/%s/actions/runs/%s/jobs?per_page=100", P.Repo, Str(Idx(run, "id"))))
		jobs := asList(page.GetOr("jobs", []any{}))
		runsJobs = append(runsJobs, yieldRunJobs{run, jobs})
		branch := Str(Idx(run, "head_branch"))
		if priorityBranches[branch] {
			for _, j := range jobs {
				job := j.(*Map)
				if s := Idx(job, "status"); s != "queued" && s != "waiting" {
					continue
				}
				age := yieldRunnersAge(now, job)
				if age >= grace {
					starving = append(starving, fmt.Sprintf("%s: %s waiting %s min", branch, Str(Idx(job, "name")), FormatFloat(age, 0)))
				}
			}
			continue
		}
		if Idx(run, "event") != "pull_request" || !yieldRunnersSameRepo(run) ||
			!ours[[2]string{branch, Str(Idx(run, "head_sha"))}] || len(jobs) == 0 {
			continue
		}
		unstarted := true
		for _, j := range jobs {
			if s := Idx(j, "status"); s != "queued" && s != "waiting" {
				unstarted = false
			}
		}
		if unstarted {
			agentUnstarted = append(agentUnstarted, run)
		}
	}
	yieldRunnersRecordRunnerUsage(runsJobs, priorityBranches)
	cancelled := asList(Load(yieldRunnersCancelled(), []any{}))
	if len(starving) > 0 {
		if !Exists(yieldRunnersYield()) {
			first := starving
			if len(first) > 3 {
				first = first[:3]
			}
			yieldRunnersLog("YIELD to priority PRs: " + Repr(ToAny(first)))
		}
		AtomicText(yieldRunnersYield(), strings.Join(starving, "\n")+"\n")
		for _, run := range agentUnstarted {
			known := false
			for _, row := range cancelled {
				if JSONEqual(Idx(row, "id"), Idx(run, "id")) {
					known = true
					break
				}
			}
			if known {
				continue
			}
			r := Run(GhArgv("run", "cancel", Str(Idx(run, "id"))), RunOpts{Capture: true, Timeout: 90})
			if r.Code == 0 {
				cancelled = append(cancelled, NewMap(
					"id", Idx(run, "id"),
					"branch", Idx(run, "head_branch"),
					"sha", Idx(run, "head_sha"),
					"at", Strftime("%H:%M", app.Clock.Now()),
				))
				Save(yieldRunnersCancelled(), cancelled)
				yieldRunnersLog(fmt.Sprintf("yield: cancelled unstarted agent run %s (%s)", Str(Idx(run, "id")), Str(Idx(run, "head_branch"))))
			}
		}
		Save(yieldRunnersCancelled(), cancelled)
	} else if Exists(yieldRunnersYield()) || len(cancelled) > 0 {
		Unlink(yieldRunnersYield())
		remaining, retried := []any{}, 0
		for _, c := range cancelled {
			id := Idx(c, "id")
			run := yieldRunnersAPI(fmt.Sprintf("repos/%s/actions/runs/%s", P.Repo, Str(id)))
			if Idx(run, "event") != "pull_request" ||
				!ours[[2]string{Str(Idx(run, "head_branch")), Str(Idx(run, "head_sha"))}] ||
				!yieldRunnersSameRepo(run) {
				continue
			}
			if Idx(run, "status") != "completed" {
				remaining = append(remaining, c)
				continue
			}
			if Idx(run, "conclusion") == "cancelled" && trainOnlyCancelledRun(id) {
				result := Run(GhArgv("run", "rerun", Str(id), "--failed"), RunOpts{Capture: true, Timeout: 90})
				if result.Code != 0 {
					remaining = append(remaining, c)
				} else {
					retried++
				}
			}
		}
		Save(yieldRunnersCancelled(), remaining)
		if retried > 0 {
			yieldRunnersLog(fmt.Sprintf("yield over: reran %d agent runs", retried))
		}
	}
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("yield_cancelled.json")
