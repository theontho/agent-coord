package main

// Project overlapping evidence onto one ordered clock per pull request.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

var (
	lifecycleFlowStages   = []string{"dev", "review", "cert", "ready", "hosted", "lane", "refresh", "checks", "queue", "merged"}
	lifecycleFlowRowOrder = append(append(append([]string{}, lifecycleFlowStages[:len(lifecycleFlowStages)-1]...), "unrecorded"), "merged")
	lifecycleFlowShaRe    = regexp.MustCompile(`\b[a-f0-9]{7,40}\b`)
)

// lcTimes is a stage's sample count, median and 90th percentile.
type lcTimes struct {
	N      int  `json:"n"`
	Median *int `json:"median"`
	P90    *int `json:"p90"`
}

// lcInterval is a stretch of a PR's strip.
type lcInterval struct {
	Stage string `json:"stage"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// lcFlowRow is one PR in the overview.
type lcFlowRow struct {
	Number      int          `json:"number"`
	Title       string       `json:"title"`
	URL         string       `json:"url"`
	Current     string       `json:"current"`
	Merged      *int         `json:"merged"`
	First       int          `json:"first"`
	FirstSource string       `json:"first_source"`
	End         int          `json:"end"`
	Strip       []lcInterval `json:"strip"`
	Ready       []int        `json:"ready"`
}

// lcFlow is the overview the lifecycle page adds to the snapshot.
type lcFlow struct {
	Stages   map[string]lcTimes `json:"stages"`
	Rows     []lcFlowRow        `json:"rows"`
	Loops    map[string]int     `json:"loops"`
	Full     lcTimes            `json:"full"`
	PushOnly lcTimes            `json:"push_only"`
	Ready    lcTimes            `json:"ready"`
}

func lifecycleFlowTimes(values []int) lcTimes {
	if len(values) == 0 {
		return lcTimes{}
	}
	v := slices.Sorted(slices.Values(values))
	n := len(v)
	median, p90 := lmFloorDiv(v[(n-1)/2]+v[n/2], 2), v[lmCeilP90(n)]
	return lcTimes{N: n, Median: &median, P90: &p90}
}

// lfInPriority reports a phase that counts toward a PR's strip.
func lfInPriority(phase string) bool { return slices.Contains(lifecycleModelPriority, phase) }

// lifecycleFlowReadySignals returns the sorted ready markers and the first
// qualifying ready time (lmNone when there is none).
func lifecycleFlowReadySignals(pr *lcSeries, raw *ghPR, end int) ([]int, int) {
	opened := lmOr(lcStamp(raw.CreatedAt), pr.First)
	type ordered struct {
		at, i int
		e     *ghEvent
	}
	var list []ordered
	for i := range raw.Events {
		e := &raw.Events[i]
		if at := lcStamp(e.CreatedAt); at != lmNone && opened <= at && at <= end {
			list = append(list, ordered{at, i, e})
		}
	}
	sort.SliceStable(list, func(a, b int) bool {
		if list[a].at != list[b].at {
			return list[a].at < list[b].at
		}
		return list[a].i < list[b].i
	})
	var transitions []ordered
	for _, o := range list {
		if o.e.Typename == "ReadyForReviewEvent" || o.e.Typename == "ConvertToDraftEvent" {
			transitions = append(transitions, o)
		}
	}
	var ready []int
	for _, t := range transitions {
		if t.e.Typename == "ReadyForReviewEvent" {
			ready = append(ready, t.at)
		}
	}
	if (len(transitions) > 0 && transitions[0].e.Typename == "ConvertToDraftEvent") ||
		(len(transitions) == 0 && raw.IsDraft != nil && !*raw.IsDraft) {
		ready = append([]int{opened}, ready...)
	}
	best := lmNone
	for _, at := range ready {
		if best == lmNone || at < best {
			best = at
		}
	}
	for _, o := range list {
		if o.e.Typename != "PullRequestReview" || o.e.State != "APPROVED" {
			continue
		}
		at := lcStamp(o.e.SubmittedAt)
		if at != lmNone && opened <= at && at <= end && (best == lmNone || at < best) {
			best = at
		}
	}
	markers := slices.Compact(slices.Sorted(slices.Values(ready)))
	if markers == nil {
		markers = []int{}
	}
	return markers, best
}

// lifecycleFlowStrip partitions [start, end], counting overlapping work once
// and retaining revisits.
func lifecycleFlowStrip(pr *lcSeries, end int, ready []int) []lcInterval {
	start := pr.First
	type change struct {
		index  int
		begins bool
	}
	changes := map[int][]change{}
	touch := func(at int) {
		if _, ok := changes[at]; !ok {
			changes[at] = nil
		}
	}
	segs := pr.Segments
	for index, seg := range segs {
		a := max(start, seg.Start)
		b := end
		if seg.End != nil {
			b = min(end, *seg.End)
		}
		if a < b && lfInPriority(seg.Phase) && seg.Phase != "dev" {
			changes[a] = append(changes[a], change{index, true})
			changes[b] = append(changes[b], change{index, false})
		}
	}
	firstReady := lmNone
	if len(ready) > 0 {
		firstReady = ready[0]
		touch(firstReady)
	}
	touch(end)
	ats := make([]int, 0, len(changes))
	for at := range changes {
		ats = append(ats, at)
	}
	sort.Ints(ats)
	intervals := []lcInterval{}
	active := map[int]bool{}
	previous := start
	for _, at := range ats {
		if previous < at {
			phase, best := "", 0
			for i := range active {
				p := segs[i].Phase
				idx := lmIndex(lifecycleModelPriority, p)
				if phase == "" || idx < best {
					phase, best = p, idx
				}
			}
			if phase == "" {
				// After readiness, silence is not evidence that development resumed.
				if firstReady == lmNone || previous < firstReady {
					phase = "dev"
				} else {
					phase = "unrecorded"
				}
			}
			if n := len(intervals); n > 0 && intervals[n-1].Stage == phase && !slices.Contains(ready, previous) {
				intervals[n-1].End = at
			} else {
				intervals = append(intervals, lcInterval{phase, previous, at})
			}
		}
		for _, ch := range changes[at] {
			if ch.begins {
				active[ch.index] = true
			} else {
				delete(active, ch.index)
			}
		}
		previous = at
	}
	return intervals
}

type lfRevision struct {
	at  int
	sha string
}

func lfSortRevisions(r []lfRevision) {
	sort.SliceStable(r, func(i, j int) bool {
		if r[i].at != r[j].at {
			return r[i].at < r[j].at
		}
		return r[i].sha < r[j].sha
	})
}

// lifecycleFlowRework counts a merged PR's rework loops: recert (a new head
// certified after a Copilot review), superseded (ready runs overtaken by a
// push) and removed (queue removals).
func lifecycleFlowRework(pr *lcSeries, raw *ghPR, runs []ghRun, end int) map[string]int {
	var reviews, revisions []lfRevision
	for _, e := range raw.Events {
		if e.Typename == "PullRequestReview" && strings.Contains(strings.ToLower(e.Author.login()), "copilot") {
			if oid := e.Commit.oid(); oid != "" {
				if submitted := lcStamp(e.SubmittedAt); submitted != lmNone {
					reviews = append(reviews, lfRevision{submitted, oid})
				}
			}
		}
		var sha string
		at := lmNone
		if e.Typename == "HeadRefForcePushedEvent" {
			sha, at = e.AfterCommit.oid(), lcStamp(e.CreatedAt)
		} else if e.Commit != nil {
			sha, at = e.Commit.OID, lcStamp(e.Commit.PushedDate)
		}
		if sha != "" && at != lmNone {
			revisions = append(revisions, lfRevision{at, sha})
		}
	}
	runShas := map[int]string{}
	for _, run := range runs {
		if at := lcStamp(run.CreatedAt); at != lmNone {
			revisions = append(revisions, lfRevision{at, run.HeadSHA})
		}
		runShas[run.ID] = run.HeadSHA
	}
	lfSortRevisions(revisions)
	firstForSha := map[string]int{}
	for _, r := range revisions {
		if pr.First <= r.at && r.at <= end {
			if _, ok := firstForSha[r.sha]; !ok {
				firstForSha[r.sha] = r.at
			}
		}
	}
	revisions = nil
	for sha, at := range firstForSha {
		revisions = append(revisions, lfRevision{at, sha})
	}
	lfSortRevisions(revisions)
	var runOrder []int
	readyRunning := map[int][]lmRange{}
	recert := map[[2]string]bool{}
	for _, seg := range pr.Segments {
		if seg.Activity != "running" {
			continue
		}
		start := seg.Start
		segEnd := lmOr(lcVal(seg.End), end)
		if seg.Phase == "hosted" && seg.Run != nil && start < segEnd {
			if _, ok := runShas[*seg.Run]; ok {
				key := *seg.Run
				if _, seen := readyRunning[key]; !seen {
					runOrder = append(runOrder, key)
				}
				readyRunning[key] = append(readyRunning[key], lmRange{start, segEnd})
			}
		}
		if seg.Phase == "cert" && start < segEnd {
			match := lifecycleFlowShaRe.FindString(seg.Note)
			var review *lfRevision
			for i := range reviews {
				r := reviews[i]
				if r.at < start && (review == nil || r.at > review.at || (r.at == review.at && r.sha > review.sha)) {
					review = &reviews[i]
				}
			}
			if match != "" && review != nil && !strings.HasPrefix(review.sha, match) {
				for _, rv := range revisions {
					if strings.HasPrefix(rv.sha, match) && review.at < rv.at && rv.at <= start {
						recert[[2]string{review.sha, match}] = true
						break
					}
				}
			}
		}
	}
	superseded := 0
	for _, rid := range runOrder {
		hit := false
		for _, rv := range revisions {
			if rv.sha == runShas[rid] {
				continue
			}
			for _, sp := range readyRunning[rid] {
				if sp[0] <= rv.at && rv.at < sp[1] {
					hit = true
				}
			}
		}
		if hit {
			superseded++
		}
	}
	removed := 0
	for _, e := range pr.Waste {
		if e.Kind == "queue_removals" {
			removed += e.Count
		}
	}
	return map[string]int{"recert": len(recert), "superseded": superseded, "removed": removed}
}

// lcCachedValue decodes the cached value under key into v (left alone when
// there is none).
func lcCachedValue(cache map[string]*lcRecord, key string, v any) {
	if rec := cache[key]; rec != nil {
		_ = json.Unmarshal(rec.Value, v)
	}
}

func lifecycleFlowOverview(snapshot *lcSnapshot, cache map[string]*lcRecord, history *lcHistory) *lcFlow {
	rows := []lcFlowRow{}
	samples := map[string][]int{}
	loops := map[string]int{}
	var full, readyToMerge, actualPushes []int
	for _, pr := range snapshot.PRs {
		n := pr.Number
		merged := lcVal(pr.Merged)
		end := lmOr(merged, snapshot.Generated)
		raw := &ghPR{}
		lcCachedValue(cache, fmt.Sprintf("pr:%d", n), raw)
		var runs []ghRun
		lcCachedValue(cache, fmt.Sprintf("branch:%d:%s", n, raw.HeadRefName), &runs)
		markers, ready := lifecycleFlowReadySignals(pr, raw, end)
		intervals := lifecycleFlowStrip(pr, end, markers)
		current := "dev"
		if lmTruthy(merged) {
			current = "merged"
		} else if len(intervals) > 0 {
			current = intervals[len(intervals)-1].Stage
		}
		activePhase, best := "", 0
		for _, seg := range pr.Segments {
			if seg.End == nil && lfInPriority(seg.Phase) && seg.Phase != "dev" {
				idx := lmIndex(lifecycleModelPriority, seg.Phase)
				if activePhase == "" || idx < best {
					activePhase, best = seg.Phase, idx
				}
			}
		}
		if activePhase != "" && !lmTruthy(merged) {
			current = activePhase
		} else if raw.draft() && !lmTruthy(merged) {
			current = "dev"
		} else if !lmTruthy(merged) && len(markers) > 0 && markers[len(markers)-1] == end {
			current = "ready"
		}
		rows = append(rows, lcFlowRow{
			Number: n, Title: pr.Title, URL: pr.URL, Current: current, Merged: pr.Merged,
			First: pr.First, FirstSource: pr.FirstSource, End: end, Strip: intervals, Ready: markers,
		})
		if !lmTruthy(merged) {
			continue
		}
		first := pr.First
		elapsed := end - first
		full = append(full, elapsed)
		if pr.FirstSource == "GitHub push timestamp" {
			actualPushes = append(actualPushes, elapsed)
		}
		if ready != lmNone {
			readyToMerge = append(readyToMerge, end-ready)
		}
		var order []string
		durations := map[string][]lmRange{}
		touch := func(k string) {
			if _, ok := durations[k]; !ok {
				order = append(order, k)
				durations[k] = nil
			}
		}
		touch("dev")
		for _, iv := range intervals {
			if iv.Stage == "dev" {
				durations["dev"] = append(durations["dev"], lmRange{iv.Start, iv.End})
			}
		}
		for _, seg := range pr.Segments {
			if seg.Phase == "dev" || seg.Phase == "merged" {
				continue
			}
			segEnd := end
			if seg.End != nil {
				segEnd = *seg.End
			}
			touch(seg.Phase)
			durations[seg.Phase] = append(durations[seg.Phase], lmRange{max(seg.Start, first), min(segEnd, end)})
		}
		milestones := []string{"dev", "merged"}
		if len(markers) > 0 {
			milestones = append(milestones, "ready")
		}
		for _, m := range milestones {
			touch(m)
		}
		for _, phase := range order {
			seconds := 0
			for _, r := range lifecycleModelUnion(durations[phase]) {
				seconds += r[1] - r[0]
			}
			samples[phase] = append(samples[phase], seconds)
		}
		for k, v := range lifecycleFlowRework(pr, raw, runs, end) {
			loops[k] += v
		}
		conflict := false
		seen := map[state.LogEntry]bool{}
		for _, item := range history.Log {
			at := lcStamp(item.At)
			key := state.LogEntry{At: item.At, Text: item.Text}
			if seen[key] || at == lmNone || !(first <= at && at <= end) {
				continue
			}
			seen[key] = true
			if note := item.Text; strings.HasPrefix(note, fmt.Sprintf("train #%d:", n)) {
				if strings.Contains(note, "needs an agent to resolve") && strings.Contains(note, "conflict") {
					if !conflict {
						loops["conflicts"]++
					}
					conflict = true
				} else {
					conflict = false
				}
			}
		}
	}
	type sortKey struct {
		merged bool
		second int
		number int
	}
	keyOf := func(row lcFlowRow) sortKey {
		k := sortKey{merged: row.Merged != nil, number: -row.Number}
		if lmTruthy(lcVal(row.Merged)) {
			k.second = -*row.Merged
		} else {
			k.second = lmIndex(lifecycleFlowRowOrder, row.Current)
		}
		return k
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := keyOf(rows[i]), keyOf(rows[j])
		if a.merged != b.merged {
			return !a.merged
		}
		if a.second != b.second {
			return a.second < b.second
		}
		return a.number < b.number
	})
	stages := map[string]lcTimes{}
	for _, stage := range lifecycleFlowStages {
		stages[stage] = lifecycleFlowTimes(samples[stage])
	}
	return &lcFlow{
		Stages:   stages,
		Rows:     rows,
		Loops:    loops,
		Full:     lifecycleFlowTimes(full),
		PushOnly: lifecycleFlowTimes(actualPushes),
		Ready:    lifecycleFlowTimes(readyToMerge),
	}
}
