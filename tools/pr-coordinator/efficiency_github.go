package main

// Bounded, metadata-only GitHub collection and PR efficiency calculations.

import (
	"iter"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// efficiencyGithubRunner is patchable (subprocess.run).
var efficiencyGithubRunner = Run

// GitHub counts and bounds the report's API calls. API and CollectFunc
// replace the methods in tests (mock.patch / subclassing).
type GitHub struct {
	Project         *Project
	Calls           int
	MissingAttempts int
	API             func(g *GitHub, path string, args ...string) any
	CollectFunc     func(g *GitHub, lo, hi int, certPRs map[int][]efficiencyCert) *Map
}

// efficiencyCert is one certification (sha, start, end).
type efficiencyCert struct {
	SHA        string
	Start, End float64
}

func NewGitHub(project *Project) *GitHub { return &GitHub{Project: project} }

// Api is GitHub.api: one gh api call, decoded.
func (g *GitHub) Api(path string, args ...string) any {
	if g.API != nil {
		return g.API(g, path, args...)
	}
	return g.apiImpl(path, args...)
}

func (g *GitHub) apiImpl(path string, args ...string) any {
	g.Calls++
	if g.Calls > 1500 {
		panic(ValueError("efficiency report exceeded 1,500 GitHub calls"))
	}
	result := efficiencyGithubRunner(append([]string{"gh", "api", path}, args...), RunOpts{Capture: true, Timeout: 90})
	if result.Code != 0 {
		if strings.Contains(path, "/attempts/") && strings.Contains(result.Stderr, "HTTP 404") {
			g.MissingAttempts++
			return NewMap()
		}
		panic(ValueError("GitHub report request failed: " + evidenceSlice(strings.TrimSpace(result.Stderr), 0, 300)))
	}
	v, err := JSONLoadsString(result.Stdout)
	if err != nil {
		panic(err)
	}
	return v
}

// Search lists PRs whose qualifier date falls in [lo, hi).
func (g *GitHub) Search(qualifier string, lo, hi int) []any {
	return g.Window("search/issues", "items", "q", lo, hi, "repo:"+g.Project.Repo+" is:pr "+qualifier+":")
}

// Window reads an inclusive second-resolution API range, split before the
// 1,000-result cap.
func (g *GitHub) Window(path, key, parameter string, lo, hi int, prefix string) []any {
	query := [][2]any{{parameter, prefix + efficiencyGithubIso(float64(lo)) + ".." + efficiencyGithubIso(float64(hi-1))}, {"per_page", 100}}
	page := evidenceAsMap(g.Api(path + "?" + queryString(query...)))
	count := Idx(page, "total_count")
	if evidenceCompare(count, 1000) >= 0 || Truthy(page.Get("incomplete_results")) {
		middle := evidenceFloorDiv(lo+hi, 2)
		if middle == lo {
			panic(ValueError("incomplete GitHub results for " + path + " at " + efficiencyGithubIso(float64(lo))))
		}
		return append(g.Window(path, key, parameter, lo, middle, prefix), g.Window(path, key, parameter, middle, hi, prefix)...)
	}
	rows := append([]any{}, evidenceIter(Idx(page, key))...)
	n := evidencePyInt(count)
	for number := 2; number <= evidenceFloorDiv(n+99, 100); number++ {
		q := append(append([][2]any{}, query...), [2]any{"page", number})
		rows = append(rows, evidenceIter(Idx(g.Api(path+"?"+queryString(q...)), key))...)
	}
	idKey := "id"
	if key == "items" {
		idKey = "number"
	}
	ids := &evidenceSet{}
	for _, row := range rows {
		ids.Add(Idx(row, idKey))
	}
	if !JSONEqual(ids.Len(), count) {
		panic(ValueError("GitHub page counts changed for " + path + "; retry the report"))
	}
	return rows
}

func evidenceFloorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// Timelines fetches PR fields and review/readiness events, 8 PRs a query.
func (g *GitHub) Timelines(numbers []int) map[int]*Map {
	numbers = append([]int(nil), numbers...)
	sort.Ints(numbers)
	output := map[int]*Map{}
	for offset := 0; offset < len(numbers); offset += 8 {
		end := offset + 8
		if end > len(numbers) {
			end = len(numbers)
		}
		type cursor struct {
			number int
			value  any
		}
		var cursors []cursor
		for _, n := range numbers[offset:end] {
			cursors = append(cursors, cursor{n, nil})
		}
		for len(cursors) > 0 {
			var fields []string
			for _, c := range cursors {
				after := ""
				if Truthy(c.value) {
					after = ",after:" + JSONCompact(c.value)
				}
				fields = append(fields, strings.ReplaceAll(strings.ReplaceAll(efficiencyGithubTimeline, "NUMBER", strconv.Itoa(c.number)), "AFTER", after))
			}
			result := evidenceAsMap(g.Api("graphql", "-f", "query="+g.Project.GraphQL(strings.Join(fields, " "))))
			if Truthy(result.Get("errors")) {
				panic(ValueError("GitHub PR timeline failed: " + Str(Idx(result, "errors"))))
			}
			var pending []cursor
			for _, c := range cursors {
				pr := IdxMap(result, "data", "repository", "p"+strconv.Itoa(c.number))
				page := Idx(pr, "timelineItems")
				pr.Delete("timelineItems")
				target, ok := output[c.number]
				if !ok {
					target = pr.Copy().Set("events", []any{})
					output[c.number] = target
				}
				events := target.Get("events").([]any)
				for _, node := range evidenceIter(Idx(page, "nodes")) {
					if Truthy(node) {
						events = append(events, node)
					}
				}
				target.Set("events", events)
				if Truthy(Idx(page, "pageInfo", "hasNextPage")) {
					next := Idx(page, "pageInfo", "endCursor")
					if !Truthy(next) || JSONEqual(next, c.value) {
						panic(ValueError("PR " + strconv.Itoa(c.number) + " returned an invalid timeline cursor"))
					}
					pending = append(pending, cursor{c.number, next})
				}
			}
			cursors = pending
		}
	}
	return output
}

// Collect gathers runs and PR timelines for [lo, hi) and evaluates them.
func (g *GitHub) Collect(lo, hi int, certPRs map[int][]efficiencyCert) *Map {
	if g.CollectFunc != nil {
		return g.CollectFunc(g, lo, hi, certPRs)
	}
	path := "repos/" + g.Project.Repo + "/actions/runs"
	runs := []any{}
	numbers := map[int]bool{}
	for n := range certPRs {
		numbers[n] = true
	}
	for start := lo; start < hi; start += 86400 {
		end := start + 86400
		if hi < end {
			end = hi
		}
		runs = append(runs, g.Window(path, "workflow_runs", "created", start, end, "")...)
	}
	// Recently updated PRs cover active branches whose runs omit pull_requests.
	for _, row := range g.Search("closed", lo, hi) {
		numbers[evidencePyInt(Idx(row, "number"))] = true
	}
	for _, row := range g.Search("updated", lo, hi) {
		numbers[evidencePyInt(Idx(row, "number"))] = true
	}
	for _, run := range runs {
		for _, pr := range evidenceIter(Idx(run, "pull_requests")) {
			if JSONEqual(efficiencyGithubOr(efficiencyGithubOr(evidenceAsMap(pr).Get("base")).Get("repo")).Get("id"), Idx(run, "repository", "id")) {
				numbers[evidencePyInt(Idx(pr, "number"))] = true
			}
		}
	}
	list := make([]int, 0, len(numbers))
	for n := range numbers {
		list = append(list, n)
	}
	prs := g.Timelines(list)
	attempts := func(run *Map) iter.Seq[any] {
		return func(yield func(any) bool) {
			for number := IdxInt(run, "run_attempt") - 1; number > 0; number-- {
				if !yield(g.Api(path + "/" + Str(Idx(run, "id")) + "/attempts/" + strconv.Itoa(number))) {
					return
				}
			}
		}
	}
	return efficiencyGithubEvaluate(prs, runs, attempts, lo, hi, certPRs)
}

// efficiencyGithubOr is (value or {}) for a dict-valued field.
func efficiencyGithubOr(v any) *Map {
	if !Truthy(v) {
		return NewMap()
	}
	return evidenceAsMap(v)
}

// efficiencyGithubStamp is datetime.fromisoformat(value).timestamp(), or 0.
func efficiencyGithubStamp(value any) float64 {
	if !Truthy(value) {
		return 0
	}
	s, ok := value.(string)
	if !ok {
		panic(TypeError("fromisoformat: argument must be str"))
	}
	return evidenceTimestamp(testsInventoryParse(s))
}

// efficiencyGithubIso formats a timestamp as UTC "%Y-%m-%dT%H:%M:%SZ".
func efficiencyGithubIso(value float64) string {
	sec := math.Floor(value)
	return Strftime("%Y-%m-%dT%H:%M:%SZ", time.Unix(int64(sec), 0).UTC())
}

type efficiencyPush struct {
	kind int
	at   float64
	sha  any
}

type efficiencyTransition struct {
	at    float64
	ready bool
}

// efficiencyGithubEvaluate computes review, push, supersession and rerun
// metrics for [lo, hi).
func efficiencyGithubEvaluate(prs map[int]*Map, runs []any, attempts func(*Map) iter.Seq[any], lo, hi int, certPRs map[int][]efficiencyCert) *Map {
	flo, fhi := float64(lo), float64(hi)
	metrics := NewMap("merged_prs", 0, "review_prs_at_least_4", 0, "pushes_after_ready", 0,
		"superseded_hosted_runs", 0, "superseded_certifications", 0, "rerun_only_passes", 0)
	inc := func(k string, n int) { metrics.Set(k, metrics.Int(k)+n) }
	branches := map[string][]int{}
	heads := map[string][]int{}
	pushes := map[int][]efficiencyPush{}
	type readinessInfo struct {
		first       float64
		transitions []efficiencyTransition
	}
	readiness := map[int]readinessInfo{}
	var reviews []int
	numbers := make([]int, 0, len(prs))
	for n := range prs {
		numbers = append(numbers, n)
	}
	sort.Ints(numbers)
	for _, n := range numbers {
		pr := prs[n]
		bk := evidenceTuple(efficiencyGithubOr(pr.Get("headRepository")).Get("databaseId"), Idx(pr, "headRefName"))
		branches[bk] = append(branches[bk], n)
		hk := evidenceHashKey(Idx(pr, "headRefOid"))
		heads[hk] = append(heads[hk], n)
		events := evidenceIter(Idx(pr, "events"))
		var ready, draft []float64
		for _, e := range events {
			switch Idx(e, "__typename") {
			case "ReadyForReviewEvent":
				ready = append(ready, efficiencyGithubStamp(Idx(e, "createdAt")))
			case "ConvertToDraftEvent":
				draft = append(draft, efficiencyGithubStamp(Idx(e, "createdAt")))
			}
		}
		sort.Float64s(ready)
		sort.Float64s(draft)
		var initiallyDraft bool
		if len(ready) > 0 && len(draft) > 0 {
			initiallyDraft = ready[0] <= draft[0]
		} else {
			initiallyDraft = len(ready) > 0 || (Truthy(Idx(pr, "isDraft")) && len(draft) == 0)
		}
		var firstReady float64
		if initiallyDraft {
			if len(ready) > 0 {
				firstReady = ready[0]
			}
		} else {
			firstReady = efficiencyGithubStamp(Idx(pr, "createdAt"))
		}
		var transitions []efficiencyTransition
		for _, at := range ready {
			transitions = append(transitions, efficiencyTransition{at, true})
		}
		for _, at := range draft {
			transitions = append(transitions, efficiencyTransition{at, false})
		}
		sort.SliceStable(transitions, func(i, j int) bool {
			a, b := transitions[i], transitions[j]
			if a.at != b.at {
				return a.at < b.at
			}
			return !a.ready && b.ready
		})
		readiness[n] = readinessInfo{firstReady, transitions}
		for _, e := range events {
			if JSONEqual(Idx(e, "__typename"), "HeadRefForcePushedEvent") && Truthy(Idx(e, "afterCommit")) {
				pushes[n] = append(pushes[n], efficiencyPush{0, efficiencyGithubStamp(Idx(e, "createdAt")), Idx(e, "afterCommit", "oid")})
			}
		}
		merge := efficiencyGithubStamp(Idx(pr, "mergedAt"))
		if flo <= merge && merge < fhi {
			count := 0
			for _, ev := range events {
				e := evidenceAsMap(ev)
				if !JSONEqual(Idx(e, "__typename"), "PullRequestReview") {
					continue
				}
				submitted := efficiencyGithubStamp(e.Get("submittedAt"))
				if !(0 < submitted && submitted <= merge) {
					continue
				}
				login, _ := efficiencyGithubOr(Idx(e, "author")).Get("login").(string)
				if Truthy(Idx(e, "isCopilotCodeReview")) || strings.Contains(strings.ToLower(login), "copilot") {
					count++
				}
			}
			reviews = append(reviews, count)
			inc("merged_prs", 1)
			if count >= 4 {
				inc("review_prs_at_least_4", 1)
			}
		}
	}

	eligibleFor := func(group []int, at float64) []int {
		seen := map[int]bool{}
		var out []int
		for _, n := range group {
			if seen[n] {
				continue
			}
			pr := prs[n]
			if efficiencyGithubStamp(Idx(pr, "createdAt")) <= at && (!Truthy(Idx(pr, "closedAt")) || at <= efficiencyGithubStamp(Idx(pr, "closedAt"))) {
				seen[n] = true
				out = append(out, n)
			}
		}
		return out
	}
	type match struct {
		n   int
		run *Map
	}
	var matched []match
	for _, r := range runs {
		run := evidenceAsMap(r)
		event, sha := Idx(run, "event"), Idx(run, "head_sha")
		switch event {
		case "pull_request", "pull_request_target", "dynamic", "push":
		default:
			continue
		}
		at := efficiencyGithubStamp(Idx(run, "created_at"))
		branch := branches[evidenceTuple(efficiencyGithubOr(run.Get("head_repository")).Get("id"), Idx(run, "head_branch"))]
		var direct []int
		repoID := efficiencyGithubOr(run.Get("repository")).Get("id")
		for _, p := range evidenceIter(Idx(run, "pull_requests")) {
			pr := evidenceAsMap(p)
			num, isInt := Idx(pr, "number").(int)
			if !isInt || prs[num] == nil {
				continue
			}
			baseRepo := efficiencyGithubOr(efficiencyGithubOr(pr.Get("base")).Get("repo")).Get("id")
			if baseRepo == nil || JSONEqual(baseRepo, repoID) {
				direct = append(direct, num)
			}
		}
		groups := [][]int{branch}
		if event != "push" {
			groups = [][]int{direct, branch, heads[evidenceHashKey(sha)]}
		}
		found := -1
		for _, group := range groups {
			if eligible := eligibleFor(group, at); len(eligible) == 1 {
				found = eligible[0]
				break
			}
		}
		if found < 0 {
			continue
		}
		n := found
		name, _ := run.Get("name").(string)
		if (event == "push" && !JSONEqual(Idx(run, "head_branch"), "main") && !JSONEqual(Idx(run, "head_branch"), "master")) ||
			(event == "pull_request" && evidenceSearch(`/\s*synchronize\s*/`, name) != nil) {
			kind := 1
			if event == "push" {
				kind = 2
			}
			pushes[n] = append(pushes[n], efficiencyPush{kind, at, sha})
		}
		matched = append(matched, match{n, run})
	}

	type kept struct {
		at  float64
		sha any
	}
	keptPushes := map[int][]kept{}
	pushNumbers := make([]int, 0, len(pushes))
	for n := range pushes {
		pushNumbers = append(pushNumbers, n)
	}
	sort.Ints(pushNumbers)
	for _, n := range pushNumbers {
		rows := append([]efficiencyPush(nil), pushes[n]...)
		sort.SliceStable(rows, func(i, j int) bool {
			return evidenceCompare([]any{rows[i].kind, rows[i].at, rows[i].sha}, []any{rows[j].kind, rows[j].at, rows[j].sha}) < 0
		})
		var list []kept
		for _, row := range rows {
			dup := false
			for _, k := range list {
				if JSONEqual(k.sha, row.sha) && math.Abs(k.at-row.at) < 300 {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			list = append(list, kept{row.at, row.sha})
			first := readiness[n].first
			if first != 0 && first < row.at && flo <= row.at && row.at < fhi {
				inc("pushes_after_ready", 1)
			}
		}
		keptPushes[n] = list
	}

	superseded := func(n int, head any, start, end float64) bool {
		same := func(sha any) bool {
			s, ok := sha.(string)
			h, hok := head.(string)
			return ok && s != "" && hok && strings.HasPrefix(s, h)
		}
		for _, k := range keptPushes[n] {
			if start < k.at && k.at <= end && !same(k.sha) {
				return true
			}
		}
		pr := prs[n]
		return Truthy(Idx(pr, "mergedAt")) && !same(Idx(pr, "headRefOid"))
	}

	for _, m := range matched {
		n, run := m.n, m.run
		sha := Idx(run, "head_sha")
		started := efficiencyGithubStamp(Idx(run, "created_at"))
		updated := efficiencyGithubStamp(Idx(run, "updated_at"))
		info := readiness[n]
		readyAtStart := info.first != 0 && info.first <= started
		for i := len(info.transitions) - 1; i >= 0; i-- {
			if info.transitions[i].at <= started {
				readyAtStart = info.transitions[i].ready
				break
			}
		}
		name, _ := run.Get("name").(string)
		suffix := strings.ToLower(name)
		conclusion := Idx(run, "conclusion")
		concluded := conclusion != nil && !JSONEqual(conclusion, "skipped") && !JSONEqual(conclusion, "neutral") && !JSONEqual(conclusion, "action_required")
		if JSONEqual(Idx(run, "event"), "pull_request") && info.first != 0 && info.first <= started &&
			!strings.HasSuffix(suffix, "/ draft") && (readyAtStart || strings.HasSuffix(suffix, "/ ready")) && concluded {
			if superseded(n, sha, started, updated) {
				inc("superseded_hosted_runs", 1)
			}
		}
		merge := efficiencyGithubStamp(Idx(prs[n], "mergedAt"))
		if merge != 0 && flo <= started && started < fhi && JSONEqual(conclusion, "success") &&
			evidenceCompare(Idx(run, "run_attempt"), 1) > 0 && JSONEqual(Idx(run, "head_sha"), Idx(prs[n], "headRefOid")) && updated <= merge {
			for p := range attempts(run) {
				past := evidenceAsMap(p)
				switch past.Get("conclusion") {
				case "failure", "timed_out", "startup_failure":
				default:
					continue
				}
				if JSONEqual(Idx(past, "head_sha"), sha) && efficiencyGithubStamp(Idx(past, "updated_at")) <= merge {
					inc("rerun_only_passes", 1)
					break
				}
			}
		}
	}
	certNumbers := make([]int, 0, len(certPRs))
	for n := range certPRs {
		certNumbers = append(certNumbers, n)
	}
	sort.Ints(certNumbers)
	for _, n := range certNumbers {
		if prs[n] == nil {
			continue
		}
		for _, c := range certPRs[n] {
			if superseded(n, c.SHA, c.Start, c.End) {
				inc("superseded_certifications", 1)
			}
		}
	}
	var p50, p90 any
	if len(reviews) > 0 {
		p50 = evidenceMedian(ToAny(reviews))
	}
	if len(reviews) > 1 {
		q := efficiencyGithubInclusiveQuantiles(reviews, 10)
		p90 = q[len(q)-1]
	} else if len(reviews) == 1 {
		p90 = reviews[0]
	}
	return metrics.Set("review_rounds_p50", p50).Set("review_rounds_p90", p90)
}

// efficiencyGithubInclusiveQuantiles is statistics.quantiles(data, n=n,
// method="inclusive") for integers.
func efficiencyGithubInclusiveQuantiles(values []int, n int) []float64 {
	data := append([]int(nil), values...)
	sort.Ints(data)
	m := len(data) - 1
	out := make([]float64, 0, n-1)
	for i := 1; i < n; i++ {
		j, delta := i*m/n, i*m%n
		out = append(out, float64(data[j]*(n-delta)+data[j+1]*delta)/float64(n))
	}
	return out
}

// TIMELINE (efficiency_github.py), byte-identical.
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
