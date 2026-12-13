package main

// Project overlapping evidence onto one ordered clock per pull request
// (lifecycle_flow.py).

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var (
	lifecycleFlowStages   = []string{"dev", "review", "cert", "ready", "hosted", "lane", "refresh", "checks", "queue", "merged"}
	lifecycleFlowRowOrder = append(append(append([]string{}, lifecycleFlowStages[:len(lifecycleFlowStages)-1]...), "unrecorded"), "merged")
	lifecycleFlowShaRe    = regexp.MustCompile(`\b[a-f0-9]{7,40}\b`)
)

func lifecycleFlowTimes(values []int) *Map {
	if len(values) == 0 {
		return NewMap("n", 0, "median", nil, "p90", nil)
	}
	v := append([]int(nil), values...)
	sort.Ints(v)
	n := len(v)
	return NewMap("n", n, "median", lmFloorDiv(v[(n-1)/2]+v[n/2], 2), "p90", v[lmCeilP90(n)])
}

func lfInPriority(phase any) bool {
	s, ok := phase.(string)
	if !ok {
		return false
	}
	for _, p := range lifecycleModelPriority {
		if p == s {
			return true
		}
	}
	return false
}

// lifecycleFlowReadySignals returns the sorted ready markers and the first
// qualifying ready time (lmNone when there is none).
func lifecycleFlowReadySignals(pr, raw *Map, end int) ([]int, int) {
	opened := lmOr(lmStamp(raw.Get("createdAt")), lmOpt(Idx(pr, "first")))
	type ordered struct {
		at, i int
		e     *Map
	}
	var list []ordered
	for i, ev := range asList(raw.GetOr("events", []any{})) {
		e := ev.(*Map)
		at := lmStamp(e.Get("createdAt"))
		if at != lmNone && opened <= at && at <= end {
			list = append(list, ordered{at, i, e})
		}
	}
	sort.SliceStable(list, func(a, b int) bool {
		if list[a].at != list[b].at {
			return list[a].at < list[b].at
		}
		return list[a].i < list[b].i
	})
	type transition struct {
		at   int
		kind any
	}
	var transitions []transition
	for _, o := range list {
		kind := Idx(o.e, "__typename")
		if kind == "ReadyForReviewEvent" || kind == "ConvertToDraftEvent" {
			transitions = append(transitions, transition{o.at, kind})
		}
	}
	var ready []int
	for _, t := range transitions {
		if t.kind == "ReadyForReviewEvent" {
			ready = append(ready, t.at)
		}
	}
	if (len(transitions) > 0 && transitions[0].kind == "ConvertToDraftEvent") ||
		(len(transitions) == 0 && raw.GetOr("isDraft", nil) == false) {
		ready = append([]int{opened}, ready...)
	}
	best := lmNone
	for _, at := range ready {
		if best == lmNone || at < best {
			best = at
		}
	}
	for _, o := range list {
		if Idx(o.e, "__typename") != "PullRequestReview" || o.e.Get("state") != "APPROVED" {
			continue
		}
		at := lmStamp(o.e.Get("submittedAt"))
		if at != lmNone && opened <= at && at <= end && (best == lmNone || at < best) {
			best = at
		}
	}
	seen := map[int]bool{}
	markers := []int{}
	for _, at := range ready {
		if !seen[at] {
			seen[at] = true
			markers = append(markers, at)
		}
	}
	sort.Ints(markers)
	return markers, best
}

// lifecycleFlowStrip partitions [start, end], counting overlapping work once
// and retaining revisits.
func lifecycleFlowStrip(pr *Map, end int, ready []int) []any {
	start := lmOpt(Idx(pr, "first"))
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
	segs := IdxList(pr, "segments")
	for index, s := range segs {
		seg := s.(*Map)
		a := max(start, lmOpt(Idx(seg, "start")))
		b := end
		if e := Idx(seg, "end"); e != nil {
			b = min(end, lmOpt(e))
		}
		phase := Idx(seg, "phase")
		if a < b && lfInPriority(phase) && phase != "dev" {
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
	isReady := map[int]bool{}
	for _, r := range ready {
		isReady[r] = true
	}
	ats := make([]int, 0, len(changes))
	for at := range changes {
		ats = append(ats, at)
	}
	sort.Ints(ats)
	intervals := []any{}
	active := map[int]bool{}
	previous := start
	for _, at := range ats {
		if previous < at {
			phase, best := "", 0
			for i := range active {
				p := PyStr(Idx(segs[i], "phase"))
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
			if n := len(intervals); n > 0 && intervals[n-1].(*Map).Get("stage") == phase && !isReady[previous] {
				intervals[n-1].(*Map).Set("end", at)
			} else {
				intervals = append(intervals, NewMap("stage", phase, "start", previous, "end", at))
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

func lifecycleFlowRework(pr, raw *Map, runs []any, end int) *lmCounter {
	counts := newLMCounter()
	var reviews, revisions []lfRevision
	for _, ev := range asList(raw.GetOr("events", []any{})) {
		e := ev.(*Map)
		kind := Idx(e, "__typename")
		if kind == "PullRequestReview" && strings.Contains(strings.ToLower(lmLogin(e, "author")), "copilot") {
			commit, _ := e.Get("commit").(*Map)
			if oid := commit.Get("oid"); Truthy(oid) {
				if submitted := lmStamp(e.Get("submittedAt")); submitted != lmNone {
					reviews = append(reviews, lfRevision{submitted, PyStr(oid)})
				}
			}
		}
		var sha any
		var at int
		if kind == "HeadRefForcePushedEvent" {
			after, _ := e.Get("afterCommit").(*Map)
			sha = after.Get("oid")
			at = lmStamp(e.Get("createdAt"))
		} else {
			commit, _ := e.Get("commit").(*Map)
			sha = commit.Get("oid")
			at = lmStamp(commit.Get("pushedDate"))
		}
		if Truthy(sha) && at != lmNone {
			revisions = append(revisions, lfRevision{at, PyStr(sha)})
		}
	}
	runShas := map[string]string{}
	for _, r := range runs {
		run := r.(*Map)
		at := lmStamp(Idx(run, "created_at"))
		if at != lmNone {
			revisions = append(revisions, lfRevision{at, PyStr(Idx(run, "head_sha"))})
		}
		runShas[PyRepr(Idx(run, "id"))] = PyStr(Idx(run, "head_sha"))
	}
	lfSortRevisions(revisions)
	first := lmOpt(Idx(pr, "first"))
	firstForSha := map[string]int{}
	for _, r := range revisions {
		if first <= r.at && r.at <= end {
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
	var runOrder []string
	readyRunning := map[string][]lmRange{}
	recert := map[[2]string]bool{}
	for _, s := range IdxList(pr, "segments") {
		seg := s.(*Map)
		if Idx(seg, "activity") != "running" {
			continue
		}
		start := lmOpt(Idx(seg, "start"))
		segEnd := lmOr(lmOpt(Idx(seg, "end")), end)
		phase := Idx(seg, "phase")
		if phase == "hosted" && seg.Has("run") && start < segEnd {
			if _, ok := runShas[PyRepr(seg.Get("run"))]; ok {
				key := PyRepr(seg.Get("run"))
				if _, seen := readyRunning[key]; !seen {
					runOrder = append(runOrder, key)
				}
				readyRunning[key] = append(readyRunning[key], lmRange{start, segEnd})
			}
		}
		if phase == "cert" && start < segEnd {
			note, _ := seg.GetOr("note", "").(string)
			match := lifecycleFlowShaRe.FindString(note)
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
	counts.Add("recert", len(recert))
	superseded := 0
	for _, rid := range runOrder {
		spans := readyRunning[rid]
		hit := false
		for _, rv := range revisions {
			if rv.sha == runShas[rid] {
				continue
			}
			for _, sp := range spans {
				if sp[0] <= rv.at && rv.at < sp[1] {
					hit = true
				}
			}
		}
		if hit {
			superseded++
		}
	}
	counts.Add("superseded", superseded)
	removed := 0
	for _, e := range IdxList(pr, "waste") {
		if Idx(e, "kind") == "queue_removals" {
			removed += IdxInt(e, "count")
		}
	}
	counts.Add("removed", removed)
	return counts
}

func lifecycleFlowOverview(snapshot, cache, history *Map) *Map {
	rows := []*Map{}
	samples := map[string][]int{}
	loops := newLMCounter()
	var full, readyToMerge, actualPushes []int
	generated := lmOpt(Idx(snapshot, "generated"))
	for _, p := range IdxList(snapshot, "prs") {
		pr := p.(*Map)
		n := Idx(pr, "number")
		merged := lmOpt(Idx(pr, "merged"))
		end := lmOr(merged, generated)
		raw, _ := cache.Map(fmt.Sprintf("pr:%s", PyStr(n))).GetOr("value", NewMap()).(*Map)
		runs := asList(cache.Map(fmt.Sprintf("branch:%s:%s", PyStr(n), PyStr(raw.Get("headRefName")))).GetOr("value", []any{}))
		markers, ready := lifecycleFlowReadySignals(pr, raw, end)
		intervals := lifecycleFlowStrip(pr, end, markers)
		current := "dev"
		if lmTruthy(merged) {
			current = "merged"
		} else if len(intervals) > 0 {
			current = PyStr(intervals[len(intervals)-1].(*Map).Get("stage"))
		}
		activePhase, best := "", 0
		for _, s := range IdxList(pr, "segments") {
			seg := s.(*Map)
			phase := Idx(seg, "phase")
			if Idx(seg, "end") == nil && lfInPriority(phase) && phase != "dev" {
				idx := lmIndex(lifecycleModelPriority, phase.(string))
				if activePhase == "" || idx < best {
					activePhase, best = phase.(string), idx
				}
			}
		}
		if activePhase != "" && !lmTruthy(merged) {
			current = activePhase
		} else if raw.Truthy("isDraft") && !lmTruthy(merged) {
			current = "dev"
		} else if !lmTruthy(merged) && len(markers) > 0 && markers[len(markers)-1] == end {
			current = "ready"
		}
		rows = append(rows, NewMap(
			"number", n,
			"title", Idx(pr, "title"),
			"url", Idx(pr, "url"),
			"current", current,
			"merged", Idx(pr, "merged"),
			"first", Idx(pr, "first"),
			"first_source", Idx(pr, "first_source"),
			"end", end,
			"strip", intervals,
			"ready", ToAny(markers),
		))
		if !lmTruthy(merged) {
			continue
		}
		first := lmOpt(Idx(pr, "first"))
		elapsed := end - first
		full = append(full, elapsed)
		if Idx(pr, "first_source") == "GitHub push timestamp" {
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
			m := iv.(*Map)
			if m.Get("stage") == "dev" {
				durations["dev"] = append(durations["dev"], lmRange{m.Int("start"), m.Int("end")})
			}
		}
		for _, s := range IdxList(pr, "segments") {
			seg := s.(*Map)
			phase := PyStr(Idx(seg, "phase"))
			if phase == "dev" || phase == "merged" {
				continue
			}
			segEnd := end
			if e := Idx(seg, "end"); e != nil {
				segEnd = lmOpt(e)
			}
			touch(phase)
			durations[phase] = append(durations[phase], lmRange{max(lmOpt(Idx(seg, "start")), first), min(segEnd, end)})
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
		counts := lifecycleFlowRework(pr, raw, runs, end)
		for _, k := range counts.keys {
			loops.Add(k, counts.m[k])
		}
		conflict := false
		seen := map[string]bool{}
		for _, item := range asList(history.GetOr("log", []any{})) {
			date, note := lmPair(item)
			at := lmStamp(date)
			key := PyRepr([]any{date, note})
			if seen[key] || at == lmNone || !(first <= at && at <= end) {
				continue
			}
			seen[key] = true
			if strings.HasPrefix(note, fmt.Sprintf("train #%s:", PyStr(n))) {
				if strings.Contains(note, "needs an agent to resolve") && strings.Contains(note, "conflict") {
					if !conflict {
						loops.Add("conflicts", 1)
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
	keyOf := func(row *Map) sortKey {
		m := row.Get("merged")
		k := sortKey{merged: m != nil, number: -row.Int("number")}
		if Truthy(m) {
			k.second = -row.Int("merged")
		} else {
			k.second = lmIndexAny(lifecycleFlowRowOrder, row.Str("current"))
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
	stages := NewMap()
	for _, stage := range lifecycleFlowStages {
		stages.Set(stage, lifecycleFlowTimes(samples[stage]))
	}
	return NewMap(
		"stages", stages,
		"rows", ToAny(rows),
		"loops", loops.Map(),
		"full", lifecycleFlowTimes(full),
		"push_only", lifecycleFlowTimes(actualPushes),
		"ready", lifecycleFlowTimes(readyToMerge),
	)
}

func lmIndexAny(list []string, s string) int { return lmIndex(list, s) }
