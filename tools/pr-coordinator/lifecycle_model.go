package main

// Turn timing evidence into visible intervals and non-overlapping PR-hours
// (lifecycle_model.py).

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	lifecycleModelDay              = 86400
	lifecycleModelReviewEscalation = 3
	// lmNone stands for Python's None in integer timestamps.
	lmNone = math.MinInt
)

var (
	lifecycleModelOrder    = []string{"dev", "review", "cert", "lane", "refresh", "checks", "hosted", "queue"}
	lifecycleModelPriority = []string{"queue", "hosted", "refresh", "cert", "review", "lane", "checks", "dev"}
)

// lifecycleModelWeb is WEB (P.web at import time).
func lifecycleModelWeb() string { return P.Web }

// lifecycleModelInstant is the epoch seconds of a timestamp GitHub always sets.
func lifecycleModelInstant(value any) int {
	s, ok := value.(string)
	if !ok {
		panic(&PyErr{Type: "AttributeError", Msg: "'" + pyTypeName(value) + "' object has no attribute 'replace'"})
	}
	t, naive, ok := ParseISO(strings.ReplaceAll(s, "Z", "+00:00"))
	if !ok {
		panic(ValueError("Invalid isoformat string: " + pyStrRepr(s)))
	}
	if naive {
		t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.Local)
	}
	// int(timestamp()) truncates toward zero.
	return int(math.Trunc(float64(t.UnixNano()) / 1e9))
}

// lifecycleModelStamp is the epoch seconds of an optional timestamp; ok is
// false when it is unset (Python returns None).
func lifecycleModelStamp(value any) (int, bool) {
	if !Truthy(value) {
		return 0, false
	}
	return lifecycleModelInstant(value), true
}

// lmStamp is stamp() with lmNone for None.
func lmStamp(value any) int {
	if n, ok := lifecycleModelStamp(value); ok {
		return n
	}
	return lmNone
}

// lmOr is Python's `a or b` for optional timestamps.
func lmOr(a, b int) int {
	if a == lmNone || a == 0 {
		return b
	}
	return a
}

// lmTruthy is the truthiness of an optional timestamp.
func lmTruthy(a int) bool { return a != lmNone && a != 0 }

// lmVal converts an optional timestamp to a JSON value.
func lmVal(a int) any {
	if a == lmNone {
		return nil
	}
	return a
}

// lmOpt reads an optional int from a JSON value.
func lmOpt(v any) int {
	if v == nil {
		return lmNone
	}
	n, ok := AsInt(v)
	if !ok {
		panic(TypeError("expected int, got " + pyTypeName(v)))
	}
	return n
}

// lifecycleFullmatch compiles a Python pattern for re.fullmatch.
func lifecycleFullmatch(pattern string) *regexp.Regexp {
	return regexp.MustCompile(`\A(?:` + pattern + `)\z`)
}

// lmLogin is (d.get(key) or {}).get("login") or "".
func lmLogin(d *Map, key string) string {
	m, _ := d.Get(key).(*Map)
	s, _ := m.Get("login").(string)
	return s
}

// lifecycleModelReviewRounds counts distinct commits with a submitted
// Copilot review; reviewer must match the whole login (re.fullmatch).
func lifecycleModelReviewRounds(events []any, reviewer *regexp.Regexp) int {
	heads := map[string]bool{}
	for _, e := range events {
		row, _ := e.(*Map)
		if Idx(e, "__typename") != "PullRequestReview" || !row.Truthy("submittedAt") {
			continue
		}
		switch row.Get("state") {
		case "APPROVED", "COMMENTED", "CHANGES_REQUESTED", "DISMISSED":
		default:
			continue
		}
		if !reviewer.MatchString(lmLogin(row, "author")) {
			continue
		}
		commit, _ := row.Get("commit").(*Map)
		if head := commit.Get("oid"); Truthy(head) {
			heads[PyRepr(head)] = true
		}
	}
	return len(heads)
}

// lmCeilP90 is math.ceil(n * 0.9) - 1.
func lmCeilP90(n int) int { return int(math.Ceil(float64(n)*0.9)) - 1 }

func lifecycleModelWeeklyReviews(rows []any, now int) *Map {
	var results []int
	for _, r := range rows {
		row := r.(*Map)
		merged := Idx(row, "merged")
		if merged == nil {
			continue
		}
		m := lmOpt(merged)
		if now-7*lifecycleModelDay <= m && m <= now {
			results = append(results, IdxInt(row, "rounds"))
		}
	}
	sort.Ints(results)
	n := len(results)
	var p90 any
	if n > 0 {
		p90 = results[lmCeilP90(n)]
	}
	four := 0
	for _, c := range results {
		if c >= 4 {
			four++
		}
	}
	return NewMap("prs", n, "p90", p90, "four_or_more", four)
}

// lmRange is a (start, end) tuple.
type lmRange = [2]int

func lifecycleModelUnion(ranges []lmRange) []lmRange {
	sorted := append([]lmRange(nil), ranges...)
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

func lifecycleModelLane(job *Map) string {
	var labels []string
	for _, l := range asList(job.Get("labels")) {
		labels = append(labels, IdxStrAny(l))
	}
	for _, source := range []string{strings.ToLower(IdxStr(job, "name")), strings.ToLower(strings.Join(labels, " "))} {
		for _, p := range lmLanePatterns {
			if p.re.MatchString(source) {
				return p.name
			}
		}
	}
	return "Other"
}

// IdxStrAny asserts a str (TypeError otherwise), as str.join requires.
func IdxStrAny(v any) string {
	s, ok := v.(string)
	if !ok {
		panic(TypeError("sequence item 0: expected str instance, " + pyTypeName(v) + " found"))
	}
	return s
}

func lifecycleModelOutcome(conclusion any) string {
	switch conclusion {
	case "cancelled", "stale", "aborted", "superseded":
		return "cancelled"
	case "failure", "error", "fail", "timed_out", "startup_failure", "action_required":
		return "failed"
	}
	return "running"
}

// lmAddOpts are add()'s keyword arguments; Extra holds **extra in order.
type lmAddOpts struct {
	Activity string // default "running"
	Status   string // default activity
	URL      any    // default link; None/"" also mean link
	Detail   bool
	Extra    *Map
}

type lmAddFunc func(phase string, start, end int, label string, o lmAddOpts)
type lmWasteFunc func(kind, label string, at int, url any, count int, extra *Map)

type lmTransition struct {
	at          int
	stage, note string
}

func lifecycleModelCoordinator(number int, history *Map, train *Map, holder, merged, finish int, add lmAddFunc) {
	var transitions []lmTransition
	trainRe := regexp.MustCompile(fmt.Sprintf(`^train #%d: (\w+): (.*)`, number))
	for _, item := range IdxList(history, "log") {
		date, msg := lmPair(item)
		if m := trainRe.FindStringSubmatch(msg); m != nil {
			transitions = append(transitions, lmTransition{lmStamp(date), m[1], m[2]})
		} else if strings.HasPrefix(msg, fmt.Sprintf("lane: #%d waiting", number)) {
			transitions = append(transitions, lmTransition{lmStamp(date), "waiting", "Waiting for a conflict-free lane slot"})
		} else if strings.HasPrefix(msg, fmt.Sprintf("lane: #%d merges cleanly", number)) {
			transitions = append(transitions, lmTransition{lmStamp(date), "granted", "Lane slot granted"})
		}
	}
	if train != nil && train.Truthy("at") {
		transitions = append(transitions, lmTransition{lmStamp(Idx(train, "at")), PyStr(Idx(train, "stage")), PyStr(train.GetOr("note", ""))})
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
			add(cur.phase, cur.at, end, cur.note, lmAddOpts{Activity: activity, Status: status, Extra: NewMap("note", detail)})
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
	url    any
	source string
}

// lmPair unpacks a (date, message) log entry.
func lmPair(item any) (any, string) {
	pair := IdxList(item)
	if len(pair) != 2 {
		panic(ValueError(fmt.Sprintf("not enough values to unpack (expected 2, got %d)", len(pair))))
	}
	return pair[0], PyStr(pair[1])
}

// lmShaFor is next((s for s in statuses if s.startswith(short)), short).
func lmShaFor(statuses *Map, short string) string {
	for _, s := range statuses.Keys() {
		if strings.HasPrefix(s, short) {
			return s
		}
	}
	return short
}

func lmPrefix(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func lifecycleModelCertifications(number int, history *Map, statuses *Map, head string, merged int, latest func(string, int) int, add lmAddFunc, waste lmWasteFunc) {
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
	for _, sha := range statuses.Keys() {
		for _, e := range asList(statuses.Get(sha)) {
			entry := e.(*Map)
			k := key{sha, strings.TrimPrefix(IdxStr(entry, "context"), P.CertPrefix)}
			groups[k] = append(group(k), lmMilestone{at: lmStamp(Idx(entry, "created_at")), state: PyStr(Idx(entry, "state")),
				url: Idx(entry, "target_url"), source: "GitHub commit status"})
		}
	}
	names := map[string]string{"macos": "macos-arm64", "windows": "windows-x64", "linux": "linux-x64", "local-linux": "linux-x64"}
	nameOf := func(target string) string {
		if n, ok := names[target]; ok {
			return n
		}
		return target
	}
	for _, c := range IdxList(history, "certs") {
		cert := c.(*Map)
		if !PyEqual(Idx(cert, "pr"), number) || !cert.Truthy("sha") {
			continue
		}
		short, target := PyStr(Idx(cert, "sha")), PyStr(Idx(cert, "target"))
		sha := lmShaFor(statuses, short)
		layers, _ := P.Get("certification", "layers", NewMap()).(*Map)
		layer := PyStr(layers.GetOr(target, nameOf(target)))
		if layer == "platform" {
			host, _ := cert.Get("host").(string)
			layer = PyStr(P.Hosts.Map(host).GetOr("platform", nameOf(target)))
		}
		k := key{sha, layer}
		groups[k] = append(group(k), lmMilestone{at: lmStamp(Idx(cert, "at")), state: PyStr(Idx(cert, "status")),
			url: nil, source: "Coordinator certification record"})
	}
	exitRe := regexp.MustCompile(fmt.Sprintf(`^PR #%d: ([\w-]+) cert exit (\d+) on ([a-f0-9]+)`, number))
	for _, item := range IdxList(history, "log") {
		date, message := lmPair(item)
		m := exitRe.FindStringSubmatch(message)
		if m == nil {
			continue
		}
		target, code, short := m[1], m[2], m[3]
		platform := nameOf(target)
		sha := lmShaFor(statuses, short)
		at := lmStamp(date)
		k := key{sha, platform}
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
			groups[k] = append(groups[k], lmMilestone{at: at, state: state, url: nil, source: "Coordinator certification exit"})
		}
	}
	web := lifecycleModelWeb()
	for _, k := range order {
		sha, platform := k.sha, k.layer
		milestones := append([]lmMilestone(nil), groups[k]...)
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
			url := ms.url
			if !Truthy(url) {
				url = commit
			}
			extra := func() *Map { return NewMap("note", detail, "lane", platform) }
			switch {
			case state == "queued":
				if pending == lmNone {
					pending = at
				}
			case state == "running" || state == "pending":
				if pending != lmNone && pending <= at {
					add("cert", pending, at, name, lmAddOpts{Activity: "waiting", URL: url, Extra: extra()})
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
					add("cert", running, at, name, lmAddOpts{Status: result, URL: url, Extra: extra()})
				} else if pending != lmNone {
					add("cert", pending, at, name, lmAddOpts{Activity: "waiting", Status: result, URL: url, Extra: extra()})
				} else {
					add("cert", at, at, fmt.Sprintf("%s: %s; no start observed", name, state), lmAddOpts{Status: result, URL: url, Extra: extra()})
				}
				terminalResult := false
				switch state {
				case "pass", "success", "failure", "fail", "error":
					terminalResult = true
				}
				if !valid && state != "skipped" && state != "superseded" && (running != lmNone || terminalResult) {
					waste("superseded_certs", name, at, url, 1, NewMap("note", detail))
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
				add("cert", start, ended, name, lmAddOpts{Activity: activity, Status: result, URL: commit, Extra: NewMap("note", detail, "lane", platform)})
			} else {
				add("cert", start, start, name+": final time unknown", lmAddOpts{Status: result, URL: commit, Extra: NewMap("note", detail, "lane", platform)})
			}
		}
	}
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
	e     *Map
}

type lmQueueEntry struct {
	begin, end int
	reason     any
}

type lmMovement struct {
	at  int
	sha string
}

// lifecycleModelBuild builds one PR's lifecycle. jobLists maps run IDs to job
// lists; checks and statuses map head SHAs to lists; train is nil when
// absent and holder is lmNone when absent.
func lifecycleModelBuild(number int, pr *Map, runs []any, jobLists map[int][]any, checks, statuses *Map,
	groups []any, history *Map, train *Map, holder int, now int) *Map {
	link := fmt.Sprintf("%s/pull/%d", lifecycleModelWeb(), number)
	created := lifecycleModelInstant(Idx(pr, "createdAt"))
	events := IdxList(pr, "events")
	var byTime []lmTimed
	for i, ev := range events {
		e := ev.(*Map)
		if e.Truthy("createdAt") {
			byTime = append(byTime, lmTimed{lifecycleModelInstant(e.Get("createdAt")), i, e})
		}
	}
	sort.SliceStable(byTime, func(i, j int) bool {
		if byTime[i].at != byTime[j].at {
			return byTime[i].at < byTime[j].at
		}
		return byTime[i].index < byTime[j].index
	})
	merged := lmStamp(Idx(pr, "mergedAt"))
	if !lmTruthy(merged) {
		merged = lmNone
		for _, t := range byTime {
			if Idx(t.e, "__typename") == "MergedEvent" {
				merged = t.at
				break
			}
		}
	}
	finish := lmOr(merged, now)
	first, source := created, "PR opened (first push not exposed by GitHub)"
	havePush := false
	for _, ev := range events {
		e := ev.(*Map)
		commit, _ := e.Get("commit").(*Map)
		if !Truthy(commit) || !commit.Truthy("pushedDate") {
			continue
		}
		at := lifecycleModelInstant(commit.Get("pushedDate"))
		if created-7*lifecycleModelDay <= at && at <= created {
			if !havePush || at < first {
				first, source = at, "GitHub push timestamp"
				havePush = true
			}
		}
	}
	segments := []any{}
	jobs := []any{}
	wasted := []any{}
	add := func(phase string, start, end int, label string, o lmAddOpts) {
		if start == lmNone || start > finish || (end != lmNone && (end < start || end < first)) {
			return
		}
		activity := o.Activity
		if activity == "" {
			activity = "running"
		}
		status := o.Status
		if status == "" {
			status = activity
		}
		url := o.URL
		if !Truthy(url) {
			url = link
		}
		var e any
		if end != lmNone {
			e = min(end, finish)
		} else if lmTruthy(merged) {
			e = merged
		}
		seg := NewMap("phase", phase, "start", max(first, start), "end", e, "label", label,
			"activity", activity, "status", status, "url", url)
		seg.Update(o.Extra)
		if o.Detail {
			jobs = append(jobs, seg)
		} else {
			segments = append(segments, seg)
		}
	}
	waste := func(kind, label string, at int, url any, count int, extra *Map) {
		if first <= at && at <= finish {
			row := NewMap("kind", kind, "label", label, "at", at, "url", url, "count", count)
			row.Update(extra)
			wasted = append(wasted, row)
		}
	}
	var transitions []string
	for _, t := range byTime {
		kind := Idx(t.e, "__typename")
		if kind == "ReadyForReviewEvent" || kind == "ConvertToDraftEvent" {
			transitions = append(transitions, kind.(string))
		}
	}
	initiallyDraft := Truthy(Idx(pr, "isDraft"))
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
	for _, r := range runs {
		run := r.(*Map)
		movements = append(movements, lmMovement{lifecycleModelInstant(Idx(run, "created_at")), PyStr(Idx(run, "head_sha"))})
	}
	for _, t := range byTime {
		at, e := t.at, t.e
		kind := Idx(e, "__typename")
		switch {
		case kind == "ReadyForReviewEvent" && readyStart == lmNone:
			readyStart = at
		case kind == "ConvertToDraftEvent" && readyStart != lmNone:
			ready = append(ready, lmRange{readyStart, at})
			readyStart = lmNone
		case kind == "ReviewRequestedEvent" && strings.Contains(strings.ToLower(lmLogin(e, "requestedReviewer")), "copilot"):
			if requested != lmNone {
				add("review", requested, at, "Copilot request replaced", lmAddOpts{Activity: "waiting", Status: "cancelled"})
			}
			requested = at
		case kind == "PullRequestReview" && strings.Contains(strings.ToLower(lmLogin(e, "author")), "copilot"):
			if submitted := lmStamp(e.Get("submittedAt")); submitted != lmNone {
				add("review", min(lmOr(requested, at), submitted), submitted, "Copilot review turnaround",
					lmAddOpts{Activity: "waiting", URL: Idx(e, "url"),
						Extra: NewMap("note", "Request to submission, or review creation to submission if no request was visible.")})
				requested = lmNone
			}
		case kind == "AddedToMergeQueueEvent":
			if entered != lmNone {
				queue = append(queue, lmQueueEntry{entered, at, "re-enqueued"})
			}
			entered = at
		case kind == "RemovedFromMergeQueueEvent":
			reason := Idx(e, "reason")
			if !Truthy(reason) {
				reason = "unknown reason"
			}
			if entered != lmNone {
				queue = append(queue, lmQueueEntry{entered, at, reason})
				entered = lmNone
			}
			if reason != "merged" {
				label := "Removed from queue: " + PyStr(reason)
				waste("queue_removals", label, at, link, 1, nil)
				add("queue", at, at, label, lmAddOpts{Status: "failed"})
			}
		case kind == "HeadRefForcePushedEvent" && e.Truthy("afterCommit"):
			movements = append(movements, lmMovement{at, PyStr(Idx(e, "afterCommit", "oid"))})
		}
	}
	if readyStart != lmNone {
		ready = append(ready, lmRange{readyStart, finish + 1})
	}
	if requested != lmNone {
		add("review", requested, merged, "Waiting for Copilot", lmAddOpts{Activity: "waiting"})
	}
	if entered != lmNone {
		var reason any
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
	readyBySha := map[string][]*Map{}
	for _, r := range runs {
		run := r.(*Map)
		createdRun := lifecycleModelInstant(Idx(run, "created_at"))
		suffix := strings.ToLower(IdxStr(run, "name"))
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
			sha := PyStr(Idx(run, "head_sha"))
			if _, ok := readyBySha[sha]; !ok {
				readyOrder = append(readyOrder, sha)
			}
			readyBySha[sha] = append(readyBySha[sha], run)
		}
	}
	queueIDs := map[string]bool{}
	for _, q := range queue {
		begin, end, reason := q.begin, q.end, q.reason
		stop := lmOr(end, finish)
		var occupied []lmRange
		for _, g := range groups {
			run := g.(*Map)
			at := lifecycleModelInstant(Idx(run, "created_at"))
			id := PyRepr(Idx(run, "id"))
			if !(begin <= at && at <= stop) || queueIDs[id] {
				continue
			}
			queueIDs[id] = true
			url := Idx(run, "html_url")
			result := lifecycleModelOutcome(Idx(run, "conclusion"))
			started := lmStamp(Idx(run, "run_started_at"))
			done := lmNone
			status := Idx(run, "status")
			if status == "completed" {
				done = lmStamp(Idx(run, "updated_at"))
			}
			switch status {
			case "queued", "waiting", "requested", "pending":
			default:
				if lmTruthy(started) && started <= stop {
					occupied = append(occupied, lmRange{started, min(lmOr(done, stop), stop)})
					end2 := lmNone
					if lmTruthy(done) || lmTruthy(end) {
						end2 = min(lmOr(done, stop), stop)
					}
					add("queue", started, end2, "Merge-group checks", lmAddOpts{Status: result, URL: url, Extra: NewMap("run", Idx(run, "id"))})
				}
			}
			if lmTruthy(done) && result != "running" && done <= stop {
				add("queue", done, done, "Merge-group checks", lmAddOpts{Status: result, URL: url, Extra: NewMap("run", Idx(run, "id"))})
			}
			if result == "cancelled" {
				waste("cancelled_runs", "Cancelled merge-group run", at, url, 1, nil)
			}
			if attempt := IdxInt(run, "run_attempt"); attempt > 1 {
				waste("reruns", "Merge-group checks", at, url, attempt-1, nil)
			}
			rid, _ := AsInt(Idx(run, "id"))
			for _, j := range jobLists[rid] {
				job := j.(*Map)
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
			if Truthy(reason) {
				note = "Queue exit: " + PyStr(reason)
			}
			add("queue", start, e, "In merge queue", lmAddOpts{Activity: "waiting", Extra: NewMap("note", note)})
		}
	}
	headRefOid := Idx(pr, "headRefOid")
	for _, sha := range readyOrder {
		superseded := sha != headRefOid
		for _, run := range readyBySha[sha] {
			at, ridV, url := lifecycleModelInstant(Idx(run, "created_at")), Idx(run, "id"), Idx(run, "html_url")
			rid, _ := AsInt(ridV)
			selected, ok := jobLists[rid]
			if !ok {
				continue
			}
			note := "Head " + lmPrefix(sha, 9)
			if superseded {
				note += " · superseded"
			}
			runAttempt := IdxInt(run, "run_attempt")
			if len(selected) == 0 {
				selected = []any{}
				for _, c := range asList(checks.Get(sha)) {
					check := c.(*Map)
					details, _ := check.Get("details_url").(string)
					if strings.Contains(details, fmt.Sprintf("/actions/runs/%s/", PyStr(ridV))) {
						selected = append(selected, check.Copy().Set("html_url", Idx(check, "details_url")))
					}
				}
			}
			cancelled := Idx(run, "conclusion") == "cancelled"
			for _, j := range selected {
				job := j.(*Map)
				attempt := job.Get("run_attempt")
				if !Truthy(attempt) {
					attempt = 1
				}
				if Idx(job, "conclusion") == "cancelled" && lmOpt(attempt) < runAttempt {
					cancelled = true
				}
			}
			runName := PyStr(Idx(run, "name"))
			if cancelled {
				waste("cancelled_runs", runName, at, url, 1, NewMap("note", note))
			}
			if superseded {
				for _, j := range selected {
					c := Idx(j, "conclusion")
					if c != "skipped" && c != "neutral" {
						waste("superseded_runs", runName, at, url, 1, NewMap("note", note))
						break
					}
				}
			}
			if runAttempt > 1 {
				waste("reruns", runName, at, url, runAttempt-1, NewMap("note", note))
			}
			var laneOrder []string
			lanes := map[string][]lmPiece{}
			for _, j := range selected {
				job := j.(*Map)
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
						if b == now && Idx(run, "status") != "completed" {
							end = lmNone
						}
						label := osLane + " · waiting for a runner"
						if mr.mode == "running" {
							label = osLane + " · hosted jobs"
						}
						add("hosted", a, end, label, lmAddOpts{Activity: mr.mode, URL: url,
							Extra: NewMap("lane", osLane, "note", note, "run", ridV)})
					}
				}
			}
			status := Idx(run, "status")
			conclusion := Idx(run, "conclusion")
			if !anyPieces && (status == "queued" || status == "requested" || status == "pending" || status == "waiting") {
				add("hosted", at, lmNone, "Workflow queued; jobs not yet visible", lmAddOpts{Activity: "waiting", URL: url, Extra: NewMap("note", note)})
			} else if !anyPieces && len(selected) == 0 && conclusion != "skipped" && conclusion != "neutral" {
				started := lmStamp(Idx(run, "run_started_at"))
				done := lmNone
				if status == "completed" {
					done = lmStamp(Idx(run, "updated_at"))
				}
				add("hosted", started, done, "Workflow activity; job timings unavailable",
					lmAddOpts{Status: lifecycleModelOutcome(conclusion), URL: url, Extra: NewMap("note", note, "run", ridV)})
			}
			if lifecycleModelOutcome(conclusion) != "running" {
				done := lmStamp(Idx(run, "updated_at"))
				add("hosted", done, done, runName, lmAddOpts{Status: lifecycleModelOutcome(conclusion), URL: url, Extra: NewMap("note", note)})
			}
		}
	}
	lifecycleModelCoordinator(number, history, train, holder, merged, finish, add)
	lifecycleModelCertifications(number, history, statuses, PyStr(headRefOid), merged, latest, add, waste)
	var covered []lmRange
	for _, s := range segments {
		seg := s.(*Map)
		covered = append(covered, lmRange{seg.Int("start"), lmOr(lmOpt(seg.Get("end")), finish)})
	}
	for _, r := range lifecycleModelMinus([]lmRange{{first, finish}}, lifecycleModelUnion(covered)) {
		a, b := r[0], r[1]
		end := b
		if b == now && !lmTruthy(merged) {
			end = lmNone
		}
		add("dev", a, end, "Draft / development and unrecorded time", lmAddOpts{Activity: "unknown", Status: "waiting", Extra: NewMap("note", source)})
	}
	if lmTruthy(merged) {
		add("merged", merged, merged, "Merged", lmAddOpts{})
	}
	state := "open"
	if lmTruthy(merged) {
		state = "merged"
	} else if Truthy(Idx(pr, "isDraft")) {
		state = "draft"
	}
	sorted := append([]any(nil), segments...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].(*Map).Int("start") < sorted[j].(*Map).Int("start") })
	return NewMap(
		"number", number,
		"title", Idx(pr, "title"),
		"url", link,
		"state", state,
		"first", first,
		"first_source", source,
		"merged", lmVal(merged),
		"segments", sorted,
		"jobs", jobs,
		"waste", wasted,
	)
}

type lmPiece struct {
	a, b int
	mode string
}

func lifecycleModelJobParts(phase string, job, run *Map, osLane string, superseded bool, finish int, add lmAddFunc) []lmPiece {
	conclusion := Idx(job, "conclusion")
	result := lifecycleModelOutcome(conclusion)
	if conclusion == "skipped" || conclusion == "neutral" {
		return nil
	}
	queued, started, done := lmStamp(job.Get("created_at")), lmStamp(job.Get("started_at")), lmStamp(job.Get("completed_at"))
	if lmTruthy(started) && lmTruthy(done) && started > done {
		started = lmNone
	}
	switch job.Get("status") {
	case "queued", "waiting", "requested", "pending":
		started = lmNone
	}
	url := job.Get("html_url")
	if !Truthy(url) {
		url = Idx(run, "html_url")
	}
	attempt := job.Get("run_attempt")
	if !Truthy(attempt) {
		attempt = Idx(run, "run_attempt")
	}
	note := fmt.Sprintf("%s · attempt %s", lmPrefix(IdxStr(run, "head_sha"), 9), PyStr(attempt))
	if superseded {
		note += " · superseded head"
	}
	info := func() *Map {
		return NewMap("lane", osLane, "job", PyStr(Idx(job, "id")), "run", Idx(run, "id"), "note", note)
	}
	name := PyStr(Idx(job, "name"))
	var pieces []lmPiece
	if lmTruthy(queued) && (started == lmNone || started > queued) {
		status := "waiting"
		if lmTruthy(done) && !lmTruthy(started) {
			status = result
		}
		add(phase, queued, lmOr(started, done), name, lmAddOpts{Activity: "waiting", Status: status, URL: url, Detail: true, Extra: info()})
		pieces = append(pieces, lmPiece{queued, lmOr(lmOr(started, done), finish), "waiting"})
	}
	if lmTruthy(started) {
		add(phase, started, done, name, lmAddOpts{Status: result, URL: url, Detail: true, Extra: info()})
		pieces = append(pieces, lmPiece{started, lmOr(done, finish), "running"})
	}
	return pieces
}

func lmIndex(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	panic(ValueError("tuple.index(x): x not in tuple"))
}

// lmCounter is an insertion-ordered counter (defaultdict(int) / Counter).
type lmCounter struct {
	keys []string
	m    map[string]int
}

func newLMCounter() *lmCounter { return &lmCounter{m: map[string]int{}} }

func (c *lmCounter) Add(k string, n int) {
	if _, ok := c.m[k]; !ok {
		c.keys = append(c.keys, k)
	}
	c.m[k] += n
}

func (c *lmCounter) Map() *Map {
	out := NewMap()
	for _, k := range c.keys {
		out.Set(k, c.m[k])
	}
	return out
}

func lifecycleModelSummarize(prs []any) *Map {
	var merged []*Map
	for _, p := range prs {
		pr := p.(*Map)
		if Truthy(Idx(pr, "merged")) {
			merged = append(merged, pr)
		}
	}
	aggregate := map[[2]string]int{}
	samples := map[string][]int{}
	counts := newLMCounter()
	type edge struct {
		index int
		start bool
	}
	for _, pr := range merged {
		segs := IdxList(pr, "segments")
		edges := map[int][]edge{}
		prMerged := lmOpt(pr.Get("merged"))
		for index, s := range segs {
			seg := s.(*Map)
			a := lmOpt(Idx(seg, "start"))
			b := lmOr(lmOpt(Idx(seg, "end")), prMerged)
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
		totals := newLMCounter()
		active := map[int]bool{}
		previous := lmOpt(Idx(pr, "first"))
		for _, at := range ats {
			if len(active) > 0 && at > previous {
				indices := make([]int, 0, len(active))
				for i := range active {
					indices = append(indices, i)
				}
				sort.Ints(indices)
				var selected *Map
				bestP, bestW := 0, false
				for _, i := range indices {
					seg := segs[i].(*Map)
					p := lmIndex(lifecycleModelPriority, PyStr(Idx(seg, "phase")))
					w := Idx(seg, "activity") != "running"
					if selected == nil || p < bestP || (p == bestP && !w && bestW) {
						selected, bestP, bestW = seg, p, w
					}
				}
				key := [2]string{PyStr(Idx(selected, "phase")), PyStr(Idx(selected, "activity"))}
				aggregate[key] += at - previous
				totals.Add(key[0], at-previous)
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
		for _, phase := range totals.keys {
			samples[phase] = append(samples[phase], totals.m[phase])
		}
		for _, e := range IdxList(pr, "waste") {
			counts.Add(PyStr(Idx(e, "kind")), IdxInt(e, "count"))
		}
	}
	rows := []any{}
	for _, phase := range lifecycleModelOrder {
		observed := append([]int(nil), samples[phase]...)
		sort.Ints(observed)
		n := len(observed)
		if n > 0 {
			row := NewMap("phase", phase, "prs", n,
				"median", lmFloorDiv(observed[(n-1)/2]+observed[n/2], 2),
				"p90", observed[lmCeilP90(n)])
			for _, mode := range []string{"waiting", "running", "unknown"} {
				row.Set(mode, aggregate[[2]string{phase, mode}])
			}
			rows = append(rows, row)
		}
	}
	return NewMap("merged", len(merged), "phases", rows, "waste", counts.Map())
}

// lmFloorDiv is Python's // for ints.
func lmFloorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}
