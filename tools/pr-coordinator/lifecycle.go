package main

// Refresh the coordinator's PR lifecycle snapshot (GitHub + local evidence).

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	lifecycleKinds = "PULL_REQUEST_COMMIT HEAD_REF_FORCE_PUSHED_EVENT READY_FOR_REVIEW_EVENT CONVERT_TO_DRAFT_EVENT " +
		"REVIEW_REQUESTED_EVENT PULL_REQUEST_REVIEW ADDED_TO_MERGE_QUEUE_EVENT REMOVED_FROM_MERGE_QUEUE_EVENT MERGED_EVENT"
	// lifecycleFields has two %s slots: the after: cursor and the item types.
	lifecycleFields = `
createdAt mergedAt closedAt state isDraft headRefName headRefOid title author {login}
timelineItems(first:100 %s itemTypes:[%s]) {
  pageInfo {hasNextPage endCursor}
  nodes {
    __typename
    ... on PullRequestCommit {commit {oid committedDate pushedDate}}
    ... on HeadRefForcePushedEvent {createdAt beforeCommit {oid} afterCommit {oid}}
    ... on ReadyForReviewEvent {createdAt}
    ... on ConvertToDraftEvent {createdAt}
    ... on ReviewRequestedEvent {createdAt requestedReviewer {... on User {login} ... on Bot {login}}}
    ... on PullRequestReview {url createdAt submittedAt state author {login} commit {oid}}
    ... on AddedToMergeQueueEvent {createdAt}
    ... on RemovedFromMergeQueueEvent {createdAt reason}
    ... on MergedEvent {createdAt}
  }
}
`
	lifecycleRun    = "id name head_branch head_sha created_at run_started_at updated_at status conclusion html_url run_attempt"
	lifecycleJob    = "id name created_at started_at completed_at labels conclusion html_url run_attempt status"
	lifecycleCheck  = "id name started_at completed_at details_url conclusion status"
	lifecycleStatus = "context state created_at target_url description"
)

// lifecycleGhRun runs gh for the collector (patched by tests).
var lifecycleGhRun = Run

// lifecycleGh runs gh and returns its output; it panics (as Run does) when
// gh fails.
func lifecycleGh(args ...string) []byte {
	return []byte(lifecycleGhRun(GhArgv(args...), RunOpts{Timeout: 90, Capture: true, Check: true}).Stdout)
}

// lifecycleRest fetches every page of a REST list; query pairs follow
// per_page=100 in order. resultKey names the list in each page, or "" when
// the page is the list.
func lifecycleRest[T any](path, resultKey string, query ...[2]any) ([]T, error) {
	suffix := queryString(append([][2]any{{"per_page", 100}}, query...)...)
	var pages []json.RawMessage
	if err := json.Unmarshal(lifecycleGh("api", "--paginate", "--slurp", fmt.Sprintf("repos/%s/%s?%s", P.Repo, path, suffix)), &pages); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := []T{}
	for _, page := range pages {
		items := page
		if resultKey != "" {
			var m map[string]json.RawMessage
			if err := json.Unmarshal(page, &m); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			items = m[resultKey]
		}
		var list []T
		if len(items) > 0 {
			if err := json.Unmarshal(items, &list); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
		}
		out = append(out, list...)
	}
	return out, nil
}

// ghTimeline is a page of a PR's timeline.
type ghTimeline struct {
	PageInfo struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
	Nodes []ghEvent `json:"nodes"`
}

// ghPRPage is a PR with its first (or next) timeline page.
type ghPRPage struct {
	ghPR
	TimelineItems *ghTimeline `json:"timelineItems"`
}

type lifecycleCursor struct {
	number int
	cursor string
}

// lifecycleGraphql fetches PRs (with a timeline page each) by alias pN.
func lifecycleGraphql(cursors []lifecycleCursor) (map[string]*ghPRPage, error) {
	kinds := strings.Join(strings.Fields(lifecycleKinds), ",")
	fields := make([]string, len(cursors))
	for i, c := range cursors {
		after := ""
		if c.cursor != "" {
			quoted, _ := state.Marshal(c.cursor)
			after = "after:" + string(quoted)
		}
		fields[i] = fmt.Sprintf("p%d:pullRequest(number:%d){%s}", c.number, c.number, fmt.Sprintf(lifecycleFields, after, kinds))
	}
	query := `{repository(owner:"__OWNER__",name:"__REPO__"){` + strings.Join(fields, " ") + "}}"
	query = strings.ReplaceAll(strings.ReplaceAll(query, "__OWNER__", P.RepoOwner), "__REPO__", P.RepoName)
	var result struct {
		Data struct {
			Repository map[string]*ghPRPage `json:"repository"`
		} `json:"data"`
		Errors json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(lifecycleGh("api", "graphql", "-f", "query="+query), &result); err != nil {
		return nil, fmt.Errorf("GraphQL: %w", err)
	}
	if len(result.Errors) > 0 && !isEmptyJSON(result.Errors) {
		return nil, errors.New(string(result.Errors))
	}
	return result.Data.Repository, nil
}

// isEmptyJSON reports null or an empty list or object.
func isEmptyJSON(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "null", "[]", "{}", "", `""`, "false", "0":
		return true
	}
	return false
}

// lifecycleCache holds cached API values with per-key freshness.
type lifecycleCache struct {
	mu     sync.Mutex
	now    int
	data   map[string]*lcRecord
	errors []string
	used   map[string]bool
}

func newLifecycleCache(now int) *lifecycleCache {
	data := map[string]*lcRecord{}
	if !lifecycleLoad("lifecycle-cache.json", &data) || data == nil {
		data = map[string]*lcRecord{}
	}
	return &lifecycleCache{now: now, data: data, used: map[string]bool{}}
}

func (c *lifecycleCache) fresh(key string, ttl int) bool {
	rec := c.data[key]
	return rec != nil && rec.At+ttl > c.now
}

// lifecycleErrorText is the error output of a failed command, or its message.
func lifecycleErrorText(e *PyErr) string {
	if e.Stderr != "" {
		return e.Stderr
	}
	return e.Msg
}

// lifecycleFetch runs fetch; a failed command or an unreadable reply is
// returned as text.
func lifecycleFetch[T any](fetch func() (T, error)) (value T, failure string) {
	var err error
	if e := Try(func() { value, err = fetch() }, "SubprocessError", "ValueError", "KeyError", "OSError"); e != nil {
		return value, lifecycleErrorText(e)
	}
	if err != nil {
		return value, err.Error()
	}
	return value, ""
}

// cacheGet returns the cached value under key, fetching it again when it is
// older than ttl seconds or than after; a failed fetch keeps the old value
// and records a warning.
func cacheGet[T any](c *lifecycleCache, key string, ttl int, fetch func() (T, error), after int) T {
	c.mu.Lock()
	c.used[key] = true
	stale := !c.fresh(key, ttl) || c.data[key].At < after
	c.mu.Unlock()
	if stale {
		value, failure := lifecycleFetch(fetch)
		raw, err := state.Marshal(value)
		if failure == "" && err != nil {
			failure = err.Error()
		}
		c.mu.Lock()
		if failure != "" {
			c.errors = append(c.errors, fmt.Sprintf("%s: %s", key, lmPrefix(strings.TrimSpace(failure), 180)))
		} else {
			c.data[key] = &lcRecord{At: c.now, Value: raw}
		}
		c.mu.Unlock()
	}
	c.mu.Lock()
	rec := c.data[key]
	c.mu.Unlock()
	var out T
	if rec != nil {
		_ = json.Unmarshal(rec.Value, &out)
	}
	return out
}

type lifecyclePR struct {
	N  int
	PR *ghPR // nil when GitHub returned no PR
}

func (c *lifecycleCache) Timelines(numbers []int) []lifecyclePR {
	ttl := func(number int) int {
		saved := c.data[fmt.Sprintf("pr:%d", number)]
		var value ghPR
		if saved != nil {
			_ = json.Unmarshal(saved.Value, &value)
		}
		closed := lcStamp(value.ClosedAt)
		if lmTruthy(closed) && closed > c.now-2*lifecycleModelDay {
			for _, e := range value.Events {
				if e.Typename == "PullRequestReview" && e.State == "" {
					return 0
				}
			}
		}
		if lmTruthy(closed) && saved != nil && saved.At > closed+600 {
			return 7 * lifecycleModelDay
		}
		return 240
	}
	var pending []int
	for _, n := range numbers {
		if !c.fresh(fmt.Sprintf("pr:%d", n), ttl(n)) {
			pending = append(pending, n)
		}
	}
	first := map[string]*ghPRPage{}
	for offset := 0; offset < len(pending); offset += 6 {
		batch := pending[offset:min(offset+6, len(pending))]
		cursors := make([]lifecycleCursor, len(batch))
		for i, n := range batch {
			cursors[i] = lifecycleCursor{n, ""}
		}
		page, failure := lifecycleFetch(func() (map[string]*ghPRPage, error) { return lifecycleGraphql(cursors) })
		if failure != "" {
			c.errors = append(c.errors, "PR timelines: "+lmPrefix(strings.TrimSpace(failure), 180))
		}
		maps.Copy(first, page)
	}
	fetch := func(number int) (*ghPR, error) {
		key := fmt.Sprintf("p%d", number)
		page := first[key]
		if page == nil {
			return nil, fmt.Errorf("PR #%d not returned", number)
		}
		if page.TimelineItems == nil {
			return nil, fmt.Errorf("PR #%d has no timelineItems", number)
		}
		pr := page.ghPR
		items := page.TimelineItems
		pr.Events = append([]ghEvent{}, items.Nodes...)
		for items.PageInfo.HasNextPage {
			next, err := lifecycleGraphql([]lifecycleCursor{{number, items.PageInfo.EndCursor}})
			if err != nil {
				return nil, err
			}
			if next[key] == nil || next[key].TimelineItems == nil {
				return nil, fmt.Errorf("PR #%d has no timelineItems", number)
			}
			items = next[key].TimelineItems
			pr.Events = append(pr.Events, items.Nodes...)
		}
		return &pr, nil
	}
	out := make([]lifecyclePR, len(numbers))
	for i, n := range numbers {
		out[i] = lifecyclePR{n, cacheGet(c, fmt.Sprintf("pr:%d", n), ttl(n), func() (*ghPR, error) { return fetch(n) }, 0)}
	}
	return out
}

// Save writes the records used in this run and those seen in the last
// week.
func (c *lifecycleCache) Save() error {
	out := map[string]*lcRecord{}
	for key, rec := range c.data {
		if c.used[key] {
			kept := *rec
			kept.Seen = &c.now
			out[key] = &kept
			continue
		}
		seen := rec.At
		if rec.Seen != nil {
			seen = *rec.Seen
		}
		if seen > c.now-7*lifecycleModelDay {
			out[key] = rec
		}
	}
	return lifecycleWrite("lifecycle-cache.json", out)
}

// lifecycleLocalHistory merges the last two weeks of coordinator log and
// certification records into lifecycle-coord-history.json.
func lifecycleLocalHistory(s *state.State, now int) (*lcHistory, error) {
	var saved lcHistory
	lifecycleLoad("lifecycle-coord-history.json", &saved)
	cutoff := now - 14*lifecycleModelDay
	history := &lcHistory{Log: []state.LogEntry{}, Certs: []state.Cert{}}
	seen := map[state.LogEntry]bool{}
	for _, item := range slices.Concat(saved.Log, s.Log) {
		if at := lcStamp(item.At); at == lmNone || at < cutoff {
			continue
		}
		key := state.LogEntry{At: item.At, Text: item.Text}
		if !seen[key] {
			seen[key] = true
			history.Log = append(history.Log, item)
		}
	}
	sort.SliceStable(history.Log, func(i, j int) bool { return history.Log[i].At < history.Log[j].At })
	type certKey struct {
		pr                      int
		target, sha, status, at string
	}
	index := map[certKey]int{}
	for _, c := range slices.Concat(saved.Certs, s.Certs) {
		if at := lmOr(lcStamp(c.At), 0); at < cutoff {
			continue
		}
		key := certKey{c.PR, c.Target, c.SHA, c.Status, c.At}
		if i, ok := index[key]; ok {
			history.Certs[i] = c
		} else {
			index[key] = len(history.Certs)
			history.Certs = append(history.Certs, c)
		}
	}
	return history, lifecycleWrite("lifecycle-coord-history.json", history)
}

func lifecycleIsDecimal(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// lifecycleResolveAgentQuestions answers the open agent questions about
// closed PRs, and older train questions about a PR with a newer one.
func lifecycleResolveAgentQuestions(prs []lifecyclePR) error {
	terminal := map[int]string{}
	for _, item := range prs {
		if item.PR != nil && (item.PR.State == "MERGED" || item.PR.State == "CLOSED") {
			terminal[item.N] = strings.ToLower(item.PR.State)
		}
	}
	return updateQuestions(true, func(rows []state.Question) ([]state.Question, bool) {
		changed := false
		newerTrain := map[int]bool{}
		answeredAt := Strftime("%Y-%m-%d %H:%M", app.Clock.Now())
		// Train questions are appended under the queue lock, even within one second.
		for i := len(rows) - 1; i >= 0; i-- {
			row := &rows[i]
			number := strings.TrimPrefix(strings.TrimSpace(row.PR), "#")
			if !lifecycleIsDecimal(number) {
				continue
			}
			n, err := strconv.Atoi(number)
			if err != nil {
				continue
			}
			reason := ""
			if t, ok := terminal[n]; ok {
				reason = fmt.Sprintf("PR #%d %s", n, t)
			}
			if strings.HasPrefix(row.ID.String(), "train-") {
				if reason == "" && newerTrain[n] {
					reason = fmt.Sprintf("superseded by a newer train question for PR #%d", n)
				}
				newerTrain[n] = true
			}
			if reason != "" && row.Answer == "" {
				row.Answer, row.AnsweredAt = "(coordinator) auto-resolved: "+reason, answeredAt
				changed = true
			}
		}
		return rows, changed
	})
}

// lifecycleTime is the collector's clock in Unix seconds (patched by tests).
var lifecycleTime = UnixNow

func lifecycleCollect() error {
	now := int(lifecycleTime())
	cache := newLifecycleCache(now)
	st, err := loadState()
	if err != nil {
		return err
	}
	var trainRows []lcTrainRow
	lifecycleLoad("train.json", &trainRows)
	train := map[int]*lcTrainRow{}
	for i := range trainRows {
		train[trainRows[i].PR] = &trainRows[i]
	}
	history, err := lifecycleLocalHistory(st, now)
	if err != nil {
		return err
	}
	// A concurrent triage writer can expose a partial final line; use state.json as fallback.
	triage := map[int]bool{}
	if data, err := os.ReadFile(filepath.Join(P.Data, "triage.jsonl")); err == nil {
		for _, line := range splitLines(string(data)) {
			var row struct {
				N *float64 `json:"n"`
			}
			if json.Unmarshal([]byte(line), &row) == nil && row.N != nil {
				triage[int(*row.N)] = true
			}
		}
	} else if !isMissing(err) {
		return err
	}
	holders := map[int]int{}
	if data, err := os.ReadFile(filepath.Join(P.Data, "locks/lane.holders")); err == nil {
		for _, line := range splitLines(string(data)) {
			parts := strings.Fields(line)
			if len(parts) == 2 && lifecycleIsDecimal(parts[0]) && lifecycleIsDecimal(parts[1]) {
				pr, err1 := strconv.Atoi(parts[0])
				at, err2 := strconv.Atoi(parts[1])
				if err1 == nil && err2 == nil {
					holders[pr] = at
				}
			}
		}
	} else if !isMissing(err) {
		return err
	}
	tracked := map[int]bool{}
	for _, pr := range st.PRs {
		tracked[pr.Number] = true
	}
	numbers := slices.Collect(maps.Keys(tracked))
	for n := range triage {
		if !tracked[n] {
			numbers = append(numbers, n)
		}
	}
	sort.Ints(numbers)
	prs := cache.Timelines(numbers)
	if err := lifecycleResolveAgentQuestions(prs); err != nil {
		return err
	}
	reviewer := lifecycleFullmatch(P.Cfg.Drafts.ReviewerPattern)
	reviews := []lcReviewRound{}
	var selected []lifecyclePR
	for _, item := range prs {
		pr := item.PR
		if pr == nil {
			continue
		}
		merged := lcStamp(pr.MergedAt)
		if pr.State == "OPEN" || (lmTruthy(merged) && merged >= now-7*lifecycleModelDay) {
			reviews = append(reviews, lcReviewRound{PR: item.N, Merged: lcOpt(merged),
				Rounds: lifecycleModelReviewRounds(pr.Events, reviewer)})
		}
		if pr.State == "OPEN" || (pr.MergedAt != "" && merged >= now-2*lifecycleModelDay) {
			selected = append(selected, item)
		}
	}
	since := IsoFormat(time.Unix(int64(now-3*lifecycleModelDay), 0).UTC())
	groups := cacheGet(cache, "merge_groups", 240, func() ([]ghRun, error) {
		return lifecycleRest[ghRun]("actions/runs", "workflow_runs", [2]any{"event", "merge_group"}, [2]any{"created", ">=" + since})
	}, 0)
	collectPR := func(item lifecyclePR) *lcSeries {
		n, pr := item.N, item.PR
		merged := lcStamp(pr.MergedAt)
		settled := lmTruthy(merged) && now > merged+600
		stable, finalizedAfter := 240, 0
		if settled {
			stable, finalizedAfter = 7*lifecycleModelDay, merged+600
		}
		runs := cacheGet(cache, fmt.Sprintf("branch:%d:%s", n, pr.HeadRefName), stable, func() ([]ghRun, error) {
			return lifecycleRest[ghRun]("actions/runs", "workflow_runs",
				[2]any{"event", "pull_request"}, [2]any{"branch", pr.HeadRefName}, [2]any{"created", ">=" + pr.CreatedAt})
		}, finalizedAfter)
		branchRe := regexp.MustCompile(fmt.Sprintf(`(?:^|/)pr-%d-`, n))
		var groupsForPR []ghRun
		for _, r := range groups {
			if branchRe.MatchString(r.HeadBranch) {
				groupsForPR = append(groupsForPR, r)
			}
		}
		var recent []ghRun
		for _, r := range runs {
			created := lcStamp(r.CreatedAt)
			if created >= now-2*lifecycleModelDay && (!lmTruthy(merged) || created <= merged) {
				recent = append(recent, r)
			}
		}
		// Check/status lookup is per observed head, not per constituent commit.
		heads := map[string]bool{}
		for _, r := range recent {
			heads[r.HeadSHA] = true
		}
		heads[pr.HeadRefOid] = true
		for _, e := range pr.Events {
			if e.CreatedAt != "" && lcStamp(e.CreatedAt) >= now-2*lifecycleModelDay {
				for _, c := range []*ghCommit{e.AfterCommit, e.BeforeCommit} {
					if c != nil {
						heads[c.OID] = true
					}
				}
			}
		}
		var certShas []string
		for _, c := range history.Certs {
			if c.PR == n && c.SHA != "" {
				certShas = append(certShas, c.SHA)
			}
		}
		for _, e := range pr.Events {
			if oid := e.Commit.oid(); e.Commit != nil && slices.ContainsFunc(certShas, func(short string) bool { return strings.HasPrefix(oid, short) }) {
				heads[oid] = true
			}
		}
		delete(heads, "") // a missing SHA
		checks, statuses := map[string][]ghCheck{}, map[string][]ghStatus{}
		for _, sha := range sortedKeys(heads) {
			ttl := 30 * 60
			if sha == pr.HeadRefOid || settled {
				ttl = stable
			}
			checks[sha] = cacheGet(cache, "checks:"+sha, ttl, func() ([]ghCheck, error) {
				return lifecycleRest[ghCheck](fmt.Sprintf("commits/%s/check-runs", sha), "check_runs", [2]any{"filter", "all"})
			}, finalizedAfter)
			statuses[sha] = cacheGet(cache, "statuses:"+sha, ttl, func() ([]ghStatus, error) {
				all, err := lifecycleRest[ghStatus](fmt.Sprintf("commits/%s/statuses", sha), "")
				return slices.DeleteFunc(all, func(s ghStatus) bool {
					return !strings.HasPrefix(s.Context, P.Cfg.Certification.StatusPrefix)
				}), err
			}, finalizedAfter)
		}
		jobs := map[int][]ghJob{}
		for _, r := range slices.Concat(recent, groupsForPR) {
			if strings.HasSuffix(strings.ToLower(r.Name), "/ draft") {
				continue
			}
			ttl := 240
			if r.Status == "completed" {
				ttl = 7 * lifecycleModelDay
			}
			list := cacheGet(cache, fmt.Sprintf("jobs:%d:%d:%s", r.ID, r.RunAttempt, r.Status), ttl, func() ([]ghJob, error) {
				return lifecycleRest[ghJob](fmt.Sprintf("actions/runs/%d/jobs", r.ID), "jobs", [2]any{"filter", "all"})
			}, 0)
			if list == nil {
				list = []ghJob{}
			}
			jobs[r.ID] = list
		}
		holder, ok := holders[n]
		if !ok {
			holder = lmNone
		}
		return lifecycleModelBuild(n, pr, runs, jobs, checks, statuses, groupsForPR, history, train[n], holder, now)
	}
	series := make([]*lcSeries, len(selected))
	failures := make([]error, len(selected))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, item := range selected {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					failures[i] = asPyErr(r)
				}
			}()
			series[i] = collectPR(item)
		})
	}
	wg.Wait()
	if err := errors.Join(failures...); err != nil {
		return err
	}
	sort.SliceStable(series, func(i, j int) bool {
		a, b := series[i], series[j]
		if (a.Merged != nil) != (b.Merged != nil) {
			return a.Merged == nil
		}
		if a.Merged != nil && *a.Merged != *b.Merged {
			return *a.Merged > *b.Merged
		}
		return a.Number > b.Number
	})
	if err := cache.Save(); err != nil {
		return err
	}
	if len(series) == 0 && len(tracked) > 0 && len(cache.errors) > 0 {
		return errors.New(strings.Join(cache.errors[:min(5, len(cache.errors))], "; "))
	}
	warnings := slices.Compact(slices.Sorted(slices.Values(cache.errors)))
	mergedCount := 0
	for _, s := range series {
		if s.Merged != nil {
			mergedCount++
		}
	}
	if warnings == nil {
		warnings = []string{}
	}
	err = lifecycleWrite("lifecycle.json", lcSnapshot{
		Generated:     now,
		PRs:           series,
		Summary:       lifecycleModelSummarize(series),
		ReviewRounds:  reviews,
		WeeklyReviews: lifecycleModelWeeklyReviews(reviews, now),
		Warnings:      warnings,
		ScopeHours:    48,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(app.Stdout, "%d PRs, %d merged, %d API warnings\n", len(series), mergedCount, len(cache.errors))
	return nil
}

func lifecycleMain(args []string) int {
	release, err := lockFile(filepath.Join(P.Data, "locks/lifecycle.lock"), false)
	if errors.Is(err, errLockHeld) {
		return 0
	}
	if err != nil {
		return fail(err)
	}
	defer release()
	return fail(lifecycleCollect())
}

func init() { registerCommand("lifecycle", lifecycleMain) }

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("lifecycle.json", "lifecycle-cache.json", "lifecycle-coord-history.json")
