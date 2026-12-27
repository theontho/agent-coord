package prcoord

// test_lifecycle_flow.py

import (
	"slices"
	"testing"
)

func TestStageStripRevisitsQueueWithoutDoubleCounting(t *testing.T) {
	t.Parallel()
	pr := decodeJSON[*lcSeries](t, `{"first": 0, "segments": [
		{"phase": "hosted", "start": 12, "end": 23},
		{"phase": "checks", "start": 15, "end": 25},
		{"phase": "queue", "start": 26, "end": 28},
		{"phase": "refresh", "start": 28, "end": 31},
		{"phase": "queue", "start": 31, "end": 40}]}`)
	got := lifecycleFlowStrip(pr, 40, []int{10})
	assertJSONEqual(t, got, `[{"stage": "dev", "start": 0, "end": 10}, {"stage": "unrecorded", "start": 10, "end": 12},
		{"stage": "hosted", "start": 12, "end": 23}, {"stage": "checks", "start": 23, "end": 25},
		{"stage": "unrecorded", "start": 25, "end": 26}, {"stage": "queue", "start": 26, "end": 28},
		{"stage": "refresh", "start": 28, "end": 31}, {"stage": "queue", "start": 31, "end": 40}]`)
}

func TestReadyTotalUsesPassingReviewIfItPrecededReady(t *testing.T) {
	t.Parallel()
	raw := decodeJSON[*ghPR](t, `{"createdAt": "2026-11-24T00:00:00Z", "isDraft": false, "events": [
		{"__typename": "ReadyForReviewEvent", "createdAt": "2026-11-24T03:00:00Z"},
		{"__typename": "PullRequestReview", "createdAt": "2026-11-24T01:00:00Z", "submittedAt": "2026-11-24T02:00:00Z", "state": "COMMENTED"},
		{"__typename": "PullRequestReview", "createdAt": "2026-11-24T02:00:00Z", "submittedAt": "2026-11-24T02:30:00Z", "state": "APPROVED"}]}`)
	ready, qualifying := lifecycleFlowReadySignals(&lcSeries{First: 1795478400}, raw, 1795492800)
	if len(ready) != 1 {
		t.Fatal(ready)
	}
	if qualifying == nil || *qualifying != ready[0]-30*60 {
		t.Fatal(qualifying, ready)
	}
}

// readFlowPR is a PR with one segment of phase from 2 until finished (nil
// while it lasts), merged at finished.
func readFlowPR(number int, phase string, finished *int) *lcSeries {
	return &lcSeries{Number: number, Title: "Test", First: 1, Merged: finished, FirstSource: "PR opened",
		Segments: []lcSegment{{Phase: phase, Start: 2, End: finished, Activity: "waiting"}},
		Waste:    []lcWaste{}}
}

func TestOverviewOrdersOpenPrsByStageAndMergedPrsByFinish(t *testing.T) {
	t.Parallel()
	snapshot := &lcSnapshot{Generated: 30, PRs: []*lcSeries{
		readFlowPR(1, "queue", ptr(15)), readFlowPR(2, "queue", nil), readFlowPR(3, "cert", nil), readFlowPR(4, "queue", ptr(20)),
	}}
	result := lifecycleFlowOverview(snapshot, nil, &lcHistory{})
	var numbers []int
	for _, row := range result.Rows {
		numbers = append(numbers, row.Number)
	}
	if !slices.Equal(numbers, []int{3, 2, 4, 1}) {
		t.Fatal(numbers)
	}
	assertJSONEqual(t, result.Full, `{"n": 2, "median": 16, "p90": 19}`)
	assertJSONEqual(t, result.Stages["merged"], `{"n": 2, "median": 0, "p90": 0}`)
}

func TestFlowStageUsesObservedDurationEvenIfStripAttributesOverlap(t *testing.T) {
	t.Parallel()
	pr := decodeJSON[*lcSeries](t, `{"number": 1, "title": "Test", "url": "", "first": 1, "merged": 30, "first_source": "PR opened",
		"segments": [{"phase": "hosted", "start": 5, "end": 21, "activity": "running"},
			{"phase": "hosted", "start": 6, "end": 28, "activity": "running"},
			{"phase": "lane", "start": 10, "end": 20, "activity": "waiting"}], "waste": []}`)
	result := lifecycleFlowOverview(&lcSnapshot{Generated: 30, PRs: []*lcSeries{pr}}, nil, &lcHistory{})
	hosted, lane := result.Stages["hosted"].Median, result.Stages["lane"].Median
	if hosted == nil || *hosted != 23 || lane == nil || *lane != 10 {
		t.Fatal(mustJSON(t, result.Stages))
	}
	if len(result.Rows) == 0 {
		t.Fatal("no rows")
	}
	stages := map[string]bool{}
	for _, s := range result.Rows[0].Strip {
		stages[s.Stage] = true
	}
	if len(stages) != 2 || !stages["hosted"] || !stages["dev"] {
		t.Fatal(stages)
	}
}
