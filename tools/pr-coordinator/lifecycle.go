package main

// Refresh the coordinator's PR lifecycle snapshot (GitHub + local evidence).

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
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

func lifecycleRead(name string, def any) any { return Load(filepath.Join(P.Data, name), def) }

// lifecycleWrite writes compact JSON through NAME with its suffix replaced
// by .new (Path.with_suffix).
func lifecycleWrite(name string, value any) {
	target := filepath.Join(P.Data, name)
	temp := strings.TrimSuffix(target, filepath.Ext(target)) + ".new"
	WriteText(temp, JSONCompact(value)+"\n")
	if err := os.Rename(temp, target); err != nil {
		panic(FromOSError(err, temp))
	}
}

// lifecycleGhRun runs gh for the collector (patched by tests).
var lifecycleGhRun = Run

func lifecycleGh(args ...string) any {
	out := lifecycleGhRun(GhArgv(args...), RunOpts{Timeout: 90, Capture: true, Check: true}).Stdout
	v, err := JSONLoadsString(out)
	if err != nil {
		panic(err)
	}
	return v
}

// lifecycleRest fetches every page of a REST list; query pairs follow
// per_page=100 in order.
func lifecycleRest(path, resultKey string, query ...[2]any) []any {
	suffix := queryString(append([][2]any{{"per_page", 100}}, query...)...)
	pages := lifecycleGh("api", "--paginate", "--slurp", fmt.Sprintf("repos/%s/%s?%s", P.Repo, path, suffix))
	out := []any{}
	for _, page := range eventsIter(pages) {
		items := page
		if resultKey != "" {
			items = Idx(page, resultKey)
		}
		out = append(out, eventsIter(items)...)
	}
	return out
}

type lifecycleCursor struct {
	number int
	cursor any
}

func lifecycleGraphql(cursors []lifecycleCursor) *Map {
	kinds := strings.Join(strings.Fields(lifecycleKinds), ",")
	fields := make([]string, len(cursors))
	for i, c := range cursors {
		after := ""
		if Truthy(c.cursor) {
			after = "after:" + JSONCompact(c.cursor)
		}
		fields[i] = fmt.Sprintf("p%d:pullRequest(number:%d){%s}", c.number, c.number, fmt.Sprintf(lifecycleFields, after, kinds))
	}
	query := `{repository(owner:"__OWNER__",name:"__REPO__"){` + strings.Join(fields, " ") + "}}"
	query = strings.ReplaceAll(strings.ReplaceAll(query, "__OWNER__", P.RepoOwner), "__REPO__", P.RepoName)
	result := lifecycleGh("api", "graphql", "-f", "query="+query)
	if errs := eventsGetOr(result, "errors", nil); Truthy(errs) {
		panic(ValueError(Str(Idx(result, "errors"))))
	}
	return IdxMap(result, "data", "repository")
}

// lifecycleCache is Cache: cached API values with per-key freshness.
type lifecycleCache struct {
	mu     sync.Mutex
	now    int
	data   *Map
	errors []string
	used   map[string]bool
}

func newLifecycleCache(now int) *lifecycleCache {
	data, ok := lifecycleRead("lifecycle-cache.json", NewMap()).(*Map)
	if !ok {
		data = NewMap()
	}
	return &lifecycleCache{now: now, data: data, used: map[string]bool{}}
}

func (c *lifecycleCache) fresh(key string, ttl int) bool {
	if !c.data.Has(key) {
		return false
	}
	at, _ := AsFloat(Idx(c.data, key, "at"))
	return at+float64(ttl) > float64(c.now)
}

// lifecycleErrorText is getattr(exc, "stderr", None) or str(exc).
func lifecycleErrorText(e *PyErr) string {
	if e.Stderr != "" {
		return e.Stderr
	}
	return e.Msg
}

func (c *lifecycleCache) Get(key string, ttl int, fetch func() any, def any, after int) any {
	c.mu.Lock()
	c.used[key] = true
	stale := !c.fresh(key, ttl)
	if !stale {
		at, _ := AsFloat(Idx(c.data, key, "at"))
		stale = at < float64(after)
	}
	c.mu.Unlock()
	if stale {
		var value any
		err := Try(func() { value = fetch() }, "SubprocessError", "ValueError", "KeyError", "OSError")
		c.mu.Lock()
		if err != nil {
			c.errors = append(c.errors, fmt.Sprintf("%s: %s", key, lmPrefix(strings.TrimSpace(lifecycleErrorText(err)), 180)))
		} else {
			c.data.Set(key, NewMap("at", c.now, "value", value))
		}
		c.mu.Unlock()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	record, _ := c.data.Get(key).(*Map)
	return record.GetOr("value", def)
}

type lifecyclePR struct {
	N  int
	PR *Map // nil when GitHub returned no PR
}

func (c *lifecycleCache) Timelines(numbers []int) []lifecyclePR {
	ttl := func(number int) int {
		saved := c.data.Map(fmt.Sprintf("pr:%d", number))
		value, _ := saved.GetOr("value", NewMap()).(*Map)
		closed := lmStamp(value.Get("closedAt"))
		if lmTruthy(closed) && closed > c.now-2*lifecycleModelDay {
			for _, e := range asList(value.GetOr("events", []any{})) {
				if Idx(e, "__typename") == "PullRequestReview" && !e.(*Map).Has("state") {
					return 0
				}
			}
		}
		if lmTruthy(closed) {
			if at, _ := AsFloat(Idx(saved, "at")); at > float64(closed+600) {
				return 7 * lifecycleModelDay
			}
		}
		return 240
	}
	var pending []int
	for _, n := range numbers {
		if !c.fresh(fmt.Sprintf("pr:%d", n), ttl(n)) {
			pending = append(pending, n)
		}
	}
	first := NewMap()
	for offset := 0; offset < len(pending); offset += 6 {
		batch := pending[offset:min(offset+6, len(pending))]
		cursors := make([]lifecycleCursor, len(batch))
		for i, n := range batch {
			cursors[i] = lifecycleCursor{n, nil}
		}
		if err := Try(func() { first.Update(lifecycleGraphql(cursors)) }, "SubprocessError", "ValueError", "KeyError", "OSError"); err != nil {
			c.errors = append(c.errors, "PR timelines: "+lmPrefix(strings.TrimSpace(lifecycleErrorText(err)), 180))
		}
	}
	fetch := func(number int) any {
		key := fmt.Sprintf("p%d", number)
		prV := Idx(first, key)
		pr, ok := prV.(*Map)
		if !ok || pr == nil {
			panic(&PyErr{Type: "AttributeError", Msg: "'" + typeName(prV) + "' object has no attribute 'pop'"})
		}
		if !pr.Has("timelineItems") {
			panic(KeyError("timelineItems"))
		}
		page := pr.Pop("timelineItems", nil)
		events := append([]any{}, IdxList(page, "nodes")...)
		pr.Set("events", events)
		for Truthy(Idx(page, "pageInfo", "hasNextPage")) {
			page = Idx(lifecycleGraphql([]lifecycleCursor{{number, Idx(page, "pageInfo", "endCursor")}}), key, "timelineItems")
			events = append(events, IdxList(page, "nodes")...)
			pr.Set("events", events)
		}
		return pr
	}
	out := make([]lifecyclePR, len(numbers))
	for i, n := range numbers {
		n := n
		v := c.Get(fmt.Sprintf("pr:%d", n), ttl(n), func() any { return fetch(n) }, nil, 0)
		pr, _ := v.(*Map)
		out[i] = lifecyclePR{n, pr}
	}
	return out
}

func (c *lifecycleCache) Save() {
	out := NewMap()
	for _, key := range c.data.Keys() {
		record := c.data.Map(key)
		if c.used[key] {
			out.Set(key, record.Copy().Set("seen", c.now))
			continue
		}
		seen, _ := AsFloat(record.GetOr("seen", Idx(record, "at")))
		if seen > float64(c.now-7*lifecycleModelDay) {
			out.Set(key, record)
		}
	}
	lifecycleWrite("lifecycle-cache.json", out)
}

func lifecycleLocalHistory(state *Map, now int) *Map {
	saved, _ := lifecycleRead("lifecycle-coord-history.json", NewMap()).(*Map)
	if saved == nil {
		saved = NewMap()
	}
	cutoff := now - 14*lifecycleModelDay
	var log []any
	seen := map[string]bool{}
	for _, item := range append(append([]any{}, asList(saved.GetOr("log", []any{}))...), asList(state.GetOr("log", []any{}))...) {
		date, message := lmPair(item)
		if at := lmStamp(date); at == lmNone || at < cutoff {
			continue
		}
		key := Repr([]any{date, message})
		if !seen[key] {
			seen[key] = true
			log = append(log, []any{date, message})
		}
	}
	sort.SliceStable(log, func(i, j int) bool {
		return Str(log[i].([]any)[0]) < Str(log[j].([]any)[0])
	})
	certs := NewMap()
	for _, item := range append(append([]any{}, asList(saved.GetOr("certs", []any{}))...), asList(state.GetOr("certs", []any{}))...) {
		c := item.(*Map)
		at := lmStamp(c.Get("at"))
		if at == lmNone {
			at = 0
		}
		if at < cutoff {
			continue
		}
		key := Repr([]any{c.Get("pr"), c.Get("target"), c.Get("sha"), c.Get("status"), c.Get("at")})
		certs.Set(key, c)
	}
	if log == nil {
		log = []any{}
	}
	values := certs.Values()
	if values == nil {
		values = []any{}
	}
	history := NewMap("log", log, "certs", values)
	lifecycleWrite("lifecycle-coord-history.json", history)
	return history
}

func lifecycleProject(items []any, keys string) []any {
	out := make([]any, len(items))
	for i, item := range items {
		row := NewMap()
		for _, key := range strings.Fields(keys) {
			row.Set(key, eventsGetOr(item, key, nil))
		}
		out[i] = row
	}
	return out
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

func lifecycleResolveAgentQuestions(prs []lifecyclePR) {
	terminal := map[int]string{}
	for _, item := range prs {
		if Truthy(item.PR) {
			if state := Idx(item.PR, "state"); state == "MERGED" || state == "CLOSED" {
				terminal[item.N] = strings.ToLower(state.(string))
			}
		}
	}
	Questions(true, func(rows []any) []any {
		changed := false
		newerTrain := map[int]bool{}
		answeredAt := Strftime("%Y-%m-%d %H:%M", app.Clock.Now())
		// Train questions are appended under the queue lock, even within one second.
		for i := len(rows) - 1; i >= 0; i-- {
			row := rows[i].(*Map)
			number := strings.TrimPrefix(strings.TrimSpace(Str(row.GetOr("pr", ""))), "#")
			if !lifecycleIsDecimal(number) {
				continue
			}
			n := parseInt(number)
			reason := ""
			if t, ok := terminal[n]; ok {
				reason = fmt.Sprintf("PR #%d %s", n, t)
			}
			if strings.HasPrefix(Str(Idx(row, "id")), "train-") {
				if reason == "" && newerTrain[n] {
					reason = fmt.Sprintf("superseded by a newer train question for PR #%d", n)
				}
				newerTrain[n] = true
			}
			if reason != "" && !row.Truthy("answer") {
				row.UpdateKV("answer", "(coordinator) auto-resolved: "+reason, "answered_at", answeredAt)
				changed = true
			}
		}
		if changed {
			return rows
		}
		return nil
	})
}

// lifecycleTime is time.time (patched by tests).
var lifecycleTime = UnixNow

func lifecycleCollect() {
	now := int(lifecycleTime())
	cache := newLifecycleCache(now)
	state, _ := lifecycleRead("state.json", NewMap()).(*Map)
	train := map[int]*Map{}
	for _, row := range eventsIter(lifecycleRead("train.json", []any{})) {
		pr, _ := AsInt(Idx(row, "pr"))
		train[pr] = row.(*Map)
	}
	history := lifecycleLocalHistory(state, now)
	// A concurrent triage writer can expose a partial final line; use state.json as fallback.
	triage := map[int]bool{}
	triageFile := filepath.Join(P.Data, "triage.jsonl")
	if Exists(triageFile) {
		for _, line := range splitLines(ReadText(triageFile)) {
			row, err := JSONLoadsString(line)
			if err != nil {
				continue
			}
			m, ok := row.(*Map)
			if !ok {
				panic(TypeError("list indices must be integers or slices, not str"))
			}
			if n, has := m.Lookup("n"); has {
				k, _ := AsInt(n)
				triage[k] = true
			}
		}
	}
	holders := map[int]int{}
	laneFile := filepath.Join(P.Data, "locks/lane.holders")
	if Exists(laneFile) {
		for _, line := range splitLines(ReadText(laneFile)) {
			parts := strings.Fields(line)
			if len(parts) == 2 && lifecycleIsDecimal(parts[0]) && lifecycleIsDecimal(parts[1]) {
				holders[parseInt(parts[0])] = parseInt(parts[1])
			}
		}
	}
	tracked := map[int]bool{}
	for _, pr := range asList(state.GetOr("prs", []any{})) {
		n, _ := AsInt(Idx(pr, "number"))
		tracked[n] = true
	}
	numbers := []int{}
	for n := range tracked {
		numbers = append(numbers, n)
	}
	for n := range triage {
		if !tracked[n] {
			numbers = append(numbers, n)
		}
	}
	sort.Ints(numbers)
	prs := cache.Timelines(numbers)
	lifecycleResolveAgentQuestions(prs)
	reviewer := lifecycleFullmatch(Str(P.Get("drafts", "reviewer_pattern",
		`(?i)^(?:app/)?copilot(?:-pull-request-reviewer)?(?:\[bot\])?$`)))
	reviews := []any{}
	for _, item := range prs {
		pr := item.PR
		if !Truthy(pr) {
			continue
		}
		merged := lmStamp(Idx(pr, "mergedAt"))
		if Idx(pr, "state") == "OPEN" || (lmTruthy(merged) && merged >= now-7*lifecycleModelDay) {
			reviews = append(reviews, NewMap("pr", item.N, "merged", lmVal(merged),
				"rounds", lifecycleModelReviewRounds(IdxList(pr, "events"), reviewer)))
		}
	}
	var selected []lifecyclePR
	for _, item := range prs {
		pr := item.PR
		if !Truthy(pr) {
			continue
		}
		if Idx(pr, "state") == "OPEN" || (Truthy(Idx(pr, "mergedAt")) && lifecycleModelInstant(Idx(pr, "mergedAt")) >= now-2*lifecycleModelDay) {
			selected = append(selected, item)
		}
	}
	since := IsoFormat(time.Unix(int64(now-3*lifecycleModelDay), 0).UTC())
	groups := asList(cache.Get("merge_groups", 240, func() any {
		return lifecycleProject(lifecycleRest("actions/runs", "workflow_runs", [2]any{"event", "merge_group"}, [2]any{"created", ">=" + since}), lifecycleRun)
	}, []any{}, 0))
	collectPR := func(item lifecyclePR) *Map {
		n, pr := item.N, item.PR
		branch := Str(Idx(pr, "headRefName"))
		opened := Str(Idx(pr, "createdAt"))
		merged := lmStamp(Idx(pr, "mergedAt"))
		settled := lmTruthy(merged) && now > merged+600
		stable := 240
		if settled {
			stable = 7 * lifecycleModelDay
		}
		finalizedAfter := 0
		if settled {
			finalizedAfter = merged + 600
		}
		runs := asList(cache.Get(fmt.Sprintf("branch:%d:%s", n, branch), stable, func() any {
			return lifecycleProject(lifecycleRest("actions/runs", "workflow_runs",
				[2]any{"event", "pull_request"}, [2]any{"branch", branch}, [2]any{"created", ">=" + opened}), lifecycleRun)
		}, []any{}, finalizedAfter))
		branchRe := regexp.MustCompile(fmt.Sprintf(`(?:^|/)pr-%d-`, n))
		var groupsForPR []any
		for _, r := range groups {
			if branchRe.MatchString(IdxStr(r, "head_branch")) {
				groupsForPR = append(groupsForPR, r)
			}
		}
		var recent []any
		for _, r := range runs {
			created := lifecycleModelInstant(Idx(r, "created_at"))
			if created >= now-2*lifecycleModelDay && (!lmTruthy(merged) || created <= merged) {
				recent = append(recent, r)
			}
		}
		// Check/status lookup is per observed head, not per constituent commit.
		heads := map[string]bool{}
		addHead := func(v any) {
			if v != nil {
				heads[Str(v)] = true
			}
		}
		for _, r := range recent {
			addHead(Idx(r, "head_sha"))
		}
		headRefOid := Idx(pr, "headRefOid")
		addHead(headRefOid)
		events := IdxList(pr, "events")
		for _, ev := range events {
			e := ev.(*Map)
			if e.Truthy("createdAt") && lifecycleModelInstant(e.Get("createdAt")) >= now-2*lifecycleModelDay {
				for _, c := range []any{e.Get("afterCommit"), e.Get("beforeCommit")} {
					if Truthy(c) {
						addHead(Idx(c, "oid"))
					}
				}
			}
		}
		var certShas []string
		for _, c := range IdxList(history, "certs") {
			cm := c.(*Map)
			if JSONEqual(Idx(cm, "pr"), n) && cm.Truthy("sha") {
				certShas = append(certShas, Str(Idx(cm, "sha")))
			}
		}
		for _, ev := range events {
			c := ev.(*Map).Get("commit")
			if !Truthy(c) {
				continue
			}
			oid := IdxStr(c, "oid")
			for _, short := range certShas {
				if strings.HasPrefix(oid, short) {
					addHead(oid)
					break
				}
			}
		}
		shas := make([]string, 0, len(heads))
		for sha := range heads {
			shas = append(shas, sha)
		}
		sort.Strings(shas)
		checks, statuses := NewMap(), NewMap()
		for _, sha := range shas {
			ttl := 30 * 60
			if sha == headRefOid || settled {
				ttl = stable
			}
			checks.Set(sha, cache.Get("checks:"+sha, ttl, func() any {
				return lifecycleProject(lifecycleRest(fmt.Sprintf("commits/%s/check-runs", sha), "check_runs", [2]any{"filter", "all"}), lifecycleCheck)
			}, []any{}, finalizedAfter))
			statuses.Set(sha, cache.Get("statuses:"+sha, ttl, func() any {
				var kept []any
				for _, s := range lifecycleRest(fmt.Sprintf("commits/%s/statuses", sha), "") {
					if strings.HasPrefix(IdxStr(s, "context"), P.CertPrefix) {
						kept = append(kept, s)
					}
				}
				return lifecycleProject(kept, lifecycleStatus)
			}, []any{}, finalizedAfter))
		}
		jobs := map[int][]any{}
		for _, r := range append(append([]any{}, recent...), groupsForPR...) {
			if strings.HasSuffix(strings.ToLower(IdxStr(r, "name")), "/ draft") {
				continue
			}
			ridV := Idx(r, "id")
			rid, _ := AsInt(ridV)
			ttl := 240
			if Idx(r, "status") == "completed" {
				ttl = 7 * lifecycleModelDay
			}
			jobs[rid] = asList(cache.Get(fmt.Sprintf("jobs:%s:%s:%s", Str(ridV), Str(Idx(r, "run_attempt")), Str(Idx(r, "status"))), ttl, func() any {
				return lifecycleProject(lifecycleRest(fmt.Sprintf("actions/runs/%s/jobs", Str(ridV)), "jobs", [2]any{"filter", "all"}), lifecycleJob)
			}, []any{}, 0))
			if jobs[rid] == nil {
				jobs[rid] = []any{}
			}
		}
		holder, ok := holders[n]
		if !ok {
			holder = lmNone
		}
		return lifecycleModelBuild(n, pr, runs, jobs, checks, statuses, groupsForPR, history, train[n], holder, now)
	}
	series := make([]*Map, len(selected))
	failures := make([]any, len(selected))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, item := range selected {
		wg.Add(1)
		go func(i int, item lifecyclePR) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					failures[i] = r
				}
			}()
			series[i] = collectPR(item)
		}(i, item)
	}
	wg.Wait()
	for _, f := range failures {
		if f != nil {
			panic(f)
		}
	}
	sort.SliceStable(series, func(i, j int) bool {
		key := func(p *Map) (bool, int, int) {
			m := p.Get("merged")
			mv, _ := AsInt(m)
			return m != nil, -mv, -p.Int("number")
		}
		ai, bi, ci := key(series[i])
		aj, bj, cj := key(series[j])
		if ai != aj {
			return !ai
		}
		if bi != bj {
			return bi < bj
		}
		return ci < cj
	})
	cache.Save()
	if len(series) == 0 && len(tracked) > 0 && len(cache.errors) > 0 {
		errs := cache.errors
		if len(errs) > 5 {
			errs = errs[:5]
		}
		panic(RuntimeError(strings.Join(errs, "; ")))
	}
	warnings := map[string]bool{}
	for _, e := range cache.errors {
		warnings[e] = true
	}
	sortedWarnings := make([]string, 0, len(warnings))
	for w := range warnings {
		sortedWarnings = append(sortedWarnings, w)
	}
	sort.Strings(sortedWarnings)
	mergedCount := 0
	for _, s := range series {
		if s.Get("merged") != nil {
			mergedCount++
		}
	}
	seriesAny := ToAny(series)
	lifecycleWrite("lifecycle.json", NewMap(
		"generated", now,
		"prs", seriesAny,
		"summary", lifecycleModelSummarize(seriesAny),
		"review_rounds", reviews,
		"weekly_reviews", lifecycleModelWeeklyReviews(reviews, now),
		"warnings", ToAny(sortedWarnings),
		"scope_hours", 48,
	))
	fmt.Fprintf(app.Stdout, "%d PRs, %d merged, %d API warnings\n", len(series), mergedCount, len(cache.errors))
}

func lifecycleMain(args []string) int {
	path := filepath.Join(P.Data, "locks/lifecycle.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666) // Windows LockFileEx needs read or write access, not append-only
	if err != nil {
		panic(FromOSError(err, path))
	}
	defer f.Close()
	if perr := flock(f, false); perr != nil {
		if perr.IsA("BlockingIOError") {
			return 0
		}
		panic(perr)
	}
	lifecycleCollect()
	return 0
}

func init() { registerCommand("lifecycle", lifecycleMain) }

// Data files this area writes (migrated by migrate-data).
var _ = ownDataFiles("lifecycle.json", "lifecycle-cache.json", "lifecycle-coord-history.json")
