package prcoord

// Build the offline /tests snapshot from Actions metadata and pytest
// reports. The bottom of the file holds helpers shared by the evidence
// modules (tests_*, efficiency_*).

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const testsInventoryDoc = "Build the offline /tests snapshot from Actions metadata and pytest reports."

func init() {
	registerCommand("tests", testsInventoryMain)
	registerCommand("nearest-tests", testsInventoryNearestMain)
}

func testsInventoryCache() string    { return filepath.Join(P.Data, "tests_inventory.json") }
func testsInventoryRunCache() string { return filepath.Join(P.Data, "tests_inventory_runs") }
func testsInventoryActivity() string { return filepath.Join(P.Data, "tests_inventory_activity.json") }
func testsInventoryRunList() string  { return filepath.Join(P.Data, "tests_inventory_run_list.json") }

// testsInventoryNearestMain prints the project's test selection.
func testsInventoryNearestMain(args []string) int {
	cl := newCommandLine("nearest-tests", "FILE...", "Print the project's test selection for worktree-root-relative changed paths.")
	files, err := cl.Parse(args)
	if err == nil && len(files) == 0 {
		err = usagef("provide the changed files")
	}
	argv := P.Expand(P.Cfg.Tests.NearestCommand, nil)
	if err == nil && len(argv) == 0 {
		err = usagef("no tests.nearest_command configured; select targeted tests manually")
	}
	if err != nil {
		return cl.Fail(err)
	}
	ctx, stop := signalContext()
	defer stop()
	top, err := runCapture(ctx, []string{"git", "rev-parse", "--show-toplevel"}, 10*time.Second)
	if err == nil {
		err = checkExit(top)
	}
	if err != nil {
		return commandFailed(ctx, err)
	}
	code, err := runInherit(ctx, append(slices.Clone(argv), files...),
		CmdOpts{Dir: strings.TrimRight(top.Stdout, "\n"), Stdin: app.Stdin, Timeout: seconds(P.Cfg.Tests.NearestTimeout)})
	if err != nil {
		return commandFailed(ctx, err)
	}
	return code
}

// ---- Actions records ----

// actionsRun is a workflow run as the inventory keeps it.
type actionsRun struct {
	ID           int64   `json:"id"`
	Name         string  `json:"name"`
	Path         string  `json:"path"`
	Event        string  `json:"event"`
	Status       string  `json:"status"`
	Conclusion   string  `json:"conclusion"`
	RunAttempt   int     `json:"run_attempt"`
	HeadBranch   string  `json:"head_branch"`
	HeadSHA      string  `json:"head_sha"`
	CreatedAt    string  `json:"created_at"`
	PullRequests []prRef `json:"pull_requests"`
	// Attempts holds the jobs of each finished attempt (activity snapshot).
	Attempts map[int][]actionsJob `json:"attempts,omitempty"`
}

// prRef is a pull request a run belongs to.
type prRef struct {
	Number int `json:"number"`
}

// workflow is the run's workflow file name.
func (r *actionsRun) workflow() string {
	p, _, _ := strings.Cut(r.Path, "@")
	return pathName(p)
}

// lastAttempt is the run's newest attempt number (at least 1).
func (r *actionsRun) lastAttempt() int { return max(1, r.RunAttempt) }

// actionsJob is one job of a run attempt (the fields the inventory keeps).
type actionsJob struct {
	ID              int64  `json:"id"`
	Name            string `json:"name"`
	Conclusion      string `json:"conclusion"`
	StartedAt       string `json:"started_at"`
	CompletedAt     string `json:"completed_at"`
	RunnerName      string `json:"runner_name"`
	RunnerGroupName string `json:"runner_group_name"`
	CheckRunURL     string `json:"check_run_url"`
}

// activitySnapshot is tests_inventory_activity.json (and, without errors,
// the run list tests_inventory_run_list.json).
type activitySnapshot struct {
	CollectedAt string       `json:"collected_at"`
	Runs        []actionsRun `json:"runs"`
	Errors      []string     `json:"errors,omitempty"`
	// Partial marks a snapshot assembled from an unfinished collection.
	Partial bool `json:"-"`
}

// ---- GitHub REST listings ----

// incompleteError reports a listing that returned fewer rows than its
// total count.
type incompleteError struct {
	path       string
	got, total int
}

func (e *incompleteError) Error() string {
	return fmt.Sprintf("incomplete result for %s: %d of %d", e.path, e.got, e.total)
}

// ghRepoList pages a repository REST endpoint with gh and returns the rows
// of each page's list field key (key "" when pages are arrays). params are
// query parameters in order.
func ghRepoList[T any](ctx context.Context, endpoint, key string, params ...[2]string) ([]T, error) {
	argv := []string{"gh", "api", "--paginate", "--slurp", "-X", "GET", "repos/" + P.Repo + "/" + endpoint, "-f", "per_page=100"}
	for _, p := range params {
		argv = append(argv, "-f", p[0]+"="+p[1])
	}
	r, err := runCaptureIn(ctx, argv, CmdOpts{Dir: P.Checkout, Timeout: 90 * time.Second})
	if err != nil {
		return nil, err
	}
	if r.Code != 0 {
		return nil, fmt.Errorf("gh api %s: %s", endpoint, strings.TrimSpace(strings.ToValidUTF8(r.Stderr, "�")))
	}
	var pages []json.RawMessage
	if err := json.Unmarshal([]byte(r.Stdout), &pages); err != nil {
		return nil, fmt.Errorf("gh api %s: %w", endpoint, err)
	}
	rows := []T{}
	total := 0
	for i, page := range pages {
		var items []T
		if key == "" {
			err = json.Unmarshal(page, &items)
		} else {
			var obj struct {
				TotalCount int `json:"total_count"`
			}
			var fields map[string]json.RawMessage
			if err = json.Unmarshal(page, &fields); err == nil {
				err = json.Unmarshal(page, &obj)
			}
			if raw, ok := fields[key]; err == nil && ok {
				err = json.Unmarshal(raw, &items)
			}
			if i == 0 {
				total = obj.TotalCount
			}
		}
		if err != nil {
			return nil, fmt.Errorf("gh api %s: %w", endpoint, err)
		}
		rows = append(rows, items...)
	}
	if key != "" && len(rows) < total {
		return nil, &incompleteError{endpoint, len(rows), total}
	}
	return rows, nil
}

// isoSeconds formats a UTC time to the second ("Z" suffix).
func isoSeconds(t time.Time) string { return t.Format(time.RFC3339) }

// days is a duration of d days.
func days(d float64) time.Duration { return time.Duration(d * float64(24*time.Hour)) }

const workflowListWorkers = 12

func acquireSem(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func weeklyRanges(start, end time.Time) [][2]time.Time {
	var ranges [][2]time.Time
	for start.Before(end) {
		until := start.Add(7 * 24 * time.Hour)
		if end.Before(until) {
			until = end
		}
		ranges = append(ranges, [2]time.Time{start, until})
		start = until
	}
	return ranges
}

func dedupActionsRuns(batches [][]actionsRun) []actionsRun {
	// A run listed twice keeps its first position and its latest record.
	var out []actionsRun
	index := map[int64]int{}
	for _, batch := range batches {
		for _, r := range batch {
			if i, seen := index[r.ID]; seen {
				out[i] = r
				continue
			}
			index[r.ID] = len(out)
			out = append(out, r)
		}
	}
	return out
}

func pickFirstRealError(errs []error) error {
	var first error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if first == nil {
			first = err
		}
		if !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return first
}

// listWorkflowRunsSegment fetches runs in [left, right) bounded by sem,
// spawning both halves concurrently when GitHub's listing is incomplete.
// sem is released before spawning child splits so workers cannot deadlock.
func listWorkflowRunsSegment(ctx context.Context, cancel context.CancelFunc, sem chan struct{}, endpoint string, left, right time.Time, params [][2]string) ([]actionsRun, error) {
	if err := acquireSem(ctx, sem); err != nil {
		return nil, err
	}
	query := make([][2]string, 1+len(params))
	query[0] = [2]string{"created", isoSeconds(left) + ".." + isoSeconds(right)}
	copy(query[1:], params)
	runs, err := ghRepoList[actionsRun](ctx, endpoint, "workflow_runs", query...)
	<-sem
	var incomplete *incompleteError
	if !errors.As(err, &incomplete) || right.Sub(left) < 2*time.Minute {
		if err != nil {
			cancel()
		}
		return runs, err
	}
	middle := left.Add(right.Sub(left) / 2)
	var (
		first, second []actionsRun
		err1, err2    error
		wg            sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		second, err2 = listWorkflowRunsSegment(ctx, cancel, sem, endpoint, middle, right, params)
	}()
	first, err1 = listWorkflowRunsSegment(ctx, cancel, sem, endpoint, left, middle, params)
	wg.Wait()
	if err := pickFirstRealError([]error{err1, err2}); err != nil {
		return nil, err
	}
	return append(first, second...), nil
}

// listWorkflowRuns lists the runs of a workflow file (all workflows when
// "") created in [start, end), in week-long windows that are halved while
// GitHub's result is incomplete.
func listWorkflowRuns(ctx context.Context, start, end time.Time, workflow string, params ...[2]string) ([]actionsRun, error) {
	endpoint := "actions/runs"
	if workflow != "" {
		endpoint = "actions/workflows/" + workflow + "/runs"
	}
	ranges := weeklyRanges(start, end)
	if len(ranges) == 0 {
		return nil, nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, workflowListWorkers)
	batches := make([][]actionsRun, len(ranges))
	errs := make([]error, len(ranges))
	var wg sync.WaitGroup
	for i, r := range ranges {
		wg.Add(1)
		go func(i int, left, right time.Time) {
			defer wg.Done()
			batches[i], errs[i] = listWorkflowRunsSegment(runCtx, cancel, sem, endpoint, left, right, params)
		}(i, r[0], r[1])
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := pickFirstRealError(errs); err != nil {
		return nil, err
	}
	return dedupActionsRuns(batches), nil
}

// listWorkflowsRuns lists runs for each workflow file (per configured event
// when tests.workflow_events names some), flattening all (workflow, event,
// 7d-window) fetches onto one shared bounded semaphore.
func listWorkflowsRuns(ctx context.Context, workflows []string, start, end time.Time) ([]actionsRun, error) {
	ranges := weeklyRanges(start, end)
	if len(workflows) == 0 || len(ranges) == 0 {
		return nil, nil
	}
	type task struct {
		groupIdx  int
		windowIdx int
		endpoint  string
		left      time.Time
		right     time.Time
		params    [][2]string
	}
	var tasks []task
	groupCount := 0
	for _, workflow := range workflows {
		endpoint := "actions/runs"
		if workflow != "" {
			endpoint = "actions/workflows/" + workflow + "/runs"
		}
		events := P.Cfg.Tests.WorkflowEvents[workflow]
		if len(events) == 0 {
			g := groupCount
			groupCount++
			for wi, r := range ranges {
				tasks = append(tasks, task{groupIdx: g, windowIdx: wi, endpoint: endpoint, left: r[0], right: r[1]})
			}
			continue
		}
		for _, event := range events {
			g := groupCount
			groupCount++
			params := [][2]string{{"event", event}}
			for wi, r := range ranges {
				tasks = append(tasks, task{groupIdx: g, windowIdx: wi, endpoint: endpoint, left: r[0], right: r[1], params: params})
			}
		}
	}
	groupBatches := make([][][]actionsRun, groupCount)
	for g := range groupBatches {
		groupBatches[g] = make([][]actionsRun, len(ranges))
	}
	errs := make([]error, len(tasks))
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, workflowListWorkers)
	var wg sync.WaitGroup
	for ti, t := range tasks {
		wg.Add(1)
		go func(ti int, t task) {
			defer wg.Done()
			groupBatches[t.groupIdx][t.windowIdx], errs[ti] = listWorkflowRunsSegment(runCtx, cancel, sem, t.endpoint, t.left, t.right, t.params)
		}(ti, t)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := pickFirstRealError(errs); err != nil {
		return nil, err
	}
	var out []actionsRun
	for _, batches := range groupBatches {
		out = append(out, dedupActionsRuns(batches)...)
	}
	return out, nil
}

// ---- Jobs API ----

// jobsAPIHost is the Jobs API origin (a test server in tests).
var jobsAPIHost = "https://api.github.com"

// jobsAPI reuses HTTPS connections for thousands of immutable GETs and
// throttles the initial backfill.
type jobsAPI struct {
	token  string
	client *http.Client
	mu     sync.Mutex
	next   time.Time
}

// newGitHubHTTPClient returns a persistent HTTP/2 client derived from
// http.DefaultTransport. Cross-origin redirects strip Authorization so bearer
// tokens are never leaked to Azure Blob Storage or other redirect targets.
func newGitHubHTTPClient(timeout time.Duration) *http.Client {
	var rt http.RoundTripper = http.DefaultTransport
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := tr.Clone()
		cloned.ForceAttemptHTTP2 = true
		if cloned.MaxIdleConns < 64 {
			cloned.MaxIdleConns = 64
		}
		if cloned.MaxIdleConnsPerHost < 32 {
			cloned.MaxIdleConnsPerHost = 32
		}
		if cloned.IdleConnTimeout == 0 {
			cloned.IdleConnTimeout = 90 * time.Second
		}
		rt = cloned
	}
	return &http.Client{
		Transport: rt,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if len(via) > 0 {
				orig := via[0].URL
				if req.URL.Scheme != orig.Scheme || !strings.EqualFold(req.URL.Host, orig.Host) {
					req.Header.Del("Authorization")
				}
			}
			return nil
		},
	}
}

// newJobsAPI reads the gh token.
func newJobsAPI(ctx context.Context) (*jobsAPI, error) {
	r, err := runCaptureIn(ctx, []string{"gh", "auth", "token", "--hostname", "github.com"}, CmdOpts{Dir: P.Checkout})
	if err == nil {
		err = checkExit(r)
	}
	if err != nil {
		return nil, err
	}
	return &jobsAPI{token: strings.TrimSpace(r.Stdout), client: newGitHubHTTPClient(20 * time.Second)}, nil
}

// page GETs one page and reports whether a next page exists. It retries
// connection failures and rate limits up to three attempts.
func (a *jobsAPI) page(ctx context.Context, path string) ([]byte, bool, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		a.mu.Lock()
		now := app.Clock.Now()
		wait := max(a.next.Sub(now), 0)
		a.next = now.Add(wait + 105*time.Millisecond)
		a.mu.Unlock()
		if err := sleepContext(ctx, wait); err != nil {
			return nil, false, err
		}
		req, err := http.NewRequestWithContext(ctx, "GET", jobsAPIHost+path, nil)
		if err != nil {
			return nil, false, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "pr-coordinator-tests-inventory")
		req.Header.Set("Authorization", "Bearer "+a.token)
		resp, err := a.client.Do(req)
		var body []byte
		if err == nil {
			body, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			lastErr = fmt.Errorf("Jobs API connection failed: %w", err)
			continue
		}
		if resp.StatusCode == http.StatusOK {
			return body, strings.Contains(resp.Header.Get("Link"), `rel="next"`), nil
		}
		lastErr = fmt.Errorf("Jobs API HTTP %d", resp.StatusCode)
		retryAfter := resp.Header.Get("Retry-After")
		switch resp.StatusCode {
		case 429, 502, 503, 504:
		default:
			if retryAfter == "" {
				return nil, false, lastErr
			}
		}
		delay := 3 * time.Second
		if n, err := strconv.ParseUint(retryAfter, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
			delay = time.Duration(min(n, 90)) * time.Second // n is the maximum on ErrRange
		}
		a.mu.Lock()
		if until := app.Clock.Now().Add(delay); until.After(a.next) {
			a.next = until
		}
		a.mu.Unlock()
	}
	return nil, false, lastErr
}

// Jobs returns the jobs of one run attempt.
func (a *jobsAPI) Jobs(ctx context.Context, runID int64, attempt int) ([]actionsJob, error) {
	jobs := []actionsJob{}
	for n, more := 1, true; more; n++ {
		body, next, err := a.page(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/attempts/%d/jobs?per_page=100&page=%d", P.Repo, runID, attempt, n))
		if err != nil {
			return nil, err
		}
		var page struct {
			Jobs []actionsJob `json:"jobs"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("Jobs API: %w", err)
		}
		jobs = append(jobs, page.Jobs...)
		more = next
	}
	return jobs, nil
}

// jobsSource lists the jobs of a run attempt.
type jobsSource interface {
	Jobs(ctx context.Context, runID int64, attempt int) ([]actionsJob, error)
}

// attemptPath is the cache file of a run attempt's jobs.
func attemptPath(runID int64, attempt int) string {
	return filepath.Join(testsInventoryRunCache(), fmt.Sprintf("%d-%d.json", runID, attempt))
}

// readAttempt reads a cached attempt; ok is false when it is not cached.
func readAttempt(runID int64, attempt int) (jobs []actionsJob, ok bool, err error) {
	err = state.ReadJSON(attemptPath(runID, attempt), &jobs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return jobs, err == nil, err
}

// runAttempts loads or fetches every finished attempt of a run. Attempts
// that cannot be fetched are described in failures.
func runAttempts(ctx context.Context, run *actionsRun, source jobsSource) (map[int][]actionsJob, []string, error) {
	attempts := map[int][]actionsJob{}
	var failures []string
	for attempt := 1; attempt <= run.lastAttempt(); attempt++ {
		if attempt == run.RunAttempt && (run.Status != "completed" || run.Conclusion == "skipped") {
			continue
		}
		jobs, ok, err := readAttempt(run.ID, attempt)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			jobs, err = source.Jobs(ctx, run.ID, attempt)
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if err != nil {
				failures = append(failures, fmt.Sprintf("%d/%d: %v", run.ID, attempt, err))
				continue
			}
			if err := saveCacheJSON(attemptPath(run.ID, attempt), jobs); err != nil {
				return nil, nil, err
			}
		}
		attempts[attempt] = jobs
	}
	return attempts, failures, nil
}

// fetchActivity lists the activity window and collects its jobs.
func fetchActivity(ctx context.Context, now time.Time) ([]actionsRun, []string, error) {
	files, err := globPaths(P.Checkout, P.Cfg.Tests.WorkflowGlob)
	if err != nil {
		return nil, nil, err
	}
	workflows := make([]string, len(files))
	for i, file := range files {
		workflows[i] = filepath.Base(file)
	}
	runs, err := listWorkflowsRuns(ctx, workflows, now.Add(-days(P.Cfg.Tests.ActivityDays)), now)
	if err != nil {
		return nil, nil, err
	}
	if err := saveCompactJSON(testsInventoryRunList(), activitySnapshot{CollectedAt: isoSeconds(now), Runs: runs}); err != nil {
		return nil, nil, err
	}
	return collectAttempts(ctx, runs)
}

// collectAttempts fetches the job attempts of each run with 14 workers,
// prioritized workflows first, and stores them on the runs.
func collectAttempts(ctx context.Context, runs []actionsRun) ([]actionsRun, []string, error) {
	if err := os.MkdirAll(testsInventoryRunCache(), 0o777); err != nil {
		return nil, nil, err
	}
	skipped := 0
	for _, r := range runs {
		if r.Conclusion == "skipped" {
			skipped++
		}
	}
	fmt.Fprintf(app.Stdout, "Listed %d workflow records (%d entirely skipped)\n", len(runs), skipped)
	flushStdout()
	source, err := newJobsAPI(ctx)
	if err != nil {
		return nil, nil, err
	}
	priority := P.Cfg.Tests.PriorityWorkflows
	order := make([]int, len(runs))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		pa, pb := slices.Contains(priority, runs[a].workflow()), slices.Contains(priority, runs[b].workflow())
		if pa != pb {
			if pa {
				return -1
			}
			return 1
		}
		return cmp.Compare(runs[a].CreatedAt, runs[b].CreatedAt)
	})
	var mu sync.Mutex
	failures := []string{}
	done := 0
	err = parallel(len(order), 14, func(i int) error {
		run := &runs[order[i]]
		attempts, errs, err := runAttempts(ctx, run, source)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		run.Attempts = attempts
		failures = append(failures, errs...)
		if done++; done%250 == 0 {
			fmt.Fprintf(app.Stdout, "Jobs checked for %d/%d workflows (%d errors)\n", done, len(runs), len(failures))
			flushStdout()
		}
		return nil
	})
	return runs, failures, err
}

// activityMeta holds the top-level metadata of a streamed activity snapshot.
type activityMeta struct {
	CollectedAt string
	Partial     bool
	ErrorCount  int
}

// streamActivity streams the complete activity snapshot one run at a time, or
// assembles runs in bounded parallel batches from the run list and cached
// attempt files so peak memory stays small.
func streamActivity(onRun func(run *actionsRun) error) (activityMeta, error) {
	actPath := testsInventoryActivity()
	f, err := os.Open(actPath)
	if err == nil {
		defer f.Close()
		return streamActivityFile(actPath, f, onRun)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return activityMeta{}, err
	}
	var live activitySnapshot
	if err := state.ReadJSON(testsInventoryRunList(), &live); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return activityMeta{}, nil
		}
		return activityMeta{}, err
	}
	const batchSize = 128
	workers := min(8, max(1, runtime.GOMAXPROCS(0)))
	for start := 0; start < len(live.Runs); start += batchSize {
		end := min(start+batchSize, len(live.Runs))
		batch := live.Runs[start:end]
		if err := parallel(len(batch), workers, func(j int) error {
			run := &batch[j]
			last := run.lastAttempt()
			attempts := map[int][]actionsJob{}
			for attempt := 1; attempt <= last; attempt++ {
				if attempt == run.RunAttempt && run.Conclusion == "skipped" {
					continue
				}
				jobs, ok, err := readAttempt(run.ID, attempt)
				if err != nil {
					return err
				}
				if ok {
					attempts[attempt] = jobs
				}
			}
			run.Attempts = attempts
			return nil
		}); err != nil {
			return activityMeta{}, err
		}
		for j := range batch {
			if err := onRun(&batch[j]); err != nil {
				return activityMeta{}, err
			}
			batch[j].Attempts = nil
		}
	}
	return activityMeta{CollectedAt: live.CollectedAt, Partial: true, ErrorCount: len(live.Errors)}, nil
}

func streamActivityFile(path string, f *os.File, onRun func(run *actionsRun) error) (activityMeta, error) {
	var meta activityMeta
	dec := json.NewDecoder(bufio.NewReaderSize(f, 256*1024))
	tok, err := dec.Token()
	if err != nil {
		return meta, fmt.Errorf("%s: %w", path, err)
	}
	if tok == nil {
		return meta, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return meta, fmt.Errorf("%s: expected JSON object", path)
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return meta, fmt.Errorf("%s: %w", path, err)
		}
		key, _ := keyTok.(string)
		switch key {
		case "collected_at":
			if err := dec.Decode(&meta.CollectedAt); err != nil {
				return meta, fmt.Errorf("%s: %w", path, err)
			}
		case "errors":
			var errs []string
			if err := dec.Decode(&errs); err != nil {
				return meta, fmt.Errorf("%s: %w", path, err)
			}
			meta.ErrorCount = len(errs)
		case "runs":
			rtok, err := dec.Token()
			if err != nil {
				return meta, fmt.Errorf("%s: %w", path, err)
			}
			if rtok == nil {
				continue
			}
			if d, ok := rtok.(json.Delim); !ok || d != '[' {
				return meta, fmt.Errorf("%s: expected runs array", path)
			}
			for dec.More() {
				var run actionsRun
				if err := dec.Decode(&run); err != nil {
					return meta, fmt.Errorf("%s: %w", path, err)
				}
				if err := onRun(&run); err != nil {
					return meta, err
				}
			}
			if _, err := dec.Token(); err != nil { // closing ']'
				return meta, fmt.Errorf("%s: %w", path, err)
			}
		default:
			var discard json.RawMessage
			if err := dec.Decode(&discard); err != nil {
				return meta, fmt.Errorf("%s: %w", path, err)
			}
		}
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return meta, fmt.Errorf("%s: %w", path, err)
	}
	return meta, nil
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
	var saved activitySnapshot
	if *resumeJobs {
		if err := state.ReadJSON(testsInventoryRunList(), &saved); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return cl.Fail(usagef("no saved run list; use --jobs-only first"))
			}
			return commandFailed(context.Background(), err)
		}
	}
	ctx, stop := signalContext()
	defer stop()
	if err := testsInventory(ctx, *jobsOnly, *refresh, *annotations, *resumeJobs, saved); err != nil {
		return commandFailed(ctx, err)
	}
	return 0
}

func testsInventory(ctx context.Context, jobsOnly, refresh, annotations, resumeJobs bool, saved activitySnapshot) error {
	if jobsOnly || refresh || resumeJobs {
		activity := activitySnapshot{Errors: []string{}}
		var err error
		if resumeJobs {
			activity.CollectedAt = saved.CollectedAt
			activity.Runs, activity.Errors, err = collectAttempts(ctx, saved.Runs)
		} else {
			now := app.Clock.Now().UTC()
			activity.CollectedAt = isoSeconds(now)
			activity.Runs, activity.Errors, err = fetchActivity(ctx, now)
		}
		if err != nil {
			return err
		}
		if err := saveCompactJSON(testsInventoryActivity(), activity); err != nil {
			return err
		}
		fmt.Fprintf(app.Stdout, "Collected %d runs; %d unavailable job attempts.\n", len(activity.Runs), len(activity.Errors))
		flushStdout()
	}
	if refresh {
		if err := refreshReports(ctx, false); err != nil {
			return err
		}
	}
	if jobsOnly || resumeJobs {
		return nil
	}
	snapshot, err := buildTestsSnapshot(ctx, annotations || refresh)
	if err != nil {
		return err
	}
	fmt.Fprintf(app.Stdout, "Wrote %s: %d job families, %d test IDs\n", filepath.Base(testsInventoryCache()),
		len(snapshot.Jobs), len(snapshot.Evidence.Tests))
	return nil
}

// ---- helpers shared by the evidence modules ----

// parallel runs fn(0..n-1) on up to workers goroutines and returns the
// error of the lowest index that failed.
func parallel(n, workers int, fn func(i int) error) error {
	errs := make([]error, n)
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, n) {
		wg.Go(func() {
			for i := range next {
				errs[i] = fn(i)
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// saveCompactJSON writes v to path as compact JSON, through a synced temporary
// file and rename, creating the parent directory.
func saveCompactJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := state.Marshal(v)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return state.WriteFileAtomic(path, raw)
}

// saveCacheJSON writes v to path as compact JSON atomically without fsync.
// Used for immutable, re-fetchable cache entries (attempt jobs, artifact
// indices/cases, check-run annotations).
func saveCacheJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := state.Marshal(v)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return state.WriteFileAtomicNoSync(path, raw, 0o644)
}

// pathName is the last element of a slash-separated path ("" for none).
func pathName(p string) string {
	p = strings.TrimRight(p, "/")
	name := p[strings.LastIndex(p, "/")+1:]
	if name == "." {
		return ""
	}
	return name
}

// pathStem is a file name without its last extension.
func pathStem(name string) string {
	name = pathName(name)
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		return name[:i]
	}
	return name
}

// globPaths lists the paths under root matching a slash-separated pattern
// whose elements are filepath.Match patterns or "**" (any directories),
// sorted.
func globPaths(root, pattern string) ([]string, error) {
	var segs []string
	for _, s := range strings.Split(pattern, "/") {
		if s != "" && s != "." {
			segs = append(segs, s)
		}
	}
	seen := map[string]bool{}
	var out []string
	var walk func(dir string, segs []string) error
	walk = func(dir string, segs []string) error {
		if len(segs) == 0 {
			if !seen[dir] {
				seen[dir] = true
				out = append(out, dir)
			}
			return nil
		}
		seg := segs[0]
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil // not a directory, or unreadable: no matches
		}
		if seg == "**" {
			if err := walk(dir, segs[1:]); err != nil {
				return err
			}
			for _, e := range entries {
				if e.IsDir() {
					if err := walk(filepath.Join(dir, e.Name()), segs); err != nil {
						return err
					}
				}
			}
			return nil
		}
		for _, e := range entries {
			ok, err := filepath.Match(seg, e.Name())
			if err != nil {
				return fmt.Errorf("invalid pattern %q: %w", pattern, err)
			}
			if !ok {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if len(segs) == 1 || IsDir(p) {
				if err := walk(p, segs[1:]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(root, segs); err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

// joinPath joins b to a unless b is absolute.
func joinPath(a, b string) string {
	if filepath.IsAbs(b) || strings.HasPrefix(b, "/") {
		return filepath.Clean(b)
	}
	return filepath.Join(a, b)
}

// relativeInside returns p relative to base, slash-separated, when p is
// base or inside it.
func relativeInside(p, base string) (string, bool) {
	rel, err := filepath.Rel(base, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	return filepath.ToSlash(rel), true
}

// parentDir is the slash-separated parent of a path.
func parentDir(p string) string { return path.Dir(p) }

// sumFloats adds values.
func sumFloats(values []float64) float64 {
	total := 0.0
	for _, v := range values {
		total += v
	}
	return total
}

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("tests_inventory.json", "tests_inventory_run_list.json", "tests_inventory_activity.json", "tests_inventory_runs/*.json")
