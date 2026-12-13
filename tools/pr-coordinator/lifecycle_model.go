package main

// Turn timing evidence into visible intervals and non-overlapping PR-hours.

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	lifecycleModelDay              = 86400
	lifecycleModelReviewEscalation = 3
	// lmNone marks an unknown optional timestamp in the model's arithmetic.
	lmNone = math.MinInt
)

var (
	lifecycleModelOrder    = []string{"dev", "review", "cert", "lane", "refresh", "checks", "hosted", "queue"}
	lifecycleModelPriority = []string{"queue", "hosted", "refresh", "cert", "review", "lane", "checks", "dev"}
)

// lifecycleModelWeb is the repository's web URL.
func lifecycleModelWeb() string { return P.Web }

// lifecycleModelStamp is the epoch seconds of an optional timestamp read
// from a dynamic value; ok is false when it is unset. It panics with
// ValueError on text that is not a timestamp.
func lifecycleModelStamp(value any) (int, bool) {
	if !Truthy(value) {
		return 0, false
	}
	s, ok := value.(string)
	if !ok {
		panic(&PyErr{Type: "AttributeError", Msg: "'" + typeName(value) + "' object has no attribute 'replace'"})
	}
	n, ok := lcInstant(s)
	if !ok {
		panic(ValueError("Invalid isoformat string: " + strconv.Quote(s)))
	}
	return n, true
}

// lmOr is `a or b` for optional timestamps (0 counts as unset).
func lmOr(a, b int) int {
	if a == lmNone || a == 0 {
		return b
	}
	return a
}

// lmTruthy reports a set, nonzero optional timestamp.
func lmTruthy(a int) bool { return a != lmNone && a != 0 }

// lifecycleFullmatch compiles a pattern that must match the whole text.
func lifecycleFullmatch(pattern string) *regexp.Regexp {
	return regexp.MustCompile(`\A(?:` + pattern + `)\z`)
}

// lifecycleModelReviewRounds counts distinct commits with a submitted
// Copilot review; reviewer must match the whole login.
func lifecycleModelReviewRounds(events []ghEvent, reviewer *regexp.Regexp) int {
	heads := map[string]bool{}
	for _, e := range events {
		if e.Typename != "PullRequestReview" || e.SubmittedAt == "" {
			continue
		}
		switch e.State {
		case "APPROVED", "COMMENTED", "CHANGES_REQUESTED", "DISMISSED":
		default:
			continue
		}
		if !reviewer.MatchString(e.Author.login()) {
			continue
		}
		if head := e.Commit.oid(); head != "" {
			heads[head] = true
		}
	}
	return len(heads)
}

// lmCeilP90 is the index of the 90th percentile of n sorted values.
func lmCeilP90(n int) int { return int(math.Ceil(float64(n)*0.9)) - 1 }

func lifecycleModelWeeklyReviews(rows []lcReviewRound, now int) lcWeekly {
	var results []int
	for _, row := range rows {
		if row.Merged == nil {
			continue
		}
		if m := *row.Merged; now-7*lifecycleModelDay <= m && m <= now {
			results = append(results, row.Rounds)
		}
	}
	sort.Ints(results)
	out := lcWeekly{PRs: len(results)}
	if n := len(results); n > 0 {
		out.P90 = &results[lmCeilP90(n)]
	}
	for _, c := range results {
		if c >= 4 {
			out.FourOrMore++
		}
	}
	return out
}

// lmRange is a [start, end] interval.
type lmRange = [2]int

func lifecycleModelUnion(ranges []lmRange) []lmRange {
	sorted := slices.Clone(ranges)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i][0] != sorted[j][0] {
			return sorted[i][0] < sorted[j][0]
		}
		return sorted[i][1] < sorted[j][1]
	})
	output := []lmRange{}
	for _, r := range sorted {
		a, b := r[0], r[1]
		if b < a {
			continue
		}
		if len(output) > 0 && a <= output[len(output)-1][1] {
			last := &output[len(output)-1]
			last[1] = max(b, last[1])
		} else {
			output = append(output, lmRange{a, b})
		}
	}
	return output
}

func lifecycleModelMinus(ranges []lmRange, exclusions []lmRange) []lmRange {
	out := []lmRange{}
	for _, r := range ranges {
		a, b := r[0], r[1]
		for _, ex := range exclusions {
			x, y := ex[0], ex[1]
			if y <= a {
				continue
			}
			if x >= b {
				break
			}
			if x > a {
				out = append(out, lmRange{a, min(x, b)})
			}
			a = max(a, y)
		}
		if b > a {
			out = append(out, lmRange{a, b})
		}
	}
	return out
}

var lmLanePatterns = []struct {
	re   *regexp.Regexp
	name string
}{
	{regexp.MustCompile("windows"), "Windows"},
	{regexp.MustCompile("macos|darwin"), "macOS"},
	{regexp.MustCompile("arm64|aarch64|ubuntu-.*-arm"), "Linux ARM64"},
	{regexp.MustCompile("ubuntu|linux"), "Linux x64"},
}

func lifecycleModelLane(job ghJob) string {
	for _, source := range []string{strings.ToLower(job.Name), strings.ToLower(strings.Join(job.Labels, " "))} {
		for _, p := range lmLanePatterns {
			if p.re.MatchString(source) {
				return p.name
			}
		}
	}
	return "Other"
}

func lifecycleModelOutcome(conclusion string) string {
	switch conclusion {
	case "cancelled", "stale", "aborted", "superseded":
		return "cancelled"
	case "failure", "error", "fail", "timed_out", "startup_failure", "action_required":
		return "failed"
	}
	return "running"
}

// lmAddOpts are a segment's optional attributes.
type lmAddOpts struct {
	Activity string // default "running"
	Status   string // default Activity
	URL      string // default the PR's link
	Detail   bool   // a job row rather than a phase segment
	Note     string
	Lane     string
	Run      *int
	Job      string
}

type lmAddFunc func(phase string, start, end int, label string, o lmAddOpts)
type lmWasteFunc func(kind, label string, at int, url string, count int, note string)

type lmTransition struct {
	at          int
	stage, note string
}

func lifecycleModelCoordinator(number int, history *lcHistory, train *lcTrainRow, holder, merged, finish int, add lmAddFunc) {
	var transitions []lmTransition
	trainRe := regexp.MustCompile(fmt.Sprintf(`^train #%d: (\w+): (.*)`, number))
	for _, item := range history.Log {
		at, msg := lcStamp(item.At), item.Text
		if m := trainRe.FindStringSubmatch(msg); m != nil {
			transitions = append(transitions, lmTransition{at, m[1], m[2]})
		} else if strings.HasPrefix(msg, fmt.Sprintf("lane: #%d waiting", number)) {
			transitions = append(transitions, lmTransition{at, "waiting", "Waiting for a conflict-free lane slot"})
		} else if strings.HasPrefix(msg, fmt.Sprintf("lane: #%d merges cleanly", number)) {
			transitions = append(transitions, lmTransition{at, "granted", "Lane slot granted"})
		}
	}
	if train != nil && train.At != "" {
		transitions = append(transitions, lmTransition{lcStamp(train.At), train.Stage, train.Note})
	}
	if lmTruthy(holder) && !lmTruthy(merged) {
		transitions = append(transitions, lmTransition{holder, "granted", "Lane slot held"})
	}
	sort.SliceStable(transitions, func(i, j int) bool { return transitions[i].at < transitions[j].at })
	type current struct {
		phase string
		at    int
		note  string
	}
	var cur *current
	for _, t := range append(transitions, lmTransition{finish, "terminal", ""}) {
		at, stage, note := t.at, t.stage, t.note
		if at > finish {
			continue
		}
		if stage == "granted" && (cur == nil || cur.phase != "lane") {
			continue
		}
		text := strings.ToLower(note)
		phase := ""
		if stage == "waiting" {
			if strings.Contains(text, "slot") || strings.Contains(text, "lane") {
				phase = "lane"
			} else if strings.Contains(text, "pr checks") {
				phase = "checks"
			}
		} else if stage == "fixing" {
			phase = "refresh"
		}
		if cur != nil && cur.phase == phase {
			continue
		}
		if cur != nil {
			activity := "waiting"
			if cur.phase == "refresh" {
				activity = "running"
			}
			end := at
			if stage == "terminal" && !lmTruthy(merged) {
				end = lmNone
			}
			status := activity
			detail := "Coordinator log · minute precision"
			if stage == "blocked" {
				status = lifecycleModelOutcome("fail")
				detail = "Coordinator log · " + note
			}
			add(cur.phase, cur.at, end, cur.note, lmAddOpts{Activity: activity, Status: status, Note: detail})
			if stage == "blocked" {
				add(cur.phase, at, at, note, lmAddOpts{Status: "failed"})
			}
		}
		if phase != "" {
			cur = &current{phase, at, note}
		} else {
			cur = nil
		}
	}
}

type lmMilestone struct {
	at     int
	state  string
	url    string
	source string
}

// lmShaFor is the first status SHA starting with short, or short.
func lmShaFor(shas []string, short string) string {
	for _, s := range shas {
		if strings.HasPrefix(s, short) {
			return s
		}
	}
	return short
}

// lmPrefix is the first n code points of s.
func lmPrefix(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func lifecycleModelCertifications(number int, history *lcHistory, statuses map[string][]ghStatus, head string, merged int,
	latest func(string, int) int, add lmAddFunc, waste lmWasteFunc) {
	type key struct{ sha, layer string }
	var order []key
	groups := map[key][]lmMilestone{}
	group := func(k key) []lmMilestone {
		if _, ok := groups[k]; !ok {
			order = append(order, k)
			groups[k] = []lmMilestone{}
		}
		return groups[k]
	}
	shas := sortedKeys(statuses)
	for _, sha := range shas {
		for _, entry := range statuses[sha] {
			k := key{sha, strings.TrimPrefix(entry.Context, P.Cfg.Certification.StatusPrefix)}
			groups[k] = append(group(k), lmMilestone{at: lcStamp(entry.CreatedAt), state: entry.State,
				url: entry.TargetURL, source: "GitHub commit status"})
		}
	}
	names := map[string]string{"macos": "macos-arm64", "windows": "windows-x64", "linux": "linux-x64", "local-linux": "linux-x64"}
	nameOf := func(target string) string {
		if n, ok := names[target]; ok {
			return n
		}
		return target
	}
	for _, cert := range history.Certs {
		if cert.PR != number || cert.SHA == "" {
			continue
		}
		sha := lmShaFor(shas, cert.SHA)
		layer := nameOf(cert.Target)
		if l, ok := P.Cfg.Certification.Layers[cert.Target]; ok {
			layer = l
		}
		if layer == "platform" {
			layer = cmp.Or(P.HostSpec(cert.Host).Platform, nameOf(cert.Target))
		}
		k := key{sha, layer}
		groups[k] = append(group(k), lmMilestone{at: lcStamp(cert.At), state: cert.Status,
			source: "Coordinator certification record"})
	}
	exitRe := regexp.MustCompile(fmt.Sprintf(`^PR #%d: ([\w-]+) cert exit (\d+) on ([a-f0-9]+)`, number))
	for _, item := range history.Log {
		m := exitRe.FindStringSubmatch(item.Text)
		if m == nil {
			continue
		}
		target, code, short := m[1], m[2], m[3]
		at := lcStamp(item.At)
		k := key{lmShaFor(shas, short), nameOf(target)}
		found := false
		for _, old := range group(k) {
			if abs(at-old.at) < 120 && old.state != "running" && old.state != "pending" && old.state != "queued" {
				found = true
				break
			}
		}
		if !found {
			state := "failure"
			if code == "0" {
				state = "success"
			}
			groups[k] = append(groups[k], lmMilestone{at: at, state: state, source: "Coordinator certification exit"})
		}
	}
	web := lifecycleModelWeb()
	for _, k := range order {
		sha, platform := k.sha, k.layer
		milestones := slices.Clone(groups[k])
		valid := strings.HasPrefix(head, sha)
		pending, running, lastTerminal := lmNone, lmNone, lmNone
		name := "Certification · " + platform
		commit := web + "/commit/" + sha
		sort.SliceStable(milestones, func(i, j int) bool { return milestones[i].at < milestones[j].at })
		for _, ms := range milestones {
			at, state := ms.at, ms.state
			detail := ms.source + " · " + lmPrefix(sha, 9)
			if !valid {
				detail += " · superseded head"
			}
			url := cmp.Or(ms.url, commit)
			switch {
			case state == "queued":
				if pending == lmNone {
					pending = at
				}
			case state == "running" || state == "pending":
				if pending != lmNone && pending <= at {
					add("cert", pending, at, name, lmAddOpts{Activity: "waiting", URL: url, Note: detail, Lane: platform})
					pending = lmNone
				}
				if running == lmNone {
					running = at
				}
			default:
				// GitHub and the coordinator may both record the same finish.
				if lastTerminal != lmNone && at-lastTerminal < 120 && running == lmNone && pending == lmNone {
					continue
				}
				result := lifecycleModelOutcome(state)
				if running != lmNone && at >= running {
					add("cert", running, at, name, lmAddOpts{Status: result, URL: url, Note: detail, Lane: platform})
				} else if pending != lmNone {
					add("cert", pending, at, name, lmAddOpts{Activity: "waiting", Status: result, URL: url, Note: detail, Lane: platform})
				} else {
					add("cert", at, at, fmt.Sprintf("%s: %s; no start observed", name, state),
						lmAddOpts{Status: result, URL: url, Note: detail, Lane: platform})
				}
				terminalResult := false
				switch state {
				case "pass", "success", "failure", "fail", "error":
					terminalResult = true
				}
				if !valid && state != "skipped" && state != "superseded" && (running != lmNone || terminalResult) {
					waste("superseded_certs", name, at, url, 1, detail)
				}
				pending, running = lmNone, lmNone
				lastTerminal = at
			}
		}
		detail := lmPrefix(sha, 9)
		if !valid {
			detail += " · superseded head"
		}
		if pending != lmNone || running != lmNone {
			start, activity := pending, "waiting"
			if running != lmNone {
				start, activity = running, "running"
			}
			ended := merged
			if !valid {
				ended = lmOr(latest(sha, start), merged)
			}
			result := activity
			if !valid {
				result = "cancelled"
			}
			if lmTruthy(ended) || valid {
				add("cert", start, ended, name, lmAddOpts{Activity: activity, Status: result, URL: commit, Note: detail, Lane: platform})
			} else {
				add("cert", start, start, name+": final time unknown", lmAddOpts{Status: result, URL: commit, Note: detail, Lane: platform})
			}
		}
	}
}

// sortedKeys returns a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

type lmTimed struct {
	at    int
	index int
	e     *ghEvent
}

type lmQueueEntry struct {
	begin, end int
	reason     string
}

type lmMovement struct {
	at  int
	sha string
}

// lifecycleModelBuild builds one PR's lifecycle. jobLists maps run IDs to
// their jobs; checks and statuses map head SHAs to their records; train
// is nil when absent and holder is lmNone when absent.
func lifecycleModelBuild(number int, pr *ghPR, runs []ghRun, jobLists map[int][]ghJob, checks map[string][]ghCheck,
	statuses map[string][]ghStatus, groups []ghRun, history *lcHistory, train *lcTrainRow, holder int, now int) *lcSeries {
	link := fmt.Sprintf("%s/pull/%d", lifecycleModelWeb(), number)
	created := lcStamp(pr.CreatedAt)
	var byTime []lmTimed
	for i := range pr.Events {
		if e := &pr.Events[i]; e.CreatedAt != "" {
			byTime = append(byTime, lmTimed{lcStamp(e.CreatedAt), i, e})
		}
	}
	sort.SliceStable(byTime, func(i, j int) bool {
		if byTime[i].at != byTime[j].at {
			return byTime[i].at < byTime[j].at
		}
		return byTime[i].index < byTime[j].index
	})
	merged := lcStamp(pr.MergedAt)
	if !lmTruthy(merged) {
		merged = lmNone
		for _, t := range byTime {
			if t.e.Typename == "MergedEvent" {
				merged = t.at
				break
			}
		}
	}
	finish := lmOr(merged, now)
	first, source := created, "PR opened (first push not exposed by GitHub)"
	havePush := false
	for _, e := range pr.Events {
		if e.Commit == nil || e.Commit.PushedDate == "" {
			continue
		}
		at := lcStamp(e.Commit.PushedDate)
		if created-7*lifecycleModelDay <= at && at <= created {
			if !havePush || at < first {
				first, source = at, "GitHub push timestamp"
				havePush = true
			}
		}
	}
	segments := []lcSegment{}
	jobs := []lcSegment{}
	wasted := []lcWaste{}
	add := func(phase string, start, end int, label string, o lmAddOpts) {
		if start == lmNone || start > finish || (end != lmNone && (end < start || end < first)) {
			return
		}
		activity := cmp.Or(o.Activity, "running")
		var e *int
		if end != lmNone {
			e = lcOpt(min(end, finish))
		} else if lmTruthy(merged) {
			e = lcOpt(merged)
		}
		seg := lcSegment{Phase: phase, Start: max(first, start), End: e, Label: label, Activity: activity,
			Status: cmp.Or(o.Status, activity), URL: cmp.Or(o.URL, link), Note: o.Note, Lane: o.Lane, Run: o.Run, Job: o.Job}
		if o.Detail {
			jobs = append(jobs, seg)
		} else {
			segments = append(segments, seg)
		}
	}
	waste := func(kind, label string, at int, url string, count int, note string) {
		if first <= at && at <= finish {
			wasted = append(wasted, lcWaste{Kind: kind, Label: label, At: at, URL: url, Count: count, Note: note})
		}
	}
	var transitions []string
	for _, t := range byTime {
		if kind := t.e.Typename; kind == "ReadyForReviewEvent" || kind == "ConvertToDraftEvent" {
			transitions = append(transitions, kind)
		}
	}
	initiallyDraft := pr.draft()
	if len(transitions) > 0 {
		initiallyDraft = transitions[0] == "ReadyForReviewEvent"
	}
	readyStart := created
	if initiallyDraft {
		readyStart = lmNone
	}
	var ready []lmRange
	var queue []lmQueueEntry
	requested, entered := lmNone, lmNone
	var movements []lmMovement
	for _, run := range runs {
		movements = append(movements, lmMovement{lcStamp(run.CreatedAt), run.HeadSHA})
	}
	for _, t := range byTime {
		at, e := t.at, t.e
		switch kind := e.Typename; {
		case kind == "ReadyForReviewEvent" && readyStart == lmNone:
			readyStart = at
		case kind == "ConvertToDraftEvent" && readyStart != lmNone:
			ready = append(ready, lmRange{readyStart, at})
			readyStart = lmNone
		case kind == "ReviewRequestedEvent" && strings.Contains(strings.ToLower(e.RequestedReviewer.login()), "copilot"):
			if requested != lmNone {
				add("review", requested, at, "Copilot request replaced", lmAddOpts{Activity: "waiting", Status: "cancelled"})
			}
			requested = at
		case kind == "PullRequestReview" && strings.Contains(strings.ToLower(e.Author.login()), "copilot"):
			if submitted := lcStamp(e.SubmittedAt); submitted != lmNone {
				add("review", min(lmOr(requested, at), submitted), submitted, "Copilot review turnaround",
					lmAddOpts{Activity: "waiting", URL: e.URL,
						Note: "Request to submission, or review creation to submission if no request was visible."})
				requested = lmNone
			}
		case kind == "AddedToMergeQueueEvent":
			if entered != lmNone {
				queue = append(queue, lmQueueEntry{entered, at, "re-enqueued"})
			}
			entered = at
		case kind == "RemovedFromMergeQueueEvent":
			reason := cmp.Or(e.Reason, "unknown reason")
			if entered != lmNone {
				queue = append(queue, lmQueueEntry{entered, at, reason})
				entered = lmNone
			}
			if reason != "merged" {
				label := "Removed from queue: " + reason
				waste("queue_removals", label, at, link, 1, "")
				add("queue", at, at, label, lmAddOpts{Status: "failed"})
			}
		case kind == "HeadRefForcePushedEvent" && e.AfterCommit != nil:
			movements = append(movements, lmMovement{at, e.AfterCommit.OID})
		}
	}
	if readyStart != lmNone {
		ready = append(ready, lmRange{readyStart, finish + 1})
	}
	if requested != lmNone {
		add("review", requested, merged, "Waiting for Copilot", lmAddOpts{Activity: "waiting"})
	}
	if entered != lmNone {
		reason := ""
		if lmTruthy(merged) {
			reason = "merged"
		}
		queue = append(queue, lmQueueEntry{entered, merged, reason})
	}
	latest := func(sha string, start int) int {
		best := lmNone
		for _, m := range movements {
			if m.at > start && !strings.HasPrefix(m.sha, sha) && (best == lmNone || m.at < best) {
				best = m.at
			}
		}
		return best
	}
	var readyOrder []string
	readyBySha := map[string][]ghRun{}
	for _, run := range runs {
		createdRun := lcStamp(run.CreatedAt)
		suffix := strings.ToLower(run.Name)
		if createdRun < first || createdRun > finish || strings.HasSuffix(suffix, "/ draft") {
			continue
		}
		inReady := strings.HasSuffix(suffix, "/ ready")
		for _, rg := range ready {
			if rg[0] <= createdRun && createdRun < rg[1] {
				inReady = true
			}
		}
		if inReady {
			if _, ok := readyBySha[run.HeadSHA]; !ok {
				readyOrder = append(readyOrder, run.HeadSHA)
			}
			readyBySha[run.HeadSHA] = append(readyBySha[run.HeadSHA], run)
		}
	}
	queueIDs := map[int]bool{}
	for _, q := range queue {
		begin, end, reason := q.begin, q.end, q.reason
		stop := lmOr(end, finish)
		var occupied []lmRange
		for _, run := range groups {
			at := lcStamp(run.CreatedAt)
			if !(begin <= at && at <= stop) || queueIDs[run.ID] {
				continue
			}
			queueIDs[run.ID] = true
			url := run.HTMLURL
			result := lifecycleModelOutcome(run.Conclusion)
			started := lcStamp(run.RunStartedAt)
			done := lmNone
			if run.Status == "completed" {
				done = lcStamp(run.UpdatedAt)
			}
			switch run.Status {
			case "queued", "waiting", "requested", "pending":
			default:
				if lmTruthy(started) && started <= stop {
					occupied = append(occupied, lmRange{started, min(lmOr(done, stop), stop)})
					end2 := lmNone
					if lmTruthy(done) || lmTruthy(end) {
						end2 = min(lmOr(done, stop), stop)
					}
					add("queue", started, end2, "Merge-group checks", lmAddOpts{Status: result, URL: url, Run: lcOpt(run.ID)})
				}
			}
			if lmTruthy(done) && result != "running" && done <= stop {
				add("queue", done, done, "Merge-group checks", lmAddOpts{Status: result, URL: url, Run: lcOpt(run.ID)})
			}
			if result == "cancelled" {
				waste("cancelled_runs", "Cancelled merge-group run", at, url, 1, "")
			}
			if run.RunAttempt > 1 {
				waste("reruns", "Merge-group checks", at, url, run.RunAttempt-1, "")
			}
			for _, job := range jobLists[run.ID] {
				lifecycleModelJobParts("queue", job, run, lifecycleModelLane(job), false, finish, add)
			}
		}
		for _, r := range lifecycleModelMinus([]lmRange{{begin, stop}}, lifecycleModelUnion(occupied)) {
			start, finishWait := r[0], r[1]
			e := finishWait
			if end == lmNone && finishWait == now {
				e = lmNone
			}
			note := "Awaiting merge-group checks."
			if reason != "" {
				note = "Queue exit: " + reason
			}
			add("queue", start, e, "In merge queue", lmAddOpts{Activity: "waiting", Note: note})
		}
	}
	for _, sha := range readyOrder {
		superseded := sha != pr.HeadRefOid
		for _, run := range readyBySha[sha] {
			at, url := lcStamp(run.CreatedAt), run.HTMLURL
			selected, ok := jobLists[run.ID]
			if !ok {
				continue
			}
			note := "Head " + lmPrefix(sha, 9)
			if superseded {
				note += " · superseded"
			}
			if len(selected) == 0 {
				selected = []ghJob{}
				for _, check := range checks[sha] {
					if strings.Contains(check.DetailsURL, fmt.Sprintf("/actions/runs/%d/", run.ID)) {
						selected = append(selected, check.job())
					}
				}
			}
			cancelled := run.Conclusion == "cancelled"
			for _, job := range selected {
				if job.Conclusion == "cancelled" && max(job.RunAttempt, 1) < run.RunAttempt {
					cancelled = true
				}
			}
			if cancelled {
				waste("cancelled_runs", run.Name, at, url, 1, note)
			}
			if superseded && slices.ContainsFunc(selected, func(j ghJob) bool { return j.Conclusion != "skipped" && j.Conclusion != "neutral" }) {
				waste("superseded_runs", run.Name, at, url, 1, note)
			}
			if run.RunAttempt > 1 {
				waste("reruns", run.Name, at, url, run.RunAttempt-1, note)
			}
			var laneOrder []string
			lanes := map[string][]lmPiece{}
			for _, job := range selected {
				osLane := lifecycleModelLane(job)
				if _, ok := lanes[osLane]; !ok {
					laneOrder = append(laneOrder, osLane)
					lanes[osLane] = nil
				}
				lanes[osLane] = append(lanes[osLane], lifecycleModelJobParts("hosted", job, run, osLane, superseded, finish, add)...)
			}
			anyPieces := false
			for _, osLane := range laneOrder {
				pieces := lanes[osLane]
				if len(pieces) > 0 {
					anyPieces = true
				}
				var activeR, waitingR []lmRange
				for _, p := range pieces {
					if p.mode == "running" {
						activeR = append(activeR, lmRange{p.a, p.b})
					} else if p.mode == "waiting" {
						waitingR = append(waitingR, lmRange{p.a, p.b})
					}
				}
				active := lifecycleModelUnion(activeR)
				waiting := lifecycleModelUnion(waitingR)
				for _, mr := range []struct {
					mode   string
					ranges []lmRange
				}{{"running", active}, {"waiting", lifecycleModelMinus(waiting, active)}} {
					for _, r := range mr.ranges {
						a, b := r[0], r[1]
						end := b
						if b == now && run.Status != "completed" {
							end = lmNone
						}
						label := osLane + " · waiting for a runner"
						if mr.mode == "running" {
							label = osLane + " · hosted jobs"
						}
						add("hosted", a, end, label, lmAddOpts{Activity: mr.mode, URL: url, Lane: osLane, Note: note, Run: lcOpt(run.ID)})
					}
				}
			}
			status, conclusion := run.Status, run.Conclusion
			if !anyPieces && (status == "queued" || status == "requested" || status == "pending" || status == "waiting") {
				add("hosted", at, lmNone, "Workflow queued; jobs not yet visible", lmAddOpts{Activity: "waiting", URL: url, Note: note})
			} else if !anyPieces && len(selected) == 0 && conclusion != "skipped" && conclusion != "neutral" {
				started := lcStamp(run.RunStartedAt)
				done := lmNone
				if status == "completed" {
					done = lcStamp(run.UpdatedAt)
				}
				add("hosted", started, done, "Workflow activity; job timings unavailable",
					lmAddOpts{Status: lifecycleModelOutcome(conclusion), URL: url, Note: note, Run: lcOpt(run.ID)})
			}
			if lifecycleModelOutcome(conclusion) != "running" {
				done := lcStamp(run.UpdatedAt)
				add("hosted", done, done, run.Name, lmAddOpts{Status: lifecycleModelOutcome(conclusion), URL: url, Note: note})
			}
		}
	}
	lifecycleModelCoordinator(number, history, train, holder, merged, finish, add)
	lifecycleModelCertifications(number, history, statuses, pr.HeadRefOid, merged, latest, add, waste)
	var covered []lmRange
	for _, seg := range segments {
		covered = append(covered, lmRange{seg.Start, lmOr(lcVal(seg.End), finish)})
	}
	for _, r := range lifecycleModelMinus([]lmRange{{first, finish}}, lifecycleModelUnion(covered)) {
		a, b := r[0], r[1]
		end := b
		if b == now && !lmTruthy(merged) {
			end = lmNone
		}
		add("dev", a, end, "Draft / development and unrecorded time", lmAddOpts{Activity: "unknown", Status: "waiting", Note: source})
	}
	if lmTruthy(merged) {
		add("merged", merged, merged, "Merged", lmAddOpts{})
	}
	state := "open"
	if lmTruthy(merged) {
		state = "merged"
	} else if pr.draft() {
		state = "draft"
	}
	sort.SliceStable(segments, func(i, j int) bool { return segments[i].Start < segments[j].Start })
	return &lcSeries{
		Number:      number,
		Title:       pr.Title,
		URL:         link,
		State:       state,
		First:       first,
		FirstSource: source,
		Merged:      lcOpt(merged),
		Segments:    segments,
		Jobs:        jobs,
		Waste:       wasted,
	}
}

type lmPiece struct {
	a, b int
	mode string
}

func lifecycleModelJobParts(phase string, job ghJob, run ghRun, osLane string, superseded bool, finish int, add lmAddFunc) []lmPiece {
	conclusion := job.Conclusion
	result := lifecycleModelOutcome(conclusion)
	if conclusion == "skipped" || conclusion == "neutral" {
		return nil
	}
	queued, started, done := lcStamp(job.CreatedAt), lcStamp(job.StartedAt), lcStamp(job.CompletedAt)
	if lmTruthy(started) && lmTruthy(done) && started > done {
		started = lmNone
	}
	switch job.Status {
	case "queued", "waiting", "requested", "pending":
		started = lmNone
	}
	url := cmp.Or(job.HTMLURL, run.HTMLURL)
	attempt := ""
	if n := cmp.Or(job.RunAttempt, run.RunAttempt); n != 0 {
		attempt = strconv.Itoa(n)
	}
	note := fmt.Sprintf("%s · attempt %s", lmPrefix(run.HeadSHA, 9), attempt)
	if superseded {
		note += " · superseded head"
	}
	info := lmAddOpts{URL: url, Detail: true, Lane: osLane, Job: strconv.Itoa(job.ID), Run: lcOpt(run.ID), Note: note}
	var pieces []lmPiece
	if lmTruthy(queued) && (started == lmNone || started > queued) {
		o := info
		o.Activity, o.Status = "waiting", "waiting"
		if lmTruthy(done) && !lmTruthy(started) {
			o.Status = result
		}
		add(phase, queued, lmOr(started, done), job.Name, o)
		pieces = append(pieces, lmPiece{queued, lmOr(lmOr(started, done), finish), "waiting"})
	}
	if lmTruthy(started) {
		o := info
		o.Status = result
		add(phase, started, done, job.Name, o)
		pieces = append(pieces, lmPiece{started, lmOr(done, finish), "running"})
	}
	return pieces
}

// lmIndex is the position of s in list; s must be there.
func lmIndex(list []string, s string) int {
	if i := slices.Index(list, s); i >= 0 {
		return i
	}
	panic(ValueError(fmt.Sprintf("%q is not a lifecycle phase", s)))
}

func lifecycleModelSummarize(prs []*lcSeries) lcSummary {
	var merged []*lcSeries
	for _, pr := range prs {
		if lmTruthy(lcVal(pr.Merged)) {
			merged = append(merged, pr)
		}
	}
	aggregate := map[[2]string]int{}
	samples := map[string][]int{}
	counts := map[string]int{}
	type edge struct {
		index int
		start bool
	}
	for _, pr := range merged {
		segs := pr.Segments
		edges := map[int][]edge{}
		for index, seg := range segs {
			a := seg.Start
			b := lmOr(lcVal(seg.End), *pr.Merged)
			if a < b {
				edges[a] = append(edges[a], edge{index, true})
				edges[b] = append(edges[b], edge{index, false})
			}
		}
		ats := make([]int, 0, len(edges))
		for at := range edges {
			ats = append(ats, at)
		}
		sort.Ints(ats)
		var phaseOrder []string
		totals := map[string]int{}
		active := map[int]bool{}
		previous := pr.First
		for _, at := range ats {
			if len(active) > 0 && at > previous {
				indices := make([]int, 0, len(active))
				for i := range active {
					indices = append(indices, i)
				}
				sort.Ints(indices)
				var selected *lcSegment
				bestP, bestW := 0, false
				for _, i := range indices {
					seg := &segs[i]
					p := lmIndex(lifecycleModelPriority, seg.Phase)
					w := seg.Activity != "running"
					if selected == nil || p < bestP || (p == bestP && !w && bestW) {
						selected, bestP, bestW = seg, p, w
					}
				}
				aggregate[[2]string{selected.Phase, selected.Activity}] += at - previous
				if _, ok := totals[selected.Phase]; !ok {
					phaseOrder = append(phaseOrder, selected.Phase)
				}
				totals[selected.Phase] += at - previous
			}
			previous = at
			for _, ch := range edges[at] {
				if ch.start {
					active[ch.index] = true
				} else {
					delete(active, ch.index)
				}
			}
		}
		for _, phase := range phaseOrder {
			samples[phase] = append(samples[phase], totals[phase])
		}
		for _, e := range pr.Waste {
			counts[e.Kind] += e.Count
		}
	}
	rows := []lcPhaseRow{}
	for _, phase := range lifecycleModelOrder {
		observed := slices.Sorted(slices.Values(samples[phase]))
		if n := len(observed); n > 0 {
			rows = append(rows, lcPhaseRow{
				Phase: phase, PRs: n,
				Median:  lmFloorDiv(observed[(n-1)/2]+observed[n/2], 2),
				P90:     observed[lmCeilP90(n)],
				Waiting: aggregate[[2]string{phase, "waiting"}],
				Running: aggregate[[2]string{phase, "running"}],
				Unknown: aggregate[[2]string{phase, "unknown"}],
			})
		}
	}
	return lcSummary{Merged: len(merged), Phases: rows, Waste: counts}
}

// lmFloorDiv is integer division rounding toward negative infinity.
func lmFloorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}
