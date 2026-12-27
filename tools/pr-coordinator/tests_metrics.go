package prcoord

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
	"runtime"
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
	if len(modules) == 0 {
		return map[string]string{}, nil
	}
	dependencies := map[string][]string{}
	wanted := map[string]bool{}
	if len(files) > 0 {
		fileDeps := make([][]string, len(files))
		fileOK := make([]bool, len(files))
		workers := min(max(1, runtime.GOMAXPROCS(0)), len(files))
		_ = parallel(len(files), workers, func(i int) error {
			data, err := os.ReadFile(joinPath(root, files[i]))
			if err != nil {
				return nil
			}
			imported, ok := pythonImports(data)
			if !ok {
				return nil
			}
			deps := []string{}
			for _, name := range imported {
				if m, ok := modules[name]; ok {
					deps = append(deps, m)
				}
			}
			fileDeps[i] = deps
			fileOK[i] = true
			return nil
		})
		for i, file := range files {
			if !fileOK[i] {
				continue
			}
			deps := fileDeps[i]
			for _, m := range deps {
				wanted[m] = true
			}
			dependencies[file] = deps
		}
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
	return notes, saveCacheJSON(path, notes)
}

type familyKey struct{ stage, workflow, name string }

type sameSHAKey struct{ workflow, stage, name, sha string }

type samePRKey struct {
	workflow, stage, name string
	pr                    int
}

const (
	bucketFailure = iota
	bucketCancelled
	bucketSuccess
	bucketOther
	bucketSkipped
)

var bucketNames = [5]string{"failure", "cancelled", "success", "other", "skipped"}

func outcomeBucketIndex(conclusion string) int {
	switch conclusion {
	case "success":
		return bucketSuccess
	case "cancelled":
		return bucketCancelled
	case "skipped":
		return bucketSkipped
	case "failure", "timed_out", "startup_failure", "action_required", "stale":
		return bucketFailure
	}
	return bucketOther
}

type obsOrder struct {
	at      string
	attempt int
	id      int64
}

func compareObsOrder(a, b obsOrder) int {
	return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.attempt, b.attempt), cmp.Compare(a.id, b.id))
}

type prSuccess struct {
	order obsOrder
	sha   string
}

// top2PRSuccess keeps the two latest passing observations with distinct SHAs
// for a (workflow, stage, jobName, pr) key, which is sufficient to answer
// whether any later success on the same PR had a different SHA.
type top2PRSuccess struct {
	has1, has2 bool
	s1, s2     prSuccess
}

func (t *top2PRSuccess) add(order obsOrder, sha string) {
	if !t.has1 {
		t.has1, t.s1 = true, prSuccess{order, sha}
		return
	}
	if t.s1.sha == sha {
		if compareObsOrder(order, t.s1.order) > 0 {
			t.s1.order = order
		}
		return
	}
	if compareObsOrder(order, t.s1.order) > 0 {
		t.has2, t.s2 = true, t.s1
		t.s1 = prSuccess{order, sha}
		return
	}
	if !t.has2 || compareObsOrder(order, t.s2.order) > 0 {
		t.has2, t.s2 = true, prSuccess{order, sha}
	}
}

func (t *top2PRSuccess) hasLaterOtherSHA(order obsOrder, sha string) bool {
	if t.has1 && t.s1.sha != sha && compareObsOrder(t.s1.order, order) > 0 {
		return true
	}
	if t.has2 && t.s2.sha != sha && compareObsOrder(t.s2.order, order) > 0 {
		return true
	}
	return false
}

type familyAccum struct {
	outcomes [5]int
	signals  map[string]int
	attempts int
	wall     []float64
	runner   []float64
}

type failedJobObs struct {
	id          int64
	name        string
	conclusion  string
	checkRunURL string
	order       obsOrder
	sha         string
	pr          int
	stage       string
	workflow    string
	family      familyKey
}

type attemptFamilyScratch struct {
	mask    uint8
	lo, hi  time.Time
	minutes float64
	spans   int
}

// jobsAccumulator summarizes streamed workflow runs without retaining all job
// observations in memory.
type jobsAccumulator struct {
	tp              *testsPolicy
	stats           jobStats
	families        map[familyKey]*familyAccum
	order           []familyKey
	maxSuccessBySHA map[sameSHAKey]obsOrder
	top2SuccessByPR map[samePRKey]top2PRSuccess
	failedBySHA     map[sameSHAKey][]*failedJobObs
	failed          []*failedJobObs
	prWindow        map[string]*orderedSet[int]
}

func newJobsAccumulator(tp *testsPolicy) *jobsAccumulator {
	return &jobsAccumulator{
		tp:              tp,
		families:        map[familyKey]*familyAccum{},
		maxSuccessBySHA: map[sameSHAKey]obsOrder{},
		top2SuccessByPR: map[samePRKey]top2PRSuccess{},
		failedBySHA:     map[sameSHAKey][]*failedJobObs{},
		prWindow:        map[string]*orderedSet[int]{},
	}
}

func (ja *jobsAccumulator) family(k familyKey) *familyAccum {
	f := ja.families[k]
	if f == nil {
		f = &familyAccum{}
		ja.families[k] = f
		ja.order = append(ja.order, k)
	}
	return f
}

func (ja *jobsAccumulator) addRun(run *actionsRun) error {
	workflow := run.workflow()
	stage := ja.tp.stage(workflow, run.Event, run.HeadBranch)
	pr := run.prNumber()
	if run.Event == "pull_request" && pr != 0 {
		s := ja.prWindow[run.HeadSHA]
		if s == nil {
			s = &orderedSet[int]{}
			ja.prWindow[run.HeadSHA] = s
		}
		s.add(pr)
	}
	ja.stats.Records++
	if run.Status != "completed" {
		ja.stats.Pending++
	}
	if run.Conclusion == "skipped" {
		f := ja.family(familyKey{stage, workflow, "Whole workflow skipped"})
		f.attempts++
		f.outcomes[bucketSkipped]++
		ja.stats.WorkflowSkips++
	} else if run.Status == "completed" && len(run.Attempts) == 0 {
		ja.stats.Missing++
	}
	if len(run.Attempts) == 0 {
		return nil
	}
	attemptKeys := make([]int, 0, len(run.Attempts))
	for a := range run.Attempts {
		attemptKeys = append(attemptKeys, a)
	}
	slices.Sort(attemptKeys)
	for _, attempt := range attemptKeys {
		jobs := run.Attempts[attempt]
		grouped := map[string]*attemptFamilyScratch{}
		var names []string
		for i := range jobs {
			job := &jobs[i]
			famName := jobFamily(job.Name)
			sc := grouped[famName]
			if sc == nil {
				sc = &attemptFamilyScratch{}
				grouped[famName] = sc
				names = append(names, famName)
			}
			bIdx := outcomeBucketIndex(job.Conclusion)
			sc.mask |= 1 << bIdx
			start, end, ok, err := job.runnerSpan()
			if err != nil {
				return fmt.Errorf("job %d: %w", job.ID, err)
			}
			if ok {
				if sc.spans == 0 || start.Before(sc.lo) {
					sc.lo = start
				}
				if sc.spans == 0 || end.After(sc.hi) {
					sc.hi = end
				}
				sc.minutes += end.Sub(start).Minutes()
				sc.spans++
			}
			ord := obsOrder{at: cmp.Or(job.StartedAt, run.CreatedAt), attempt: attempt, id: job.ID}
			if job.Conclusion == "success" {
				sk := sameSHAKey{workflow, stage, job.Name, run.HeadSHA}
				if prev, exists := ja.maxSuccessBySHA[sk]; !exists || compareObsOrder(ord, prev) > 0 {
					ja.maxSuccessBySHA[sk] = ord
				}
				if pr != 0 && stage == "ready" {
					pk := samePRKey{workflow, stage, job.Name, pr}
					t2 := ja.top2SuccessByPR[pk]
					t2.add(ord, run.HeadSHA)
					ja.top2SuccessByPR[pk] = t2
				}
			} else if bIdx == bucketFailure {
				fo := &failedJobObs{
					id:          job.ID,
					name:        job.Name,
					conclusion:  job.Conclusion,
					checkRunURL: job.CheckRunURL,
					order:       ord,
					sha:         run.HeadSHA,
					pr:          pr,
					stage:       stage,
					workflow:    workflow,
					family:      familyKey{stage, workflow, famName},
				}
				ja.failed = append(ja.failed, fo)
				sk := sameSHAKey{workflow, stage, job.Name, run.HeadSHA}
				ja.failedBySHA[sk] = append(ja.failedBySHA[sk], fo)
			}
		}
		for _, name := range names {
			sc := grouped[name]
			f := ja.family(familyKey{stage, workflow, name})
			f.attempts++
			if sc.mask == 0 {
				f.outcomes[bucketSkipped]++
			} else {
				for b := range 5 {
					if sc.mask&(1<<b) != 0 {
						f.outcomes[b]++
						break
					}
				}
			}
			if sc.spans > 0 {
				f.wall = append(f.wall, sc.hi.Sub(sc.lo).Minutes())
				f.runner = append(f.runner, sc.minutes)
			}
		}
	}
	return nil
}

func (ja *jobsAccumulator) finish(ctx context.Context, fetchAnnotations bool) ([]checkFamily, jobStats, error) {
	notes := map[int64][]string{}
	var mu sync.Mutex
	if err := parallel(len(ja.failed), 3, func(i int) error {
		fo := ja.failed[i]
		job := actionsJob{CheckRunURL: fo.checkRunURL}
		n, err := annotations(ctx, &job, fetchAnnotations)
		if len(n) > 0 {
			mu.Lock()
			notes[fo.id] = n
			mu.Unlock()
		}
		return err
	}); err != nil {
		return nil, ja.stats, err
	}

	gates := P.Cfg.Landing.AggregateChecks
	classify := func(fo *failedJobObs) string {
		jobNotes := notes[fo.id]
		switch fo.conclusion {
		case "timed_out", "startup_failure", "stale":
			return "infra"
		}
		for _, n := range jobNotes {
			if infraFailureRe.MatchString(n) || environmentFailureRe.MatchString(n) {
				return "infra"
			}
		}
		if slices.Contains(gates, fo.name) {
			return "summary"
		}
		sk := sameSHAKey{fo.workflow, fo.stage, fo.name, fo.sha}
		if maxSucc, ok := ja.maxSuccessBySHA[sk]; ok && compareObsOrder(maxSucc, fo.order) > 0 {
			return "flaky"
		}
		if len(jobNotes) > 0 {
			var signature map[string]bool
			for _, n := range jobNotes {
				if !exitCodeNoteRe.MatchString(n) {
					if signature == nil {
						signature = map[string]bool{}
					}
					signature[n] = true
				}
			}
			if len(signature) > 0 {
				for _, o := range ja.failedBySHA[sk] {
					if compareObsOrder(o.order, fo.order) > 0 && slices.ContainsFunc(notes[o.id], func(n string) bool { return signature[n] }) {
						return "real"
					}
				}
			}
		}
		if fo.stage == "ready" && fo.pr != 0 {
			if t2, ok := ja.top2SuccessByPR[samePRKey{fo.workflow, fo.stage, fo.name, fo.pr}]; ok && t2.hasLaterOtherSHA(fo.order, fo.sha) {
				return "real"
			}
		}
		return "unknown"
	}
	for _, fo := range ja.failed {
		c := classify(fo)
		f := ja.families[fo.family]
		if f.signals == nil {
			f.signals = map[string]int{}
		}
		f.signals[c]++
	}

	slices.SortStableFunc(ja.order, func(a, b familyKey) int {
		return cmp.Or(cmp.Compare(a.stage, b.stage), cmp.Compare(a.workflow, b.workflow), cmp.Compare(a.name, b.name))
	})
	activityDays := P.Cfg.Tests.ActivityDays
	rows := make([]checkFamily, 0, len(ja.order))
	for _, k := range ja.order {
		f := ja.families[k]
		outcomes := map[string]int{}
		for b, count := range f.outcomes {
			if count > 0 {
				outcomes[bucketNames[b]] = count
			}
		}
		signals := f.signals
		if signals == nil {
			signals = map[string]int{}
		}
		row := checkFamily{
			Stage: k.stage, Workflow: k.workflow, Name: k.name,
			Outcomes: outcomes, Signals: signals, Attempts: f.attempts,
		}
		if k.name == "Whole workflow skipped" {
			row.Why = "The run was skipped without allocating a runner; individual job outcomes were not requested."
		} else {
			row.Why = ja.tp.jobPurpose(k.workflow, k.name)
		}
		if len(f.wall) > 0 {
			row.Wall = roundedPtr(round2(medianInPlace(f.wall)))
		}
		if len(f.runner) > 0 {
			row.Hours = round2(sumFloats(f.runner) / 60)
			row.Minutes = roundedPtr(round2(medianInPlace(f.runner)))
		}
		row.Allocated = len(f.runner)
		row.PerDay = round2(float64(len(f.runner)) / activityDays)
		rows = append(rows, row)
	}
	return rows, ja.stats, nil
}

// jobsSummary rolls the activity's job attempts up into check families.
func (tp *testsPolicy) jobsSummary(ctx context.Context, activity activitySnapshot, fetchAnnotations bool) ([]checkFamily, jobStats, error) {
	ja := newJobsAccumulator(tp)
	for i := range activity.Runs {
		if err := ja.addRun(&activity.Runs[i]); err != nil {
			return nil, ja.stats, err
		}
	}
	return ja.finish(ctx, fetchAnnotations)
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

type evReportMeta struct {
	id        string
	source    string
	stage     string
	lane      string
	sha       string
	pr        int
	at        string
	laneKey   laneKey
	laneKeyID uint32
	repID     int
}

func evReportAfter(a, b *evReportMeta) bool {
	if a.id == b.id {
		return false
	}
	return a.at > b.at || (a.at == b.at && a.id > b.id)
}

type failCaseObs struct {
	repIdx      uint32
	infra       bool
	fingerprint string
}

type repDur struct {
	repID int
	sec   float64
}

const (
	sigInfra = iota
	sigFlaky
	sigReal
	sigPersistent
	sigUnknown
	sigCount
)

var signalNames = [sigCount]string{"infra", "flaky", "real", "persistent", "unknown"}

type testAccum struct {
	file          string
	name          string
	runs          int
	pass          int
	fail          int
	skip          int
	otherOutcomes map[string]int
	laneCounts    []int
	nightlyMask   uint64
	nightlyExtra  map[int]bool
	premerge      []float64
	times         []float64
	passReps      []uint32
	fails         []failCaseObs
	signals       [sigCount]int
}

func (t *testAccum) addLane(idx int) {
	if idx >= len(t.laneCounts) {
		n := make([]int, idx+1)
		copy(n, t.laneCounts)
		t.laneCounts = n
	}
	t.laneCounts[idx]++
}

func (t *testAccum) markNightly(idx int) {
	if idx < 64 {
		t.nightlyMask |= 1 << idx
		return
	}
	if t.nightlyExtra == nil {
		t.nightlyExtra = map[int]bool{}
	}
	t.nightlyExtra[idx] = true
}

func (t *testAccum) hasNightly(idx int) bool {
	if idx < 64 {
		return t.nightlyMask&(1<<idx) != 0
	}
	return t.nightlyExtra[idx]
}

func (t *testAccum) addPremerge(idx int, sec float64) {
	if idx >= len(t.premerge) {
		n := make([]float64, idx+1)
		copy(n, t.premerge)
		t.premerge = n
	}
	t.premerge[idx] += sec
}

type fileAccum struct {
	name      string
	tests     map[string]*testAccum
	testOrder []*testAccum
	rows      []*testRow
	repDurs   []repDur
	curRepIdx int
	curRepDur float64
}

// evidenceAccumulator ingests JUnit reports one at a time and keeps only the
// compact per-test and per-file statistics needed for testEvidence.
type evidenceAccumulator struct {
	window       map[string]*orderedSet[int]
	reports      []evReportMeta
	reportIDIdx  map[string]int
	lanes        []string
	laneToIdx    map[string]int
	laneKeyToIdx map[laneKey]uint32
	files        map[string]*fileAccum
	fileOrder    []*fileAccum
	tests        []*testAccum
}

func newEvidenceAccumulator(prWindow map[string]*orderedSet[int]) *evidenceAccumulator {
	w := prWindow
	if w == nil {
		w = map[string]*orderedSet[int]{}
	}
	return &evidenceAccumulator{
		window:       w,
		reportIDIdx:  map[string]int{},
		laneToIdx:    map[string]int{},
		laneKeyToIdx: map[laneKey]uint32{},
		files:        map[string]*fileAccum{},
	}
}

func (ea *evidenceAccumulator) addPR(sha string, pr int) {
	s := ea.window[sha]
	if s == nil {
		s = &orderedSet[int]{}
		ea.window[sha] = s
	}
	s.add(pr)
}

func (ea *evidenceAccumulator) laneIndex(name string) int {
	if idx, ok := ea.laneToIdx[name]; ok {
		return idx
	}
	idx := len(ea.lanes)
	ea.lanes = append(ea.lanes, name)
	ea.laneToIdx[name] = idx
	return idx
}

func (ea *evidenceAccumulator) getFile(name string) *fileAccum {
	fa := ea.files[name]
	if fa == nil {
		fa = &fileAccum{
			name:      name,
			tests:     map[string]*testAccum{},
			curRepIdx: -1,
		}
		ea.files[name] = fa
		ea.fileOrder = append(ea.fileOrder, fa)
	}
	return fa
}

func (ea *evidenceAccumulator) addReport(meta junitReportMeta, cases []junitCase) {
	if meta.Stage == "ready" && meta.PR != 0 {
		ea.addPR(meta.SHA, meta.PR)
	}
	repID, ok := ea.reportIDIdx[meta.ID]
	if !ok {
		repID = len(ea.reportIDIdx)
		ea.reportIDIdx[meta.ID] = repID
	}
	lk := laneKey{meta.Source, meta.Lane, meta.Stage}
	lkID, ok := ea.laneKeyToIdx[lk]
	if !ok {
		lkID = uint32(len(ea.laneKeyToIdx))
		ea.laneKeyToIdx[lk] = lkID
	}
	repIdx := uint32(len(ea.reports))
	ea.reports = append(ea.reports, evReportMeta{
		id:        meta.ID,
		source:    meta.Source,
		stage:     meta.Stage,
		lane:      meta.Lane,
		sha:       meta.SHA,
		pr:        meta.PR,
		at:        meta.At,
		laneKey:   lk,
		laneKeyID: lkID,
		repID:     repID,
	})
	lane := meta.Lane
	if meta.Stage == "local" {
		lane = meta.Source + " · " + meta.Lane
	}
	laneIdx := ea.laneIndex(lane)
	isNightly := meta.Stage == "nightly"
	isPremerge := meta.Stage == "ready" || meta.Stage == "queue"

	var touched []*fileAccum
	var lastFile string
	var lastFA *fileAccum
	for i := range cases {
		c := &cases[i]
		var fa *fileAccum
		if c.File == lastFile && lastFA != nil {
			fa = lastFA
		} else {
			fa = ea.getFile(c.File)
			lastFile, lastFA = c.File, fa
		}
		if fa.curRepIdx != int(repIdx) {
			fa.curRepIdx = int(repIdx)
			fa.curRepDur = 0
			touched = append(touched, fa)
		}
		fa.curRepDur += c.Seconds

		ta := fa.tests[c.Name]
		if ta == nil {
			ta = &testAccum{file: c.File, name: c.Name}
			fa.tests[c.Name] = ta
			fa.testOrder = append(fa.testOrder, ta)
			ea.tests = append(ea.tests, ta)
		}
		ta.runs++
		ta.times = append(ta.times, c.Seconds)
		switch c.Outcome {
		case "pass":
			ta.pass++
			ta.passReps = append(ta.passReps, repIdx)
			ta.addLane(laneIdx)
			if isNightly {
				ta.markNightly(laneIdx)
			}
			if isPremerge {
				ta.addPremerge(laneIdx, c.Seconds)
			}
		case "fail":
			ta.fail++
			ta.addLane(laneIdx)
			ta.fails = append(ta.fails, failCaseObs{repIdx: repIdx, infra: c.Infra, fingerprint: c.Fingerprint})
		case "skip":
			ta.skip++
		default:
			if ta.otherOutcomes == nil {
				ta.otherOutcomes = map[string]int{}
			}
			ta.otherOutcomes[c.Outcome]++
			ta.addLane(laneIdx)
		}
	}
	for _, fa := range touched {
		fa.repDurs = append(fa.repDurs, repDur{repID: repID, sec: fa.curRepDur})
	}
}

type failLaneSHAKey struct {
	laneKeyID uint32
	sha       string
}

type failLanePRKey struct {
	laneKeyID uint32
	pr        int
}

type failLaneSHAFPKey struct {
	laneKeyID   uint32
	sha         string
	fingerprint string
}

// topTwoPass stores the latest pass report and the latest pass report with a
// distinct SHA for a (laneKey, pr) pair.
type topTwoPass struct {
	top1, top2 uint32
	has1, has2 bool
}

// failClassifyScratch reuses lookup maps across tests in finish() so failure
// classification runs in O(P + F) without per-test map allocations.
type failClassifyScratch struct {
	maxPassByLaneSHA   map[failLaneSHAKey]uint32
	topPassByLanePR    map[failLanePRKey]topTwoPass
	maxFailByLaneSHAFP map[failLaneSHAFPKey]uint32
	prSeen             map[int]bool
}

func newFailClassifyScratch() failClassifyScratch {
	return failClassifyScratch{
		maxPassByLaneSHA:   map[failLaneSHAKey]uint32{},
		topPassByLanePR:    map[failLanePRKey]topTwoPass{},
		maxFailByLaneSHAFP: map[failLaneSHAFPKey]uint32{},
		prSeen:             map[int]bool{},
	}
}

func (ea *evidenceAccumulator) classifyFailDirect(ta *testAccum, f failCaseObs) (sigIdx int, fixedPR int) {
	if f.infra {
		return sigInfra, 0
	}
	r := &ea.reports[f.repIdx]
	canRealPR := r.pr != 0 && (r.stage == "ready" || r.stage == "local") && r.sha != ""
	hasRealPR := false
	for _, pIdx := range ta.passReps {
		l := &ea.reports[pIdx]
		if l.laneKeyID != r.laneKeyID || !evReportAfter(l, r) {
			continue
		}
		if r.sha != "" && l.sha == r.sha {
			return sigFlaky, 0
		}
		if canRealPR && l.pr == r.pr && l.sha != "" && l.sha != r.sha {
			hasRealPR = true
		}
	}
	if hasRealPR {
		return sigReal, r.pr
	}
	if f.fingerprint != "" && r.sha != "" {
		for _, lf := range ta.fails {
			if lf.infra || lf.fingerprint != f.fingerprint {
				continue
			}
			l := &ea.reports[lf.repIdx]
			if l.laneKeyID == r.laneKeyID && l.sha == r.sha && evReportAfter(l, r) {
				return sigPersistent, 0
			}
		}
	}
	return sigUnknown, 0
}

func (ea *evidenceAccumulator) classifyTestFails(ta *testAccum, scratch *failClassifyScratch) (signals map[string]int, prIDs []int) {
	signals = map[string]int{}
	prIDs = []int{}
	if len(ta.fails) == 0 {
		return signals, prIDs
	}

	if len(scratch.prSeen) > 0 {
		clear(scratch.prSeen)
	}
	addPR := func(pr int) {
		if pr != 0 && !scratch.prSeen[pr] {
			scratch.prSeen[pr] = true
			prIDs = append(prIDs, pr)
		}
	}

	// Fast path for trivial failure/pass counts without map setup overhead.
	if len(ta.fails) <= 2 && len(ta.passReps) <= 16 {
		for _, f := range ta.fails {
			sigIdx, pr := ea.classifyFailDirect(ta, f)
			ta.signals[sigIdx]++
			addPR(pr)
		}
	} else {
		hasNonInfra := false
		for _, f := range ta.fails {
			if !f.infra {
				hasNonInfra = true
				break
			}
		}
		if !hasNonInfra {
			ta.signals[sigInfra] = len(ta.fails)
		} else {
			if len(scratch.maxPassByLaneSHA) > 0 {
				clear(scratch.maxPassByLaneSHA)
			}
			if len(scratch.topPassByLanePR) > 0 {
				clear(scratch.topPassByLanePR)
			}
			for _, pIdx := range ta.passReps {
				l := &ea.reports[pIdx]
				if l.sha == "" {
					continue
				}
				shaKey := failLaneSHAKey{l.laneKeyID, l.sha}
				if prev, ok := scratch.maxPassByLaneSHA[shaKey]; !ok || evReportAfter(l, &ea.reports[prev]) {
					scratch.maxPassByLaneSHA[shaKey] = pIdx
				}
				if l.pr != 0 && (l.stage == "ready" || l.stage == "local") {
					prKey := failLanePRKey{l.laneKeyID, l.pr}
					entry := scratch.topPassByLanePR[prKey]
					if !entry.has1 {
						entry.has1, entry.top1 = true, pIdx
					} else {
						t1 := &ea.reports[entry.top1]
						if l.sha == t1.sha {
							if evReportAfter(l, t1) {
								entry.top1 = pIdx
							}
						} else if evReportAfter(l, t1) {
							entry.has2, entry.top2 = true, entry.top1
							entry.top1 = pIdx
						} else if !entry.has2 || evReportAfter(l, &ea.reports[entry.top2]) {
							entry.has2, entry.top2 = true, pIdx
						}
					}
					scratch.topPassByLanePR[prKey] = entry
				}
			}

			failIndexed := false
			for _, f := range ta.fails {
				if f.infra {
					ta.signals[sigInfra]++
					continue
				}
				r := &ea.reports[f.repIdx]
				if r.sha != "" {
					if pIdx, ok := scratch.maxPassByLaneSHA[failLaneSHAKey{r.laneKeyID, r.sha}]; ok && evReportAfter(&ea.reports[pIdx], r) {
						ta.signals[sigFlaky]++
						continue
					}
				}
				if r.pr != 0 && (r.stage == "ready" || r.stage == "local") && r.sha != "" {
					if entry, ok := scratch.topPassByLanePR[failLanePRKey{r.laneKeyID, r.pr}]; ok && entry.has1 {
						t1 := &ea.reports[entry.top1]
						if (t1.sha != r.sha && evReportAfter(t1, r)) ||
							(t1.sha == r.sha && entry.has2 && evReportAfter(&ea.reports[entry.top2], r)) {
							ta.signals[sigReal]++
							addPR(r.pr)
							continue
						}
					}
				}
				if f.fingerprint != "" && r.sha != "" {
					if !failIndexed {
						if len(scratch.maxFailByLaneSHAFP) > 0 {
							clear(scratch.maxFailByLaneSHAFP)
						}
						for _, lf := range ta.fails {
							if lf.infra || lf.fingerprint == "" {
								continue
							}
							lr := &ea.reports[lf.repIdx]
							if lr.sha == "" {
								continue
							}
							fk := failLaneSHAFPKey{lr.laneKeyID, lr.sha, lf.fingerprint}
							if prev, ok := scratch.maxFailByLaneSHAFP[fk]; !ok || evReportAfter(lr, &ea.reports[prev]) {
								scratch.maxFailByLaneSHAFP[fk] = lf.repIdx
							}
						}
						failIndexed = true
					}
					if fIdx, ok := scratch.maxFailByLaneSHAFP[failLaneSHAFPKey{r.laneKeyID, r.sha, f.fingerprint}]; ok && evReportAfter(&ea.reports[fIdx], r) {
						ta.signals[sigPersistent]++
						continue
					}
				}
				ta.signals[sigUnknown]++
			}
		}
	}

	for i, n := range ta.signals {
		if n > 0 {
			signals[signalNames[i]] = n
		}
	}
	if len(prIDs) > 1 {
		slices.Sort(prIDs)
	}
	return signals, prIDs
}

func (ea *evidenceAccumulator) summarizeTest(ta *testAccum) *testRow {
	scratch := newFailClassifyScratch()
	return ea.summarizeTestWithScratch(ta, &scratch)
}

func (ea *evidenceAccumulator) summarizeTestWithScratch(ta *testAccum, scratch *failClassifyScratch) *testRow {
	outcomes := map[string]int{}
	if ta.pass > 0 {
		outcomes["pass"] = ta.pass
	}
	if ta.fail > 0 {
		outcomes["fail"] = ta.fail
	}
	if ta.skip > 0 {
		outcomes["skip"] = ta.skip
	}
	for k, n := range ta.otherOutcomes {
		outcomes[k] += n
	}
	lanes := map[string]int{}
	for idx, n := range ta.laneCounts {
		if n > 0 {
			lanes[ea.lanes[idx]] = n
		}
	}
	signals, prIDs := ea.classifyTestFails(ta, scratch)
	overlap := []string{}
	premerge := 0.0
	for idx, name := range ea.lanes {
		if ta.hasNightly(idx) {
			overlap = append(overlap, name)
			if idx < len(ta.premerge) {
				premerge += ta.premerge[idx]
			}
		}
	}
	slices.Sort(overlap)
	secs := round2(sumFloats(ta.times))
	med := roundTo(medianInPlace(ta.times), 3)
	// Release per-observation slices once summarized.
	ta.times = nil
	ta.passReps = nil
	ta.fails = nil
	return &testRow{
		File:     ta.file,
		Name:     ta.name,
		Outcomes: outcomes,
		Signals:  signals,
		Runs:     ta.runs,
		Seconds:  secs,
		Median:   med,
		PRs:      len(prIDs),
		PRIDs:    prIDs,
		Lanes:    lanes,
		Premerge: round2(premerge),
		Overlap:  overlap,
	}
}

// rollupScratch holds dense reusable buffers for rollupFiles across finish().
type rollupScratch struct {
	laneCounts []int
	repDurSum  []float64
	repDurGen  []uint32
	gen        uint32
	repDurUsed []int
	durVals    []float64
	prs        map[int]bool
}

func newRollupScratch(numLanes, numReportIDs int) rollupScratch {
	return rollupScratch{
		laneCounts: make([]int, numLanes),
		repDurSum:  make([]float64, numReportIDs),
		repDurGen:  make([]uint32, numReportIDs),
		prs:        map[int]bool{},
	}
}

func (ea *evidenceAccumulator) rollupFiles(files []*fileAccum, s *rollupScratch) rollup {
	r := rollup{Outcomes: map[string]int{}, Signals: map[string]int{}, Lanes: map[string]int{}}
	clear(s.laneCounts)
	if len(s.prs) > 0 {
		clear(s.prs)
	}
	s.gen++
	if s.gen == 0 {
		clear(s.repDurGen)
		s.gen = 1
	}
	gen := s.gen
	s.repDurUsed = s.repDurUsed[:0]

	pass, fail, skip := 0, 0, 0
	var sigTotals [sigCount]int
	premerge := 0.0
	tests := 0

	for _, fa := range files {
		tests += len(fa.rows)
		for i, ta := range fa.testOrder {
			pass += ta.pass
			fail += ta.fail
			skip += ta.skip
			for k, n := range ta.otherOutcomes {
				r.Outcomes[k] += n
			}
			for si, n := range ta.signals {
				sigTotals[si] += n
			}
			for idx, n := range ta.laneCounts {
				s.laneCounts[idx] += n
			}
			row := fa.rows[i]
			for _, pr := range row.PRIDs {
				s.prs[pr] = true
			}
			premerge += row.Premerge
		}
		for _, d := range fa.repDurs {
			if s.repDurGen[d.repID] != gen {
				s.repDurGen[d.repID] = gen
				s.repDurSum[d.repID] = d.sec
				s.repDurUsed = append(s.repDurUsed, d.repID)
			} else {
				s.repDurSum[d.repID] += d.sec
			}
		}
	}

	if pass > 0 {
		r.Outcomes["pass"] = pass
	}
	if fail > 0 {
		r.Outcomes["fail"] = fail
	}
	if skip > 0 {
		r.Outcomes["skip"] = skip
	}
	for si, n := range sigTotals {
		if n > 0 {
			r.Signals[signalNames[si]] = n
		}
	}
	for idx, n := range s.laneCounts {
		if n > 0 {
			r.Lanes[ea.lanes[idx]] = n
		}
	}

	s.durVals = s.durVals[:0]
	for _, repID := range s.repDurUsed {
		s.durVals = append(s.durVals, s.repDurSum[repID])
	}
	r.Tests = tests
	r.Runs, r.Reports, r.PRs = total(r.Outcomes), len(s.durVals), len(s.prs)
	r.Seconds = round2(sumFloats(s.durVals))
	if len(s.durVals) > 0 {
		r.Median = roundTo(medianInPlace(s.durVals), 3)
	}
	r.Premerge = round2(premerge)
	return r
}

func (ea *evidenceAccumulator) finish(ctx context.Context, tp *testsPolicy, from, to string, sources []reportSource) (testEvidence, error) {
	// Resolve PR attribution for local reports now that all ready reports are seen.
	for i := range ea.reports {
		r := &ea.reports[i]
		if r.stage == "local" {
			if cands := ea.window[r.sha]; cands != nil && len(cands.items) == 1 {
				r.pr = cands.items[0]
			}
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
	for _, fa := range ea.fileOrder {
		tierInput[fa.name] = true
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
		files map[string][]*fileAccum
	}
	newGroup := func() *group { return &group{files: map[string][]*fileAccum{}} }
	addFileTo := func(g *group, name string, fa *fileAccum) {
		if _, ok := g.files[name]; !ok {
			g.names = append(g.names, name)
		}
		g.files[name] = append(g.files[name], fa)
	}

	failScratch := newFailClassifyScratch()
	rs := newRollupScratch(len(ea.lanes), len(ea.reportIDIdx))
	singleFile := make([]*fileAccum, 1)

	byArea, byTier := newGroup(), newGroup()
	files := make([]fileRow, 0, len(ea.fileOrder))
	all := make([]*testRow, 0, len(ea.tests))
	for _, fa := range ea.fileOrder {
		area := tp.area(fa.name)
		changed := changes[fa.name]
		tName := tier(fa.name)
		fa.rows = make([]*testRow, 0, len(fa.testOrder))
		for _, ta := range fa.testOrder {
			row := ea.summarizeTestWithScratch(ta, &failScratch)
			row.Area, row.Changed = area, changed
			fa.rows = append(fa.rows, row)
		}
		singleFile[0] = fa
		files = append(files, fileRow{
			Name: fa.name, Area: area, Tier: tName, Changed: changed,
			Portable: tiers[fa.name].Portable,
			rollup:   ea.rollupFiles(singleFile, &rs),
		})
		all = append(all, fa.rows...)
		addFileTo(byArea, area, fa)
		addFileTo(byTier, tName, fa)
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
		counts := make(map[string]int, len(g.names))
		for _, file := range tracked {
			counts[label(file)]++
		}
		out := make([]groupRow, 0, len(g.names))
		for _, name := range slices.Sorted(slices.Values(g.names)) {
			out = append(out, groupRow{Name: name, Files: counts[name], rollup: ea.rollupFiles(g.files[name], &rs)})
		}
		return out
	}
	if sources == nil {
		sources = []reportSource{}
	}
	return testEvidence{
		Sources: sources, From: from, To: to,
		Tests: tests, Files: files, TrackedFiles: len(tracked), Totals: ea.rollupFiles(ea.fileOrder, &rs),
		Areas: groups(byArea, tp.area), Tiers: groups(byTier, tier),
	}, nil
}

// evidenceSummary classifies the per-test JUnit observations.
func (tp *testsPolicy) evidenceSummary(ctx context.Context, reports reportsSnapshot, runs []actionsRun) (testEvidence, error) {
	ea := newEvidenceAccumulator(nil)
	for i := range runs {
		if pr := runs[i].prNumber(); runs[i].Event == "pull_request" && pr != 0 {
			ea.addPR(runs[i].HeadSHA, pr)
		}
	}
	for i := range reports.Reports {
		r := &reports.Reports[i]
		ea.addReport(junitReportMeta{
			ID: r.ID, Run: r.Run, Source: r.Source, Stage: r.Stage,
			Lane: r.Lane, SHA: r.SHA, ObservedSHA: r.ObservedSHA, PR: r.PR, At: r.At,
		}, r.Tests)
	}
	return ea.finish(ctx, tp, reports.From, reports.To, reports.Sources)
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
func localJobs(sources []reportSource) []checkFamily {
	activityDays := P.Cfg.Tests.ActivityDays
	start := float64(app.Clock.Now().Add(-days(activityDays)).UnixMicro()) / 1e6
	outcomes := map[string]map[string]int{}
	durations := map[string][]float64{}
	for _, s := range sources {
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
			row.Wall = roundedPtr(round2(medianInPlace(times)))
			row.Minutes = row.Wall
			row.Hours = round2(sumFloats(times) / 60)
		}
		rows = append(rows, row)
	}
	return rows
}

// buildTestsSnapshot writes the dashboard snapshot, streaming activity runs
// and JUnit reports sequentially so large datasets do not pile up in memory.
func buildTestsSnapshot(ctx context.Context, fetchAnnotations bool) (testsSnapshot, error) {
	tp, err := newTestsPolicy(P)
	if err != nil {
		return testsSnapshot{}, err
	}
	ja := newJobsAccumulator(tp)
	actMeta, err := streamActivity(ja.addRun)
	if err != nil {
		return testsSnapshot{}, err
	}
	rows, stats, err := ja.finish(ctx, fetchAnnotations)
	if err != nil {
		return testsSnapshot{}, err
	}
	prWindow := ja.prWindow
	ja = nil // release job accumulator before streaming reports

	ea := newEvidenceAccumulator(prWindow)
	from, to, sources, err := streamReportsFile(testsReportsPath(), func(meta junitReportMeta, cases []junitCase) error {
		ea.addReport(meta, cases)
		return nil
	})
	if err != nil {
		return testsSnapshot{}, err
	}
	evidence, err := ea.finish(ctx, tp, from, to, sources)
	if err != nil {
		return testsSnapshot{}, err
	}
	ea = nil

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
		ActivityAt:            actMeta.CollectedAt,
		Partial:               actMeta.Partial || actMeta.ErrorCount > 0,
		Stats:                 stats,
		Jobs:                  append(slices.Clone(rows), localJobs(sources)...),
		JobErrors:             actMeta.ErrorCount,
		HistoricalMainOSHours: round2(mainHours),
		Evidence:              evidence,
		Suggestions:           tp.recommendations(rows, evidence),
	}
	return snapshot, saveCompactJSON(testsInventoryCache(), snapshot)
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("tests_inventory_git.json", "tests_inventory_annotations/*.json")
