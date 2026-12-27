package prcoord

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
	"sync"
	"unsafe"
	"weak"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	lifecycleModelDay              = 86400
	lifecycleModelReviewEscalation = 3
)

var (
	lifecycleModelOrder    = []string{"dev", "review", "cert", "lane", "refresh", "checks", "hosted", "queue"}
	lifecycleModelPriority = []string{"queue", "hosted", "refresh", "cert", "review", "lane", "checks", "dev"}
)

// lifecycleModelWeb is the repository's web URL.
func lifecycleModelWeb() string { return P.Web }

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

// lmAddFunc adds a segment from start to end; a nil end is still open.
type lmAddFunc func(phase string, start int, end *int, label string, o lmAddOpts)
type lmWasteFunc func(kind, label string, at int, url string, count int, note string)

type lmTransition struct {
	at          int
	stage, note string
}

var (
	lmTrainLogRe    = regexp.MustCompile(`^train #(\d+): (\w+): (.*)`)
	lmCertExitLogRe = regexp.MustCompile(`^PR #(\d+): ([\w-]+) cert exit (\d+) on ([a-f0-9]+)`)
)

type lcCertExit struct {
	at     int
	target string
	code   string
	short  string
}

type lcIndexedCert struct {
	at   int
	ok   bool
	cert state.Cert
}

type lcTrainNote struct {
	at         int
	isConflict bool
}

// lcHistoryIndex pre-indexes history.Log and history.Certs by PR number once in O(L + C).
type lcHistoryIndex struct {
	transitionsByPR map[int][]lmTransition
	certExitsByPR   map[int][]lcCertExit
	certsByPR       map[int][]lcIndexedCert
	trainNotesByPR  map[int][]lcTrainNote
}

var emptyLCHistoryIndex = &lcHistoryIndex{}

// parseLeadingPR parses a positive decimal PR number at the start of s (matching
// fmt.Sprintf("%d", n)) and returns it along with the remainder of s.
func parseLeadingPR(s string) (pr int, rest string, ok bool) {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return 0, "", false
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		pr = pr*10 + int(s[i]-'0')
		i++
		if i > 10 {
			return 0, "", false
		}
	}
	return pr, s[i:], true
}

func newLCHistoryIndex(h *lcHistory) *lcHistoryIndex {
	if h == nil || (len(h.Log) == 0 && len(h.Certs) == 0) {
		return emptyLCHistoryIndex
	}
	idx := &lcHistoryIndex{
		transitionsByPR: map[int][]lmTransition{},
		certExitsByPR:   map[int][]lcCertExit{},
		certsByPR:       map[int][]lcIndexedCert{},
		trainNotesByPR:  map[int][]lcTrainNote{},
	}
	var seenTrain map[state.LogEntry]bool
	for _, item := range h.Log {
		msg := item.Text
		switch {
		case strings.HasPrefix(msg, "train #"):
			pr, rest, okPR := parseLeadingPR(msg[len("train #"):])
			if !okPR || !strings.HasPrefix(rest, ":") {
				continue
			}
			at, ok := lcInstant(item.At)
			if !ok {
				continue
			}
			if seenTrain == nil {
				seenTrain = map[state.LogEntry]bool{}
			}
			key := state.LogEntry{At: item.At, Text: msg}
			if !seenTrain[key] {
				seenTrain[key] = true
				isConflict := strings.Contains(msg, "needs an agent to resolve") && strings.Contains(msg, "conflict")
				idx.trainNotesByPR[pr] = append(idx.trainNotesByPR[pr], lcTrainNote{at: at, isConflict: isConflict})
			}
			if m := lmTrainLogRe.FindStringSubmatch(msg); m != nil {
				idx.transitionsByPR[pr] = append(idx.transitionsByPR[pr], lmTransition{at: at, stage: m[2], note: m[3]})
			}
		case strings.HasPrefix(msg, "lane: #"):
			pr, rest, okPR := parseLeadingPR(msg[len("lane: #"):])
			if !okPR {
				continue
			}
			if strings.HasPrefix(rest, " waiting") {
				if at, ok := lcInstant(item.At); ok {
					idx.transitionsByPR[pr] = append(idx.transitionsByPR[pr], lmTransition{at, "waiting", "Waiting for a conflict-free lane slot"})
				}
			} else if strings.HasPrefix(rest, " merges cleanly") {
				if at, ok := lcInstant(item.At); ok {
					idx.transitionsByPR[pr] = append(idx.transitionsByPR[pr], lmTransition{at, "granted", "Lane slot granted"})
				}
			}
		case strings.HasPrefix(msg, "PR #"):
			if !strings.Contains(msg, " cert exit ") {
				continue
			}
			m := lmCertExitLogRe.FindStringSubmatch(msg)
			if m == nil || m[1][0] == '0' {
				continue
			}
			at, ok := lcInstant(item.At)
			if !ok {
				continue
			}
			pr, err := strconv.Atoi(m[1])
			if err != nil {
				continue
			}
			idx.certExitsByPR[pr] = append(idx.certExitsByPR[pr], lcCertExit{at: at, target: m[2], code: m[3], short: m[4]})
		}
	}
	for _, cert := range h.Certs {
		if cert.SHA == "" {
			continue
		}
		at, ok := lcInstant(cert.At)
		idx.certsByPR[cert.PR] = append(idx.certsByPR[cert.PR], lcIndexedCert{at: at, ok: ok, cert: cert})
	}
	return idx
}

type lcHistoryCacheKey struct {
	ptr       weak.Pointer[lcHistory]
	logData   uintptr
	logLen    int
	certData  uintptr
	certLen   int
	firstLog  state.LogEntry
	lastLog   state.LogEntry
	firstCert string
	lastCert  string
}

type lcHistoryCacheEntry struct {
	key lcHistoryCacheKey
	idx *lcHistoryIndex
}

var (
	lcHistoryCacheMu   sync.Mutex
	lcHistoryCacheRing [4]lcHistoryCacheEntry
	lcHistoryCacheNext int
)

func getLCHistoryIndex(h *lcHistory) *lcHistoryIndex {
	if h == nil || (len(h.Log) == 0 && len(h.Certs) == 0) {
		return emptyLCHistoryIndex
	}
	k := lcHistoryCacheKey{
		ptr:      weak.Make(h),
		logData:  uintptr(unsafe.Pointer(unsafe.SliceData(h.Log))),
		logLen:   len(h.Log),
		certData: uintptr(unsafe.Pointer(unsafe.SliceData(h.Certs))),
		certLen:  len(h.Certs),
	}
	if len(h.Log) > 0 {
		k.firstLog = h.Log[0]
		k.lastLog = h.Log[len(h.Log)-1]
	}
	if len(h.Certs) > 0 {
		k.firstCert = h.Certs[0].At + "\x00" + h.Certs[0].SHA + "\x00" + h.Certs[0].Status
		last := h.Certs[len(h.Certs)-1]
		k.lastCert = last.At + "\x00" + last.SHA + "\x00" + last.Status
	}
	lcHistoryCacheMu.Lock()
	for i := range lcHistoryCacheRing {
		if lcHistoryCacheRing[i].idx != nil && lcHistoryCacheRing[i].key == k && lcHistoryCacheRing[i].key.ptr.Value() == h {
			idx := lcHistoryCacheRing[i].idx
			lcHistoryCacheMu.Unlock()
			return idx
		}
	}
	lcHistoryCacheMu.Unlock()

	idx := newLCHistoryIndex(h)

	lcHistoryCacheMu.Lock()
	lcHistoryCacheRing[lcHistoryCacheNext] = lcHistoryCacheEntry{key: k, idx: idx}
	lcHistoryCacheNext = (lcHistoryCacheNext + 1) % len(lcHistoryCacheRing)
	lcHistoryCacheMu.Unlock()
	return idx
}

func lifecycleModelCoordinator(number int, idx *lcHistoryIndex, train *lcTrainRow, holder, merged *int, finish int, add lmAddFunc) {
	var transitions []lmTransition
	if src := idx.transitionsByPR[number]; len(src) > 0 {
		transitions = append(transitions, src...)
	}
	if train != nil {
		if at, ok := lcInstant(train.At); ok {
			transitions = append(transitions, lmTransition{at, train.Stage, train.Note})
		}
	}
	if timeSet(holder) && !timeSet(merged) {
		transitions = append(transitions, lmTransition{*holder, "granted", "Lane slot held"})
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
			end := ptr(at)
			if stage == "terminal" && !timeSet(merged) {
				end = nil
			}
			status := activity
			detail := "Coordinator log · minute precision"
			if stage == "blocked" {
				status = lifecycleModelOutcome("fail")
				detail = "Coordinator log · " + note
			}
			add(cur.phase, cur.at, end, cur.note, lmAddOpts{Activity: activity, Status: status, Note: detail})
			if stage == "blocked" {
				add(cur.phase, at, ptr(at), note, lmAddOpts{Status: "failed"})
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

var lmCertTargetNames = map[string]string{
	"macos":       "macos-arm64",
	"windows":     "windows-x64",
	"linux":       "linux-x64",
	"local-linux": "linux-x64",
}

func lifecycleModelCertifications(number int, idx *lcHistoryIndex, statuses map[string][]ghStatus, head string, merged *int,
	latest func(string, int) *int, add lmAddFunc, waste lmWasteFunc) {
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
			at, ok := lcInstant(entry.CreatedAt)
			if !ok {
				continue
			}
			k := key{sha, strings.TrimPrefix(entry.Context, P.Cfg.Certification.StatusPrefix)}
			groups[k] = append(group(k), lmMilestone{at: at, state: entry.State,
				url: entry.TargetURL, source: "GitHub commit status"})
		}
	}
	nameOf := func(target string) string {
		if n, ok := lmCertTargetNames[target]; ok {
			return n
		}
		return target
	}
	for _, entry := range idx.certsByPR[number] {
		if !entry.ok {
			continue
		}
		cert := entry.cert
		sha := lmShaFor(shas, cert.SHA)
		layer := nameOf(cert.Target)
		if l, ok := P.Cfg.Certification.Layers[cert.Target]; ok {
			layer = l
		}
		if layer == "platform" {
			layer = cmp.Or(P.HostSpec(cert.Host).Platform, nameOf(cert.Target))
		}
		k := key{sha, layer}
		groups[k] = append(group(k), lmMilestone{at: entry.at, state: cert.Status,
			source: "Coordinator certification record"})
	}
	for _, ex := range idx.certExitsByPR[number] {
		k := key{lmShaFor(shas, ex.short), nameOf(ex.target)}
		found := false
		for _, old := range group(k) {
			if abs(ex.at-old.at) < 120 && old.state != "running" && old.state != "pending" && old.state != "queued" {
				found = true
				break
			}
		}
		if !found {
			st := "failure"
			if ex.code == "0" {
				st = "success"
			}
			groups[k] = append(groups[k], lmMilestone{at: ex.at, state: st, source: "Coordinator certification exit"})
		}
	}
	web := lifecycleModelWeb()
	for _, k := range order {
		sha, platform := k.sha, k.layer
		milestones := slices.Clone(groups[k])
		valid := strings.HasPrefix(head, sha)
		var pending, running, lastTerminal *int
		name := "Certification · " + platform
		commit := web + "/commit/" + sha
		sort.SliceStable(milestones, func(i, j int) bool { return milestones[i].at < milestones[j].at })
		for _, ms := range milestones {
			at, state := ms.at, ms.state
			detail := ms.source + " · " + runePrefix(sha, 9)
			if !valid {
				detail += " · superseded head"
			}
			url := cmp.Or(ms.url, commit)
			switch {
			case state == "queued":
				if pending == nil {
					pending = ptr(at)
				}
			case state == "running" || state == "pending":
				if pending != nil && *pending <= at {
					add("cert", *pending, ptr(at), name, lmAddOpts{Activity: "waiting", URL: url, Note: detail, Lane: platform})
					pending = nil
				}
				if running == nil {
					running = ptr(at)
				}
			default:
				// GitHub and the coordinator may both record the same finish.
				if lastTerminal != nil && at-*lastTerminal < 120 && running == nil && pending == nil {
					continue
				}
				result := lifecycleModelOutcome(state)
				if running != nil && at >= *running {
					add("cert", *running, ptr(at), name, lmAddOpts{Status: result, URL: url, Note: detail, Lane: platform})
				} else if pending != nil {
					add("cert", *pending, ptr(at), name, lmAddOpts{Activity: "waiting", Status: result, URL: url, Note: detail, Lane: platform})
				} else {
					add("cert", at, ptr(at), fmt.Sprintf("%s: %s; no start observed", name, state),
						lmAddOpts{Status: result, URL: url, Note: detail, Lane: platform})
				}
				terminalResult := false
				switch state {
				case "pass", "success", "failure", "fail", "error":
					terminalResult = true
				}
				if !valid && state != "skipped" && state != "superseded" && (running != nil || terminalResult) {
					waste("superseded_certs", name, at, url, 1, detail)
				}
				pending, running = nil, nil
				lastTerminal = ptr(at)
			}
		}
		detail := runePrefix(sha, 9)
		if !valid {
			detail += " · superseded head"
		}
		if pending != nil || running != nil {
			start, activity := pending, "waiting"
			if running != nil {
				start, activity = running, "running"
			}
			ended := merged
			if later := latest(sha, *start); !valid && timeSet(later) {
				ended = later
			}
			result := activity
			if !valid {
				result = "cancelled"
			}
			if timeSet(ended) || valid {
				add("cert", *start, ended, name, lmAddOpts{Activity: activity, Status: result, URL: commit, Note: detail, Lane: platform})
			} else {
				add("cert", *start, start, name+": final time unknown", lmAddOpts{Status: result, URL: commit, Note: detail, Lane: platform})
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
	begin  int
	end    *int // nil while queued
	reason string
}

type lmMovement struct {
	at  int
	sha string
}

// lifecycleModelBuild builds one PR's lifecycle. jobLists maps run IDs to
// their jobs; checks and statuses map head SHAs to their records; train
// and holder are nil when absent.
func lifecycleModelBuild(number int, pr *ghPR, runs []ghRun, jobLists map[int][]ghJob, checks map[string][]ghCheck,
	statuses map[string][]ghStatus, groups []ghRun, history *lcHistory, train *lcTrainRow, holder *int, now int) *lcSeries {
	return lifecycleModelBuildIndexed(number, pr, runs, jobLists, checks, statuses, groups, getLCHistoryIndex(history), train, holder, now)
}

func lifecycleModelBuildIndexed(number int, pr *ghPR, runs []ghRun, jobLists map[int][]ghJob, checks map[string][]ghCheck,
	statuses map[string][]ghStatus, groups []ghRun, histIdx *lcHistoryIndex, train *lcTrainRow, holder *int, now int) *lcSeries {
	link := fmt.Sprintf("%s/pull/%d", lifecycleModelWeb(), number)
	created, _ := lcInstant(pr.CreatedAt)
	var byTime []lmTimed
	for i := range pr.Events {
		if at, ok := lcInstant(pr.Events[i].CreatedAt); ok {
			byTime = append(byTime, lmTimed{at, i, &pr.Events[i]})
		}
	}
	sort.SliceStable(byTime, func(i, j int) bool {
		if byTime[i].at != byTime[j].at {
			return byTime[i].at < byTime[j].at
		}
		return byTime[i].index < byTime[j].index
	})
	merged := lcTime(pr.MergedAt)
	if !timeSet(merged) {
		merged = nil
		for _, t := range byTime {
			if t.e.Typename == "MergedEvent" {
				merged = ptr(t.at)
				break
			}
		}
	}
	finish := timeOr(merged, now)
	first, source := created, "PR opened (first push not exposed by GitHub)"
	havePush := false
	for _, e := range pr.Events {
		if e.Commit == nil || e.Commit.PushedDate == "" {
			continue
		}
		at, ok := lcInstant(e.Commit.PushedDate)
		if ok && created-7*lifecycleModelDay <= at && at <= created {
			if !havePush || at < first {
				first, source = at, "GitHub push timestamp"
				havePush = true
			}
		}
	}
	segments := []lcSegment{}
	jobs := []lcSegment{}
	wasted := []lcWaste{}
	add := func(phase string, start int, end *int, label string, o lmAddOpts) {
		if start > finish || (end != nil && (*end < start || *end < first)) {
			return
		}
		activity := cmp.Or(o.Activity, "running")
		var e *int
		if end != nil {
			e = ptr(min(*end, finish))
		} else if timeSet(merged) {
			e = ptr(*merged)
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
	ready, queue, movements := lifecycleModelTimeline(pr, byTime, runs, created, finish, merged, link, add, waste)
	// latest is the first movement of the head away from sha after start.
	latest := func(sha string, start int) *int {
		var best *int
		for _, m := range movements {
			if m.at > start && !strings.HasPrefix(m.sha, sha) && (best == nil || m.at < *best) {
				best = ptr(m.at)
			}
		}
		return best
	}
	readyOrder, readyBySha := lifecycleModelReadyRuns(runs, ready, first, finish)
	lifecycleModelQueueRuns(queue, groups, jobLists, finish, now, add, waste)
	lifecycleModelHostedRuns(pr.HeadRefOid, readyOrder, readyBySha, jobLists, checks, finish, now, add, waste)
	lifecycleModelCoordinator(number, histIdx, train, holder, merged, finish, add)
	lifecycleModelCertifications(number, histIdx, statuses, pr.HeadRefOid, merged, latest, add, waste)
	var covered []lmRange
	for _, seg := range segments {
		covered = append(covered, lmRange{seg.Start, timeOr(seg.End, finish)})
	}
	for _, r := range lifecycleModelMinus([]lmRange{{first, finish}}, lifecycleModelUnion(covered)) {
		a, b := r[0], r[1]
		end := ptr(b)
		if b == now && !timeSet(merged) {
			end = nil
		}
		add("dev", a, end, "Draft / development and unrecorded time", lmAddOpts{Activity: "unknown", Status: "waiting", Note: source})
	}
	if timeSet(merged) {
		add("merged", *merged, merged, "Merged", lmAddOpts{})
	}
	state := "open"
	if timeSet(merged) {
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
		Merged:      merged,
		Segments:    segments,
		Jobs:        jobs,
		Waste:       wasted,
	}
}

// lifecycleModelTimeline extracts ready intervals, merge-queue entries, head
// movements, and Copilot review segments from the PR's sorted timeline events.
func lifecycleModelTimeline(pr *ghPR, byTime []lmTimed, runs []ghRun, created, finish int, merged *int, link string,
	add lmAddFunc, waste lmWasteFunc) (ready []lmRange, queue []lmQueueEntry, movements []lmMovement) {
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
	var readyStart *int
	if !initiallyDraft {
		readyStart = ptr(created)
	}
	var requested, entered *int
	for _, run := range runs {
		if at, ok := lcInstant(run.CreatedAt); ok {
			movements = append(movements, lmMovement{at, run.HeadSHA})
		}
	}
	for _, t := range byTime {
		at, e := t.at, t.e
		switch kind := e.Typename; {
		case kind == "ReadyForReviewEvent" && readyStart == nil:
			readyStart = ptr(at)
		case kind == "ConvertToDraftEvent" && readyStart != nil:
			ready = append(ready, lmRange{*readyStart, at})
			readyStart = nil
		case kind == "ReviewRequestedEvent" && strings.Contains(strings.ToLower(e.RequestedReviewer.login()), "copilot"):
			if requested != nil {
				add("review", *requested, ptr(at), "Copilot request replaced", lmAddOpts{Activity: "waiting", Status: "cancelled"})
			}
			requested = ptr(at)
		case kind == "PullRequestReview" && strings.Contains(strings.ToLower(e.Author.login()), "copilot"):
			if submitted, ok := lcInstant(e.SubmittedAt); ok {
				add("review", min(timeOr(requested, at), submitted), ptr(submitted), "Copilot review turnaround",
					lmAddOpts{Activity: "waiting", URL: e.URL,
						Note: "Request to submission, or review creation to submission if no request was visible."})
				requested = nil
			}
		case kind == "AddedToMergeQueueEvent":
			if entered != nil {
				queue = append(queue, lmQueueEntry{*entered, ptr(at), "re-enqueued"})
			}
			entered = ptr(at)
		case kind == "RemovedFromMergeQueueEvent":
			reason := cmp.Or(e.Reason, "unknown reason")
			if entered != nil {
				queue = append(queue, lmQueueEntry{*entered, ptr(at), reason})
				entered = nil
			}
			if reason != "merged" {
				label := "Removed from queue: " + reason
				waste("queue_removals", label, at, link, 1, "")
				add("queue", at, ptr(at), label, lmAddOpts{Status: "failed"})
			}
		case kind == "HeadRefForcePushedEvent" && e.AfterCommit != nil:
			movements = append(movements, lmMovement{at, e.AfterCommit.OID})
		}
	}
	if readyStart != nil {
		ready = append(ready, lmRange{*readyStart, finish + 1})
	}
	if requested != nil {
		add("review", *requested, merged, "Waiting for Copilot", lmAddOpts{Activity: "waiting"})
	}
	if entered != nil {
		reason := ""
		if timeSet(merged) {
			reason = "merged"
		}
		queue = append(queue, lmQueueEntry{*entered, merged, reason})
	}
	return ready, queue, movements
}

// lifecycleModelReadyRuns groups non-draft workflow runs created during ready
// intervals by head SHA, preserving first-seen SHA order.
func lifecycleModelReadyRuns(runs []ghRun, ready []lmRange, first, finish int) ([]string, map[string][]ghRun) {
	var readyOrder []string
	readyBySha := map[string][]ghRun{}
	for _, run := range runs {
		createdRun, ok := lcInstant(run.CreatedAt)
		suffix := strings.ToLower(run.Name)
		if !ok || createdRun < first || createdRun > finish || strings.HasSuffix(suffix, "/ draft") {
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
	return readyOrder, readyBySha
}

// lifecycleModelQueueRuns records merge-group workflow runs and waiting gaps
// for each merge-queue stay.
func lifecycleModelQueueRuns(queue []lmQueueEntry, groups []ghRun, jobLists map[int][]ghJob, finish, now int,
	add lmAddFunc, waste lmWasteFunc) {
	queueIDs := map[int]bool{}
	for _, q := range queue {
		begin, end, reason := q.begin, q.end, q.reason
		stop := timeOr(end, finish)
		var occupied []lmRange
		for _, run := range groups {
			at, ok := lcInstant(run.CreatedAt)
			if !ok || !(begin <= at && at <= stop) || queueIDs[run.ID] {
				continue
			}
			queueIDs[run.ID] = true
			url := run.HTMLURL
			result := lifecycleModelOutcome(run.Conclusion)
			started := lcTime(run.RunStartedAt)
			var done *int
			if run.Status == "completed" {
				done = lcTime(run.UpdatedAt)
			}
			switch run.Status {
			case "queued", "waiting", "requested", "pending":
			default:
				if timeSet(started) && *started <= stop {
					occupied = append(occupied, lmRange{*started, min(timeOr(done, stop), stop)})
					var end2 *int
					if timeSet(done) || timeSet(end) {
						end2 = ptr(min(timeOr(done, stop), stop))
					}
					add("queue", *started, end2, "Merge-group checks", lmAddOpts{Status: result, URL: url, Run: ptr(run.ID)})
				}
			}
			if timeSet(done) && result != "running" && *done <= stop {
				add("queue", *done, ptr(*done), "Merge-group checks", lmAddOpts{Status: result, URL: url, Run: ptr(run.ID)})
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
			e := ptr(finishWait)
			if end == nil && finishWait == now {
				e = nil
			}
			note := "Awaiting merge-group checks."
			if reason != "" {
				note = "Queue exit: " + reason
			}
			add("queue", start, e, "In merge queue", lmAddOpts{Activity: "waiting", Note: note})
		}
	}
}

// lifecycleModelHostedRuns records per-OS-lane hosted job intervals and waste
// markers for ready workflow runs.
func lifecycleModelHostedRuns(headOID string, readyOrder []string, readyBySha map[string][]ghRun,
	jobLists map[int][]ghJob, checks map[string][]ghCheck, finish, now int, add lmAddFunc, waste lmWasteFunc) {
	for _, sha := range readyOrder {
		superseded := sha != headOID
		for _, run := range readyBySha[sha] {
			at, _ := lcInstant(run.CreatedAt) // ready runs have a creation time
			url := run.HTMLURL
			selected, ok := jobLists[run.ID]
			if !ok {
				continue
			}
			note := "Head " + runePrefix(sha, 9)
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
						end := ptr(b)
						if b == now && run.Status != "completed" {
							end = nil
						}
						label := osLane + " · waiting for a runner"
						if mr.mode == "running" {
							label = osLane + " · hosted jobs"
						}
						add("hosted", a, end, label, lmAddOpts{Activity: mr.mode, URL: url, Lane: osLane, Note: note, Run: ptr(run.ID)})
					}
				}
			}
			status, conclusion := run.Status, run.Conclusion
			if !anyPieces && (status == "queued" || status == "requested" || status == "pending" || status == "waiting") {
				add("hosted", at, nil, "Workflow queued; jobs not yet visible", lmAddOpts{Activity: "waiting", URL: url, Note: note})
			} else if !anyPieces && len(selected) == 0 && conclusion != "skipped" && conclusion != "neutral" {
				var done *int
				if status == "completed" {
					done = lcTime(run.UpdatedAt)
				}
				if started, ok := lcInstant(run.RunStartedAt); ok {
					add("hosted", started, done, "Workflow activity; job timings unavailable",
						lmAddOpts{Status: lifecycleModelOutcome(conclusion), URL: url, Note: note, Run: ptr(run.ID)})
				}
			}
			if done, ok := lcInstant(run.UpdatedAt); ok && lifecycleModelOutcome(conclusion) != "running" {
				add("hosted", done, ptr(done), run.Name, lmAddOpts{Status: lifecycleModelOutcome(conclusion), URL: url, Note: note})
			}
		}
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
	queued, started, done := lcTime(job.CreatedAt), lcTime(job.StartedAt), lcTime(job.CompletedAt)
	if timeSet(started) && timeSet(done) && *started > *done {
		started = nil
	}
	switch job.Status {
	case "queued", "waiting", "requested", "pending":
		started = nil
	}
	url := cmp.Or(job.HTMLURL, run.HTMLURL)
	attempt := ""
	if n := cmp.Or(job.RunAttempt, run.RunAttempt); n != 0 {
		attempt = strconv.Itoa(n)
	}
	note := fmt.Sprintf("%s · attempt %s", runePrefix(run.HeadSHA, 9), attempt)
	if superseded {
		note += " · superseded head"
	}
	info := lmAddOpts{URL: url, Detail: true, Lane: osLane, Job: strconv.Itoa(job.ID), Run: ptr(run.ID), Note: note}
	var pieces []lmPiece
	if timeSet(queued) && (started == nil || *started > *queued) {
		o := info
		o.Activity, o.Status = "waiting", "waiting"
		if timeSet(done) && !timeSet(started) {
			o.Status = result
		}
		waited := started // until the job started, or else finished
		if !timeSet(waited) {
			waited = done
		}
		add(phase, *queued, waited, job.Name, o)
		pieces = append(pieces, lmPiece{*queued, timeOr(waited, finish), "waiting"})
	}
	if timeSet(started) {
		o := info
		o.Status = result
		add(phase, *started, done, job.Name, o)
		pieces = append(pieces, lmPiece{*started, timeOr(done, finish), "running"})
	}
	return pieces
}

// lmIndex is the rank of s in list; an unknown s ranks last.
func lmIndex(list []string, s string) int {
	if i := slices.Index(list, s); i >= 0 {
		return i
	}
	return len(list)
}

func lifecycleModelSummarize(prs []*lcSeries) lcSummary {
	var merged []*lcSeries
	for _, pr := range prs {
		if timeSet(pr.Merged) {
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
			b := timeOr(seg.End, *pr.Merged)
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
