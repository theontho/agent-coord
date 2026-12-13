package main

// Exercise dashboard timing from representative API/coordinator records.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const readEpoch = 1795500000
const readLink = "https://github.com/example/project/actions/runs/1"

func readISO(delta int) string { return IsoFormat(time.Unix(int64(readEpoch+delta), 0).UTC()) }

func readEvent(kind string, at int, kv ...any) *Map {
	return NewMap(append([]any{"__typename", kind, "createdAt", readISO(at)}, kv...)...)
}

func TestQueueExitsAndParallelJobsAreCountedOnce(t *testing.T) {
	pr := NewMap(
		"createdAt", readISO(0),
		"mergedAt", readISO(70),
		"isDraft", false,
		"title", "Example",
		"headRefOid", "abc",
		"events", []any{
			readEvent("ReadyForReviewEvent", 5),
			readEvent("AddedToMergeQueueEvent", 40),
			readEvent("RemovedFromMergeQueueEvent", 45, "reason", "failed_checks"),
			readEvent("AddedToMergeQueueEvent", 50),
			readEvent("RemovedFromMergeQueueEvent", 70, "reason", "merged"),
		},
	)
	hosted := NewMap(
		"id", 1,
		"created_at", readISO(10),
		"head_sha", "abc",
		"name", "ready checks",
		"html_url", readLink,
		"run_attempt", 2,
		"status", "completed",
		"conclusion", "success",
		"updated_at", readISO(40),
	)
	checks := hosted.Copy().UpdateKV("id", 2, "created_at", readISO(52), "run_started_at", readISO(54), "updated_at", readISO(68), "run_attempt", 1)
	jobs := []any{
		NewMap("id", 11, "name", "ubuntu / test", "created_at", readISO(10), "started_at", readISO(14),
			"completed_at", readISO(39), "conclusion", "success", "html_url", readLink+"/job/11", "run_attempt", 2),
		NewMap("id", 12, "name", "macos / test", "created_at", readISO(10), "started_at", readISO(20),
			"completed_at", readISO(40), "conclusion", "success", "html_url", readLink+"/job/12", "run_attempt", 2),
	}
	series := lifecycleModelBuild(1, decodeAs[*ghPR](t, pr), []ghRun{decodeAs[ghRun](t, hosted)},
		map[int][]ghJob{1: decodeAs[[]ghJob](t, jobs)}, nil, nil, []ghRun{decodeAs[ghRun](t, checks)},
		&lcHistory{}, nil, lmNone, readEpoch+100)
	result, stats := asMap(t, series), asMap(t, lifecycleModelSummarize([]*lcSeries{series}))
	phases := map[string]*Map{}
	for _, p := range stats.List("phases") {
		phases[p.(*Map).Str("phase")] = p.(*Map)
	}
	AssertEqualJSON(t, phases["hosted"], Must(`{"phase": "hosted", "prs": 1, "median": 30, "p90": 30, "waiting": 4, "running": 26, "unknown": 0}`))
	if phases["queue"].Int("waiting") != 11 || phases["queue"].Int("running") != 14 {
		t.Fatal(JSONCompact(phases["queue"]))
	}
	total := 0
	for _, p := range phases {
		total += p.Int("waiting") + p.Int("running") + p.Int("unknown")
	}
	if total != 70 {
		t.Fatal(total)
	}
	AssertEqualJSON(t, stats.Get("waste"), Must(`{"queue_removals": 1, "reruns": 1}`))
	found := false
	for _, s := range result.List("segments") {
		if s.(*Map).Str("status") == "failed" && strings.Contains(s.(*Map).Str("label"), "failed_checks") {
			found = true
		}
	}
	if !found {
		t.Fatal("no failed queue exit segment")
	}
	found = false
	for _, s := range result.List("jobs") {
		if s.(*Map).Str("lane") == "macOS" && strings.HasSuffix(s.(*Map).Str("url"), "/job/12") {
			found = true
		}
	}
	if !found {
		t.Fatal("no macOS job")
	}
}

func TestCertificationWithoutStartIsNotElapsedRunTime(t *testing.T) {
	pr := NewMap(
		"createdAt", readISO(0),
		"mergedAt", nil,
		"isDraft", true,
		"title", "Example",
		"headRefOid", "new",
		"events", []any{NewMap("__typename", "HeadRefForcePushedEvent", "createdAt", readISO(15), "afterCommit", NewMap("oid", "new"))},
	)
	statuses := NewMap("old", []any{NewMap("context", "local-ci/macos-arm64", "state", "failure", "created_at", readISO(10), "target_url", nil)})
	result := asMap(t, lifecycleModelBuild(1, decodeAs[*ghPR](t, pr), nil, map[int][]ghJob{}, nil,
		decodeAs[map[string][]ghStatus](t, statuses), nil, &lcHistory{}, nil, lmNone, readEpoch+20))
	var cert *Map
	for _, s := range result.List("segments") {
		if s.(*Map).Str("phase") == "cert" {
			cert = s.(*Map)
			break
		}
	}
	if cert == nil || cert.Int("start") != readEpoch+10 || cert.Int("end") != readEpoch+10 {
		t.Fatal(JSONCompact(cert))
	}
	if cert.Str("status") != "failed" {
		t.Fatal(cert.Str("status"))
	}
	if Idx(result, "waste", 0, "kind") != "superseded_certs" {
		t.Fatal(JSONCompact(result.Get("waste")))
	}
}

// decodeAs converts a dynamic test value to a typed record through JSON.
func decodeAs[T any](t *testing.T, v any) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(JSONCompact(v)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// asMap is a typed record as the *Map its JSON decodes to.
func asMap(t *testing.T, v any) *Map {
	t.Helper()
	raw, err := state.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return Must(string(raw)).(*Map)
}
