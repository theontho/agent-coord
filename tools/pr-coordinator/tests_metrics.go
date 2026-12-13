package main

// Summarize immutable run attempts and JUnit observations without inventing
// outcomes.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

func testsAnnotationDir() string { return filepath.Join(P.Data, "tests_inventory_annotations") }

var (
	infraFailureRe = regexp.MustCompile(`(?i)lost (?:communication|connection)|runner (?:has |is )?(?:lost|disconnected|unavailable)|` +
		`failed to acquire runner|failed to start the runner|job was abandoned|` +
		`job .* exceeded (?:the )?maximum execution time|the operation was canceled due to a timeout|` +
		`upstream package mirror unreachable|fetching artifact metadata failed|` +
		`github actions service (?:is |was )?(?:unavailable|degraded)`)
	exitCodeNoteRe = regexp.MustCompile(`\AProcess completed with exit code \d+\.\z`)
)

// ---- snapshot model (tests_inventory.json) ----

// testsSnapshot is the dashboard's /tests snapshot.
type testsSnapshot struct {
	Policy                map[string]workflowPolicy `json:"policy"`
	Head                  string                    `json:"head"`
	ActivityAt            string                    `json:"activity_at"`
	Partial               bool                      `json:"partial"`
	Stats                 jobStats                  `json:"stats"`
	Jobs                  []checkFamily             `json:"jobs"`
	JobErrors             int                       `json:"job_errors"`
	HistoricalMainOSHours float64                   `json:"historical_main_os_hours"`
	Evidence              testEvidence              `json:"evidence"`
	Suggestions           suggestions               `json:"suggestions"`
}

// jobStats counts the workflow records of the activity window.
type jobStats struct {
	Records       int `json:"records"`
	Pending       int `json:"pending"`
	WorkflowSkips int `json:"workflow_skips"`
	Missing       int `json:"missing"`
}

// checkFamily summarizes a job family (shards and matrix legs combined) in
// one stage, or a local certification layer.
type checkFamily struct {
	Stage    string         `json:"stage"`
	Workflow string         `json:"workflow"`
	Name     string         `json:"name"`
	Why      string         `json:"why"`
	Outcomes map[string]int `json:"outcomes"`
	Signals  map[string]int `json:"signals"`
	// Attempts counts run attempts (hosted families only).
	Attempts  int `json:"attempts,omitempty"`
	Allocated int `json:"allocated"`
	// Wall and Minutes are medians per attempt, nil without durations.
	Wall    *float64 `json:"wall"`
	Minutes *float64 `json:"minutes"`
	Hours   float64  `json:"hours"`
	PerDay  float64  `json:"per_day"`
}

// testEvidence is the per-test JUnit evidence.
type testEvidence struct {
	Sources      []reportSource `json:"sources"`
	From         string         `json:"from"`
	To           string         `json:"to"`
	Tests        []*testRow     `json:"tests"`
	Files        []fileRow      `json:"files"`
	TrackedFiles int            `json:"tracked_files"`
	Totals       rollup         `json:"totals"`
	Areas        []groupRow     `json:"areas"`
	Tiers        []groupRow     `json:"tiers"`
}

// testRow is one test ID's observations.
type testRow struct {
	File     string         `json:"file"`
	Name     string         `json:"name"`
	Area     string         `json:"area"`
	Changed  string         `json:"changed"`
	Outcomes map[string]int `json:"outcomes"`
	Signals  map[string]int `json:"signals"`
	Runs     int            `json:"runs"`
	Seconds  float64        `json:"seconds"`
	Median   float64        `json:"median"`
	PRs      int            `json:"prs"`
	PRIDs    []int          `json:"pr_ids"`
	Lanes    map[string]int `json:"lanes"`
	// Premerge is the passing time on pre-merge lanes of a test that also
	// passes nightly; Overlap lists the nightly lanes it passed on.
	Premerge float64  `json:"premerge"`
	Overlap  []string `json:"overlap"`

	times     []float64 // per observation
	reportIDs []string  // per observation
}

// rollup totals the tests of a group.
type rollup struct {
	Tests    int            `json:"tests"`
	Runs     int            `json:"runs"`
	Reports  int            `json:"reports"`
	Outcomes map[string]int `json:"outcomes"`
	Signals  map[string]int `json:"signals"`
	PRs      int            `json:"prs"`
	Lanes    map[string]int `json:"lanes"`
	Seconds  float64        `json:"seconds"`
	Median   float64        `json:"median"`
	Premerge float64        `json:"premerge"`
}

// fileRow is a test file's rollup.
type fileRow struct {
	Name     string `json:"name"`
	Area     string `json:"area"`
	Tier     string `json:"tier"`
	Changed  string `json:"changed"`
	Portable bool   `json:"portable"`
	rollup
}

// groupRow is an area's or tier's rollup.
type groupRow struct {
	Name  string `json:"name"`
	Files int    `json:"files"`
	rollup
}

// suggestions are the dashboard's candidates to review.
type suggestions struct {
	Expensive []checkFamily `json:"expensive"`
	Flaky     []checkFamily `json:"flaky"`
	Move      []*testRow    `json:"move"`
	MoveHours float64       `json:"move_hours"`
}

// readTestsSnapshot reads the snapshot (empty when there is none).
func readTestsSnapshot() (testsSnapshot, error) {
	var s testsSnapshot
	err := state.ReadJSON(testsInventoryCache(), &s)
	if errors.Is(err, fs.ErrNotExist) {
		return testsSnapshot{}, nil
	}
	return s, err
}

// ---- small helpers ----

// checkoutGit runs git in the project checkout and returns its output.
func checkoutGit(ctx context.Context, args ...string) (string, error) {
	r, err := runCaptureIn(ctx, append([]string{"git"}, args...), CmdOpts{Dir: P.Checkout})
	if err == nil {
		err = checkExit(r)
	}
	if err != nil {
		return "", err
	}
	return r.Stdout, nil
}

// parseTimestamp reads an ISO 8601 time; one without an offset is local.
func parseTimestamp(s string) (time.Time, error) {
	t, naive, ok := ParseISO(s)
	if !ok {
		return time.Time{}, fmt.Errorf("invalid time %q", s)
	}
	if naive {
		t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
	}
	return t, nil
}

// round2 rounds to two decimals, as the snapshot reports hours and minutes.
func round2(x float64) float64 { return roundTo(x, 2) }

func roundedPtr(x float64) *float64 { return &x }

// total adds a counter's values.
func total(m map[string]int) int {
	t := 0
	for _, n := range m {
		t += n
	}
	return t
}

// ---- source changes ----

// gitChangesCache is tests_inventory_git.json: the last change date of
// product modules at a checkout HEAD.
type gitChangesCache struct {
	Head    string            `json:"head"`
	Changes map[string]string `json:"changes"`
}

// sourceChanges returns, per test file, the date of the last change on
// HEAD to a directly imported product module ("" when none is known; no
// guess is made for external tools).
func sourceChanges(ctx context.Context, files []string) (map[string]string, error) {
	root := P.Checkout
	cfg := &P.Cfg.Tests
	modules := map[string]string{}
	for _, r := range cfg.SourceRoots {
		sources, err := globPaths(joinPath(root, r), "**/*.py")
		if err != nil {
			return nil, err
		}
		for _, source := range sources {
			for _, importRoot := range cfg.PythonImportRoots {
				rel, ok := relativeInside(source, joinPath(root, importRoot))
				if !ok {
					continue
				}
				dir, name := parentDir(rel), pathStem(rel)
				if dir != "." && dir != "" {
					name = strings.ReplaceAll(dir, "/", ".") + "." + name
				}
				fromRoot, _ := relativeInside(source, root)
				modules[strings.TrimSuffix(name, ".__init__")] = fromRoot
				break
			}
		}
	}
	dependencies := map[string][]string{}
	wanted := map[string]bool{}
	for _, file := range files {
		data, err := os.ReadFile(joinPath(root, file))
		if err != nil {
			continue
		}
		imported, ok := pythonImports(data)
		if !ok {
			continue
		}
		deps := []string{}
		for _, name := range imported {
			if m, ok := modules[name]; ok {
				deps = append(deps, m)
				wanted[m] = true
			}
		}
		dependencies[file] = deps
	}
	recent := map[string]string{}
	if len(wanted) > 0 {
		head, err := checkoutGit(ctx, "rev-parse", "HEAD")
		if err != nil {
			return nil, err
		}
		sha := strings.TrimSpace(head)
		path := filepath.Join(P.Data, "tests_inventory_git.json")
		var saved gitChangesCache
		if err := state.ReadJSON(path, &saved); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		covered := saved.Head == sha
		for w := range wanted {
			if _, ok := saved.Changes[w]; !ok {
				covered = false
			}
		}
		if covered {
			recent = saved.Changes
		} else {
			log, err := checkoutGit(ctx, append([]string{"log", "--format=@%as", "--name-only", "HEAD", "--"}, cfg.SourceRoots...)...)
			if err != nil {
				return nil, err
			}
			date := ""
			for _, line := range splitLines(log) {
				if d, ok := strings.CutPrefix(line, "@"); ok {
					date = d
				} else if _, seen := recent[line]; wanted[line] && !seen {
					recent[line] = date
				}
			}
			changes := map[string]string{}
			for w := range wanted {
				changes[w] = recent[w]
			}
			if err := saveCompactJSON(path, gitChangesCache{sha, changes}); err != nil {
				return nil, err
			}
		}
	}
	result := map[string]string{}
	for file, deps := range dependencies {
		best := ""
		for _, d := range deps {
			best = max(best, recent[d])
		}
		result[file] = best
	}
	return result, nil
}

// ---- jobs ----

// jobObservation is a job of a run attempt with its run's context.
type jobObservation struct {
	actionsJob
	runAt    string // the run's created_at
	attempt  int
	sha      string
	pr       int
	stage    string
	workflow string
}

// compareObservations orders jobs by start (or run creation), attempt and ID.
func compareObservations(a, b *jobObservation) int {
	return cmp.Or(cmp.Compare(cmp.Or(a.StartedAt, a.runAt), cmp.Or(b.StartedAt, b.runAt)),
		cmp.Compare(a.attempt, b.attempt), cmp.Compare(a.ID, b.ID))
}

// runnerSpan is a job's runner start and end, if known.
func (j *actionsJob) runnerSpan() (start, end time.Time, ok bool, err error) {
	if j.RunnerName == "" || j.StartedAt == "" || j.CompletedAt == "" {
		return start, end, false, nil
	}
	if start, err = parseTimestamp(j.StartedAt); err == nil {
		end, err = parseTimestamp(j.CompletedAt)
	}
	return start, end, err == nil && !end.Before(start), err
}

type jobAnnotation struct {
	Level   string `json:"annotation_level"`
	Message string `json:"message"`
}

// annotations returns a failed job's cached (or, with fetch, fetched)
// failure annotation messages.
func annotations(ctx context.Context, job *actionsJob, fetch bool) ([]string, error) {
	ident := job.CheckRunURL[strings.LastIndex(job.CheckRunURL, "/")+1:]
	if _, err := strconv.ParseUint(ident, 10, 64); err != nil {
		return nil, nil
	}
	path := filepath.Join(testsAnnotationDir(), ident+".json")
	var notes []string
	if ok, err := readCached(path, &notes); ok || err != nil || !fetch {
		return notes, err
	}
	rows, err := ghRepoList[jobAnnotation](ctx, "check-runs/"+ident+"/annotations", "")
	if err != nil {
		return nil, ctx.Err() // unavailable annotations are not an error
	}
	notes = []string{}
	for _, a := range rows {
		if a.Level == "failure" {
			notes = append(notes, a.Message)
		}
	}
	return notes, saveCompactJSON(path, notes)
}

// outcomeBucket folds a conclusion into an outcome bucket.
func outcomeBucket(conclusion string) string {
	switch conclusion {
	case "success", "cancelled", "skipped":
		return conclusion
	case "failure", "timed_out", "startup_failure", "action_required", "stale":
		return "failure"
	}
	return "other"
}

type familyKey struct{ stage, workflow, name string }

type sameSHAKey struct{ workflow, stage, name, sha string }

type samePRKey struct {
	workflow, stage, name string
	pr                    int
}

// jobsSummary rolls the activity's job attempts up into check families.
func (tp *testsPolicy) jobsSummary(ctx context.Context, activity activitySnapshot, fetchAnnotations bool) ([]checkFamily, jobStats, error) {
	var stats jobStats
	var observations []*jobObservation
	families := map[familyKey][][]*jobObservation{} // jobs per run attempt
	var order []familyKey
	add := func(k familyKey, jobs []*jobObservation) {
		if _, ok := families[k]; !ok {
			order = append(order, k)
		}
		families[k] = append(families[k], jobs)
	}
	for i := range activity.Runs {
		run := &activity.Runs[i]
		workflow := run.workflow()
		stage := tp.stage(workflow, run.Event, run.HeadBranch)
		stats.Records++
		if run.Status != "completed" {
			stats.Pending++
		}
		if run.Conclusion == "skipped" {
			add(familyKey{stage, workflow, "Whole workflow skipped"}, nil)
			stats.WorkflowSkips++
		} else if run.Status == "completed" && len(run.Attempts) == 0 {
			stats.Missing++
		}
		for _, attempt := range slices.Sorted(maps.Keys(run.Attempts)) {
			grouped := map[string][]*jobObservation{}
			var names []string
			for _, job := range run.Attempts[attempt] {
				o := &jobObservation{actionsJob: job, runAt: run.CreatedAt, attempt: attempt, sha: run.HeadSHA,
					pr: run.prNumber(), stage: stage, workflow: workflow}
				observations = append(observations, o)
				family := jobFamily(job.Name)
				if _, ok := grouped[family]; !ok {
					names = append(names, family)
				}
				grouped[family] = append(grouped[family], o)
			}
			for _, name := range names {
				add(familyKey{stage, workflow, name}, grouped[name])
			}
		}
	}

	var failed []*jobObservation
	for _, o := range observations {
		if outcomeBucket(o.Conclusion) == "failure" {
			failed = append(failed, o)
		}
	}
	notes := map[int64][]string{}
	var mu sync.Mutex
	if err := parallel(len(failed), 3, func(i int) error {
		n, err := annotations(ctx, &failed[i].actionsJob, fetchAnnotations)
		mu.Lock()
		notes[failed[i].ID] = n
		mu.Unlock()
		return err
	}); err != nil {
		return nil, stats, err
	}

	bySHA := map[sameSHAKey][]*jobObservation{}
	byPR := map[samePRKey][]*jobObservation{}
	for _, o := range observations {
		k := sameSHAKey{o.workflow, o.stage, o.Name, o.sha}
		bySHA[k] = append(bySHA[k], o)
		if o.pr != 0 && o.stage == "ready" {
			k := samePRKey{o.workflow, o.stage, o.Name, o.pr}
			byPR[k] = append(byPR[k], o)
		}
	}
	gates := P.Cfg.Landing.AggregateChecks
	classify := func(job *jobObservation) string {
		jobNotes := notes[job.ID]
		switch job.Conclusion {
		case "timed_out", "startup_failure", "stale":
			return "infra"
		}
		for _, n := range jobNotes {
			if infraFailureRe.MatchString(n) || environmentFailureRe.MatchString(n) {
				return "infra"
			}
		}
		if slices.Contains(gates, job.Name) {
			return "summary"
		}
		var later []*jobObservation
		for _, o := range bySHA[sameSHAKey{job.workflow, job.stage, job.Name, job.sha}] {
			if compareObservations(o, job) > 0 {
				later = append(later, o)
			}
		}
		if slices.ContainsFunc(later, func(o *jobObservation) bool { return o.Conclusion == "success" }) {
			return "flaky"
		}
		signature := map[string]bool{}
		for _, n := range jobNotes {
			if !exitCodeNoteRe.MatchString(n) {
				signature[n] = true
			}
		}
		for _, o := range later {
			if slices.ContainsFunc(notes[o.ID], func(n string) bool { return signature[n] }) {
				return "real"
			}
		}
		if job.stage == "ready" && job.pr != 0 {
			for _, o := range byPR[samePRKey{job.workflow, job.stage, job.Name, job.pr}] {
				if compareObservations(o, job) > 0 && o.Conclusion == "success" && o.sha != job.sha {
					return "real"
				}
			}
		}
		return "unknown"
	}
	classifications := map[int64]string{}
	for _, o := range failed {
		classifications[o.ID] = classify(o)
	}

	slices.SortStableFunc(order, func(a, b familyKey) int {
		return cmp.Or(cmp.Compare(a.stage, b.stage), cmp.Compare(a.workflow, b.workflow), cmp.Compare(a.name, b.name))
	})
	activityDays := P.Cfg.Tests.ActivityDays
	rows := []checkFamily{}
	for _, k := range order {
		runs := families[k]
		row := checkFamily{Stage: k.stage, Workflow: k.workflow, Name: k.name, Outcomes: map[string]int{},
			Signals: map[string]int{}, Attempts: len(runs)}
		var wall, runner []float64
		for _, jobs := range runs {
			states := map[string]bool{}
			for _, j := range jobs {
				states[outcomeBucket(j.Conclusion)] = true
			}
			if len(states) == 0 {
				states["skipped"] = true
			}
			for _, s := range []string{"failure", "cancelled", "success", "other", "skipped"} {
				if states[s] {
					row.Outcomes[s]++
					break
				}
			}
			var lo, hi time.Time
			var minutes float64
			spans := 0
			for _, j := range jobs {
				start, end, ok, err := j.runnerSpan()
				if err != nil {
					return nil, stats, fmt.Errorf("job %d: %w", j.ID, err)
				}
				if !ok {
					continue
				}
				if spans == 0 || start.Before(lo) {
					lo = start
				}
				if spans == 0 || end.After(hi) {
					hi = end
				}
				minutes += end.Sub(start).Minutes()
				spans++
			}
			if spans > 0 {
				wall = append(wall, hi.Sub(lo).Minutes())
				runner = append(runner, minutes)
			}
			for _, j := range jobs {
				if c, ok := classifications[j.ID]; ok {
					row.Signals[c]++
				}
			}
		}
		if k.name == "Whole workflow skipped" {
			row.Why = "The run was skipped without allocating a runner; individual job outcomes were not requested."
		} else {
			row.Why = tp.jobPurpose(k.workflow, k.name)
		}
		if len(wall) > 0 {
			row.Wall = roundedPtr(round2(Median(wall)))
		}
		if len(runner) > 0 {
			row.Minutes = roundedPtr(round2(Median(runner)))
		}
		row.Allocated = len(runner)
		row.Hours = round2(sumFloats(runner) / 60)
		row.PerDay = round2(float64(len(runner)) / activityDays)
		rows = append(rows, row)
	}
	return rows, stats, nil
}

// tierInfo is a test file's entry in the tiers command's output.
type tierInfo struct {
	Tier     string `json:"tier"`
	Portable bool   `json:"portable"`
}

// testTiers runs tests.tiers_command with the sorted file list.
func testTiers(ctx context.Context, files []string) (map[string]tierInfo, error) {
	command := P.Expand(P.Cfg.Tests.TiersCommand, nil)
	tiers := map[string]tierInfo{}
	if len(command) == 0 {
		return tiers, nil
	}
	input, err := json.Marshal(slices.Sorted(slices.Values(files)))
	if err != nil {
		return nil, err
	}
	r, err := runCaptureIn(ctx, command, CmdOpts{Dir: P.Checkout, Input: string(input), Timeout: 180 * time.Second})
	if err == nil {
		err = checkExit(r)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(r.Stdout), &tiers); err != nil {
		return nil, fmt.Errorf("tests.tiers_command output: %w", err)
	}
	return tiers, nil
}

// ---- tests ----

// caseObservation is a test case outcome in a report.
type caseObservation struct {
	report *junitReport
	junitCase
}

type testKey struct{ file, name string }

type laneKey struct{ source, lane, stage string }

// orderedSet is an insertion-ordered set.
type orderedSet[T comparable] struct {
	items []T
	seen  map[T]bool
}

func (s *orderedSet[T]) add(v T) {
	if s.seen == nil {
		s.seen = map[T]bool{}
	}
	if !s.seen[v] {
		s.seen[v] = true
		s.items = append(s.items, v)
	}
}

// classifyFailure is the signal of a failed observation given the ones
// after it on the same source, lane and stage.
func classifyFailure(o caseObservation, later []caseObservation) (signal string, fixedPR int) {
	if o.Infra {
		return "infra", 0
	}
	r := o.report
	var sameSHA []caseObservation
	for _, l := range later {
		if r.SHA != "" && l.report.SHA == r.SHA {
			sameSHA = append(sameSHA, l)
		}
	}
	if slices.ContainsFunc(sameSHA, func(l caseObservation) bool { return l.Outcome == "pass" }) {
		return "flaky", 0
	}
	if r.PR != 0 && (r.Stage == "ready" || r.Stage == "local") && r.SHA != "" &&
		slices.ContainsFunc(later, func(l caseObservation) bool {
			return l.report.PR == r.PR && l.report.SHA != "" && l.report.SHA != r.SHA && l.Outcome == "pass"
		}) {
		return "real", r.PR
	}
	if o.Fingerprint != "" && slices.ContainsFunc(sameSHA, func(l caseObservation) bool {
		return l.Outcome == "fail" && l.Fingerprint == o.Fingerprint && !l.Infra
	}) {
		return "persistent", 0
	}
	return "unknown", 0
}

// summarizeTest builds a test's row from its observations (in time order).
func summarizeTest(key testKey, observations []caseObservation) *testRow {
	row := &testRow{File: key.file, Name: key.name, Outcomes: map[string]int{}, Signals: map[string]int{},
		Lanes: map[string]int{}, Runs: len(observations), PRIDs: []int{}, Overlap: []string{}}
	var prs orderedSet[int]
	var nightly orderedSet[string]
	premergeLanes := map[string]float64{}
	for i, o := range observations {
		r := o.report
		row.Outcomes[o.Outcome]++
		row.times = append(row.times, o.Seconds)
		row.reportIDs = append(row.reportIDs, r.ID)
		lane := r.Lane
		if r.Stage == "local" {
			lane = r.Source + " · " + r.Lane
		}
		if o.Outcome != "skip" {
			row.Lanes[lane]++
		}
		if o.Outcome == "pass" && r.Stage == "nightly" {
			nightly.add(lane)
		}
		if o.Outcome == "pass" && (r.Stage == "ready" || r.Stage == "queue") {
			premergeLanes[lane] += o.Seconds
		}
		if o.Outcome != "fail" {
			continue
		}
		var later []caseObservation
		for _, l := range observations[i+1:] {
			if (laneKey{l.report.Source, l.report.Lane, l.report.Stage} == laneKey{r.Source, r.Lane, r.Stage}) && l.report.ID != r.ID {
				later = append(later, l)
			}
		}
		signal, pr := classifyFailure(o, later)
		row.Signals[signal]++
		if pr != 0 {
			prs.add(pr)
		}
	}
	premerge := 0.0
	for _, lane := range nightly.items {
		premerge += premergeLanes[lane]
	}
	row.Seconds = round2(sumFloats(row.times))
	row.Median = roundTo(Median(row.times), 3)
	row.PRs = len(prs.items)
	row.PRIDs = append(row.PRIDs, slices.Sorted(slices.Values(prs.items))...)
	row.Premerge = round2(premerge)
	row.Overlap = append(row.Overlap, slices.Sorted(slices.Values(nightly.items))...)
	return row
}

// rollupTests totals a group of tests.
func rollupTests(items []*testRow) rollup {
	r := rollup{Tests: len(items), Outcomes: map[string]int{}, Signals: map[string]int{}, Lanes: map[string]int{}}
	durations := map[string]float64{} // per report
	prs := map[int]bool{}
	premerge := 0.0
	for _, item := range items {
		for k, n := range item.Outcomes {
			r.Outcomes[k] += n
		}
		for k, n := range item.Signals {
			r.Signals[k] += n
		}
		for k, n := range item.Lanes {
			r.Lanes[k] += n
		}
		for i, id := range item.reportIDs {
			durations[id] += item.times[i]
		}
		for _, pr := range item.PRIDs {
			prs[pr] = true
		}
		premerge += item.Premerge
	}
	values := slices.Collect(maps.Values(durations))
	r.Runs, r.Reports, r.PRs = total(r.Outcomes), len(durations), len(prs)
	r.Seconds = round2(sumFloats(values))
	if len(values) > 0 {
		r.Median = roundTo(Median(values), 3)
	}
	r.Premerge = round2(premerge)
	return r
}

// evidenceSummary classifies the per-test JUnit observations.
func (tp *testsPolicy) evidenceSummary(ctx context.Context, reports reportsSnapshot, runs []actionsRun) (testEvidence, error) {
	// The PRs whose head each SHA was, to attribute local reports.
	window := map[string]*orderedSet[int]{}
	addPR := func(sha string, pr int) {
		if window[sha] == nil {
			window[sha] = &orderedSet[int]{}
		}
		window[sha].add(pr)
	}
	for i := range runs {
		if pr := runs[i].prNumber(); runs[i].Event == "pull_request" && pr != 0 {
			addPR(runs[i].HeadSHA, pr)
		}
	}
	for _, r := range reports.Reports {
		if r.Stage == "ready" && r.PR != 0 {
			addPR(r.SHA, r.PR)
		}
	}
	indexed := map[testKey][]caseObservation{}
	var keys []testKey
	for i := range reports.Reports {
		report := &reports.Reports[i]
		if candidates := window[report.SHA]; report.Stage == "local" && candidates != nil && len(candidates.items) == 1 {
			report.PR = candidates.items[0]
		}
		for _, c := range report.Tests {
			k := testKey{c.File, c.Name}
			if _, ok := indexed[k]; !ok {
				keys = append(keys, k)
			}
			indexed[k] = append(indexed[k], caseObservation{report, c})
		}
	}

	listed, err := checkoutGit(ctx, append([]string{"ls-files"}, P.Cfg.Tests.TestRoots...)...)
	if err != nil {
		return testEvidence{}, err
	}
	trackedSet := map[string]bool{}
	for _, file := range splitLines(listed) {
		if tp.testFile.MatchString(file) {
			trackedSet[file] = true
		}
	}
	tracked := slices.Sorted(maps.Keys(trackedSet))
	tierInput := maps.Clone(trackedSet)
	for _, k := range keys {
		tierInput[k.file] = true
	}
	tiers, err := testTiers(ctx, slices.Collect(maps.Keys(tierInput)))
	if err != nil {
		return testEvidence{}, err
	}
	tier := func(file string) string { return cmp.Or(tiers[file].Tier, "unclassified") }
	changes, err := sourceChanges(ctx, tracked)
	if err != nil {
		return testEvidence{}, err
	}

	type group struct {
		names []string
		items map[string][]*testRow
	}
	newGroup := func() *group { return &group{items: map[string][]*testRow{}} }
	addTo := func(g *group, name string, row *testRow) {
		if _, ok := g.items[name]; !ok {
			g.names = append(g.names, name)
		}
		g.items[name] = append(g.items[name], row)
	}
	byFile, byArea, byTier := newGroup(), newGroup(), newGroup()
	for _, k := range keys {
		observations := indexed[k]
		slices.SortStableFunc(observations, func(a, b caseObservation) int {
			return cmp.Or(cmp.Compare(a.report.At, b.report.At), cmp.Compare(a.report.ID, b.report.ID))
		})
		row := summarizeTest(k, observations)
		row.Area, row.Changed = tp.area(k.file), changes[k.file]
		addTo(byFile, k.file, row)
		addTo(byArea, row.Area, row)
		addTo(byTier, tier(k.file), row)
	}

	files := []fileRow{}
	var all []*testRow
	for _, name := range byFile.names {
		files = append(files, fileRow{Name: name, Area: tp.area(name), Tier: tier(name), Changed: changes[name],
			Portable: tiers[name].Portable, rollup: rollupTests(byFile.items[name])})
		all = append(all, byFile.items[name]...)
	}
	tests := slices.Clone(all)
	if tests == nil {
		tests = []*testRow{}
	}
	slices.SortStableFunc(files, func(a, b fileRow) int { return cmp.Compare(b.Seconds, a.Seconds) })
	slices.SortStableFunc(tests, func(a, b *testRow) int {
		return cmp.Or(cmp.Compare(b.Seconds, a.Seconds), cmp.Compare(a.File, b.File), cmp.Compare(a.Name, b.Name))
	})
	groups := func(g *group, label func(string) string) []groupRow {
		out := []groupRow{}
		for _, name := range slices.Sorted(slices.Values(g.names)) {
			n := 0
			for _, file := range tracked {
				if label(file) == name {
					n++
				}
			}
			out = append(out, groupRow{Name: name, Files: n, rollup: rollupTests(g.items[name])})
		}
		return out
	}
	sources := reports.Sources
	if sources == nil {
		sources = []reportSource{}
	}
	return testEvidence{
		Sources: sources, From: reports.From, To: reports.To,
		Tests: tests, Files: files, TrackedFiles: len(tracked), Totals: rollupTests(all),
		Areas: groups(byArea, tp.area), Tiers: groups(byTier, tier),
	}, nil
}

// expensiveNoFailures reports a family with at least two runner hours over
// five allocations and no failures.
func (f *checkFamily) expensiveNoFailures() bool {
	return f.Hours >= 2 && f.Allocated >= 5 && f.Outcomes["failure"] == 0
}

// mostlyFlaky reports a family most of whose classified failures are flaky.
func (f *checkFamily) mostlyFlaky() bool {
	flaky := f.Signals["flaky"]
	return flaky >= 2 && float64(flaky) > float64(total(f.Signals))/2
}

// recommendations suggests expensive, flaky and movable checks.
func (tp *testsPolicy) recommendations(rows []checkFamily, evidence testEvidence) suggestions {
	release, nightly := tp.cfg.ReleaseWorkflows, tp.cfg.NightlyWorkflows
	s := suggestions{Expensive: []checkFamily{}, Flaky: []checkFamily{}, Move: []*testRow{}}
	for _, row := range rows {
		if row.expensiveNoFailures() && row.Stage != "release" && row.Stage != "nightly" &&
			!slices.Contains(release, row.Workflow) && !(slices.Contains(nightly, row.Workflow) && row.Stage == "main") &&
			!strings.HasPrefix(row.Name, "install /") && !strings.HasPrefix(row.Name, "install-lab /") {
			s.Expensive = append(s.Expensive, row)
		}
		if row.mostlyFlaky() {
			s.Flaky = append(s.Flaky, row)
		}
	}
	for _, t := range evidence.Tests {
		if t.Premerge != 0 && t.Outcomes["pass"] >= 15 && t.Outcomes["fail"] == 0 {
			s.Move = append(s.Move, t)
		}
	}
	slices.SortStableFunc(s.Expensive, func(a, b checkFamily) int { return cmp.Compare(b.Hours, a.Hours) })
	slices.SortStableFunc(s.Flaky, func(a, b checkFamily) int { return cmp.Compare(b.Signals["flaky"], a.Signals["flaky"]) })
	slices.SortStableFunc(s.Move, func(a, b *testRow) int { return cmp.Compare(b.Premerge, a.Premerge) })
	s.Expensive, s.Flaky, s.Move = s.Expensive[:min(5, len(s.Expensive))], s.Flaky[:min(5, len(s.Flaky))], s.Move[:min(20, len(s.Move))]
	premerge := 0.0
	for _, t := range s.Move {
		premerge += t.Premerge
	}
	s.MoveHours = roundTo(premerge/3600, 3)
	return s
}

// localJobs summarizes certification layers from local hosts.
func localJobs(reports reportsSnapshot) []checkFamily {
	activityDays := P.Cfg.Tests.ActivityDays
	start := float64(app.Clock.Now().Add(-days(activityDays)).UnixMicro()) / 1e6
	outcomes := map[string]map[string]int{}
	durations := map[string][]float64{}
	for _, s := range reports.Sources {
		for _, layer := range s.Layers {
			if layer.At < start {
				continue
			}
			if outcomes[layer.Name] == nil {
				outcomes[layer.Name] = map[string]int{}
			}
			outcomes[layer.Name][layer.State]++
			if layer.Seconds != nil {
				durations[layer.Name] = append(durations[layer.Name], *layer.Seconds/60)
			}
		}
	}
	rows := []checkFamily{}
	for _, name := range slices.Sorted(maps.Keys(outcomes)) {
		counts, times := outcomes[name], durations[name]
		n := total(counts)
		row := checkFamily{
			Stage: "local", Workflow: "Certification", Name: name,
			Why:      fmt.Sprintf("Checks the matching PR head on an owned machine. Duration known for %d of %d retained outcomes.", len(times), n),
			Outcomes: counts, Signals: map[string]int{}, Allocated: n, PerDay: round2(float64(n) / activityDays),
		}
		if failures := counts["failure"]; failures != 0 {
			row.Signals["unknown"] = failures
		}
		if len(times) > 0 {
			row.Wall = roundedPtr(round2(Median(times)))
			row.Minutes = row.Wall
			row.Hours = round2(sumFloats(times) / 60)
		}
		rows = append(rows, row)
	}
	return rows
}

// buildTestsSnapshot writes the dashboard snapshot.
func buildTestsSnapshot(ctx context.Context, fetchAnnotations bool) (testsSnapshot, error) {
	tp, err := newTestsPolicy(P)
	if err != nil {
		return testsSnapshot{}, err
	}
	activity, err := readActivity()
	if err != nil {
		return testsSnapshot{}, err
	}
	reports, err := readReports()
	if err != nil {
		return testsSnapshot{}, err
	}
	rows, stats, err := tp.jobsSummary(ctx, activity, fetchAnnotations)
	if err != nil {
		return testsSnapshot{}, err
	}
	evidence, err := tp.evidenceSummary(ctx, reports, activity.Runs)
	if err != nil {
		return testsSnapshot{}, err
	}
	policy, err := tp.workflowPolicies()
	if err != nil {
		return testsSnapshot{}, err
	}
	head, err := checkoutGit(ctx, "rev-parse", "--short", "HEAD")
	if err != nil {
		return testsSnapshot{}, err
	}
	mainHours := 0.0
	for _, r := range rows {
		if r.Stage == "main" && slices.Contains(tp.cfg.NightlyWorkflows, r.Workflow) {
			mainHours += r.Hours
		}
	}
	snapshot := testsSnapshot{
		Policy:                policy,
		Head:                  strings.TrimSpace(head),
		ActivityAt:            activity.CollectedAt,
		Partial:               activity.Partial || len(activity.Errors) > 0,
		Stats:                 stats,
		Jobs:                  append(slices.Clone(rows), localJobs(reports)...),
		JobErrors:             len(activity.Errors),
		HistoricalMainOSHours: round2(mainHours),
		Evidence:              evidence,
		Suggestions:           tp.recommendations(rows, evidence),
	}
	return snapshot, saveCompactJSON(testsInventoryCache(), snapshot)
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("tests_inventory_git.json", "tests_inventory_annotations/*.json")
