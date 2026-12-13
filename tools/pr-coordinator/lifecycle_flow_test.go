package main

// test_lifecycle_flow.py

import (
	"testing"
)

func TestStageStripRevisitsQueueWithoutDoubleCounting(t *testing.T) {
	pr := Must(`{"first": 0, "segments": [
		{"phase": "hosted", "start": 12, "end": 23},
		{"phase": "checks", "start": 15, "end": 25},
		{"phase": "queue", "start": 26, "end": 28},
		{"phase": "refresh", "start": 28, "end": 31},
		{"phase": "queue", "start": 31, "end": 40}]}`).(*Map)
	got := lifecycleFlowStrip(decodeAs[*lcSeries](t, pr), 40, []int{10})
	want := Must(`[{"stage": "dev", "start": 0, "end": 10}, {"stage": "unrecorded", "start": 10, "end": 12},
		{"stage": "hosted", "start": 12, "end": 23}, {"stage": "checks", "start": 23, "end": 25},
		{"stage": "unrecorded", "start": 25, "end": 26}, {"stage": "queue", "start": 26, "end": 28},
		{"stage": "refresh", "start": 28, "end": 31}, {"stage": "queue", "start": 31, "end": 40}]`)
	AssertEqualJSON(t, Must(JSONCompact(got)), want)
}

func TestReadyTotalUsesPassingReviewIfItPrecededReady(t *testing.T) {
	raw := Must(`{"createdAt": "2026-11-24T00:00:00Z", "isDraft": false, "events": [
		{"__typename": "ReadyForReviewEvent", "createdAt": "2026-11-24T03:00:00Z"},
		{"__typename": "PullRequestReview", "createdAt": "2026-11-24T01:00:00Z", "submittedAt": "2026-11-24T02:00:00Z", "state": "COMMENTED"},
		{"__typename": "PullRequestReview", "createdAt": "2026-11-24T02:00:00Z", "submittedAt": "2026-11-24T02:30:00Z", "state": "APPROVED"}]}`).(*Map)
	ready, qualifying := lifecycleFlowReadySignals(&lcSeries{First: 1795478400}, decodeAs[*ghPR](t, raw), 1795492800)
	if len(ready) != 1 {
		t.Fatal(ready)
	}
	if qualifying != ready[0]-30*60 {
		t.Fatal(qualifying, ready)
	}
}

func readFlowPR(number int, phase string, finished any) *Map {
	return NewMap("number", number, "title", "Test", "url", "", "first", 1, "merged", finished,
		"first_source", "PR opened",
		"segments", []any{NewMap("phase", phase, "start", 2, "end", finished, "activity", "waiting")},
		"waste", []any{})
}

func TestOverviewOrdersOpenPrsByStageAndMergedPrsByFinish(t *testing.T) {
	result := asMap(t, lifecycleFlowOverview(decodeAs[*lcSnapshot](t, NewMap("generated", 30, "prs", []any{
		readFlowPR(1, "queue", 15), readFlowPR(2, "queue", nil), readFlowPR(3, "cert", nil), readFlowPR(4, "queue", 20),
	})), nil, &lcHistory{}))
	var numbers []any
	for _, row := range result.List("rows") {
		numbers = append(numbers, row.(*Map).Get("number"))
	}
	AssertEqualJSON(t, numbers, Must(`[3, 2, 4, 1]`))
	AssertEqualJSON(t, result.Get("full"), Must(`{"n": 2, "median": 16, "p90": 19}`))
	AssertEqualJSON(t, result.Map("stages").Get("merged"), Must(`{"n": 2, "median": 0, "p90": 0}`))
}

func TestFlowStageUsesObservedDurationEvenIfStripAttributesOverlap(t *testing.T) {
	pr := Must(`{"number": 1, "title": "Test", "url": "", "first": 1, "merged": 30, "first_source": "PR opened",
		"segments": [{"phase": "hosted", "start": 5, "end": 21, "activity": "running"},
			{"phase": "hosted", "start": 6, "end": 28, "activity": "running"},
			{"phase": "lane", "start": 10, "end": 20, "activity": "waiting"}], "waste": []}`)
	result := asMap(t, lifecycleFlowOverview(decodeAs[*lcSnapshot](t, NewMap("generated", 30, "prs", []any{pr})), nil, &lcHistory{}))
	if Idx(result, "stages", "hosted", "median") != 23 || Idx(result, "stages", "lane", "median") != 10 {
		t.Fatal(JSONCompact(result.Get("stages")))
	}
	stages := map[string]bool{}
	for _, s := range IdxList(result, "rows", 0, "strip") {
		stages[s.(*Map).Str("stage")] = true
	}
	if len(stages) != 2 || !stages["hosted"] || !stages["dev"] {
		t.Fatal(stages)
	}
}
