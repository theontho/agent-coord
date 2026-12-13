package main

// Build the offline /tests snapshot from Actions metadata and pytest reports
//. The bottom of the file holds helpers shared by the
// evidence modules (tests_*, efficiency_*): Python numeric semantics for
// mixed int/float values, ordering, regex translation and pathlib globbing.

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const testsInventoryDoc = "Build the offline /tests snapshot from Actions metadata and pytest reports."

func init() {
	registerCommand("tests", testsInventoryMain)
	registerCommand("nearest-tests", testsInventoryNearestMain)
}

// Module-level paths (computed from P at call time).
func testsInventoryHere() string     { return P.Data }
func testsInventoryRoot() string     { return P.Checkout }
func testsInventoryRepo() string     { return P.Repo }
func testsInventoryCache() string    { return filepath.Join(P.Data, "tests_inventory.json") }
func testsInventoryRunCache() string { return filepath.Join(P.Data, "tests_inventory_runs") }
func testsInventoryActivity() string { return filepath.Join(P.Data, "tests_inventory_activity.json") }
func testsInventoryRunList() string  { return filepath.Join(P.Data, "tests_inventory_run_list.json") }
func testsInventoryBase() string     { return "repos/" + P.Repo }

// testsInventoryDays is tests.activity_days (int or float).
func testsInventoryDays() any { return P.Get("tests", "activity_days", 7) }

func testsInventoryDaysFloat() float64 {
	f, ok := AsFloat(testsInventoryDays())
	if !ok {
		panic(TypeError("unsupported operand type(s) for /: 'int' and '" + typeName(testsInventoryDays()) + "'"))
	}
	return f
}

// testsInventoryNearestMain prints the project's test selection.
func testsInventoryNearestMain(args []string) int {
	cl := newCommandLine("nearest-tests", "FILE...", "Print the project's test selection for worktree-root-relative changed paths.")
	files, err := cl.Parse(args)
	if err == nil && len(files) == 0 {
		err = usagef("provide the changed files")
	}
	argv := P.Command("tests", "nearest_command", nil, nil)
	if err == nil && len(argv) == 0 {
		err = usagef("no tests.nearest_command configured; select targeted tests manually")
	}
	if err != nil {
		return cl.Fail(err)
	}
	root := strings.TrimRight(Run([]string{"git", "rev-parse", "--show-toplevel"},
		RunOpts{Capture: true, Check: true, Timeout: 10}).Stdout, "\n")
	timeout, _ := AsFloat(P.Get("tests", "nearest_timeout", 120))
	return Run(append(append([]string{}, argv...), files...), RunOpts{Cwd: root, Timeout: timeout}).Code
}

// testsInventoryLoad is load(path, default).
func testsInventoryLoad(path string, def any) any { return Load(path, def) }

// testsInventorySave writes compact JSON, creating the parent directory.
func testsInventorySave(path string, data any) {
	MkdirMode(filepath.Dir(path), 0o700, true, true)
	AtomicText(path, JSONCompact(data))
}

// testsInventoryRunner is patchable (subprocess.run in api()).
var testsInventoryRunner = Run

// testsInventoryAPI pages a repository REST endpoint with gh. key is the
// list field of each page, or "__array__" for list pages. params are
// (name, value) pairs in order.
func testsInventoryAPI(path, key string, params ...[2]string) []any {
	cmd := []string{"gh", "api", "--paginate", "--slurp", "-X", "GET", testsInventoryBase() + "/" + path, "-f", "per_page=100"}
	for _, p := range params {
		cmd = append(cmd, "-f", p[0]+"="+p[1])
	}
	result := testsInventoryRunner(cmd, RunOpts{Capture: true, Timeout: 90, Cwd: testsInventoryRoot()})
	if result.Code != 0 {
		panic(RuntimeError(strings.TrimSpace(strings.ToValidUTF8(result.Stderr, "�"))))
	}
	pages, err := JSONLoadsString(result.Stdout)
	if err != nil {
		panic(err)
	}
	records := []any{}
	for _, page := range evidenceIter(pages) {
		if key == "__array__" {
			records = append(records, evidenceIter(page)...)
		} else {
			records = append(records, evidenceIter(Idx(page, key))...)
		}
	}
	if key != "__array__" {
		total := evidenceAsMap(Idx(pages, 0)).GetOr("total_count", 0)
		if evidenceCompare(len(records), total) < 0 {
			panic(RuntimeError(fmt.Sprintf("Incomplete result for %s: %d of %s", path, len(records), Str(Idx(pages, 0, "total_count")))))
		}
	}
	return records
}

// testsInventoryStamp is t.isoformat(timespec="seconds") with Z for UTC.
func testsInventoryStamp(t time.Time) string {
	return strings.Replace(Strftime("%Y-%m-%dT%H:%M:%S", t)+evidenceOffset(t), "+00:00", "Z", 1)
}

func evidenceOffset(t time.Time) string {
	_, off := t.Zone()
	sign := "+"
	if off < 0 {
		sign, off = "-", -off
	}
	return fmt.Sprintf("%s%02d:%02d", sign, off/3600, off%3600/60)
}

// testsInventoryParse is datetime.fromisoformat with "Z" accepted. Naive
// values are local time (as .timestamp() treats them).
func testsInventoryParse(s string) time.Time {
	t, naive, ok := ParseISO(s)
	if !ok || strings.TrimSpace(s) != s {
		panic(ValueError("Invalid isoformat string: " + strconv.Quote(s)))
	}
	if naive {
		t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
	}
	return t
}

// evidenceTimestamp is datetime.timestamp() (microsecond resolution).
func evidenceTimestamp(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }

// testsInventoryListRuns lists workflow runs created in [start, end) in
// week-long windows, halving windows whose results are incomplete.
func testsInventoryListRuns(start, end time.Time, workflow string, params ...[2]string) []any {
	path := "actions/runs"
	if workflow != "" {
		path = "actions/workflows/" + workflow + "/runs"
	}
	var ranges [][2]time.Time
	for start.Before(end) {
		until := start.Add(7 * 24 * time.Hour)
		if end.Before(until) {
			until = end
		}
		ranges = append(ranges, [2]time.Time{start, until})
		start = until
	}
	var segment func(window [2]time.Time) []any
	segment = func(window [2]time.Time) []any {
		left, right := window[0], window[1]
		var out []any
		exc := Try(func() {
			out = testsInventoryAPI(path, "workflow_runs", append([][2]string{
				{"created", testsInventoryStamp(left) + ".." + testsInventoryStamp(right)}}, params...)...)
		}, "RuntimeError")
		if exc == nil {
			return out
		}
		if !strings.HasPrefix(exc.Msg, "Incomplete result") || right.Sub(left) < 2*time.Minute {
			panic(exc)
		}
		// timedelta / 2 rounds to microseconds (half to even).
		half := time.Duration(math.RoundToEven(float64(right.Sub(left).Microseconds())/2)) * time.Microsecond
		midpoint := left.Add(half)
		return append(segment([2]time.Time{left, midpoint}), segment([2]time.Time{midpoint, right})...)
	}
	batches := make([][]any, len(ranges))
	evidenceParallel(len(ranges), 4, func(i int) { batches[i] = segment(ranges[i]) })
	var order []string
	unique := map[string]any{}
	for _, batch := range batches {
		for _, r := range batch {
			k := evidenceHashKey(Idx(r, "id"))
			if _, seen := unique[k]; !seen {
				order = append(order, k)
			}
			unique[k] = r
		}
	}
	out := make([]any, 0, len(order))
	for _, k := range order {
		out = append(out, unique[k])
	}
	return out
}

// testsInventoryWorkflowsRuns lists runs for each workflow file (per
// configured event when tests.workflow_events names some).
func testsInventoryWorkflowsRuns(workflows []string, start, end time.Time) []any {
	groups := make([][]any, len(workflows))
	evidenceParallel(len(workflows), 4, func(i int) {
		workflow := workflows[i]
		events := evidenceAsMap(P.Get("tests", "workflow_events", NewMap())).Get(workflow)
		if Truthy(events) {
			var runs []any
			for _, event := range evidenceIter(events) {
				runs = append(runs, testsInventoryListRuns(start, end, workflow, [2]string{"event", Str(event)})...)
			}
			groups[i] = runs
			return
		}
		groups[i] = testsInventoryListRuns(start, end, workflow)
	})
	out := []any{}
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

var testsInventoryJobFields = []string{"id", "name", "conclusion", "started_at", "completed_at", "runner_name", "runner_group_name", "check_run_url"}

// testsInventoryAPIHost is the Jobs API origin (patchable in tests).
var testsInventoryAPIHost = "https://api.github.com"

// testsInventorySleep is patchable (time.sleep).
var testsInventorySleep = func(d time.Duration) { app.Clock.Sleep(d) }

// JobsAPI reuses HTTPS connections for thousands of immutable GETs and
// throttles the initial backfill.
type JobsAPI struct {
	headers     map[string]string
	client      *http.Client
	lock        sync.Mutex
	nextRequest time.Time
}

// NewJobsAPI reads the gh token (CalledProcessError when gh fails).
func NewJobsAPI() *JobsAPI {
	token := testsInventoryRunner([]string{"gh", "auth", "token", "--hostname", "github.com"},
		RunOpts{CaptureStdout: true, Check: true, Cwd: testsInventoryRoot()}).Stdout
	return &JobsAPI{
		headers: map[string]string{
			"Accept":        "application/vnd.github+json",
			"User-Agent":    "pr-coordinator-tests-inventory",
			"Authorization": "Bearer " + strings.TrimSpace(token),
		},
		client: &http.Client{Timeout: 20 * time.Second},
	}
}

// Page GETs one page and reports whether a next page exists.
func (a *JobsAPI) Page(path string) (*Map, bool) {
	for attempt := 0; attempt < 3; attempt++ {
		a.lock.Lock()
		now := app.Clock.Now()
		wait := a.nextRequest.Sub(now)
		if wait < 0 {
			wait = 0
		}
		a.nextRequest = now.Add(wait + 105*time.Millisecond)
		a.lock.Unlock()
		testsInventorySleep(wait)
		req, err := http.NewRequest("GET", testsInventoryAPIHost+path, nil)
		if err != nil {
			panic(RuntimeError("Jobs API connection failed"))
		}
		for k, v := range a.headers {
			req.Header.Set(k, v)
		}
		resp, err := a.client.Do(req)
		var body []byte
		if err == nil {
			body, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if err != nil {
			if attempt == 2 {
				panic(RuntimeError("Jobs API connection failed"))
			}
			continue
		}
		if resp.StatusCode == 200 {
			decoded, jerr := JSONLoads(body)
			if jerr != nil {
				panic(jerr)
			}
			m, ok := decoded.(*Map)
			if !ok {
				m = evidenceAsMap(decoded)
			}
			return m, strings.Contains(resp.Header.Get("Link"), `rel="next"`)
		}
		retryAfter := resp.Header.Get("Retry-After")
		if resp.StatusCode == 429 || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504 || retryAfter != "" {
			delay := 3 * time.Second
			if retryAfter != "" && evidenceIsDigits(retryAfter) {
				n, _ := strconv.Atoi(retryAfter)
				if len(retryAfter) > 3 || n > 90 {
					n = 90
				}
				delay = time.Duration(n) * time.Second
			}
			a.lock.Lock()
			if until := app.Clock.Now().Add(delay); until.After(a.nextRequest) {
				a.nextRequest = until
			}
			a.lock.Unlock()
			if attempt < 2 {
				continue
			}
		}
		panic(RuntimeError(fmt.Sprintf("Jobs API HTTP %d", resp.StatusCode)))
	}
	panic(RuntimeError("Jobs API retry limit"))
}

// Jobs returns the jobs of one run attempt (selected fields).
func (a *JobsAPI) Jobs(rid any, attempt int) []any {
	jobs := []any{}
	more, page := true, 1
	for more {
		var data *Map
		data, more = a.Page(fmt.Sprintf("/%s/actions/runs/%s/attempts/%d/jobs?per_page=100&page=%d", testsInventoryBase(), Str(rid), attempt, page))
		for _, j := range evidenceIter(Idx(data, "jobs")) {
			row := NewMap()
			for _, k := range testsInventoryJobFields {
				row.Set(k, evidenceAsMap(j).Get(k))
			}
			jobs = append(jobs, row)
		}
		page++
	}
	return jobs
}

// testsInventoryJobsSource abstracts JobsAPI for tests.
type testsInventoryJobsSource interface {
	Jobs(rid any, attempt int) []any
}

// testsInventoryGetRun loads or fetches every finished attempt of a run.
func testsInventoryGetRun(run *Map, source testsInventoryJobsSource) (*Map, []string) {
	rid := Idx(run, "id")
	failures := []string{}
	attempts := NewMap()
	runAttempt := run.Get("run_attempt")
	last := 1
	if Truthy(runAttempt) {
		last = IdxInt(run, "run_attempt")
	}
	for attempt := 1; attempt <= last; attempt++ {
		if JSONEqual(attempt, runAttempt) && !JSONEqual(Idx(run, "status"), "completed") {
			continue
		}
		if JSONEqual(attempt, runAttempt) && JSONEqual(Idx(run, "conclusion"), "skipped") {
			continue
		}
		path := filepath.Join(testsInventoryRunCache(), fmt.Sprintf("%s-%d.json", Str(rid), attempt))
		jobs := testsInventoryLoad(path, nil)
		if jobs == nil {
			exc := Try(func() {
				jobs = source.Jobs(rid, attempt)
				testsInventorySave(path, jobs)
			}, "RuntimeError", "TimeoutExpired")
			if exc != nil {
				failures = append(failures, fmt.Sprintf("%s/%d: %s", Str(rid), attempt, exc.Msg))
				continue
			}
		}
		attempts.Set(strconv.Itoa(attempt), jobs)
	}
	return attempts, failures
}

var testsInventoryRunFields = []string{"id", "name", "path", "event", "status", "conclusion", "run_attempt", "head_branch", "head_sha", "created_at", "pull_requests"}

// testsInventoryFetchActivity lists the activity window and collects jobs.
func testsInventoryFetchActivity(now time.Time) ([]any, []string) {
	MkdirMode(testsInventoryRunCache(), 0o777, false, true)
	var workflows []string
	for _, file := range evidenceGlob(testsInventoryRoot(), Str(P.Get("tests", "workflow_glob", ".github/workflows/*.y*ml"))) {
		workflows = append(workflows, filepath.Base(file))
	}
	days := testsInventoryDaysFloat()
	runs := testsInventoryWorkflowsRuns(workflows, now.Add(-evidenceDays(days)), now)
	trimmed := make([]any, len(runs))
	for i, run := range runs {
		row := NewMap()
		for _, f := range testsInventoryRunFields {
			row.Set(f, evidenceAsMap(run).Get(f))
		}
		trimmed[i] = row
	}
	testsInventorySave(testsInventoryRunList(), NewMap("collected_at", testsInventoryStamp(now), "runs", trimmed))
	return testsInventoryCollectAttempts(trimmed)
}

// evidenceDays is timedelta(days=d) (microsecond resolution).
func evidenceDays(d float64) time.Duration {
	return time.Duration(math.RoundToEven(d*86400e6)) * time.Microsecond
}

// testsInventoryNewJobsSource is patchable (JobsAPI()).
var testsInventoryNewJobsSource = func() testsInventoryJobsSource { return NewJobsAPI() }

// testsInventoryCollectAttempts fetches job attempts for each run with 14
// workers, prioritized workflows first, and stores them on the runs.
func testsInventoryCollectAttempts(runs []any) ([]any, []string) {
	MkdirMode(testsInventoryRunCache(), 0o777, false, true)
	skipped := 0
	for _, run := range runs {
		if JSONEqual(Idx(run, "conclusion"), "skipped") {
			skipped++
		}
	}
	fmt.Fprintf(app.Stdout, "Listed %d workflow records (%d entirely skipped)\n", len(runs), skipped)
	flushStdout()
	failures := []string{}
	source := testsInventoryNewJobsSource()
	priority := evidenceIter(P.Get("tests", "priority_workflows", []any{}))
	ordered := append([]any(nil), runs...)
	key := func(r any) []any {
		name := evidencePathName(strings.SplitN(IdxStr(r, "path"), "@", 2)[0])
		return []any{!evidenceContains(priority, name), Idx(r, "created_at")}
	}
	sort.SliceStable(ordered, func(i, j int) bool { return evidenceCompare(key(ordered[i]), key(ordered[j])) < 0 })
	type result struct {
		run      *Map
		attempts *Map
		errors   []string
		err      any
	}
	jobs := make(chan *Map)
	results := make(chan result)
	var wg sync.WaitGroup
	for w := 0; w < 14; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for run := range jobs {
				func() {
					defer func() {
						if r := recover(); r != nil {
							results <- result{run: run, err: r}
						}
					}()
					attempts, errs := testsInventoryGetRun(run, source)
					results <- result{run: run, attempts: attempts, errors: errs}
				}()
			}
		}()
	}
	go func() {
		for _, r := range ordered {
			jobs <- evidenceAsMap(r)
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	var raised any
	i := 0
	for res := range results {
		if raised != nil {
			continue
		}
		if res.err != nil {
			raised = res.err
			continue
		}
		i++
		res.run.Set("attempts", res.attempts)
		failures = append(failures, res.errors...)
		if i%250 == 0 {
			fmt.Fprintf(app.Stdout, "Jobs checked for %d/%d workflows (%d errors)\n", i, len(runs), len(failures))
			flushStdout()
		}
	}
	if raised != nil {
		panic(raised)
	}
	return runs, failures
}

// testsInventoryReadActivity returns the complete activity snapshot, or a
// partial one assembled from the run list and cached attempts.
func testsInventoryReadActivity() *Map {
	complete := testsInventoryLoad(testsInventoryActivity(), NewMap())
	if Truthy(complete) {
		return evidenceAsMap(complete)
	}
	loaded := testsInventoryLoad(testsInventoryRunList(), NewMap())
	if !Truthy(loaded) {
		return NewMap()
	}
	live := evidenceAsMap(loaded)
	for _, r := range evidenceIter(Idx(live, "runs")) {
		run := evidenceAsMap(r)
		attempts := NewMap()
		last := 1
		if Truthy(run.Get("run_attempt")) {
			last = IdxInt(run, "run_attempt")
		}
		for attempt := 1; attempt <= last; attempt++ {
			if JSONEqual(attempt, run.Get("run_attempt")) && JSONEqual(Idx(run, "conclusion"), "skipped") {
				continue
			}
			jobs := testsInventoryLoad(filepath.Join(testsInventoryRunCache(), fmt.Sprintf("%s-%d.json", Str(Idx(run, "id")), attempt)), nil)
			if jobs != nil {
				attempts.Set(strconv.Itoa(attempt), jobs)
			}
		}
		run.Set("attempts", attempts)
	}
	return live.Copy().Set("partial", true)
}

// testsInventoryMain is the `tests` command.
func testsInventoryMain(args []string) int {
	cl := newCommandLine("tests", "", testsInventoryDoc)
	jobsOnly := cl.Bool("jobs-only", false, "collect GitHub job attempts without building the dashboard snapshot")
	refresh := cl.Bool("refresh", false, "contact GitHub and SSH certification hosts to refresh all sources")
	annotations := cl.Bool("annotations", false, "build from cached inputs and fetch missing failure annotations from GitHub")
	resumeJobs := cl.Bool("resume-jobs", false, "finish job collection using the existing run list")
	if _, err := cl.Parse(args); err != nil {
		return cl.Fail(err)
	}
	if cl.NFlag() > 1 {
		return cl.Fail(usagef("--jobs-only, --refresh, --annotations and --resume-jobs are mutually exclusive"))
	}
	if *jobsOnly || *refresh || *resumeJobs {
		var collectedAt any
		var runs []any
		var errors []string
		if *resumeJobs {
			saved := testsInventoryLoad(testsInventoryRunList(), NewMap())
			if !Truthy(saved) {
				return cl.Fail(usagef("no saved run list; use --jobs-only first"))
			}
			collectedAt = Idx(saved, "collected_at")
			runs, errors = testsInventoryCollectAttempts(evidenceIter(Idx(saved, "runs")))
		} else {
			now := app.Clock.Now().UTC()
			collectedAt = testsInventoryStamp(now)
			runs, errors = testsInventoryFetchActivity(now)
		}
		testsInventorySave(testsInventoryActivity(), NewMap("collected_at", collectedAt, "runs", runs, "errors", ToAny(errors)))
		fmt.Fprintf(app.Stdout, "Collected %d runs; %d unavailable job attempts.\n", len(runs), len(errors))
		flushStdout()
	}
	if *refresh {
		testsReportsRefresh(false)
	}
	if !*jobsOnly && !*resumeJobs {
		snapshot := testsMetricsBuild(*annotations || *refresh)
		fmt.Fprintf(app.Stdout, "Wrote %s: %d job families, %d test IDs\n", filepath.Base(testsInventoryCache()),
			evidenceLen(Idx(snapshot, "jobs")), evidenceLen(Idx(snapshot, "evidence", "tests")))
	}
	return 0
}

// ---- helpers shared by the evidence modules ----

// evidenceParallel runs fn(0..n-1) on up to workers goroutines and then
// re-raises the first exception in index order (ThreadPoolExecutor.map).
func evidenceParallel(n, workers int, fn func(i int)) {
	if n == 0 {
		return
	}
	errs := make([]any, n)
	next := make(chan int)
	var wg sync.WaitGroup
	if workers > n {
		workers = n
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				func() {
					defer func() {
						if r := recover(); r != nil {
							errs[i] = r
						}
					}()
					fn(i)
				}()
			}
		}()
	}
	for i := 0; i < n; i++ {
		next <- i
	}
	close(next)
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			panic(e)
		}
	}
}

// evidenceIter iterates a list (TypeError for anything else; None too).
func evidenceIter(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case *Map:
		if x == nil {
			return nil
		}
		return ToAny(x.Keys())
	case []string:
		return ToAny(x)
	}
	panic(TypeError(fmt.Sprintf("expected a list, got %s", typeName(v))))
}

// evidenceAsMap asserts a dict (AttributeError like calling .get on others).
func evidenceAsMap(v any) *Map {
	if m, ok := v.(*Map); ok {
		return m
	}
	panic(&PyErr{Type: "AttributeError", Msg: "'" + typeName(v) + "' object has no attribute 'get'"})
}

// evidenceLen is len(v).
func evidenceLen(v any) int {
	switch x := v.(type) {
	case []any:
		return len(x)
	case *Map:
		return x.Len()
	case string:
		return utf8.RuneCountInString(x)
	}
	panic(TypeError("object of type '" + typeName(v) + "' has no len()"))
}

func evidenceContains(list []any, v any) bool {
	for _, x := range list {
		if JSONEqual(x, v) {
			return true
		}
	}
	return false
}

func evidenceIsDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// evidenceHashKey maps a value to a key whose equality follows Python's
// hash/== (1 == 1.0 == True).
func evidenceHashKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "N"
	case bool:
		if x {
			return "n1"
		}
		return "n0"
	case int, int64, float64:
		f, _ := AsFloat(x)
		if f == math.Trunc(f) && math.Abs(f) < 1e18 {
			n, _ := AsInt(x)
			if fl, ok := x.(float64); ok {
				n = int(fl)
			}
			return "n" + strconv.Itoa(n)
		}
		return "n" + Str(f)
	case string:
		return "s" + x
	case []any:
		parts := make([]string, len(x))
		for i, item := range x {
			parts[i] = evidenceHashKey(item)
		}
		return "t(" + strings.Join(parts, "\x00") + ")"
	}
	return "r" + Repr(v)
}

// evidenceTuple builds a composite hash key.
func evidenceTuple(items ...any) string { return evidenceHashKey(items) }

// evidenceCompare orders like Python's <, raising TypeError for values
// Python cannot compare.
func evidenceCompare(a, b any) int {
	if (IsNumber(a) || isBool(a)) && (IsNumber(b) || isBool(b)) {
		if IsInt(a) && IsInt(b) {
			x, _ := AsInt(a)
			y, _ := AsInt(b)
			return cmpInt(x, y)
		}
		fa, _ := AsFloat(a)
		fb, _ := AsFloat(b)
		switch {
		case fa < fb:
			return -1
		case fa > fb:
			return 1
		}
		return 0
	}
	if sa, ok := a.(string); ok {
		if sb, ok := b.(string); ok {
			return strings.Compare(sa, sb)
		}
	}
	la, aok := a.([]any)
	lb, bok := b.([]any)
	if aok && bok {
		for i := 0; i < len(la) && i < len(lb); i++ {
			if JSONEqual(la[i], lb[i]) {
				continue
			}
			return evidenceCompare(la[i], lb[i])
		}
		return cmpInt(len(la), len(lb))
	}
	panic(TypeError(fmt.Sprintf("'<' not supported between instances of '%s' and '%s'", typeName(a), typeName(b))))
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// evidenceSortKey sorts a list stably by key (sorted(items, key=...)).
func evidenceSortKey(items []any, key func(any) any) []any {
	out := append([]any(nil), items...)
	keys := make([]any, len(out))
	for i, item := range out {
		keys[i] = key(item)
	}
	idx := make([]int, len(out))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(i, j int) bool { return evidenceCompare(keys[idx[i]], keys[idx[j]]) < 0 })
	sorted := make([]any, len(out))
	for i, k := range idx {
		sorted[i] = out[k]
	}
	return sorted
}

// ---- Python numbers ----

// evidenceAdd is a + b for int/float (int + int stays int).
func evidenceAdd(a, b any) any {
	if IsInt(a) && IsInt(b) || isBool(a) && IsInt(b) || IsInt(a) && isBool(b) || isBool(a) && isBool(b) {
		x, _ := AsInt(a)
		y, _ := AsInt(b)
		return x + y
	}
	x, ok1 := AsFloat(a)
	y, ok2 := AsFloat(b)
	if !ok1 || !ok2 {
		panic(TypeError(fmt.Sprintf("unsupported operand type(s) for +: '%s' and '%s'", typeName(a), typeName(b))))
	}
	return x + y
}

// evidenceSub is a - b.
func evidenceSub(a, b any) any {
	if (IsInt(a) || isBool(a)) && (IsInt(b) || isBool(b)) {
		x, _ := AsInt(a)
		y, _ := AsInt(b)
		return x - y
	}
	x, ok1 := AsFloat(a)
	y, ok2 := AsFloat(b)
	if !ok1 || !ok2 {
		panic(TypeError(fmt.Sprintf("unsupported operand type(s) for -: '%s' and '%s'", typeName(a), typeName(b))))
	}
	return x - y
}

// evidenceFloat is float(v) for a number.
func evidenceFloat(v any) float64 {
	f, ok := AsFloat(v)
	if !ok {
		panic(TypeError(fmt.Sprintf("unsupported operand type(s): '%s'", typeName(v))))
	}
	return f
}

// evidenceSum is builtin sum() over numbers: exact for ints, Neumaier
// compensated summation once a float appears (CPython 3.12+).
func evidenceSum(items []any) any {
	var iResult int
	i := 0
	for ; i < len(items); i++ {
		if IsInt(items[i]) || isBool(items[i]) {
			n, _ := AsInt(items[i])
			iResult += n
			continue
		}
		break
	}
	if i == len(items) {
		return iResult
	}
	f := float64(iResult) + evidenceFloat(items[i])
	c := 0.0
	for i++; i < len(items); i++ {
		if IsInt(items[i]) || isBool(items[i]) {
			n, _ := AsInt(items[i])
			x := float64(n)
			t := f + x
			if math.Abs(f) >= math.Abs(x) {
				c += (f - t) + x
			} else {
				c += (x - t) + f
			}
			f = t
			continue
		}
		x := evidenceFloat(items[i])
		t := f + x
		if math.Abs(f) >= math.Abs(x) {
			c += (f - t) + x
		} else {
			c += (x - t) + f
		}
		f = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		f += c
	}
	return f
}

// evidenceSumFloats is sum() over a float list.
func evidenceSumFloats(values []float64) any {
	items := make([]any, len(values))
	for i, v := range values {
		items[i] = v
	}
	return evidenceSum(items)
}

// evidenceRound is round(x, n): ints stay ints.
func evidenceRound(x any, n int) any {
	if IsInt(x) || isBool(x) {
		v, _ := AsInt(x)
		return v
	}
	return roundTo(evidenceFloat(x), n)
}

// evidenceMedian is statistics.median over numbers (odd counts return the
// element itself; even counts the float mean of the middle pair).
func evidenceMedian(items []any) any {
	if len(items) == 0 {
		panic(&PyErr{Type: "StatisticsError", Msg: "no median for empty data"})
	}
	data := evidenceSortKey(items, func(v any) any { return v })
	n := len(data)
	if n%2 == 1 {
		return data[n/2]
	}
	return evidenceFloat(evidenceAdd(data[n/2-1], data[n/2])) / 2
}

// evidenceDiv is a / b (true division).
func evidenceDiv(a any, b float64) float64 {
	if IsInt(a) {
		n, _ := AsInt(a)
		return float64(n) / b
	}
	return evidenceFloat(a) / b
}

// ---- regular expressions and paths ----

var (
	evidenceRegexMu    sync.Mutex
	evidenceRegexCache = map[string]*regexp.Regexp{}
)

// evidenceRegex compiles a Python pattern for Go: \w and \d become their
// Unicode classes (Python str patterns are Unicode-aware). Other Python-only
// syntax (lookaround, backreferences) raises re.error.
func evidenceRegex(pattern string) *regexp.Regexp {
	evidenceRegexMu.Lock()
	defer evidenceRegexMu.Unlock()
	if re, ok := evidenceRegexCache[pattern]; ok {
		return re
	}
	re, err := regexp.Compile(evidenceTranslate(pattern))
	if err != nil {
		panic(&PyErr{Type: "re.error", Msg: err.Error()})
	}
	evidenceRegexCache[pattern] = re
	return re
}

func evidenceTranslate(p string) string {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '\\' && i+1 < len(p) {
			n := p[i+1]
			i++
			switch {
			case n == 'w' && inClass:
				b.WriteString(`\p{L}\p{N}_`)
			case n == 'w':
				b.WriteString(`[\p{L}\p{N}_]`)
			case n == 'W' && !inClass:
				b.WriteString(`[^\p{L}\p{N}_]`)
			case n == 'd' && inClass:
				b.WriteString(`\p{Nd}`)
			case n == 'd':
				b.WriteString(`\p{Nd}`)
			case n == 'D' && !inClass:
				b.WriteString(`\P{Nd}`)
			case n == 'Z':
				b.WriteString(`\z`)
			default:
				b.WriteByte('\\')
				b.WriteByte(n)
			}
			continue
		}
		if !inClass && c == '[' {
			inClass = true
			b.WriteByte(c)
			if i+1 < len(p) && p[i+1] == '^' {
				b.WriteByte('^')
				i++
			}
			if i+1 < len(p) && p[i+1] == ']' {
				b.WriteString(`\]`)
				i++
			}
			continue
		}
		if inClass && c == ']' {
			inClass = false
		}
		b.WriteByte(c)
	}
	return b.String()
}

// evidenceFull is re.fullmatch(pattern, s) (submatches or nil).
func evidenceFull(pattern, s string) []string {
	idx := evidenceRegex(`\A(?:` + pattern + `)\z`).FindStringSubmatchIndex(s)
	if idx == nil {
		return nil
	}
	return evidenceGroups(s, idx)
}

// evidenceSearch is re.search(pattern, s) (submatches or nil).
func evidenceSearch(pattern, s string) []string {
	idx := evidenceRegex(pattern).FindStringSubmatchIndex(s)
	if idx == nil {
		return nil
	}
	return evidenceGroups(s, idx)
}

// evidenceGroups converts submatch indexes; a group that did not
// participate is returned as "\x00unset" so callers can tell None from "".
func evidenceGroups(s string, idx []int) []string {
	out := make([]string, len(idx)/2)
	for i := range out {
		if idx[2*i] < 0 {
			out[i] = evidenceUnset
		} else {
			out[i] = s[idx[2*i]:idx[2*i+1]]
		}
	}
	return out
}

const evidenceUnset = "\x00unset"

// evidenceGroup returns a group as a Python value (None when unset).
func evidenceGroup(groups []string, i int) any {
	if i >= len(groups) || groups[i] == evidenceUnset {
		return nil
	}
	return groups[i]
}

// evidencePathName is PurePosixPath(s).name.
func evidencePathName(s string) string {
	parts := evidencePathParts(s)
	if len(parts) == 0 || (len(parts) == 1 && parts[0] == "/") {
		return ""
	}
	return parts[len(parts)-1]
}

// evidencePathParts is PurePosixPath(s).parts.
func evidencePathParts(s string) []string {
	var parts []string
	if strings.HasPrefix(s, "/") {
		parts = append(parts, "/")
	}
	for _, p := range strings.Split(s, "/") {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	return parts
}

// evidencePathParent is str(PurePosixPath(s).parent).
func evidencePathParent(s string) string {
	parts := evidencePathParts(s)
	abs := len(parts) > 0 && parts[0] == "/"
	if abs {
		parts = parts[1:]
	}
	if len(parts) > 0 {
		parts = parts[:len(parts)-1]
	}
	joined := strings.Join(parts, "/")
	switch {
	case abs:
		return "/" + joined
	case joined == "":
		return "."
	}
	return joined
}

// evidencePathStem is Path(name).stem.
func evidencePathStem(name string) string {
	name = evidencePathName(name)
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		return name[:i]
	}
	return name
}

// evidencePathLess orders paths like pathlib (by parts).
func evidencePathLess(a, b string) bool {
	pa, pb := evidencePathParts(a), evidencePathParts(b)
	for i := 0; i < len(pa) && i < len(pb); i++ {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return len(pa) < len(pb)
}

// evidenceGlob is Path(root).glob(pattern): "*" and "?" match within one
// component (dotfiles included), "**" matches any directories. Results
// are sorted (pathlib yields directory order, which is unspecified).
func evidenceGlob(root, pattern string) []string {
	segs := evidencePathParts(pattern)
	var out []string
	seen := map[string]bool{}
	var walk func(dir string, segs []string)
	walk = func(dir string, segs []string) {
		if len(segs) == 0 {
			if !seen[dir] {
				seen[dir] = true
				out = append(out, dir)
			}
			return
		}
		seg := segs[0]
		if seg == "**" {
			walk(dir, segs[1:])
			entries, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, e := range entries {
				if e.IsDir() {
					walk(filepath.Join(dir, e.Name()), segs)
				}
			}
			return
		}
		if !strings.ContainsAny(seg, "*?[") {
			path := filepath.Join(dir, seg)
			if _, err := os.Lstat(path); err == nil && (len(segs) == 1 || IsDir(path)) {
				walk(path, segs[1:])
			}
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if ok, _ := filepath.Match(seg, e.Name()); ok {
				path := filepath.Join(dir, e.Name())
				if len(segs) == 1 || IsDir(path) {
					walk(path, segs[1:])
				}
			}
		}
	}
	walk(root, segs)
	sort.SliceStable(out, func(i, j int) bool { return evidencePathLess(out[i], out[j]) })
	return out
}

// evidenceMtime is os.stat().st_mtime as Python computes it.
func evidenceMtime(fi os.FileInfo) float64 {
	t := fi.ModTime()
	return float64(t.Unix()) + float64(t.Nanosecond())*1e-9
}

// evidenceSlice is s[:n] by code points.
func evidenceSlice(s string, from, to int) string {
	r := []rune(s)
	if to > len(r) {
		to = len(r)
	}
	if from > to {
		return ""
	}
	return string(r[from:to])
}

// evidenceCounter is a collections.Counter with insertion order.
type evidenceCounter struct {
	keys []string
	vals map[string]int
	orig map[string]any
}

func newEvidenceCounter() *evidenceCounter {
	return &evidenceCounter{vals: map[string]int{}, orig: map[string]any{}}
}

// Add increments key k (a JSON-key-like value) by n.
func (c *evidenceCounter) Add(k any, n int) {
	key := evidenceHashKey(k)
	if _, ok := c.vals[key]; !ok {
		c.keys = append(c.keys, key)
		c.orig[key] = k
	}
	c.vals[key] += n
}

func (c *evidenceCounter) Get(k any) int { return c.vals[evidenceHashKey(k)] }

func (c *evidenceCounter) Total() int {
	t := 0
	for _, k := range c.keys {
		t += c.vals[k]
	}
	return t
}

func (c *evidenceCounter) Len() int { return len(c.keys) }

// Map is dict(counter) (keys converted as json.dumps would).
func (c *evidenceCounter) Map() *Map {
	m := NewMap()
	for _, k := range c.keys {
		m.Set(evidenceJSONKey(c.orig[k]), c.vals[k])
	}
	return m
}

// Repr is repr(Counter): most common first, ties in insertion order.
func (c *evidenceCounter) Repr() string {
	if len(c.keys) == 0 {
		return "Counter()"
	}
	keys := append([]string(nil), c.keys...)
	sort.SliceStable(keys, func(i, j int) bool { return c.vals[keys[i]] > c.vals[keys[j]] })
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = Repr(c.orig[k]) + ": " + strconv.Itoa(c.vals[k])
	}
	return "Counter({" + strings.Join(parts, ", ") + "})"
}

// evidenceJSONKey converts a dict key the way json.dumps does.
func evidenceJSONKey(k any) string {
	switch x := k.(type) {
	case string:
		return x
	case nil:
		return "null"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	}
	return Str(k)
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("tests_inventory.json", "tests_inventory_run_list.json", "tests_inventory_activity.json", "tests_inventory_runs/*.json")
