package prcoord

// Exercise dashboard timing from representative API/coordinator records.

import (
	"strings"
	"testing"
	"time"
)

const readEpoch = 1795500000
const readLink = "https://github.com/example/project/actions/runs/1"

func readISO(delta int) string { return IsoFormat(time.Unix(int64(readEpoch+delta), 0).UTC()) }

// readEvent is a timeline event of kind delta seconds after readEpoch.
func readEvent(kind string, at int) ghEvent {
	return ghEvent{Typename: kind, CreatedAt: readISO(at)}
}

// readQueueExit is a merge-queue removal for reason.
func readQueueExit(at int, reason string) ghEvent {
	e := readEvent("RemovedFromMergeQueueEvent", at)
	e.Reason = reason
	return e
}

func TestQueueExitsAndParallelJobsAreCountedOnce(t *testing.T) {
	t.Parallel()
	pr := &ghPR{
		CreatedAt:  readISO(0),
		MergedAt:   readISO(70),
		IsDraft:    ptr(false),
		Title:      "Example",
		HeadRefOid: "abc",
		Events: []ghEvent{
			readEvent("ReadyForReviewEvent", 5),
			readEvent("AddedToMergeQueueEvent", 40),
			readQueueExit(45, "failed_checks"),
			readEvent("AddedToMergeQueueEvent", 50),
			readQueueExit(70, "merged"),
		},
	}
	hosted := ghRun{
		ID:         1,
		CreatedAt:  readISO(10),
		HeadSHA:    "abc",
		Name:       "ready checks",
		HTMLURL:    readLink,
		RunAttempt: 2,
		Status:     "completed",
		Conclusion: "success",
		UpdatedAt:  readISO(40),
	}
	checks := hosted
	checks.ID, checks.CreatedAt, checks.RunStartedAt, checks.UpdatedAt, checks.RunAttempt = 2, readISO(52), readISO(54), readISO(68), 1
	jobs := []ghJob{
		{ID: 11, Name: "ubuntu / test", CreatedAt: readISO(10), StartedAt: readISO(14), CompletedAt: readISO(39),
			Conclusion: "success", HTMLURL: readLink + "/job/11", RunAttempt: 2},
		{ID: 12, Name: "macos / test", CreatedAt: readISO(10), StartedAt: readISO(20), CompletedAt: readISO(40),
			Conclusion: "success", HTMLURL: readLink + "/job/12", RunAttempt: 2},
	}
	series := lifecycleModelBuild(1, pr, []ghRun{hosted}, map[int][]ghJob{1: jobs}, nil, nil, []ghRun{checks},
		&lcHistory{}, nil, nil, readEpoch+100)
	stats := lifecycleModelSummarize([]*lcSeries{series})
	phases := map[string]lcPhaseRow{}
	for _, p := range stats.Phases {
		phases[p.Phase] = p
	}
	assertJSONEqual(t, phases["hosted"], `{"phase": "hosted", "prs": 1, "median": 30, "p90": 30, "waiting": 4, "running": 26, "unknown": 0}`)
	if q := phases["queue"]; q.Waiting != 11 || q.Running != 14 {
		t.Fatalf("%+v", q)
	}
	total := 0
	for _, p := range phases {
		total += p.Waiting + p.Running + p.Unknown
	}
	if total != 70 {
		t.Fatal(total)
	}
	assertJSONEqual(t, stats.Waste, `{"queue_removals": 1, "reruns": 1}`)
	found := false
	for _, s := range series.Segments {
		if s.Status == "failed" && strings.Contains(s.Label, "failed_checks") {
			found = true
		}
	}
	if !found {
		t.Fatal("no failed queue exit segment")
	}
	found = false
	for _, s := range series.Jobs {
		if s.Lane == "macOS" && strings.HasSuffix(s.URL, "/job/12") {
			found = true
		}
	}
	if !found {
		t.Fatal("no macOS job")
	}
}

func TestCertificationWithoutStartIsNotElapsedRunTime(t *testing.T) {
	t.Parallel()
	pr := &ghPR{
		CreatedAt:  readISO(0),
		IsDraft:    ptr(true),
		Title:      "Example",
		HeadRefOid: "new",
		Events: []ghEvent{{Typename: "HeadRefForcePushedEvent", CreatedAt: readISO(15),
			AfterCommit: &ghCommit{OID: "new"}}},
	}
	statuses := map[string][]ghStatus{
		"old": {{Context: "local-ci/macos-arm64", State: "failure", CreatedAt: readISO(10)}},
	}
	result := lifecycleModelBuild(1, pr, nil, map[int][]ghJob{}, nil, statuses, nil, &lcHistory{}, nil, nil, readEpoch+20)
	var cert *lcSegment
	for i := range result.Segments {
		if result.Segments[i].Phase == "cert" {
			cert = &result.Segments[i]
			break
		}
	}
	if cert == nil || cert.Start != readEpoch+10 || cert.End == nil || *cert.End != readEpoch+10 {
		t.Fatalf("%+v", cert)
	}
	if cert.Status != "failed" {
		t.Fatal(cert.Status)
	}
	if len(result.Waste) == 0 || result.Waste[0].Kind != "superseded_certs" {
		t.Fatalf("%+v", result.Waste)
	}
}
