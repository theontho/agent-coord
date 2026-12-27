package prcoord

// Bounded, metadata-only GitHub collection and PR efficiency calculations.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	effRunsConcurrency     = 8
	effSearchConcurrency   = 2
	effTimelineBatch       = 20
	effTimelineConcurrency = 5
	effAttemptsConcurrency = 8
)

// stamp is a JSON time as Unix seconds (0 for null or "").
type stamp float64

func (s *stamp) UnmarshalJSON(b []byte) error {
	var text *string
	if err := json.Unmarshal(b, &text); err != nil {
		return err
	}
	if text == nil || *text == "" {
		*s = 0
		return nil
	}
	v, err := parseStamp(*text)
	*s = stamp(v)
	return err
}

// parseStamp reads an ISO 8601 time as Unix seconds ("" is 0).
func parseStamp(text string) (float64, error) {
	if text == "" {
		return 0, nil
	}
	t, err := parseTimestamp(text)
	return float64(t.UnixMicro()) / 1e6, err
}

// isoUTC formats Unix seconds as UTC "YYYY-MM-DDTHH:MM:SSZ".
func isoUTC(value float64) string {
	return isoSeconds(time.Unix(int64(math.Floor(value)), 0).UTC())
}

type repoID struct {
	ID int64 `json:"id"`
}

// effRun is a workflow run as the efficiency report reads it.
type effRun struct {
	ID                      int64
	Event, Name, Conclusion string
	HeadSHA                 string  `json:"head_sha"`
	HeadBranch              string  `json:"head_branch"`
	RunAttempt              int     `json:"run_attempt"`
	CreatedAt               stamp   `json:"created_at"`
	UpdatedAt               stamp   `json:"updated_at"`
	HeadRepository          *repoID `json:"head_repository"`
	Repository              *repoID `json:"repository"`
	PullRequests            []struct {
		Number int `json:"number"`
		Base   *struct {
			Repo *repoID `json:"repo"`
		} `json:"base"`
	} `json:"pull_requests"`
}

// effAttempt is an earlier attempt of a run.
type effAttempt struct {
	HeadSHA    string `json:"head_sha"`
	Conclusion string `json:"conclusion"`
	UpdatedAt  stamp  `json:"updated_at"`
}

// prTimeline is a PR's fields and review and readiness events.
type prTimeline struct {
	CreatedAt, ClosedAt, MergedAt stamp
	IsDraft                       bool
	HeadRefName, HeadRefOid       string
	HeadRepository                *struct {
		DatabaseID int64 `json:"databaseId"`
	}
	Events []prEvent `json:"events"`
}

type prEvent struct {
	Typename            string `json:"__typename"`
	CreatedAt           stamp
	SubmittedAt         stamp
	IsCopilotCodeReview bool
	AfterCommit         *struct{ Oid string }
	Author              *struct{ Login string }
}

func id64(r *repoID) int64 {
	if r == nil {
		return 0
	}
	return r.ID
}

// efficiencyCert is one certification of a PR head.
type efficiencyCert struct {
	SHA        string
	Start, End float64
}

// metricValues are report metrics by name (nil when unavailable).
type metricValues map[string]*float64

func num(x float64) *float64 { return &x }

// GitHub counts and bounds the report's API calls. API and CollectFunc
// replace the GitHub calls in tests.
type GitHub struct {
	Project         *Project
	Calls           int
	MissingAttempts int
	calls           atomic.Int64
	missingAttempts atomic.Int64
	API             func(ctx context.Context, path string, args ...string) ([]byte, error)
	CollectFunc     func(lo, hi int, certs map[int][]efficiencyCert) (metricValues, error)
}

func (g *GitHub) syncFromExported() {
	if int64(g.Calls) > g.calls.Load() {
		g.calls.Store(int64(g.Calls))
	}
	if int64(g.MissingAttempts) > g.missingAttempts.Load() {
		g.missingAttempts.Store(int64(g.MissingAttempts))
	}
}

func (g *GitHub) syncToExported() {
	g.Calls = int(g.calls.Load())
	g.MissingAttempts = int(g.missingAttempts.Load())
}

// errMissingAttempt marks an earlier run attempt GitHub no longer has.
var errMissingAttempt = errors.New("missing attempt")

// api runs one gh api call and returns its JSON output.
func (g *GitHub) api(ctx context.Context, path string, args ...string) ([]byte, error) {
	if g.API != nil {
		return g.API(ctx, path, args...)
	}
	if g.calls.Add(1) > 1500 {
		return nil, errors.New("efficiency report exceeded 1,500 GitHub calls")
	}
	r, err := runCapture(ctx, append([]string{"gh", "api", path}, args...), 90*time.Second)
	if err != nil {
		return nil, err
	}
	if r.Code != 0 {
		if strings.Contains(path, "/attempts/") && strings.Contains(r.Stderr, "HTTP 404") {
			g.missingAttempts.Add(1)
			return nil, errMissingAttempt
		}
		msg := []rune(strings.TrimSpace(r.Stderr))
		return nil, errors.New("GitHub report request failed: " + string(msg[:min(300, len(msg))]))
	}
	return []byte(r.Stdout), nil
}

// get decodes one API call into v.
func (g *GitHub) get(ctx context.Context, v any, path string, args ...string) error {
	raw, err := g.api(ctx, path, args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// Window reads an inclusive second-resolution API range [lo, hi), split
// before the 1,000-result cap, and returns the rows of field key.
func (g *GitHub) Window(ctx context.Context, path, key, parameter string, lo, hi int, prefix string) ([]json.RawMessage, error) {
	g.syncFromExported()
	defer g.syncToExported()
	limit := effRunsConcurrency
	if strings.HasPrefix(path, "search/") {
		limit = effSearchConcurrency
	}
	sem := make(chan struct{}, limit)
	return g.windowWithSem(ctx, path, key, parameter, lo, hi, prefix, sem)
}

func (g *GitHub) windowWithSem(ctx context.Context, path, key, parameter string, lo, hi int, prefix string, sem chan struct{}) ([]json.RawMessage, error) {
	acquire := func(c context.Context) error {
		if sem == nil {
			return c.Err()
		}
		select {
		case sem <- struct{}{}:
			return nil
		case <-c.Done():
			return c.Err()
		}
	}
	release := func() {
		if sem != nil {
			<-sem
		}
	}

	query := [][2]string{{parameter, prefix + isoUTC(float64(lo)) + ".." + isoUTC(float64(hi-1))}, {"per_page", "100"}}
	var page map[string]json.RawMessage
	var head struct {
		Count      int  `json:"total_count"`
		Incomplete bool `json:"incomplete_results"`
	}
	if err := acquire(ctx); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	raw, err := g.api(ctx, path+"?"+queryString(query...))
	release()
	if err == nil {
		err = errors.Join(json.Unmarshal(raw, &page), json.Unmarshal(raw, &head))
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if head.Count >= 1000 || head.Incomplete {
		middle := (lo + hi) / 2
		if middle == lo {
			return nil, fmt.Errorf("incomplete GitHub results for %s at %s", path, isoUTC(float64(lo)))
		}
		splitCtx, cancelSplit := context.WithCancel(ctx)
		defer cancelSplit()
		var first, second []json.RawMessage
		var err1, err2 error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			first, err1 = g.windowWithSem(splitCtx, path, key, parameter, lo, middle, prefix, sem)
			if err1 != nil {
				cancelSplit()
			}
		}()
		go func() {
			defer wg.Done()
			second, err2 = g.windowWithSem(splitCtx, path, key, parameter, middle, hi, prefix, sem)
			if err2 != nil {
				cancelSplit()
			}
		}()
		wg.Wait()
		if err := firstPoolErr(ctx, err1, err2); err != nil {
			return nil, err
		}
		return append(first, second...), nil
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(cmpRaw(page[key]), &rows); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	totalPages := (head.Count + 99) / 100
	if totalPages > 1 {
		type pageRes struct {
			rows []json.RawMessage
			err  error
		}
		extra := make([]pageRes, totalPages-1)
		pageCtx, cancelPages := context.WithCancel(ctx)
		defer cancelPages()
		var wg sync.WaitGroup
		for number := 2; number <= totalPages; number++ {
			wg.Add(1)
			go func(pageNum int) {
				defer wg.Done()
				if err := acquire(pageCtx); err != nil {
					extra[pageNum-2].err = fmt.Errorf("%s: %w", path, err)
					return
				}
				var next map[string]json.RawMessage
				err := g.get(pageCtx, &next, path+"?"+queryString(append(slices.Clone(query), [2]string{"page", strconv.Itoa(pageNum)})...))
				release()
				if err != nil {
					extra[pageNum-2].err = err
					cancelPages()
					return
				}
				var more []json.RawMessage
				if err := json.Unmarshal(cmpRaw(next[key]), &more); err != nil {
					extra[pageNum-2].err = fmt.Errorf("%s: %w", path, err)
					cancelPages()
					return
				}
				extra[pageNum-2].rows = more
			}(number)
		}
		wg.Wait()
		pageErrs := make([]error, len(extra))
		for i, res := range extra {
			pageErrs[i] = res.err
		}
		if err := firstPoolErr(ctx, pageErrs...); err != nil {
			return nil, err
		}
		for _, res := range extra {
			rows = append(rows, res.rows...)
		}
	}
	ids := map[int64]bool{}
	for _, row := range rows {
		var r struct{ ID, Number int64 }
		if err := json.Unmarshal(row, &r); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if key == "items" {
			r.ID = r.Number
		}
		ids[r.ID] = true
	}
	if len(ids) != head.Count {
		return nil, fmt.Errorf("GitHub page counts changed for %s; retry the report", path)
	}
	return rows, nil
}

// cmpRaw is raw, or an empty list when the field is absent.
func cmpRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return json.RawMessage("[]")
	}
	return raw
}

// decodeRows decodes the rows of a window.
func decodeRows[T any](rows []json.RawMessage) ([]T, error) {
	out := make([]T, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Timelines fetches PR fields and review/readiness events, effTimelineBatch
// PRs per query across a bounded worker pool.
func (g *GitHub) Timelines(ctx context.Context, numbers []int) (map[int]*prTimeline, error) {
	g.syncFromExported()
	defer g.syncToExported()
	numbers = slices.Sorted(slices.Values(numbers))
	output := map[int]*prTimeline{}
	if len(numbers) == 0 {
		return output, nil
	}
	chunks := slices.Collect(slices.Chunk(numbers, effTimelineBatch))
	type chunkRes struct {
		prs map[int]*prTimeline
		err error
	}
	results := make([]chunkRes, len(chunks))
	tlCtx, cancelTL := context.WithCancel(ctx)
	defer cancelTL()
	workers := min(len(chunks), effTimelineConcurrency)
	ch := make(chan int, len(chunks))
	for i := range chunks {
		ch <- i
	}
	close(ch)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range ch {
				if err := tlCtx.Err(); err != nil {
					results[idx].err = err
					continue
				}
				local := map[int]*prTimeline{}
				cursors := map[int]string{}
				for _, n := range chunks[idx] {
					cursors[n] = ""
				}
				var chunkErr error
				for len(cursors) > 0 {
					var fields []string
					for _, n := range slices.Sorted(maps.Keys(cursors)) {
						after := ""
						if c := cursors[n]; c != "" {
							quoted, _ := json.Marshal(c)
							after = ",after:" + string(quoted)
						}
						fields = append(fields, strings.NewReplacer("NUMBER", strconv.Itoa(n), "AFTER", after).Replace(efficiencyGithubTimeline))
					}
					var result struct {
						Errors json.RawMessage `json:"errors"`
						Data   struct {
							Repository map[string]*struct {
								prTimeline
								TimelineItems struct {
									PageInfo struct {
										HasNextPage bool   `json:"hasNextPage"`
										EndCursor   string `json:"endCursor"`
									} `json:"pageInfo"`
									Nodes []*prEvent `json:"nodes"`
								} `json:"timelineItems"`
							} `json:"repository"`
						} `json:"data"`
					}
					if err := g.get(tlCtx, &result, "graphql", "-f", "query="+g.Project.GraphQL(strings.Join(fields, " "))); err != nil {
						chunkErr = err
						break
					}
					if len(result.Errors) > 0 && string(result.Errors) != "null" && string(result.Errors) != "[]" {
						chunkErr = fmt.Errorf("GitHub PR timeline failed: %s", result.Errors)
						break
					}
					pending := map[int]string{}
					for n, cursor := range cursors {
						pr := result.Data.Repository["p"+strconv.Itoa(n)]
						if pr == nil {
							chunkErr = fmt.Errorf("GitHub PR timeline lacks PR %d", n)
							break
						}
						target, ok := local[n]
						if !ok {
							target = &pr.prTimeline
							target.Events = []prEvent{}
							local[n] = target
						}
						for _, e := range pr.TimelineItems.Nodes {
							if e != nil {
								target.Events = append(target.Events, *e)
							}
						}
						if info := pr.TimelineItems.PageInfo; info.HasNextPage {
							if info.EndCursor == "" || info.EndCursor == cursor {
								chunkErr = fmt.Errorf("PR %d returned an invalid timeline cursor", n)
								break
							}
							pending[n] = info.EndCursor
						}
					}
					if chunkErr != nil {
						break
					}
					cursors = pending
				}
				if chunkErr != nil {
					results[idx].err = chunkErr
					cancelTL()
					continue
				}
				results[idx].prs = local
			}
		}()
	}
	wg.Wait()
	tlErrs := make([]error, len(chunks))
	for i, res := range results {
		tlErrs[i] = res.err
	}
	if err := firstPoolErr(ctx, tlErrs...); err != nil {
		return nil, err
	}
	for _, res := range results {
		maps.Copy(output, res.prs)
	}
	return output, nil
}

// Collect gathers runs and PR timelines for [lo, hi) and evaluates them.
func (g *GitHub) Collect(ctx context.Context, lo, hi int, certs map[int][]efficiencyCert) (metricValues, error) {
	if g.CollectFunc != nil {
		return g.CollectFunc(lo, hi, certs)
	}
	g.syncFromExported()
	defer g.syncToExported()

	path := "repos/" + g.Project.Repo + "/actions/runs"
	type dayRange struct{ start, end int }
	var days []dayRange
	for start := lo; start < hi; start += 86400 {
		days = append(days, dayRange{start, min(start+86400, hi)})
	}
	dayRuns := make([][]effRun, len(days))
	dayErrs := make([]error, len(days))
	qualifiers := []string{"closed", "updated"}
	searchItems := make([][]prRef, len(qualifiers))
	searchErrs := make([]error, len(qualifiers))

	runsSem := make(chan struct{}, effRunsConcurrency)
	searchSem := make(chan struct{}, effSearchConcurrency)

	collectCtx, cancelCollect := context.WithCancel(ctx)
	defer cancelCollect()

	var wg sync.WaitGroup
	for i, d := range days {
		wg.Add(1)
		go func(idx int, dr dayRange) {
			defer wg.Done()
			rows, err := g.windowWithSem(collectCtx, path, "workflow_runs", "created", dr.start, dr.end, "", runsSem)
			if err != nil {
				dayErrs[idx] = err
				cancelCollect()
				return
			}
			batch, err := decodeRows[effRun](rows)
			if err != nil {
				dayErrs[idx] = fmt.Errorf("%s: %w", path, err)
				cancelCollect()
				return
			}
			dayRuns[idx] = batch
		}(i, d)
	}
	// Recently updated PRs cover active branches whose runs omit pull_requests.
	// Concurrency is strictly capped at effSearchConcurrency (<= 2) via searchSem.
	for i, qualifier := range qualifiers {
		wg.Add(1)
		go func(idx int, q string) {
			defer wg.Done()
			rows, err := g.windowWithSem(collectCtx, "search/issues", "items", "q", lo, hi, "repo:"+g.Project.Repo+" is:pr "+q+":", searchSem)
			if err != nil {
				searchErrs[idx] = err
				cancelCollect()
				return
			}
			items, err := decodeRows[prRef](rows)
			if err != nil {
				searchErrs[idx] = err
				cancelCollect()
				return
			}
			searchItems[idx] = items
		}(i, qualifier)
	}
	wg.Wait()

	if err := firstPoolErr(ctx, append(slices.Clone(dayErrs), searchErrs...)...); err != nil {
		return nil, err
	}
	var runs []effRun
	for i := range days {
		runs = append(runs, dayRuns[i]...)
	}
	numbers := map[int]bool{}
	for n := range certs {
		numbers[n] = true
	}
	for i := range qualifiers {
		for _, item := range searchItems[i] {
			numbers[item.Number] = true
		}
	}
	for _, run := range runs {
		for _, pr := range run.PullRequests {
			var base *repoID
			if pr.Base != nil {
				base = pr.Base.Repo
			}
			if id64(base) == id64(run.Repository) {
				numbers[pr.Number] = true
			}
		}
	}
	prs, err := g.Timelines(ctx, slices.Collect(maps.Keys(numbers)))
	if err != nil {
		return nil, err
	}
	attempt := func(run *effRun, number int) (effAttempt, error) {
		var a effAttempt
		err := g.get(ctx, &a, fmt.Sprintf("%s/%d/attempts/%d", path, run.ID, number))
		if errors.Is(err, errMissingAttempt) {
			return effAttempt{}, nil
		}
		return a, err
	}
	return evaluateEfficiency(prs, runs, attempt, lo, hi, certs)
}

type efficiencyPush struct {
	kind int // 0 force push, 1 synchronize run, 2 branch push run
	at   float64
	sha  string
}

type readiness struct {
	first float64
	// transitions are (time, ready) pairs in time order, drafts first.
	transitions []efficiencyTransition
}

type efficiencyTransition struct {
	at    float64
	ready bool
}

type branchKey struct {
	repo int64
	name string
}

var synchronizeRe = regexp.MustCompile(`/\s*synchronize\s*/`)

// evaluateEfficiency computes review, push, supersession and rerun metrics
// for [lo, hi). attempt reads an earlier attempt of a run.
func evaluateEfficiency(prs map[int]*prTimeline, runs []effRun, attempt func(*effRun, int) (effAttempt, error),
	lo, hi int, certs map[int][]efficiencyCert) (metricValues, error) {
	flo, fhi := float64(lo), float64(hi)
	counts := map[string]int{"merged_prs": 0, "review_prs_at_least_4": 0, "pushes_after_ready": 0,
		"superseded_hosted_runs": 0, "superseded_certifications": 0, "rerun_only_passes": 0}
	branches := map[branchKey][]int{}
	heads := map[string][]int{}
	pushes := map[int][]efficiencyPush{}
	ready := map[int]readiness{}
	var reviews []float64
	for _, n := range slices.Sorted(maps.Keys(prs)) {
		pr := prs[n]
		var repo int64
		if pr.HeadRepository != nil {
			repo = pr.HeadRepository.DatabaseID
		}
		branches[branchKey{repo, pr.HeadRefName}] = append(branches[branchKey{repo, pr.HeadRefName}], n)
		heads[pr.HeadRefOid] = append(heads[pr.HeadRefOid], n)
		var readyAt, draftAt []float64
		for _, e := range pr.Events {
			switch e.Typename {
			case "ReadyForReviewEvent":
				readyAt = append(readyAt, float64(e.CreatedAt))
			case "ConvertToDraftEvent":
				draftAt = append(draftAt, float64(e.CreatedAt))
			case "HeadRefForcePushedEvent":
				if e.AfterCommit != nil {
					pushes[n] = append(pushes[n], efficiencyPush{0, float64(e.CreatedAt), e.AfterCommit.Oid})
				}
			}
		}
		slices.Sort(readyAt)
		slices.Sort(draftAt)
		var initiallyDraft bool
		if len(readyAt) > 0 && len(draftAt) > 0 {
			initiallyDraft = readyAt[0] <= draftAt[0]
		} else {
			initiallyDraft = len(readyAt) > 0 || (pr.IsDraft && len(draftAt) == 0)
		}
		info := readiness{first: float64(pr.CreatedAt)}
		if initiallyDraft {
			info.first = 0
			if len(readyAt) > 0 {
				info.first = readyAt[0]
			}
		}
		for _, at := range draftAt {
			info.transitions = append(info.transitions, efficiencyTransition{at, false})
		}
		for _, at := range readyAt {
			info.transitions = append(info.transitions, efficiencyTransition{at, true})
		}
		slices.SortStableFunc(info.transitions, func(a, b efficiencyTransition) int {
			if a.at < b.at {
				return -1
			}
			if a.at > b.at {
				return 1
			}
			return 0
		})
		ready[n] = info
		merge := float64(pr.MergedAt)
		if flo <= merge && merge < fhi {
			rounds := 0
			for _, e := range pr.Events {
				submitted := float64(e.SubmittedAt)
				if e.Typename != "PullRequestReview" || !(0 < submitted && submitted <= merge) {
					continue
				}
				if e.IsCopilotCodeReview || (e.Author != nil && strings.Contains(strings.ToLower(e.Author.Login), "copilot")) {
					rounds++
				}
			}
			reviews = append(reviews, float64(rounds))
			counts["merged_prs"]++
			if rounds >= 4 {
				counts["review_prs_at_least_4"]++
			}
		}
	}

	eligible := func(group []int, at float64) []int {
		var out []int
		for _, n := range group {
			pr := prs[n]
			if !slices.Contains(out, n) && float64(pr.CreatedAt) <= at && (pr.ClosedAt == 0 || at <= float64(pr.ClosedAt)) {
				out = append(out, n)
			}
		}
		return out
	}
	type match struct {
		n   int
		run *effRun
	}
	var matched []match
	for i := range runs {
		run := &runs[i]
		switch run.Event {
		case "pull_request", "pull_request_target", "dynamic", "push":
		default:
			continue
		}
		at := float64(run.CreatedAt)
		var direct []int
		for _, pr := range run.PullRequests {
			if prs[pr.Number] == nil {
				continue
			}
			var base *repoID
			if pr.Base != nil {
				base = pr.Base.Repo
			}
			if base == nil || id64(base) == id64(run.Repository) {
				direct = append(direct, pr.Number)
			}
		}
		branch := branches[branchKey{id64(run.HeadRepository), run.HeadBranch}]
		groups := [][]int{branch}
		if run.Event != "push" {
			groups = [][]int{direct, branch, heads[run.HeadSHA]}
		}
		found := -1
		for _, group := range groups {
			if e := eligible(group, at); len(e) == 1 {
				found = e[0]
				break
			}
		}
		if found < 0 {
			continue
		}
		if (run.Event == "push" && run.HeadBranch != "main" && run.HeadBranch != "master") ||
			(run.Event == "pull_request" && synchronizeRe.MatchString(run.Name)) {
			kind := 1
			if run.Event == "push" {
				kind = 2
			}
			pushes[found] = append(pushes[found], efficiencyPush{kind, at, run.HeadSHA})
		}
		matched = append(matched, match{found, run})
	}

	keptPushes := map[int][]efficiencyPush{}
	for _, n := range slices.Sorted(maps.Keys(pushes)) {
		rows := slices.Clone(pushes[n])
		slices.SortStableFunc(rows, func(a, b efficiencyPush) int {
			switch {
			case a.kind != b.kind:
				return a.kind - b.kind
			case a.at < b.at:
				return -1
			case a.at > b.at:
				return 1
			}
			return strings.Compare(a.sha, b.sha)
		})
		var kept []efficiencyPush
		for _, row := range rows {
			if slices.ContainsFunc(kept, func(k efficiencyPush) bool { return k.sha == row.sha && math.Abs(k.at-row.at) < 300 }) {
				continue
			}
			kept = append(kept, row)
			if first := ready[n].first; first != 0 && first < row.at && flo <= row.at && row.at < fhi {
				counts["pushes_after_ready"]++
			}
		}
		keptPushes[n] = kept
	}

	superseded := func(n int, head string, start, end float64) bool {
		same := func(sha string) bool { return sha != "" && strings.HasPrefix(sha, head) }
		for _, k := range keptPushes[n] {
			if start < k.at && k.at <= end && !same(k.sha) {
				return true
			}
		}
		return prs[n].MergedAt != 0 && !same(prs[n].HeadRefOid)
	}

	type rerunCandidate struct {
		run   *effRun
		merge float64
	}
	var rerunCandidates []rerunCandidate
	for _, m := range matched {
		n, run := m.n, m.run
		started, updated := float64(run.CreatedAt), float64(run.UpdatedAt)
		info := ready[n]
		readyAtStart := info.first != 0 && info.first <= started
		for i := len(info.transitions) - 1; i >= 0; i-- {
			if info.transitions[i].at <= started {
				readyAtStart = info.transitions[i].ready
				break
			}
		}
		name := strings.ToLower(run.Name)
		switch run.Conclusion {
		case "", "skipped", "neutral", "action_required":
		default:
			if run.Event == "pull_request" && info.first != 0 && info.first <= started &&
				!strings.HasSuffix(name, "/ draft") && (readyAtStart || strings.HasSuffix(name, "/ ready")) &&
				superseded(n, run.HeadSHA, started, updated) {
				counts["superseded_hosted_runs"]++
			}
		}
		merge := float64(prs[n].MergedAt)
		if merge == 0 || !(flo <= started && started < fhi) || run.Conclusion != "success" || run.RunAttempt <= 1 ||
			run.HeadSHA != prs[n].HeadRefOid || updated > merge {
			continue
		}
		rerunCandidates = append(rerunCandidates, rerunCandidate{run: run, merge: merge})
	}
	if len(rerunCandidates) > 0 {
		type attemptRes struct {
			rerunOnly bool
			err       error
		}
		results := make([]attemptRes, len(rerunCandidates))
		var stop atomic.Bool
		workers := min(len(rerunCandidates), effAttemptsConcurrency)
		ch := make(chan int, len(rerunCandidates))
		for i := range rerunCandidates {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range ch {
					if stop.Load() {
						continue
					}
					cand := rerunCandidates[i]
					for number := cand.run.RunAttempt - 1; number > 0; number-- {
						if stop.Load() {
							break
						}
						past, err := attempt(cand.run, number)
						if err != nil {
							results[i].err = err
							stop.Store(true)
							break
						}
						switch past.Conclusion {
						case "failure", "timed_out", "startup_failure":
						default:
							continue
						}
						if past.HeadSHA == cand.run.HeadSHA && float64(past.UpdatedAt) <= cand.merge {
							results[i].rerunOnly = true
							break
						}
					}
				}
			}()
		}
		wg.Wait()
		for _, res := range results {
			if res.err != nil {
				return nil, res.err
			}
			if res.rerunOnly {
				counts["rerun_only_passes"]++
			}
		}
	}
	for _, n := range slices.Sorted(maps.Keys(certs)) {
		if prs[n] == nil {
			continue
		}
		for _, c := range certs[n] {
			if superseded(n, c.SHA, c.Start, c.End) {
				counts["superseded_certifications"]++
			}
		}
	}
	metrics := metricValues{}
	for k, v := range counts {
		metrics[k] = num(float64(v))
	}
	metrics["review_rounds_p50"], metrics["review_rounds_p90"] = nil, nil
	if len(reviews) > 0 {
		metrics["review_rounds_p50"] = num(Median(reviews))
		metrics["review_rounds_p90"] = num(percentile90(reviews))
	}
	return metrics, nil
}

// percentile90 is the last of the inclusive deciles of values.
func percentile90(values []float64) float64 {
	data := slices.Sorted(slices.Values(values))
	if len(data) == 1 {
		return data[0]
	}
	m := len(data) - 1
	j, delta := 9*m/10, 9*m%10
	return (data[j]*float64(10-delta) + data[j+1]*float64(delta)) / 10
}

// efficiencyGithubTimeline is one PR's GraphQL selection.
const efficiencyGithubTimeline = `
pNUMBER:pullRequest(number:NUMBER) {
  createdAt closedAt mergedAt isDraft headRefName headRefOid headRepository {databaseId}
  timelineItems(first:100 AFTER itemTypes:[
    READY_FOR_REVIEW_EVENT, CONVERT_TO_DRAFT_EVENT, HEAD_REF_FORCE_PUSHED_EVENT,
    PULL_REQUEST_REVIEW
  ]) {
    pageInfo {hasNextPage endCursor}
    nodes {
      __typename
      ... on ReadyForReviewEvent {createdAt}
      ... on ConvertToDraftEvent {createdAt}
      ... on HeadRefForcePushedEvent {createdAt afterCommit {oid}}
      ... on PullRequestReview {submittedAt isCopilotCodeReview author {login}}
    }
  }
}
`
